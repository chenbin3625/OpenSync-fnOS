package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
)

func TestEnsureObscuredNeverSkips24CharAlphanumericPassword(t *testing.T) {
	// Find a deterministic 24-char alphanumeric string that would have
	// false-positived the removed isLikelyObscured heuristic (canonical
	// base64.RawURLEncoding decoding to >16 bytes whose obscure.Reveal is valid
	// printable UTF-8).
	var sneaky string
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	for seed := 0; seed < 1_000_000; seed++ {
		var buf [24]byte
		n := seed
		for i := range buf {
			buf[i] = alphabet[(n+i*13)%len(alphabet)]
			n = n/len(alphabet) + i*7 + 3
		}
		cand := string(buf[:])
		decoded, err := base64.RawURLEncoding.DecodeString(cand)
		if err != nil || len(decoded) <= 16 || base64.RawURLEncoding.EncodeToString(decoded) != cand {
			continue
		}
		revealed, err := obscure.Reveal(cand)
		if err != nil || revealed == "" || !utf8.ValidString(revealed) {
			continue
		}
		printable := true
		for _, r := range revealed {
			if r == utf8.RuneError || (!unicode.IsPrint(r) && r != '\t') {
				printable = false
				break
			}
		}
		if printable {
			sneaky = cand
			break
		}
	}
	if sneaky == "" {
		t.Fatal("failed to construct a 24-char alphanumeric password colliding with obscure.Reveal")
	}

	for _, pw := range []string{sneaky, "AbCdEf0123456789GhIjKlMn"} {
		got, err := EnsureObscured(pw)
		if err != nil {
			t.Fatalf("EnsureObscured(%q): %v", pw, err)
		}
		if got == pw {
			t.Fatalf("EnsureObscured(%q) returned plaintext unchanged", pw)
		}
		revealed, err := obscure.Reveal(got)
		if err != nil || revealed != pw {
			t.Fatalf("obscure.Reveal(EnsureObscured(%q)) = (%q, %v)", pw, revealed, err)
		}
	}

	// CryptSectionValues must still honor explicit password_obscured == "true".
	preObscured := "pre-obscured-raw-value"
	vals, err := CryptSectionValues("remote:", map[string]string{
		"password":          preObscured,
		"password_obscured": "true",
	})
	if err != nil {
		t.Fatalf("CryptSectionValues: %v", err)
	}
	if vals["password"] != preObscured {
		t.Fatalf("CryptSectionValues altered password_obscured=true value: got %q, want %q", vals["password"], preObscured)
	}
}

