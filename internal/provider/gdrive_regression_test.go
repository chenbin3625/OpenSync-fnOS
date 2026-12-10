package provider_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/rclone/rclone/backend/drive"
	"github.com/rclone/rclone/fs/config/configmap"
)

// Route Google's fixed HTTPS endpoints to the local fixture without external DNS or connections.
func newGDriveTestProxy(t *testing.T, handler http.HandlerFunc) (originURL, proxyURL string) {
	t.Helper()
	origin := httptest.NewTLSServer(handler)
	t.Cleanup(origin.Close)
	address := origin.Listener.Addr().String()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || (r.Host != "www.googleapis.com:443" && r.Host != address) {
			t.Errorf("unexpected Drive fixture destination %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		upstream, err := net.DialTimeout("tcp", address, time.Second)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		if err := buf.Flush(); err != nil {
			return
		}
		go func() {
			_, _ = io.Copy(upstream, buf)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(conn, upstream)
	}))
	t.Cleanup(proxy.Close)
	return origin.URL, proxy.URL
}

func TestFactoryGDriveSharedDriveRefreshAndHTTPPacing(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	var refreshes, listPages atomic.Int32
	originURL, proxyURL := newGDriveTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			refreshes.Add(1)
			wantID, wantSecret, _ := drive.OAuthClientCredentials(configmap.Simple{})
			if err := r.ParseForm(); err != nil || r.Form.Get("grant_type") != "refresh_token" ||
				r.Form.Get("client_id") != wantID || r.Form.Get("client_secret") != wantSecret || r.Form.Get("refresh_token") != "rclone-fixture-refresh" {
				t.Error("refresh request did not use rclone's default OAuth credentials")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"refreshed","token_type":"Bearer","expires_in":3600}`)
			return
		}
		q := r.URL.Query()
		if r.Header.Get("Authorization") != "Bearer refreshed" || q.Get("driveId") != "shared-fixture" || q.Get("supportsAllDrives") != "true" {
			t.Errorf("unexpected shared Drive request: %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/drive/v3/changes/startPageToken":
			_, _ = io.WriteString(w, `{"startPageToken":"100"}`)
		case "/drive/v3/changes":
			if q.Get("includeItemsFromAllDrives") != "true" {
				t.Error("Changes did not request shared Drive items")
			}
			_, _ = io.WriteString(w, `{"newStartPageToken":"101","changes":[{"changeType":"drive","driveId":"shared-fixture","removed":true}]}`)
		case "/drive/v3/files":
			if q.Get("corpora") != "drive" || q.Get("includeItemsFromAllDrives") != "true" {
				t.Errorf("list request did not use shared Drive scope: %s", r.URL)
			}
			page := listPages.Add(1)
			next := ""
			if page < 3 {
				next = fmt.Sprint(page + 1)
			}
			_, _ = fmt.Fprintf(w, `{"nextPageToken":%q,"files":[{"id":"file-%d","name":"file-%d.txt","mimeType":"text/plain","md5Checksum":"d41d8cd98f00b204e9800998ecf8427e","parents":["shared-fixture"]}]}`, next, page, page)
		default:
			t.Errorf("unexpected Drive fixture path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	backend, err := factory.Open(ctx, provider.RemoteSpec{
		ID: "test-drive", Driver: provider.DriverGDrive, ProxyURL: proxyURL, RateLimitQPS: 2,
		Config: map[string]string{
			"team_drive": " shared-fixture ", "api_base_url": originURL + "/drive/v3", "token_url": originURL + "/token",
			"insecure_skip_verify": "true", "auth_mode": "rclone_token",
			"token": `{"access_token":"expired","refresh_token":"rclone-fixture-refresh","expiry":"2000-01-01T00:00:00Z"}`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	start := time.Now()
	if _, cursor, reset, err := backend.DeltaList(ctx, ""); err != nil || reset || cursor != "100" {
		t.Fatalf("bootstrap: cursor=%q reset=%v err=%v", cursor, reset, err)
	}
	entries, err := backend.List(ctx, "")
	if err != nil || len(entries) != 3 || listPages.Load() != 3 || refreshes.Load() != 1 {
		t.Fatalf("paged list: %v, %v, pages=%d refreshes=%d", entries, err, listPages.Load(), refreshes.Load())
	}
	for _, entry := range entries {
		if entry.ParentID != "shared-fixture" {
			t.Fatalf("file is missing shared root ParentID: %+v", entry)
		}
	}
	if elapsed := time.Since(start); elapsed < 1300*time.Millisecond {
		t.Fatalf("five OAuth/Changes/List requests bypassed the shared 2 QPS limiter: %s", elapsed)
	}
	if _, cursor, _, err := backend.DeltaList(ctx, "100"); !errors.Is(err, provider.ErrNotFound) || cursor != "" {
		t.Fatalf("removed Shared Drive must stop delta: cursor=%q err=%v", cursor, err)
	}
}

func TestFactoryGDriveDeltaMissingTaskRoot(t *testing.T) {
	for _, event := range []string{"root removed", "ancestor moved", "explicit root trashed"} {
		t.Run(event, func(t *testing.T) {
			var missing atomic.Bool
			originURL, proxyURL := newGDriveTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				q := r.URL.Query().Get("q")
				switch {
				case r.URL.Path == "/drive/v3/changes/startPageToken":
					_, _ = io.WriteString(w, `{"startPageToken":"200"}`)
				case r.URL.Path == "/drive/v3/changes" && event == "ancestor moved":
					_, _ = io.WriteString(w, `{"newStartPageToken":"201","changes":[{"fileId":"ancestor-id","file":{"id":"ancestor-id","name":"moved","mimeType":"application/vnd.google-apps.folder"}}]}`)
				case r.URL.Path == "/drive/v3/changes":
					_, _ = io.WriteString(w, `{"newStartPageToken":"201","changes":[{"fileId":"scope-id","removed":true}]}`)
				case r.URL.Path == "/drive/v3/files/scope-id" && event == "explicit root trashed":
					_, _ = fmt.Fprintf(w, `{"id":"scope-id","trashed":%t}`, missing.Load())
				case r.URL.Path == "/drive/v3/files" && strings.Contains(q, "name='ancestor'") && !(event == "ancestor moved" && missing.Load()):
					_, _ = io.WriteString(w, `{"files":[{"id":"ancestor-id","name":"ancestor","mimeType":"application/vnd.google-apps.folder","parents":["root"]}]}`)
				case r.URL.Path == "/drive/v3/files" && strings.Contains(q, "name='scope'") && !missing.Load():
					_, _ = io.WriteString(w, `{"files":[{"id":"scope-id","name":"scope","mimeType":"application/vnd.google-apps.folder","parents":["ancestor-id"]}]}`)
				case r.URL.Path == "/drive/v3/files":
					_, _ = io.WriteString(w, `{"files":[]}`)
				default:
					t.Errorf("unexpected Drive fixture path: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			spec := provider.RemoteSpec{
				ID: "scoped-drive", Driver: provider.DriverGDrive, ProxyURL: proxyURL, RemoteRoot: "ancestor/scope",
				Config: map[string]string{
					"root_folder_id": "root", "api_base_url": originURL + "/drive/v3", "insecure_skip_verify": "true",
					"token": `{"access_token":"fixture","token_type":"Bearer"}`,
				},
			}
			if event == "explicit root trashed" {
				spec.RemoteRoot = ""
				spec.Config["root_folder_id"] = "scope-id"
			}
			backend, err := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil).Open(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			entries, cursor, err := engine.ScanRemote(ctx, backend, nil, nil, "", false)
			if len(entries) != 0 || cursor != "200" || err != nil {
				t.Fatalf("baseline for empty root: %v cursor=%q err=%v", entries, cursor, err)
			}
			missing.Store(true)
			_, next, err := engine.ScanRemote(ctx, backend, nil, entries, cursor, false)
			if !errors.Is(err, provider.ErrNotFound) || next != "" {
				t.Fatalf("missing root must fail the scan before advancing the cursor: next=%q err=%v", next, err)
			}
		})
	}
}

func TestGDriveQuotaAndRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		reason string
		limit  bool
	}{
		{name: "quota 403", status: http.StatusForbidden, reason: "userRateLimitExceeded", limit: true},
		{name: "permission 403", status: http.StatusForbidden, reason: "insufficientFilePermissions"},
		{name: "retry 429", status: http.StatusTooManyRequests, limit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			originURL, proxyURL := newGDriveTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"errors":[{"reason":%q}]}}`, tc.status, tc.reason)
			})
			factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
			backend, err := factory.Open(t.Context(), provider.RemoteSpec{
				ID: "drive-limit", Driver: provider.DriverGDrive, ProxyURL: proxyURL,
				Config: map[string]string{
					"root_folder_id": "root", "api_base_url": originURL + "/drive/v3", "insecure_skip_verify": "true",
					"token": `{"access_token":"fixture","token_type":"Bearer"}`,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			send := func(ctx context.Context) error {
				if tc.status == http.StatusTooManyRequests {
					_, err := backend.List(ctx, "")
					return err
				}
				_, _, _, err := backend.DeltaList(ctx, "200")
				return err
			}
			requestCtx, cancelRequest := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancelRequest()
			err = send(requestCtx)
			var rate *provider.RateLimitError
			if err == nil || errors.As(err, &rate) != tc.limit {
				t.Fatalf("unexpected error classification: %v", err)
			}
			pacer := factory.PacerFor("drive-limit")
			if !tc.limit {
				if pacer.CooldownRemaining() != 0 {
					t.Fatal("a permission error must not throttle requests")
				}
				return
			}
			if rate.RetryAfter != 3*time.Second || pacer.CooldownRemaining() < 2500*time.Millisecond {
				t.Fatalf("expected Retry-After to set the shared cooldown: err=%v cooldown=%s", rate, pacer.CooldownRemaining())
			}
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			if tc.status == http.StatusTooManyRequests {
				_, _, _, err = backend.DeltaList(ctx, "200")
			} else {
				_, err = backend.List(ctx, "")
			}
			if !errors.Is(err, context.DeadlineExceeded) || requests.Load() != 1 {
				t.Fatalf("second client did not respect the cooldown: err=%v requests=%d", err, requests.Load())
			}
		})
	}
}

