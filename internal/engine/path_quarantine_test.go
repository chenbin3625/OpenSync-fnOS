package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// TestRemoteNFCConflictQuarantinesWithoutDeleting drives a full sync where the
// remote contains two files whose names collide after NFC normalization.
func TestRemoteNFCConflictQuarantinesWithoutDeleting(t *testing.T) {
	localRoot := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	nfdName := "café.txt"
	nfcName := "café.txt"
	nfdContent := []byte("nfd-remote-content")
	nfcContent := []byte("nfc-remote-content")
	okContent := []byte("unrelated-content")

	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		PreferredHash:      provider.HashMD5,
	})
	backend.seedFile(nfdName, nfdContent, now)
	backend.seedFile(nfcName, nfcContent, now)
	backend.seedFile("ok.txt", okContent, now)

	store := newMockStateStore()
	taskID := "task-nfc-quarantine"
	store.addTask(TaskSpec{
		ID:                  taskID,
		RemoteID:            "rem-nfc-quarantine",
		LocalPath:           localRoot,
		RemotePath:          "/sync",
		Mode:                ModeBidirectional,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		NormalizeNFC:        true,
		MassDeleteThreshold: 0.9,
		Enabled:             true,
	})
	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()

	runAndWait(t, sched, taskID)
	run := store.lastRun()
	if run.Status != RunStatusPartial {
		t.Fatalf("run status = %q, want partial (err=%q)", run.Status, run.ErrorSummary)
	}
	if run.DeletedCnt != 0 {
		t.Fatalf("DeletedCnt = %d, want 0", run.DeletedCnt)
	}

	// The unrelated file must still sync.
	if got, err := os.ReadFile(filepath.Join(localRoot, "ok.txt")); err != nil || string(got) != string(okContent) {
		t.Fatalf("unrelated remote file was not downloaded: err=%v data=%q", err, got)
	}
	// Neither colliding file may be materialized locally (they would overwrite
	// each other), and neither remote file may be touched.
	for _, name := range []string{nfdName, nfcName} {
		if _, err := os.Stat(filepath.Join(localRoot, name)); err == nil {
			t.Fatalf("colliding remote file %q must not be downloaded", name)
		}
	}

	quarantined := make(map[string]string)
	for _, c := range store.conflicts {
		if c.ConflictType != ConflictTypePathQuarantine {
			continue
		}
		quarantined[c.RelPath] = c.Reason
		if c.Reason == "" || c.Suggestion == "" {
			t.Fatalf("quarantine conflict missing reason/suggestion: %+v", c)
		}
	}
	for _, name := range []string{nfdName, nfcName} {
		if _, ok := quarantined[name]; !ok {
			t.Fatalf("problem list missing quarantined path %q: %+v", name, store.conflicts)
		}
	}
	if len(quarantined) != 2 {
		t.Fatalf("quarantine problem list = %+v, want exactly the two colliding paths", quarantined)
	}

	if got, ok := backend.readFile(nfdName); !ok || string(got) != string(nfdContent) {
		t.Fatalf("remote file %q was deleted or overwritten: ok=%v data=%q", nfdName, ok, got)
	}
	if got, ok := backend.readFile(nfcName); !ok || string(got) != string(nfcContent) {
		t.Fatalf("remote file %q was deleted or overwritten: ok=%v data=%q", nfcName, ok, got)
	}

	// Renaming one side must let the next pass resume normal syncing.
	moveRemoteNode(t, backend, nfcName, "renamed.txt")
	runAndWait(t, sched, taskID)
	run2 := store.lastRun()
	if run2.Status != RunStatusSuccess {
		t.Fatalf("run after rename status = %q, want success (err=%q)", run2.Status, run2.ErrorSummary)
	}
	if run2.DeletedCnt != 0 {
		t.Fatalf("run after rename DeletedCnt = %d, want 0", run2.DeletedCnt)
	}
	// The remote NFD name is materialized locally under its normalised NFC name.
	for _, name := range []string{nfcName, "renamed.txt"} {
		if _, err := os.Stat(filepath.Join(localRoot, name)); err != nil {
			t.Fatalf("file %q was not synced after rename: %v", name, err)
		}
	}
	if got, ok := backend.readFile(nfdName); !ok || string(got) != string(nfdContent) {
		t.Fatalf("remote %q changed after recovery run: ok=%v data=%q", nfdName, ok, got)
	}
	if got, ok := backend.readFile("renamed.txt"); !ok || string(got) != string(nfcContent) {
		t.Fatalf("remote renamed.txt changed after recovery run: ok=%v data=%q", ok, got)
	}
}