func TestSQLiteConfigStorageSetValuesAtomicAndPropagatesError(t *testing.T) {
	storage := NewSQLiteConfigStorage()
	storage.Install()
	const section = "batch-set-values-test"
	wantErr := errors.New("persist boom")
	var calls int
	var lastSnap map[string]string
	if err := storage.SetSection(section, map[string]string{"a": "1", "b": "2"}, func(_ string, snap map[string]string) error {
		calls++
		lastSnap = snap
		return wantErr
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { storage.DeleteSection(section) })

	err := storage.SetValues(section, map[string]string{"a": "10", "c": "30"})
	if !errors.Is(err, wantErr) {
		t.Fatalf("SetValues error = %v, want %v", err, wantErr)
	}
	if calls != 1 {
		t.Fatalf("persist callback called %d times, want 1", calls)
	}
	if lastSnap["a"] != "10" || lastSnap["b"] != "2" || lastSnap["c"] != "30" {
		t.Fatalf("unexpected snapshot: %+v", lastSnap)
	}
}

func TestSupportedDriversAndRapidUploadCapabilities(t *testing.T) {
	drivers := SupportedDrivers()
	if len(drivers) != 28 {
		t.Fatalf("SupportedDrivers() len = %d, want 28", len(drivers))
	}
	wantRapid := map[DriverType]bool{
		DriverBaiduPan:    true,
		DriverGuangYaPan:  true,
		DriverCtFile:      true,
		DriverXunlei:      true,
		DriverQuark:       true,
		DriverUC:          true,
		DriverPan123:      true,
		DriverCloud189:    true,
		DriverCloud139:    true,
		DriverPan115:      true,
		DriverAliyunDrive: true,
		DriverPikPak:      true,
	}
	seen := make(map[DriverType]bool, len(drivers))
	rapidCount := 0
	for _, d := range drivers {
		if seen[d] {
			t.Fatalf("duplicate driver %q in SupportedDrivers()", d)
		}
		seen[d] = true
		if !d.Valid() {
			t.Fatalf("SupportedDrivers() contains invalid driver %q", d)
		}
		got := DefaultCapabilities(d).SupportsRapidUpload
		if got != wantRapid[d] {
			t.Fatalf("DefaultCapabilities(%q).SupportsRapidUpload = %t, want %t", d, got, wantRapid[d])
		}
		if got {
			rapidCount++
		}
	}
	if rapidCount != len(wantRapid) {
		t.Fatalf("rapid upload driver count = %d, want %d", rapidCount, len(wantRapid))
	}
}

type noopTestBackend struct {
	driver DriverType
	mu     sync.Mutex
	mkdirs int
	files  map[string]RemoteEntry
}

func (b *noopTestBackend) Capabilities() Capabilities { return DefaultCapabilities(b.driver) }
func (b *noopTestBackend) List(context.Context, string) ([]RemoteEntry, error) {
	return nil, nil
}
func (b *noopTestBackend) Stat(_ context.Context, p string) (RemoteEntry, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e, ok := b.files[p]; ok {
		return e, nil
	}
	return RemoteEntry{}, ErrNotFound
}
func (b *noopTestBackend) Put(_ context.Context, p string, r io.Reader, size int64, mt time.Time) (RemoteEntry, error) {
	_, _ = io.Copy(io.Discard, r)
	e := RemoteEntry{RelPath: p, Name: filepath.Base(p), Size: size, ModTime: mt}
	b.mu.Lock()
	if b.files == nil {
		b.files = make(map[string]RemoteEntry)
	}
	b.files[p] = e
	b.mu.Unlock()
	return e, nil
}
func (b *noopTestBackend) Open(context.Context, string, int64) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(nil)), nil
}
func (b *noopTestBackend) Mkdir(_ context.Context, p string) (RemoteEntry, error) {
	b.mu.Lock()
	b.mkdirs++
	b.mu.Unlock()
	return RemoteEntry{RelPath: p, IsDir: true}, nil
}
func (b *noopTestBackend) Delete(context.Context, string) error       { return nil }
func (b *noopTestBackend) Move(context.Context, string, string) error { return nil }
func (b *noopTestBackend) DeltaList(context.Context, string) ([]DeltaChange, string, bool, error) {
	return nil, "", false, ErrUnsupported
}
func (b *noopTestBackend) TestConnection(context.Context) error { return nil }
func (b *noopTestBackend) Close() error                         { return nil }

func TestFactorySkipCredentialRefreshAcrossDirectOpeners(t *testing.T) {
	var persistCalls atomic.Int32
	factory := NewFactory(NewSQLiteConfigStorage(), nil, func(string, int64, map[string]string, map[string]string) error {
		persistCalls.Add(1)
		return nil
	})
	factory.SetQuarkOpener(func(_ context.Context, opts QuarkOptions) (Backend, error) {
		if opts.OnCookieUpdate != nil {
			opts.OnCookieUpdate("new-cookie")
		}
		return &noopTestBackend{driver: DriverQuark}, nil
	})
	factory.SetPan123Opener(func(_ context.Context, opts Pan123Options) (Backend, error) {
		if opts.OnTokenUpdate != nil {
			opts.OnTokenUpdate("new-tok", time.Now().Add(time.Hour))
		}
		return &noopTestBackend{driver: DriverPan123}, nil
	})
	factory.SetCloud189Opener(func(_ context.Context, opts Cloud189Options) (Backend, error) {
		if opts.OnCredentialUpdate != nil {
			_ = opts.OnCredentialUpdate(map[string]string{"access_token": "new"})
		}
		return &noopTestBackend{driver: DriverCloud189}, nil
	})
	factory.SetCloud139Opener(func(_ context.Context, opts Cloud139Options) (Backend, error) {
		if opts.OnAuthorizationUpdate != nil {
			opts.OnAuthorizationUpdate("new", time.Now().Add(time.Hour))
		}
		if opts.OnAuthorizationUpdateError != nil {
			_ = opts.OnAuthorizationUpdateError("new", time.Now().Add(time.Hour))
		}
		return &noopTestBackend{driver: DriverCloud139}, nil
	})
	factory.SetPan115Opener(func(_ context.Context, opts Pan115Options) (Backend, error) {
		if opts.OnTokenUpdate != nil {
			opts.OnTokenUpdate("new-a", "new-r", time.Now().Add(time.Hour))
		}
		return &noopTestBackend{driver: DriverPan115}, nil
	})
	factory.SetAliyunDriveOpener(func(_ context.Context, opts AliyunDriveOptions) (Backend, error) {
		if opts.OnCredentialUpdate != nil {
			opts.OnCredentialUpdate(map[string]string{"access_token": "new"})
		}
		return &noopTestBackend{driver: DriverAliyunDrive}, nil
	})
	factory.SetGuangYaPanOpener(func(_ context.Context, opts GuangYaPanOptions) (Backend, error) {
		if opts.OnCredentialUpdate != nil {
			_ = opts.OnCredentialUpdate(map[string]string{"access_token": "new"})
		}
		return &noopTestBackend{driver: DriverGuangYaPan}, nil
	})

	for _, drv := range []DriverType{
		DriverQuark, DriverPan123, DriverCloud189, DriverCloud139,
		DriverPan115, DriverAliyunDrive, DriverGuangYaPan,
	} {
		b, err := factory.Open(context.Background(), RemoteSpec{
			ID:                    "skip-" + string(drv),
			Driver:                drv,
			SkipCredentialRefresh: true,
			ProxyURL:              "direct",
			Config:                map[string]string{"cookie": "c=1", "access_token": "a"},
		})
		if err != nil {
			t.Fatalf("Open(%s): %v", drv, err)
		}
		_ = b.Close()
	}
	if persistCalls.Load() != 0 {
		t.Fatalf("SkipCredentialRefresh persisted %d times, want 0", persistCalls.Load())
	}
}

