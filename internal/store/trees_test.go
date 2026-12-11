package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
)

func openTestStore(t *testing.T) (*Store, *config.Cipher) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("LoadOrCreateCipher: %v", err)
	}
	st, err := Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, cipher
}

func seedRemoteAndTask(t *testing.T, st *Store, cipher *config.Cipher, remoteID, taskID string) (Remote, SyncTask) {
	t.Helper()
	ctx := context.Background()

	rem := Remote{
		ID:     remoteID,
		Name:   "Remote-" + remoteID,
		Driver: "quark",
		Config: map[string]string{
			"cookie": "__puus=initial-token; __pus=abc",
			"root":   "0",
		},
		ProxyURL:     "http://127.0.0.1:7890",
		CryptEnabled: false,
		RateLimitQPS: 3.5,
		Status:       "ready",
	}
	if err := st.CreateRemote(ctx, cipher, rem); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}

	task := SyncTask{
		ID:          taskID,
		RemoteID:    remoteID,
		LocalPath:   filepath.Join("/vol1/1000", taskID),
		RemotePath:  "/Sync",
		Mode:        "bidirectional",
		IgnoreRules: []string{".DS_Store", "*.tmp"},
		Enabled:     true,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	return rem, task
}

func TestRemoteGetUpdateConfigAndStatus(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)

	if _, err := st.GetRemote(ctx, cipher, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing remote, got %v", err)
	}

	rem := Remote{
		ID:     "rem-1",
		Name:   "Quark Main",
		Driver: "quark",
		Config: map[string]string{
			"cookie": "__puus=v1",
			"root":   "0",
		},
		CryptEnabled: true,
		CryptConfig: map[string]string{
			"password":  "secret-pass",
			"password2": "secret-salt",
		},
		RateLimitQPS: 2.5,
		Status:       "ready",
	}
	if err := st.CreateRemote(ctx, cipher, rem); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}

	got, err := st.GetRemote(ctx, cipher, "rem-1")
	if err != nil {
		t.Fatalf("GetRemote: %v", err)
	}
	if got.Name != "Quark Main" || !got.CryptEnabled || got.Config["cookie"] != "__puus=v1" || got.CryptConfig["password"] != "secret-pass" {
		t.Fatalf("unexpected GetRemote result: %+v", got)
	}

	// UpdateRemote re-encrypts config and crypt_config, updates metadata.
	got.Name = "Quark Renamed"
	got.ProxyURL = "socks5://127.0.0.1:7891"
	got.Config["cookie"] = "__puus=v2"
	got.CryptConfig["password"] = "rotated-pass"
	got.RateLimitQPS = 5.0
	got.Status = "" // empty status should preserve existing status
	if err := st.UpdateRemote(ctx, cipher, got); err != nil {
		t.Fatalf("UpdateRemote: %v", err)
	}

	afterUpdate, err := st.GetRemote(ctx, cipher, "rem-1")
	if err != nil {
		t.Fatalf("GetRemote after UpdateRemote: %v", err)
	}
	if afterUpdate.Name != "Quark Renamed" || afterUpdate.ProxyURL != "socks5://127.0.0.1:7891" ||
		afterUpdate.Config["cookie"] != "__puus=v2" || afterUpdate.CryptConfig["password"] != "rotated-pass" ||
		afterUpdate.RateLimitQPS != 5.0 || afterUpdate.Status != "ready" {
		t.Fatalf("unexpected remote after UpdateRemote: %+v", afterUpdate)
	}

	// UpdateRemote on missing ID returns ErrNotFound.
	missingRem := got
	missingRem.ID = "does-not-exist"
	if err := st.UpdateRemote(ctx, cipher, missingRem); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for UpdateRemote missing ID, got %v", err)
	}

	// Fast atomic config refresh (OAuth token / Quark __puus rotation).
	refreshedCfg := map[string]string{
		"cookie": "__puus=v3-refreshed",
	}
	if err := st.UpdateRemoteConfig(ctx, cipher, "rem-1", afterUpdate.Revision, afterUpdate.Config, refreshedCfg); err != nil {
		t.Fatalf("UpdateRemoteConfig: %v", err)
	}
	afterRefresh, err := st.GetRemote(ctx, cipher, "rem-1")
	if err != nil {
		t.Fatalf("GetRemote after refresh: %v", err)
	}
	if afterRefresh.Config["cookie"] != "__puus=v3-refreshed" || afterRefresh.CryptConfig["password"] != "rotated-pass" {
		t.Fatalf("unexpected remote after UpdateRemoteConfig: %+v", afterRefresh)
	}
	authChanges := map[string]string{
		"device_id":                "0123456789abcdef0123456789abcdef",
		"captcha_token":            "captcha-refreshed",
		"captcha_token_expires_at": "2026-12-10T12:00:00Z",
		"user_id":                  "xunlei-user-1",
	}
	if err := st.UpdateRemoteConfig(ctx, cipher, "rem-1", afterRefresh.Revision, afterRefresh.Config, authChanges); err != nil {
		t.Fatalf("UpdateRemoteConfig xunlei fields: %v", err)
	}
	afterAuth, err := st.GetRemote(ctx, cipher, "rem-1")
	if err != nil {
		t.Fatalf("GetRemote after xunlei credential refresh: %v", err)
	}
	for key, want := range authChanges {
		if got := afterAuth.Config[key]; got != want {
			t.Fatalf("xunlei credential %q = %q, want %q", key, got, want)
		}
	}
	if err := st.UpdateRemoteConfig(ctx, cipher, "rem-1", afterUpdate.Revision, afterUpdate.Config, refreshedCfg); !errors.Is(err, ErrConflict) {
		t.Fatalf("a competing refresh based on old values was accepted: %v", err)
	}
	if err := st.UpdateRemoteConfig(ctx, cipher, "rem-1", 0, rem.Config, refreshedCfg); !errors.Is(err, ErrConflict) {
		t.Fatalf("a refresh from the previous configuration revision was accepted: %v", err)
	}
	if err := st.UpdateRemoteConfig(ctx, cipher, "missing", 0, nil, refreshedCfg); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for UpdateRemoteConfig missing ID, got %v", err)
	}

	// UpdateRemoteStatus.
	if err := st.UpdateRemoteStatus(ctx, "rem-1", "auth_expired", "401 cookie expired"); err != nil {
		t.Fatalf("UpdateRemoteStatus: %v", err)
	}
	afterStatus, err := st.GetRemote(ctx, cipher, "rem-1")
	if err != nil {
		t.Fatalf("GetRemote after status: %v", err)
	}
	if afterStatus.Status != "auth_expired" || afterStatus.LastError != "401 cookie expired" {
		t.Fatalf("unexpected status/error: %+v", afterStatus)
	}
	if err := st.UpdateRemoteStatus(ctx, "missing", "error", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for UpdateRemoteStatus missing ID, got %v", err)
	}
}

