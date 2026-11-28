package provider_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
)

func TestRcloneStorageIsolatesBackendSectionsAndCredentialRefresh(t *testing.T) {
	ctx := context.Background()
	const remoteID = "shared-remote"
	previousOpener := provider.GetQuarkOpener()
	provider.RegisterQuarkOpener(func(context.Context, provider.QuarkOptions) (provider.Backend, error) {
		t.Error("crypt backend called the global Quark opener")
		return nil, errors.New("unexpected global Quark opener")
	})
	t.Cleanup(func() { provider.RegisterQuarkOpener(previousOpener) })
	type fixture struct {
		storage *provider.SQLiteConfigStorage
		backend provider.Backend
		server  *mockQuarkServer
		crypt   string
		base    string
		updates []string
	}
	open := func(cookie string) *fixture {
		t.Helper()
		f := &fixture{storage: provider.NewSQLiteConfigStorage(), server: newMockQuarkServer()}
		t.Cleanup(f.server.Close)
		factory := provider.NewFactory(f.storage, nil, func(id string, _ int64, _, changes map[string]string) error {
			if id != remoteID {
				t.Errorf("credential update for remote %q, want %q", id, remoteID)
			}
			f.updates = append(f.updates, changes["cookie"])
			return nil
		})
		baseURL, initialCookie := f.server.URL(), "__pus=fixture; __puus="+cookie
		localOpener := newQuarkOpener()
		openerCalls := 0
		factory.SetQuarkOpener(func(ctx context.Context, opts provider.QuarkOptions) (provider.Backend, error) {
			openerCalls++
			if opts.BaseURL != baseURL || opts.Cookie != initialCookie {
				return nil, errors.New("Quark opener received another Factory's configuration")
			}
			return localOpener(ctx, opts)
		})
		backend, err := factory.Open(ctx, provider.RemoteSpec{
			ID: remoteID, Driver: provider.DriverQuark, CryptEnabled: true, ProxyURL: "direct", RateLimitQPS: 1000,
			Config:      map[string]string{"base_url": baseURL, "cookie": initialCookie},
			CryptConfig: map[string]string{"password": "fixture-crypt-password"},
		})
		if err != nil {
			t.Fatal(err)
		}
		f.backend = backend
		t.Cleanup(func() {
			if f.backend != nil {
				_ = f.backend.Close()
			}
		})
		if openerCalls != 1 {
			t.Errorf("local Quark opener called %d times, want 1", openerCalls)
		}
		f.crypt = backend.(*provider.RcloneBackend).FS().Name()
		target, _ := f.storage.GetValue(f.crypt, "remote")
		f.base, _, _ = strings.Cut(target, ":")
		return f
	}

	first := open("initial-first")
	t.Setenv("RCLONE_QUARK_USER_AGENT", "fn-cloudsync-isolation-test")
	second := open("initial-second")
	for _, f := range []*fixture{first, second} {
		if _, ok := fs.ConfigFileGet(f.crypt, "remote"); !ok {
			t.Errorf("rclone lost crypt section %q while both backends are open", f.crypt)
		}
		if _, ok := fs.ConfigFileGet(f.base, "cookie"); !ok {
			t.Errorf("rclone lost base section %q while both backends are open", f.base)
		}
	}

	first.server.setNextCookieRotation("rotated-first")
	second.server.setNextCookieRotation("rotated-second")
	firstResult := make(chan error, 1)
	go func() { firstResult <- first.backend.TestConnection(ctx) }()
	if err := second.backend.TestConnection(ctx); err != nil {
		t.Error(err)
	}
	if err := <-firstResult; err != nil {
		t.Error(err)
	}
	if len(first.updates) != 1 || !strings.Contains(first.updates[0], "__puus=rotated-first") {
		t.Error("first backend's cookie rotation did not reach its persistence callback")
	}
	if len(second.updates) != 1 || !strings.Contains(second.updates[0], "__puus=rotated-second") {
		t.Error("second backend's cookie rotation did not reach its persistence callback")
	}

	if err := first.backend.Close(); err != nil {
		t.Fatal(err)
	}
	first.backend = nil
	for _, name := range []string{first.crypt, first.base} {
		if fs.ConfigFileHasSection(name) || first.storage.HasSection(name) {
			t.Errorf("closed backend left section %q registered", name)
		}
	}
	if !fs.ConfigFileHasSection(second.crypt) || !fs.ConfigFileHasSection(second.base) {
		t.Error("closing one backend removed the other backend's sections")
	}
	second.server.setNextCookieRotation("rotated-after-close")
	if _, err := second.backend.Mkdir(ctx, "after-close"); err != nil {
		t.Fatal(err)
	}
	if len(second.updates) != 2 || !strings.Contains(second.updates[1], "__puus=rotated-after-close") {
		t.Error("second backend could not persist its next rotation after the first backend closed")
	}

	failedStorage := provider.NewSQLiteConfigStorage()
	failedFactory := provider.NewFactory(failedStorage, nil, nil)
	backend, err := failedFactory.Open(ctx, provider.RemoteSpec{
		ID: remoteID, Driver: provider.DriverQuark, CryptEnabled: true, ProxyURL: "direct",
		Config:      map[string]string{"base_url": second.server.URL(), "cookie": "__pus=fixture; __puus=fixture"},
		CryptConfig: map[string]string{"password": "%", "password_obscured": "true"},
	})
	if err == nil {
		_ = backend.Close()
		t.Fatal("invalid crypt config unexpectedly opened")
	}
	if sections := failedStorage.GetSectionList(); len(sections) != 0 {
		t.Errorf("failed backend open left sections %v", sections)
	}
	if !fs.ConfigFileHasSection(second.crypt) || !fs.ConfigFileHasSection(second.base) {
		t.Error("failed backend open lost the live backend's sections")
	}
}

