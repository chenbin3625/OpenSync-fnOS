package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/ctfile"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestCtFileRemoteLifecycle(t *testing.T) {
	const session = "mock-ctfile-credential"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var args map[string]any
		if err := json.NewDecoder(r.Body).Decode(&args); err != nil || args["session"] != session {
			t.Errorf("unexpected CtFile session request: %v %v", args, err)
			fmt.Fprint(w, `{"code":401}`)
			return
		}
		switch r.URL.Path {
		case "/v1/user/info/profile":
			fmt.Fprint(w, `{"code":200,"userid":42}`)
		case "/v1/private/folder/list":
			if args["folder_id"] != "d42" {
				t.Errorf("wrong root in folder/list: %v", args)
			}
			fmt.Fprint(w, `{"code":200,"results":[{"key":"d99","name":"Documents"}]}`)
		case "/v1/private/file/list":
			if args["folder_id"] != "d42" {
				t.Errorf("wrong root in file/list: %v", args)
			}
			fmt.Fprint(w, `{"code":200,"results":[]}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	provider.RegisterCtFileOpener(ctfile.Open)
	_, st, cipher, handler := newDriversTestServer(t)
	request := func(method, path, jsonBody string, status int) string {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(jsonBody)))
		if w.Code != status || bytes.Contains(w.Body.Bytes(), []byte(session)) {
			t.Fatalf("%s %s: HTTP %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.String()
	}

	request(http.MethodPost, "/api/v1/remotes", `{"name":"CtFile","driver":"ctfile","config":{"cloud_type":"private"}}`, http.StatusBadRequest)
	created := request(http.MethodPost, "/api/v1/remotes", fmt.Sprintf(`{"name":"CtFile","driver":"ctfile","proxy_url":"direct","config":{"session":%q,"cloud_type":"private","root_folder_id":"42","base_url":%q}}`, session, server.URL+"/v1"), http.StatusCreated)
	var remote struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal([]byte(created), &remote); err != nil || remote.Data.Config["session"] != "********" || remote.Data.RateLimitQPS != 3 {
		t.Fatalf("wrong remote defaults: %+v %v", remote, err)
	}
	endpoint := "/api/v1/remotes/" + remote.Data.ID
	request(http.MethodPut, endpoint, `{"config":{"session":"","cloud_type":"private"}}`, http.StatusOK)
	request(http.MethodPut, endpoint, `{"config":{"root_folder_id":"f123"}}`, http.StatusBadRequest)
	stored, err := st.GetRemote(context.Background(), cipher, remote.Data.ID)
	if err != nil || stored.Config["session"] != session || stored.Config["root_folder_id"] != "42" {
		t.Fatalf("stored credentials or root changed: %v", err)
	}
	if body := request(http.MethodPost, endpoint+"/test", "", http.StatusOK); !strings.Contains(body, `"ok":true`) {
		t.Fatalf("connection test failed: %s", body)
	}
	if body := request(http.MethodGet, endpoint+"/browse", "", http.StatusOK); !strings.Contains(body, `"name":"Documents"`) {
		t.Fatalf("browse response missing folder: %s", body)
	}
	for _, input := range []string{`{"session":"` + session + `"}`, "session=" + session} {
		if output := redactSecretsText(input); strings.Contains(output, session) || !strings.Contains(output, "********") {
			t.Fatalf("session leaked in diagnostics: %q", output)
		}
	}
	request(http.MethodPut, endpoint, `{"preserve_sync_history":true,"config":{"session":"mock-renewed-session"}}`, http.StatusOK)
	request(http.MethodPut, endpoint, `{"preserve_sync_history":true,"config":{"cloud_type":"public"}}`, http.StatusBadRequest)
}
