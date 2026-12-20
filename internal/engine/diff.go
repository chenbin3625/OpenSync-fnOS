package engine

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
)

type sideStatus int

const (
	sideNone sideStatus = iota
	sideUnchanged
	sideCreated
	sideModified
	sideDeleted
	sideTypeChanged
)

type localInodeKey struct {
	dev uint64
	ino uint64
}

func baselinePathsNormalized(m map[string]BaselineEntry) bool {
	for k, e := range m {
		if k == "" || e.RelPath != k || !isCleanRelPath(k) {
			return false
		}
	}
	return true
}

func localPathsNormalized(m map[string]LocalEntry) bool {
	for k, e := range m {
		if k == "" || e.RelPath != k || !isCleanRelPath(k) {
			return false
		}
	}
	return true
}

func remotePathsNormalized(m map[string]RemoteEntry) bool {
	for k, e := range m {
		if k == "" || e.RelPath != k || !isCleanRelPath(k) {
			return false
		}
	}
	return true
}

// ComputeDiff runs the Three-Tree Diff algorithm across baseline, local, and
// remote snapshots and emits a deterministic, topologically ordered DiffResult.
func ComputeDiff(
	baseline map[string]BaselineEntry,
	local map[string]LocalEntry,
	remote map[string]RemoteEntry,
	opts DiffOptions,
) DiffResult {
	opts = normalizeDiffOptions(opts)
	mirror := opts.Mode.IsMirror()

	quarantined := func(p string) bool {
		return isQuarantinedRelPath(p, opts.Quarantine)
	}

	reuseSnapshots := opts.SnapshotsPreFiltered && len(opts.Quarantine) == 0
	baseMap := baseline
	if !((opts.BaselinePreFiltered && len(opts.Quarantine) == 0) || mirror) || !baselinePathsNormalized(baseline) {
		baseMap = make(map[string]BaselineEntry, len(baseline))
		for k, e := range baseline {
			p := NormalizeRelPath(e.RelPath)
			if p == "" {
				p = NormalizeRelPath(k)
			}
			if p == "" || (!mirror && (quarantined(p) || opts.Ignore.Match(p, e.EntryType == EntryDir))) {
				continue
			}
			e.RelPath = p
			baseMap[p] = e
		}
	}

	localMap := local
	if !(reuseSnapshots && localPathsNormalized(local)) {
		localMap = make(map[string]LocalEntry, len(local))
		for k, e := range local {
			p := NormalizeRelPath(e.RelPath)
			if p == "" {
				p = NormalizeRelPath(k)
			}
			if p == "" || (!mirror && (quarantined(p) || opts.Ignore.Match(p, e.EntryType == EntryDir))) {
				continue
			}
			e.RelPath = p
			localMap[p] = e
		}
	}

	remoteMap := remote
	if !(reuseSnapshots && remotePathsNormalized(remote)) {
		remoteMap = make(map[string]RemoteEntry, len(remote))
		for k, e := range remote {
			p := NormalizeRelPath(e.RelPath)
			if p == "" {
				p = NormalizeRelPath(k)
			}
			if p == "" || (!mirror && (quarantined(p) || opts.Ignore.Match(p, e.EntryType == EntryDir))) {
				continue
			}
			e.RelPath = p
			remoteMap[p] = e
		}
	}
	if mirror {
		return computeMirrorDiff(baseMap, localMap, remoteMap, opts)
	}

	allPaths := make([]string, 0, max(len(baseMap), len(localMap), len(remoteMap)))
	for p := range baseMap {
		allPaths = append(allPaths, p)
	}
	for p := range localMap {
		if _, ok := baseMap[p]; !ok {
			allPaths = append(allPaths, p)
		}
	}
	for p := range remoteMap {
		if _, ok := baseMap[p]; ok {
			continue
		}
		if _, ok := localMap[p]; ok {
			continue
		}
		allPaths = append(allPaths, p)
	}
	sort.Strings(allPaths)

	// Lazily track occupied paths across both trees only when allocating conflict/temp names.
	var occupied map[string]bool
	ensureOccupied := func() map[string]bool {
		if occupied != nil {
			return occupied
		}
		occupied = make(map[string]bool, len(localMap)+len(remoteMap))
		for p := range localMap {
			occupied[pathKey(p, opts.Caps.CaseInsensitive)] = true
		}
		for p := range remoteMap {
			occupied[pathKey(p, opts.Caps.CaseInsensitive)] = true
		}
		return occupied
	}

	// Stage 1: Independent per-side change classification.
	localStat := make(map[string]sideStatus, len(allPaths))
	remoteStat := make(map[string]sideStatus, len(allPaths))
	var localDrifted, remoteDrifted map[string]bool
	var hasTypeMismatch, hasLocalMoveSrc, hasLocalMoveDst, hasRemoteMoveSrc, hasRemoteMoveDst bool

	for _, p := range allPaths {
		base, hasBase := baseMap[p]
		loc, hasLoc := localMap[p]
		rem, hasRem := remoteMap[p]
		if hasLoc && hasRem && loc.EntryType != rem.EntryType {
			hasTypeMismatch = true
		}

		localStatus, localWasDrifted := classifyLocal(base, hasBase, loc, hasLoc, opts.Caps)
		localStat[p] = localStatus
		switch localStatus {
		case sideDeleted:
			hasLocalMoveSrc = true
		case sideCreated:
			hasLocalMoveDst = true
		case sideModified, sideTypeChanged:
			hasLocalMoveSrc = true
			hasLocalMoveDst = true
		}
		if localWasDrifted {
			if localDrifted == nil {
				localDrifted = make(map[string]bool)
			}
			localDrifted[p] = true
		}

		remoteStatus, remoteWasDrifted := classifyRemote(base, hasBase, rem, hasRem, opts.Caps)
		remoteStat[p] = remoteStatus
		switch remoteStatus {
		case sideDeleted:
			hasRemoteMoveSrc = true
		case sideCreated:
			hasRemoteMoveDst = true
		case sideModified, sideTypeChanged:
			hasRemoteMoveSrc = true
			hasRemoteMoveDst = true
		}
		if remoteWasDrifted {
			if remoteDrifted == nil {
				remoteDrifted = make(map[string]bool)
			}
			remoteDrifted[p] = true
		}
	}

	var (
		mkdirActions  []Action
		moveActions   []Action
		xferActions   []Action
		delFileActs   []Action
		rmdirActions  []Action
		conflicts     []Conflict
		baseUpdates   = make(map[string]BaselineEntry)
		baseDeletes   = make(map[string]bool)
		handled       = make(map[string]bool)
		deferredRoots = make(map[string]bool)
		swapSeq       = 0
	)
	// replaceActions hold file <-> directory replacements: removal of the losing
	// entry (Phase 35), then creation of the winner (Phases 36/37), all before
	// ordinary deletions.
	var replaceActions []Action

	isDeferred := func(p string) bool {
		if len(deferredRoots) == 0 {
			return false
		}
		if deferredRoots[p] {
			return true
		}
		return hasMatchingAncestor(p, func(anc string) bool {
			return deferredRoots[anc]
		})
	}
	var protectedDirs map[string]bool
	for _, p := range allPaths {
		if localMap[p].Skipped || remoteMap[p].Skipped {
			deferredRoots[p] = true
			if protectedDirs == nil {
				protectedDirs = make(map[string]bool)
			}
			for parent := ParentPath(p); parent != ""; parent = ParentPath(parent) {
				protectedDirs[parent] = true
			}
		}
	}

	// Stage 2: File <-> Dir type mismatch handling (shallowest-first).
	var depthPaths []string
	if hasTypeMismatch || (opts.Caps.CaseInsensitive && opts.Mode == ModeBidirectional) {
		depthPaths = make([]string, len(allPaths))
		copy(depthPaths, allPaths)
		slices.SortFunc(depthPaths, func(a, b string) int {
			if d := cmp.Compare(PathDepth(a), PathDepth(b)); d != 0 {
				return d
			}
			return cmp.Compare(a, b)
		})
	}

	if hasTypeMismatch {
		for _, p := range depthPaths {
			if isDeferred(p) {
				continue
			}
			loc, hasLoc := localMap[p]
			rem, hasRem := remoteMap[p]
			if !hasLoc || !hasRem || loc.EntryType == rem.EntryType {
				continue
			}
			keepBoth := opts.Mode == ModeBidirectional && opts.ConflictPolicy == ConflictKeepBothRenameLocal
			if protectedDirs[p] || (opts.DeletePolicy == DeleteIgnore && !keepBoth) {
				conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "skipped", "", loc, true, rem, true))
				deferredRoots[p] = true
				continue
			}
			_, hasBase := baseMap[p]

			// Determine whether one side changed type unilaterally while the other
			// side (including all descendants if it is a dir) remained untouched.
			localUntouched := hasBase && localStat[p] == sideUnchanged &&
				(loc.EntryType != EntryDir || !hasActiveDescendants(p, allPaths, localStat))
			remoteUntouched := hasBase && remoteStat[p] == sideUnchanged &&
				(rem.EntryType != EntryDir || !hasActiveDescendants(p, allPaths, remoteStat))

			canReplaceRemote := remoteUntouched && opts.DeletePolicy != DeleteIgnore
			canReplaceLocal := localUntouched && opts.DeletePolicy != DeleteIgnore

			// A type replacement vacates p on the losing side and then recreates the
			// winner's entry (and its whole subtree) there in the same run. The
			// subtree stays deferred so later stages do not plan it a second time.
			replaceRemote := func() {
				var removes []Action
				if rem.EntryType == EntryFile {
					removes = append(removes, Action{
						Type:      ActionDeleteRemote,
						RelPath:   p,
						EntryType: EntryFile,
						Size:      rem.Size,
					})
				} else {
					deleteRemoteSubtree(p, allPaths, remoteMap, &removes, &removes)
				}
				replaceActions = appendReplacement(replaceActions, removes, p, allPaths, localMap, nil)
				deferredRoots[p] = true
				handled[p] = true
			}
			replaceLocal := func() {
				var removes []Action
				if loc.EntryType == EntryFile {
					removes = append(removes, localFileDeleteAction(p, loc.Size, opts.DeletePolicy))
				} else {
					deleteLocalSubtree(p, allPaths, localMap, opts.DeletePolicy, &removes, &removes)
				}
				replaceActions = appendReplacement(replaceActions, removes, p, allPaths, nil, remoteMap)
				deferredRoots[p] = true
				handled[p] = true
			}

			// Case 2a: Unilateral local type change.
			if canReplaceRemote && !localUntouched {
				switch opts.Mode {
				case ModeBidirectional, ModeUploadOnly:
					replaceRemote()
					continue
				case ModeDownloadOnly:
					if opts.ConflictPolicy == ConflictRemoteWins {
						conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "remote_wins", "", loc, true, rem, true))
						replaceLocal()
					} else {
						conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "skipped", "", loc, true, rem, true))
						deferredRoots[p] = true
						handled[p] = true
					}
					continue
				}
			}

			// Case 2b: Unilateral remote type change.
			if canReplaceLocal && !remoteUntouched {
				switch opts.Mode {
				case ModeBidirectional, ModeDownloadOnly:
					replaceLocal()
					continue
				case ModeUploadOnly:
					if opts.ConflictPolicy == ConflictLocalWins {
						conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "local_wins", "", loc, true, rem, true))
						replaceRemote()
					} else {
						conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "skipped", "", loc, true, rem, true))
						deferredRoots[p] = true
						handled[p] = true
					}
					continue
				}
			}

			// Case 2c: True type mismatch conflict.
			switch opts.Mode {
			case ModeUploadOnly:
				if opts.ConflictPolicy == ConflictLocalWins {
					conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "local_wins", "", loc, true, rem, true))
					replaceRemote()
				} else {
					conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "skipped", "", loc, true, rem, true))
					deferredRoots[p] = true
					handled[p] = true
				}
			case ModeDownloadOnly:
				if opts.ConflictPolicy == ConflictRemoteWins {
					conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "remote_wins", "", loc, true, rem, true))
					replaceLocal()
				} else {
					conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "skipped", "", loc, true, rem, true))
					deferredRoots[p] = true
					handled[p] = true
				}
			default: // ModeBidirectional
				switch opts.ConflictPolicy {
				case ConflictLocalWins:
					conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "local_wins", "", loc, true, rem, true))
					replaceRemote()
				case ConflictRemoteWins:
					conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "remote_wins", "", loc, true, rem, true))
					replaceLocal()
				case ConflictSkip:
					conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "skipped", "", loc, true, rem, true))
					deferredRoots[p] = true
					handled[p] = true
				default: // ConflictKeepBothRenameLocal
					copyPath := allocateConflictCopyPath(p, loc.EntryType == EntryDir, opts.Now, ensureOccupied(), opts.Caps.CaseInsensitive)
					conflicts = append(conflicts, makeConflict(p, ConflictTypeTypeMismatch, "keep_both_rename_local", copyPath, loc, true, rem, true))
					xferActions = append(xferActions, Action{
						Phase:               PhaseTransfer,
						Type:                ActionConflictKeepBoth,
						RelPath:             p,
						TargetPath:          copyPath,
						EntryType:           loc.EntryType,
						Size:                loc.Size,
						LocalSideEntryType:  loc.EntryType,
						RemoteSideEntryType: rem.EntryType,
						RemoteSize:          rem.Size,
					})
					deferredRoots[p] = true
					handled[p] = true
				}
			}
		}
	}

	// Stage 3: Two-phase Move/Rename coalescing (files).
	keepUploadPaths := opts.Mode == ModeUploadOnly && opts.DeletePolicy == DeleteIgnore
	var candLocalMove, candRemoteMove map[string]string
	if !keepUploadPaths {
		if hasLocalMoveSrc && hasLocalMoveDst {
			candLocalMove = detectLocalFileMoves(allPaths, baseMap, localMap, handled, isDeferred, opts.Caps)
		}
		if hasRemoteMoveSrc && hasRemoteMoveDst {
			candRemoteMove = detectRemoteFileMoves(allPaths, baseMap, remoteMap, handled, isDeferred, opts.Caps)
		}
	}

	// 3a: Handle paths moved on BOTH sides simultaneously (R(A->B) vs R(A->C)).
	var bothMovedSrcs []string
	if len(candLocalMove) > 0 && len(candRemoteMove) > 0 {
		for src := range candLocalMove {
			if _, ok := candRemoteMove[src]; ok {
				bothMovedSrcs = append(bothMovedSrcs, src)
			}
		}
		sort.Strings(bothMovedSrcs)
	}
	var remByKey map[string]string
	getRemByKey := func() map[string]string {
		if remByKey == nil {
			remByKey = make(map[string]string, len(remoteMap))
			for p := range remoteMap {
				remByKey[pathKey(p, opts.Caps.CaseInsensitive)] = p
			}
		}
		return remByKey
	}
	for _, src := range bothMovedSrcs {
		dstL := candLocalMove[src]
		dstR := candRemoteMove[src]
		delete(candLocalMove, src)
		delete(candRemoteMove, src)

		_, baseDstL := baseMap[dstL]
		_, baseDstR := baseMap[dstR]
		if dstL == dstR && !baseDstL {
			// Both sides renamed src -> dstL identically: converge baseline with 0 actions.
			handled[src] = true
			handled[dstL] = true
			baseDeletes[src] = true
			baseUpdates[dstL] = mergeBaseline(dstL, baseMap[src], true, localMap[dstL], remoteMap[dstL], opts.Now)
			continue
		}

		// Both sides moved src to DIFFERENT destinations (R(A->B) vs R(A->C)).
		if !baseDstL && !baseDstR && opts.Mode == ModeBidirectional {
			locDst := localMap[dstL]
			remDst := remoteMap[dstR]
			switch opts.ConflictPolicy {
			case ConflictSkip:
				conflicts = append(conflicts, makeConflict(src, ConflictTypeMoveMove, "skipped", dstL, locDst, true, remDst, true))
				handled[src] = true
				handled[dstL] = true
				handled[dstR] = true
			case ConflictLocalWins:
				conflicts = append(conflicts, makeConflict(src, ConflictTypeMoveMove, "local_wins", dstL, locDst, true, remDst, true))
				// Remote should follow local (dstR -> dstL); delete old src baseline.
				_, existsOnRemote := getRemByKey()[pathKey(dstL, opts.Caps.CaseInsensitive)]
				if opts.Caps.SupportsServerMove && !existsOnRemote {
					moveActions = append(moveActions, Action{
						Phase:      PhaseMove,
						Type:       ActionMoveRemote,
						RelPath:    dstR,
						TargetPath: dstL,
						EntryType:  EntryFile,
						Size:       locDst.Size,
					})
				} else {
					xferActions = append(xferActions, Action{
						Phase:     PhaseTransfer,
						Type:      ActionUpload,
						RelPath:   dstL,
						EntryType: EntryFile,
						Size:      locDst.Size,
					})
					if opts.DeletePolicy != DeleteIgnore {
						delFileActs = append(delFileActs, Action{
							Phase:     PhaseDeleteFile,
							Type:      ActionDeleteRemote,
							RelPath:   dstR,
							EntryType: EntryFile,
							Size:      remDst.Size,
						})
					}
				}
				baseDeletes[src] = true
				handled[src] = true
				handled[dstL] = true
				handled[dstR] = true
			case ConflictRemoteWins:
				conflicts = append(conflicts, makeConflict(src, ConflictTypeMoveMove, "remote_wins", dstR, locDst, true, remDst, true))
				if _, locExists := localMap[dstR]; !locExists {
					moveActions = append(moveActions, Action{
						Phase:      PhaseMove,
						Type:       ActionMoveLocal,
						RelPath:    dstL,
						TargetPath: dstR,
						EntryType:  EntryFile,
						Size:       remDst.Size,
					})
				} else {
					xferActions = append(xferActions, Action{
						Phase:     PhaseTransfer,
						Type:      ActionDownload,
						RelPath:   dstR,
						EntryType: EntryFile,
						Size:      remDst.Size,
					})
					if opts.DeletePolicy != DeleteIgnore {
						delFileActs = append(delFileActs, localFileDeleteAction(dstL, locDst.Size, opts.DeletePolicy))
					}
				}
				baseDeletes[src] = true
				handled[src] = true
				handled[dstL] = true
				handled[dstR] = true
			default: // ConflictKeepBothRenameLocal: keep BOTH dstL and dstR!
				conflicts = append(conflicts, makeConflict(src, ConflictTypeMoveMove, "keep_both_rename_local", dstL, locDst, true, remDst, true))
				// Let src (D vs D -> baseline delete), dstL (C vs U -> upload),
				// and dstR (U vs C -> download) flow through standard Stage 5!
			}
		}
	}

	// 3b: Mode gating for moves.
	if opts.Mode == ModeDownloadOnly || !opts.Caps.SupportsServerMove {
		clear(candLocalMove)
	}
	if opts.Mode == ModeUploadOnly {
		clear(candRemoteMove)
	}

	// 3c: Worklist pruning of local & remote move candidates so every move
	// only targets a free slot (or a slot vacated by another move in the batch)
	// and never clobbers a concurrently modified source or destination.
	if len(candLocalMove) > 0 {
		pruneLocalMoves(candLocalMove, remoteMap, remoteStat, opts.Caps.CaseInsensitive, getRemByKey())
	}
	if len(candRemoteMove) > 0 {
		pruneRemoteMoves(candRemoteMove, localMap, localStat)
	}

	// Ensure no path is simultaneously involved in both a local move and a remote move.
	pruneCrossSideMoveCollisions(candLocalMove, candRemoteMove, remoteMap, remoteStat, localMap, localStat, opts.Caps.CaseInsensitive, remByKey)

	// 3d: Emit topologically ordered Phase 20 moves (reverse chains + swap cycle breaking + case-only 2-step).
	if len(candRemoteMove) > 0 {
		acts := emitOrderedMoves(candRemoteMove, ActionMoveLocal, false, opts.Now, ensureOccupied, &swapSeq, func(src string) int64 {
			if e, ok := localMap[src]; ok {
				return e.Size
			}
			return baseMap[src].Size
		})
		moveActions = append(moveActions, acts...)
		for src, dst := range candRemoteMove {
			handled[src] = true
			handled[dst] = true
		}
	}
	if len(candLocalMove) > 0 {
		acts := emitOrderedMoves(candLocalMove, ActionMoveRemote, opts.Caps.CaseInsensitive, opts.Now, ensureOccupied, &swapSeq, func(src string) int64 {
			if e, ok := localMap[src]; ok {
				return e.Size
			}
			return baseMap[src].Size
		})
		moveActions = append(moveActions, acts...)
		for src, dst := range candLocalMove {
			handled[src] = true
			handled[dst] = true
		}
	}

	// 3e: Case-only empty directory rename on CaseInsensitive remote (DirA -> dira).
	if opts.Caps.CaseInsensitive && opts.Caps.SupportsServerMove && opts.Mode != ModeDownloadOnly && !keepUploadPaths && hasLocalMoveSrc && hasLocalMoveDst {
		emitCaseOnlyEmptyDirMoves(allPaths, baseMap, localMap, remoteMap, localStat, remoteStat, handled, isDeferred, opts.Now, ensureOccupied, &swapSeq, &moveActions)
	}

	// Stage 4: Cross-side case-insensitive collision guard (e.g. local "archive" vs live remote "Archive").
	if opts.Caps.CaseInsensitive && opts.Mode == ModeBidirectional {
		resolveCaseCollisions(allPaths, depthPaths, baseMap, localMap, remoteMap, localStat, remoteStat, handled, isDeferred, ensureOccupied, opts, &swapSeq, &moveActions, &xferActions, &delFileActs, &conflicts, baseDeletes, deferredRoots)
	}

	// Stage 5: Full 3x3 Decision Matrix for all remaining paths.
	for _, p := range allPaths {
		if handled[p] || isDeferred(p) {
			continue
		}
		base, hasBase := baseMap[p]
		loc, hasLoc := localMap[p]
		rem, hasRem := remoteMap[p]
		ls := localStat[p]
		rs := remoteStat[p]

		// Normalize sideTypeChanged (when the other side is deleted/absent) to sideModified.
		if ls == sideTypeChanged {
			ls = sideModified
		}
		if rs == sideTypeChanged {
			rs = sideModified
		}

		// Both absent (should not occur unless filtered).
		if ls == sideNone && rs == sideNone {
			continue
		}

		// Both deleted: converge by cleaning baseline.
		if ls == sideDeleted && rs == sideDeleted {
			baseDeletes[p] = true
			continue
		}

		// Both unchanged: skip transfer; emit baseline update if metadata drifted (e.g., Level 1 mtime).
		if ls == sideUnchanged && rs == sideUnchanged {
			if localDrifted[p] || remoteDrifted[p] {
				baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			}
			continue
		}

		switch opts.Mode {
		case ModeUploadOnly:
			applyUploadOnly(p, base, hasBase, loc, hasLoc, rem, hasRem, ls, rs, opts, &mkdirActions, &xferActions, &delFileActs, &rmdirActions, &conflicts, baseUpdates)
		case ModeDownloadOnly:
			applyDownloadOnly(p, base, hasBase, loc, hasLoc, rem, hasRem, ls, rs, opts, &mkdirActions, &xferActions, &delFileActs, &rmdirActions, &conflicts, baseUpdates)
		default: // ModeBidirectional
			applyBidirectional(p, base, hasBase, loc, hasLoc, rem, hasRem, ls, rs, opts, ensureOccupied, &mkdirActions, &xferActions, &delFileActs, &rmdirActions, &conflicts, baseUpdates)
		}
	}

	// Stage 6: Ancestor directory preservation & empty-only rmdir safety.
	mkdirActions, rmdirActions = reconcileDirectories(
		localMap, remoteMap,
		mkdirActions, moveActions, xferActions, delFileActs, rmdirActions,
		isDeferred,
	)

	// Stage 6b: Defer any Phase 10 mkdir (and its Phase 30 child transfers) or
	// Phase 30 upload/download whose path (or ancestor) is still occupied on the
	// target side until a later phase in this pass vacates it (Phase 20 move source
	// or Phase 40/50 delete, exact or case-folded on case-insensitive remotes).
	mkdirActions, xferActions = deferBlockedCreates(mkdirActions, moveActions, xferActions, delFileActs, rmdirActions, opts.Caps.CaseInsensitive)

	// Stage 7: Strict 5-phase topological sort (deterministic).
	slices.SortFunc(mkdirActions, func(a, b Action) int {
		if d := cmp.Compare(PathDepth(a.RelPath), PathDepth(b.RelPath)); d != 0 {
			return d // shallowest-first
		}
		if d := cmp.Compare(a.RelPath, b.RelPath); d != 0 {
			return d
		}
		return cmp.Compare(a.Type, b.Type)
	})
	// Phase 20 (moveActions) preserves exact dependency order from emitOrderedMoves!
	slices.SortFunc(xferActions, func(a, b Action) int {
		if d := cmp.Compare(a.RelPath, b.RelPath); d != 0 {
			return d
		}
		return cmp.Compare(a.Type, b.Type)
	})
	slices.SortFunc(delFileActs, func(a, b Action) int {
		if d := cmp.Compare(a.RelPath, b.RelPath); d != 0 {
			return d
		}
		return cmp.Compare(a.Type, b.Type)
	})
	// Phase 50 (rmdirActions) is already sorted deepest-first by reconcileDirectories.

	sortReplacementActions(replaceActions)

	actions := make([]Action, 0, len(mkdirActions)+len(moveActions)+len(xferActions)+len(replaceActions)+len(delFileActs)+len(rmdirActions))
	actions = append(actions, mkdirActions...)
	actions = append(actions, moveActions...)
	actions = append(actions, xferActions...)
	actions = append(actions, replaceActions...)
	actions = append(actions, delFileActs...)
	actions = append(actions, rmdirActions...)

	slices.SortFunc(conflicts, func(a, b Conflict) int {
		if d := cmp.Compare(a.RelPath, b.RelPath); d != 0 {
			return d
		}
		return cmp.Compare(a.ConflictType, b.ConflictType)
	})

	var baseUpdateList []BaselineEntry
	if len(baseUpdates) > 0 {
		baseUpdateList = make([]BaselineEntry, 0, len(baseUpdates))
		for _, u := range baseUpdates {
			baseUpdateList = append(baseUpdateList, u)
		}
		slices.SortFunc(baseUpdateList, func(a, b BaselineEntry) int {
			return cmp.Compare(a.RelPath, b.RelPath)
		})
	}
	var baseDeleteList []string
	if len(baseDeletes) > 0 {
		baseDeleteList = make([]string, 0, len(baseDeletes))
		for p := range baseDeletes {
			baseDeleteList = append(baseDeleteList, p)
		}
		sort.Strings(baseDeleteList)
	}

	// Stage 8: Mass Delete Guard (Circuit Breaker).
	res := DiffResult{
		Actions:         actions,
		Conflicts:       conflicts,
		BaselineUpdates: baseUpdateList,
		BaselineDeletes: baseDeleteList,
	}
	guardDeletes := delFileActs
	copiedGuard := false
	for _, a := range replaceActions {
		if a.Phase == PhaseMirrorRemove && a.EntryType == EntryFile {
			if !copiedGuard {
				guardDeletes = make([]Action, len(delFileActs), len(delFileActs)+len(replaceActions))
				copy(guardDeletes, delFileActs)
				copiedGuard = true
			}
			guardDeletes = append(guardDeletes, a)
		}
	}
	checkDeleteGuards(&res, baseMap, guardDeletes, opts)
	if res.BaselineFileCount == 0 && !opts.BypassMassDeleteGuard {
		checkInitialDeleteGuards(&res, localMap, remoteMap, guardDeletes, opts)
	}
	return res
}

