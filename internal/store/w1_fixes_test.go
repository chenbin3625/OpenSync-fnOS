package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
)

func TestOpenDBPathWithSpecialChars(t *testing.T) {
	ctx := context.Background()
	subDir := filepath.Join(t.TempDir(), "dir#1?q%20")
	dbPath := filepath.Join(subDir, "state#v.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(%q): %v", dbPath, err)
	}
	defer st.Close()

	var journalMode string
	var foreignKeys int
	var journalSizeLimit int64
	if err := st.writeDB.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if err := st.writeDB.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if err := st.writeDB.QueryRowContext(ctx, "PRAGMA journal_size_limit;").Scan(&journalSizeLimit); err != nil {
		t.Fatal(err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}
	if journalSizeLimit != 67108864 {
		t.Fatalf("journal_size_limit = %d, want 67108864", journalSizeLimit)
	}

	var queryOnly int
	if err := st.readDB.QueryRowContext(ctx, "PRAGMA query_only;").Scan(&queryOnly); err != nil {
		t.Fatal(err)
	}
	if queryOnly != 1 {
		t.Fatalf("readDB query_only = %d, want 1", queryOnly)
	}

	// Verify Stats includes -wal size when present.
	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var wantSize int64
	if fi, err := os.Stat(dbPath); err == nil {
		wantSize += fi.Size()
	}
	if fi, err := os.Stat(dbPath + "-wal"); err == nil {
		wantSize += fi.Size()
	}
	if stats.FileSizeBytes != wantSize {
		t.Fatalf("Stats.FileSizeBytes = %d, want %d", stats.FileSizeBytes, wantSize)
	}
}

