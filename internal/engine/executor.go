package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	echoSuppressTTL           = 5 * time.Second
	baselineCommitTimeout     = 10 * time.Second
	defaultActionMaxAttempts  = 3
	defaultRetryBaseBackoff   = 500 * time.Millisecond
	rateLimitCircuitThreshold = 3
)

type nonRetryableError struct {
	err error
}

func (e *nonRetryableError) Error() string { return e.err.Error() }
func (e *nonRetryableError) Unwrap() error { return e.err }

type queuedAction struct {
	action Action
	id     int64
}

type conflictRetryState struct {
	renamed      bool
	copyUploaded bool
	upload       transferResult
	download     transferResult
}

type transferResult struct {
	baseline BaselineEntry
	bytes    int64
	applied  bool
}

type stagedDownload struct {
	name     string
	hashAlgo string
	hash     string
	remote   RemoteEntry
	bytes    int64
}

type trashRetryState struct {
	moved    bool
	trashRel string
}

var downloadCopyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 256*1024)
		return &b
	},
}

// Executor executes DiffResult actions strictly in 5-phase topological order
// with atomic local writes, per-file baseline commits, bandwidth throttling,
// echo suppression, and auth-expiry short-circuiting.
type Executor struct {
	store             StateStore
	events            EventSink
	watcher           *LocalWatcher
	progress          *ProgressTracker
	globalUpLimiter   *BandwidthLimiter
	globalDownLimiter *BandwidthLimiter
	uploadResumeDir   string
	uploadResumeOnce  sync.Once
	uploadResumeErr   error
	capacity          *transferCapacityGuard
	retryBaseBackoff  time.Duration
	echoSuppressTTL   time.Duration
	activeRuns        atomic.Int64
}

// NewExecutor creates a runtime Executor. watcher, progress, and limiters may be nil.
func NewExecutor(
	store StateStore,
	events EventSink,
	watcher *LocalWatcher,
	progress *ProgressTracker,
	globalUpLimiter *BandwidthLimiter,
	globalDownLimiter *BandwidthLimiter,
	cfg ...ExecutorConfig,
) *Executor {
	var uploadResumeDir string
	if len(cfg) > 0 {
		uploadResumeDir = strings.TrimSpace(cfg[0].UploadResumeDir)
	}
	return &Executor{
		store:             store,
		events:            events,
		watcher:           watcher,
		progress:          progress,
		globalUpLimiter:   globalUpLimiter,
		globalDownLimiter: globalDownLimiter,
		uploadResumeDir:   uploadResumeDir,
		capacity:          newTransferCapacityGuard(),
	}
}

func (e *Executor) effectiveEchoSuppressTTL() time.Duration {
	if e != nil && e.echoSuppressTTL > 0 {
		return e.echoSuppressTTL
	}
	return echoSuppressTTL
}

func (e *Executor) ensureUploadResumeDir() error {
	e.uploadResumeOnce.Do(func() {
		if e.uploadResumeDir != "" {
			e.uploadResumeErr = os.MkdirAll(e.uploadResumeDir, 0o700)
		}
	})
	return e.uploadResumeErr
}

type execState struct {
	exec              *Executor
	actionStore       ActionQueueStore
	actionCommitStore ActionCommitStore
	task              TaskSpec
	run               *RunRecord
	backend           provider.Backend
	localRoot         *os.Root
	caps              provider.Capabilities
	taskUp            *BandwidthLimiter
	taskDown          *BandwidthLimiter

	localSnapMu      sync.RWMutex
	localSnap        map[string]LocalEntry
	localMutated     bool
	localDirtyPaths  map[string]struct{}
	remoteSnapMu     sync.RWMutex
	remoteSnap       map[string]RemoteEntry
	remoteMutated    bool
	remoteDirtyPaths map[string]struct{}

	pacer *provider.AdaptivePacer

	baseMu   sync.RWMutex
	baseline map[string]BaselineEntry

	deferOnce sync.Once

	runMu               sync.Mutex
	preparedDownloads   map[string]stagedDownload
	replacementQuota    bool
	failedPaths         map[string]bool
	failedUpload        bool
	failedDownload      bool
	failedMove          bool
	firstErr            error
	consecutiveRL       int
	rateLimitTripped    bool
	rateLimitRetryAfter time.Duration

	authOnce    sync.Once
	authMu      sync.Mutex
	authExpired bool
	authErr     error

	execCtx    context.Context
	execCancel context.CancelFunc
	commitCtx  context.Context
}

type executeOutcome struct {
	authExpired      bool
	rateLimited      bool
	retryAfter       time.Duration
	localMutated     bool
	localDirtyPaths  []string
	remoteMutated    bool
	remoteDirtyPaths []string
	err              error
}

// Execute runs all baseline convergences, conflict recordings, and ordered actions
// from diff. It returns authExpired=true if any backend call returned provider.ErrAuthExpired.
func (e *Executor) Execute(
	ctx context.Context,
	task TaskSpec,
	run *RunRecord,
	backend provider.Backend,
	diff DiffResult,
	localSnap map[string]LocalEntry,
	remoteSnap map[string]RemoteEntry,
	baseline map[string]BaselineEntry,
) (authExpired bool, err error) {
	root, err := openLocalRoot(task.LocalPath)
	if err != nil {
		return false, err
	}
	defer root.Close()
	res := e.executeWithOutcome(ctx, task, root, run, backend, diff, localSnap, remoteSnap, baseline)
	return res.authExpired, res.err
}

func (e *Executor) executeWithOutcome(
	ctx context.Context,
	task TaskSpec,
	root *os.Root,
	run *RunRecord,
	backend provider.Backend,
	diff DiffResult,
	localSnap map[string]LocalEntry,
	remoteSnap map[string]RemoteEntry,
	baseline map[string]BaselineEntry,
) executeOutcome {
	if err := ctx.Err(); err != nil {
		return executeOutcome{err: err}
	}

	e.activeRuns.Add(1)
	defer e.activeRuns.Add(-1)
	e.refreshBandwidth(ctx)

	execCtx, execCancel := context.WithCancel(ctx)
	defer execCancel()

	baseCopy := make(map[string]BaselineEntry, len(baseline))
	for k, v := range baseline {
		baseCopy[k] = v
	}

	if e.progress != nil {
		if batchItems := transferBatchItems(diff.Actions); len(batchItems) > 0 {
			e.progress.BeginTaskBatch(task.ID, batchItems)
			defer e.progress.FinishTaskBatch(task.ID)
		}
	}

	var actionStore ActionQueueStore
	if aqs, ok := e.store.(ActionQueueStore); ok {
		actionStore = aqs
	}
	var actionCommitStore ActionCommitStore
	if acs, ok := e.store.(ActionCommitStore); ok {
		actionCommitStore = acs
	}
	var pacer *provider.AdaptivePacer
	if pp, ok := backend.(provider.PacerProvider); ok {
		pacer = pp.Pacer()
	}

	st := &execState{
		exec:              e,
		actionStore:       actionStore,
		actionCommitStore: actionCommitStore,
		task:              task,
		run:               run,
		backend:           backend,
		localRoot:         root,
		caps:              backend.Capabilities(),
		taskUp:            NewBandwidthLimiter(task.BandwidthUpKBps),
		taskDown:          NewBandwidthLimiter(task.BandwidthDownKBps),
		localSnap:         localSnap,
		localDirtyPaths:   make(map[string]struct{}),
		remoteSnap:        remoteSnap,
		remoteDirtyPaths:  make(map[string]struct{}),
		pacer:             pacer,
		baseline:          baseCopy,
		failedPaths:       make(map[string]bool),
		execCtx:           execCtx,
		execCancel:        execCancel,
		commitCtx:         context.WithoutCancel(ctx),
	}

	// Step 0: Persist planned sync actions into sync_actions queue when store supports it.
	var actionIDs []int64
	if actionStore != nil && len(diff.Actions) > 0 {
		records := make([]ActionRecord, len(diff.Actions))
		for i, a := range diff.Actions {
			records[i] = ActionRecord{
				RunID:      run.ID,
				TaskID:     task.ID,
				Phase:      int(a.Phase),
				ActionType: string(a.Type),
				RelPath:    a.RelPath,
				TargetPath: a.TargetPath,
				EntryType:  string(a.EntryType),
				Size:       a.Size,
				State:      "pending",
			}
			if isResumableAction(a.Type) {
				records[i].ProgressJSON = marshalActionCheckpoint(a, nil)
			}
		}
		ids, insertErr := actionStore.InsertSyncActions(execCtx, run.ID, task.ID, records)
		if insertErr != nil {
			return executeOutcome{err: fmt.Errorf("insert sync actions: %w", insertErr)}
		}
		if len(ids) == len(diff.Actions) {
			actionIDs = ids
		}
	}

	// Step 1: Apply zero-transfer baseline convergences first.
	if len(diff.BaselineUpdates) > 0 || len(diff.BaselineDeletes) > 0 {
		if bErr := e.store.BatchUpdateBaseline(execCtx, task.ID, diff.BaselineUpdates, diff.BaselineDeletes); bErr != nil {
			return executeOutcome{err: fmt.Errorf("batch update baseline: %w", bErr)}
		}
		st.baseMu.Lock()
		for _, del := range diff.BaselineDeletes {
			delete(st.baseline, del)
		}
		for _, upd := range diff.BaselineUpdates {
			st.baseline[upd.RelPath] = upd
		}
		st.baseMu.Unlock()
	}

	// Step 2: Record detected conflicts in batch and emit at most one coalesced
	// conflict.new notification per run (only when new conflicts were inserted).
	if len(diff.Conflicts) > 0 {
		var (
			insertedCount int
			firstIdx      = -1
		)
		if batchStore, ok := e.store.(ConflictBatchStore); ok {
			n, idx, err := batchStore.RecordConflicts(execCtx, task.ID, run.ID, diff.Conflicts)
			if err != nil {
				errPath := diff.Conflicts[0].RelPath
				if idx >= 0 && idx < len(diff.Conflicts) {
					errPath = diff.Conflicts[idx].RelPath
				}
				st.recordFailure(errPath, err)
				return executeOutcome{err: fmt.Errorf("record conflicts: %w", err)}
			}
			insertedCount = n
			firstIdx = idx
		} else {
			for i, c := range diff.Conflicts {
				if err := e.store.RecordConflict(execCtx, task.ID, run.ID, c); err != nil {
					st.recordFailure(c.RelPath, err)
					return executeOutcome{err: fmt.Errorf("record conflict %q: %w", c.RelPath, err)}
				}
				if firstIdx < 0 {
					firstIdx = i
				}
				insertedCount++
			}
		}

		st.runMu.Lock()
		run.ConflictCnt += len(diff.Conflicts)
		st.runMu.Unlock()

		if e.events != nil && insertedCount > 0 {
			sampleIdx := firstIdx
			if sampleIdx < 0 || sampleIdx >= len(diff.Conflicts) {
				sampleIdx = 0
			}
			sample := diff.Conflicts[sampleIdx]
			e.events.Broadcast("conflict.new", map[string]any{
				"task_id":            task.ID,
				"run_id":             run.ID,
				"count":              insertedCount,
				"rel_path":           sample.RelPath,
				"conflict_type":      sample.ConflictType,
				"resolution_applied": sample.ResolutionApplied,
				"conflict_copy_path": sample.ConflictCopyPath,
			})
		}
	}

	// Step 3: Partition actions strictly into the 5 topological phases.
	var (
		mkdirs         []queuedAction
		moves          []queuedAction
		xfers          []queuedAction
		delFiles       []queuedAction
		rmdirs         []queuedAction
		replaceDeletes []queuedAction
		replaceMkdirs  []queuedAction
		replaceXfers   []queuedAction
	)
	for i, a := range diff.Actions {
		qa := queuedAction{action: a}
		if i < len(actionIDs) {
			qa.id = actionIDs[i]
		}
		switch a.Phase {
		case PhaseMkdir:
			mkdirs = append(mkdirs, qa)
		case PhaseMove:
			moves = append(moves, qa)
		case PhaseTransfer:
			xfers = append(xfers, qa)
		case PhaseMirrorRemove:
			replaceDeletes = append(replaceDeletes, qa)
		case PhaseMirrorMkdir:
			replaceMkdirs = append(replaceMkdirs, qa)
		case PhaseMirrorTransfer:
			replaceXfers = append(replaceXfers, qa)
		case PhaseDeleteFile:
			delFiles = append(delFiles, qa)
		case PhaseRmdir:
			rmdirs = append(rmdirs, qa)
		}
	}

	// Phase 10: Mkdir (sequential, shallowest-first).
	runMkdirs := func(actions []queuedAction) {
		for i, qa := range actions {
			if st.aborted() {
				st.deferPending(actions[i:])
				break
			}
			st.runAction(qa, nil)
		}
	}
	runMkdirs(mkdirs)

	// Phase 20: Move (preserving cycle-breaking / chain order; plain remote
	// reparents may be batched, and any related action flushes the batch first).
	// Mutations go directly into st.localSnap/st.remoteSnap under their RWMutexes.
	writtenLocalTargets := make(map[string]bool)
	writtenRemoteTargets := make(map[string]bool)
	failedMovePaths := make(map[string]bool)
	blockedByMove := func(rel string) bool {
		if rel == "" {
			return false
		}
		for failed := range failedMovePaths {
			if batchPathsRelated(rel, failed, st.caps.CaseInsensitive) {
				return true
			}
		}
		return false
	}
	deleteBatchLimit, moveBatchLimit := e.remoteBatchLimits(execCtx, backend)
	moveQueue := remoteBatchQueue{caseInsensitive: st.caps.CaseInsensitive}
	flushMoves := func() {
		for _, qa := range st.runRemoteMoveBatch(moveQueue.take(), writtenRemoteTargets) {
			failedMovePaths[qa.action.RelPath] = true
			failedMovePaths[qa.action.TargetPath] = true
		}
	}
	for i, qa := range moves {
		if moveQueue.relatedTo(qa.action) {
			flushMoves()
		}
		if st.aborted() {
			st.deferPending(moveQueue.take())
			st.deferPending(moves[i:])
			break
		}
		a := qa.action
		if blockedByMove(a.RelPath) || blockedByMove(a.TargetPath) {
			st.setActionState(qa.id, "skipped", "a related move failed")
		} else if moveBatchLimit > 0 && st.batchableRemoteMove(a) {
			moveQueue.add(qa)
			if len(moveQueue.items) >= moveBatchLimit {
				flushMoves()
			}
			continue
		} else {
			writtenTargets := writtenLocalTargets
			if a.Type == ActionMoveRemote {
				writtenTargets = writtenRemoteTargets
			}
			if st.runAction(qa, writtenTargets) {
				continue
			}
		}
		failedMovePaths[a.RelPath] = true
		failedMovePaths[a.TargetPath] = true
	}
	if st.aborted() {
		st.deferPending(moveQueue.take())
	} else {
		flushMoves()
	}

	// Phase 30: Transfers & conflict_keep_both (bounded concurrency worker pool).
	runTransfers := func(xfers []queuedAction) {
		if len(xfers) == 0 {
			return
		}
		if st.aborted() {
			st.deferPending(xfers)
			return
		}
		baseConcurrency := task.Concurrency
		if baseConcurrency <= 0 {
			baseConcurrency = st.caps.DefaultConcurrency
		}
		if baseConcurrency <= 0 {
			baseConcurrency = 3
		}
		concurrency := baseConcurrency
		if st.pacer != nil {
			concurrency = st.pacer.EffectiveConcurrency(baseConcurrency)
		}
		if concurrency < 1 {
			concurrency = 1
		}
		if concurrency > len(xfers) {
			concurrency = len(xfers)
		}

		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		for workerID := 0; workerID < concurrency; workerID++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for {
					if id > 0 && st.pacer != nil && id >= st.pacer.EffectiveConcurrency(baseConcurrency) {
						return
					}
					i := int(nextIdx.Add(1) - 1)
					if i >= len(xfers) {
						return
					}
					qa := xfers[i]
					if blockedByMove(qa.action.RelPath) || blockedByMove(qa.action.TargetPath) ||
						(task.Mode.IsMirror() && st.hasRelatedFailure(qa.action.RelPath)) {
						st.setActionState(qa.id, "skipped", "a related action failed")
						continue
					}
					if st.aborted() {
						if st.isRateLimitTripped() {
							if st.deferAllPending("remote rate limited; deferred to next sync") {
								return
							}
							st.setActionState(qa.id, "skipped", "remote rate limited; deferred to next sync")
							continue
						}
						return
					}
					st.runAction(qa, nil)
				}
			}(workerID)
		}
		wg.Wait()
	}
	runTransfers(xfers)

	// Phase 40: File deletions.
	// Protect decomposed renames (download+delete_local, or upload+delete_remote in
	// bidirectional mode) while allowing unrelated remote deletions in upload_only.
	// Backends implementing provider.BatchDeleter receive remote deletions in
	// batches; an action related to a queued path flushes the queue first so
	// failure guards (and Phase 50's deepest-first order) still apply.
	runDeletePhase := func(actions []queuedAction) {
		queue := remoteBatchQueue{caseInsensitive: st.caps.CaseInsensitive}
		flush := func() { st.runRemoteDeleteBatch(queue.take()) }
		for i, qa := range actions {
			if queue.relatedTo(qa.action) {
				flush()
			}
			if st.aborted() {
				st.deferPending(queue.take())
				st.deferPending(actions[i:])
				break
			}
			if blockedByMove(qa.action.RelPath) || st.shouldSkipDeletion(qa.action) {
				st.setActionState(qa.id, "skipped", "an earlier action failed")
				continue
			}
			if deleteBatchLimit > 0 && st.batchableRemoteDelete(qa.action) {
				queue.add(qa)
				if len(queue.items) >= deleteBatchLimit {
					flush()
				}
				continue
			}
			st.runAction(qa, nil)
		}
		if st.aborted() {
			st.deferPending(queue.take())
		} else {
			flush()
		}
	}
	if task.Mode.IsMirror() {
		failedPreparation := ""
		if task.Mode == ModeMirrorDownload && len(replaceXfers) > 0 && !st.aborted() && !st.hasFailure() {
			failedPreparation = st.prepareMirrorDownloads(replaceXfers)
			defer func() {
				for _, staged := range st.preparedDownloads {
					_ = st.localRoot.Remove(staged.name)
				}
			}()
		}
		var releaseReplacement func()
		if task.Mode == ModeMirrorUpload && len(replaceXfers) > 0 && !st.aborted() && !st.hasFailure() {
			started := time.Now()
			release, err := st.reserveMirrorUploads(replaceXfers)
			if err != nil {
				st.failAction(replaceXfers[0], started, err)
				failedPreparation = replaceXfers[0].action.RelPath
			} else {
				st.replacementQuota = true
				var relOnce sync.Once
				releaseReplacement = func() {
					relOnce.Do(func() {
						st.replacementQuota = false
						release(0) // Refresh the quota after the replacement batch.
					})
				}
				defer releaseReplacement()
			}
		}
		if len(replaceDeletes) > 0 && !st.aborted() && !st.hasFailure() {
			if err := st.verifyMirrorReplacementSources(replaceMkdirs, replaceXfers); err != nil && !st.handleAuthError(err) {
				st.recordFailure("", err)
			}
		}
		runDeletePhase(replaceDeletes)
		if st.hasFailure() || st.aborted() {
			for _, qa := range append(replaceMkdirs, replaceXfers...) {
				if qa.action.RelPath != failedPreparation {
					st.setActionState(qa.id, "skipped", "an earlier action failed")
				}
			}
		} else {
			runMkdirs(replaceMkdirs)
			runTransfers(replaceXfers)
		}
		if releaseReplacement != nil {
			releaseReplacement()
		}
		if !st.aborted() && !st.hasFailure() {
			if err := st.verifyMirrorCleanup(delFiles, rmdirs); err != nil && !st.handleAuthError(err) {
				st.recordFailure("", err)
			}
		}
	} else if len(replaceDeletes)+len(replaceMkdirs)+len(replaceXfers) > 0 {
		// File <-> directory replacement: remove the losing entry, then create
		// the winner at the same path. Creation under a path whose removal did
		// not complete is skipped so the next run plans the replacement again.
		runDeletePhase(replaceDeletes)
		var blocked []string
		for _, qa := range replaceDeletes {
			if st.replacementRemovalPending(qa.action) {
				blocked = append(blocked, qa.action.RelPath)
			}
		}
		pending := func(actions []queuedAction) []queuedAction {
			kept := actions[:0:0]
			for _, qa := range actions {
				if st.aborted() || slices.ContainsFunc(blocked, func(p string) bool {
					return qa.action.RelPath == p || strings.HasPrefix(qa.action.RelPath, p+"/") || strings.HasPrefix(p, qa.action.RelPath+"/")
				}) {
					st.setActionState(qa.id, "skipped", "the replaced entry was not removed")
					continue
				}
				kept = append(kept, qa)
			}
			return kept
		}
		runMkdirs(pending(replaceMkdirs))
		runTransfers(pending(replaceXfers))
	}
	runDeletePhase(delFiles)

	// Phase 50: Rmdir (deepest-first; batches only group unrelated directories).
	runDeletePhase(rmdirs)

	st.localSnapMu.RLock()
	locMutated := st.localMutated
	var locDirty []string
	if locMutated && len(st.localDirtyPaths) > 0 {
		locDirty = make([]string, 0, len(st.localDirtyPaths))
		for p := range st.localDirtyPaths {
			locDirty = append(locDirty, p)
		}
	}
	st.localSnapMu.RUnlock()

	st.remoteSnapMu.RLock()
	mutated := st.remoteMutated
	var remDirty []string
	if mutated && len(st.remoteDirtyPaths) > 0 {
		remDirty = make([]string, 0, len(st.remoteDirtyPaths))
		for p := range st.remoteDirtyPaths {
			remDirty = append(remDirty, p)
		}
	}
	st.remoteSnapMu.RUnlock()

	st.authMu.Lock()
	aExp, aErr := st.authExpired, st.authErr
	st.authMu.Unlock()
	if aExp {
		return executeOutcome{
			authExpired:      true,
			localMutated:     locMutated,
			localDirtyPaths:  locDirty,
			remoteMutated:    mutated,
			remoteDirtyPaths: remDirty,
			err:              aErr,
		}
	}
	if ctx.Err() != nil {
		return executeOutcome{
			localMutated:     locMutated,
			localDirtyPaths:  locDirty,
			remoteMutated:    mutated,
			remoteDirtyPaths: remDirty,
			err:              ctx.Err(),
		}
	}
	st.runMu.Lock()
	firstErr := st.firstErr
	rlTripped := st.rateLimitTripped
	rlRetryAfter := st.rateLimitRetryAfter
	st.runMu.Unlock()
	if st.pacer != nil {
		if rem := st.pacer.CooldownRemaining(); rem > rlRetryAfter {
			rlRetryAfter = rem
		}
	}
	return executeOutcome{
		rateLimited:      rlTripped || errors.Is(firstErr, provider.ErrRateLimited),
		retryAfter:       rlRetryAfter,
		localMutated:     locMutated,
		localDirtyPaths:  locDirty,
		remoteMutated:    mutated,
		remoteDirtyPaths: remDirty,
		err:              firstErr,
	}
}

