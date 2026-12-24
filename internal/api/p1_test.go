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
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestBandwidthScheduleEffectiveLimits(t *testing.T) {
	loc := time.UTC
	atHour := func(h, m int) time.Time {
		return time.Date(2026, 11, 27, h, m, 0, 0, loc)
	}

	// 1. Daytime schedule [9, 23)
	daytime := config.AppSettings{
		BandwidthUpKBps:   5000,
		BandwidthDownKBps: 10000,
		BandwidthSchedule: &config.BandwidthSchedule{
			Enabled:   true,
			StartHour: 9,
			EndHour:   23,
			UpKBps:    512,
			DownKBps:  1024,
		},
	}
	for _, tc := range []struct {
		name     string
		now      time.Time
		wantUp   int
		wantDown int
	}{
		{"before window 08:59", atHour(8, 59), 5000, 10000},
		{"start boundary 09:00", atHour(9, 0), 512, 1024},
		{"midday 14:30", atHour(14, 30), 512, 1024},
		{"inside upper edge 22:59", atHour(22, 59), 512, 1024},
		{"end boundary exclusive 23:00", atHour(23, 0), 5000, 10000},
		{"late night 02:00", atHour(2, 0), 5000, 10000},
	} {
		up, down := daytime.EffectiveBandwidthLimits(tc.now)
		if up != tc.wantUp || down != tc.wantDown {
			t.Fatalf("daytime %s: got (%d, %d), want (%d, %d)", tc.name, up, down, tc.wantUp, tc.wantDown)
		}
	}

	// 2. Cross-midnight schedule [22, 8) -> active when hour >= 22 || hour < 8
	night := config.AppSettings{
		BandwidthUpKBps:   1000,
		BandwidthDownKBps: 2000,
		BandwidthSchedule: &config.BandwidthSchedule{
			Enabled:   true,
			StartHour: 22,
			EndHour:   8,
			UpKBps:    0,
			DownKBps:  0,
		},
	}
	for _, tc := range []struct {
		name     string
		now      time.Time
		wantUp   int
		wantDown int
	}{
		{"before night 21:59", atHour(21, 59), 1000, 2000},
		{"start night 22:00", atHour(22, 0), 0, 0},
		{"late evening 23:45", atHour(23, 45), 0, 0},
		{"midnight 00:00", atHour(0, 0), 0, 0},
		{"early morning 07:59", atHour(7, 59), 0, 0},
		{"end morning exclusive 08:00", atHour(8, 0), 1000, 2000},
		{"afternoon 15:00", atHour(15, 0), 1000, 2000},
	} {
		up, down := night.EffectiveBandwidthLimits(tc.now)
		if up != tc.wantUp || down != tc.wantDown {
			t.Fatalf("cross-midnight %s: got (%d, %d), want (%d, %d)", tc.name, up, down, tc.wantUp, tc.wantDown)
		}
	}

	// 3. All-day schedule (StartHour == EndHour)
	allDay := config.AppSettings{
		BandwidthUpKBps:   1000,
		BandwidthDownKBps: 2000,
		BandwidthSchedule: &config.BandwidthSchedule{
			Enabled:   true,
			StartHour: 6,
			EndHour:   6,
			UpKBps:    256,
			DownKBps:  512,
		},
	}
	for h := 0; h < 24; h++ {
		up, down := allDay.EffectiveBandwidthLimits(atHour(h, 0))
		if up != 256 || down != 512 {
			t.Fatalf("all-day hour %d: got (%d, %d), want (256, 512)", h, up, down)
		}
	}

	// 4. Disabled schedule & nil schedule always fall back to base limits
	disabled := daytime
	disabled.BandwidthSchedule = &config.BandwidthSchedule{
		Enabled:   false,
		StartHour: 9,
		EndHour:   23,
		UpKBps:    100,
		DownKBps:  200,
	}
	if up, down := disabled.EffectiveBandwidthLimits(atHour(12, 0)); up != 5000 || down != 10000 {
		t.Fatalf("disabled schedule: got (%d, %d), want (5000, 10000)", up, down)
	}
	noSched := config.AppSettings{BandwidthUpKBps: 300, BandwidthDownKBps: 400}
	if up, down := noSched.EffectiveBandwidthLimits(atHour(12, 0)); up != 300 || down != 400 {
		t.Fatalf("nil schedule: got (%d, %d), want (300, 400)", up, down)
	}

	// 5. Verify StoreEngineAdapter.GlobalBandwidthLimits honors persisted all-day BandwidthSchedule
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()
	putBody := `{"bandwidth_up_kbps":4000,"bandwidth_down_kbps":8000,"bandwidth_schedule":{"enabled":true,"start_hour":0,"end_hour":0,"up_kbps":321,"down_kbps":654}}`
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(putBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings failed: %d %s", rec.Code, rec.Body.String())
	}
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)
	if up, down := adapter.GlobalBandwidthLimits(context.Background()); up != 321 || down != 654 {
		t.Fatalf("GlobalBandwidthLimits got (%d, %d), want (321, 654)", up, down)
	}

	// Reject invalid hour in PUT /api/v1/system/settings
	badBody := `{"bandwidth_schedule":{"enabled":true,"start_hour":25,"end_hour":8,"up_kbps":100,"down_kbps":100}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(badBody)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid schedule hours, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestGlobalFullRescanIntervalSettingsAPI(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)

	// 1. Default setting must be 30 days (720h).
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/settings", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET settings failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data config.AppSettings `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode GET settings: %v", err)
	}
	if resp.Data.FullRescanIntervalDays != 30 {
		t.Fatalf("default full_rescan_interval_days = %d, want 30", resp.Data.FullRescanIntervalDays)
	}
	if got := adapter.GlobalFullRescanInterval(context.Background()); got != 30*24*time.Hour {
		t.Fatalf("default GlobalFullRescanInterval = %v, want 720h", got)
	}

	// 2. Updating to 14 days persists and propagates to StoreEngineAdapter.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(`{"full_rescan_interval_days":14}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings 14d failed: %d %s", rec.Code, rec.Body.String())
	}
	if got := adapter.GlobalFullRescanInterval(context.Background()); got != 14*24*time.Hour {
		t.Fatalf("updated GlobalFullRescanInterval = %v, want 336h", got)
	}

	// 3. Invalid/out-of-range values are normalized (0 -> 30, 999 -> 365).
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(`{"full_rescan_interval_days":0}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings 0 failed: %d %s", rec.Code, rec.Body.String())
	}
	if got := adapter.GlobalFullRescanInterval(context.Background()); got != 30*24*time.Hour {
		t.Fatalf("zero normalized GlobalFullRescanInterval = %v, want 720h", got)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(`{"full_rescan_interval_days":999}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings 999 failed: %d %s", rec.Code, rec.Body.String())
	}
	if got := adapter.GlobalFullRescanInterval(context.Background()); got != 365*24*time.Hour {
		t.Fatalf("clamped GlobalFullRescanInterval = %v, want 365d", got)
	}
}

