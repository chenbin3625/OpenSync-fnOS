package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func requireWatchSynced(t *testing.T, s *Scheduler, taskID string) {
	t.Helper()
	complete, epoch := s.watcher.TaskWatchState(taskID)
	if !complete {
		t.Fatalf("local watch for %s is not complete", taskID)
	}
	s.mu.Lock()
	tr := s.tasks[taskID]
	tr.localWatchSynced = true
	tr.localWatchEpoch = epoch
	s.mu.Unlock()
}

func markLocalFileDirty(t *testing.T, s *Scheduler, taskID, root, rel, content string) string {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	s.watcher.Suppress(abs, time.Hour)
	writeLocalFile(t, root, rel, content)
	s.watcher.markTaskDirty(taskID, abs, rel, false)
	return abs
}

func TestScanRemotePartialDirsKeepExcluded(t *testing.T) {
	backend := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})
	backend.seedFile("docs/a.txt", []byte("a"), time.Unix(1700000000, 0))
	backend.seedFile("docs/keep.tmp", []byte("tmp"), time.Unix(1700000000, 0))
	backend.extraListItems["docs"] = []provider.RemoteEntry{{
		Name:     "virtual.gdoc",
		RelPath:  "docs/virtual.gdoc",
		MimeType: "application/vnd.google-apps.document",
		ModTime:  time.Unix(1700000000, 0),
	}}
	ignore := NewIgnoreMatcher([]string{"*.tmp"})
	existing := map[string]RemoteEntry{
		"docs":           {RelPath: "docs", EntryType: EntryDir, RemoteID: "d0"},
		"docs/a.txt":     {RelPath: "docs/a.txt", EntryType: EntryFile, RemoteID: "f0", Size: 1},
		"docs/keep.tmp":  {RelPath: "docs/keep.tmp", EntryType: EntryFile, RemoteID: "tmp0", Skipped: true},
		"docs/old.tmp":   {RelPath: "docs/old.tmp", EntryType: EntryFile, RemoteID: "tmp-old", Skipped: true},
		"docs/old.txt":   {RelPath: "docs/old.txt", EntryType: EntryFile, RemoteID: "old"},
		"other/keep.txt": {RelPath: "other/keep.txt", EntryType: EntryFile, RemoteID: "ok"},
	}

	out, _, err := scanRemotePartialDirsWithOptions(
		context.Background(), backend, backend.Capabilities(), ignore, existing,
		[]string{"docs"}, nil, FileSizeFilter{}, false, false, true, false,
	)
	if err != nil {
		t.Fatalf("scanRemotePartialDirsWithOptions(keepExcluded): %v", err)
	}
	if _, ok := out["docs/a.txt"]; !ok {
		t.Fatal("refreshed docs/a.txt missing")
	}
	keep, ok := out["docs/keep.tmp"]
	if !ok {
		t.Fatal("refreshed ignored docs/keep.tmp was dropped from the cached mirror tree")
	}
	if !keep.Skipped {
		t.Fatalf("ignored docs/keep.tmp must keep Skipped=true: %+v", keep)
	}
	virtual, ok := out["docs/virtual.gdoc"]
	if !ok || !virtual.Skipped {
		t.Fatalf("virtual doc must be retained with Skipped=true: %+v (present=%v)", virtual, ok)
	}
	if _, ok := out["docs/old.tmp"]; ok {
		t.Fatal("ignored docs/old.tmp no longer returned by remote must be pruned")
	}
	if _, ok := out["docs/old.txt"]; ok {
		t.Fatal("stale docs/old.txt no longer returned by remote must be pruned")
	}
	if _, ok := out["other/keep.txt"]; !ok {
		t.Fatal("unrelated cached entry was dropped")
	}

	legacy, _, err := scanRemotePartialDirsWithIssues(
		context.Background(), backend, backend.Capabilities(), ignore, existing,
		[]string{"docs"}, nil, FileSizeFilter{}, false, false,
	)
	if err != nil {
		t.Fatalf("scanRemotePartialDirsWithIssues: %v", err)
	}
	if _, ok := legacy["docs/keep.tmp"]; ok {
		t.Fatal("keepExcluded=false must keep the legacy behavior of dropping ignored entries")
	}
	if _, ok := legacy["docs/virtual.gdoc"]; ok {
		t.Fatal("keepExcluded=false must drop virtual docs")
	}
}

