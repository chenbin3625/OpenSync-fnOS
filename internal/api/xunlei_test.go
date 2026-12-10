package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestXunleiVerifyCreateAndTestRemote(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)

	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/user/me" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer access-ok" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"token expired"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"user_id":"u1"}`))
	}))
	defer cloud.Close()

	verifyBody := fmt.Sprintf(`{
		"access_token":"access-ok",
		"api_base_url":%q,
		"auth_base_url":%q,
		"proxy_url":"direct"
	}`, cloud.URL+"/drive/v1", cloud.URL+"/v1")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/xunlei/verify", strings.NewReader(verifyBody)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"valid":true`) {
		t.Fatalf("xunlei verify failed: %d %s", rec.Code, rec.Body.String())
	}

	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/xunlei/verify", strings.NewReader(`{"proxy_url":"direct"}`)))
	if missing.Code != http.StatusBadRequest || !strings.Contains(missing.Body.String(), "XUNLEI_CONFIG_INVALID") {
		t.Fatalf("expected XUNLEI_CONFIG_INVALID, got %d %s", missing.Code, missing.Body.String())
	}

	createBody := fmt.Sprintf(`{
		"name":"迅雷测试",
		"driver":"xunlei",
		"proxy_url":"direct",
		"config":{
			"access_token":"access-ok",
			"api_base_url":%q,
			"auth_base_url":%q
		}
	}`, cloud.URL+"/drive/v1", cloud.URL+"/v1")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(createBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create xunlei remote failed: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data struct {
			ID           string            `json:"id"`
			Driver       string            `json:"driver"`
			RateLimitQPS float64           `json:"rate_limit_qps"`
			Config       map[string]string `json:"config"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created remote: %v", err)
	}
	if created.Data.ID == "" || created.Data.Driver != "xunlei" || created.Data.RateLimitQPS != 3.0 {
		t.Fatalf("unexpected created remote: %+v", created.Data)
	}
	if created.Data.Config["access_token"] != "********" {
		t.Fatalf("access_token was not masked: %+v", created.Data.Config)
	}

	rem, err := st.GetRemote(context.Background(), cipher, created.Data.ID)
	if err != nil {
		t.Fatalf("GetRemote: %v", err)
	}
	if rem.Config["access_token"] != "access-ok" {
		t.Fatalf("stored access token mismatch: %+v", rem.Config)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/"+created.Data.ID+"/test", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("test xunlei remote failed: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("unexpected test response: %s", rec.Body.String())
	}
	rem, err = st.GetRemote(context.Background(), cipher, created.Data.ID)
	if err != nil {
		t.Fatalf("GetRemote after test: %v", err)
	}
	if len(rem.Config["device_id"]) != 32 {
		t.Fatalf("generated device_id was not persisted: %+v", rem.Config)
	}

	empty := httptest.NewRecorder()
	handler.ServeHTTP(empty, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(`{"name":"空凭据","driver":"xunlei","config":{}}`)))
	if empty.Code != http.StatusBadRequest || !strings.Contains(empty.Body.String(), "INVALID_XUNLEI_CONFIG") {
		t.Fatalf("expected INVALID_XUNLEI_CONFIG, got %d %s", empty.Code, empty.Body.String())
	}
	for key, value := range map[string]string{
		"api_base_url": "/relative", "auth_base_url": cloud.URL + "/v1?key=value", "token_expires_at": "yesterday",
	} {
		for _, req := range []struct{ method, path, body string }{
			{http.MethodPost, "/api/v1/remotes/xunlei/verify", fmt.Sprintf(`{"access_token":"access-ok","proxy_url":"direct",%q:%q}`, key, value)},
			{http.MethodPost, "/api/v1/remotes", fmt.Sprintf(`{"name":"无效配置","driver":"xunlei","config":{"access_token":"access-ok",%q:%q}}`, key, value)},
			{http.MethodPut, "/api/v1/remotes/" + created.Data.ID, fmt.Sprintf(`{"config":{%q:%q}}`, key, value)},
		} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(req.method, req.path, strings.NewReader(req.body)))
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), key) {
				t.Fatalf("%s %s with invalid %s = %d %s", req.method, req.path, key, rec.Code, rec.Body)
			}
		}
	}
}

func TestXunleiVerifyRotationAndSelectedRoot(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	var refreshes, aboutCalls, rootCalls atomic.Int32
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth/token":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["refresh_token"] != "one-time" {
				t.Errorf("unexpected refresh request: %v, %v", body, err)
			}
			if refreshes.Add(1) != 1 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"invalid_grant"}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"fresh","refresh_token":"rotated","expires_in":3600,"user_id":"mock-user"}`)
		case "/v1/user/me":
			http.NotFound(w, r)
		case "/drive/v1/about":
			aboutCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer fresh" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{}`)
		case "/drive/v1/files/missing":
			rootCalls.Add(1)
			http.NotFound(w, r)
		case "/drive/v1/files/folder", "/drive/v1/files/file", "/drive/v1/files/trashed":
			rootCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/drive/v1/files/")
			kind := "drive#folder"
			if id == "file" {
				kind = "drive#file"
			}
			fmt.Fprintf(w, `{"id":%q,"kind":%q,"trashed":%t}`, id, kind, id == "trashed")
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer cloud.Close()

	config := map[string]string{
		"refresh_token": "one-time", "root_folder_id": "missing", "proxy_url": "direct",
		"api_base_url": cloud.URL + "/drive/v1", "auth_base_url": cloud.URL + "/v1",
	}
	request := func(path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw))))
		return rec
	}
	const verifyPath = "/api/v1/remotes/xunlei/verify"
	failed := request(verifyPath, config)
	var result struct {
		Data struct {
			Valid       bool   `json:"valid"`
			Access      string `json:"access_token"`
			Refresh     string `json:"refresh_token"`
			ExpiresAt   string `json:"token_expires_at"`
			DeviceID    string `json:"device_id"`
			UpdatedUser string `json:"user_id"`
		} `json:"data"`
		Error struct{ Code string } `json:"error"`
	}
	if err := json.Unmarshal(failed.Body.Bytes(), &result); err != nil || failed.Code != http.StatusBadRequest || result.Error.Code != "XUNLEI_ROOT_NOT_FOUND" || result.Data.Valid {
		t.Fatalf("verify missing root = %d %s, decode error=%v", failed.Code, failed.Body, err)
	}
	if failed.Header().Get("Cache-Control") != "no-store" || result.Data.Refresh != "rotated" || result.Data.Access != "fresh" || len(result.Data.DeviceID) != 32 || result.Data.UpdatedUser != "mock-user" {
		t.Fatalf("verify response lost rotated credentials: %s", failed.Body)
	}
	if expires, err := time.Parse(time.RFC3339, result.Data.ExpiresAt); err != nil || time.Until(expires) < 5*time.Minute {
		t.Fatalf("verify expiry = %q, %v", result.Data.ExpiresAt, err)
	}
	config["refresh_token"], config["access_token"] = result.Data.Refresh, result.Data.Access
	config["device_id"], config["token_expires_at"] = result.Data.DeviceID, result.Data.ExpiresAt
	config["user_id"] = result.Data.UpdatedUser
	for _, root := range []string{"file", "trashed", "folder"} {
		config["root_folder_id"] = root
		rec := request(verifyPath, config)
		want := http.StatusBadRequest
		if root == "folder" {
			want = http.StatusOK
		}
		if rec.Code != want || strings.Contains(rec.Body.String(), `"refresh_token"`) {
			t.Fatalf("verify root %q = %d %s", root, rec.Code, rec.Body)
		}
	}
	created := request("/api/v1/remotes", map[string]any{
		"name": "轮换凭据测试", "driver": "xunlei", "proxy_url": "direct", "config": config,
	})
	var remote struct{ Data struct{ ID string } }
	if err := json.Unmarshal(created.Body.Bytes(), &remote); err != nil || created.Code != http.StatusCreated || remote.Data.ID == "" {
		t.Fatalf("create = %d %s, decode error=%v", created.Code, created.Body, err)
	}
	saved, err := st.GetRemote(t.Context(), cipher, remote.Data.ID)
	if err != nil || saved.Config["refresh_token"] != "rotated" || saved.Config["device_id"] != result.Data.DeviceID {
		t.Fatalf("stored config = %v, %v", saved.Config, err)
	}
	if rec := request("/api/v1/remotes/"+remote.Data.ID+"/test", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("test saved remote = %d %s", rec.Code, rec.Body)
	}
	if refreshes.Load() != 1 || aboutCalls.Load() != 5 || rootCalls.Load() != 5 {
		t.Fatalf("refresh calls=%d, about calls=%d, root calls=%d", refreshes.Load(), aboutCalls.Load(), rootCalls.Load())
	}
}

