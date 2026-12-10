package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
}
