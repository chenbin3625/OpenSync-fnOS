package engine

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/rclone/rclone/backend/onedrive/quickxorhash"
)

// --- ActionCommitStore & commitWithRetry tests ---

type fakeActionCommitStore struct {
	*mockStateStore
	mu              sync.Mutex
	inserted        []ActionRecord
	states          map[int64]string
	stateCalls      map[int64][]string
	commitCalls     atomic.Int32
	deferCalls      atomic.Int32
	deferredRunID   string
	deferredReason  string
	failCommitCount atomic.Int32
	failCommitErr   error
}

func newFakeActionCommitStore() *fakeActionCommitStore {
	return &fakeActionCommitStore{
		mockStateStore: newMockStateStore(),
		states:         make(map[int64]string),
		stateCalls:     make(map[int64][]string),
	}
}

func (s *fakeActionCommitStore) InsertSyncActions(_ context.Context, _ string, _ string, actions []ActionRecord) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]int64, len(actions))
	for i, a := range actions {
		id := int64(len(s.inserted) + 1)
		a.ID = id
		s.inserted = append(s.inserted, a)
		s.states[id] = a.State
		ids[i] = id
	}
	return ids, nil
}

func (s *fakeActionCommitStore) UpdateSyncActionState(_ context.Context, actionID int64, state, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[actionID] = state
	s.stateCalls[actionID] = append(s.stateCalls[actionID], state)
	return nil
}

func (s *fakeActionCommitStore) CommitActionResult(ctx context.Context, taskID string, actionID int64, upsert *BaselineEntry, deletePath string, log TransferLogEntry) error {
	n := s.commitCalls.Add(1)
	if n <= s.failCommitCount.Load() {
		if s.failCommitErr != nil {
			return s.failCommitErr
		}
		return errors.New("database is locked")
	}
	if err := s.mockStateStore.CommitFileBaseline(ctx, taskID, upsert, deletePath, log); err != nil {
		return err
	}
	s.mu.Lock()
	s.states[actionID] = "done"
	s.mu.Unlock()
	return nil
}

func (s *fakeActionCommitStore) DeferPendingSyncActions(_ context.Context, runID, reason string) error {
	s.deferCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deferredRunID = runID
	s.deferredReason = reason
	for id, st := range s.states {
		if st == "pending" {
			s.states[id] = "skipped"
		}
	}
	return nil
}

func TestW2BatchDeleteAndMoveCommitWithRetryIgnoresAbort(t *testing.T) {
	dir := t.TempDir()
	root, err := openLocalRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// 1. Batch delete commits via commitWithRetry even when execCtx is cancelled and rate limit tripped.
	storeDel := newFakeActionCommitStore()
	storeDel.failCommitCount.Store(1)
	backendDel := newBatchTestBackend()
	backendDel.seedFile("a.txt", []byte("hi"), time.Now())
	execDel := NewExecutor(storeDel, nil, nil, nil, nil, nil)
	execDel.retryBaseBackoff = time.Millisecond
	ctxDel, cancelDel := context.WithCancel(context.Background())
	stDel := &execState{
		exec:              execDel,
		actionStore:       storeDel,
		actionCommitStore: storeDel,
		task:              TaskSpec{ID: "t1", LocalPath: dir, Mode: ModeUploadOnly},
		run:               &RunRecord{ID: "r1", TaskID: "t1"},
		backend:           backendDel,
		localRoot:         root,
		caps:              backendDel.Capabilities(),
		remoteSnap: map[string]RemoteEntry{
			"a.txt": {RelPath: "a.txt", EntryType: EntryFile, RemoteID: "id-a", Size: 2},
		},
		baseline:         map[string]BaselineEntry{"a.txt": {RelPath: "a.txt", EntryType: EntryFile}},
		failedPaths:      make(map[string]bool),
		rateLimitTripped: true,
		execCtx:          context.Background(),
		execCancel:       cancelDel,
		commitCtx:        context.WithoutCancel(ctxDel),
	}
	cancelDel()
	// Confirm abort is active? Use a fresh cancelled execCtx.
	execCtx, execCancel := context.WithCancel(context.Background())
	execCancel()
	stDel.execCtx = execCtx
	stDel.execCancel = execCancel

	var delDone bool
	if err := stDel.commitWithRetry(func() error {
		return stDel.commitRemoteDelete(1, &delDone, Action{Type: ActionDeleteRemote, RelPath: "a.txt", EntryType: EntryFile}, time.Now())
	}); err != nil {
		t.Fatalf("commitWithRetry failed despite transient error on commitCtx: %v", err)
	}
	if !delDone || storeDel.commitCalls.Load() != 2 {
		t.Fatalf("delDone=%v commitCalls=%d, want true/2", delDone, storeDel.commitCalls.Load())
	}

	// 2. Batch move passes &moved on retry so Stat is NOT called again.
	storeMv := newFakeActionCommitStore()
	storeMv.failCommitCount.Store(1)
	backendMv := newBatchTestBackend()
	backendMv.seedFile("a/f.txt", []byte("move"), time.Now())
	statBefore := backendMv.calls.Load()
	execMv := NewExecutor(storeMv, nil, nil, nil, nil, nil)
	execMv.retryBaseBackoff = time.Millisecond
	stMv := &execState{
		exec:              execMv,
		actionStore:       storeMv,
		actionCommitStore: storeMv,
		task:              TaskSpec{ID: "t2", LocalPath: dir, Mode: ModeUploadOnly},
		run:               &RunRecord{ID: "r2", TaskID: "t2"},
		backend:           backendMv,
		localRoot:         root,
		caps:              backendMv.Capabilities(),
		remoteSnap: map[string]RemoteEntry{
			"a/f.txt": {RelPath: "a/f.txt", EntryType: EntryFile, RemoteID: "id-f", Size: 4},
		},
		baseline:    map[string]BaselineEntry{"a/f.txt": {RelPath: "a/f.txt", EntryType: EntryFile, RemoteID: "id-f"}},
		failedPaths: make(map[string]bool),
		execCtx:     context.Background(),
		execCancel:  func() {},
		commitCtx:   context.Background(),
	}
	qa := queuedAction{id: 1, action: Action{Type: ActionMoveRemote, RelPath: "a/f.txt", TargetPath: "b/f.txt", EntryType: EntryFile, Phase: PhaseMove}}
	if failed := stMv.runRemoteMoveBatch([]queuedAction{qa}, make(map[string]bool)); len(failed) != 0 {
		t.Fatalf("runRemoteMoveBatch failed=%+v", failed)
	}
	// Only 1 batch call + 1 internal mock Stat inside BatchMoveIfUnchanged; no extra Stat on commit retry.
	if got := backendMv.calls.Load() - statBefore; got != 1 {
		t.Fatalf("backend calls during batch move retry = %d, want 1 (no extra Stat)", got)
	}
	if storeMv.commitCalls.Load() != 2 {
		t.Fatalf("commitCalls = %d, want 2", storeMv.commitCalls.Load())
	}
	storeMv.mu.Lock()
	doneCalls := storeMv.stateCalls[1]
	storeMv.mu.Unlock()
	for _, s := range doneCalls {
		if s == "done" {
			t.Fatalf("redundant UpdateSyncActionState(done) called when CommitActionResult succeeded: %v", doneCalls)
		}
	}
}

