package engine

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// RemoteBatchSizeProvider is an optional StateStore extension reporting how
// many remote deletions or moves the executor may submit in one batch. A value
// of 1 disables batching.
type RemoteBatchSizeProvider interface {
	RemoteBatchSize(ctx context.Context) int
}

// remoteBatchLimits returns the effective delete and move batch sizes for this
// run. Zero means "submit one by one".
func (e *Executor) remoteBatchLimits(ctx context.Context, backend provider.Backend) (deleteLimit, moveLimit int) {
	size := config.DefaultRemoteBatchSize
	if p, ok := e.store.(RemoteBatchSizeProvider); ok {
		size = p.RemoteBatchSize(ctx)
	}
	if size <= 1 {
		return 0, 0
	}
	clamp := func(limit int) int {
		if limit <= 1 {
			return 0
		}
		return min(size, limit)
	}
	return clamp(provider.BatchDeleteLimit(backend)), clamp(provider.BatchMoveLimit(backend))
}

func batchPathsRelated(a, b string, caseInsensitive bool) bool {
	if caseInsensitive {
		a = strings.ToLower(a)
		b = strings.ToLower(b)
	}
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// remoteBatchQueue accumulates batchable remote actions and remembers their
// paths so dependent actions can force a flush first.
type remoteBatchQueue struct {
	caseInsensitive bool
	items           []queuedAction
	paths           []string
}

func (q *remoteBatchQueue) add(qa queuedAction) {
	q.items = append(q.items, qa)
	q.paths = append(q.paths, qa.action.RelPath)
	if qa.action.TargetPath != "" {
		q.paths = append(q.paths, qa.action.TargetPath)
	}
}

func (q *remoteBatchQueue) relatedTo(a Action) bool {
	for _, p := range q.paths {
		if batchPathsRelated(p, a.RelPath, q.caseInsensitive) || (a.TargetPath != "" && batchPathsRelated(p, a.TargetPath, q.caseInsensitive)) {
			return true
		}
	}
	return false
}

func (q *remoteBatchQueue) take() []queuedAction {
	items := q.items
	q.items, q.paths = nil, nil
	return items
}

// deferAllPending bulk-marks all remaining pending actions of this run as skipped
// when the store supports ActionCommitStore.
func (s *execState) deferAllPending(reason string) bool {
	if s.actionCommitStore == nil || s.run == nil || s.run.ID == "" {
		return false
	}
	s.deferOnce.Do(func() {
		cctx, cancel := context.WithTimeout(s.commitCtx, baselineCommitTimeout)
		defer cancel()
		_ = s.actionCommitStore.DeferPendingSyncActions(cctx, s.run.ID, reason)
	})
	return true
}

// deferPending mirrors the sequential loops: when a rate-limit circuit trips,
// queued actions are marked deferred; otherwise they stay pending.
func (s *execState) deferPending(items []queuedAction) {
	if !s.isRateLimitTripped() {
		return
	}
	const reason = "remote rate limited; deferred to next sync"
	if s.deferAllPending(reason) {
		return
	}
	for _, qa := range items {
		s.setActionState(qa.id, "skipped", reason)
	}
}

// observedSnapshotEntry returns the remote snapshot entry a batch request must
// be checked against.
func (s *execState) observedSnapshotEntry(rel string) (RemoteEntry, bool) {
	s.remoteSnapMu.RLock()
	defer s.remoteSnapMu.RUnlock()
	if s.remoteSnap == nil {
		return RemoteEntry{}, false
	}
	e, ok := s.remoteSnap[rel]
	if !ok || e.Skipped {
		return RemoteEntry{}, false
	}
	return e, true
}

// batchableRemoteDelete reports whether a can go through BatchDeleter. Actions
// lacking an observed version keep the single-item path and its errors.
func (s *execState) batchableRemoteDelete(a Action) bool {
	if a.Type != ActionDeleteRemote {
		return false
	}
	entry, ok := s.observedSnapshotEntry(a.RelPath)
	return ok && entry.LogicalSHA256 == ""
}

// batchableRemoteMove reports whether a is a plain reparent (same base name,
// different parent) of an observed entry onto a path the snapshot saw as free.
// Swap legs, renames and overwrites keep the single-item path.
func (s *execState) batchableRemoteMove(a Action) bool {
	if a.Type != ActionMoveRemote || a.IsTempMove || a.FromTempMove || s.isOneDrive() {
		return false
	}
	if !provider.IsBatchableMove(a.RelPath, a.TargetPath) ||
		!provider.IsBatchableMove(s.actualRemotePath(a.RelPath), s.actualRemoteTargetPath(a.TargetPath)) {
		return false
	}
	if _, ok := s.observedSnapshotEntry(a.RelPath); !ok {
		return false
	}
	exists, known := s.remoteSnapshotExists(a.TargetPath)
	return known && !exists
}

// noteBatchRateLimit feeds the strongest batch-level 429 (max RetryAfter) into
// the shared pacer once, so single-item retries cool down like execWithRetry.
func (s *execState) noteBatchRateLimit(errs []error) {
	if s.pacer == nil {
		return
	}
	var bestErr error
	var bestDelay time.Duration
	for _, err := range errs {
		if !errors.Is(err, provider.ErrRateLimited) {
			continue
		}
		delay := provider.RateLimitRetryAfter(err)
		if bestErr == nil || delay > bestDelay {
			bestErr = err
			bestDelay = delay
		}
	}
	if bestErr != nil {
		s.pacer.RecordRateLimit(bestErr)
	}
}

// retryIndividually re-runs actions whose batch submission failed with a
// retryable error through the regular single-item path (with its own retries
// and version checks). It returns the actions that ultimately failed.
func (s *execState) retryIndividually(items []queuedAction, writtenTargets map[string]bool) []queuedAction {
	var failed []queuedAction
	for i, qa := range items {
		if s.aborted() {
			s.deferPending(items[i:])
			break
		}
		if !s.runAction(qa, writtenTargets) {
			failed = append(failed, qa)
		}
	}
	return failed
}

func (s *execState) succeedAction(qa queuedAction, actionDone bool) {
	s.recordActionSuccess()
	if !actionDone {
		s.setActionState(qa.id, "done", "")
	}
}

// runRemoteDeleteBatch deletes batch through BatchDeleter. Confirmed deletions
// are committed one by one; retryable failures fall back to runAction and
// non-retryable ones are recorded as failed.
func (s *execState) runRemoteDeleteBatch(batch []queuedAction) {
	if len(batch) == 0 {
		return
	}
	if s.aborted() {
		s.deferPending(batch)
		return
	}
	bd, ok := s.backend.(provider.BatchDeleter)
	if !ok {
		s.retryIndividually(batch, nil)
		return
	}
	started := time.Now()
	var fallback, submit []queuedAction
	if err := verifyOpenedLocalRoot(s.localRoot); err != nil {
		for _, qa := range batch {
			s.setActionState(qa.id, "running", "")
			s.failAction(qa, started, &nonRetryableError{err: err})
		}
		return
	}
	reqs := make([]provider.BatchDeleteRequest, 0, len(batch))
	for i, qa := range batch {
		if s.aborted() {
			s.deferPending(submit)
			s.deferPending(fallback)
			s.deferPending(batch[i:])
			return
		}
		a := qa.action
		s.setActionState(qa.id, "running", "")
		if a.EntryType == EntryDir && s.hasFailedDescendant(a.RelPath) {
			s.failAction(qa, started, &nonRetryableError{err: errors.New("skip rmdir remote " + a.RelPath + ": descendant action failed")})
			continue
		}
		expected, ok := s.observedSnapshotEntry(a.RelPath)
		if !ok {
			fallback = append(fallback, qa)
			continue
		}
		actual := s.actualRemotePath(a.RelPath)
		submit = append(submit, qa)
		reqs = append(reqs, provider.BatchDeleteRequest{Path: actual, Expected: observedRemoteVersion(expected)})
	}

	if len(reqs) > 0 && !s.aborted() {
		errs := bd.BatchDeleteIfUnchanged(provider.WithFreshMetadata(s.execCtx), reqs)
		if len(errs) != len(reqs) {
			errs = make([]error, len(reqs))
			for i := range errs {
				errs[i] = provider.ErrUnsupported
			}
		}
		s.noteBatchRateLimit(errs)
		for i, qa := range submit {
			err := errs[i]
			switch {
			case err == nil:
				// The remote entry is gone; only the local bookkeeping is left.
				a := qa.action
				var actionDone bool
				if commitErr := s.commitWithRetry(func() error { return s.commitRemoteDelete(qa.id, &actionDone, a, started) }); commitErr != nil {
					s.failAction(qa, started, commitErr)
					continue
				}
				s.succeedAction(qa, actionDone)
			case isNonRetryableError(err):
				s.failAction(qa, started, err)
			default:
				fallback = append(fallback, qa)
			}
		}
	} else if len(submit) > 0 {
		s.deferPending(submit)
	}
	s.retryIndividually(fallback, nil)
}

// runRemoteMoveBatch moves batch through BatchMover, committing each applied
// move and falling back to runAction for retryable failures. It returns the
// failed actions so the caller can block dependent moves.
func (s *execState) runRemoteMoveBatch(batch []queuedAction, writtenTargets map[string]bool) []queuedAction {
	if len(batch) == 0 {
		return nil
	}
	bm, ok := s.backend.(provider.BatchMover)
	if !ok || s.aborted() {
		if s.aborted() {
			s.deferPending(batch)
			return nil
		}
		return s.retryIndividually(batch, writtenTargets)
	}
	started := time.Now()
	var failed, fallback, submit []queuedAction
	reqs := make([]provider.BatchMoveRequest, 0, len(batch))
	for i, qa := range batch {
		if s.aborted() {
			s.deferPending(submit)
			s.deferPending(fallback)
			s.deferPending(batch[i:])
			return failed
		}
		a := qa.action
		s.setActionState(qa.id, "running", "")
		expected, ok := s.observedSnapshotEntry(a.RelPath)
		if !ok {
			fallback = append(fallback, qa)
			continue
		}
		submit = append(submit, qa)
		reqs = append(reqs, provider.BatchMoveRequest{
			Src:      s.actualRemotePath(a.RelPath),
			Dst:      s.actualRemoteTargetPath(a.TargetPath),
			Expected: observedRemoteVersion(expected),
		})
	}
	if len(reqs) > 0 {
		results := bm.BatchMoveIfUnchanged(provider.WithFreshMetadata(s.execCtx), reqs)
		errs := make([]error, len(reqs))
		for i := range errs {
			if len(results) != len(reqs) {
				errs[i] = provider.ErrUnsupported
			} else {
				errs[i] = results[i].Err
			}
		}
		s.noteBatchRateLimit(errs)
		for i, qa := range submit {
			a := qa.action
			err := errs[i]
			switch {
			case err == nil:
				srcActual, dstActual := reqs[i].Src, reqs[i].Dst
				s.moveRemoteSnapEntry(a.RelPath, a.TargetPath, a.EntryType == EntryDir, srcActual, dstActual)
				steps := map[string]bool{stepMoveApplied: true}
				s.checkpointAction(qa.id, a, steps)
				moved := results[i].Entry
				var actionDone bool
				commitErr := s.finishRemoteMove(qa.id, &actionDone, a, started, writtenTargets, dstActual, true, &moved)
				if commitErr != nil {
					commitErr = s.commitWithRetry(func() error {
						return s.finishRemoteMove(qa.id, &actionDone, a, started, writtenTargets, dstActual, false, &moved)
					})
				}
				if commitErr != nil {
					s.failAction(qa, started, commitErr)
					failed = append(failed, qa)
					continue
				}
				s.succeedAction(qa, actionDone)
			case isNonRetryableError(err):
				s.failAction(qa, started, err)
				failed = append(failed, qa)
			default:
				fallback = append(fallback, qa)
			}
		}
	}
	return append(failed, s.retryIndividually(fallback, writtenTargets)...)
}