func TestXunleiDirectAndCryptUseSameConnectionOptions(t *testing.T) {
	var requests atomic.Int32
	var throttle atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Host != "xunlei-drive.invalid" || r.URL.Path != "/mock-drive/files" || r.URL.Query().Get("parent_id") != "selected-folder" || r.Header.Get("Authorization") != "Bearer access" {
			t.Errorf("unexpected proxied request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		if throttle.Load() {
			w.Header().Set("Retry-After", "10")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"files":[]}`)
	}))
	defer proxy.Close()

	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), func(context.Context) string { return proxy.URL }, nil)
	var opened provider.XunleiOptions
	factory.SetXunleiOpener(func(ctx context.Context, opts provider.XunleiOptions) (provider.Backend, error) {
		opened = opts
		return NewXunleiOpener()(ctx, opts)
	})
	spec := provider.RemoteSpec{
		ID: "xunlei-options-test", Driver: provider.DriverXunlei,
		RateLimitQPS: 20, CryptConfig: map[string]string{"password": "mock-crypt-password"},
		SkipCredentialRefresh: true,
		Config: map[string]string{
			"access_token": "access", "refresh_token": "refresh", "root_folder_id": "selected-folder",
			"api_base_url": "http://xunlei-drive.invalid/mock-drive", "auth_base_url": "http://xunlei-auth.invalid/mock-auth",
			"insecure_skip_verify": "true", "upload_concurrency": "2",
		},
	}
	open := func(crypt bool) provider.Backend {
		t.Helper()
		spec.CryptEnabled = crypt
		backend, err := factory.Open(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = backend.Close() })
		if opened.APIBaseURL != spec.Config["api_base_url"] || opened.AuthBaseURL != spec.Config["auth_base_url"] || opened.ProxyURL != proxy.URL || !opened.InsecureSkipVerify || !opened.SkipCredentialRefresh || opened.UploadConcurrency != 2 {
			t.Fatalf("crypt=%t: Xunlei connection options were not forwarded", crypt)
		}
		if pacer := backend.(provider.PacerProvider).Pacer(); pacer != opened.Pacer || pacer != factory.PacerFor(spec.ID) || pacer.BaseQPS() != 20 {
			t.Fatalf("crypt=%t: Xunlei inner and outer pacers differ", crypt)
		}
		return backend
	}
	spec.Config["token_expires_at"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	for _, crypt := range []bool{false, true} {
		if _, err := open(crypt).List(t.Context(), ""); !errors.Is(err, provider.ErrAuthExpired) || requests.Load() != 0 {
			t.Fatalf("crypt=%t: read-only probe = %v, requests=%d", crypt, err, requests.Load())
		}
	}
	spec.Config["token_expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	direct, crypt := open(false), open(true)
	for _, backend := range []provider.Backend{direct, crypt} {
		if _, err := backend.List(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
	}
	throttle.Store(true)
	var rateErr *provider.RateLimitError
	if _, err := crypt.List(t.Context(), ""); !errors.As(err, &rateErr) || rateErr.RetryAfter != 10*time.Second {
		t.Fatalf("crypt 429 = %v", err)
	}
	pacer := factory.PacerFor(spec.ID)
	if pacer.ConsecutiveRateLimits() != 1 || pacer.CooldownRemaining() <= 0 {
		t.Fatalf("crypt 429 count = %d, cooldown=%v", pacer.ConsecutiveRateLimits(), pacer.CooldownRemaining())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := direct.List(ctx, ""); !errors.Is(err, context.DeadlineExceeded) || requests.Load() != 3 {
		t.Fatalf("direct List during crypt cooldown = %v, requests=%d", err, requests.Load())
	}
}
