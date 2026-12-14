package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
)

func TestStoreWALMigrationsAndCRUD(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.JournalMode != "wal" {
		t.Fatalf("expected wal journal_mode, got %q", stats.JournalMode)
	}
	if latest := migrations[len(migrations)-1].version; stats.SchemaVersion != latest {
		t.Fatalf("expected schema_version %d, got %d", latest, stats.SchemaVersion)
	}

	// Settings roundtrip
	settings := config.DefaultAppSettings()
	settings.ProxyURL = "http://127.0.0.1:7890"
	settings.BandwidthUpKBps = 2048
	if err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	gotSettings, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if gotSettings.ProxyURL != settings.ProxyURL || gotSettings.BandwidthUpKBps != 2048 {
		t.Fatalf("unexpected settings: %+v", gotSettings)
	}

	// Create encrypted remote
	rem := Remote{
		ID:     "rem-1",
		Name:   "Test Quark",
		Driver: "quark",
		Config: map[string]string{
			"cookie": "__puus=secret-cookie-value",
			"root":   "0",
		},
		RateLimitQPS: 2.0,
	}
	if err := st.CreateRemote(ctx, cipher, rem); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}

	remotes, err := st.ListRemotes(ctx, cipher)
	if err != nil || len(remotes) != 1 {
		t.Fatalf("ListRemotes: %v (len=%d)", err, len(remotes))
	}
	if remotes[0].Config["cookie"] != "__puus=secret-cookie-value" {
		t.Fatalf("decrypted cookie mismatch: %q", remotes[0].Config["cookie"])
	}
	masked := MaskRemoteSecrets(remotes[0])
	if masked.Config["cookie"] != "********" || masked.Config["root"] != "0" {
		t.Fatalf("unexpected masked config: %+v", masked.Config)
	}

	// Verify 123Pan secret fields are redacted while non-secret metadata stays intact.
	panMasked := MaskRemoteSecrets(Remote{
		ID:     "rem-pan123",
		Name:   "123Pan Test",
		Driver: "pan123",
		Config: map[string]string{
			"protocol":        "open_api",
			"client_id":       "cid-123",
			"client_secret":   "sec-top",
			"access_token":    "tok-secret",
			"web_user":        "user@example.com",
			"web_password":    "web-pass-secret",
			"direct_link_key": "dl-private-key",
			"root_folder_id":  "0",
		},
	})
	for _, secretKey := range []string{"client_secret", "access_token", "web_password", "direct_link_key"} {
		if panMasked.Config[secretKey] != "********" {
			t.Fatalf("expected %q to be masked, got %q", secretKey, panMasked.Config[secretKey])
		}
	}
	for k, want := range map[string]string{
		"protocol":       "open_api",
		"client_id":      "cid-123",
		"web_user":       "user@example.com",
		"root_folder_id": "0",
	} {
		if panMasked.Config[k] != want {
			t.Fatalf("expected non-secret %q=%q, got %q", k, want, panMasked.Config[k])
		}
	}

	// Verify S3 and SFTP secret fields are redacted while non-secret metadata stays intact.
	s3SftpMasked := MaskRemoteSecrets(Remote{
		ID:     "rem-s3-sftp",
		Name:   "S3 & SFTP Secrets Test",
		Driver: "sftp",
		Config: map[string]string{
			"access_key_id":     "AKIAEXAMPLE123",
			"secret_access_key": "s3-super-secret-key",
			"session_token":     "s3-temp-session-token",
			"host":              "192.168.1.50",
			"port":              "22",
			"user":              "backup",
			"host_keys":         "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest",
			"key_pem":           "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----",
			"key_file_pass":     "ssh-key-passphrase",
		},
	})
	for _, secretKey := range []string{"secret_access_key", "session_token", "key_pem", "key_file_pass"} {
		if s3SftpMasked.Config[secretKey] != "********" {
			t.Fatalf("expected %q to be masked, got %q", secretKey, s3SftpMasked.Config[secretKey])
		}
	}
	for k, want := range map[string]string{
		"access_key_id": "AKIAEXAMPLE123",
		"host":          "192.168.1.50",
		"port":          "22",
		"user":          "backup",
		"host_keys":     "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest",
	} {
		if s3SftpMasked.Config[k] != want {
			t.Fatalf("expected non-secret %q=%q, got %q", k, want, s3SftpMasked.Config[k])
		}
	}

	boxAzureSeafileMasked := MaskRemoteSecrets(Remote{
		ID:     "rem-storage",
		Name:   "Box Azure Seafile Secrets",
		Driver: "azureblob",
		Config: map[string]string{
			"config_credentials": "{\"boxAppSettings\":{}}",
			"impersonate":        "user-123",
			"key":                "azure-key",
			"connection_string":  "AccountKey=secret",
			"sas_url":            "https://acct/container?sv=1&sig=secret",
			"library_key":        "seafile-library-key",
			"account":            "acct",
			"container":          "photos-01",
			"library":            "My Library",
		},
	})
	for _, secretKey := range []string{"config_credentials", "impersonate", "key", "connection_string", "sas_url", "library_key"} {
		if boxAzureSeafileMasked.Config[secretKey] != "********" {
			t.Fatalf("expected %q to be masked, got %q", secretKey, boxAzureSeafileMasked.Config[secretKey])
		}
	}
	for k, want := range map[string]string{
		"account":   "acct",
		"container": "photos-01",
		"library":   "My Library",
	} {
		if boxAzureSeafileMasked.Config[k] != want {
			t.Fatalf("expected non-secret %q=%q, got %q", k, want, boxAzureSeafileMasked.Config[k])
		}
	}

	// Create task referencing remote -> deleting remote must fail with ErrConflict
	task := SyncTask{
		ID:          "task-1",
		RemoteID:    rem.ID,
		LocalPath:   "/vol1/1000/Photos",
		RemotePath:  "/Photos",
		Mode:        "upload_only",
		IgnoreRules: []string{".DS_Store", "@eaDir"},
		Enabled:     true,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := st.DeleteRemote(ctx, rem.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict when deleting in-use remote, got %v", err)
	}

	// Concurrent reads while writing must not hit SQLITE_BUSY
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := st.ListTasks(ctx); err != nil {
					t.Errorf("concurrent ListTasks error: %v", err)
				}
			}
		}()
	}
	for i := 0; i < 10; i++ {
		if err := st.SaveSettings(ctx, settings); err != nil {
			t.Fatalf("concurrent SaveSettings error: %v", err)
		}
	}
	wg.Wait()

	if err := st.DeleteTask(ctx, task.ID); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	if err := st.DeleteRemote(ctx, rem.ID); err != nil {
		t.Fatalf("DeleteRemote after task delete: %v", err)
	}
}