// appendReplacement appends the removal of the losing entry at root (removes)
// followed by the creation of the winning side's subtree at root. Exactly one
// of winnerLocal (the remote side is replaced) or winnerRemote (the local side
// is replaced) is non-nil. The executor only creates the winner once every
// removal under root has succeeded.
func appendReplacement(
	out, removes []Action,
	root string,
	allPaths []string,
	winnerLocal map[string]LocalEntry,
	winnerRemote map[string]RemoteEntry,
) []Action {
	for _, a := range removes {
		a.Phase = PhaseMirrorRemove
		out = append(out, a)
	}
	create := func(p string) {
		var (
			entryType EntryType
			size      int64
			ok        bool
		)
		if winnerLocal != nil {
			var e LocalEntry
			e, ok = winnerLocal[p]
			entryType, size = e.EntryType, e.Size
		} else {
			var e RemoteEntry
			e, ok = winnerRemote[p]
			entryType, size = e.EntryType, e.Size
		}
		if !ok {
			return
		}
		a := Action{RelPath: p, EntryType: entryType}
		switch {
		case entryType == EntryDir && winnerLocal != nil:
			a.Phase, a.Type = PhaseMirrorMkdir, ActionMkdirRemote
		case entryType == EntryDir:
			a.Phase, a.Type = PhaseMirrorMkdir, ActionMkdirLocal
		case winnerLocal != nil:
			a.Phase, a.Type, a.Size = PhaseMirrorTransfer, ActionUpload, size
		default:
			a.Phase, a.Type, a.Size = PhaseMirrorTransfer, ActionDownload, size
		}
		out = append(out, a)
	}
	create(root)
	prefix := root + "/"
	for i := sort.SearchStrings(allPaths, prefix); i < len(allPaths) && strings.HasPrefix(allPaths[i], prefix); i++ {
		create(allPaths[i])
	}
	return out
}

