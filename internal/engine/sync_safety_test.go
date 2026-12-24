package engine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/fsnotify/fsnotify"
)

type downloadHookBackend struct {
	*mockBackend
	beforeOpen func() error
}

type uploadHookBackend struct {
	*mockBackend
	afterList func()
}

func (b *uploadHookBackend) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *uploadHookBackend) List(ctx context.Context, path string) ([]provider.RemoteEntry, error) {
	entries, err := b.mockBackend.List(ctx, path)
	if b.afterList != nil {
		b.afterList()
	}
	return entries, err
}

func TestUploadPreservesPostScanRemoteEdit(t *testing.T) {
	root := t.TempDir()
	store := newMockStateStore()
	backend := &uploadHookBackend{mockBackend: newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})}
	const name = "report.txt"
	file := writeLocalFile(t, root, name, "original")
	store.addTask(TaskSpec{ID: "two-way", LocalPath: root, Enabled: true, Mode: ModeBidirectional,
		ConflictPolicy: ConflictKeepBothRenameLocal, DeletePolicy: DeleteTrashLocal})
	scheduler := NewScheduler(store, backend, nil)
	defer scheduler.Stop()
	runAndWait(t, scheduler, "two-way")
	if err := os.WriteFile(file, []byte("local revision"), 0o644); err != nil {
		t.Fatal(err)
	}
	backend.afterList = func() {
		backend.seedFile(name, []byte("late remote revision"), time.Now())
	}
	runAndWait(t, scheduler, "two-way")
	if got, _ := backend.readFile(name); string(got) != "late remote revision" {
		t.Fatalf("remote revision replaced by %q", got)
	}
}

func (b *downloadHookBackend) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *downloadHookBackend) Open(ctx context.Context, rel string, offset int64) (io.ReadCloser, error) {
	if b.beforeOpen != nil {
		if err := b.beforeOpen(); err != nil {
			return nil, err
		}
	}
	return b.mockBackend.Open(ctx, rel, offset)
}

func TestDownloadPreservesPostScanEdit(t *testing.T) {
	root := t.TempDir()
	store := newMockStateStore()
	backend := &downloadHookBackend{mockBackend: newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})}
	const name = "report.txt"
	mt := time.Now().Add(-time.Hour)
	backend.seedFile(name, []byte("original"), mt)
	store.addTask(TaskSpec{ID: "two-way", LocalPath: root, Enabled: true, Mode: ModeBidirectional,
		ConflictPolicy: ConflictKeepBothRenameLocal, DeletePolicy: DeleteTrashLocal})
	scheduler := NewScheduler(store, backend, nil)
	defer scheduler.Stop()
	runAndWait(t, scheduler, "two-way")
	backend.seedFile(name, []byte("remote revision"), mt.Add(time.Minute))
	backend.beforeOpen = func() error {
		return os.WriteFile(filepath.Join(root, name), []byte("late local revision"), 0o644)
	}
	runAndWait(t, scheduler, "two-way")
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "late local revision" {
		run := store.lastRun()
		t.Errorf("local revision replaced by %q after scan (status=%s, downloads=%d, conflicts=%d)", got, run.Status, run.DownloadedCnt, run.ConflictCnt)
	}
}

func TestSizeLimitPreservesSamePath(t *testing.T) {
	for _, mode := range []SyncMode{ModeUploadOnly, ModeDownloadOnly} {
		t.Run(string(mode), func(t *testing.T) {
			root := t.TempDir()
			store := newMockStateStore()
			backend := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})
			const name = "archive.bin"
			large := strings.Repeat("L", (1<<20)+1)
			local, remote := "small", large
			policy := ConflictLocalWins
			if mode == ModeDownloadOnly {
				local, remote = remote, local
				policy = ConflictRemoteWins
			}
			writeLocalFile(t, root, name, local)
			backend.seedFile(name, []byte(remote), time.Now())
			store.addTask(TaskSpec{ID: "limited", LocalPath: root, Mode: mode, Enabled: true,
				ConflictPolicy: policy, DeletePolicy: DeleteIgnore, MaxFileSizeBytes: 1024 * 1024})
			scheduler := NewScheduler(store, backend, nil)
			defer scheduler.Stop()
			runAndWait(t, scheduler, "limited")
			run := store.lastRun()
			if mode == ModeUploadOnly {
				got, exists := backend.readFile(name)
				if !exists || string(got) != large {
					t.Errorf("oversize remote file replaced: bytes=%d, status=%s, uploads=%d, conflicts=%d",
						len(got), run.Status, run.UploadedCnt, run.ConflictCnt)
				}
			} else {
				got, err := os.ReadFile(filepath.Join(root, name))
				if err != nil || string(got) != large {
					t.Errorf("oversize local file replaced: bytes=%d, status=%s, downloads=%d, conflicts=%d",
						len(got), run.Status, run.DownloadedCnt, run.ConflictCnt)
				}
			}
		})
	}
}

