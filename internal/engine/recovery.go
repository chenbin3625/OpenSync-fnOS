package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Step names recorded in sync_actions.progress_json for multi-step actions.
const (
	stepConflictRenamed      = "renamed"
	stepConflictCopyUploaded = "copy_uploaded"
	stepConflictOriginal     = "original_materialized"
	stepMoveApplied          = "moved"
)

// actionCheckpoint is the resumable payload persisted for multi-step actions.
// Action is stored in full because sync_actions does not keep the conflict side
// entry types, temp-move flags or original source path needed to finish a step.
type actionCheckpoint struct {
	Action Action          `json:"action"`
	Steps  map[string]bool `json:"steps,omitempty"`
}

func isResumableAction(t ActionType) bool {
	switch t {
	case ActionConflictKeepBoth, ActionMoveLocal, ActionMoveRemote:
		return true
	default:
		return false
	}
}

func marshalActionCheckpoint(a Action, steps map[string]bool) string {
	if len(steps) == 0 {
		steps = nil
	}
	data, err := json.Marshal(actionCheckpoint{Action: a, Steps: steps})
	if err != nil {
		return ""
	}
	return string(data)
}

func decodeActionCheckpoint(raw string) (actionCheckpoint, bool) {
	if strings.TrimSpace(raw) == "" {
		return actionCheckpoint{}, false
	}
	var cp actionCheckpoint
	if err := json.Unmarshal([]byte(raw), &cp); err != nil {
		return actionCheckpoint{}, false
	}
	return cp, cp.Action.Type != ""
}

// checkpointAction records the completed steps of a multi-step action. Failures
// only degrade recovery to the existing rescan fallback and never abort execution.
func (s *execState) checkpointAction(actionID int64, a Action, steps map[string]bool) {
	if s == nil || actionID <= 0 {
		return
	}
	store, ok := s.exec.store.(ActionProgressStore)
	if !ok {
		return
	}
	raw := marshalActionCheckpoint(a, steps)
	if raw == "" {
		return
	}
	cctx, cancel := context.WithTimeout(s.commitCtx, baselineCommitTimeout)
	defer cancel()
	_ = store.CheckpointActionProgress(cctx, actionID, raw)
}

// ResumeResult summarizes an action-level recovery attempt.
type ResumeResult struct {
	Found            int
	Resumed          int
	Fallback         bool
	Canceled         bool
	LocalMutated     bool
	LocalDirtyPaths  []string
	RemoteMutated    bool
	RemoteDirtyPaths []string
	Err              error
}