func TestRcloneStorageIgnoresWritesToDeletedSections(t *testing.T) {
	storage := provider.NewSQLiteConfigStorage()
	storage.Install()
	const section = "retired-provider-section"
	if err := storage.SetSection(section, map[string]string{"token": "initial"}, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { storage.DeleteSection(section) })
	storage.SetDefaultPersist(func(string, map[string]string) error {
		t.Error("a late write to a retired section invoked a persistence callback")
		return nil
	})
	storage.DeleteSection(section)

	if err := fs.ConfigFileSet(section, "token", "late-rclone-refresh"); err != nil {
		t.Fatal(err)
	}
	storage.SetValue(section, "token", "late-delta-refresh")
	if fs.ConfigFileHasSection(section) || storage.HasSection(section) {
		t.Error("a late refresh recreated a deleted section")
	}
}

func TestRcloneStorageOrdersCredentialCallbacksPerSection(t *testing.T) {
	storage := provider.NewSQLiteConfigStorage()
	storage.Install()
	const section = "ordered-credential-callbacks"
	entered, release, completed, otherCompleted := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	updates := make(chan string, 2)
	if err := storage.SetSection(section, map[string]string{"token": "initial"}, func(_ string, snapshot map[string]string) error {
		value := snapshot["token"]
		if value == "first-update" {
			close(entered)
			<-release
		}
		updates <- value
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	other := section + "-other"
	if err := storage.SetSection(other, map[string]string{"token": "initial"}, nil); err != nil {
		storage.DeleteSection(section)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		storage.DeleteSection(other)
		storage.DeleteSection(section)
	})

	go storage.SetValue(section, "token", "first-update")
	<-entered
	go func() {
		storage.SetValue(section, "token", "second-update")
		close(completed)
	}()
	go func() {
		storage.SetValue(other, "token", "independent-update")
		close(otherCompleted)
	}()
	select {
	case <-otherCompleted:
	case <-time.After(2 * time.Second):
		t.Error("blocked callback prevented an independent section from updating")
	}
	select {
	case <-completed:
		t.Error("a second callback completed ahead of the first")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-completed:
	case <-time.After(2 * time.Second):
		t.Fatal("credential writes did not finish")
	}
	if first, second := <-updates, <-updates; first != "first-update" || second != "second-update" {
		t.Errorf("credential callbacks ran out of order: %q, %q", first, second)
	}
}

func TestRcloneStorageWaitsForCredentialCallbackBeforeReplacingSection(t *testing.T) {
	storage := provider.NewSQLiteConfigStorage()
	storage.Install()
	const section = "replace-credential-section"
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseCallback := sync.OnceFunc(func() { close(release) })
	defer releaseCallback()
	if err := storage.SetSection(section, map[string]string{"token": "original"}, func(string, map[string]string) error {
		close(entered)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { storage.DeleteSection(section) })
	go func() {
		defer close(done)
		storage.SetValue(section, "token", "refresh")
	}()
	<-entered

	replacing, replaced := make(chan struct{}), make(chan error, 1)
	go func() {
		close(replacing)
		replaced <- storage.SetSection(section, map[string]string{"token": "replacement"}, nil)
	}()
	<-replacing
	select {
	case err := <-replaced:
		t.Fatalf("replacement completed before the previous callback: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if value, _ := fs.ConfigFileGet(section, "token"); value != "refresh" {
		t.Errorf("rclone saw %q while the old callback was still running", value)
	}
	releaseCallback()
	select {
	case err := <-replaced:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("replacement did not finish after the callback was released")
	}
	<-done
	if value, _ := fs.ConfigFileGet(section, "token"); value != "replacement" {
		t.Errorf("rclone saw %q after the replacement", value)
	}
}
