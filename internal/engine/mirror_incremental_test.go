package engine

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func setupIncrementalMirror(t *testing.T, mode SyncMode) (*Scheduler, *mockStateStore, *mockBackend, string) {
	t.Helper()
	localRoot := t.TempDir()
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{
		SupportsDelta: true, HasFileID: true, PreferredHash: provider.HashMD5,
		SupportsSetModTime: true,
	})
	store.addTask(TaskSpec{
		ID: "m-inc", RemoteID: "remote", LocalPath: localRoot, RemotePath: "/mirror",
		Mode: mode, WatchEnabled: true, Enabled: true, IgnoreRules: []string{"*.tmp"},
	})
	s := NewScheduler(store, backend, &mockEventSink{}, WithTickInterval(time.Hour))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s, store, backend, localRoot
}

func TestMirrorIncrementalLocalDirtyAndRemoteDelta(t *testing.T) {
	s, store, backend, root := setupIncrementalMirror(t, ModeMirrorUpload)
	defer s.Stop()
	ctx := t.Context()

	writeLocalFile(t, root, "keep.txt", "v1")
	// Ignored target file present on remote before mirror starts; must never be deleted.
	backend.seedFile("keep.tmp", []byte("keep-me"), time.Now())
	backend.seedFile("orphan.txt", []byte("orphan"), time.Now())

	var deltaCalls atomic.Int32
	var pendingDelta []provider.DeltaChange
	backend.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
		deltaCalls.Add(1)
		if cursor == "" {
			return nil, "init-cursor", false, nil
		}
		ch := pendingDelta
		pendingDelta = nil
		return ch, cursor + "-next", false, nil
	}

	// First run: full scan establishes trees and a delta cursor. Remote orphan triggers deletion approval.
	runAndWait(t, s, "m-inc")
	planID := s.DeletePlanID("m-inc")
	if planID != "" {
		approveMirrorPlan(t, s, "m-inc", planID)
	}
	if run := store.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("initial mirror run = %+v", run)
	}
	spec, err := store.GetTaskSpec(ctx, "m-inc")
	if err != nil || spec.RemoteCursor == "" {
		t.Fatalf("expected remote cursor persisted after initial full scan, spec=%+v err=%v", spec, err)
	}
	tr := s.tasks["m-inc"]
	s.mu.Lock()
	tr.localWatchSynced = true
	_, tr.localWatchEpoch = s.watcher.TaskWatchState("m-inc")
	s.mu.Unlock()

	// Simulate remote-side drift via Delta: a new file "extra" appears in cloud root.
	// Mirror upload must delete "extra" from remote, using DeltaList (incremental),
	// and a changed local file must be uploaded.
	writeLocalFile(t, root, "keep.txt", "v2")
	writeLocalFile(t, root, "newdir/newfile.txt", "new-content")
	backend.seedFile("extra.txt", []byte("extra"), time.Now())

	// Fetch real RemoteID / ParentID from backend for delta change entry.
	backend.mu.Lock()
	var extraChange provider.DeltaChange
	for _, n := range backend.nodes {
		if n.relPath == "extra.txt" {
			extraChange = provider.DeltaChange{
				RemoteID: n.remoteID, Name: "extra.txt", RelPath: "extra.txt",
				EntryType: string(EntryFile), Size: 5, ModTime: n.modTime, Hash: md5HexString([]byte("extra")), HashAlgo: provider.HashMD5,
			}
		}
	}
	backend.mu.Unlock()
	pendingDelta = []provider.DeltaChange{extraChange}

	// Inject local dirty paths via watcher's dirty tracking (simulating fsnotify events).
	s.watcher.markDirty("m-inc", filepath.Join(root, "keep.txt"), "keep.txt", false, false)
	s.watcher.markDirty("m-inc", filepath.Join(root, "newdir", "newfile.txt"), "newdir/newfile.txt", false, false)

	prevCursor := spec.RemoteCursor
	if err := s.RunNow(ctx, "m-inc", TriggerWatch); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, "m-inc")
	last := store.lastRun()
	planID = s.DeletePlanID("m-inc")
	if last.Status == RunStatusCircuitOpen && planID != "" {
		approveMirrorPlan(t, s, "m-inc", planID)
		last = store.lastRun()
	}
	if last.Status != RunStatusSuccess {
		t.Fatalf("incremental watch mirror run failed: %+v (cursor was %s)", last, prevCursor)
	}
	if last.LocalScanType != LocalScanIncremental {
		t.Fatalf("expected incremental local scan, got %s (%s)", last.LocalScanType, last.LocalScanReason)
	}
	if data, ok := backend.readFile("extra.txt"); ok {
		t.Fatalf("remote extra file not cleaned by incremental mirror: %q", data)
	}
	if data, _ := backend.readFile("keep.txt"); string(data) != "v2" {
		t.Fatalf("local dirty edit not uploaded: %q", data)
	}
	if data, _ := backend.readFile("newdir/newfile.txt"); string(data) != "new-content" {
		t.Fatalf("new nested file not uploaded: %q", data)
	}
	if data, ok := backend.readFile("keep.tmp"); !ok || string(data) != "keep-me" {
		t.Fatalf("ignored remote file must be preserved, got %q %v", data, ok)
	}

	// Zero-change TriggerDelta run must hit the fast path (incremental, no BFS).
	beforeDelta := deltaCalls.Load()
	if err := s.RunNow(ctx, "m-inc", TriggerDelta); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, "m-inc")
	last = store.lastRun()
	if last.Status != RunStatusSuccess || last.LocalScanReason != "远端增量与本地监听均无变更，快速跳过" {
		t.Fatalf("expected delta fast-path skip, got %+v", last)
	}
	if deltaCalls.Load() != beforeDelta+1 {
		t.Fatalf("expected exactly 1 delta probe call, got %d", deltaCalls.Load()-beforeDelta)
	}
}