func TestScanRemotePartialDirsAllowMissingRoot(t *testing.T) {
	backend := &notFoundDirBackend{mockBackend: newMockBackend(provider.Capabilities{HasFileID: true})}
	existing := map[string]RemoteEntry{
		"keep.txt": {RelPath: "keep.txt", EntryType: EntryFile, RemoteID: "fk"},
		"a":        {RelPath: "a", EntryType: EntryDir, RemoteID: "da"},
		"a/x.txt":  {RelPath: "a/x.txt", EntryType: EntryFile, RemoteID: "fx"},
	}

	out, _, err := scanRemotePartialDirsWithOptions(
		context.Background(), backend, backend.Capabilities(), nil, existing,
		[]string{""}, nil, FileSizeFilter{}, false, false, true, true,
	)
	if err != nil {
		t.Fatalf("allowMissingRoot=true root listing: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("missing remote root must yield an empty tree, got %+v", out)
	}

	_, _, err = scanRemotePartialDirsWithOptions(
		context.Background(), backend, backend.Capabilities(), nil, existing,
		[]string{""}, nil, FileSizeFilter{}, false, false, true, false,
	)
	if err == nil || !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("allowMissingRoot=false root listing err = %v, want ErrNotFound", err)
	}

	// A missing non-root directory is still pruned, not treated as an empty root.
	pruned, _, err := scanRemotePartialDirsWithOptions(
		context.Background(), backend, backend.Capabilities(), nil, existing,
		[]string{"a"}, nil, FileSizeFilter{}, false, false, true, true,
	)
	if err != nil {
		t.Fatalf("allowMissingRoot=true missing subdir: %v", err)
	}
	if _, ok := pruned["a"]; ok {
		t.Fatalf("missing subdir a should be pruned: %+v", pruned)
	}
	if _, ok := pruned["a/x.txt"]; ok {
		t.Fatalf("missing subdir descendants should be pruned: %+v", pruned)
	}
	if _, ok := pruned["keep.txt"]; !ok {
		t.Fatal("unrelated cached entry was dropped when pruning subdir")
	}
}

