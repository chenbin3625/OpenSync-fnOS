package provider_test

import (
	"bytes"
	"context"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func openTPSWebDAVFS(t *testing.T, factory *provider.Factory, id string, cfgs ...map[string]string) *provider.RcloneBackend {
	t.Helper()
	spec := provider.RemoteSpec{
		ID:       id,
		Driver:   provider.DriverWebDAV,
		ProxyURL: "direct",
		Config: map[string]string{
			"url":    cfgs[0]["url"],
			"user":   "tps-user",
			"pass":   "tps-pass",
			"vendor": "other",
		},
	}
	if len(cfgs) > 1 {
		spec.CryptEnabled = true
		spec.CryptConfig = cfgs[1]
	}
	opened, err := factory.Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Factory.Open %s: %v", id, err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	rclone := opened.(*provider.RcloneBackend)
	return provider.NewRcloneBackend(
		provider.DriverWebDAV,
		rclone.FS(),
		spec.CryptEnabled,
		false,
		"",
		false,
		1,
		nil,
		nil,
	)
}

func assertPacedPair(t *testing.T, reqs []memWebDAVRequest, minGap time.Duration) {
	t.Helper()
	var propfindAt, getAt time.Time
	for _, req := range reqs {
		switch req.Method {
		case "PROPFIND":
			if propfindAt.IsZero() {
				propfindAt = req.At
			}
		case "GET":
			getAt = req.At
		}
	}
	if propfindAt.IsZero() || getAt.IsZero() {
		t.Fatalf("expected PROPFIND and GET requests, got %+v", reqs)
	}
	if gap := getAt.Sub(propfindAt); gap < minGap {
		t.Fatalf("PROPFIND->GET gap = %s, want >= %s (requests: %+v)", gap, minGap, reqs)
	}
}

func TestWebDAVConnectionTPSPacesOpenRequests(t *testing.T) {
	ctx := context.Background()
	const minGap = 900 * time.Millisecond
	dav := newMemWebDAVServer("tps-user", "tps-pass", time.Now())
	defer dav.Close()

	payload := []byte(strings.Repeat("tps-payload-", 128))
	dav.mu.Lock()
	dav.nodes["file.bin"] = &memWebDAVNode{data: append([]byte(nil), payload...), modTime: time.Now().UTC().Truncate(time.Second)}
	dav.mu.Unlock()

	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	be := openTPSWebDAVFS(t, factory, "tps-plain", map[string]string{"url": dav.URL()})

	dav.takeRequests()
	rc, err := be.Open(ctx, "file.bin", 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("Open content mismatch: err=%v got=%d bytes", err, len(got))
	}
	assertPacedPair(t, dav.takeRequests(), minGap)

	// The same connection must keep pacing after the read: a fresh operation
	// reusing the backend limiter has to wait for the token consumed by GET.
	start := time.Now()
	if _, err := be.List(ctx, ""); err != nil {
		t.Fatalf("List after Open: %v", err)
	}
	if elapsed := time.Since(start); elapsed < minGap {
		t.Fatalf("next operation started after %s, want >= %s from the shared connection limiter", elapsed, minGap)
	}
}

func TestWebDAVConnectionTPSDoesNotCrossTalk(t *testing.T) {
	ctx := context.Background()
	dav := newMemWebDAVServer("tps-user", "tps-pass", time.Now())
	defer dav.Close()

	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	first := openTPSWebDAVFS(t, factory, "tps-first", map[string]string{"url": dav.URL()})
	second := openTPSWebDAVFS(t, factory, "tps-second", map[string]string{"url": dav.URL()})

	dav.takeRequests()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, be := range []*provider.RcloneBackend{first, second} {
		wg.Add(1)
		go func(be *provider.RcloneBackend) {
			defer wg.Done()
			<-start
			if _, err := be.List(ctx, ""); err != nil {
				t.Errorf("List: %v", err)
			}
		}(be)
	}
	close(start)
	wg.Wait()

	reqs := dav.takeRequests()
	var times []time.Time
	for _, req := range reqs {
		if req.Method == "PROPFIND" {
			times = append(times, req.At)
		}
	}
	if len(times) < 2 {
		t.Fatalf("expected two PROPFIND requests, got %+v", reqs)
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	if spread := times[1].Sub(times[0]); spread > 300*time.Millisecond {
		t.Fatalf("independent connections were serialized by a shared limiter: spread=%s", spread)
	}
}

func TestWebDAVCryptConnectionTPSPacesOpenRequests(t *testing.T) {
	ctx := context.Background()
	const minGap = 900 * time.Millisecond
	dav := newMemWebDAVServer("tps-user", "tps-pass", time.Now())
	defer dav.Close()

	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	be := openTPSWebDAVFS(t, factory, "tps-crypt",
		map[string]string{"url": dav.URL()},
		map[string]string{"password": "tps-crypt-password"},
	)

	payload := []byte(strings.Repeat("crypt-payload-", 256))
	if _, err := be.Put(ctx, "secret.bin", bytes.NewReader(payload), int64(len(payload)), time.Now()); err != nil {
		t.Fatalf("crypt Put: %v", err)
	}

	dav.takeRequests()
	rc, err := be.Open(ctx, "secret.bin", 0)
	if err != nil {
		t.Fatalf("crypt Open: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("crypt Open content mismatch: err=%v got=%d bytes", err, len(got))
	}
	assertPacedPair(t, dav.takeRequests(), minGap)
}
