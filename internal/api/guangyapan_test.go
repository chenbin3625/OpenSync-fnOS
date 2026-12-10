package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/guangyapan"
)

func TestGuangYaPanVerifyCreateAndTestRemote(t *testing.T) {
	srv, st, cipher, handler := newDriversTestServer(t)
	provider.RegisterGuangYaPanOpener(NewGuangYaPanOpener())

	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/user/me":
			if r.Header.Get("Authorization") != "Bearer access-ok" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
				return
			}
			_, _ = w.Write([]byte(`{"sub":"sub-1","name":"光鸭用户","nickname":"小鸭"}`))
		case "/nd.bizassets.s/v1/get_assets":
			if r.Header.Get("Authorization") != "Bearer access-ok" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":401,"msg":"unauthorized"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"success","data":{"totalSpaceSize":2048,"usedSpaceSize":1024}}`))
		case "/nd.bizuserres.s/v1/file/get_file_list":
			if r.Header.Get("Authorization") != "Bearer access-ok" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":117,"msg":"无效token"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"success","data":{"total":1,"list":[{"fileId":"backup-id","fileName":"backup","resType":2,"utime":1700000000}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloud.Close()

	srv.guangyapanVerifyOptionsHook = func(opts *guangyapan.Options) {
		opts.APIBaseURL = cloud.URL
		opts.AccountBaseURL = cloud.URL
	}
	verifyBody := `{"access_token":"access-ok","proxy_url":"direct"}`
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/guangyapan/verify", strings.NewReader(verifyBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("guangyapan verify failed: %d %s", rec.Code, rec.Body.String())
	}
	var verified struct {
		Data struct {
			Valid      bool   `json:"valid"`
			Account    string `json:"account"`
			Nickname   string `json:"nickname"`
			Sub        string `json:"sub"`
			UsedBytes  int64  `json:"used_bytes"`
			TotalBytes int64  `json:"total_bytes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &verified); err != nil {
		t.Fatalf("decode verify response: %v", err)
	}
	if !verified.Data.Valid || verified.Data.Account != "光鸭用户" || verified.Data.Nickname != "小鸭" ||
		verified.Data.Sub != "sub-1" || verified.Data.UsedBytes != 1024 || verified.Data.TotalBytes != 2048 {
		t.Fatalf("unexpected verify response: %s", rec.Body.String())
	}

	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/guangyapan/verify", strings.NewReader(`{"proxy_url":"direct"}`)))
	if missing.Code != http.StatusBadRequest || !strings.Contains(missing.Body.String(), "GUANGYAPAN_CONFIG_INVALID") {
		t.Fatalf("expected GUANGYAPAN_CONFIG_INVALID, got %d %s", missing.Code, missing.Body.String())
	}

	empty := httptest.NewRecorder()
	handler.ServeHTTP(empty, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(`{"name":"空凭据","driver":"guangyapan","config":{}}`)))
	if empty.Code != http.StatusBadRequest || !strings.Contains(empty.Body.String(), "INVALID_GUANGYAPAN_CONFIG") {
		t.Fatalf("expected INVALID_GUANGYAPAN_CONFIG, got %d %s", empty.Code, empty.Body.String())
	}

	createBody := fmt.Sprintf(`{
		"name":"光鸭测试",
		"driver":"guangyapan",
		"proxy_url":"direct",
		"config":{
			"access_token":"access-ok",
			"api_base_url":%q,
			"account_base_url":%q,
			"root_path":"/backup"
		}
	}`, cloud.URL, cloud.URL)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(createBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create guangyapan remote failed: %d %s", rec.Code, rec.Body.String())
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
	if created.Data.ID == "" || created.Data.Driver != "guangyapan" || created.Data.RateLimitQPS != 2.0 {
		t.Fatalf("unexpected created remote: %+v", created.Data)
	}
	if created.Data.Config["access_token"] != "********" {
		t.Fatalf("access_token was not masked: %+v", created.Data.Config)
	}

	rem, err := st.GetRemote(context.Background(), cipher, created.Data.ID)
	if err != nil {
		t.Fatalf("GetRemote: %v", err)
	}
	if rem.Config["access_token"] != "access-ok" || rem.Config["root_path"] != "/backup" {
		t.Fatalf("stored config mismatch: %+v", rem.Config)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/"+created.Data.ID+"/test", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("test guangyapan remote failed: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"sub":"sub-1"`) {
		t.Fatalf("unexpected test response: %s", rec.Body.String())
	}
}

