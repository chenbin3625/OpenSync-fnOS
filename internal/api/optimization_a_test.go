package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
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

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestMirrorDestinationAPI(t *testing.T) {
	for _, target := range []string{"/copy/", "/copy/child", "/", "/COPY", "/copy2"} {
		t.Run(target, func(t *testing.T) {
			srv, root := setupTestServer(t, true)
			if err := srv.store.CreateRemote(context.Background(), srv.cipher, store.Remote{ID: "r", Name: "cloud", Driver: "onedrive"}); err != nil {
				t.Fatal(err)
			}
			h := srv.Handler()
			create := func(name, path string) *httptest.ResponseRecorder {
				local := filepath.Join(root, name)
				if err := os.MkdirAll(local, 0o700); err != nil {
					t.Error(err)
				}
				return optimizationARequest(t, h, "POST", "/api/v1/tasks", map[string]any{
					"remote_id": "r", "local_path": local, "remote_path": path, "mode": "mirror_upload",
				})
			}
			if rec := create("a", "/copy"); rec.Code != http.StatusCreated {
				t.Fatalf("create A: %d %s", rec.Code, rec.Body)
			}
			rec := create("b", target)
			if target == "/copy2" {
				if rec.Code != http.StatusCreated {
					t.Fatalf("sibling: %d %s", rec.Code, rec.Body)
				}
			} else if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "REMOTE_PATH_CONFLICT") {
				t.Fatalf("overlap: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestMirrorDestinationConcurrentCreate(t *testing.T) {
	srv, root := setupTestServer(t, true)
	if err := srv.store.CreateRemote(context.Background(), srv.cipher, store.Remote{ID: "r", Name: "cloud", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for _, name := range []string{"a", "b"} {
		local := filepath.Join(root, name)
		if err := os.Mkdir(local, 0o700); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			rec := optimizationARequest(t, h, "POST", "/api/v1/tasks", map[string]any{
				"remote_id": "r", "local_path": local, "remote_path": "/copy", "mode": "mirror_upload",
			})
			codes <- rec.Code
		})
	}
	wg.Wait()
	close(codes)
	counts := map[int]int{}
	for code := range codes {
		counts[code]++
	}
	if counts[http.StatusCreated] != 1 || counts[http.StatusConflict] != 1 {
		t.Fatalf("response codes: %v", counts)
	}
}

func TestOptimizationAMirrorLegacyAndPausedBackup(t *testing.T) {
	srv, root := setupTestServer(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: "r", Name: "cloud", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	cloud := &optimizationACloud{files: map[string]provider.RemoteEntry{}}
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)
	startScheduler := func() *engine.Scheduler {
		s := engine.NewScheduler(adapter, cloud, srv.WSHub(), engine.WithTickInterval(15*time.Millisecond))
		if err := s.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Stop)
		srv.SetRuntime(nil, s)
		return s
	}
	makeDir := func(name string) string {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	write := func(dir, name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("photo"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	create := func(dir, start string) store.SyncTask {
		rec := optimizationARequest(t, srv.Handler(), "POST", "/api/v1/tasks", map[string]any{
			"remote_id": "r", "local_path": dir, "remote_path": "/copy", "mode": "upload_only",
			"delete_policy": "ignore_delete", "conflict_policy": "skip", "start_mode": start, "watch_enabled": true,
		})
		var reply struct{ Data store.SyncTask }
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &reply) != nil {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		return reply.Data
	}
	a, b := makeDir("a"), makeDir("b")
	write(a, "shared.jpg")
	write(b, "shared.jpg")
	first, second := create(a, "scheduled"), create(b, "paused")
	if second.Status != engine.StatusPaused {
		t.Fatalf("status at insert: %s", second.Status)
	}
	scheduler := startScheduler()
	h := srv.Handler()
	triggerAndWaitSyncRun(t, ctx, h, scheduler, first.ID)
	rec := optimizationARequest(t, h, "POST", "/api/v1/remotes/r/run", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"triggered":1`) {
		t.Fatalf("connection run should start only the active task: %d %s", rec.Code, rec.Body)
	}
	if err := scheduler.WaitTaskIdle(ctx, first.ID); err != nil || scheduler.TaskRunStatus(second.ID) != engine.StatusPaused {
		t.Fatalf("connection run changed paused task: %v", err)
	}
	if n := scheduler.RunNowBatch(ctx, []string{second.ID}, engine.TriggerSchedule); n != 0 {
		t.Fatalf("scheduled paused task: %d", n)
	}
	if err := scheduler.RunNow(ctx, second.ID, engine.TriggerWatch); err != engine.ErrTaskPaused {
		t.Fatalf("watch trigger: %v", err)
	}
	scheduler.Stop()
	scheduler = startScheduler()
	if scheduler.TaskRunStatus(second.ID) != engine.StatusPaused {
		t.Fatal("restart lost paused task state")
	}
	endpoint := "/api/v1/tasks/" + second.ID
	if rec := optimizationARequest(t, h, "POST", endpoint+"/resume", nil); rec.Code != http.StatusAccepted {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body)
	}
	if err := scheduler.WaitTaskIdle(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	if rows, err := srv.store.LoadBaseline(ctx, second.ID); err != nil || len(rows) != 1 {
		t.Fatalf("resumed task baseline: %v %v", rows, err)
	}
	if err := os.Remove(filepath.Join(a, "shared.jpg")); err != nil {
		t.Fatal(err)
	}
	write(a, "new.jpg")
	triggerAndWaitSyncRun(t, ctx, h, scheduler, first.ID)
	for _, file := range []string{"shared.jpg", "new.jpg"} {
		if _, err := cloud.Stat(ctx, file); err != nil {
			t.Fatalf("backup missing %s: %v", file, err)
		}
	}
	// Upgrade a legacy database containing two unguarded mirror tasks.
	db, err := sql.Open("sqlite", filepath.Join(srv.store.DataDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `UPDATE sync_tasks SET mode = 'mirror_upload' WHERE id IN (?, ?)`, first.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.ReloadTasks(ctx); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"run", "resume", "rescan", "circuit/approve"} {
		rec := optimizationARequest(t, h, "POST", endpoint+"/"+action, map[string]string{"plan_id": "legacy"})
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "REMOTE_PATH_CONFLICT") {
			t.Fatalf("legacy %s: %d %s", action, rec.Code, rec.Body)
		}
	}
	if _, err := cloud.Stat(ctx, "new.jpg"); err != nil {
		t.Fatalf("other task's new photo was lost: %v", err)
	}
	if rows, err := srv.store.LoadBaseline(ctx, second.ID); err != nil || len(rows) != 1 {
		t.Fatalf("blocked legacy task baseline: %v %v", rows, err)
	}
	if rec := optimizationARequest(t, h, "PUT", endpoint, map[string]string{"remote_path": "/copy2"}); rec.Code != http.StatusOK {
		t.Fatalf("repair: %d %s", rec.Code, rec.Body)
	}
	if _, err := adapter.GetTaskSpec(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
}

type optimizationACloud struct {
	provider.Backend
	mu    sync.Mutex
	files map[string]provider.RemoteEntry
}

func (c *optimizationACloud) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return c, false, nil
}

func (c *optimizationACloud) Capabilities() provider.Capabilities {
	return provider.Capabilities{SupportsSetModTime: true}
}

func (c *optimizationACloud) List(context.Context, string) ([]provider.RemoteEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries := make([]provider.RemoteEntry, 0, len(c.files))
	for _, entry := range c.files {
		entries = append(entries, entry)
	}
	return entries, nil
}

func (c *optimizationACloud) Stat(_ context.Context, rel string) (provider.RemoteEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if rel == "" || rel == "/" {
		return provider.RemoteEntry{IsDir: true}, nil
	}
	if entry, ok := c.files[rel]; ok {
		return entry, nil
	}
	return provider.RemoteEntry{}, provider.ErrNotFound
}

func (c *optimizationACloud) Put(_ context.Context, rel string, data io.Reader, _ int64, modified time.Time) (provider.RemoteEntry, error) {
	size, err := io.Copy(io.Discard, data)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	entry := provider.RemoteEntry{Name: path.Base(rel), RelPath: rel, Size: size, ModTime: modified}
	c.mu.Lock()
	c.files[rel] = entry
	c.mu.Unlock()
	return entry, nil
}

func (c *optimizationACloud) Mkdir(context.Context, string) (provider.RemoteEntry, error) {
	return provider.RemoteEntry{IsDir: true}, nil
}

func (c *optimizationACloud) Delete(_ context.Context, rel string) error {
	c.mu.Lock()
	delete(c.files, rel)
	c.mu.Unlock()
	return nil
}

func (c *optimizationACloud) Close() error { return nil }

func TestOptimizationAImportMirrorConflict(t *testing.T) {
	srv, root := setupTestServer(t, true)
	var tasks []backupTask
	for i, name := range []string{"a", "b", "c"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		tasks = append(tasks, backupTask{ID: name, RemoteID: "r", LocalPath: dir,
			RemotePath: []string{"/copy", "/COPY/child", "/copy2"}[i], Mode: "mirror_upload"})
	}
	plain, err := json.Marshal(configBackupPayload{Schema: configBackupSchema, Tasks: tasks,
		Remotes: []backupRemote{{ID: "r", Name: "cloud", Driver: "onedrive"}}})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := config.SealBackup(testBackupPassphrase, plain)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	body := map[string]string{"backup": string(sealed), "passphrase": testBackupPassphrase}
	rec := optimizationARequest(t, h, "POST", "/api/v1/system/config/import/preview", body)
	var reply struct{ Data configImportPlan }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &reply) != nil || len(reply.Data.Tasks) != 3 {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	if item := reply.Data.Tasks[1]; item.Status != "conflict" || len(item.RemotePathIssues) != 1 || item.RemotePathIssues[0].ExistingTaskID != "a" {
		t.Fatalf("conflict item: %+v", item)
	}
	rec = optimizationARequest(t, h, "POST", "/api/v1/system/config/import", body)
	stored, listErr := srv.store.ListTasks(context.Background())
	if rec.Code != http.StatusOK || listErr != nil || len(stored) != 2 {
		t.Fatalf("import: %d %s, tasks %v, err %v", rec.Code, rec.Body, stored, listErr)
	}
}

func TestOptimizationAFilterPrecheck(t *testing.T) {
	srv, root := setupTestServer(t, true)
	if err := srv.store.CreateRemote(context.Background(), srv.cipher, store.Remote{ID: "r", Name: "cloud", Driver: "onedrive"}); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"bad:category.mp4": "12", "bad:large.txt": "12345", "bad:keep.mp4": "123", "good.txt": "1234"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := srv.Handler()
	payload := map[string]any{"remote_id": "r", "local_path": root, "remote_path": "/copy", "mode": "upload_only",
		"ignore_rules": []string{"!bad:keep.mp4", "sub/", "!sub/keep.txt"}, "excluded_categories": []string{"video"},
		"min_file_size_bytes": 3, "max_file_size_bytes": 4}
	rec := optimizationARequest(t, h, "POST", "/api/v1/tasks/precheck", payload)
	var report struct{ Data engine.PathPrecheckReport }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &report) != nil || report.Data.CheckedPaths != 2 ||
		report.Data.IncompatibleCount != 1 || report.Data.Items[0].RelPath != "bad:keep.mp4" {
		t.Fatalf("precheck: %d %s", rec.Code, rec.Body)
	}
	for _, tc := range []struct {
		path, kind, rule string
		size             int
		excluded         bool
	}{
		{"movie.mp4", "file", "", 3, true},
		{"bad:keep.mp4", "file", "!bad:keep.mp4", 3, false},
		{"small.txt", "file", "", 2, true},
		{"good.txt", "file", "", 4, false},
		{"large.txt", "file", "", 5, true},
		{"sub", "dir", "sub/", 0, true},
		{"sub/keep.txt", "file", "!sub/keep.txt", 3, false},
	} {
		payload["path"], payload["type"], payload["size"] = tc.path, tc.kind, tc.size
		rec := optimizationARequest(t, h, "POST", "/api/v1/tasks/filter-preview", payload)
		var result struct{ Data engine.FilterPreview }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Data.Excluded != tc.excluded ||
			(tc.rule != "" && result.Data.Rule != tc.rule) {
			t.Errorf("filter %s: %d %s", tc.path, rec.Code, rec.Body)
		}
	}
}

func optimizationARequest(t *testing.T, h http.Handler, method, endpoint string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Error(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, endpoint, bytes.NewReader(raw)))
	return rec
}