func TestMirrorIncrementalCursorExpiryAndPeriodicFallback(t *testing.T) {
	s, store, backend, root := setupIncrementalMirror(t, ModeMirrorUpload)
	defer s.Stop()
	ctx := t.Context()

	writeLocalFile(t, root, "a.txt", "alpha")
	backend.seedFile("a.txt", []byte("alpha"), time.Now())
	backend.seedFile("stale.txt", []byte("stale"), time.Now())

	backend.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
		if cursor == "" {
			return nil, "seed-cursor", false, nil
		}
		if cursor == "bad-cursor" {
			return nil, "", true, provider.ErrCursorExpired
		}
		return nil, "next-" + cursor, false, nil
	}

	runAndWait(t, s, "m-inc")
	if planID := s.DeletePlanID("m-inc"); planID != "" {
		approveMirrorPlan(t, s, "m-inc", planID)
	}
	spec, _ := store.GetTaskSpec(ctx, "m-inc")
	if spec.RemoteCursor == "" {
		t.Fatal("expected initial cursor")
	}

	// Expire cursor: next delta run must recover via full BFS and restore sync.
	backend.seedFile("orphan2.txt", []byte("orphan2"), time.Now())
	s.mu.Lock()
	tr := s.tasks["m-inc"]
	tr.spec.RemoteCursor = "bad-cursor"
	spec = tr.spec
	_, epoch := s.watcher.TaskWatchState("m-inc")
	tr.localWatchSynced = true
	tr.localWatchEpoch = epoch
	s.mu.Unlock()
	if err := store.UpdateTaskCursor(ctx, "m-inc", "bad-cursor"); err != nil {
		t.Fatal(err)
	}

	if err := s.RunNow(ctx, "m-inc", TriggerDelta); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, "m-inc")
	if run := store.lastRun(); run.Status == RunStatusCircuitOpen {
		if planID := s.DeletePlanID("m-inc"); planID != "" {
			approveMirrorPlan(t, s, "m-inc", planID)
		}
	}
	if run := store.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("cursor-expiry recovery run = %+v", run)
	}
	spec, _ = store.GetTaskSpec(ctx, "m-inc")
	if spec.RemoteCursor == "" || spec.RemoteCursor == "bad-cursor" {
		t.Fatalf("expected fresh cursor after expiry fallback, got %q", spec.RemoteCursor)
	}
}