func TestRootReplacementPreservesRemoteFiles(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "live")
	const name = "report.txt"
	writeLocalFile(t, root, name, "keep")
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})
	store.addTask(TaskSpec{ID: "root", LocalPath: root, Enabled: true, Mode: ModeUploadOnly, DeletePolicy: DeletePropagate})
	scheduler := NewScheduler(store, backend, nil)
	defer scheduler.Stop()
	runAndWait(t, scheduler, "root")
	if _, exists := backend.readFile(name); !exists {
		t.Fatal("first run did not seed the cloud")
	}
	if err := os.Rename(root, filepath.Join(parent, "previous-root")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, scheduler, "root")
	if _, exists := backend.readFile(name); !exists {
		run := store.lastRun()
		t.Errorf("same path with a replacement empty root deleted the cloud copy (status=%s, deleted=%d)", run.Status, run.DeletedCnt)
	}
}

func TestIgnoreDeletePreservesTypeMismatch(t *testing.T) {
	root := t.TempDir()
	const name = "report"
	file := writeLocalFile(t, root, name, "keep")
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})
	store.addTask(TaskSpec{ID: "type-change", LocalPath: root, Enabled: true, Mode: ModeUploadOnly,
		ConflictPolicy: ConflictLocalWins, DeletePolicy: DeleteIgnore})
	scheduler := NewScheduler(store, backend, nil)
	defer scheduler.Stop()
	runAndWait(t, scheduler, "type-change")
	if _, exists := backend.readFile(name); !exists {
		t.Fatal("first run did not seed the cloud")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0o755); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, scheduler, "type-change")
	if _, exists := backend.readFile(name); !exists {
		run := store.lastRun()
		t.Errorf("file-to-directory replacement deleted cloud file with ignore_delete (status=%s, deleted=%d)", run.Status, run.DeletedCnt)
	}
}

func TestSameSizeDifferentContentDoesNotConverge(t *testing.T) {
	root := t.TempDir()
	const name = "same.txt"
	writeLocalFile(t, root, name, "local!")
	store := newMockStateStore()
	backend := newMockBackend(provider.DefaultCapabilities(provider.DriverWebDAV))
	backend.seedFile(name, []byte("remote"), time.Now().Add(-time.Hour))
	store.addTask(TaskSpec{ID: "hashless", LocalPath: root, Enabled: true, Mode: ModeUploadOnly,
		ConflictPolicy: ConflictLocalWins, DeletePolicy: DeleteIgnore})
	scheduler := NewScheduler(store, backend, nil)
	defer scheduler.Stop()
	runAndWait(t, scheduler, "hashless")
	got, _ := backend.readFile(name)
	run := store.lastRun()
	if string(got) != "local!" && run.ConflictCnt == 0 {
		t.Errorf("different same-size content treated as synchronized (status=%s, uploads=%d, conflicts=%d)",
			run.Status, run.UploadedCnt, run.ConflictCnt)
	}
}

func TestWatchDeltaDoesNotResetFullScanClock(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{SupportsDelta: true})
	deltaRan := make(chan struct{}, 1)
	backend.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
		if cursor != "" {
			deltaRan <- struct{}{}
		}
		return nil, "review-cursor", false, nil
	}
	store.addTask(TaskSpec{ID: "delta", LocalPath: root, Enabled: true, Mode: ModeDownloadOnly})
	scheduler := NewScheduler(store, backend, nil)
	defer scheduler.Stop()
	runAndWait(t, scheduler, "delta")
	lastFull := time.Now().Add(-time.Minute)
	scheduler.mu.Lock()
	scheduler.tasks["delta"].lastFullAt = lastFull
	scheduler.mu.Unlock()
	if err := scheduler.RunNow(ctx, "delta", TriggerWatch); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := scheduler.WaitTaskIdle(wait, "delta"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-deltaRan:
	default:
		t.Fatal("the watch run did not take the intended delta path")
	}
	scheduler.mu.Lock()
	recorded := scheduler.tasks["delta"].lastFullAt
	scheduler.mu.Unlock()
	if !recorded.Equal(lastFull) {
		t.Error("watch-triggered delta updated the full reconciliation time")
	}
	// 1 hour elapsed is well within the 30-day default full-rescan interval, so delta stays active.
	scheduler.mu.Lock()
	scheduler.tasks["delta"].lastFullAt = time.Now().Add(-time.Hour)
	scheduler.mu.Unlock()
	if err := scheduler.RunNow(ctx, "delta", TriggerWatch); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.WaitTaskIdle(wait, "delta"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-deltaRan:
	default:
		t.Fatal("watch run unexpectedly triggered full reconciliation before 30-day interval elapsed")
	}
	// Once past the 30-day default full-rescan interval, reconciliation must force a full BFS instead of delta.
	scheduler.mu.Lock()
	scheduler.tasks["delta"].lastFullAt = time.Now().Add(-(defaultFullRescanInterval + 24*time.Hour))
	scheduler.mu.Unlock()
	if err := scheduler.RunNow(ctx, "delta", TriggerWatch); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.WaitTaskIdle(wait, "delta"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-deltaRan:
		t.Fatal("watch run used delta after full reconciliation was due")
	default:
	}
}