func TestW2ActionCommitStoreDefersPendingInBulk(t *testing.T) {
	dir := t.TempDir()
	root, err := openLocalRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	store := newFakeActionCommitStore()
	backend := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	ids, _ := store.InsertSyncActions(context.Background(), "run-bulk", "t", []ActionRecord{
		{State: "pending"}, {State: "pending"}, {State: "pending"},
	})
	st := &execState{
		exec:              exec,
		actionStore:       store,
		actionCommitStore: store,
		task:              TaskSpec{ID: "t", LocalPath: dir},
		run:               &RunRecord{ID: "run-bulk", TaskID: "t"},
		backend:           backend,
		localRoot:         root,
		rateLimitTripped:  true,
		execCtx:           context.Background(),
		execCancel:        func() {},
		commitCtx:         context.Background(),
	}
	items := []queuedAction{{id: ids[0]}, {id: ids[1]}, {id: ids[2]}}
	st.deferPending(items)
	st.deferPending(items)
	if got := store.deferCalls.Load(); got != 1 {
		t.Fatalf("DeferPendingSyncActions calls = %d, want 1", got)
	}
	if store.states[ids[0]] != "skipped" || store.states[ids[2]] != "skipped" {
		t.Fatalf("expected all pending actions skipped, got %+v", store.states)
	}
}

func TestW2NoteBatchRateLimitPicksMaxRetryAfter(t *testing.T) {
	pacer := provider.NewAdaptivePacer(10, 0)
	st := &execState{pacer: pacer}
	st.noteBatchRateLimit([]error{
		&provider.RateLimitError{RetryAfter: 2 * time.Second},
		errors.New("other error"),
		&provider.RateLimitError{RetryAfter: 12 * time.Second},
		&provider.RateLimitError{RetryAfter: 4 * time.Second},
	})
	rem := pacer.CooldownRemaining()
	if rem < 11*time.Second || rem > 15500*time.Millisecond {
		t.Fatalf("cooldown remaining = %v, want ~12s..15s (max RetryAfter + jitter)", rem)
	}
}

func TestW2BatchPathsRelatedAndSelectFileRetriesCaseInsensitive(t *testing.T) {
	if !batchPathsRelated("Docs/Sub", "docs/sub/a.txt", true) {
		t.Fatal("expected case-insensitive prefix match")
	}
	if batchPathsRelated("Docs/Sub", "docs/sub/a.txt", false) {
		t.Fatal("expected case-sensitive mismatch")
	}
	diff := DiffResult{
		Actions: []Action{
			{Type: ActionDeleteRemote, RelPath: "Docs/Old", EntryType: EntryDir},
			{Type: ActionUpload, RelPath: "docs/old/file.txt", EntryType: EntryFile},
			{Type: ActionUpload, RelPath: "docs/other/file.txt", EntryType: EntryFile},
		},
	}
	selected := selectFileRetries(diff, map[string]ActionType{
		"docs/old/file.txt":   ActionUpload,
		"docs/other/file.txt": ActionUpload,
	}, true)
	if len(selected.Actions) != 1 || selected.Actions[0].RelPath != "docs/other/file.txt" {
		t.Fatalf("unexpected selected retries: %+v", selected.Actions)
	}
}