// sortReplacementActions orders replacement actions by phase: removals
// deepest-first, directory creations shallowest-first, then transfers.
func sortReplacementActions(actions []Action) {
	sort.Slice(actions, func(i, j int) bool {
		left, right := actions[i], actions[j]
		if left.Phase != right.Phase {
			return left.Phase < right.Phase
		}
		if dl, dr := PathDepth(left.RelPath), PathDepth(right.RelPath); dl != dr {
			switch left.Phase {
			case PhaseMirrorRemove:
				return dl > dr
			case PhaseMirrorMkdir:
				return dl < dr
			}
		}
		if left.RelPath != right.RelPath {
			return left.RelPath < right.RelPath
		}
		return left.Type < right.Type
	})
}

func checkDeleteGuards(res *DiffResult, baseMap map[string]BaselineEntry, delFileActs []Action, opts DiffOptions) {
	for _, e := range baseMap {
		if e.EntryType == EntryFile {
			res.BaselineFileCount++
		}
	}
	for _, a := range delFileActs {
		if a.EntryType != EntryFile {
			continue
		}
		switch a.Type {
		case ActionDeleteLocal, ActionTrashLocal:
			res.LocalDeleteCount++
		case ActionDeleteRemote:
			res.RemoteDeleteCount++
		}
	}

	if !opts.DisableDeleteGuards && !opts.BypassMassDeleteGuard && res.BaselineFileCount > 0 {
		localRatio := float64(res.LocalDeleteCount) / float64(res.BaselineFileCount)
		remoteRatio := float64(res.RemoteDeleteCount) / float64(res.BaselineFileCount)
		localTrip := res.LocalDeleteCount >= opts.MassDeleteMinCount && localRatio >= opts.MassDeleteThreshold
		remoteTrip := res.RemoteDeleteCount >= opts.MassDeleteMinCount && remoteRatio >= opts.MassDeleteThreshold
		if localTrip && remoteTrip {
			res.CircuitOpen = true
			res.CircuitReason = fmt.Sprintf(
				"mass delete guard tripped on both local (%d/%d, %.1f%%) and remote (%d/%d, %.1f%%)",
				res.LocalDeleteCount, res.BaselineFileCount, localRatio*100,
				res.RemoteDeleteCount, res.BaselineFileCount, remoteRatio*100,
			)
		} else if localTrip {
			res.CircuitOpen = true
			res.CircuitReason = fmt.Sprintf(
				"mass delete guard tripped on local: %d/%d files (%.1f%% >= %.1f%%)",
				res.LocalDeleteCount, res.BaselineFileCount, localRatio*100, opts.MassDeleteThreshold*100,
			)
		} else if remoteTrip {
			res.CircuitOpen = true
			res.CircuitReason = fmt.Sprintf(
				"mass delete guard tripped on remote: %d/%d files (%.1f%% >= %.1f%%)",
				res.RemoteDeleteCount, res.BaselineFileCount, remoteRatio*100, opts.MassDeleteThreshold*100,
			)
		}
		if !res.CircuitOpen {
			if dir, side, n, ok := wholeDirDeleteTrip(baseMap, delFileActs, opts.DirDeleteMinCount); ok {
				res.CircuitOpen = true
				res.CircuitReason = fmt.Sprintf(
					"整目录删除保护：本次将删除%s目录 %q 下全部 %d 个文件（阈值 %d）",
					side, dir, n, opts.DirDeleteMinCount,
				)
			}
		}
	}

}

// checkInitialDeleteGuards checks each target against its observed file set
// until the task has a file baseline. The result retains the actual baseline count.
func checkInitialDeleteGuards(
	res *DiffResult,
	local map[string]LocalEntry,
	remote map[string]RemoteEntry,
	deletes []Action,
	opts DiffOptions,
) {
	minDeletes := min(opts.MassDeleteMinCount, opts.DirDeleteMinCount)
	for _, localSide := range []bool{true, false} {
		deleteCount := res.RemoteDeleteCount
		if localSide {
			deleteCount = res.LocalDeleteCount
		}
		if deleteCount < minDeletes {
			continue
		}

		files := make(map[string]BaselineEntry)
		if localSide {
			for p, entry := range local {
				if entry.EntryType == EntryFile && !entry.Skipped {
					files[p] = BaselineEntry{EntryType: EntryFile}
				}
			}
		} else {
			for p, entry := range remote {
				if entry.EntryType == EntryFile && !entry.Skipped {
					files[p] = BaselineEntry{EntryType: EntryFile}
				}
			}
		}
		targetDeletes := make([]Action, 0, deleteCount)
		for _, action := range deletes {
			if (localSide && (action.Type == ActionDeleteLocal || action.Type == ActionTrashLocal)) ||
				(!localSide && action.Type == ActionDeleteRemote) {
				targetDeletes = append(targetDeletes, action)
			}
		}
		var targetResult DiffResult
		checkDeleteGuards(&targetResult, files, targetDeletes, opts)
		if targetResult.CircuitOpen {
			res.CircuitOpen = true
			res.CircuitReason = targetResult.CircuitReason
			return
		}
	}
}

// wholeDirDeleteTrip reports the shallowest non-root directory whose baseline
// files (counted recursively) would all be deleted on one side by this run,
// provided it holds at least minCount files. Ties break by path order so the
// reason is deterministic.
func wholeDirDeleteTrip(baseMap map[string]BaselineEntry, delFileActs []Action, minCount int) (dir, side string, count int, ok bool) {
	if len(delFileActs) < minCount {
		return "", "", 0, false
	}
	baseCount := make(map[string]int)
	for p, e := range baseMap {
		if e.EntryType != EntryFile {
			continue
		}
		for d := ParentPath(p); d != ""; d = ParentPath(d) {
			baseCount[d]++
		}
	}
	if len(baseCount) == 0 {
		return "", "", 0, false
	}
	localDel := make(map[string]int)
	remoteDel := make(map[string]int)
	for _, a := range delFileActs {
		if a.EntryType != EntryFile {
			continue
		}
		if e, has := baseMap[a.RelPath]; !has || e.EntryType != EntryFile {
			continue
		}
		var counts map[string]int
		switch a.Type {
		case ActionDeleteLocal, ActionTrashLocal:
			counts = localDel
		case ActionDeleteRemote:
			counts = remoteDel
		default:
			continue
		}
		for d := ParentPath(a.RelPath); d != ""; d = ParentPath(d) {
			counts[d]++
		}
	}
	better := func(d string) bool {
		if !ok {
			return true
		}
		if PathDepth(d) != PathDepth(dir) {
			return PathDepth(d) < PathDepth(dir)
		}
		return d < dir
	}
	for d, total := range baseCount {
		if total < minCount || !better(d) {
			continue
		}
		if localDel[d] == total {
			dir, side, count, ok = d, "本地", total, true
		} else if remoteDel[d] == total {
			dir, side, count, ok = d, "远端", total, true
		}
	}
	return dir, side, count, ok
}

func normalizeDiffOptions(opts DiffOptions) DiffOptions {
	if opts.Mode == "" {
		opts.Mode = ModeBidirectional
	}
	if opts.ConflictPolicy == "" {
		opts.ConflictPolicy = ConflictKeepBothRenameLocal
	}
	if opts.DeletePolicy == "" {
		opts.DeletePolicy = DeletePropagate
	}
	if opts.MassDeleteMinCount <= 0 {
		opts.MassDeleteMinCount = 50
	}
	if opts.MassDeleteThreshold <= 0 {
		opts.MassDeleteThreshold = 0.5
	}
	if opts.DirDeleteMinCount <= 0 {
		opts.DirDeleteMinCount = 10
	}
	if opts.Ignore == nil {
		opts.Ignore = NewIgnoreMatcher(DefaultIgnoreRules())
	}
	if opts.DisableDeleteGuards {
		opts.BypassMassDeleteGuard = true
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now().UTC()
	}
	return opts
}

// --- Stage 1 Helpers: Independent Change Classification ---

func classifyLocal(base BaselineEntry, hasBase bool, loc LocalEntry, hasLoc bool, caps ProviderCaps) (sideStatus, bool) {
	if !hasBase && !hasLoc {
		return sideNone, false
	}
	if !hasBase && hasLoc {
		return sideCreated, false
	}
	if hasBase && !hasLoc {
		return sideDeleted, false
	}
	if base.EntryType != loc.EntryType {
		return sideTypeChanged, false
	}
	if loc.EntryType == EntryDir {
		return sideUnchanged, false
	}
	return classifyLocalFile(loc, base, caps)
}

func classifyLocalFile(loc LocalEntry, base BaselineEntry, _ ProviderCaps) (sideStatus, bool) {
	if loc.Size != base.Size {
		return sideModified, false
	}
	changedIdentity := loc.Ino != 0 && base.LocalIno != 0 && (loc.Dev != base.LocalDev || loc.Ino != base.LocalIno)
	if loc.Hash != "" && base.LocalHash != "" && hashAlgoCompatible(loc.HashAlgo, base.LocalHashAlgo) {
		if !strings.EqualFold(loc.Hash, base.LocalHash) {
			return sideModified, false
		}
		return sideUnchanged, loc.ModTimeNs != base.LocalModTimeNs || changedIdentity
	}
	if loc.ModTimeNs == base.LocalModTimeNs && !changedIdentity {
		return sideUnchanged, false
	}
	return sideModified, false
}

func classifyRemote(base BaselineEntry, hasBase bool, rem RemoteEntry, hasRem bool, caps ProviderCaps) (sideStatus, bool) {
	if !hasBase && !hasRem {
		return sideNone, false
	}
	if !hasBase && hasRem {
		return sideCreated, false
	}
	if hasBase && !hasRem {
		return sideDeleted, false
	}
	if base.EntryType != rem.EntryType {
		return sideTypeChanged, false
	}
	if rem.EntryType == EntryDir {
		return sideUnchanged, false
	}
	return classifyRemoteFile(rem, base, caps)
}