func TestMigrationV34IndexesAndColumnCleanup(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v1.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);`); err != nil {
		t.Fatal(err)
	}
	v1 := migrations[0]
	if _, err := rawDB.ExecContext(ctx, v1.sql); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, 1);`, v1.version, v1.name); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade from v1: %v", err)
	}
	defer st.Close()

	wantSchema := migrations[len(migrations)-1].version
	stats, err := st.Stats(ctx)
	if err != nil || stats.SchemaVersion != wantSchema {
		t.Fatalf("schema version = %d err = %v, want %d", stats.SchemaVersion, err, wantSchema)
	}

	dropped := []string{
		"idx_base_parent", "idx_base_local_ino", "idx_base_remote_id",
		"idx_local_parent", "idx_local_ino", "idx_local_snapshot",
		"idx_remote_parent", "idx_remote_id", "idx_conflicts_status",
	}
	for _, name := range dropped {
		var cnt int
		if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("expected index %s to be dropped", name)
		}
	}

	created := []string{
		"idx_tlogs_created_id", "idx_tlogs_task_id", "idx_tlogs_status_id",
		"idx_tlogs_trash_local", "idx_tlogs_task_rel_id", "idx_tlogs_task_target_id",
		"idx_conflicts_task_status_created_id", "idx_conflicts_open_task_path",
		"idx_audit_items_task", "idx_actions_task_id", "idx_actions_active",
		"idx_actions_task_rel_id", "idx_actions_task_target_id",
		"idx_runs_started_at", "idx_runs_task_rowid", "idx_notification_events_status_updated",
	}
	for _, name := range created {
		var cnt int
		if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 1 {
			t.Fatalf("expected index %s to exist", name)
		}
	}

	var colCnt int
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('sync_tasks') WHERE name = 'max_file_size_mb'`).Scan(&colCnt); err != nil {
		t.Fatal(err)
	}
	if colCnt != 0 {
		t.Fatalf("expected max_file_size_mb column to be dropped")
	}
}

func TestMigrationV34PopulatedAndIdempotentColumnDrop(t *testing.T) {
	ctx := context.Background()

	seedV33DB := func(t *testing.T, dbPath string) {
		t.Helper()
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);`); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
		s := &Store{writeDB: rawDB}
		for _, m := range migrations {
			if m.version >= 34 {
				continue
			}
			if err := s.applyMigration(ctx, m); err != nil {
				_ = rawDB.Close()
				t.Fatalf("apply migration %d: %v", m.version, err)
			}
		}
		if err := rawDB.Close(); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("populated upgrade preserves rows", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "v33-populated.db")
		seedV33DB(t, dbPath)

		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			`INSERT INTO remotes(id, name, driver, config_enc, created_at, updated_at) VALUES ('r1', 'test', 'webdav', X'00', 1, 1);`,
			`INSERT INTO sync_tasks(id, remote_id, local_path, remote_path, mode, max_file_size_mb, created_at, updated_at) VALUES ('t1', 'r1', '/vol1/1000/a', '/a', 'bidirectional', 50, 1, 1);`,
			`INSERT INTO sync_runs(id, task_id, trigger_type, status, started_at, finished_at) VALUES ('run1', 't1', 'manual', 'success', 100, 200);`,
			`INSERT INTO sync_actions(run_id, task_id, phase, action_type, rel_path, target_path, entry_type, size, state, retry_count, next_retry_at, error_msg, created_at, updated_at, progress_json) VALUES ('run1', 't1', 1, 'upload', 'a.txt', '', 'file', 10, 'done', 0, 0, '', 100, 200, '');`,
			`INSERT INTO transfer_logs(task_id, run_id, action_type, rel_path, target_path, bytes, duration_ms, status, error_msg, created_at) VALUES ('t1', 'run1', 'upload', 'a.txt', '', 10, 5, 'ok', '', 100);`,
			`INSERT INTO conflicts(id, task_id, run_id, rel_path, conflict_type, resolution_applied, local_meta_json, remote_meta_json, status, created_at) VALUES ('c1', 't1', 'run1', 'a.txt', 'both', 'skipped', '{}', '{}', 'open', 100);`,
			`INSERT INTO audit_runs(id, task_id, trigger_type, status, started_at) VALUES ('ar1', 't1', 'manual', 'success', 100);`,
			`INSERT INTO audit_items(run_id, task_id, rel_path, status, created_at) VALUES ('ar1', 't1', 'a.txt', 'matched', 100);`,
			`INSERT INTO notification_events(id, event_type, event_key, title, message, created_at, updated_at) VALUES ('n1', 'err', 'k1', 't', 'm', 100, 100);`,
		} {
			if _, err := rawDB.ExecContext(ctx, q); err != nil {
				_ = rawDB.Close()
				t.Fatalf("seed %q: %v", q, err)
			}
		}
		if err := rawDB.Close(); err != nil {
			t.Fatal(err)
		}

		st, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("upgrade populated v33 db to v34: %v", err)
		}
		defer st.Close()

		wantSchema := migrations[len(migrations)-1].version
		stats, err := st.Stats(ctx)
		if err != nil || stats.SchemaVersion != wantSchema {
			t.Fatalf("schema version = %d err = %v, want %d", stats.SchemaVersion, err, wantSchema)
		}
		var colCnt int
		if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('sync_tasks') WHERE name = 'max_file_size_mb'`).Scan(&colCnt); err != nil {
			t.Fatal(err)
		}
		if colCnt != 0 {
			t.Fatalf("expected max_file_size_mb column to be dropped")
		}
		for _, table := range []string{
			"remotes", "sync_tasks", "sync_runs", "sync_actions",
			"transfer_logs", "conflicts", "audit_runs", "audit_items", "notification_events",
		} {
			var cnt int
			if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&cnt); err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			if cnt != 1 {
				t.Fatalf("table %s row count = %d, want 1", table, cnt)
			}
		}
	})

	t.Run("column already dropped is idempotent", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "v33-dropped.db")
		seedV33DB(t, dbPath)

		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.ExecContext(ctx, `ALTER TABLE sync_tasks DROP COLUMN max_file_size_mb;`); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatal(err)
		}

		st, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("upgrade v33 db without max_file_size_mb to v34: %v", err)
		}
		defer st.Close()

		wantSchema := migrations[len(migrations)-1].version
		stats, err := st.Stats(ctx)
		if err != nil || stats.SchemaVersion != wantSchema {
			t.Fatalf("schema version = %d err = %v, want %d", stats.SchemaVersion, err, wantSchema)
		}
	})
}

func TestLoadLocalSnapshotEntryCountMismatchReturnsMiss(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)

	meta := LocalSnapshotRow{Key: "snap-mismatch", CreatedAt: 100, ReportJSON: "{}"}
	entries := []LocalSnapshotEntryRow{
		{RelPath: "a.txt", EntryType: "file", Size: 1},
		{RelPath: "b.txt", EntryType: "file", Size: 2},
	}
	if err := st.SaveLocalSnapshot(ctx, meta, entries); err != nil {
		t.Fatal(err)
	}
	if _, err := st.writeDB.ExecContext(ctx, `DELETE FROM local_snapshot_entries WHERE snapshot_key = ? AND rel_path = 'b.txt'`, meta.Key); err != nil {
		t.Fatal(err)
	}
	if _, got, ok, err := st.LoadLocalSnapshot(ctx, meta.Key); err != nil || ok || got != nil {
		t.Fatalf("expected cache miss on entry_count mismatch, got ok=%v len=%d err=%v", ok, len(got), err)
	}

	// Deterministic tiebreaker when created_at matches: keep lexicographically larger key.
	if err := st.SaveLocalSnapshot(ctx, LocalSnapshotRow{Key: "key-1", CreatedAt: 500}, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveLocalSnapshot(ctx, LocalSnapshotRow{Key: "key-2", CreatedAt: 500}, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.PruneLocalSnapshots(ctx, 0, 1); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := st.LoadLocalSnapshot(ctx, "key-2"); err != nil || !ok {
		t.Fatalf("expected key-2 retained on tiebreak, got ok=%v err=%v", ok, err)
	}
	if _, _, ok, err := st.LoadLocalSnapshot(ctx, "key-1"); err != nil || ok {
		t.Fatalf("expected key-1 pruned on tiebreak, got ok=%v err=%v", ok, err)
	}
}

func TestSameRemoteTargetConfigSharesRotatedCredentialKeys(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)

	rem := Remote{
		ID:     "rem-cred",
		Name:   "Cred Remote",
		Driver: "cloud189",
		Config: map[string]string{
			"user_id":                  "u-1",
			"sub":                      "sub-1",
			"session_key":              "sk-1",
			"session_secret":           "ss-1",
			"user_finger":              "uf-1",
			"device_id":                "dev-1",
			"device_sign":              "sig-1",
			"captcha_token":            "cap-1",
			"captcha_token_expires_at": "2026-01-01T00:00:00Z",
		},
	}
	if err := st.CreateRemote(ctx, cipher, rem); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EditRemote(ctx, cipher, rem.ID, true, func(r *Remote) error {
		r.Config["session_key"] = "sk-2"
		r.Config["session_secret"] = "ss-2"
		r.Config["user_finger"] = "uf-2"
		r.Config["device_id"] = "dev-2"
		r.Config["device_sign"] = "sig-2"
		r.Config["captcha_token"] = "cap-2"
		r.Config["captcha_token_expires_at"] = "2027-01-01T00:00:00Z"
		return nil
	}); err != nil {
		t.Fatalf("rotating credential fields with preserveSyncHistory failed: %v", err)
	}
	for _, key := range []string{"user_id", "sub"} {
		if _, err := st.EditRemote(ctx, cipher, rem.ID, true, func(r *Remote) error {
			r.Config[key] = "other-account"
			return nil
		}); err == nil {
			t.Fatalf("expected changing %s with preserveSyncHistory=true to fail", key)
		}
	}
}

func TestScheduleEnabledWithoutGridRejectedAndDecodeValidatesGrid(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)

	if err := st.CreateRemote(ctx, cipher, Remote{
		ID:              "rem-no-grid",
		Name:            "No Grid",
		Driver:          "webdav",
		Config:          map[string]string{},
		ScheduleEnabled: true,
	}); err == nil {
		t.Fatal("expected CreateRemote to reject ScheduleEnabled without ScheduleGrid")
	}

	if err := st.CreateRemote(ctx, cipher, Remote{
		ID:     "rem-grid-ok",
		Name:   "Grid OK",
		Driver: "webdav",
		Config: map[string]string{},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EditRemote(ctx, cipher, "rem-grid-ok", false, func(r *Remote) error {
		r.ScheduleEnabled = true
		r.ScheduleGrid = nil
		return nil
	}); err == nil {
		t.Fatal("expected EditRemote to reject ScheduleEnabled without ScheduleGrid")
	}

	if _, err := decodeScheduleGrid(`[[true,false]]`); err == nil {
		t.Fatal("expected decodeScheduleGrid to reject non-7x24 grid")
	}
}

func TestUpdateTaskNormalizedRemotePathDefaultsAndMirrorPendingList(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	seedRemoteAndTask(t, st, cipher, "rem-upd", "task-upd")

	// Seed baseline and cursor.
	if err := st.BatchUpdateBaseline(ctx, "task-upd", []TreeBaselineRow{
		{RelPath: "keep.txt", EntryType: "file", Size: 10},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskCursor(ctx, "task-upd", "cursor-1"); err != nil {
		t.Fatal(err)
	}

	task, err := st.GetTask(ctx, "task-upd")
	if err != nil {
		t.Fatal(err)
	}
	task.RemotePath = task.RemotePath + "/"
	task.Mode = "upload_only"
	task.ConflictPolicy = ""
	task.BandwidthUpKBps = -10
	task.BandwidthDownKBps = -5
	if err := st.UpdateTask(ctx, task); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}

	base, err := st.LoadBaseline(ctx, "task-upd")
	if err != nil {
		t.Fatal(err)
	}
	if len(base) != 1 {
		t.Fatalf("trailing-slash RemotePath edit wiped baseline: got %d rows", len(base))
	}
	rt, err := st.GetTaskRuntime(ctx, "task-upd")
	if err != nil {
		t.Fatal(err)
	}
	if rt.RemoteCursor != "cursor-1" {
		t.Fatalf("trailing-slash RemotePath edit cleared cursor: %q", rt.RemoteCursor)
	}
	if rt.Task.ConflictPolicy != "local_wins" || rt.Task.BandwidthUpKBps != 0 || rt.Task.BandwidthDownKBps != 0 {
		t.Fatalf("unexpected normalized task defaults: %+v", rt.Task)
	}

	// Compression layout lock still triggers via EXISTS.
	rt.Task.CompressionEnabled = true
	rt.Task.CompressionMode = "gzip"
	if err := st.UpdateTask(ctx, rt.Task); !errors.Is(err, ErrCompressionLayoutLocked) {
		t.Fatalf("expected ErrCompressionLayoutLocked, got %v", err)
	}

	// ListTasks populates MirrorPending.
	if err := st.CreateTask(ctx, SyncTask{
		ID:         "task-mirror",
		RemoteID:   "rem-upd",
		LocalPath:  "/vol1/1000/mirror",
		RemotePath: "/mirror/",
		Mode:       "mirror_upload",
		SortOrder:  -3,
		Enabled:    true,
	}); err != nil {
		t.Fatal(err)
	}
	tasks, err := st.ListTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, item := range tasks {
		if item.ID == "task-mirror" {
			found = true
			if !item.MirrorPending {
				t.Fatalf("ListTasks did not populate MirrorPending=true for mirror task")
			}
			if item.RemotePath != "/mirror" || item.SortOrder != 0 {
				t.Fatalf("unexpected normalized mirror task: %+v", item)
			}
		}
	}
	if !found {
		t.Fatal("task-mirror missing from ListTasks")
	}
	if err := st.ClearTaskMirrorPending(ctx, "task-mirror"); err != nil {
		t.Fatal(err)
	}
	afterClear, err := st.GetTask(ctx, "task-mirror")
	if err != nil || afterClear.MirrorPending {
		t.Fatalf("ClearTaskMirrorPending failed: mirror=%v err=%v", afterClear.MirrorPending, err)
	}
}

func TestCleanupOldRecordsProtectsInFlightLogsAndPrunesAuditsAndNotifications(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-clean2", "task-clean2")
	old := time.Now().Add(-40 * 24 * time.Hour).Unix()

	if err := st.CreateSyncRun(ctx, SyncRun{ID: "run-inflight", TaskID: task.ID, Status: "running", StartedAt: old}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertTransferLog(ctx, TransferLog{
		TaskID: task.ID, RunID: "run-inflight", ActionType: "upload", RelPath: "live.txt", Status: "ok", CreatedAt: old,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if err := st.InsertTransferLog(ctx, TransferLog{
			TaskID: task.ID, RunID: "run-done", ActionType: "upload", RelPath: fmt.Sprintf("done-%d.txt", i),
			Status: "ok", CreatedAt: time.Now().Unix() + int64(i),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Seed 55 old audit runs + 1 recent.
	for i := 0; i < 55; i++ {
		if err := st.CreateAuditRun(ctx, AuditRun{
			ID: fmt.Sprintf("audit-%02d", i), TaskID: task.ID, TriggerType: "manual", Status: "success",
			StartedAt: old + int64(i), FinishedAt: old + int64(i),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Seed old resolved, recent resolved, and old open notifications.
	for _, ev := range []struct {
		id, status string
		ts         int64
	}{
		{"n-old-resolved", "resolved", old},
		{"n-new-resolved", "resolved", time.Now().Unix()},
		{"n-old-open", "open", old},
	} {
		if _, err := st.writeDB.ExecContext(ctx, `
			INSERT INTO notification_events(id, event_type, event_key, title, message, status, created_at, updated_at)
			VALUES(?, 'task_error', ?, 't', 'm', ?, ?, ?)`,
			ev.id, ev.id, ev.status, ev.ts, ev.ts); err != nil {
			t.Fatal(err)
		}
	}

	if _, _, err := st.CleanupOldRecords(ctx, 30, 5); err != nil {
		t.Fatal(err)
	}

	var liveCnt int
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM transfer_logs WHERE run_id = 'run-inflight'`).Scan(&liveCnt); err != nil || liveCnt != 1 {
		t.Fatalf("in-flight transfer log count = %d err = %v, want 1", liveCnt, err)
	}
	var auditCnt int
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_runs WHERE task_id = ?`, task.ID).Scan(&auditCnt); err != nil || auditCnt != 50 {
		t.Fatalf("audit_runs count = %d err = %v, want 50", auditCnt, err)
	}
	var nOldRes, nNewRes, nOldOpen int
	_ = st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_events WHERE id = 'n-old-resolved'`).Scan(&nOldRes)
	_ = st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_events WHERE id = 'n-new-resolved'`).Scan(&nNewRes)
	_ = st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_events WHERE id = 'n-old-open'`).Scan(&nOldOpen)
	if nOldRes != 0 || nNewRes != 1 || nOldOpen != 1 {
		t.Fatalf("notification cleanup mismatch: oldResolved=%d newResolved=%d oldOpen=%d", nOldRes, nNewRes, nOldOpen)
	}
}