func (s *execState) isRateLimitTripped() bool {
	s.runMu.Lock()
	tripped := s.rateLimitTripped
	s.runMu.Unlock()
	return tripped
}

func (s *execState) aborted() bool {
	if s.execCtx.Err() != nil {
		return true
	}
	s.authMu.Lock()
	exp := s.authExpired
	s.authMu.Unlock()
	if exp {
		return true
	}
	return s.isRateLimitTripped()
}

func (s *execState) handleAuthError(err error) bool {
	if !errors.Is(err, provider.ErrAuthExpired) {
		return false
	}
	s.authOnce.Do(func() {
		s.authMu.Lock()
		s.authExpired = true
		s.authErr = err
		s.authMu.Unlock()

		cctx, cancel := context.WithTimeout(s.commitCtx, baselineCommitTimeout)
		defer cancel()
		_ = s.exec.store.MarkRemoteAuthExpired(cctx, s.task.RemoteID, err.Error())

		if s.exec.events != nil {
			s.exec.events.Broadcast("remote.alert", map[string]any{
				"remote_id": s.task.RemoteID,
				"task_id":   s.task.ID,
				"status":    StatusAuthExpired,
				"error":     err.Error(),
			})
		}
		s.execCancel()
	})
	return true
}

func (s *execState) recordFailure(relPath string, err error) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.run.FailedCnt++
	if relPath != "" {
		s.failedPaths[relPath] = true
	}
	if s.firstErr == nil || (IsInsufficientSpace(err) && !IsInsufficientSpace(s.firstErr)) {
		s.firstErr = err
		s.run.ErrorSummary = err.Error()
	}
	if errors.Is(err, provider.ErrRateLimited) {
		s.consecutiveRL++
		delay := rateLimitDelay(s.pacer, err)
		s.rateLimitRetryAfter = max(s.rateLimitRetryAfter, delay)
		if delay > provider.MaxInlineRetryAfter || s.consecutiveRL >= rateLimitCircuitThreshold {
			s.rateLimitTripped = true
		}
	} else {
		s.consecutiveRL = 0
	}
}

func (s *execState) recordActionSuccess() {
	s.runMu.Lock()
	s.consecutiveRL = 0
	s.runMu.Unlock()
}

func (s *execState) recordBatchCompletion(direction string, bytes int64) {
	if s.exec.progress != nil {
		s.exec.progress.CompleteTaskBatch(s.task.ID, direction, bytes)
	}
}

func (s *execState) hasFailedDescendant(dir string) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	prefix := dir + "/"
	for p := range s.failedPaths {
		if p == dir || strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

func (s *execState) recordActionFailure(actionType ActionType, relPath string, err error) {
	s.runMu.Lock()
	switch actionType {
	case ActionUpload, ActionConflictKeepBoth:
		s.failedUpload = true
	case ActionDownload:
		s.failedDownload = true
	case ActionMoveLocal, ActionMoveRemote:
		s.failedMove = true
	}
	s.runMu.Unlock()
	s.recordFailure(relPath, err)
}

func (s *execState) hasFailure() bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.firstErr != nil
}

func (s *execState) shouldSkipDeletion(a Action) bool {
	if s.task.Mode.IsMirror() {
		return s.hasFailure()
	}
	if s.hasRelatedFailure(a.RelPath) {
		return true
	}
	s.runMu.Lock()
	fUp, fDown, fMove := s.failedUpload, s.failedDownload, s.failedMove
	s.runMu.Unlock()

	switch a.Type {
	case ActionDeleteLocal, ActionTrashLocal:
		// Never delete local files if any download or move failed (protects decomposed renames).
		return fDown || fMove
	case ActionDeleteRemote:
		// In upload_only, local disk retains all live copies so unrelated remote
		// deletions can proceed safely; in other modes guard against decomposed renames.
		if s.task.Mode == ModeUploadOnly {
			return false
		}
		return fUp || fMove
	default:
		return false
	}
}

// replacementRemovalPending reports whether the removal half of a file <->
// directory replacement did not complete: it failed, or was skipped and the
// entry is still recorded on its side.
func (s *execState) replacementRemovalPending(a Action) bool {
	if s.hasRelatedFailure(a.RelPath) {
		return true
	}
	switch a.Type {
	case ActionDeleteRemote:
		exists, _ := s.remoteSnapshotExists(a.RelPath)
		return exists
	case ActionDeleteLocal, ActionTrashLocal:
		_, exists, _ := s.lookupLocalSnap(a.RelPath)
		return exists
	}
	return false
}