func TestTaskLocalPathUniquenessAndNesting(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	for _, rm := range []Remote{
		{ID: "rem-a", Name: "Remote A", Driver: "webdav", Config: map[string]string{}},
		{ID: "rem-b", Name: "Remote B", Driver: "webdav", Config: map[string]string{}},
		{ID: "rem-c", Name: "Remote C", Driver: "webdav", Config: map[string]string{}},
	} {
		if err := st.CreateRemote(ctx, cipher, rm); err != nil {
			t.Fatalf("CreateRemote %s: %v", rm.ID, err)
		}
	}

	// 1. Create parent task on rem-a (trailing slash should be cleaned).
	if err := st.CreateTask(ctx, SyncTask{
		ID:         "task-photos",
		RemoteID:   "rem-a",
		LocalPath:  "/vol1/1000/Photos/",
		RemotePath: "/Photos",
		Mode:       "upload_only",
		Enabled:    true,
	}); err != nil {
		t.Fatalf("CreateTask parent: %v", err)
	}
	got, err := st.GetTask(ctx, "task-photos")
	if err != nil || got.LocalPath != "/vol1/1000/Photos" {
		t.Fatalf("expected cleaned LocalPath /vol1/1000/Photos, got %+v err=%v", got, err)
	}

	// 2. Reject exact duplicate on the SAME remote (including trailing slash / unnormalized path).
	for _, dupPath := range []string{"/vol1/1000/Photos", "/vol1/1000/Photos/", "/vol1/1000//Photos/."} {
		err := st.CreateTask(ctx, SyncTask{
			ID:         "task-dup",
			RemoteID:   "rem-a",
			LocalPath:  dupPath,
			RemotePath: "/Other",
			Mode:       "upload_only",
		})
		var pathErr *LocalPathConflictError
		if !errors.Is(err, ErrConflict) || !errors.As(err, &pathErr) || pathErr.Kind != PathConflictDuplicate {
			t.Fatalf("CreateTask(%q) same remote expected PathConflictDuplicate, got %v", dupPath, err)
		}
	}

	// 2b. Allow exact same local_path and nested paths on DIFFERENT remotes.
	if err := st.CreateTask(ctx, SyncTask{
		ID:         "task-photos-rem-b",
		RemoteID:   "rem-b",
		LocalPath:  "/vol1/1000/Photos",
		RemotePath: "/BackupPhotos",
		Mode:       "upload_only",
		Enabled:    true,
	}); err != nil {
		t.Fatalf("CreateTask same LocalPath on different remote should succeed: %v", err)
	}
	if err := st.CreateTask(ctx, SyncTask{
		ID:         "task-photos-sub-rem-c",
		RemoteID:   "rem-c",
		LocalPath:  "/vol1/1000/Photos/2026",
		RemotePath: "/Photos2026",
		Mode:       "upload_only",
		Enabled:    true,
	}); err != nil {
		t.Fatalf("CreateTask nested LocalPath on different remote should succeed: %v", err)
	}

	// 3. Reject subdirectory of synced parent on the SAME remote (direct child and deeply nested).
	for _, subPath := range []string{"/vol1/1000/Photos/2026", "/vol1/1000/Photos/2026/Jan"} {
		err := st.CreateTask(ctx, SyncTask{
			ID:         "task-sub",
			RemoteID:   "rem-a",
			LocalPath:  subPath,
			RemotePath: "/Sub",
			Mode:       "upload_only",
		})
		var pathErr *LocalPathConflictError
		if !errors.Is(err, ErrConflict) || !errors.As(err, &pathErr) || pathErr.Kind != PathConflictSubdir {
			t.Fatalf("CreateTask(%q) same remote expected PathConflictSubdir, got %v", subPath, err)
		}
	}

	// 4. Reject parent directory of synced subdirectory on the SAME remote.
	for _, parentPath := range []string{"/vol1/1000", "/vol1", "/"} {
		err := st.CreateTask(ctx, SyncTask{
			ID:         "task-parent",
			RemoteID:   "rem-a",
			LocalPath:  parentPath,
			RemotePath: "/All",
			Mode:       "upload_only",
		})
		var pathErr *LocalPathConflictError
		if !errors.Is(err, ErrConflict) || !errors.As(err, &pathErr) || pathErr.Kind != PathConflictParent {
			t.Fatalf("CreateTask(%q) same remote expected PathConflictParent, got %v", parentPath, err)
		}
	}

	// 5. Allow sibling and prefix-similar directories on the same remote (/vol1/1000/Photos2, /vol1/1000/Docs/Work).
	for _, okTask := range []SyncTask{
		{ID: "task-photos2", RemoteID: "rem-a", LocalPath: "/vol1/1000/Photos2", RemotePath: "/Photos2", Mode: "upload_only", Enabled: true},
		{ID: "task-docs-work", RemoteID: "rem-a", LocalPath: "/vol1/1000/Docs/Work", RemotePath: "/Work", Mode: "upload_only", Enabled: true},
	} {
		if err := st.CreateTask(ctx, okTask); err != nil {
			t.Fatalf("CreateTask(%q) should succeed: %v", okTask.LocalPath, err)
		}
	}

	// 6. Updating own task with same LocalPath must succeed.
	got.RemotePath = "/PhotosRenamed"
	if err := st.UpdateTask(ctx, got); err != nil {
		t.Fatalf("UpdateTask same LocalPath: %v", err)
	}

	// 7. Updating task LocalPath to conflict (duplicate / child / parent) with another task on the SAME remote must fail.
	cases := []struct {
		target   string
		wantKind LocalPathConflictKind
	}{
		{"/vol1/1000/Photos2", PathConflictDuplicate},
		{"/vol1/1000/Docs/Work/Sub", PathConflictSubdir},
		{"/vol1/1000/Docs", PathConflictParent},
	}
	for _, tc := range cases {
		attempt := got
		attempt.LocalPath = tc.target
		err := st.UpdateTask(ctx, attempt)
		var pathErr *LocalPathConflictError
		if !errors.Is(err, ErrConflict) || !errors.As(err, &pathErr) || pathErr.Kind != tc.wantKind {
			t.Fatalf("UpdateTask(%q) same remote expected %s, got %v", tc.target, tc.wantKind, err)
		}
	}

	// 7b. Updating a task on rem-b to a path already synced by rem-a must succeed.
	remBTask, err := st.GetTask(ctx, "task-photos-rem-b")
	if err != nil {
		t.Fatalf("GetTask rem-b: %v", err)
	}
	remBTask.LocalPath = "/vol1/1000/Photos2"
	if err := st.UpdateTask(ctx, remBTask); err != nil {
		t.Fatalf("UpdateTask on different remote to rem-a path should succeed: %v", err)
	}

	// 8. Deleting parent task on rem-a frees up subdirectories for syncing on rem-a (even though rem-c syncs /Photos/2026).
	if err := st.DeleteTask(ctx, "task-photos"); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	if err := st.CreateTask(ctx, SyncTask{
		ID:         "task-photos-2026",
		RemoteID:   "rem-a",
		LocalPath:  "/vol1/1000/Photos/2026",
		RemotePath: "/Photos2026",
		Mode:       "upload_only",
		Enabled:    true,
	}); err != nil {
		t.Fatalf("CreateTask child after deleting same-remote parent should succeed: %v", err)
	}
}