// ResumeInterruptedActions validates and finishes checkpointed multi-step actions
// left behind by an interrupted run. It must be called after the backend and the
// persisted trees are loaded but before this run scans, diffs and executes.
//
// A validation failure marks the checkpointed actions skipped and sets Fallback:
// the caller must clear the remote cursor and rescan exactly as before.
func (e *Executor) ResumeInterruptedActions(
	ctx context.Context,
	task TaskSpec,
	root *os.Root,
	run *RunRecord,
	backend provider.Backend,
	baseline map[string]BaselineEntry,
	localSnap map[string]LocalEntry,
	remoteSnap map[string]RemoteEntry,
) ResumeResult {
	store, ok := e.store.(ActionProgressStore)
	if !ok {
		return ResumeResult{}
	}
	records, err := store.ListResumableActions(ctx, task.ID)
	if err != nil {
		if ctx.Err() != nil {
			return ResumeResult{Canceled: true, Err: ctx.Err()}
		}
		return ResumeResult{Fallback: true, Err: err}
	}
	if len(records) == 0 {
		return ResumeResult{}
	}
	e.refreshBandwidth(ctx)

	execCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	actionStore, _ := e.store.(ActionQueueStore)
	st := &execState{
		exec:             e,
		actionStore:      actionStore,
		task:             task,
		run:              run,
		backend:          backend,
		localRoot:        root,
		caps:             backend.Capabilities(),
		taskUp:           NewBandwidthLimiter(task.BandwidthUpKBps),
		taskDown:         NewBandwidthLimiter(task.BandwidthDownKBps),
		localSnap:        localSnap,
		localDirtyPaths:  make(map[string]struct{}),
		remoteSnap:       remoteSnap,
		remoteDirtyPaths: make(map[string]struct{}),
		baseline:         baseline,
		failedPaths:      make(map[string]bool),
		execCtx:          execCtx,
		execCancel:       cancel,
		commitCtx:        context.WithoutCancel(ctx),
	}
	if pp, ok := backend.(provider.PacerProvider); ok {
		st.pacer = pp.Pacer()
	}

	res := ResumeResult{Found: len(records)}
	completed := make(map[int64]bool, len(records))
	checkpoints := make([]actionCheckpoint, len(records))
	checkpointValid := make([]bool, len(records))
	writtenLocalTargets := make(map[string]bool)
	writtenRemoteTargets := make(map[string]bool)
	seededRuns := make(map[string]bool)
	for i, rec := range records {
		cp, ok := decodeActionCheckpoint(rec.ProgressJSON)
		checkpoints[i] = cp
		checkpointValid[i] = ok
		if ok {
			if err := validateResumableActionForMode(task.Mode, cp.Action.Type); err != nil {
				res.Fallback = true
				res.Err = err
				break
			}
		} else if rec.ActionType != "" {
			if err := validateResumableActionForMode(task.Mode, ActionType(rec.ActionType)); err != nil {
				res.Fallback = true
				res.Err = err
				break
			}
		}
		if rec.RunID == "" || seededRuns[rec.RunID] {
			continue
		}
		seededRuns[rec.RunID] = true
		doneTargets, err := store.ListCompletedMoveTargets(ctx, rec.RunID)
		if err != nil {
			if ctx.Err() != nil {
				res.Canceled = true
				res.Err = ctx.Err()
			} else {
				res.Fallback = true
				res.Err = err
			}
			break
		}
		for _, dt := range doneTargets {
			switch ActionType(dt.ActionType) {
			case ActionMoveLocal:
				writtenLocalTargets[dt.TargetPath] = true
			case ActionMoveRemote:
				writtenRemoteTargets[dt.TargetPath] = true
			}
		}
	}
	if !res.Fallback && !res.Canceled {
		for i, rec := range records {
			if err := ctx.Err(); err != nil {
				res.Canceled = true
				res.Err = err
				break
			}
			if !checkpointValid[i] {
				res.Fallback = true
				res.Err = fmt.Errorf("sync action %d has an invalid checkpoint", rec.ID)
				break
			}
			cp := checkpoints[i]
			a := cp.Action
			if a.RelPath == "" {
				a.RelPath = rec.RelPath
			}
			if a.TargetPath == "" {
				a.TargetPath = rec.TargetPath
			}
			if err := validateResumableActionForMode(task.Mode, a.Type); err != nil {
				res.Fallback = true
				res.Err = err
				break
			}
			started := time.Now()
			var resumeErr error
			switch a.Type {
			case ActionConflictKeepBoth:
				resumeErr = st.resumeConflictKeepBoth(a, cp.Steps, rec.ID, started)
			case ActionMoveLocal:
				resumeErr = st.resumeMoveLocal(a, cp.Steps, rec.ID, started, writtenLocalTargets)
			case ActionMoveRemote:
				resumeErr = st.resumeMoveRemote(a, cp.Steps, rec.ID, started, writtenRemoteTargets)
			default:
				resumeErr = fmt.Errorf("unsupported resumable action type %q", a.Type)
			}
			if resumeErr != nil {
				if ctx.Err() != nil || errors.Is(resumeErr, context.Canceled) || errors.Is(resumeErr, context.DeadlineExceeded) {
					res.Canceled = true
					res.Err = resumeErr
				} else {
					res.Fallback = true
					res.Err = resumeErr
				}
				break
			}
			if !a.IsTempMove && a.TargetPath != "" {
				switch a.Type {
				case ActionMoveLocal:
					writtenLocalTargets[a.TargetPath] = true
				case ActionMoveRemote:
					writtenRemoteTargets[a.TargetPath] = true
				}
			}
			if actionStore != nil {
				if err := actionStore.UpdateSyncActionState(ctx, rec.ID, "done", ""); err != nil {
					if ctx.Err() != nil {
						res.Canceled = true
						res.Err = err
					} else {
						res.Fallback = true
						res.Err = err
					}
					break
				}
			}
			completed[rec.ID] = true
			res.Resumed++
		}
	}
	if res.Fallback && !res.Canceled && actionStore != nil {
		skipCtx := context.WithoutCancel(ctx)
		for _, rec := range records {
			if completed[rec.ID] {
				continue
			}
			_ = actionStore.UpdateSyncActionState(skipCtx, rec.ID, "skipped", "断点校验失败，已回退到重新扫描")
		}
	}
	if res.Fallback && !res.Canceled {
		return res
	}

	st.localSnapMu.RLock()
	if st.localMutated {
		res.LocalMutated = true
		res.LocalDirtyPaths = mapKeys(st.localDirtyPaths)
	}
	st.localSnapMu.RUnlock()
	st.remoteSnapMu.RLock()
	if st.remoteMutated {
		res.RemoteMutated = true
		res.RemoteDirtyPaths = mapKeys(st.remoteDirtyPaths)
	}
	st.remoteSnapMu.RUnlock()
	return res
}

