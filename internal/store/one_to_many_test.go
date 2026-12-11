package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
)

func TestOneLocalFolderToManyRemotesModeRules(t *testing.T) {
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
	for _, id := range []string{"rem-a", "rem-b", "rem-c"} {
		if err := st.CreateRemote(ctx, cipher, Remote{ID: id, Name: id, Driver: "webdav", Config: map[string]string{}}); err != nil {
			t.Fatalf("CreateRemote %s: %v", id, err)
		}
	}
	const folder = "/vol1/1000/Photos"
	wantModeExclusive := func(label string, err error) {
		t.Helper()
		var pathErr *LocalPathConflictError
		if !errors.Is(err, ErrConflict) || !errors.As(err, &pathErr) || pathErr.Kind != PathConflictModeExclusive {
			t.Fatalf("%s: expected PathConflictModeExclusive, got %v", label, err)
		}
	}

	// Two upload_only targets on different clouds share one folder.
	for _, task := range []SyncTask{
		{ID: "up-a", RemoteID: "rem-a", LocalPath: folder, RemotePath: "/A", Mode: "upload_only", Enabled: true},
		{ID: "up-b", RemoteID: "rem-b", LocalPath: folder, RemotePath: "/B", Mode: "upload_only", Enabled: true},
	} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatalf("CreateTask %s: %v", task.ID, err)
		}
	}
	// Upload-only nested under it on another cloud is allowed too.
	if err := st.CreateTask(ctx, SyncTask{ID: "up-c-sub", RemoteID: "rem-c", LocalPath: folder + "/2026", RemotePath: "/C", Mode: "upload_only", Enabled: true}); err != nil {
		t.Fatalf("CreateTask nested upload_only: %v", err)
	}

	// Bidirectional / download_only overlapping any task stays rejected, including nesting.
	for _, tc := range []struct {
		path, mode string
		want       LocalPathConflictKind
	}{
		{folder, "bidirectional", PathConflictDuplicate},
		{folder, "download_only", PathConflictDuplicate},
		{folder + "/2026/Jan", "bidirectional", PathConflictSubdir},
		{"/vol1/1000", "download_only", PathConflictParent},
	} {
		err := st.CreateTask(ctx, SyncTask{ID: "bad", RemoteID: "rem-c", LocalPath: tc.path, RemotePath: "/X", Mode: tc.mode})
		wantModeExclusive(tc.mode+" "+tc.path, err)
		var pathErr *LocalPathConflictError
		_ = errors.As(err, &pathErr)
		if pathErr.ExistingKind != tc.want {
			t.Fatalf("%s %s: ExistingKind = %s, want %s", tc.mode, tc.path, pathErr.ExistingKind, tc.want)
		}
	}

	// A bidirectional task alone on a folder blocks later upload_only targets on other clouds.
	if err := st.CreateTask(ctx, SyncTask{ID: "bidi", RemoteID: "rem-a", LocalPath: "/vol1/1000/Docs", RemotePath: "/Docs", Mode: "bidirectional", Enabled: true}); err != nil {
		t.Fatalf("CreateTask lone bidirectional: %v", err)
	}
	wantModeExclusive("upload_only next to bidirectional", st.CreateTask(ctx, SyncTask{
		ID: "up-docs", RemoteID: "rem-b", LocalPath: "/vol1/1000/Docs", RemotePath: "/Docs", Mode: "upload_only",
	}))

	// Switching a shared upload_only target to bidirectional is rejected.
	upB, err := st.GetTask(ctx, "up-b")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	upB.Mode = "bidirectional"
	wantModeExclusive("switch shared target to bidirectional", st.UpdateTask(ctx, upB))

	// Same remote still rejects any duplicate, even upload_only.
	err = st.CreateTask(ctx, SyncTask{ID: "dup", RemoteID: "rem-a", LocalPath: folder, RemotePath: "/A2", Mode: "upload_only"})
	var pathErr *LocalPathConflictError
	if !errors.As(err, &pathErr) || pathErr.Kind != PathConflictDuplicate {
		t.Fatalf("same remote duplicate: expected PathConflictDuplicate, got %v", err)
	}
}

// Overlapping tasks created before the mode rule must stay editable as long as the
// edit keeps their folder and mode.
func TestLegacyOverlappingTasksRemainEditable(t *testing.T) {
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
	for _, id := range []string{"rem-a", "rem-b"} {
		if err := st.CreateRemote(ctx, cipher, Remote{ID: id, Name: id, Driver: "webdav", Config: map[string]string{}}); err != nil {
			t.Fatalf("CreateRemote %s: %v", id, err)
		}
	}
	for _, task := range []SyncTask{
		{ID: "legacy-a", RemoteID: "rem-a", LocalPath: "/vol1/1000/Shared", RemotePath: "/A", Mode: "bidirectional", Enabled: true},
		{ID: "legacy-b", RemoteID: "rem-b", LocalPath: "/vol1/1000/Shared", RemotePath: "/B", Mode: "bidirectional", Enabled: true},
	} {
		// Simulate a pre-rule database row.
		if _, err := st.writeDB.ExecContext(ctx, `INSERT INTO sync_tasks(id, remote_id, local_path, remote_path, mode, ignore_rules_json, enabled, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, '[]', 1, 'idle', 0, 0)`, task.ID, task.RemoteID, task.LocalPath, task.RemotePath, task.Mode); err != nil {
			t.Fatalf("insert legacy task: %v", err)
		}
	}
	got, err := st.GetTask(ctx, "legacy-b")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	got.RemotePath = "/B-renamed"
	if err := st.UpdateTask(ctx, got); err != nil {
		t.Fatalf("editing a legacy overlapping task without touching folder/mode must succeed: %v", err)
	}
	got.Mode = "upload_only"
	var pathErr *LocalPathConflictError
	if err := st.UpdateTask(ctx, got); !errors.As(err, &pathErr) || pathErr.Kind != PathConflictModeExclusive {
		t.Fatalf("changing mode while overlapping a bidirectional task must be rejected, got %v", err)
	}
}
