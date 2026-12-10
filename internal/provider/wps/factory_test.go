package wps

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func wpsTestSpec(t *testing.T, endpoint string) provider.RemoteSpec {
	t.Helper()
	return provider.RemoteSpec{
		ID: t.Name(), Revision: 1, Driver: provider.DriverWPS, ProxyURL: "direct", RateLimitQPS: 1000,
		Config: map[string]string{
			"cookie": "wps_sid=good; csrf=old; keep=fixture", "login_base_url": endpoint,
			"personal_base_url": endpoint, "business_base_url": endpoint,
		},
		CryptConfig: map[string]string{"password": "wps crypt fixture password", "filename_encryption": "standard"},
	}
}

func TestWPSFactoryFileOperations(t *testing.T) {
	for _, mode := range []string{"direct", "crypt"} {
		t.Run(mode, func(t *testing.T) {
			mock, server := newMockWPS(t)
			factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
			factory.SetWPSOpener(func(_ context.Context, opts provider.WPSOptions) (provider.Backend, error) {
				return NewClient(opts)
			})
			spec := wpsTestSpec(t, server.URL)
			spec.CryptEnabled = mode == "crypt"
			spec.RemoteRoot = "我的云文档"
			ctx := t.Context()
			backend, err := factory.Open(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			const dir = "audit"
			const original = "audit/fixture.txt"
			const renamed = "audit/renamed.txt"
			data := []byte("WPS file round trip")
			if _, err := backend.Mkdir(ctx, dir); err != nil {
				t.Fatal(err)
			}
			if _, err := backend.Put(ctx, original, bytes.NewReader(data), int64(len(data)), time.Now()); err != nil {
				t.Fatal(err)
			}
			mock.mu.Lock()
			rawFile := mock.files[len(mock.files)-1]
			mock.mu.Unlock()
			if spec.CryptEnabled && (rawFile.Name == "fixture.txt" || bytes.Contains(rawFile.Data, data)) {
				t.Fatalf("crypt exposed plaintext filename or content")
			}
			if err := backend.Move(ctx, original, renamed); err != nil {
				t.Fatal(err)
			}
			entries, err := backend.List(ctx, dir)
			if err != nil || len(entries) != 1 || entries[0].Name != "renamed.txt" {
				t.Fatalf("List: %+v, %v", entries, err)
			}
			entry, err := backend.Stat(ctx, renamed)
			if err != nil || entry.Size != int64(len(rawFile.Data)) {
				t.Fatalf("Stat: %+v, %v", entry, err)
			}
			body, err := backend.Open(ctx, renamed, 2)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(body)
			body.Close()
			if err != nil || !bytes.Equal(got, data[2:]) {
				t.Fatalf("Open with offset: %q, %v", got, err)
			}
			for _, target := range []string{renamed, dir} {
				if err := backend.Delete(ctx, target); err != nil {
					t.Fatal(err)
				}
				if _, err := backend.Stat(ctx, target); !errors.Is(err, provider.ErrNotFound) {
					t.Fatalf("Stat after Delete: %v", err)
				}
			}
		})
	}
}

func TestWPSFactorySharesCookieRotation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	slowRequest := make(chan struct{})
	releaseSlow := make(chan struct{})
	const initial = "wps_sid=good; csrf=old; keep=fixture"
	const rotated = "wps_sid=rotated; csrf=new; keep=fixture"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie := r.Header.Get("Cookie")
		switch r.URL.Path {
		case "/slow":
			close(slowRequest)
			select {
			case <-releaseSlow:
			case <-r.Context().Done():
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "wps_sid", Value: "stale"})
		case "/rotate":
			if cookie != initial {
				t.Errorf("rotate sent Cookie %q", cookie)
			}
			http.SetCookie(w, &http.Cookie{Name: "wps_sid", Value: "rotated"})
			http.SetCookie(w, &http.Cookie{Name: "csrf", Value: "new"})
		case "/check":
			if cookie != rotated {
				t.Errorf("peer sent Cookie %q", cookie)
			}
			http.SetCookie(w, &http.Cookie{Name: "wps_sid", MaxAge: -1})
			http.SetCookie(w, &http.Cookie{Name: "csrf", MaxAge: -1})
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	var writes []string
	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, func(_ string, rev int64, expected, updated map[string]string) error {
		if rev != 1 || expected["cookie"] != initial {
			t.Errorf("persist called with revision %d, Cookie %q", rev, expected["cookie"])
		}
		writes = append(writes, updated["cookie"])
		if len(writes) == 1 {
			return errors.New("temporary write failure")
		}
		return nil
	})
	var clients []*Client
	factory.SetWPSOpener(func(_ context.Context, opts provider.WPSOptions) (provider.Backend, error) {
		client, err := NewClient(opts)
		clients = append(clients, client)
		return client, err
	})
	spec := wpsTestSpec(t, server.URL)
	for _, crypt := range []bool{false, true} {
		spec.CryptEnabled = crypt
		backend, err := factory.Open(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		defer backend.Close()
	}
	direct, crypt := clients[0], clients[1]
	if direct.Pacer() != crypt.Pacer() || direct.Pacer() != factory.PacerFor(spec.ID) {
		t.Fatal("direct and crypt clients use different pacers")
	}
	done := make(chan error, 1)
	go func() { done <- direct.doJSON(ctx, http.MethodGet, server.URL+"/slow", nil, nil) }()
	select {
	case <-slowRequest:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := crypt.doJSON(ctx, http.MethodGet, server.URL+"/rotate", nil, nil); err != nil {
		t.Fatal(err)
	}
	close(releaseSlow)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, client := range clients {
		if err := client.doJSON(ctx, http.MethodGet, server.URL+"/check", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(writes) != 2 || writes[0] != rotated || writes[1] != rotated {
		t.Fatalf("persistence writes = %q", writes)
	}
}

func TestWPSFactoryPresignedRateLimit(t *testing.T) {
	for _, transfer := range []string{"upload", "download"} {
		t.Run(transfer, func(t *testing.T) {
			mock, _ := newMockWPS(t)
			var limit atomic.Bool
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if limit.Load() && (strings.HasPrefix(r.URL.Path, "/dl/") || strings.HasPrefix(r.URL.Path, "/upload/")) {
					if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
						t.Error("credentials on presigned request")
					}
					w.Header().Set("Retry-After", "3")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				mock.ServeHTTP(w, r)
			}))
			defer server.Close()
			factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
			factory.SetWPSOpener(func(_ context.Context, opts provider.WPSOptions) (provider.Backend, error) {
				return NewClient(opts)
			})
			spec := wpsTestSpec(t, server.URL)
			spec.RemoteRoot = "我的云文档"
			spec.CryptEnabled = true
			ctx := t.Context()
			backend, err := factory.Open(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			const target = "limited.txt"
			if transfer == "download" {
				if _, err := backend.Put(ctx, target, strings.NewReader("test"), 4, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			limit.Store(true)
			if transfer == "upload" {
				_, err = backend.Put(ctx, target, strings.NewReader("test"), 4, time.Now())
			} else {
				var body io.ReadCloser
				body, err = backend.Open(ctx, target, 0)
				if body != nil {
					body.Close()
				}
			}
			var limited *provider.RateLimitError
			if !errors.As(err, &limited) || limited.RetryAfter != 3*time.Second {
				t.Fatalf("presigned %s: %v", transfer, err)
			}
			pacer := factory.PacerFor(spec.ID)
			if pacer.CurrentQPS() != 500 || pacer.CooldownRemaining() <= 0 {
				t.Fatalf("429 updated shared pacer, QPS %g, cooldown %s", pacer.CurrentQPS(), pacer.CooldownRemaining())
			}
			if pacer.RecordRateLimit(err) != err || pacer.CurrentQPS() != 500 {
				t.Fatalf("repeated 429 feedback reduced QPS to %g", pacer.CurrentQPS())
			}
			spec.CryptEnabled = false
			direct, err := factory.Open(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			defer direct.Close()
			before := requests.Load()
			limitedCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
			defer cancel()
			if _, err := direct.List(limitedCtx, ""); !errors.Is(err, context.DeadlineExceeded) || requests.Load() != before {
				t.Fatalf("direct request during cooldown: %v, requests %d -> %d", err, before, requests.Load())
			}
		})
	}
}