func TestCloud139ReauthKeepsOnlySameAccountAndRoot(t *testing.T) {
	previous := map[string]string{"authorization": "pc:account:old", "root_folder_id": "/Photos"}
	for _, test := range []struct {
		name string
		cfg  map[string]string
		want bool
	}{
		{"renew", map[string]string{"authorization": "Basic cGM6YWNjb3VudDpuZXc=", "root_folder_id": "/Photos", "token_expires_at": "2026-12-31T12:00:00Z"}, true},
		{"other account", map[string]string{"authorization": "pc:other:new", "root_folder_id": "/Photos"}, false},
		{"other root", map[string]string{"authorization": "pc:account:new", "root_folder_id": "/Backup"}, false},
		{"unverifiable", map[string]string{"authorization": "unparseable", "root_folder_id": "/Photos"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := sameRemoteTargetConfig("cloud139", previous, test.cfg); got != test.want {
				t.Fatalf("same target = %t, want %t", got, test.want)
			}
		})
	}
}

func TestCloud139AuthorizationRefreshAndPreservedHistory(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)

	rem := Remote{
		ID:     "cloud139-rem",
		Name:   "Cloud139",
		Driver: "cloud139",
		Config: map[string]string{
			"authorization":    "pc:cloud139-account:old",
			"token_expires_at": "2026-12-01T00:00:00Z",
		},
		Status: "ready",
	}
	if err := st.CreateRemote(ctx, cipher, rem); err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}
	current, err := st.GetRemote(ctx, cipher, rem.ID)
	if err != nil {
		t.Fatalf("GetRemote: %v", err)
	}

	refresh := map[string]string{
		"authorization":    "pc:cloud139-account:refreshed",
		"token_expires_at": "2027-01-01T00:00:00Z",
	}
	if err := st.UpdateRemoteConfig(ctx, cipher, rem.ID, current.Revision, current.Config, refresh); err != nil {
		t.Fatalf("UpdateRemoteConfig authorization refresh: %v", err)
	}
	refreshed, err := st.GetRemote(ctx, cipher, rem.ID)
	if err != nil {
		t.Fatalf("GetRemote after refresh: %v", err)
	}
	if refreshed.Config["authorization"] != refresh["authorization"] || refreshed.Config["token_expires_at"] != refresh["token_expires_at"] {
		t.Fatalf("unexpected refreshed config: %+v", refreshed.Config)
	}

	if _, err := st.EditRemote(ctx, cipher, rem.ID, true, func(r *Remote) error {
		r.Config["authorization"] = "pc:cloud139-account:manual"
		r.Config["token_expires_at"] = "2027-02-01T00:00:00Z"
		return nil
	}); err != nil {
		t.Fatalf("preserved history should accept same-account credential update: %v", err)
	}
	if _, err := st.EditRemote(ctx, cipher, rem.ID, true, func(r *Remote) error {
		r.Config["root_folder_id"] = "/"
		return nil
	}); err != nil {
		t.Fatalf("root default normalization should not count as a target change: %v", err)
	}
	if _, err := st.EditRemote(ctx, cipher, rem.ID, true, func(r *Remote) error {
		r.Config["root_folder_id"] = "other-root"
		return nil
	}); err == nil {
		t.Fatal("preserved history accepted a changed root")
	}
}

