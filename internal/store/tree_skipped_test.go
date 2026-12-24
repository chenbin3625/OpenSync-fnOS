package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestTreeSkippedFlagRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	seedRemoteAndTask(t, st, cipher, "rem-skipped", "task-skipped")

	if err := st.ReplaceLocalTree(ctx, "task-skipped", 1, []TreeLocalRow{
		{RelPath: "normal.txt", EntryType: "file", Size: 3},
		{RelPath: "symlink.txt", EntryType: "file", Skipped: true},
		{RelPath: "docs", EntryType: "dir"},
	}); err != nil {
		t.Fatalf("ReplaceLocalTree: %v", err)
	}
	if err := st.ApplyLocalDelta(ctx, "task-skipped", 2, []TreeLocalRow{
		{RelPath: "fifo", EntryType: "file", Skipped: true},
		{RelPath: "normal.txt", EntryType: "file", Size: 4},
	}, []string{"docs"}); err != nil {
		t.Fatalf("ApplyLocalDelta: %v", err)
	}
	loc, err := st.LoadLocalTree(ctx, "task-skipped")
	if err != nil {
		t.Fatalf("LoadLocalTree: %v", err)
	}
	if !loc["symlink.txt"].Skipped {
		t.Fatalf("local symlink.txt Skipped lost: %+v", loc["symlink.txt"])
	}
	if !loc["fifo"].Skipped {
		t.Fatalf("local delta fifo Skipped lost: %+v", loc["fifo"])
	}
	if loc["normal.txt"].Skipped || loc["normal.txt"].Size != 4 {
		t.Fatalf("local normal.txt corrupted: %+v", loc["normal.txt"])
	}
	if _, ok := loc["docs"]; ok {
		t.Fatal("local delta delete of docs failed")
	}

	if err := st.ReplaceRemoteTree(ctx, "task-skipped", 1, []TreeRemoteRow{
		{RelPath: "keep.txt", EntryType: "file", RemoteID: "r1", Size: 5},
		{RelPath: "virtual.gdoc", EntryType: "file", RemoteID: "r2", Skipped: true},
	}); err != nil {
		t.Fatalf("ReplaceRemoteTree: %v", err)
	}
	if err := st.ApplyRemoteDelta(ctx, "task-skipped", 2, []TreeRemoteRow{
		{RelPath: "keep.tmp", EntryType: "file", RemoteID: "r3", Skipped: true},
		{RelPath: "keep.txt", EntryType: "file", RemoteID: "r1", Size: 6},
	}, nil); err != nil {
		t.Fatalf("ApplyRemoteDelta: %v", err)
	}
	rem, err := st.LoadRemoteTree(ctx, "task-skipped")
	if err != nil {
		t.Fatalf("LoadRemoteTree: %v", err)
	}
	if !rem["virtual.gdoc"].Skipped {
		t.Fatalf("remote virtual.gdoc Skipped lost: %+v", rem["virtual.gdoc"])
	}
	if !rem["keep.tmp"].Skipped {
		t.Fatalf("remote delta keep.tmp Skipped lost: %+v", rem["keep.tmp"])
	}
	if rem["keep.txt"].Skipped || rem["keep.txt"].Size != 6 {
		t.Fatalf("remote keep.txt corrupted: %+v", rem["keep.txt"])
	}
}

