package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// batchCountingBackend wraps the in-memory backend with real batch capability
// and counts every Backend-level call so tests can compare request volume.
type batchCountingBackend struct {
	*mockBackend

	calls            atomic.Int64
	batchDeleteCalls atomic.Int64
	batchMoveCalls   atomic.Int64

	mu            sync.Mutex
	retryableOnce map[string]bool
	nonRetryable  map[string]bool
}

func newBatchCountingBackend(caps provider.Capabilities) *batchCountingBackend {
	return &batchCountingBackend{
		mockBackend:   newMockBackend(caps),
		retryableOnce: make(map[string]bool),
		nonRetryable:  make(map[string]bool),
	}
}

// OpenBackend must return the wrapper (not the embedded mock) so the executor
// sees the batch capability and counters.
func (b *batchCountingBackend) OpenBackend(_ context.Context, _, _ string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *batchCountingBackend) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	b.calls.Add(1)
	return b.mockBackend.List(ctx, remotePath)
}

func (b *batchCountingBackend) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	b.calls.Add(1)
	return b.mockBackend.Stat(ctx, remotePath)
}

func (b *batchCountingBackend) Delete(ctx context.Context, remotePath string) error {
	b.calls.Add(1)
	return b.mockBackend.Delete(ctx, remotePath)
}

func (b *batchCountingBackend) Move(ctx context.Context, srcPath, dstPath string) error {
	b.calls.Add(1)
	return b.mockBackend.Move(ctx, srcPath, dstPath)
}

func (b *batchCountingBackend) BatchDeleteLimit() int { return 100 }

func (b *batchCountingBackend) BatchMoveLimit() int { return 100 }

func (b *batchCountingBackend) BatchDeleteIfUnchanged(ctx context.Context, reqs []provider.BatchDeleteRequest) []error {
	b.calls.Add(1)
	b.batchDeleteCalls.Add(1)

	b.mu.Lock()
	defer b.mu.Unlock()
	errs := make([]error, len(reqs))
	for i, req := range reqs {
		if b.nonRetryable[req.Path] {
			errs[i] = fmt.Errorf("%w: %q", provider.ErrRemoteChanged, req.Path)
			continue
		}
		if b.retryableOnce[req.Path] {
			delete(b.retryableOnce, req.Path)
			errs[i] = errors.New("transient network error")
			continue
		}
		if err := b.mockBackend.Delete(ctx, req.Path); err != nil && !errors.Is(err, provider.ErrNotFound) {
			errs[i] = err
		}
	}
	return errs
}

func (b *batchCountingBackend) BatchMoveIfUnchanged(ctx context.Context, reqs []provider.BatchMoveRequest) []provider.BatchMoveResult {
	b.calls.Add(1)
	b.batchMoveCalls.Add(1)

	out := make([]provider.BatchMoveResult, len(reqs))
	for i, req := range reqs {
		if err := b.mockBackend.Move(ctx, req.Src, req.Dst); err != nil {
			out[i].Err = err
			continue
		}
		entry, err := b.mockBackend.Stat(ctx, req.Dst)
		if err != nil {
			out[i].Err = err
			continue
		}
		entry.RelPath = req.Dst
		out[i].Entry = entry
	}
	return out
}

func newBatchTestBackend() *batchCountingBackend {
	return newBatchCountingBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 4,
	})
}