func TestTaskRuntimeStateScanGensAndReset(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-rt", "task-rt")

	if _, err := st.GetTask(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for GetTask missing, got %v", err)
	}
	if _, err := st.GetTaskRuntime(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for GetTaskRuntime missing, got %v", err)
	}

	gotTask, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if gotTask.ID != task.ID || gotTask.Mode != "bidirectional" || len(gotTask.IgnoreRules) != 2 {
		t.Fatalf("unexpected GetTask: %+v", gotTask)
	}

	if err := st.UpdateTaskStatus(ctx, task.ID, "scanning", "warn: slow network"); err != nil {
		t.Fatalf("UpdateTaskStatus: %v", err)
	}
	if err := st.UpdateTaskCursor(ctx, task.ID, "delta-token-42"); err != nil {
		t.Fatalf("UpdateTaskCursor: %v", err)
	}
	if err := st.UpdateTaskSyncTimes(ctx, task.ID, 1700000100, 1700001900); err != nil {
		t.Fatalf("UpdateTaskSyncTimes: %v", err)
	}

	lGen1, err := st.NextLocalScanGen(ctx, task.ID)
	if err != nil || lGen1 != 1 {
		t.Fatalf("NextLocalScanGen #1: gen=%d err=%v", lGen1, err)
	}
	lGen2, err := st.NextLocalScanGen(ctx, task.ID)
	if err != nil || lGen2 != 2 {
		t.Fatalf("NextLocalScanGen #2: gen=%d err=%v", lGen2, err)
	}
	rGen1, err := st.NextRemoteScanGen(ctx, task.ID)
	if err != nil || rGen1 != 1 {
		t.Fatalf("NextRemoteScanGen #1: gen=%d err=%v", rGen1, err)
	}

	rt, err := st.GetTaskRuntime(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskRuntime: %v", err)
	}
	if rt.Task.Status != "scanning" || rt.Task.LastError != "warn: slow network" ||
		rt.Task.LastSyncAt != 1700000100 || rt.Task.NextSyncAt != 1700001900 ||
		rt.RemoteCursor != "delta-token-42" || rt.CursorUpdatedAt == 0 ||
		rt.LocalScanGen != 2 || rt.RemoteScanGen != 1 {
		t.Fatalf("unexpected TaskRuntimeState: %+v", rt)
	}

	// Missing task checks.
	if err := st.UpdateTaskStatus(ctx, "missing", "idle", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for UpdateTaskStatus, got %v", err)
	}
	if err := st.UpdateTaskCursor(ctx, "missing", "tok"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for UpdateTaskCursor, got %v", err)
	}
	if err := st.UpdateTaskSyncTimes(ctx, "missing", 1, 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for UpdateTaskSyncTimes, got %v", err)
	}
	if _, err := st.NextLocalScanGen(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for NextLocalScanGen, got %v", err)
	}
	if _, err := st.NextRemoteScanGen(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for NextRemoteScanGen, got %v", err)
	}

	// Populate baseline, local, and remote trees, then ResetTaskSyncState.
	if err := st.BatchUpdateBaseline(ctx, task.ID, []TreeBaselineRow{
		{RelPath: "docs/keep.txt", EntryType: "file", Size: 123, RemoteID: "r-keep", SyncedAt: 1700000000},
	}, nil); err != nil {
		t.Fatalf("BatchUpdateBaseline: %v", err)
	}
	if err := st.ReplaceLocalTree(ctx, task.ID, lGen2, []TreeLocalRow{
		{RelPath: "docs/keep.txt", EntryType: "file", Size: 123},
	}); err != nil {
		t.Fatalf("ReplaceLocalTree: %v", err)
	}
	if err := st.ReplaceRemoteTree(ctx, task.ID, rGen1, []TreeRemoteRow{
		{RelPath: "docs/keep.txt", EntryType: "file", RemoteID: "r-keep", Size: 123},
	}); err != nil {
		t.Fatalf("ReplaceRemoteTree: %v", err)
	}

	if err := st.ResetTaskSyncState(ctx, task.ID); err != nil {
		t.Fatalf("ResetTaskSyncState: %v", err)
	}
	if err := st.ResetTaskSyncState(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for ResetTaskSyncState missing, got %v", err)
	}

	rtAfter, err := st.GetTaskRuntime(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskRuntime after reset: %v", err)
	}
	if rtAfter.RemoteCursor != "" || rtAfter.CursorUpdatedAt != 0 {
		t.Fatalf("expected cleared cursor after reset, got cursor=%q updated=%d", rtAfter.RemoteCursor, rtAfter.CursorUpdatedAt)
	}
	locAfter, err := st.LoadLocalTree(ctx, task.ID)
	if err != nil || len(locAfter) != 0 {
		t.Fatalf("expected empty tree_local after reset, got len=%d err=%v", len(locAfter), err)
	}
	remAfter, err := st.LoadRemoteTree(ctx, task.ID)
	if err != nil || len(remAfter) != 0 {
		t.Fatalf("expected empty tree_remote after reset, got len=%d err=%v", len(remAfter), err)
	}
	baseAfter, err := st.LoadBaseline(ctx, task.ID)
	if err != nil || len(baseAfter) != 1 || baseAfter["docs/keep.txt"].RemoteID != "r-keep" {
		t.Fatalf("expected tree_baseline preserved after reset, got %+v err=%v", baseAfter, err)
	}
}