func (s *execState) hasRelatedFailure(rel string) bool {
	if rel == "" {
		return false
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	prefix := rel + "/"
	for p := range s.failedPaths {
		if p == rel || strings.HasPrefix(p, prefix) || strings.HasPrefix(rel, p+"/") {
			return true
		}
	}
	return false
}

func (s *execState) lookupLocalSnap(rel string) (LocalEntry, bool, bool) {
	s.localSnapMu.RLock()
	defer s.localSnapMu.RUnlock()
	if s.localSnap == nil {
		return LocalEntry{}, false, false
	}
	e, ok := s.localSnap[rel]
	return e, ok, true
}

func (s *execState) setLocalSnapEntry(e LocalEntry) {
	s.localSnapMu.Lock()
	defer s.localSnapMu.Unlock()
	s.localMutated = true
	if s.localDirtyPaths != nil {
		s.localDirtyPaths[e.RelPath] = struct{}{}
	}
	if s.localSnap == nil {
		return
	}
	s.localSnap[e.RelPath] = e
}

func (s *execState) actualLocalPath(rel string) string {
	if entry, ok, _ := s.lookupLocalSnap(rel); ok {
		return entry.ActualPath()
	}
	ancs := AncestorDirs(rel)
	for i := len(ancs) - 1; i >= 0; i-- {
		anc := ancs[i]
		if entry, ok, _ := s.lookupLocalSnap(anc); ok && entry.RawRelPath != "" {
			return entry.RawRelPath + strings.TrimPrefix(rel, anc)
		}
	}
	return rel
}

func (s *execState) actualLocalTargetPath(dst string) string {
	parent := ParentPath(dst)
	if parent == "" {
		return dst
	}
	return s.actualLocalPath(parent) + "/" + path.Base(dst)
}

func (s *execState) actualRemotePath(rel string) string {
	if entry, ok := s.lookupRemoteSnap(rel); ok {
		return entry.ActualPath()
	}
	ancs := AncestorDirs(rel)
	for i := len(ancs) - 1; i >= 0; i-- {
		anc := ancs[i]
		if entry, ok := s.lookupRemoteSnap(anc); ok && entry.RawRelPath != "" {
			return entry.RawRelPath + strings.TrimPrefix(rel, anc)
		}
	}
	return rel
}

func (s *execState) actualRemoteTargetPath(dst string) string {
	parent := ParentPath(dst)
	if parent == "" {
		return dst
	}
	return s.actualRemotePath(parent) + "/" + path.Base(dst)
}

func (s *execState) ensureLocalSnapAncestors(rel string) {
	ancs := AncestorDirs(rel)
	if len(ancs) == 0 {
		return
	}
	for _, anc := range ancs {
		if _, exists, hasSnap := s.lookupLocalSnap(anc); !hasSnap || exists {
			continue
		}
		ancActual := s.actualLocalPath(anc)
		if fi, err := s.localRoot.Stat(filepath.FromSlash(ancActual)); err == nil && fi.IsDir() {
			dev, ino := extractDevIno(fi)
			s.setLocalSnapEntry(LocalEntry{
				RelPath:    anc,
				RawRelPath: rawPathIfDiff(ancActual, anc),
				EntryType:  EntryDir,
				ModTimeNs:  fi.ModTime().UnixNano(),
				Dev:        dev,
				Ino:        ino,
			})
		}
	}
}

func (s *execState) deleteLocalSnapEntry(rel string) {
	s.localSnapMu.Lock()
	defer s.localSnapMu.Unlock()
	s.localMutated = true
	if s.localDirtyPaths != nil {
		s.localDirtyPaths[rel] = struct{}{}
	}
	if s.localSnap == nil {
		return
	}
	delete(s.localSnap, rel)
}

func (s *execState) moveLocalSnapEntry(src, dst string, isDir bool, srcActual, dstActual string) {
	var newInfo os.FileInfo
	if !isDir && s.localRoot != nil && dstActual != "" {
		if info, err := s.localRoot.Lstat(filepath.FromSlash(dstActual)); err == nil {
			newInfo = info
		}
	}
	s.localSnapMu.Lock()
	defer s.localSnapMu.Unlock()
	s.localMutated = true
	if s.localDirtyPaths != nil {
		s.localDirtyPaths[src] = struct{}{}
		s.localDirtyPaths[dst] = struct{}{}
	}
	if s.localSnap == nil {
		return
	}
	if entry, ok := s.localSnap[src]; ok {
		delete(s.localSnap, src)
		entry.RelPath = dst
		entry.RawRelPath = rawPathIfDiff(dstActual, dst)
		if newInfo != nil && entry.EntryType == EntryFile && newInfo.Mode().IsRegular() {
			dev, ino := extractDevIno(newInfo)
			if (entry.Ino == 0 || (dev == entry.Dev && ino == entry.Ino)) &&
				newInfo.Size() == entry.Size &&
				newInfo.ModTime().UnixNano() == entry.ModTimeNs {
				entry.ChangeTimeNs = localChangeTimeNs(newInfo)
			}
		}
		s.localSnap[dst] = entry
	}
	if isDir {
		prefix := src + "/"
		moved := make([]LocalEntry, 0)
		for p, child := range s.localSnap {
			if strings.HasPrefix(p, prefix) {
				moved = append(moved, child)
				delete(s.localSnap, p)
				if s.localDirtyPaths != nil {
					s.localDirtyPaths[p] = struct{}{}
				}
			}
		}
		for _, child := range moved {
			newPath := dst + strings.TrimPrefix(child.RelPath, src)
			newActual := dstActual + strings.TrimPrefix(child.ActualPath(), srcActual)
			child.RelPath = newPath
			child.RawRelPath = rawPathIfDiff(newActual, newPath)
			s.localSnap[newPath] = child
			if s.localDirtyPaths != nil {
				s.localDirtyPaths[newPath] = struct{}{}
			}
		}
	}
}

func (s *execState) lookupRemoteSnap(rel string) (RemoteEntry, bool) {
	s.remoteSnapMu.RLock()
	defer s.remoteSnapMu.RUnlock()
	if s.remoteSnap == nil {
		return RemoteEntry{}, false
	}
	e, ok := s.remoteSnap[rel]
	return e, ok
}

func (s *execState) remoteSnapshotExists(rel string) (exists, known bool) {
	s.remoteSnapMu.RLock()
	defer s.remoteSnapMu.RUnlock()
	if s.remoteSnap == nil {
		return false, false
	}
	_, exists = s.remoteSnap[rel]
	return exists, true
}

func (s *execState) setRemoteSnapEntry(e RemoteEntry) {
	s.remoteSnapMu.Lock()
	defer s.remoteSnapMu.Unlock()
	s.remoteMutated = true
	if s.remoteDirtyPaths != nil {
		s.remoteDirtyPaths[e.RelPath] = struct{}{}
	}
	if s.remoteSnap == nil {
		return
	}
	s.remoteSnap[e.RelPath] = e
}

func (s *execState) deleteRemoteSnapEntry(rel string) {
	s.remoteSnapMu.Lock()
	defer s.remoteSnapMu.Unlock()
	s.remoteMutated = true
	if s.remoteDirtyPaths != nil {
		s.remoteDirtyPaths[rel] = struct{}{}
	}
	if s.remoteSnap == nil {
		return
	}
	delete(s.remoteSnap, rel)
}

func (s *execState) moveRemoteSnapEntry(src, dst string, isDir bool, srcActual, dstActual string) {
	s.remoteSnapMu.Lock()
	defer s.remoteSnapMu.Unlock()
	s.remoteMutated = true
	if s.remoteDirtyPaths != nil {
		s.remoteDirtyPaths[src] = struct{}{}
		s.remoteDirtyPaths[dst] = struct{}{}
	}
	if s.remoteSnap == nil {
		return
	}
	if entry, ok := s.remoteSnap[src]; ok {
		delete(s.remoteSnap, src)
		entry.RelPath = dst
		entry.RawRelPath = rawPathIfDiff(dstActual, dst)
		s.remoteSnap[dst] = entry
	}
	if isDir {
		prefix := src + "/"
		moved := make([]RemoteEntry, 0)
		for p, child := range s.remoteSnap {
			if strings.HasPrefix(p, prefix) {
				moved = append(moved, child)
				delete(s.remoteSnap, p)
				if s.remoteDirtyPaths != nil {
					s.remoteDirtyPaths[p] = struct{}{}
				}
			}
		}
		for _, child := range moved {
			newPath := dst + strings.TrimPrefix(child.RelPath, src)
			newActual := dstActual + strings.TrimPrefix(child.ActualPath(), srcActual)
			child.RelPath = newPath
			child.RawRelPath = rawPathIfDiff(newActual, newPath)
			s.remoteSnap[newPath] = child
			if s.remoteDirtyPaths != nil {
				s.remoteDirtyPaths[newPath] = struct{}{}
			}
		}
	}
}

func (s *execState) suppress(absPath string) {
	if s.exec.watcher != nil && absPath != "" {
		s.exec.watcher.Suppress(absPath, s.exec.effectiveEchoSuppressTTL())
	}
}

// confirmSuppressed records the state an engine write left absPath in, so
// later user changes inside the suppression window are not taken for echoes.
func (s *execState) confirmSuppressed(absPaths ...string) {
	if s.exec.watcher == nil {
		return
	}
	for _, absPath := range absPaths {
		s.exec.watcher.ConfirmSuppressed(absPath)
	}
}

func (s *execState) commitBaseline(upsert *BaselineEntry, deletePath string, log TransferLogEntry) error {
	return s.commitActionBaseline(0, nil, upsert, deletePath, log)
}

func (s *execState) commitActionBaseline(actionID int64, actionDone *bool, upsert *BaselineEntry, deletePath string, log TransferLogEntry) error {
	cctx, cancel := context.WithTimeout(s.commitCtx, baselineCommitTimeout)
	defer cancel()

	if s.actionCommitStore != nil && actionID > 0 {
		if err := s.actionCommitStore.CommitActionResult(cctx, s.task.ID, actionID, upsert, deletePath, log); err != nil {
			return err
		}
		if actionDone != nil {
			*actionDone = true
		}
	} else {
		if err := s.exec.store.CommitFileBaseline(cctx, s.task.ID, upsert, deletePath, log); err != nil {
			return err
		}
	}

	s.baseMu.Lock()
	if deletePath != "" {
		delete(s.baseline, deletePath)
	}
	if upsert != nil {
		s.baseline[upsert.RelPath] = *upsert
	}
	s.baseMu.Unlock()
	return nil
}

func (s *execState) logFailure(a Action, started time.Time, err error) {
	cctx, cancel := context.WithTimeout(s.commitCtx, baselineCommitTimeout)
	defer cancel()
	_ = s.exec.store.CommitFileBaseline(cctx, s.task.ID, nil, "", TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		TargetPath: a.TargetPath,
		Bytes:      0,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "failed",
		ErrorMsg:   err.Error(),
		CreatedAt:  time.Now().Unix(),
	})
}

func (s *execState) setActionState(actionID int64, state, errMsg string) {
	if s.actionStore == nil || actionID <= 0 {
		return
	}
	cctx, cancel := context.WithTimeout(s.commitCtx, baselineCommitTimeout)
	defer cancel()
	_ = s.actionStore.UpdateSyncActionState(cctx, actionID, state, errMsg)
}

func (s *execState) isOneDrive() bool {
	return s.caps.CaseInsensitive && s.caps.PreferredHash == provider.HashQuickXor
}

func (s *execState) validateOneDrivePath(relPath string) error {
	if !s.isOneDrive() {
		return nil
	}
	trimmed := strings.Trim(relPath, "/")
	if trimmed == "" {
		return nil
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if err := provider.ValidateOneDriveFilename(seg); err != nil {
			return &nonRetryableError{
				err: fmt.Errorf("OneDrive 不支持的文件名 %q: %w", relPath, err),
			}
		}
	}
	return nil
}

func isNonRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, provider.ErrAuthExpired) ||
		errors.Is(err, provider.ErrPermissionDenied) ||
		IsInsufficientSpace(err) ||
		errors.Is(err, provider.ErrRecoveryRequired) ||
		errors.Is(err, provider.ErrRemoteChanged) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrPermission) ||
		os.IsPermission(err) {
		return true
	}
	var nr *nonRetryableError
	return errors.As(err, &nr)
}

func (s *execState) retryBackoff(attempt int, err error) time.Duration {
	if errors.Is(err, provider.ErrRateLimited) {
		if delay := rateLimitDelay(s.pacer, err); delay > 0 {
			return delay
		}
	}
	base := s.exec.retryBaseBackoff
	if base <= 0 {
		base = defaultRetryBaseBackoff
	}
	d := base
	if attempt > 1 {
		// Attempt 1 -> 500ms, Attempt 2 -> 1500ms.
		d = base * 3
	}
	if s.exec.retryBaseBackoff <= 0 {
		return provider.JitterDuration(d)
	}
	return d
}

func (s *execState) execWithRetry(fn func() error) error {
	var lastErr error
	maxAttempts := defaultActionMaxAttempts
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			wait := s.retryBackoff(attempt, lastErr)
			if errors.Is(lastErr, provider.ErrRateLimited) && wait > provider.MaxInlineRetryAfter {
				return lastErr
			}
			if wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-s.execCtx.Done():
					timer.Stop()
					return s.execCtx.Err()
				case <-timer.C:
				}
			}
		}
		if s.aborted() {
			if s.execCtx.Err() != nil {
				return s.execCtx.Err()
			}
			if lastErr != nil {
				return lastErr
			}
			return provider.ErrRateLimited
		}

		err := fn()
		if err == nil {
			return nil
		}
		lastErr = s.pacer.RecordRateLimit(err)
		if errors.Is(lastErr, provider.ErrRateLimited) {
			if rateLimitDelay(s.pacer, lastErr) > provider.MaxInlineRetryAfter {
				return lastErr
			}
			// Providers with a shared pacer already performed inner HTTP retries;
			// cap executor-level retries on 429 to avoid multiplicative retry storms.
			if s.pacer != nil && maxAttempts > 2 {
				maxAttempts = 2
			}
		}
		if isNonRetryableError(lastErr) || s.aborted() {
			return lastErr
		}
	}
	return lastErr
}

// commitWithRetry retries transient local bookkeeping commits (SQLite) on
// s.commitCtx without consulting s.aborted(), so an already-applied remote
// mutation is never left uncommitted because of a rate limit or abort.
func (s *execState) commitWithRetry(fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < defaultActionMaxAttempts; attempt++ {
		if attempt > 0 {
			wait := s.retryBackoff(attempt, lastErr)
			if wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-s.commitCtx.Done():
					timer.Stop()
					return s.commitCtx.Err()
				case <-timer.C:
				}
			}
		}
		err := fn()
		if err == nil {
			return nil
		}
		lastErr = err
		if isNonRetryableError(lastErr) {
			return lastErr
		}
	}
	return lastErr
}

func (s *execState) runAction(qa queuedAction, writtenTargets map[string]bool) bool {
	a := qa.action
	started := time.Now()
	s.setActionState(qa.id, "running", "")

	var conflictState conflictRetryState
	var trashState trashRetryState
	var transfer transferResult
	var localMoveApplied, remoteMoveApplied, remoteMkdirApplied bool
	var remoteDeleteApplied bool
	var actionDone bool
	err := s.execWithRetry(func() error {
		switch a.Type {
		case ActionMkdirLocal:
			return s.execMkdirLocal(qa.id, &actionDone, a, started)
		case ActionMkdirRemote:
			return s.execMkdirRemote(qa.id, &actionDone, a, started, &remoteMkdirApplied)
		case ActionMoveLocal:
			return s.execMoveLocalWithDone(a, started, writtenTargets, &localMoveApplied, qa.id, &actionDone)
		case ActionMoveRemote:
			return s.execMoveRemoteWithDone(a, started, writtenTargets, &remoteMoveApplied, qa.id, &actionDone)
		case ActionUpload:
			return s.execUpload(qa.id, &actionDone, a, started, &transfer)
		case ActionDownload:
			return s.execDownload(qa.id, &actionDone, a, started, &transfer)
		case ActionDeleteLocal:
			return s.execDeleteLocal(qa.id, &actionDone, a, started)
		case ActionTrashLocal:
			return s.execTrashLocal(qa.id, &actionDone, a, started, &trashState)
		case ActionDeleteRemote:
			return s.execDeleteRemote(qa.id, &actionDone, a, started, &remoteDeleteApplied)
		case ActionConflictKeepBoth:
			return s.execConflictKeepBoth(a, started, &conflictState, qa.id)
		default:
			return &nonRetryableError{err: fmt.Errorf("unsupported action type: %s", a.Type)}
		}
	})

	if err == nil {
		s.recordActionSuccess()
		if !actionDone {
			s.setActionState(qa.id, "done", "")
		}
		return true
	}

	s.failAction(qa, started, err)
	return false
}