func classifyRemoteFile(rem RemoteEntry, base BaselineEntry, caps ProviderCaps) (sideStatus, bool) {
	expSize := base.RemoteSize
	expMod := base.RemoteModTimeNs
	expHash := base.RemoteHash
	expAlgo := base.RemoteHashAlgo

	// Under client-side crypt/compression, NEVER cross-read local plaintext
	// fields (Size, LocalModTimeNs, LocalHash) to evaluate the remote side.
	if !caps.CryptEnabled && !caps.CompressionEnabled {
		if expSize == 0 && base.Size > 0 && base.RemoteModTimeNs == 0 && base.RemoteETag == "" && base.RemoteHash == "" {
			expSize = base.Size
		}
		if expMod == 0 && base.LocalModTimeNs != 0 {
			expMod = base.LocalModTimeNs
		}
		if !caps.RemoteHashUnreliable && expHash == "" && base.LocalHash != "" {
			expHash = base.LocalHash
			expAlgo = base.LocalHashAlgo
		}
	}

	if rem.Size != expSize {
		return sideModified, false
	}

	// Level 1: hash-aware comparison when both hashes are available.
	if rem.Hash != "" && expHash != "" && hashAlgoCompatible(rem.HashAlgo, expAlgo) {
		if !strings.EqualFold(rem.Hash, expHash) {
			return sideModified, false
		}
		drifted := !mtimeEqual(rem.ModTimeNs, expMod, caps.ModTimeWindowSec) ||
			(rem.ETag != "" && base.RemoteETag != "" && rem.ETag != base.RemoteETag) ||
			(caps.HasFileID && rem.RemoteID != "" && base.RemoteID != "" && rem.RemoteID != base.RemoteID)
		return sideUnchanged, drifted
	}

	// Without hashes, check FileID and ETag changes before Level 0 mtime fast-skip.
	if caps.HasFileID && rem.RemoteID != "" && base.RemoteID != "" && rem.RemoteID != base.RemoteID {
		return sideModified, false
	}
	if rem.ETag != "" && base.RemoteETag != "" {
		if rem.ETag != base.RemoteETag {
			return sideModified, false
		}
		drifted := !mtimeEqual(rem.ModTimeNs, expMod, caps.ModTimeWindowSec)
		return sideUnchanged, drifted
	}

	if mtimeEqual(rem.ModTimeNs, expMod, caps.ModTimeWindowSec) {
		return sideUnchanged, false
	}
	return sideModified, false
}

func sameFileContent(loc LocalEntry, rem RemoteEntry, caps ProviderCaps) bool {
	// Under client-side encryption/compression, plaintext size/hash and remote
	// representation size/hash live in different spaces and MUST NEVER be
	// cross-compared.
	if caps.CryptEnabled || caps.CompressionEnabled {
		return false
	}
	if loc.EntryType != EntryFile || rem.EntryType != EntryFile {
		return false
	}
	if loc.Size != rem.Size {
		return false
	}
	if loc.Size == 0 && rem.Size == 0 {
		return true
	}
	if loc.Hash != "" && rem.Hash != "" && hashAlgoCompatible(loc.HashAlgo, rem.HashAlgo) {
		return strings.EqualFold(loc.Hash, rem.Hash)
	}
	return false
}

// sameFileBySizeAndModTime is a fallback equivalence check for initial
// create-vs-create convergence on non-encrypted backends that do not expose
// content hashes (such as standard WebDAV, SMB, or hashless SFTP). When either
// side carries a content hash, callers rely strictly on sameFileContent.
func sameFileBySizeAndModTime(loc LocalEntry, rem RemoteEntry, caps ProviderCaps, strict bool) bool {
	if strict {
		return false
	}
	if caps.CryptEnabled || caps.CompressionEnabled {
		return false
	}
	if loc.EntryType != EntryFile || rem.EntryType != EntryFile {
		return false
	}
	if loc.Hash != "" || rem.Hash != "" {
		return false
	}
	if loc.Size != rem.Size {
		return false
	}
	if loc.ModTimeNs <= 0 || rem.ModTimeNs <= 0 {
		return false
	}
	return mtimeEqual(loc.ModTimeNs, rem.ModTimeNs, caps.ModTimeWindowSec)
}

func mtimeEqual(aNs, bNs, windowSec int64) bool {
	if aNs == bNs {
		return true
	}
	if windowSec <= 0 {
		return false
	}
	var diff int64
	if aNs > bNs {
		diff = aNs - bNs
	} else {
		diff = bNs - aNs
	}
	return diff <= windowSec*int64(time.Second)
}

func hashAlgoCompatible(a, b string) bool {
	if a == "" || b == "" {
		return true
	}
	return strings.EqualFold(a, b)
}

// --- Stage 2 Helpers: Type Mismatch ---

func hasActiveDescendants(dir string, sortedPaths []string, stat map[string]sideStatus) bool {
	prefix := dir + "/"
	for i := sort.SearchStrings(sortedPaths, prefix); i < len(sortedPaths) && strings.HasPrefix(sortedPaths[i], prefix); i++ {
		switch stat[sortedPaths[i]] {
		case sideCreated, sideModified, sideTypeChanged:
			return true
		}
	}
	return false
}

func deleteRemoteSubtree(dir string, allPaths []string, remoteMap map[string]RemoteEntry, delFileActs, rmdirActions *[]Action) {
	add := func(p string) {
		rem, ok := remoteMap[p]
		if !ok {
			return
		}
		if rem.EntryType == EntryFile {
			*delFileActs = append(*delFileActs, Action{
				Phase:     PhaseDeleteFile,
				Type:      ActionDeleteRemote,
				RelPath:   p,
				EntryType: EntryFile,
				Size:      rem.Size,
			})
		} else {
			*rmdirActions = append(*rmdirActions, Action{
				Phase:     PhaseRmdir,
				Type:      ActionDeleteRemote,
				RelPath:   p,
				EntryType: EntryDir,
			})
		}
	}
	add(dir)
	prefix := dir + "/"
	for i := sort.SearchStrings(allPaths, prefix); i < len(allPaths) && strings.HasPrefix(allPaths[i], prefix); i++ {
		add(allPaths[i])
	}
}

func deleteLocalSubtree(dir string, allPaths []string, localMap map[string]LocalEntry, delPolicy DeletePolicy, delFileActs, rmdirActions *[]Action) {
	add := func(p string) {
		loc, ok := localMap[p]
		if !ok {
			return
		}
		if loc.EntryType == EntryFile {
			*delFileActs = append(*delFileActs, localFileDeleteAction(p, loc.Size, delPolicy))
		} else {
			*rmdirActions = append(*rmdirActions, Action{
				Phase:     PhaseRmdir,
				Type:      ActionDeleteLocal,
				RelPath:   p,
				EntryType: EntryDir,
			})
		}
	}
	add(dir)
	prefix := dir + "/"
	for i := sort.SearchStrings(allPaths, prefix); i < len(allPaths) && strings.HasPrefix(allPaths[i], prefix); i++ {
		add(allPaths[i])
	}
}

// --- Stage 3 Helpers: Two-Phase Move/Rename Coalescing & Cycle Breaking ---

func detectLocalFileMoves(
	allPaths []string,
	baseMap map[string]BaselineEntry,
	localMap map[string]LocalEntry,
	handled map[string]bool,
	isDeferred func(string) bool,
	caps ProviderCaps,
) map[string]string {
	baseByKey := make(map[localInodeKey]string)
	baseDup := make(map[localInodeKey]bool)
	localByKey := make(map[localInodeKey]string)
	localDup := make(map[localInodeKey]bool)

	for _, p := range allPaths {
		if handled[p] || isDeferred(p) {
			continue
		}
		if b, ok := baseMap[p]; ok && b.EntryType == EntryFile && b.LocalIno != 0 {
			k := localInodeKey{dev: b.LocalDev, ino: b.LocalIno}
			if _, exists := baseByKey[k]; exists {
				baseDup[k] = true
			} else {
				baseByKey[k] = p
			}
		}
		if l, ok := localMap[p]; ok && l.EntryType == EntryFile && l.Ino != 0 {
			k := localInodeKey{dev: l.Dev, ino: l.Ino}
			if _, exists := localByKey[k]; exists {
				localDup[k] = true
			} else {
				localByKey[k] = p
			}
		}
	}

	moves := make(map[string]string)
	for k, src := range baseByKey {
		if baseDup[k] || localDup[k] {
			continue
		}
		dst, ok := localByKey[k]
		if !ok || src == dst {
			continue
		}
		// Only coalesce as pure move when content matches baseline (move + edit falls back to Upload + Delete).
		if st, _ := classifyLocalFile(localMap[dst], baseMap[src], caps); st != sideUnchanged {
			continue
		}
		moves[src] = dst
	}
	return moves
}

func detectRemoteFileMoves(
	allPaths []string,
	baseMap map[string]BaselineEntry,
	remoteMap map[string]RemoteEntry,
	handled map[string]bool,
	isDeferred func(string) bool,
	caps ProviderCaps,
) map[string]string {
	if !caps.HasFileID {
		return make(map[string]string)
	}
	baseByID := make(map[string]string)
	baseDup := make(map[string]bool)
	remByID := make(map[string]string)
	remDup := make(map[string]bool)

	for _, p := range allPaths {
		if handled[p] || isDeferred(p) {
			continue
		}
		if b, ok := baseMap[p]; ok && b.EntryType == EntryFile && b.RemoteID != "" {
			if _, exists := baseByID[b.RemoteID]; exists {
				baseDup[b.RemoteID] = true
			} else {
				baseByID[b.RemoteID] = p
			}
		}
		if r, ok := remoteMap[p]; ok && r.EntryType == EntryFile && r.RemoteID != "" {
			if _, exists := remByID[r.RemoteID]; exists {
				remDup[r.RemoteID] = true
			} else {
				remByID[r.RemoteID] = p
			}
		}
	}

	moves := make(map[string]string)
	for id, src := range baseByID {
		if baseDup[id] || remDup[id] {
			continue
		}
		dst, ok := remByID[id]
		if !ok || src == dst {
			continue
		}
		if st, _ := classifyRemoteFile(remoteMap[dst], baseMap[src], caps); st != sideUnchanged {
			continue
		}
		moves[src] = dst
	}
	return moves
}

func pruneLocalMoves(
	moves map[string]string,
	remoteMap map[string]RemoteEntry,
	remoteStat map[string]sideStatus,
	caseInsensitive bool,
	remByKey map[string]string,
) {
	if len(moves) == 0 {
		return
	}
	if remByKey == nil {
		remByKey = make(map[string]string, len(remoteMap))
		for p := range remoteMap {
			remByKey[pathKey(p, caseInsensitive)] = p
		}
	}

	// If two moves target the same case-folded destination on a case-insensitive remote, prune both.
	if caseInsensitive {
		dstCounts := make(map[string]int, len(moves))
		for _, dst := range moves {
			dstCounts[pathKey(dst, true)]++
		}
		for src, dst := range moves {
			if dstCounts[pathKey(dst, true)] > 1 {
				delete(moves, src)
			}
		}
	}

	srcByKey := make(map[string]string, len(moves))
	for src := range moves {
		srcByKey[pathKey(src, caseInsensitive)] = src
	}
	waiters := make(map[string][]string)
	var queue []string
	drop := func(src string) {
		if _, alive := moves[src]; !alive {
			return
		}
		delete(moves, src)
		sk := pathKey(src, caseInsensitive)
		delete(srcByKey, sk)
		queue = append(queue, sk)
	}

	for src, dst := range moves {
		// Remote source must be untouched so we never move away remote edits.
		if remoteStat[src] != sideUnchanged {
			drop(src)
			continue
		}
		// Every ancestor directory of dst must either not exist on remote yet
		// (so Phase 10 mkdir_remote can create it) or already exist as a directory
		// with matching case. If an ancestor is occupied by a file or a different-case
		// entry on remote, Phase 10 mkdir_remote is blocked until Phase 20/40/50.
		if hasMatchingAncestor(dst, func(anc string) bool {
			existingAnc, ok := remByKey[pathKey(anc, caseInsensitive)]
			return ok && (existingAnc != anc || remoteMap[existingAnc].EntryType != EntryDir)
		}) {
			drop(src)
			continue
		}
		// Destination must be free on remote, OR vacated by another move in this batch,
		// OR be a case-only rename of src itself.
		dstKey := pathKey(dst, caseInsensitive)
		if existingRem, occupied := remByKey[dstKey]; occupied && existingRem != src {
			if _, vacated := srcByKey[dstKey]; !vacated {
				drop(src)
			} else {
				waiters[dstKey] = append(waiters[dstKey], src)
			}
		}
	}
	for i := 0; i < len(queue); i++ {
		for _, wSrc := range waiters[queue[i]] {
			drop(wSrc)
		}
	}
}

func pruneRemoteMoves(
	moves map[string]string,
	localMap map[string]LocalEntry,
	localStat map[string]sideStatus,
) {
	if len(moves) == 0 {
		return
	}
	waiters := make(map[string][]string)
	var queue []string
	drop := func(src string) {
		if _, alive := moves[src]; !alive {
			return
		}
		delete(moves, src)
		queue = append(queue, src)
	}
	for src, dst := range moves {
		if localStat[src] != sideUnchanged {
			drop(src)
			continue
		}
		// Every ancestor directory of dst must either not exist on local yet
		// (so Phase 10 mkdir_local can create it) or already exist as a directory.
		if hasMatchingAncestor(dst, func(anc string) bool {
			locAnc, ok := localMap[anc]
			return ok && locAnc.EntryType != EntryDir
		}) {
			drop(src)
			continue
		}
		if _, existsLocal := localMap[dst]; existsLocal {
			if _, vacated := moves[dst]; !vacated {
				drop(src)
			} else {
				waiters[dst] = append(waiters[dst], src)
			}
		}
	}
	for i := 0; i < len(queue); i++ {
		for _, wSrc := range waiters[queue[i]] {
			drop(wSrc)
		}
	}
}