func TestThreeTreesReplacePruneAndDelta(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-tree", "task-tree")

	// 1. Baseline batch upsert/delete including high-bit uint64 inode roundtrip.
	highIno := uint64(1)<<63 | 0x12345678
	if err := st.BatchUpdateBaseline(ctx, task.ID, []TreeBaselineRow{
		{
			RelPath:         "a.txt",
			EntryType:       "file",
			Size:            100,
			LocalModTimeNs:  1000,
			LocalDev:        42,
			LocalIno:        highIno,
			LocalHashAlgo:   "sha1",
			LocalHash:       "deadbeef",
			RemoteID:        "rid-a",
			RemoteSize:      148,
			RemoteModTimeNs: 2000,
			RemoteHashAlgo:  "md5",
			RemoteHash:      "cafebabe",
			RemoteETag:      "etag-1",
			SyncedAt:        1700000010,
		},
		{
			RelPath:   "sub/b.txt",
			EntryType: "file",
			Size:      200,
			RemoteID:  "rid-b",
		},
	}, nil); err != nil {
		t.Fatalf("BatchUpdateBaseline insert: %v", err)
	}

	base, err := st.LoadBaseline(ctx, task.ID)
	if err != nil || len(base) != 2 {
		t.Fatalf("LoadBaseline: len=%d err=%v", len(base), err)
	}
	if base["a.txt"].LocalIno != highIno || base["a.txt"].ParentPath != "" || base["a.txt"].RemoteSize != 148 {
		t.Fatalf("unexpected baseline a.txt: %+v", base["a.txt"])
	}
	if base["sub/b.txt"].ParentPath != "sub" || base["sub/b.txt"].SyncedAt == 0 {
		t.Fatalf("unexpected baseline sub/b.txt: %+v", base["sub/b.txt"])
	}

	// Update a.txt and delete sub/b.txt in one batch.
	if err := st.BatchUpdateBaseline(ctx, task.ID, []TreeBaselineRow{
		{RelPath: "a.txt", EntryType: "file", Size: 150, RemoteID: "rid-a-v2", SyncedAt: 1700000020},
	}, []string{"sub/b.txt"}); err != nil {
		t.Fatalf("BatchUpdateBaseline update+delete: %v", err)
	}
	base, err = st.LoadBaseline(ctx, task.ID)
	if err != nil || len(base) != 1 || base["a.txt"].Size != 150 || base["a.txt"].RemoteID != "rid-a-v2" {
		t.Fatalf("unexpected baseline after update+delete: %+v err=%v", base, err)
	}

	// 2. ReplaceLocalTree generation pruning.
	gen1, err := st.NextLocalScanGen(ctx, task.ID)
	if err != nil {
		t.Fatalf("NextLocalScanGen: %v", err)
	}
	if err := st.ReplaceLocalTree(ctx, task.ID, gen1, []TreeLocalRow{
		{RelPath: "a.txt", EntryType: "file", Size: 10, ModTimeNs: 100, Dev: 7, Ino: 101, SnapshotID: "snap-a", Dirty: true},
		{RelPath: "stale.txt", EntryType: "file", Size: 20, ModTimeNs: 200, Dev: 7, Ino: 102},
	}); err != nil {
		t.Fatalf("ReplaceLocalTree gen1: %v", err)
	}
	loc1, err := st.LoadLocalTree(ctx, task.ID)
	if err != nil || len(loc1) != 2 || !loc1["a.txt"].Dirty || loc1["a.txt"].ScanGen != gen1 || loc1["a.txt"].SnapshotID != "snap-a" {
		t.Fatalf("unexpected LoadLocalTree gen1: %+v err=%v", loc1, err)
	}

	gen2, err := st.NextLocalScanGen(ctx, task.ID)
	if err != nil {
		t.Fatalf("NextLocalScanGen gen2: %v", err)
	}
	if err := st.ReplaceLocalTree(ctx, task.ID, gen2, []TreeLocalRow{
		{RelPath: "a.txt", EntryType: "file", Size: 11, ModTimeNs: 101, Dev: 7, Ino: 101, SnapshotID: "snap-b", Dirty: false},
		{RelPath: "dir/new.txt", EntryType: "file", Size: 30, ModTimeNs: 300, Dev: 7, Ino: 103},
	}); err != nil {
		t.Fatalf("ReplaceLocalTree gen2: %v", err)
	}
	loc2, err := st.LoadLocalTree(ctx, task.ID)
	if err != nil || len(loc2) != 2 {
		t.Fatalf("expected stale.txt pruned leaving 2 rows, got %+v err=%v", loc2, err)
	}
	if _, exists := loc2["stale.txt"]; exists {
		t.Fatalf("stale.txt was not pruned by ReplaceLocalTree")
	}
	if loc2["a.txt"].Size != 11 || loc2["a.txt"].Dirty || loc2["a.txt"].ScanGen != gen2 ||
		loc2["a.txt"].SnapshotID != "snap-b" || loc2["dir/new.txt"].ParentPath != "dir" {
		t.Fatalf("unexpected loc2 rows: %+v", loc2)
	}

	// Empty ReplaceLocalTree clears all entries.
	gen3, _ := st.NextLocalScanGen(ctx, task.ID)
	if err := st.ReplaceLocalTree(ctx, task.ID, gen3, nil); err != nil {
		t.Fatalf("ReplaceLocalTree empty: %v", err)
	}
	if loc3, err := st.LoadLocalTree(ctx, task.ID); err != nil || len(loc3) != 0 {
		t.Fatalf("expected 0 local rows after empty replace, got %d err=%v", len(loc3), err)
	}

	// 3. ReplaceRemoteTree generation pruning + ApplyRemoteDelta.
	rGen1, _ := st.NextRemoteScanGen(ctx, task.ID)
	if err := st.ReplaceRemoteTree(ctx, task.ID, rGen1, []TreeRemoteRow{
		{RelPath: "keep.txt", EntryType: "file", RemoteID: "r1", RemoteParentID: "root", Size: 50, ETag: "e1"},
		{RelPath: "gone.txt", EntryType: "file", RemoteID: "r2", RemoteParentID: "root", Size: 60, ETag: "e2"},
		{RelPath: "old.txt", EntryType: "file", RemoteID: "r3", RemoteParentID: "root", Size: 70, ETag: "e3"},
	}); err != nil {
		t.Fatalf("ReplaceRemoteTree rGen1: %v", err)
	}

	rGen2, _ := st.NextRemoteScanGen(ctx, task.ID)
	if err := st.ReplaceRemoteTree(ctx, task.ID, rGen2, []TreeRemoteRow{
		{RelPath: "keep.txt", EntryType: "file", RemoteID: "r1", RemoteParentID: "root", Size: 50, ETag: "e1"},
		{RelPath: "old.txt", EntryType: "file", RemoteID: "r3", RemoteParentID: "root", Size: 70, ETag: "e3"},
	}); err != nil {
		t.Fatalf("ReplaceRemoteTree rGen2: %v", err)
	}
	rem2, err := st.LoadRemoteTree(ctx, task.ID)
	if err != nil || len(rem2) != 2 {
		t.Fatalf("expected gone.txt pruned, got %+v err=%v", rem2, err)
	}
	if _, exists := rem2["gone.txt"]; exists {
		t.Fatalf("gone.txt was not pruned by ReplaceRemoteTree")
	}

	// ApplyRemoteDelta updates old.txt, adds sub/delta.txt, deletes nothing from keep.txt, and deletes old.txt?
	// Let's keep keep.txt untouched (still rGen2), delete old.txt, and upsert sub/delta.txt + keep2.txt at rGen3.
	rGen3, _ := st.NextRemoteScanGen(ctx, task.ID)
	if err := st.ApplyRemoteDelta(ctx, task.ID, rGen3, []TreeRemoteRow{
		{RelPath: "sub/delta.txt", EntryType: "file", RemoteID: "r4", RemoteParentID: "p-sub", Size: 99, HashAlgo: "sha1", Hash: "abc", ETag: "e4"},
	}, []string{"old.txt"}); err != nil {
		t.Fatalf("ApplyRemoteDelta: %v", err)
	}
	rem3, err := st.LoadRemoteTree(ctx, task.ID)
	if err != nil || len(rem3) != 2 {
		t.Fatalf("unexpected tree_remote after delta: %+v err=%v", rem3, err)
	}
	if _, exists := rem3["old.txt"]; exists {
		t.Fatalf("old.txt should have been deleted by ApplyRemoteDelta")
	}
	if rem3["keep.txt"].ScanGen != rGen2 || rem3["sub/delta.txt"].ScanGen != rGen3 || rem3["sub/delta.txt"].ParentPath != "sub" {
		t.Fatalf("unexpected remote rows after delta: %+v", rem3)
	}
}