// failAction records a terminal action failure (auth expiry, cancellation, or
// a regular error) exactly like the tail of runAction.
func (s *execState) failAction(qa queuedAction, started time.Time, err error) {
	a := qa.action
	if s.handleAuthError(err) {
		s.setActionState(qa.id, "failed", err.Error())
		return
	}
	// Do not log spurious failure rows when cancelled externally (Pause/Stop).
	if errors.Is(err, context.Canceled) && s.execCtx.Err() != nil {
		return
	}
	if IsInsufficientSpace(err) && !errors.Is(err, ErrInsufficientSpace) {
		err = fmt.Errorf("%w: %w", ErrInsufficientSpace, err)
	}
	s.setActionState(qa.id, "failed", err.Error())
	s.recordActionFailure(a.Type, a.RelPath, err)
	if IsInsufficientSpace(err) {
		s.execCancel()
	}
	s.logFailure(a, started, err)
}

func (s *execState) verifyLocalDeletion(rel string) error {
	if s.task.Mode.IsMirror() {
		if err := verifyOpenedLocalRoot(s.localRoot); err != nil {
			return &nonRetryableError{err: err}
		}
	}
	return s.verifyLocalVersion(rel, true, false)
}

func (s *execState) verifyLocalVersion(rel string, allowMissing, expectEmpty bool) error {
	expected, exists, hasSnap := s.lookupLocalSnap(rel)
	if !hasSnap && !expectEmpty {
		return nil
	}
	exists = exists && !expectEmpty
	actualRel := s.actualLocalPath(rel)
	name := filepath.FromSlash(actualRel)
	info, err := s.localRoot.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) && (!exists || allowMissing) {
			return nil
		}
		return &nonRetryableError{err: wrapPermissionHint("verify local version", rel, err)}
	}
	if !exists || !MatchesLocalVersion(expected, info) {
		return &nonRetryableError{err: fmt.Errorf("local entry %q changed after scanning", rel)}
	}
	return nil
}

// MatchesLocalVersion checks the filesystem identity and observed file metadata.
func MatchesLocalVersion(expected LocalEntry, info os.FileInfo) bool {
	dev, ino := extractDevIno(info)
	if expected.Skipped || info.IsDir() != (expected.EntryType == EntryDir) ||
		(expected.Ino != 0 && (dev != expected.Dev || ino != expected.Ino)) {
		return false
	}
	return info.IsDir() || (info.Mode().IsRegular() && info.Size() == expected.Size &&
		info.ModTime().UnixNano() == expected.ModTimeNs &&
		(expected.ChangeTimeNs == 0 || localChangeTimeNs(info) == expected.ChangeTimeNs))
}

func observedRemoteVersion(entry RemoteEntry) provider.RemoteEntry {
	var modTime time.Time
	if entry.ModTimeNs != 0 {
		modTime = time.Unix(0, entry.ModTimeNs)
	}
	return provider.RemoteEntry{
		RemoteID: entry.RemoteID, ParentID: entry.RemoteParentID, IsDir: entry.EntryType == EntryDir,
		Size: entry.Size, ModTime: modTime, HashAlgo: provider.HashAlgo(entry.HashAlgo), Hash: entry.Hash, ETag: entry.ETag,
	}
}

func (s *execState) verifyRemoteVersion(rel string) error {
	s.remoteSnapMu.RLock()
	hasSnap := s.remoteSnap != nil
	entry, ok := s.remoteSnap[rel]
	s.remoteSnapMu.RUnlock()
	if !hasSnap {
		return nil
	}
	actualRel := s.actualRemotePath(rel)
	if ok {
		if entry.Skipped {
			return fmt.Errorf("%w: %q is excluded from syncing", provider.ErrRemoteChanged, rel)
		}
		if s.task.Mode == ModeMirrorUpload && entry.LogicalSHA256 != "" {
			sum, _, err := readMirrorRemoteFingerprint(s.execCtx, s.backend, entry, s.taskDown, s.exec.globalDownLimiter)
			if err != nil {
				return err
			}
			if sum != entry.LogicalSHA256 {
				return fmt.Errorf("%w: %q content no longer matches the mirror plan", provider.ErrRemoteChanged, rel)
			}
			return nil
		}
		version := observedRemoteVersion(entry)
		return provider.CheckRemoteVersion(s.execCtx, s.backend, actualRel, &version)
	}
	return provider.CheckRemoteVersion(s.execCtx, s.backend, actualRel, nil)
}

func (s *execState) execMkdirLocal(actionID int64, actionDone *bool, a Action, started time.Time) error {
	if s.task.Mode == ModeMirrorDownload {
		if err := s.verifyRemoteVersion(a.RelPath); err != nil {
			return err
		}
	}
	actualRel := s.actualLocalTargetPath(a.RelPath)
	absPath := localAbsPath(s.task.LocalPath, actualRel)
	name := filepath.FromSlash(actualRel)
	s.suppress(absPath)
	s.suppress(filepath.Dir(absPath))

	if err := mkdirAllInheritOwner(s.localRoot, name, 0o755); err != nil {
		return wrapPermissionHint("mkdir local", a.RelPath, err)
	}
	if s.exec.watcher != nil {
		s.exec.watcher.WatchDir(s.task.ID, absPath)
	}

	fi, err := s.localRoot.Stat(name)
	if err != nil {
		return wrapPermissionHint("stat created local dir", a.RelPath, err)
	}
	dev, ino := extractDevIno(fi)
	rem, _ := s.lookupRemoteSnap(a.RelPath)

	be := BaselineEntry{
		RelPath:         a.RelPath,
		EntryType:       EntryDir,
		LocalModTimeNs:  fi.ModTime().UnixNano(),
		LocalDev:        dev,
		LocalIno:        ino,
		RemoteID:        rem.RemoteID,
		RemoteModTimeNs: rem.ModTimeNs,
		RemoteETag:      rem.ETag,
		SyncedAt:        time.Now().Unix(),
	}
	s.ensureLocalSnapAncestors(a.RelPath)
	s.setLocalSnapEntry(LocalEntry{
		RelPath:    a.RelPath,
		RawRelPath: rawPathIfDiff(actualRel, a.RelPath),
		EntryType:  EntryDir,
		ModTimeNs:  fi.ModTime().UnixNano(),
		Dev:        dev,
		Ino:        ino,
	})
	return s.commitActionBaseline(actionID, actionDone, &be, "", TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	})
}

func (s *execState) execMkdirRemote(actionID int64, actionDone *bool, a Action, started time.Time, applied *bool) error {
	if err := s.validateOneDrivePath(a.RelPath); err != nil {
		return err
	}
	actualRel := s.actualRemoteTargetPath(a.RelPath)
	var remEntry provider.RemoteEntry
	if applied == nil || !*applied {
		if s.task.Mode == ModeMirrorUpload {
			if err := s.verifyLocalVersion(a.RelPath, false, false); err != nil {
				return err
			}
			if err := s.verifyRemoteVersion(a.RelPath); err != nil {
				return err
			}
		}
		var err error
		remEntry, err = s.backend.Mkdir(s.execCtx, actualRel)
		if err != nil {
			return fmt.Errorf("mkdir remote %q: %w", a.RelPath, err)
		}
		if applied != nil {
			*applied = true
		}
	} else {
		var err error
		remEntry, err = s.backend.Stat(s.execCtx, actualRel)
		if err != nil || !remEntry.IsDir {
			if err == nil {
				err = provider.ErrNotFound
			}
			return fmt.Errorf("verify created remote directory %q: %w", a.RelPath, err)
		}
	}

	var locMod int64
	var dev, ino uint64
	if fi, statErr := s.localRoot.Stat(filepath.FromSlash(s.actualLocalPath(a.RelPath))); statErr == nil {
		locMod = fi.ModTime().UnixNano()
		dev, ino = extractDevIno(fi)
	}

	be := BaselineEntry{
		RelPath:         a.RelPath,
		EntryType:       EntryDir,
		LocalModTimeNs:  locMod,
		LocalDev:        dev,
		LocalIno:        ino,
		RemoteID:        remEntry.RemoteID,
		RemoteModTimeNs: timeToUnixNano(remEntry.ModTime),
		RemoteETag:      remEntry.ETag,
		SyncedAt:        time.Now().Unix(),
	}
	if err := s.commitActionBaseline(actionID, actionDone, &be, "", TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		return err
	}
	s.setRemoteSnapEntry(RemoteEntry{
		RelPath:        a.RelPath,
		RawRelPath:     rawPathIfDiff(actualRel, a.RelPath),
		EntryType:      EntryDir,
		RemoteID:       remEntry.RemoteID,
		RemoteParentID: remEntry.ParentID,
		ModTimeNs:      timeToUnixNano(remEntry.ModTime),
		ETag:           remEntry.ETag,
	})
	return nil
}

func (s *execState) execMoveLocal(a Action, started time.Time, writtenTargets map[string]bool, applied *bool, actionID int64) error {
	return s.execMoveLocalWithDone(a, started, writtenTargets, applied, actionID, nil)
}

func (s *execState) execMoveLocalWithDone(a Action, started time.Time, writtenTargets map[string]bool, applied *bool, actionID int64, actionDone *bool) error {
	srcActual := s.actualLocalPath(a.RelPath)
	dstActual := s.actualLocalTargetPath(a.TargetPath)
	srcAbs := localAbsPath(s.task.LocalPath, srcActual)
	dstAbs := localAbsPath(s.task.LocalPath, dstActual)
	srcName := filepath.FromSlash(srcActual)
	dstName := filepath.FromSlash(dstActual)

	if err := mkdirAllInheritOwner(s.localRoot, filepath.Dir(dstName), 0o755); err != nil {
		return wrapPermissionHint("prepare move local parent", a.TargetPath, err)
	}
	s.suppress(srcAbs)
	s.suppress(dstAbs)
	s.suppress(filepath.Dir(srcAbs))
	s.suppress(filepath.Dir(dstAbs))

	performed := applied == nil || !*applied
	if performed {
		if err := s.verifyLocalVersion(a.RelPath, false, false); err != nil {
			return err
		}
		if err := s.verifyLocalVersion(a.TargetPath, false, false); err != nil {
			// A case-only rename on a case-insensitive volume can address one inode twice.
			src, srcErr := s.localRoot.Lstat(srcName)
			dst, dstErr := s.localRoot.Lstat(dstName)
			if !strings.EqualFold(a.RelPath, a.TargetPath) || srcErr != nil || dstErr != nil || !os.SameFile(src, dst) {
				return err
			}
		}
		if err := s.localRoot.Rename(srcName, dstName); err != nil {
			if isPermissionError(err) {
				return fmt.Errorf("move local %q -> %q（%s）: %w", a.RelPath, a.TargetPath, trimACLRemediationHint, err)
			}
			return fmt.Errorf("move local %q -> %q: %w", a.RelPath, a.TargetPath, err)
		}
		s.confirmSuppressed(srcAbs, dstAbs)
		if applied != nil {
			*applied = true
		}
		s.ensureLocalSnapAncestors(a.TargetPath)
		s.moveLocalSnapEntry(a.RelPath, a.TargetPath, a.EntryType == EntryDir, srcActual, dstActual)
		if actionID > 0 {
			s.checkpointAction(actionID, a, map[string]bool{stepMoveApplied: true})
		}
	}

	// Never commit temporary swap legs to tree_baseline.
	if a.IsTempMove {
		return nil
	}
	if writtenTargets != nil {
		writtenTargets[a.TargetPath] = true
	}

	if a.EntryType == EntryDir {
		if err := s.deleteBaselineSubtree(a.RelPath); err != nil {
			return err
		}
		if rem, hasRem := s.lookupRemoteSnap(a.TargetPath); hasRem {
			fi, _ := s.localRoot.Stat(dstName)
			dev, ino := extractDevIno(fi)
			var mtimeNs int64
			if fi != nil {
				mtimeNs = fi.ModTime().UnixNano()
			}
			be := BaselineEntry{
				RelPath:         a.TargetPath,
				EntryType:       EntryDir,
				LocalModTimeNs:  mtimeNs,
				LocalDev:        dev,
				LocalIno:        ino,
				RemoteID:        rem.RemoteID,
				RemoteModTimeNs: rem.ModTimeNs,
				RemoteETag:      rem.ETag,
				SyncedAt:        time.Now().Unix(),
			}
			if err := s.commitActionBaseline(actionID, actionDone, &be, "", TransferLogEntry{
				TaskID:     s.task.ID,
				RunID:      s.run.ID,
				ActionType: string(a.Type),
				RelPath:    a.RelPath,
				TargetPath: a.TargetPath,
				DurationMs: time.Since(started).Milliseconds(),
				Status:     "ok",
				CreatedAt:  time.Now().Unix(),
			}); err != nil {
				return err
			}
		}
		if performed {
			s.runMu.Lock()
			s.run.MovedCnt++
			s.runMu.Unlock()
		}
		return nil
	}

	// Determine logical source path and whether old baseline key should be removed.
	logicalSrc := a.RelPath
	deletePath := a.RelPath
	if a.FromTempMove {
		logicalSrc = a.OriginalSource
		if a.OriginalSource != "" && a.OriginalSource != a.TargetPath && !writtenTargets[a.OriginalSource] {
			deletePath = a.OriginalSource
		} else {
			deletePath = ""
		}
	}

	rem, hasRem := s.lookupRemoteSnap(a.TargetPath)
	if !hasRem {
		// Local-only rename (e.g. case-collision rename before Phase 30 upload):
		// drop old baseline entry and let Phase 30 upload commit the new target.
		if err := s.commitActionBaseline(actionID, actionDone, nil, deletePath, TransferLogEntry{
			TaskID:     s.task.ID,
			RunID:      s.run.ID,
			ActionType: string(a.Type),
			RelPath:    logicalSrc,
			TargetPath: a.TargetPath,
			Bytes:      a.Size,
			DurationMs: time.Since(started).Milliseconds(),
			Status:     "ok",
			CreatedAt:  time.Now().Unix(),
		}); err != nil {
			return err
		}
		if performed {
			s.runMu.Lock()
			s.run.MovedCnt++
			s.runMu.Unlock()
		}
		return nil
	}

	fi, err := s.localRoot.Stat(dstName)
	if err != nil {
		return fmt.Errorf("stat moved local %q: %w", a.TargetPath, err)
	}
	dev, ino := extractDevIno(fi)

	s.baseMu.RLock()
	oldBase := s.baseline[logicalSrc]
	s.baseMu.RUnlock()

	be := BaselineEntry{
		RelPath:         a.TargetPath,
		EntryType:       EntryFile,
		Size:            fi.Size(),
		LocalModTimeNs:  fi.ModTime().UnixNano(),
		LocalDev:        dev,
		LocalIno:        ino,
		LocalHashAlgo:   oldBase.LocalHashAlgo,
		LocalHash:       oldBase.LocalHash,
		RemoteID:        rem.RemoteID,
		RemoteSize:      rem.Size,
		RemoteModTimeNs: rem.ModTimeNs,
		RemoteHashAlgo:  rem.HashAlgo,
		RemoteHash:      rem.Hash,
		RemoteETag:      rem.ETag,
		SyncedAt:        time.Now().Unix(),
	}

	if err := s.commitActionBaseline(actionID, actionDone, &be, deletePath, TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    logicalSrc,
		TargetPath: a.TargetPath,
		Bytes:      fi.Size(),
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		return err
	}
	if performed {
		s.runMu.Lock()
		s.run.MovedCnt++
		s.runMu.Unlock()
	}
	return nil
}