func pruneCrossSideMoveCollisions(
	localMoves, remoteMoves map[string]string,
	remoteMap map[string]RemoteEntry,
	remoteStat map[string]sideStatus,
	localMap map[string]LocalEntry,
	localStat map[string]sideStatus,
	caseInsensitive bool,
	remByKey map[string]string,
) {
	if len(localMoves) == 0 || len(remoteMoves) == 0 {
		return
	}
	localUsed := make(map[string]bool, len(localMoves)*2)
	for s, d := range localMoves {
		localUsed[pathKey(s, caseInsensitive)] = true
		localUsed[pathKey(d, caseInsensitive)] = true
	}
	remoteUsed := make(map[string]bool, len(remoteMoves)*2)
	for s, d := range remoteMoves {
		remoteUsed[pathKey(s, caseInsensitive)] = true
		remoteUsed[pathKey(d, caseInsensitive)] = true
	}

	pruned := false
	for s, d := range localMoves {
		if remoteUsed[pathKey(s, caseInsensitive)] || remoteUsed[pathKey(d, caseInsensitive)] {
			delete(localMoves, s)
			pruned = true
		}
	}
	for s, d := range remoteMoves {
		if localUsed[pathKey(s, caseInsensitive)] || localUsed[pathKey(d, caseInsensitive)] {
			delete(remoteMoves, s)
			pruned = true
		}
	}
	if pruned {
		pruneLocalMoves(localMoves, remoteMap, remoteStat, caseInsensitive, remByKey)
		pruneRemoteMoves(remoteMoves, localMap, localStat)
	}
}

// emitOrderedMoves transforms a set of src -> dst moves (where each node has
// in-degree <= 1 and out-degree <= 1) into a strictly valid execution sequence:
//   - Chains (A -> B -> C) are emitted in reverse order (B -> C, then A -> B).
//   - Cycles (A -> B -> A) and case-only renames (1-cycles on folded keys) are
//     broken with a temporary path ".opensync.tmp.swap.<seq>".
func emitOrderedMoves(
	moves map[string]string,
	actType ActionType,
	caseInsensitive bool,
	now time.Time,
	ensureOccupied func() map[string]bool,
	swapSeq *int,
	sizeOf func(string) int64,
) []Action {
	if len(moves) == 0 {
		return nil
	}

	keyToSrc := make(map[string]string, len(moves))
	keyToDst := make(map[string]string, len(moves))
	nextKey := make(map[string]string, len(moves))
	inDeg := make(map[string]int, len(moves))

	for src, dst := range moves {
		sk := pathKey(src, caseInsensitive)
		dk := pathKey(dst, caseInsensitive)
		keyToSrc[sk] = src
		keyToDst[sk] = dst
		nextKey[sk] = dk
		inDeg[dk]++
	}

	srcKeys := make([]string, 0, len(keyToSrc))
	for sk := range keyToSrc {
		srcKeys = append(srcKeys, sk)
	}
	sort.Strings(srcKeys)

	visited := make(map[string]bool, len(srcKeys))
	var out []Action

	// Pass A: Directed chains (start at nodes with in-degree 0).
	for _, sk := range srcKeys {
		if inDeg[sk] != 0 || visited[sk] {
			continue
		}
		var chain []string
		cur := sk
		for {
			if _, hasOut := keyToSrc[cur]; !hasOut || visited[cur] {
				break
			}
			visited[cur] = true
			chain = append(chain, cur)
			cur = nextKey[cur]
		}
		// Emit chain in reverse order so every destination is free before moving into it.
		for i := len(chain) - 1; i >= 0; i-- {
			k := chain[i]
			src := keyToSrc[k]
			dst := keyToDst[k]
			out = append(out, Action{
				Phase:      PhaseMove,
				Type:       actType,
				RelPath:    src,
				TargetPath: dst,
				EntryType:  EntryFile,
				Size:       sizeOf(src),
			})
		}
	}

	// Pass B: Remaining unvisited edges form pure directed cycles (including 1-cycles for case-only renames).
	for _, sk := range srcKeys {
		if visited[sk] {
			continue
		}
		var cycle []string
		cur := sk
		for !visited[cur] {
			visited[cur] = true
			cycle = append(cycle, cur)
			cur = nextKey[cur]
		}
		if len(cycle) == 0 {
			continue
		}
		firstSrc := keyToSrc[cycle[0]]
		firstDst := keyToDst[cycle[0]]
		firstSize := sizeOf(firstSrc)
		tmpPath := allocateTempSwapPath(ParentPath(firstSrc), now, swapSeq, ensureOccupied(), caseInsensitive)

		// Leg 1: move cycle[0] out to temporary swap path, freeing cycle[0].
		out = append(out, Action{
			Phase:      PhaseMove,
			Type:       actType,
			RelPath:    firstSrc,
			TargetPath: tmpPath,
			EntryType:  EntryFile,
			Size:       firstSize,
			IsTempMove: true,
		})
		// Intermediate legs in reverse order (for L >= 2).
		for i := len(cycle) - 1; i >= 1; i-- {
			k := cycle[i]
			src := keyToSrc[k]
			dst := keyToDst[k]
			out = append(out, Action{
				Phase:      PhaseMove,
				Type:       actType,
				RelPath:    src,
				TargetPath: dst,
				EntryType:  EntryFile,
				Size:       sizeOf(src),
			})
		}
		// Final leg: move temporary swap path into cycle[0]'s destination.
		out = append(out, Action{
			Phase:          PhaseMove,
			Type:           actType,
			RelPath:        tmpPath,
			TargetPath:     firstDst,
			EntryType:      EntryFile,
			Size:           firstSize,
			FromTempMove:   true,
			OriginalSource: firstSrc,
		})
	}

	return out
}

func emitCaseOnlyEmptyDirMoves(
	allPaths []string,
	baseMap map[string]BaselineEntry,
	localMap map[string]LocalEntry,
	remoteMap map[string]RemoteEntry,
	localStat, remoteStat map[string]sideStatus,
	handled map[string]bool,
	isDeferred func(string) bool,
	now time.Time,
	ensureOccupied func() map[string]bool,
	swapSeq *int,
	moveActions *[]Action,
) {
	createdDirsByFold := make(map[string]string)
	for _, p := range allPaths {
		if handled[p] || isDeferred(p) {
			continue
		}
		if l, ok := localMap[p]; ok && l.EntryType == EntryDir && localStat[p] == sideCreated {
			if _, hasRem := remoteMap[p]; !hasRem {
				createdDirsByFold[strings.ToLower(p)] = p
			}
		}
	}
	if len(createdDirsByFold) == 0 {
		return
	}

	hasChildren := func(dir string) bool {
		prefix := dir + "/"
		i := sort.SearchStrings(allPaths, prefix)
		return i < len(allPaths) && strings.HasPrefix(allPaths[i], prefix)
	}

	for _, p := range allPaths {
		if handled[p] || isDeferred(p) {
			continue
		}
		b, ok := baseMap[p]
		if !ok || b.EntryType != EntryDir || localStat[p] != sideDeleted || remoteStat[p] != sideUnchanged {
			continue
		}
		dst, ok := createdDirsByFold[strings.ToLower(p)]
		if !ok || dst == p || handled[dst] {
			continue
		}
		if hasChildren(p) || hasChildren(dst) {
			continue
		}
		tmpPath := allocateTempSwapPath(ParentPath(p), now, swapSeq, ensureOccupied(), true)
		*moveActions = append(*moveActions,
			Action{
				Phase:      PhaseMove,
				Type:       ActionMoveRemote,
				RelPath:    p,
				TargetPath: tmpPath,
				EntryType:  EntryDir,
				IsTempMove: true,
			},
			Action{
				Phase:          PhaseMove,
				Type:           ActionMoveRemote,
				RelPath:        tmpPath,
				TargetPath:     dst,
				EntryType:      EntryDir,
				FromTempMove:   true,
				OriginalSource: p,
			},
		)
		handled[p] = true
		handled[dst] = true
	}
}

// --- Stage 4 Helpers: Cross-Side Case-Insensitive Create Collisions ---

func resolveCaseCollisions(
	allPaths, depthPaths []string,
	baseMap map[string]BaselineEntry,
	localMap map[string]LocalEntry,
	remoteMap map[string]RemoteEntry,
	localStat, remoteStat map[string]sideStatus,
	handled map[string]bool,
	isDeferred func(string) bool,
	ensureOccupied func() map[string]bool,
	opts DiffOptions,
	swapSeq *int,
	moveActions, xferActions, delFileActs *[]Action,
	conflicts *[]Conflict,
	baseDeletes map[string]bool,
	deferredRoots map[string]bool,
) {
	var remoteDirsWithSurvivors map[string]bool
	willDeleteRemote := func(p string, rem RemoteEntry) bool {
		if opts.DeletePolicy == DeleteIgnore || remoteStat[p] != sideUnchanged || localStat[p] != sideDeleted {
			return false
		}
		if rem.EntryType == EntryFile {
			return true
		}
		// A directory can vacate its slot only when all remote descendants
		// are eligible for deletion.
		if remoteDirsWithSurvivors == nil {
			remoteDirsWithSurvivors = make(map[string]bool)
			for q := range remoteMap {
				if remoteStat[q] == sideUnchanged && localStat[q] == sideDeleted {
					continue
				}
				for dir := ParentPath(q); dir != ""; dir = ParentPath(dir) {
					remoteDirsWithSurvivors[dir] = true
				}
			}
		}
		return !remoteDirsWithSurvivors[p]
	}

	// Collect remote paths being moved away in Phase 20 (those are vacated, while
	// their destinations become occupied on remote!).
	movedAwayRemote := make(map[string]bool)
	movedToRemote := make(map[string]string)
	for _, a := range *moveActions {
		if a.Type == ActionMoveRemote {
			if !a.FromTempMove {
				movedAwayRemote[a.RelPath] = true
			}
			if !a.IsTempMove {
				movedToRemote[strings.ToLower(a.TargetPath)] = a.TargetPath
				for _, anc := range AncestorDirs(a.TargetPath) {
					movedToRemote[strings.ToLower(anc)] = anc
				}
			}
		}
	}

	claimedRemoteFold := make(map[string]string, len(depthPaths))
	for _, p := range depthPaths {
		rem, ok := remoteMap[p]
		if !ok || remoteStat[p] == sideDeleted || movedAwayRemote[p] || willDeleteRemote(p, rem) {
			continue
		}
		// Include even already-handled remote entries (e.g., destinations of MoveLocal)
		// because they still occupy that case-folded slot on the remote!
		claimedRemoteFold[strings.ToLower(p)] = p
	}
	for fold, dst := range movedToRemote {
		claimedRemoteFold[fold] = dst
	}

	var nonEmptyDirs map[string]bool
	for _, pL := range depthPaths {
		if handled[pL] || isDeferred(pL) {
			continue
		}
		loc, hasLoc := localMap[pL]
		if !hasLoc {
			continue
		}
		if _, hasRemSameCase := remoteMap[pL]; hasRemSameCase {
			continue
		}
		ls := localStat[pL]
		needsRemoteSlot := ls == sideCreated || ls == sideModified || ls == sideTypeChanged ||
			(loc.EntryType == EntryDir && hasActiveDescendants(pL, allPaths, localStat))
		if !needsRemoteSlot {
			continue
		}

		fold := strings.ToLower(pL)
		pR, ok := claimedRemoteFold[fold]
		if !ok || pR == pL {
			claimedRemoteFold[fold] = pL
			continue
		}
		if handled[pR] || isDeferred(pR) {
			// pR was already handled/deferred; if pR is still live on remote or being moved onto remote, pL still collides.
			_, stillRem := remoteMap[pR]
			if !stillRem && movedToRemote[fold] != pR {
				continue
			}
		}
		rem, hasRem := remoteMap[pR]
		ctype := ConflictTypeCreateCreate
		if hasRem && loc.EntryType != rem.EntryType {
			ctype = ConflictTypeTypeMismatch
		} else if !hasRem {
			if otherLoc, okL := localMap[pR]; okL && loc.EntryType != otherLoc.EntryType {
				ctype = ConflictTypeTypeMismatch
			}
		} else if ls != sideCreated || remoteStat[pR] != sideCreated {
			ctype = ConflictTypeModifyModify
		}

		policy := opts.ConflictPolicy
		if opts.DeletePolicy == DeleteIgnore && (policy == ConflictLocalWins || policy == ConflictRemoteWins) {
			policy = ConflictSkip
		}
		switch policy {
		case ConflictSkip:
			*conflicts = append(*conflicts, makeConflict(pL, ctype, "skipped", "", loc, true, rem, hasRem))
			handled[pL] = true
			if loc.EntryType == EntryDir {
				deferredRoots[pL] = true
			}
		case ConflictLocalWins:
			if hasRem && loc.EntryType == EntryDir && rem.EntryType == EntryDir &&
				opts.Caps.SupportsServerMove && !handled[pR] && !isDeferred(pR) && movedToRemote[fold] == "" {
				if nonEmptyDirs == nil {
					nonEmptyDirs = make(map[string]bool)
					for p := range localMap {
						for d := ParentPath(p); d != ""; d = ParentPath(d) {
							nonEmptyDirs[d] = true
						}
					}
					for p := range remoteMap {
						for d := ParentPath(p); d != ""; d = ParentPath(d) {
							nonEmptyDirs[d] = true
						}
					}
				}
				if !nonEmptyDirs[pL] && !nonEmptyDirs[pR] {
					*conflicts = append(*conflicts, makeConflict(pL, ctype, "local_wins", "", loc, true, rem, true))
					tmpPath := allocateTempSwapPath(ParentPath(pR), opts.Now, swapSeq, ensureOccupied(), true)
					*moveActions = append(*moveActions,
						Action{
							Phase:      PhaseMove,
							Type:       ActionMoveRemote,
							RelPath:    pR,
							TargetPath: tmpPath,
							EntryType:  EntryDir,
							IsTempMove: true,
						},
						Action{
							Phase:          PhaseMove,
							Type:           ActionMoveRemote,
							RelPath:        tmpPath,
							TargetPath:     pL,
							EntryType:      EntryDir,
							FromTempMove:   true,
							OriginalSource: pR,
						},
					)
					handled[pL] = true
					handled[pR] = true
					continue
				}
			}
			// A non-empty directory or a backend without server-side moves cannot
			// be resolved safely by the local_wins collision policy in this pass.
			// Keep directory conflicts explicitly pending instead of claiming they
			// were applied. Existing remote files can still be deleted safely.
			resolution := "skipped"
			if hasRem && rem.EntryType == EntryFile {
				resolution = "local_wins"
			}
			*conflicts = append(*conflicts, makeConflict(pL, ctype, resolution, "", loc, true, rem, hasRem))
			if hasRem && rem.EntryType == EntryFile {
				*delFileActs = append(*delFileActs, Action{
					Phase:     PhaseDeleteFile,
					Type:      ActionDeleteRemote,
					RelPath:   pR,
					EntryType: EntryFile,
					Size:      rem.Size,
				})
			}
			// Defer pushing pL until pR is deleted on the case-insensitive remote.
			deferredRoots[pL] = true
			handled[pL] = true
			if hasRem {
				handled[pR] = true
				if rem.EntryType == EntryDir {
					deferredRoots[pR] = true
				}
			}
		case ConflictRemoteWins:
			resolution := "remote_wins"
			if loc.EntryType != EntryFile {
				resolution = "skipped"
			}
			*conflicts = append(*conflicts, makeConflict(pL, ctype, resolution, "", loc, true, rem, hasRem))
			if loc.EntryType == EntryFile {
				*delFileActs = append(*delFileActs, localFileDeleteAction(pL, loc.Size, opts.DeletePolicy))
			} else {
				deferredRoots[pL] = true
			}
			handled[pL] = true
		default: // ConflictKeepBothRenameLocal
			copyPath := allocateConflictCopyPath(pL, loc.EntryType == EntryDir, opts.Now, ensureOccupied(), true)
			claimedRemoteFold[strings.ToLower(copyPath)] = copyPath
			*conflicts = append(*conflicts, makeConflict(pL, ctype, "keep_both_rename_local", copyPath, loc, true, rem, hasRem))
			*moveActions = append(*moveActions, Action{
				Phase:      PhaseMove,
				Type:       ActionMoveLocal,
				RelPath:    pL,
				TargetPath: copyPath,
				EntryType:  loc.EntryType,
				Size:       loc.Size,
			})
			if _, hadBase := baseMap[pL]; hadBase {
				baseDeletes[pL] = true
			}
			if loc.EntryType == EntryFile {
				*xferActions = append(*xferActions, Action{
					Phase:     PhaseTransfer,
					Type:      ActionUpload,
					RelPath:   copyPath,
					EntryType: EntryFile,
					Size:      loc.Size,
				})
			} else {
				// Directory renamed locally; defer children so Pass 2 uploads copyPath/...
				deferredRoots[pL] = true
			}
			handled[pL] = true
		}
	}
}