func TestSyncRunsActionsAndAtomicCommit(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-run", "task-run")

	run1 := SyncRun{
		ID:          "run-001",
		TaskID:      task.ID,
		TriggerType: "manual",
		Status:      "running",
		StartedAt:   1700001000,
	}
	if err := st.CreateSyncRun(ctx, run1); err != nil {
		t.Fatalf("CreateSyncRun run1: %v", err)
	}
	run2 := SyncRun{
		ID:          "run-002",
		TaskID:      task.ID,
		TriggerType: "delta",
		Status:      "running",
		StartedAt:   1700002000,
	}
	if err := st.CreateSyncRun(ctx, run2); err != nil {
		t.Fatalf("CreateSyncRun run2: %v", err)
	}

	run2.Status = "success"
	run2.FilesScanned = 42
	run2.UploadedCnt = 3
	run2.DownloadedCnt = 2
	run2.MovedCnt = 1
	run2.DeletedCnt = 1
	run2.ConflictCnt = 1
	run2.BytesUp = 4096
	run2.BytesDown = 2048
	run2.FinishedAt = 1700002010
	if err := st.UpdateSyncRun(ctx, run2); err != nil {
		t.Fatalf("UpdateSyncRun: %v", err)
	}
	if err := st.UpdateSyncRun(ctx, SyncRun{ID: "missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for UpdateSyncRun missing, got %v", err)
	}

	runs, err := st.ListSyncRuns(ctx, task.ID, 10)
	if err != nil || len(runs) != 2 {
		t.Fatalf("ListSyncRuns: len=%d err=%v", len(runs), err)
	}
	if runs[0].ID != "run-002" || runs[0].UploadedCnt != 3 || runs[0].BytesUp != 4096 || runs[1].ID != "run-001" {
		t.Fatalf("unexpected ListSyncRuns order/values: %+v", runs)
	}

	// Insert actions out of phase order and verify ListPendingSyncActions sorts by phase ASC, id ASC.
	ids, err := st.InsertSyncActions(ctx, run1.ID, task.ID, []SyncActionRow{
		{Phase: 40, ActionType: "delete_remote", RelPath: "obsolete.txt", EntryType: "file"},
		{Phase: 10, ActionType: "mkdir_remote", RelPath: "docs", EntryType: "dir"},
		{Phase: 30, ActionType: "upload", RelPath: "docs/a.txt", EntryType: "file", Size: 512},
		{Phase: 20, ActionType: "move_remote", RelPath: "old.txt", TargetPath: "docs/moved.txt", EntryType: "file", Size: 64},
	})
	if err != nil || len(ids) != 4 {
		t.Fatalf("InsertSyncActions: ids=%v err=%v", ids, err)
	}

	pending, err := st.ListPendingSyncActions(ctx, run1.ID)
	if err != nil || len(pending) != 4 {
		t.Fatalf("ListPendingSyncActions: len=%d err=%v", len(pending), err)
	}
	wantOrder := []string{"mkdir_remote", "move_remote", "upload", "delete_remote"}
	for i, want := range wantOrder {
		if pending[i].ActionType != want {
			t.Fatalf("pending[%d]: got %q, want %q", i, pending[i].ActionType, want)
		}
	}

	// Seed baseline entries for move and delete tests.
	if err := st.BatchUpdateBaseline(ctx, task.ID, []TreeBaselineRow{
		{RelPath: "old.txt", EntryType: "file", Size: 64, RemoteID: "r-old", SyncedAt: 1700000000},
		{RelPath: "obsolete.txt", EntryType: "file", Size: 32, RemoteID: "r-obs", SyncedAt: 1700000000},
	}, nil); err != nil {
		t.Fatalf("seed baseline: %v", err)
	}

	// Test UpdateSyncActionState: failed increments retry_count.
	uploadID := ids[2]
	if err := st.UpdateSyncActionState(ctx, uploadID, "failed", "transient 503"); err != nil {
		t.Fatalf("UpdateSyncActionState failed: %v", err)
	}
	if err := st.UpdateSyncActionState(ctx, uploadID, "pending", ""); err != nil {
		t.Fatalf("UpdateSyncActionState re-queue: %v", err)
	}
	if err := st.UpdateSyncActionState(ctx, 999999, "done", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing action, got %v", err)
	}
	pendingAfterRetry, err := st.ListPendingSyncActions(ctx, run1.ID)
	if err != nil {
		t.Fatalf("ListPendingSyncActions after retry: %v", err)
	}
	for _, a := range pendingAfterRetry {
		if a.ID == uploadID && a.RetryCount != 1 {
			t.Fatalf("expected upload action retry_count=1, got %d", a.RetryCount)
		}
	}

	// 1. Atomic CommitActionResult for upload (action -> done, baseline upsert, transfer_log inserted).
	if err := st.CommitActionResult(ctx, task.ID, uploadID,
		&TreeBaselineRow{
			RelPath:        "docs/a.txt",
			EntryType:      "file",
			Size:           512,
			LocalModTimeNs: 5555,
			RemoteID:       "r-a",
			RemoteSize:     512,
			SyncedAt:       1700001050,
		},
		"",
		TransferLog{
			RunID:      run1.ID,
			ActionType: "upload",
			RelPath:    "docs/a.txt",
			Bytes:      512,
			DurationMs: 88,
			Status:     "success",
		},
	); err != nil {
		t.Fatalf("CommitActionResult upload: %v", err)
	}

	// 2. Atomic CommitActionResult for move (delete old baseline + upsert new baseline).
	moveID := ids[3]
	if err := st.CommitActionResult(ctx, task.ID, moveID,
		&TreeBaselineRow{
			RelPath:   "docs/moved.txt",
			EntryType: "file",
			Size:      64,
			RemoteID:  "r-old",
			SyncedAt:  1700001060,
		},
		"old.txt",
		TransferLog{
			RunID:      run1.ID,
			ActionType: "move_remote",
			RelPath:    "old.txt",
			TargetPath: "docs/moved.txt",
			DurationMs: 12,
			Status:     "success",
		},
	); err != nil {
		t.Fatalf("CommitActionResult move: %v", err)
	}

	// 3. Atomic CommitActionResult for delete (delete baseline only).
	delID := ids[0]
	if err := st.CommitActionResult(ctx, task.ID, delID,
		nil,
		"obsolete.txt",
		TransferLog{
			RunID:      run1.ID,
			ActionType: "delete_remote",
			RelPath:    "obsolete.txt",
			DurationMs: 9,
			Status:     "success",
		},
	); err != nil {
		t.Fatalf("CommitActionResult delete: %v", err)
	}

	// 4. Atomicity rollback check: invalid actionID must NOT mutate tree_baseline or transfer_logs.
	if err := st.CommitActionResult(ctx, task.ID, 888888,
		&TreeBaselineRow{RelPath: "should-not-exist.txt", EntryType: "file", Size: 1},
		"docs/a.txt",
		TransferLog{RunID: run1.ID, ActionType: "upload", RelPath: "should-not-exist.txt", Status: "success"},
	); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing actionID in CommitActionResult, got %v", err)
	}

	// Verify final baseline, pending actions, and transfer logs.
	base, err := st.LoadBaseline(ctx, task.ID)
	if err != nil {
		t.Fatalf("LoadBaseline: %v", err)
	}
	if len(base) != 2 {
		t.Fatalf("expected 2 baseline rows (docs/a.txt, docs/moved.txt), got %+v", base)
	}
	if _, ok := base["docs/a.txt"]; !ok {
		t.Fatalf("docs/a.txt missing from baseline")
	}
	if _, ok := base["docs/moved.txt"]; !ok {
		t.Fatalf("docs/moved.txt missing from baseline")
	}
	if _, ok := base["should-not-exist.txt"]; ok {
		t.Fatalf("rolled-back baseline entry unexpectedly persisted")
	}

	remaining, err := st.ListPendingSyncActions(ctx, run1.ID)
	if err != nil || len(remaining) != 1 || remaining[0].ActionType != "mkdir_remote" {
		t.Fatalf("expected only mkdir_remote pending, got %+v err=%v", remaining, err)
	}

	logs, err := st.ListTransferLogs(ctx, task.ID, "", 20)
	if err != nil || len(logs) != 3 {
		t.Fatalf("expected 3 transfer logs (excluding rolled-back), got len=%d err=%v", len(logs), err)
	}
}