func TestW2MoveCountsAfterCommitAndSkipsRedundantStat(t *testing.T) {
	dir := t.TempDir()
	writeLocalFile(t, dir, "old.txt", "data")
	root, err := openLocalRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// 1. MoveLocal must not increment MovedCnt when commit fails.
	store := newFakeActionCommitStore()
	store.failCommitCount.Store(5)
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	st := &execState{
		exec:              exec,
		actionStore:       store,
		actionCommitStore: store,
		task:              TaskSpec{ID: "t", LocalPath: dir, Mode: ModeBidirectional},
		run:               &RunRecord{ID: "r", TaskID: "t"},
		localRoot:         root,
		baseline:          map[string]BaselineEntry{"old.txt": {RelPath: "old.txt", EntryType: EntryFile}},
		failedPaths:       make(map[string]bool),
		execCtx:           context.Background(),
		execCancel:        func() {},
		commitCtx:         context.Background(),
	}
	var applied, done bool
	err = st.execMoveLocalWithDone(Action{Type: ActionMoveLocal, RelPath: "old.txt", TargetPath: "new.txt", EntryType: EntryFile}, time.Now(), nil, &applied, 1, &done)
	if err == nil || st.run.MovedCnt != 0 {
		t.Fatalf("expected commit error with MovedCnt=0, got err=%v moved=%d", err, st.run.MovedCnt)
	}

	// 2. MoveRemote skips redundant pre-MoveIfUnchanged Stat RPCs when src has version metadata and dst is free.
	backend := newCountingPlainBackend()
	backend.seedFile("src.txt", []byte("abc"), time.Now())
	remStat, _ := backend.mockBackend.Stat(context.Background(), "src.txt")
	store2 := newFakeActionCommitStore()
	exec2 := NewExecutor(store2, nil, nil, nil, nil, nil)
	st2 := &execState{
		exec:              exec2,
		actionStore:       store2,
		actionCommitStore: store2,
		task:              TaskSpec{ID: "t2", LocalPath: dir, Mode: ModeUploadOnly},
		run:               &RunRecord{ID: "r2", TaskID: "t2"},
		backend:           backend,
		localRoot:         root,
		caps:              backend.Capabilities(),
		remoteSnap: map[string]RemoteEntry{
			"src.txt": {RelPath: "src.txt", EntryType: EntryFile, RemoteID: remStat.RemoteID, Size: 3, ModTimeNs: remStat.ModTime.UnixNano(), ETag: remStat.ETag},
		},
		baseline:    map[string]BaselineEntry{"src.txt": {RelPath: "src.txt", EntryType: EntryFile, RemoteID: remStat.RemoteID}},
		failedPaths: make(map[string]bool),
		execCtx:     context.Background(),
		execCancel:  func() {},
		commitCtx:   context.Background(),
	}
	before := backend.calls.Load()
	var rApplied, rDone bool
	if err := st2.execMoveRemoteWithDone(Action{Type: ActionMoveRemote, RelPath: "src.txt", TargetPath: "dst.txt", EntryType: EntryFile}, time.Now(), nil, &rApplied, 1, &rDone); err != nil {
		t.Fatalf("execMoveRemote: %v", err)
	}
	// MoveIfUnchanged checks src (1 Stat) + dst (1 Stat) + finishRemoteMove (1 Stat) = 3 total.
	// Without the fix, two extra pre-MoveIfUnchanged verifyRemoteVersion calls made it 5.
	if got := backend.calls.Load() - before; got != 3 {
		t.Fatalf("execMoveRemote backend calls = %d, want 3", got)
	}
}

func TestW2PublishDownloadPreservesTempFileOnTransientError(t *testing.T) {
	dir := t.TempDir()
	root, err := openLocalRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	base := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})
	base.seedFile("doc.txt", []byte("hello-world"), time.Now())
	rem, _ := base.Stat(context.Background(), "doc.txt")
	flaky := &transientStatBackend{mockBackend: base}

	exec := NewExecutor(newMockStateStore(), nil, nil, nil, nil, nil)
	st := &execState{
		exec:      exec,
		task:      TaskSpec{ID: "t", LocalPath: dir, Mode: ModeDownloadOnly},
		run:       &RunRecord{ID: "r", TriggerType: TriggerFileRetry},
		backend:   flaky,
		localRoot: root,
		caps:      base.Capabilities(),
		remoteSnap: map[string]RemoteEntry{
			"doc.txt": {
				RelPath: "doc.txt", EntryType: EntryFile, RemoteID: rem.RemoteID,
				Size: rem.Size, ModTimeNs: rem.ModTime.UnixNano(), HashAlgo: string(provider.HashMD5), Hash: rem.Hash, ETag: rem.ETag,
			},
		},
		execCtx:    context.Background(),
		execCancel: func() {},
		commitCtx:  context.Background(),
	}
	staged, err := st.stageDownload("doc.txt", ".")
	if err != nil {
		t.Fatalf("stageDownload: %v", err)
	}
	flaky.failNext.Store(true)
	if _, _, err := st.publishDownload("doc.txt", true, staged, false); err == nil {
		t.Fatal("expected transient verifyRemoteVersion error")
	}
	if _, statErr := root.Lstat(staged.name); statErr != nil {
		t.Fatalf("expected completed temp file to be preserved on transient error: %v", statErr)
	}
	// Retry reuses completed temp file without re-downloading.
	opensBefore := flaky.openCalls.Load()
	reused, err := st.stageDownload("doc.txt", ".")
	if err != nil {
		t.Fatalf("second stageDownload: %v", err)
	}
	if flaky.openCalls.Load() != opensBefore || reused.name != staged.name {
		t.Fatalf("expected temp file reuse without Open, openCalls delta=%d", flaky.openCalls.Load()-opensBefore)
	}
}

