package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func newBaiduPanAPIStub(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/2.0/xpan/nas":
			_, _ = w.Write([]byte(`{"errno":0,"uk":42,"baidu_name":"alice","netdisk_name":"alice-pan","vip_type":2}`))
		case "/rest/2.0/xpan/file":
			_, _ = w.Write([]byte(`{"errno":0,"list":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestBaiduPanCreateAndUpdateConfigValidation(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}

	invalidConfigs := []struct {
		name   string
		config string
	}{
		{name: "missing credentials", config: `{}`},
		{name: "refresh token without auth source", config: `{"refresh_token":"rt"}`},
		{name: "invalid root path", config: `{"access_token":"tok","root_path":"../escape"}`},
		{name: "invalid download api", config: `{"access_token":"tok","download_api":"web"}`},
		{name: "invalid token expiry", config: `{"access_token":"tok","token_expires_at":"not-a-time"}`},
	}
	for _, tc := range invalidConfigs {
		t.Run(tc.name, func(t *testing.T) {
			rec := request(http.MethodPost, "/api/v1/remotes",
				`{"driver":"baidupan","name":"bad","config":`+tc.config+`}`)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_BAIDUPAN_CONFIG") {
				t.Fatalf("expected 400 INVALID_BAIDUPAN_CONFIG, got %d %s", rec.Code, rec.Body.String())
			}
		})
	}

	rec := request(http.MethodPost, "/api/v1/remotes",
		`{"driver":"baidupan","name":"valid","config":{"access_token":"tok","root_path":"/backup"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create valid baidupan: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created remote: %v", err)
	}

	base := "/api/v1/remotes/" + created.Data.ID
	rec = request(http.MethodPut, base, `{"config":{"root_path":"../escape"}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid root_path") {
		t.Fatalf("expected 400 for invalid update root_path, got %d %s", rec.Code, rec.Body.String())
	}
	stored, err := st.GetRemote(context.Background(), cipher, created.Data.ID)
	if err != nil {
		t.Fatalf("GetRemote after rejected update: %v", err)
	}
	if stored.Config["root_path"] != "/backup" {
		t.Fatalf("rejected update changed root_path: %+v", stored.Config)
	}

	rec = request(http.MethodPut, base,
		`{"config":{"refresh_token":"rt-new","oauth_token_url":"https://oauth.example/token"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update with OAuth token URL: %d %s", rec.Code, rec.Body.String())
	}
	stored, err = st.GetRemote(context.Background(), cipher, created.Data.ID)
	if err != nil {
		t.Fatalf("GetRemote after valid update: %v", err)
	}
	if stored.Config["refresh_token"] != "rt-new" || stored.Config["access_token"] != "" {
		t.Fatalf("reauth cleanup was not preserved: %+v", stored.Config)
	}
}

func TestBaiduPanRemoteTestInjectsSharedPacerAndPrefersOAuthURL(t *testing.T) {
	srv, _, _, _ := newDriversTestServer(t)
	apiSrv := newBaiduPanAPIStub(t)
	defer apiSrv.Close()

	var captured provider.BaiduPanOptions
	srv.baidupanVerifyOptionsHook = func(opts *provider.BaiduPanOptions) {
		opts.APIBaseURL = apiSrv.URL
		captured = *opts
	}

	rem := store.Remote{
		ID:           "baidu-remote-pacer",
		Revision:     3,
		Driver:       string(provider.DriverBaiduPan),
		RateLimitQPS: 7.5,
		Config: map[string]string{
			"access_token":    "tok",
			"oauth_token_url": "https://oauth-primary.example/token",
			"api_url_address": "https://oauth-fallback.example/token",
		},
	}
	if _, err := srv.testBaiduPanRemote(context.Background(), rem, "direct", nil); err != nil {
		t.Fatalf("testBaiduPanRemote: %v", err)
	}
	if captured.OAuthTokenURL != "https://oauth-primary.example/token" {
		t.Fatalf("OAuthTokenURL = %q, want oauth_token_url first", captured.OAuthTokenURL)
	}
	if captured.Pacer == nil || captured.Pacer.BaseQPS() != 7.5 {
		t.Fatalf("test connection did not receive the remote pacer: %#v", captured.Pacer)
	}
	if srv.factory.PacerFor(rem.ID) != captured.Pacer {
		t.Fatal("test connection did not reuse the factory pacer")
	}
}

func TestBaiduPanVerifyInjectsPacerAndPrefersOAuthURL(t *testing.T) {
	srv, _, _, handler := newDriversTestServer(t)
	apiSrv := newBaiduPanAPIStub(t)
	defer apiSrv.Close()

	var captured provider.BaiduPanOptions
	srv.baidupanVerifyOptionsHook = func(opts *provider.BaiduPanOptions) {
		opts.APIBaseURL = apiSrv.URL
		captured = *opts
	}

	body := `{"access_token":"tok","rate_limit_qps":4.25,"oauth_token_url":"https://oauth-primary.example/token","api_url_address":"https://oauth-fallback.example/token"}`
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/baidupan/verify", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("verify baidupan: %d %s", rec.Code, rec.Body.String())
	}
	if captured.OAuthTokenURL != "https://oauth-primary.example/token" {
		t.Fatalf("OAuthTokenURL = %q, want oauth_token_url first", captured.OAuthTokenURL)
	}
	if captured.Pacer == nil || captured.Pacer.BaseQPS() != 4.25 {
		t.Fatalf("verify did not honor rate_limit_qps: %#v", captured.Pacer)
	}

	body = `{"access_token":"tok"}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/baidupan/verify", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("verify baidupan with defaults: %d %s", rec.Code, rec.Body.String())
	}
	wantQPS := provider.DefaultCapabilities(provider.DriverBaiduPan).DefaultQPS
	if captured.Pacer == nil || captured.Pacer.BaseQPS() != wantQPS {
		t.Fatalf("verify default pacer QPS = %#v, want %v", captured.Pacer, wantQPS)
	}
}
