package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestProxyTestUsesExplicitEmptySetting(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "mock proxy", http.StatusBadGateway)
	}))
	defer proxy.Close()
	settings := config.DefaultAppSettings()
	settings.ProxyURL = proxy.URL
	if err := srv.store.SaveSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}

	// Retain the transport's normal proxy selection and avoid contacting the public test targets.
	previous := http.DefaultTransport
	transport := previous.(*http.Transport).Clone()
	transport.DialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		return nil, fmt.Errorf("mock dial failed")
	}
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous })

	for _, tt := range []struct {
		name, body, wantProxy string
	}{
		{name: "omitted body", wantProxy: proxy.URL},
		{name: "omitted proxy", body: `{}`, wantProxy: proxy.URL},
		{name: "explicit empty proxy", body: `{"proxy_url":""}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := httptest.NewRecorder()
			srv.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/v1/system/proxy/test", strings.NewReader(tt.body)))
			if res.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d: %s", res.Code, http.StatusOK, res.Body.String())
			}
			var response struct {
				Data struct {
					ProxyURL string `json:"proxy_url"`
				} `json:"data"`
			}
			if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.Data.ProxyURL != tt.wantProxy {
				t.Fatalf("tested proxy = %q, want %q", response.Data.ProxyURL, tt.wantProxy)
			}
		})
	}
}

type remoteUpdateBody struct {
	io.Reader
	beforeRead func()
}

func (b *remoteUpdateBody) Read(p []byte) (int, error) {
	if b.beforeRead != nil {
		b.beforeRead()
		b.beforeRead = nil
	}
	return b.Reader.Read(p)
}

func TestSameAccountCredentialRenewalKeepsBaseline(t *testing.T) {
	srv, local := setupTestServer(t, true)
	ctx := t.Context()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "renew", Name: "Quark", Driver: "quark", Status: "auth_expired",
		Config: map[string]string{"cookie": "previous"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateTask(ctx, store.SyncTask{
		ID: "backup", RemoteID: "renew", LocalPath: local, Mode: "bidirectional", Status: "auth_expired",
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.BatchUpdateBaseline(ctx, "backup", []store.TreeBaselineRow{{RelPath: "retained.txt", EntryType: "file", Size: 4}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.UpdateTaskCursor(ctx, "backup", "old-cursor"); err != nil {
		t.Fatal(err)
	}
	request := func(body string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/renew", strings.NewReader(body)))
		return response
	}
	response := request(`{"preserve_sync_history":true,"config":{"cookie":"renewed"}}`)
	if response.Code != http.StatusOK {
		t.Fatalf("credential renewal: %d %s", response.Code, response.Body.String())
	}
	rows, err := srv.store.LoadBaseline(ctx, "backup")
	if err != nil || len(rows) != 1 || rows["retained.txt"].Size != 4 {
		t.Fatalf("baseline after renewal: %+v, %v", rows, err)
	}
	runtime, err := srv.store.GetTaskRuntime(ctx, "backup")
	if err != nil || runtime.Task.Status != "idle" || runtime.RemoteCursor != "" {
		t.Fatalf("runtime after renewal: %+v, %v", runtime, err)
	}
	response = request(`{"preserve_sync_history":true,"config":{"root_folder_id":"other"}}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("changed root with history preservation: %d %s", response.Code, response.Body.String())
	}
}