func TestMergeMirrorRemoteDeltaPreservesIgnored(t *testing.T) {
	ignore := buildTaskIgnoreMatcher([]string{"*.tmp"})
	existing := map[string]RemoteEntry{
		"keep.txt":  {RelPath: "keep.txt", EntryType: EntryFile, RemoteID: "id1", Size: 3, Hash: "abc", HashAlgo: "md5"},
		"keep.tmp":  {RelPath: "keep.tmp", EntryType: EntryFile, RemoteID: "id2", Size: 4, Skipped: true},
		".DS_Store": {RelPath: ".DS_Store", EntryType: EntryFile, RemoteID: "id3", Size: 10, Skipped: true},
	}
	changes := []provider.DeltaChange{
		{RemoteID: "id1", Name: "keep.txt", RelPath: "keep.txt", EntryType: string(EntryFile), Size: 5, Hash: "def", HashAlgo: "md5"},
	}
	merged, needFull := mergeMirrorRemoteDelta(existing, changes, ignore, FileSizeFilter{}, false)
	if needFull {
		t.Fatal("unexpected full rescan for plain tracked file delta")
	}
	if e, ok := merged["keep.txt"]; !ok || e.Size != 5 || e.Skipped {
		t.Fatalf("tracked keep.txt not updated from delta: %+v (present=%v)", e, ok)
	}
	if e, ok := merged["keep.tmp"]; !ok || !e.Skipped {
		t.Fatalf("ignored target missing after delta merge: %+v", merged)
	}
	if e, ok := merged[".DS_Store"]; !ok || !e.Skipped {
		t.Fatalf("ignored reserved file missing after delta merge: %+v", merged)
	}
	if len(merged) != 3 {
		t.Fatalf("unexpected merged entry count: %+v", merged)
	}
}

func TestMergeMirrorRemoteDeltaIgnoredSubtreeParentIDs(t *testing.T) {
	ignore := buildTaskIgnoreMatcher([]string{"cache/"})
	existing := map[string]RemoteEntry{
		"cache":         {RelPath: "cache", EntryType: EntryDir, RemoteID: "cacheDir", RemoteParentID: "rootDir", Skipped: true},
		"cache/old.bin": {RelPath: "cache/old.bin", EntryType: EntryFile, RemoteID: "oldID", RemoteParentID: "cacheDir", Skipped: true},
		"keep.txt":      {RelPath: "keep.txt", EntryType: EntryFile, RemoteID: "keepID", RemoteParentID: "rootDir"},
	}
	changes := []provider.DeltaChange{
		// GDrive-style delta below an ignored folder: only ParentID+Name is provided.
		{RemoteID: "newID", ParentID: "cacheDir", Name: "new.bin", EntryType: string(EntryFile), Size: 5, ModTime: time.Unix(1700000000, 0)},
		// Deleting the last cached ignored child must remove it instead of leaving a stale entry.
		{RemoteID: "oldID", Deleted: true},
	}
	merged, needFull := mergeMirrorRemoteDelta(existing, changes, ignore, FileSizeFilter{}, false)
	if needFull {
		t.Fatal("ignored subtree delta resolvable via parent IDs must not force full BFS")
	}
	if e, ok := merged["cache/new.bin"]; !ok || !e.Skipped {
		t.Fatalf("new ignored child must be tracked with Skipped=true: %+v (present=%v)", e, ok)
	}
	if _, ok := merged["cache/old.bin"]; ok {
		t.Fatal("deleted cached ignored entry must be removed from merged mirror tree")
	}
	if e, ok := merged["cache"]; !ok || !e.Skipped {
		t.Fatalf("ignored directory cache entry lost: %+v (present=%v)", e, ok)
	}
	if _, ok := merged["keep.txt"]; !ok {
		t.Fatal("tracked entry lost during ignored subtree merge")
	}
}

