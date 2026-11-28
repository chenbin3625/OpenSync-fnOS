package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/fn-cloudsync/fn-cloudsync/internal/config"
	"github.com/fn-cloudsync/fn-cloudsync/internal/fnos"
	"github.com/fn-cloudsync/fn-cloudsync/internal/store"
)

func setupTestServer(t *testing.T, devMode bool) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	allowed := filepath.Join(dir, "share")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatalf("mkdir allowed: %v", err)
	}
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", allowed)

	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv := NewServer(devMode, "/app/fn-cloudsync", st, cipher, fnos.NewManager(devMode, nil))
	t.Cleanup(srv.Close)
	return srv, allowed
}

func TestClosedWSHubRejectsNewConnections(t *testing.T) {
	hub := NewWSHub()
	hub.Close()
	recorder := httptest.NewRecorder()
	hub.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/ws", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed hub response = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}
}

func TestAdminGuardAndGatewayPrefix(t *testing.T) {
	srv, _ := setupTestServer(t, false)
	handler := srv.Handler()

	// 1. /healthz works without admin header, both with and without gateway prefix.
	for _, p := range []string{"/healthz", "/app/fn-cloudsync/healthz"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, p, nil)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", p, rec.Code)
		}
	}

	// 2. Non-admin request to API or UI must return 403.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/app/fn-cloudsync/api/v1/system/info", nil)
	req.Header.Set("X-Trim-Isadmin", "false")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin, got %d", rec.Code)
	}

	// 3. Admin request succeeds with gateway prefix preserved or stripped, accepting both "true" and "1".
	for _, tc := range []struct {
		path    string
		isAdmin string
	}{
		{"/api/v1/system/info", "true"},
		{"/app/fn-cloudsync/api/v1/system/info", "true"},
		{"/app/fn-cloudsync/api/v1/system/info", "1"},
	} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("X-Trim-Isadmin", tc.isAdmin)
		req.Header.Set("X-Trim-Userid", "1000")
		req.Header.Set("X-Trim-Username", "admin")
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("admin GET %s (isAdmin=%s) expected 200, got %d: %s", tc.path, tc.isAdmin, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"username":"admin"`) {
			t.Fatalf("expected gateway username in response: %s", rec.Body.String())
		}
	}

	// 4. Exact gateway prefix without trailing slash redirects cleanly to trailing slash.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/app/fn-cloudsync", nil)
	req.Header.Set("X-Trim-Isadmin", "true")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/app/fn-cloudsync/" {
		t.Fatalf("expected 302 -> /app/fn-cloudsync/, got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestUnixSocketAndWebSocketAndCRUD(t *testing.T) {
	srv, allowed := setupTestServer(t, false)

	// Serve over a real Unix Domain Socket just like fnOS $TRIM_APPDEST/app.sock.
	// Use a short /tmp path because macOS limits sun_path to 104 bytes.
	sockDir, err := os.MkdirTemp("/tmp", "fncs-*")
	if err != nil {
		t.Fatalf("mkdirtemp sock: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "app.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	httpSrv := &http.Server{Handler: srv.Handler()}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	})

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}

	// Create remote over Unix socket
	body := `{"name":"My WebDAV","driver":"webdav","config":{"url":"https://dav.example.com","pass":"topsecret"}}`
	req, _ := http.NewRequest(http.MethodPost, "http://unix/app/fn-cloudsync/api/v1/remotes", bytes.NewBufferString(body))
	req.Header.Set("X-Trim-Isadmin", "true")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST remote: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp.StatusCode)
	}
	var createdRemote struct {
		Data store.Remote `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&createdRemote); err != nil {
		t.Fatalf("decode remote: %v", err)
	}
	if createdRemote.Data.Config["pass"] != "********" {
		t.Fatalf("expected masked password, got %q", createdRemote.Data.Config["pass"])
	}

	// Create sync task bound to authorized folder (no name required; local_path is unique ID)
	taskBody, _ := json.Marshal(map[string]any{
		"remote_id":   createdRemote.Data.ID,
		"local_path":  allowed,
		"remote_path": "/Docs",
		"mode":        "upload_only",
	})
	treq, _ := http.NewRequest(http.MethodPost, "http://unix/api/v1/tasks", bytes.NewReader(taskBody))
	treq.Header.Set("X-Trim-Isadmin", "true")
	tresp, err := client.Do(treq)
	if err != nil {
		t.Fatalf("POST task: %v", err)
	}
	defer tresp.Body.Close()
	if tresp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 task, got %d", tresp.StatusCode)
	}

	// Verify WebSocket handshake & ping/pong over Unix socket
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wsCancel()
	wsConn, _, err := websocket.Dial(wsCtx, "ws://unix/app/fn-cloudsync/api/v1/ws", &websocket.DialOptions{
		HTTPClient: client,
		HTTPHeader: http.Header{"X-Trim-Isadmin": []string{"true"}},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer wsConn.CloseNow()

	// Expect immediate system.hello
	_, msg, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("ws read hello: %v", err)
	}
	if !strings.Contains(string(msg), `"type":"system.hello"`) {
		t.Fatalf("expected system.hello, got %s", string(msg))
	}

	// Send ping and expect pong
	if err := wsConn.Write(wsCtx, websocket.MessageText, []byte(`{"type":"ping","echo":"phase0"}`)); err != nil {
		t.Fatalf("ws write ping: %v", err)
	}
	_, pongMsg, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("ws read pong: %v", err)
	}
	if !strings.Contains(string(pongMsg), `"echo":"phase0"`) {
		t.Fatalf("expected pong with echo phase0, got %s", string(pongMsg))
	}
}