func hasRemoteVersionFields(e provider.RemoteEntry) bool {
	return e.RemoteID != "" || !e.ModTime.IsZero() || e.Hash != "" || e.ETag != ""
}

func (s *execState) execMoveRemote(a Action, started time.Time, writtenTargets map[string]bool, applied *bool, actionID int64) error {
	return s.execMoveRemoteWithDone(a, started, writtenTargets, applied, actionID, nil)
}

func (s *execState) execMoveRemoteWithDone(a Action, started time.Time, writtenTargets map[string]bool, applied *bool, actionID int64, actionDone *bool) error {
	if err := s.validateOneDrivePath(a.TargetPath); err != nil {
		return err
	}
	srcActual := s.actualRemotePath(a.RelPath)
	dstActual := s.actualRemoteTargetPath(a.TargetPath)
	performed := applied == nil || !*applied
	if performed {
		s.remoteSnapMu.RLock()
		hasSnap := s.remoteSnap != nil
		srcEntry, hasSrc := s.remoteSnap[a.RelPath]
		_, hasDst := s.remoteSnap[a.TargetPath]
		s.remoteSnapMu.RUnlock()

		var expected provider.RemoteEntry
		if hasSrc {
			expected = observedRemoteVersion(srcEntry)
		}
		// Let MoveIfUnchanged perform the single fresh src/dst version check on
		// the normal case (known src with version fields, free dst).
		if hasSnap && (!hasSrc || srcEntry.Skipped || (s.task.Mode == ModeMirrorUpload && srcEntry.LogicalSHA256 != "") || !hasRemoteVersionFields(expected)) {
			if err := s.verifyRemoteVersion(a.RelPath); err != nil {
				return err
			}
		}
		if hasSnap && hasDst {
			if err := s.verifyRemoteVersion(a.TargetPath); err != nil {
				return err
			}
		}
		if err := provider.MoveIfUnchanged(provider.WithFreshMetadata(s.execCtx), s.backend, srcActual, dstActual, expected); err != nil {
			return fmt.Errorf("move remote %q -> %q: %w", a.RelPath, a.TargetPath, err)
		}
		if applied != nil {
			*applied = true
		}
		s.moveRemoteSnapEntry(a.RelPath, a.TargetPath, a.EntryType == EntryDir, srcActual, dstActual)
		if actionID > 0 {
			s.checkpointAction(actionID, a, map[string]bool{stepMoveApplied: true})
		}
	}
	return s.finishRemoteMove(actionID, actionDone, a, started, writtenTargets, dstActual, performed, nil)
}

// finishRemoteMove commits an applied remote move. moved carries destination
// metadata already observed by the caller (batch moves); nil means Stat it.
func (s *execState) finishRemoteMove(actionID int64, actionDone *bool, a Action, started time.Time, writtenTargets map[string]bool, dstActual string, performed bool, moved *provider.RemoteEntry) error {
	// Never commit temporary swap legs to tree_baseline.
	if a.IsTempMove {
		if entry, ok := s.lookupRemoteSnap(a.TargetPath); ok {
			current, err := s.backend.Stat(provider.WithFreshMetadata(s.execCtx), entry.ActualPath())
			if err != nil {
				return fmt.Errorf("stat staged remote move %q: %w", a.TargetPath, err)
			}
			entry.RemoteID = current.RemoteID
			entry.RemoteParentID = current.ParentID
			entry.ModTimeNs = timeToUnixNano(current.ModTime)
			entry.ETag = current.ETag
			s.setRemoteSnapEntry(entry)
		}
		return nil
	}
	if writtenTargets != nil {
		writtenTargets[a.TargetPath] = true
	}

	logicalSrc := a.RelPath
	deletePath := a.RelPath
	if a.FromTempMove {
		logicalSrc = a.OriginalSource
		if a.OriginalSource != "" && a.OriginalSource != a.TargetPath && !writtenTargets[a.OriginalSource] {
			deletePath = a.OriginalSource
		} else {
			deletePath = ""
		}
	}

	s.baseMu.RLock()
	oldBase := s.baseline[logicalSrc]
	s.baseMu.RUnlock()

	// Stat remote destination to capture updated ETag / ModTime / RemoteID.
	var remEntry provider.RemoteEntry
	var remStat provider.RemoteEntry
	var statErr error
	if moved != nil {
		remStat = *moved
	} else {
		remStat, statErr = s.backend.Stat(provider.WithFreshMetadata(s.execCtx), dstActual)
	}
	if statErr != nil {
		if s.handleAuthError(statErr) {
			return statErr
		}
		// Fallback to previous known remote metadata when provider does not support Stat after Move.
		remEntry = provider.RemoteEntry{
			RemoteID: oldBase.RemoteID,
			Size:     oldBase.RemoteSize,
			HashAlgo: provider.HashAlgo(oldBase.RemoteHashAlgo),
			Hash:     oldBase.RemoteHash,
			ETag:     oldBase.RemoteETag,
		}
		if oldBase.RemoteModTimeNs != 0 {
			remEntry.ModTime = time.Unix(0, oldBase.RemoteModTimeNs)
		}
	} else {
		remEntry = remStat
	}

	fi, locErr := s.localRoot.Stat(filepath.FromSlash(s.actualLocalPath(a.TargetPath)))
	var locSize, locMtime int64
	var dev, ino uint64
	if locErr == nil {
		if !fi.IsDir() {
			locSize = fi.Size()
		}
		locMtime = fi.ModTime().UnixNano()
		dev, ino = extractDevIno(fi)
	} else if loc, ok, _ := s.lookupLocalSnap(a.TargetPath); ok {
		locSize = loc.Size
		locMtime = loc.ModTimeNs
		dev, ino = loc.Dev, loc.Ino
	}

	locHashAlgo, locHash := oldBase.LocalHashAlgo, oldBase.LocalHash
	if loc, ok, _ := s.lookupLocalSnap(a.TargetPath); ok && loc.Hash != "" {
		locHashAlgo, locHash = loc.HashAlgo, loc.Hash
	}

	remSize := remEntry.Size
	if a.EntryType == EntryDir {
		remSize = 0
	} else if remSize == 0 && !s.task.CryptEnabled && !s.task.CompressionEnabled {
		remSize = locSize
	}

	be := BaselineEntry{
		RelPath:         a.TargetPath,
		EntryType:       a.EntryType,
		Size:            locSize,
		LocalModTimeNs:  locMtime,
		LocalDev:        dev,
		LocalIno:        ino,
		LocalHashAlgo:   locHashAlgo,
		LocalHash:       locHash,
		RemoteID:        remEntry.RemoteID,
		RemoteSize:      remSize,
		RemoteModTimeNs: timeToUnixNano(remEntry.ModTime),
		RemoteHashAlgo:  normalizeHashAlgo(remEntry.HashAlgo),
		RemoteHash:      remEntry.Hash,
		RemoteETag:      remEntry.ETag,
		SyncedAt:        time.Now().Unix(),
	}

	if err := s.commitActionBaseline(actionID, actionDone, &be, deletePath, TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    logicalSrc,
		TargetPath: a.TargetPath,
		Bytes:      locSize,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		return err
	}
	if performed {
		s.runMu.Lock()
		s.run.MovedCnt++
		s.runMu.Unlock()
	}
	s.setRemoteSnapEntry(RemoteEntry{
		RelPath:        a.TargetPath,
		RawRelPath:     rawPathIfDiff(dstActual, a.TargetPath),
		EntryType:      a.EntryType,
		RemoteID:       remEntry.RemoteID,
		RemoteParentID: remEntry.ParentID,
		Size:           remSize,
		ModTimeNs:      timeToUnixNano(remEntry.ModTime),
		HashAlgo:       normalizeHashAlgo(remEntry.HashAlgo),
		Hash:           remEntry.Hash,
		ETag:           remEntry.ETag,
	})
	return nil
}

func (s *execState) execUpload(actionID int64, actionDone *bool, a Action, started time.Time, result *transferResult) error {
	if err := s.validateOneDrivePath(a.RelPath); err != nil {
		return err
	}
	var txID string
	if !result.applied {
		if err := s.verifyLocalVersion(a.RelPath, false, false); err != nil {
			return err
		}
		var (
			be   BaselineEntry
			size int64
			err  error
		)
		be, size, txID, err = s.uploadFileWithProgress(a.RelPath, a.RelPath, true)
		if err != nil {
			return err
		}
		*result = transferResult{baseline: be, bytes: size, applied: true}
	}
	be, size := result.baseline, result.bytes
	if txID != "" {
		defer func() {
			if txID != "" && s.exec.progress != nil {
				s.exec.progress.FinishTransfer(txID)
			}
		}()
	}

	if err := s.commitActionBaseline(actionID, actionDone, &be, "", TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		Bytes:      size,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		return err
	}

	s.runMu.Lock()
	s.run.UploadedCnt++
	s.run.BytesUp += size
	s.runMu.Unlock()
	if s.exec.progress != nil {
		s.exec.progress.CompleteTransfer(txID, s.task.ID, "upload", size)
		txID = ""
	}
	return nil
}

func (s *execState) uploadFile(relPath, observedLocalPath string) (BaselineEntry, int64, error) {
	be, size, _, err := s.uploadFileWithProgress(relPath, observedLocalPath, false)
	return be, size, err
}

