package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestDropboxOAuthEndpointsExchangeToken(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	startRec := httptest.NewRecorder()
	handler.ServeHTTP(
		startRec,
		httptest.NewRequest(
			http.MethodPost,
			"/api/v1/remotes/oauth/dropbox/auth-url",
			strings.NewReader(`{"client_id":"dropbox-app-key"}`),
		),
	)
	if startRec.Code != http.StatusOK {
		t.Fatalf("dropbox auth-url failed: %d %s", startRec.Code, startRec.Body.String())
	}
	var startResp struct {
		Data struct {
			SessionID   string `json:"session_id"`
			AuthURL     string `json:"auth_url"`
			State       string `json:"state"`
			RedirectURI string `json:"redirect_uri"`
		} `json:"data"`
	}
	if err := json.Unmarshal(startRec.Body.Bytes(), &startResp); err != nil {
		t.Fatal(err)
	}
	if startResp.Data.SessionID == "" ||
		!strings.Contains(startResp.Data.AuthURL, "dropbox.com/oauth2/authorize") ||
		!strings.Contains(startResp.Data.AuthURL, "token_access_type=offline") ||
		!strings.Contains(startResp.Data.AuthURL, "code_challenge=") {
		t.Fatalf("unexpected dropbox auth-url response: %+v", startResp.Data)
	}

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.Form.Get("client_id"); got != "dropbox-app-key" {
			t.Errorf("client_id = %q", got)
		}
		if got := r.Form.Get("code"); got != "dropbox-code" {
			t.Errorf("code = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "dropbox-access",
			"refresh_token": "dropbox-refresh",
			"token_type":    "bearer",
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()
	defer provider.SetAdditionalOAuthTokenEndpointOverrides(tokenSrv.URL, "")()

	callback := "http://127.0.0.1:53682/?code=dropbox-code&state=" + startResp.Data.State
	exchangeBody, _ := json.Marshal(map[string]string{
		"session_id":     startResp.Data.SessionID,
		"callback_input": callback,
	})
	exchangeRec := httptest.NewRecorder()
	handler.ServeHTTP(
		exchangeRec,
		httptest.NewRequest(
			http.MethodPost,
			"/api/v1/remotes/oauth/dropbox/exchange",
			strings.NewReader(string(exchangeBody)),
		),
	)
	if exchangeRec.Code != http.StatusOK {
		t.Fatalf("dropbox exchange failed: %d %s", exchangeRec.Code, exchangeRec.Body.String())
	}
	var exchangeResp struct {
		Data struct {
			TokenJSON string `json:"token_json"`
			Expiry    string `json:"expiry"`
		} `json:"data"`
	}
	if err := json.Unmarshal(exchangeRec.Body.Bytes(), &exchangeResp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(exchangeResp.Data.TokenJSON, "dropbox-access") ||
		!strings.Contains(exchangeResp.Data.TokenJSON, "dropbox-refresh") ||
		exchangeResp.Data.Expiry == "" {
		t.Fatalf("unexpected dropbox exchange response: %+v", exchangeResp.Data)
	}
}

func TestHuaweiDriveOAuthEndpointsRequireSecret(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(
		rec,
		httptest.NewRequest(
			http.MethodPost,
			"/api/v1/remotes/oauth/huaweidrive/auth-url",
			strings.NewReader(`{"client_id":"huawei-client"}`),
		),
	)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_OAUTH_CLIENT") {
		t.Fatalf("expected 400 INVALID_OAUTH_CLIENT, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(
		rec,
		httptest.NewRequest(
			http.MethodPost,
			"/api/v1/remotes/oauth/huaweidrive/auth-url",
			strings.NewReader(`{"client_id":"huawei-client","client_secret":"huawei-secret"}`),
		),
	)
	if rec.Code != http.StatusOK {
		t.Fatalf("huawei auth-url failed: %d %s", rec.Code, rec.Body.String())
	}
	var startResp struct {
		Data struct {
			AuthURL string `json:"auth_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &startResp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(startResp.Data.AuthURL, "oauth-login.cloud.huawei.com/oauth2/v3/authorize") ||
		!strings.Contains(startResp.Data.AuthURL, "access_type=offline") ||
		!strings.Contains(startResp.Data.AuthURL, "scope=") {
		t.Fatalf("unexpected huawei auth-url response: %s", startResp.Data.AuthURL)
	}
}

func TestHuaweiDriveOAuthAppUpdateRequiresNewToken(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
	const base = "/api/v1/remotes"
	const originalToken = `{"access_token":"old-access","refresh_token":"old-refresh"}`
	rec := request(http.MethodPost, base, `{"driver":"huaweidrive","name":"华为","config":{"client_id":"app-a","client_secret":"secret-a","token":"{\"access_token\":\"old-access\",\"refresh_token\":\"old-refresh\"}"}}`)
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code != http.StatusCreated || created.Data.ID == "" {
		t.Fatalf("create: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	remotePath := base + "/" + created.Data.ID
	for _, tc := range []struct {
		name   string
		config string
	}{
		{"client ID without secret", `{"client_id":"app-b","client_secret":"********","token":"{\"refresh_token\":\"new-refresh\"}"}`},
		{"new app with masked token", `{"client_id":"app-b","client_secret":"secret-b","token":"********"}`},
		{"new secret with omitted token", `{"client_secret":"secret-b"}`},
		{"repackaged old refresh token", `{"client_secret":"secret-b","token":" {\"refresh_token\":\"old-refresh\",\"expires_in\":3600}"}`},
		{"old access token with new refresh token", `{"client_secret":"secret-b","token":"{\"access_token\":\"old-access\",\"refresh_token\":\"new-refresh\"}"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := request(http.MethodPut, remotePath, `{"config":`+tc.config+`}`)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "REMOTE_UPDATE_FAILED") {
				t.Fatalf("invalid app update: %d %s", rec.Code, rec.Body.String())
			}
			current, err := st.GetRemote(t.Context(), cipher, created.Data.ID)
			if err != nil || current.Revision != created.Data.Revision || current.Config["client_id"] != "app-a" ||
				current.Config["client_secret"] != "secret-a" || current.Config["token"] != originalToken {
				t.Fatalf("rejected edit modified the saved OAuth credentials: %v", err)
			}
		})
	}
	if rec := request(http.MethodPut, remotePath, `{"config":{"client_id":"app-a","client_secret":"********","token":"********","root_folder_id":"backup"}}`); rec.Code != http.StatusOK {
		t.Fatalf("settings-only edit: %d %s", rec.Code, rec.Body.String())
	}
	const newToken = `{"access_token":"new-access","refresh_token":"new-refresh"}`
	payload, err := json.Marshal(map[string]map[string]string{"config": {"client_id": "app-b", "client_secret": "secret-b", "token": newToken}})
	if err != nil {
		t.Fatal(err)
	}
	rec = request(http.MethodPut, remotePath, string(payload))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "new-refresh") || strings.Contains(rec.Body.String(), "secret-b") {
		t.Fatalf("valid app update: %d %s", rec.Code, rec.Body.String())
	}
	current, err := st.GetRemote(t.Context(), cipher, created.Data.ID)
	if err != nil || current.Config["client_id"] != "app-b" || current.Config["client_secret"] != "secret-b" ||
		current.Config["token"] != newToken || current.Config["root_folder_id"] != "backup" {
		t.Fatalf("valid edit did not save the new OAuth credentials: %v", err)
	}
}

func TestAliyunDriveOAuthEndpointsExchangeToken(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	startRec := httptest.NewRecorder()
	handler.ServeHTTP(
		startRec,
		httptest.NewRequest(
			http.MethodPost,
			"/api/v1/remotes/oauth/aliyundrive/auth-url",
			strings.NewReader(`{"client_id":"aliyun-client","client_secret":"aliyun-secret"}`),
		),
	)
	if startRec.Code != http.StatusOK {
		t.Fatalf("aliyun auth-url failed: %d %s", startRec.Code, startRec.Body.String())
	}
	var startResp struct {
		Data struct {
			SessionID string `json:"session_id"`
			AuthURL   string `json:"auth_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(startRec.Body.Bytes(), &startResp); err != nil {
		t.Fatal(err)
	}
	if startResp.Data.SessionID == "" ||
		!strings.Contains(startResp.Data.AuthURL, "openapi.alipan.com/oauth/authorize") ||
		!strings.Contains(startResp.Data.AuthURL, "scope=") {
		t.Fatalf("unexpected aliyun auth-url response: %+v", startResp.Data)
	}

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode aliyun token request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if payload["code"] != "aliyun-code" || payload["client_id"] != "aliyun-client" {
			t.Errorf("unexpected aliyun token payload: %+v", payload)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "aliyun-access",
			"refresh_token": "aliyun-refresh",
			"token_type":    "Bearer",
			"expires_in":    7200,
		})
	}))
	defer tokenSrv.Close()
	defer provider.SetCloudOAuthTokenEndpointOverrides(tokenSrv.URL, "")()

	exchangeBody, _ := json.Marshal(map[string]string{
		"session_id":     startResp.Data.SessionID,
		"callback_input": "aliyun-code",
	})
	exchangeRec := httptest.NewRecorder()
	handler.ServeHTTP(
		exchangeRec,
		httptest.NewRequest(
			http.MethodPost,
			"/api/v1/remotes/oauth/aliyundrive/exchange",
			strings.NewReader(string(exchangeBody)),
		),
	)
	if exchangeRec.Code != http.StatusOK {
		t.Fatalf("aliyun exchange failed: %d %s", exchangeRec.Code, exchangeRec.Body.String())
	}
	var exchangeResp struct {
		Data struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			Expiry       string `json:"expiry"`
		} `json:"data"`
	}
	if err := json.Unmarshal(exchangeRec.Body.Bytes(), &exchangeResp); err != nil {
		t.Fatal(err)
	}
	if exchangeResp.Data.AccessToken != "aliyun-access" ||
		exchangeResp.Data.RefreshToken != "aliyun-refresh" ||
		exchangeResp.Data.Expiry == "" {
		t.Fatalf("unexpected aliyun exchange response: %+v", exchangeResp.Data)
	}
}

func TestBaiduPanOAuthEndpointsStart(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(
		rec,
		httptest.NewRequest(
			http.MethodPost,
			"/api/v1/remotes/oauth/baidupan/auth-url",
			strings.NewReader(`{"client_id":"baidu-client","client_secret":"baidu-secret"}`),
		),
	)
	if rec.Code != http.StatusOK {
		t.Fatalf("baidu auth-url failed: %d %s", rec.Code, rec.Body.String())
	}
	var startResp struct {
		Data struct {
			AuthURL string `json:"auth_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &startResp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(startResp.Data.AuthURL, "openapi.baidu.com/oauth/2.0/authorize") ||
		!strings.Contains(startResp.Data.AuthURL, "scope=basic%2Cnetdisk") {
		t.Fatalf("unexpected baidu auth-url response: %s", startResp.Data.AuthURL)
	}
}

func TestICloudDriveOAuthEndpointsValidation(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(
		rec,
		httptest.NewRequest(
			http.MethodPost,
			"/api/v1/remotes/oauth/iclouddrive/start",
			strings.NewReader(`{"apple_id":"","password":""}`),
		),
	)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_ICLOUD_AUTH") {
		t.Fatalf("expected 400 INVALID_ICLOUD_AUTH, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(
		rec,
		httptest.NewRequest(
			http.MethodPost,
			"/api/v1/remotes/oauth/iclouddrive/step",
			strings.NewReader(`{"session_id":"missing-session","result":"123456"}`),
		),
	)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "SESSION_EXPIRED") {
		t.Fatalf("expected 400 SESSION_EXPIRED, got %d: %s", rec.Code, rec.Body.String())
	}
}
