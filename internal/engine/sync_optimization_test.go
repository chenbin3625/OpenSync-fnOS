package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
)

type spyBackend struct {
	*mockBackend
	pacer         *provider.AdaptivePacer
	statCalls     atomic.Int32
	freshPutCalls atomic.Int32
	listCalls     sync.Map // dir -> *atomic.Int32
	putFn         func(ctx context.Context, rel string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error)
	listFn        func(ctx context.Context, dir string) ([]provider.RemoteEntry, error)
}

func (b *spyBackend) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *spyBackend) Pacer() *provider.AdaptivePacer { return b.pacer }

func (b *spyBackend) Stat(ctx context.Context, rel string) (provider.RemoteEntry, error) {
	b.statCalls.Add(1)
	return b.mockBackend.Stat(ctx, rel)
}

func (b *spyBackend) List(ctx context.Context, dir string) ([]provider.RemoteEntry, error) {
	v, _ := b.listCalls.LoadOrStore(dir, &atomic.Int32{})
	v.(*atomic.Int32).Add(1)
	if b.listFn != nil {
		return b.listFn(ctx, dir)
	}
	return b.mockBackend.List(ctx, dir)
}

func (b *spyBackend) Put(ctx context.Context, rel string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	if provider.FreshMetadataRequired(ctx) {
		b.freshPutCalls.Add(1)
	}
	if b.putFn != nil {
		return b.putFn(ctx, rel, r, size, modTime)
	}
	return b.mockBackend.Put(ctx, rel, r, size, modTime)
}

func (b *spyBackend) listCount(dir string) int32 {
	if v, ok := b.listCalls.Load(dir); ok {
		return v.(*atomic.Int32).Load()
	}
	return 0
}

func TestUploadOnlyLocalWinsSkipsRedundantPreUploadStatAndFreshPut(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 5; i++ {
		writeLocalFile(t, root, fmt.Sprintf("sub/file-%d.txt", i), fmt.Sprintf("payload-%d", i))
	}

	store := newMockStateStore()
	backend := &spyBackend{
		mockBackend: newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5}),
	}
	store.addTask(TaskSpec{
		ID:             "up-only",
		RemoteID:       "rem-1",
		LocalPath:      root,
		RemotePath:     "/backup",
		Mode:           ModeUploadOnly,
		ConflictPolicy: ConflictLocalWins,
		DeletePolicy:   DeleteIgnore,
		Concurrency:    2,
		Enabled:        true,
	})

	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()
	runAndWait(t, sched, "up-only")

	run := store.lastRun()
	if run.Status != RunStatusSuccess || run.UploadedCnt != 5 {
		t.Fatalf("run = %+v, want success with 5 uploads", run)
	}
	if got := backend.statCalls.Load(); got != 0 {
		t.Fatalf("upload_only + local_wins called Stat %d times before upload, want 0", got)
	}
	if got := backend.freshPutCalls.Load(); got != 0 {
		t.Fatalf("Put received WithFreshMetadata %d times, want 0", got)
	}
}