func TestFactoryEvictRemoteAndSkipCaching(t *testing.T) {
	factory := NewFactory(NewSQLiteConfigStorage(), nil, func(string, int64, map[string]string, map[string]string) error {
		return nil
	})
	spec := RemoteSpec{ID: "evict-me", Revision: 1, Driver: DriverBaiduPan, Config: map[string]string{"access_token": "a", "refresh_token": "r"}}
	s1 := factory.baidupanSession(spec)
	_ = factory.getOrCreatePacer(spec)
	w1 := factory.wopanSession(RemoteSpec{ID: "evict-me", Revision: 1, Driver: DriverWopan, Config: map[string]string{"access_token": "1234567890123456"}})
	p1 := factory.pikpakSession(RemoteSpec{ID: "evict-me", Revision: 1, Driver: DriverPikPak, Config: map[string]string{"access_token": "a"}})
	wp1 := factory.wpsSession(RemoteSpec{ID: "evict-me", Revision: 1, Driver: DriverWPS, Config: map[string]string{"cookie": "wps_sid=valid-sid"}})
	h1 := factory.huaweiDriveAuth(RemoteSpec{ID: "evict-me", Revision: 1, Driver: DriverHuaweiDrive, Config: map[string]string{"client_id": "c", "client_secret": "s"}}, OAuthToken{RefreshToken: "r"}, func(map[string]string) error { return nil })

	// SkipCredentialRefresh must never return a cached session or persist credentials.
	skipSpec := spec
	skipSpec.SkipCredentialRefresh = true
	if got := factory.baidupanSession(skipSpec); got == s1 || got.persist != nil {
		t.Fatalf("baidupan SkipCredentialRefresh returned cached/persisting session")
	}

	factory.EvictRemote("evict-me")
	if factory.PacerFor("evict-me") != nil {
		t.Fatal("EvictRemote left pacer cached")
	}
	if factory.baidupanSession(spec) == s1 {
		t.Fatal("EvictRemote left baidupanSession cached")
	}
	if factory.wopanSession(RemoteSpec{ID: "evict-me", Revision: 1, Driver: DriverWopan, Config: map[string]string{"access_token": "1234567890123456"}}) == w1 {
		t.Fatal("EvictRemote left wopanSession cached")
	}
	if factory.pikpakSession(RemoteSpec{ID: "evict-me", Revision: 1, Driver: DriverPikPak, Config: map[string]string{"access_token": "a"}}) == p1 {
		t.Fatal("EvictRemote left pikpakSession cached")
	}
	if factory.wpsSession(RemoteSpec{ID: "evict-me", Revision: 1, Driver: DriverWPS, Config: map[string]string{"cookie": "wps_sid=valid-sid"}}) == wp1 {
		t.Fatal("EvictRemote left wpsSession cached")
	}
	if factory.huaweiDriveAuth(RemoteSpec{ID: "evict-me", Revision: 1, Driver: DriverHuaweiDrive, Config: map[string]string{"client_id": "c", "client_secret": "s"}}, OAuthToken{RefreshToken: "r"}, func(map[string]string) error { return nil }) == h1 {
		t.Fatal("EvictRemote left huaweiDriveAuth cached")
	}
}

