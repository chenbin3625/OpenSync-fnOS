package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/cloud139"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/pan123"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/quark"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/s3"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func newDriversTestServer(t *testing.T) (*Server, *store.Store, *config.Cipher, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	provider.RegisterQuarkOpener(NewQuarkOpener())
	provider.RegisterPan123Opener(NewPan123Opener())
	provider.RegisterCloud139Opener(NewCloud139Opener())
	provider.RegisterWPSOpener(NewWPSOpener())
	provider.RegisterS3Opener(NewS3Opener())
	provider.RegisterXunleiOpener(NewXunleiOpener())
	factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, func(remoteID string, revision int64, expected, changes map[string]string) error {
		return st.UpdateRemoteConfig(context.Background(), cipher, remoteID, revision, expected, changes)
	})

	srv := NewServer(true, "/app/opensync", st, cipher, fnos.NewManager(true, []string{dir}))
	srv.SetRuntime(factory, nil)
	t.Cleanup(func() { srv.Close() })

	return srv, st, cipher, srv.Handler()
}

func TestWopanRemoteCreateTestBrowseAndReauth(t *testing.T) {
	srv, st, cipher, handler := newDriversTestServer(t)
	srv.factory.SetWopanOpener(NewWopanOpener())
	var refreshes atomic.Int32
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.UserAgent(), "Mozilla/5.0") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var data any
		switch r.URL.Path {
		case "/api-user/dispatcher":
			refreshes.Add(1)
			data = map[string]any{"access_token": "mock-rotated-access-token", "refresh_token": "mock-rotated-refresh-token", "expires_in": 3600}
		case "/wohome/dispatcher":
			if r.Header.Get("Accesstoken") != "mock-rotated-access-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			data = map[string]any{"files": []map[string]any{{
				"id": "folder-id", "fid": "0", "name": "备份", "type": 0, "size": 0, "createTime": "20261209120000",
			}}}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"STATUS": "200", "RSP": map[string]any{"RSP_CODE": "0000", "DATA": data}})
	}))
	defer cloud.Close()
	ctx := context.Background()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
	for _, config := range []string{
		`{}`,
		`{"refresh_token":" ******** ","access_token":"****************"}`,
		`{"refresh_token":"mock-refresh-token","access_token":"short"}`,
		`{"refresh_token":"mock-refresh-token","root_folder_id":"/a/b"}`,
		`{"refresh_token":"mock-refresh-token","family_id":".."}`,
	} {
		body := fmt.Sprintf(`{"driver":"wopan","name":"沃盘","config":%s}`, config)
		if rec := request(http.MethodPost, "/api/v1/remotes", body); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_WOPAN_CONFIG") {
			t.Fatalf("invalid configuration should fail on create: %d %s", rec.Code, rec.Body.String())
		}
	}
	create := fmt.Sprintf(`{"driver":"wopan","name":"沃盘","proxy_url":"direct","rate_limit_qps":100,"config":{"refresh_token":"mock-initial-refresh-token","api_base_url":%q}}`, cloud.URL)
	rec := request(http.MethodPost, "/api/v1/remotes", create)
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code != http.StatusCreated || created.Data.Config["refresh_token"] != "********" {
		t.Fatalf("create: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	base := "/api/v1/remotes/" + created.Data.ID
	rem, err := st.GetRemote(ctx, cipher, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := srv.probeRemoteConnection(ctx, rem, "direct", false); !errors.Is(err, provider.ErrAuthExpired) || refreshes.Load() != 0 {
		t.Fatalf("proxy probe consumed refresh token: %v", err)
	}
	rec = request(http.MethodPost, base+"/test", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("connection test: %d %s", rec.Code, rec.Body.String())
	}
	rem, err = st.GetRemote(ctx, cipher, created.Data.ID)
	if err != nil || rem.Config["refresh_token"] != "mock-rotated-refresh-token" || rem.Config["access_token"] != "mock-rotated-access-token" || rem.Config["token_expires_at"] == "" {
		t.Fatalf("rotated credentials were not persisted: %v", err)
	}
	rec = request(http.MethodGet, base+"/browse?path=/", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "备份") || refreshes.Load() != 1 {
		t.Fatalf("browse refreshed connection: %d %s", rec.Code, rec.Body.String())
	}
	for _, config := range []string{`{"access_token":"short"}`, `{"root_folder_id":"../file"}`, `{"family_id":"group/subgroup"}`} {
		if rec := request(http.MethodPut, base, `{"config":`+config+`}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid configuration should fail on edit: %d %s", rec.Code, rec.Body.String())
		}
	}
	rec = request(http.MethodPut, base, `{"preserve_sync_history":true,"config":{"refresh_token":" ******** ","access_token":"[REDACTED]"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("edit with masked credentials: %d %s", rec.Code, rec.Body.String())
	}
	rem, err = st.GetRemote(ctx, cipher, created.Data.ID)
	if err != nil || rem.Config["refresh_token"] != "mock-rotated-refresh-token" || rem.Config["access_token"] != "mock-rotated-access-token" || rem.Config["token_expires_at"] == "" {
		t.Fatalf("masked edit damaged persisted credentials: %v", err)
	}
	rec = request(http.MethodPut, base, `{"preserve_sync_history":true,"config":{"refresh_token":"mock-updated-refresh-token","access_token":"********","token_expires_at":" ******** ","root_folder_id":"0","family_id":"","user_agent":"browser"}}`)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "mock-updated-refresh-token") {
		t.Fatalf("update refresh token: %d %s", rec.Code, rec.Body.String())
	}
	rem, err = st.GetRemote(ctx, cipher, created.Data.ID)
	if err != nil || rem.Config["refresh_token"] != "mock-updated-refresh-token" || rem.Config["access_token"] != "" || rem.Config["token_expires_at"] != "" {
		t.Fatalf("credential edit retained a stale access token: %v", err)
	}

	accessOnly := fmt.Sprintf(`{"driver":"wopan","name":"沃盘短期连接","proxy_url":"direct","config":{"refresh_token":"********","access_token":" mock-rotated-access-token ","api_base_url":%q}}`, cloud.URL)
	rec = request(http.MethodPost, "/api/v1/remotes", accessOnly)
	created.Data = store.Remote{}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code != http.StatusCreated || created.Data.Config["access_token"] != "********" || created.Data.RateLimitQPS != 3 {
		t.Fatalf("access-only create: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	rem, err = st.GetRemote(ctx, cipher, created.Data.ID)
	if err != nil || rem.Config["access_token"] != "mock-rotated-access-token" || rem.Config["refresh_token"] != "" {
		t.Fatalf("access-only credentials saved incorrectly: %v", err)
	}
	if _, _, err := srv.probeRemoteConnection(ctx, rem, "direct", false); err != nil || refreshes.Load() != 1 {
		t.Fatalf("read-only connection probe with valid access token: %v", err)
	}
}

func TestBaiduPanReauthClearsStaleAccessToken(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}

	rec := request(http.MethodPost, "/api/v1/remotes",
		`{"driver":"baidupan","name":"百度","config":{"client_id":"client","client_secret":"secret","refresh_token":"old-refresh","access_token":"old-access","token_expires_at":"2026-01-01T00:00:00Z"}}`)
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	base := "/api/v1/remotes/" + created.Data.ID
	if rec := request(http.MethodPut, base, `{"config":{"refresh_token":"new-refresh"}}`); rec.Code != http.StatusOK {
		t.Fatalf("update refresh token: %d %s", rec.Code, rec.Body.String())
	}
	rem, err := st.GetRemote(context.Background(), cipher, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rem.Config["refresh_token"] != "new-refresh" || rem.Config["access_token"] != "" || rem.Config["token_expires_at"] != "" {
		t.Fatalf("reauth retained stale credentials: %+v", rem.Config)
	}
}

func TestPan115ConfigValidationUsesMergedConfig(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	ctx := context.Background()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}

	rec := request(http.MethodPost, "/api/v1/remotes",
		`{"driver":"pan115","name":"115","config":{"access_token":"old-access","refresh_token":"old-refresh","token_expires_at":"2026-12-11T00:00:00Z"}}`)
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	base := "/api/v1/remotes/" + created.Data.ID

	if rec := request(http.MethodPut, base, `{"config":{"root_folder_id":"42"}}`); rec.Code != http.StatusOK {
		t.Fatalf("update with stored credentials: %d %s", rec.Code, rec.Body.String())
	}
	rem, err := st.GetRemote(ctx, cipher, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rem.Config["access_token"] != "old-access" || rem.Config["refresh_token"] != "old-refresh" || rem.Config["root_folder_id"] != "42" {
		t.Fatalf("stored credentials were not preserved: %+v", rem.Config)
	}

	if rec := request(http.MethodPut, base, `{"config":{"token_expires_at":"tomorrow"}}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "must be RFC3339") {
		t.Fatalf("invalid expiry should fail validation: %d %s", rec.Code, rec.Body.String())
	}
	if rec := request(http.MethodPost, "/api/v1/remotes",
		`{"driver":"pan115","name":"empty","config":{"root_folder_id":"0"}}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_PAN115_CONFIG") {
		t.Fatalf("create without credentials should fail: %d %s", rec.Code, rec.Body.String())
	}

	if err := st.CreateRemote(ctx, cipher, store.Remote{
		ID: "pan115-stale", Name: "stale", Driver: "pan115", Config: map[string]string{},
	}); err != nil {
		t.Fatal(err)
	}
	if rec := request(http.MethodPut, "/api/v1/remotes/pan115-stale", `{"config":{"root_folder_id":"1"}}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "requires access_token or refresh_token") {
		t.Fatalf("stored invalid config should not be bypassed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestDriversSystemInfoAndRemoteCRUDMasking(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	ctx := context.Background()

	// 1. /api/v1/system/info advertises all supported drivers.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/info", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("system/info failed: %d %s", rec.Code, rec.Body.String())
	}
	var sysInfo struct {
		Data struct {
			SupportedDrivers []string `json:"supported_drivers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sysInfo); err != nil {
		t.Fatalf("decode system/info: %v", err)
	}
	wantDrivers := map[string]bool{
		"webdav": true, "quark": true, "uc": true, "pan123": true,
		"cloud189": true, "cloud139": true, "wopan": true, "pan115": true, "aliyundrive": true, "baidupan": true, "ctfile": true,
		"huaweidrive": true, "wps": true, "xunlei": true, "guangyapan": true, "pikpak": true, "onedrive": true, "gdrive": true,
		"dropbox": true, "mega": true, "pcloud": true, "iclouddrive": true, "sftp": true, "smb": true, "s3": true,
		"box": true, "azureblob": true, "seafile": true,
	}
	if len(sysInfo.Data.SupportedDrivers) != len(wantDrivers) {
		t.Fatalf("unexpected supported_drivers: %v", sysInfo.Data.SupportedDrivers)
	}
	for _, d := range sysInfo.Data.SupportedDrivers {
		if !wantDrivers[d] {
			t.Fatalf("unexpected driver %q in %v", d, sysInfo.Data.SupportedDrivers)
		}
	}

	// 2. Create UC Pan remote -> defaults QPS=2.0 and masks cookie.
	ucPayload := `{"name":"我的 UC 网盘","driver":"uc","proxy_url":"direct","config":{"cookie":"__pus=uc1; __puus=uc2","root_folder_id":"dir-99"}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(ucPayload)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create uc remote failed: %d %s", rec.Code, rec.Body.String())
	}
	var ucResp struct {
		Data store.Remote `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &ucResp)
	if ucResp.Data.Driver != "uc" || ucResp.Data.RateLimitQPS != 2.0 {
		t.Fatalf("unexpected uc remote defaults: %+v", ucResp.Data)
	}
	if ucResp.Data.Config["cookie"] != "********" || ucResp.Data.Config["root_folder_id"] != "dir-99" {
		t.Fatalf("unexpected masked uc config: %+v", ucResp.Data.Config)
	}

	// 3. Create 123Pan remote -> defaults QPS=3.0 and masks all secret fields.
	panPayload := `{"name":"我的 123 云盘","driver":"pan123","proxy_url":"direct","config":{"protocol":"open_api","client_id":"cid-1","client_secret":"sec-1","access_token":"tok-1","web_user":"13800138000","web_password":"wpass","direct_link_key":"dlkey","root_folder_id":"0"}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(panPayload)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create pan123 remote failed: %d %s", rec.Code, rec.Body.String())
	}
	var panResp struct {
		Data store.Remote `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &panResp)
	if panResp.Data.Driver != "pan123" || panResp.Data.RateLimitQPS != 3.0 {
		t.Fatalf("unexpected pan123 remote defaults: %+v", panResp.Data)
	}
	for _, k := range []string{"client_secret", "access_token", "web_password", "direct_link_key"} {
		if panResp.Data.Config[k] != "********" {
			t.Fatalf("expected pan123 field %q masked, got %q", k, panResp.Data.Config[k])
		}
	}

	// 4. Update 123Pan remote with empty / masked secrets -> MUST preserve original stored secrets.
	updBody := `{"name":"123 云盘重命名","config":{"client_id":"cid-1","client_secret":"","access_token":"********","web_password":"","direct_link_key":""}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+panResp.Data.ID, strings.NewReader(updBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("update pan123 remote failed: %d %s", rec.Code, rec.Body.String())
	}
	stored, err := st.GetRemote(ctx, cipher, panResp.Data.ID)
	if err != nil {
		t.Fatalf("GetRemote pan123: %v", err)
	}
	if stored.Name != "123 云盘重命名" ||
		stored.Config["client_secret"] != "sec-1" ||
		stored.Config["access_token"] != "tok-1" ||
		stored.Config["web_password"] != "wpass" ||
		stored.Config["direct_link_key"] != "dlkey" {
		t.Fatalf("pan123 secrets were not preserved on update: %+v", stored.Config)
	}

	// 4b. Create Cloud189, Pan115, AliyunDrive, BaiduPan remotes -> verify default QPS and secret masking.
	cloudCases := []struct {
		name         string
		payload      string
		wantDriver   string
		wantQPS      float64
		maskedKeys   []string
		unmaskedKeys map[string]string
	}{
		{
			name:         "cloud189",
			payload:      `{"name":"家庭天翼云","driver":"cloud189","proxy_url":"direct","config":{"type":"personal","username":"13800138000","password":"pw189","refresh_token":"rt189","session_key":"sk189","session_secret":"ss189","root_folder_id":"-11"}}`,
			wantDriver:   "cloud189",
			wantQPS:      3.0,
			maskedKeys:   []string{"password", "refresh_token", "session_key", "session_secret"},
			unmaskedKeys: map[string]string{"username": "13800138000", "type": "personal"},
		},
		{
			name:         "cloud139",
			payload:      `{"name":"中国移动云盘","driver":"cloud139","proxy_url":"direct","config":{"authorization":"cGM6MTM4MDAxMzgwMDA6dG9rMWx8MnwxODkzNDU2MDAwMDAw","root_folder_id":"/","client_type":"pc","remove_way":"trash"}}`,
			wantDriver:   "cloud139",
			wantQPS:      3.0,
			maskedKeys:   []string{"authorization"},
			unmaskedKeys: map[string]string{"root_folder_id": "/", "client_type": "pc", "remove_way": "trash"},
		},
		{
			name:         "pan115",
			payload:      `{"name":"我的115","driver":"pan115","proxy_url":"direct","config":{"client_id":"app115","access_token":"at115","refresh_token":"rt115","root_folder_id":"0"}}`,
			wantDriver:   "pan115",
			wantQPS:      1.5,
			maskedKeys:   []string{"access_token", "refresh_token"},
			unmaskedKeys: map[string]string{"client_id": "app115", "root_folder_id": "0"},
		},
		{
			name:         "aliyundrive",
			payload:      `{"name":"阿里云盘资源库","driver":"aliyundrive","proxy_url":"direct","config":{"drive_type":"resource","client_id":"cid-ali","client_secret":"sec-ali","refresh_token":"rt-ali","api_url_address":"https://api.oplist.org/alicloud/renewapi"}}`,
			wantDriver:   "aliyundrive",
			wantQPS:      3.0,
			maskedKeys:   []string{"client_secret", "refresh_token"},
			unmaskedKeys: map[string]string{"drive_type": "resource", "api_url_address": "https://api.oplist.org/alicloud/renewapi"},
		},
		{
			name:         "baidupan",
			payload:      `{"name":"百度网盘备份","driver":"baidupan","proxy_url":"direct","config":{"client_id":"ak-bd","client_secret":"sk-bd","refresh_token":"rt-bd","root_path":"/apps/opensync","api_url_address":"https://api.oplist.org/baiduyun/renewapi"}}`,
			wantDriver:   "baidupan",
			wantQPS:      3.0,
			maskedKeys:   []string{"client_secret", "refresh_token"},
			unmaskedKeys: map[string]string{"root_path": "/apps/opensync", "api_url_address": "https://api.oplist.org/baiduyun/renewapi"},
		},
		{
			name:         "huaweidrive",
			payload:      `{"name":"我的华为云空间","driver":"huaweidrive","proxy_url":"direct","config":{"client_id":"app","client_secret":"secret","token":"{\"refresh_token\":\"refresh\"}","root_folder_id":"folder-id"}}`,
			wantDriver:   "huaweidrive",
			wantQPS:      3.0,
			maskedKeys:   []string{"client_secret", "token"},
			unmaskedKeys: map[string]string{"client_id": "app", "root_folder_id": "folder-id"},
		},
	}
	for _, tc := range cloudCases {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(tc.payload)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s remote failed: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		var resp struct {
			Data store.Remote `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode %s remote: %v", tc.name, err)
		}
		if resp.Data.Driver != tc.wantDriver || resp.Data.RateLimitQPS != tc.wantQPS {
			t.Fatalf("unexpected %s defaults: driver=%q qps=%v", tc.name, resp.Data.Driver, resp.Data.RateLimitQPS)
		}
		for _, k := range tc.maskedKeys {
			if resp.Data.Config[k] != "********" {
				t.Fatalf("expected %s field %q masked, got %q", tc.name, k, resp.Data.Config[k])
			}
		}
		for k, want := range tc.unmaskedKeys {
			if resp.Data.Config[k] != want {
				t.Fatalf("expected %s field %q=%q, got %q", tc.name, k, want, resp.Data.Config[k])
			}
		}
	}

	// 5. SFTP validation, masking, and secret preservation on update.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(`{"name":"Bad SFTP","driver":"sftp","config":{"host":"nas.local"}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for SFTP without user, got %d %s", rec.Code, rec.Body.String())
	}

	sftpPayload := `{"name":"家庭 SFTP","driver":"sftp","proxy_url":"direct","config":{"host":"192.168.1.20","port":"2222","user":"alice","pass":"sftp-pw","key_pem":"-----BEGIN KEY-----\nABC\n-----END KEY-----","key_file_pass":"pem-pw"}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(sftpPayload)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create sftp remote failed: %d %s", rec.Code, rec.Body.String())
	}
	var sftpResp struct {
		Data store.Remote `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sftpResp)
	for _, k := range []string{"pass", "key_pem", "key_file_pass"} {
		if sftpResp.Data.Config[k] != "********" {
			t.Fatalf("expected sftp field %q masked, got %q", k, sftpResp.Data.Config[k])
		}
	}
	sftpUpd := `{"name":"家庭 SFTP 2","config":{"host":"192.168.1.20","port":"2222","user":"alice","pass":"","key_pem":"********","key_file_pass":""}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+sftpResp.Data.ID, strings.NewReader(sftpUpd)))
	if rec.Code != http.StatusOK {
		t.Fatalf("update sftp remote failed: %d %s", rec.Code, rec.Body.String())
	}
	storedSFTP, err := st.GetRemote(ctx, cipher, sftpResp.Data.ID)
	if err != nil {
		t.Fatalf("GetRemote sftp: %v", err)
	}
	if storedSFTP.Config["pass"] != "sftp-pw" ||
		storedSFTP.Config["key_pem"] != "-----BEGIN KEY-----\nABC\n-----END KEY-----" ||
		storedSFTP.Config["key_file_pass"] != "pem-pw" {
		t.Fatalf("sftp secrets were not preserved on update: %+v", storedSFTP.Config)
	}

	// Invalid fingerprints, missing required fields, and inconsistent auth must
	// be rejected instead of silently degrading to an unpinned connection.
	for _, upd := range []string{
		`{"config":{"host_keys":"SHA256:invalid-fingerprint"}}`,
		`{"config":{"host":""}}`,
		`{"config":{"user":""}}`,
	} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+sftpResp.Data.ID, strings.NewReader(upd)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid SFTP update %s, got %d %s", upd, rec.Code, rec.Body.String())
		}
	}
	storedSFTP, err = st.GetRemote(ctx, cipher, sftpResp.Data.ID)
	if err != nil || storedSFTP.Config["pass"] != "sftp-pw" || storedSFTP.Config["key_pem"] == "" {
		t.Fatalf("invalid update changed stored SFTP config: %+v err=%v", storedSFTP.Config, err)
	}

	// Switching to password-only auth must remove stale key material so the
	// stored config matches what the user selected and what test/run will use.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+sftpResp.Data.ID, strings.NewReader(`{"config":{"auth_mode":"password"}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("switch sftp auth mode failed: %d %s", rec.Code, rec.Body.String())
	}
	storedSFTP, err = st.GetRemote(ctx, cipher, sftpResp.Data.ID)
	if err != nil {
		t.Fatalf("GetRemote sftp after auth switch: %v", err)
	}
	if storedSFTP.Config["auth_mode"] != "password" || storedSFTP.Config["pass"] != "sftp-pw" ||
		storedSFTP.Config["key_pem"] != "" || storedSFTP.Config["key_file_pass"] != "" {
		t.Fatalf("sftp password auth mode left stale key material: %+v", storedSFTP.Config)
	}

	// Clearing host_keys explicitly keeps the remote unpinned.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+sftpResp.Data.ID, strings.NewReader(`{"config":{"host_keys":""}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("clear sftp host_keys failed: %d %s", rec.Code, rec.Body.String())
	}
	storedSFTP, err = st.GetRemote(ctx, cipher, sftpResp.Data.ID)
	if err != nil || strings.TrimSpace(storedSFTP.Config["host_keys"]) != "" {
		t.Fatalf("expected explicit empty host_keys, got %+v err=%v", storedSFTP.Config, err)
	}

	for _, payload := range []string{
		`{"name":"Bad SFTP Auth","driver":"sftp","config":{"host":"nas.local","user":"alice","auth_mode":"password"}}`,
		`{"name":"Bad SFTP Pin","driver":"sftp","config":{"host":"nas.local","user":"alice","pass":"pw","host_keys":"SHA256:invalid-fingerprint"}}`,
	} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(payload)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid SFTP create %s, got %d %s", payload, rec.Code, rec.Body.String())
		}
	}

	// 6. SMB validation, masking, and secret preservation on update.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(`{"name":"Bad SMB","driver":"smb","config":{"user":"guest"}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for SMB without host, got %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(`{"name":"Bad SMB Port","driver":"smb","config":{"host":"192.168.1.30","port":"70000"}}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "1~65535") {
		t.Fatalf("expected 400 for SMB invalid port, got %d %s", rec.Code, rec.Body.String())
	}

	smbPayload := `{"name":"局域网 SMB","driver":"smb","proxy_url":"direct","config":{"host":"192.168.1.30","user":"nas","pass":"smb-pw","domain":"WORKGROUP"}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(smbPayload)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create smb remote failed: %d %s", rec.Code, rec.Body.String())
	}
	var smbResp struct {
		Data store.Remote `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &smbResp)
	if smbResp.Data.Config["pass"] != "********" {
		t.Fatalf("expected smb pass masked, got %q", smbResp.Data.Config["pass"])
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+smbResp.Data.ID, strings.NewReader(`{"config":{"host":"192.168.1.30","user":"nas","pass":""}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("update smb remote failed: %d %s", rec.Code, rec.Body.String())
	}
	for _, badConfig := range []string{
		`{"config":{"host":""}}`,
		`{"config":{"host":"192.168.1.30","port":"smb"}}`,
		`{"config":{"host":"smb://192.168.1.30"}}`,
	} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+smbResp.Data.ID, strings.NewReader(badConfig)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for SMB update %s, got %d %s", badConfig, rec.Code, rec.Body.String())
		}
	}
	storedSMB, err := st.GetRemote(ctx, cipher, smbResp.Data.ID)
	if err != nil || storedSMB.Config["pass"] != "smb-pw" {
		t.Fatalf("smb pass was not preserved on update: %+v err=%v", storedSMB.Config, err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(
		`{"remote_id":"`+smbResp.Data.ID+`","local_path":"/tmp/smb-task","remote_path":"/"}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "共享名称") {
		t.Fatalf("expected 400 for SMB task root without share, got %d %s", rec.Code, rec.Body.String())
	}

	// 7. S3 validation, masking, and secret preservation on update.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(`{"name":"Bad S3","driver":"s3","config":{"bucket":"b1","access_key_id":"AK"}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for S3 without secret_access_key, got %d %s", rec.Code, rec.Body.String())
	}

	s3Payload := `{"name":"我的 MinIO","driver":"s3","proxy_url":"direct","config":{"provider":"Minio","endpoint":"http://127.0.0.1:9000","region":"us-east-1","bucket":"photos","access_key_id":"AK123","secret_access_key":"SK456","session_token":"ST789"}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(s3Payload)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create s3 remote failed: %d %s", rec.Code, rec.Body.String())
	}
	var s3Resp struct {
		Data store.Remote `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &s3Resp)
	for _, k := range []string{"secret_access_key", "session_token"} {
		if s3Resp.Data.Config[k] != "********" {
			t.Fatalf("expected s3 field %q masked, got %q", k, s3Resp.Data.Config[k])
		}
	}
	s3Upd := `{"name":"我的 MinIO 2","config":{"bucket":"photos","access_key_id":"AK123","secret_access_key":"","session_token":"********"}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+s3Resp.Data.ID, strings.NewReader(s3Upd)))
	if rec.Code != http.StatusOK {
		t.Fatalf("update s3 remote failed: %d %s", rec.Code, rec.Body.String())
	}
	storedS3, err := st.GetRemote(ctx, cipher, s3Resp.Data.ID)
	if err != nil {
		t.Fatalf("GetRemote s3: %v", err)
	}
	if storedS3.Config["secret_access_key"] != "SK456" || storedS3.Config["session_token"] != "ST789" {
		t.Fatalf("s3 secrets were not preserved on update: %+v", storedS3.Config)
	}
}

func TestUCVerifyAndTestConnectionEndpoints(t *testing.T) {
	srv, st, cipher, handler := newDriversTestServer(t)

	var rootProbes atomic.Int32
	ucSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("pr") != "UCBrowser" || query.Get("fr") != "pc" || !query.Has("uc_param_str") ||
			r.Header.Get("Origin") != "https://drive.uc.cn" || r.Referer() != "https://drive.uc.cn/" || r.UserAgent() != "OpenSync UC test" {
			t.Errorf("unexpected UC protocol on %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/1/clouddrive/member":
			if cookie, err := r.Cookie("__puus"); err != nil || cookie.Value != "uc-rotated-999" {
				http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "uc-rotated-999", Path: "/"})
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0,
				"data": map[string]any{
					"nickname":       "UC用户",
					"member_type":    "VIP",
					"use_capacity":   1024,
					"total_capacity": 8192,
				},
			})
		case "/1/clouddrive/file/sort":
			rootProbes.Add(1)
			if cookie, err := r.Cookie("__puus"); err != nil || cookie.Value != "uc-rotated-999" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch query.Get("pdir_fid") {
			case "uc-root-dir":
				_, _ = io.WriteString(w, `{"status":200,"code":0,"data":{"list":[]},"metadata":{"_total":0}}`)
			case "limited-dir":
				w.Header().Set("Retry-After", "60")
				_, _ = io.WriteString(w, `{"status":200,"code":31023,"message":"请求过于频繁"}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ucSrv.Close()

	var gotQPS float64
	srv.quarkVerifyConfigHook = func(cfg *quark.Config) { gotQPS = cfg.RateLimitQPS }
	verify := func(root string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"cookie":"Cookie: __pus=abc; __puus=old;","provider":"uc","root_folder_id":%q,"proxy_url":"direct","base_url":%q,"user_agent":"OpenSync UC test","insecure_skip_verify":true,"rate_limit_qps":40}`, root, ucSrv.URL)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/quark/verify", strings.NewReader(body)))
		return rec
	}
	rec := verify("uc-root-dir")
	if rec.Code != http.StatusOK {
		t.Fatalf("uc verify failed: %d %s", rec.Code, rec.Body.String())
	}
	if gotQPS != 40 || rootProbes.Load() == 0 {
		t.Fatalf("manual verify used QPS=%v with %d root probes", gotQPS, rootProbes.Load())
	}
	var verifyResp struct {
		Data struct {
			Valid           bool   `json:"valid"`
			Nickname        string `json:"nickname"`
			RefreshedCookie string `json:"refreshed_cookie"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &verifyResp)
	if !verifyResp.Data.Valid || verifyResp.Data.Nickname != "UC用户" || !strings.Contains(verifyResp.Data.RefreshedCookie, "__puus=uc-rotated-999") {
		t.Fatalf("unexpected uc verify response: %+v", verifyResp.Data)
	}
	if rec := verify("missing-dir"); rec.Code < http.StatusBadRequest || strings.Contains(rec.Body.String(), `"valid":true`) {
		t.Fatalf("manual verify accepted a missing UC root: %d %s", rec.Code, rec.Body.String())
	}
	if rec := verify("limited-dir"); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "60" {
		t.Fatalf("limited UC root verify = %d Retry-After=%q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}

	rem := store.Remote{
		ID:       "uc-rem-1",
		Name:     "UC Test",
		Driver:   "uc",
		ProxyURL: "direct",
		Config: map[string]string{
			"base_url":             ucSrv.URL,
			"cookie":               "__pus=abc; __puus=initial",
			"root_folder_id":       "uc-root-dir",
			"user_agent":           "OpenSync UC test",
			"insecure_skip_verify": "yes",
			"rate_limit_qps":       "80",
		},
	}
	if err := st.CreateRemote(context.Background(), cipher, rem); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/uc-rem-1/test", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("test uc remote failed: %d %s", rec.Code, rec.Body.String())
	}
	updated, err := st.GetRemote(context.Background(), cipher, "uc-rem-1")
	if err != nil || !strings.Contains(updated.Config["cookie"], "__puus=uc-rotated-999") {
		t.Fatalf("expected rotated UC cookie persisted, got %+v err=%v", updated.Config, err)
	}
	if pacer := srv.factory.PacerFor(rem.ID); pacer == nil || pacer.BaseQPS() != 80 {
		t.Fatalf("saved UC test did not apply legacy QPS 80 through the connection pacer")
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/uc-rem-1", strings.NewReader(`{"config":{"root_folder_id":"missing-dir"}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("save syntactically valid UC FID failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/uc-rem-1/test", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Fatalf("saved test accepted a missing UC root: %d %s", rec.Code, rec.Body.String())
	}
}