func TestMirrorUploadNonDeltaWatchPartialRefreshAndCacheReuse(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "docs/readme.txt", "doc")
	writeLocalFile(t, root, "photos/2025/a.jpg", "photo")
	const taskID = "mirror-up-nondelta"

	backend := &spyBackend{mockBackend: newMockBackend(provider.Capabilities{
		HasFileID: true, PreferredHash: provider.HashMD5, SupportsSetModTime: true,
	})}
	backend.seedFile("docs/keep.tmp", []byte("keep-me"), time.Now())
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: root, RemotePath: "/mirror",
		Mode: ModeMirrorUpload, WatchEnabled: true, Enabled: true,
		IgnoreRules: []string{"*.tmp"},
	})
	s := NewScheduler(store, backend, nil, WithTickInterval(time.Hour), WithWatcherConfig(WatcherConfig{
		DebounceWindow: time.Hour,
	}))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	ctx := t.Context()

	runAndWait(t, s, taskID)
	if planID := s.DeletePlanID(taskID); planID != "" {
		approveMirrorPlan(t, s, taskID, planID)
	}
	if run := store.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("initial mirror upload run = %+v", run)
	}
	if data, ok := backend.readFile("docs/keep.tmp"); !ok || string(data) != "keep-me" {
		t.Fatalf("initial run modified ignored remote file: %q %v", data, ok)
	}
	requireWatchSynced(t, s, taskID)

	rootBefore := backend.listCount("")
	docsBefore := backend.listCount("docs")
	photosBefore := backend.listCount("photos/2025")

	markLocalFileDirty(t, s, taskID, root, "docs/new.txt", "fresh-doc")
	if err := s.RunNow(ctx, taskID, TriggerWatch); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, taskID)
	if planID := s.DeletePlanID(taskID); planID != "" {
		approveMirrorPlan(t, s, taskID, planID)
	}
	run := store.lastRun()
	if run.Status != RunStatusSuccess || run.UploadedCnt != 1 {
		t.Fatalf("partial watch mirror upload run = %+v", run)
	}
	if data, ok := backend.readFile("docs/new.txt"); !ok || string(data) != "fresh-doc" {
		t.Fatalf("docs/new.txt was not uploaded: %q %v", data, ok)
	}
	if data, ok := backend.readFile("docs/keep.tmp"); !ok || string(data) != "keep-me" {
		t.Fatalf("partial watch removed ignored remote file: %q %v", data, ok)
	}
	if got := backend.listCount("docs") - docsBefore; got != 1 {
		t.Fatalf("expected one targeted List call on dirty dir 'docs', got %d", got)
	}
	if got := backend.listCount("photos/2025") - photosBefore; got != 0 {
		t.Fatalf("unrelated dir 'photos/2025' was re-listed %d times", got)
	}
	if got := backend.listCount("") - rootBefore; got != 0 {
		t.Fatalf("remote root was re-listed %d times during partial mirror refresh", got)
	}

	// Persisted mirror tree must retain the ignored entry with Skipped=true.
	remoteTree, err := store.LoadRemoteTree(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	keep, ok := remoteTree["docs/keep.tmp"]
	if !ok || !keep.Skipped {
		t.Fatalf("mirror remote tree lost ignored docs/keep.tmp Skipped entry: %+v (present=%v)", keep, ok)
	}

	// A second watch pass with no dirty paths must reuse caches without listing or transferring.
	putBefore := backend.putCount.Load()
	rootBefore = backend.listCount("")
	docsBefore = backend.listCount("docs")
	photosBefore = backend.listCount("photos/2025")
	if err := s.RunNow(ctx, taskID, TriggerWatch); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, taskID)
	run = store.lastRun()
	if run.Status != RunStatusSuccess || run.UploadedCnt != 0 || run.DownloadedCnt != 0 || run.DeletedCnt != 0 {
		t.Fatalf("no-dirty watch mirror run = %+v", run)
	}
	if run.LocalScanType != LocalScanIncremental {
		t.Fatalf("no-dirty watch local scan type = %q (%q), want incremental cache reuse", run.LocalScanType, run.LocalScanReason)
	}
	if got := backend.putCount.Load() - putBefore; got != 0 {
		t.Fatalf("no-dirty watch issued %d Put calls", got)
	}
	for dir, before := range map[string]int32{"": rootBefore, "docs": docsBefore, "photos/2025": photosBefore} {
		if got := backend.listCount(dir) - before; got != 0 {
			t.Fatalf("no-dirty watch re-listed %q %d times", dir, got)
		}
	}
}