func TestMergeMirrorRemoteDeltaIgnoredDirMoveNeedsFullScan(t *testing.T) {
	ignore := buildTaskIgnoreMatcher([]string{"cache/"})
	existing := map[string]RemoteEntry{
		"cache":         {RelPath: "cache", EntryType: EntryDir, RemoteID: "cacheDir", RemoteParentID: "rootDir", Skipped: true},
		"cache/old.bin": {RelPath: "cache/old.bin", EntryType: EntryFile, RemoteID: "oldID", RemoteParentID: "cacheDir", Skipped: true},
	}
	changes := []provider.DeltaChange{
		{RemoteID: "cacheDir", ParentID: "rootDir", Name: "moved-cache", EntryType: string(EntryDir)},
	}
	if _, needFull := mergeMirrorRemoteDelta(existing, changes, ignore, FileSizeFilter{}, false); !needFull {
		t.Fatal("moving an ignored directory with untracked descendants must force a full rescan")
	}
}

func TestMergeMirrorRemoteDeltaIgnoredFileChangeDoesNotFullScan(t *testing.T) {
	ignore := buildTaskIgnoreMatcher([]string{"*.tmp"})
	existing := map[string]RemoteEntry{
		"keep.txt": {RelPath: "keep.txt", EntryType: EntryFile, RemoteID: "id1", Size: 3},
		"note.tmp": {RelPath: "note.tmp", EntryType: EntryFile, RemoteID: "id2", Size: 4, Skipped: true},
	}
	changes := []provider.DeltaChange{
		{RemoteID: "id2", Name: "note.tmp", EntryType: string(EntryFile), Size: 8, RelPath: "note.tmp"},
	}
	merged, needFull := mergeMirrorRemoteDelta(existing, changes, ignore, FileSizeFilter{}, false)
	if needFull {
		t.Fatal("ignored file delta change must not force full tree BFS")
	}
	if _, ok := merged["note.tmp"]; !ok {
		t.Fatalf("ignored entry dropped from cached mirror tree")
	}
}

func TestMirrorPairUnchangedSinceBaseline(t *testing.T) {
	now := time.Now().UnixNano()
	caps := ProviderCaps{}
	base := BaselineEntry{
		EntryType: EntryFile, Size: 10, LocalModTimeNs: now, LocalDev: 1, LocalIno: 2,
		RemoteSize: 10, RemoteModTimeNs: now, RemoteID: "r1", RemoteHash: "abc", RemoteETag: "etag1",
	}
	loc := LocalEntry{EntryType: EntryFile, Size: 10, ModTimeNs: now, Dev: 1, Ino: 2}
	rem := RemoteEntry{EntryType: EntryFile, Size: 10, ModTimeNs: now, RemoteID: "r1", Hash: "abc", ETag: "etag1"}
	if !mirrorPairUnchangedSinceBaseline(base, true, loc, rem, caps) {
		t.Fatal("expected unchanged pair to match baseline")
	}
	loc.ModTimeNs++
	if mirrorPairUnchangedSinceBaseline(base, true, loc, rem, caps) {
		t.Fatal("local mtime change must invalidate baseline shortcut")
	}
	loc.ModTimeNs--
	rem.ETag = "etag2"
	if mirrorPairUnchangedSinceBaseline(base, true, loc, rem, caps) {
		t.Fatal("remote etag change must invalidate baseline shortcut")
	}
}