type transientStatBackend struct {
	*mockBackend
	failNext  atomic.Bool
	openCalls atomic.Int32
}

func (b *transientStatBackend) Stat(ctx context.Context, rel string) (provider.RemoteEntry, error) {
	if b.failNext.Swap(false) {
		return provider.RemoteEntry{}, errors.New("temporary 503")
	}
	return b.mockBackend.Stat(ctx, rel)
}

func (b *transientStatBackend) Open(ctx context.Context, rel string, offset int64) (io.ReadCloser, error) {
	b.openCalls.Add(1)
	return b.mockBackend.Open(ctx, rel, offset)
}

// --- transfer_capacity.go tests ---

func TestW2TransferCapacityCoarseChunksCacheAndCloudSingleFlight(t *testing.T) {
	dir := t.TempDir()
	opened, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()

	var samples atomic.Int32
	g := newTransferCapacityGuard()
	g.sample = func(*os.File) (uint64, int64, error) {
		samples.Add(1)
		return 42, 64 << 20, nil
	}
	res, err := g.reserveLocal(opened, "test", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer res.release()

	var dst bytes.Buffer
	cw := &spaceCheckedWriter{reservation: res, w: &dst}
	chunk := bytes.Repeat([]byte("x"), 64<<10)
	for i := 0; i < 40; i++ {
		if _, err := cw.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	// 2.5 MiB written with 4 MiB coarse reservation and 200ms cache: only 1 sample call (initial reserveLocal populates cache).
	if got := samples.Load(); got != 1 {
		t.Fatalf("sample calls = %d, want 1 (coarse chunk growth + per-dev cache)", got)
	}
	if res.remainingBytes() != (4<<20)-(2<<20) {
		t.Fatalf("remaining after 2 MiB flush = %d, want %d", res.remainingBytes(), (4<<20)-(2<<20))
	}
	cw.flush()
	if res.remainingBytes() != (4<<20)-(40*64<<10) {
		t.Fatalf("remaining after final flush = %d, want %d", res.remainingBytes(), (4<<20)-(40*64<<10))
	}
	res.release()
	if res.remainingBytes() != 0 {
		t.Fatalf("remaining after release = %d, want 0", res.remainingBytes())
	}

	// Cloud quota singleflight + no reason overwrite on cancelled ctx + gen prevents double-subtraction.
	started := make(chan struct{})
	proceed := make(chan struct{})
	qb := &quotaCountingBackend{
		mockBackend: newMockBackend(provider.Capabilities{}),
		freeSpace:   1000,
		onQuery: func(ctx context.Context) (int64, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-proceed:
				return 1000, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		},
	}
	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, errs[idx] = g.cloudReading(context.Background(), "rem-sf", qb, 0, 0, readQuota)
		}(i)
	}
	<-started
	time.Sleep(15 * time.Millisecond)
	close(proceed)
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("singleflight caller %d err = %v", i, e)
		}
	}
	if got := qb.calls.Load(); got != 1 {
		t.Fatalf("FreeSpace calls = %d, want 1 (singleflight)", got)
	}

	// Cancelled ctx must not overwrite existing empty reason.
	val, _ := g.cloud.Load("rem-sf")
	cc := val.(*cloudCapacity)
	cc.mu.Lock()
	cc.checked = time.Time{} // force refresh attempt
	cc.mu.Unlock()
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := g.cloudReading(cctx, "rem-sf", qb, 0, 0, readQuota); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	cc.mu.Lock()
	reason := cc.reason
	cc.mu.Unlock()
	if reason != "" {
		t.Fatalf("cancelled ctx overwrote c.reason with %q", reason)
	}
}

type quotaCountingBackend struct {
	*mockBackend
	freeSpace int64
	calls     atomic.Int32
	onQuery   func(context.Context) (int64, error)
}

func (b *quotaCountingBackend) FreeSpace(ctx context.Context) (int64, error) {
	b.calls.Add(1)
	if b.onQuery != nil {
		return b.onQuery(ctx)
	}
	return b.freeSpace, nil
}

// --- hash_cache.go & throttle.go tests ---

