package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func makeAPIScheduleGrid(fill bool) [][]bool {
	g := make([][]bool, 7)
	for d := 0; d < 7; d++ {
		g[d] = make([]bool, 24)
		for h := 0; h < 24; h++ {
			g[d][h] = fill
		}
	}
	return g
}

func TestConnectionRedesignRemoteCRUDAndValidation(t *testing.T) {
	srv, allowed := setupTestServer(t, true)
	factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, nil)
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, factory)
	sched := engine.NewScheduler(adapter, adapter, srv.WSHub(), engine.WithTickInterval(time.Hour))
	srv.SetRuntime(factory, sched)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		sched.Stop()
	})
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("scheduler start: %v", err)
	}
	handler := srv.Handler()

	// 1. Reject invalid connection processing period on POST.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(`{
		"name":"TooFast","driver":"webdav","polling_interval_sec":5,"config":{"url":"https://dav.example.com"}
	}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for polling_interval_sec=5, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Reject negative bandwidth on POST.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(`{
		"name":"NegBW","driver":"webdav","bandwidth_up_kbps":-10,"config":{"url":"https://dav.example.com"}
	}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative bandwidth, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Reject malformed schedule_grid on POST.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(`{
		"name":"BadGrid","driver":"webdav","schedule_enabled":true,"schedule_grid":[[true,false]],"config":{"url":"https://dav.example.com"}
	}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed schedule_grid, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Create remote with processing period, bandwidth, and 7x24 schedule_grid.
	grid := makeAPIScheduleGrid(true)
	grid[2][4] = false
	body, _ := json.Marshal(map[string]any{
		"name":                 "DSM Connection",
		"driver":               "webdav",
		"config":               map[string]string{"url": "https://dav.example.com", "user": "u", "pass": "p"},
		"polling_interval_sec": 180,
		"bandwidth_up_kbps":    500,
		"bandwidth_down_kbps":  1500,
		"schedule_enabled":     true,
		"schedule_grid":        grid,
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST remote failed: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode remote: %v", err)
	}
	if created.Data.PollingIntervalSec != 180 ||
		created.Data.BandwidthUpKBps != 500 || created.Data.BandwidthDownKBps != 1500 || !created.Data.ScheduleEnabled ||
		len(created.Data.ScheduleGrid) != 7 || created.Data.ScheduleGrid[2][4] {
		t.Fatalf("unexpected created remote: %+v", created.Data)
	}

	// 5. Create task with negative size bounds -> clamped to 0, then update them.
	taskBody, _ := json.Marshal(map[string]any{
		"remote_id":           created.Data.ID,
		"local_path":          allowed,
		"remote_path":         "/sync",
		"mode":                "bidirectional",
		"min_file_size_bytes": -10,
		"max_file_size_bytes": -10,
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", bytes.NewReader(taskBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST task failed: %d %s", rec.Code, rec.Body.String())
	}
	var createdTask struct {
		Data store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createdTask); err != nil {
		t.Fatalf("decode task: %v", err)
	}
	if createdTask.Data.MinFileSizeBytes != 0 || createdTask.Data.MaxFileSizeBytes != 0 {
		t.Fatalf("expected negative size bounds clamped to 0, got min=%d max=%d",
			createdTask.Data.MinFileSizeBytes, createdTask.Data.MaxFileSizeBytes)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+createdTask.Data.ID, strings.NewReader(`{"min_file_size_bytes":1,"max_file_size_bytes":52428800}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT task failed: %d %s", rec.Code, rec.Body.String())
	}
	var updTask struct {
		Data store.SyncTask `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &updTask)
	if updTask.Data.MinFileSizeBytes != 1 || updTask.Data.MaxFileSizeBytes != 52428800 {
		t.Fatalf("expected updated size bounds, got min=%d max=%d",
			updTask.Data.MinFileSizeBytes, updTask.Data.MaxFileSizeBytes)
	}

	// 6. Verify StoreEngineAdapter.GetTaskSpec inherits the connection processing period.
	spec, err := adapter.GetTaskSpec(ctx, createdTask.Data.ID)
	if err != nil {
		t.Fatalf("GetTaskSpec: %v", err)
	}
	if spec.BandwidthUpKBps != 500 || spec.BandwidthDownKBps != 1500 ||
		!spec.ScheduleEnabled || len(spec.ScheduleGrid) != 7 ||
		spec.MinFileSizeBytes != 1 || spec.MaxFileSizeBytes != 52428800 {
		t.Fatalf("unexpected inherited TaskSpec: %+v", spec)
	}
	if spec.ScanIntervalSec != 180 || spec.DeltaIntervalSec != 180 {
		t.Fatalf("task intervals should inherit the connection processing period: %+v", spec)
	}

	// 7. PUT remote validation & live update.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+created.Data.ID, strings.NewReader(`{"polling_interval_sec":5}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on PUT polling_interval_sec=5, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+created.Data.ID, strings.NewReader(`{"schedule_grid":[[true]]}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on PUT invalid schedule_grid, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+created.Data.ID, strings.NewReader(`{
		"polling_interval_sec": 90,
		"bandwidth_up_kbps": 800,
		"bandwidth_down_kbps": 0,
		"schedule_enabled": false
	}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT remote failed: %d %s", rec.Code, rec.Body.String())
	}
	spec2, err := adapter.GetTaskSpec(ctx, createdTask.Data.ID)
	if err != nil {
		t.Fatalf("GetTaskSpec after remote PUT: %v", err)
	}
	if spec2.BandwidthUpKBps != 800 || spec2.BandwidthDownKBps != 0 || spec2.ScheduleEnabled {
		t.Fatalf("expected updated TaskSpec after PUT remote, got %+v", spec2)
	}
	if spec2.ScanIntervalSec != 90 || spec2.DeltaIntervalSec != 90 {
		t.Fatalf("task intervals should follow the updated connection period: %+v", spec2)
	}
}