func TestNewBaiduPanFsPropagatesSkipRefreshAndPacer(t *testing.T) {
	storage := NewSQLiteConfigStorage()
	storage.Install()
	prev := GetBaiduPanOpener()
	t.Cleanup(func() { RegisterBaiduPanOpener(prev) })

	var got BaiduPanOptions
	RegisterBaiduPanOpener(func(_ context.Context, opts BaiduPanOptions) (Backend, error) {
		got = opts
		return &noopTestBackend{driver: DriverBaiduPan}, nil
	})

	pacer := NewAdaptivePacer(4.5, 4)
	const section = "baidupan-skip-refresh-fs"
	if err := storage.setSection(section, map[string]string{
		"type":                    string(DriverBaiduPan),
		"access_token":            "tok",
		"refresh_token":           "ref",
		"skip_credential_refresh": "true",
	}, nil, rcloneOpeners{pacer: pacer}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { storage.DeleteSection(section) })

	if _, err := newBaiduPanFs(context.Background(), section, "", configmap.Simple{
		"access_token":            "tok",
		"refresh_token":           "ref",
		"skip_credential_refresh": "true",
	}); err != nil {
		t.Fatalf("newBaiduPanFs: %v", err)
	}
	if !got.SkipRefresh {
		t.Fatal("newBaiduPanFs did not propagate skip_credential_refresh -> SkipRefresh")
	}
	if got.Pacer != pacer {
		t.Fatalf("newBaiduPanFs pacer = %p, want %p", got.Pacer, pacer)
	}
}

