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
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
)

const (
	echoSuppressTTL          = 5 * time.Second
	baselineCommitTimeout    = 10 * time.Second
	defaultActionMaxAttempts = 3
	defaultRetryBaseBackoff  = 500 * time.Millisecond
	defaultRetryMaxRateLimit = 30 * time.Second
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
}

type trashRetryState struct {
	moved    bool
	trashRel string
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
	retryBaseBackoff  time.Duration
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
	}
}

// SetUploadResumeDir configures the directory used to persist cross-restart
// multipart upload resume state files for non-crypt tasks.
func (e *Executor) SetUploadResumeDir(dir string) {
	e.uploadResumeDir = strings.TrimSpace(dir)
}

type execState struct {
	exec        *Executor
	actionStore ActionQueueStore
	task        TaskSpec
	run         *RunRecord
	backend     provider.Backend
	localRoot   *os.Root
	caps        provider.Capabilities
	taskUp      *BandwidthLimiter
	taskDown    *BandwidthLimiter

	localSnap  map[string]LocalEntry
	remoteSnap map[string]RemoteEntry

	baseMu   sync.RWMutex
	baseline map[string]BaselineEntry

	runMu       sync.Mutex
	failedPaths map[string]bool
	firstErr    error

	authOnce    sync.Once
	authMu      sync.Mutex
	authExpired bool
	authErr     error

	execCtx    context.Context
	execCancel context.CancelFunc
	commitCtx  context.Context
}

// Execute runs all baseline convergences, conflict recordings, and 5-phase actions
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
	return e.execute(ctx, task, root, run, backend, diff, localSnap, remoteSnap, baseline)
}