func TestFactoryGDrive429SetsSharedCooldown(t *testing.T) {
	var requests atomic.Int32
	_, proxyURL := newGDriveTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/drive/v3/files" {
			t.Errorf("unexpected Drive fixture path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":429,"errors":[{"reason":"rateLimitExceeded"}]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"files":[]}`)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	backend, err := factory.Open(ctx, provider.RemoteSpec{
		ID: "drive-retry", Driver: provider.DriverGDrive, ProxyURL: proxyURL,
		Config: map[string]string{
			"root_folder_id": "root", "insecure_skip_verify": "true", "token": `{"access_token":"fixture"}`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	entries, err := backend.List(ctx, "")
	var rate *provider.RateLimitError
	if !errors.As(err, &rate) || rate.RetryAfter < 3*time.Second {
		t.Fatalf("expected Retry-After rate-limit error, got entries=%v err=%v", entries, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("rate-limited request was retried inline: requests=%d", requests.Load())
	}
	pacer := factory.PacerFor("drive-retry")
	if pacer == nil || pacer.CooldownRemaining() < 2500*time.Millisecond {
		t.Fatalf("Retry-After did not set the shared cooldown: %v", pacer)
	}
	shortCtx, cancelShort := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelShort()
	if _, err := backend.List(shortCtx, ""); err == nil || requests.Load() != 1 {
		t.Fatalf("second request ignored cooldown: err=%v requests=%d", err, requests.Load())
	}
}