func TestW2HashCacheNoDropAndDedupsScanDuringUpload(t *testing.T) {
	cache := NewLocalHashCache(100)
	fiKey := localHashKey{dev: 1, ino: 2, size: 10, mtimeNs: 3, ctimeNs: 4, algo: provider.HashMD5}

	// 1. Finished upload flight must be picked deterministically (100/100 times, never dropped).
	for i := 0; i < 100; i++ {
		done := make(chan struct{})
		close(done)
		plan := &uploadHashPlan{
			ctx:         context.Background(),
			cache:       cache,
			primary:     provider.HashMD5,
			waitPrimary: &localHashFlight{done: done, sum: "abc123", ok: true, upload: true},
		}
		if got := plan.finish([]byte{}); got != "abc123" {
			t.Fatalf("iteration %d: dropped finished upload hash, got %q", i, got)
		}
	}

	// 2. UnthrottledReaderAt bypass (sum == nil) must NOT increment passes.
	before := cache.Passes()
	f := &localHashFlight{done: make(chan struct{}), upload: true}
	cache.mu.Lock()
	cache.inflight[fiKey] = f
	cache.mu.Unlock()
	bypassPlan := &uploadHashPlan{
		ctx:     context.Background(),
		cache:   cache,
		primary: provider.HashMD5,
		algos:   []provider.HashAlgo{provider.HashMD5},
		keys:    []localHashKey{fiKey},
		flights: []*localHashFlight{f},
		hasher:  &multiHasher{hs: []hash.Hash{}},
	}
	_ = bypassPlan.finish(nil)
	if cache.Passes() != before {
		t.Fatalf("passes incremented on bypassed upload: %d -> %d", before, cache.Passes())
	}

	// 3. Concurrent scan-time callers during an active upload flight are deduplicated to 1 pass.
	uploadFlight := &localHashFlight{done: make(chan struct{}), upload: true}
	cache.mu.Lock()
	cache.inflight[fiKey] = uploadFlight
	cache.mu.Unlock()

	var fnCalls atomic.Int32
	scanStarted := make(chan struct{})
	scanRelease := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]string, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sum, ok, err := cache.compute(context.Background(), fiKey, func() (string, bool, error) {
				if fnCalls.Add(1) == 1 {
					close(scanStarted)
					<-scanRelease
				}
				return "deadbeef", true, nil
			})
			if err != nil || !ok {
				t.Errorf("caller %d ok=%v err=%v", idx, ok, err)
			}
			results[idx] = sum
		}(i)
	}
	<-scanStarted
	time.Sleep(15 * time.Millisecond)
	close(scanRelease)
	wg.Wait()
	close(uploadFlight.done)
	if got := fnCalls.Load(); got != 1 {
		t.Fatalf("scan callers during upload flight ran %d times, want 1", got)
	}
	for i, r := range results {
		if r != "deadbeef" {
			t.Fatalf("caller %d got %q, want deadbeef", i, r)
		}
	}
}

func TestW2ProgressTrackerCompleteTransferNoBackwardsJump(t *testing.T) {
	pt := NewProgressTracker(nil, time.Second)
	defer pt.Close()
	pt.BeginTaskBatch("task-p", []TaskTransferBatchItem{{Direction: "upload", Files: 2, Bytes: 200}})
	tx := pt.StartTransfer("task-p", "a.bin", "upload", 100)
	pt.AddBytes(tx, 100)
	snap1 := pt.Snapshot()
	if snap1.TaskProgress[0].BytesDone != 100 || snap1.TaskProgress[0].FilesDone != 0 {
		t.Fatalf("before complete: %+v", snap1.TaskProgress[0])
	}
	pt.CompleteTransfer(tx, "task-p", "upload", 100)
	snap2 := pt.Snapshot()
	if snap2.TaskProgress[0].BytesDone != 100 || snap2.TaskProgress[0].FilesDone != 1 || len(snap2.Transfers) != 0 {
		t.Fatalf("after CompleteTransfer: %+v transfers=%d", snap2.TaskProgress[0], len(snap2.Transfers))
	}
	if pt.HasActive() {
		t.Fatal("expected HasActive() == false")
	}
}

func TestW2BandwidthLimiterUnlimitedFastPath(t *testing.T) {
	lim := NewBandwidthLimiter(0)
	if lim.maxChunk() != 0 {
		t.Fatalf("maxChunk = %d, want 0", lim.maxChunk())
	}
	if err := lim.WaitN(context.Background(), 1<<20); err != nil {
		t.Fatalf("unlimited WaitN: %v", err)
	}
}

// --- scanner_local.go symlink replacing dir ---