func TestMigrationV3ToV4DropsNameAndNormalizesLocalPath(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-v3.db")

	// Seed a genuine v3 database using migrations 1..3.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, m := range migrations {
		if m.version > 3 {
			continue
		}
		if _, err := rawDB.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("apply v%d: %v", m.version, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, 1);`, m.version, m.name); err != nil {
			t.Fatalf("record v%d: %v", m.version, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO remotes(id, name, driver, config_enc, created_at, updated_at) VALUES ('r1', 'Legacy', 'webdav', X'00', 1, 1);`); err != nil {
		t.Fatalf("insert remote: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO sync_tasks(id, name, remote_id, local_path, remote_path, mode, created_at, updated_at) VALUES ('t1', 'Old Name', 'r1', '/vol1/1000/Photos/', '/Photos', 'upload_only', 1, 1);`); err != nil {
		t.Fatalf("insert legacy task: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO sync_runs(id,task_id,trigger_type,status,started_at,finished_at) VALUES
		('cancelled','t1','manual','cancelled',1,2), ('failed','t1','schedule','failed',3,4),
		('partial','t1','schedule','partial',5,6)`); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	// Open with Store -> automatically runs migrations v4 and v5.
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open upgraded DB: %v", err)
	}
	defer st.Close()

	stats, err := st.Stats(ctx)
	if latest := migrations[len(migrations)-1].version; err != nil || stats.SchemaVersion != latest {
		t.Fatalf("expected schema_version %d after upgrade, got %+v err=%v", latest, stats, err)
	}
	task, err := st.GetTask(ctx, "t1")
	if err != nil {
		t.Fatalf("GetTask after migration: %v", err)
	}
	if task.LocalPath != "/vol1/1000/Photos" {
		t.Fatalf("expected normalized local_path /vol1/1000/Photos, got %q", task.LocalPath)
	}
	if _, err := st.ClearSyncRuns(ctx, "t1", ""); err != nil {
		t.Fatal(err)
	}
	if health, err := st.ReadHealthMetrics(ctx); err != nil || health["t1"].FirstRunAt != 4 {
		t.Fatalf("first completed batch missing after migration and cleanup: %+v, %v", health, err)
	}
	if task.SortOrder != 0 || task.Priority != TaskPriorityMedium {
		t.Fatalf("expected legacy task order 0 and medium priority, got %d and %q", task.SortOrder, task.Priority)
	}
	if task.ScanIntervalSec != 0 || task.DeltaIntervalSec != 0 {
		t.Fatalf("expected legacy task intervals to inherit connection polling, got scan=%d delta=%d",
			task.ScanIntervalSec, task.DeltaIntervalSec)
	}
	var pollingInterval int
	if err := st.readDB.QueryRowContext(ctx, `SELECT polling_interval_sec FROM remotes WHERE id = 'r1';`).Scan(&pollingInterval); err != nil {
		t.Fatalf("read migrated polling interval: %v", err)
	}
	if pollingInterval != 1800 {
		t.Fatalf("expected webdav polling interval 1800, got %d", pollingInterval)
	}
}

func TestMigrationV4ToV5ScopesLocalPathUniqueByRemote(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-v4.db")

	// Seed a genuine v4 database using migrations 1..4 (with global unique index idx_sync_tasks_local_path).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, m := range migrations {
		if m.version > 4 {
			continue
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin v%d: %v", m.version, err)
		}
		if m.sql != "" {
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				t.Fatalf("apply v%d: %v", m.version, err)
			}
		}
		if m.fn != nil {
			if err := m.fn(ctx, tx); err != nil {
				t.Fatalf("hook v%d: %v", m.version, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, 1);`, m.version, m.name); err != nil {
			t.Fatalf("record v%d: %v", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit v%d: %v", m.version, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO remotes(id, name, driver, config_enc, created_at, updated_at) VALUES ('r1', 'Drive A', 'webdav', X'00', 1, 1), ('r2', 'Drive B', 'webdav', X'00', 1, 1);`); err != nil {
		t.Fatalf("insert remotes: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO sync_tasks(id, remote_id, local_path, remote_path, mode, max_file_size_mb, created_at, updated_at) VALUES ('t1', 'r1', '/vol1/1000/Photos', '/Photos', 'upload_only', 250, 1, 1);`); err != nil {
		t.Fatalf("insert v4 task: %v", err)
	}
	// Confirm v4 global unique index blocks cross-remote duplicate prior to v5.
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO sync_tasks(id, remote_id, local_path, remote_path, mode, created_at, updated_at) VALUES ('t2', 'r2', '/vol1/1000/Photos', '/Photos', 'upload_only', 1, 1);`); err == nil {
		t.Fatalf("expected v4 global idx_sync_tasks_local_path to reject cross-remote duplicate before migration")
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	// Open with Store -> automatically runs migration v5.
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open upgraded v4->v5 DB: %v", err)
	}
	defer st.Close()

	stats, err := st.Stats(ctx)
	if latest := migrations[len(migrations)-1].version; err != nil || stats.SchemaVersion != latest {
		t.Fatalf("expected schema_version %d after upgrade, got %+v err=%v", latest, stats, err)
	}
	upgradedTask, err := st.GetTask(ctx, "t1")
	if err != nil {
		t.Fatalf("GetTask after v4 upgrade: %v", err)
	}
	if upgradedTask.MinFileSizeBytes != 0 || upgradedTask.MaxFileSizeBytes != 250*1024*1024 {
		t.Fatalf("expected legacy max_file_size_mb migrated to bytes, got min=%d max=%d",
			upgradedTask.MinFileSizeBytes, upgradedTask.MaxFileSizeBytes)
	}

	// Old global index must be gone, new per-remote index must exist.
	var oldIdxCnt, newIdxCnt int
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_sync_tasks_local_path';`).Scan(&oldIdxCnt); err != nil {
		t.Fatalf("query old index: %v", err)
	}
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_sync_tasks_remote_local_path';`).Scan(&newIdxCnt); err != nil {
		t.Fatalf("query new index: %v", err)
	}
	if oldIdxCnt != 0 || newIdxCnt != 1 {
		t.Fatalf("expected oldIdxCnt=0 newIdxCnt=1, got old=%d new=%d", oldIdxCnt, newIdxCnt)
	}

	// Same folder on a DIFFERENT remote must now succeed.
	if err := st.CreateTask(ctx, SyncTask{
		ID:         "t2",
		RemoteID:   "r2",
		LocalPath:  "/vol1/1000/Photos",
		RemotePath: "/PhotosBackup",
		Mode:       "upload_only",
		Enabled:    true,
	}); err != nil {
		t.Fatalf("CreateTask same folder on different remote after v5 should succeed: %v", err)
	}

	// Same folder on the SAME remote must still fail.
	err = st.CreateTask(ctx, SyncTask{
		ID:         "t3",
		RemoteID:   "r1",
		LocalPath:  "/vol1/1000/Photos",
		RemotePath: "/PhotosAgain",
		Mode:       "upload_only",
		Enabled:    true,
	})
	var pathErr *LocalPathConflictError
	if !errors.Is(err, ErrConflict) || !errors.As(err, &pathErr) || pathErr.Kind != PathConflictDuplicate {
		t.Fatalf("CreateTask same folder on same remote expected PathConflictDuplicate, got %v", err)
	}
}

func TestTaskFullScanIntervalPersistence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if err := st.CreateRemote(ctx, cipher, Remote{
		ID: "rem", Name: "WebDAV", Driver: "webdav",
		Config: map[string]string{"url": "http://127.0.0.1:1"},
	}); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}
	task := SyncTask{
		ID:                  "task",
		RemoteID:            "rem",
		LocalPath:           "/vol1/folder",
		RemotePath:          "/",
		Mode:                "upload_only",
		FullScanIntervalSec: 3600,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	got, err := st.GetTask(ctx, "task")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.FullScanIntervalSec != 3600 {
		t.Fatalf("FullScanIntervalSec = %d, want 3600", got.FullScanIntervalSec)
	}
	tasks, err := st.ListTasks(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].FullScanIntervalSec != 3600 {
		t.Fatalf("ListTasks full scan interval = %+v, err=%v", tasks, err)
	}

	task.FullScanIntervalSec = 7200
	if err := st.UpdateTask(ctx, task); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	got, err = st.GetTask(ctx, "task")
	if err != nil || got.FullScanIntervalSec != 7200 {
		t.Fatalf("updated FullScanIntervalSec = %d, err=%v, want 7200", got.FullScanIntervalSec, err)
	}

	// Values below the lower bound are clamped, negative values inherit globally.
	task.FullScanIntervalSec = 5
	if err := st.UpdateTask(ctx, task); err != nil {
		t.Fatalf("UpdateTask min clamp: %v", err)
	}
	if got, _ = st.GetTask(ctx, "task"); got.FullScanIntervalSec != 10 {
		t.Fatalf("clamped FullScanIntervalSec = %d, want 10", got.FullScanIntervalSec)
	}
	task.FullScanIntervalSec = -1
	if err := st.UpdateTask(ctx, task); err != nil {
		t.Fatalf("UpdateTask negative: %v", err)
	}
	if got, _ = st.GetTask(ctx, "task"); got.FullScanIntervalSec != 0 {
		t.Fatalf("negative FullScanIntervalSec = %d, want 0", got.FullScanIntervalSec)
	}
}