func TestConflictsAndTransferLogs(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-conf", "task-conf")

	if _, err := st.GetConflict(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing conflict, got %v", err)
	}

	c := ConflictRecord{
		ID:                "conf-1",
		TaskID:            task.ID,
		RunID:             "run-1",
		RelPath:           "notes/todo.md",
		ConflictType:      "modify_modify",
		ResolutionApplied: "keep_both_rename_local",
		ConflictCopyPath:  "notes/todo (conflict 2026-11-27).md",
		LocalMetaJSON:     `{"size":120}`,
		RemoteMetaJSON:    `{"size":140}`,
	}
	if err := st.InsertConflict(ctx, c); err != nil {
		t.Fatalf("InsertConflict: %v", err)
	}

	got, err := st.GetConflict(ctx, "conf-1")
	if err != nil {
		t.Fatalf("GetConflict: %v", err)
	}
	if got.Status != "open" || got.ResolvedAt != 0 || got.ConflictCopyPath != c.ConflictCopyPath || got.CreatedAt == 0 {
		t.Fatalf("unexpected GetConflict: %+v", got)
	}

	stats, err := st.Stats(ctx)
	if err != nil || stats.OpenConflicts != 1 {
		t.Fatalf("expected 1 open conflict in stats, got %+v err=%v", stats, err)
	}

	if err := st.ResolveConflict(ctx, "conf-1", "resolved"); err != nil {
		t.Fatalf("ResolveConflict: %v", err)
	}
	if err := st.ResolveConflict(ctx, "missing", "resolved"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for ResolveConflict missing, got %v", err)
	}

	resolved, err := st.GetConflict(ctx, "conf-1")
	if err != nil {
		t.Fatalf("GetConflict after resolve: %v", err)
	}
	if resolved.Status != "resolved" || resolved.ResolvedAt == 0 {
		t.Fatalf("unexpected conflict after resolve: %+v", resolved)
	}

	statsAfter, err := st.Stats(ctx)
	if err != nil || statsAfter.OpenConflicts != 0 {
		t.Fatalf("expected 0 open conflicts after resolve, got %+v err=%v", statsAfter, err)
	}

	// Standalone InsertTransferLog + ListTransferLogs filter check.
	if err := st.InsertTransferLog(ctx, TransferLog{
		TaskID:     task.ID,
		RunID:      "run-1",
		ActionType: "download",
		RelPath:    "notes/todo.md",
		Bytes:      140,
		DurationMs: 25,
		Status:     "failed",
		ErrorMsg:   "checksum mismatch",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		t.Fatalf("InsertTransferLog: %v", err)
	}

	failedLogs, err := st.ListTransferLogs(ctx, task.ID, "failed", 10)
	if err != nil || len(failedLogs) != 1 || failedLogs[0].ErrorMsg != "checksum mismatch" {
		t.Fatalf("unexpected ListTransferLogs(failed): %+v err=%v", failedLogs, err)
	}
}

func TestConcurrentScanGenAndTreeReads(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-conc", "task-conc")

	const workers = 6
	const iters = 15
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				if _, err := st.NextLocalScanGen(ctx, task.ID); err != nil {
					t.Errorf("NextLocalScanGen: %v", err)
				}
				if _, err := st.LoadLocalTree(ctx, task.ID); err != nil {
					t.Errorf("LoadLocalTree: %v", err)
				}
				if _, err := st.GetTaskRuntime(ctx, task.ID); err != nil {
					t.Errorf("GetTaskRuntime: %v", err)
				}
			}
		}()
	}
	wg.Wait()

	rt, err := st.GetTaskRuntime(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskRuntime: %v", err)
	}
	if rt.LocalScanGen != workers*iters {
		t.Fatalf("expected LocalScanGen=%d, got %d", workers*iters, rt.LocalScanGen)
	}
}