func TestConnectionRedesignPauseResumeRunCascadeAndFilters(t *testing.T) {
	srv, allowed := setupTestServer(t, true)
	ctx := context.Background()

	dir1 := filepath.Join(allowed, "d1")
	dir2 := filepath.Join(allowed, "d2")
	dir3 := filepath.Join(allowed, "d3")
	for _, d := range []string{dir1, dir2, dir3} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	handler := srv.Handler()

	// Seed 2 remotes
	for _, r := range []store.Remote{
		{ID: "rem1", Name: "Conn 1", Driver: "webdav", Config: map[string]string{"url": "http://127.0.0.1:1"}},
		{ID: "rem2", Name: "Conn 2", Driver: "webdav", Config: map[string]string{"url": "http://127.0.0.1:1"}},
	} {
		if err := srv.store.CreateRemote(ctx, srv.cipher, r); err != nil {
			t.Fatalf("create remote %s: %v", r.ID, err)
		}
	}

	// Seed 3 tasks: t1 (rem1, enabled), t2 (rem1, disabled), t3 (rem2, enabled)
	for _, tk := range []store.SyncTask{
		{ID: "t1", RemoteID: "rem1", LocalPath: dir1, RemotePath: "/1", Mode: "bidirectional", Enabled: true},
		{ID: "t2", RemoteID: "rem1", LocalPath: dir2, RemotePath: "/2", Mode: "upload_only", Enabled: false},
		{ID: "t3", RemoteID: "rem2", LocalPath: dir3, RemotePath: "/3", Mode: "download_only", Enabled: true},
	} {
		if err := srv.store.CreateTask(ctx, tk); err != nil {
			t.Fatalf("create task %s: %v", tk.ID, err)
		}
	}

	// 404 on pause/resume/run for nonexistent remote
	for _, ep := range []string{"/api/v1/remotes/missing/pause", "/api/v1/remotes/missing/resume", "/api/v1/remotes/missing/run"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, ep, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("POST %s expected 404, got %d", ep, rec.Code)
		}
	}

	// Pause remote rem1 (no scheduler -> updates status in store directly)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/rem1/pause", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST pause failed: %d %s", rec.Code, rec.Body.String())
	}
	var pauseResp struct {
		Data struct {
			RemoteID string `json:"remote_id"`
			Affected int    `json:"affected"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &pauseResp)
	if pauseResp.Data.RemoteID != "rem1" || pauseResp.Data.Affected != 2 {
		t.Fatalf("unexpected pause response: %+v", pauseResp.Data)
	}
	t1, _ := srv.store.GetTask(ctx, "t1")
	t3, _ := srv.store.GetTask(ctx, "t3")
	if t1.Status != "paused" || t3.Status != "idle" {
		t.Fatalf("expected t1 paused and t3 idle, got t1=%q t3=%q", t1.Status, t3.Status)
	}

	// Resume remote rem1 -> resumes paused tasks of rem1 only
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/rem1/resume", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST resume failed: %d %s", rec.Code, rec.Body.String())
	}
	var resumeResp struct {
		Data struct {
			RemoteID string `json:"remote_id"`
			Affected int    `json:"affected"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resumeResp)
	if resumeResp.Data.RemoteID != "rem1" || resumeResp.Data.Affected != 2 {
		t.Fatalf("unexpected resume response: %+v", resumeResp.Data)
	}
	t1, _ = srv.store.GetTask(ctx, "t1")
	if t1.Status != "idle" {
		t.Fatalf("expected t1 idle after resume, got %q", t1.Status)
	}

	// Attach a live scheduler to test POST /api/v1/remotes/{id}/run (skipping disabled & circuit_open tasks).
	factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, nil)
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, factory)
	sched := engine.NewScheduler(adapter, adapter, srv.WSHub(), engine.WithTickInterval(time.Hour))
	srv.SetRuntime(factory, sched)
	sctx, scancel := context.WithCancel(ctx)
	t.Cleanup(func() {
		scancel()
		sched.Stop()
	})
	if err := sched.Start(sctx); err != nil {
		t.Fatalf("scheduler start: %v", err)
	}

	// t1 is enabled & idle -> should trigger; t2 is disabled -> skipped.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/rem1/run", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST run failed: %d %s", rec.Code, rec.Body.String())
	}
	var runResp struct {
		Data struct {
			RemoteID  string `json:"remote_id"`
			Triggered int    `json:"triggered"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &runResp)
	if runResp.Data.RemoteID != "rem1" || runResp.Data.Triggered != 1 {
		t.Fatalf("unexpected run response: %+v", runResp.Data)
	}
	waitCtx, wcancel := context.WithTimeout(ctx, 3*time.Second)
	defer wcancel()
	_ = sched.WaitTaskIdle(waitCtx, "t1")

	// Seed runs, logs, conflicts across rem1 & rem2 and verify connection-level API filtering.
	now := time.Now().Unix()
	_ = srv.store.CreateSyncRun(ctx, store.SyncRun{ID: "r-rem1", TaskID: "t1", TriggerType: "manual", Status: "success", StartedAt: now - 5, FinishedAt: now})
	_ = srv.store.CreateSyncRun(ctx, store.SyncRun{ID: "r-rem2", TaskID: "t3", TriggerType: "manual", Status: "success", StartedAt: now - 2, FinishedAt: now})
	_ = srv.store.InsertTransferLog(ctx, store.TransferLog{TaskID: "t1", RunID: "r-rem1", ActionType: "upload", RelPath: "a.txt", Bytes: 1234, Status: "ok", CreatedAt: now})
	_ = srv.store.InsertTransferLog(ctx, store.TransferLog{TaskID: "t3", RunID: "r-rem2", ActionType: "download", RelPath: "b.txt", Bytes: 5678, Status: "ok", CreatedAt: now})
	_ = srv.store.InsertConflict(ctx, store.ConflictRecord{ID: "cf1", TaskID: "t1", RunID: "r-rem1", RelPath: "a.txt", ConflictType: "modify_modify", ResolutionApplied: "skipped", Status: "open", CreatedAt: now})
	_ = srv.store.InsertConflict(ctx, store.ConflictRecord{ID: "cf2", TaskID: "t3", RunID: "r-rem2", RelPath: "b.txt", ConflictType: "modify_modify", ResolutionApplied: "skipped", Status: "open", CreatedAt: now})

	// GET /api/v1/runs?remote_id=rem2
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/runs?remote_id=rem2&limit=10", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/runs failed: %d %s", rec.Code, rec.Body.String())
	}
	var runsResp struct {
		Data []store.SyncRun `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &runsResp)
	if len(runsResp.Data) != 1 || runsResp.Data[0].ID != "r-rem2" {
		t.Fatalf("unexpected /api/v1/runs?remote_id=rem2: %+v", runsResp.Data)
	}

	// GET /api/v1/logs/search?remote_id=rem1
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/logs/search?remote_id=rem1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/logs/search failed: %d %s", rec.Code, rec.Body.String())
	}
	var logsResp struct {
		Data store.LogSearchPage `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &logsResp)
	if logsResp.Data.Total != 1 || len(logsResp.Data.Items) != 1 || logsResp.Data.Items[0].RelPath != "a.txt" {
		t.Fatalf("unexpected /api/v1/logs/search?remote_id=rem1: %+v", logsResp.Data)
	}

	// GET /api/v1/conflicts?remote_id=rem2
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/conflicts?remote_id=rem2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/conflicts failed: %d %s", rec.Code, rec.Body.String())
	}
	var confResp struct {
		Data []store.ConflictRecord `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &confResp)
	if len(confResp.Data) != 1 || confResp.Data[0].ID != "cf2" {
		t.Fatalf("unexpected /api/v1/conflicts?remote_id=rem2: %+v", confResp.Data)
	}

	// GET /api/v1/conflicts/search?remote_id=rem1
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/conflicts/search?remote_id=rem1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/conflicts/search failed: %d %s", rec.Code, rec.Body.String())
	}
	var confSearchResp struct {
		Data store.ConflictPage `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &confSearchResp)
	if len(confSearchResp.Data.Items) != 1 || confSearchResp.Data.Items[0].ID != "cf1" {
		t.Fatalf("unexpected /api/v1/conflicts/search?remote_id=rem1: %+v", confSearchResp.Data)
	}

	// GET /api/v1/system/stats includes today_by_remote and open_conflicts_by_remote
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/system/stats failed: %d %s", rec.Code, rec.Body.String())
	}
	var statsResp struct {
		Data struct {
			Today                 store.DailyStats            `json:"today"`
			TodayByRemote         map[string]store.TodayStats `json:"today_by_remote"`
			OpenConflictsByRemote map[string]int              `json:"open_conflicts_by_remote"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &statsResp)
	if statsResp.Data.TodayByRemote["rem1"].BytesUp != 1234 || statsResp.Data.TodayByRemote["rem2"].BytesDown != 5678 {
		t.Fatalf("unexpected today_by_remote: %+v", statsResp.Data.TodayByRemote)
	}
	if statsResp.Data.OpenConflictsByRemote["rem1"] != 1 || statsResp.Data.OpenConflictsByRemote["rem2"] != 1 {
		t.Fatalf("unexpected open_conflicts_by_remote: %+v", statsResp.Data.OpenConflictsByRemote)
	}

	// POST /api/v1/conflicts/acknowledge-all scoped to rem2
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/conflicts/acknowledge-all", bytes.NewBufferString(`{"remote_id":"rem2"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/conflicts/acknowledge-all failed: %d %s", rec.Code, rec.Body.String())
	}
	var ackAllResp struct {
		Data struct {
			Acknowledged int64 `json:"acknowledged"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &ackAllResp)
	if ackAllResp.Data.Acknowledged != 1 {
		t.Fatalf("expected acknowledged=1 for rem2, got %d", ackAllResp.Data.Acknowledged)
	}
	remainingRem2, _ := srv.store.ListConflicts(ctx, "open", "", 10, "rem2")
	remainingRem1, _ := srv.store.ListConflicts(ctx, "open", "", 10, "rem1")
	if len(remainingRem2) != 0 || len(remainingRem1) != 1 {
		t.Fatalf("unexpected remaining open conflicts after ack-all(rem2): rem1=%d rem2=%d", len(remainingRem1), len(remainingRem2))
	}

	// DELETE /api/v1/remotes/rem1 without cascade -> 409 REMOTE_IN_USE
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/remotes/rem1", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 REMOTE_IN_USE without cascade, got %d: %s", rec.Code, rec.Body.String())
	}

	// DELETE /api/v1/remotes/rem1?cascade=true -> 200 and removes child tasks/runs/conflicts
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/remotes/rem1?cascade=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for cascade delete, got %d: %s", rec.Code, rec.Body.String())
	}
	tasksAfter, _ := srv.store.ListTasks(ctx)
	if len(tasksAfter) != 1 || tasksAfter[0].ID != "t3" {
		t.Fatalf("expected only t3 after cascade delete of rem1, got %+v", tasksAfter)
	}
}

func TestTaskNoNameUniqueLocalPathAndNoNesting(t *testing.T) {
	srv, allowed := setupTestServer(t, true)
	ctx := context.Background()
	handler := srv.Handler()

	photos := filepath.Join(allowed, "Photos")
	photos2026 := filepath.Join(photos, "2026")
	photos2026Jan := filepath.Join(photos2026, "Jan")
	photos2 := filepath.Join(allowed, "Photos2")
	docs := filepath.Join(allowed, "Docs")
	docsWork := filepath.Join(docs, "Work")
	for _, d := range []string{photos2026Jan, photos2, docsWork} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	// Symlink inside allowed pointing to a subdirectory of Photos.
	subLink := filepath.Join(allowed, "link-to-photos-2026")
	if err := os.Symlink(photos2026, subLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	for _, rm := range []store.Remote{
		{ID: "r1", Name: "Conn 1", Driver: "webdav", Config: map[string]string{"url": "http://127.0.0.1:1"}},
		{ID: "r2", Name: "Conn 2", Driver: "webdav", Config: map[string]string{"url": "http://127.0.0.1:2"}},
		{ID: "r3", Name: "Conn 3", Driver: "webdav", Config: map[string]string{"url": "http://127.0.0.1:3"}},
	} {
		if err := srv.store.CreateRemote(ctx, srv.cipher, rm); err != nil {
			t.Fatalf("CreateRemote %s: %v", rm.ID, err)
		}
	}

	postTask := func(remoteID, localPath, remotePath string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"remote_id":   remoteID,
			"local_path":  localPath,
			"remote_path": remotePath,
			"mode":        "upload_only",
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", bytes.NewReader(body)))
		return rec
	}

	// 1. Create task without name -> 201 and response contains no "name" field.
	rec := postTask("r1", photos, "/Photos")
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST parent task expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"name"`) {
		t.Fatalf("task response must not contain name field, got %s", rec.Body.String())
	}
	var parentResp struct {
		Data store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parentResp); err != nil {
		t.Fatalf("decode parent task: %v", err)
	}

	// 2. Duplicate local_path on the SAME remote -> 409 LOCAL_PATH_DUPLICATE.
	rec = postTask("r1", photos, "/PhotosDup")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"LOCAL_PATH_DUPLICATE"`) {
		t.Fatalf("POST duplicate on same remote expected 409 LOCAL_PATH_DUPLICATE, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2b. Duplicate local_path on a DIFFERENT remote -> 201 Created.
	rec = postTask("r2", photos, "/PhotosOnR2")
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST same local_path on different remote expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var r2PhotosResp struct {
		Data store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &r2PhotosResp); err != nil {
		t.Fatalf("decode r2 task: %v", err)
	}

	// 3. Nested subdirectory of synced parent on the SAME remote (direct, deep, and via symlink) -> 409 LOCAL_PATH_NESTED.
	for _, nested := range []string{photos2026, photos2026Jan, subLink} {
		rec = postTask("r1", nested, "/Nested")
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"LOCAL_PATH_NESTED"`) {
			t.Fatalf("POST nested subdir %q on same remote expected 409 LOCAL_PATH_NESTED, got %d: %s", nested, rec.Code, rec.Body.String())
		}
	}

	// 3b. Nested subdirectory on a DIFFERENT remote -> 201 Created.
	rec = postTask("r3", photos2026, "/Photos2026OnR3")
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST nested subdir on different remote expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Parent of synced directory on the SAME remote -> 409 LOCAL_PATH_NESTED.
	rec = postTask("r1", allowed, "/Root")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"LOCAL_PATH_NESTED"`) {
		t.Fatalf("POST parent of synced dir on same remote expected 409 LOCAL_PATH_NESTED, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Prefix-similar sibling Photos2 and disjoint Docs/Work on r1 -> 201 Created.
	rec = postTask("r1", photos2, "/Photos2")
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST Photos2 expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var photos2Resp struct {
		Data store.SyncTask `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &photos2Resp)

	rec = postTask("r1", docsWork, "/DocsWork")
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST Docs/Work expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// 6. Updating r1 Photos2 task to conflict with r1's Photos (duplicate), Photos/2026 (subdir), or Docs (parent of Docs/Work) -> 409.
	for _, tc := range []struct {
		path string
		code string
	}{
		{photos, "LOCAL_PATH_DUPLICATE"},
		{photos2026, "LOCAL_PATH_NESTED"},
		{docs, "LOCAL_PATH_NESTED"},
	} {
		updBody, _ := json.Marshal(map[string]any{"local_path": tc.path})
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+photos2Resp.Data.ID, bytes.NewReader(updBody)))
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), tc.code) {
			t.Fatalf("PUT %q on same remote expected 409 %s, got %d: %s", tc.path, tc.code, rec.Code, rec.Body.String())
		}
	}

	// 6b. Updating r2's task to a path synced by r1 (Photos2) -> 200 OK.
	updBody, _ := json.Marshal(map[string]any{"local_path": photos2})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+r2PhotosResp.Data.ID, bytes.NewReader(updBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT r2 task to r1-synced path expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 7. Deleting r1's Photos parent task allows creating Photos/2026 task on r1 (even while r3 syncs Photos/2026).
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/tasks/"+parentResp.Data.ID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE parent task failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = postTask("r1", photos2026, "/Photos2026")
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST Photos/2026 after same-remote parent deletion expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
}

