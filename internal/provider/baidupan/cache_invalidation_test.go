package baidupan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestListInFlightCannotRepopulateInvalidatedDirectory(t *testing.T) {
	for _, mode := range []string{"normal", "fresh"} {
		t.Run(mode, func(t *testing.T) {
			start, release := make(chan struct{}), make(chan struct{})
			var n atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("method") == "list" && n.Add(1) == 1 {
					close(start)
					<-release
					json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": []any{map[string]any{"fs_id": 23, "path": "/OpenSync/old", "server_filename": "old", "size": 5}}})
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": []any{}})
			}))
			defer s.Close()
			c, err := NewClient(provider.BaiduPanOptions{AccessToken: "tok", RootPath: "/OpenSync", APIBaseURL: s.URL})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			ctx := context.Background()
			d := make(chan error, 1)
			listCtx := ctx
			if mode == "fresh" {
				listCtx = provider.WithFreshMetadata(ctx)
			}
			go func() { _, e := c.List(listCtx, "/"); d <- e }()
			<-start
			e := c.Delete(ctx, "old")
			close(release)
			if e != nil {
				t.Fatal(e)
			}
			if e := <-d; e != nil {
				t.Fatal(e)
			}
			if got, e := c.Stat(ctx, "old"); !errors.Is(e, provider.ErrNotFound) {
				t.Errorf("stat returned deleted file %s, list calls=%d", got.Name, n.Load())
			}
		})
	}
}

