package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestPan115CookieVerifyCreateBrowseAndEdit(t *testing.T) {
	srv, st, cipher, handler := newDriversTestServer(t)
	const cookie = "UID=42_A1_1; CID=cid-value; SEID=fixture-cookie"
	const refreshed = "UID=42_D1_2; CID=cid-value; SEID=rotated-cookie"
	const otherAccount = "UID=43_A1_1; CID=cid-other; SEID=other-account-cookie"
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") == "UID=42_A1_1; CID=cid-value; SEID=expired" {
			fmt.Fprint(w, `{"state":false,"errno":"990001","error":"请重新登录"}`)
			return
		}
		if r.Header.Get("Cookie") != cookie || r.Header.Get("Authorization") != "" {
			t.Error("expected only the test Cookie as credential")
		}
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `{"state":true,"data":{"user_id":42,"user_name":"测试账号"}}`)
		case "/files/index_info":
			fmt.Fprint(w, `{"state":true,"data":{"space_info":{"all_total":{"size":2000},"all_use":{"size":1000},"all_remain":{"size":1000}}}}`)
		case "/natsort/files.php":
			if r.URL.Query().Get("cid") != "90" {
				t.Errorf("unexpected root directory %s", r.URL.Query().Get("cid"))
			}
			fmt.Fprint(w, `{"state":true,"count":1,"cid":"90","data":[{"cid":"91","pid":"90","n":"备份","t":1735723800}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(cloud.Close)
	applied := func(opts *provider.Pan115Options) {
		opts.CookieBaseURL = cloud.URL
		opts.RateLimitQPS = 1000
	}
	srv.pan115VerifyOptionsHook = applied
	srv.factory.SetPan115Opener(func(ctx context.Context, opts provider.Pan115Options) (provider.Backend, error) {
		applied(&opts)
		return NewPan115Opener()(ctx, opts)
	})
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
	const remotes = "/api/v1/remotes"
	const verify = remotes + "/pan115/verify"
	rec := request(http.MethodPost, verify, `{"login_mode":"cookie","access_token":"open-token"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_PAN115_CONFIG") {
		t.Fatalf("missing Cookie: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodPost, verify, `{"login_mode":"cookie","cookie":"UID=42_A1_1; CID=cid-value; SEID=expired"}`)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "PAN115_AUTH_FAILED") {
		t.Fatalf("expired Cookie: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodPost, verify, fmt.Sprintf(`{"login_mode":"cookie","cookie":%q,"root_folder_id":"90"}`, cookie))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total_space":2000`) {
		t.Fatalf("verify Cookie: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "fixture-cookie") || strings.Contains(rec.Body.String(), "access_token") || strings.Contains(rec.Body.String(), "refresh_token") {
		t.Fatal("verify response exposed credentials")
	}
	for _, invalidConfig := range []string{
		`{"login_mode":"cookie","cookie":"UID=42_A1_1; CID=incomplete-secret"}`,
		`{"login_mode":"cookie","cookie":"********","refresh_token":"open-token"}`,
		`{"login_mode":"other","access_token":"open-token"}`,
		`{"login_mode":"open","cookie":"UID=42_A1_1; CID=cid-value; SEID=fixture-cookie"}`,
	} {
		rec = request(http.MethodPost, remotes, `{"name":"115","driver":"pan115","config":`+invalidConfig+`}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_PAN115_CONFIG") || strings.Contains(rec.Body.String(), "incomplete-secret") {
			t.Fatalf("invalid 115 config: %d %s", rec.Code, rec.Body.String())
		}
	}
	rec = request(http.MethodPost, remotes, fmt.Sprintf(`{"name":"115","driver":"pan115","proxy_url":"direct","config":{
		"login_mode":" Cookie ","cookie":%q,"root_folder_id":"90","access_token":"unused-token","refresh_token":"unused-refresh"
	}}`, cookie))
	var created struct{ Data store.Remote }
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code != http.StatusCreated || created.Data.Config["cookie"] != "********" || created.Data.Config["login_mode"] != "cookie" || created.Data.Config["refresh_token"] != "" {
		t.Fatalf("create Cookie connection: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	base := remotes + "/" + created.Data.ID
	rec = request(http.MethodPost, base+"/test", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) || !strings.Contains(rec.Body.String(), "测试账号") {
		t.Fatalf("test saved Cookie: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodGet, base+"/browse?path=/", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "备份") {
		t.Fatalf("browse with Cookie: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodPut, base, `{"preserve_sync_history":true,"config":{"login_mode":"cookie","cookie":"********"}}`)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "fixture-cookie") {
		t.Fatalf("retaining saved Cookie: %d %s", rec.Code, rec.Body.String())
	}
	rem, err := st.GetRemote(t.Context(), cipher, created.Data.ID)
	if err != nil || rem.Config["cookie"] != cookie || rem.Config["access_token"] != "" || rem.Config["refresh_token"] != "" {
		t.Fatalf("stored Cookie credentials: %v", err)
	}
	rec = request(http.MethodPut, base, fmt.Sprintf(`{"preserve_sync_history":true,"config":{"cookie":%q}}`, refreshed))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "rotated-cookie") {
		t.Fatalf("updating saved Cookie: %d %s", rec.Code, rec.Body.String())
	}
	rem, err = st.GetRemote(t.Context(), cipher, created.Data.ID)
	if err != nil || rem.Config["cookie"] != refreshed {
		t.Fatalf("saved Cookie was not updated: %v", err)
	}
	rec = request(http.MethodPut, base, fmt.Sprintf(`{"preserve_sync_history":true,"config":{"cookie":%q}}`, otherAccount))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "只能更新同一 115 账号") || strings.Contains(rec.Body.String(), otherAccount) {
		t.Fatalf("expected account change to require rebuilding the sync baseline: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodPut, base, fmt.Sprintf(`{"config":{"cookie":%q}}`, otherAccount))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "other-account-cookie") {
		t.Fatalf("switching Cookie accounts: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodPut, base, `{"preserve_sync_history":true,"config":{"login_mode":"open","access_token":"new-open-token"}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("allowed login mode switch while preserving history: %d %s", rec.Code, rec.Body.String())
	}
	rec = request(http.MethodPut, base, `{"config":{"login_mode":"open","access_token":"new-open-token"}}`)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "new-open-token") {
		t.Fatalf("switch to Open: %d %s", rec.Code, rec.Body.String())
	}
	rem, err = st.GetRemote(t.Context(), cipher, created.Data.ID)
	if err != nil || rem.Config["access_token"] != "new-open-token" || rem.Config["cookie"] != "" {
		t.Fatalf("saved Open credentials: %v", err)
	}
}

func TestPan115LegacyOpenVerifyAndUpdate(t *testing.T) {
	srv, st, cipher, handler := newDriversTestServer(t)
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer legacy-token" || r.Header.Get("Cookie") != "" {
			t.Error("expected only the legacy bearer token")
		}
		switch r.URL.Path {
		case "/open/user/info":
			fmt.Fprint(w, `{"state":true,"data":{"user_id":42,"user_name":"开放平台账号"}}`)
		case "/open/ufile/files":
			fmt.Fprint(w, `{"state":true,"count":0,"data":[]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(cloud.Close)
	srv.pan115VerifyOptionsHook = func(opts *provider.Pan115Options) {
		opts.APIBaseURL = cloud.URL
		opts.RateLimitQPS = 1000
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/pan115/verify", strings.NewReader(`{"access_token":"legacy-token"}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"access_token":"legacy-token"`) ||
		!strings.Contains(rec.Body.String(), `"token_expires_at":""`) {
		t.Fatalf("verify legacy Open token: %d %s", rec.Code, rec.Body.String())
	}
	remote := store.Remote{ID: "pan115-legacy", Name: "115", Driver: "pan115", Config: map[string]string{
		"access_token": "legacy-token", "refresh_token": "legacy-refresh", "token_expires_at": "2026-01-01T00:00:00Z",
	}}
	if err := st.CreateRemote(t.Context(), cipher, remote); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+remote.ID, strings.NewReader(`{"preserve_sync_history":true,"config":{"login_mode":"open","refresh_token":"fresh-token"}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("edit legacy Open token: %d %s", rec.Code, rec.Body.String())
	}
	updated, err := st.GetRemote(t.Context(), cipher, remote.ID)
	if err != nil || updated.Config["access_token"] != "" || updated.Config["refresh_token"] != "fresh-token" || updated.Config["token_expires_at"] != "" {
		t.Fatalf("stale Open access token was retained: %v", err)
	}
}