func TestGuangYaPanVerifyRejectsMissingRootFolder(t *testing.T) {
	srv, _, _, handler := newDriversTestServer(t)
	provider.RegisterGuangYaPanOpener(NewGuangYaPanOpener())

	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/user/me":
			_, _ = w.Write([]byte(`{"sub":"sub-1","name":"光鸭用户"}`))
		case "/nd.bizuserres.s/v1/file/get_file_list":
			_, _ = w.Write([]byte(`{"code":1,"msg":"文件不存在"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloud.Close()

	srv.guangyapanVerifyOptionsHook = func(opts *guangyapan.Options) {
		opts.APIBaseURL = cloud.URL
		opts.AccountBaseURL = cloud.URL
	}
	rec := httptest.NewRecorder()
	body := `{"access_token":"access-ok","root_folder_id":"missing","proxy_url":"direct"}`
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/guangyapan/verify", strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "GUANGYAPAN_ROOT_NOT_FOUND") {
		t.Fatalf("expected GUANGYAPAN_ROOT_NOT_FOUND, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestGuangYaPanDeviceAuthQRFlow(t *testing.T) {
	srv, _, _, handler := newDriversTestServer(t)

	var (
		mu        sync.Mutex
		confirmed bool
		denied    bool
	)
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/auth/device/code":
			_, _ = w.Write([]byte(`{
				"device_code":"device-code-1",
				"user_code":"ABCD-EFGH",
				"verification_uri":"https://guangyapan.example/device",
				"verification_uri_complete":"https://guangyapan.example/device?code=ABCD-EFGH",
				"expires_in":300,
				"interval":1
			}`))
		case "/v1/auth/token":
			mu.Lock()
			isConfirmed, isDenied := confirmed, denied
			mu.Unlock()
			if isDenied {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"access_denied","error_description":"用户拒绝授权"}`))
				return
			}
			if !isConfirmed {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"authorization_pending","error_description":"等待确认"}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"access_token":"access-confirmed",
				"refresh_token":"refresh-confirmed",
				"token_type":"Bearer",
				"expires_in":3600,
				"sub":"sub-confirmed"
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloud.Close()

	var seenClientID string
	srv.guangyapanDeviceAuthConfigHook = func(cfg *guangyapan.DeviceAuthConfig) {
		seenClientID = cfg.ClientID
		cfg.AccountBaseURL = cloud.URL
	}

	start := func() (string, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/guangyapan/qr/start", strings.NewReader(`{"client_id":"test-client-id","proxy_url":"direct"}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("qr start failed: %d %s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode qr start: %v", err)
		}
		sid, _ := payload.Data["session_id"].(string)
		if sid == "" || payload.Data["qr_code_url"] == "" || payload.Data["qr_code_image"] == "" {
			t.Fatalf("missing qr session fields: %s", rec.Body.String())
		}
		return sid, payload.Data
	}

	sid, startData := start()
	if seenClientID != "test-client-id" {
		t.Fatalf("client_id was not passed to device auth: %q", seenClientID)
	}
	if startData["expires_in"].(float64) != 300 {
		t.Fatalf("unexpected expires_in: %v", startData["expires_in"])
	}
	poll := func(sid string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/remotes/guangyapan/qr/"+sid, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("qr poll failed: %d %s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode qr poll: %v", err)
		}
		return payload.Data
	}

	if status := poll(sid)["status"]; status != "waiting" {
		t.Fatalf("expected waiting, got %v", status)
	}
	mu.Lock()
	confirmed = true
	mu.Unlock()
	confirmedData := poll(sid)
	if confirmedData["status"] != "confirmed" ||
		confirmedData["access_token"] != "access-confirmed" ||
		confirmedData["refresh_token"] != "refresh-confirmed" ||
		confirmedData["sub"] != "sub-confirmed" ||
		confirmedData["token_expires_at"] == "" {
		t.Fatalf("unexpected confirmed response: %+v", confirmedData)
	}

	mu.Lock()
	confirmed = false
	denied = true
	mu.Unlock()
	deniedSID, _ := start()
	if status := poll(deniedSID)["status"]; status != "denied" {
		t.Fatalf("expected denied, got %v", status)
	}

	mu.Lock()
	denied = false
	mu.Unlock()
	cancelSID, _ := start()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/remotes/guangyapan/qr/"+cancelSID, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), cancelSID) {
		t.Fatalf("qr cancel failed: %d %s", rec.Code, rec.Body.String())
	}
	if status := poll(cancelSID)["status"]; status != "expired" {
		t.Fatalf("expected expired after cancel, got %v", status)
	}
}