type priorityTestOpener struct {
	openFn func(ctx context.Context, remotePath string) (provider.Backend, bool, error)
}

func (o *priorityTestOpener) OpenBackend(ctx context.Context, _ string, remotePath string) (provider.Backend, bool, error) {
	return o.openFn(ctx, remotePath)
}

func TestResumeAPIsRespectSyncSchedule(t *testing.T) {
	srv, localRoot := setupTestServer(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "remote", Name: "Scheduled remote", Driver: "webdav",
		ScheduleEnabled: true, ScheduleGrid: makeAPIScheduleGrid(false),
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateTask(ctx, store.SyncTask{
		ID: "task", RemoteID: "remote", LocalPath: localRoot, RemotePath: "/sync",
		Mode: string(engine.ModeUploadOnly), Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)
	opener := conflictTestOpener(func(context.Context) (provider.Backend, bool, error) {
		return nil, false, context.Canceled
	})
	sched := engine.NewScheduler(adapter, opener, srv.WSHub(), engine.WithTickInterval(time.Hour))
	defer sched.Stop()
	if err := sched.Start(ctx); err != nil {
		t.Fatal(err)
	}
	srv.SetRuntime(nil, sched)
	handler := srv.Handler()
	for _, test := range []struct {
		name       string
		path       string
		resumeCode int
	}{
		{"task", "/api/v1/tasks/task", http.StatusAccepted},
		{"remote", "/api/v1/remotes/remote", http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			pause := httptest.NewRecorder()
			handler.ServeHTTP(pause, httptest.NewRequestWithContext(ctx, http.MethodPost, test.path+"/pause", nil))
			if pause.Code != http.StatusOK {
				t.Fatalf("pause: %d %s", pause.Code, pause.Body.String())
			}
			resume := httptest.NewRecorder()
			handler.ServeHTTP(resume, httptest.NewRequestWithContext(ctx, http.MethodPost, test.path+"/resume", nil))
			if resume.Code != test.resumeCode {
				t.Fatalf("resume: %d %s", resume.Code, resume.Body.String())
			}
			if err := sched.WaitTaskIdle(ctx, "task"); err != nil {
				t.Fatal(err)
			}
			runs, err := srv.store.ListSyncRuns(ctx, "task", 10)
			if err != nil || len(runs) != 0 {
				t.Fatalf("expected no sync runs outside the schedule, got %+v, err=%v", runs, err)
			}
			task, err := srv.store.GetTask(ctx, "task")
			if err != nil || task.Status != engine.StatusIdle {
				t.Fatalf("expected idle task after resume, got %q, err=%v", task.Status, err)
			}
			if test.name == "task" && !strings.Contains(resume.Body.String(), `"status":"idle"`) {
				t.Fatalf("resume response did not report idle: %s", resume.Body.String())
			}
		})
	}
}

func TestRunAndResumeRemoteHonorTaskPriority(t *testing.T) {
	srv, localRoot := setupTestServer(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "rem-prio-batch", Name: "BatchPriority", Driver: "webdav",
	}); err != nil {
		t.Fatal(err)
	}

	// Create tasks with high/medium earlier and low-priority tasks newest so
	// ListTasks (ORDER BY created_at DESC) returns low-priority tasks first.
	specs := []struct {
		id         string
		remotePath string
		priority   string
		createdAt  int64
	}{
		{id: "t-high", remotePath: "/photos", priority: store.TaskPriorityHigh, createdAt: 100},
		{id: "t-med", remotePath: "/docs", priority: store.TaskPriorityMedium, createdAt: 200},
		{id: "t-low-1", remotePath: "/comics", priority: store.TaskPriorityLow, createdAt: 300},
		{id: "t-low-2", remotePath: "/eagle", priority: store.TaskPriorityLow, createdAt: 400},
	}
	for _, tc := range specs {
		localPath := filepath.Join(localRoot, tc.id)
		if err := os.Mkdir(localPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := srv.store.CreateTask(ctx, store.SyncTask{
			ID:         tc.id,
			RemoteID:   "rem-prio-batch",
			LocalPath:  localPath,
			RemotePath: tc.remotePath,
			Priority:   tc.priority,
			Mode:       string(engine.ModeUploadOnly),
			Enabled:    true,
			CreatedAt:  tc.createdAt,
		}); err != nil {
			t.Fatal(err)
		}
	}

	started := make(chan string, 8)
	var gateMu = make(chan chan struct{}, 1)
	gate1 := make(chan struct{})
	gateMu <- gate1

	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)
	opener := &priorityTestOpener{openFn: func(runCtx context.Context, remotePath string) (provider.Backend, bool, error) {
		started <- remotePath
		g := <-gateMu
		gateMu <- g
		select {
		case <-g:
		case <-runCtx.Done():
			return nil, false, runCtx.Err()
		}
		return nil, false, context.Canceled
	}}
	sched := engine.NewScheduler(adapter, opener, srv.WSHub(), engine.WithTickInterval(time.Hour))
	defer sched.Stop()
	if err := sched.UpdateSyncFolderLimit(2, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	srv.SetRuntime(nil, sched)
	handler := srv.Handler()

	// 1. POST /api/v1/remotes/{id}/run ("全部立即同步") must dispatch high & medium first,
	// even though low-priority tasks are newest in ListTasks.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/rem-prio-batch/run", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /remotes/run failed: %d %s", rec.Code, rec.Body.String())
	}
	var runResp struct {
		Data struct {
			Triggered int `json:"triggered"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &runResp); err != nil {
		t.Fatal(err)
	}
	if runResp.Data.Triggered != 4 {
		t.Fatalf("triggered = %d, want 4", runResp.Data.Triggered)
	}

	gotFirst := []string{<-started, <-started}
	if !((gotFirst[0] == "/photos" && gotFirst[1] == "/docs") || (gotFirst[0] == "/docs" && gotFirst[1] == "/photos")) {
		t.Fatalf("initial /run batch dispatched %v, want [/photos /docs]", gotFirst)
	}
	if !sched.TaskQueued("t-low-1") || !sched.TaskQueued("t-low-2") {
		t.Fatalf("expected low-priority tasks to be queued while high/medium run")
	}

	close(gate1)
	gotNext := []string{<-started, <-started}
	if !((gotNext[0] == "/comics" && gotNext[1] == "/eagle") || (gotNext[0] == "/eagle" && gotNext[1] == "/comics")) {
		t.Fatalf("subsequent /run batch dispatched %v, want [/comics /eagle]", gotNext)
	}
	for _, tc := range specs {
		if err := sched.WaitTaskIdle(ctx, tc.id); err != nil {
			t.Fatalf("WaitTaskIdle(%s): %v", tc.id, err)
		}
	}

	// 2. Pause all tasks on the remote, then POST /api/v1/remotes/{id}/resume must also
	// dispatch high & medium first before low-priority tasks.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/rem-prio-batch/pause", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /remotes/pause failed: %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range specs {
		if err := sched.WaitTaskIdle(ctx, tc.id); err != nil {
			t.Fatalf("WaitTaskIdle after pause (%s): %v", tc.id, err)
		}
	}

	<-gateMu
	gate2 := make(chan struct{})
	gateMu <- gate2

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/rem-prio-batch/resume", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /remotes/resume failed: %d %s", rec.Code, rec.Body.String())
	}
	gotResumeFirst := []string{<-started, <-started}
	if !((gotResumeFirst[0] == "/photos" && gotResumeFirst[1] == "/docs") || (gotResumeFirst[0] == "/docs" && gotResumeFirst[1] == "/photos")) {
		t.Fatalf("initial /resume batch dispatched %v, want [/photos /docs]", gotResumeFirst)
	}
	close(gate2)
	gotResumeNext := []string{<-started, <-started}
	if !((gotResumeNext[0] == "/comics" && gotResumeNext[1] == "/eagle") || (gotResumeNext[0] == "/eagle" && gotResumeNext[1] == "/comics")) {
		t.Fatalf("subsequent /resume batch dispatched %v, want [/comics /eagle]", gotResumeNext)
	}
}

func TestOneLocalFolderToManyCloudsAPI(t *testing.T) {
	srv, allowed := setupTestServer(t, true)
	ctx := context.Background()
	handler := srv.Handler()
	shared := filepath.Join(allowed, "Shared")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c1", "c2", "c3"} {
		if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: id, Name: id, Driver: "webdav", Config: map[string]string{"url": "http://127.0.0.1:1"}}); err != nil {
			t.Fatalf("CreateRemote %s: %v", id, err)
		}
	}
	post := func(remoteID, mode string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"remote_id": remoteID, "local_path": shared, "remote_path": "/Shared", "mode": mode})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", bytes.NewReader(body)))
		return rec
	}

	var created struct {
		Data store.SyncTask `json:"data"`
	}
	createdIDs := make([]string, 0, 2)
	for _, remoteID := range []string{"c1", "c2"} {
		rec := post(remoteID, "upload_only")
		if rec.Code != http.StatusCreated {
			t.Fatalf("upload_only on %s expected 201, got %d: %s", remoteID, rec.Code, rec.Body.String())
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &created)
		createdIDs = append(createdIDs, created.Data.ID)
	}
	for _, mode := range []string{"bidirectional", "download_only"} {
		rec := post("c3", mode)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"LOCAL_PATH_MODE_EXCLUSIVE"`) {
			t.Fatalf("%s on shared folder expected 409 LOCAL_PATH_MODE_EXCLUSIVE, got %d: %s", mode, rec.Code, rec.Body.String())
		}
	}

	// Switching one shared target to bidirectional is rejected.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+created.Data.ID, strings.NewReader(`{"mode":"bidirectional"}`)))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"LOCAL_PATH_MODE_EXCLUSIVE"`) {
		t.Fatalf("PUT mode=bidirectional on shared folder expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	// Unrelated edits on a shared target still succeed.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+created.Data.ID, strings.NewReader(`{"concurrency":4}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT concurrency on shared target expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Each target keeps its own status and last error so the folder-targets view can
	// render them independently.
	if err := srv.store.UpdateTaskStatus(ctx, createdIDs[0], "error", "目标 c1 上传失败"); err != nil {
		t.Fatalf("UpdateTaskStatus: %v", err)
	}
	listRec := httptest.NewRecorder()
	handler.ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, "/api/v1/tasks", nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /tasks expected 200, got %d: %s", listRec.Code, listRec.Body.String())
	}
	var listed struct {
		Data []store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode tasks: %v", err)
	}
	byID := make(map[string]store.SyncTask, len(listed.Data))
	for _, task := range listed.Data {
		byID[task.ID] = task
	}
	bad, good := byID[createdIDs[0]], byID[createdIDs[1]]
	if bad.LocalPath != shared || good.LocalPath != shared {
		t.Fatalf("listed local paths = %q/%q, want both %q", bad.LocalPath, good.LocalPath, shared)
	}
	if bad.Status != "error" || bad.LastError != "目标 c1 上传失败" {
		t.Fatalf("first target status/error = %q/%q, want error/目标 c1 上传失败", bad.Status, bad.LastError)
	}
	if good.Status != "idle" || good.LastError != "" {
		t.Fatalf("second target status/error = %q/%q, want idle/empty", good.Status, good.LastError)
	}
}