func TestMirrorDownloadNonDeltaScheduledPollFallsBackToFullBFS(t *testing.T) {
	root := t.TempDir()
	const taskID = "mirror-dl-nondelta"
	backend := &spyBackend{mockBackend: newMockBackend(provider.Capabilities{
		HasFileID: true, PreferredHash: provider.HashMD5, SupportsSetModTime: true,
	})}
	backend.seedFile("photos/remote-old.jpg", []byte("old-photo"), time.Now())
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: root, RemotePath: "/mirror",
		Mode: ModeMirrorDownload, WatchEnabled: true, Enabled: true,
	})
	s := NewScheduler(store, backend, nil, WithTickInterval(time.Hour), WithWatcherConfig(WatcherConfig{
		DebounceWindow: time.Hour,
	}))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	ctx := t.Context()

	runAndWait(t, s, taskID)
	if planID := s.DeletePlanID(taskID); planID != "" {
		approveMirrorPlan(t, s, taskID, planID)
	}
	if run := store.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("initial mirror download run = %+v", run)
	}
	if data, err := os.ReadFile(filepath.Join(root, "photos", "remote-old.jpg")); err != nil || string(data) != "old-photo" {
		t.Fatalf("initial mirror download missing local file: %q err=%v", data, err)
	}
	requireWatchSynced(t, s, taskID)

	backend.seedFile("photos/remote-new.txt", []byte("new-remote"), time.Now())
	rootBefore := backend.listCount("")
	photosBefore := backend.listCount("photos")
	s.mu.Lock()
	pollBefore := s.tasks[taskID].lastPollAt
	s.mu.Unlock()

	// Scheduled non-delta poll (forceFull=false) must still walk the whole remote tree.
	if err := s.runNow(ctx, taskID, TriggerSchedule, "", false); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, taskID)
	if planID := s.DeletePlanID(taskID); planID != "" {
		approveMirrorPlan(t, s, taskID, planID)
	}
	run := store.lastRun()
	if run.TriggerType != TriggerSchedule || run.Status != RunStatusSuccess || run.DownloadedCnt != 1 {
		t.Fatalf("scheduled mirror download poll run = %+v", run)
	}
	if data, err := os.ReadFile(filepath.Join(root, "photos", "remote-new.txt")); err != nil || string(data) != "new-remote" {
		t.Fatalf("scheduled poll missed remote-side new file: %q err=%v", data, err)
	}
	if got := backend.listCount("") - rootBefore; got != 1 {
		t.Fatalf("scheduled poll root List delta = %d, want 1 (full BFS)", got)
	}
	if got := backend.listCount("photos") - photosBefore; got != 1 {
		t.Fatalf("scheduled poll photos List delta = %d, want 1 (full BFS)", got)
	}
	s.mu.Lock()
	pollAfter := s.tasks[taskID].lastPollAt
	s.mu.Unlock()
	if !pollAfter.After(pollBefore) {
		t.Fatalf("scheduled poll did not advance lastPollAt: %v -> %v", pollBefore, pollAfter)
	}
}

func TestDownloadOnlyNonDeltaWatchPartialRefresh(t *testing.T) {
	root := t.TempDir()
	const taskID = "download-only-nondelta"
	backend := &spyBackend{mockBackend: newMockBackend(provider.Capabilities{
		HasFileID: true, PreferredHash: provider.HashMD5, SupportsSetModTime: true,
	})}
	backend.seedFile("docs/readme.txt", []byte("doc"), time.Now())
	backend.seedFile("photos/2025/a.jpg", []byte("photo"), time.Now())
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: root, RemotePath: "/backup",
		Mode: ModeDownloadOnly, WatchEnabled: true, ScanIntervalSec: 3600, Enabled: true,
	})
	s := NewScheduler(store, backend, nil, WithTickInterval(time.Hour), WithWatcherConfig(WatcherConfig{
		DebounceWindow: time.Hour,
	}))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	ctx := t.Context()

	runAndWait(t, s, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("initial download-only run = %+v", run)
	}
	requireWatchSynced(t, s, taskID)

	rootBefore := backend.listCount("")
	docsBefore := backend.listCount("docs")
	photosBefore := backend.listCount("photos/2025")

	markLocalFileDirty(t, s, taskID, root, "docs/local-note.txt", "local-only")
	if err := s.RunNow(ctx, taskID, TriggerWatch); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, taskID)
	run := store.lastRun()
	if run.Status != RunStatusSuccess {
		t.Fatalf("download-only partial watch run = %+v", run)
	}
	if got := backend.listCount("docs") - docsBefore; got != 1 {
		t.Fatalf("expected one targeted List call on dirty dir 'docs', got %d", got)
	}
	if got := backend.listCount("photos/2025") - photosBefore; got != 0 {
		t.Fatalf("unrelated dir 'photos/2025' was re-listed %d times", got)
	}
	if got := backend.listCount("") - rootBefore; got != 0 {
		t.Fatalf("remote root was re-listed %d times during download-only partial refresh", got)
	}
}

type missingRootListBackend struct {
	*mockBackend
	missingRoot atomic.Bool
}

func (b *missingRootListBackend) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *missingRootListBackend) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	if b.missingRoot.Load() && NormalizeRelPath(remotePath) == "" {
		return nil, provider.ErrNotFound
	}
	return b.mockBackend.List(ctx, remotePath)
}