func TestDeltaCursorPreservedAfterLocalUpload(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "a.txt", "hello")

	var deltaUsed atomic.Int32
	var fullListCalls atomic.Int32
	mock := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsDelta:      true,
		SupportsServerMove: true,
		PreferredHash:      provider.HashMD5,
	})
	mock.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
		if cursor != "" {
			deltaUsed.Add(1)
			return nil, cursor + "-next", false, nil
		}
		return nil, "cursor-1", false, nil
	}
	backend := &spyBackend{
		mockBackend: mock,
		listFn: func(ctx context.Context, dir string) ([]provider.RemoteEntry, error) {
			fullListCalls.Add(1)
			return mock.List(ctx, dir)
		},
	}

	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID:              "delta-up",
		RemoteID:        "rem-od",
		LocalPath:       root,
		RemotePath:      "/sync",
		Mode:            ModeUploadOnly,
		ConflictPolicy:  ConflictLocalWins,
		DeletePolicy:    DeletePropagate,
		ScanIntervalSec: 3600,
		Enabled:         true,
	})

	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()

	// Run 1: Initial full BFS + uploads a.txt -> cursor-1 MUST be preserved (not wiped!).
	runAndWait(t, sched, "delta-up")
	spec, _ := store.GetTaskSpec(context.Background(), "delta-up")
	if spec.RemoteCursor != "cursor-1" {
		t.Fatalf("RemoteCursor after upload = %q, want %q", spec.RemoteCursor, "cursor-1")
	}
	listsAfterRun1 := fullListCalls.Load()

	// Run 2 (watch trigger after adding b.txt): MUST use DeltaList instead of full BFS!
	writeLocalFile(t, root, "b.txt", "world")
	if err := sched.RunNow(context.Background(), "delta-up", TriggerWatch); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sched.WaitTaskIdle(waitCtx, "delta-up"); err != nil {
		t.Fatal(err)
	}

	if deltaUsed.Load() == 0 {
		t.Fatalf("expected Run 2 to use incremental DeltaList after Run 1 upload")
	}
	if fullListCalls.Load() != listsAfterRun1 {
		t.Fatalf("Run 2 unexpectedly fell back to full BFS (%d extra List calls)", fullListCalls.Load()-listsAfterRun1)
	}
	if _, ok := mock.readFile("b.txt"); !ok {
		t.Fatalf("b.txt was not uploaded on delta pass")
	}
}

func TestWatchUploadOnlyUsesPartialDirScanNotFullBFS(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "photos/2025/a.jpg", "old-photo")
	writeLocalFile(t, root, "docs/readme.txt", "doc")

	backend := &spyBackend{
		mockBackend: newMockBackend(provider.Capabilities{
			HasFileID:          true,
			SupportsDelta:      false,
			SupportsServerMove: true,
			PreferredHash:      provider.HashMD5,
		}),
	}
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID:              "quark-up",
		RemoteID:        "rem-quark",
		LocalPath:       root,
		RemotePath:      "/backup",
		Mode:            ModeUploadOnly,
		ConflictPolicy:  ConflictLocalWins,
		DeletePolicy:    DeletePropagate,
		ScanIntervalSec: 3600,
		WatchEnabled:    true,
		Enabled:         true,
	})

	sched := NewScheduler(store, backend, nil, WithTickInterval(time.Hour), WithWatcherConfig(WatcherConfig{
		DebounceWindow:  40 * time.Millisecond,
		StabilityWindow: 20 * time.Millisecond,
	}))
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	// Run 1: Initial full sync.
	runAndWait(t, sched, "quark-up")
	photosBefore := backend.listCount("photos/2025")
	docsBefore := backend.listCount("docs")

	// Mark only docs/new.txt dirty via watcher and trigger watch run.
	writeLocalFile(t, root, "docs/new.txt", "fresh-doc")
	sched.watcher.markTaskDirty("quark-up", filepath.Join(root, "docs", "new.txt"), "docs/new.txt", false)
	if err := sched.RunNow(context.Background(), "quark-up", TriggerWatch); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sched.WaitTaskIdle(waitCtx, "quark-up"); err != nil {
		t.Fatal(err)
	}

	if _, ok := backend.readFile("docs/new.txt"); !ok {
		t.Fatalf("docs/new.txt was not uploaded")
	}
	if got := backend.listCount("docs") - docsBefore; got != 1 {
		t.Fatalf("expected 1 targeted List call on dirty dir 'docs', got %d", got)
	}
	if got := backend.listCount("photos/2025") - photosBefore; got != 0 {
		t.Fatalf("unrelated dir 'photos/2025' was re-listed %d times during partial watch sync", got)
	}
}