func (s *execState) uploadFileWithProgress(relPath, observedLocalPath string, deferFinish bool) (BaselineEntry, int64, string, error) {
	localActual := s.actualLocalPath(relPath)
	remoteActual := s.actualRemotePath(relPath)
	f, err := s.localRoot.Open(filepath.FromSlash(localActual))
	if err != nil {
		return BaselineEntry{}, 0, "", wrapPermissionHint("open local file for upload", relPath, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return BaselineEntry{}, 0, "", wrapPermissionHint("stat local file for upload", relPath, err)
	}
	if !fi.Mode().IsRegular() {
		return BaselineEntry{}, 0, "", &nonRetryableError{err: fmt.Errorf("local source %q is not a regular file", relPath)}
	}
	if expected, ok, _ := s.lookupLocalSnap(observedLocalPath); ok && !MatchesLocalVersion(expected, fi) {
		return BaselineEntry{}, 0, "", &nonRetryableError{err: fmt.Errorf("local source %q changed after scanning", relPath)}
	}
	size := fi.Size()
	modTime := fi.ModTime()
	dev, ino := extractDevIno(fi)

	txID := s.exec.progress.StartTransfer(s.task.ID, relPath, "upload", size)
	keepTx := false
	defer func() {
		if !keepTx {
			s.exec.progress.FinishTransfer(txID)
		}
	}()

	rl := NewRateLimitedReader(
		s.execCtx,
		f,
		s.taskUp,
		s.exec.globalUpLimiter,
		func(delta int64) {
			s.exec.progress.AddBytes(txID, delta)
		},
	)

	// Compute preferred local hash on the fly at zero extra disk I/O cost while
	// preserving io.ReadSeeker end-to-end so providers like Quark never spill to /tmp.
	// When sibling upload_only tasks share this local tree, the same read also produces
	// the hashes their remotes prefer, and hashes they already computed are reused.
	var reader io.ReadSeeker = rl
	var tee *teeReadSeeker
	hashAlgo := s.caps.PreferredHash
	siblingAlgos := siblingHashAlgosFrom(s.execCtx)
	if s.task.CryptEnabled {
		// Native crypt resume reads from a seekable ciphertext spool.
		siblingAlgos = nil
	}
	hashPlan := planUploadHashes(s.execCtx, fi, hashAlgo, siblingAlgos)
	defer hashPlan.finish(nil)
	if hashPlan.hasher != nil {
		tee = newTeeReadSeeker(rl, hashPlan.hasher)
		reader = tee
	}

	// Skip redundant pre-upload remote Stat in upload_only + local_wins where
	// local is authoritative (still honoring Skipped/oversize exclusions).
	if entry, ok := s.lookupRemoteSnap(relPath); ok && entry.Skipped {
		return BaselineEntry{}, 0, "", fmt.Errorf("%w: %q is excluded from syncing", provider.ErrRemoteChanged, relPath)
	}
	if s.run.TriggerType == TriggerFileRetry || s.task.Mode == ModeMirrorUpload || !(s.task.Mode == ModeUploadOnly && s.task.ConflictPolicy == ConflictLocalWins) {
		if err := s.verifyRemoteVersion(relPath); err != nil {
			return BaselineEntry{}, 0, "", err
		}
	}
	// Do NOT force WithFreshMetadata on Put: parent directory FIDs should reuse
	// in-run provider caches instead of re-enumerating every ancestor per file.
	putCtx := s.execCtx
	var resumePath, cryptSpoolPath string
	var cryptUploader provider.CryptResumableUploader
	if s.exec.uploadResumeDir != "" && !s.task.CompressionEnabled {
		if s.task.CryptEnabled {
			// Crypt tasks can resume when the backend can persist a local
			// ciphertext spool and its native driver resumes multipart parts.
			// A plaintext hasher cannot be fed from an unthrottled ReaderAt
			// spool, so keep the streaming path in that case.
			// Stream destructive replacements so a ciphertext spool cannot
			// exhaust local storage after the previous target was removed.
			if cru, ok := s.backend.(provider.CryptResumableUploader); ok && !s.replacementQuota && hashPlan.hasher == nil && cru.CryptUploadResumeSupported() {
				if mkErr := s.exec.ensureUploadResumeDir(); mkErr == nil {
					sum := sha256.Sum256([]byte(relPath))
					resumePath = filepath.Join(s.exec.uploadResumeDir, fmt.Sprintf("%s_%x.json", s.task.ID, sum[:8]))
					cryptSpoolPath = resumePath + ".cipher"
					cryptUploader = cru
					putCtx = provider.WithUploadResumePath(putCtx, resumePath)
				}
			}
		} else if mkErr := s.exec.ensureUploadResumeDir(); mkErr == nil {
			sum := sha256.Sum256([]byte(relPath))
			resumePath = filepath.Join(s.exec.uploadResumeDir, fmt.Sprintf("%s_%x.json", s.task.ID, sum[:8]))
			putCtx = provider.WithUploadResumePath(putCtx, resumePath)
		}
	}

	cleanupResume := func() {
		if resumePath != "" {
			_ = os.Remove(resumePath)
		}
		provider.RemoveCryptSpool(cryptSpoolPath)
	}

	var remEntry provider.RemoteEntry
	localReserve, cloudReserve := s.exec.spaceReserves(putCtx)
	storedSize := size
	if sizing, ok := s.backend.(interface{ UploadStoredSize(int64) int64 }); ok {
		storedSize = sizing.UploadStoredSize(size)
	} else if s.task.CryptEnabled || s.task.CompressionEnabled {
		storedSize = -1
	}
	var uploadedBytes int64
	if !s.replacementQuota {
		_, releaseQuota, err := s.exec.capacity.cloudReading(putCtx, s.task.RemoteID, s.backend, cloudReserve, max(0, storedSize), reserveUpload)
		if err != nil {
			return BaselineEntry{}, 0, "", err
		}
		defer func() { releaseQuota(uploadedBytes) }()
	}
	if cryptUploader != nil {
		putCtx = provider.WithCryptSpoolWriter(putCtx, func(dir string, dst io.Writer, size int64) (io.Writer, func(), error) {
			opened, err := os.Open(dir)
			if err != nil {
				return nil, nil, err
			}
			reservation, err := s.exec.capacity.reserveLocal(opened, "应用数据卷", localReserve, size)
			if err != nil {
				_ = opened.Close()
				return nil, nil, err
			}
			cw := &spaceCheckedWriter{reservation: reservation, w: dst}
			return cw, func() {
				cw.flush()
				reservation.release()
				_ = opened.Close()
			}, nil
		})
		remEntry, err = cryptUploader.PutCryptResumable(putCtx, remoteActual, reader, size, modTime, cryptSpoolPath, resumePath)
	} else {
		remEntry, err = s.backend.Put(putCtx, remoteActual, reader, size, modTime)
	}
	if err != nil {
		if resumePath != "" &&
			isNonRetryableError(err) && !IsInsufficientSpace(err) &&
			!errors.Is(err, context.Canceled) &&
			!errors.Is(err, context.DeadlineExceeded) &&
			s.execCtx.Err() == nil {
			cleanupResume()
		}
		return BaselineEntry{}, 0, "", fmt.Errorf("upload %q: %w", relPath, err)
	}
	cleanupResume()
	if later, err := f.Stat(); err != nil || later.Size() != size || !later.ModTime().Equal(modTime) {
		uploadedBytes = max(max(0, storedSize), remEntry.Size)
		return BaselineEntry{}, 0, "", &nonRetryableError{err: fmt.Errorf("local source %q changed during upload", relPath)}
	}

	// Capture authoritative remote metadata (especially real remote mtime/ETag/ciphertext size)
	// via Stat if Put omitted them.
	if remEntry.ModTime.IsZero() || (remEntry.Size == 0 && (size > 0 || s.task.CryptEnabled || s.task.CompressionEnabled)) {
		if stEntry, stErr := s.backend.Stat(s.execCtx, remoteActual); stErr == nil {
			remEntry = stEntry
		} else if errors.Is(stErr, provider.ErrAuthExpired) {
			uploadedBytes = max(max(0, storedSize), remEntry.Size)
			return BaselineEntry{}, 0, "", stErr
		}
	}
	uploadedBytes = max(max(0, storedSize), remEntry.Size)

	var localHashAlgo, localHash string
	var recordedPrimary string
	streamSum := []byte{}
	if tee != nil {
		streamSum = tee.sumBytes(size)
		if streamSum == nil && !s.task.CryptEnabled && !s.task.CompressionEnabled {
			recordedPrimary = tee.recordedSum(hashAlgo)
		}
	} else if !s.task.CryptEnabled && !s.task.CompressionEnabled {
		recordedPrimary = rl.recordedSum(hashAlgo)
	}
	if sumHex := hashPlan.finishWithPrimary(streamSum, recordedPrimary); sumHex != "" {
		localHashAlgo = normalizeHashAlgo(hashAlgo)
		localHash = sumHex
		if recordedPrimary != "" && localHash == recordedPrimary {
			if cache := localHashCacheFrom(s.execCtx); cache != nil {
				if key, ok := localHashKeyFromInfo(fi, provider.HashAlgo(localHashAlgo)); ok {
					cache.store(key, localHash)
				}
			}
		}
	}
	remoteHashUnreliable := s.caps.RemoteHashUnreliable || s.task.RemoteDriver == string(provider.DriverBaiduPan)
	if localHash == "" {
		if loc, ok, _ := s.lookupLocalSnap(relPath); ok && loc.Hash != "" && hashAlgoCompatible(normalizeHashAlgo(hashAlgo), loc.HashAlgo) {
			localHashAlgo = loc.HashAlgo
			localHash = loc.Hash
		} else if !remoteHashUnreliable && !s.task.CryptEnabled && !s.task.CompressionEnabled && remEntry.Hash != "" &&
			hashAlgoCompatible(normalizeHashAlgo(hashAlgo), normalizeHashAlgo(remEntry.HashAlgo)) {
			localHashAlgo = normalizeHashAlgo(remEntry.HashAlgo)
			localHash = strings.ToLower(strings.TrimSpace(remEntry.Hash))
			if cache := localHashCacheFrom(s.execCtx); cache != nil {
				if key, ok := localHashKeyFromInfo(fi, provider.HashAlgo(localHashAlgo)); ok {
					cache.store(key, localHash)
				}
			}
		} else if remoteHashUnreliable && !s.task.CryptEnabled && !s.task.CompressionEnabled && isSupportedHashAlgo(hashAlgo) {
			if sum, stable, hashErr := computeVerifiedFileHashWithMeta(s.execCtx, s.localRoot, filepath.FromSlash(localActual), hashAlgo, size, modTime.UnixNano(), dev, ino, localChangeTimeNs(fi)); hashErr == nil && stable && sum != "" {
				localHashAlgo = normalizeHashAlgo(hashAlgo)
				localHash = sum
			}
		}
	}
	if localHash != "" {
		if loc, ok, _ := s.lookupLocalSnap(relPath); ok && (loc.Hash == "" || !strings.EqualFold(loc.Hash, localHash) || !strings.EqualFold(loc.HashAlgo, localHashAlgo)) {
			loc.HashAlgo = localHashAlgo
			loc.Hash = localHash
			s.setLocalSnapEntry(loc)
		}
	}

	remSize := remEntry.Size
	if remSize == 0 && !s.task.CryptEnabled && !s.task.CompressionEnabled {
		remSize = size
	}

	be := BaselineEntry{
		RelPath:         relPath,
		EntryType:       EntryFile,
		Size:            size,
		LocalModTimeNs:  modTime.UnixNano(),
		LocalDev:        dev,
		LocalIno:        ino,
		LocalHashAlgo:   localHashAlgo,
		LocalHash:       localHash,
		RemoteID:        remEntry.RemoteID,
		RemoteSize:      remSize,
		RemoteModTimeNs: timeToUnixNano(remEntry.ModTime),
		RemoteHashAlgo:  normalizeHashAlgo(remEntry.HashAlgo),
		RemoteHash:      remEntry.Hash,
		RemoteETag:      remEntry.ETag,
		SyncedAt:        time.Now().Unix(),
	}
	s.setRemoteSnapEntry(RemoteEntry{
		RelPath:        relPath,
		RawRelPath:     rawPathIfDiff(remoteActual, relPath),
		EntryType:      EntryFile,
		RemoteID:       remEntry.RemoteID,
		RemoteParentID: remEntry.ParentID,
		Size:           remSize,
		ModTimeNs:      timeToUnixNano(remEntry.ModTime),
		HashAlgo:       normalizeHashAlgo(remEntry.HashAlgo),
		Hash:           remEntry.Hash,
		ETag:           remEntry.ETag,
	})
	if deferFinish {
		keepTx = true
		return be, size, txID, nil
	}
	return be, size, "", nil
}

func (s *execState) execDownload(actionID int64, actionDone *bool, a Action, started time.Time, result *transferResult) error {
	var txID string
	if !result.applied {
		be, written, tid, err := s.downloadFileAtomicWithProgress(a.RelPath, false, true)
		if err != nil {
			return err
		}
		*result = transferResult{baseline: be, bytes: written, applied: true}
		txID = tid
	}
	be, written := result.baseline, result.bytes
	if txID != "" {
		defer func() {
			if txID != "" && s.exec.progress != nil {
				s.exec.progress.FinishTransfer(txID)
			}
		}()
	}

	if err := s.commitActionBaseline(actionID, actionDone, &be, "", TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		Bytes:      written,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		return err
	}

	s.runMu.Lock()
	s.run.DownloadedCnt++
	s.run.BytesDown += written
	s.runMu.Unlock()
	if s.exec.progress != nil {
		s.exec.progress.CompleteTransfer(txID, s.task.ID, "download", written)
		txID = ""
	}
	return nil
}

func downloadTempPath(dirPath, taskID, relPath, hashAlgo, hash string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{taskID, relPath, hashAlgo, hash}, "\x00")))
	return filepath.Join(dirPath, downloadTempPrefix+hex.EncodeToString(sum[:16]))
}

// downloadStagingVersionKey derives a stable fingerprint for a staged partial
// download when the remote snapshot hash describes a transformed representation
// (ciphertext/compressed bytes). The fingerprint must change whenever the
// remote object changes so a stale prefix is never appended to new content.
func downloadStagingVersionKey(rem RemoteEntry) (string, string) {
	if h := strings.ToLower(strings.TrimSpace(rem.Hash)); h != "" {
		return "hash:" + strings.ToLower(strings.TrimSpace(rem.HashAlgo)), h
	}
	if etag := strings.TrimSpace(rem.ETag); etag != "" {
		return "etag", etag
	}
	if rem.ModTimeNs > 0 {
		return "mtime", fmt.Sprintf("%d:%d", rem.ModTimeNs, rem.Size)
	}
	return "", ""
}

// DownloadConflictWinner uses the same staging and version checks as a single-file
// retry. The caller holds AcquireTaskForConflict through the baseline commit.
func (s *Scheduler) DownloadConflictWinner(ctx context.Context, taskID string, root *os.Root, backend provider.Backend, rel, localPath, remotePath string, local, remote EntrySnapshot) (BaselineEntry, error) {
	spec, err := s.store.GetTaskSpec(ctx, taskID)
	if err != nil {
		return BaselineEntry{}, err
	}
	s.mu.Lock()
	executor := s.executor
	s.mu.Unlock()
	state := execState{
		exec: executor, execCtx: ctx, task: spec, run: &RunRecord{TriggerType: TriggerFileRetry},
		localRoot: root, backend: backend, caps: backend.Capabilities(), taskDown: NewBandwidthLimiter(spec.BandwidthDownKBps),
		localSnap: map[string]LocalEntry{rel: {
			RelPath: rel, RawRelPath: rawPathIfDiff(localPath, rel), EntryType: local.EntryType,
			Size: local.Size, ModTimeNs: local.ModTimeNs, Dev: local.Dev, Ino: local.Ino, ChangeTimeNs: local.ChangeTimeNs,
		}},
		remoteSnap: map[string]RemoteEntry{rel: {
			RelPath: rel, RawRelPath: rawPathIfDiff(remotePath, rel), EntryType: remote.EntryType,
			RemoteID: remote.RemoteID, Size: remote.Size, ModTimeNs: remote.ModTimeNs,
			HashAlgo: remote.HashAlgo, Hash: remote.Hash, ETag: remote.ETag,
		}},
	}
	if err := state.verifyLocalVersion(rel, false, !local.Present); err != nil {
		return BaselineEntry{}, fmt.Errorf("%w: %v", ErrConflictLocalChanged, err)
	}
	entry, _, err := state.downloadFileAtomic(rel, !local.Present)
	if err != nil && state.verifyLocalVersion(rel, false, !local.Present) != nil {
		return BaselineEntry{}, fmt.Errorf("%w: %v", ErrConflictLocalChanged, err)
	}
	return entry, err
}

var ErrConflictLocalChanged = errors.New("local conflict file changed")

func (s *execState) downloadFileAtomic(relPath string, expectEmpty bool) (BaselineEntry, int64, error) {
	be, written, _, err := s.downloadFileAtomicWithProgress(relPath, expectEmpty, false)
	return be, written, err
}

func (s *execState) downloadFileAtomicWithProgress(relPath string, expectEmpty bool, deferFinish bool) (BaselineEntry, int64, string, error) {
	localActual := s.actualLocalPath(relPath)
	dirName := filepath.Dir(filepath.FromSlash(localActual))
	s.suppress(localAbsPath(s.task.LocalPath, dirName))
	if err := mkdirAllInheritOwner(s.localRoot, dirName, 0o755); err != nil {
		return BaselineEntry{}, 0, "", wrapPermissionHint("prepare download dir", relPath, err)
	}
	staged, prepared := s.preparedDownloads[relPath]
	var txID string
	if !prepared {
		var err error
		staged, txID, err = s.stageDownloadWithProgress(relPath, dirName, deferFinish)
		if err != nil {
			return BaselineEntry{}, 0, "", err
		}
	}
	be, written, err := s.publishDownload(relPath, expectEmpty, staged, prepared)
	if err != nil {
		if txID != "" && s.exec.progress != nil {
			s.exec.progress.FinishTransfer(txID)
		}
		return BaselineEntry{}, 0, "", err
	}
	return be, written, txID, nil
}