func validateResumableActionForMode(mode SyncMode, actionType ActionType) error {
	switch mode {
	case ModeBidirectional:
		return nil
	case ModeDownloadOnly:
		if actionType == ActionMoveLocal {
			return nil
		}
	case ModeUploadOnly:
		if actionType == ActionMoveRemote {
			return nil
		}
	}
	return fmt.Errorf("sync mode %q forbids resuming action %q", mode, actionType)
}

func mapKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	return out
}

func remoteEntryFromProvider(rel string, e provider.RemoteEntry) RemoteEntry {
	entryType := EntryFile
	if e.IsDir {
		entryType = EntryDir
	}
	return RemoteEntry{
		RelPath:        rel,
		RawRelPath:     rawPathIfDiff(e.RelPath, rel),
		EntryType:      entryType,
		RemoteID:       e.RemoteID,
		RemoteParentID: e.ParentID,
		Size:           e.Size,
		ModTimeNs:      timeToUnixNano(e.ModTime),
		HashAlgo:       normalizeHashAlgo(e.HashAlgo),
		Hash:           e.Hash,
		ETag:           e.ETag,
	}
}

// resumeConflictKeepBoth validates the rename/upload steps already completed and
// finishes the remaining ones. Each step is idempotent when validation can prove
// the remote or local state already reflects it.
func (s *execState) resumeConflictKeepBoth(a Action, steps map[string]bool, actionID int64, started time.Time) error {
	if steps == nil {
		steps = make(map[string]bool, 3)
	}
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

	checkpoint := func() { s.checkpointAction(actionID, a, steps) }

	renamed, err := s.reconcileConflictRename(a, srcName, copyName, srcActual, copyActual, steps)
	if err != nil {
		return err
	}
	s.confirmSuppressed(srcAbs, copyAbs)
	for _, done := range []struct {
		key string
		ok  bool
	}{
		{stepConflictRenamed, renamed},
	} {
		if done.ok && !steps[done.key] {
			steps[done.key] = true
			checkpoint()
		}
	}
	if a.LocalSideEntryType == EntryDir {
		if err := s.deleteBaselineSubtree(a.RelPath); err != nil {
			return err
		}
	}

	state := &conflictRetryState{renamed: renamed}
	if a.LocalSideEntryType != EntryDir {
		uploaded, err := s.conflictCopyUploadedValid(a, steps)
		if err != nil {
			return err
		}
		if uploaded {
			state.copyUploaded = true
			if !steps[stepConflictCopyUploaded] {
				steps[stepConflictCopyUploaded] = true
				checkpoint()
			}
		} else {
			if err := s.conflictUploadCopyStep(a, state, started); err != nil {
				return err
			}
			steps[stepConflictCopyUploaded] = true
			checkpoint()
		}
	}

	if renamed {
		done, err := s.finishConflictMaterializedIfPresent(a, steps, checkpoint)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}

	if err := s.conflictMaterializeStep(a, state, started); err != nil {
		return err
	}
	steps[stepConflictOriginal] = true
	checkpoint()
	return nil
}