func TestReorderTasksUpdatesWaitingRunsAndConnectionBatches(t *testing.T) {
	srv, localRoot := setupTestServer(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const remoteID = "rem-task-order"
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: remoteID, Name: "Task Order", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	for _, priority := range []string{store.TaskPriorityHigh, store.TaskPriorityMedium, store.TaskPriorityLow} {
		localPath := filepath.Join(localRoot, priority)
		if err := os.Mkdir(localPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := srv.store.CreateTask(ctx, store.SyncTask{
			ID: priority, RemoteID: remoteID, LocalPath: localPath, RemotePath: "/" + priority,
			Priority: priority, Mode: string(engine.ModeUploadOnly), Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	started := make(chan string, 3)
	releaseHigh := make(chan struct{})
	opener := &priorityTestOpener{openFn: func(runCtx context.Context, remotePath string) (provider.Backend, bool, error) {
		started <- strings.TrimPrefix(remotePath, "/")
		if remotePath == "/high" {
			select {
			case <-releaseHigh:
			case <-runCtx.Done():
			}
		}
		return nil, false, context.Canceled
	}}
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)
	sched := engine.NewScheduler(adapter, opener, nil)
	defer sched.Stop()
	if err := sched.UpdateSyncFolderLimit(1, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	srv.SetRuntime(nil, sched)
	handler := srv.Handler()
	request := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx))
		if rec.Code != status {
			t.Fatalf("%s %s: %d %s, want %d", method, path, rec.Code, rec.Body.String(), status)
		}
		return rec
	}
	waitStarted := func(ids ...string) {
		t.Helper()
		for _, want := range ids {
			select {
			case got := <-started:
				if got != want {
					t.Fatalf("task started = %s, want %s", got, want)
				}
			case <-ctx.Done():
				t.Fatalf("waiting for %s to start: %v", want, ctx.Err())
			}
		}
	}
	waitIdle := func() {
		t.Helper()
		for _, id := range []string{"low", "medium", "high"} {
			if err := sched.WaitTaskIdle(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
	}

	remotePath := "/api/v1/remotes/" + remoteID
	request(http.MethodPost, remotePath+"/run", "", http.StatusOK)
	waitStarted("high")
	if !sched.TaskQueued("medium") || !sched.TaskQueued("low") {
		t.Fatal("medium and low must be queued while high is active")
	}
	request(http.MethodPut, remotePath+"/task-order", `{"task_ids":["low","low","high"]}`, http.StatusBadRequest)
	request(http.MethodPut, remotePath+"/task-order", `{"task_ids":["low","high"]}`, http.StatusConflict)
	request(http.MethodPut, remotePath+"/task-order", `{"task_ids":["low","medium","high"]}`, http.StatusOK)
	var listed struct {
		Data []store.SyncTask `json:"data"`
	}
	rec := request(http.MethodGet, "/api/v1/tasks", "", http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	wantOrders := map[string]int{"low": 1, "medium": 2, "high": 3}
	if len(listed.Data) != len(wantOrders) {
		t.Fatalf("listed %d tasks, want %d", len(listed.Data), len(wantOrders))
	}
	for _, task := range listed.Data {
		if task.SortOrder != wantOrders[task.ID] || task.Priority != task.ID {
			t.Fatalf("listed task %s: order=%d priority=%q", task.ID, task.SortOrder, task.Priority)
		}
	}
	close(releaseHigh)
	waitStarted("low", "medium")
	waitIdle()

	request(http.MethodPost, remotePath+"/run", "", http.StatusOK)
	waitStarted("low", "medium", "high")
	waitIdle()
	request(http.MethodPost, remotePath+"/pause", "", http.StatusOK)
	request(http.MethodPost, remotePath+"/resume", "", http.StatusOK)
	waitStarted("low", "medium", "high")
}