func TestPikPakSessionPanicCancelPendingAndZeroExpiry(t *testing.T) {
	var failPersist atomic.Bool
	failPersist.Store(true)
	var saved []map[string]string
	session := NewPikPakSession(PikPakToken{
		OAuthToken: OAuthToken{AccessToken: "old", RefreshToken: "ref", Expiry: time.Now().Add(-time.Minute)},
	}, "0123456789abcdef0123456789abcdef", func(changes map[string]string) error {
		if failPersist.Load() {
			return errors.New("db busy")
		}
		saved = append(saved, cloneStringMap(changes))
		return nil
	})

	// 1. Panic must release refreshing flag and unblock waiter.
	waiterDone := make(chan struct{})
	started := make(chan struct{})
	go func() {
		defer close(waiterDone)
		<-started
		_, _ = session.AccessToken(context.Background(), "", false, func(context.Context, string) (PikPakToken, error) {
			return PikPakToken{OAuthToken: OAuthToken{AccessToken: "after-panic", RefreshToken: "ref2"}}, nil
		})
	}()
	func() {
		defer func() { _ = recover() }()
		_, _ = session.AccessToken(context.Background(), "", false, func(context.Context, string) (PikPakToken, error) {
			close(started)
			time.Sleep(20 * time.Millisecond)
			panic("boom")
		})
	}()
	select {
	case <-waiterDone:
	case <-time.After(2 * time.Second):
		t.Fatal("PikPakSession waiter deadlocked after refresh panic")
	}

	// 2. Failed persist was recorded in pendingPersist and retries even when token is valid.
	if _, err := session.AccessToken(context.Background(), "", false, nil); err == nil {
		t.Fatal("expected pendingPersist error while db busy")
	}
	failPersist.Store(false)
	tok, err := session.AccessToken(context.Background(), "", false, nil)
	if err != nil || tok != "after-panic" {
		t.Fatalf("AccessToken after persist recovery = (%q, %v)", tok, err)
	}
	if len(saved) != 1 {
		t.Fatalf("expected 1 persisted change, got %d", len(saved))
	}
	if exp, ok := saved[0]["token_expires_at"]; !ok || exp != "" {
		t.Fatalf("expected zero expiry to clear token_expires_at, got %q (ok=%v)", exp, ok)
	}

	// 3. Cancellation must not poison lastRefreshErr for a live waiter.
	s2 := NewPikPakSession(PikPakToken{
		OAuthToken: OAuthToken{AccessToken: "old", RefreshToken: "ref", Expiry: time.Now().Add(-time.Minute)},
	}, "", nil)
	cancelStarted := make(chan struct{})
	cancelCtx, cancel := context.WithCancel(context.Background())
	liveErrCh := make(chan error, 1)
	go func() {
		<-cancelStarted
		_, err := s2.AccessToken(context.Background(), "", false, func(context.Context, string) (PikPakToken, error) {
			return PikPakToken{OAuthToken: OAuthToken{AccessToken: "live-ok"}}, nil
		})
		liveErrCh <- err
	}()
	_, err = s2.AccessToken(cancelCtx, "", false, func(ctx context.Context, _ string) (PikPakToken, error) {
		close(cancelStarted)
		time.Sleep(20 * time.Millisecond)
		cancel()
		return PikPakToken{}, ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if liveErr := <-liveErrCh; liveErr != nil {
		t.Fatalf("live waiter was poisoned by canceled leader: %v", liveErr)
	}
}

func TestBaiduWopanWPSSessionFixes(t *testing.T) {
	// BaiduPanSession: pendingPersist retry + non-blocking Tokens().
	var failBaidu atomic.Bool
	failBaidu.Store(true)
	var baiduPersists int
	bs := NewBaiduPanSession(OAuthToken{AccessToken: "old", RefreshToken: "ref", Expiry: time.Now().Add(-time.Minute)}, func(OAuthToken) error {
		baiduPersists++
		if failBaidu.Load() {
			return errors.New("busy")
		}
		return nil
	})
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		_, _, err := bs.Refresh(context.Background(), "", func(context.Context, string) (OAuthToken, error) {
			close(refreshStarted)
			<-releaseRefresh
			return OAuthToken{AccessToken: "new", RefreshToken: "ref2", Expiry: time.Now().Add(time.Hour)}, nil
		})
		errCh <- err
	}()
	<-refreshStarted
	// Tokens() must return immediately while refresh HTTP call is blocked.
	if got := bs.Tokens(); got.AccessToken != "old" {
		t.Fatalf("Tokens() during refresh = %+v", got)
	}
	close(releaseRefresh)
	if err := <-errCh; err == nil {
		t.Fatal("expected persist error from BaiduPanSession.Refresh")
	}
	failBaidu.Store(false)
	tok, refreshed, err := bs.Refresh(context.Background(), "", nil)
	if err != nil || refreshed || tok.AccessToken != "new" || baiduPersists != 2 {
		t.Fatalf("BaiduPanSession retry = (%+v, %t, %v, persists=%d)", tok, refreshed, err, baiduPersists)
	}

	// WopanSession: zero expiry clears token_expires_at.
	var wopanSaved map[string]string
	ws := NewWopanSession(OAuthToken{AccessToken: "", RefreshToken: "ref"}, func(changes map[string]string) error {
		wopanSaved = cloneStringMap(changes)
		return nil
	})
	_, err = ws.AccessToken(context.Background(), "", func(context.Context, string) (OAuthToken, error) {
		return OAuthToken{AccessToken: "0123456789abcdef0123", RefreshToken: "ref2"}, nil
	})
	if err != nil {
		t.Fatalf("WopanSession.AccessToken: %v", err)
	}
	if exp, ok := wopanSaved["token_expires_at"]; !ok || exp != "" {
		t.Fatalf("WopanSession zero expiry = %q (ok=%v), want empty string", exp, ok)
	}

	// WPSSession: empty initial cookie must not produce leading "; ".
	var wpsCookie string
	wpss := NewWPSSession("", func(c string) error { wpsCookie = c; return nil })
	wpss.Rotate(0, []*http.Cookie{{Name: "wps_sid", Value: "abc123"}})
	if strings.HasPrefix(wpsCookie, ";") || wpsCookie != "wps_sid=abc123" {
		t.Fatalf("WPSSession.Rotate from empty cookie = %q, want %q", wpsCookie, "wps_sid=abc123")
	}
}

func TestAdaptersGuangYaPanPikPakSeafileXunlei(t *testing.T) {
	// GuangYaPan preserves proxy_url, insecure_skip_verify, and untrimmed client_secret.
	prevGY := GetGuangYaPanOpener()
	t.Cleanup(func() { RegisterGuangYaPanOpener(prevGY) })
	var gyOpts GuangYaPanOptions
	RegisterGuangYaPanOpener(func(_ context.Context, opts GuangYaPanOptions) (Backend, error) {
		gyOpts = opts
		return &noopTestBackend{driver: DriverGuangYaPan}, nil
	})
	if _, err := newGuangYaPanFs(context.Background(), "gy", "", configmap.Simple{
		"client_secret":        "  secret-with-spaces  ",
		"proxy_url":            "http://127.0.0.1:8080",
		"insecure_skip_verify": "true",
	}); err != nil {
		t.Fatal(err)
	}
	if gyOpts.ClientSecret != "  secret-with-spaces  " || gyOpts.ProxyURL != "http://127.0.0.1:8080" || !gyOpts.InsecureSkipVerify {
		t.Fatalf("unexpected guangyapan options: %+v", gyOpts)
	}

	// PikPak preserves proxy_url, insecure_skip_verify, and populates UserID.
	prevPP := GetPikPakOpener()
	t.Cleanup(func() { RegisterPikPakOpener(prevPP) })
	var ppOpts PikPakOptions
	RegisterPikPakOpener(func(_ context.Context, opts PikPakOptions) (Backend, error) {
		ppOpts = opts
		return &noopTestBackend{driver: DriverPikPak}, nil
	})
	if _, err := newPikPakFs(context.Background(), "pp", "", configmap.Simple{
		"access_token":         "tok",
		"user_id":              "uid-42",
		"proxy_url":            "http://127.0.0.1:8081",
		"insecure_skip_verify": "true",
	}); err != nil {
		t.Fatal(err)
	}
	if ppOpts.ProxyURL != "http://127.0.0.1:8081" || !ppOpts.InsecureSkipVerify || ppOpts.Session.Snapshot().UserID != "uid-42" {
		t.Fatalf("unexpected pikpak options: %+v (user_id=%q)", ppOpts, ppOpts.Session.Snapshot().UserID)
	}

	// Seafile preserves library_key whitespace.
	sfCfg, err := NormalizeSeafileConfig(map[string]string{
		"url":         "https://seafile.example.com",
		"user":        "u@example.com",
		"auth_token":  "tok",
		"library":     "lib",
		"library_key": "  pass phrase  ",
	})
	if err != nil || sfCfg["library_key"] != "  pass phrase  " {
		t.Fatalf("NormalizeSeafileConfig library_key = %q, err=%v", sfCfg["library_key"], err)
	}

	// Xunlei parses RFC3339Nano.
	exp, err := ParseXunleiTokenExpiry("2026-06-01T12:34:56.789123Z")
	if err != nil || exp.Nanosecond() != 789123000 {
		t.Fatalf("ParseXunleiTokenExpiry = (%v, %v)", exp, err)
	}
}

func TestDeltaClientsPerPageTokenAndTrimmedCursor(t *testing.T) {
	var odPage atomic.Int32
	var odSrv *httptest.Server
	odSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := odPage.Add(1)
		wantAuth := fmt.Sprintf("Bearer od-tok-%d", p)
		if r.Header.Get("Authorization") != wantAuth {
			t.Errorf("onedrive page %d got auth %q, want %q", p, r.Header.Get("Authorization"), wantAuth)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if p == 1 {
			_, _ = fmt.Fprintf(w, `{"value":[],"@odata.nextLink":%q}`, odSrv.URL+"/next")
			return
		}
		_, _ = io.WriteString(w, `{"value":[],"@odata.deltaLink":"https://done"}`)
	}))
	defer odSrv.Close()

	var odTok atomic.Int32
	od := NewOneDriveDeltaClient(OneDriveDeltaConfig{
		BaseURL:    odSrv.URL,
		HTTPClient: odSrv.Client(),
		TokenFunc:  func(context.Context) (string, error) { return fmt.Sprintf("od-tok-%d", odTok.Add(1)), nil },
	})
	defer od.Close()
	// Whitespace-only cursor must be treated as initial (non-incremental).
	if _, _, reset, err := od.DeltaList(context.Background(), "   "); err != nil || reset || odTok.Load() != 2 {
		t.Fatalf("onedrive DeltaList: reset=%t err=%v tokCalls=%d", reset, err, odTok.Load())
	}

	var gdPage atomic.Int32
	gdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := gdPage.Add(1)
		wantAuth := fmt.Sprintf("Bearer gd-tok-%d", p)
		if r.Header.Get("Authorization") != wantAuth {
			t.Errorf("gdrive page %d got auth %q, want %q", p, r.Header.Get("Authorization"), wantAuth)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if p == 1 {
			_, _ = io.WriteString(w, `{"nextPageToken":"p2","changes":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"newStartPageToken":"done","changes":[]}`)
	}))
	defer gdSrv.Close()

	var gdTok atomic.Int32
	gd := NewGDriveDeltaClient(GDriveDeltaConfig{
		BaseURL:    gdSrv.URL,
		HTTPClient: gdSrv.Client(),
		TokenFunc:  func(context.Context) (string, error) { return fmt.Sprintf("gd-tok-%d", gdTok.Add(1)), nil },
	})
	defer gd.Close()
	if _, next, reset, err := gd.DeltaList(context.Background(), "start"); err != nil || reset || next != "done" || gdTok.Load() != 2 {
		t.Fatalf("gdrive DeltaList: next=%q reset=%t err=%v tokCalls=%d", next, reset, err, gdTok.Load())
	}
}

