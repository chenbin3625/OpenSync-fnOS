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