// reconcileConflictRename inspects the filesystem to decide whether the local
// item was already renamed to the conflict copy path; if not, it performs the
// rename after the usual version checks.
func (s *execState) reconcileConflictRename(a Action, srcName, copyName, srcActual, copyActual string, steps map[string]bool) (bool, error) {
	srcInfo, srcErr := s.localRoot.Lstat(srcName)
	dstInfo, dstErr := s.localRoot.Lstat(copyName)
	srcExists := srcErr == nil
	dstExists := dstErr == nil
	if srcErr != nil && !os.IsNotExist(srcErr) {
		return false, srcErr
	}
	if dstErr != nil && !os.IsNotExist(dstErr) {
		return false, dstErr
	}

	switch {
	case srcExists && !dstExists:
		if err := s.verifyLocalVersion(a.RelPath, false, false); err != nil {
			return false, err
		}
		if err := s.verifyLocalVersion(a.TargetPath, false, true); err != nil {
			return false, err
		}
		if err := s.localRoot.Rename(srcName, copyName); err != nil {
			if isPermissionError(err) {
				return false, fmt.Errorf("conflict rename %q -> %q（%s）: %w", a.RelPath, a.TargetPath, trimACLRemediationHint, err)
			}
			return false, fmt.Errorf("conflict rename %q -> %q: %w", a.RelPath, a.TargetPath, err)
		}
		s.ensureLocalSnapAncestors(a.TargetPath)
		s.moveLocalSnapEntry(a.RelPath, a.TargetPath, a.LocalSideEntryType == EntryDir, srcActual, copyActual)
		return true, nil
	case !srcExists && dstExists:
		if err := s.conflictCopyMatches(a, dstInfo); err != nil {
			return false, err
		}
		s.ensureLocalSnapAncestors(a.TargetPath)
		s.moveLocalSnapEntry(a.RelPath, a.TargetPath, a.LocalSideEntryType == EntryDir, srcActual, copyActual)
		return true, nil
	case srcExists && dstExists:
		// Both paths existing is valid only after the remote original was already
		// materialized back at RelPath. If the source still matches the pre-crash
		// local version, the copy is foreign and recovery must not proceed.
		expected, known, _ := s.lookupLocalSnap(a.RelPath)
		if known && MatchesLocalVersion(expected, srcInfo) {
			return false, fmt.Errorf("conflict source %q and copy %q both exist", a.RelPath, a.TargetPath)
		}
		if !known && !steps[stepConflictRenamed] {
			return false, fmt.Errorf("conflict source %q and copy %q both exist and cannot be verified", a.RelPath, a.TargetPath)
		}
		if err := s.conflictCopyMatches(a, dstInfo); err != nil {
			return false, err
		}
		s.ensureLocalSnapAncestors(a.TargetPath)
		s.moveLocalSnapEntry(a.RelPath, a.TargetPath, a.LocalSideEntryType == EntryDir, srcActual, copyActual)
		return true, nil
	default: // !srcExists && !dstExists
		return false, fmt.Errorf("conflict source %q and copy %q are both missing", a.RelPath, a.TargetPath)
	}
}

func (s *execState) conflictCopyMatches(a Action, info os.FileInfo) error {
	if expected, known, _ := s.lookupLocalSnap(a.RelPath); known && !MatchesLocalVersion(expected, info) {
		return fmt.Errorf("conflict copy %q does not match the interrupted rename", a.TargetPath)
	}
	if a.LocalSideEntryType == EntryDir {
		if !info.IsDir() {
			return fmt.Errorf("conflict copy %q is not a directory", a.TargetPath)
		}
		return nil
	}
	if !info.Mode().IsRegular() || info.Size() != a.Size {
		return fmt.Errorf("conflict copy %q does not match the interrupted upload size", a.TargetPath)
	}
	return nil
}

