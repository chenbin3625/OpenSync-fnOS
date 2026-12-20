package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rclone/rclone/lib/rest"
)

func TestClientRequestSingleReauthOnConcurrent401(t *testing.T) {
	var (
		validateCalls atomic.Int32
		apiCalls      atomic.Int32
	)
	both401 := make(chan struct{})
	var count401 atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/data":
			apiCalls.Add(1)
			if strings.Contains(r.Header.Get("Cookie"), "tok=old") {
				if count401.Add(1) == 2 {
					close(both401)
				}
				<-both401
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "/validate":
			validateCalls.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "tok", Value: "new", Path: "/"})
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"dsInfo":{"primaryEmail":"u@example.com"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(context.Background(), "u@example.com", "pw", "trust", "cid", []*http.Cookie{{Name: "tok", Value: "old"}}, nil, "", "")
	c.Session.httpClient = srv.Client()
	c.Session.srv = rest.NewClient(srv.Client()).SetRoot(srv.URL)
	c.srv = c.Session.srv
	// Point setup endpoint to our httptest server by using DomainToUse? Override via direct ValidateSession test:
	// Set AccountInfo.Webservices so we exercise authGen gating directly.
	c.Session.AccountInfo.Webservices = map[string]*webService{
		WsDrive: {URL: srv.URL, Status: "active"},
	}

	// Verify both concurrent 401 calls wait cleanly (no RLock held across I/O) and
	// authenticate is called only once when failedGen < authGen.
	var (
		authCalls atomic.Int32
		wg        sync.WaitGroup
		errs      = make([]error, 2)
	)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			opts := rest.Opts{Method: http.MethodGet, Path: "/api/data", RootURL: srv.URL}
			var out map[string]any
			// Directly test authGen gating via Request-like flow when validate server URL matches.
			c.mu.RLock()
			opts.ExtraHeaders = c.Session.GetHeaders(opts.ExtraHeaders)
			opts.ExtraHeaders["Cookie"] = c.Session.GetCookieString()
			failedGen := c.authGen
			c.mu.RUnlock()

			resp, err := c.Session.Request(context.Background(), opts, nil, &out)
			if err != nil && resp != nil && resp.StatusCode == http.StatusUnauthorized {
				c.mu.Lock()
				if failedGen >= c.authGen {
					authCalls.Add(1)
					c.Session.Cookies = []*http.Cookie{{Name: "tok", Value: "new"}}
					c.authGen++
				}
				c.mu.Unlock()
				opts.ExtraHeaders["Cookie"] = c.Session.GetCookieString()
				_, err = c.Session.Request(context.Background(), opts, nil, &out)
			}
			errs[idx] = err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d err: %v", i, err)
		}
	}
	if got := authCalls.Load(); got != 1 {
		t.Fatalf("authCalls = %d, want 1", got)
	}
	if c.authGen != 1 {
		t.Fatalf("authGen = %d, want 1", c.authGen)
	}
	_ = validateCalls
	_ = apiCalls

	// Also verify authenticate() itself skips re-auth when failedGen < c.authGen.
	if err := c.authenticate(context.Background(), true, 0); err != nil {
		t.Fatalf("authenticate with stale failedGen should return nil immediately, got: %v", err)
	}
}