func TestRateLimitCircuitBreakerStopsHammeringAndSetsBackoff(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 10; i++ {
		writeLocalFile(t, root, fmt.Sprintf("f%02d.txt", i), "data")
	}

	var putAttempts atomic.Int32
	backend := &spyBackend{
		mockBackend: newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5}),
		putFn: func(_ context.Context, _ string, _ io.Reader, _ int64, _ time.Time) (provider.RemoteEntry, error) {
			putAttempts.Add(1)
			return provider.RemoteEntry{}, &provider.RateLimitError{
				RetryAfter: 2 * time.Millisecond,
				Message:    "429 throttled",
			}
		},
	}

	store := newMockStateStore()
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	exec.retryBaseBackoff = time.Millisecond

	actions := make([]Action, 10)
	for i := 0; i < 10; i++ {
		actions[i] = Action{
			Phase:     PhaseTransfer,
			Type:      ActionUpload,
			RelPath:   fmt.Sprintf("f%02d.txt", i),
			EntryType: EntryFile,
			Size:      4,
		}
	}
	task := TaskSpec{ID: "rl-task", LocalPath: root, Mode: ModeUploadOnly, ConflictPolicy: ConflictLocalWins, Concurrency: 1}
	run := &RunRecord{ID: "rl-run", TaskID: task.ID}
	localRoot, err := openLocalRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer localRoot.Close()

	out := exec.executeWithOutcome(context.Background(), task, localRoot, run, backend, DiffResult{Actions: actions}, nil, nil, nil)
	if !out.rateLimited {
		t.Fatalf("expected outcome.rateLimited = true")
	}
	if run.FailedCnt != rateLimitCircuitThreshold {
		t.Fatalf("expected circuit breaker to trip after %d consecutive 429 failures, got FailedCnt=%d (total put attempts=%d)",
			rateLimitCircuitThreshold, run.FailedCnt, putAttempts.Load())
	}
}

func TestScanRemoteRetriesTransientRateLimit(t *testing.T) {
	var attempts atomic.Int32
	mock := newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5})
	mock.seedFile("ok.txt", []byte("hello"), time.Now())

	backend := &spyBackend{
		mockBackend: mock,
		listFn: func(ctx context.Context, dir string) ([]provider.RemoteEntry, error) {
			if attempts.Add(1) <= 2 {
				return nil, &provider.RateLimitError{RetryAfter: 5 * time.Millisecond, Message: "transient 429"}
			}
			return mock.List(ctx, dir)
		},
	}

	entries, _, err := ScanRemote(context.Background(), backend, nil, nil, "", false)
	if err != nil {
		t.Fatalf("ScanRemote failed despite transient retry: %v", err)
	}
	if _, ok := entries["ok.txt"]; !ok {
		t.Fatalf("expected ok.txt in scanned entries: %+v", entries)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 List attempts (2 transient 429 + 1 success), got %d", attempts.Load())
	}
}

func TestUploadOnlyUnrelatedFailureAllowsRemoteDelete(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "a/bad.txt", "hello")

	mock := newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5})
	mock.seedFile("b/removed.txt", []byte("stale"), time.Now())
	backend := &spyBackend{
		mockBackend: mock,
		putFn: func(_ context.Context, rel string, _ io.Reader, _ int64, _ time.Time) (provider.RemoteEntry, error) {
			if rel == "a/bad.txt" {
				return provider.RemoteEntry{}, os.ErrPermission
			}
			return provider.RemoteEntry{}, errors.New("unexpected")
		},
	}

	exec := NewExecutor(newMockStateStore(), nil, nil, nil, nil, nil)
	exec.retryBaseBackoff = time.Millisecond

	task := TaskSpec{ID: "t-up", LocalPath: root, Mode: ModeUploadOnly, ConflictPolicy: ConflictLocalWins}
	run := &RunRecord{ID: "r-up", TaskID: task.ID}
	diff := DiffResult{Actions: []Action{
		{Phase: PhaseTransfer, Type: ActionUpload, RelPath: "a/bad.txt", EntryType: EntryFile, Size: 5},
		{Phase: PhaseDeleteFile, Type: ActionDeleteRemote, RelPath: "b/removed.txt", EntryType: EntryFile, Size: 5},
	}}
	if _, err := exec.Execute(context.Background(), task, run, backend, diff, nil, nil, nil); err == nil {
		t.Fatalf("expected partial failure from a/bad.txt")
	}
	if _, stillThere := mock.readFile("b/removed.txt"); stillThere {
		t.Fatalf("unrelated remote deletion b/removed.txt was needlessly skipped in upload_only mode")
	}
}