func deferBlockedCreates(
	mkdirActions, moveActions, xferActions, delFileActs, rmdirActions []Action,
	remoteCaseInsensitive bool,
) ([]Action, []Action) {
	if (len(mkdirActions) == 0 && len(xferActions) == 0) || (len(moveActions) == 0 && len(delFileActs) == 0 && len(rmdirActions) == 0) {
		return mkdirActions, xferActions
	}
	// Paths vacated only in Phase 20 (after Phase 10 mkdir!) cannot have a
	// Phase 10 mkdir created at the same path (or case-folded twin on remote).
	localMoveSrc := make(map[string]bool)
	remoteMoveSrc := make(map[string]bool)
	for _, a := range moveActions {
		if a.Type == ActionMoveLocal {
			localMoveSrc[a.RelPath] = true
		} else if a.Type == ActionMoveRemote {
			remoteMoveSrc[pathKey(a.RelPath, remoteCaseInsensitive)] = true
		}
	}

	// Paths deleted on remote in Phase 40/50 (after Phase 10/30!) block creates
	// at any case-folded twin on case-insensitive remotes (and exact match for mkdir).
	remoteDel := make(map[string]string) // key -> original deleted path
	for _, a := range delFileActs {
		if a.Type == ActionDeleteRemote {
			remoteDel[pathKey(a.RelPath, remoteCaseInsensitive)] = a.RelPath
		}
	}
	for _, a := range rmdirActions {
		if a.Type == ActionDeleteRemote {
			remoteDel[pathKey(a.RelPath, remoteCaseInsensitive)] = a.RelPath
		}
	}

	localDel := make(map[string]bool)
	for _, a := range delFileActs {
		if a.Type == ActionDeleteLocal || a.Type == ActionTrashLocal {
			localDel[a.RelPath] = true
		}
	}
	for _, a := range rmdirActions {
		if a.Type == ActionDeleteLocal {
			localDel[a.RelPath] = true
		}
	}

	deferredLocalDirs := make(map[string]bool)
	deferredRemoteDirs := make(map[string]bool)

	isLocalBlockedByMoveOrDel := func(p string) bool {
		if localMoveSrc[p] || localDel[p] {
			return true
		}
		return hasMatchingAncestor(p, func(anc string) bool {
			return localMoveSrc[anc] || localDel[anc] || deferredLocalDirs[anc]
		})
	}

	isRemoteBlockedForMkdir := func(p string) bool {
		k := pathKey(p, remoteCaseInsensitive)
		if remoteMoveSrc[k] {
			return true
		}
		if _, ok := remoteDel[k]; ok {
			return true
		}
		return hasMatchingAncestor(p, func(anc string) bool {
			ak := pathKey(anc, remoteCaseInsensitive)
			if remoteMoveSrc[ak] || deferredRemoteDirs[ak] {
				return true
			}
			_, ok := remoteDel[ak]
			return ok
		})
	}

	// Sort shallowest-first temporarily so deferred parent dirs cascade to child mkdirs.
	slices.SortFunc(mkdirActions, func(a, b Action) int {
		return cmp.Compare(PathDepth(a.RelPath), PathDepth(b.RelPath))
	})

	filteredMkdir := make([]Action, 0, len(mkdirActions))
	for _, a := range mkdirActions {
		if a.Type == ActionMkdirLocal {
			if isLocalBlockedByMoveOrDel(a.RelPath) {
				deferredLocalDirs[a.RelPath] = true
				continue
			}
		} else if a.Type == ActionMkdirRemote {
			if isRemoteBlockedForMkdir(a.RelPath) {
				deferredRemoteDirs[pathKey(a.RelPath, remoteCaseInsensitive)] = true
				continue
			}
		}
		filteredMkdir = append(filteredMkdir, a)
	}

	underDeferredLocal := func(p string) bool {
		if len(deferredLocalDirs) == 0 {
			return false
		}
		if deferredLocalDirs[p] {
			return true
		}
		return hasMatchingAncestor(p, func(anc string) bool {
			return deferredLocalDirs[anc]
		})
	}

	underDeferredOrDeletedRemote := func(p string) bool {
		if len(deferredRemoteDirs) == 0 && (!remoteCaseInsensitive || len(remoteDel) == 0) {
			return false
		}
		k := pathKey(p, remoteCaseInsensitive)
		if deferredRemoteDirs[k] {
			return true
		}
		if remoteCaseInsensitive {
			if old, ok := remoteDel[k]; ok && old != p {
				return true
			}
		}
		return hasMatchingAncestor(p, func(anc string) bool {
			ak := pathKey(anc, remoteCaseInsensitive)
			if deferredRemoteDirs[ak] {
				return true
			}
			if remoteCaseInsensitive {
				if old, ok := remoteDel[ak]; ok && old != anc {
					return true
				}
			}
			return false
		})
	}

	filteredXfer := make([]Action, 0, len(xferActions))
	for _, a := range xferActions {
		switch a.Type {
		case ActionUpload:
			if underDeferredOrDeletedRemote(a.RelPath) {
				continue
			}
		case ActionDownload:
			if underDeferredLocal(a.RelPath) {
				continue
			}
		case ActionConflictKeepBoth:
			if underDeferredLocal(a.RelPath) || underDeferredOrDeletedRemote(a.RelPath) || underDeferredOrDeletedRemote(a.TargetPath) {
				continue
			}
		}
		filteredXfer = append(filteredXfer, a)
	}

	return filteredMkdir, filteredXfer
}

// --- Stage 5 Helpers: 3x3 Decision Matrices ---

func applyBidirectional(
	p string,
	base BaselineEntry, hasBase bool,
	loc LocalEntry, hasLoc bool,
	rem RemoteEntry, hasRem bool,
	ls, rs sideStatus,
	opts DiffOptions,
	ensureOccupied func() map[string]bool,
	mkdirActions, xferActions, delFileActs, rmdirActions *[]Action,
	conflicts *[]Conflict,
	baseUpdates map[string]BaselineEntry,
) {
	// 1. Local Created/Modified vs Remote Unchanged/None -> push local to remote.
	if (ls == sideCreated || ls == sideModified) && (rs == sideUnchanged || rs == sideNone) {
		if hasRem && loc.EntryType == EntryFile && rem.EntryType == EntryFile && sameFileContent(loc, rem, opts.Caps) {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		if loc.EntryType == EntryDir {
			if !hasRem {
				*mkdirActions = append(*mkdirActions, Action{
					Phase:     PhaseMkdir,
					Type:      ActionMkdirRemote,
					RelPath:   p,
					EntryType: EntryDir,
				})
			}
		} else {
			*xferActions = append(*xferActions, Action{
				Phase:     PhaseTransfer,
				Type:      ActionUpload,
				RelPath:   p,
				EntryType: EntryFile,
				Size:      loc.Size,
			})
		}
		return
	}

	// 2. Local Unchanged/None vs Remote Created/Modified -> pull remote to local.
	if (ls == sideUnchanged || ls == sideNone) && (rs == sideCreated || rs == sideModified) {
		if hasLoc && loc.EntryType == EntryFile && rem.EntryType == EntryFile && sameFileContent(loc, rem, opts.Caps) {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		if rem.EntryType == EntryDir {
			if !hasLoc {
				*mkdirActions = append(*mkdirActions, Action{
					Phase:     PhaseMkdir,
					Type:      ActionMkdirLocal,
					RelPath:   p,
					EntryType: EntryDir,
				})
			}
		} else {
			*xferActions = append(*xferActions, Action{
				Phase:     PhaseTransfer,
				Type:      ActionDownload,
				RelPath:   p,
				EntryType: EntryFile,
				Size:      rem.Size,
			})
		}
		return
	}

	// 3. Local Deleted vs Remote Unchanged -> delete remote (per DeletePolicy).
	if ls == sideDeleted && rs == sideUnchanged {
		if opts.DeletePolicy == DeleteIgnore {
			return
		}
		if rem.EntryType == EntryDir {
			*rmdirActions = append(*rmdirActions, Action{
				Phase:     PhaseRmdir,
				Type:      ActionDeleteRemote,
				RelPath:   p,
				EntryType: EntryDir,
			})
		} else {
			*delFileActs = append(*delFileActs, Action{
				Phase:     PhaseDeleteFile,
				Type:      ActionDeleteRemote,
				RelPath:   p,
				EntryType: EntryFile,
				Size:      rem.Size,
			})
		}
		return
	}

	// 4. Local Unchanged vs Remote Deleted -> delete/trash local (per DeletePolicy).
	if ls == sideUnchanged && rs == sideDeleted {
		if opts.DeletePolicy == DeleteIgnore {
			return
		}
		if loc.EntryType == EntryDir {
			*rmdirActions = append(*rmdirActions, Action{
				Phase:     PhaseRmdir,
				Type:      ActionDeleteLocal,
				RelPath:   p,
				EntryType: EntryDir,
			})
		} else {
			*delFileActs = append(*delFileActs, localFileDeleteAction(p, loc.Size, opts.DeletePolicy))
		}
		return
	}

	// 5. Both Created or Both Modified -> content check, then conflict resolution.
	if (ls == sideCreated || ls == sideModified) && (rs == sideCreated || rs == sideModified) {
		if loc.EntryType == EntryDir && rem.EntryType == EntryDir {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		if sameFileContent(loc, rem, opts.Caps) || (ls == sideCreated && rs == sideCreated && sameFileBySizeAndModTime(loc, rem, opts.Caps, opts.StrictHashVerification)) {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		ctype := ConflictTypeModifyModify
		if ls == sideCreated && rs == sideCreated {
			ctype = ConflictTypeCreateCreate
		}
		switch opts.ConflictPolicy {
		case ConflictLocalWins:
			*conflicts = append(*conflicts, makeConflict(p, ctype, "local_wins", "", loc, true, rem, true))
			*xferActions = append(*xferActions, Action{
				Phase:     PhaseTransfer,
				Type:      ActionUpload,
				RelPath:   p,
				EntryType: EntryFile,
				Size:      loc.Size,
			})
		case ConflictRemoteWins:
			*conflicts = append(*conflicts, makeConflict(p, ctype, "remote_wins", "", loc, true, rem, true))
			*xferActions = append(*xferActions, Action{
				Phase:     PhaseTransfer,
				Type:      ActionDownload,
				RelPath:   p,
				EntryType: EntryFile,
				Size:      rem.Size,
			})
		case ConflictSkip:
			*conflicts = append(*conflicts, makeConflict(p, ctype, "skipped", "", loc, true, rem, true))
		default: // ConflictKeepBothRenameLocal
			copyPath := allocateConflictCopyPath(p, false, opts.Now, ensureOccupied(), opts.Caps.CaseInsensitive)
			*conflicts = append(*conflicts, makeConflict(p, ctype, "keep_both_rename_local", copyPath, loc, true, rem, true))
			*xferActions = append(*xferActions, Action{
				Phase:               PhaseTransfer,
				Type:                ActionConflictKeepBoth,
				RelPath:             p,
				TargetPath:          copyPath,
				EntryType:           EntryFile,
				Size:                loc.Size,
				LocalSideEntryType:  EntryFile,
				RemoteSideEntryType: EntryFile,
				RemoteSize:          rem.Size,
			})
		}
		return
	}

	// 6. Modify-Delete Conflict: Local Modified vs Remote Deleted.
	// Safety-first default preserves the modified local file rather than silently deleting edits.
	if ls == sideModified && rs == sideDeleted {
		switch opts.ConflictPolicy {
		case ConflictRemoteWins:
			if opts.DeletePolicy == DeleteIgnore {
				*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "skipped", "", loc, true, rem, false))
				return
			}
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "remote_wins", "", loc, true, rem, false))
			if loc.EntryType == EntryDir {
				*rmdirActions = append(*rmdirActions, Action{
					Phase:     PhaseRmdir,
					Type:      ActionDeleteLocal,
					RelPath:   p,
					EntryType: EntryDir,
				})
			} else {
				*delFileActs = append(*delFileActs, localFileDeleteAction(p, loc.Size, opts.DeletePolicy))
			}
		case ConflictSkip:
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "skipped", "", loc, true, rem, false))
		default: // ConflictKeepBothRenameLocal or ConflictLocalWins -> preserve modified local!
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "local_wins", "", loc, true, rem, false))
			if loc.EntryType == EntryDir {
				*mkdirActions = append(*mkdirActions, Action{
					Phase:     PhaseMkdir,
					Type:      ActionMkdirRemote,
					RelPath:   p,
					EntryType: EntryDir,
				})
			} else {
				*xferActions = append(*xferActions, Action{
					Phase:     PhaseTransfer,
					Type:      ActionUpload,
					RelPath:   p,
					EntryType: EntryFile,
					Size:      loc.Size,
				})
			}
		}
		return
	}

	// 7. Modify-Delete Conflict: Local Deleted vs Remote Modified.
	// Safety-first default preserves the modified remote file rather than silently deleting edits.
	if ls == sideDeleted && rs == sideModified {
		switch opts.ConflictPolicy {
		case ConflictLocalWins:
			if opts.DeletePolicy == DeleteIgnore {
				*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "skipped", "", loc, false, rem, true))
				return
			}
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "local_wins", "", loc, false, rem, true))
			if rem.EntryType == EntryDir {
				*rmdirActions = append(*rmdirActions, Action{
					Phase:     PhaseRmdir,
					Type:      ActionDeleteRemote,
					RelPath:   p,
					EntryType: EntryDir,
				})
			} else {
				*delFileActs = append(*delFileActs, Action{
					Phase:     PhaseDeleteFile,
					Type:      ActionDeleteRemote,
					RelPath:   p,
					EntryType: EntryFile,
					Size:      rem.Size,
				})
			}
		case ConflictSkip:
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "skipped", "", loc, false, rem, true))
		default: // ConflictKeepBothRenameLocal or ConflictRemoteWins -> preserve modified remote!
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "remote_wins", "", loc, false, rem, true))
			if rem.EntryType == EntryDir {
				*mkdirActions = append(*mkdirActions, Action{
					Phase:     PhaseMkdir,
					Type:      ActionMkdirLocal,
					RelPath:   p,
					EntryType: EntryDir,
				})
			} else {
				*xferActions = append(*xferActions, Action{
					Phase:     PhaseTransfer,
					Type:      ActionDownload,
					RelPath:   p,
					EntryType: EntryFile,
					Size:      rem.Size,
				})
			}
		}
	}
}