func (e *Executor) execute(
	ctx context.Context,
	task TaskSpec,
	root *os.Root,
	run *RunRecord,
	backend provider.Backend,
	diff DiffResult,
	localSnap map[string]LocalEntry,
	remoteSnap map[string]RemoteEntry,
	baseline map[string]BaselineEntry,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	// Refresh global bandwidth caps from store when available.
	if e.store != nil {
		gUp, gDown := e.store.GlobalBandwidthLimits(ctx)
		if e.globalUpLimiter != nil {
			e.globalUpLimiter.SetLimitKBps(gUp)
		}
		if e.globalDownLimiter != nil {
			e.globalDownLimiter.SetLimitKBps(gDown)
		}
	}

	execCtx, execCancel := context.WithCancel(ctx)
	defer execCancel()

	baseCopy := make(map[string]BaselineEntry, len(baseline))
	for k, v := range baseline {
		baseCopy[k] = v
	}

	var actionStore ActionQueueStore
	if aqs, ok := e.store.(ActionQueueStore); ok {
		actionStore = aqs
	}

	st := &execState{
		exec:        e,
		actionStore: actionStore,
		task:        task,
		run:         run,
		backend:     backend,
		localRoot:   root,
		caps:        backend.Capabilities(),
		taskUp:      NewBandwidthLimiter(task.BandwidthUpKBps),
		taskDown:    NewBandwidthLimiter(task.BandwidthDownKBps),
		localSnap:   localSnap,
		remoteSnap:  remoteSnap,
		baseline:    baseCopy,
		failedPaths: make(map[string]bool),
		execCtx:     execCtx,
		execCancel:  execCancel,
		commitCtx:   context.WithoutCancel(ctx),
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
		}
		ids, insertErr := actionStore.InsertSyncActions(execCtx, run.ID, task.ID, records)
		if insertErr != nil {
			return false, fmt.Errorf("insert sync actions: %w", insertErr)
		}
		if len(ids) == len(diff.Actions) {
			actionIDs = ids
		}
	}

	// Step 1: Apply zero-transfer baseline convergences first.
	if len(diff.BaselineUpdates) > 0 || len(diff.BaselineDeletes) > 0 {
		if bErr := e.store.BatchUpdateBaseline(execCtx, task.ID, diff.BaselineUpdates, diff.BaselineDeletes); bErr != nil {
			return false, fmt.Errorf("batch update baseline: %w", bErr)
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
				return false, fmt.Errorf("record conflicts: %w", err)
			}
			insertedCount = n
			firstIdx = idx
		} else {
			for i, c := range diff.Conflicts {
				if err := e.store.RecordConflict(execCtx, task.ID, run.ID, c); err != nil {
					st.recordFailure(c.RelPath, err)
					return false, fmt.Errorf("record conflict %q: %w", c.RelPath, err)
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
		mkdirs   []queuedAction
		moves    []queuedAction
		xfers    []queuedAction
		delFiles []queuedAction
		rmdirs   []queuedAction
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
		case PhaseDeleteFile:
			delFiles = append(delFiles, qa)
		case PhaseRmdir:
			rmdirs = append(rmdirs, qa)
		}
	}

	// Phase 10: Mkdir (sequential, shallowest-first).
	for _, qa := range mkdirs {
		if st.aborted() {
			break
		}
		st.runAction(qa, nil)
	}

	// Phase 20: Move (sequential, preserving cycle-breaking / chain order).
	writtenLocalTargets := make(map[string]bool)
	writtenRemoteTargets := make(map[string]bool)
	failedMovePaths := make(map[string]bool)
	blockedByMove := func(rel string) bool {
		if rel == "" {
			return false
		}
		for failed := range failedMovePaths {
			if rel == failed || strings.HasPrefix(rel, failed+"/") || strings.HasPrefix(failed, rel+"/") {
				return true
			}
		}
		return false
	}
	for _, qa := range moves {
		if st.aborted() {
			break
		}
		a := qa.action
		if blockedByMove(a.RelPath) || blockedByMove(a.TargetPath) {
			st.setActionState(qa.id, "skipped", "a related move failed")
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

	// Phase 30: Transfers & conflict_keep_both (bounded concurrency worker pool).
	if len(xfers) > 0 && !st.aborted() {
		concurrency := task.Concurrency
		if concurrency <= 0 {
			concurrency = st.caps.DefaultConcurrency
		}
		if concurrency <= 0 {
			concurrency = 3
		}
		if concurrency > len(xfers) {
			concurrency = len(xfers)
		}

		jobs := make(chan queuedAction, len(xfers))
		for _, qa := range xfers {
			if blockedByMove(qa.action.RelPath) || blockedByMove(qa.action.TargetPath) {
				st.setActionState(qa.id, "skipped", "a related move failed")
				continue
			}
			jobs <- qa
		}
		close(jobs)

		var wg sync.WaitGroup
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for qa := range jobs {
					if st.aborted() {
						return
					}
					st.runAction(qa, nil)
				}
			}()
		}
		wg.Wait()
	}

	// Phase 40: File deletions (sequential).
	for _, qa := range delFiles {
		if st.aborted() {
			break
		}
		if st.firstErr != nil {
			st.setActionState(qa.id, "skipped", "an earlier action failed")
			continue
		}
		st.runAction(qa, nil)
	}

	// Phase 50: Rmdir (sequential, deepest-first).
	for _, qa := range rmdirs {
		if st.aborted() {
			break
		}
		if st.firstErr != nil {
			st.setActionState(qa.id, "skipped", "an earlier action failed")
			continue
		}
		st.runAction(qa, nil)
	}

	st.authMu.Lock()
	aExp, aErr := st.authExpired, st.authErr
	st.authMu.Unlock()
	if aExp {
		return true, aErr
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	st.runMu.Lock()
	firstErr := st.firstErr
	st.runMu.Unlock()
	return false, firstErr
}

func (s *execState) aborted() bool {
	if s.execCtx.Err() != nil {
		return true
	}
	s.authMu.Lock()
	exp := s.authExpired
	s.authMu.Unlock()
	return exp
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
	if s.firstErr == nil {
		s.firstErr = err
		s.run.ErrorSummary = err.Error()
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

func (s *execState) suppress(absPath string) {
	if s.exec.watcher != nil && absPath != "" {
		s.exec.watcher.Suppress(absPath, echoSuppressTTL)
	}
}

func (s *execState) commitBaseline(upsert *BaselineEntry, deletePath string, log TransferLogEntry) error {
	cctx, cancel := context.WithTimeout(s.commitCtx, baselineCommitTimeout)
	defer cancel()

	if err := s.exec.store.CommitFileBaseline(cctx, s.task.ID, upsert, deletePath, log); err != nil {
		return err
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
		errors.Is(err, provider.ErrRecoveryRequired) ||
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
	var rlErr *provider.RateLimitError
	if errors.As(err, &rlErr) && rlErr.RetryAfter > 0 {
		d := rlErr.RetryAfter
		if d > defaultRetryMaxRateLimit {
			d = defaultRetryMaxRateLimit
		}
		return d
	}
	base := s.exec.retryBaseBackoff
	if base <= 0 {
		base = defaultRetryBaseBackoff
	}
	if attempt <= 1 {
		return base
	}
	// Attempt 1 -> 500ms, Attempt 2 -> 1500ms.
	return base * 3
}

func (s *execState) execWithRetry(fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < defaultActionMaxAttempts; attempt++ {
		if attempt > 0 {
			wait := s.retryBackoff(attempt, lastErr)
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
			return lastErr
		}

		err := fn()
		if err == nil {
			return nil
		}
		lastErr = err
		if isNonRetryableError(err) || s.aborted() {
			return err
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
	var localMoveApplied, remoteMoveApplied, remoteMkdirApplied bool
	err := s.execWithRetry(func() error {
		switch a.Type {
		case ActionMkdirLocal:
			return s.execMkdirLocal(a, started)
		case ActionMkdirRemote:
			return s.execMkdirRemote(a, started, &remoteMkdirApplied)
		case ActionMoveLocal:
			return s.execMoveLocal(a, started, writtenTargets, &localMoveApplied)
		case ActionMoveRemote:
			return s.execMoveRemote(a, started, writtenTargets, &remoteMoveApplied)
		case ActionUpload:
			return s.execUpload(a, started)
		case ActionDownload:
			return s.execDownload(a, started)
		case ActionDeleteLocal:
			if err := s.verifyLocalDeletion(a.RelPath); err != nil {
				return err
			}
			return s.execDeleteLocal(a, started)
		case ActionTrashLocal:
			if err := s.verifyLocalDeletion(a.RelPath); err != nil {
				return err
			}
			return s.execTrashLocal(a, started, &trashState)
		case ActionDeleteRemote:
			return s.execDeleteRemote(a, started)
		case ActionConflictKeepBoth:
			return s.execConflictKeepBoth(a, started, &conflictState)
		default:
			return &nonRetryableError{err: fmt.Errorf("unsupported action type: %s", a.Type)}
		}
	})

	if err == nil {
		s.setActionState(qa.id, "done", "")
		return true
	}

	if s.handleAuthError(err) {
		s.setActionState(qa.id, "failed", err.Error())
		return false
	}
	// Do not log spurious failure rows when cancelled externally (Pause/Stop).
	if errors.Is(err, context.Canceled) && s.execCtx.Err() != nil {
		return false
	}
	s.setActionState(qa.id, "failed", err.Error())
	s.recordFailure(a.RelPath, err)
	s.logFailure(a, started, err)
	return false
}

func (s *execState) verifyLocalDeletion(rel string) error {
	expected, ok := s.localSnap[rel]
	if !ok {
		return nil
	}
	name := filepath.FromSlash(rel)
	info, err := s.localRoot.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return &nonRetryableError{err: fmt.Errorf("verify local deletion target %q: %w", rel, err)}
	}
	dev, ino := extractDevIno(info)
	if info.IsDir() != (expected.EntryType == EntryDir) ||
		(expected.Ino != 0 && (dev != expected.Dev || ino != expected.Ino)) ||
		(expected.EntryType == EntryFile && (!info.Mode().IsRegular() || info.Size() != expected.Size || info.ModTime().UnixNano() != expected.ModTimeNs)) {
		return &nonRetryableError{err: fmt.Errorf("local deletion target %q changed after scanning", rel)}
	}
	return nil
}

func (s *execState) execMkdirLocal(a Action, started time.Time) error {
	absPath := localAbsPath(s.task.LocalPath, a.RelPath)
	name := filepath.FromSlash(a.RelPath)
	s.suppress(absPath)
	s.suppress(filepath.Dir(absPath))

	if err := s.localRoot.MkdirAll(name, 0o755); err != nil {
		return fmt.Errorf("mkdir local %q: %w", a.RelPath, err)
	}
	if s.exec.watcher != nil {
		s.exec.watcher.WatchDir(s.task.ID, absPath)
	}

	fi, err := s.localRoot.Stat(name)
	if err != nil {
		return fmt.Errorf("stat created local dir %q: %w", a.RelPath, err)
	}
	dev, ino := extractDevIno(fi)
	rem := s.remoteSnap[a.RelPath]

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
	return s.commitBaseline(&be, "", TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	})
}

func (s *execState) execMkdirRemote(a Action, started time.Time, applied *bool) error {
	if err := s.validateOneDrivePath(a.RelPath); err != nil {
		return err
	}
	var remEntry provider.RemoteEntry
	if applied == nil || !*applied {
		var err error
		remEntry, err = s.backend.Mkdir(s.execCtx, a.RelPath)
		if err != nil {
			return fmt.Errorf("mkdir remote %q: %w", a.RelPath, err)
		}
		if applied != nil {
			*applied = true
		}
	} else {
		var err error
		remEntry, err = s.backend.Stat(s.execCtx, a.RelPath)
		if err != nil || !remEntry.IsDir {
			if err == nil {
				err = provider.ErrNotFound
			}
			return fmt.Errorf("verify created remote directory %q: %w", a.RelPath, err)
		}
	}

	var locMod int64
	var dev, ino uint64
	if fi, statErr := s.localRoot.Stat(filepath.FromSlash(a.RelPath)); statErr == nil {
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
	return s.commitBaseline(&be, "", TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	})
}

func (s *execState) execMoveLocal(a Action, started time.Time, writtenTargets map[string]bool, applied *bool) error {
	srcAbs := localAbsPath(s.task.LocalPath, a.RelPath)
	dstAbs := localAbsPath(s.task.LocalPath, a.TargetPath)
	srcName := filepath.FromSlash(a.RelPath)
	dstName := filepath.FromSlash(a.TargetPath)

	if err := s.localRoot.MkdirAll(filepath.Dir(dstName), 0o755); err != nil {
		return fmt.Errorf("prepare move local parent %q: %w", a.TargetPath, err)
	}
	s.suppress(srcAbs)
	s.suppress(dstAbs)
	s.suppress(filepath.Dir(srcAbs))
	s.suppress(filepath.Dir(dstAbs))

	performed := applied == nil || !*applied
	if performed {
		if err := s.localRoot.Rename(srcName, dstName); err != nil {
			return fmt.Errorf("move local %q -> %q: %w", a.RelPath, a.TargetPath, err)
		}
		if applied != nil {
			*applied = true
		}
	}

	// Never commit temporary swap legs to tree_baseline.
	if a.IsTempMove {
		return nil
	}
	if writtenTargets != nil {
		writtenTargets[a.TargetPath] = true
	}

	if performed {
		s.runMu.Lock()
		s.run.MovedCnt++
		s.runMu.Unlock()
	}

	if a.EntryType == EntryDir {
		if err := s.deleteBaselineSubtree(a.RelPath); err != nil {
			return err
		}
		if rem, hasRem := s.remoteSnap[a.TargetPath]; hasRem {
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
			return s.commitBaseline(&be, "", TransferLogEntry{
				TaskID:     s.task.ID,
				RunID:      s.run.ID,
				ActionType: string(a.Type),
				RelPath:    a.RelPath,
				TargetPath: a.TargetPath,
				DurationMs: time.Since(started).Milliseconds(),
				Status:     "ok",
				CreatedAt:  time.Now().Unix(),
			})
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

	rem, hasRem := s.remoteSnap[a.TargetPath]
	if !hasRem {
		// Local-only rename (e.g. case-collision rename before Phase 30 upload):
		// drop old baseline entry and let Phase 30 upload commit the new target.
		return s.commitBaseline(nil, deletePath, TransferLogEntry{
			TaskID:     s.task.ID,
			RunID:      s.run.ID,
			ActionType: string(a.Type),
			RelPath:    logicalSrc,
			TargetPath: a.TargetPath,
			Bytes:      a.Size,
			DurationMs: time.Since(started).Milliseconds(),
			Status:     "ok",
			CreatedAt:  time.Now().Unix(),
		})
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

	return s.commitBaseline(&be, deletePath, TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    logicalSrc,
		TargetPath: a.TargetPath,
		Bytes:      fi.Size(),
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	})
}

func (s *execState) execMoveRemote(a Action, started time.Time, writtenTargets map[string]bool, applied *bool) error {
	if err := s.validateOneDrivePath(a.TargetPath); err != nil {
		return err
	}
	performed := applied == nil || !*applied
	if performed {
		if err := s.backend.Move(s.execCtx, a.RelPath, a.TargetPath); err != nil {
			return fmt.Errorf("move remote %q -> %q: %w", a.RelPath, a.TargetPath, err)
		}
		if applied != nil {
			*applied = true
		}
	}

	// Never commit temporary swap legs to tree_baseline.
	if a.IsTempMove {
		return nil
	}
	if writtenTargets != nil {
		writtenTargets[a.TargetPath] = true
	}

	if performed {
		s.runMu.Lock()
		s.run.MovedCnt++
		s.runMu.Unlock()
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
	remStat, statErr := s.backend.Stat(s.execCtx, a.TargetPath)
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

	fi, locErr := s.localRoot.Stat(filepath.FromSlash(a.TargetPath))
	var locSize, locMtime int64
	var dev, ino uint64
	if locErr == nil {
		if !fi.IsDir() {
			locSize = fi.Size()
		}
		locMtime = fi.ModTime().UnixNano()
		dev, ino = extractDevIno(fi)
	} else if loc, ok := s.localSnap[a.TargetPath]; ok {
		locSize = loc.Size
		locMtime = loc.ModTimeNs
		dev, ino = loc.Dev, loc.Ino
	}

	locHashAlgo, locHash := oldBase.LocalHashAlgo, oldBase.LocalHash
	if loc, ok := s.localSnap[a.TargetPath]; ok && loc.Hash != "" {
		locHashAlgo, locHash = loc.HashAlgo, loc.Hash
	}

	remSize := remEntry.Size
	if a.EntryType == EntryDir {
		remSize = 0
	} else if remSize == 0 && !s.task.CryptEnabled {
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

	return s.commitBaseline(&be, deletePath, TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    logicalSrc,
		TargetPath: a.TargetPath,
		Bytes:      locSize,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	})
}

func (s *execState) execUpload(a Action, started time.Time) error {
	if err := s.validateOneDrivePath(a.RelPath); err != nil {
		return err
	}
	be, size, err := s.uploadFile(a.RelPath)
	if err != nil {
		return err
	}

	if err := s.commitBaseline(&be, "", TransferLogEntry{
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
	return nil
}

func (s *execState) uploadFile(relPath string) (BaselineEntry, int64, error) {
	f, err := s.localRoot.Open(filepath.FromSlash(relPath))
	if err != nil {
		return BaselineEntry{}, 0, fmt.Errorf("open local file for upload %q: %w", relPath, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return BaselineEntry{}, 0, fmt.Errorf("stat local file for upload %q: %w", relPath, err)
	}
	if !fi.Mode().IsRegular() {
		return BaselineEntry{}, 0, &nonRetryableError{err: fmt.Errorf("local source %q is not a regular file", relPath)}
	}
	size := fi.Size()
	modTime := fi.ModTime()
	dev, ino := extractDevIno(fi)

	txID := s.exec.progress.StartTransfer(s.task.ID, relPath, "upload", size)
	defer s.exec.progress.FinishTransfer(txID)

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
	var reader io.ReadSeeker = rl
	var tee *teeReadSeeker
	hashAlgo := s.caps.PreferredHash
	hasher := newContentHasher(hashAlgo)
	if hasher != nil {
		tee = newTeeReadSeeker(rl, hasher)
		reader = tee
	}

	putCtx := s.execCtx
	var resumePath string
	if s.exec.uploadResumeDir != "" && !s.task.CryptEnabled {
		if mkErr := os.MkdirAll(s.exec.uploadResumeDir, 0o700); mkErr == nil {
			sum := sha256.Sum256([]byte(relPath))
			resumePath = filepath.Join(s.exec.uploadResumeDir, fmt.Sprintf("%s_%x.json", s.task.ID, sum[:8]))
			putCtx = provider.WithUploadResumePath(s.execCtx, resumePath)
		}
	}

	remEntry, err := s.backend.Put(putCtx, relPath, reader, size, modTime)
	if err != nil {
		if resumePath != "" &&
			isNonRetryableError(err) &&
			!errors.Is(err, context.Canceled) &&
			!errors.Is(err, context.DeadlineExceeded) &&
			s.execCtx.Err() == nil {
			_ = os.Remove(resumePath)
		}
		return BaselineEntry{}, 0, fmt.Errorf("upload %q: %w", relPath, err)
	}
	if resumePath != "" {
		_ = os.Remove(resumePath)
	}

	// Capture authoritative remote metadata (especially real remote mtime/ETag/ciphertext size)
	// via Stat if Put omitted them.
	if remEntry.ModTime.IsZero() || (remEntry.Size == 0 && (size > 0 || s.task.CryptEnabled)) {
		if stEntry, stErr := s.backend.Stat(s.execCtx, relPath); stErr == nil {
			remEntry = stEntry
		} else if errors.Is(stErr, provider.ErrAuthExpired) {
			return BaselineEntry{}, 0, stErr
		}
	}

	var localHashAlgo, localHash string
	if tee != nil {
		if sumHex := tee.SumHex(size); sumHex != "" {
			localHashAlgo = normalizeHashAlgo(hashAlgo)
			localHash = sumHex
		}
	}
	if localHash == "" {
		if loc, ok := s.localSnap[relPath]; ok && loc.Hash != "" {
			localHashAlgo = loc.HashAlgo
			localHash = loc.Hash
		}
	}

	remSize := remEntry.Size
	if remSize == 0 && !s.task.CryptEnabled {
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
	return be, size, nil
}

func (s *execState) execDownload(a Action, started time.Time) error {
	be, written, err := s.downloadFileAtomic(a.RelPath)
	if err != nil {
		return err
	}

	if err := s.commitBaseline(&be, "", TransferLogEntry{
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
	return nil
}

func downloadTempPath(dirPath, taskID, relPath, hashAlgo, hash string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{taskID, relPath, hashAlgo, hash}, "\x00")))
	return filepath.Join(dirPath, downloadTempPrefix+hex.EncodeToString(sum[:16]))
}

func (s *execState) downloadFileAtomic(relPath string) (BaselineEntry, int64, error) {
	absPath := localAbsPath(s.task.LocalPath, relPath)
	dirPath := filepath.Dir(absPath)
	name := filepath.FromSlash(relPath)
	dirName := filepath.Dir(name)

	s.suppress(dirPath)
	if err := s.localRoot.MkdirAll(dirName, 0o755); err != nil {
		return BaselineEntry{}, 0, fmt.Errorf("prepare download dir %q: %w", relPath, err)
	}

	remMeta, hasRem := s.remoteSnap[relPath]
	if !hasRem {
		if stEntry, stErr := s.backend.Stat(s.execCtx, relPath); stErr == nil {
			remMeta = RemoteEntry{
				RelPath:   relPath,
				EntryType: EntryFile,
				RemoteID:  stEntry.RemoteID,
				Size:      stEntry.Size,
				ModTimeNs: timeToUnixNano(stEntry.ModTime),
				HashAlgo:  normalizeHashAlgo(stEntry.HashAlgo),
				Hash:      stEntry.Hash,
				ETag:      stEntry.ETag,
			}
			hasRem = true
		} else if errors.Is(stErr, provider.ErrAuthExpired) {
			return BaselineEntry{}, 0, stErr
		}
	}

	remoteHashAlgo := provider.HashAlgo(normalizeHashAlgo(provider.HashAlgo(remMeta.HashAlgo)))
	remoteHash := strings.ToLower(strings.TrimSpace(remMeta.Hash))
	verifyHash := !s.task.CryptEnabled && isSupportedHashAlgo(remoteHashAlgo) && remoteHash != ""
	tmpName := downloadTempPath(dirName, s.task.ID, relPath, string(remoteHashAlgo), remoteHash)
	tmpPath := localAbsPath(s.task.LocalPath, tmpName)
	s.suppress(tmpPath)
	s.suppress(absPath)
	s.suppress(dirPath)

	var offset int64
	var partialInfo os.FileInfo
	partialInfo, statErr := s.localRoot.Lstat(tmpName)
	if statErr == nil {
		if verifyHash && partialInfo.Mode().IsRegular() && partialInfo.Size() > 0 && partialInfo.Size() < remMeta.Size {
			offset = partialInfo.Size()
		} else if err := s.localRoot.Remove(tmpName); err != nil {
			return BaselineEntry{}, 0, fmt.Errorf("remove unusable download staging file %q: %w", relPath, err)
		}
	} else if !os.IsNotExist(statErr) {
		return BaselineEntry{}, 0, fmt.Errorf("inspect download staging file %q: %w", relPath, statErr)
	}

	txID := s.exec.progress.StartTransfer(s.task.ID, relPath, "download", remMeta.Size)
	defer s.exec.progress.FinishTransfer(txID)

	rc, err := s.backend.Open(s.execCtx, relPath, offset)
	if err != nil {
		if offset > 0 && errors.Is(err, provider.ErrUnsupported) {
			// Fallback cleanly to full re-download from offset 0.
			_ = s.localRoot.Remove(tmpName)
			offset = 0
			rc, err = s.backend.Open(s.execCtx, relPath, 0)
		}
		if err != nil {
			if isNonRetryableError(err) {
				_ = s.localRoot.Remove(tmpName)
			}
			return BaselineEntry{}, 0, fmt.Errorf("open remote %q: %w", relPath, err)
		}
	}
	defer rc.Close()

	openFlags := os.O_CREATE | os.O_EXCL | os.O_WRONLY
	if offset > 0 {
		openFlags = os.O_WRONLY | os.O_APPEND
	}
	tmpFile, err := s.localRoot.OpenFile(tmpName, openFlags, 0o644)
	if err != nil {
		return BaselineEntry{}, 0, fmt.Errorf("create temp file for %q: %w", relPath, err)
	}

	if offset > 0 {
		opened, err := tmpFile.Stat()
		if err != nil || !os.SameFile(partialInfo, opened) || opened.Size() != offset {
			_ = tmpFile.Close()
			return BaselineEntry{}, 0, fmt.Errorf("download staging file %q changed before resuming", relPath)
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
	var dst io.Writer = tmpFile
	// Only compute hash inline on fresh offset=0 downloads; resumed downloads hash the full file once assembled.
	if contentHasher != nil && offset == 0 {
		dst = io.MultiWriter(tmpFile, contentHasher)
	}

	written, copyErr := io.Copy(dst, limited)
	closeErr := tmpFile.Close()
	totalWritten := offset + written

	if copyErr != nil {
		if !verifyHash || isNonRetryableError(copyErr) || totalWritten == 0 {
			_ = s.localRoot.Remove(tmpName)
		}
		return BaselineEntry{}, 0, fmt.Errorf("download %q: %w", relPath, copyErr)
	}
	if closeErr != nil {
		_ = s.localRoot.Remove(tmpName)
		return BaselineEntry{}, 0, fmt.Errorf("close temp file %q: %w", relPath, closeErr)
	}

	// Verify plaintext byte length when known (skipped for crypt where RemoteEntry.Size is ciphertext).
	if !s.task.CryptEnabled && hasRem && remMeta.Size >= 0 && totalWritten != remMeta.Size {
		_ = s.localRoot.Remove(tmpName)
		return BaselineEntry{}, 0, fmt.Errorf("download %q size mismatch: got %d bytes, want %d", relPath, totalWritten, remMeta.Size)
	}

	var localHashAlgo, localHash string
	if contentHasher != nil {
		localHashAlgo = normalizeHashAlgo(hashAlgo)
		if offset == 0 {
			localHash = hex.EncodeToString(contentHasher.Sum(nil))
		} else {
			sumHex, hashErr := computeFileHash(s.execCtx, s.localRoot, tmpName, hashAlgo)
			if hashErr != nil {
				return BaselineEntry{}, 0, fmt.Errorf("hash resumed download %q: %w", relPath, hashErr)
			}
			localHash = sumHex
		}
	}
	if verifyHash && !strings.EqualFold(localHash, remoteHash) {
		_ = s.localRoot.Remove(tmpName)
		return BaselineEntry{}, 0, fmt.Errorf("download %q content hash mismatch", relPath)
	}

	// Preserve remote modification time when available.
	if hasRem && remMeta.ModTimeNs > 0 {
		mt := time.Unix(0, remMeta.ModTimeNs)
		_ = s.localRoot.Chtimes(tmpName, mt, mt)
	}

	// Refresh echo suppression immediately prior to atomic rename.
	s.suppress(tmpPath)
	s.suppress(absPath)
	s.suppress(dirPath)

	if err := s.localRoot.Rename(tmpName, name); err != nil {
		_ = s.localRoot.Remove(tmpName)
		return BaselineEntry{}, 0, fmt.Errorf("atomic rename download %q: %w", relPath, err)
	}

	fi, err := s.localRoot.Stat(name)
	if err != nil {
		return BaselineEntry{}, 0, fmt.Errorf("stat downloaded %q: %w", relPath, err)
	}
	dev, ino := extractDevIno(fi)

	remSize := remMeta.Size
	if !hasRem {
		remSize = totalWritten
	}

	be := BaselineEntry{
		RelPath:         relPath,
		EntryType:       EntryFile,
		Size:            fi.Size(),
		LocalModTimeNs:  fi.ModTime().UnixNano(),
		LocalDev:        dev,
		LocalIno:        ino,
		LocalHashAlgo:   localHashAlgo,
		LocalHash:       localHash,
		RemoteID:        remMeta.RemoteID,
		RemoteSize:      remSize,
		RemoteModTimeNs: remMeta.ModTimeNs,
		RemoteHashAlgo:  remMeta.HashAlgo,
		RemoteHash:      remMeta.Hash,
		RemoteETag:      remMeta.ETag,
		SyncedAt:        time.Now().Unix(),
	}
	return be, totalWritten, nil
}

func (s *execState) execDeleteLocal(a Action, started time.Time) error {
	if a.EntryType == EntryDir && s.hasFailedDescendant(a.RelPath) {
		return &nonRetryableError{err: fmt.Errorf("skip rmdir local %q: descendant action failed", a.RelPath)}
	}

	absPath := localAbsPath(s.task.LocalPath, a.RelPath)
	s.suppress(absPath)
	s.suppress(filepath.Dir(absPath))

	if err := s.localRoot.Remove(filepath.FromSlash(a.RelPath)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete local %q: %w", a.RelPath, err)
	}

	if err := s.commitBaseline(nil, a.RelPath, TransferLogEntry{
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

func (s *execState) execTrashLocal(a Action, started time.Time, state *trashRetryState) error {
	absPath := localAbsPath(s.task.LocalPath, a.RelPath)
	trashRel := state.trashRel
	if trashRel == "" {
		stamp := time.Now().UTC().Format("20060102-150405")
		trashRel = path.Join(TrashDir, stamp, a.RelPath)
	}

	// Avoid collisions if an identically named file was already trashed within the same second.
	if !state.moved {
		if _, err := s.localRoot.Lstat(filepath.FromSlash(trashRel)); err == nil {
			trashRel = fmt.Sprintf("%s.%s", trashRel, ulid.Make().String())
		}
	}
	trashName := filepath.FromSlash(trashRel)

	if err := s.localRoot.MkdirAll(filepath.Dir(trashName), 0o755); err != nil {
		return fmt.Errorf("prepare trash dir for %q: %w", a.RelPath, err)
	}

	s.suppress(absPath)
	s.suppress(filepath.Dir(absPath))
	s.suppress(localAbsPath(s.task.LocalPath, trashRel))

	if !state.moved {
		if err := moveFileSafe(s.localRoot, filepath.FromSlash(a.RelPath), trashName); err != nil {
			if _, sourceErr := s.localRoot.Lstat(filepath.FromSlash(a.RelPath)); sourceErr == nil {
				return fmt.Errorf("trash local %q -> %q: %w", a.RelPath, trashRel, err)
			}
		}
		state.moved = true
		state.trashRel = trashRel
	}

	if err := s.commitBaseline(nil, a.RelPath, TransferLogEntry{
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

func (s *execState) execDeleteRemote(a Action, started time.Time) error {
	if a.EntryType == EntryDir {
		if s.hasFailedDescendant(a.RelPath) {
			return &nonRetryableError{err: fmt.Errorf("skip rmdir remote %q: descendant action failed", a.RelPath)}
		}
		entries, err := s.backend.List(s.execCtx, a.RelPath)
		if err != nil && !errors.Is(err, provider.ErrNotFound) {
			return fmt.Errorf("verify remote directory %q is empty: %w", a.RelPath, err)
		}
		if len(entries) != 0 {
			return &nonRetryableError{err: fmt.Errorf("skip rmdir remote %q: directory is not empty", a.RelPath)}
		}
	}
	if expected, ok := s.remoteSnap[a.RelPath]; ok {
		actual, err := s.backend.Stat(s.execCtx, a.RelPath)
		found := true
		if err != nil {
			if errors.Is(err, provider.ErrNotFound) {
				found = false
			} else {
				return fmt.Errorf("verify remote deletion target %q: %w", a.RelPath, err)
			}
		}
		if found && (actual.IsDir != (expected.EntryType == EntryDir) ||
			(expected.RemoteID != "" && actual.RemoteID != expected.RemoteID) ||
			(expected.EntryType == EntryFile && (actual.Size != expected.Size ||
				(expected.ModTimeNs != 0 && timeToUnixNano(actual.ModTime) != expected.ModTimeNs) ||
				(expected.Hash != "" && (!hashAlgoCompatible(expected.HashAlgo, string(actual.HashAlgo)) || !strings.EqualFold(actual.Hash, expected.Hash))) ||
				(expected.ETag != "" && actual.ETag != expected.ETag)))) {
			return &nonRetryableError{err: fmt.Errorf("remote deletion target %q changed after scanning", a.RelPath)}
		}
	}

	if err := s.backend.Delete(s.execCtx, a.RelPath); err != nil && !errors.Is(err, provider.ErrNotFound) {
		return fmt.Errorf("delete remote %q: %w", a.RelPath, err)
	}

	if err := s.commitBaseline(nil, a.RelPath, TransferLogEntry{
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

func (s *execState) execConflictKeepBoth(a Action, started time.Time, state *conflictRetryState) error {
	if err := s.validateOneDrivePath(a.TargetPath); err != nil {
		return err
	}

	srcAbs := localAbsPath(s.task.LocalPath, a.RelPath)
	copyAbs := localAbsPath(s.task.LocalPath, a.TargetPath)
	srcName := filepath.FromSlash(a.RelPath)
	copyName := filepath.FromSlash(a.TargetPath)

	if err := s.localRoot.MkdirAll(filepath.Dir(copyName), 0o755); err != nil {
		return fmt.Errorf("prepare conflict copy parent %q: %w", a.TargetPath, err)
	}

	s.suppress(srcAbs)
	s.suppress(copyAbs)
	s.suppress(filepath.Dir(srcAbs))
	s.suppress(filepath.Dir(copyAbs))

	// Step 1: Rename local item to conflict copy path (skip if already renamed on prior retry attempt).
	if !state.renamed {
		if err := s.localRoot.Rename(srcName, copyName); err != nil {
			return fmt.Errorf("conflict rename %q -> %q: %w", a.RelPath, a.TargetPath, err)
		}
		state.renamed = true
		if a.LocalSideEntryType == EntryDir {
			if err := s.deleteBaselineSubtree(a.RelPath); err != nil {
				return err
			}
		}
	}

	// Step 2: Upload local conflict copy (when local side is a regular file) and commit its baseline.
	if a.LocalSideEntryType != EntryDir && !state.copyUploaded {
		copyBase, size, err := s.uploadFile(a.TargetPath)
		if err != nil {
			return err
		}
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
		state.copyUploaded = true
		s.runMu.Lock()
		s.run.UploadedCnt++
		s.run.BytesUp += size
		s.runMu.Unlock()
	}

	// Step 3: Materialize remote's original at RelPath and commit its baseline.
	if a.RemoteSideEntryType == EntryDir {
		s.suppress(srcAbs)
		if err := s.localRoot.MkdirAll(srcName, 0o755); err != nil {
			return fmt.Errorf("conflict mkdir local %q: %w", a.RelPath, err)
		}
		if s.exec.watcher != nil {
			s.exec.watcher.WatchDir(s.task.ID, srcAbs)
		}
		fi, _ := s.localRoot.Stat(srcName)
		dev, ino := extractDevIno(fi)
		var mtimeNs int64
		if fi != nil {
			mtimeNs = fi.ModTime().UnixNano()
		}
		rem := s.remoteSnap[a.RelPath]
		be := BaselineEntry{
			RelPath:         a.RelPath,
			EntryType:       EntryDir,
			LocalModTimeNs:  mtimeNs,
			LocalDev:        dev,
			LocalIno:        ino,
			RemoteID:        rem.RemoteID,
			RemoteModTimeNs: rem.ModTimeNs,
			RemoteETag:      rem.ETag,
			SyncedAt:        time.Now().Unix(),
		}
		return s.commitBaseline(&be, "", TransferLogEntry{
			TaskID:     s.task.ID,
			RunID:      s.run.ID,
			ActionType: string(a.Type),
			RelPath:    a.RelPath,
			TargetPath: a.TargetPath,
			DurationMs: time.Since(started).Milliseconds(),
			Status:     "ok",
			CreatedAt:  time.Now().Unix(),
		})
	}

	origBase, downloadedBytes, err := s.downloadFileAtomic(a.RelPath)
	if err != nil {
		return err
	}
	if err := s.commitBaseline(&origBase, "", TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		TargetPath: a.TargetPath,
		Bytes:      downloadedBytes,
		DurationMs: time.Since(started).Milliseconds(),
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		return err
	}

	s.runMu.Lock()
	s.run.DownloadedCnt++
	s.run.BytesDown += downloadedBytes
	s.runMu.Unlock()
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
	_ = root.Chtimes(dst, fi.ModTime(), fi.ModTime())
	return root.Remove(src)
}