func TestRecordConflictDeduplicationAndAutoResolveSkipped(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-dedup", "task-dedup")

	// Seed two legacy duplicate open skipped rows for the same path.
	for i, id := range []string{"dup-old-1", "dup-old-2"} {
		if err := st.InsertConflict(ctx, ConflictRecord{
			ID:                id,
			TaskID:            task.ID,
			RunID:             fmt.Sprintf("run-%d", i+1),
			RelPath:           "Blued.apk",
			ConflictType:      "create_create",
			ResolutionApplied: "skipped",
			LocalMetaJSON:     `{"size":100}`,
			RemoteMetaJSON:    `{"size":100}`,
			Status:            "open",
			CreatedAt:         int64(1000 + i),
		}); err != nil {
			t.Fatalf("InsertConflict %s: %v", id, err)
		}
	}

	// Also seed a keep_both conflict on the same path and a skipped conflict on another path.
	if err := st.InsertConflict(ctx, ConflictRecord{
		ID:                "keep-both-1",
		TaskID:            task.ID,
		RunID:             "run-kb",
		RelPath:           "Blued.apk",
		ConflictType:      "modify_modify",
		ResolutionApplied: "keep_both_rename_local",
		ConflictCopyPath:  "Blued.conflict-20261127-120000.apk",
		Status:            "open",
		CreatedAt:         1005,
	}); err != nil {
		t.Fatalf("InsertConflict keep-both: %v", err)
	}
	if err := st.InsertConflict(ctx, ConflictRecord{
		ID:                "other-skip-1",
		TaskID:            task.ID,
		RunID:             "run-other",
		RelPath:           "other.bin",
		ConflictType:      "create_create",
		ResolutionApplied: "skipped",
		Status:            "open",
		CreatedAt:         1006,
	}); err != nil {
		t.Fatalf("InsertConflict other: %v", err)
	}

	// Recording the same skipped conflict again must update in place and prune duplicates.
	inserted, err := st.RecordConflict(ctx, ConflictRecord{
		ID:                "dup-new-3",
		TaskID:            task.ID,
		RunID:             "run-3",
		RelPath:           "Blued.apk",
		ConflictType:      "create_create",
		ResolutionApplied: "skipped",
		LocalMetaJSON:     `{"size":100,"hash":"abc"}`,
		RemoteMetaJSON:    `{"size":100,"hash":"def"}`,
		CreatedAt:         2000,
	})
	if err != nil {
		t.Fatalf("RecordConflict dedup: %v", err)
	}
	if inserted {
		t.Fatalf("expected inserted=false when deduplicating existing open skipped conflict")
	}

	openList, err := st.ListConflicts(ctx, "open", task.ID, 50)
	if err != nil {
		t.Fatalf("ListConflicts: %v", err)
	}
	if len(openList) != 3 {
		t.Fatalf("expected 3 open conflicts after deduplication (1 Blued skipped + 1 Blued keep_both + 1 other skipped), got %d: %+v", len(openList), openList)
	}
	var updatedSkipped ConflictRecord
	for _, item := range openList {
		if item.RelPath == "Blued.apk" && item.ResolutionApplied == "skipped" {
			updatedSkipped = item
		}
	}
	if updatedSkipped.ID != "dup-old-2" || updatedSkipped.RunID != "run-3" || updatedSkipped.LocalMetaJSON != `{"size":100,"hash":"abc"}` {
		t.Fatalf("expected newest open skipped row updated in place, got %+v", updatedSkipped)
	}

	// Auto-resolving converged path "Blued.apk" must close ONLY its open skipped conflict.
	affected, err := st.ResolveOpenSkippedConflicts(ctx, task.ID, []string{"Blued.apk"})
	if err != nil {
		t.Fatalf("ResolveOpenSkippedConflicts: %v", err)
	}
	if affected != 1 {
		t.Fatalf("expected 1 resolved skipped conflict, got %d", affected)
	}

	openAfter, err := st.ListConflicts(ctx, "open", task.ID, 50)
	if err != nil {
		t.Fatalf("ListConflicts after resolve: %v", err)
	}
	if len(openAfter) != 2 {
		t.Fatalf("expected 2 remaining open conflicts (keep-both-1 and other-skip-1), got %d: %+v", len(openAfter), openAfter)
	}
	gotResolved, err := st.GetConflict(ctx, "dup-old-2")
	if err != nil || gotResolved.Status != "resolved" || gotResolved.ResolvedAt == 0 {
		t.Fatalf("expected dup-old-2 resolved, got %+v err=%v", gotResolved, err)
	}
}

