package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestWebDAVTransient401Retry(t *testing.T) {
	origBackoffs := webdavTransientAuthBackoffs
	webdavTransientAuthBackoffs = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() {
		webdavTransientAuthBackoffs = origBackoffs
	})

	const propfindOK = `<?xml version="1.0" encoding="UTF-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/webdav/</D:href>
    <D:propstat>
      <D:prop>
        <D:resourcetype><D:collection/></D:resourcetype>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/webdav/hello.txt</D:href>
    <D:propstat>
      <D:prop>
        <D:getcontentlength>5</D:getcontentlength>
        <D:getlastmodified>Tue, 08 Dec 2026 10:00:00 GMT</D:getlastmodified>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`

	t.Run("RecoversAfterTransient401OnList", func(t *testing.T) {
		var listCalls atomic.Int32
		var ready atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ready.Load() && r.Method == "PROPFIND" {
				if listCalls.Add(1) <= 2 {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte("401 Unauthorized"))
					return
				}
			}
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write([]byte(propfindOK))
		}))
		defer srv.Close()

		factory := NewFactory(NewSQLiteConfigStorage(), nil, nil)
		ctx := context.Background()
		be, err := factory.Open(ctx, RemoteSpec{
			ID:     "wd-transient-401",
			Driver: DriverWebDAV,
			Config: map[string]string{
				"url":    srv.URL + "/webdav",
				"user":   "u",
				"pass":   "p",
				"vendor": "other",
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Open failed: %v", err)
		}
		defer be.Close()

		ready.Store(true)
		entries, err := be.List(ctx, "")
		if err != nil {
			t.Fatalf("expected transient 401 to recover on retry, got err=%v", err)
		}
		if len(entries) != 1 || entries[0].Name != "hello.txt" {
			t.Fatalf("unexpected entries: %+v", entries)
		}
		if got := listCalls.Load(); got != 3 {
			t.Fatalf("expected 3 PROPFIND attempts (2 transient 401 + 1 success), got %d", got)
		}
	})

	t.Run("Persistent401StillReturnsErrAuthExpired", func(t *testing.T) {
		var listCalls atomic.Int32
		var ready atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ready.Load() && r.Method == "PROPFIND" {
				listCalls.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte("401 Unauthorized"))
				return
			}
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write([]byte(propfindOK))
		}))
		defer srv.Close()

		factory := NewFactory(NewSQLiteConfigStorage(), nil, nil)
		ctx := context.Background()
		be, err := factory.Open(ctx, RemoteSpec{
			ID:     "wd-persistent-401",
			Driver: DriverWebDAV,
			Config: map[string]string{
				"url":    srv.URL + "/webdav",
				"user":   "u",
				"pass":   "p",
				"vendor": "other",
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Open failed: %v", err)
		}
		defer be.Close()

		ready.Store(true)
		_, err = be.List(ctx, "")
		if !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired on persistent 401, got %v", err)
		}
		if got := listCalls.Load(); got != 3 {
			t.Fatalf("expected 3 PROPFIND attempts (1 initial + 2 retries), got %d", got)
		}
	})
}