func TestUCRemoteConfigValidation(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
	const remotes = "/api/v1/remotes"
	for _, tc := range []struct{ name, config string }{
		{"missing cookie", `{}`},
		{"masked cookie", `{"cookie":"********"}`},
		{"missing login fields", `{"cookie":"lang=zh; theme=dark"}`},
		{"malformed cookie", `{"cookie":"__puus=sample\r\nX-Injected: true"}`},
		{"root path", `{"cookie":"__puus=sample","root_folder_id":"/folder/path"}`},
		{"invalid endpoint", `{"cookie":"__puus=sample","base_url":"https://example.invalid/api#"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"name":"UC","driver":"uc","config":%s}`, tc.config)
			if rec := request(http.MethodPost, remotes, payload); rec.Code != http.StatusBadRequest {
				t.Fatalf("invalid create = %d %s", rec.Code, rec.Body.String())
			}
		})
	}

	rec := request(http.MethodPost, remotes, `{"name":"UC","driver":"uc","config":{"cookie":"__pus=sample","root_folder_id":"root_A-123"}}`)
	var created struct{ Data store.Remote }
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil || created.Data.ID == "" {
		t.Fatalf("valid UC create = %d %s", rec.Code, rec.Body.String())
	}
	path := remotes + "/" + created.Data.ID
	for _, config := range []string{`{"cookie":"invalid"}`, `{"root_folder_id":"dir id"}`, `{"base_url":"ftp://example.invalid"}`} {
		if rec := request(http.MethodPut, path, `{"config":`+config+`}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid edit = %d %s", rec.Code, rec.Body.String())
		}
	}
	if rec := request(http.MethodPut, path, `{"config":{"cookie":"********","root_folder_id":"0"}}`); rec.Code != http.StatusOK {
		t.Fatalf("masked Cookie edit = %d %s", rec.Code, rec.Body.String())
	}
	if rec := request(http.MethodPut, path, `{"config":{"cookie":" ","root_folder_id":""}}`); rec.Code != http.StatusOK {
		t.Fatalf("clear root edit = %d %s", rec.Code, rec.Body.String())
	}
	stored, err := st.GetRemote(t.Context(), cipher, created.Data.ID)
	if err != nil || stored.Config["cookie"] != "__pus=sample" || stored.Config["root_folder_id"] != "" {
		t.Fatalf("UC edit did not clear the root while preserving the Cookie: %v", err)
	}
}

func TestUCFactoryPacesRequestsAcrossDirectAndCrypt(t *testing.T) {
	const totalRequests = 6
	requests := make(chan time.Time, totalRequests+1)
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.URL.Path != "/1/clouddrive/file/sort" || query.Get("pr") != "UCBrowser" || query.Get("pdir_fid") != "test-root" {
			t.Errorf("unexpected UC request: %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case requests <- time.Now():
		default:
			t.Error("too many UC requests")
		}
		page := query.Get("_page")
		_, _ = fmt.Fprintf(w, `{"code":0,"data":{"list":[{"fid":%q,"file_name":%q,"dir":true}]},"metadata":{"_total":3}}`, "dir-"+page, "folder-"+page)
	}))
	defer cloud.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	factory := provider.NewFactory(nil, nil, nil)
	factory.SetQuarkOpener(NewQuarkOpener())
	spec := provider.RemoteSpec{
		ID: "uc-request-qps", Driver: provider.DriverUC, ProxyURL: "direct", RateLimitQPS: 4,
		Config: map[string]string{"base_url": cloud.URL, "cookie": "__puus=test", "root_folder_id": "test-root", "provider": "quark"},
	}
	direct, err := factory.Open(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	spec.CryptEnabled = true
	spec.CryptConfig = map[string]string{"password": "fixture-secret", "filename_encryption": "off"}
	wrapped, err := factory.Open(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer wrapped.Close()
	for _, backend := range []provider.Backend{direct, wrapped} {
		if entries, err := backend.List(provider.WithFreshMetadata(ctx), ""); err != nil || len(entries) != 3 {
			t.Fatalf("UC list via %T = %d entries, %v", backend, len(entries), err)
		}
	}
	if len(requests) != totalRequests {
		t.Fatalf("UC sent %d requests, want %d", len(requests), totalRequests)
	}
	var times [totalRequests]time.Time
	for i := range times {
		times[i] = <-requests
	}
	// Four requests fit in the initial burst. The last two need 500 ms of refill.
	if elapsed := times[totalRequests-1].Sub(times[0]); elapsed < 400*time.Millisecond {
		t.Fatalf("six UC requests at 4 QPS finished in %v", elapsed)
	}
}

func TestQuarkQRAuthEndpointsLifecycle(t *testing.T) {
	srv, _, _, handler := newDriversTestServer(t)

	var pollStep atomic.Int32
	qrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cas/ajax/getTokenForQrcodeLogin":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 2000000,
				"data":   map[string]any{"members": map[string]any{"token": "qr-tok-abc"}},
			})
		case "/cas/ajax/getServiceTicketByQrcodeToken":
			step := pollStep.Add(1)
			if step == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": 50004001, "message": "waiting"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 2000000,
				"data":   map[string]any{"members": map[string]any{"service_ticket": "st-xyz"}},
			})
		case "/account/info":
			http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "qr-pus-1", Path: "/"})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"nickname": "扫码达人"},
			})
		case "/1/clouddrive/file/sort":
			http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "qr-puus-2", Path: "/"})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":   200,
				"code":     0,
				"metadata": map[string]any{"_total": 0},
				"data":     map[string]any{"list": []any{}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer qrSrv.Close()

	srv.quarkQRStartFn = func(ctx context.Context, cfg quark.Config) (*quark.QRAuthSession, error) {
		cfg.BaseURL = qrSrv.URL
		cfg.AccountURL = qrSrv.URL
		cfg.QRAuthURL = qrSrv.URL
		return quark.StartQRAuth(ctx, cfg)
	}

	// 1. Start QR session.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/quark/qr/start", strings.NewReader(`{"proxy_url":"direct"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("qr start failed: %d %s", rec.Code, rec.Body.String())
	}
	var startResp struct {
		Data struct {
			SessionID   string `json:"session_id"`
			QRCodeURL   string `json:"qr_code_url"`
			QRCodeImage string `json:"qr_code_image"`
			ExpiresIn   int    `json:"expires_in"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &startResp)
	if startResp.Data.SessionID == "" || !strings.HasPrefix(startResp.Data.QRCodeImage, "data:image/svg+xml;base64,") || startResp.Data.ExpiresIn <= 0 {
		t.Fatalf("unexpected qr start response: %+v", startResp.Data)
	}

	// 2. First poll -> waiting.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/remotes/quark/qr/"+startResp.Data.SessionID, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"waiting"`) {
		t.Fatalf("expected waiting poll, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. Second poll -> confirmed with exchanged cookie + nickname.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/remotes/quark/qr/"+startResp.Data.SessionID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("confirmed poll failed: %d %s", rec.Code, rec.Body.String())
	}
	var pollResp struct {
		Data struct {
			Status   string `json:"status"`
			Cookie   string `json:"cookie"`
			Nickname string `json:"nickname"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &pollResp)
	if pollResp.Data.Status != "confirmed" || pollResp.Data.Nickname != "扫码达人" ||
		!strings.Contains(pollResp.Data.Cookie, "__pus=qr-pus-1") ||
		!strings.Contains(pollResp.Data.Cookie, "__puus=qr-puus-2") {
		t.Fatalf("unexpected confirmed poll: %+v", pollResp.Data)
	}

	// 4. Subsequent poll on consumed session -> expired.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/remotes/quark/qr/"+startResp.Data.SessionID, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"expired"`) {
		t.Fatalf("expected expired on consumed session, got %d %s", rec.Code, rec.Body.String())
	}

	// 5. Start another session and explicitly DELETE cancel it.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/quark/qr/start", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("second qr start failed: %d", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &startResp)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/remotes/quark/qr/"+startResp.Data.SessionID, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), startResp.Data.SessionID) {
		t.Fatalf("qr cancel failed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPan123VerifyTestRemoteAndDiagnosticsRedaction(t *testing.T) {
	srv, st, cipher, handler := newDriversTestServer(t)

	panSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/access_token":
			var req struct {
				ClientID     string `json:"clientID"`
				ClientSecret string `json:"clientSecret"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.ClientSecret != "good-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "invalid credentials"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accessToken": "pan123-fresh-token",
					"expiredAt":   time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
				},
			})
		case "/api/v1/user/info":
			if r.Header.Get("Authorization") != "Bearer pan123-fresh-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"uid":            8888,
					"nickname":       "123用户",
					"spaceUsed":      2048,
					"spacePermanent": 10240,
					"spaceTemp":      0,
				},
			})
		case "/api/v2/file/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"lastFileId": -1,
					"fileList":   []any{},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer panSrv.Close()

	srv.pan123VerifyOptionsHook = func(opts *pan123.Options) {
		opts.OpenAPIBaseURL = panSrv.URL
	}

	// 1. Valid OpenAPI verify -> acquires token and returns quota + access_token.
	verifyReq := `{"protocol":"open_api","client_id":"cid-88","client_secret":"good-secret","root_folder_id":"0","proxy_url":"direct"}`
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/pan123/verify", bytes.NewBufferString(verifyReq)))
	if rec.Code != http.StatusOK {
		t.Fatalf("pan123 verify failed: %d %s", rec.Code, rec.Body.String())
	}
	var vResp struct {
		Data struct {
			Valid          bool   `json:"valid"`
			UID            int64  `json:"uid"`
			Nickname       string `json:"nickname"`
			UsedBytes      int64  `json:"used_bytes"`
			TotalBytes     int64  `json:"total_bytes"`
			AccessToken    string `json:"access_token"`
			TokenExpiresAt string `json:"token_expires_at"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &vResp)
	if !vResp.Data.Valid || vResp.Data.UID != 8888 || vResp.Data.Nickname != "123用户" ||
		vResp.Data.UsedBytes != 2048 || vResp.Data.TotalBytes != 10240 ||
		vResp.Data.AccessToken != "pan123-fresh-token" || vResp.Data.TokenExpiresAt == "" {
		t.Fatalf("unexpected pan123 verify response: %+v", vResp.Data)
	}

	// 2. Invalid secret -> HTTP 401 PAN123_AUTH_EXPIRED.
	badReq := `{"protocol":"open_api","client_id":"cid-88","client_secret":"wrong-secret","proxy_url":"direct"}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/pan123/verify", bytes.NewBufferString(badReq)))
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "PAN123_AUTH_EXPIRED") {
		t.Fatalf("expected 401 PAN123_AUTH_EXPIRED, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. Test saved 123Pan remote -> acquires & persists access_token to SQLite.
	rem := store.Remote{
		ID:       "pan123-rem-1",
		Name:     "123Pan Saved",
		Driver:   "pan123",
		ProxyURL: "direct",
		Config: map[string]string{
			"protocol":          "open_api",
			"client_id":         "cid-88",
			"client_secret":     "good-secret",
			"open_api_base_url": panSrv.URL,
		},
		RateLimitQPS: 100,
	}
	if err := st.CreateRemote(context.Background(), cipher, rem); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/pan123-rem-1/test", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("test pan123 remote failed: %d %s", rec.Code, rec.Body.String())
	}
	stored, err := st.GetRemote(context.Background(), cipher, "pan123-rem-1")
	if err != nil || stored.Config["access_token"] != "pan123-fresh-token" || stored.Config["token_expires_at"] == "" {
		t.Fatalf("expected persisted access_token & expiry, got %+v err=%v", stored.Config, err)
	}

	// 4. Diagnostics redaction strips 123Pan secrets in both JSON and KV formats.
	sample := `{"web_password":"my-web-pass","direct_link_key":"my-dl-key","access_token":"my-tok"} web_password=p2 direct_link_key=k2 access_token=t2`
	redacted := redactSecretsText(sample)
	for _, leaked := range []string{"my-web-pass", "my-dl-key", "my-tok", "p2", "k2", "t2"} {
		if strings.Contains(redacted, leaked) {
			t.Fatalf("diagnostic redaction leaked %q in %q", leaked, redacted)
		}
	}
	_ = io.Discard
}

func TestPan123ProtocolSwitchPreservesVerifiedCredentials(t *testing.T) {
	srv, st, cipher, handler := newDriversTestServer(t)
	var limitListing atomic.Bool
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user/sign_in":
			var body struct{ Passport, Password string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Passport != "test-user" || body.Password != "test-password" {
				t.Errorf("unexpected Web sign-in: %v", err)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"code":200,"data":{"token":"test-web-token"}}`)
		case "/user/info":
			if r.Header.Get("Authorization") != "Bearer test-web-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"UID":81,"Nickname":"Web fixture","SpaceUsed":4,"SpacePermanent":10}}`)
		case "/api/v1/user/info":
			if r.Header.Get("Authorization") != "Bearer test-open-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"uid":82,"nickname":"OpenAPI fixture","spaceUsed":4,"spacePermanent":10}}`)
		case "/file/list/new", "/api/v2/file/list":
			if r.URL.Query().Get("parentFileId") != "42" {
				t.Errorf("configured root was not used: %q", r.URL.Query().Get("parentFileId"))
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if limitListing.Load() {
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if r.URL.Path == "/file/list/new" {
				_, _ = io.WriteString(w, `{"code":0,"data":{"Next":"-1","Total":0,"InfoList":[]}}`)
			} else {
				_, _ = io.WriteString(w, `{"code":0,"data":{"lastFileId":-1,"fileList":[]}}`)
			}
		default:
			t.Errorf("unexpected 123Pan route %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer cloud.Close()
	srv.pan123VerifyOptionsHook = func(opts *pan123.Options) {
		opts.WebLoginURL, opts.WebAPIURL, opts.OpenAPIBaseURL = cloud.URL, cloud.URL, cloud.URL
	}
	ctx := t.Context()
	rem := store.Remote{
		ID: "pan123-switch", Name: "123Pan fixture", Driver: "pan123", ProxyURL: "direct", RateLimitQPS: 100,
		Config: map[string]string{
			"client_id": "old-id", "client_secret": "old-secret", "access_token": "old-token", "token_expires_at": "2027-01-01T00:00:00Z",
			"root_folder_id": "42", "web_login_url": cloud.URL, "web_api_url": cloud.URL, "open_api_base_url": cloud.URL,
		},
	}
	if err := st.CreateRemote(ctx, cipher, rem); err != nil {
		t.Fatal(err)
	}
	call := func(method, suffix, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, method, "/api/v1/remotes/"+suffix, strings.NewReader(body)))
		if rec.Code != status {
			t.Fatalf("%s %s returned %d, want %d: %s", method, suffix, rec.Code, status, rec.Body.String())
		}
		return rec
	}
	call(http.MethodPut, rem.ID, `{"config":{"protocol":"web","access_token":"********"}}`, http.StatusBadRequest)
	stored, err := st.GetRemote(ctx, cipher, rem.ID)
	if err != nil || stored.Config["access_token"] != "old-token" {
		t.Fatalf("rejected switch modified stored credentials: %v", err)
	}

	webVerify := `{"protocol":"web","web_user":"test-user","web_password":"test-password","root_folder_id":"42","proxy_url":"direct"}`
	openVerify := `{"protocol":"open_api","access_token":"test-open-token","root_folder_id":"42","proxy_url":"direct"}`
	webResult := call(http.MethodPost, "pan123/verify", webVerify, http.StatusOK)
	if !strings.Contains(webResult.Body.String(), `"access_token":"test-web-token"`) || strings.Contains(webResult.Body.String(), `"token_expires_at"`) {
		t.Fatalf("unexpected Web verification result: %s", webResult.Body.String())
	}
	call(http.MethodPut, rem.ID, `{"config":{"protocol":"web","web_user":"test-user","web_password":"test-password","access_token":"test-web-token"}}`, http.StatusOK)
	stored, err = st.GetRemote(ctx, cipher, rem.ID)
	if err != nil || stored.Config["web_user"] != "test-user" || stored.Config["web_password"] != "test-password" || stored.Config["access_token"] != "test-web-token" || stored.Config["token_expires_at"] != "" || stored.Config["client_secret"] != "" {
		t.Fatalf("Web switch did not store the new credentials and clear the old credentials: %v", err)
	}
	if result := call(http.MethodPost, rem.ID+"/test", "", http.StatusOK); !strings.Contains(result.Body.String(), `"uid":81`) || !strings.Contains(result.Body.String(), `"free_bytes":6`) {
		t.Fatalf("saved Web verification: %s", result.Body.String())
	}

	limitListing.Store(true)
	if result := call(http.MethodPost, "pan123/verify", webVerify, http.StatusTooManyRequests); result.Header().Get("Retry-After") != "30" || !strings.Contains(result.Body.String(), "PAN123_RATE_LIMITED") {
		t.Fatalf("initial Web verification rate limit: %s %v", result.Body.String(), result.Header())
	}
	if result := call(http.MethodPost, rem.ID+"/test", "", http.StatusOK); result.Header().Get("Retry-After") != "30" || !strings.Contains(result.Body.String(), `"ok":false`) {
		t.Fatalf("saved Web verification rate limit: %s %v", result.Body.String(), result.Header())
	}
	stored, err = st.GetRemote(ctx, cipher, rem.ID)
	if err != nil || stored.Status != "error" || stored.Config["access_token"] != "test-web-token" {
		t.Fatalf("saved Web status after rate limit = %q, err=%v", stored.Status, err)
	}
	limitListing.Store(false)

	call(http.MethodPost, "pan123/verify", openVerify, http.StatusOK)
	call(http.MethodPut, rem.ID, `{"config":{"protocol":"open_api","client_id":"new-id","client_secret":"new-secret","access_token":"test-open-token","token_expires_at":"2099-01-01T00:00:00Z"}}`, http.StatusOK)
	stored, err = st.GetRemote(ctx, cipher, rem.ID)
	if err != nil || stored.Config["client_id"] != "new-id" || stored.Config["client_secret"] != "new-secret" || stored.Config["access_token"] != "test-open-token" || stored.Config["token_expires_at"] != "2099-01-01T00:00:00Z" || stored.Config["web_password"] != "" {
		t.Fatalf("OpenAPI switch did not store the new credentials and clear the old credentials: %v", err)
	}
	if result := call(http.MethodPost, rem.ID+"/test", "", http.StatusOK); !strings.Contains(result.Body.String(), `"uid":82`) || !strings.Contains(result.Body.String(), `"free_bytes":6`) {
		t.Fatalf("saved OpenAPI verification: %s", result.Body.String())
	}
}

func TestSFTPHostKeyEndpoint(t *testing.T) {
	_, _, _, handler := newDriversTestServer(t)

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh signer: %v", err)
	}
	serverCfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
			return nil, errors.New("no auth expected")
		},
	}
	serverCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sc, _, _, err := ssh.NewServerConn(conn, serverCfg)
				if err == nil && sc != nil {
					_ = sc.Close()
				}
			}(c)
		}
	}()

	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	expectedPub := signer.PublicKey()
	expectedHostKey := expectedPub.Type() + " " + base64.StdEncoding.EncodeToString(expectedPub.Marshal())
	expectedKnownHost := knownhosts.Line([]string{net.JoinHostPort(host, port)}, expectedPub)
	expectedFP := ssh.FingerprintSHA256(expectedPub)

	// 1. Valid TOFU fetch against local SSH server (string port).
	reqBody := fmt.Sprintf(`{"host":%q,"port":%q}`, host, port)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/sftp/hostkey", strings.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("sftp hostkey failed: %d %s", rec.Code, rec.Body.String())
	}
	var hkResp struct {
		Data provider.SFTPHostKeyResult `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &hkResp); err != nil {
		t.Fatalf("decode hostkey response: %v", err)
	}
	if hkResp.Data.Host != host || hkResp.Data.Port != port || hkResp.Data.KeyType != "ssh-ed25519" ||
		hkResp.Data.HostKey != expectedHostKey || hkResp.Data.KnownHostLine != expectedKnownHost ||
		hkResp.Data.FingerprintSHA256 != expectedFP {
		t.Fatalf("unexpected sftp hostkey response: %+v", hkResp.Data)
	}

	// 2. Numeric port also accepted.
	numBody := fmt.Sprintf(`{"host":%q,"port":%s}`, host, port)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/sftp/hostkey", strings.NewReader(numBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("sftp hostkey numeric port failed: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Invalid host / port -> 400 INVALID_SFTP_HOST.
	for _, bad := range []string{`{"host":"","port":"22"}`, `{"host":"bad host","port":"22"}`, `{"host":"127.0.0.1","port":"70000"}`} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/sftp/hostkey", strings.NewReader(bad)))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_SFTP_HOST") {
			t.Fatalf("expected 400 INVALID_SFTP_HOST for %s, got %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/sftp/hostkey", strings.NewReader(`{"host":"127.0.0.1","port":"22","proxy_url":"ftp://127.0.0.1:21"}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_PROXY_URL") {
		t.Fatalf("expected 400 INVALID_PROXY_URL, got %d %s", rec.Code, rec.Body.String())
	}

	// 4. Unreachable port -> 502 SFTP_HOSTKEY_FETCH_FAILED.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen closed port: %v", err)
	}
	cHost, cPort, _ := net.SplitHostPort(closedLn.Addr().String())
	_ = closedLn.Close()
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/sftp/hostkey", strings.NewReader(fmt.Sprintf(`{"host":%q,"port":%q}`, cHost, cPort))))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "SFTP_HOSTKEY_FETCH_FAILED") {
		t.Fatalf("expected 502 SFTP_HOSTKEY_FETCH_FAILED, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestS3VerifyTestRemoteAndDiagnosticsRedaction(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)

	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.UserAgent() {
		case "opensync-s3/1.0 (nas-backup)":
		case "opensync-s3/1.0":
			w.WriteHeader(http.StatusUnauthorized)
			return
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") || !strings.Contains(auth, "Credential=AKIA_GOOD/") {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<Error><Code>InvalidAccessKeyId</Code><Message>bad access key</Message></Error>`))
			return
		}
		trimmed := strings.TrimPrefix(r.URL.Path, "/")
		bucket, _, _ := strings.Cut(trimmed, "/")
		if bucket != "my-bucket" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchBucket</Code><Message>missing bucket</Message></Error>`))
			return
		}
		switch r.Method {
		case http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer s3Srv.Close()

	// 1. Valid S3 verify -> 200 OK.
	validBody := fmt.Sprintf(`{"provider":"Minio","endpoint":%q,"region":"us-east-1","bucket":"my-bucket","access_key_id":"AKIA_GOOD","secret_access_key":"SECRET_GOOD","force_path_style":true,"proxy_url":"direct","user_agent_suffix":" nas-backup "}`, s3Srv.URL)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/s3/verify", strings.NewReader(validBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("s3 verify failed: %d %s", rec.Code, rec.Body.String())
	}
	var vResp struct {
		Data struct {
			Valid    bool   `json:"valid"`
			Bucket   string `json:"bucket"`
			Endpoint string `json:"endpoint"`
			Region   string `json:"region"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &vResp)
	if !vResp.Data.Valid || vResp.Data.Bucket != "my-bucket" || vResp.Data.Endpoint != s3Srv.URL || vResp.Data.Region != "us-east-1" {
		t.Fatalf("unexpected s3 verify response: %+v", vResp.Data)
	}

	// 2. 403 InvalidAccessKeyId -> 401 S3_AUTH_EXPIRED.
	badAuthBody := fmt.Sprintf(`{"endpoint":%q,"region":"us-east-1","bucket":"my-bucket","access_key_id":"AKIA_BAD","secret_access_key":"SECRET_BAD","proxy_url":"direct","user_agent_suffix":"nas-backup"}`, s3Srv.URL)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/s3/verify", strings.NewReader(badAuthBody)))
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "S3_AUTH_EXPIRED") || !strings.Contains(rec.Body.String(), "bad access key") {
		t.Fatalf("expected 401 S3_AUTH_EXPIRED, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. Bucket not found -> 404 S3_BUCKET_NOT_FOUND.
	badBucketBody := fmt.Sprintf(`{"endpoint":%q,"region":"us-east-1","bucket":"no-such-bucket","access_key_id":"AKIA_GOOD","secret_access_key":"SECRET_GOOD","proxy_url":"direct","user_agent_suffix":"nas-backup"}`, s3Srv.URL)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/s3/verify", strings.NewReader(badBucketBody)))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "S3_BUCKET_NOT_FOUND") {
		t.Fatalf("expected 404 S3_BUCKET_NOT_FOUND, got %d %s", rec.Code, rec.Body.String())
	}

	// 4. Config invalid (missing bucket) -> 400 S3_CONFIG_INVALID.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/s3/verify", strings.NewReader(`{"endpoint":"http://127.0.0.1:9000","access_key_id":"AK","secret_access_key":"SK"}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "S3_CONFIG_INVALID") {
		t.Fatalf("expected 400 S3_CONFIG_INVALID, got %d %s", rec.Code, rec.Body.String())
	}

	// 5. Saved S3 remote test endpoint -> ok:true with bucket & endpoint, and error mapping on bad key.
	goodRem := store.Remote{
		ID:       "s3-rem-ok",
		Name:     "S3 Saved OK",
		Driver:   "s3",
		ProxyURL: "direct",
		Config: map[string]string{
			"provider":          "Minio",
			"endpoint":          s3Srv.URL,
			"region":            "us-east-1",
			"bucket":            "my-bucket",
			"access_key_id":     "AKIA_GOOD",
			"secret_access_key": "SECRET_GOOD",
			"force_path_style":  "true",
			"user_agent_suffix": "nas-backup",
		},
	}
	if err := st.CreateRemote(context.Background(), cipher, goodRem); err != nil {
		t.Fatalf("CreateRemote s3-rem-ok: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/s3-rem-ok/test", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) || !strings.Contains(rec.Body.String(), `"bucket":"my-bucket"`) {
		t.Fatalf("test saved s3 remote failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/s3-rem-ok", strings.NewReader(`{"config":{"user_agent_suffix":""}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("clear saved S3 suffix: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/s3-rem-ok/test", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":false`) || !strings.Contains(rec.Body.String(), "User-Agent 白名单") {
		t.Fatalf("expected gateway 401 hint after clearing the suffix, got %d %s", rec.Code, rec.Body.String())
	}

	badRem := store.Remote{
		ID:       "s3-rem-authfail",
		Name:     "S3 Saved BadAuth",
		Driver:   "s3",
		ProxyURL: "direct",
		Config: map[string]string{
			"endpoint":          s3Srv.URL,
			"region":            "us-east-1",
			"bucket":            "my-bucket",
			"access_key_id":     "AKIA_BAD",
			"secret_access_key": "SECRET_BAD",
			"user_agent_suffix": "nas-backup",
		},
	}
	if err := st.CreateRemote(context.Background(), cipher, badRem); err != nil {
		t.Fatalf("CreateRemote s3-rem-authfail: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/s3-rem-authfail/test", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Fatalf("expected ok:false for bad s3 remote, got %d %s", rec.Code, rec.Body.String())
	}
	updatedBad, err := st.GetRemote(context.Background(), cipher, "s3-rem-authfail")
	if err != nil || updatedBad.Status != "auth_expired" {
		t.Fatalf("expected saved S3 remote status=auth_expired, got status=%q err=%v", updatedBad.Status, err)
	}

	// 6. Diagnostics redaction strips S3, SFTP, and Cloud139 secrets in both JSON and KV formats.
	sample := `{"secret_access_key":"s3-sec-1","session_token":"s3-tok-1","key_pem":"pem-secret-1","key_file_pass":"kf-pass-1","authorization":"cGM6MTM4OmFiYw=="} secret_access_key=s3sec2 session_token=s3tok2 key_pem=pem2 key_file_pass=kfp2 authorization=rawauth2`
	redacted := redactSecretsText(sample)
	for _, leaked := range []string{"s3-sec-1", "s3-tok-1", "pem-secret-1", "kf-pass-1", "cGM6MTM4OmFiYw==", "s3sec2", "s3tok2", "pem2", "kfp2", "rawauth2"} {
		if strings.Contains(redacted, leaked) {
			t.Fatalf("diagnostic redaction leaked %q in %q", leaked, redacted)
		}
	}
}

func TestCloud139VerifyQRAndTestRemote(t *testing.T) {
	srv, st, cipher, handler := newDriversTestServer(t)

	futureMs := time.Now().Add(25 * 24 * time.Hour).UnixMilli()
	validAuth := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("pc:13900139000:a|b|c|%d", futureMs)))

	var qrPollCount atomic.Int32
	var mockSrv *httptest.Server
	mockSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user/route/qryRoutePolicy":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"code":    "0000",
				"data": map[string]any{
					"userDomainId": "dom-139",
					"routePolicyList": []map[string]any{
						{"modName": "personal", "httpsUrl": mockSrv.URL + "/personal"},
					},
				},
			})
		case "/user/disk/quota/detail":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"code":    "0000",
				"data": map[string]any{
					"diskSize":     40960,
					"freeDiskSize": 30720,
				},
			})
		case "/personal/file/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"code":    "0000",
				"data": map[string]any{
					"items":          []any{},
					"nextPageCursor": "",
				},
			})
		case "/user/thirdlogin":
			step := qrPollCount.Add(1)
			if step == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"code":    "200059541",
					"message": "未找到设备的二维码信息",
				})
				return
			}
			if step == 2 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"code":    "200059548",
					"message": "已扫码待确认",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"code":    "0000",
				"data": map[string]any{
					"account": "13900139000",
					"token":   fmt.Sprintf("qr|tok|v|%d", futureMs),
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockSrv.Close()

	srv.cloud139VerifyOptionsHook = func(opts *provider.Cloud139Options) {
		opts.RouteBaseURL = mockSrv.URL
	}
	srv.cloud139QROptionsHook = func(opts *cloud139.QROptions) {
		opts.RouteBaseURL = mockSrv.URL
		opts.PublicKeyURL = "-"
	}

	// 1. Verify endpoint returns account + quota.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/cloud139/verify",
		strings.NewReader(fmt.Sprintf(`{"authorization":%q,"proxy_url":"direct"}`, "Basic "+validAuth))))
	if rec.Code != http.StatusOK {
		t.Fatalf("cloud139 verify failed: %d %s", rec.Code, rec.Body.String())
	}
	var verifyResp struct {
		Data struct {
			Valid      bool   `json:"valid"`
			Account    string `json:"account"`
			TotalSpace int64  `json:"total_space"`
			UsedSpace  int64  `json:"used_space"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &verifyResp)
	if !verifyResp.Data.Valid || verifyResp.Data.Account != "13900139000" ||
		verifyResp.Data.TotalSpace != 40960*(1<<20) || verifyResp.Data.UsedSpace != 10240*(1<<20) {
		t.Fatalf("unexpected cloud139 verify response: %+v", verifyResp.Data)
	}

	// 2. QR start -> waiting -> scanned -> confirmed lifecycle.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/cloud139/qr/start", strings.NewReader(`{"proxy_url":"direct"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("cloud139 qr start failed: %d %s", rec.Code, rec.Body.String())
	}
	var qrStart struct {
		Data struct {
			SessionID   string `json:"session_id"`
			QRCodeURL   string `json:"qr_code_url"`
			QRCodeImage string `json:"qr_code_image"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &qrStart)
	if qrStart.Data.SessionID == "" || !strings.HasPrefix(qrStart.Data.QRCodeImage, "data:image/svg+xml;base64,") {
		t.Fatalf("unexpected cloud139 qr start response: %+v", qrStart.Data)
	}

	for _, wantStatus := range []string{"waiting", "scanned", "confirmed"} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/remotes/cloud139/qr/"+qrStart.Data.SessionID, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"`+wantStatus+`"`) {
			t.Fatalf("expected status=%s, got %d %s", wantStatus, rec.Code, rec.Body.String())
		}
		if wantStatus == "confirmed" && !strings.Contains(rec.Body.String(), `"account":"13900139000"`) {
			t.Fatalf("confirmed qr response missing account: %s", rec.Body.String())
		}
	}

	// 3. Saved remote test + secret preservation on update.
	rem := store.Remote{
		ID:       "c139-rem-1",
		Name:     "移动云盘测试",
		Driver:   "cloud139",
		ProxyURL: "direct",
		Config: map[string]string{
			"authorization":  validAuth,
			"route_base_url": mockSrv.URL,
		},
		RateLimitQPS: 100,
	}
	if err := st.CreateRemote(context.Background(), cipher, rem); err != nil {
		t.Fatalf("CreateRemote cloud139: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/c139-rem-1/test", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("test cloud139 remote failed: %d %s", rec.Code, rec.Body.String())
	}

	// Update with blank authorization must preserve the existing encrypted authorization.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/c139-rem-1", strings.NewReader(`{"name":"移动云盘重命名","config":{"authorization":"","remove_way":"delete"}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("update cloud139 remote failed: %d %s", rec.Code, rec.Body.String())
	}
	stored, err := st.GetRemote(context.Background(), cipher, "c139-rem-1")
	if err != nil || stored.Config["authorization"] != validAuth || stored.Config["remove_way"] != "delete" {
		t.Fatalf("cloud139 authorization not preserved on update: %+v err=%v", stored.Config, err)
	}
}

func TestCloud139ReauthPreservesHistoryButRejectsAccountOrRootChange(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	oldExpiry := time.Now().Add(5 * 24 * time.Hour).UTC().Truncate(time.Second)
	newExpiry := time.Now().Add(20 * 24 * time.Hour).UTC().Truncate(time.Second)
	authFor := func(account string, expiresAt time.Time) string {
		return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("pc:%s:a|b|c|%d", account, expiresAt.UnixMilli())))
	}

	remote := store.Remote{
		ID:     "c139-reauth",
		Name:   "Cloud139 Reauth",
		Driver: "cloud139",
		Config: map[string]string{
			"authorization":    authFor("13900139000", oldExpiry),
			"token_expires_at": oldExpiry.Format(time.RFC3339),
			"root_folder_id":   "custom-root",
		},
		Status: "ready",
	}
	if err := st.CreateRemote(context.Background(), cipher, remote); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}
	if err := st.CreateTask(context.Background(), store.SyncTask{
		ID: "c139-task", RemoteID: remote.ID, LocalPath: t.TempDir(), RemotePath: "/",
		Mode: "oneway", Status: "idle",
	}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := st.BatchUpdateBaseline(context.Background(), "c139-task", []store.TreeBaselineRow{{RelPath: "keep.txt", EntryType: "file", Size: 4}}, nil); err != nil {
		t.Fatalf("BatchUpdateBaseline: %v", err)
	}

	update := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+remote.ID, strings.NewReader(body)))
		return rec
	}

	newAuth := authFor("13900139000", newExpiry)
	rec := update(fmt.Sprintf(`{"preserve_sync_history":true,"config":{"authorization":%q}}`, newAuth))
	if rec.Code != http.StatusOK {
		t.Fatalf("same-account reauth should preserve history: %d %s", rec.Code, rec.Body.String())
	}
	stored, err := st.GetRemote(context.Background(), cipher, remote.ID)
	if err != nil {
		t.Fatalf("GetRemote: %v", err)
	}
	if stored.Config["authorization"] != newAuth {
		t.Fatalf("authorization was not updated: %+v", stored.Config)
	}
	if want := newExpiry.Format(time.RFC3339); stored.Config["token_expires_at"] != want {
		t.Fatalf("token expiry = %q, want %q", stored.Config["token_expires_at"], want)
	}
	rows, err := st.LoadBaseline(context.Background(), "c139-task")
	if err != nil || len(rows) != 1 || rows["keep.txt"].Size != 4 {
		t.Fatalf("baseline after reauth: %+v err=%v", rows, err)
	}

	rec = update(fmt.Sprintf(`{"preserve_sync_history":true,"config":{"authorization":%q}}`, authFor("13900139999", newExpiry)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("different account must be rejected, got %d %s", rec.Code, rec.Body.String())
	}

	rec = update(`{"preserve_sync_history":true,"config":{"root_folder_id":"other-root"}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("root change must be rejected, got %d %s", rec.Code, rec.Body.String())
	}

	rec = update(`{"preserve_sync_history":true,"config":{"root_folder_id":"custom-root","token_expires_at":""}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("same root update should succeed: %d %s", rec.Code, rec.Body.String())
	}
	stored, err = st.GetRemote(context.Background(), cipher, remote.ID)
	if err != nil {
		t.Fatalf("GetRemote after root update: %v", err)
	}
	if stored.Config["token_expires_at"] != newExpiry.Format(time.RFC3339) {
		t.Fatalf("empty token expiry should be re-derived from Authorization: %+v", stored.Config)
	}
}

func TestCloud189CredentialRefreshPersistsRotatedFields(t *testing.T) {
	_, st, cipher, _ := newDriversTestServer(t)
	ctx := context.Background()
	const id = "rem-cloud189-refresh"
	if err := st.CreateRemote(ctx, cipher, store.Remote{
		ID:     id,
		Name:   "天翼续期",
		Driver: "cloud189",
		Config: map[string]string{
			"access_token":   "old-access",
			"refresh_token":  "old-refresh",
			"device_id":      "old-device",
			"user_finger":    "old-finger",
			"session_key":    "old-session",
			"session_secret": "old-secret",
		},
	}); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}
	initial, err := st.GetRemote(ctx, cipher, id)
	if err != nil {
		t.Fatal(err)
	}
	update := provider.NewCredentialUpdater(provider.RemoteSpec{
		ID:       id,
		Revision: initial.Revision,
		Driver:   provider.DriverCloud189,
		Config:   initial.Config,
	}, func(remoteID string, revision int64, expected, changes map[string]string) error {
		return st.UpdateRemoteConfig(ctx, cipher, remoteID, revision, expected, changes)
	})
	if err := update(map[string]string{
		"access_token":  "new-access",
		"refresh_token": "new-refresh",
	}); err != nil {
		t.Fatalf("token refresh persistence: %v", err)
	}
	rotated := map[string]string{
		"user_finger":    "new-finger",
		"session_key":    "new-session",
		"session_secret": "new-secret",
	}
	if err := update(rotated); err != nil {
		t.Fatalf("session refresh persistence: %v", err)
	}
	stored, err := st.GetRemote(ctx, cipher, id)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range rotated {
		if got := stored.Config[key]; got != want {
			t.Fatalf("stored %s = %q, want %q", key, got, want)
		}
	}
	if stored.Config["access_token"] != "new-access" || stored.Config["refresh_token"] != "new-refresh" {
		t.Fatalf("token refresh was not retained: %+v", stored.Config)
	}
}