func TestBatchUpdateBaselineChunked(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-base-chunk", "task-base-chunk")

	const total = 5120
	upserts := make([]TreeBaselineRow, total)
	for i := 0; i < total; i++ {
		upserts[i] = TreeBaselineRow{RelPath: fmt.Sprintf("f_%05d.txt", i), EntryType: "file", Size: int64(i)}
	}
	if err := st.BatchUpdateBaseline(ctx, task.ID, upserts, nil); err != nil {
		t.Fatalf("chunked insert: %v", err)
	}

	deletes := make([]string, 5050)
	for i := range deletes {
		deletes[i] = upserts[i].RelPath
	}
	extra := []TreeBaselineRow{{RelPath: "new.txt", EntryType: "file", Size: 99}}
	if err := st.BatchUpdateBaseline(ctx, task.ID, extra, deletes); err != nil {
		t.Fatalf("chunked delete+upsert: %v", err)
	}
	got, err := st.LoadBaseline(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != total-len(deletes)+1 {
		t.Fatalf("baseline len = %d, want %d", len(got), total-len(deletes)+1)
	}
	if got["new.txt"].Size != 99 {
		t.Fatalf("expected new.txt size 99, got %+v", got["new.txt"])
	}
}

func TestNewStoreHelpers(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	rem, task := seedRemoteAndTask(t, st, cipher, "rem-helpers", "task-helpers")

	// LookupRawRelPaths allowlist + results.
	if _, err := st.LookupRawRelPaths(ctx, "sync_tasks", task.ID, []string{"a"}); err == nil {
		t.Fatal("expected LookupRawRelPaths to reject non-tree table")
	}
	if err := st.ReplaceLocalTree(ctx, task.ID, 1, []TreeLocalRow{
		{RelPath: "nfc.txt", RawRelPath: "nfd.txt", EntryType: "file"},
		{RelPath: "plain.txt", EntryType: "file"},
	}); err != nil {
		t.Fatal(err)
	}
	raws, err := st.LookupRawRelPaths(ctx, "tree_local", task.ID, []string{"nfc.txt", "plain.txt"})
	if err != nil || raws["nfc.txt"] != "nfd.txt" || len(raws) != 1 {
		t.Fatalf("LookupRawRelPaths = %v, err=%v", raws, err)
	}

	// GetRemoteMetadata & ListRemoteMetadata skip decryption even with corrupt ciphertext.
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE remotes SET config_enc = X'deadbeef', crypt_config_enc = X'bad0' WHERE id = ?`, rem.ID); err != nil {
		t.Fatal(err)
	}
	meta, err := st.GetRemoteMetadata(ctx, rem.ID)
	if err != nil || meta.ID != rem.ID || meta.Name != rem.Name {
		t.Fatalf("GetRemoteMetadata = %+v, err=%v", meta, err)
	}
	listMeta, err := st.ListRemoteMetadata(ctx)
	if err != nil || len(listMeta) != 1 || listMeta[0].ID != rem.ID {
		t.Fatalf("ListRemoteMetadata = %+v, err=%v", listMeta, err)
	}

	// DeferPendingSyncActions only skips pending actions.
	if err := st.CreateSyncRun(ctx, SyncRun{ID: "run-defer", TaskID: task.ID, Status: "running", StartedAt: 100}); err != nil {
		t.Fatal(err)
	}
	ids, err := st.InsertSyncActions(ctx, "run-defer", task.ID, []SyncActionRow{
		{Phase: 10, ActionType: "upload", RelPath: "p.txt", State: "pending"},
		{Phase: 10, ActionType: "upload", RelPath: "d.txt", State: "done"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DeferPendingSyncActions(ctx, "run-defer", "deferred"); err != nil {
		t.Fatal(err)
	}
	var st0, st1, msg0 string
	_ = st.readDB.QueryRowContext(ctx, `SELECT state, error_msg FROM sync_actions WHERE id = ?`, ids[0]).Scan(&st0, &msg0)
	_ = st.readDB.QueryRowContext(ctx, `SELECT state FROM sync_actions WHERE id = ?`, ids[1]).Scan(&st1)
	if st0 != "skipped" || msg0 != "deferred" || st1 != "done" {
		t.Fatalf("DeferPendingSyncActions states = (%q/%q, %q)", st0, msg0, st1)
	}

	// RetryableTransferLogs batch check.
	if err := st.InsertTransferLog(ctx, TransferLog{TaskID: task.ID, RunID: "r1", ActionType: "upload", RelPath: "retry.txt", Status: "failed", CreatedAt: 10}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertTransferLog(ctx, TransferLog{TaskID: task.ID, RunID: "r1", ActionType: "upload", RelPath: "superseded.txt", Status: "failed", CreatedAt: 10}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertTransferLog(ctx, TransferLog{TaskID: task.ID, RunID: "r2", ActionType: "upload", RelPath: "superseded.txt", Status: "ok", CreatedAt: 20}); err != nil {
		t.Fatal(err)
	}
	logs, err := st.ListTransferLogs(ctx, task.ID, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	var logIDs []int64
	for _, l := range logs {
		logIDs = append(logIDs, l.ID)
	}
	retryable, err := st.RetryableTransferLogs(ctx, task.ID, logIDs)
	if err != nil {
		t.Fatal(err)
	}
	if len(retryable) != 1 {
		t.Fatalf("expected 1 retryable log, got %+v", retryable)
	}
	for _, l := range retryable {
		if l.RelPath != "retry.txt" {
			t.Fatalf("unexpected retryable log: %+v", l)
		}
	}
}

func TestInsertSyncActionsAndAppendAuditItemsBatched(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-batch", "task-batch")
	if err := st.CreateSyncRun(ctx, SyncRun{ID: "run-batch", TaskID: task.ID, Status: "running", StartedAt: 100}); err != nil {
		t.Fatal(err)
	}

	actions := make([]SyncActionRow, 120)
	for i := range actions {
		actions[i] = SyncActionRow{Phase: 20, ActionType: "upload", RelPath: fmt.Sprintf("f%03d.txt", i)}
	}
	ids, err := st.InsertSyncActions(ctx, "run-batch", task.ID, actions)
	if err != nil {
		t.Fatalf("InsertSyncActions: %v", err)
	}
	if len(ids) != 120 {
		t.Fatalf("got %d ids, want 120", len(ids))
	}
	pending, err := st.ListPendingSyncActions(ctx, "run-batch")
	if err != nil || len(pending) != 120 {
		t.Fatalf("pending len = %d err = %v", len(pending), err)
	}
	for i := range pending {
		if pending[i].ID != ids[i] || pending[i].RelPath != actions[i].RelPath {
			t.Fatalf("row %d mismatch: got (%d,%q) want (%d,%q)", i, pending[i].ID, pending[i].RelPath, ids[i], actions[i].RelPath)
		}
	}

	if err := st.CreateAuditRun(ctx, AuditRun{ID: "aud-batch", TaskID: task.ID, TriggerType: "manual", Status: "running", StartedAt: 100}); err != nil {
		t.Fatal(err)
	}
	items := make([]AuditItem, 120)
	for i := range items {
		items[i] = AuditItem{RunID: "aud-batch", TaskID: task.ID, RelPath: fmt.Sprintf("a%03d.txt", i), Status: "match"}
	}
	if err := st.AppendAuditItems(ctx, items); err != nil {
		t.Fatalf("AppendAuditItems: %v", err)
	}
	page, err := st.SearchAuditItems(ctx, AuditItemFilter{RunID: "aud-batch", Limit: 200})
	if err != nil || page.Total != 120 {
		t.Fatalf("audit items total = %d err = %v, want 120", page.Total, err)
	}
}

func TestCommitActionResultResolvesOpenSkippedConflict(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-car", "task-car")
	if err := st.CreateSyncRun(ctx, SyncRun{ID: "run-car", TaskID: task.ID, Status: "running", StartedAt: 100}); err != nil {
		t.Fatal(err)
	}
	ids, err := st.InsertSyncActions(ctx, "run-car", task.ID, []SyncActionRow{
		{Phase: 20, ActionType: "upload", RelPath: "doc.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordConflict(ctx, ConflictRecord{
		ID: "cf-skip", TaskID: task.ID, RunID: "run-car", RelPath: "doc.txt",
		ConflictType: "modify_modify", ResolutionApplied: "skipped", Status: "open",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CommitActionResult(ctx, task.ID, ids[0],
		&TreeBaselineRow{RelPath: "doc.txt", EntryType: "file", Size: 5}, "",
		TransferLog{RunID: "run-car", ActionType: "upload", RelPath: "doc.txt", Bytes: 5, Status: "ok"},
	); err != nil {
		t.Fatalf("CommitActionResult: %v", err)
	}
	cf, err := st.GetConflict(ctx, "cf-skip")
	if err != nil || cf.Status != "resolved" || cf.ResolvedAt == 0 {
		t.Fatalf("expected skipped conflict resolved, got %+v err=%v", cf, err)
	}
}

func TestRecoverInterruptedRunsCircuitOpenCancelledCheckpointAndAuditRun(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-rec2", "task-rec2")
	if err := st.UpdateTaskCursor(ctx, task.ID, "keep-cursor"); err != nil {
		t.Fatal(err)
	}

	if err := st.CreateSyncRun(ctx, SyncRun{ID: "run-co", TaskID: task.ID, Status: "circuit_open", StartedAt: 100, FinishedAt: 101}); err != nil {
		t.Fatal(err)
	}
	coIDs, err := st.InsertSyncActions(ctx, "run-co", task.ID, []SyncActionRow{
		{Phase: 20, ActionType: "upload", RelPath: "co.txt", State: "pending"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSyncRun(ctx, SyncRun{
		ID: "run-can-custom", TaskID: task.ID, Status: "cancelled",
		ErrorSummary: "custom non-localized error", StartedAt: 102, FinishedAt: 103,
	}); err != nil {
		t.Fatal(err)
	}
	canIDs, err := st.InsertSyncActions(ctx, "run-can-custom", task.ID, []SyncActionRow{
		{Phase: 20, ActionType: "move_remote", RelPath: "mv.txt", State: "running", ProgressJSON: `{"steps":{"done":true}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAuditRun(ctx, AuditRun{ID: "audit-stuck", TaskID: task.ID, TriggerType: "manual", Status: "running", StartedAt: 104}); err != nil {
		t.Fatal(err)
	}

	if _, err := st.RecoverInterruptedRuns(ctx); err != nil {
		t.Fatal(err)
	}

	var coState, canState string
	_ = st.readDB.QueryRowContext(ctx, `SELECT state FROM sync_actions WHERE id = ?`, coIDs[0]).Scan(&coState)
	_ = st.readDB.QueryRowContext(ctx, `SELECT state FROM sync_actions WHERE id = ?`, canIDs[0]).Scan(&canState)
	if coState != "skipped" {
		t.Fatalf("circuit_open action state = %q, want skipped", coState)
	}
	if canState != "pending" {
		t.Fatalf("cancelled checkpointed action state = %q, want pending", canState)
	}
	aud, err := st.GetAuditRun(ctx, "audit-stuck")
	if err != nil || aud.Status != "cancelled" || aud.FinishedAt == 0 {
		t.Fatalf("stuck audit run = %+v err=%v", aud, err)
	}
}

func TestBackupPassphraseNilCipherErrorsAndNotificationFixes(t *testing.T) {
	if got, err := EncryptAutomaticBackupPassphrase(nil, ""); err != nil || got != "" {
		t.Fatalf("empty encrypt with nil cipher = (%q, %v)", got, err)
	}
	if _, err := EncryptAutomaticBackupPassphrase(nil, "secret"); err == nil {
		t.Fatal("expected error encrypting non-empty passphrase with nil cipher")
	}
	if got, err := DecryptAutomaticBackupPassphrase(nil, ""); err != nil || got != "" {
		t.Fatalf("empty decrypt with nil cipher = (%q, %v)", got, err)
	}
	if _, err := DecryptAutomaticBackupPassphrase(nil, "encoded"); err == nil {
		t.Fatal("expected error decrypting non-empty encoded passphrase with nil cipher")
	}

	ctx := context.Background()
	st, _ := openTestStore(t)

	// Duplicate summary must not insert new deliveries.
	sum := NotificationEvent{ID: "sum-1", EventType: "daily_summary", EventKey: "2026-12-20", Title: "Daily", Message: "ok", Status: "summary"}
	if err := st.SaveNotificationEvent(ctx, sum, []string{"ch1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveNotificationEvent(ctx, sum, []string{"ch2"}); err != nil {
		t.Fatal(err)
	}
	var delivCnt int
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_deliveries WHERE event_id = 'sum-1'`).Scan(&delivCnt); err != nil || delivCnt != 1 {
		t.Fatalf("duplicate summary inserted extra deliveries: %d err=%v", delivCnt, err)
	}

	// Open event updates title as well as message.
	open := NotificationEvent{ID: "ev-1", EventType: "task_error", EventKey: "t1", Title: "Title 1", Message: "Msg 1", Status: "open"}
	if err := st.SaveNotificationEvent(ctx, open, nil); err != nil {
		t.Fatal(err)
	}
	open.ID = "ev-2"
	open.Title = "Title 2"
	if err := st.SaveNotificationEvent(ctx, open, nil); err != nil {
		t.Fatal(err)
	}
	var title string
	if err := st.readDB.QueryRowContext(ctx, `SELECT title FROM notification_events WHERE id = 'ev-1'`).Scan(&title); err != nil || title != "Title 2" {
		t.Fatalf("open event title = %q err=%v, want Title 2", title, err)
	}

	// Batch MarkNotificationEventsRead.
	if err := st.MarkNotificationEventsRead(ctx, []string{"sum-1", "ev-1"}); err != nil {
		t.Fatal(err)
	}
	var unread int
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_events WHERE read_at = 0`).Scan(&unread); err != nil || unread != 0 {
		t.Fatalf("unread count = %d err=%v, want 0", unread, err)
	}
}

func TestReadPathHistoryAndReadHealthMetrics(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-hist", "task-hist")

	for i, status := range []string{"success", "failed", "partial"} {
		if err := st.CreateSyncRun(ctx, SyncRun{
			ID: fmt.Sprintf("r-%d", i), TaskID: task.ID, TriggerType: "manual",
			Status: status, ErrorSummary: fmt.Sprintf("err-%d", i),
			StartedAt: int64(100 + i), FinishedAt: int64(100 + i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.InsertSyncActions(ctx, "r-2", task.ID, []SyncActionRow{
		{Phase: 20, ActionType: "move_remote", RelPath: "src.txt", TargetPath: "dst.txt", State: "done"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertTransferLog(ctx, TransferLog{
		TaskID: task.ID, RunID: "r-2", ActionType: "move_remote", RelPath: "src.txt", TargetPath: "dst.txt", Status: "ok", CreatedAt: 102,
	}); err != nil {
		t.Fatal(err)
	}

	hist, err := st.ReadPathHistory(ctx, task.ID, "dst.txt")
	if err != nil {
		t.Fatal(err)
	}
	if hist.Action == nil || hist.Action.RelPath != "src.txt" || hist.Log == nil || hist.Log.TargetPath != "dst.txt" {
		t.Fatalf("unexpected ReadPathHistory(dst.txt): %+v", hist)
	}

	metrics, err := st.ReadHealthMetrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	m := metrics[task.ID]
	if m.Failures != 2 || m.LatestStatus != "partial" || m.LatestError != "err-2" || m.LastSuccessAt != 100 {
		t.Fatalf("unexpected health metrics: %+v", m)
	}
}

func TestConfigCipherRoundTripBackupPassphrase(t *testing.T) {
	cipher, err := config.LoadOrCreateCipher(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := EncryptAutomaticBackupPassphrase(cipher, "hunter2")
	if err != nil || enc == "" {
		t.Fatalf("encrypt = (%q, %v)", enc, err)
	}
	dec, err := DecryptAutomaticBackupPassphrase(cipher, enc)
	if err != nil || dec != "hunter2" {
		t.Fatalf("decrypt = (%q, %v)", dec, err)
	}
}
