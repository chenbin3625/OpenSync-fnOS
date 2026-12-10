package api

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestNutstoreConfigSave(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()
	request := func(method, path string, payload map[string]any, want int) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest(method, path, bytes.NewReader(body)))
		if res.Code != want {
			t.Fatalf("%s %s: got %d, want %d, body %s", method, path, res.Code, want, res.Body.String())
		}
		return res
	}
	const remotes = "/api/v1/remotes"
	cfg := map[string]string{"vendor": " Nutstore ", "user": "test@example.com", "pass": "application-password"}
	for _, tc := range []struct{ name, key, value string }{
		{"empty user", "user", " "},
		{"invalid Basic Auth user", "user", "someone:else"},
		{"empty password", "pass", " "},
		{"masked password", "pass", "********"},
		{"plain HTTP", "url", "http://dav.example.test/dav/"},
		{"missing host", "url", "https:///dav/"},
		{"invalid port", "url", "https://dav.example.test:65536/dav/"},
		{"userinfo", "url", "https://user:pass@dav.example.test/dav/"},
		{"query", "url", "https://dav.example.test/dav/?page=1"},
		{"fragment", "url", "https://dav.example.test/dav/#"},
		{"escaped separator", "url", "https://dav.example.test/dav%2Fdir/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := maps.Clone(cfg)
			invalid[tc.key] = tc.value
			request(http.MethodPost, remotes, map[string]any{"driver": "webdav", "name": tc.name, "config": invalid}, http.StatusBadRequest)
		})
	}

	res := request(http.MethodPost, remotes, map[string]any{"driver": "webdav", "name": "Nutstore", "config": cfg}, http.StatusCreated)
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Data.ID == "" || created.Data.Config["pass"] != "********" {
		t.Fatal("expected a created connection with its application password masked")
	}
	path := remotes + "/" + created.Data.ID
	for _, invalid := range []map[string]string{
		{"user": " "},
		{"user": "someone:else"},
		{"url": "http://dav.example.test/dav/"},
	} {
		request(http.MethodPut, path, map[string]any{"name": "should not persist", "config": invalid}, http.StatusBadRequest)
	}
	rem, err := srv.store.GetRemote(t.Context(), srv.cipher, created.Data.ID)
	if err != nil || rem.Name != "Nutstore" || !maps.Equal(rem.Config, cfg) {
		t.Fatalf("rejected edits changed the stored Nutstore connection: %v", err)
	}
	endpoint := "https://dav.example.test/dav/Photos%20and%20Files/"
	request(http.MethodPut, path, map[string]any{"config": map[string]string{"url": endpoint, "pass": "********"}}, http.StatusOK)
	rem, err = srv.store.GetRemote(t.Context(), srv.cipher, created.Data.ID)
	if err != nil || rem.Config["url"] != endpoint || rem.Config["pass"] != cfg["pass"] {
		t.Fatalf("editing the endpoint did not preserve the application password: %v", err)
	}
	if err := srv.store.CreateRemote(t.Context(), srv.cipher, store.Remote{
		ID: "webdav", Name: "WebDAV", Driver: "webdav",
		Config: map[string]string{"url": endpoint, "user": cfg["user"]},
	}); err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, remotes+"/webdav", map[string]any{
		"config": map[string]string{"vendor": "nutstore", "pass": "********"},
	}, http.StatusBadRequest)
	request(http.MethodPut, remotes+"/webdav", map[string]any{
		"config": map[string]string{"vendor": "nutstore", "pass": cfg["pass"]},
	}, http.StatusOK)
}

func TestNutstoreTaskConcurrency(t *testing.T) {
	srv, root := setupTestServer(t, true)
	handler := srv.Handler()
	for _, remote := range []store.Remote{
		{ID: "nutstore", Name: "Nutstore", Driver: "webdav", Config: map[string]string{"vendor": " Nutstore "}},
		{ID: "webdav", Name: "WebDAV", Driver: "webdav", Config: map[string]string{"vendor": "standard"}},
	} {
		if err := srv.store.CreateRemote(t.Context(), srv.cipher, remote); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, remoteID    string
		concurrency, want int
	}{
		{"preset default", "nutstore", 0, 1},
		{"preset override", "nutstore", 2, 2},
		{"regular WebDAV default", "webdav", 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localPath := filepath.Join(root, tc.name)
			if err := os.Mkdir(localPath, 0o755); err != nil {
				t.Fatal(err)
			}
			payload := map[string]any{"remote_id": tc.remoteID, "local_path": localPath, "remote_path": "/", "mode": "upload_only"}
			if tc.concurrency != 0 {
				payload["concurrency"] = tc.concurrency
			}
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", bytes.NewReader(body)))
			if res.Code != http.StatusCreated {
				t.Fatalf("create task: %d %s", res.Code, res.Body.String())
			}
			var created struct {
				Data store.SyncTask `json:"data"`
			}
			if err := json.Unmarshal(res.Body.Bytes(), &created); err != nil || created.Data.Concurrency != tc.want {
				t.Fatalf("created concurrency = %d, want %d, decode error = %v", created.Data.Concurrency, tc.want, err)
			}
		})
	}
}
