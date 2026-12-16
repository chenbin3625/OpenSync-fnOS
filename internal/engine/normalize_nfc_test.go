package engine

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestScanAndExecuteNormalizeNFCBoundary(t *testing.T) {
	ctx := context.Background()
	localDir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)

	nfdDir := "dir_e\u0301"
	nfcDir := "dir_\u00e9"
	nfdFile := "cafe\u0301.txt"
	nfcFile := "caf\u00e9.txt"
	localNFDOnly := "local_u\u0308mlaut.txt"
	localNFCOnly := "local_\u00fcmlaut.txt"
	remoteNFDOnly := "remote_re\u0301sume\u0301.txt"
	remoteNFCOnly := "remote_r\u00e9sum\u00e9.txt"

	// Local has NFC dir/file matching remote NFD dir/file, plus a new local NFD file.
	if err := os.MkdirAll(filepath.Join(localDir, nfcDir), 0o755); err != nil {
		t.Fatal(err)
	}
	sharedContent := []byte("shared-coffee")
	if err := os.WriteFile(filepath.Join(localDir, nfcDir, nfcFile), sharedContent, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(filepath.Join(localDir, nfcDir, nfcFile), now, now)

	localUploadData := []byte("from-macos-nfd")
	if err := os.WriteFile(filepath.Join(localDir, localNFDOnly), localUploadData, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(filepath.Join(localDir, localNFDOnly), now, now)

	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
	})
	backend.seedFile(nfdDir+"/"+nfdFile, sharedContent, now)
	remoteDownloadData := []byte("from-remote-nfd")
	backend.seedFile(remoteNFDOnly, remoteDownloadData, now)

	store := newMockStateStore()
	task := TaskSpec{
		ID:             "task-nfc",
		RemoteID:       "rem-nfc",
		LocalPath:      localDir,
		RemotePath:     "/sync",
		Mode:           ModeBidirectional,
		ConflictPolicy: ConflictKeepBothRenameLocal,
		DeletePolicy:   DeletePropagate,
		NormalizeNFC:   true,
		Enabled:        true,
	}
	store.addTask(task)

	root, err := openLocalRoot(localDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Pass 1: Scan with NormalizeNFC=true, compute diff, and execute.
	localSnap, _, err := scanLocalRootWithNFC(ctx, root, nil, nil, provider.HashMD5, FileSizeFilter{}, true)
	if err != nil {
		t.Fatalf("scanLocalRootWithNFC: %v", err)
	}
	if _, ok := localSnap[localNFCOnly]; !ok {
		t.Fatalf("expected logical NFC key %q in localSnap", localNFCOnly)
	}
	if got := localSnap[localNFCOnly].RawRelPath; got != localNFDOnly {
		t.Fatalf("localSnap[%q].RawRelPath = %q, want %q", localNFCOnly, got, localNFDOnly)
	}

	remoteSnap, _, _, err := scanRemoteWithNFC(ctx, backend, nil, nil, "", false, nil, FileSizeFilter{}, true, true)
	if err != nil {
		t.Fatalf("scanRemoteWithNFC: %v", err)
	}
	sharedLogical := nfcDir + "/" + nfcFile
	sharedRaw := nfdDir + "/" + nfdFile
	if got := remoteSnap[sharedLogical].RawRelPath; got != sharedRaw {
		t.Fatalf("remoteSnap[%q].RawRelPath = %q, want %q", sharedLogical, got, sharedRaw)
	}

	caps := ProviderCapsFromBackend(backend.Capabilities(), false)
	if err := populateCrossSideLocalHashes(ctx, root, nil, nil, localSnap, remoteSnap, caps, &LocalScanReport{}); err != nil {
		t.Fatalf("populateCrossSideLocalHashes: %v", err)
	}

	diff1 := ComputeDiff(nil, localSnap, remoteSnap, DiffOptions{
		Mode:           ModeBidirectional,
		ConflictPolicy: ConflictKeepBothRenameLocal,
		DeletePolicy:   DeletePropagate,
		Caps:           caps,
		Now:            now,
	})
	if len(diff1.Conflicts) != 0 {
		t.Fatalf("expected 0 conflicts, got %+v", diff1.Conflicts)
	}
	// Shared NFC/NFD file must converge without transferring!
	for _, a := range diff1.Actions {
		if a.RelPath == sharedLogical {
			t.Fatalf("unexpected action for matching NFC/NFD file: %+v", a)
		}
	}

	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	if authExpired, err := exec.Execute(ctx, task, &RunRecord{ID: "run-1", TaskID: task.ID}, backend, diff1, localSnap, remoteSnap, nil); err != nil || authExpired {
		t.Fatalf("execute pass 1 failed: auth=%v err=%v", authExpired, err)
	}

	// Remote upload must write NFC name, and local download must write NFC name.
	if got, ok := backend.readFile(localNFCOnly); !ok || string(got) != string(localUploadData) {
		t.Fatalf("expected uploaded NFC file %q on remote, ok=%v data=%q", localNFCOnly, ok, got)
	}
	if got, err := os.ReadFile(filepath.Join(localDir, remoteNFCOnly)); err != nil || string(got) != string(remoteDownloadData) {
		t.Fatalf("expected downloaded NFC file %q locally, err=%v data=%q", remoteNFCOnly, err, got)
	}

	// Pass 2: Modify local shared NFC file -> must overwrite existing remote NFD path (not create a duplicate!).
	updatedShared := []byte("updated-coffee-content")
	later := now.Add(5 * time.Second)
	if err := os.WriteFile(filepath.Join(localDir, nfcDir, nfcFile), updatedShared, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(filepath.Join(localDir, nfcDir, nfcFile), later, later)

	base2, _ := store.LoadBaseline(ctx, task.ID)
	localSnap2, _, err := scanLocalRootWithNFC(ctx, root, nil, base2, provider.HashMD5, FileSizeFilter{}, true)
	if err != nil {
		t.Fatal(err)
	}
	remoteSnap2, _, _, err := scanRemoteWithNFC(ctx, backend, nil, nil, "", false, base2, FileSizeFilter{}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	diff2 := ComputeDiff(base2, localSnap2, remoteSnap2, DiffOptions{
		Mode:           ModeBidirectional,
		ConflictPolicy: ConflictKeepBothRenameLocal,
		DeletePolicy:   DeletePropagate,
		Caps:           caps,
		Now:            later,
	})
	if authExpired, err := exec.Execute(ctx, task, &RunRecord{ID: "run-2", TaskID: task.ID}, backend, diff2, localSnap2, remoteSnap2, base2); err != nil || authExpired {
		t.Fatalf("execute pass 2 failed: auth=%v err=%v", authExpired, err)
	}
	if got, ok := backend.readFile(sharedRaw); !ok || string(got) != string(updatedShared) {
		t.Fatalf("expected existing remote NFD file %q updated, ok=%v data=%q", sharedRaw, ok, got)
	}
	if _, dup := backend.readFile(sharedLogical); dup {
		t.Fatalf("did not expect duplicate remote NFC file %q when remote NFD path %q already existed", sharedLogical, sharedRaw)
	}

	// Pass 3: Delete local shared file -> must delete actual remote NFD path!
	if err := os.Remove(filepath.Join(localDir, nfcDir, nfcFile)); err != nil {
		t.Fatal(err)
	}
	base3, _ := store.LoadBaseline(ctx, task.ID)
	localSnap3, _, err := scanLocalRootWithNFC(ctx, root, nil, base3, provider.HashMD5, FileSizeFilter{}, true)
	if err != nil {
		t.Fatal(err)
	}
	remoteSnap3, _, _, err := scanRemoteWithNFC(ctx, backend, nil, nil, "", false, base3, FileSizeFilter{}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	diff3 := ComputeDiff(base3, localSnap3, remoteSnap3, DiffOptions{
		Mode:           ModeBidirectional,
		ConflictPolicy: ConflictKeepBothRenameLocal,
		DeletePolicy:   DeletePropagate,
		Caps:           caps,
		Now:            later.Add(time.Second),
	})
	if authExpired, err := exec.Execute(ctx, task, &RunRecord{ID: "run-3", TaskID: task.ID}, backend, diff3, localSnap3, remoteSnap3, base3); err != nil || authExpired {
		t.Fatalf("execute pass 3 failed: auth=%v err=%v", authExpired, err)
	}
	if _, stillExists := backend.readFile(sharedRaw); stillExists {
		t.Fatalf("expected remote NFD file %q to be deleted", sharedRaw)
	}
}

func TestScanNormalizeNFCRejectsCollision(t *testing.T) {
	ctx := context.Background()
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "cafe\u0301.txt"), []byte("nfd"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "caf\u00e9.txt"), []byte("nfc"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := openLocalRoot(localDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if _, _, err := scanLocalRootWithNFC(ctx, root, nil, nil, provider.HashMD5, FileSizeFilter{}, true); err == nil || !strings.Contains(err.Error(), "NFC") {
		t.Fatalf("expected local NFC collision error, got %v", err)
	}

	backend := newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5})
	now := time.Now().UTC()
	backend.seedFile("cafe\u0301.txt", []byte("nfd"), now)
	backend.seedFile("caf\u00e9.txt", []byte("nfc"), now)
	_, _, _, issues, err := scanRemoteWithNFCAndIssues(ctx, backend, nil, nil, "", false, nil, FileSizeFilter{}, true, true, true)
	if err != nil {
		t.Fatalf("remote NFC collision must be quarantined, got error: %v", err)
	}
	if len(issues) != 1 || issues[0].Kind != PathIssueNFCConflict {
		t.Fatalf("expected one NFC quarantine issue, got %+v", issues)
	}
	if len(issues[0].AffectedPaths) != 2 {
		t.Fatalf("expected both colliding paths in issue, got %+v", issues[0].AffectedPaths)
	}
	if !strings.Contains(issues[0].Reason, "NFC") || issues[0].Suggestion == "" {
		t.Fatalf("expected reason and suggestion, got %+v", issues[0])
	}
}

func TestDeltaChangesNormalizeNFC(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	existing := map[string]RemoteEntry{
		"dir_\u00e9": {
			RelPath:    "dir_\u00e9",
			RawRelPath: "dir_e\u0301",
			EntryType:  EntryDir,
			RemoteID:   "dir-1",
		},
		"dir_\u00e9/caf\u00e9.txt": {
			RelPath:        "dir_\u00e9/caf\u00e9.txt",
			RawRelPath:     "dir_e\u0301/cafe\u0301.txt",
			EntryType:      EntryFile,
			RemoteID:       "file-1",
			RemoteParentID: "dir-1",
			Size:           3,
		},
	}
	changes := []provider.DeltaChange{
		{
			RemoteID:  "file-2",
			ParentID:  "dir-1",
			Name:      "re\u0301sume\u0301.txt",
			EntryType: "file",
			Size:      5,
			ModTime:   now,
		},
	}
	merged, needFull := applyDeltaChanges(existing, changes, nil, FileSizeFilter{}, true)
	if needFull {
		t.Fatalf("expected incremental delta merge, got needFull=true")
	}
	entry, ok := merged["dir_\u00e9/r\u00e9sum\u00e9.txt"]
	if !ok {
		t.Fatalf("expected NFC key in merged map, got %+v", merged)
	}
	if entry.RawRelPath != "dir_e\u0301/re\u0301sume\u0301.txt" {
		t.Fatalf("merged RawRelPath = %q, want %q", entry.RawRelPath, "dir_e\u0301/re\u0301sume\u0301.txt")
	}
}

func TestAuditNormalizeNFCMatch(t *testing.T) {
	ctx := context.Background()
	localDir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	content := []byte("audit-nfc-match")
	sum := md5.Sum(content)
	sumHex := hex.EncodeToString(sum[:])

	if err := os.WriteFile(filepath.Join(localDir, "caf\u00e9.txt"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(filepath.Join(localDir, "caf\u00e9.txt"), now, now)

	backend := newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5})
	backend.seedFile("cafe\u0301.txt", content, now)

	root, err := openLocalRoot(localDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	localAudit, err := scanLocalForAudit(ctx, root, nil, FileSizeFilter{}, provider.HashMD5, true, true, func() {})
	if err != nil {
		t.Fatal(err)
	}
	remoteAudit, err := scanRemoteForAudit(ctx, backend, backend.Capabilities(), nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	loc := localAudit["caf\u00e9.txt"]
	rem, ok := remoteAudit["caf\u00e9.txt"]
	if loc == nil || !ok {
		t.Fatalf("expected NFC keys on both audit maps, loc=%v remOk=%v", loc, ok)
	}
	if loc.Hash != sumHex || rem.Hash != sumHex {
		t.Fatalf("hash mismatch: loc=%q rem=%q want=%q", loc.Hash, rem.Hash, sumHex)
	}
	if rem.RawRelPath != "cafe\u0301.txt" {
		t.Fatalf("remoteAudit RawRelPath = %q, want %q", rem.RawRelPath, "cafe\u0301.txt")
	}
}

func TestSchedulerDispatchesHigherPriorityTaskFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := newMockStateStore()
	releaseFirst := make(chan struct{})
	started := make(chan string, 4)

	store.addTask(TaskSpec{ID: "t-first", RemoteID: "r1", Priority: "medium", LocalPath: t.TempDir(), RemotePath: "/first", Mode: ModeUploadOnly, Enabled: true})
	store.addTask(TaskSpec{ID: "t-low", RemoteID: "r1", Priority: "low", LocalPath: t.TempDir(), RemotePath: "/low", Mode: ModeUploadOnly, Enabled: true})
	store.addTask(TaskSpec{ID: "t-high", RemoteID: "r1", Priority: "high", LocalPath: t.TempDir(), RemotePath: "/high", Mode: ModeUploadOnly, Enabled: true})

	opener := &schedTestOpener{openFn: func(ctx context.Context, _, path string) (provider.Backend, bool, error) {
		started <- path
		if path == "/first" {
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		return newMockBackend(provider.Capabilities{}), false, nil
	}}
	sched := NewScheduler(store, opener, nil)
	defer sched.Stop()
	if err := sched.UpdateSyncFolderLimit(1, func() error { return nil }); err != nil {
		t.Fatal(err)
	}

	if err := sched.RunNow(ctx, "t-first", TriggerManual); err != nil {
		t.Fatal(err)
	}
	if got := <-started; got != "/first" {
		t.Fatalf("first started = %s, want /first", got)
	}
	if err := sched.RunNow(ctx, "t-low", TriggerManual); err != nil {
		t.Fatal(err)
	}
	if err := sched.RunNow(ctx, "t-high", TriggerManual); err != nil {
		t.Fatal(err)
	}
	close(releaseFirst)

	second := <-started
	third := <-started
	if second != "/high" || third != "/low" {
		t.Fatalf("dispatch order after /first = [%s, %s], want [/high, /low]", second, third)
	}
}