func TestWatcherRestoresRecreatedDirectory(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatal(err)
	}
	watcher, err := NewLocalWatcher(func(string) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if err := watcher.AddTask("task", root, nil); err != nil {
		t.Fatal(err)
	}
	if err := watcher.fsw.Remove(child); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(child); err != nil {
		t.Fatal(err)
	}
	watcher.handleEvent(fsnotify.Event{Name: child, Op: fsnotify.Remove})
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatal(err)
	}
	watcher.handleEvent(fsnotify.Event{Name: child, Op: fsnotify.Create})
	for _, watched := range watcher.fsw.WatchList() {
		if watched == child {
			return
		}
	}
	t.Fatal("recreated directory does not have an OS watch")
}

func TestSchedulerRepairsWatchForRootMissingAtStartup(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mount")
	store := newMockStateStore()
	store.addTask(TaskSpec{ID: "watch", LocalPath: root, Enabled: true, WatchEnabled: true})
	scheduler := NewScheduler(store, newMockBackend(provider.Capabilities{}), nil, WithTickInterval(time.Hour))
	if err := scheduler.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer scheduler.Stop()
	if scheduler.watcher.activeRootWatches()["watch"] {
		t.Fatal("unexpected watch for a missing directory")
	}
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	scheduler.repairRootWatches()
	if !scheduler.watcher.activeRootWatches()["watch"] {
		t.Fatal("scheduler did not register the directory after it became available")
	}
}

type delayedReloadStore struct {
	*mockStateStore
	firstRead chan struct{}
	unblock   chan struct{}
}

func (s *delayedReloadStore) ListEnabledTasks(ctx context.Context) ([]TaskSpec, error) {
	specs, err := s.mockStateStore.ListEnabledTasks(ctx)
	if len(specs) == 1 {
		close(s.firstRead)
		<-s.unblock
	}
	return specs, err
}

func TestOverlappingReloadKeepsNewTaskRegistered(t *testing.T) {
	ctx := t.Context()
	store := &delayedReloadStore{mockStateStore: newMockStateStore(), firstRead: make(chan struct{}), unblock: make(chan struct{})}
	store.addTask(TaskSpec{ID: "one", LocalPath: t.TempDir(), Enabled: true})
	scheduler := NewScheduler(store, newMockBackend(provider.Capabilities{}), nil)
	defer scheduler.Stop()
	older := make(chan error, 1)
	newer := make(chan error, 1)
	go func() { older <- scheduler.ReloadTasks(ctx) }()
	select {
	case <-store.firstRead:
	case <-time.After(5 * time.Second):
		close(store.unblock)
		t.Fatal("older reload did not capture its snapshot")
	}
	store.addTask(TaskSpec{ID: "two", LocalPath: t.TempDir(), Enabled: true})
	go func() { newer <- scheduler.ReloadTasks(ctx) }()
	var newerFinished bool
	var newerErr error
	select {
	case newerErr = <-newer:
		newerFinished = true
	case <-time.After(100 * time.Millisecond):
	}
	close(store.unblock)
	if err := <-older; err != nil {
		t.Fatal(err)
	}
	if !newerFinished {
		newerErr = <-newer
	}
	if newerErr != nil {
		t.Fatal(newerErr)
	}
	scheduler.mu.Lock()
	_, found := scheduler.tasks["two"]
	scheduler.mu.Unlock()
	if !found {
		t.Fatal("stale reload removed a task that was created concurrently")
	}
}