// finishConflictMaterializedIfPresent detects a fully materialized remote
// original (the download/mkdir leg finished but was not marked done) and commits
// its baseline. It reports false when the materialization still has to run.
func (s *execState) finishConflictMaterializedIfPresent(a Action, steps map[string]bool, checkpoint func()) (bool, error) {
	localActual := s.actualLocalTargetPath(a.RelPath)
	localName := filepath.FromSlash(localActual)
	info, err := s.localRoot.Lstat(localName)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	rem, hasRem := s.lookupRemoteSnap(a.RelPath)
	if !hasRem {
		remActual := s.actualRemotePath(a.RelPath)
		st, statErr := s.backend.Stat(provider.WithFreshMetadata(s.execCtx), remActual)
		if statErr != nil {
			if errors.Is(statErr, provider.ErrNotFound) {
				return false, fmt.Errorf("remote original %q is missing during conflict recovery", a.RelPath)
			}
			return false, statErr
		}
		rem = remoteEntryFromProvider(a.RelPath, st)
		s.setRemoteSnapEntry(rem)
	}

	if a.RemoteSideEntryType == EntryDir {
		if !info.IsDir() {
			return false, fmt.Errorf("conflict original %q is not a directory", a.RelPath)
		}
		be := s.conflictDirBaseline(a.RelPath, info, rem)
		if err := s.commitBaseline(&be, "", TransferLogEntry{
			TaskID:     s.task.ID,
			RunID:      s.run.ID,
			ActionType: string(a.Type),
			RelPath:    a.RelPath,
			TargetPath: a.TargetPath,
			DurationMs: 0,
			Status:     "ok",
			CreatedAt:  time.Now().Unix(),
		}); err != nil {
			return false, err
		}
		dev, ino := extractDevIno(info)
		s.ensureLocalSnapAncestors(a.RelPath)
		s.setLocalSnapEntry(LocalEntry{
			RelPath:    a.RelPath,
			RawRelPath: rawPathIfDiff(localActual, a.RelPath),
			EntryType:  EntryDir,
			ModTimeNs:  info.ModTime().UnixNano(),
			Dev:        dev,
			Ino:        ino,
		})
		steps[stepConflictOriginal] = true
		checkpoint()
		return true, nil
	}

	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("conflict original %q is not a regular file", a.RelPath)
	}
	matched, err := s.localMatchesRemoteContent(localActual, info, rem)
	if err != nil {
		return false, err
	}
	if !matched {
		if steps[stepConflictOriginal] {
			return false, fmt.Errorf("conflict original %q no longer matches the recorded remote version", a.RelPath)
		}
		// The local path may still hold a user edit made while the service was
		// down. Re-running the download would fail its emptiness check, so fall
		// back to a full validation scan instead.
		return false, fmt.Errorf("conflict original %q does not match the remote version", a.RelPath)
	}
	be := s.conflictFileBaseline(a.RelPath, info, rem)
	if err := s.commitBaseline(&be, "", TransferLogEntry{
		TaskID:     s.task.ID,
		RunID:      s.run.ID,
		ActionType: string(a.Type),
		RelPath:    a.RelPath,
		TargetPath: a.TargetPath,
		Bytes:      info.Size(),
		DurationMs: 0,
		Status:     "ok",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		return false, err
	}
	dev, ino := extractDevIno(info)
	s.ensureLocalSnapAncestors(a.RelPath)
	s.setLocalSnapEntry(LocalEntry{
		RelPath:    a.RelPath,
		RawRelPath: rawPathIfDiff(localActual, a.RelPath),
		EntryType:  EntryFile,
		Size:       info.Size(),
		ModTimeNs:  info.ModTime().UnixNano(),
		Dev:        dev,
		Ino:        ino,
		HashAlgo:   be.LocalHashAlgo,
		Hash:       be.LocalHash,
	})
	steps[stepConflictOriginal] = true
	checkpoint()
	return true, nil
}

func (s *execState) isTransformed() bool {
	return s.task.CryptEnabled || s.task.CompressionEnabled || s.caps.CompressionEnabled
}

func (s *execState) localMatchesRemoteContent(localActual string, info os.FileInfo, rem RemoteEntry) (bool, error) {
	transformed := s.isTransformed()
	if !transformed && rem.Size >= 0 && info.Size() != rem.Size {
		return false, nil
	}
	algo := provider.HashAlgo(normalizeHashAlgo(provider.HashAlgo(rem.HashAlgo)))
	if !transformed && rem.Hash != "" && isSupportedHashAlgo(algo) {
		sum, err := computeFileHash(s.execCtx, s.localRoot, filepath.FromSlash(localActual), algo)
		if err != nil {
			return false, err
		}
		return strings.EqualFold(sum, rem.Hash), nil
	}
	if rem.ModTimeNs != 0 {
		modWindow := ProviderCapsFromBackend(s.caps, s.task.CryptEnabled).ModTimeWindowSec
		return mtimeEqual(info.ModTime().UnixNano(), rem.ModTimeNs, modWindow), nil
	}
	return false, nil
}