func TestGlobalSyncFolderLimitSettingsAPI(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()
	for _, step := range []struct {
		method, body  string
		status, limit int
	}{
		{http.MethodGet, "", http.StatusOK, 2},
		{http.MethodPut, `{"sync_folders_per_remote":1}`, http.StatusOK, 1},
		{http.MethodPut, `{"sync_folders_per_remote":3}`, http.StatusOK, 3},
		{http.MethodPut, `{"sync_folders_per_remote":4}`, http.StatusBadRequest, 0},
		{http.MethodPut, `{"sync_folders_per_remote":0}`, http.StatusBadRequest, 0},
		{http.MethodPut, `{"sync_folders_per_remote":1.5}`, http.StatusBadRequest, 0},
		{http.MethodGet, "", http.StatusOK, 3},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(step.method, "/api/v1/system/settings", strings.NewReader(step.body)))
		if rec.Code != step.status {
			t.Fatalf("%s %s: status = %d, want %d: %s", step.method, step.body, rec.Code, step.status, rec.Body.String())
		}
		if step.status == http.StatusOK {
			var resp struct {
				Data config.AppSettings `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Data.SyncFoldersPerRemote != step.limit {
				t.Fatalf("%s %s: expected limit %d, response %s, decode error %v", step.method, step.body, step.limit, rec.Body.String(), err)
			}
		}
	}
}

func TestQueuedTaskLifecycleAPI(t *testing.T) {
	srv, localRoot := setupTestServer(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: "remote", Name: "Test", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"active", "waiting"} {
		localPath := filepath.Join(localRoot, id)
		if err := os.Mkdir(localPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := srv.store.CreateTask(ctx, store.SyncTask{
			ID: id, RemoteID: "remote", LocalPath: localPath, RemotePath: "/" + id,
			Mode: string(engine.ModeUploadOnly), Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	started := make(chan struct{}, 2)
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)
	opener := conflictTestOpener(func(runCtx context.Context) (provider.Backend, bool, error) {
		started <- struct{}{}
		<-runCtx.Done()
		return nil, false, runCtx.Err()
	})
	sched := engine.NewScheduler(adapter, opener, srv.WSHub())
	defer sched.Stop()
	srv.SetRuntime(nil, sched)
	handler := srv.Handler()

	request := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body)))
		if rec.Code != want {
			t.Fatalf("%s %s: status = %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
		}
		return rec
	}
	assertWaitingTaskStatus := func(want string) {
		t.Helper()
		rec := request(http.MethodGet, "/api/v1/tasks", "", http.StatusOK)
		var resp struct {
			Data []store.SyncTask `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		for _, task := range resp.Data {
			if task.ID == "waiting" && task.Status == want {
				return
			}
		}
		t.Fatalf("waiting task status should be %q: %s", want, rec.Body.String())
	}
	waitStarted := func() {
		t.Helper()
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("task did not reach backend open", ctx.Err())
		}
	}

	request(http.MethodPut, "/api/v1/system/settings", `{"sync_folders_per_remote":1}`, http.StatusOK)
	request(http.MethodPost, "/api/v1/tasks/active/run", "", http.StatusAccepted)
	waitStarted()
	rec := request(http.MethodPost, "/api/v1/tasks/waiting/rescan", "", http.StatusAccepted)
	if !strings.Contains(rec.Body.String(), `"status":"queued"`) {
		t.Fatalf("rescan did not report a queued task: %s", rec.Body.String())
	}
	assertWaitingTaskStatus(engine.StatusQueued)
	request(http.MethodPost, "/api/v1/tasks/waiting/run", "", http.StatusConflict)
	request(http.MethodPost, "/api/v1/tasks/waiting/pause", "", http.StatusOK)
	assertWaitingTaskStatus(engine.StatusPaused)
	request(http.MethodPost, "/api/v1/tasks/waiting/resume", "", http.StatusAccepted)
	assertWaitingTaskStatus(engine.StatusQueued)

	request(http.MethodPut, "/api/v1/system/settings", `{"sync_folders_per_remote":2}`, http.StatusOK)
	waitStarted()
	assertWaitingTaskStatus(engine.StatusScanning)
}