func TestW2SymlinkReplacingBaselineDirPreservesDescendants(t *testing.T) {
	dir := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(dir, "folder")); err != nil {
		t.Fatal(err)
	}
	baseline := map[string]BaselineEntry{
		"folder":         {RelPath: "folder", EntryType: EntryDir},
		"folder/sub.txt": {RelPath: "folder/sub.txt", EntryType: EntryFile, Size: 5},
	}

	// 1. Full walk.
	entries, report, err := ScanLocalWithReport(context.Background(), dir, nil, baseline, provider.HashNone)
	if err != nil {
		t.Fatal(err)
	}
	if !entries["folder"].Skipped || !entries["folder/sub.txt"].Skipped {
		t.Fatalf("full walk failed to preserve symlink-replaced dir descendants: %+v", entries)
	}
	if !snapshotPreservesPath(report, "folder/sub.txt") {
		t.Fatalf("snapshotPreservesPath returned false for symlink-replaced dir descendant: %+v", report)
	}

	// 2. Materialized shared snapshot.
	raw, rawReport, err := ScanLocalWithReport(context.Background(), dir, nil, nil, provider.HashNone)
	if err != nil {
		t.Fatal(err)
	}
	mat, _, err := materializeLocalSnapshot(context.Background(), nil, raw, rawReport, baseline, nil, provider.HashNone, "")
	if err != nil {
		t.Fatal(err)
	}
	if !mat["folder"].Skipped || !mat["folder/sub.txt"].Skipped {
		t.Fatalf("materializeLocalSnapshot failed to preserve descendants: %+v", mat)
	}

	// 3. Partial incremental scan.
	root, err := openLocalRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	existing := map[string]LocalEntry{
		"folder":         {RelPath: "folder", EntryType: EntryDir},
		"folder/sub.txt": {RelPath: "folder/sub.txt", EntryType: EntryFile, Size: 5},
	}
	part, _, _, err := scanLocalPartialPathsWithNFC(context.Background(), root, nil, baseline, existing, []string{"folder"}, provider.HashNone, FileSizeFilter{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !part["folder"].Skipped || !part["folder/sub.txt"].Skipped {
		t.Fatalf("partial scan failed to preserve descendants: %+v", part)
	}
}

func TestW2NewContentHasherQuickXorMatchesRclone(t *testing.T) {
	payload := []byte("OpenSync-fnOS QuickXorHash regression payload!")
	h := NewContentHasher(provider.HashQuickXor)
	if h == nil {
		t.Fatal("NewContentHasher(HashQuickXor) returned nil")
	}
	_, _ = h.Write(payload)
	want := quickxorhash.Sum(payload)
	if got := hex.EncodeToString(h.Sum(nil)); got != hex.EncodeToString(want[:]) {
		t.Fatalf("quickxorhash mismatch: got %s want %s", got, hex.EncodeToString(want[:]))
	}
}

// --- watcher.go tests ---

func TestW2WatcherResetDirtyAndErrorRecovery(t *testing.T) {
	dir := t.TempDir()
	dirtyCh := make(chan string, 4)
	w, err := NewLocalWatcher(func(taskID string) { dirtyCh <- taskID }, nil, WatcherConfig{
		DebounceWindow:  40 * time.Millisecond,
		StabilityWindow: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	w.Start(context.Background())
	defer w.Close()

	if err := w.AddTask("tw", dir, nil); err != nil {
		t.Fatal(err)
	}
	// Empty suppressed map returns immediately without error.
	if sup, st := w.suppression(filepath.Join(dir, "missing.txt")); sup || st != nil {
		t.Fatalf("expected false/nil on empty suppressed map, got %v/%v", sup, st)
	}
	w.markDirty("tw", filepath.Join(dir, "a.txt"), "a.txt", false, true)
	snap := w.TakeDirty("tw")
	if len(snap.Paths) != 1 || snap.Paths[0] != "a.txt" {
		t.Fatalf("unexpected dirty snapshot: %+v", snap)
	}
	w.mu.Lock()
	wt := w.tasks["tw"]
	pathsLen := len(wt.dirtyPaths)
	timerNil := wt.timer == nil
	w.mu.Unlock()
	if pathsLen != 0 || !timerNil {
		t.Fatalf("resetDirty left dirtyPaths=%d timerNil=%v", pathsLen, timerNil)
	}

	// Simulate transient fsnotify error -> triggers debounced onDirty, recoverable via ClearWatchError.
	w.fsw.Errors <- errors.New("simulated overflow")
	select {
	case id := <-dirtyCh:
		if id != "tw" {
			t.Fatalf("got dirty task %q, want tw", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for debounced onDirty after fsw.Errors")
	}
	if complete, _ := w.TaskWatchState("tw"); complete {
		t.Fatal("expected watch incomplete after fsw.Errors")
	}
	w.ClearWatchError("tw")
	if complete, _ := w.TaskWatchState("tw"); !complete {
		t.Fatal("expected watch complete after ClearWatchError")
	}
	if roots := w.activeRootWatches(); !roots["tw"] {
		t.Fatalf("expected tw in activeRootWatches, got %v", roots)
	}
}

// --- scanner_remote.go tests ---

func TestW2ApplyDeltaChangesDirToFileAndMovedInFolders(t *testing.T) {
	existing := map[string]RemoteEntry{
		"dir":         {RelPath: "dir", EntryType: EntryDir, RemoteID: "d1"},
		"dir/sub.txt": {RelPath: "dir/sub.txt", EntryType: EntryFile, RemoteID: "f1", RemoteParentID: "d1"},
		"skip":        {RelPath: "skip", EntryType: EntryDir, RemoteID: "s1"},
		"skip/x.txt":  {RelPath: "skip/x.txt", EntryType: EntryFile, RemoteID: "fx", RemoteParentID: "s1"},
	}
	ignore := NewIgnoreMatcher([]string{"skip/"})

	// 1. Dir -> File replacement prunes descendants.
	merged, needFull := applyDeltaChanges(existing, []provider.DeltaChange{
		{RelPath: "dir", RemoteID: "d1", EntryType: string(EntryFile), Size: 10},
	}, ignore, FileSizeFilter{}, false)
	if needFull {
		t.Fatal("unexpected needFull on Dir->File replacement")
	}
	if _, ok := merged["dir/sub.txt"]; ok {
		t.Fatal("Dir->File replacement leaked orphaned descendant dir/sub.txt")
	}

	// 2. Ignored folder moved into tracked tree triggers full rescan.
	_, needFull = applyDeltaChanges(existing, []provider.DeltaChange{
		{RelPath: "active", RemoteID: "s1", EntryType: string(EntryDir)},
	}, ignore, FileSizeFilter{}, false)
	if !needFull {
		t.Fatal("expected needFull when ignored folder moves into tracked tree")
	}

	// 3. New non-empty folder without children in delta triggers full rescan.
	_, needFull = applyDeltaChanges(existing, []provider.DeltaChange{
		{RelPath: "moved_in", RemoteID: "m1", EntryType: string(EntryDir), Size: 4096},
	}, ignore, FileSizeFilter{}, false)
	if !needFull {
		t.Fatal("expected needFull for newly observed non-empty folder without delta children")
	}
}

func TestW2ScanRemoteRetryCapsWithPacer(t *testing.T) {
	backend := newCountingTreeBackend(provider.Capabilities{DefaultConcurrency: 2})
	backend.pacer = provider.NewAdaptivePacer(100, 0)
	attempts := 0
	err := scanRemoteRetry(context.Background(), backend, func() error {
		attempts++
		return &provider.RateLimitError{RetryAfter: time.Millisecond}
	})
	if !errors.Is(err, provider.ErrRateLimited) || attempts != 2 {
		t.Fatalf("scanRemoteRetry attempts=%d err=%v, want 2 / ErrRateLimited", attempts, err)
	}
}

type notFoundDirBackend struct {
	*mockBackend
}

func (b *notFoundDirBackend) List(_ context.Context, _ string) ([]provider.RemoteEntry, error) {
	return nil, provider.ErrNotFound
}

func TestW2ScanRemotePartialDirsShallowestFirst(t *testing.T) {
	backend := &notFoundDirBackend{mockBackend: newMockBackend(provider.Capabilities{HasFileID: true})}
	existing := map[string]RemoteEntry{
		"a":         {RelPath: "a", EntryType: EntryDir, RemoteID: "da"},
		"a/b":       {RelPath: "a/b", EntryType: EntryDir, RemoteID: "db"},
		"a/b/c.txt": {RelPath: "a/b/c.txt", EntryType: EntryFile, RemoteID: "fc"},
		"keep.txt":  {RelPath: "keep.txt", EntryType: EntryFile, RemoteID: "fk"},
	}
	out, _, err := scanRemotePartialDirsWithIssues(context.Background(), backend, backend.Capabilities(), nil, existing, []string{"a/b", "a"}, nil, FileSizeFilter{}, false, true)
	if err != nil {
		t.Fatalf("scanRemotePartialDirsWithIssues: %v", err)
	}
	if _, ok := out["a"]; ok {
		t.Fatalf("missing parent 'a' should have been removed: %+v", out)
	}
	if _, ok := out["a/b/c.txt"]; ok {
		t.Fatalf("missing parent should have pruned descendant: %+v", out)
	}
	if _, ok := out["keep.txt"]; !ok {
		t.Fatal("unrelated keep.txt was unexpectedly dropped")
	}
}

// --- local_snapshot.go tests ---

func TestW2LocalSnapshotPolicyMismatchWaitersAndBounds(t *testing.T) {
	cache := newLocalSnapshotCache()
	key := localSnapshotKey{scannerVersion: localSnapshotScannerVersion, canonicalRoot: "/policy"}
	seeded := &localSnapshot{
		entries:           map[string]LocalEntry{"a.txt": {RelPath: "a.txt", EntryType: EntryFile}},
		createdAt:         time.Now(),
		needsVerification: true,
	}
	cache.seed(key, seeded, 1)

	// Task rejecting unverified snapshot must NOT evict it when its own scan fails.
	_, _, _, _, err := cache.acquireWithPolicy(context.Background(), key, 1, func(uint64) bool { return true }, false, nil, func() (map[string]LocalEntry, LocalScanReport, error) {
		return nil, LocalScanReport{}, errors.New("scan failed")
	})
	if err == nil {
		t.Fatal("expected scan error")
	}
	if cache.snapshot(key) != seeded {
		t.Fatal("task policy rejection evicted globally valid shared snapshot")
	}

	// Waiters on a failed flight singleflight the retry instead of thundering-herding.
	keyRetry := localSnapshotKey{scannerVersion: localSnapshotScannerVersion, canonicalRoot: "/retry"}
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32
	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, _, _, errs[idx] = cache.acquireWithPolicy(context.Background(), keyRetry, 1, func(uint64) bool { return true }, true, nil, func() (map[string]LocalEntry, LocalScanReport, error) {
				n := calls.Add(1)
				if n == 1 {
					close(firstStarted)
					<-releaseFirst
					return nil, LocalScanReport{}, errors.New("transient fail")
				}
				return map[string]LocalEntry{"ok.txt": {RelPath: "ok.txt"}}, LocalScanReport{}, nil
			})
		}(i)
	}
	<-firstStarted
	time.Sleep(20 * time.Millisecond)
	close(releaseFirst)
	wg.Wait()
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 1 failed + 1 singleflight retry (2 calls), got %d", got)
	}

	// publishableSnapshot rejects oversized maps before cloning.
	cache.maxEntries = 1
	if snap := cache.publishableSnapshot(map[string]LocalEntry{
		"1": {RelPath: "1"},
		"2": {RelPath: "2"},
	}, LocalScanReport{}, 1, nil); snap != nil {
		t.Fatal("expected oversized snapshot to be rejected")
	}
}

func TestW2LocalSnapshotPersistSerializesAndCoalesces(t *testing.T) {
	store := &blockingPersistSnapshotStore{
		persistentSnapshotStore: newPersistentSnapshotStore(),
		started:                 make(chan struct{}, 1),
		release:                 make(chan struct{}),
	}
	cache := newLocalSnapshotCache()
	cache.persist = store
	key := localSnapshotKey{scannerVersion: localSnapshotScannerVersion, canonicalRoot: "/persist"}

	cache.persistSnapshot(context.Background(), key, &localSnapshot{rootSeq: 1, entries: map[string]LocalEntry{"1": {RelPath: "1"}}}, time.Now(), nil)
	<-store.started
	cache.persistSnapshot(context.Background(), key, &localSnapshot{rootSeq: 2, entries: map[string]LocalEntry{"2": {RelPath: "2"}}}, time.Now(), nil)
	cache.persistSnapshot(context.Background(), key, &localSnapshot{rootSeq: 3, entries: map[string]LocalEntry{"3": {RelPath: "3"}}}, time.Now(), nil)
	close(store.release)
	cache.Close()

	if got := store.saves.Load(); got != 2 {
		t.Fatalf("expected seq 2 & 3 to coalesce into 2 total saves, got %d", got)
	}
	if store.lastKey != "3" {
		t.Fatalf("expected final persisted entry '3', got %q", store.lastKey)
	}
}

type blockingPersistSnapshotStore struct {
	*persistentSnapshotStore
	started chan struct{}
	release chan struct{}
	saves   atomic.Int32
	lastKey string
}

func (s *blockingPersistSnapshotStore) SaveLocalSnapshot(_ context.Context, record LocalSnapshotRecord) error {
	n := s.saves.Add(1)
	if n == 1 {
		s.started <- struct{}{}
		<-s.release
	}
	if len(record.Entries) > 0 {
		s.lastKey = record.Entries[0].RelPath
	}
	return nil
}

// --- ignore.go & filter_preview.go & local_root_identity.go tests ---

func TestW2IgnoreDPDepthBoundAndFilterPreviewNormalize(t *testing.T) {
	// Iterative DP avoids exponential blowup on pathological "**" patterns.
	m := NewIgnoreMatcher([]string{"**/**/**/**/**/**/target.txt"})
	deep := strings.Repeat("a/", 30) + "other.txt"
	if m.Match(deep, false) {
		t.Fatal("should not match other.txt")
	}
	if !m.Match(strings.Repeat("a/", 30)+"target.txt", false) {
		t.Fatal("should match target.txt")
	}

	// skipScan bounds traversal depth when !hasDoubleStar.
	m2 := NewIgnoreMatcher([]string{"build/", "!build/*/keep.txt"})
	if m2.skipScan("build", true) {
		t.Fatal("build must stay traversable for !build/*/keep.txt")
	}
	if m2.skipScan("build/sub", true) {
		t.Fatal("build/sub must stay traversable for !build/*/keep.txt")
	}
	if !m2.skipScan("build/sub/deeper", true) {
		t.Fatal("build/sub/deeper exceeds !build/*/keep.txt depth and must be skipped")
	}
	if !m2.hasSkippedAncestor("build/sub/deeper/file.txt") {
		t.Fatal("expected hasSkippedAncestor true for build/sub/deeper/file.txt")
	}

	prev := PreviewTaskFilter(`/./a//b\c.txt/`, false, 1, FileSizeFilter{}, false, nil, nil)
	if prev.Path != "a/b/c.txt" {
		t.Fatalf("PreviewTaskFilter path = %q, want a/b/c.txt", prev.Path)
	}
}

func TestW2VerifyLocalRootDoesNotRebind(t *testing.T) {
	dir := t.TempDir()
	writeLocalFile(t, dir, "a.txt", "a")
	root, dev, ino := openIdentityTestRoot(t, dir)

	store := &rebindMockStore{mockStateStore: newMockStateStore()}
	store.addTask(TaskSpec{ID: "tv", LocalPath: dir, LocalRootDev: dev, LocalRootIno: ino})
	store.baselines["tv"] = baselineFromDisk(t, root, "a.txt")
	shiftStoredDevices(store.mockStateStore, "tv", 1000)

	got, err := VerifyLocalRoot(t.Context(), store, "tv", store.task("tv").localRootBinding(), root)
	if err != nil {
		t.Fatalf("VerifyLocalRoot: %v", err)
	}
	if got.Dev != dev || got.Ino != ino {
		t.Fatalf("identity = %+v, want dev=%d ino=%d", got, dev, ino)
	}
	if store.rebinds != 0 {
		t.Fatalf("VerifyLocalRoot must not call RebindTaskLocalRoot; rebinds=%d", store.rebinds)
	}
	if fmt.Sprintf("%d", store.task("tv").LocalRootDev) != fmt.Sprintf("%d", dev+1000) {
		t.Fatalf("VerifyLocalRoot mutated stored LocalRootDev: %d", store.task("tv").LocalRootDev)
	}
}