func (s *execState) conflictFileBaseline(rel string, info os.FileInfo, rem RemoteEntry) BaselineEntry {
	algo, hash := "", ""
	if !s.isTransformed() && rem.Hash != "" && isSupportedHashAlgo(provider.HashAlgo(normalizeHashAlgo(provider.HashAlgo(rem.HashAlgo)))) {
		algo, hash = rem.HashAlgo, rem.Hash
	}
	dev, ino := extractDevIno(info)
	return BaselineEntry{
		RelPath:         rel,
		EntryType:       EntryFile,
		Size:            info.Size(),
		LocalModTimeNs:  info.ModTime().UnixNano(),
		LocalDev:        dev,
		LocalIno:        ino,
		LocalHashAlgo:   algo,
		LocalHash:       hash,
		RemoteID:        rem.RemoteID,
		RemoteSize:      rem.Size,
		RemoteModTimeNs: rem.ModTimeNs,
		RemoteHashAlgo:  rem.HashAlgo,
		RemoteHash:      rem.Hash,
		RemoteETag:      rem.ETag,
		SyncedAt:        time.Now().Unix(),
	}
}

func (s *execState) conflictDirBaseline(rel string, info os.FileInfo, rem RemoteEntry) BaselineEntry {
	dev, ino := extractDevIno(info)
	return BaselineEntry{
		RelPath:         rel,
		EntryType:       EntryDir,
		LocalModTimeNs:  info.ModTime().UnixNano(),
		LocalDev:        dev,
		LocalIno:        ino,
		RemoteID:        rem.RemoteID,
		RemoteModTimeNs: rem.ModTimeNs,
		RemoteETag:      rem.ETag,
		SyncedAt:        time.Now().Unix(),
	}
}