func TestMigrationV36RebuildsMirrorTreeCaches(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v35.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	seedStore := &Store{writeDB: rawDB}
	for _, m := range migrations {
		if m.version >= 36 {
			continue
		}
		if err := seedStore.applyMigration(ctx, m); err != nil {
			_ = rawDB.Close()
			t.Fatalf("apply migration %d: %v", m.version, err)
		}
	}
	for _, q := range []string{
		`INSERT INTO remotes(id, name, driver, config_enc, created_at, updated_at) VALUES ('r1', 'test', 'webdav', X'00', 1, 1);`,
		`INSERT INTO sync_tasks(id, remote_id, local_path, remote_path, mode, remote_cursor, cursor_updated_at, last_full_scan_at, created_at, updated_at) VALUES
			('m-up', 'r1', '/a', '/up', 'mirror_upload', 'cursor-up', 111, 222, 1, 1),
			('m-down', 'r1', '/b', '/down', 'mirror_download', 'cursor-down', 333, 444, 1, 1),
			('u-only', 'r1', '/c', '/u', 'upload_only', 'cursor-u', 555, 666, 1, 1);`,
		`INSERT INTO tree_local(task_id, rel_path, parent_path, entry_type, size) VALUES
			('m-up', 'a.txt', '', 'file', 1),
			('m-down', 'b.txt', '', 'file', 2),
			('u-only', 'c.txt', '', 'file', 3);`,
		`INSERT INTO tree_remote(task_id, rel_path, parent_path, entry_type, remote_id, size) VALUES
			('m-up', 'a.txt', '', 'file', 'ra', 1),
			('m-down', 'b.txt', '', 'file', 'rb', 2),
			('u-only', 'c.txt', '', 'file', 'rc', 3);`,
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
		t.Fatalf("Open upgraded DB: %v", err)
	}
	defer st.Close()

	for _, taskID := range []string{"m-up", "m-down"} {
		loc, err := st.LoadLocalTree(ctx, taskID)
		if err != nil {
			t.Fatalf("LoadLocalTree(%s): %v", taskID, err)
		}
		if len(loc) != 0 {
			t.Fatalf("mirror task %s local tree not rebuilt after v36 migration: %+v", taskID, loc)
		}
		rem, err := st.LoadRemoteTree(ctx, taskID)
		if err != nil {
			t.Fatalf("LoadRemoteTree(%s): %v", taskID, err)
		}
		if len(rem) != 0 {
			t.Fatalf("mirror task %s remote tree not rebuilt after v36 migration: %+v", taskID, rem)
		}
	}

	var cursor string
	var cursorUpdatedAt, lastFullScanAt int64
	if err := st.readDB.QueryRowContext(ctx,
		`SELECT remote_cursor, cursor_updated_at, last_full_scan_at FROM sync_tasks WHERE id = 'm-up';`,
	).Scan(&cursor, &cursorUpdatedAt, &lastFullScanAt); err != nil {
		t.Fatal(err)
	}
	if cursor != "" || cursorUpdatedAt != 0 || lastFullScanAt != 0 {
		t.Fatalf("mirror_upload cursor state not reset: cursor=%q updated_at=%d last_full_scan_at=%d", cursor, cursorUpdatedAt, lastFullScanAt)
	}
	if err := st.readDB.QueryRowContext(ctx,
		`SELECT remote_cursor, cursor_updated_at, last_full_scan_at FROM sync_tasks WHERE id = 'm-down';`,
	).Scan(&cursor, &cursorUpdatedAt, &lastFullScanAt); err != nil {
		t.Fatal(err)
	}
	if cursor != "" || cursorUpdatedAt != 0 || lastFullScanAt != 0 {
		t.Fatalf("mirror_download cursor state not reset: cursor=%q updated_at=%d last_full_scan_at=%d", cursor, cursorUpdatedAt, lastFullScanAt)
	}
	if err := st.readDB.QueryRowContext(ctx,
		`SELECT remote_cursor, cursor_updated_at, last_full_scan_at FROM sync_tasks WHERE id = 'u-only';`,
	).Scan(&cursor, &cursorUpdatedAt, &lastFullScanAt); err != nil {
		t.Fatal(err)
	}
	if cursor != "cursor-u" || cursorUpdatedAt != 555 || lastFullScanAt != 666 {
		t.Fatalf("non-mirror task cursor state changed: cursor=%q updated_at=%d last_full_scan_at=%d", cursor, cursorUpdatedAt, lastFullScanAt)
	}
	loc, err := st.LoadLocalTree(ctx, "u-only")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loc["c.txt"]; !ok || len(loc) != 1 {
		t.Fatalf("non-mirror local tree not preserved: %+v", loc)
	}
	rem, err := st.LoadRemoteTree(ctx, "u-only")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rem["c.txt"]; !ok || len(rem) != 1 {
		t.Fatalf("non-mirror remote tree not preserved: %+v", rem)
	}
}
