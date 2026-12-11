package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func newPhase3TestHarness(t *testing.T) (*Server, *http.ServeMux, *store.Store, *config.Cipher, string) {
	t.Helper()

	base := t.TempDir()
	allowed := filepath.Join(base, "allowed")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatalf("mkdir allowed: %v", err)
	}
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", allowed)

	cipher, err := config.LoadOrCreateCipher(filepath.Join(base, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(base, "state.db"))
	if err != nil {
		t.Fatalf("store open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv := NewServer(true, "/app/opensync", st, cipher, fnos.NewManager(true, []string{allowed}))
	t.Cleanup(srv.Close)

	mux := http.NewServeMux()
	srv.RegisterPhase3Routes(mux)
	return srv, mux, st, cipher, allowed
}

func TestPhase3UpdateTask(t *testing.T) {
	srv, mux, st, cipher, allowed := newPhase3TestHarness(t)
	ctx := context.Background()

	subA := filepath.Join(allowed, "folder-a")
	subB := filepath.Join(allowed, "folder-b")
	outside := filepath.Join(t.TempDir(), "outside")
	for _, d := range []string{subA, subB, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	escapeLink := filepath.Join(allowed, "escape-link")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	// Attach a live scheduler to exercise ReloadTasks on update.
	factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, nil)
	adapter := NewStoreEngineAdapter(st, cipher, factory)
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

	if err := st.CreateRemote(ctx, cipher, store.Remote{
		ID:     "rem-upd",
		Name:   "WebDAV Remote",
		Driver: "webdav",
		Config: map[string]string{"url": "http://127.0.0.1:9999"},
	}); err != nil {
		t.Fatalf("create remote: %v", err)
	}
	if err := st.CreateTask(ctx, store.SyncTask{
		ID:          "task-upd",
		RemoteID:    "rem-upd",
		LocalPath:   subA,
		RemotePath:  "/orig",
		Mode:        "upload_only",
		IgnoreRules: []string{".DS_Store"},
		Enabled:     true,
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := st.BatchUpdateBaseline(ctx, "task-upd", []store.TreeBaselineRow{{RelPath: "old.txt", EntryType: "file"}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskCursor(ctx, "task-upd", "old-location-cursor"); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"open", "resolved"} {
		if err := st.InsertConflict(ctx, store.ConflictRecord{ID: status, TaskID: "task-upd", RelPath: "old.txt", Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpdateTaskStatus(ctx, "task-upd", engine.StatusPaused, ""); err != nil {
		t.Fatal(err)
	}
	if err := sched.ReloadTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sched.RunNow(ctx, "task-upd", engine.TriggerSchedule); !errors.Is(err, engine.ErrTaskPaused) {
		t.Errorf("scheduled run with persisted paused state = %v", err)
		_ = sched.Pause("task-upd")
		waitCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := sched.WaitTaskIdle(waitCtx, "task-upd"); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Valid full update
	payload, _ := json.Marshal(map[string]any{
		"local_path":             subB,
		"remote_path":            "/updated",
		"mode":                   "bidirectional",
		"conflict_policy":        "remote_wins",
		"delete_policy":          "trash_local",
		"ignore_rules":           []string{"*.tmp", "node_modules/"},
		"watch_enabled":          true,
		"scan_interval_sec":      900,
		"delta_interval_sec":     60,
		"full_scan_interval_sec": 7200,
		"concurrency":            5,
		"bandwidth_up_kbps":      2048,
		"bandwidth_down_kbps":    4096,
		"mass_delete_threshold":  0.35,
		"enabled":                false,
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/task-upd", bytes.NewReader(payload)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Data store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	wantSubB, _ := filepath.EvalSymlinks(subB)
	if resp.Data.LocalPath != wantSubB ||
		resp.Data.RemotePath != "/updated" ||
		resp.Data.Mode != "bidirectional" ||
		resp.Data.ConflictPolicy != "remote_wins" ||
		resp.Data.DeletePolicy != "trash_local" ||
		!resp.Data.WatchEnabled ||
		resp.Data.ScanIntervalSec != 900 ||
		resp.Data.DeltaIntervalSec != 60 ||
		resp.Data.FullScanIntervalSec != 7200 ||
		resp.Data.Concurrency != 5 ||
		resp.Data.BandwidthUpKBps != 2048 ||
		resp.Data.BandwidthDownKBps != 4096 ||
		resp.Data.MassDeleteThreshold != 0.35 ||
		resp.Data.Enabled ||
		len(resp.Data.IgnoreRules) != 2 || resp.Data.IgnoreRules[0] != "*.tmp" {
		t.Fatalf("unexpected updated task response: %+v", resp.Data)
	}

	stored, err := st.GetTask(ctx, "task-upd")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if stored.LocalPath != wantSubB || stored.Mode != "bidirectional" || stored.Enabled {
		t.Fatalf("persisted task mismatch: %+v", stored)
	}
	if baseline, err := st.LoadBaseline(ctx, stored.ID); err != nil || len(baseline) != 0 {
		t.Errorf("baseline after changing task roots = %v, %v", baseline, err)
	}
	if rt, err := st.GetTaskRuntime(ctx, stored.ID); err != nil || rt.RemoteCursor != "" {
		t.Errorf("cursor after changing task roots = %q, %v", rt.RemoteCursor, err)
	}
	for id, want := range map[string]string{"open": "stale", "resolved": "resolved"} {
		if conflict, err := st.GetConflict(ctx, id); err != nil || conflict.Status != want {
			t.Errorf("conflict %q after changing task roots = %q, %v; want %q", id, conflict.Status, err, want)
		}
	}

	// 2. Reject unauthorized path outside root -> 403
	unauthBody, _ := json.Marshal(map[string]any{"local_path": outside})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/task-upd", bytes.NewReader(unauthBody)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized path, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Reject symlink escaping root -> 403
	symBody, _ := json.Marshal(map[string]any{"local_path": escapeLink})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/task-upd", bytes.NewReader(symBody)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for escaping symlink, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Reject invalid mode -> 400
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/task-upd", strings.NewReader(`{"mode":"mirror_magic"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid mode, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Reject nonexistent task -> 404
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/missing-id", strings.NewReader(`{"mode":"upload_only"}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown task, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSearchConflictsFindsOlderRowsAndPaginatesSameSecond(t *testing.T) {
	srv, _, st, cipher, allowed := newPhase3TestHarness(t)
	ctx := context.Background()
	if err := st.CreateRemote(ctx, cipher, store.Remote{ID: "remote", Name: "WebDAV", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTask(ctx, store.SyncTask{ID: "task", RemoteID: "remote", LocalPath: allowed, RemotePath: "/", Mode: "bidirectional"}); err != nil {
		t.Fatal(err)
	}
	for i := range 130 {
		status, at, name := "open", int64(100), "folder/report%_.txt"
		if i >= 62 {
			status, at, name = "resolved", 200, "folder/report21.txt"
		}
		if err := st.InsertConflict(ctx, store.ConflictRecord{ID: fmt.Sprintf("c-%03d", i), TaskID: "task", RelPath: name, Status: status, CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	q := url.Values{"status": {"open"}, "q": {"%_"}, "limit": {"25"}}
	seen := make(map[string]bool)
	for i := range 3 {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/conflicts/search?"+q.Encode(), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d returned %d: %s", i, rec.Code, rec.Body)
		}
		var resp struct {
			Data struct {
				Items       []store.ConflictRecord `json:"items"`
				NextID      string                 `json:"next_id"`
				NextCreated int64                  `json:"next_created_at"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		for _, row := range resp.Data.Items {
			if seen[row.ID] || row.Status != "open" || !strings.Contains(row.RelPath, "%_") {
				t.Fatalf("unexpected row %q", row.ID)
			}
			seen[row.ID] = true
		}
		q.Set("before_id", resp.Data.NextID)
		q.Set("before_created_at", fmt.Sprint(resp.Data.NextCreated))
		if (resp.Data.NextID != "") != (i < 2) {
			t.Fatalf("unexpected cursor after page %d: %q", i, resp.Data.NextID)
		}
	}
	if len(seen) != 62 {
		t.Fatalf("loaded %d historical matches, want 62", len(seen))
	}
}

func TestPhase3SearchLogsFilteringAndPagination(t *testing.T) {
	_, mux, st, _, _ := newPhase3TestHarness(t)
	ctx := context.Background()
	now := time.Now().Unix()

	logs := []store.TransferLog{
		{TaskID: "t1", RunID: "r1", ActionType: "upload", RelPath: "Photos/Vacation_01.jpg", Bytes: 100, Status: "ok", CreatedAt: now - 50},
		{TaskID: "t1", RunID: "r1", ActionType: "upload", RelPath: "Photos/Vacation_02.jpg", Bytes: 200, Status: "failed", ErrorMsg: "HTTP 503 timeout", CreatedAt: now - 40},
		{TaskID: "t1", RunID: "r1", ActionType: "download", RelPath: "Docs/Report.pdf", Bytes: 300, Status: "ok", CreatedAt: now - 30},
		{TaskID: "t2", RunID: "r2", ActionType: "upload", RelPath: "Photos/Family_03.jpg", Bytes: 400, Status: "failed", ErrorMsg: "quota exceeded", CreatedAt: now - 20},
		{TaskID: "t1", RunID: "r2", ActionType: "delete_local", RelPath: "Photos/Old_04.jpg", Bytes: 50, Status: "ok", CreatedAt: now - 10},
		{TaskID: "t1", RunID: "r3", ActionType: "upload", RelPath: "Photos/Vacation_05.jpg", Bytes: 500, Status: "ok", CreatedAt: now},
	}
	for _, l := range logs {
		if err := st.InsertTransferLog(ctx, l); err != nil {
			t.Fatalf("insert transfer log: %v", err)
		}
	}

	type searchResp struct {
		Data store.LogSearchPage `json:"data"`
	}

	// Filter by case-insensitive keyword matching rel_path across tasks
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/logs/search?q=vacation", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("search q=vacation failed: %d %s", rec.Code, rec.Body.String())
	}
	var p searchResp
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if p.Data.Total != 3 || len(p.Data.Items) != 3 || p.Data.HasMore {
		t.Fatalf("expected 3 vacation logs, got %+v", p.Data)
	}

	// Filter by keyword matching error_msg + status=failed
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/logs/search?status=failed&q=TIMEOUT", nil))
	p = searchResp{}
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if p.Data.Total != 1 || len(p.Data.Items) != 1 || p.Data.Items[0].RelPath != "Photos/Vacation_02.jpg" {
		t.Fatalf("expected 1 failed timeout log, got %+v", p.Data)
	}

	// Filter by keyword matching action_type
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/logs/search?q=DELETE_LOCAL", nil))
	p = searchResp{}
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if p.Data.Total != 1 || len(p.Data.Items) != 1 || p.Data.Items[0].ActionType != "delete_local" {
		t.Fatalf("expected 1 delete_local log, got %+v", p.Data)
	}

	// Cursor pagination over task_id=t1 (5 total rows), limit=2 -> 3 pages (2, 2, 1)
	var collected []int64
	var beforeID int64
	for pageNum := 1; pageNum <= 5; pageNum++ {
		urlStr := "/api/v1/logs/search?task_id=t1&limit=2"
		if beforeID > 0 {
			urlStr += "&before_id=" + jsonInt(int(beforeID))
		}
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, urlStr, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d failed: %d %s", pageNum, rec.Code, rec.Body.String())
		}
		p = searchResp{}
		_ = json.Unmarshal(rec.Body.Bytes(), &p)
		if p.Data.Total != 5 {
			t.Fatalf("page %d expected total=5, got %d", pageNum, p.Data.Total)
		}
		for _, item := range p.Data.Items {
			collected = append(collected, item.ID)
		}
		if !p.Data.HasMore {
			if p.Data.NextBeforeID != 0 {
				t.Fatalf("expected next_before_id=0 on last page, got %d", p.Data.NextBeforeID)
			}
			break
		}
		if p.Data.NextBeforeID == 0 {
			t.Fatalf("page %d has_more=true but next_before_id=0", pageNum)
		}
		beforeID = p.Data.NextBeforeID
	}

	if len(collected) != 5 {
		t.Fatalf("expected 5 paginated items for t1, got %d (%v)", len(collected), collected)
	}
	for i := 1; i < len(collected); i++ {
		if collected[i] >= collected[i-1] {
			t.Fatalf("expected strictly descending IDs across pages, got %v", collected)
		}
	}
}

func TestPhase3SystemStats(t *testing.T) {
	_, mux, st, cipher, _ := newPhase3TestHarness(t)
	ctx := context.Background()

	// Seed 4 remotes across statuses: 2 ready, 1 auth_expired, 1 error.
	remotes := []store.Remote{
		{ID: "r1", Name: "Ready1", Driver: "webdav", Status: "ready", Config: map[string]string{}},
		{ID: "r2", Name: "Ready2", Driver: "webdav", Status: "ready", Config: map[string]string{}},
		{ID: "r3", Name: "Expired", Driver: "quark", Status: "auth_expired", Config: map[string]string{}},
		{ID: "r4", Name: "Broken", Driver: "gdrive", Status: "error", Config: map[string]string{}},
	}
	for _, rm := range remotes {
		if err := st.CreateRemote(ctx, cipher, rm); err != nil {
			t.Fatalf("create remote %s: %v", rm.ID, err)
		}
	}

	now := time.Now()
	todayTs := now.Unix()
	yesterdayTs := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Add(-1 * time.Hour).Unix()

	// Seed today's & yesterday's logs
	seedLogs := []store.TransferLog{
		{TaskID: "t1", RunID: "run1", ActionType: "upload", RelPath: "a.bin", Bytes: 1000, Status: "ok", CreatedAt: todayTs},
		{TaskID: "t1", RunID: "run1", ActionType: "upload", RelPath: "b.bin", Bytes: 2500, Status: "success", CreatedAt: todayTs},
		{TaskID: "t1", RunID: "run1", ActionType: "download", RelPath: "c.bin", Bytes: 4000, Status: "ok", CreatedAt: todayTs},
		{TaskID: "t1", RunID: "run1", ActionType: "upload", RelPath: "bad.bin", Bytes: 9999, Status: "failed", ErrorMsg: "boom", CreatedAt: todayTs},
		{TaskID: "t1", RunID: "run1", ActionType: "download", RelPath: "bad2.bin", Bytes: 8888, Status: "failed", ErrorMsg: "boom2", CreatedAt: todayTs},
		// Yesterday's entries must NOT be included in today's totals
		{TaskID: "t1", RunID: "run0", ActionType: "upload", RelPath: "old.bin", Bytes: 50000, Status: "ok", CreatedAt: yesterdayTs},
		{TaskID: "t1", RunID: "run0", ActionType: "download", RelPath: "old2.bin", Bytes: 60000, Status: "ok", CreatedAt: yesterdayTs},
		{TaskID: "t1", RunID: "run0", ActionType: "upload", RelPath: "oldfail.bin", Bytes: 0, Status: "failed", CreatedAt: yesterdayTs},
	}
	for _, l := range seedLogs {
		if err := st.InsertTransferLog(ctx, l); err != nil {
			t.Fatalf("insert log: %v", err)
		}
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Data struct {
			Today          store.DailyStats     `json:"today"`
			WatchUsed      int                  `json:"watch_used"`
			WatchLimit     int                  `json:"watch_limit"`
			RemotesSummary store.RemotesSummary `json:"remotes_summary"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}

	got := resp.Data
	if got.Today.UploadedCnt != 2 || got.Today.DownloadedCnt != 1 || got.Today.FailedCnt != 2 ||
		got.Today.BytesUp != 3500 || got.Today.BytesDown != 4000 {
		t.Fatalf("unexpected today stats: %+v", got.Today)
	}
	if got.RemotesSummary.Total != 4 || got.RemotesSummary.Ready != 2 ||
		got.RemotesSummary.AuthExpired != 1 || got.RemotesSummary.Error != 1 {
		t.Fatalf("unexpected remotes summary: %+v", got.RemotesSummary)
	}
}

func TestPhase3DiagnosticsExportStrictRedaction(t *testing.T) {
	_, mux, st, cipher, allowed := newPhase3TestHarness(t)
	ctx := context.Background()

	// Prepare fake TRIM_PKGVAR/logs/app.log containing secrets
	pkgVar := t.TempDir()
	logDir := filepath.Join(pkgVar, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}
	rawLog := strings.Join([]string{
		"2026-11-27T09:00:00Z INFO starting opensync",
		"2026-11-27T09:01:00Z ERROR proxy=http://user:proxypass@127.0.0.1:7890 failed",
		"2026-11-27T09:02:00Z WARN Authorization: Bearer bearer_secret_777 expired",
		"2026-11-27T09:03:00Z WARN cookie=__puus=secret_cookie_999 pass=super-secret-pass",
		"2026-11-27T09:04:00Z WARN 115 authentication failed UID=pan115-uid; CID=pan115-cid; SEID=pan115-seid; KID=pan115-kid",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "app.log"), []byte(rawLog), 0o600); err != nil {
		t.Fatalf("write app.log: %v", err)
	}
	t.Setenv("TRIM_PKGVAR", pkgVar)
	t.Setenv("TRIM_API_TOKEN", "trim-api-top-secret-token")

	// Settings with authenticated proxy URL
	settings := config.DefaultAppSettings()
	settings.ProxyURL = "http://user:proxypass@127.0.0.1:7890"
	if err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	// Remote with real WebDAV password, Quark cookie, crypt password, and proxy URL with credentials
	if err := st.CreateRemote(ctx, cipher, store.Remote{
		ID:       "rem-secret",
		Name:     "Secret Remote",
		Driver:   "webdav",
		ProxyURL: "http://user:proxypass@127.0.0.1:7890",
		Config: map[string]string{
			"url":    "https://dav.example.com",
			"user":   "alice",
			"pass":   "super-secret-pass",
			"cookie": "__puus=secret_cookie_999",
		},
		CryptEnabled: true,
		CryptConfig: map[string]string{
			"password":  "super-secret-pass",
			"password2": "super-secret-pass",
		},
		LastError: "auth failed with Bearer bearer_secret_777 and __puus=secret_cookie_999",
	}); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}

	if err := st.CreateTask(ctx, store.SyncTask{
		ID:         "task-diag",
		RemoteID:   "rem-secret",
		LocalPath:  allowed,
		RemotePath: "/diag",
		Mode:       "upload_only",
		Enabled:    true,
	}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := st.CreateSyncRun(ctx, store.SyncRun{
		ID:           "run-diag",
		TaskID:       "task-diag",
		Status:       "failed",
		ErrorSummary: "proxy http://user:proxypass@127.0.0.1:7890 rejected",
		StartedAt:    time.Now().Unix(),
		FinishedAt:   time.Now().Unix(),
	}); err != nil {
		t.Fatalf("CreateSyncRun: %v", err)
	}
	if err := st.InsertConflict(ctx, store.ConflictRecord{
		ID:                "conf-diag",
		TaskID:            "task-diag",
		RunID:             "run-diag",
		RelPath:           "doc.txt",
		ConflictType:      "modify_modify",
		ResolutionApplied: "keep_both_rename_local",
		Status:            "open",
	}); err != nil {
		t.Fatalf("InsertConflict: %v", err)
	}
	if err := st.InsertTransferLog(ctx, store.TransferLog{
		TaskID:     "task-diag",
		RunID:      "run-diag",
		ActionType: "upload",
		RelPath:    "doc.txt",
		Status:     "failed",
		ErrorMsg:   "cookie __puus=secret_cookie_999 failed via http://user:proxypass@127.0.0.1:7890",
	}); err != nil {
		t.Fatalf("InsertTransferLog: %v", err)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/diagnostics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("diagnostics export failed: %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("expected Content-Type application/zip, got %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "opensync-diagnostics-") || !strings.Contains(cd, ".zip") {
		t.Fatalf("unexpected Content-Disposition: %q", cd)
	}

	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}

	expectedFiles := map[string]bool{
		"system.json":         false,
		"settings.json":       false,
		"remotes.json":        false,
		"tasks.json":          false,
		"recent_runs.json":    false,
		"open_conflicts.json": false,
		"recent_errors.json":  false,
		"app_log_tail.txt":    false,
	}
	forbidden := []string{
		"super-secret-pass",
		"secret_cookie_999",
		"proxypass",
		"trim-api-top-secret-token",
		"bearer_secret_777",
		"pan115-uid",
		"pan115-cid",
		"pan115-seid",
		"pan115-kid",
	}

	filesContent := make(map[string]string, len(zr.File))
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", f.Name, err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %s: %v", f.Name, err)
		}
		text := string(data)
		filesContent[f.Name] = text

		if _, known := expectedFiles[f.Name]; known {
			expectedFiles[f.Name] = true
		}

		// Verify every .json entry remains valid JSON after redaction.
		if strings.HasSuffix(f.Name, ".json") {
			var parsed any
			if err := json.Unmarshal(data, &parsed); err != nil {
				t.Fatalf("zip entry %s is invalid JSON after redaction: %v\n%s", f.Name, err, text)
			}
		}

		// Assert ZERO secret leakage in EVERY file inside the zip!
		for _, secret := range forbidden {
			if strings.Contains(text, secret) {
				t.Fatalf("SECRET LEAKED in %s: found %q in:\n%s", f.Name, secret, text)
			}
		}
	}

	for name, seen := range expectedFiles {
		if !seen {
			t.Fatalf("missing expected file %q in diagnostics zip", name)
		}
	}
	if !strings.Contains(filesContent["settings.json"], "http://***:***@127.0.0.1:7890") {
		t.Fatalf("expected redacted proxy_url in settings.json, got:\n%s", filesContent["settings.json"])
	}
	if !strings.Contains(filesContent["remotes.json"], "********") {
		t.Fatalf("expected masked secrets in remotes.json, got:\n%s", filesContent["remotes.json"])
	}
}

func TestPhase3MaintenanceCleanup(t *testing.T) {
	_, mux, st, cipher, allowed := newPhase3TestHarness(t)
	ctx := context.Background()

	taskDir := filepath.Join(allowed, "sync-root")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatalf("mkdir taskDir: %v", err)
	}

	settings := config.DefaultAppSettings()
	settings.LogRetentionDays = 30
	settings.TrashRetentionDays = 14
	if err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	if err := st.CreateRemote(ctx, cipher, store.Remote{
		ID:     "rem-clean",
		Name:   "Cleanup Remote",
		Driver: "webdav",
		Config: map[string]string{},
	}); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}
	if err := st.CreateTask(ctx, store.SyncTask{
		ID:         "task-clean",
		RemoteID:   "rem-clean",
		LocalPath:  taskDir,
		RemotePath: "/clean",
		Mode:       "bidirectional",
		Enabled:    true,
	}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	now := time.Now()
	oldTs := now.Add(-45 * 24 * time.Hour).Unix()
	freshTs := now.Add(-2 * time.Hour).Unix()

	// Insert 2 old logs & 1 fresh log
	for _, l := range []store.TransferLog{
		{TaskID: "task-clean", RunID: "run-old", ActionType: "upload", RelPath: "old1.txt", Status: "ok", CreatedAt: oldTs},
		{TaskID: "task-clean", RunID: "run-old", ActionType: "upload", RelPath: "old2.txt", Status: "failed", CreatedAt: oldTs},
		{TaskID: "task-clean", RunID: "run-fresh", ActionType: "upload", RelPath: "fresh.txt", Status: "ok", CreatedAt: freshTs},
	} {
		if err := st.InsertTransferLog(ctx, l); err != nil {
			t.Fatalf("InsertTransferLog: %v", err)
		}
	}

	// Insert 1 old finished run (should delete), 1 old running run (must keep), 1 fresh run (must keep)
	for _, run := range []store.SyncRun{
		{ID: "run-old", TaskID: "task-clean", Status: "success", StartedAt: oldTs - 60, FinishedAt: oldTs},
		{ID: "run-running", TaskID: "task-clean", Status: "running", StartedAt: oldTs - 60, FinishedAt: 0},
		{ID: "run-fresh", TaskID: "task-clean", Status: "success", StartedAt: freshTs - 30, FinishedAt: freshTs},
	} {
		if err := st.CreateSyncRun(ctx, run); err != nil {
			t.Fatalf("CreateSyncRun %s: %v", run.ID, err)
		}
	}

	// Create expired & fresh .opensync_trash subdirs + a symlink pointing outside trash
	trashBase := filepath.Join(taskDir, ".opensync_trash")
	expiredStamp1 := now.UTC().Add(-20 * 24 * time.Hour).Format("20060102-150405")
	expiredStamp2 := "20200101-120000"
	freshStamp := now.UTC().Format("20060102-150405")

	expiredDir1 := filepath.Join(trashBase, expiredStamp1)
	expiredDir2 := filepath.Join(trashBase, expiredStamp2)
	freshDir := filepath.Join(trashBase, freshStamp)
	outsideVictim := filepath.Join(t.TempDir(), "victim")

	for _, d := range []string{expiredDir1, expiredDir2, freshDir, outsideVictim} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(expiredDir1, "stale.txt"), []byte("bye"), 0o644); err != nil {
		t.Fatalf("write stale.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(freshDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write keep.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outsideVictim, "precious.txt"), []byte("safe"), 0o644); err != nil {
		t.Fatalf("write precious.txt: %v", err)
	}
	// Backdate expiredDir1 modTime explicitly as well.
	oldTime := now.Add(-20 * 24 * time.Hour)
	_ = os.Chtimes(expiredDir1, oldTime, oldTime)

	// Symlink named like an expired stamp pointing outside trash must NEVER delete target!
	symlinkEscape := filepath.Join(trashBase, "20190101-000000")
	if err := os.Symlink(outsideVictim, symlinkEscape); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/system/maintenance/cleanup", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("maintenance cleanup failed: %d %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Data struct {
			LogsDeleted      int64 `json:"logs_deleted"`
			RunsDeleted      int64 `json:"runs_deleted"`
			TrashDirsDeleted int   `json:"trash_dirs_deleted"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal cleanup response: %v", err)
	}
	if resp.Data.LogsDeleted != 2 || resp.Data.RunsDeleted != 1 || resp.Data.TrashDirsDeleted != 2 {
		t.Fatalf("unexpected cleanup counts: %+v", resp.Data)
	}

	// Verify fresh transfer log remains
	page, err := st.SearchTransferLogs(ctx, store.LogFilter{TaskID: "task-clean"})
	if err != nil || page.Total != 1 || page.Items[0].RelPath != "fresh.txt" {
		t.Fatalf("expected only fresh.txt log remaining, got %+v err=%v", page, err)
	}

	// Verify running + fresh runs remain
	runs, err := st.ListRecentRunsAll(ctx, 10)
	if err != nil || len(runs) != 2 {
		t.Fatalf("expected 2 runs remaining (running + fresh), got %+v err=%v", runs, err)
	}

	// Verify expired trash dirs removed, fresh trash dir & outside symlink target untouched
	if _, err := os.Stat(expiredDir1); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be deleted", expiredDir1)
	}
	if _, err := os.Stat(expiredDir2); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be deleted", expiredDir2)
	}
	if _, err := os.Stat(filepath.Join(freshDir, "keep.txt")); err != nil {
		t.Fatalf("expected fresh trash dir file to remain: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outsideVictim, "precious.txt")); err != nil {
		t.Fatalf("expected symlink target outside trash to remain safe: %v", err)
	}
}

func TestPhase3ClearHistory(t *testing.T) {
	srv, _, st, cipher, allowed := newPhase3TestHarness(t)
	srv.devMode = false
	handler := srv.Handler()
	ctx := t.Context()

	for _, id := range []string{"remote-a", "remote-b"} {
		if err := st.CreateRemote(ctx, cipher, store.Remote{ID: id, Name: id, Driver: "webdav"}); err != nil {
			t.Fatal(err)
		}
	}
	for id, remoteID := range map[string]string{"a1": "remote-a", "a2": "remote-a", "b1": "remote-b"} {
		if err := st.CreateTask(ctx, store.SyncTask{
			ID: id, RemoteID: remoteID, LocalPath: filepath.Join(allowed, id), Mode: "bidirectional", Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().Unix()
	for _, run := range []store.SyncRun{
		{ID: "done", TaskID: "a1", Status: "success", FinishedAt: now},
		{ID: "legacy", TaskID: "a1", Status: "failed"},
		{ID: "active-a", TaskID: "a1", Status: "running"},
		{ID: "sibling", TaskID: "a2", Status: "cancelled", FinishedAt: now},
		{ID: "other", TaskID: "b1", Status: "partial", FinishedAt: now},
		{ID: "active-b", TaskID: "b1", Status: "running"},
	} {
		if err := st.CreateSyncRun(ctx, run); err != nil {
			t.Fatal(err)
		}
		if _, err := st.InsertSyncActions(ctx, run.ID, run.TaskID, []store.SyncActionRow{
			{Phase: 20, ActionType: "upload", RelPath: "file.txt", State: "pending"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, log := range []store.TransferLog{
		{TaskID: "a1", RunID: "done", ActionType: "upload", Status: "failed", RelPath: "Report_1.txt"},
		{TaskID: "a1", ActionType: "upload", Status: "failed", RelPath: "report_2.txt"},
		{TaskID: "a1", RunID: "active-a", ActionType: "upload", Status: "failed", RelPath: "report_active.txt"},
		{TaskID: "a1", RunID: "done", ActionType: "upload", Status: "failed", RelPath: "reportX.txt"},
		{TaskID: "a1", RunID: "done", ActionType: "upload", Status: "ok", RelPath: "report_ok.txt"},
		{TaskID: "a1", RunID: "done", ActionType: "download", Status: "failed", RelPath: "report_download.txt"},
		{TaskID: "a2", RunID: "sibling", ActionType: "upload", Status: "failed", RelPath: "report_sibling.txt"},
		{TaskID: "b1", RunID: "other", ActionType: "upload", Status: "failed", RelPath: "report_other.txt"},
		{TaskID: "b1", RunID: "active-b", ActionType: "upload", Status: "ok", RelPath: "other_active.txt"},
		{TaskID: "deleted-task", RunID: "deleted-run", ActionType: "upload", Status: "ok", RelPath: "orphan.txt"},
	} {
		if err := st.InsertTransferLog(ctx, log); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.InsertConflict(ctx, store.ConflictRecord{ID: "conflict", TaskID: "a1", RunID: "done", RelPath: "file.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertFileVersion(ctx, store.FileVersion{
		ID: "version", TaskID: "a1", RunID: "done", RelPath: "file.txt", Side: "local", StorageKey: "archive-key",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAuditRun(ctx, store.AuditRun{ID: "audit", TaskID: "a1", Status: "running", StartedAt: now}); err != nil {
		t.Fatal(err)
	}

	clear := func(body string, admin bool, wantStatus int, wantDeleted int64) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/app/opensync/api/v1/history/clear", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if admin {
			req.Header.Set("X-Trim-Isadmin", "1")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("clear history %s: got HTTP %d, want %d, body %s", body, rec.Code, wantStatus, rec.Body.String())
		}
		if wantStatus == http.StatusOK {
			var resp struct {
				Data struct {
					Deleted int64 `json:"deleted"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Data.Deleted != wantDeleted {
				t.Fatalf("clear history %s: got %s, want %d deleted, err=%v", body, rec.Body.String(), wantDeleted, err)
			}
		}
	}
	clear(`{"kind":"logs"}`, false, http.StatusForbidden, 0)
	for _, body := range []string{
		`{}`, `{"kind":"conflicts"}`, `{"kind":"logs","remote":"remote-a"}`,
		`{"kind":"logs"}{}`, `{"kind":"runs","status":"failed"}`,
	} {
		clear(body, true, http.StatusBadRequest, 0)
	}
	clear(`{"kind":"logs","remote_id":"remote-b","task_id":"a1"}`, true, http.StatusOK, 0)
	clear(`{"kind":"logs","remote_id":"remote-a","task_id":"a1","action_type":"upload","status":"failed","q":"report_"}`, true, http.StatusOK, 2)
	page, err := st.SearchTransferLogs(ctx, store.LogFilter{TaskID: "a1", ActionType: "upload", Status: "failed", Query: "report_"})
	if err != nil || len(page.Items) != 1 || page.Items[0].RunID != "active-a" {
		t.Fatalf("filtered logs after clear = %+v, %v", page, err)
	}
	if runs, err := st.ListSyncRuns(ctx, "a1", 10); err != nil || len(runs) != 3 {
		t.Fatalf("runs after clearing logs = %+v, %v", runs, err)
	}

	clear(`{"kind":"runs","remote_id":"remote-a","task_id":"a1"}`, true, http.StatusOK, 2)
	clear(`{"kind":"runs","remote_id":"remote-a"}`, true, http.StatusOK, 1)
	clear(`{"kind":"runs"}`, true, http.StatusOK, 1)
	clear(`{"kind":"runs"}`, true, http.StatusOK, 0)
	runs, err := st.ListRecentRunsAll(ctx, 10)
	if err != nil || len(runs) != 2 || runs[0].Status != "running" || runs[1].Status != "running" {
		t.Fatalf("remaining runs = %+v, %v", runs, err)
	}
	actions, err := st.ListTaskActions(ctx, "a1", 10)
	if err != nil || len(actions) != 1 || actions[0].RunID != "active-a" || actions[0].State != "pending" {
		t.Fatalf("remaining actions = %+v, %v", actions, err)
	}
	clear(`{"kind":"logs"}`, true, http.StatusOK, 6)
	clear(`{"kind":"logs"}`, true, http.StatusOK, 0)
	if stats, err := st.TodayTransferStats(ctx); err != nil || stats.UploadedCnt != 1 || stats.FailedCnt != 1 {
		t.Fatalf("stats after clearing logs = %+v, %v", stats, err)
	}
	if _, err := st.GetConflict(ctx, "conflict"); err != nil {
		t.Fatalf("read conflict after clear: %v", err)
	}
	if _, err := st.GetFileVersion(ctx, "version"); err != nil {
		t.Fatalf("read version after clear: %v", err)
	}
	if _, err := st.GetAuditRun(ctx, "audit"); err != nil {
		t.Fatalf("read audit after clear: %v", err)
	}
	if ok, err := st.FinalizeSyncRun(ctx, store.SyncRun{
		ID: "active-a", TaskID: "a1", Status: "success", FinishedAt: now,
	}, "idle", "", 0); err != nil || !ok {
		t.Fatalf("finalize active run after clearing history = %v, %v", ok, err)
	}
}

func TestPhase3OpenAPIUnixSocketDiscovery(t *testing.T) {
	// Use short /tmp dir to stay well under macOS 104-byte Unix socket sun_path limit.
	sockDir, err := os.MkdirTemp("/tmp", "fnos-openapi-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "api.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		mu           sync.Mutex
		responseBody string
		gotAuth      string
		gotMethod    string
		gotPath      string
		gotBody      string
	)
	setResp := func(body string) {
		mu.Lock()
		responseBody = body
		mu.Unlock()
	}
	getCaptured := func() (method, path, auth, body string) {
		mu.Lock()
		defer mu.Unlock()
		return gotMethod, gotPath, gotAuth, gotBody
	}

	mockSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotBody = strings.TrimSpace(string(raw))
			resp := responseBody
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, resp)
		}),
	}
	go func() { _ = mockSrv.Serve(ln) }()
	t.Cleanup(func() { _ = mockSrv.Close() })

	ctx := context.Background()

	// Shape 1: {"data":{"folders":[...]}} with mixed strings and objects
	setResp(`{"data":{"folders":["/vol1/1000/Photos",{"path":"/vol1/1000/Docs"},"/vol1/1000/Photos"]}}`)
	folders, err := fnos.QuerySharedAccessibleFolders(ctx, sockPath, "my-test-token")
	if err != nil {
		t.Fatalf("QuerySharedAccessibleFolders shape 1 failed: %v", err)
	}
	m, p, a, b := getCaptured()
	var reqPayload struct {
		Req     string `json:"req"`
		ReqID   string `json:"reqId"`
		AppName string `json:"appName"`
	}
	_ = json.Unmarshal([]byte(b), &reqPayload)
	if m != http.MethodPost || p != "/api/v1/trimapp" ||
		a != "Bearer my-test-token" ||
		reqPayload.Req != "trim.file.getSharedAccessibleFolders" ||
		reqPayload.ReqID == "" || reqPayload.AppName == "" {
		t.Fatalf("unexpected Open API request: method=%q path=%q auth=%q body=%q", m, p, a, b)
	}
	if len(folders) != 2 || folders[0] != "/vol1/1000/Docs" || folders[1] != "/vol1/1000/Photos" {
		t.Fatalf("unexpected parsed folders (shape 1): %v", folders)
	}

	// Shape 2: {"data":[...]}
	setResp(`{"data":["/vol2/Media",{"path":"/vol2/Backups"}]}`)
	folders, err = fnos.QuerySharedAccessibleFolders(ctx, sockPath, "")
	if err != nil {
		t.Fatalf("QuerySharedAccessibleFolders shape 2 failed: %v", err)
	}
	_, _, a, _ = getCaptured()
	if a != "" {
		t.Fatalf("expected empty Authorization when token is empty, got %q", a)
	}
	if len(folders) != 2 || folders[0] != "/vol2/Backups" || folders[1] != "/vol2/Media" {
		t.Fatalf("unexpected parsed folders (shape 2): %v", folders)
	}

	// Shape 3: {"folders":[...]}
	setResp(`{"folders":[{"path":"/vol3/ShareA"},"/vol3/ShareB"]}`)
	folders, err = fnos.QuerySharedAccessibleFolders(ctx, sockPath, "")
	if err != nil {
		t.Fatalf("QuerySharedAccessibleFolders shape 3 failed: %v", err)
	}
	if len(folders) != 2 || folders[0] != "/vol3/ShareA" || folders[1] != "/vol3/ShareB" {
		t.Fatalf("unexpected parsed folders (shape 3): %v", folders)
	}

	// ResolveOpenAPISocket + DynamicAuthorizedRoots live authority (and fallback on API error)
	t.Setenv("TRIM_API_SOCKET", sockPath)
	t.Setenv("TRIM_API_TOKEN", "merged-token")
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", "/vol3/ShareA:/vol1/StaticOnly")

	if resolved := fnos.ResolveOpenAPISocket(); resolved != sockPath {
		t.Fatalf("ResolveOpenAPISocket got %q, want %q", resolved, sockPath)
	}
	mgr := fnos.NewManager(false, nil)
	live := mgr.DynamicAuthorizedRoots(ctx)
	want := []string{"/vol3/ShareA", "/vol3/ShareB"}
	if len(live) != len(want) {
		t.Fatalf("DynamicAuthorizedRoots got %v, want %v", live, want)
	}
	for i := range want {
		if live[i] != want[i] {
			t.Fatalf("DynamicAuthorizedRoots[%d] got %q, want %q", i, live[i], want[i])
		}
	}

	// On Open API error, DynamicAuthorizedRoots must fall back to static TRIM_DATA_ACCESSIBLE_PATHS.
	setResp(`{"reqId":"err-1","code":200003,"msg":"Forbidden","data":null}`)
	fallback := mgr.DynamicAuthorizedRoots(ctx)
	wantFallback := []string{"/vol1/StaticOnly", "/vol3/ShareA"}
	if len(fallback) != len(wantFallback) || fallback[0] != wantFallback[0] || fallback[1] != wantFallback[1] {
		t.Fatalf("DynamicAuthorizedRoots fallback got %v, want %v", fallback, wantFallback)
	}

	// Smoke-test StartMaintenanceLoop clean context cancellation
	srv, _, _, _, _ := newPhase3TestHarness(t)
	loopCtx, loopCancel := context.WithCancel(ctx)
	srv.StartMaintenanceLoop(loopCtx)
	loopCancel()
}

func TestTaskPriorityAndLogRetentionAPI(t *testing.T) {
	srv, _, st, cipher, rootDir := newPhase3TestHarness(t)
	ctx := context.Background()
	h := srv.Handler()

	taskDir := filepath.Join(rootDir, "priority-task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRemote(ctx, cipher, store.Remote{
		ID:     "rem-prio",
		Name:   "Priority Remote",
		Driver: "webdav",
		Config: map[string]string{"url": "http://127.0.0.1:9999"},
	}); err != nil {
		t.Fatal(err)
	}

	// Reject invalid priority on POST /api/v1/tasks
	badCreate := httptest.NewRecorder()
	h.ServeHTTP(badCreate, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(fmt.Sprintf(
		`{"remote_id":"rem-prio","local_path":%q,"remote_path":"/prio","mode":"upload_only","priority":"urgent"}`, taskDir))))
	if badCreate.Code != http.StatusBadRequest || !strings.Contains(badCreate.Body.String(), "INVALID_PRIORITY") {
		t.Fatalf("expected INVALID_PRIORITY on create, got %d: %s", badCreate.Code, badCreate.Body.String())
	}

	// Create task with high priority
	goodCreate := httptest.NewRecorder()
	h.ServeHTTP(goodCreate, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(fmt.Sprintf(
		`{"remote_id":"rem-prio","local_path":%q,"remote_path":"/prio","mode":"upload_only","priority":"high"}`, taskDir))))
	if goodCreate.Code != http.StatusCreated {
		t.Fatalf("create task with priority failed: %d %s", goodCreate.Code, goodCreate.Body.String())
	}
	var createResp struct {
		Data store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(goodCreate.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode create task: %v", err)
	}
	if createResp.Data.Priority != store.TaskPriorityHigh {
		t.Fatalf("created task priority = %q, want high", createResp.Data.Priority)
	}

	// Update priority to low and reject invalid priority
	badUpdate := httptest.NewRecorder()
	h.ServeHTTP(badUpdate, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+createResp.Data.ID, strings.NewReader(`{"priority":"urgent"}`)))
	if badUpdate.Code != http.StatusBadRequest || !strings.Contains(badUpdate.Body.String(), "INVALID_PRIORITY") {
		t.Fatalf("expected INVALID_PRIORITY on update, got %d: %s", badUpdate.Code, badUpdate.Body.String())
	}
	goodUpdate := httptest.NewRecorder()
	h.ServeHTTP(goodUpdate, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+createResp.Data.ID, strings.NewReader(`{"priority":"low"}`)))
	if goodUpdate.Code != http.StatusOK {
		t.Fatalf("update task priority failed: %d %s", goodUpdate.Code, goodUpdate.Body.String())
	}
	gotTask, err := st.GetTask(ctx, createResp.Data.ID)
	if err != nil || gotTask.Priority != store.TaskPriorityLow {
		t.Fatalf("persisted priority = %q, err=%v", gotTask.Priority, err)
	}

	// Validate log_retention_max_entries bounds on PUT /api/v1/system/settings
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"log_retention_max_entries":4}`, http.StatusBadRequest},
		{`{"log_retention_max_entries":100001}`, http.StatusBadRequest},
		{`{"log_retention_max_entries":5}`, http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(tc.body)))
		if rec.Code != tc.code {
			t.Fatalf("PUT settings %s: got %d, want %d (%s)", tc.body, rec.Code, tc.code, rec.Body.String())
		}
	}
}