func (s *execState) stageDownload(relPath, dirName string) (stagedDownload, error) {
	staged, _, err := s.stageDownloadWithProgress(relPath, dirName, false)
	return staged, err
}

func (s *execState) stageDownloadWithProgress(relPath, dirName string, deferFinish bool) (stagedDownload, string, error) {
	if dirName == "" {
		dirName = "."
	}
	if s.task.Mode == ModeMirrorDownload || s.run.TriggerType == TriggerFileRetry {
		if err := s.verifyRemoteVersion(relPath); err != nil {
			return stagedDownload{}, "", err
		}
	}
	remoteActual := s.actualRemotePath(relPath)
	remMeta, hasRem := s.lookupRemoteSnap(relPath)
	if !hasRem {
		if stEntry, stErr := s.backend.Stat(s.execCtx, remoteActual); stErr == nil {
			remMeta = RemoteEntry{
				RelPath:    relPath,
				RawRelPath: rawPathIfDiff(remoteActual, relPath),
				EntryType:  EntryFile,
				RemoteID:   stEntry.RemoteID,
				Size:       stEntry.Size,
				ModTimeNs:  timeToUnixNano(stEntry.ModTime),
				HashAlgo:   normalizeHashAlgo(stEntry.HashAlgo),
				Hash:       stEntry.Hash,
				ETag:       stEntry.ETag,
			}
			hasRem = true
		} else if errors.Is(stErr, provider.ErrAuthExpired) {
			return stagedDownload{}, "", stErr
		}
	}

	remoteHashAlgo := provider.HashAlgo(normalizeHashAlgo(provider.HashAlgo(remMeta.HashAlgo)))
	remoteHash := strings.ToLower(strings.TrimSpace(remMeta.Hash))
	transformed := s.task.CryptEnabled || s.task.CompressionEnabled
	verifyHash := !transformed && isSupportedHashAlgo(remoteHashAlgo) && remoteHash != ""
	// sizeLimit is the plaintext byte count. For crypt/compression the remote
	// snapshot records the stored representation size, so the logical size is
	// resolved separately before any resume decision is made.
	sizeLimit := remMeta.Size
	sizeKnown := !transformed && hasRem && remMeta.Size >= 0
	tmpAlgo, tmpKey := string(remoteHashAlgo), remoteHash
	canResume := verifyHash
	if transformed {
		tmpAlgo, tmpKey = downloadStagingVersionKey(remMeta)
		canResume = false
		if hasRem && tmpKey != "" {
			if logical, ok := s.backend.(provider.LogicalStatter); ok {
				if info, infoErr := logical.LogicalInfo(s.execCtx, remoteActual, remMeta.Size); infoErr == nil && info.Size >= 0 {
					sizeLimit = info.Size
					sizeKnown = true
					canResume = true
					if info.Hash != "" && isSupportedHashAlgo(info.HashAlgo) {
						remoteHashAlgo = info.HashAlgo
						remoteHash = strings.ToLower(strings.TrimSpace(info.Hash))
						verifyHash = true
					}
				}
			}
		}
	}
	if remMeta.LogicalSHA256 != "" {
		remoteHashAlgo = provider.HashSHA256
		remoteHash = remMeta.LogicalSHA256
		verifyHash = true
	}
	tmpName := downloadTempPath(dirName, s.task.ID, relPath, tmpAlgo, tmpKey)
	s.suppress(localAbsPath(s.task.LocalPath, tmpName))
	s.suppress(localAbsPath(s.task.LocalPath, filepath.FromSlash(s.actualLocalPath(relPath))))
	s.suppress(localAbsPath(s.task.LocalPath, dirName))

	var offset int64
	var partialInfo os.FileInfo
	partialInfo, statErr := s.localRoot.Lstat(tmpName)
	if statErr == nil {
		if verifyHash && sizeKnown && sizeLimit >= 0 && partialInfo.Mode().IsRegular() && partialInfo.Size() == sizeLimit {
			// Reuse a fully staged file preserved from a transient publish failure.
			if sumHex, hashErr := computeFileHash(s.execCtx, s.localRoot, tmpName, remoteHashAlgo); hashErr == nil && strings.EqualFold(sumHex, remoteHash) {
				if !hasRem {
					remMeta.Size = sizeLimit
				}
				return stagedDownload{name: tmpName, hashAlgo: normalizeHashAlgo(remoteHashAlgo), hash: sumHex, remote: remMeta, bytes: sizeLimit}, "", nil
			}
		}
		if canResume && sizeKnown && sizeLimit > 0 &&
			partialInfo.Mode().IsRegular() && partialInfo.Size() > 0 && partialInfo.Size() < sizeLimit {
			offset = partialInfo.Size()
		} else if err := s.localRoot.Remove(tmpName); err != nil {
			return stagedDownload{}, "", wrapPermissionHint("remove unusable download staging file", relPath, err)
		}
	} else if !os.IsNotExist(statErr) {
		return stagedDownload{}, "", wrapPermissionHint("inspect download staging file", relPath, statErr)
	}
	volumeDir, err := s.localRoot.Open(dirName)
	if err != nil {
		return stagedDownload{}, "", err
	}
	defer volumeDir.Close()
	localReserve, _ := s.exec.spaceReserves(s.execCtx)
	var remaining int64
	if sizeKnown {
		remaining = sizeLimit - offset
	}
	reservation, err := s.exec.capacity.reserveLocal(volumeDir, "NAS 下载卷", localReserve, remaining)
	if err != nil {
		return stagedDownload{}, "", err
	}
	defer reservation.release()

	progressTotal := remMeta.Size
	if sizeKnown {
		progressTotal = sizeLimit
	}
	txID := s.exec.progress.StartTransfer(s.task.ID, relPath, "download", progressTotal)
	keepTx := false
	defer func() {
		if !keepTx {
			s.exec.progress.FinishTransfer(txID)
		}
	}()

	rc, err := s.backend.Open(s.execCtx, remoteActual, offset)
	if err != nil {
		if offset > 0 && errors.Is(err, provider.ErrUnsupported) {
			// Fallback cleanly to full re-download from offset 0.
			if err := s.localRoot.Remove(tmpName); err != nil {
				return stagedDownload{}, "", err
			}
			offset = 0
			if err := reservation.growTo(sizeLimit); err != nil {
				return stagedDownload{}, "", err
			}
			rc, err = s.backend.Open(s.execCtx, remoteActual, 0)
		}
		if err != nil {
			if isNonRetryableError(err) {
				_ = s.localRoot.Remove(tmpName)
			}
			return stagedDownload{}, "", fmt.Errorf("open remote %q: %w", relPath, err)
		}
	}
	defer rc.Close()

	openFlags := os.O_CREATE | os.O_EXCL | os.O_WRONLY
	if offset > 0 {
		openFlags = os.O_WRONLY | os.O_APPEND
	}
	tmpFile, err := s.localRoot.OpenFile(tmpName, openFlags, 0o644)
	if err != nil {
		return stagedDownload{}, "", wrapPermissionHint("create temp file for", relPath, err)
	}

	if offset > 0 {
		opened, err := tmpFile.Stat()
		if err != nil || !os.SameFile(partialInfo, opened) || opened.Size() != offset {
			_ = tmpFile.Close()
			return stagedDownload{}, "", fmt.Errorf("download staging file %q changed before resuming", relPath)
		}
		s.exec.progress.AddBytes(txID, offset)
	}

	limited := NewRateLimitedReader(
		s.execCtx,
		rc,
		s.taskDown,
		s.exec.globalDownLimiter,
		func(delta int64) {
			s.exec.progress.AddBytes(txID, delta)
		},
	)

	hashAlgo := s.caps.PreferredHash
	if verifyHash {
		hashAlgo = remoteHashAlgo
	}
	contentHasher := newContentHasher(hashAlgo)
	cw := &spaceCheckedWriter{reservation: reservation, w: tmpFile}
	var dst io.Writer = cw
	// Only compute hash inline on fresh offset=0 downloads; resumed downloads hash the full file once assembled.
	if contentHasher != nil && offset == 0 {
		dst = io.MultiWriter(dst, contentHasher)
	}

	bufPtr := downloadCopyBufPool.Get().(*[]byte)
	written, copyErr := io.CopyBuffer(dst, limited, *bufPtr)
	downloadCopyBufPool.Put(bufPtr)
	cw.flush()
	closeErr := tmpFile.Close()
	totalWritten := offset + written

	if copyErr != nil {
		if !canResume || (isNonRetryableError(copyErr) && !IsInsufficientSpace(copyErr)) || totalWritten == 0 {
			_ = s.localRoot.Remove(tmpName)
		}
		return stagedDownload{}, "", fmt.Errorf("download %q: %w", relPath, copyErr)
	}
	if closeErr != nil {
		_ = s.localRoot.Remove(tmpName)
		return stagedDownload{}, "", fmt.Errorf("close temp file %q: %w", relPath, closeErr)
	}

	// Verify the plaintext byte length when known. This is the logical size for
	// crypt/compression and the stored size for plaintext remotes.
	if sizeKnown && sizeLimit >= 0 && totalWritten != sizeLimit {
		_ = s.localRoot.Remove(tmpName)
		return stagedDownload{}, "", fmt.Errorf("download %q size mismatch: got %d bytes, want %d", relPath, totalWritten, sizeLimit)
	}

	var localHashAlgo, localHash string
	if contentHasher != nil {
		localHashAlgo = normalizeHashAlgo(hashAlgo)
		if offset == 0 {
			localHash = hex.EncodeToString(contentHasher.Sum(nil))
		} else {
			sumHex, hashErr := computeFileHash(s.execCtx, s.localRoot, tmpName, hashAlgo)
			if hashErr != nil {
				return stagedDownload{}, "", fmt.Errorf("hash resumed download %q: %w", relPath, hashErr)
			}
			localHash = sumHex
		}
	}
	if verifyHash && !strings.EqualFold(localHash, remoteHash) {
		if !transformed && remoteHashAlgo == provider.HashMD5 && (s.caps.RemoteHashUnreliable || s.task.RemoteDriver == string(provider.DriverBaiduPan)) {
			// Baidu Netdisk's list/filemetas MD5 is unreliable for files uploaded
			// in multiple slices: the recorded MD5 can differ from the actual
			// bytes even though the downloaded content is intact. The byte count
			// was already checked against the remote size above, so accept the
			// download and keep the actual content hash locally while retaining
			// the reported remote hash for change detection. Only reject when the
			// download-link metadata identifies a different file.
			if dl, ok := rc.(*provider.BaiduPanDownload); ok &&
				(remMeta.RemoteID == "" || dl.RemoteID != remMeta.RemoteID) {
				_ = s.localRoot.Remove(tmpName)
				return stagedDownload{}, "", &nonRetryableError{err: fmt.Errorf("download %q content hash mismatch: 百度网盘返回的文件信息不一致", relPath)}
			}
			if !sizeKnown {
				_ = s.localRoot.Remove(tmpName)
				return stagedDownload{}, "", &nonRetryableError{err: fmt.Errorf("download %q content hash mismatch: 百度网盘 MD5 校验失败，已停止本轮重试", relPath)}
			}
		} else {
			_ = s.localRoot.Remove(tmpName)
			return stagedDownload{}, "", fmt.Errorf("download %q content hash mismatch", relPath)
		}
	}
	if !hasRem {
		remMeta.Size = totalWritten
	}
	if deferFinish {
		keepTx = true
		return stagedDownload{name: tmpName, hashAlgo: localHashAlgo, hash: localHash, remote: remMeta, bytes: totalWritten}, txID, nil
	}
	return stagedDownload{name: tmpName, hashAlgo: localHashAlgo, hash: localHash, remote: remMeta, bytes: totalWritten}, "", nil
}

func (s *execState) publishDownload(relPath string, expectEmpty bool, staged stagedDownload, prepared bool) (BaselineEntry, int64, error) {
	localActual := s.actualLocalPath(relPath)
	absPath := localAbsPath(s.task.LocalPath, localActual)
	dirPath := filepath.Dir(absPath)
	name := filepath.FromSlash(localActual)
	tmpName := staged.name
	remMeta := staged.remote

	// Inherit parent directory UID/GID before atomic rename when running as root.
	inheritDirectoryOwner(s.localRoot, tmpName, filepath.Dir(name))

	// Preserve remote modification time when available.
	if remMeta.ModTimeNs > 0 {
		mt := time.Unix(0, remMeta.ModTimeNs)
		_ = s.localRoot.Chtimes(tmpName, mt, mt)
	}

	// Refresh echo suppression immediately prior to atomic rename.
	s.suppress(localAbsPath(s.task.LocalPath, tmpName))
	s.suppress(absPath)
	s.suppress(dirPath)

	if err := s.verifyLocalVersion(relPath, false, expectEmpty); err != nil {
		_ = s.localRoot.Remove(tmpName)
		return BaselineEntry{}, 0, err
	}
	if s.run.TriggerType == TriggerFileRetry || s.task.Mode == ModeMirrorDownload && !prepared {
		if err := s.verifyRemoteVersion(relPath); err != nil {
			if isNonRetryableError(err) {
				_ = s.localRoot.Remove(tmpName)
			}
			return BaselineEntry{}, 0, err
		}
		if err := s.verifyLocalVersion(relPath, false, expectEmpty); err != nil {
			_ = s.localRoot.Remove(tmpName)
			return BaselineEntry{}, 0, err
		}
	}
	if err := s.localRoot.Rename(tmpName, name); err != nil {
		if isNonRetryableError(err) {
			_ = s.localRoot.Remove(tmpName)
		}
		return BaselineEntry{}, 0, wrapPermissionHint("atomic rename download", relPath, err)
	}
	s.confirmSuppressed(absPath)

	fi, err := s.localRoot.Stat(name)
	if err != nil {
		return BaselineEntry{}, 0, wrapPermissionHint("stat downloaded", relPath, err)
	}
	dev, ino := extractDevIno(fi)

	be := BaselineEntry{
		RelPath:         relPath,
		EntryType:       EntryFile,
		Size:            fi.Size(),
		LocalModTimeNs:  fi.ModTime().UnixNano(),
		LocalDev:        dev,
		LocalIno:        ino,
		LocalHashAlgo:   staged.hashAlgo,
		LocalHash:       staged.hash,
		RemoteID:        remMeta.RemoteID,
		RemoteSize:      remMeta.Size,
		RemoteModTimeNs: remMeta.ModTimeNs,
		RemoteHashAlgo:  remMeta.HashAlgo,
		RemoteHash:      remMeta.Hash,
		RemoteETag:      remMeta.ETag,
		SyncedAt:        time.Now().Unix(),
	}
	s.ensureLocalSnapAncestors(relPath)
	s.setLocalSnapEntry(LocalEntry{
		RelPath:    relPath,
		RawRelPath: rawPathIfDiff(localActual, relPath),
		EntryType:  EntryFile,
		Size:       fi.Size(),
		ModTimeNs:  fi.ModTime().UnixNano(),
		Dev:        dev,
		Ino:        ino,
		HashAlgo:   staged.hashAlgo,
		Hash:       staged.hash,
	})
	return be, staged.bytes, nil
}

