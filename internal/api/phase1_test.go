package api

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fn-cloudsync/fn-cloudsync/internal/config"
	"github.com/fn-cloudsync/fn-cloudsync/internal/engine"
	"github.com/fn-cloudsync/fn-cloudsync/internal/fnos"
	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
	"github.com/fn-cloudsync/fn-cloudsync/internal/store"
)

// miniWebDAV is a minimal in-memory RFC 4918 WebDAV server for end-to-end Phase 1 API+Sync tests.
type miniWebDAV struct {
	mu    sync.RWMutex
	dirs  map[string]time.Time
	files map[string]struct {
		data    []byte
		modTime time.Time
	}
}

func newMiniWebDAV() *miniWebDAV {
	now := time.Now().UTC()
	return &miniWebDAV{
		dirs: map[string]time.Time{"/": now, "/sync": now},
		files: make(map[string]struct {
			data    []byte
			modTime time.Time
		}),
	}
}

func (d *miniWebDAV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := path.Clean("/" + r.URL.Path)
	switch r.Method {
	case "PROPFIND":
		depth := r.Header.Get("Depth")
		d.mu.RLock()
		defer d.mu.RUnlock()
		var responses []string
		addDir := func(dp string, mt time.Time) {
			href := dp
			if !strings.HasSuffix(href, "/") {
				href += "/"
			}
			responses = append(responses, `<D:response><D:href>`+xmlEscape(href)+`</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype><D:getlastmodified>`+mt.Format(http.TimeFormat)+`</D:getlastmodified></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
		}
		addFile := func(fp string, sz int, mt time.Time) {
			responses = append(responses, `<D:response><D:href>`+xmlEscape(fp)+`</D:href><D:propstat><D:prop><D:resourcetype/><D:getcontentlength>`+jsonInt(sz)+`</D:getcontentlength><D:getlastmodified>`+mt.Format(http.TimeFormat)+`</D:getlastmodified></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
		}

		if mt, ok := d.dirs[p]; ok {
			addDir(p, mt)
			if depth != "0" {
				for dp, dmt := range d.dirs {
					if dp != p && path.Dir(dp) == p {
						addDir(dp, dmt)
					}
				}
				for fp, f := range d.files {
					if path.Dir(fp) == p {
						addFile(fp, len(f.data), f.modTime)
					}
				}
			}
		} else if f, ok := d.files[p]; ok {
			addFile(p, len(f.data), f.modTime)
		} else {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`+strings.Join(responses, "")+`</D:multistatus>`)

	case "MKCOL":
		d.mu.Lock()
		d.dirs[p] = time.Now().UTC()
		d.mu.Unlock()
		w.WriteHeader(http.StatusCreated)

	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		// Ensure ancestor dirs exist
		for cur := path.Dir(p); cur != "/" && cur != "."; cur = path.Dir(cur) {
			if _, ok := d.dirs[cur]; !ok {
				d.dirs[cur] = time.Now().UTC()
			}
		}
		d.files[p] = struct {
			data    []byte
			modTime time.Time
		}{data: body, modTime: time.Now().UTC()}
		d.mu.Unlock()
		w.WriteHeader(http.StatusCreated)

	case http.MethodGet, http.MethodHead:
		d.mu.RLock()
		f, ok := d.files[p]
		d.mu.RUnlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Last-Modified", f.modTime.Format(http.TimeFormat))
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.ServeContent(w, r, path.Base(p), f.modTime, bytes.NewReader(f.data))

	case http.MethodDelete:
		d.mu.Lock()
		delete(d.files, p)
		delete(d.dirs, p)
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestPhase1EndToEndWebDAVSyncAndOAuth(t *testing.T) {
	dav := newMiniWebDAV()
	davSrv := httptest.NewServer(dav)
	defer davSrv.Close()

	dir := t.TempDir()
	localSyncDir := filepath.Join(dir, "nas-share")
	if err := os.MkdirAll(localSyncDir, 0o755); err != nil {
		t.Fatalf("mkdir localSyncDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localSyncDir, "hello.txt"), []byte("hello fn-cloudsync phase1!"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", localSyncDir)

	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer st.Close()

	provider.RegisterQuarkOpener(NewQuarkOpener())
	factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, func(remoteID string, revision int64, expected, changes map[string]string) error {
		return st.UpdateRemoteConfig(context.Background(), cipher, remoteID, revision, expected, changes)
	})

	srv := NewServer(true, "/app/fn-cloudsync", st, cipher, fnos.NewManager(true, []string{localSyncDir}))
	defer srv.Close()

	adapter := NewStoreEngineAdapter(st, cipher, factory)
	sched := engine.NewScheduler(adapter, adapter, srv.WSHub(), engine.WithTickInterval(time.Hour))
	srv.SetRuntime(factory, sched)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("scheduler start: %v", err)
	}
	defer sched.Stop()

	handler := srv.Handler()

	// 1. Create WebDAV remote
	createRemBody, _ := json.Marshal(map[string]any{
		"name":   "Local Test WebDAV",
		"driver": "webdav",
		"config": map[string]string{
			"url":    davSrv.URL,
			"vendor": "standard",
			"user":   "demo",
			"pass":   "secret123",
		},
	})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", bytes.NewReader(createRemBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create remote failed: %d %s", rec.Code, rec.Body.String())
	}
	var remResp struct {
		Data store.Remote `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &remResp)
	remoteID := remResp.Data.ID

	// 2. Update remote with masked password -> must preserve original secret
	updBody := `{"name":"Local Test WebDAV v2","config":{"pass":"********"}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+remoteID, bytes.NewBufferString(updBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("update remote failed: %d %s", rec.Code, rec.Body.String())
	}
	storedRem, err := st.GetRemote(ctx, cipher, remoteID)
	if err != nil || storedRem.Config["pass"] != "secret123" || storedRem.Name != "Local Test WebDAV v2" {
		t.Fatalf("expected preserved secret & updated name, got %+v err=%v", storedRem, err)
	}

	// 3. Test connection against live WebDAV server
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/"+remoteID+"/test", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("test remote failed: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Browse remote root -> must see "sync" directory
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/remotes/"+remoteID+"/browse", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"sync"`) {
		t.Fatalf("browse remote failed: %d %s", rec.Code, rec.Body.String())
	}

	// 5. Create upload_only task and run it via POST /api/v1/tasks/{id}/run
	createTaskBody, _ := json.Marshal(map[string]any{
		"name":          "WebDAV Upload Test",
		"remote_id":     remoteID,
		"local_path":    localSyncDir,
		"remote_path":   "/sync",
		"mode":          "upload_only",
		"watch_enabled": false,
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", bytes.NewReader(createTaskBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create task failed: %d %s", rec.Code, rec.Body.String())
	}
	var taskResp struct {
		Data store.SyncTask `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &taskResp)
	taskID := taskResp.Data.ID

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+taskID+"/run", nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("run task failed: %d %s", rec.Code, rec.Body.String())
	}

	waitCtx, waitCancel := context.WithTimeout(ctx, 10*time.Second)
	defer waitCancel()
	if err := sched.WaitTaskIdle(waitCtx, taskID); err != nil {
		t.Fatalf("wait task idle: %v", err)
	}

	// Verify file actually arrived on our WebDAV server!
	dav.mu.RLock()
	uploaded, ok := dav.files["/sync/hello.txt"]
	dav.mu.RUnlock()
	if !ok || string(uploaded.data) != "hello fn-cloudsync phase1!" {
		t.Fatalf("expected /sync/hello.txt on WebDAV server, ok=%v data=%q", ok, string(uploaded.data))
	}

	// Verify GET /api/v1/tasks/{id}/runs reports success + uploaded_cnt=1
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+taskID+"/runs", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"success"`) || !strings.Contains(rec.Body.String(), `"uploaded_cnt":1`) {
		t.Fatalf("unexpected task runs response: %d %s", rec.Code, rec.Body.String())
	}

	// 6. Verify Google Drive PKCE auth-url endpoint
	gdReq := `{"client_id":"test-client-id.apps.googleusercontent.com","client_secret":"test-secret"}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/oauth/gdrive/auth-url", bytes.NewBufferString(gdReq)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "accounts.google.com") || !strings.Contains(rec.Body.String(), "code_challenge=") {
		t.Fatalf("unexpected gdrive auth-url response: %d %s", rec.Code, rec.Body.String())
	}
}
