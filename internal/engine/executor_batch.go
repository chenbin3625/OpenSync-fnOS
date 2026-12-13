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

func batchPathsRelated(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// remoteBatchQueue accumulates batchable remote actions and remembers their
// paths so dependent actions can force a flush first.
type remoteBatchQueue struct {
	items []queuedAction
	paths []string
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
		if batchPathsRelated(p, a.RelPath) || (a.TargetPath != "" && batchPathsRelated(p, a.TargetPath)) {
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

// deferPending mirrors the sequential loops: when a rate-limit circuit trips,
// queued actions are marked deferred; otherwise they stay pending.
func (s *execState) deferPending(items []queuedAction) {
	if !s.isRateLimitTripped() {
		return
	}
	for _, qa := range items {
		s.setActionState(qa.id, "skipped", "remote rate limited; deferred to next sync")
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

// noteBatchRateLimit feeds a batch-level 429 into the shared pacer once, so
// the single-item retries that follow cool down like execWithRetry would.
func (s *execState) noteBatchRateLimit(errs []error) {
	if s.pacer == nil {
		return
	}
	for _, err := range errs {
		var rlErr *provider.RateLimitError
		if errors.As(err, &rlErr) {
			s.pacer.OnRateLimit(rlErr.RetryAfter)
			return
		}
		if errors.Is(err, provider.ErrRateLimited) {
			s.pacer.OnRateLimit(0)
			return
		}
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

func (s *execState) succeedAction(qa queuedAction) {
	s.recordActionSuccess()
	s.setActionState(qa.id, "done", "")
}

// runRemoteDeleteBatch deletes batch through BatchDeleter. Confirmed deletions
// are committed one by one; retryable failures fall back to runAction and
// non-retryable ones are recorded as failed. It returns the failed actions.
func (s *execState) runRemoteDeleteBatch(batch []queuedAction) []queuedAction {
	if len(batch) == 0 {
		return nil
	}
	bd, ok := s.backend.(provider.BatchDeleter)
	if !ok {
		return s.retryIndividually(batch, nil)
	}
	started := time.Now()
	var failed, fallback, submit []queuedAction
	if err := verifyOpenedLocalRoot(s.localRoot); err != nil {
		for _, qa := range batch {
			s.setActionState(qa.id, "running", "")
			s.failAction(qa, started, &nonRetryableError{err: err})
		}
		return batch
	}
	reqs := make([]provider.BatchDeleteRequest, 0, len(batch))
	for _, qa := range batch {
		a := qa.action
		s.setActionState(qa.id, "running", "")
		if a.EntryType == EntryDir && s.hasFailedDescendant(a.RelPath) {
			s.failAction(qa, started, &nonRetryableError{err: errors.New("skip rmdir remote " + a.RelPath + ": descendant action failed")})
			failed = append(failed, qa)
			continue
		}
		expected, ok := s.observedSnapshotEntry(a.RelPath)
		if !ok {
			fallback = append(fallback, qa)
			continue
		}
		actual := s.actualRemotePath(a.RelPath)
		if a.EntryType == EntryFile {
			if err := s.captureRemoteVersion(a.RelPath, actual, ActionDeleteRemote); err != nil {
				if isNonRetryableError(err) {
					s.failAction(qa, started, err)
					failed = append(failed, qa)
				} else {
					fallback = append(fallback, qa)
				}
				continue
			}
		}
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
				if commitErr := s.execWithRetry(func() error { return s.commitRemoteDelete(a, started) }); commitErr != nil {
					s.failAction(qa, started, commitErr)
					failed = append(failed, qa)
					continue
				}
				s.succeedAction(qa)
			case errors.Is(err, provider.ErrNotFound):
				// A batch-level 404 may also be reported on individual results.
				fallback = append(fallback, qa)
			case isNonRetryableError(err):
				s.failAction(qa, started, err)
				failed = append(failed, qa)
			default:
				fallback = append(fallback, qa)
			}
		}
	} else if len(submit) > 0 {
		s.deferPending(submit)
	}
	return append(failed, s.retryIndividually(fallback, nil)...)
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
	for _, qa := range batch {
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
				commitErr := s.finishRemoteMove(a, started, writtenTargets, dstActual, true, &moved)
				if commitErr != nil {
					commitErr = s.execWithRetry(func() error {
						return s.finishRemoteMove(a, started, writtenTargets, dstActual, false, nil)
					})
				}
				if commitErr != nil {
					s.failAction(qa, started, commitErr)
					failed = append(failed, qa)
					continue
				}
				steps[stepMoveBaseline] = true
				s.checkpointAction(qa.id, a, steps)
				s.succeedAction(qa)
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
