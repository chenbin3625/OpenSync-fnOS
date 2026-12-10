package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func waitIdle(t *testing.T, sched *Scheduler, taskID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sched.WaitTaskIdle(ctx, taskID); err != nil {
		t.Fatal(err)
	}
}

func newTestWatcher(t *testing.T, root string) *LocalWatcher {
	t.Helper()
	w, err := NewLocalWatcher(func(string) {}, nil, WatcherConfig{DebounceWindow: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if err := w.AddTask("task", root, nil); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestWatcherMergesOverflowByDirectory(t *testing.T) {
	root := t.TempDir()
	w := newTestWatcher(t, root)
	w.SetThresholds(WatchThresholds{DirtyPathLimit: 16, DirtyDirLimit: 8})

	for d := 0; d < 5; d++ {
		for f := 0; f < 400; f++ {
			rel := fmt.Sprintf("dir%d/f%04d.txt", d, f)
			w.markTaskDirty("task", filepath.Join(root, rel), rel, true)
		}
	}
	w.markDirty("task", filepath.Join(root, "dir2/sub"), "dir2/sub", true, false)

	snap := w.TakeDirty("task")
	if snap.Overflow || len(snap.Paths) != 0 {
		t.Fatalf("expected merged directories, got overflow=%v paths=%d", snap.Overflow, len(snap.Paths))
	}
	want := []DirtyDir{{"dir0", false}, {"dir1", false}, {"dir2", false}, {"dir2/sub", true}, {"dir3", false}, {"dir4", false}}
	if fmt.Sprint(snap.Dirs) != fmt.Sprint(want) {
		t.Fatalf("dirs = %v, want %v", snap.Dirs, want)
	}
	if !strings.Contains(snap.Reason, "2001") || !strings.Contains(snap.Reason, "6 个目录") {
		t.Fatalf("reason does not describe the merge: %q", snap.Reason)
	}
	if !w.TakeDirty("task").Empty() {
		t.Fatal("TakeDirty did not drain the state")
	}
}

func TestWatcherOverflowsBeyondDirectoryLimit(t *testing.T) {
	root := t.TempDir()
	w := newTestWatcher(t, root)
	w.SetThresholds(WatchThresholds{DirtyPathLimit: 16, DirtyDirLimit: 3})
	for d := 0; d < 20; d++ {
		rel := fmt.Sprintf("dir%d/a.txt", d)
		w.markTaskDirty("task", filepath.Join(root, rel), rel, true)
	}
	snap := w.TakeDirty("task")
	if !snap.Overflow || len(snap.Dirs) != 0 || !strings.Contains(snap.Reason, "3") {
		t.Fatalf("expected overflow beyond dir limit, got %+v", snap)
	}

	// Below the path limit the exact paths are kept.
	w.markTaskDirty("task", filepath.Join(root, "x/a.txt"), "x/a.txt", true)
	snap = w.TakeDirty("task")
	if snap.Overflow || len(snap.Paths) != 1 || snap.Paths[0] != "x/a.txt" {
		t.Fatalf("expected one exact path, got %+v", snap)
	}
}

func TestWatcherRootDirectoryEventForcesFullScan(t *testing.T) {
	root := t.TempDir()
	w := newTestWatcher(t, root)
	w.SetThresholds(WatchThresholds{DirtyPathLimit: 16, DirtyDirLimit: 8})
	for i := 0; i < 16; i++ {
		rel := fmt.Sprintf("f%02d.txt", i)
		w.markTaskDirty("task", filepath.Join(root, rel), rel, true)
	}
	w.markDirty("task", root, "", true, false)
	if snap := w.TakeDirty("task"); !snap.Overflow {
		t.Fatalf("root directory change must force a full scan, got %+v", snap)
	}
}

func TestWatcherAutoThresholdsScaleWithTree(t *testing.T) {
	if got := AutoDirtyPathLimit(10); got != minAutoDirtyPathLimit {
		t.Fatalf("small tree path limit = %d", got)
	}
	if got := AutoDirtyPathLimit(500); got != 4000 {
		t.Fatalf("500 dirs path limit = %d, want 4000", got)
	}
	if got := AutoDirtyPathLimit(1 << 20); got != maxAutoDirtyPathLimit {
		t.Fatalf("huge tree path limit = %d", got)
	}
	if got := AutoDirtyDirLimit(10); got != minAutoDirtyDirLimit {
		t.Fatalf("small tree dir limit = %d", got)
	}
	if got := AutoDirtyDirLimit(400); got != 100 {
		t.Fatalf("400 dirs dir limit = %d, want 100", got)
	}
	if got := AutoDirtyDirLimit(1 << 20); got != maxAutoDirtyDirLimit {
		t.Fatalf("huge tree dir limit = %d", got)
	}

	root := t.TempDir()
	for i := 0; i < 99; i++ {
		if err := os.MkdirAll(filepath.Join(root, fmt.Sprintf("d%02d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w := newTestWatcher(t, root)
	for i := 0; i < 700; i++ {
		rel := fmt.Sprintf("d%02d/f%03d.txt", i%99, i)
		w.markTaskDirty("task", filepath.Join(root, rel), rel, false)
	}
	// 100 watched dirs => 800 exact paths, so 700 changes stay individually tracked.
	if snap := w.TakeDirty("task"); len(snap.Paths) != 700 || snap.PathLimit != 800 || snap.DirLimit != 25 {
		t.Fatalf("auto limits not applied: paths=%d pathLimit=%d dirLimit=%d", len(snap.Paths), snap.PathLimit, snap.DirLimit)
	}
}

func TestWatcherQuotaPercentAppliesAtRuntime(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 9; i++ {
		if err := os.MkdirAll(filepath.Join(root, fmt.Sprintf("d%d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w, err := NewLocalWatcher(nil, nil, WatcherConfig{DebounceWindow: time.Hour, MaxUserWatches: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.AddTask("task", root, nil); err != nil {
		t.Fatal(err)
	}
	if complete, _ := w.TaskWatchState("task"); complete {
		t.Fatal("80% of 10 watches cannot cover 10 directories")
	}
	w.SetThresholds(WatchThresholds{QuotaPercent: 100})
	if err := w.AddTask("task", root, nil); err != nil {
		t.Fatal(err)
	}
	if complete, _ := w.TaskWatchState("task"); !complete {
		t.Fatal("raising the quota to 100% should cover all 10 directories")
	}
}

func TestScanLocalDirtyDirsRefreshesOnlyListedDirectories(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	writeLocalFile(t, rootDir, "a/old.txt", "old")
	writeLocalFile(t, rootDir, "a/keep.txt", "keep")
	writeLocalFile(t, rootDir, "a/sub/deep.txt", "deep")
	writeLocalFile(t, rootDir, "b/x.txt", "x")
	writeLocalFile(t, rootDir, "other/untouched.txt", "u")
	root, err := openLocalRoot(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	cached, err := scanLocalRoot(ctx, root, nil, nil, provider.HashNone, FileSizeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	// Stale cache entries outside the dirty dirs must survive untouched.
	stale := cached["other/untouched.txt"]
	stale.Hash = "cached"
	cached["other/untouched.txt"] = stale
	deep := cached["a/sub/deep.txt"]
	deep.Hash = "cached-deep"
	cached["a/sub/deep.txt"] = deep

	if err := os.Remove(filepath.Join(rootDir, "a/old.txt")); err != nil {
		t.Fatal(err)
	}
	writeLocalFile(t, rootDir, "a/new.txt", "new")
	writeLocalFile(t, rootDir, "b/nested/n.txt", "n")
	writeLocalFile(t, rootDir, "other/unseen.txt", "not reported by the watcher")

	out, _, needFull, err := scanLocalDirtyDirsWithNFC(ctx, root, nil, nil, cached,
		[]DirtyDir{{RelPath: "a"}, {RelPath: "b/nested", Recursive: true}}, provider.HashNone, FileSizeFilter{}, false)
	if err != nil || needFull {
		t.Fatalf("err=%v needFull=%v", err, needFull)
	}
	if _, ok := out["a/old.txt"]; ok {
		t.Fatal("deleted a/old.txt still present")
	}
	for _, p := range []string{"a/new.txt", "a/keep.txt", "b/nested", "b/nested/n.txt"} {
		if _, ok := out[p]; !ok {
			t.Fatalf("%s missing", p)
		}
	}
	if out["a/sub/deep.txt"].Hash != "cached-deep" {
		t.Fatal("untouched subdirectory a/sub was rescanned instead of kept from cache")
	}
	if out["other/untouched.txt"].Hash != "cached" {
		t.Fatal("directory outside the dirty set was rescanned")
	}
	if _, ok := out["other/unseen.txt"]; ok {
		t.Fatal("directory outside the dirty set was listed")
	}

	if _, _, needFull, _ := scanLocalDirtyDirsWithNFC(ctx, root, nil, nil, cached,
		[]DirtyDir{{RelPath: "", Recursive: true}}, provider.HashNone, FileSizeFilter{}, false); !needFull {
		t.Fatal("recursive root must request a full scan")
	}
}

// Acceptance: 2000 new files spread over 5 directories are rescanned per directory,
// never with a full local walk, and the run records why.
func TestWatchBurstOf2000FilesScansOnlyFiveDirectories(t *testing.T) {
	root := t.TempDir()
	for d := 0; d < 5; d++ {
		writeLocalFile(t, root, fmt.Sprintf("batch%d/seed.txt", d), "seed")
	}
	for d := 0; d < 20; d++ {
		writeLocalFile(t, root, fmt.Sprintf("other%02d/keep.txt", d), "keep")
	}

	backend := &spyBackend{mockBackend: newMockBackend(provider.Capabilities{
		HasFileID: true, SupportsServerMove: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 8,
	})}
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: "burst", RemoteID: "rem", LocalPath: root, RemotePath: "/backup",
		Mode: ModeUploadOnly, ConflictPolicy: ConflictLocalWins, DeletePolicy: DeletePropagate,
		ScanIntervalSec: 3600, WatchEnabled: true, Enabled: true, Concurrency: 8,
	})
	sched := NewScheduler(store, backend, nil, WithTickInterval(time.Hour), WithWatcherConfig(WatcherConfig{
		DebounceWindow:  400 * time.Millisecond,
		StabilityWindow: 20 * time.Millisecond,
	}))
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()
	runAndWait(t, sched, "burst")
	if got := store.lastRun().LocalScanType; got != LocalScanFull {
		t.Fatalf("initial manual run scan type = %q, want full", got)
	}
	initialRuns := len(store.getRuns())
	otherLists := backend.listCount("other00")

	for f := 0; f < 400; f++ {
		for d := 0; d < 5; d++ {
			writeLocalFile(t, root, fmt.Sprintf("batch%d/f%04d.txt", d, f), "payload")
		}
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, ok := backend.readFile("batch4/f0399.txt"); ok {
			waitIdle(t, sched, "burst")
			if !sched.watcher.HasDirty("burst") {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("burst was not uploaded; runs=%+v", store.getRuns()[initialRuns:])
		}
		time.Sleep(50 * time.Millisecond)
	}

	runs := store.getRuns()[initialRuns:]
	if len(runs) == 0 {
		t.Fatal("no watch run recorded")
	}
	sawPartial := false
	for _, r := range runs {
		if r.TriggerType != TriggerWatch {
			continue
		}
		if r.LocalScanType == LocalScanFull {
			t.Fatalf("watch run fell back to a full local scan: %q", r.LocalScanReason)
		}
		if r.LocalScanType == LocalScanPartial {
			sawPartial = true
			if !strings.Contains(r.LocalScanReason, "合并为 5 个目录") {
				t.Fatalf("partial scan reason = %q", r.LocalScanReason)
			}
		}
	}
	if !sawPartial {
		t.Fatalf("no partial scan recorded; runs=%+v", runs)
	}
	for d := 0; d < 5; d++ {
		for f := 0; f < 400; f++ {
			if _, ok := backend.readFile(fmt.Sprintf("batch%d/f%04d.txt", d, f)); !ok {
				t.Fatalf("batch%d/f%04d.txt not uploaded", d, f)
			}
		}
	}
	if got := backend.listCount("other00") - otherLists; got != 0 {
		t.Fatalf("untouched directory other00 was listed %d times on remote", got)
	}
}

func TestSchedulerUpdateWatchThresholdsAppliesWithoutRestart(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "a/seed.txt", "seed")
	backend := &spyBackend{mockBackend: newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})}
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: "hot", RemoteID: "rem", LocalPath: root, RemotePath: "/r",
		Mode: ModeUploadOnly, ConflictPolicy: ConflictLocalWins, DeletePolicy: DeletePropagate,
		ScanIntervalSec: 3600, WatchEnabled: true, Enabled: true,
	})
	sched := NewScheduler(store, backend, nil, WithTickInterval(time.Hour), WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}))
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	sched.UpdateWatchThresholds(WatchThresholds{DirtyPathLimit: 16, DirtyDirLimit: 1})
	for i := 0; i < 20; i++ {
		rel := fmt.Sprintf("a/f%02d.txt", i)
		sched.watcher.markTaskDirty("hot", filepath.Join(root, rel), rel, false)
	}
	if snap := sched.watcher.TakeDirty("hot"); snap.PathLimit != 16 || snap.DirLimit != 1 || len(snap.Dirs) != 1 {
		t.Fatalf("updated thresholds not applied: %+v", snap)
	}

	sched.UpdateWatchThresholds(WatchThresholds{})
	for i := 0; i < 20; i++ {
		rel := fmt.Sprintf("a/f%02d.txt", i)
		sched.watcher.markTaskDirty("hot", filepath.Join(root, rel), rel, false)
	}
	if snap := sched.watcher.TakeDirty("hot"); len(snap.Paths) != 20 || snap.PathLimit != minAutoDirtyPathLimit {
		t.Fatalf("reset to automatic thresholds not applied: %+v", snap)
	}
}

func TestSchedulerQuotaChangeRewatchesIncompleteTasks(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 9; i++ {
		writeLocalFile(t, root, fmt.Sprintf("d%d/a.txt", i), "a")
	}
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: "quota", RemoteID: "rem", LocalPath: root, RemotePath: "/r",
		Mode: ModeUploadOnly, ConflictPolicy: ConflictLocalWins, DeletePolicy: DeletePropagate,
		ScanIntervalSec: 3600, WatchEnabled: true, Enabled: true,
	})
	backend := &spyBackend{mockBackend: newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})}
	sched := NewScheduler(store, backend, nil, WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour, MaxUserWatches: 10}))
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()
	if complete, _ := sched.watcher.TaskWatchState("quota"); complete {
		t.Fatal("80% of 10 watches cannot cover 10 directories")
	}
	sched.UpdateWatchThresholds(WatchThresholds{QuotaPercent: 100})
	if complete, _ := sched.watcher.TaskWatchState("quota"); !complete {
		t.Fatal("raising the quota did not re-register the task watch")
	}
}