func TestRemoteSettingsPreserveConcurrentUpdates(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	ctx := context.Background()
	remote := store.Remote{
		ID: "test-remote", Name: "Original", Driver: "quark", Status: "ready",
		Config: map[string]string{"cookie": "__puus=old"},
	}
	if err := srv.store.CreateRemote(ctx, srv.cipher, remote); err != nil {
		t.Fatal(err)
	}
	handler := srv.Handler()
	body := &remoteUpdateBody{
		Reader: strings.NewReader(`{"name":"Renamed","config":{"cookie":"********"}}`),
		beforeRead: func() {
			if err := srv.store.UpdateRemoteConfig(ctx, srv.cipher, remote.ID, remote.Revision, remote.Config, map[string]string{"cookie": "__puus=refreshed"}); err != nil {
				t.Fatal(err)
			}
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/test-remote", strings.NewReader(`{"polling_interval_sec":180}`)))
			if res.Code != http.StatusOK {
				t.Fatalf("concurrent update: %d %s", res.Code, res.Body.String())
			}
			if err := srv.store.UpdateRemoteStatus(ctx, remote.ID, "auth_expired", "latest health check"); err != nil {
				t.Fatal(err)
			}
		},
	}
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/test-remote", body))
	if res.Code != http.StatusOK {
		t.Fatalf("update: %d %s", res.Code, res.Body.String())
	}
	updated, err := srv.store.GetRemote(ctx, srv.cipher, remote.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "Renamed" || updated.PollingIntervalSec != 180 {
		t.Errorf("name and polling interval = %q, %d, want Renamed and 180", updated.Name, updated.PollingIntervalSec)
	}
	if updated.Config["cookie"] != "__puus=refreshed" {
		t.Error("settings save overwrote refreshed credentials")
	}
	if updated.Status != "auth_expired" || updated.LastError != "latest health check" {
		t.Errorf("status and error = %q, %q, want auth_expired and latest health check", updated.Status, updated.LastError)
	}
	if updated.Revision != remote.Revision {
		t.Errorf("configuration revision = %d, want %d", updated.Revision, remote.Revision)
	}
}

type browseTestBackend struct {
	provider.Backend
	beforeList func()
}

func (b browseTestBackend) List(context.Context, string) ([]provider.RemoteEntry, error) {
	b.beforeList()
	return nil, provider.ErrAuthExpired
}

func (browseTestBackend) Close() error { return nil }

func TestRemoteBrowseWritesAuthFailureOnlyForCurrentSettings(t *testing.T) {
	for _, change := range []string{"credentials", "global proxy", "unchanged"} {
		t.Run(change, func(t *testing.T) {
			srv, _ := setupTestServer(t, true)
			ctx := t.Context()
			settings := config.DefaultAppSettings()
			settings.ProxyURL = "direct"
			if err := srv.store.SaveSettings(ctx, settings); err != nil {
				t.Fatal(err)
			}
			remote := store.Remote{ID: "browse-remote", Name: "Browse", Driver: "quark", Status: "ready",
				Config: map[string]string{"cookie": "__puus=old"}}
			if err := srv.store.CreateRemote(ctx, srv.cipher, remote); err != nil {
				t.Fatal(err)
			}

			factory := provider.NewFactory(nil, func(context.Context) string { return "direct" }, nil)
			factory.SetQuarkOpener(func(context.Context, provider.QuarkOptions) (provider.Backend, error) {
				return browseTestBackend{beforeList: func() {
					switch change {
					case "credentials":
						remote.Config["cookie"] = "__puus=new"
						if err := srv.store.UpdateRemote(ctx, srv.cipher, remote); err != nil {
							t.Fatal(err)
						}
					case "global proxy":
						settings.ProxyURL = "http://127.0.0.1:1"
						if err := srv.store.SaveSettings(ctx, settings); err != nil {
							t.Fatal(err)
						}
					}
				}}, nil
			})
			srv.SetRuntime(factory, nil)
			res := httptest.NewRecorder()
			srv.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/v1/remotes/browse-remote/browse", nil))
			wantCode, wantStatus := http.StatusConflict, "ready"
			if change == "unchanged" {
				wantCode, wantStatus = http.StatusUnauthorized, "auth_expired"
			}
			if res.Code != wantCode {
				t.Errorf("browse response = %d, want %d: %s", res.Code, wantCode, res.Body.String())
			}
			current, err := srv.store.GetRemote(ctx, srv.cipher, remote.ID)
			if err != nil || current.Status != wantStatus {
				t.Fatalf("stored status = %q, want %q, err = %v", current.Status, wantStatus, err)
			}
		})
	}
}

func TestRemoteTestWritesOnlyForCurrentSettings(t *testing.T) {
	for _, tt := range []struct {
		name        string
		remoteProxy string
		change      string
		wantStatus  int
	}{
		{name: "credentials replaced", change: "credentials", wantStatus: http.StatusConflict},
		{name: "remote proxy replaced", change: "remote proxy", wantStatus: http.StatusConflict},
		{name: "inherited proxy replaced", change: "global proxy", wantStatus: http.StatusConflict},
		{name: "override ignores global proxy", remoteProxy: "direct", change: "global proxy", wantStatus: http.StatusOK},
		{name: "unrelated global setting", change: "retention", wantStatus: http.StatusOK},
		{name: "cancelled request", change: "cancel", wantStatus: http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := setupTestServer(t, true)
			ctx := context.Background()
			settings := config.DefaultAppSettings()
			settings.ProxyURL = "direct"
			if err := srv.store.SaveSettings(ctx, settings); err != nil {
				t.Fatal(err)
			}

			started := make(chan struct{}, 1)
			release := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/1/clouddrive/member" {
					http.NotFound(w, r)
					return
				}
				started <- struct{}{}
				select {
				case <-release:
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"status":200,"code":0,"data":{"nickname":"mock account"}}`)
				case <-r.Context().Done():
				}
			}))
			defer upstream.Close()
			unblock := func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}
			defer unblock()

			remote := store.Remote{
				ID: "test-remote", Name: "Test remote", Driver: "quark", ProxyURL: tt.remoteProxy,
				Status: "error", LastError: "previous result",
				Config: map[string]string{"base_url": upstream.URL, "cookie": "__pus=abc; __puus=old"},
			}
			if err := srv.store.CreateRemote(ctx, srv.cipher, remote); err != nil {
				t.Fatal(err)
			}
			testCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			finished := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				response := httptest.NewRecorder()
				request := httptest.NewRequestWithContext(testCtx, http.MethodPost, "/api/v1/remotes/test-remote/test", nil)
				srv.Handler().ServeHTTP(response, request)
				finished <- response
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("connection test did not reach the mock provider")
			}

			switch tt.change {
			case "credentials", "remote proxy":
				current, err := srv.store.GetRemote(ctx, srv.cipher, remote.ID)
				if err != nil {
					t.Fatal(err)
				}
				if tt.change == "credentials" {
					current.Config["cookie"] = "__pus=abc; __puus=new"
				} else {
					current.ProxyURL = "http://127.0.0.1:1"
				}
				if err := srv.store.UpdateRemote(ctx, srv.cipher, current); err != nil {
					t.Fatal(err)
				}
			case "global proxy", "retention":
				if tt.change == "global proxy" {
					settings.ProxyURL = "http://127.0.0.1:1"
				} else {
					settings.LogRetentionDays++
				}
				if err := srv.store.SaveSettings(ctx, settings); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				cancel()
			}
			unblock()

			select {
			case response := <-finished:
				if tt.change != "cancel" && response.Code != tt.wantStatus {
					t.Errorf("status = %d, want %d: %s", response.Code, tt.wantStatus, response.Body.String())
				}
				if tt.wantStatus == http.StatusConflict && !strings.Contains(response.Body.String(), "REMOTE_TEST_STALE") {
					t.Errorf("expected stale connection-test error: %s", response.Body.String())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("connection test did not finish")
			}
			updated, err := srv.store.GetRemote(ctx, srv.cipher, remote.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantStatus, wantError := remote.Status, remote.LastError
			if tt.wantStatus == http.StatusOK && tt.change != "cancel" {
				wantStatus, wantError = "ready", ""
			}
			if updated.Status != wantStatus || updated.LastError != wantError {
				t.Fatalf("stored health = %q, %q, want %q, %q", updated.Status, updated.LastError, wantStatus, wantError)
			}
		})
	}
}

func TestProxyTestEmptyRemotesReturnsEmptyArray(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	// Invalid proxy URL must still return 400 INVALID_PROXY_URL.
	badRes := httptest.NewRecorder()
	handler.ServeHTTP(badRes, httptest.NewRequest(http.MethodPost, "/api/v1/system/proxy/test", strings.NewReader(`{"proxy_url":"ftp://127.0.0.1:7890"}`)))
	if badRes.Code != http.StatusBadRequest || !strings.Contains(badRes.Body.String(), "INVALID_PROXY_URL") {
		t.Fatalf("invalid proxy status = %d, body = %s", badRes.Code, badRes.Body.String())
	}

	// No remotes configured -> 200 with empty JSON array (never null).
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/v1/system/proxy/test", strings.NewReader(`{"proxy_url":""}`)))
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", res.Code, http.StatusOK, res.Body.String())
	}
	if !strings.Contains(res.Body.String(), `"results":[]`) {
		t.Fatalf("expected empty JSON array for results, got: %s", res.Body.String())
	}
}

func TestProxyTestProbesAddedRemotesWithoutMutatingStore(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	ctx := context.Background()

	var proxyHits atomic.Int32
	mockProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.URL.Path == "/1/clouddrive/member" {
			w.Header().Set("Set-Cookie", "__puus=refreshed-must-not-persist; Path=/")
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"status":200,"code":0,"data":{"nickname":"ViaCandidateProxy"}}`)
			return
		}
		http.Error(w, "unexpected proxy target", http.StatusBadGateway)
	}))
	defer mockProxy.Close()

	var directHits atomic.Int32
	directUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		if r.URL.Path == "/1/clouddrive/member" {
			w.Header().Set("Set-Cookie", "__puus=direct-refreshed-must-not-persist; Path=/")
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"status":200,"code":0,"data":{"nickname":"DirectUpstream"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer directUpstream.Close()

	failingUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusInternalServerError)
	}))
	defer failingUpstream.Close()

	// Save a broken global proxy in settings to ensure candidate proxy_url in request takes precedence.
	settings := config.DefaultAppSettings()
	settings.ProxyURL = "http://127.0.0.1:1"
	if err := srv.store.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}

	remotes := []store.Remote{
		{
			ID: "rem-global-ok", Name: "Global Proxy Quark", Driver: "quark",
			ProxyURL: "", Status: "error", LastError: "persisted failure",
			Config: map[string]string{
				"base_url": "http://mock-quark.invalid",
				"cookie":   "__pus=a; __puus=initial-global",
			},
		},
		{
			ID: "rem-direct-ok", Name: "Direct Quark", Driver: "quark",
			ProxyURL: "direct", Status: "error", LastError: "persisted direct error",
			Config: map[string]string{
				"base_url": directUpstream.URL,
				"cookie":   "__pus=b; __puus=initial-direct",
			},
		},
		{
			ID: "rem-override-fail", Name: "Override Failing Quark", Driver: "quark",
			ProxyURL: "http://alice:secret@127.0.0.1:1", Status: "ready", LastError: "",
			Config: map[string]string{
				"base_url": failingUpstream.URL,
				"cookie":   "__pus=c; __puus=initial-fail",
			},
		},
		{
			ID: "rem-direct-fail", Name: "Direct Failing Quark", Driver: "quark",
			ProxyURL: "direct", Status: "ready", LastError: "",
			Config: map[string]string{
				"base_url": failingUpstream.URL,
				"cookie":   "__pus=d; __puus=initial-direct-fail",
			},
		},
	}
	for _, rem := range remotes {
		if err := srv.store.CreateRemote(ctx, srv.cipher, rem); err != nil {
			t.Fatal(err)
		}
	}

	body := fmt.Sprintf(`{"proxy_url":%q}`, mockProxy.URL)
	res := httptest.NewRecorder()
	srv.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/v1/system/proxy/test", strings.NewReader(body)))
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", res.Code, http.StatusOK, res.Body.String())
	}

	var parsed struct {
		Data struct {
			ProxyURL string `json:"proxy_url"`
			Results  []struct {
				RemoteID       string `json:"remote_id"`
				Name           string `json:"name"`
				Driver         string `json:"driver"`
				URL            string `json:"url"`
				ProxySource    string `json:"proxy_source"`
				EffectiveProxy string `json:"effective_proxy"`
				Reachable      bool   `json:"reachable"`
				LatencyMs      int64  `json:"latency_ms"`
				Error          string `json:"error"`
			} `json:"results"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Data.ProxyURL != mockProxy.URL {
		t.Fatalf("proxy_url = %q, want %q", parsed.Data.ProxyURL, mockProxy.URL)
	}
	if len(parsed.Data.Results) != len(remotes) {
		t.Fatalf("len(results) = %d, want %d", len(parsed.Data.Results), len(remotes))
	}

	byID := make(map[string]int, len(parsed.Data.Results))
	for i, item := range parsed.Data.Results {
		byID[item.RemoteID] = i
		if item.Driver != "quark" {
			t.Errorf("result[%d] driver = %q, want quark", i, item.Driver)
		}
		if item.LatencyMs < 0 {
			t.Errorf("result[%d] latency_ms = %d, want >= 0", i, item.LatencyMs)
		}
	}

	rGlobal := parsed.Data.Results[byID["rem-global-ok"]]
	if !rGlobal.Reachable || rGlobal.ProxySource != "global" || rGlobal.EffectiveProxy != mockProxy.URL || rGlobal.Error != "" {
		t.Errorf("unexpected global remote result: %+v", rGlobal)
	}
	if proxyHits.Load() == 0 {
		t.Error("expected global-proxy remote to route through candidate mock proxy")
	}

	rDirect := parsed.Data.Results[byID["rem-direct-ok"]]
	if !rDirect.Reachable || rDirect.ProxySource != "direct" || rDirect.EffectiveProxy != "direct" || rDirect.Error != "" {
		t.Errorf("unexpected direct remote result: %+v", rDirect)
	}
	if directHits.Load() == 0 {
		t.Error("expected direct-override remote to reach upstream directly")
	}

	rOverride := parsed.Data.Results[byID["rem-override-fail"]]
	if rOverride.Reachable || rOverride.ProxySource != "remote_override" || rOverride.Error == "" {
		t.Errorf("unexpected override remote result: %+v", rOverride)
	}
	if strings.Contains(rOverride.EffectiveProxy, "secret") || !strings.Contains(rOverride.EffectiveProxy, "***:***") {
		t.Errorf("effective_proxy should redact credentials, got %q", rOverride.EffectiveProxy)
	}

	rDirectFail := parsed.Data.Results[byID["rem-direct-fail"]]
	if rDirectFail.Reachable || rDirectFail.ProxySource != "direct" || rDirectFail.Error == "" {
		t.Errorf("unexpected direct failing remote result: %+v", rDirectFail)
	}

	// Verify none of the persisted remote statuses, errors, or cookies were mutated in SQLite.
	for _, orig := range remotes {
		stored, err := srv.store.GetRemote(ctx, srv.cipher, orig.ID)
		if err != nil {
			t.Fatalf("get remote %s: %v", orig.ID, err)
		}
		if stored.Status != orig.Status || stored.LastError != orig.LastError {
			t.Errorf("remote %s status/error mutated: got (%q, %q), want (%q, %q)", orig.ID, stored.Status, stored.LastError, orig.Status, orig.LastError)
		}
		if stored.Config["cookie"] != orig.Config["cookie"] {
			t.Errorf("remote %s cookie mutated: got %q, want %q", orig.ID, stored.Config["cookie"], orig.Config["cookie"])
		}
	}
}

func TestGlobalSettingsSaveUsesRuntimeProxyModes(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()
	for _, tc := range []struct {
		name, input, saved string
		status             int
	}{
		{name: "direct", input: "  DiReCt  ", saved: "direct", status: http.StatusOK},
		{name: "environment", input: "  ", status: http.StatusOK},
		{name: "custom", input: "  socks5h://127.0.0.1:1080  ", saved: "socks5h://127.0.0.1:1080", status: http.StatusOK},
		{name: "unsupported scheme", input: "ftp://127.0.0.1:21", status: http.StatusBadRequest},
		{name: "missing host", input: "https:///proxy", status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := srv.store.GetSettings(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			body := strings.NewReader(fmt.Sprintf(`{"proxy_url":%q}`, tc.input))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", body))
			if response.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, tc.status, response.Body.String())
			}
			saved, err := srv.store.GetSettings(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			want := tc.saved
			if tc.status != http.StatusOK {
				want = before.ProxyURL
			}
			if saved.ProxyURL != want {
				t.Fatalf("saved proxy = %q, want %q", saved.ProxyURL, want)
			}
		})
	}
}

func TestSettingsAlwaysEnablesBidirectionalSync(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	ctx := context.Background()
	handler := srv.Handler()

	// Simulate a legacy DB record with EnableBetaBidiSync=false.
	legacy := config.DefaultAppSettings()
	legacy.EnableBetaBidiSync = false
	if err := srv.store.SaveSettings(ctx, legacy); err != nil {
		t.Fatal(err)
	}

	getRes := httptest.NewRecorder()
	handler.ServeHTTP(getRes, httptest.NewRequest(http.MethodGet, "/api/v1/system/settings", nil))
	if getRes.Code != http.StatusOK {
		t.Fatalf("GET settings status = %d: %s", getRes.Code, getRes.Body.String())
	}
	var got struct {
		Data config.AppSettings `json:"data"`
	}
	if err := json.Unmarshal(getRes.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Data.EnableBetaBidiSync {
		t.Fatalf("GET settings enable_beta_bidi_sync = false, want true")
	}

	// PUT with enable_beta_bidi_sync=false must force and persist true.
	putRes := httptest.NewRecorder()
	handler.ServeHTTP(putRes, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(`{"enable_beta_bidi_sync":false,"log_retention_days":20}`)))
	if putRes.Code != http.StatusOK {
		t.Fatalf("PUT settings status = %d: %s", putRes.Code, putRes.Body.String())
	}
	var putResp struct {
		Data config.AppSettings `json:"data"`
	}
	if err := json.Unmarshal(putRes.Body.Bytes(), &putResp); err != nil {
		t.Fatal(err)
	}
	if !putResp.Data.EnableBetaBidiSync {
		t.Fatalf("PUT settings response enable_beta_bidi_sync = false, want true")
	}
	saved, err := srv.store.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.EnableBetaBidiSync {
		t.Fatalf("persisted enable_beta_bidi_sync = false, want true")
	}
}

func TestSettingsWatchThresholdsValidation(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()
	put := func(body string) *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(body)))
		return res
	}
	if res := put(`{"watch_quota_percent":120}`); res.Code != http.StatusBadRequest {
		t.Fatalf("quota 120%% status = %d", res.Code)
	}
	if res := put(`{"watch_dirty_path_limit":-1}`); res.Code != http.StatusBadRequest {
		t.Fatalf("negative path limit status = %d", res.Code)
	}
	if res := put(`{"watch_dirty_path_limit":2000,"watch_dirty_dir_limit":50,"watch_quota_percent":90}`); res.Code != http.StatusOK {
		t.Fatalf("valid thresholds status = %d: %s", res.Code, res.Body.String())
	}
	saved, err := srv.store.GetSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if saved.WatchDirtyPathLimit != 2000 || saved.WatchDirtyDirLimit != 50 || saved.WatchQuotaPercent != 90 {
		t.Fatalf("saved thresholds = %+v", saved)
	}
}