func (b *missingRootListBackend) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	b.missingRoot.Store(false)
	return b.mockBackend.Put(ctx, remotePath, r, size, modTime)
}

func (b *missingRootListBackend) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	if b.missingRoot.Load() {
		return provider.RemoteEntry{}, provider.ErrNotFound
	}
	return b.mockBackend.Stat(ctx, remotePath)
}

func TestMirrorUploadNonDeltaPartialRefreshMissingRootConverges(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "root.txt", "v1")
	const taskID = "mirror-up-missing-root"
	backend := &missingRootListBackend{mockBackend: newMockBackend(provider.Capabilities{
		HasFileID: true, PreferredHash: provider.HashMD5, SupportsSetModTime: true,
	})}
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: root, RemotePath: "/mirror",
		Mode: ModeMirrorUpload, WatchEnabled: true, Enabled: true,
	})
	s := NewScheduler(store, backend, nil, WithTickInterval(time.Hour), WithWatcherConfig(WatcherConfig{
		DebounceWindow: time.Hour,
	}))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	ctx := t.Context()

	runAndWait(t, s, taskID)
	if planID := s.DeletePlanID(taskID); planID != "" {
		approveMirrorPlan(t, s, taskID, planID)
	}
	if run := store.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("initial mirror upload run = %+v", run)
	}
	if data, ok := backend.readFile("root.txt"); !ok || string(data) != "v1" {
		t.Fatalf("initial upload missing: %q %v", data, ok)
	}
	requireWatchSynced(t, s, taskID)

	backend.missingRoot.Store(true)
	markLocalFileDirty(t, s, taskID, root, "root.txt", "v2")
	if err := s.RunNow(ctx, taskID, TriggerWatch); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, taskID)
	if planID := s.DeletePlanID(taskID); planID != "" {
		approveMirrorPlan(t, s, taskID, planID)
	}
	run := store.lastRun()
	if run.Status != RunStatusSuccess || run.UploadedCnt != 1 {
		t.Fatalf("missing-root partial refresh run = %+v", run)
	}
	if data, ok := backend.readFile("root.txt"); !ok || string(data) != "v2" {
		t.Fatalf("missing remote root did not converge: %q %v", data, ok)
	}
}

func TestMirrorUploadNonDeltaManualRunListsRemoteAndRemovesStray(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "keep.txt", "v1")
	const taskID = "mirror-up-nondelta-manual"

	backend := &spyBackend{mockBackend: newMockBackend(provider.Capabilities{
		HasFileID: true, PreferredHash: provider.HashMD5, SupportsSetModTime: true,
	})}
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: root, RemotePath: "/mirror",
		Mode: ModeMirrorUpload, WatchEnabled: true, Enabled: true,
	})
	s := NewScheduler(store, backend, nil, WithTickInterval(time.Hour), WithWatcherConfig(WatcherConfig{
		DebounceWindow: time.Hour,
	}))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	ctx := t.Context()

	runAndWait(t, s, taskID)
	if planID := s.DeletePlanID(taskID); planID != "" {
		approveMirrorPlan(t, s, taskID, planID)
	}
	if run := store.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("initial mirror upload run = %+v", run)
	}
	requireWatchSynced(t, s, taskID)

	backend.seedFile("stray.txt", []byte("remote-only"), time.Now())
	rootBefore := backend.listCount("")

	if err := s.RunNow(ctx, taskID, TriggerManual); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, taskID)
	if planID := s.DeletePlanID(taskID); planID != "" {
		approveMirrorPlan(t, s, taskID, planID)
	}
	run := store.lastRun()
	if run.Status != RunStatusSuccess || run.TriggerType != TriggerManual {
		t.Fatalf("manual non-delta mirror run = %+v", run)
	}
	if got := backend.listCount("") - rootBefore; got < 1 {
		t.Fatalf("manual mirror run did not walk remote root (List delta=%d)", got)
	}
	if _, ok := backend.readFile("stray.txt"); ok {
		t.Fatal("manual non-delta mirror run reused stale remote cache and left stray.txt")
	}
}