func applyUploadOnly(
	p string,
	base BaselineEntry, hasBase bool,
	loc LocalEntry, hasLoc bool,
	rem RemoteEntry, hasRem bool,
	ls, rs sideStatus,
	opts DiffOptions,
	mkdirActions, xferActions, delFileActs, rmdirActions *[]Action,
	conflicts *[]Conflict,
	baseUpdates map[string]BaselineEntry,
) {
	// Remote-only creations or deletions are ignored in upload_only.
	if (ls == sideNone && rs == sideCreated) || (ls == sideUnchanged && rs == sideDeleted) {
		return
	}

	// Local unchanged, remote externally modified.
	if ls == sideUnchanged && rs == sideModified {
		if loc.EntryType == EntryFile && rem.EntryType == EntryFile && sameFileContent(loc, rem, opts.Caps) {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		if opts.ConflictPolicy == ConflictLocalWins {
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyModify, "local_wins", "", loc, true, rem, true))
			if loc.EntryType == EntryFile {
				*xferActions = append(*xferActions, Action{
					Phase:     PhaseTransfer,
					Type:      ActionUpload,
					RelPath:   p,
					EntryType: EntryFile,
					Size:      loc.Size,
				})
			}
		} else {
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyModify, "skipped", "", loc, true, rem, true))
		}
		return
	}

	// Local Created/Modified vs Remote Unchanged/None/Deleted -> push local to remote.
	if (ls == sideCreated || ls == sideModified) && (rs == sideUnchanged || rs == sideNone || rs == sideDeleted) {
		if hasRem && rs == sideUnchanged && loc.EntryType == EntryFile && rem.EntryType == EntryFile && sameFileContent(loc, rem, opts.Caps) {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		if loc.EntryType == EntryDir {
			if !hasRem {
				*mkdirActions = append(*mkdirActions, Action{
					Phase:     PhaseMkdir,
					Type:      ActionMkdirRemote,
					RelPath:   p,
					EntryType: EntryDir,
				})
			}
		} else {
			*xferActions = append(*xferActions, Action{
				Phase:     PhaseTransfer,
				Type:      ActionUpload,
				RelPath:   p,
				EntryType: EntryFile,
				Size:      loc.Size,
			})
		}
		return
	}

	// Both Created/Modified.
	if (ls == sideCreated || ls == sideModified) && (rs == sideCreated || rs == sideModified) {
		if loc.EntryType == EntryDir && rem.EntryType == EntryDir {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		if sameFileContent(loc, rem, opts.Caps) ||
			(ls == sideCreated && rs == sideCreated && sameFileBySizeAndModTime(loc, rem, opts.Caps, opts.StrictHashVerification)) {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		ctype := ConflictTypeModifyModify
		if ls == sideCreated && rs == sideCreated {
			ctype = ConflictTypeCreateCreate
		}
		if opts.ConflictPolicy == ConflictLocalWins {
			*conflicts = append(*conflicts, makeConflict(p, ctype, "local_wins", "", loc, true, rem, true))
			*xferActions = append(*xferActions, Action{
				Phase:     PhaseTransfer,
				Type:      ActionUpload,
				RelPath:   p,
				EntryType: EntryFile,
				Size:      loc.Size,
			})
		} else {
			*conflicts = append(*conflicts, makeConflict(p, ctype, "skipped", "", loc, true, rem, true))
		}
		return
	}

	// Local Deleted vs Remote Unchanged -> delete remote per DeletePolicy.
	if ls == sideDeleted && rs == sideUnchanged {
		if opts.DeletePolicy == DeleteIgnore {
			return
		}
		if rem.EntryType == EntryDir {
			*rmdirActions = append(*rmdirActions, Action{
				Phase:     PhaseRmdir,
				Type:      ActionDeleteRemote,
				RelPath:   p,
				EntryType: EntryDir,
			})
		} else {
			*delFileActs = append(*delFileActs, Action{
				Phase:     PhaseDeleteFile,
				Type:      ActionDeleteRemote,
				RelPath:   p,
				EntryType: EntryFile,
				Size:      rem.Size,
			})
		}
		return
	}

	// Local Deleted vs Remote Modified.
	if ls == sideDeleted && rs == sideModified {
		if opts.ConflictPolicy == ConflictLocalWins && opts.DeletePolicy != DeleteIgnore {
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "local_wins", "", loc, false, rem, true))
			if rem.EntryType == EntryDir {
				*rmdirActions = append(*rmdirActions, Action{
					Phase:     PhaseRmdir,
					Type:      ActionDeleteRemote,
					RelPath:   p,
					EntryType: EntryDir,
				})
			} else {
				*delFileActs = append(*delFileActs, Action{
					Phase:     PhaseDeleteFile,
					Type:      ActionDeleteRemote,
					RelPath:   p,
					EntryType: EntryFile,
					Size:      rem.Size,
				})
			}
		} else {
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "skipped", "", loc, false, rem, true))
		}
	}
}

func applyDownloadOnly(
	p string,
	base BaselineEntry, hasBase bool,
	loc LocalEntry, hasLoc bool,
	rem RemoteEntry, hasRem bool,
	ls, rs sideStatus,
	opts DiffOptions,
	mkdirActions, xferActions, delFileActs, rmdirActions *[]Action,
	conflicts *[]Conflict,
	baseUpdates map[string]BaselineEntry,
) {
	// Local-only creations or deletions are ignored in download_only.
	if (ls == sideCreated && rs == sideNone) || (ls == sideDeleted && rs == sideUnchanged) {
		return
	}

	// Remote unchanged, local modified.
	if ls == sideModified && rs == sideUnchanged {
		if loc.EntryType == EntryFile && rem.EntryType == EntryFile && sameFileContent(loc, rem, opts.Caps) {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		if opts.ConflictPolicy == ConflictRemoteWins {
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyModify, "remote_wins", "", loc, true, rem, true))
			if rem.EntryType == EntryFile {
				*xferActions = append(*xferActions, Action{
					Phase:     PhaseTransfer,
					Type:      ActionDownload,
					RelPath:   p,
					EntryType: EntryFile,
					Size:      rem.Size,
				})
			}
		} else {
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyModify, "skipped", "", loc, true, rem, true))
		}
		return
	}

	// Remote Created/Modified vs Local Unchanged/None/Deleted -> pull remote to local.
	if (rs == sideCreated || rs == sideModified) && (ls == sideUnchanged || ls == sideNone || ls == sideDeleted) {
		if hasLoc && ls == sideUnchanged && loc.EntryType == EntryFile && rem.EntryType == EntryFile && sameFileContent(loc, rem, opts.Caps) {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		if rem.EntryType == EntryDir {
			if !hasLoc {
				*mkdirActions = append(*mkdirActions, Action{
					Phase:     PhaseMkdir,
					Type:      ActionMkdirLocal,
					RelPath:   p,
					EntryType: EntryDir,
				})
			}
		} else {
			*xferActions = append(*xferActions, Action{
				Phase:     PhaseTransfer,
				Type:      ActionDownload,
				RelPath:   p,
				EntryType: EntryFile,
				Size:      rem.Size,
			})
		}
		return
	}

	// Both Created/Modified.
	if (ls == sideCreated || ls == sideModified) && (rs == sideCreated || rs == sideModified) {
		if loc.EntryType == EntryDir && rem.EntryType == EntryDir {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		if sameFileContent(loc, rem, opts.Caps) ||
			(ls == sideCreated && rs == sideCreated && sameFileBySizeAndModTime(loc, rem, opts.Caps, opts.StrictHashVerification)) {
			baseUpdates[p] = mergeBaseline(p, base, hasBase, loc, rem, opts.Now)
			return
		}
		ctype := ConflictTypeModifyModify
		if ls == sideCreated && rs == sideCreated {
			ctype = ConflictTypeCreateCreate
		}
		if opts.ConflictPolicy == ConflictRemoteWins {
			*conflicts = append(*conflicts, makeConflict(p, ctype, "remote_wins", "", loc, true, rem, true))
			*xferActions = append(*xferActions, Action{
				Phase:     PhaseTransfer,
				Type:      ActionDownload,
				RelPath:   p,
				EntryType: EntryFile,
				Size:      rem.Size,
			})
		} else {
			*conflicts = append(*conflicts, makeConflict(p, ctype, "skipped", "", loc, true, rem, true))
		}
		return
	}

	// Remote Deleted vs Local Unchanged -> delete/trash local per DeletePolicy.
	if ls == sideUnchanged && rs == sideDeleted {
		if opts.DeletePolicy == DeleteIgnore {
			return
		}
		if loc.EntryType == EntryDir {
			*rmdirActions = append(*rmdirActions, Action{
				Phase:     PhaseRmdir,
				Type:      ActionDeleteLocal,
				RelPath:   p,
				EntryType: EntryDir,
			})
		} else {
			*delFileActs = append(*delFileActs, localFileDeleteAction(p, loc.Size, opts.DeletePolicy))
		}
		return
	}

	// Local Modified vs Remote Deleted.
	if ls == sideModified && rs == sideDeleted {
		if opts.ConflictPolicy == ConflictRemoteWins && opts.DeletePolicy != DeleteIgnore {
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "remote_wins", "", loc, true, rem, false))
			if loc.EntryType == EntryDir {
				*rmdirActions = append(*rmdirActions, Action{
					Phase:     PhaseRmdir,
					Type:      ActionDeleteLocal,
					RelPath:   p,
					EntryType: EntryDir,
				})
			} else {
				*delFileActs = append(*delFileActs, localFileDeleteAction(p, loc.Size, opts.DeletePolicy))
			}
		} else {
			*conflicts = append(*conflicts, makeConflict(p, ConflictTypeModifyDelete, "skipped", "", loc, true, rem, false))
		}
	}
}