func TestProviderFsRmdirFileAndMkdirCache(t *testing.T) {
	ctx := context.Background()
	mem := &noopTestBackend{
		driver: DriverPan123,
		files:  map[string]RemoteEntry{"file.txt": {RelPath: "file.txt", Name: "file.txt", IsDir: false}},
	}
	panFs, err := wrapBackendAsFs(ctx, DriverPan123, "pan", "", mem, hash.NewHashSet(hash.MD5))
	if err != nil {
		t.Fatal(err)
	}
	if err := panFs.Rmdir(ctx, "file.txt"); !errors.Is(err, fs.ErrorIsFile) {
		t.Fatalf("pan123 Rmdir(file) = %v, want fs.ErrorIsFile", err)
	}
	src := object.NewStaticObjectInfo("sub/a.txt", time.Now(), 1, true, nil, panFs)
	if _, err := panFs.Put(ctx, strings.NewReader("x"), src); err != nil {
		t.Fatal(err)
	}
	if mem.mkdirs != 0 {
		t.Fatalf("pan123 Put called Mkdir %d times, want 0", mem.mkdirs)
	}

	qmem := &noopTestBackend{driver: DriverQuark}
	qFs, err := wrapBackendAsFs(ctx, DriverQuark, "quark", "", qmem, hash.NewHashSet(hash.MD5))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sub/a.txt", "sub/b.txt"} {
		info := object.NewStaticObjectInfo(name, time.Now(), 1, true, nil, qFs)
		if _, err := qFs.Put(ctx, strings.NewReader("x"), info); err != nil {
			t.Fatal(err)
		}
	}
	if qmem.mkdirs != 1 {
		t.Fatalf("quark Put called Mkdir %d times for same parent dir, want 1", qmem.mkdirs)
	}
}