func TestLostResponseDeleteInvalidatesCacheAndInFlight(t *testing.T) {
	start, release := make(chan struct{}), make(chan struct{})
	var listCalls atomic.Int32
	var deleted atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("method") {
		case "list":
			if listCalls.Add(1) == 1 {
				close(start)
				<-release
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errno": 0,
					"list":  []any{map[string]any{"fs_id": 23, "path": "/OpenSync/old", "server_filename": "old", "size": 5}},
				})
				return
			}
			if deleted.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": []any{}})
				return
			}
		case "filemanager":
			deleted.Store(true)
			hj, ok := w.(http.Hijacker)
			if ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer s.Close()

	c, err := NewClient(provider.BaiduPanOptions{AccessToken: "tok", RootPath: "/OpenSync", APIBaseURL: s.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	done := make(chan error, 1)
	go func() { _, e := c.List(ctx, "/"); done <- e }()
	<-start
	if err := c.Delete(ctx, "old"); err == nil {
		t.Fatal("expected transport error on dropped delete response")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := c.Stat(ctx, "old"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("Stat after lost-response Delete = %v, want ErrNotFound", err)
	}
}

func TestFreshNotFoundEvictsStaleDirectoryCache(t *testing.T) {
	var exists atomic.Bool
	exists.Store(true)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("dir") == "/OpenSync/sub" {
			if exists.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errno": 0,
					"list":  []any{map[string]any{"fs_id": 1, "path": "/OpenSync/sub/a.txt", "server_filename": "a.txt", "size": 3}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": -9})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": []any{}})
	}))
	defer s.Close()

	c, err := NewClient(provider.BaiduPanOptions{AccessToken: "tok", RootPath: "/OpenSync", APIBaseURL: s.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	if entries, err := c.List(ctx, "sub"); err != nil || len(entries) != 1 {
		t.Fatalf("initial List(sub) = %v, %v", entries, err)
	}
	exists.Store(false)
	if _, err := c.List(provider.WithFreshMetadata(ctx), "sub"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("fresh List(sub) = %v, want ErrNotFound", err)
	}
	if _, err := c.List(ctx, "sub"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("subsequent cached List(sub) = %v, want ErrNotFound", err)
	}
}

func TestNestedPutInvalidatesAncestorDirectories(t *testing.T) {
	var mu sync.Mutex
	created := false
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Query().Get("method")
		mu.Lock()
		isCreated := created
		mu.Unlock()
		switch method {
		case "list":
			dir := r.URL.Query().Get("dir")
			if dir == "/OpenSync" && isCreated {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errno": 0,
					"list":  []any{map[string]any{"fs_id": 10, "path": "/OpenSync/a", "server_filename": "a", "isdir": 1}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": []any{}})
		case "precreate":
			mu.Lock()
			created = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":       0,
				"return_type": 2,
				"info":        map[string]any{"fs_id": 99, "path": "/OpenSync/a/b/c.txt", "server_filename": "c.txt", "size": 5},
			})
		}
	}))
	defer s.Close()

	c, err := NewClient(provider.BaiduPanOptions{AccessToken: "tok", RootPath: "/OpenSync", APIBaseURL: s.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	if entries, err := c.List(ctx, "/"); err != nil || len(entries) != 0 {
		t.Fatalf("initial List(/) = %v, %v", entries, err)
	}
	if _, err := c.Put(ctx, "a/b/c.txt", bytes.NewReader([]byte("hello")), 5, time.Now()); err != nil {
		t.Fatal(err)
	}
	entries, err := c.List(ctx, "/")
	if err != nil || len(entries) != 1 || entries[0].Name != "a" {
		t.Fatalf("List(/) after nested Put = %+v, %v", entries, err)
	}
}

func TestBaiduPanAuditFixes(t *testing.T) {
	// 1. Singleflight fetch context detachment.
	started := make(chan struct{})
	release := make(chan struct{})
	var listCalls atomic.Int32
	var sliceAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("method") {
		case "list":
			listCalls.Add(1)
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno": 0,
				"list":  []any{map[string]any{"fs_id": 1, "path": "/OpenSync/ok.txt", "server_filename": "ok.txt", "size": 2}},
			})
		case "precreate":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":       0,
				"return_type": 1,
				"uploadid":    "up-1",
				"block_list":  []int{0},
			})
		case "upload":
			if sliceAttempts.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"md5": "abc"})
		case "create":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":           0,
				"fs_id":           7,
				"server_filename": "retry.bin",
				"path":            "/OpenSync/retry.bin",
				"size":            5,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pacer := provider.NewAdaptivePacer(1000, 1)
	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken:       "tok",
		RootPath:          "/OpenSync",
		APIBaseURL:        srv.URL,
		UploadBaseURL:     srv.URL,
		HTTPClient:        srv.Client(),
		Pacer:             pacer,
		UploadConcurrency: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.ownsHTTP {
		t.Fatal("ownsHTTP should be false for caller-provided HTTPClient")
	}
	if c.streamClient.Transport != c.httpClient.Transport {
		t.Fatal("streamClient should share transport with httpClient")
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := c.List(ctx1, "/")
		err1Ch <- err
	}()
	<-started

	var (
		got2 []provider.RemoteEntry
		err2 error
		wg   sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		got2, err2 = c.List(context.Background(), "/")
	}()
	time.Sleep(20 * time.Millisecond)
	cancel1()
	close(release)
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller got %v, want context.Canceled", err)
	}
	wg.Wait()
	if err2 != nil || len(got2) != 1 || got2[0].Name != "ok.txt" {
		t.Fatalf("peer waiter failed: err=%v entries=%+v", err2, got2)
	}
	if listCalls.Load() != 1 {
		t.Fatalf("expected 1 singleflight list call, got %d", listCalls.Load())
	}

	// 2. dirCache bound enforcement.
	for i := 0; i < maxCacheDirs+40; i++ {
		c.cache.mu.Lock()
		c.cache.setDirLocked("/OpenSync/d"+string(rune('a'+(i%26)))+time.Now().Format("150405.000000000")+string(rune(i)), nil)
		c.cache.mu.Unlock()
	}
	if len(c.cache.dirs) > maxCacheDirs {
		t.Fatalf("dirCache grew to %d, want <= %d", len(c.cache.dirs), maxCacheDirs)
	}

	// 3. uploadSingleSlice retries transient 5xx and uses transfer slot.
	if _, err := c.Put(context.Background(), "retry.bin", bytes.NewReader([]byte("hello")), 5, time.Now()); err != nil {
		t.Fatalf("Put with transient 500 slice retry failed: %v", err)
	}
	if sliceAttempts.Load() != 2 {
		t.Fatalf("expected 2 slice upload attempts, got %d", sliceAttempts.Load())
	}
}