// --- Stage 6 Helpers: Ancestor Directory Preservation & Safe Empty-Only Rmdir ---

func reconcileDirectories(
	localMap map[string]LocalEntry,
	remoteMap map[string]RemoteEntry,
	mkdirActions, moveActions, xferActions, delFileActs, rmdirActions []Action,
	isDeferred func(string) bool,
) ([]Action, []Action) {
	if len(mkdirActions) == 0 && len(moveActions) == 0 && len(xferActions) == 0 && len(rmdirActions) == 0 {
		return mkdirActions, rmdirActions
	}
	willExistLocal := make(map[string]bool, len(localMap))
	for p := range localMap {
		willExistLocal[p] = true
	}
	willExistRemote := make(map[string]bool, len(remoteMap))
	for p := range remoteMap {
		willExistRemote[p] = true
	}

	plannedMkdirLocal := make(map[string]bool)
	plannedMkdirRemote := make(map[string]bool)
	for _, a := range mkdirActions {
		if a.Type == ActionMkdirLocal {
			plannedMkdirLocal[a.RelPath] = true
			willExistLocal[a.RelPath] = true
		} else if a.Type == ActionMkdirRemote {
			plannedMkdirRemote[a.RelPath] = true
			willExistRemote[a.RelPath] = true
		}
	}

	// Simulate Phase 20 moves.
	for _, a := range moveActions {
		if a.Type == ActionMoveLocal {
			delete(willExistLocal, a.RelPath)
			willExistLocal[a.TargetPath] = true
		} else if a.Type == ActionMoveRemote {
			delete(willExistRemote, a.RelPath)
			willExistRemote[a.TargetPath] = true
		}
	}

	// Simulate Phase 30 transfers/conflicts.
	for _, a := range xferActions {
		switch a.Type {
		case ActionUpload:
			willExistRemote[a.RelPath] = true
		case ActionDownload:
			willExistLocal[a.RelPath] = true
		case ActionConflictKeepBoth:
			willExistLocal[a.RelPath] = true
			willExistLocal[a.TargetPath] = true
			willExistRemote[a.RelPath] = true
			if a.LocalSideEntryType != EntryDir {
				willExistRemote[a.TargetPath] = true
			}
		}
	}

	// Simulate Phase 40 file deletions.
	for _, a := range delFileActs {
		switch a.Type {
		case ActionDeleteLocal, ActionTrashLocal:
			delete(willExistLocal, a.RelPath)
		case ActionDeleteRemote:
			delete(willExistRemote, a.RelPath)
		}
	}

	ensureLocalAncestors := func(target string) {
		for _, anc := range AncestorDirs(target) {
			if isDeferred(anc) {
				continue
			}
			if !willExistLocal[anc] && !plannedMkdirLocal[anc] {
				mkdirActions = append(mkdirActions, Action{
					Phase:     PhaseMkdir,
					Type:      ActionMkdirLocal,
					RelPath:   anc,
					EntryType: EntryDir,
				})
				plannedMkdirLocal[anc] = true
			}
			willExistLocal[anc] = true
		}
	}
	ensureRemoteAncestors := func(target string) {
		for _, anc := range AncestorDirs(target) {
			if isDeferred(anc) {
				continue
			}
			if !willExistRemote[anc] && !plannedMkdirRemote[anc] {
				mkdirActions = append(mkdirActions, Action{
					Phase:     PhaseMkdir,
					Type:      ActionMkdirRemote,
					RelPath:   anc,
					EntryType: EntryDir,
				})
				plannedMkdirRemote[anc] = true
			}
			willExistRemote[anc] = true
		}
	}

	// Guarantee parent directories exist before moves and transfers.
	for _, a := range mkdirActions {
		if a.Type == ActionMkdirLocal {
			ensureLocalAncestors(a.RelPath)
		} else if a.Type == ActionMkdirRemote {
			ensureRemoteAncestors(a.RelPath)
		}
	}
	for _, a := range moveActions {
		if a.IsTempMove {
			continue
		}
		if a.Type == ActionMoveLocal {
			ensureLocalAncestors(a.TargetPath)
		} else if a.Type == ActionMoveRemote {
			ensureRemoteAncestors(a.TargetPath)
		}
	}
	for _, a := range xferActions {
		switch a.Type {
		case ActionUpload:
			ensureRemoteAncestors(a.RelPath)
		case ActionDownload:
			ensureLocalAncestors(a.RelPath)
		case ActionConflictKeepBoth:
			ensureLocalAncestors(a.RelPath)
			ensureLocalAncestors(a.TargetPath)
			ensureRemoteAncestors(a.RelPath)
			if a.LocalSideEntryType != EntryDir {
				ensureRemoteAncestors(a.TargetPath)
			}
		}
	}

	if len(rmdirActions) == 0 {
		return mkdirActions, rmdirActions
	}

	// Filter Phase 50 rmdirs deepest-first: never remove a directory that still
	// contains any surviving descendant on that side.
	sort.Slice(rmdirActions, func(i, j int) bool {
		di, dj := PathDepth(rmdirActions[i].RelPath), PathDepth(rmdirActions[j].RelPath)
		if di != dj {
			return di > dj
		}
		if rmdirActions[i].RelPath != rmdirActions[j].RelPath {
			return rmdirActions[i].RelPath < rmdirActions[j].RelPath
		}
		return rmdirActions[i].Type < rmdirActions[j].Type
	})

	// Count every surviving descendant once. Counting along all ancestor paths
	// preserves the old prefix check even when a snapshot omits an intermediate
	// directory entry. Since rmdirActions are processed deepest-first, removing
	// a directory decrements each ancestor's count in O(depth).
	childCountLocal := make(map[string]int)
	childCountRemote := make(map[string]int)
	for p := range willExistLocal {
		for ancestor := ParentPath(p); ancestor != ""; ancestor = ParentPath(ancestor) {
			childCountLocal[ancestor]++
		}
	}
	for p := range willExistRemote {
		for ancestor := ParentPath(p); ancestor != ""; ancestor = ParentPath(ancestor) {
			childCountRemote[ancestor]++
		}
	}

	keptRmdirs := make([]Action, 0, len(rmdirActions))
	seenRmdir := make(map[string]bool, len(rmdirActions))
	for _, a := range rmdirActions {
		dedupKey := string(a.Type) + ":" + a.RelPath
		if seenRmdir[dedupKey] {
			continue
		}
		seenRmdir[dedupKey] = true

		if a.Type == ActionDeleteLocal {
			if childCountLocal[a.RelPath] > 0 {
				continue
			}
			if _, exists := willExistLocal[a.RelPath]; exists {
				delete(willExistLocal, a.RelPath)
				for ancestor := ParentPath(a.RelPath); ancestor != ""; ancestor = ParentPath(ancestor) {
					childCountLocal[ancestor]--
				}
			}
			keptRmdirs = append(keptRmdirs, a)
		} else if a.Type == ActionDeleteRemote {
			if childCountRemote[a.RelPath] > 0 {
				continue
			}
			if _, exists := willExistRemote[a.RelPath]; exists {
				delete(willExistRemote, a.RelPath)
				for ancestor := ParentPath(a.RelPath); ancestor != ""; ancestor = ParentPath(ancestor) {
					childCountRemote[ancestor]--
				}
			}
			keptRmdirs = append(keptRmdirs, a)
		}
	}

	return mkdirActions, keptRmdirs
}

// --- Miscellaneous Helpers ---

func localFileDeleteAction(relPath string, size int64, policy DeletePolicy) Action {
	if policy == DeleteTrashLocal {
		return Action{
			Phase:      PhaseDeleteFile,
			Type:       ActionTrashLocal,
			RelPath:    relPath,
			TargetPath: path.Join(TrashDir, relPath),
			EntryType:  EntryFile,
			Size:       size,
		}
	}
	return Action{
		Phase:     PhaseDeleteFile,
		Type:      ActionDeleteLocal,
		RelPath:   relPath,
		EntryType: EntryFile,
		Size:      size,
	}
}

// FormatConflictCopyPath builds `<stem>.conflict-<YYYYMMDD-HHMMSS><ext>` for relPath.
func FormatConflictCopyPath(relPath string, ts time.Time, isDir bool) string {
	dir := ParentPath(relPath)
	base := path.Base(relPath)
	stamp := ts.UTC().Format(fnos.TrashStampLayout)

	var stem, ext string
	if isDir {
		stem = base
		ext = ""
	} else {
		ext = path.Ext(base)
		// Dotfiles like ".env" have ext == base; keep the whole name as stem.
		if ext == base {
			stem = base
			ext = ""
		} else {
			stem = strings.TrimSuffix(base, ext)
		}
	}
	name := stem + ".conflict-" + stamp + ext
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func allocateConflictCopyPath(relPath string, isDir bool, ts time.Time, occupied map[string]bool, caseInsensitive bool) string {
	baseCandidate := FormatConflictCopyPath(relPath, ts, isDir)
	if !occupied[pathKey(baseCandidate, caseInsensitive)] {
		occupied[pathKey(baseCandidate, caseInsensitive)] = true
		return baseCandidate
	}

	dir := ParentPath(relPath)
	base := path.Base(relPath)
	stamp := ts.UTC().Format(fnos.TrashStampLayout)
	var stem, ext string
	if isDir {
		stem = base
	} else {
		ext = path.Ext(base)
		if ext == base {
			stem = base
			ext = ""
		} else {
			stem = strings.TrimSuffix(base, ext)
		}
	}
	for i := 1; ; i++ {
		name := fmt.Sprintf("%s.conflict-%s-%d%s", stem, stamp, i, ext)
		cand := name
		if dir != "" {
			cand = dir + "/" + name
		}
		if !occupied[pathKey(cand, caseInsensitive)] {
			occupied[pathKey(cand, caseInsensitive)] = true
			return cand
		}
	}
}

func allocateTempSwapPath(parentDir string, now time.Time, seq *int, occupied map[string]bool, caseInsensitive bool) string {
	stamp := now.UTC().Format(fnos.TrashStampLayout)
	for {
		*seq++
		name := fmt.Sprintf("%s%s.%d", swapTempPrefix, stamp, *seq)
		cand := name
		if parentDir != "" {
			cand = parentDir + "/" + name
		}
		if !occupied[pathKey(cand, caseInsensitive)] {
			occupied[pathKey(cand, caseInsensitive)] = true
			return cand
		}
	}
}

func pathKey(p string, caseInsensitive bool) string {
	if caseInsensitive {
		return strings.ToLower(p)
	}
	return p
}

func mergeBaseline(p string, prev BaselineEntry, hasPrev bool, loc LocalEntry, rem RemoteEntry, now time.Time) BaselineEntry {
	entry := BaselineEntry{
		RelPath:         p,
		EntryType:       loc.EntryType,
		Size:            loc.Size,
		LocalModTimeNs:  loc.ModTimeNs,
		LocalDev:        loc.Dev,
		LocalIno:        loc.Ino,
		LocalHashAlgo:   loc.HashAlgo,
		LocalHash:       loc.Hash,
		RemoteID:        rem.RemoteID,
		RemoteSize:      rem.Size,
		RemoteModTimeNs: rem.ModTimeNs,
		RemoteHashAlgo:  rem.HashAlgo,
		RemoteHash:      rem.Hash,
		RemoteETag:      rem.ETag,
		SyncedAt:        now.Unix(),
	}
	if hasPrev {
		if entry.LocalHash == "" && prev.LocalHash != "" {
			entry.LocalHash = prev.LocalHash
			entry.LocalHashAlgo = prev.LocalHashAlgo
		}
		if entry.RemoteHash == "" && prev.RemoteHash != "" {
			entry.RemoteHash = prev.RemoteHash
			entry.RemoteHashAlgo = prev.RemoteHashAlgo
		}
		if entry.RemoteID == "" && prev.RemoteID != "" {
			entry.RemoteID = prev.RemoteID
		}
		if entry.RemoteETag == "" && prev.RemoteETag != "" {
			entry.RemoteETag = prev.RemoteETag
		}
	}
	return entry
}

func makeConflict(
	relPath string,
	ctype ConflictType,
	resolution string,
	copyPath string,
	loc LocalEntry, hasLoc bool,
	rem RemoteEntry, hasRem bool,
) Conflict {
	c := Conflict{
		RelPath:           relPath,
		ConflictType:      ctype,
		ResolutionApplied: resolution,
		ConflictCopyPath:  copyPath,
	}
	if hasLoc {
		c.LocalMeta = EntrySnapshot{
			Dev: loc.Dev, Ino: loc.Ino, ChangeTimeNs: loc.ChangeTimeNs,
			Present:   true,
			EntryType: loc.EntryType,
			Size:      loc.Size,
			ModTimeNs: loc.ModTimeNs,
			HashAlgo:  loc.HashAlgo,
			Hash:      loc.Hash,
		}
	}
	if hasRem {
		c.RemoteMeta = EntrySnapshot{
			Present:   true,
			EntryType: rem.EntryType,
			Size:      rem.Size,
			ModTimeNs: rem.ModTimeNs,
			HashAlgo:  rem.HashAlgo,
			Hash:      rem.Hash,
			RemoteID:  rem.RemoteID,
			ETag:      rem.ETag,
		}
	}
	return c
}