func TestRealConflictResolutionKeepLocalAndKeepRemote(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dav := newMiniWebDAV()
	var blockWinnerUpload, blockCopyCleanup atomic.Bool
	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if blockWinnerUpload.Load() && r.Method == http.MethodPut && r.URL.Path == "/sync/note.txt" {
			http.Error(w, "injected winner upload failure", http.StatusBadRequest)
			return
		}
		if blockCopyCleanup.Load() && r.Method == http.MethodDelete && strings.Contains(r.URL.Path, ".conflict-") {
			http.Error(w, "injected conflict copy cleanup failure", http.StatusBadRequest)
			return
		}
		dav.ServeHTTP(w, r)
	}))
	defer davSrv.Close()

	workDir := t.TempDir()
	localSyncDir := filepath.Join(workDir, "nas-share")
	if err := os.MkdirAll(localSyncDir, 0o755); err != nil {
		t.Fatalf("mkdir localSyncDir: %v", err)
	}
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", localSyncDir)

	cipher, err := config.LoadOrCreateCipher(filepath.Join(workDir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := store.Open(ctx, filepath.Join(workDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	provider.RegisterQuarkOpener(NewQuarkOpener())
	factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, func(remoteID string, revision int64, expected, changes map[string]string) error {
		return st.UpdateRemoteConfig(context.Background(), cipher, remoteID, revision, expected, changes)
	})

	srv := NewServer(true, "/app/opensync", st, cipher, fnos.NewManager(true, []string{localSyncDir}))
	defer srv.Close()

	adapter := NewStoreEngineAdapter(st, cipher, factory)
	sched := engine.NewScheduler(adapter, adapter, srv.WSHub(), engine.WithTickInterval(time.Hour))
	srv.SetRuntime(factory, sched)

	if err := sched.Start(ctx); err != nil {
		t.Fatalf("scheduler.Start: %v", err)
	}
	defer sched.Stop()

	handler := srv.Handler()

	// Create WebDAV remote
	createRemBody, _ := json.Marshal(map[string]any{
		"name":   "Conflict Test WebDAV",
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

	// Create bidirectional task with keep_both_rename_local
	createTaskBody, _ := json.Marshal(map[string]any{
		"remote_id":       remoteID,
		"local_path":      localSyncDir,
		"remote_path":     "/sync",
		"mode":            "bidirectional",
		"conflict_policy": "keep_both_rename_local",
		"delete_policy":   "propagate",
		"watch_enabled":   false,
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

	// Establish initial baseline for note.txt
	writeLocalTestFile(t, localSyncDir, "note.txt", []byte("baseline note v1"))
	run1 := triggerAndWaitSyncRun(t, ctx, handler, sched, taskID)
	if run1.UploadedCnt != 1 {
		t.Fatalf("initial sync expected uploaded_cnt=1, got %+v", run1)
	}

	setWebDAVFile := func(davPath string, content []byte, modTime time.Time) {
		dav.mu.Lock()
		dav.files[davPath] = struct {
			data    []byte
			modTime time.Time
		}{data: append([]byte(nil), content...), modTime: modTime}
		dav.mu.Unlock()
	}
	getWebDAVFile := func(davPath string) ([]byte, bool) {
		dav.mu.RLock()
		defer dav.mu.RUnlock()
		f, ok := dav.files[davPath]
		if !ok {
			return nil, false
		}
		return append([]byte(nil), f.data...), true
	}

	// --- Scenario 1: Conflict resolved with keep_local ---
	localV2 := []byte("local edit v2 - keep_local winner!")
	remoteV2 := []byte("remote edit v2 - competing cloud content with different length")
	writeLocalTestFile(t, localSyncDir, "note.txt", localV2)
	setWebDAVFile("/sync/note.txt", remoteV2, time.Now().UTC().Add(5*time.Second))

	run2 := triggerAndWaitSyncRun(t, ctx, handler, sched, taskID)
	if run2.ConflictCnt != 1 {
		t.Fatalf("expected 1 conflict on run2, got %+v", run2)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/conflicts?status=open&task_id="+taskID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET open conflicts failed: %d %s", rec.Code, rec.Body.String())
	}
	var conflictsResp struct {
		Data []store.ConflictRecord `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &conflictsResp)
	if len(conflictsResp.Data) != 1 {
		t.Fatalf("expected 1 open conflict, got %d: %+v", len(conflictsResp.Data), conflictsResp.Data)
	}
	c1 := conflictsResp.Data[0]
	if c1.RelPath != "note.txt" || !strings.HasPrefix(c1.ConflictCopyPath, "note.conflict-") {
		t.Fatalf("unexpected conflict record: %+v", c1)
	}

	// Sanity check pre-resolution state: note.txt has remoteV2, conflict copy has localV2 on both sides.
	if got := readLocalTestFile(t, localSyncDir, "note.txt"); !bytes.Equal(got, remoteV2) {
		t.Fatalf("pre-resolution local note.txt = %q, want %q", got, remoteV2)
	}
	if got := readLocalTestFile(t, localSyncDir, c1.ConflictCopyPath); !bytes.Equal(got, localV2) {
		t.Fatalf("pre-resolution local conflict copy = %q, want %q", got, localV2)
	}
	if got, ok := getWebDAVFile("/sync/" + c1.ConflictCopyPath); !ok || !bytes.Equal(got, localV2) {
		t.Fatalf("pre-resolution remote conflict copy ok=%v got=%q, want %q", ok, got, localV2)
	}

	blockWinnerUpload.Store(true)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/conflicts/"+c1.ID+"/resolve", strings.NewReader(`{"action":"keep_local"}`)))
	blockWinnerUpload.Store(false)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed keep_local = %d: %s", rec.Code, rec.Body.String())
	}
	if got := readLocalTestFile(t, localSyncDir, "note.txt"); !bytes.Equal(got, remoteV2) {
		t.Fatalf("failed publish changed the local main path to %q", got)
	}
	if got := readLocalTestFile(t, localSyncDir, c1.ConflictCopyPath); !bytes.Equal(got, localV2) {
		t.Fatalf("failed publish changed the local conflict copy to %q", got)
	}
	if got, ok := getWebDAVFile("/sync/" + c1.ConflictCopyPath); !ok || !bytes.Equal(got, localV2) {
		t.Fatalf("failed publish removed the remote conflict copy: %q, %t", got, ok)
	}
	if got, ok := getWebDAVFile("/sync/note.txt"); !ok || !bytes.Equal(got, remoteV2) {
		t.Fatalf("failed publish removed or changed the remote main path: %q, %t", got, ok)
	}

	// After both main paths are published, a cleanup failure can be retried.
	blockCopyCleanup.Store(true)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/conflicts/"+c1.ID+"/resolve", strings.NewReader(`{"action":"keep_local"}`)))
	blockCopyCleanup.Store(false)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed copy cleanup = %d: %s", rec.Code, rec.Body.String())
	}
	if got := readLocalTestFile(t, localSyncDir, "note.txt"); !bytes.Equal(got, localV2) {
		t.Fatalf("local winner after copy cleanup failure = %q", got)
	}
	if got, ok := getWebDAVFile("/sync/note.txt"); !ok || !bytes.Equal(got, localV2) {
		t.Fatalf("remote winner after copy cleanup failure = %q, %t", got, ok)
	}
	if got, ok := getWebDAVFile("/sync/" + c1.ConflictCopyPath); !ok || !bytes.Equal(got, localV2) {
		t.Fatalf("remote copy after failed cleanup = %q, %t", got, ok)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/conflicts/"+c1.ID+"/resolve", strings.NewReader(`{"action":"keep_local"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST resolve keep_local failed: %d %s", rec.Code, rec.Body.String())
	}

	// Verify local note.txt AND WebDAV /sync/note.txt both hold localV2, and conflict copy is gone from BOTH sides!
	if got := readLocalTestFile(t, localSyncDir, "note.txt"); !bytes.Equal(got, localV2) {
		t.Fatalf("post keep_local local note.txt = %q, want %q", got, localV2)
	}
	if got, ok := getWebDAVFile("/sync/note.txt"); !ok || !bytes.Equal(got, localV2) {
		t.Fatalf("post keep_local WebDAV /sync/note.txt ok=%v got=%q, want %q", ok, got, localV2)
	}
	if _, err := os.Stat(filepath.Join(localSyncDir, filepath.FromSlash(c1.ConflictCopyPath))); !os.IsNotExist(err) {
		t.Fatalf("expected local conflict copy %q to be deleted, stat err=%v", c1.ConflictCopyPath, err)
	}
	if _, ok := getWebDAVFile("/sync/" + c1.ConflictCopyPath); ok {
		t.Fatalf("expected WebDAV conflict copy %q to be deleted", c1.ConflictCopyPath)
	}

	// Follow-up sync MUST be idempotent (zero transfers, zero conflicts)
	runAfterKeepLocal := triggerAndWaitSyncRun(t, ctx, handler, sched, taskID)
	if runAfterKeepLocal.UploadedCnt != 0 || runAfterKeepLocal.DownloadedCnt != 0 || runAfterKeepLocal.DeletedCnt != 0 || runAfterKeepLocal.ConflictCnt != 0 {
		t.Fatalf("post keep_local sync not idempotent: %+v", runAfterKeepLocal)
	}

	// --- Scenario 2: Second conflict resolved with keep_remote ---
	localV3 := []byte("local edit v3 - discardable")
	remoteV3 := []byte("remote edit v3 - keep_remote authoritative winner payload")
	writeLocalTestFile(t, localSyncDir, "note.txt", localV3)
	setWebDAVFile("/sync/note.txt", remoteV3, time.Now().UTC().Add(10*time.Second))

	run3 := triggerAndWaitSyncRun(t, ctx, handler, sched, taskID)
	if run3.ConflictCnt != 1 {
		t.Fatalf("expected 1 conflict on run3, got %+v", run3)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/conflicts?status=open&task_id="+taskID, nil))
	conflictsResp.Data = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &conflictsResp)
	if len(conflictsResp.Data) != 1 {
		t.Fatalf("expected 1 open conflict for scenario 2, got %d: %+v", len(conflictsResp.Data), conflictsResp.Data)
	}
	c2 := conflictsResp.Data[0]

	copyName := filepath.Join(localSyncDir, filepath.FromSlash(c2.ConflictCopyPath))
	copyInfo, err := os.Stat(copyName)
	if err != nil {
		t.Fatal(err)
	}
	lateEdit := []byte("a new revision after the conflict was recorded")
	writeLocalTestFile(t, localSyncDir, c2.ConflictCopyPath, lateEdit)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/conflicts/"+c2.ID+"/resolve", strings.NewReader(`{"action":"keep_remote"}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale keep_remote = %d: %s", rec.Code, rec.Body.String())
	}
	if got := readLocalTestFile(t, localSyncDir, c2.ConflictCopyPath); !bytes.Equal(got, lateEdit) {
		t.Fatalf("stale conflict removed the late edit: %q", got)
	}
	if _, ok := getWebDAVFile("/sync/" + c2.ConflictCopyPath); !ok {
		t.Fatal("stale local conflict removed the remote copy")
	}
	writeLocalTestFile(t, localSyncDir, c2.ConflictCopyPath, localV3)
	if err := os.Chtimes(copyName, copyInfo.ModTime(), copyInfo.ModTime()); err != nil {
		t.Fatal(err)
	}

	// Resolve with keep_remote!
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/conflicts/"+c2.ID+"/resolve", strings.NewReader(`{"action":"keep_remote"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST resolve keep_remote failed: %d %s", rec.Code, rec.Body.String())
	}

	// Verify local & WebDAV note.txt remain remoteV3 and conflict copy is deleted from BOTH sides!
	if got := readLocalTestFile(t, localSyncDir, "note.txt"); !bytes.Equal(got, remoteV3) {
		t.Fatalf("post keep_remote local note.txt = %q, want %q", got, remoteV3)
	}
	if got, ok := getWebDAVFile("/sync/note.txt"); !ok || !bytes.Equal(got, remoteV3) {
		t.Fatalf("post keep_remote WebDAV /sync/note.txt ok=%v got=%q, want %q", ok, got, remoteV3)
	}
	if _, err := os.Stat(filepath.Join(localSyncDir, filepath.FromSlash(c2.ConflictCopyPath))); !os.IsNotExist(err) {
		t.Fatalf("expected local conflict copy %q to be deleted, stat err=%v", c2.ConflictCopyPath, err)
	}
	if _, ok := getWebDAVFile("/sync/" + c2.ConflictCopyPath); ok {
		t.Fatalf("expected WebDAV conflict copy %q to be deleted", c2.ConflictCopyPath)
	}

	// Follow-up sync MUST be idempotent
	runAfterKeepRemote := triggerAndWaitSyncRun(t, ctx, handler, sched, taskID)
	if runAfterKeepRemote.UploadedCnt != 0 || runAfterKeepRemote.DownloadedCnt != 0 || runAfterKeepRemote.DeletedCnt != 0 || runAfterKeepRemote.ConflictCnt != 0 {
		t.Fatalf("post keep_remote sync not idempotent: %+v", runAfterKeepRemote)
	}

	// --- Scenario 3: Path traversal in conflict record MUST be rejected ---
	outsideSentinel := filepath.Join(workDir, "outside-sentinel.txt")
	if err := os.WriteFile(outsideSentinel, []byte("do not touch"), 0o644); err != nil {
		t.Fatalf("write outside sentinel: %v", err)
	}
	if err := st.InsertConflict(ctx, store.ConflictRecord{
		ID:                "conflict-traversal-test",
		TaskID:            taskID,
		RunID:             "run-traversal",
		RelPath:           "note.txt",
		ConflictType:      "modify_modify",
		ResolutionApplied: "keep_both_rename_local",
		ConflictCopyPath:  "../outside-sentinel.txt",
		Status:            "open",
	}); err != nil {
		t.Fatalf("insert traversal conflict: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/conflicts/conflict-traversal-test/resolve", strings.NewReader(`{"action":"delete_copy"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal conflict copy, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(outsideSentinel); err != nil {
		t.Fatalf("outside sentinel file must remain untouched, err=%v", err)
	}
}

func TestConflictDeleteKeepsLocalWhenRemoteUnavailable(t *testing.T) {
	srv, allowed := setupTestServer(t, true)
	ctx := context.Background()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: "remote", Name: "WebDAV", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateTask(ctx, store.SyncTask{ID: "task", RemoteID: "remote", LocalPath: allowed, RemotePath: "/", Mode: "bidirectional"}); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(allowed, "copy.txt")
	if err := os.WriteFile(copyPath, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.InsertConflict(ctx, store.ConflictRecord{ID: "record", TaskID: "task", RelPath: "file.txt", ConflictCopyPath: "copy.txt", Status: "open"}); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/conflicts/record/resolve", strings.NewReader(`{"action":"delete_copy"}`)))
	if recorder.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", recorder.Code, http.StatusInternalServerError)
	}
	if got, err := os.ReadFile(copyPath); err != nil || string(got) != "keep" {
		t.Errorf("conflict copy = %q, %v", got, err)
	}
	if record, err := srv.store.GetConflict(ctx, "record"); err != nil || record.Status != "open" {
		t.Errorf("conflict status = %q, %v", record.Status, err)
	}
}

func TestTaskActionsAPIPersistence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dav := newMiniWebDAV()
	davSrv := httptest.NewServer(dav)
	defer davSrv.Close()

	workDir := t.TempDir()
	localSyncDir := filepath.Join(workDir, "nas-share")
	if err := os.MkdirAll(localSyncDir, 0o755); err != nil {
		t.Fatalf("mkdir localSyncDir: %v", err)
	}
	writeLocalTestFile(t, localSyncDir, "action-test.txt", []byte("persisted sync_actions payload"))
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", localSyncDir)

	cipher, err := config.LoadOrCreateCipher(filepath.Join(workDir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := store.Open(ctx, filepath.Join(workDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	provider.RegisterQuarkOpener(NewQuarkOpener())
	factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, nil)

	srv := NewServer(true, "/app/opensync", st, cipher, fnos.NewManager(true, []string{localSyncDir}))
	defer srv.Close()

	adapter := NewStoreEngineAdapter(st, cipher, factory)
	sched := engine.NewScheduler(adapter, adapter, srv.WSHub(), engine.WithTickInterval(time.Hour))
	srv.SetRuntime(factory, sched)

	if err := sched.Start(ctx); err != nil {
		t.Fatalf("scheduler.Start: %v", err)
	}
	defer sched.Stop()

	handler := srv.Handler()

	// Create WebDAV remote & upload_only task
	createRemBody, _ := json.Marshal(map[string]any{
		"name":   "Actions Test WebDAV",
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

	createTaskBody, _ := json.Marshal(map[string]any{
		"remote_id":     remResp.Data.ID,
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

	// Verify StoreEngineAdapter preserves RemoteParentID across ReplaceRemoteTree -> LoadRemoteTree
	if err := adapter.ReplaceRemoteTree(ctx, taskID, map[string]engine.RemoteEntry{
		"folder/child.txt": {
			RelPath:        "folder/child.txt",
			EntryType:      engine.EntryFile,
			RemoteID:       "gdrive-file-1",
			RemoteParentID: "gdrive-parent-99",
			Size:           42,
			ModTimeNs:      time.Now().UnixNano(),
		},
	}); err != nil {
		t.Fatalf("ReplaceRemoteTree: %v", err)
	}
	loadedRemote, err := adapter.LoadRemoteTree(ctx, taskID)
	if err != nil {
		t.Fatalf("LoadRemoteTree: %v", err)
	}
	if loadedRemote["folder/child.txt"].RemoteParentID != "gdrive-parent-99" {
		t.Fatalf("RemoteParentID not preserved: got %+v", loadedRemote["folder/child.txt"])
	}
	// Reset remote tree before running clean WebDAV sync
	if err := adapter.ReplaceRemoteTree(ctx, taskID, map[string]engine.RemoteEntry{}); err != nil {
		t.Fatalf("clear remote tree: %v", err)
	}

	// Run real WebDAV sync via POST /api/v1/tasks/{id}/run
	run := triggerAndWaitSyncRun(t, ctx, handler, sched, taskID)
	if run.UploadedCnt != 1 {
		t.Fatalf("expected uploaded_cnt=1, got %+v", run)
	}

	// Query GET /api/v1/tasks/{id}/actions
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+taskID+"/actions?limit=50", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/tasks/%s/actions failed: %d %s", taskID, rec.Code, rec.Body.String())
	}
	var actionsResp struct {
		Data []store.SyncActionRow `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &actionsResp); err != nil {
		t.Fatalf("decode actions response: %v", err)
	}
	if len(actionsResp.Data) == 0 {
		t.Fatalf("expected persisted sync_actions rows from sync run, got empty list")
	}

	foundDone := false
	for _, a := range actionsResp.Data {
		if a.TaskID != taskID {
			t.Fatalf("unexpected task_id %q in action row %+v", a.TaskID, a)
		}
		if a.RelPath == "action-test.txt" && a.State == "done" {
			foundDone = true
		}
	}
	if !foundDone {
		t.Fatalf("expected persisted action for action-test.txt with state=done, got %+v", actionsResp.Data)
	}
}

func TestGDriveWebCallbackEndpoint(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	// 1. Invalid / unknown state -> 400 with clear HTML error
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/gdrive/callback?state=invalid-state&code=fake-code", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid state expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("expected text/html content type, got %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "授权会话无效或已过期") {
		t.Fatalf("expected clear expired/invalid state message, got: %s", rec.Body.String())
	}

	// 2. Expired PKCE session -> 400 with HTML error and pruned from memory
	srv.oauthSessions.mu.Lock()
	srv.oauthSessions.gdrive["sid-expired"] = gdrivePKCESession{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURI:  "http://nas.local/api/v1/oauth/gdrive/callback",
		State:        "expired-state-123",
		Verifier:     "verifier-abc",
		ExpiresAt:    time.Now().Add(-1 * time.Minute),
	}
	srv.oauthSessions.mu.Unlock()

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/gdrive/callback?state=expired-state-123&code=fake-code", nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "授权会话无效或已过期") {
		t.Fatalf("expired state expected 400 HTML error, got %d: %s", rec.Code, rec.Body.String())
	}
	srv.oauthSessions.mu.Lock()
	_, stillExists := srv.oauthSessions.gdrive["sid-expired"]
	srv.oauthSessions.mu.Unlock()
	if stillExists {
		t.Fatalf("expected expired session to be pruned")
	}

	// 3. OAuth provider error=access_denied -> 400 clean HTML error (and HTML-escaped)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/gdrive/callback?error=access_denied&error_description=user+%3Cdenied%3E", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("access_denied expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "access_denied") || strings.Contains(body, "<denied>") {
		t.Fatalf("expected escaped access_denied HTML error page, got: %s", body)
	}

	// 4. Missing code/state -> 400 HTML error
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/gdrive/callback", nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("missing params expected 400 HTML error, got %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}

	// 5. Verify success HTML page contains postMessage payload + copyable fallback
	rec = httptest.NewRecorder()
	renderGDriveCallbackSuccessHTML(rec, `{"access_token":"tok-123","refresh_token":"ref-456"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("success page expected 200, got %d", rec.Code)
	}
	succHTML := rec.Body.String()
	if !strings.Contains(succHTML, "opensync:gdrive-token") ||
		!strings.Contains(succHTML, "window.opener?.postMessage") ||
		!strings.Contains(succHTML, "<textarea") ||
		!strings.Contains(succHTML, "tok-123") {
		t.Fatalf("success HTML missing postMessage or copyable fallback: %s", succHTML)
	}
}

func TestOneDriveOAuthEndpointsClientSecretAndWebCallback(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	// 1. Missing client_id rejected on auth-url
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/oauth/onedrive/auth-url", strings.NewReader(`{"region":"global","client_secret":"sec-val"}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_ONEDRIVE_CLIENT") {
		t.Fatalf("expected 400 INVALID_ONEDRIVE_CLIENT, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Valid auth-url request with client_id + client_secret + custom tenant_id creates PKCE session
	reqBody := `{"region":"global","tenant_id":"corp-tenant","client_id":"azure-cid-1","client_secret":"azure-sec-value","redirect_uri":"http://localhost:53682/"}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/oauth/onedrive/auth-url", strings.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("onedrive auth-url failed: %d %s", rec.Code, rec.Body.String())
	}
	var startResp struct {
		Data struct {
			SessionID   string `json:"session_id"`
			AuthURL     string `json:"auth_url"`
			State       string `json:"state"`
			RedirectURI string `json:"redirect_uri"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &startResp); err != nil {
		t.Fatalf("decode auth-url response: %v", err)
	}
	if startResp.Data.SessionID == "" ||
		!strings.Contains(startResp.Data.AuthURL, "login.microsoftonline.com/corp-tenant/oauth2/v2.0/authorize") ||
		!strings.Contains(startResp.Data.AuthURL, "code_challenge=") ||
		startResp.Data.RedirectURI != "http://localhost:53682/" {
		t.Fatalf("unexpected onedrive auth-url response: %+v", startResp.Data)
	}

	// Verify session retains client_secret and tenant_id server-side
	srv.oauthSessions.mu.Lock()
	sess, ok := srv.oauthSessions.onedrivePKCE[startResp.Data.SessionID]
	srv.oauthSessions.mu.Unlock()
	if !ok || sess.ClientSecret != "azure-sec-value" || sess.TenantID != "corp-tenant" || sess.Verifier == "" {
		t.Fatalf("unexpected stored onedrive PKCE session: ok=%v sess=%+v", ok, sess)
	}

	// 3. Invalid state on /api/v1/oauth/onedrive/callback returns clean HTML error
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/onedrive/callback?state=bad&code=abc", nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") || !strings.Contains(rec.Body.String(), "授权会话无效或已过期") {
		t.Fatalf("invalid onedrive callback state expected 400 HTML, got %d %s", rec.Code, rec.Body.String())
	}

	// 4. OAuth error callback escapes HTML and fires opensync:onedrive-error
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/oauth/onedrive/callback?error=access_denied&error_description=%3Cblocked%3E", nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "opensync:onedrive-error") || strings.Contains(rec.Body.String(), "<blocked>") {
		t.Fatalf("unexpected onedrive error callback HTML: %d %s", rec.Code, rec.Body.String())
	}

	// 5. Success callback HTML emits postMessage with token + drive metadata
	rec = httptest.NewRecorder()
	renderOneDriveCallbackSuccessHTML(rec, `{"access_token":"od-tok"}`, map[string]any{
		"type":       "opensync:onedrive-token",
		"token_json": `{"access_token":"od-tok"}`,
		"drive_id":   "drv-1",
		"drive_type": "personal",
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "opensync:onedrive-token") || !strings.Contains(rec.Body.String(), "drv-1") {
		t.Fatalf("unexpected onedrive success callback HTML: %d %s", rec.Code, rec.Body.String())
	}

	// 6. Creating & updating OneDrive remote masks client_secret and preserves it when omitted on edit
	createBody := `{"name":"My OneDrive","driver":"onedrive","config":{"region":"global","auth_flow":"auth_code","client_id":"azure-cid-1","client_secret":"super-secret-val","tenant_id":"corp-tenant","drive_id":"drv-1","drive_type":"business","token":"{\"access_token\":\"a\",\"refresh_token\":\"r\"}"}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(createBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create onedrive remote failed: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data store.Remote `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.Data.Config["client_secret"] != "********" || created.Data.Config["token"] != "********" {
		t.Fatalf("expected masked client_secret & token, got %+v", created.Data.Config)
	}

	updBody := `{"name":"My OneDrive Updated","config":{"region":"global","client_id":"azure-cid-1","client_secret":"","tenant_id":"corp-tenant"}}`
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/"+created.Data.ID, strings.NewReader(updBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("update onedrive remote failed: %d %s", rec.Code, rec.Body.String())
	}
	stored, err := srv.store.GetRemote(context.Background(), srv.cipher, created.Data.ID)
	if err != nil || stored.Config["client_secret"] != "super-secret-val" || stored.Config["drive_id"] != "drv-1" {
		t.Fatalf("expected client_secret & drive_id preserved, got %+v err=%v", stored.Config, err)
	}
}
