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

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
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

func TestWatchRetriesFailedRemoteScanWithoutNewChanges(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	writeLocalFile(t, root, "docs/original.txt", "original")
	const taskID = "watch-retry"
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: root, RemotePath: "/backup",
		Mode: ModeUploadOnly, ConflictPolicy: ConflictLocalWins, DeletePolicy: DeleteIgnore,
		Enabled: true, WatchEnabled: true,
	})
	mock := newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5})
	var offline atomic.Bool
	backend := &spyBackend{
		mockBackend: mock,
		listFn: func(ctx context.Context, dir string) ([]provider.RemoteEntry, error) {
			if offline.Load() {
				return nil, errors.New("connection reset by peer")
			}
			return mock.List(ctx, dir)
		},
	}
	sched := NewScheduler(store, backend, nil, WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}))
	defer sched.Stop()
	if err := sched.Start(ctx); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, sched, taskID)

	// Inject one watch event at the scheduling boundary for deterministic timing.
	rel := "docs/pending.txt"
	abs := filepath.Join(root, rel)
	sched.watcher.Suppress(abs, time.Hour)
	writeLocalFile(t, root, rel, "pending upload")
	sched.watcher.markTaskDirty(taskID, abs, rel, false)
	offline.Store(true)
	sched.handleWatchDirty(taskID)
	waitIdle(t, sched, taskID)
	if run := store.lastRun(); run.TriggerType != TriggerWatch || run.Status != RunStatusFailed {
		t.Fatalf("watch scan should fail while offline, got %+v", run)
	}
	if !sched.watcher.HasDirty(taskID) {
		t.Fatal("failed scan lost the drained watch changes")
	}
	sched.mu.Lock()
	retryAfter := sched.tasks[taskID].retryAfter
	sched.mu.Unlock()
	if !time.Now().Before(retryAfter) {
		t.Fatalf("failed scan should set a future retry time, got %v", retryAfter)
	}

	offline.Store(false)
	sched.triggerDueTasks(time.Now())
	waitIdle(t, sched, taskID)
	if runs := store.getRuns(); len(runs) != 2 {
		t.Fatalf("expected retry to wait for backoff, got %+v", runs)
	}
	// Move the existing backoff deadline into the past to exercise the next tick.
	sched.mu.Lock()
	sched.tasks[taskID].retryAfter = time.Now().Add(-time.Second)
	sched.mu.Unlock()
	sched.triggerDueTasks(time.Now())
	waitIdle(t, sched, taskID)
	if run := store.lastRun(); run.TriggerType != TriggerWatch || run.Status != RunStatusSuccess || run.LocalScanType != LocalScanIncremental {
		t.Fatalf("expected a successful incremental retry, got %+v", run)
	}
	if data, ok := mock.readFile(rel); !ok || string(data) != "pending upload" {
		t.Fatalf("restored watch change was not uploaded, got %q", data)
	}
	if sched.watcher.HasDirty(taskID) {
		t.Fatal("successful retry did not consume the watch changes")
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

func TestLongRateLimitFeedbackIsCountedOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	const retryAfter = 20 * time.Minute
	for _, reportAtSource := range []bool{false, true} {
		p := provider.NewAdaptivePacer(3, 4)
		backend := &spyBackend{pacer: p}
		calls := 0
		err := scanRemoteRetry(ctx, backend, func() error {
			calls++
			var err error = &provider.RateLimitError{RetryAfter: retryAfter}
			if reportAtSource {
				err = p.RecordRateLimit(err)
			}
			return fmt.Errorf("list: %w", err)
		})
		if !errors.Is(err, provider.ErrRateLimited) || provider.RateLimitRetryAfter(err) != retryAfter || calls != 1 {
			t.Fatalf("reportAtSource=%t: retry calls=%d err=%v", reportAtSource, calls, err)
		}
		if p.CurrentQPS() != 1.5 || p.ConsecutiveRateLimits() != 1 {
			t.Fatalf("reportAtSource=%t: got %g QPS and %d feedbacks", reportAtSource, p.CurrentQPS(), p.ConsecutiveRateLimits())
		}
		if blocked := p.Wait(ctx); !errors.Is(blocked, provider.ErrRateLimited) {
			t.Fatalf("expected shared cooldown error, got %v", blocked)
		} else if p.RecordRateLimit(blocked) != blocked {
			t.Fatal("shared cooldown should not add another feedback event")
		}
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

type deltaTrackingStore struct {
	*mockStateStore
	fullRescanInterval time.Duration
	replaceLocalCalls  atomic.Int32
	replaceRemoteCalls atomic.Int32
	deltaLocalCalls    atomic.Int32
	deltaRemoteCalls   atomic.Int32
	deltaLocalUpserts  atomic.Int32
	deltaLocalDeletes  atomic.Int32
	deltaRemoteUpserts atomic.Int32
	deltaRemoteDeletes atomic.Int32
	lastFullPersisted  atomic.Int64
}

var (
	_ TreeDeltaStore  = (*deltaTrackingStore)(nil)
	_ FullRescanStore = (*deltaTrackingStore)(nil)
)

func (s *deltaTrackingStore) ReplaceLocalTree(ctx context.Context, taskID string, entries map[string]LocalEntry) error {
	s.replaceLocalCalls.Add(1)
	return s.mockStateStore.ReplaceLocalTree(ctx, taskID, entries)
}

func (s *deltaTrackingStore) ReplaceRemoteTree(ctx context.Context, taskID string, entries map[string]RemoteEntry) error {
	s.replaceRemoteCalls.Add(1)
	return s.mockStateStore.ReplaceRemoteTree(ctx, taskID, entries)
}

func (s *deltaTrackingStore) ApplyLocalTreeDelta(_ context.Context, taskID string, upserts []LocalEntry, deletes []string) error {
	s.deltaLocalCalls.Add(1)
	s.deltaLocalUpserts.Add(int32(len(upserts)))
	s.deltaLocalDeletes.Add(int32(len(deletes)))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.localTrees[taskID] == nil {
		s.localTrees[taskID] = make(map[string]LocalEntry)
	}
	for _, p := range deletes {
		delete(s.localTrees[taskID], p)
	}
	for _, e := range upserts {
		s.localTrees[taskID][e.RelPath] = e
	}
	return nil
}

func (s *deltaTrackingStore) ApplyRemoteTreeDelta(_ context.Context, taskID string, upserts []RemoteEntry, deletes []string) error {
	s.deltaRemoteCalls.Add(1)
	s.deltaRemoteUpserts.Add(int32(len(upserts)))
	s.deltaRemoteDeletes.Add(int32(len(deletes)))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remoteTrees[taskID] == nil {
		s.remoteTrees[taskID] = make(map[string]RemoteEntry)
	}
	for _, p := range deletes {
		delete(s.remoteTrees[taskID], p)
	}
	for _, e := range upserts {
		s.remoteTrees[taskID][e.RelPath] = e
	}
	return nil
}

func (s *deltaTrackingStore) GlobalFullRescanInterval(context.Context) time.Duration {
	return s.fullRescanInterval
}

func (s *deltaTrackingStore) UpdateTaskLastFullScanAt(_ context.Context, taskID string, ts int64) error {
	s.lastFullPersisted.Store(ts)
	s.mu.Lock()
	defer s.mu.Unlock()
	if task, ok := s.tasks[taskID]; ok {
		task.LastFullScanAt = ts
		s.tasks[taskID] = task
	}
	return nil
}

func TestScanLocalPartialPathsIncrementalMaintenance(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	writeLocalFile(t, rootDir, "keep/unchanged.txt", "keep-payload")
	writeLocalFile(t, rootDir, "docs/old.txt", "v1")
	writeLocalFile(t, rootDir, "dirmove/nested.txt", "nested-data")
	writeLocalFile(t, rootDir, "oversize.bin", "0123456789abcdef")

	root, err := openLocalRoot(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	ignore := buildTaskIgnoreMatcher([]string{"*.tmp"})
	initial, _, err := scanLocalRootWithReport(ctx, root, ignore, nil, provider.HashMD5, FileSizeFilter{MaxBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate SQLite persistence stripping transient Skipped and storing a cached hash.
	cached := make(map[string]LocalEntry, len(initial))
	for k, v := range initial {
		v.Skipped = false
		if k == "keep/unchanged.txt" {
			v.HashAlgo = "md5"
			v.Hash = "cached-hash-val"
		}
		cached[k] = v
	}

	// Mutate only docs/old.txt (deleted), docs/new.txt (created), docs/skip.tmp (ignored),
	// and move dirmove -> dirmoved.
	if err := os.Remove(filepath.Join(rootDir, "docs", "old.txt")); err != nil {
		t.Fatal(err)
	}
	writeLocalFile(t, rootDir, "docs/new.txt", "fresh")
	writeLocalFile(t, rootDir, "docs/skip.tmp", "ignored")
	if err := os.Rename(filepath.Join(rootDir, "dirmove"), filepath.Join(rootDir, "dirmoved")); err != nil {
		t.Fatal(err)
	}

	updated, _, needFull, err := scanLocalPartialPaths(
		ctx, root, ignore, nil, cached,
		[]string{"docs/old.txt", "docs/new.txt", "docs/skip.tmp", "dirmove", "dirmoved"},
		provider.HashMD5, FileSizeFilter{MaxBytes: 10},
	)
	if err != nil || needFull {
		t.Fatalf("scanLocalPartialPaths err=%v needFull=%v", err, needFull)
	}
	if _, exists := updated["docs/old.txt"]; exists {
		t.Fatalf("docs/old.txt should have been removed")
	}
	if _, exists := updated["docs/new.txt"]; !exists {
		t.Fatalf("docs/new.txt missing after partial local scan")
	}
	if _, exists := updated["docs/skip.tmp"]; exists {
		t.Fatalf("ignored docs/skip.tmp should not be present")
	}
	if _, exists := updated["dirmove/nested.txt"]; exists {
		t.Fatalf("old moved subtree dirmove/nested.txt should have been pruned")
	}
	if _, exists := updated["dirmoved/nested.txt"]; !exists {
		t.Fatalf("new moved subtree dirmoved/nested.txt missing")
	}
	if updated["keep/unchanged.txt"].Hash != "cached-hash-val" {
		t.Fatalf("untouched entry lost cached hash: %+v", updated["keep/unchanged.txt"])
	}
	if !updated["oversize.bin"].Skipped {
		t.Fatalf("oversize.bin must have Skipped=true re-applied when loaded from SQLite cache")
	}
}

func TestWatchBidirectionalUsesPartialDirScanNotFullBFS(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "photos/2025/a.jpg", "old-photo")
	writeLocalFile(t, root, "docs/readme.txt", "doc")
	const scanInterval = 30 * time.Minute

	backend := &spyBackend{
		mockBackend: newMockBackend(provider.Capabilities{
			HasFileID:          true,
			SupportsDelta:      false,
			SupportsServerMove: true,
			PreferredHash:      provider.HashMD5,
		}),
	}
	store := &deltaTrackingStore{
		mockStateStore:     newMockStateStore(),
		fullRescanInterval: 72 * time.Hour,
	}
	store.addTask(TaskSpec{
		ID:              "bidi-non-delta",
		RemoteID:        "rem-quark",
		LocalPath:       root,
		RemotePath:      "/sync",
		Mode:            ModeBidirectional,
		ConflictPolicy:  ConflictKeepBothRenameLocal,
		DeletePolicy:    DeletePropagate,
		ScanIntervalSec: int(scanInterval / time.Second),
		WatchEnabled:    true,
		Enabled:         true,
	})

	sched := NewScheduler(store, backend, nil, WithTickInterval(time.Hour), WithWatcherConfig(WatcherConfig{
		DebounceWindow: time.Hour,
	}))
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	// Run 1: Initial full sync establishes both persisted trees and last_full_scan_at.
	runAndWait(t, sched, "bidi-non-delta")
	if store.lastFullPersisted.Load() == 0 {
		t.Fatalf("expected initial full sync to persist last_full_scan_at")
	}
	photosBefore := backend.listCount("photos/2025")
	docsBefore := backend.listCount("docs")
	backend.mockBackend.seedFile("photos/2025/remote.jpg", []byte("new remote photo"), time.Now())
	sched.mu.Lock()
	tr := sched.tasks["bidi-non-delta"]
	lastPoll := tr.lastPollAt
	lastFullAttempt := tr.lastFullAttemptAt
	sched.mu.Unlock()

	// Mark only docs/new.txt dirty via watcher and trigger watch run in bidirectional mode.
	writeLocalFile(t, root, "docs/new.txt", "fresh-doc")
	sched.watcher.markTaskDirty("bidi-non-delta", filepath.Join(root, "docs", "new.txt"), "docs/new.txt", false)
	if err := sched.RunNow(context.Background(), "bidi-non-delta", TriggerWatch); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sched.WaitTaskIdle(waitCtx, "bidi-non-delta"); err != nil {
		t.Fatal(err)
	}

	if _, ok := backend.readFile("docs/new.txt"); !ok {
		t.Fatalf("docs/new.txt was not uploaded")
	}
	if got := backend.listCount("docs") - docsBefore; got != 1 {
		t.Fatalf("expected 1 targeted List call on dirty dir 'docs', got %d", got)
	}
	if got := backend.listCount("photos/2025") - photosBefore; got != 0 {
		t.Fatalf("unrelated dir 'photos/2025' was re-listed %d times during bidirectional watch sync", got)
	}
	if store.replaceLocalCalls.Load() != 0 || store.replaceRemoteCalls.Load() != 0 {
		t.Fatalf("expected incremental TreeDeltaStore writes, got ReplaceLocal=%d ReplaceRemote=%d",
			store.replaceLocalCalls.Load(), store.replaceRemoteCalls.Load())
	}
	if store.deltaLocalCalls.Load() == 0 || store.deltaRemoteCalls.Load() == 0 {
		t.Fatalf("expected ApplyLocalTreeDelta and ApplyRemoteTreeDelta to be called")
	}
	sched.mu.Lock()
	pollAfterWatch, fullAttemptAfterWatch := tr.lastPollAt, tr.lastFullAttemptAt
	sched.mu.Unlock()
	if pollAfterWatch != lastPoll || fullAttemptAfterWatch != lastFullAttempt {
		t.Fatalf("partial watch advanced scan times: poll %v -> %v, full attempt %v -> %v",
			lastPoll, pollAfterWatch, lastFullAttempt, fullAttemptAfterWatch)
	}

	// Another local change arrives before the next tick, with the remote poll now due.
	sched.mu.Lock()
	tr.lastPollAt = time.Now().Add(-scanInterval)
	sched.mu.Unlock()
	path := writeLocalFile(t, root, "docs/another.txt", "another local change")
	sched.watcher.markTaskDirty("bidi-non-delta", path, "docs/another.txt", false)
	sched.handleWatchDirty("bidi-non-delta")
	waitIdle(t, sched, "bidi-non-delta")
	if data, err := os.ReadFile(filepath.Join(root, "photos/2025/remote.jpg")); err != nil || string(data) != "new remote photo" {
		t.Fatalf("due remote poll missed an unrelated directory: data=%q err=%v", data, err)
	}
	if run := store.lastRun(); run.TriggerType != TriggerWatch || run.LocalScanType != LocalScanIncremental || run.DownloadedCnt != 1 {
		t.Fatalf("expected a watch run with local incremental scan and remote download, got %+v", run)
	}
	sched.mu.Lock()
	pollAfterFull := tr.lastPollAt
	sched.mu.Unlock()
	if !pollAfterFull.After(lastPoll) {
		t.Fatalf("complete remote poll did not advance lastPollAt: %v -> %v", lastPoll, pollAfterFull)
	}
}

func TestIncrementalTreePersistenceAndGlobalFullRescanInterval(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "a.txt", "alpha")

	var listCalls atomic.Int32
	mock := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsDelta:      false,
		SupportsServerMove: true,
		PreferredHash:      provider.HashMD5,
	})
	backend := &spyBackend{
		mockBackend: mock,
		listFn: func(ctx context.Context, dir string) ([]provider.RemoteEntry, error) {
			listCalls.Add(1)
			return mock.List(ctx, dir)
		},
	}

	store := &deltaTrackingStore{
		mockStateStore:     newMockStateStore(),
		fullRescanInterval: 72 * time.Hour, // 3 days global setting
	}
	store.addTask(TaskSpec{
		ID:              "up-watch-3d",
		RemoteID:        "rem-123",
		LocalPath:       root,
		RemotePath:      "/backup",
		Mode:            ModeUploadOnly,
		ConflictPolicy:  ConflictLocalWins,
		DeletePolicy:    DeletePropagate,
		ScanIntervalSec: 1800,
		WatchEnabled:    true,
		Enabled:         true,
	})

	sched := NewScheduler(store, backend, nil, WithTickInterval(time.Hour))
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	// Run 1: Initial full sync.
	runAndWait(t, sched, "up-watch-3d")
	listsAfterInit := listCalls.Load()
	runsAfterInit := len(store.runs)

	// 1 hour later (past ScanIntervalSec=1800s, but within global 3-day full rescan interval):
	// upload_only with healthy watch MUST NOT trigger a full scan!
	sched.mu.Lock()
	sched.tasks["up-watch-3d"].lastFullAt = time.Now().Add(-time.Hour)
	sched.mu.Unlock()
	sched.triggerDueTasks(time.Now())
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sched.WaitTaskIdle(waitCtx, "up-watch-3d"); err != nil {
		t.Fatal(err)
	}
	if len(store.runs) != runsAfterInit {
		t.Fatalf("upload_only+watch task unexpectedly triggered scheduled full scan after 1h (runs=%d, want %d)",
			len(store.runs), runsAfterInit)
	}

	// 4 days later (past global 3-day full rescan interval):
	// MUST trigger a full reconciliation rescan and update last_full_scan_at!
	prevPersistedFull := store.lastFullPersisted.Load()
	sched.mu.Lock()
	sched.tasks["up-watch-3d"].lastFullAt = time.Now().Add(-96 * time.Hour)
	sched.mu.Unlock()
	sched.triggerDueTasks(time.Now())
	if err := sched.WaitTaskIdle(waitCtx, "up-watch-3d"); err != nil {
		t.Fatal(err)
	}
	if len(store.runs) != runsAfterInit+1 {
		t.Fatalf("expected 1 scheduled full rescan after 4 days, got runs=%d", len(store.runs))
	}
	if listCalls.Load() <= listsAfterInit {
		t.Fatalf("expected full remote BFS List calls after 4 days")
	}
	if store.lastFullPersisted.Load() < prevPersistedFull {
		t.Fatalf("expected last_full_scan_at to advance")
	}
}
