package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func newWPSRemoteTestServer(t *testing.T) (*Server, *store.Store, *config.Cipher, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := store.Open(t.Context(), filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	provider.RegisterWPSOpener(NewWPSOpener())
	factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, func(remoteID string, revision int64, expected, changes map[string]string) error {
		return st.UpdateRemoteConfig(t.Context(), cipher, remoteID, revision, expected, changes)
	})
	srv := NewServer(true, "/app/opensync", st, cipher, fnos.NewManager(true, []string{dir}))
	srv.SetRuntime(factory, nil)
	t.Cleanup(func() { srv.Close() })
	return srv, st, cipher, srv.Handler()
}

func TestWPSRemoteCreateVerifyAndBrowse(t *testing.T) {
	srv, st, _, handler := newWPSRemoteTestServer(t)
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "wps_sid=good" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "not_login", "msg": "login required"})
			return
		}
		switch r.URL.Path {
		case "/api/v3/islogin":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "ok", "account_num": 1, "userid": 9,
				"is_company_account": false, "loginmode": "personal",
			})
		case "/api/v3/groups":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "ok",
				"groups": []map[string]any{{"id": 10, "name": "我的云文档"}},
			})
		case "/api/v5/groups/10/files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "ok",
				"files": []map[string]any{{
					"groupid": 10, "parentid": 0, "fname": "备份", "fsize": 0,
					"ftype": "folder", "id": 200, "mtime": 1760000000,
					"file_perms_acl": map[string]any{"download": 1},
				}},
				"next_offset": -1,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "not_found", "msg": r.URL.Path})
		}
	}))
	defer cloud.Close()

	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}

	if rec := request(http.MethodPost, "/api/v1/remotes", `{"driver":"wps","name":"WPS 云盘"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_WPS_CONFIG") {
		t.Fatalf("missing cookie: %d %s", rec.Code, rec.Body.String())
	}
	payload := fmt.Sprintf(`{"driver":"wps","name":"WPS 云盘","proxy_url":"direct","config":{
		"cookie":"wps_sid=good","mode":"auto",
		"login_base_url":%q,"personal_base_url":%q,"business_base_url":%q
	}}`, cloud.URL, cloud.URL, cloud.URL)
	rec := request(http.MethodPost, "/api/v1/remotes", payload)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Data.Config["cookie"] != "********" {
		t.Fatalf("cookie was not masked: %+v", created.Data.Config)
	}
	remote, err := st.GetRemote(t.Context(), srv.cipher, created.Data.ID)
	if err != nil || remote.Config["cookie"] != "wps_sid=good" {
		t.Fatalf("stored cookie: %v %+v", err, remote.Config)
	}

	rec = request(http.MethodGet, "/api/v1/remotes/"+created.Data.ID+"/browse?path=/", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "我的云文档") {
		t.Fatalf("browse: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodGet, "/api/v1/remotes/"+created.Data.ID+"/browse?path=/我的云文档", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "备份") {
		t.Fatalf("browse group: %d %s", rec.Code, rec.Body.String())
	}

	srv.wpsVerifyOptionsHook = func(opts *provider.WPSOptions) {
		opts.LoginBaseURL = cloud.URL
		opts.PersonalBaseURL = cloud.URL
		opts.BusinessBaseURL = cloud.URL
	}
	rec = request(http.MethodPost, "/api/v1/remotes/wps/verify", `{"cookie":"wps_sid=good","mode":"auto"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "我的云文档") || !strings.Contains(rec.Body.String(), `"valid":true`) {
		t.Fatalf("verify: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodPost, "/api/v1/remotes/wps/verify", `{"cookie":"wps_sid=bad","mode":"auto"}`)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "WPS_AUTH_FAILED") {
		t.Fatalf("bad verify: %d %s", rec.Code, rec.Body.String())
	}
}