func TestCryptResumableLogicalSizeAndNoDoubleCount(t *testing.T) {
	oldMin := cryptUploadSpoolMinSize
	cryptUploadSpoolMinSize = 0
	t.Cleanup(func() { cryptUploadSpoolMinSize = oldMin })

	cipher := newTestCryptCipher(t)
	plain := bytes.Repeat([]byte("z"), 4096)
	dir := t.TempDir()
	spoolPath := filepath.Join(dir, "s.cipher")
	statePath := filepath.Join(dir, "s.json")
	fake := newFakeResumeRawFS(0)
	b := &RcloneBackend{
		driver:       DriverS3,
		cryptEnabled: true,
		cryptCipher:  cipher,
		rawFS:        fake,
	}
	entry, err := b.PutCryptResumable(context.Background(), "doc.bin", bytes.NewReader(plain), int64(len(plain)), time.Unix(1700000000, 0).UTC(), spoolPath, statePath)
	if err != nil {
		t.Fatalf("PutCryptResumable: %v", err)
	}
	if !entry.HasLogicalSize || entry.LogicalSize != int64(len(plain)) {
		t.Fatalf("LogicalSize = (%d, has=%t), want (%d, true)", entry.LogicalSize, entry.HasLogicalSize, len(plain))
	}

	// Verify cryptSpoolReader tracks pos without calling Seek on Read.
	f, err := os.Open(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r := newCryptSpoolReader(context.Background(), f, bytes.NewReader(plain), int64(len(plain)), cipher.EncryptedSize(int64(len(plain))))
	var buf [128]byte
	n, err := r.Read(buf[:])
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if r.pos != int64(n) {
		t.Fatalf("cryptSpoolReader.pos = %d, want %d", r.pos, n)
	}
}

func TestRcloneBackendWithConfigSingleAddConfig(t *testing.T) {
	b := NewRcloneBackend(DriverDropbox, nil, false, false, "http://127.0.0.1:7890", true, 2, nil, nil)
	b.httpPaced = true
	b.rebuildTransportWrapper()
	ctx := b.withConfig(context.Background())
	ci := fs.GetConfig(ctx)
	if ci.HTTPProxy != "http://127.0.0.1:7890" || !ci.InsecureSkipVerify || ci.HTTPTransportWrapper == nil {
		t.Fatalf("withConfig missing settings: proxy=%q insecure=%t wrapper=%t", ci.HTTPProxy, ci.InsecureSkipVerify, ci.HTTPTransportWrapper != nil)
	}
}

func TestNutstoreMoveIfUnchangedAndHelpers(t *testing.T) {
	if !isDAVStatus2xx("HTTP/1.1 200 OK") || !isDAVStatus2xx("HTTP/1.1 207 Multi-Status") || isDAVStatus2xx("HTTP/1.1 404 Not Found") {
		t.Fatal("isDAVStatus2xx returned wrong classification")
	}
	if !containsEncodedSlash("/a%2fb") || !containsEncodedSlash("/a%2Fb") || containsEncodedSlash("/a%20b") {
		t.Fatal("containsEncodedSlash returned wrong classification")
	}
	var moveCalled atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav/a.txt</D:href><D:propstat><D:prop><D:getcontentlength>3</D:getcontentlength><D:getetag>"v2"</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
		case "MOVE":
			moveCalled.Store(true)
			if r.Header.Get("If-Match") != `"v2"` || r.Header.Get("Overwrite") != "F" {
				t.Errorf("unexpected MOVE headers: %v", r.Header)
			}
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()
	_, _, endpoint, err := parseNutstoreConfig(map[string]string{"url": srv.URL + "/dav/", "user": "u", "pass": "p"})
	if err != nil {
		t.Fatal(err)
	}
	nb := &nutstoreBackend{endpoint: endpoint, user: "u", pass: "p", client: srv.Client(), pacer: NewAdaptivePacer(0, 0), release: func() {}}
	if err := nb.MoveIfUnchanged(context.Background(), "a.txt", "b.txt", RemoteEntry{Size: 3, ETag: `"v1"`}); !errors.Is(err, ErrRemoteChanged) || moveCalled.Load() {
		t.Fatalf("stale MoveIfUnchanged = %v (moveCalled=%t)", err, moveCalled.Load())
	}
	if err := nb.MoveIfUnchanged(context.Background(), "a.txt", "b.txt", RemoteEntry{Size: 3, ETag: `"v2"`}); err != nil || !moveCalled.Load() {
		t.Fatalf("fresh MoveIfUnchanged = %v (moveCalled=%t)", err, moveCalled.Load())
	}
}

func TestHuaweiDriveCacheEmptyCheckAndZeroBytePut(t *testing.T) {
	var resolveCalls, deleteListPageSizeOne, emptyCreateCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/files":
			q := r.URL.Query().Get("queryParam")
			if strings.Contains(q, "fileName = 'dir'") {
				resolveCalls.Add(1)
				_, _ = io.WriteString(w, `{"files":[{"id":"dir-1","fileName":"dir","mimeType":"application/vnd.huawei-apps.folder","parentFolder":["root"]}]}`)
				return
			}
			if r.URL.Query().Get("pageSize") == "1" {
				deleteListPageSizeOne.Add(1)
				_, _ = io.WriteString(w, `{"files":[]}`)
				return
			}
			_, _ = io.WriteString(w, `{"files":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/files":
			var body huaweiWriteMetadata
			_ = json.NewDecoder(r.Body).Decode(&body)
			emptyCreateCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"id":"file-0","fileName":%q,"mimeType":"text/plain","parentFolder":["dir-1"],"size":0}`, body.Name)
		case r.Method == http.MethodPatch && r.URL.Path == "/files/dir-1":
			_, _ = io.WriteString(w, `{"id":"dir-1","fileName":"dir","mimeType":"application/vnd.huawei-apps.folder","parentFolder":["root"],"recycled":true}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	b := &huaweiDriveBackend{
		endpoints: huaweiDriveEndpoints{api: srv.URL, upload: srv.URL, token: srv.URL},
		http:      srv.Client(),
		auth:      &huaweiDriveCredentials{gate: make(chan struct{}, 1), token: OAuthToken{AccessToken: "tok", Expiry: time.Now().Add(time.Hour)}},
		pacer:     NewAdaptivePacer(0, 0),
		rootID:    huaweiDriveRoot,
	}
	if _, err := b.List(context.Background(), "dir"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.List(context.Background(), "dir"); err != nil {
		t.Fatal(err)
	}
	if resolveCalls.Load() != 1 {
		t.Fatalf("dir resolve calls = %d, want 1 (cached)", resolveCalls.Load())
	}
	if _, err := b.List(WithFreshMetadata(context.Background()), "dir"); err != nil {
		t.Fatal(err)
	}
	if resolveCalls.Load() != 2 {
		t.Fatalf("fresh dir resolve calls = %d, want 2 (cache bypassed)", resolveCalls.Load())
	}
	if _, err := b.Put(context.Background(), "dir/empty.txt", strings.NewReader(""), 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	if emptyCreateCalls.Load() != 1 {
		t.Fatalf("0-byte Put did not use Files:create fast path (calls=%d)", emptyCreateCalls.Load())
	}
	if err := b.Delete(context.Background(), "dir"); err != nil {
		t.Fatal(err)
	}
	if deleteListPageSizeOne.Load() != 1 {
		t.Fatalf("delete empty-dir check did not use pageSize=1")
	}
}