func (s *execState) execDeleteLocal(actionID int64, actionDone *bool, a Action, started time.Time) error {
	if a.EntryType == EntryDir && s.hasFailedDescendant(a.RelPath) {
		return &nonRetryableError{err: fmt.Errorf("skip rmdir local %q: descendant action failed", a.RelPath)}
	}

	localActual := s.actualLocalPath(a.RelPath)
	absPath := localAbsPath(s.task.LocalPath, localActual)
	s.suppress(absPath)
	s.suppress(filepath.Dir(absPath))

	if err := s.verifyLocalDeletion(a.RelPath); err != nil {
		return err
	}
	if err := s.localRoot.Remove(filepath.FromSlash(localActual)); err != nil && !os.IsNotExist(err) {
		return wrapPermissionHint("delete local", a.RelPath, err)
	}
	s.confirmSuppressed(absPath)
	s.deleteLocalSnapEntry(a.RelPath)

	if err := s.commitActionBaseline(actionID, actionDone, nil, a.RelPath, TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		Bytes:      a.Size,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		return err
	}

	s.runMu.Lock()
	s.run.DeletedCnt++
	s.runMu.Unlock()
	return nil
}

func (s *execState) execTrashLocal(actionID int64, actionDone *bool, a Action, started time.Time, state *trashRetryState) error {
	localActual := s.actualLocalPath(a.RelPath)
	absPath := localAbsPath(s.task.LocalPath, localActual)
	trashRel := state.trashRel
	if trashRel == "" {
		stamp := time.Now().UTC().Format("20060102-150405")
		trashRel = path.Join(TrashDir, stamp, localActual)
		if s.task.Mode == ModeMirrorDownload {
			trashRel = path.Join(TrashDir, stamp, s.run.ID, localActual)
		}
	}

	// Avoid collisions if an identically named file was already trashed within the same second.
	if !state.moved {
		if _, err := s.localRoot.Lstat(filepath.FromSlash(trashRel)); err == nil {
			trashRel = fmt.Sprintf("%s.%s", trashRel, ulid.Make().String())
		}
	}
	trashName := filepath.FromSlash(trashRel)

	if err := mkdirAllInheritOwner(s.localRoot, filepath.Dir(trashName), 0o755); err != nil {
		return wrapPermissionHint("prepare trash dir for", a.RelPath, err)
	}

	s.suppress(absPath)
	s.suppress(filepath.Dir(absPath))
	s.suppress(localAbsPath(s.task.LocalPath, trashRel))

	if !state.moved {
		if err := s.verifyLocalDeletion(a.RelPath); err != nil {
			return err
		}
		if err := moveFileSafe(s.localRoot, filepath.FromSlash(localActual), trashName); err != nil {
			if _, sourceErr := s.localRoot.Lstat(filepath.FromSlash(localActual)); sourceErr == nil {
				return fmt.Errorf("trash local %q -> %q: %w", a.RelPath, trashRel, err)
			}
		}
		state.moved = true
		state.trashRel = trashRel
		s.confirmSuppressed(absPath)
		s.deleteLocalSnapEntry(a.RelPath)
	}

	if err := s.commitActionBaseline(actionID, actionDone, nil, a.RelPath, TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		TargetPath: trashRel,
		Bytes:      a.Size,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		return err
	}

	s.runMu.Lock()
	s.run.DeletedCnt++
	s.runMu.Unlock()
	return nil
}

func (s *execState) execDeleteRemote(actionID int64, actionDone *bool, a Action, started time.Time, applied *bool) error {
	if *applied {
		return s.commitRemoteDelete(actionID, actionDone, a, started)
	}
	if err := verifyOpenedLocalRoot(s.localRoot); err != nil {
		return &nonRetryableError{err: err}
	}
	if a.EntryType == EntryDir && s.hasFailedDescendant(a.RelPath) {
		return &nonRetryableError{err: fmt.Errorf("skip rmdir remote %q: descendant action failed", a.RelPath)}
	}
	remoteActual := s.actualRemotePath(a.RelPath)
	var deleteErr error
	s.remoteSnapMu.RLock()
	hasRemoteSnap := s.remoteSnap != nil
	expected, hasExpected := s.remoteSnap[a.RelPath]
	s.remoteSnapMu.RUnlock()
	if hasExpected {
		if expected.Skipped {
			return fmt.Errorf("%w: %q is excluded from syncing", provider.ErrRemoteChanged, a.RelPath)
		}
		if s.task.Mode == ModeMirrorUpload && expected.LogicalSHA256 != "" {
			if err := s.verifyRemoteVersion(a.RelPath); err != nil {
				return err
			}
		}
		deleteErr = provider.DeleteIfUnchanged(s.execCtx, s.backend, remoteActual, observedRemoteVersion(expected))
	} else if !hasRemoteSnap {
		ctx := provider.WithFreshMetadata(s.execCtx)
		if a.EntryType == EntryDir {
			entries, err := s.backend.List(ctx, remoteActual)
			if err != nil && !errors.Is(err, provider.ErrNotFound) {
				return fmt.Errorf("verify remote directory %q is empty: %w", a.RelPath, err)
			}
			if len(entries) != 0 {
				return fmt.Errorf("%w: directory %q is no longer empty", provider.ErrRemoteChanged, a.RelPath)
			}
		}
		deleteErr = s.backend.Delete(ctx, remoteActual)
	} else {
		return fmt.Errorf("%w: %q has no observed version", provider.ErrRemoteChanged, a.RelPath)
	}
	if deleteErr != nil && !errors.Is(deleteErr, provider.ErrNotFound) {
		return fmt.Errorf("delete remote %q: %w", a.RelPath, deleteErr)
	}
	*applied = true
	return s.commitRemoteDelete(actionID, actionDone, a, started)
}

// commitRemoteDelete records a confirmed remote deletion in the snapshot,
// baseline, transfer log and run counters.
func (s *execState) commitRemoteDelete(actionID int64, actionDone *bool, a Action, started time.Time) error {
	s.deleteRemoteSnapEntry(a.RelPath)

	if err := s.commitActionBaseline(actionID, actionDone, nil, a.RelPath, TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		Bytes:      a.Size,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		return err
	}

	s.runMu.Lock()
	s.run.DeletedCnt++
	s.runMu.Unlock()
	return nil
}

func (s *execState) execConflictKeepBoth(a Action, started time.Time, state *conflictRetryState, actionID int64) error {
	if err := s.validateOneDrivePath(a.TargetPath); err != nil {
		return err
	}

	srcActual := s.actualLocalPath(a.RelPath)
	copyActual := s.actualLocalTargetPath(a.TargetPath)
	srcAbs := localAbsPath(s.task.LocalPath, srcActual)
	copyAbs := localAbsPath(s.task.LocalPath, copyActual)
	srcName := filepath.FromSlash(srcActual)
	copyName := filepath.FromSlash(copyActual)

	if err := mkdirAllInheritOwner(s.localRoot, filepath.Dir(copyName), 0o755); err != nil {
		return wrapPermissionHint("prepare conflict copy parent", a.TargetPath, err)
	}

	s.suppress(srcAbs)
	s.suppress(copyAbs)
	s.suppress(filepath.Dir(srcAbs))
	s.suppress(filepath.Dir(copyAbs))

	steps := make(map[string]bool, 3)
	if state.renamed {
		steps[stepConflictRenamed] = true
	}
	if state.copyUploaded {
		steps[stepConflictCopyUploaded] = true
	}
	checkpoint := func() {
		if actionID > 0 {
			s.checkpointAction(actionID, a, steps)
		}
	}

	// Step 1: Rename local item to conflict copy path (skip if already renamed on prior retry attempt).
	if !state.renamed {
		if err := s.verifyLocalVersion(a.RelPath, false, false); err != nil {
			return err
		}
		if err := s.verifyLocalVersion(a.TargetPath, false, true); err != nil {
			return err
		}
		if err := s.localRoot.Rename(srcName, copyName); err != nil {
			if isPermissionError(err) {
				return fmt.Errorf("conflict rename %q -> %q（%s）: %w", a.RelPath, a.TargetPath, trimACLRemediationHint, err)
			}
			return fmt.Errorf("conflict rename %q -> %q: %w", a.RelPath, a.TargetPath, err)
		}
		s.confirmSuppressed(srcAbs, copyAbs)
		state.renamed = true
		s.ensureLocalSnapAncestors(a.TargetPath)
		s.moveLocalSnapEntry(a.RelPath, a.TargetPath, a.LocalSideEntryType == EntryDir, srcActual, copyActual)
		steps[stepConflictRenamed] = true
		checkpoint()
	}
	if a.LocalSideEntryType == EntryDir {
		if err := s.deleteBaselineSubtree(a.RelPath); err != nil {
			return err
		}
		checkpoint()
	}

	// Step 2: Upload local conflict copy (when local side is a regular file) and commit its baseline.
	if a.LocalSideEntryType != EntryDir && !state.copyUploaded {
		if !state.upload.applied {
			if err := s.conflictUploadCopyStep(a, state, started); err != nil {
				return err
			}
		} else {
			copyBase, size := state.upload.baseline, state.upload.bytes
			if err := s.commitBaseline(&copyBase, "", TransferLogEntry{
				TaskID:     s.task.ID,
				RunID:      s.run.ID,
				ActionType: string(ActionUpload),
				RelPath:    a.TargetPath,
				TargetPath: a.RelPath,
				Bytes:      size,
				DurationMs: time.Since(started).Milliseconds(),
				Status:     "ok",
				CreatedAt:  time.Now().Unix(),
			}); err != nil {
				return err
			}
			s.runMu.Lock()
			s.run.UploadedCnt++
			s.run.BytesUp += size
			s.runMu.Unlock()
			s.recordBatchCompletion("upload", size)
		}
		state.copyUploaded = true
		steps[stepConflictCopyUploaded] = true
		checkpoint()
	}

	// Step 3: Materialize remote's original at RelPath and commit its baseline.
	if err := s.conflictMaterializeStep(a, state, started); err != nil {
		return err
	}
	steps[stepConflictOriginal] = true
	checkpoint()
	return nil
}

func (s *execState) deleteBaselineSubtree(dir string) error {
	prefix := dir + "/"
	s.baseMu.Lock()
	var toDel []string
	for k := range s.baseline {
		if k == dir || strings.HasPrefix(k, prefix) {
			toDel = append(toDel, k)
		}
	}
	s.baseMu.Unlock()

	if len(toDel) > 0 {
		cctx, cancel := context.WithTimeout(s.commitCtx, baselineCommitTimeout)
		defer cancel()
		if err := s.exec.store.BatchUpdateBaseline(cctx, s.task.ID, nil, toDel); err != nil {
			return fmt.Errorf("delete baseline subtree %q: %w", dir, err)
		}
	}
	s.baseMu.Lock()
	for _, p := range toDel {
		delete(s.baseline, p)
	}
	s.baseMu.Unlock()
	return nil
}

func localAbsPath(rootDir, relPath string) string {
	return filepath.Join(filepath.Clean(rootDir), filepath.FromSlash(relPath))
}

func moveFileSafe(root *os.Root, src, dst string) error {
	err := root.Rename(src, dst)
	if err == nil {
		return nil
	}
	if os.IsNotExist(err) {
		return err
	}
	// Fallback copy + remove (e.g. cross-device mount boundary).
	in, openErr := root.Open(src)
	if openErr != nil {
		return openErr
	}
	defer in.Close()

	fi, statErr := in.Stat()
	if statErr != nil {
		return statErr
	}

	out, createErr := root.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, fi.Mode().Perm())
	if createErr != nil {
		return createErr
	}
	if _, copyErr := io.Copy(out, in); copyErr != nil {
		_ = out.Close()
		_ = root.Remove(dst)
		return copyErr
	}
	if closeErr := out.Close(); closeErr != nil {
		_ = root.Remove(dst)
		return closeErr
	}
	inheritParentOwner(root, dst)
	_ = root.Chtimes(dst, fi.ModTime(), fi.ModTime())
	return root.Remove(src)
}

func mkdirAllInheritOwner(root *os.Root, name string, perm os.FileMode) error {
	clean := filepath.Clean(name)
	if clean == "" || clean == "." {
		return nil
	}
	if fi, err := root.Stat(clean); err == nil && fi.IsDir() {
		return nil
	}
	parts := strings.Split(filepath.ToSlash(clean), "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		if fi, err := root.Stat(cur); err == nil {
			if !fi.IsDir() {
				return root.MkdirAll(clean, perm)
			}
			continue
		}
		if err := root.Mkdir(cur, perm); err != nil {
			if errors.Is(err, os.ErrExist) {
				if fi, statErr := root.Stat(cur); statErr == nil && fi.IsDir() {
					continue
				}
			}
			return err
		}
		inheritParentOwner(root, cur)
	}
	return nil
}

func transferBatchItems(actions []Action) []TaskTransferBatchItem {
	var uploadFiles, downloadFiles int
	var uploadBytes, downloadBytes int64
	for _, a := range actions {
		switch a.Type {
		case ActionUpload:
			uploadFiles++
			uploadBytes += a.Size
		case ActionDownload:
			downloadFiles++
			downloadBytes += a.Size
		case ActionConflictKeepBoth:
			if a.LocalSideEntryType != EntryDir {
				uploadFiles++
				uploadBytes += a.Size
			}
			if a.RemoteSideEntryType != EntryDir {
				downloadFiles++
				downloadBytes += a.RemoteSize
			}
		}
	}
	items := make([]TaskTransferBatchItem, 0, 2)
	if uploadFiles > 0 || uploadBytes > 0 {
		items = append(items, TaskTransferBatchItem{Direction: "upload", Files: uploadFiles, Bytes: uploadBytes})
	}
	if downloadFiles > 0 || downloadBytes > 0 {
		items = append(items, TaskTransferBatchItem{Direction: "download", Files: downloadFiles, Bytes: downloadBytes})
	}
	return items
}
