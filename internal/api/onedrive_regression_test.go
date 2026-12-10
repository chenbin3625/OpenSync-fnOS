package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestOneDriveOAuthRetainsSelectedDocumentLibrary(t *testing.T) {
	const driveID = "b!sharepoint-library"
	const tokenJSON = `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`
	var polls atomic.Int32
	var discoveries atomic.Int32
	oauthGraph := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tenant/oauth2/v2.0/devicecode":
			_, _ = io.WriteString(w, `{"device_code":"device-fixture","user_code":"CODE","expires_in":900,"interval":5}`)
		case "/tenant/oauth2/v2.0/token":
			if err := r.ParseForm(); err != nil || r.Form.Get("client_id") != "fixture-app" {
				t.Errorf("invalid local OAuth form: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				if r.Form.Get("client_secret") != "fixture-secret" || r.Form.Get("code_verifier") == "" {
					t.Error("authorization code exchange is missing the secret or verifier")
				}
			case "urn:ietf:params:oauth:grant-type:device_code":
				if polls.Add(1) == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":"authorization_declined","error_description":"fixture denied"}`)
					return
				}
			default:
				t.Errorf("unexpected OAuth grant %q", r.Form.Get("grant_type"))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, tokenJSON)
		case "/v1.0/drives/" + driveID:
			discoveries.Add(1)
			if r.Header.Get("Authorization") != "Bearer new-access" {
				t.Error("drive discovery did not use the fresh token")
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"driveType":"documentLibrary","name":"Team Files"}`, driveID)
		case "/v1.0/drives/" + driveID + "/root":
			_, _ = io.WriteString(w, `{"id":"root","name":"root","folder":{}}`)
		case "/v1.0/drives/" + driveID + "/items/root/children":
			if r.Header.Get("Authorization") != "Bearer new-access" {
				t.Error("saved connection did not use the new token")
			}
			_, _ = io.WriteString(w, `{"value":[]}`)
		default:
			t.Errorf("unexpected Microsoft request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer oauthGraph.Close()
	previous := http.DefaultTransport
	transport := previous.(*http.Transport).Clone()
	transport.TLSClientConfig = oauthGraph.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.TLSClientConfig.InsecureSkipVerify = true // The loopback certificate uses a different hostname.
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case "login.microsoftonline.com:443", "graph.microsoft.com:443":
			return (&net.Dialer{}).DialContext(ctx, network, oauthGraph.Listener.Addr().String())
		default:
			return nil, fmt.Errorf("unexpected dial to %s", addr)
		}
	}
	http.DefaultTransport = transport
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		http.DefaultTransport = previous
	})

	srv, _ := setupTestServer(t, true)
	srv.factory = provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	handler := srv.Handler()
	request := func(method, path string, status int, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(raw)))
		if rec.Code != status {
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, rec.Code, status, rec.Body.String())
		}
		return rec
	}
	data := func(rec *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var response struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response.Data
	}
	params := map[string]string{
		"region": "global", "tenant_id": "tenant", "client_id": "fixture-app",
		"client_secret": "fixture-secret", "drive_id": driveID, "proxy_url": "direct",
	}
	const base = "/api/v1/remotes/oauth/onedrive/"
	checkLibrary := func(result map[string]any) {
		t.Helper()
		token, ok := result["token_json"].(string)
		if result["drive_id"] != driveID || result["drive_type"] != "documentLibrary" || !ok || token == "" {
			t.Fatalf("unexpected OneDrive document library response: %+v", result)
		}
	}
	manual := data(request(http.MethodPost, base+"auth-url", http.StatusOK, params))
	checkLibrary(data(request(http.MethodPost, base+"exchange", http.StatusOK, map[string]any{
		"session_id": manual["session_id"], "callback_input": "mock-code",
	})))
	web := data(request(http.MethodPost, base+"auth-url", http.StatusOK, params))
	callback := request(http.MethodGet, "/api/v1/oauth/onedrive/callback?code=mock-code&state="+url.QueryEscape(web["state"].(string)), http.StatusOK, nil)
	if body := callback.Body.String(); !strings.Contains(body, driveID) || !strings.Contains(body, "documentLibrary") {
		t.Fatal("web callback omitted the selected SharePoint library")
	}
	startDevice := func() string {
		return data(request(http.MethodPost, base+"device", http.StatusOK, params))["session_id"].(string)
	}
	deniedURL := base + "device/" + startDevice()
	if result := data(request(http.MethodGet, deniedURL, http.StatusOK, nil)); result["status"] != "denied" {
		t.Fatalf("unexpected denial response: %+v", result)
	}
	if result := data(request(http.MethodGet, deniedURL, http.StatusOK, nil)); result["status"] != "expired" || polls.Load() != 1 {
		t.Fatalf("denied session still invokes OAuth: %+v, polls=%d", result, polls.Load())
	}
	authorized := data(request(http.MethodGet, base+"device/"+startDevice(), http.StatusOK, nil))
	checkLibrary(authorized)
	if discoveries.Load() != 3 {
		t.Fatalf("selected drive discoveries = %d, want 3", discoveries.Load())
	}

	ctx := t.Context()
	const remoteID = "onedrive-reauthorize"
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: remoteID, Name: "SharePoint", Driver: "onedrive", ProxyURL: "direct",
		Config: map[string]string{
			"region": "global", "tenant_id": "tenant", "client_id": "fixture-app", "client_secret": "obsolete-secret",
			"drive_id": driveID, "auth_flow": "auth_code", "token": `{"access_token":"old-access"}`,
			"tenant_url": oauthGraph.URL, "tenant_api_version": "v1.0", "insecure_skip_verify": "true",
		},
	}); err != nil {
		t.Fatal(err)
	}
	remoteURL := "/api/v1/remotes/" + remoteID
	request(http.MethodPut, remoteURL, http.StatusBadRequest, map[string]any{
		"config": map[string]string{"auth_flow": "device_code", "token": "********"},
	})
	request(http.MethodPut, remoteURL, http.StatusOK, map[string]any{
		"preserve_sync_history": true,
		"config":                map[string]any{"auth_flow": "device_code", "drive_type": authorized["drive_type"], "token": authorized["token_json"]},
	})
	stored, err := srv.store.GetRemote(ctx, srv.cipher, remoteID)
	if err != nil || stored.Config["drive_id"] != driveID || stored.Config["drive_type"] != "documentLibrary" || stored.Config["token"] != authorized["token_json"] {
		t.Fatalf("reauthorization of selected drive failed: %v, config=%+v", err, stored.Config)
	}
	request(http.MethodPut, remoteURL, http.StatusBadRequest, map[string]any{
		"preserve_sync_history": true,
		"config":                map[string]string{"drive_id": "another-library"},
	})
	if result := data(request(http.MethodPost, remoteURL+"/test", http.StatusOK, nil)); result["ok"] != true {
		t.Fatalf("saved document library connection failed: %+v", result)
	}
}