func TestMirrorPairUnchangedTransformedAndUnreliableHash(t *testing.T) {
	now := time.Now().UnixNano()
	base := BaselineEntry{
		EntryType: EntryFile, Size: 10, LocalModTimeNs: now, LocalDev: 1, LocalIno: 2,
		RemoteSize: 14, RemoteModTimeNs: now, RemoteID: "r1", RemoteHash: "cipher-hash", RemoteETag: "etag1",
	}
	loc := LocalEntry{EntryType: EntryFile, Size: 10, ModTimeNs: now, Dev: 1, Ino: 2}
	rem := RemoteEntry{EntryType: EntryFile, Size: 14, ModTimeNs: now, RemoteID: "r1", Hash: "cipher-hash", ETag: "etag1"}
	for _, caps := range []ProviderCaps{
		{CryptEnabled: true},
		{CompressionEnabled: true},
		{CryptEnabled: true, CompressionEnabled: true},
	} {
		if !mirrorPairUnchangedSinceBaseline(base, true, loc, rem, caps) {
			t.Fatalf("transformed pair %+v should match baseline using per-side sizes", caps)
		}
		changedRemote := rem
		changedRemote.Size = 15
		if mirrorPairUnchangedSinceBaseline(base, true, loc, changedRemote, caps) {
			t.Fatalf("transformed pair %+v remote size change must invalidate baseline shortcut", caps)
		}
		changedLocal := loc
		changedLocal.Size = 11
		if mirrorPairUnchangedSinceBaseline(base, true, changedLocal, rem, caps) {
			t.Fatalf("transformed pair %+v local size change must invalidate baseline shortcut", caps)
		}
	}

	unreliableBase := BaselineEntry{
		EntryType: EntryFile, Size: 10, LocalModTimeNs: now, LocalDev: 1, LocalIno: 2,
		RemoteSize: 10, RemoteModTimeNs: now, RemoteID: "r1", RemoteHash: "hash1", RemoteETag: "etag1",
	}
	unreliableRem := RemoteEntry{EntryType: EntryFile, Size: 10, ModTimeNs: now, RemoteID: "r1", Hash: "hash1", ETag: "etag1"}
	unreliable := ProviderCaps{RemoteHashUnreliable: true}
	if !mirrorPairUnchangedSinceBaseline(unreliableBase, true, loc, unreliableRem, unreliable) {
		t.Fatal("unreliable hash provider with matching baseline/current hashes should skip verification")
	}
	missingCurrent := unreliableRem
	missingCurrent.Hash = ""
	if mirrorPairUnchangedSinceBaseline(unreliableBase, true, loc, missingCurrent, unreliable) {
		t.Fatal("unreliable hash provider must not skip verification without a current remote hash")
	}
	missingBase := unreliableBase
	missingBase.RemoteHash = ""
	if mirrorPairUnchangedSinceBaseline(missingBase, true, loc, unreliableRem, unreliable) {
		t.Fatal("unreliable hash provider must not skip verification without a baseline hash")
	}

	plainBase := unreliableBase
	plainBase.RemoteHash = ""
	plainRem := unreliableRem
	plainRem.Hash = ""
	if !mirrorPairUnchangedSinceBaseline(plainBase, true, loc, plainRem, ProviderCaps{}) {
		t.Fatal("normal provider without hashes should use metadata baseline")
	}
}

func TestVerifyMirrorFilesScopedTransformedHonorsSkipUnchanged(t *testing.T) {
	dir := t.TempDir()
	writeLocalFile(t, dir, "secret.txt", "plaintext")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	backend := newMockBackend(provider.Capabilities{HasFileID: true})
	caps := ProviderCaps{CryptEnabled: true}
	now := time.Now().UnixNano()
	local := map[string]LocalEntry{
		"secret.txt": {RelPath: "secret.txt", EntryType: EntryFile, Size: 9, ModTimeNs: now},
	}
	remote := map[string]RemoteEntry{
		"secret.txt": {RelPath: "secret.txt", EntryType: EntryFile, Size: 32, ModTimeNs: now},
	}

	verified, err := verifyMirrorFilesScoped(context.Background(), root, backend, nil, local, remote, caps, nil, nil,
		func(string, LocalEntry, RemoteEntry) bool { return true })
	if err != nil {
		t.Fatalf("verify transformed pair with skipUnchanged: %v", err)
	}
	if !verified["secret.txt"] {
		t.Fatal("transformed pair skipped by baseline must be marked verified")
	}

	if _, err := verifyMirrorFilesScoped(context.Background(), root, backend, nil, local, remote, caps, nil, nil,
		func(string, LocalEntry, RemoteEntry) bool { return false }); err == nil {
		t.Fatal("expected remote content verification when baseline shortcut does not apply")
	}
}