// TestBatchDeleteThousandFilesReducesRequests verifies that 1000 remote
// deletions are submitted in batches of RemoteBatchSize instead of one request
// per file (>90% fewer Backend calls).
func TestBatchDeleteThousandFilesReducesRequests(t *testing.T) {
	const total = 1000
	localRoot := t.TempDir()
	store := newMockStateStore()
	sink := &mockEventSink{}
	backend := newBatchTestBackend()

	paths := make([]string, 0, total)
	for i := 0; i < total; i++ {
		rel := fmt.Sprintf("f_%04d.txt", i)
		paths = append(paths, writeLocalFile(t, localRoot, rel, fmt.Sprintf("payload-%d", i)))
	}

	store.addTask(TaskSpec{
		ID:                  "task-batch-del",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/batch",
		Mode:                ModeUploadOnly,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		Concurrency:         4,
		MassDeleteThreshold: 2.0,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	runAndWait(t, sched, "task-batch-del")
	if got := len(backend.listPaths()); got != total {
		t.Fatalf("uploads: remote count = %d, want %d", got, total)
	}

	for _, abs := range paths {
		if err := os.Remove(abs); err != nil {
			t.Fatalf("remove %q: %v", abs, err)
		}
	}

	before := backend.calls.Load()
	runAndWait(t, sched, "task-batch-del")
	run := store.lastRun()
	if run.Status != RunStatusSuccess || run.DeletedCnt != total {
		t.Fatalf("delete run = status %q deleted %d, want success/%d", run.Status, run.DeletedCnt, total)
	}
	if got := len(backend.listPaths()); got != 0 {
		t.Fatalf("remote files left after batch delete: %d", got)
	}

	requests := backend.calls.Load() - before
	if got := backend.batchDeleteCalls.Load(); got != total/100 {
		t.Fatalf("batch delete calls = %d, want %d (1000/100)", got, total/100)
	}
	// A per-file path needs at least one request per file; require >90% fewer.
	if requests >= total/10 {
		t.Fatalf("request count = %d, want < %d (>90%% reduction)", requests, total/10)
	}

	store.mu.Lock()
	remaining := len(store.baselines["task-batch-del"])
	store.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("baseline still has %d deleted files", remaining)
	}
}

// TestBatchDeletePartialFailureRetriesAndCommits verifies that retryable batch
// failures fall back to per-item retries, non-retryable ones are marked failed,
// and successful deletions are removed from the baseline.
func TestBatchDeletePartialFailureRetriesAndCommits(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	sink := &mockEventSink{}
	backend := newBatchTestBackend()

	files := []string{"a.txt", "b.txt", "c.txt"}
	abs := make([]string, 0, len(files))
	for _, rel := range files {
		abs = append(abs, writeLocalFile(t, localRoot, rel, "payload-"+rel))
	}

	store.addTask(TaskSpec{
		ID:                  "task-batch-partial",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/partial",
		Mode:                ModeUploadOnly,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		Concurrency:         2,
		MassDeleteThreshold: 2.0,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	runAndWait(t, sched, "task-batch-partial")
	for _, path := range abs {
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove %q: %v", path, err)
		}
	}

	backend.mu.Lock()
	backend.retryableOnce["b.txt"] = true
	backend.nonRetryable["c.txt"] = true
	backend.mu.Unlock()

	runAndWait(t, sched, "task-batch-partial")
	run := store.lastRun()
	if run.Status != RunStatusPartial || run.DeletedCnt != 2 || run.FailedCnt != 1 {
		t.Fatalf("partial run = status %q deleted %d failed %d, want partial/2/1",
			run.Status, run.DeletedCnt, run.FailedCnt)
	}

	if _, ok := backend.readFile("a.txt"); ok {
		t.Fatal("a.txt should have been deleted")
	}
	if _, ok := backend.readFile("b.txt"); ok {
		t.Fatal("b.txt should have been deleted by the per-item retry")
	}
	if _, ok := backend.readFile("c.txt"); !ok {
		t.Fatal("c.txt should have been kept after a non-retryable failure")
	}

	store.mu.Lock()
	base := store.baselines["task-batch-partial"]
	_, hasA := base["a.txt"]
	_, hasB := base["b.txt"]
	_, hasC := base["c.txt"]
	store.mu.Unlock()
	if hasA || hasB {
		t.Fatalf("baseline for deleted files was not removed (a=%v b=%v)", hasA, hasB)
	}
	if !hasC {
		t.Fatal("baseline for the failed file should be retained")
	}
}

// TestDeleteWithoutBatchCapabilityUnchanged verifies that backends which do not
// implement BatchDeleter keep the original per-item behavior.
func TestDeleteWithoutBatchCapabilityUnchanged(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	sink := &mockEventSink{}
	backend := newCountingPlainBackend()

	files := []string{"a.txt", "b.txt", "c.txt"}
	abs := make([]string, 0, len(files))
	for _, rel := range files {
		abs = append(abs, writeLocalFile(t, localRoot, rel, "payload-"+rel))
	}

	store.addTask(TaskSpec{
		ID:                  "task-nobatch",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/nobatch",
		Mode:                ModeUploadOnly,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		Concurrency:         2,
		MassDeleteThreshold: 2.0,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	runAndWait(t, sched, "task-nobatch")
	for _, path := range abs {
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove %q: %v", path, err)
		}
	}

	before := backend.calls.Load()
	runAndWait(t, sched, "task-nobatch")
	run := store.lastRun()
	if run.Status != RunStatusSuccess || run.DeletedCnt != len(files) {
		t.Fatalf("run = status %q deleted %d, want success/%d", run.Status, run.DeletedCnt, len(files))
	}
	if got := backend.calls.Load() - before; got < int64(len(files)) {
		t.Fatalf("per-item backend calls = %d, want >= %d", got, len(files))
	}
	if got := len(backend.listPaths()); got != 0 {
		t.Fatalf("remote files left: %d", got)
	}
}

func TestSingleRemoteDeleteRetriesBaselineCommit(t *testing.T) {
	root := t.TempDir()
	path := writeLocalFile(t, root, "deleted.txt", "remove this file")
	store := &deleteCommitRetryStore{mockStateStore: newMockStateStore()}
	backend := newCountingPlainBackend()
	const taskID = "delete-commit-retry"
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: root, RemotePath: "/backup",
		Mode: ModeUploadOnly, ConflictPolicy: ConflictKeepBothRenameLocal, DeletePolicy: DeletePropagate,
		MassDeleteThreshold: 2.0, Enabled: true,
	})
	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()
	sched.executor.retryBaseBackoff = time.Millisecond
	runAndWait(t, sched, taskID)
	if _, ok := backend.readFile("deleted.txt"); !ok {
		t.Fatal("initial run did not upload the file")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, sched, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DeletedCnt != 1 || run.FailedCnt != 0 {
		t.Fatalf("expected one successful deletion, got %+v", run)
	}
	if calls, commits := backend.deleteCalls.Load(), store.deleteCommits.Load(); calls != 1 || commits != 2 {
		t.Fatalf("remote delete calls = %d, baseline commit attempts = %d, want 1 and 2", calls, commits)
	}
	if _, ok := backend.readFile("deleted.txt"); ok {
		t.Fatal("remote file still exists")
	}
	baseline, err := store.LoadBaseline(t.Context(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := baseline["deleted.txt"]; ok {
		t.Fatal("baseline still contains the deleted file")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	var deleteLogs []TransferLogEntry
	for _, log := range store.logs {
		if log.ActionType == string(ActionDeleteRemote) {
			deleteLogs = append(deleteLogs, log)
		}
	}
	if len(deleteLogs) != 1 || deleteLogs[0].Status != "ok" {
		t.Fatalf("expected one successful delete log, got %+v", deleteLogs)
	}
}

type deleteCommitRetryStore struct {
	*mockStateStore
	deleteCommits atomic.Int32
}

func (s *deleteCommitRetryStore) CommitFileBaseline(ctx context.Context, taskID string, upsert *BaselineEntry, deletePath string, log TransferLogEntry) error {
	if log.ActionType == string(ActionDeleteRemote) && log.Status == "ok" && s.deleteCommits.Add(1) == 1 {
		return errors.New("temporary baseline commit failure")
	}
	return s.mockStateStore.CommitFileBaseline(ctx, taskID, upsert, deletePath, log)
}

type countingPlainBackend struct {
	*mockBackend
	calls       atomic.Int64
	deleteCalls atomic.Int32
}

func newCountingPlainBackend() *countingPlainBackend {
	return &countingPlainBackend{mockBackend: newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 2,
	})}
}

func (b *countingPlainBackend) OpenBackend(_ context.Context, _, _ string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *countingPlainBackend) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	b.calls.Add(1)
	return b.mockBackend.List(ctx, remotePath)
}

func (b *countingPlainBackend) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	b.calls.Add(1)
	return b.mockBackend.Stat(ctx, remotePath)
}

func (b *countingPlainBackend) Delete(ctx context.Context, remotePath string) error {
	b.calls.Add(1)
	b.deleteCalls.Add(1)
	return b.mockBackend.Delete(ctx, remotePath)
}

// TestBatchMoveGroupsReparents verifies that plain same-name reparents are
// submitted through BatchMover while final paths and counters stay correct.
func TestBatchMoveGroupsReparents(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	sink := &mockEventSink{}
	backend := newBatchTestBackend()

	for _, dir := range []string{"a", "b"} {
		if err := os.MkdirAll(filepath.Join(localRoot, dir), 0o755); err != nil {
			t.Fatalf("mkdir %q: %v", dir, err)
		}
	}
	const total = 6
	oldPaths := make([]string, 0, total)
	for i := 0; i < total; i++ {
		rel := fmt.Sprintf("a/f_%d.txt", i)
		oldPaths = append(oldPaths, writeLocalFile(t, localRoot, rel, fmt.Sprintf("payload-%d", i)))
	}

	store.addTask(TaskSpec{
		ID:                  "task-batch-move",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/mv",
		Mode:                ModeBidirectional,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		Concurrency:         4,
		MassDeleteThreshold: 0.9,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	runAndWait(t, sched, "task-batch-move")
	for _, rel := range []string{"a/f_0.txt", "a/f_1.txt", "a/f_2.txt", "a/f_3.txt", "a/f_4.txt", "a/f_5.txt"} {
		if _, ok := backend.readFile(rel); !ok {
			t.Fatalf("run1 missing remote %q", rel)
		}
	}

	for i := 0; i < total; i++ {
		src := filepath.Join(localRoot, "a", fmt.Sprintf("f_%d.txt", i))
		dst := filepath.Join(localRoot, "b", fmt.Sprintf("f_%d.txt", i))
		if err := os.Rename(src, dst); err != nil {
			t.Fatalf("rename %q -> %q: %v", src, dst, err)
		}
	}

	runAndWait(t, sched, "task-batch-move")
	run := store.lastRun()
	if run.Status != RunStatusSuccess || run.MovedCnt != total {
		t.Fatalf("move run = status %q moved %d, want success/%d", run.Status, run.MovedCnt, total)
	}
	if got := backend.batchMoveCalls.Load(); got == 0 {
		t.Fatal("expected at least one BatchMoveIfUnchanged call")
	}
	for i := 0; i < total; i++ {
		if _, ok := backend.readFile(fmt.Sprintf("b/f_%d.txt", i)); !ok {
			t.Fatalf("remote move did not land at b/f_%d.txt", i)
		}
	}
}