func TestCloud189CreateEditValidationAndRootClear(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	ctx := context.Background()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes",
		strings.NewReader(`{"name":"空天翼","driver":"cloud189","config":{}}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_CLOUD189_CONFIG") {
		t.Fatalf("empty cloud189 config accepted: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes",
		strings.NewReader(`{"name":"天翼根目录","driver":"cloud189","config":{"type":"personal","username":"user","password":"pass","root_folder_id":"custom-root"}}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create cloud189: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Data.Config["root_folder_id"] != "custom-root" {
		t.Fatalf("unexpected created root: %+v", created.Data.Config)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+created.Data.ID,
		strings.NewReader(`{"config":{"type":"bogus"}}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unsupported space type") {
		t.Fatalf("invalid cloud189 edit accepted: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+created.Data.ID,
		strings.NewReader(`{"config":{"root_folder_id":"-11"}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("clear cloud189 root: %d %s", rec.Code, rec.Body.String())
	}
	stored, err := st.GetRemote(ctx, cipher, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Config["root_folder_id"] != "-11" {
		t.Fatalf("root_folder_id = %q, want cleared default -11", stored.Config["root_folder_id"])
	}
}

func TestS3PresetNormalizationOnCreateAndUpdate(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	ctx := context.Background()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
	createRemote := func(t *testing.T, body string) store.Remote {
		t.Helper()
		rec := request(http.MethodPost, "/api/v1/remotes", body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create remote failed: %d %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Data store.Remote `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode create response: %v", err)
		}
		return resp.Data
	}

	created := createRemote(t, `{"name":"S3 Normalize","driver":"s3","proxy_url":"direct","config":{"provider":"minio","endpoint":"http://127.0.0.1:9000","bucket":"photos","access_key_id":"AK","secret_access_key":"SK"}}`)
	stored, err := st.GetRemote(ctx, cipher, created.ID)
	if err != nil {
		t.Fatalf("GetRemote: %v", err)
	}
	for key, want := range map[string]string{
		"provider": "Minio", "region": "us-east-1", "force_path_style": "true",
		"list_version": "2", "disable_http2": "false", "etag_md5": "auto",
	} {
		if stored.Config[key] != want {
			t.Fatalf("created config[%q] = %q, want %q (%+v)", key, stored.Config[key], want, stored.Config)
		}
	}

	rec := request(http.MethodPut, "/api/v1/remotes/"+created.ID,
		`{"config":{"provider":"Cloudflare","endpoint":"https://account.r2.cloudflarestorage.com"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch to Cloudflare failed: %d %s", rec.Code, rec.Body.String())
	}
	stored, err = st.GetRemote(ctx, cipher, created.ID)
	if err != nil {
		t.Fatalf("GetRemote after Cloudflare: %v", err)
	}
	for key, want := range map[string]string{
		"provider": "Cloudflare", "endpoint": "https://account.r2.cloudflarestorage.com",
		"region": "auto", "force_path_style": "true", "list_version": "2",
		"disable_http2": "false", "etag_md5": "auto",
	} {
		if stored.Config[key] != want {
			t.Fatalf("Cloudflare config[%q] = %q, want %q (%+v)", key, stored.Config[key], want, stored.Config)
		}
	}

	rec = request(http.MethodPut, "/api/v1/remotes/"+created.ID, `{"config":{"provider":"AWS"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch to AWS failed: %d %s", rec.Code, rec.Body.String())
	}
	stored, err = st.GetRemote(ctx, cipher, created.ID)
	if err != nil {
		t.Fatalf("GetRemote after AWS: %v", err)
	}
	for key, want := range map[string]string{
		"provider": "AWS", "endpoint": "", "region": "us-east-1",
		"force_path_style": "false", "list_version": "2", "disable_http2": "false",
	} {
		if stored.Config[key] != want {
			t.Fatalf("AWS config[%q] = %q, want %q (%+v)", key, stored.Config[key], want, stored.Config)
		}
	}

	rec = request(http.MethodPut, "/api/v1/remotes/"+created.ID, `{"config":{"provider":"Cloudflare"}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_S3_CONFIG") {
		t.Fatalf("Cloudflare without endpoint: got %d %s, want 400 INVALID_S3_CONFIG", rec.Code, rec.Body.String())
	}

	explicit := createRemote(t, `{"name":"S3 Explicit","driver":"s3","proxy_url":"direct","config":{"provider":"Minio","endpoint":"http://127.0.0.1:9000","region":"eu-central-1","force_path_style":"false","list_version":"1","disable_http2":"true","etag_md5":"off","bucket":"photos","access_key_id":"AK","secret_access_key":"SK","user_agent_suffix":" nas-backup_01.prod "}}`)
	if got := explicit.Config["user_agent_suffix"]; got != "nas-backup_01.prod" {
		t.Fatalf("create response suffix = %q, want nas-backup_01.prod", got)
	}
	stored, err = st.GetRemote(ctx, cipher, explicit.ID)
	if err != nil {
		t.Fatalf("GetRemote explicit: %v", err)
	}
	for key, want := range map[string]string{
		"region": "eu-central-1", "force_path_style": "false", "list_version": "1",
		"disable_http2": "true", "etag_md5": "never", "user_agent_suffix": "nas-backup_01.prod",
	} {
		if stored.Config[key] != want {
			t.Fatalf("explicit config[%q] = %q, want %q", key, stored.Config[key], want)
		}
	}

	rec = request(http.MethodPut, "/api/v1/remotes/"+explicit.ID, `{"config":{"user_agent_suffix":"********"}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "User-Agent 后缀") {
		t.Fatalf("invalid suffix update: got %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodPut, "/api/v1/remotes/"+explicit.ID,
		`{"preserve_sync_history":true,"config":{"user_agent_suffix":"nas-renamed","storage_class":"","server_side_encryption":"","chunk_size":"8M","insecure_skip_verify":"false"}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"user_agent_suffix":"nas-renamed"`) {
		t.Fatalf("update S3 suffix with history preserved: got %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodPut, "/api/v1/remotes/"+explicit.ID, `{"preserve_sync_history":true,"config":{"user_agent_suffix":""}}`)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"user_agent_suffix"`) {
		t.Fatalf("clear S3 suffix with history preserved: got %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodPut, "/api/v1/remotes/"+explicit.ID, `{"preserve_sync_history":true,"config":{"bucket":"another-bucket"}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "保留同步历史时只能更新同一账号的凭据") {
		t.Fatalf("change S3 bucket with history preserved: got %d %s", rec.Code, rec.Body.String())
	}

	for name, body := range map[string]string{
		"bad endpoint":     `{"name":"Bad S3","driver":"s3","config":{"provider":"Minio","endpoint":"ftp://host","bucket":"b","access_key_id":"AK","secret_access_key":"SK"}}`,
		"missing secret":   `{"name":"Bad S3","driver":"s3","config":{"provider":"Minio","endpoint":"http://127.0.0.1:9000","bucket":"b","access_key_id":"AK"}}`,
		"bad list version": `{"name":"Bad S3","driver":"s3","config":{"provider":"Minio","endpoint":"http://127.0.0.1:9000","list_version":"3","bucket":"b","access_key_id":"AK","secret_access_key":"SK"}}`,
		"bad UA suffix":    `{"name":"Bad S3","driver":"s3","config":{"bucket":"b","access_key_id":"AK","secret_access_key":"SK","user_agent_suffix":"two\r\nlines"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := request(http.MethodPost, "/api/v1/remotes", body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_S3_CONFIG") {
				t.Fatalf("got %d %s, want 400 INVALID_S3_CONFIG", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestS3VerifyNormalizationAndErrorMapping(t *testing.T) {
	srv, _, _, handler := newDriversTestServer(t)
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trimmed := strings.TrimPrefix(r.URL.Path, "/")
		bucket, _, _ := strings.Cut(trimmed, "/")
		w.Header().Set("Content-Type", "application/xml")
		switch bucket {
		case "denied":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`))
		case "quota":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusInsufficientStorage)
			_, _ = w.Write([]byte(`<Error><Code>QuotaExceeded</Code><Message>quota exceeded</Message></Error>`))
		case "missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchBucket</Code><Message>missing</Message></Error>`))
		case "badkey":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<Error><Code>InvalidAccessKeyId</Code><Message>bad key</Message></Error>`))
		case "unauthorized":
			w.WriteHeader(http.StatusUnauthorized)
		case "boom":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<Error><Code>InternalError</Code><Message>boom</Message></Error>`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer s3Srv.Close()

	var captured s3.Options
	srv.s3VerifyOptionsHook = func(opts *s3.Options) {
		captured = *opts
	}
	verify := func(t *testing.T, body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/s3/verify", strings.NewReader(body)))
		return rec
	}

	body := fmt.Sprintf(`{"provider":"minio","endpoint":%q,"bucket":"ok","access_key_id":"AK","secret_access_key":"SK","proxy_url":"direct"}`, s3Srv.URL)
	rec := verify(t, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("s3 verify failed: %d %s", rec.Code, rec.Body.String())
	}
	if captured.Provider != "Minio" || captured.Region != "us-east-1" ||
		captured.ForcePathStyle == nil || !*captured.ForcePathStyle ||
		captured.ListVersion != "2" || captured.DisableHTTP2 || captured.ETagMD5Mode != "auto" {
		t.Fatalf("unexpected normalized verify options: %+v", captured)
	}

	body = fmt.Sprintf(`{"provider":"Minio","endpoint":%q,"bucket":"ok","access_key_id":"AK","secret_access_key":"SK","list_version":"1","disable_http2":true,"proxy_url":"direct"}`, s3Srv.URL)
	rec = verify(t, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("s3 verify with extended options failed: %d %s", rec.Code, rec.Body.String())
	}
	if captured.ListVersion != "1" || !captured.DisableHTTP2 {
		t.Fatalf("extended verify options = %+v", captured)
	}
	if !strings.Contains(rec.Body.String(), `"list_version":"1"`) || !strings.Contains(rec.Body.String(), `"disable_http2":true`) {
		t.Fatalf("verify response missing effective options: %s", rec.Body.String())
	}

	errorCases := []struct {
		bucket string
		status int
		code   string
	}{
		{bucket: "denied", status: http.StatusForbidden, code: "S3_PERMISSION_DENIED"},
		{bucket: "quota", status: http.StatusInsufficientStorage, code: "S3_QUOTA_EXCEEDED"},
		{bucket: "missing", status: http.StatusNotFound, code: "S3_BUCKET_NOT_FOUND"},
		{bucket: "badkey", status: http.StatusUnauthorized, code: "S3_AUTH_EXPIRED"},
		{bucket: "unauthorized", status: http.StatusUnauthorized, code: "S3_AUTH_EXPIRED"},
		{bucket: "boom", status: http.StatusBadGateway, code: "S3_VERIFY_FAILED"},
	}
	for _, tc := range errorCases {
		t.Run(tc.bucket, func(t *testing.T) {
			body := fmt.Sprintf(`{"provider":"Minio","endpoint":%q,"bucket":%q,"access_key_id":"AK","secret_access_key":"SK","proxy_url":"direct"}`, s3Srv.URL, tc.bucket)
			rec := verify(t, body)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.code) {
				t.Fatalf("got %d %s, want %d %s", rec.Code, rec.Body.String(), tc.status, tc.code)
			}
			if tc.bucket == "unauthorized" && !strings.Contains(rec.Body.String(), "User-Agent 白名单") {
				t.Fatalf("401 response missing the whitelist hint: %s", rec.Body.String())
			}
		})
	}

	rec = verify(t, fmt.Sprintf(`{"provider":"Minio","endpoint":%q,"bucket":"ok","access_key_id":"AK","secret_access_key":"SK"}`, "ftp://host"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "S3_CONFIG_INVALID") {
		t.Fatalf("bad endpoint: got %d %s", rec.Code, rec.Body.String())
	}
	rec = verify(t, fmt.Sprintf(`{"provider":"Minio","endpoint":%q,"access_key_id":"AK","secret_access_key":"SK"}`, s3Srv.URL))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "S3_CONFIG_INVALID") {
		t.Fatalf("missing bucket: got %d %s", rec.Code, rec.Body.String())
	}
	rec = verify(t, `{"bucket":"ok","access_key_id":"AK","secret_access_key":"SK","user_agent_suffix":"two\r\nlines"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "User-Agent 后缀") {
		t.Fatalf("invalid suffix verification: got %d %s", rec.Code, rec.Body.String())
	}
}