func TestRecordConflictsBatchAndAcknowledgeAll(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task1 := seedRemoteAndTask(t, st, cipher, "rem-batch-1", "task-batch-1")
	_, task2 := seedRemoteAndTask(t, st, cipher, "rem-batch-2", "task-batch-2")

	// Seed an existing open skipped conflict on task1 for a.jpg.
	if err := st.InsertConflict(ctx, ConflictRecord{
		ID: "existing-a", TaskID: task1.ID, RunID: "run-0", RelPath: "a.jpg",
		ConflictType: "create_create", ResolutionApplied: "skipped", Status: "open", CreatedAt: 1000,
	}); err != nil {
		t.Fatalf("seed existing-a: %v", err)
	}

	// Batch record: a.jpg (duplicate of existing), b.jpg (new), b.jpg (in-batch dup), c.jpg (new on task2).
	inserted, firstIdx, err := st.RecordConflicts(ctx, []ConflictRecord{
		{ID: "new-a", TaskID: task1.ID, RunID: "run-1", RelPath: "a.jpg", ConflictType: "create_create", ResolutionApplied: "skipped", CreatedAt: 2000},
		{ID: "new-b1", TaskID: task1.ID, RunID: "run-1", RelPath: "b.jpg", ConflictType: "create_create", ResolutionApplied: "skipped", CreatedAt: 2001},
		{ID: "new-b2", TaskID: task1.ID, RunID: "run-1", RelPath: "b.jpg", ConflictType: "create_create", ResolutionApplied: "skipped", CreatedAt: 2002},
		{ID: "new-c", TaskID: task2.ID, RunID: "run-2", RelPath: "c.jpg", ConflictType: "modify_modify", ResolutionApplied: "keep_both_rename_local", ConflictCopyPath: "c.conflict.jpg", CreatedAt: 2003},
	})
	if err != nil {
		t.Fatalf("RecordConflicts: %v", err)
	}
	if inserted != 2 || firstIdx != 1 {
		t.Fatalf("RecordConflicts returned inserted=%d firstIdx=%d, want 2 and 1", inserted, firstIdx)
	}

	// Repeat batch with same skipped conflicts on task1 must report 0 newly inserted.
	inserted2, firstIdx2, err := st.RecordConflicts(ctx, []ConflictRecord{
		{ID: "rep-a", TaskID: task1.ID, RunID: "run-3", RelPath: "a.jpg", ConflictType: "create_create", ResolutionApplied: "skipped", CreatedAt: 3000},
		{ID: "rep-b", TaskID: task1.ID, RunID: "run-3", RelPath: "b.jpg", ConflictType: "create_create", ResolutionApplied: "skipped", CreatedAt: 3001},
	})
	if err != nil {
		t.Fatalf("RecordConflicts repeat: %v", err)
	}
	if inserted2 != 0 || firstIdx2 != -1 {
		t.Fatalf("repeat RecordConflicts returned inserted=%d firstIdx=%d, want 0 and -1", inserted2, firstIdx2)
	}

	byRemote, err := st.OpenConflictsByRemote(ctx)
	if err != nil {
		t.Fatalf("OpenConflictsByRemote: %v", err)
	}
	if byRemote["rem-batch-1"] != 2 || byRemote["rem-batch-2"] != 1 {
		t.Fatalf("unexpected OpenConflictsByRemote: %+v", byRemote)
	}

	// Acknowledge only rem-batch-1.
	acked, err := st.AcknowledgeAllConflicts(ctx, "rem-batch-1", "")
	if err != nil {
		t.Fatalf("AcknowledgeAllConflicts(rem-batch-1): %v", err)
	}
	if acked != 2 {
		t.Fatalf("acked = %d, want 2", acked)
	}
	byRemoteAfter, err := st.OpenConflictsByRemote(ctx)
	if err != nil {
		t.Fatalf("OpenConflictsByRemote after ack: %v", err)
	}
	if byRemoteAfter["rem-batch-1"] != 0 || byRemoteAfter["rem-batch-2"] != 1 {
		t.Fatalf("unexpected OpenConflictsByRemote after ack: %+v", byRemoteAfter)
	}
}

func TestApplyLocalDeltaAndLastFullScanAtPersistence(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-loc-delta", "task-loc-delta")

	gen1, err := st.NextLocalScanGen(ctx, task.ID)
	if err != nil {
		t.Fatalf("NextLocalScanGen gen1: %v", err)
	}
	if err := st.ReplaceLocalTree(ctx, task.ID, gen1, []TreeLocalRow{
		{RelPath: "keep.txt", EntryType: "file", Size: 10, ModTimeNs: 100, Dev: 1, Ino: 10},
		{RelPath: "stale.txt", EntryType: "file", Size: 20, ModTimeNs: 200, Dev: 1, Ino: 20},
	}); err != nil {
		t.Fatalf("ReplaceLocalTree: %v", err)
	}

	gen2, err := st.NextLocalScanGen(ctx, task.ID)
	if err != nil {
		t.Fatalf("NextLocalScanGen gen2: %v", err)
	}
	if err := st.ApplyLocalDelta(ctx, task.ID, gen2, []TreeLocalRow{
		{RelPath: "sub/new.txt", EntryType: "file", Size: 55, ModTimeNs: 300, Dev: 1, Ino: 30, HashAlgo: "md5", Hash: "deadbeef"},
	}, []string{"stale.txt"}); err != nil {
		t.Fatalf("ApplyLocalDelta: %v", err)
	}

	loaded, err := st.LoadLocalTree(ctx, task.ID)
	if err != nil || len(loaded) != 2 {
		t.Fatalf("LoadLocalTree after delta: len=%d err=%v rows=%+v", len(loaded), err, loaded)
	}
	if _, exists := loaded["stale.txt"]; exists {
		t.Fatalf("stale.txt should have been deleted by ApplyLocalDelta")
	}
	if loaded["keep.txt"].ScanGen != gen1 || loaded["sub/new.txt"].ScanGen != gen2 || loaded["sub/new.txt"].ParentPath != "sub" {
		t.Fatalf("unexpected local rows after ApplyLocalDelta: %+v", loaded)
	}

	// Verify last_full_scan_at persists across GetTaskRuntime and resets on ResetTaskSyncState.
	const fullTS int64 = 1765000000
	if err := st.UpdateTaskLastFullScanAt(ctx, task.ID, fullTS); err != nil {
		t.Fatalf("UpdateTaskLastFullScanAt: %v", err)
	}
	rt, err := st.GetTaskRuntime(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskRuntime: %v", err)
	}
	if rt.LastFullScanAt != fullTS {
		t.Fatalf("LastFullScanAt = %d, want %d", rt.LastFullScanAt, fullTS)
	}

	if err := st.ResetTaskSyncState(ctx, task.ID); err != nil {
		t.Fatalf("ResetTaskSyncState: %v", err)
	}
	rtAfter, err := st.GetTaskRuntime(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskRuntime after reset: %v", err)
	}
	if rtAfter.LastFullScanAt != 0 {
		t.Fatalf("LastFullScanAt after reset = %d, want 0", rtAfter.LastFullScanAt)
	}
}