// TestRemoteDuplicatePathQuarantines checks that a provider listing the same
// path twice is isolated instead of aborting the scan.
func TestRemoteDuplicatePathQuarantines(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile("dup.txt", []byte("dup"), now)
	backend.seedFile("ok.txt", []byte("ok"), now)
	backend.extraListItems[""] = []provider.RemoteEntry{
		{RelPath: "dup.txt", Name: "dup.txt", Size: 3, ModTime: now},
	}

	snap, issues, err := scanRemoteFullBFS(ctx, backend, backend.Capabilities(), nil, false, nil, FileSizeFilter{}, false, nil, false, false, true)
	if err != nil {
		t.Fatalf("duplicate remote path must be quarantined, got error: %v", err)
	}
	if _, ok := snap["ok.txt"]; !ok {
		t.Fatal("unrelated file missing from snapshot")
	}
	if _, ok := snap["dup.txt"]; ok {
		t.Fatal("ambiguous duplicate path leaked into snapshot")
	}
	if len(issues) != 1 || issues[0].Kind != PathIssueDuplicatePath || issues[0].RelPath != "dup.txt" {
		t.Fatalf("expected duplicate-path issue, got %+v", issues)
	}
}

// TestRemoteUnresolvedSwapQuarantinesDirectory proves an ambiguous swap keeps
// every baseline path in its directory out of the diff, so no deletion or
// overwrite is planned, while unrelated paths keep syncing.
func TestRemoteUnresolvedSwapQuarantinesDirectory(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "dir/keep.txt", "keep-local")
	writeLocalFile(t, localRoot, "other.txt", "other-local")

	now := time.Now().UTC()
	backend := newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5})
	swap := "dir/" + swapTempPrefix + "quark.ambiguous"
	backend.seedFile(swap, []byte("unknown-backup"), now)

	store := newMockStateStore()
	taskID := "task-swap-quarantine"
	store.addTask(TaskSpec{
		ID:                  taskID,
		RemoteID:            "rem-swap-quarantine",
		LocalPath:           localRoot,
		RemotePath:          "/sync",
		Mode:                ModeBidirectional,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		MassDeleteThreshold: 0.9,
		Enabled:             true,
	})
	// An incomplete baseline: the directory's only tracked file no longer
	// exists remotely and its FID does not match the swap.
	store.baselines[taskID] = map[string]BaselineEntry{
		"dir/keep.txt": {
			RelPath:   "dir/keep.txt",
			EntryType: EntryFile,
			RemoteID:  "missing-fid",
		},
	}
	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()

	runAndWait(t, sched, taskID)
	run := store.lastRun()
	if run.Status != RunStatusPartial {
		t.Fatalf("run status = %q, want partial (err=%q)", run.Status, run.ErrorSummary)
	}
	if run.DeletedCnt != 0 {
		t.Fatalf("DeletedCnt = %d, want 0", run.DeletedCnt)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "dir", "keep.txt")); err != nil {
		t.Fatalf("quarantined local file was deleted: %v", err)
	}
	if _, ok := backend.readFile(swap); !ok {
		t.Fatal("ambiguous swap was deleted")
	}
	if got, ok := backend.readFile("other.txt"); !ok || string(got) != "other-local" {
		t.Fatalf("unrelated file was not uploaded: ok=%v data=%q", ok, got)
	}
	found := false
	for _, c := range store.conflicts {
		if c.ConflictType == ConflictTypePathQuarantine && c.Reason != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected quarantine problem record, got %+v", store.conflicts)
	}
}