// conflictCopyUploadedValid proves that the local conflict copy was already
// uploaded and its baseline committed. It also refreshes cached remote metadata.
func (s *execState) conflictCopyUploadedValid(a Action, steps map[string]bool) (bool, error) {
	if a.LocalSideEntryType == EntryDir {
		return true, nil
	}
	if !steps[stepConflictCopyUploaded] {
		return false, nil
	}
	base, ok := s.baseline[a.TargetPath]
	if !ok {
		return false, nil
	}
	st, err := s.backend.Stat(provider.WithFreshMetadata(s.execCtx), s.actualRemotePath(a.TargetPath))
	if err != nil {
		if errors.Is(err, provider.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if s.caps.HasFileID && base.RemoteID != "" && st.RemoteID != base.RemoteID {
		return false, nil
	}
	if !s.isTransformed() && base.RemoteSize > 0 && st.Size != base.RemoteSize {
		return false, nil
	}
	s.setRemoteSnapEntry(remoteEntryFromProvider(a.TargetPath, st))
	return true, nil
}

// conflictUploadCopyStep uploads and commits the local conflict copy. The upload
// is overwrite-safe: an existing copy from an interrupted attempt is adopted into
// the snapshot so the version check accepts the overwrite.
func (s *execState) conflictUploadCopyStep(a Action, state *conflictRetryState, started time.Time) error {
	// Adopt an existing copy from an interrupted attempt into the snapshot so the
	// pre-upload version check accepts the (idempotent) overwrite.
	if st, err := s.backend.Stat(provider.WithFreshMetadata(s.execCtx), s.actualRemotePath(a.TargetPath)); err == nil {
		s.setRemoteSnapEntry(remoteEntryFromProvider(a.TargetPath, st))
	} else if !errors.Is(err, provider.ErrNotFound) {
		return err
	}
	copyBase, size, err := s.uploadFile(a.TargetPath, a.TargetPath)
	if err != nil {
		return err
	}
	state.upload = transferResult{baseline: copyBase, bytes: size, applied: true}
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
	return nil
}

// conflictMaterializeStep recreates the remote original at RelPath.
func (s *execState) conflictMaterializeStep(a Action, state *conflictRetryState, started time.Time) error {
	if a.RemoteSideEntryType == EntryDir {
		targetDirActual := s.actualLocalTargetPath(a.RelPath)
		targetDirAbs := localAbsPath(s.task.LocalPath, targetDirActual)
		targetDirName := filepath.FromSlash(targetDirActual)
		s.suppress(targetDirAbs)
		if err := mkdirAllInheritOwner(s.localRoot, targetDirName, 0o755); err != nil {
			return wrapPermissionHint("conflict mkdir local", a.RelPath, err)
		}
		if s.exec.watcher != nil {
			s.exec.watcher.WatchDir(s.task.ID, targetDirAbs)
		}
		fi, _ := s.localRoot.Stat(targetDirName)
		var mtimeNs int64
		var dev, ino uint64
		if fi != nil {
			mtimeNs = fi.ModTime().UnixNano()
			dev, ino = extractDevIno(fi)
		}
		rem, _ := s.lookupRemoteSnap(a.RelPath)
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
		s.ensureLocalSnapAncestors(a.RelPath)
		s.setLocalSnapEntry(LocalEntry{
			RelPath:    a.RelPath,
			RawRelPath: rawPathIfDiff(targetDirActual, a.RelPath),
			EntryType:  EntryDir,
			ModTimeNs:  mtimeNs,
			Dev:        dev,
			Ino:        ino,
		})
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

	if !state.download.applied {
		origBase, downloadedBytes, err := s.downloadFileAtomic(a.RelPath, true)
		if err != nil {
			return err
		}
		state.download = transferResult{baseline: origBase, bytes: downloadedBytes, applied: true}
	}
	origBase, downloadedBytes := state.download.baseline, state.download.bytes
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
	s.recordBatchCompletion("download", downloadedBytes)
	return nil
}

// resumeMoveLocal validates a local rename that may already have happened and
// finishes the baseline commit through the regular move path.
func (s *execState) resumeMoveLocal(a Action, steps map[string]bool, actionID int64, started time.Time, writtenTargets map[string]bool) error {
	srcActual := s.actualLocalPath(a.RelPath)
	dstActual := s.actualLocalTargetPath(a.TargetPath)
	srcName := filepath.FromSlash(srcActual)
	dstName := filepath.FromSlash(dstActual)

	srcInfo, srcErr := s.localRoot.Lstat(srcName)
	dstInfo, dstErr := s.localRoot.Lstat(dstName)
	srcExists := srcErr == nil
	dstExists := dstErr == nil
	if srcErr != nil && !os.IsNotExist(srcErr) {
		return srcErr
	}
	if dstErr != nil && !os.IsNotExist(dstErr) {
		return dstErr
	}

	applied := false
	switch {
	case srcExists && !dstExists:
		// Rename not performed yet.
	case !srcExists && dstExists:
		if err := s.validateMovedLocalTarget(a, dstInfo, steps); err != nil {
			return err
		}
		s.ensureLocalSnapAncestors(a.TargetPath)
		s.moveLocalSnapEntry(a.RelPath, a.TargetPath, a.EntryType == EntryDir, srcActual, dstActual)
		applied = true
	case srcExists && dstExists:
		// Case-only renames may resolve both names to the same inode.
		if !strings.EqualFold(a.RelPath, a.TargetPath) || !os.SameFile(srcInfo, dstInfo) {
			return fmt.Errorf("move source %q and target %q both exist", a.RelPath, a.TargetPath)
		}
		applied = steps[stepMoveApplied]
	default:
		return fmt.Errorf("move source %q and target %q are both missing", a.RelPath, a.TargetPath)
	}

	if applied && !steps[stepMoveApplied] {
		steps = copySteps(steps)
		steps[stepMoveApplied] = true
		s.checkpointAction(actionID, a, steps)
	}
	if a.IsTempMove && applied {
		return nil
	}
	return s.execMoveLocal(a, started, writtenTargets, &applied, actionID)
}

func (s *execState) validateMovedLocalTarget(a Action, info os.FileInfo, steps map[string]bool) error {
	expected, known, _ := s.lookupLocalSnap(a.RelPath)
	if known {
		if !MatchesLocalVersion(expected, info) {
			return fmt.Errorf("move target %q does not match the interrupted rename", a.TargetPath)
		}
	} else if !steps[stepMoveApplied] {
		return fmt.Errorf("move target %q exists but cannot be verified against the interrupted rename", a.TargetPath)
	}
	if a.EntryType == EntryDir {
		if !info.IsDir() {
			return fmt.Errorf("move target %q is not a directory", a.TargetPath)
		}
		return nil
	}
	if !info.Mode().IsRegular() || info.Size() != a.Size {
		return fmt.Errorf("move target %q does not match the interrupted move", a.TargetPath)
	}
	return nil
}

// resumeMoveRemote validates a server-side move that may already have happened
// and finishes the baseline commit through the regular move path.
func (s *execState) resumeMoveRemote(a Action, steps map[string]bool, actionID int64, started time.Time, writtenTargets map[string]bool) error {
	srcActual := s.actualRemotePath(a.RelPath)
	dstActual := s.actualRemoteTargetPath(a.TargetPath)
	_, srcErr := s.backend.Stat(provider.WithFreshMetadata(s.execCtx), srcActual)
	dstEntry, dstErr := s.backend.Stat(provider.WithFreshMetadata(s.execCtx), dstActual)
	srcNotExist := errors.Is(srcErr, provider.ErrNotFound)
	dstNotExist := errors.Is(dstErr, provider.ErrNotFound)
	if srcErr != nil && !srcNotExist {
		return srcErr
	}
	if dstErr != nil && !dstNotExist {
		return dstErr
	}

	applied := false
	switch {
	case srcErr == nil && dstNotExist:
		// Move not performed yet.
	case srcNotExist && dstErr == nil:
		if err := s.validateMovedRemoteTarget(a, dstEntry, steps); err != nil {
			return err
		}
		s.moveRemoteSnapEntry(a.RelPath, a.TargetPath, a.EntryType == EntryDir, srcActual, dstActual)
		s.setRemoteSnapEntry(remoteEntryFromProvider(a.TargetPath, dstEntry))
		applied = true
	case srcErr == nil && dstErr == nil:
		if !strings.EqualFold(a.RelPath, a.TargetPath) {
			return fmt.Errorf("remote move source %q and target %q both exist", a.RelPath, a.TargetPath)
		}
		applied = steps[stepMoveApplied]
	default:
		return fmt.Errorf("remote move source %q and target %q are both missing", a.RelPath, a.TargetPath)
	}

	if applied && !steps[stepMoveApplied] {
		steps = copySteps(steps)
		steps[stepMoveApplied] = true
		s.checkpointAction(actionID, a, steps)
	}
	if a.IsTempMove && applied {
		return nil
	}
	return s.execMoveRemote(a, started, writtenTargets, &applied, actionID)
}

func (s *execState) validateMovedRemoteTarget(a Action, info provider.RemoteEntry, steps map[string]bool) error {
	expected, known := s.lookupRemoteSnap(a.RelPath)
	if !known {
		if !steps[stepMoveApplied] {
			return fmt.Errorf("remote move target %q exists but cannot be verified against the interrupted move", a.TargetPath)
		}
		return nil
	}
	if a.EntryType == EntryDir && !info.IsDir {
		return fmt.Errorf("remote move target %q is not a directory", a.TargetPath)
	}
	if a.EntryType == EntryFile && info.IsDir {
		return fmt.Errorf("remote move target %q is not a file", a.TargetPath)
	}
	if s.caps.HasFileID && expected.RemoteID != "" && info.RemoteID != expected.RemoteID {
		return fmt.Errorf("remote move target %q does not match the interrupted move", a.TargetPath)
	}
	if !s.isTransformed() && a.EntryType == EntryFile &&
		expected.Size > 0 && info.Size != expected.Size {
		return fmt.Errorf("remote move target %q size changed after the interrupted move", a.TargetPath)
	}
	return nil
}

func copySteps(steps map[string]bool) map[string]bool {
	out := make(map[string]bool, len(steps)+1)
	for k, v := range steps {
		out[k] = v
	}
	return out
}
