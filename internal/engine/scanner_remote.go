package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// ScanRemote retrieves the current remote tree snapshot using incremental Delta
// cursors when supported and available, falling back cleanly to a full BFS
// traversal otherwise.
//
// During full BFS traversal it filters out Google Workspace virtual documents
// (provider.IsGoogleVirtualDoc) and deduplicates same-parent duplicate names on
// backends with AllowsDuplicateName (provider.DeduplicateGDriveEntries).
func ScanRemote(
	ctx context.Context,
	backend provider.Backend,
	ignore *IgnoreMatcher,
	existing map[string]RemoteEntry,
	cursor string,
	allowMissingRoot bool,
	sizeFilters ...FileSizeFilter,
) (entries map[string]RemoteEntry, nextCursor string, err error) {
	var sizeFilter FileSizeFilter
	if len(sizeFilters) > 0 {
		sizeFilter = sizeFilters[0]
	}
	entries, nextCursor, _, err = scanRemote(ctx, backend, ignore, existing, cursor, allowMissingRoot, nil, sizeFilter)
	return entries, nextCursor, err
}

const (
	scanRemoteMaxAttempts = 3
	scanRemoteBaseBackoff = 300 * time.Millisecond
)

func rateLimitDelay(pacer *provider.AdaptivePacer, err error) time.Duration {
	return max(provider.RateLimitRetryAfter(err), pacer.CooldownRemaining())
}

func isScanRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, provider.ErrAuthExpired) ||
		errors.Is(err, provider.ErrPermissionDenied) ||
		errors.Is(err, provider.ErrQuotaExceeded) ||
		errors.Is(err, provider.ErrNotFound) ||
		errors.Is(err, provider.ErrCursorExpired) ||
		errors.Is(err, provider.ErrUnsupported) ||
		errors.Is(err, provider.ErrRecoveryRequired) ||
		errors.Is(err, provider.ErrRemoteChanged) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

func scanRemoteRetry(ctx context.Context, backend provider.Backend, fn func() error) error {
	var pacer *provider.AdaptivePacer
	if pp, ok := backend.(provider.PacerProvider); ok {
		pacer = pp.Pacer()
	}

	var lastErr error
	maxAttempts := scanRemoteMaxAttempts
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := provider.JitterDuration(scanRemoteBaseBackoff * time.Duration(1<<(attempt-1)))
			if errors.Is(lastErr, provider.ErrRateLimited) {
				delay = max(delay, rateLimitDelay(pacer, lastErr))
				if delay > provider.MaxInlineRetryAfter {
					return lastErr
				}
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if err == nil {
			return nil
		}
		lastErr = pacer.RecordRateLimit(err)
		if errors.Is(lastErr, provider.ErrRateLimited) {
			if rateLimitDelay(pacer, lastErr) > provider.MaxInlineRetryAfter {
				return lastErr
			}
			// Providers with a shared pacer already performed inner HTTP retries;
			// cap scanner-level retries on 429 to avoid multiplicative retry storms.
			if pacer != nil && maxAttempts > 2 {
				maxAttempts = 2
			}
		}
		if !isScanRetryableError(err) {
			return err
		}
	}
	return lastErr
}

func scanRemote(
	ctx context.Context,
	backend provider.Backend,
	ignore *IgnoreMatcher,
	existing map[string]RemoteEntry,
	cursor string,
	allowMissingRoot bool,
	baseline map[string]BaselineEntry,
	sizeFilter FileSizeFilter,
) (entries map[string]RemoteEntry, nextCursor string, full bool, err error) {
	return scanRemoteWithNFC(ctx, backend, ignore, existing, cursor, allowMissingRoot, baseline, sizeFilter, false, true)
}

func scanRemoteWithNFC(
	ctx context.Context,
	backend provider.Backend,
	ignore *IgnoreMatcher,
	existing map[string]RemoteEntry,
	cursor string,
	allowMissingRoot bool,
	baseline map[string]BaselineEntry,
	sizeFilter FileSizeFilter,
	normalizeNFC bool,
	reuseDirCache bool,
) (entries map[string]RemoteEntry, nextCursor string, full bool, err error) {
	entries, nextCursor, full, _, err = scanRemoteWithNFCAndIssues(
		ctx, backend, ignore, existing, cursor, allowMissingRoot, baseline, sizeFilter, normalizeNFC, reuseDirCache, true,
	)
	return entries, nextCursor, full, err
}

// scanRemoteWithNFCAndIssues is scanRemoteWithNFC plus the list of remote paths
// that were quarantined for this pass instead of aborting the whole scan.
func scanRemoteWithNFCAndIssues(
	ctx context.Context,
	backend provider.Backend,
	ignore *IgnoreMatcher,
	existing map[string]RemoteEntry,
	cursor string,
	allowMissingRoot bool,
	baseline map[string]BaselineEntry,
	sizeFilter FileSizeFilter,
	normalizeNFC bool,
	reuseDirCache, recoverSwaps bool,
) (entries map[string]RemoteEntry, nextCursor string, full bool, issues []PathIssue, err error) {
	if err := ctx.Err(); err != nil {
		return nil, "", false, nil, err
	}
	caps := backend.Capabilities()

	// Fast path: incremental Delta/Changes sync when cursor is present.
	if caps.SupportsDelta && cursor != "" {
		var (
			changes       []provider.DeltaChange
			deltaNext     string
			resetRequired bool
		)
		deltaErr := scanRemoteRetry(ctx, backend, func() error {
			var derr error
			changes, deltaNext, resetRequired, derr = backend.DeltaList(ctx, cursor)
			return derr
		})
		if deltaErr != nil {
			if !errors.Is(deltaErr, provider.ErrCursorExpired) {
				return nil, cursor, false, nil, deltaErr
			}
			// Expired cursor triggers full BFS fallback below.
			resetRequired = true
		}
		if !resetRequired {
			merged, needFull := applyDeltaChanges(existing, changes, ignore, sizeFilter, normalizeNFC)
			if !needFull {
				if deltaNext == "" {
					deltaNext = cursor
				}
				return merged, deltaNext, false, nil, nil
			}
		}
	}

	// Start the cursor before listing so changes during BFS remain replayable.
	if caps.SupportsDelta {
		var (
			initCursor    string
			resetRequired bool
		)
		deltaErr := scanRemoteRetry(ctx, backend, func() error {
			var derr error
			if initer, ok := backend.(provider.DeltaCursorInitializer); ok {
				initCursor, derr = initer.InitDeltaCursor(ctx)
				resetRequired = false
				return derr
			}
			_, initCursor, resetRequired, derr = backend.DeltaList(ctx, "")
			return derr
		})
		if deltaErr != nil {
			if errors.Is(deltaErr, provider.ErrAuthExpired) {
				return nil, "", false, nil, deltaErr
			}
			// Non-auth cursor initialization failure degrades cleanly to BFS next run.
		} else if !resetRequired {
			nextCursor = initCursor
		}
	}

	entries, issues, err = scanRemoteFullBFS(ctx, backend, caps, ignore, allowMissingRoot, baseline, sizeFilter, normalizeNFC, existing, reuseDirCache, false, recoverSwaps)
	if err != nil {
		return nil, "", false, issues, err
	}
	return entries, nextCursor, true, issues, nil
}

// scanRemotePartialDirs refreshes only the specified parent directories in existing
// via targeted List calls (avoiding a full remote BFS on local watch triggers for
// non-delta upload_only tasks). Subdirectories outside dirtyDirs keep their cached
// descendants intact.
func scanRemotePartialDirs(
	ctx context.Context,
	backend provider.Backend,
	caps provider.Capabilities,
	ignore *IgnoreMatcher,
	existing map[string]RemoteEntry,
	dirtyDirs []string,
	baseline map[string]BaselineEntry,
	sizeFilter FileSizeFilter,
) (map[string]RemoteEntry, error) {
	return scanRemotePartialDirsWithNFC(ctx, backend, caps, ignore, existing, dirtyDirs, baseline, sizeFilter, false)
}

func scanRemotePartialDirsWithNFC(
	ctx context.Context,
	backend provider.Backend,
	caps provider.Capabilities,
	ignore *IgnoreMatcher,
	existing map[string]RemoteEntry,
	dirtyDirs []string,
	baseline map[string]BaselineEntry,
	sizeFilter FileSizeFilter,
	normalizeNFC bool,
) (map[string]RemoteEntry, error) {
	out, _, err := scanRemotePartialDirsWithIssues(
		ctx, backend, caps, ignore, existing, dirtyDirs, baseline, sizeFilter, normalizeNFC, true,
	)
	return out, err
}

// scanRemotePartialDirsWithIssues refreshes dirty parent directories and
// quarantines individual paths that cannot be represented safely, leaving the
// cached entries for those subtrees untouched so nothing looks deleted.
func scanRemotePartialDirsWithIssues(
	ctx context.Context,
	backend provider.Backend,
	caps provider.Capabilities,
	ignore *IgnoreMatcher,
	existing map[string]RemoteEntry,
	dirtyDirs []string,
	baseline map[string]BaselineEntry,
	sizeFilter FileSizeFilter,
	normalizeNFC bool,
	recoverSwaps bool,
) (map[string]RemoteEntry, []PathIssue, error) {
	return scanRemotePartialDirsWithOptions(
		ctx, backend, caps, ignore, existing, dirtyDirs, baseline, sizeFilter,
		normalizeNFC, recoverSwaps, false, false,
	)
}

// scanRemotePartialDirsWithOptions is scanRemotePartialDirsWithIssues with
// mirror-specific options that match scanRemoteFullBFS semantics:
//   - keepExcluded keeps reserved/ignored/virtual-doc entries as Skipped=true in
//     the returned tree instead of silently dropping them.
//   - allowMissingRoot treats a missing remote root as an empty remote tree
//     instead of returning ErrNotFound.
func scanRemotePartialDirsWithOptions(
	ctx context.Context,
	backend provider.Backend,
	caps provider.Capabilities,
	ignore *IgnoreMatcher,
	existing map[string]RemoteEntry,
	dirtyDirs []string,
	baseline map[string]BaselineEntry,
	sizeFilter FileSizeFilter,
	normalizeNFC bool,
	recoverSwaps bool,
	keepExcluded bool,
	allowMissingRoot bool,
) (map[string]RemoteEntry, []PathIssue, error) {
	out := applyRemoteSizeLimit(existing, sizeFilter)
	var issues []PathIssue

	checked := make(map[string]bool, len(dirtyDirs))
	targets := make([]bfsRemoteDir, 0, len(dirtyDirs))
	for _, rawDirArg := range dirtyDirs {
		dir := NormalizeRelPathNFC(NormalizeRelPath(rawDirArg), normalizeNFC)
		if checked[dir] {
			continue
		}
		checked[dir] = true
		rawDir := ""
		if dir != "" {
			dirEntry, known := out[dir]
			if !known {
				// Directory is not yet on remote; no remote listing needed.
				continue
			}
			rawDir = dirEntry.ActualPath()
		}
		targets = append(targets, bfsRemoteDir{rawDir: rawDir, logicalDir: dir})
	}
	if len(targets) == 0 {
		return out, issues, nil
	}

	// Sort shallowest-first so a missing parent prunes descendants without redundant updates.
	slices.SortFunc(targets, func(a, b bfsRemoteDir) int {
		da := 0
		if a.logicalDir != "" {
			da = strings.Count(a.logicalDir, "/") + 1
		}
		db := 0
		if b.logicalDir != "" {
			db = strings.Count(b.logicalDir, "/") + 1
		}
		if da != db {
			return da - db
		}
		return strings.Compare(a.logicalDir, b.logicalDir)
	})

	// Pre-index direct children for all target directories in one pass.
	targetSet := make(map[string]struct{}, len(targets))
	for _, t := range targets {
		targetSet[t.logicalDir] = struct{}{}
	}
	prevDirectByDir := make(map[string]map[string]RemoteEntry, len(targets))
	for p, e := range out {
		parent := ParentPath(p)
		if _, want := targetSet[parent]; !want {
			continue
		}
		if prevDirectByDir[parent] == nil {
			prevDirectByDir[parent] = make(map[string]RemoteEntry)
		}
		prevDirectByDir[parent][p] = e
	}

	workers := remoteListConcurrency(backend, caps)
	listed, listErrs, fatalErr := listRemoteDirBatchAllowNotFound(ctx, backend, targets, workers)
	if fatalErr != nil {
		if allowMissingRoot && errors.Is(fatalErr, provider.ErrNotFound) {
			// The remote root itself is gone; the tree is empty, matching
			// scanRemoteFullBFS's allowMissingRoot behavior.
			return map[string]RemoteEntry{}, issues, nil
		}
		return nil, issues, fatalErr
	}

	prunedDirs := make(map[string]struct{})
	for i, target := range targets {
		dir := target.logicalDir
		rawDir := target.rawDir
		if dir != "" && len(prunedDirs) > 0 && hasDirInSet(dir, prunedDirs) {
			continue
		}
		if err := listErrs[i]; err != nil {
			if errors.Is(err, provider.ErrNotFound) && dir == "" && allowMissingRoot {
				return map[string]RemoteEntry{}, issues, nil
			}
			if errors.Is(err, provider.ErrNotFound) && dir != "" {
				delete(out, dir)
				prefix := dir + "/"
				for p := range out {
					if strings.HasPrefix(p, prefix) {
						delete(out, p)
					}
				}
				prunedDirs[dir] = struct{}{}
				continue
			}
			return nil, issues, fmt.Errorf("list remote %q: %w", rawDir, err)
		}

		filtered, resolved, conflictRels, dirIssues, err := processRemoteDirListing(
			ctx, backend, caps, ignore, baseline, out, sizeFilter, normalizeNFC, keepExcluded, recoverSwaps,
			rawDir, dir, listed[i],
		)
		if err != nil {
			return nil, issues, err
		}
		if len(dirIssues) > 0 {
			issues = append(issues, dirIssues...)
			if hasUnresolvedSwapIssue(dirIssues) {
				// The target of an unresolved swap is unknown, so keep the whole
				// directory's cached state and let the next pass reconcile it.
				continue
			}
		}

		prevDirect := prevDirectByDir[dir]
		seenNow := make(map[string]bool, len(filtered))
		for _, it := range filtered {
			rawRel := it.RelPath
			rel := NormalizeRelPathNFC(rawRel, normalizeNFC)
			if strings.HasPrefix(path.Base(rawRel), swapTempPrefix) {
				continue
			}
			if isReservedRemotePath(rel) || (ignore != nil && ignore.skipScan(rel, it.IsDir)) || provider.IsGoogleVirtualDoc(it.MimeType) {
				if keepExcluded {
					entry := remoteEntryFromListed(rel, rawRel, it, sizeFilter)
					entry.Skipped = true
					seenNow[rel] = true
					out[rel] = entry
				}
				continue
			}
			if conflictRels[rel] {
				// Keep the cached entry (if any) but never the ambiguous listing.
				seenNow[rel] = true
				continue
			}
			seenNow[rel] = true
			out[rel] = remoteEntryFromListed(rel, rawRel, it, sizeFilter)
		}
		for _, resolvedTarget := range resolved {
			if resolvedTarget != "" {
				seenNow[resolvedTarget] = true
			}
		}
		for p, prev := range prevDirect {
			if seenNow[p] {
				continue
			}
			delete(out, p)
			if prev.EntryType == EntryDir {
				prefix := p + "/"
				for child := range out {
					if strings.HasPrefix(child, prefix) {
						delete(out, child)
					}
				}
			}
		}
	}
	return out, issues, nil
}

func hasUnresolvedSwapIssue(issues []PathIssue) bool {
	for _, issue := range issues {
		if issue.Kind == PathIssueUnresolvedSwap {
			return true
		}
	}
	return false
}

func hasSwapTempEntries(items []provider.RemoteEntry) bool {
	for _, item := range items {
		if strings.HasPrefix(path.Base(item.RelPath), swapTempPrefix) {
			return true
		}
	}
	return false
}

// processRemoteDirListing runs the shared normalization, swap-recovery, and
// listing conflict detection steps used by both partial and full remote scans.
func processRemoteDirListing(
	ctx context.Context,
	backend provider.Backend,
	caps provider.Capabilities,
	ignore *IgnoreMatcher,
	baseline map[string]BaselineEntry,
	out map[string]RemoteEntry,
	sizeFilter FileSizeFilter,
	normalizeNFC, keepExcluded, recoverSwaps bool,
	rawDir, logicalDir string,
	rawItems []provider.RemoteEntry,
) (filtered []provider.RemoteEntry, resolved map[string]string, conflictRels map[string]bool, issues []PathIssue, err error) {
	filtered, err = normalizeListedItems(rawDir, rawItems, caps, keepExcluded)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if !recoverSwaps {
		if hasSwapTempEntries(filtered) {
			for _, item := range filtered {
				if strings.HasPrefix(path.Base(item.RelPath), swapTempPrefix) {
					return nil, nil, nil, nil, fmt.Errorf("远端存在未完成的覆盖暂存文件 %q，请恢复后再执行同步", item.RelPath)
				}
			}
		}
	} else if hasSwapTempEntries(filtered) {
		var swapIssues []PathIssue
		resolved, swapIssues, err = recoverRemoteSwaps(ctx, backend, rawDir, logicalDir, filtered, baseline, out, sizeFilter, normalizeNFC)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if len(swapIssues) > 0 {
			return filtered, resolved, nil, swapIssues, nil
		}
	}

	conflicts := detectRemoteListingConflicts(filtered, ignore, normalizeNFC)
	if len(conflicts) > 0 {
		issues = append(issues, conflicts...)
		conflictRels = make(map[string]bool, len(conflicts))
		for _, issue := range conflicts {
			conflictRels[issue.RelPath] = true
		}
	}
	return filtered, resolved, conflictRels, issues, nil
}

func normalizeListedItems(dir string, rawItems []provider.RemoteEntry, caps provider.Capabilities, keepExcluded bool) ([]provider.RemoteEntry, error) {
	filtered := make([]provider.RemoteEntry, 0, len(rawItems))
	for _, it := range rawItems {
		if !keepExcluded && provider.IsGoogleVirtualDoc(it.MimeType) {
			continue
		}
		if it.RelPath == "" && it.Name != "" {
			if dir == "" {
				it.RelPath = it.Name
			} else {
				it.RelPath = dir + "/" + it.Name
			}
		}
		if !provider.ValidRelativePath(it.RelPath) || ParentPath(it.RelPath) != dir ||
			(it.Name != "" && it.Name != path.Base(it.RelPath)) {
			return nil, fmt.Errorf("invalid remote entry %q (%q) under %q", it.Name, it.RelPath, dir)
		}
		it.Name = path.Base(it.RelPath)
		filtered = append(filtered, it)
	}
	if !keepExcluded && caps.AllowsDuplicateName && len(filtered) > 1 {
		filtered, _ = provider.DeduplicateGDriveEntries(filtered)
	}
	return filtered, nil
}

func applyDeltaChanges(
	existing map[string]RemoteEntry,
	changes []provider.DeltaChange,
	ignore *IgnoreMatcher,
	sizeFilter FileSizeFilter,
	normalizeNFC bool,
) (map[string]RemoteEntry, bool /* needFullRescan */) {
	return applyDeltaChangesWithOptions(existing, changes, ignore, sizeFilter, normalizeNFC, false)
}

// applyDeltaChangesWithOptions merges remote delta changes into existing.
// When keepExcluded is true, ignored/reserved entries are retained in the
// returned tree with Skipped=true and unknown descendants under ignored
// folders stay resolvable instead of forcing a full rescan.
func applyDeltaChangesWithOptions(
	existing map[string]RemoteEntry,
	changes []provider.DeltaChange,
	ignore *IgnoreMatcher,
	sizeFilter FileSizeFilter,
	normalizeNFC bool,
	keepExcluded bool,
) (map[string]RemoteEntry, bool /* needFullRescan */) {
	out := make(map[string]RemoteEntry, len(existing))
	idToPath := make(map[string]string, len(existing))
	ignoredIDToPath := make(map[string]string)
	rootParentIDs := make(map[string]bool)
	isExcludedPath := func(rel string, isDir bool) bool {
		return isReservedRemotePath(rel) || (ignore != nil && ignore.skipScan(rel, isDir))
	}

	for k, e := range existing {
		p := e.RelPath
		if p == "" {
			p = k
		}
		if !provider.ValidRelativePath(p) {
			return nil, true
		}
		if strings.HasPrefix(path.Base(p), swapTempPrefix) {
			return nil, true
		}
		if ParentPath(p) == "" && e.RemoteParentID != "" {
			rootParentIDs[e.RemoteParentID] = true
		}
		if isExcludedPath(p, e.EntryType == EntryDir) {
			if e.RemoteID != "" {
				ignoredIDToPath[e.RemoteID] = p
			}
			if keepExcluded {
				e.RelPath = p
				e.Skipped = true
				out[p] = e
			}
			continue
		}
		e.RelPath = p
		if e.EntryType != EntryDir && sizeFilter.Excludes(e.filterSize()) {
			e.Skipped = true
		}
		out[p] = e
		if e.RemoteID != "" {
			idToPath[e.RemoteID] = p
		}
	}

	// Infer parent directory ID -> path mappings from existing entries' RemoteParentID
	// (handles both root parent detection and any nested entries whose parent dir ID wasn't mapped yet).
	for p, e := range out {
		if e.RemoteParentID == "" {
			continue
		}
		if isExcludedPath(p, e.EntryType == EntryDir) {
			continue
		}
		parent := ParentPath(p)
		if parent == "" {
			rootParentIDs[e.RemoteParentID] = true
		} else if _, ok := idToPath[e.RemoteParentID]; !ok {
			idToPath[e.RemoteParentID] = parent
		}
	}
	for id := range idToPath {
		delete(rootParentIDs, id)
	}
	for id := range ignoredIDToPath {
		delete(rootParentIDs, id)
	}

	resolveParentJoin := func(parentID, rawName string) (string, string, bool) {
		if rawName == "" || parentID == "" {
			return "", "", false
		}
		normName := NormalizeRelPathNFC(rawName, normalizeNFC)
		if parentRel, ok := idToPath[parentID]; ok && parentRel != "" {
			parentRaw := parentRel
			if pe, hasParent := out[parentRel]; hasParent {
				parentRaw = pe.ActualPath()
			}
			return parentRel + "/" + normName, parentRaw + "/" + rawName, true
		}
		if parentRel, ok := ignoredIDToPath[parentID]; ok && parentRel != "" {
			return parentRel + "/" + normName, parentRel + "/" + rawName, true
		}
		if rootParentIDs[parentID] {
			return normName, rawName, true
		}
		return "", "", false
	}

	resolveChangePath := func(ch provider.DeltaChange) (string, string) {
		if ch.RelPath != "" {
			rawRel := ch.RelPath
			return NormalizeRelPathNFC(rawRel, normalizeNFC), rawRel
		}
		if ch.Deleted {
			if ch.RemoteID != "" {
				if p, ok := idToPath[ch.RemoteID]; ok && p != "" {
					raw := p
					if existingEntry, has := out[p]; has {
						raw = existingEntry.ActualPath()
					}
					return p, raw
				}
				if p, ok := ignoredIDToPath[ch.RemoteID]; ok && p != "" {
					return p, p
				}
			}
			if rel, raw, ok := resolveParentJoin(ch.ParentID, ch.Name); ok {
				return rel, raw
			}
			return "", ""
		}
		if ch.ParentID != "" && ch.Name != "" {
			if rel, raw, ok := resolveParentJoin(ch.ParentID, ch.Name); ok {
				return rel, raw
			}
			// Defer to subsequent pass so a parent dir created in the same batch can register first.
			return "", ""
		}
		if ch.RemoteID != "" {
			if p, ok := idToPath[ch.RemoteID]; ok && p != "" {
				raw := p
				if existingEntry, has := out[p]; has {
					raw = existingEntry.ActualPath()
				}
				return p, raw
			}
			if p, ok := ignoredIDToPath[ch.RemoteID]; ok && p != "" {
				return p, p
			}
		}
		return "", ""
	}

	pruneSubtree := func(rel string) {
		prefix := rel + "/"
		for p, e := range out {
			if strings.HasPrefix(p, prefix) {
				delete(out, p)
				if e.RemoteID != "" {
					delete(idToPath, e.RemoteID)
				}
			}
		}
		for id, p := range ignoredIDToPath {
			if p == rel || strings.HasPrefix(p, prefix) {
				delete(ignoredIDToPath, id)
			}
		}
	}

	applied := make([]bool, len(changes))
	newNonEmptyDirs := make(map[string]struct{})
	for {
		progress := false
		blockedID := make(map[string]bool)

		for i, ch := range changes {
			if applied[i] {
				continue
			}
			if ch.RemoteID != "" && blockedID[ch.RemoteID] {
				continue
			}
			if (ch.RelPath != "" && !provider.ValidRelativePath(ch.RelPath)) ||
				(ch.Name != "" && (!provider.ValidRelativePath(ch.Name) || strings.Contains(ch.Name, "/"))) {
				return nil, true
			}

			rel, rawRel := resolveChangePath(ch)
			if rel == "" {
				if ch.RemoteID != "" {
					blockedID[ch.RemoteID] = true
				}
				continue
			}

			applied[i] = true
			progress = true
			if strings.HasPrefix(path.Base(rel), swapTempPrefix) {
				return nil, true
			}

			if ch.Deleted {
				prev, hadPrev := out[rel]
				if hadPrev && prev.RemoteID != "" && ch.RemoteID != "" && prev.RemoteID != ch.RemoteID {
					return nil, true
				}
				isDir := strings.EqualFold(ch.EntryType, string(EntryDir)) || (hadPrev && prev.EntryType == EntryDir)
				delete(out, rel)
				if hadPrev && prev.RemoteID != "" {
					delete(idToPath, prev.RemoteID)
				}
				if ch.RemoteID != "" {
					delete(idToPath, ch.RemoteID)
					delete(ignoredIDToPath, ch.RemoteID)
				}
				if isDir {
					pruneSubtree(rel)
				}
				continue
			}

			etype := EntryFile
			if strings.EqualFold(ch.EntryType, string(EntryDir)) {
				etype = EntryDir
			}

			var prevParentID string
			existingAtRel, hadExistingAtRel := out[rel]
			if hadExistingAtRel {
				excludedUpdate := isExcludedPath(rel, etype == EntryDir)
				if !excludedUpdate && existingAtRel.RemoteID != "" && ch.RemoteID != "" && existingAtRel.RemoteID != ch.RemoteID {
					return nil, true
				}
				if !excludedUpdate && ch.RemoteID == "" && existingAtRel.ActualPath() != rawRel {
					return nil, true
				}
				if excludedUpdate && existingAtRel.RemoteID != "" && existingAtRel.RemoteID != ch.RemoteID {
					delete(idToPath, existingAtRel.RemoteID)
					delete(ignoredIDToPath, existingAtRel.RemoteID)
				}
				prevParentID = existingAtRel.RemoteParentID
				// Dir -> File replacement must drop any orphaned descendants.
				if existingAtRel.EntryType == EntryDir && etype != EntryDir {
					pruneSubtree(rel)
				}
			}

			// Handle remote rename/move identified by stable RemoteID.
			existedByID := false
			if ch.RemoteID != "" {
				if oldIgnoredPath, wasIgnored := ignoredIDToPath[ch.RemoteID]; wasIgnored {
					if etype == EntryDir {
						// A previously ignored folder moved or unignored into the tracked
						// tree may contain untracked descendants.
						return nil, true
					}
					if keepExcluded && oldIgnoredPath != rel {
						delete(out, oldIgnoredPath)
					}
					delete(ignoredIDToPath, ch.RemoteID)
				}
				if oldPath, existed := idToPath[ch.RemoteID]; existed && oldPath != rel {
					existedByID = true
					oldEntry, hasOld := out[oldPath]
					oldRaw := oldPath
					if hasOld {
						oldRaw = oldEntry.ActualPath()
					}
					if hasOld && oldEntry.EntryType == EntryDir {
						oldPrefix := oldPath + "/"
						for _, ip := range ignoredIDToPath {
							if ip == oldPath || strings.HasPrefix(ip, oldPrefix) {
								// Ignored descendants under oldPath may no longer be ignored under rel.
								return nil, true
							}
						}
					}
					if hasOld && ParentPath(oldPath) == ParentPath(rel) && prevParentID == "" {
						prevParentID = oldEntry.RemoteParentID
					}
					delete(out, oldPath)
					if hasOld && oldEntry.EntryType == EntryDir {
						prefix := oldPath + "/"
						movedChildren := make([]RemoteEntry, 0)
						for p, child := range out {
							if strings.HasPrefix(p, prefix) {
								movedChildren = append(movedChildren, child)
								delete(out, p)
							}
						}
						for _, child := range movedChildren {
							newChildPath := rel + strings.TrimPrefix(child.RelPath, oldPath)
							newChildRaw := rawRel + strings.TrimPrefix(child.ActualPath(), oldRaw)
							child.RelPath = newChildPath
							child.RawRelPath = rawPathIfDiff(newChildRaw, newChildPath)
							if !isReservedRemotePath(newChildPath) && (ignore == nil || !ignore.skipScan(newChildPath, child.EntryType == EntryDir)) {
								out[newChildPath] = child
								if child.RemoteID != "" {
									idToPath[child.RemoteID] = newChildPath
									delete(ignoredIDToPath, child.RemoteID)
								}
							} else if child.RemoteID != "" {
								delete(idToPath, child.RemoteID)
								ignoredIDToPath[child.RemoteID] = newChildPath
							}
						}
					}
				} else if existed {
					existedByID = true
				}
			}

			if isExcludedPath(rel, etype == EntryDir) {
				if keepExcluded {
					sz := ch.Size
					if etype == EntryDir {
						sz = 0
					}
					remoteParentID := ch.ParentID
					if remoteParentID == "" {
						remoteParentID = prevParentID
					}
					out[rel] = RemoteEntry{
						RelPath:        rel,
						RawRelPath:     rawPathIfDiff(rawRel, rel),
						EntryType:      etype,
						RemoteID:       ch.RemoteID,
						RemoteParentID: remoteParentID,
						Size:           sz,
						ModTimeNs:      timeToUnixNano(ch.ModTime),
						HashAlgo:       normalizeHashAlgo(ch.HashAlgo),
						Hash:           ch.Hash,
						ETag:           ch.ETag,
						Skipped:        true,
					}
				} else {
					delete(out, rel)
				}
				if ch.RemoteID != "" {
					delete(idToPath, ch.RemoteID)
					ignoredIDToPath[ch.RemoteID] = rel
				}
				continue
			}

			if etype == EntryDir && !hadExistingAtRel && !existedByID && ch.Size > 0 {
				newNonEmptyDirs[rel] = struct{}{}
			}

			// Ensure ancestor directory records exist for newly introduced nested paths.
			ancs := AncestorDirs(rel)
			rawAncs := AncestorDirs(rawRel)
			for idx, anc := range ancs {
				if _, ok := out[anc]; !ok {
					rawAnc := anc
					if idx < len(rawAncs) {
						rawAnc = rawAncs[idx]
					}
					out[anc] = RemoteEntry{
						RelPath:    anc,
						RawRelPath: rawPathIfDiff(rawAnc, anc),
						EntryType:  EntryDir,
					}
				}
			}

			sz := ch.Size
			if etype == EntryDir {
				sz = 0
			}
			remoteParentID := ch.ParentID
			if remoteParentID == "" {
				remoteParentID = prevParentID
			}
			out[rel] = RemoteEntry{
				RelPath:        rel,
				RawRelPath:     rawPathIfDiff(rawRel, rel),
				EntryType:      etype,
				RemoteID:       ch.RemoteID,
				RemoteParentID: remoteParentID,
				Size:           sz,
				ModTimeNs:      timeToUnixNano(ch.ModTime),
				HashAlgo:       normalizeHashAlgo(ch.HashAlgo),
				Hash:           ch.Hash,
				ETag:           ch.ETag,
				Skipped:        etype == EntryFile && sizeFilter.Excludes(sz),
			}
			if ch.RemoteID != "" {
				idToPath[ch.RemoteID] = rel
				delete(ignoredIDToPath, ch.RemoteID)
			}
		}

		if !progress {
			break
		}
	}

	// A newly observed folder reporting non-zero size without any children in the
	// same delta batch likely moved in from outside the sync root; fall back to BFS.
	if len(newNonEmptyDirs) > 0 {
		for p := range out {
			for anc := ParentPath(p); anc != ""; anc = ParentPath(anc) {
				delete(newNonEmptyDirs, anc)
			}
		}
		if len(newNonEmptyDirs) > 0 {
			return nil, true
		}
	}

	// Unknown deletions outside the tracked tree can be ignored safely. A deletion
	// that references a known item or parent must trigger a full rescan instead.
	for i, ch := range changes {
		if applied[i] {
			continue
		}
		if ch.Deleted {
			_, knownID := idToPath[ch.RemoteID]
			knownID = knownID || rootParentIDs[ch.RemoteID]
			if !knownID {
				_, knownID = ignoredIDToPath[ch.RemoteID]
			}
			_, knownParent := idToPath[ch.ParentID]
			if !knownParent {
				knownParent = rootParentIDs[ch.ParentID]
			}
			if !knownID && !knownParent && ch.RelPath == "" {
				continue
			}
		}
		return nil, true
	}

	return out, false
}

type bfsRemoteDir struct {
	rawDir     string
	logicalDir string
}

const (
	defaultRemoteListConcurrency = 4
	maxRemoteListConcurrency     = 8
)

// remoteListConcurrency bounds concurrent List calls during a full BFS. The
// shared account-level AdaptivePacer still enforces the remote's QPS because
// every provider List path waits on it; a depleted pacer (429 backoff) shrinks
// the worker count to one.
func remoteListConcurrency(backend provider.Backend, caps provider.Capabilities) int {
	limit := defaultRemoteListConcurrency
	if caps.DefaultConcurrency > 0 && caps.DefaultConcurrency < limit {
		limit = caps.DefaultConcurrency
	}
	if pp, ok := backend.(provider.PacerProvider); ok {
		if pacer := pp.Pacer(); pacer != nil {
			limit = pacer.EffectiveConcurrency(limit)
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > maxRemoteListConcurrency {
		limit = maxRemoteListConcurrency
	}
	return limit
}

func scanRemoteFullBFS(
	ctx context.Context,
	backend provider.Backend,
	caps provider.Capabilities,
	ignore *IgnoreMatcher,
	allowMissingRoot bool,
	baseline map[string]BaselineEntry,
	sizeFilter FileSizeFilter,
	normalizeNFC bool,
	existing map[string]RemoteEntry,
	reuseDirCache, keepExcluded, recoverSwaps bool,
) (map[string]RemoteEntry, []PathIssue, error) {
	out := make(map[string]RemoteEntry)
	var issues []PathIssue
	visited := map[string]bool{"": true}
	maxWorkers := remoteListConcurrency(backend, caps)
	var cachedChildren map[string][]string
	if reuseDirCache && caps.DirChangeToken != provider.DirChangeTokenNone && len(existing) > 0 {
		cachedChildren = make(map[string][]string)
		for p := range existing {
			parent := ParentPath(p)
			cachedChildren[parent] = append(cachedChildren[parent], p)
		}
	}

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu             sync.Mutex
		cond           = sync.NewCond(&mu)
		queue          = []bfsRemoteDir{{}}
		pending        = 1
		scannedDirs    int
		lastLoggedDirs int
		bfsStartedAt   = time.Now()
		lastBFSLogAt   = bfsStartedAt
		firstErr       error
		missingRoot    bool
		wg             sync.WaitGroup
	)
	failLocked := func(err error) {
		if firstErr == nil {
			firstErr = err
			cancel()
			cond.Broadcast()
		}
	}

	runWorker := func(id int) {
		defer wg.Done()
		for {
			mu.Lock()
			for firstErr == nil && workerCtx.Err() == nil && len(queue) == 0 && pending > 0 {
				cond.Wait()
			}
			if firstErr != nil || workerCtx.Err() != nil || (len(queue) == 0 && pending == 0) {
				mu.Unlock()
				return
			}
			if id > 0 && id >= remoteListConcurrency(backend, caps) {
				// Shed excess concurrency dynamically when pacer throttles after 429s;
				// worker 0 stays active until pending reaches 0.
				mu.Unlock()
				return
			}
			cur := queue[0]
			queue = queue[1:]
			mu.Unlock()

			var rawItems []provider.RemoteEntry
			err := scanRemoteRetry(workerCtx, backend, func() error {
				var lerr error
				rawItems, lerr = backend.List(workerCtx, cur.rawDir)
				return lerr
			})
			if err != nil {
				mu.Lock()
				if cur.rawDir == "" && allowMissingRoot && errors.Is(err, provider.ErrNotFound) {
					missingRoot = true
					pending--
					cond.Broadcast()
					mu.Unlock()
					return
				}
				failLocked(fmt.Errorf("list remote %q: %w", cur.rawDir, err))
				mu.Unlock()
				return
			}

			// Normalize and check conflicts in parallel without holding mu.
			filtered, normErr := normalizeListedItems(cur.rawDir, rawItems, caps, keepExcluded)
			if normErr != nil {
				mu.Lock()
				failLocked(normErr)
				mu.Unlock()
				return
			}

			var (
				resolved  map[string]string
				dirIssues []PathIssue
				swapErr   error
			)
			needSwap := hasSwapTempEntries(filtered)
			if !recoverSwaps && needSwap {
				for _, item := range filtered {
					if strings.HasPrefix(path.Base(item.RelPath), swapTempPrefix) {
						mu.Lock()
						failLocked(fmt.Errorf("远端存在未完成的覆盖暂存文件 %q，请恢复后再执行同步", item.RelPath))
						mu.Unlock()
						return
					}
				}
			}

			var conflicts []PathIssue
			if !needSwap {
				conflicts = detectRemoteListingConflicts(filtered, ignore, normalizeNFC)
			}

			mu.Lock()
			if firstErr != nil {
				pending--
				cond.Broadcast()
				mu.Unlock()
				return
			}
			if recoverSwaps && needSwap {
				resolved, dirIssues, swapErr = recoverRemoteSwaps(workerCtx, backend, cur.rawDir, cur.logicalDir, filtered, baseline, out, sizeFilter, normalizeNFC)
				if swapErr != nil {
					failLocked(swapErr)
					pending--
					cond.Broadcast()
					mu.Unlock()
					return
				}
				if len(dirIssues) > 0 {
					issues = append(issues, dirIssues...)
					pending--
					cond.Broadcast()
					mu.Unlock()
					continue
				}
				if keepExcluded && len(resolved) > 0 {
					filtered = slices.DeleteFunc(filtered, func(entry provider.RemoteEntry) bool {
						_, recovered := resolved[entry.RelPath]
						return recovered
					})
				}
				conflicts = detectRemoteListingConflicts(filtered, ignore, normalizeNFC)
			}
			conflictRels := make(map[string]bool, len(conflicts))
			for _, issue := range conflicts {
				issues = append(issues, issue)
				conflictRels[issue.RelPath] = true
			}

			added := 0
			for _, it := range filtered {
				rawRel := it.RelPath
				rel := NormalizeRelPathNFC(rawRel, normalizeNFC)
				if conflictRels[rel] {
					continue
				}
				entry := remoteEntryFromListed(rel, rawRel, it, sizeFilter)
				if isReservedRemotePath(rel) || ignore.skipScan(rel, it.IsDir) || provider.IsGoogleVirtualDoc(it.MimeType) {
					if keepExcluded {
						entry.Skipped = true
						out[rel] = entry
					}
					continue
				}
				if !keepExcluded || !out[rel].Skipped {
					out[rel] = entry
				}
				if !it.IsDir || visited[rel] {
					continue
				}
				visited[rel] = true
				if prev, ok := existing[rel]; cachedChildren != nil && ok && prev.ActualPath() == rawRel && sameDirChangeToken(caps, prev, it) {
					if err := restoreCachedSubtree(rel, out, existing, cachedChildren, sizeFilter); err != nil {
						failLocked(err)
						pending--
						cond.Broadcast()
						mu.Unlock()
						return
					}
					continue
				}
				queue = append(queue, bfsRemoteDir{rawDir: rawRel, logicalDir: rel})
				added++
			}
			pending += added - 1
			scannedDirs++
			dirsDone := scannedDirs
			itemsDone := len(out)
			queuedDirs := len(queue)
			shouldLog := dirsDone-lastLoggedDirs >= 50 || time.Since(lastBFSLogAt) >= 5*time.Second
			if shouldLog {
				lastLoggedDirs = dirsDone
				lastBFSLogAt = time.Now()
			}
			if added > 0 || pending == 0 {
				cond.Broadcast()
			}
			mu.Unlock()

			provider.ReportScanProgress(ctx, provider.ScanProgress{
				Stage: "remote_bfs",
				Dirs:  dirsDone,
				Items: itemsDone,
			})
			if shouldLog {
				slog.Info("remote bfs scan progress",
					"dirs", dirsDone,
					"items", itemsDone,
					"queued_dirs", queuedDirs,
					"elapsed_ms", time.Since(bfsStartedAt).Milliseconds(),
				)
			}
		}
	}

	provider.ReportScanProgress(ctx, provider.ScanProgress{Stage: "remote_bfs", Dirs: 0, Items: 0})
	wg.Add(maxWorkers)
	for i := 0; i < maxWorkers; i++ {
		go runWorker(i)
	}
	wg.Wait()

	if missingRoot {
		return out, issues, nil
	}
	if firstErr != nil {
		return nil, issues, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, issues, err
	}
	retainQuarantinedRemoteEntries(out, existing, issues)
	return out, issues, nil
}

// sameDirChangeToken reports whether a listed directory's change token is
// non-empty and matches the cached entry, so the cached subtree can be reused.
func sameDirChangeToken(caps provider.Capabilities, prev RemoteEntry, listed provider.RemoteEntry) bool {
	if prev.EntryType != EntryDir {
		return false
	}
	if prev.RemoteID != "" && listed.RemoteID != "" && prev.RemoteID != listed.RemoteID {
		return false
	}
	switch caps.DirChangeToken {
	case provider.DirChangeTokenModTime:
		listedNs := timeToUnixNano(listed.ModTime)
		return listedNs > 0 && prev.ModTimeNs == listedNs
	case provider.DirChangeTokenETag:
		return listed.ETag != "" && prev.ETag == listed.ETag
	default:
		return false
	}
}

// restoreCachedSubtree copies the cached descendants of root into out. Every
// descendant was observed under the same unchanged directory token, so its
// cached metadata is still current until the next full verification scan.
func restoreCachedSubtree(root string, out map[string]RemoteEntry, existing map[string]RemoteEntry, children map[string][]string, sizeFilter FileSizeFilter) error {
	stack := []string{root}
	for len(stack) > 0 {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, p := range children[dir] {
			e, ok := existing[p]
			if !ok {
				continue
			}
			if _, exists := out[p]; exists {
				return fmt.Errorf("duplicate remote path %q", p)
			}
			if e.EntryType != EntryDir {
				e.Skipped = sizeFilter.Excludes(e.filterSize())
			}
			out[p] = e
			if e.EntryType == EntryDir {
				stack = append(stack, p)
			}
		}
	}
	return nil
}

// listRemoteDirBatchAllowNotFound lists dirs concurrently while preserving per-dir
// ErrNotFound results so partial scans can prune missing directories without aborting.
func listRemoteDirBatchAllowNotFound(ctx context.Context, backend provider.Backend, dirs []bfsRemoteDir, workers int) ([][]provider.RemoteEntry, []error, error) {
	results := make([][]provider.RemoteEntry, len(dirs))
	errs := make([]error, len(dirs))
	if len(dirs) == 0 {
		return results, errs, nil
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(dirs) {
		workers = len(dirs)
	}
	if workers == 1 {
		for i, dir := range dirs {
			var rawItems []provider.RemoteEntry
			err := scanRemoteRetry(ctx, backend, func() error {
				var lerr error
				rawItems, lerr = backend.List(ctx, dir.rawDir)
				return lerr
			})
			if err != nil {
				if errors.Is(err, provider.ErrNotFound) && dir.logicalDir != "" {
					errs[i] = err
					continue
				}
				return nil, nil, fmt.Errorf("list remote %q: %w", dir.rawDir, err)
			}
			results[i] = rawItems
		}
		return results, errs, nil
	}

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	fail := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		errMu.Unlock()
	}
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := range jobs {
				dir := dirs[i]
				var rawItems []provider.RemoteEntry
				err := scanRemoteRetry(workerCtx, backend, func() error {
					var lerr error
					rawItems, lerr = backend.List(workerCtx, dir.rawDir)
					return lerr
				})
				if err != nil {
					if errors.Is(err, provider.ErrNotFound) && dir.logicalDir != "" {
						errs[i] = err
						continue
					}
					fail(fmt.Errorf("list remote %q: %w", dir.rawDir, err))
					return
				}
				results[i] = rawItems
			}
		}()
	}
	for i := range dirs {
		select {
		case jobs <- i:
		case <-workerCtx.Done():
		}
		if workerCtx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return results, errs, nil
}

// listRemoteDirBatch lists all directories in dirs with at most workers
// in-flight List calls. Results are indexed like dirs; the first error cancels
// the remaining listings.
func listRemoteDirBatch(ctx context.Context, backend provider.Backend, dirs []bfsRemoteDir, workers int) ([][]provider.RemoteEntry, error) {
	results := make([][]provider.RemoteEntry, len(dirs))
	if len(dirs) == 0 {
		return results, nil
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(dirs) {
		workers = len(dirs)
	}
	if workers == 1 {
		for i, dir := range dirs {
			var rawItems []provider.RemoteEntry
			err := scanRemoteRetry(ctx, backend, func() error {
				var lerr error
				rawItems, lerr = backend.List(ctx, dir.rawDir)
				return lerr
			})
			if err != nil {
				return nil, fmt.Errorf("list remote %q: %w", dir.rawDir, err)
			}
			results[i] = rawItems
		}
		return results, nil
	}

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	fail := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		errMu.Unlock()
	}
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := range jobs {
				dir := dirs[i]
				var rawItems []provider.RemoteEntry
				err := scanRemoteRetry(workerCtx, backend, func() error {
					var lerr error
					rawItems, lerr = backend.List(workerCtx, dir.rawDir)
					return lerr
				})
				if err != nil {
					fail(fmt.Errorf("list remote %q: %w", dir.rawDir, err))
					return
				}
				results[i] = rawItems
			}
		}()
	}
	for i := range dirs {
		select {
		case jobs <- i:
		case <-workerCtx.Done():
		}
		if workerCtx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

// detectRemoteListingConflicts finds listings that cannot be represented as a
// single logical path: NFC-normalized name collisions and exact duplicate
// entries. The affected logical root is quarantined for this pass.
func detectRemoteListingConflicts(items []provider.RemoteEntry, ignore *IgnoreMatcher, normalizeNFC bool) []PathIssue {
	seen := make(map[string]string, len(items))
	var order []string
	grouped := make(map[string][]string)
	for _, it := range items {
		rawRel := it.RelPath
		if strings.HasPrefix(path.Base(rawRel), swapTempPrefix) {
			continue
		}
		rel := NormalizeRelPathNFC(rawRel, normalizeNFC)
		if isReservedRemotePath(rel) {
			continue
		}
		if ignore != nil && ignore.skipScan(rel, it.IsDir) {
			continue
		}
		prev, exists := seen[rel]
		if !exists {
			seen[rel] = rawRel
			continue
		}
		if _, groupedAlready := grouped[rel]; !groupedAlready {
			order = append(order, rel)
			grouped[rel] = []string{prev}
		}
		dup := false
		for _, p := range grouped[rel] {
			if p == rawRel {
				dup = true
				break
			}
		}
		if !dup {
			grouped[rel] = append(grouped[rel], rawRel)
		}
	}

	issues := make([]PathIssue, 0, len(order))
	for _, rel := range order {
		paths := grouped[rel]
		if len(paths) > 1 {
			issues = append(issues, PathIssue{
				Kind:          PathIssueNFCConflict,
				RelPath:       rel,
				AffectedPaths: append([]string(nil), paths...),
				Reason:        fmt.Sprintf("远端存在多个名称在 NFC 规范化后相同的条目：%s（规范化后均为 %q）", quoteRelPaths(paths), rel),
				Suggestion:    "请重命名其中一个条目，使其规范化后的名称唯一；本轮已跳过这些路径及其子树，不会删除或覆盖任何一侧文件。",
			})
			continue
		}
		issues = append(issues, PathIssue{
			Kind:          PathIssueDuplicatePath,
			RelPath:       rel,
			AffectedPaths: append([]string(nil), paths...),
			Reason:        fmt.Sprintf("远端目录重复列出了同一路径 %q", paths[0]),
			Suggestion:    "请检查云端同名条目并删除或重命名重复项；本轮已跳过该路径及其子树，不会删除或覆盖任何一侧文件。",
		})
	}
	return issues
}

func quoteRelPaths(paths []string) string {
	quoted := make([]string, len(paths))
	for i, p := range paths {
		quoted[i] = fmt.Sprintf("%q", p)
	}
	return strings.Join(quoted, "、")
}

// retainQuarantinedRemoteEntries carries the cached state of quarantined
// subtrees into the new snapshot so persistence and diffing never observe the
// path as missing.
func retainQuarantinedRemoteEntries(out, existing map[string]RemoteEntry, issues []PathIssue) {
	if len(existing) == 0 || len(issues) == 0 {
		return
	}
	roots := make(map[string]string, len(issues))
	for _, issue := range issues {
		roots[issue.RelPath] = issue.Reason
	}
	for p, e := range existing {
		if _, present := out[p]; present {
			continue
		}
		if isQuarantinedRelPath(p, roots) {
			out[p] = e
		}
	}
}

// recoverRemoteSwaps resolves leftover overwrite staging files found while listing
// dir. A swap is the previous remote version of a file renamed aside before the
// replacement was published. When the baseline still points at the swap FID, the
// publication outcome is known: an existing target means the replacement was
// published and the swap can be removed, while a missing target means the rename
// leg was interrupted and the swap must be moved back.
//
// Swaps without a baseline FID match are only removed when every baseline file in
// the directory is still present; that proves no publication was left half-done.
// Otherwise the affected directory is reported as a PathIssue so the caller can
// quarantine it for this pass instead of guessing or aborting the whole scan.
//
// The returned map contains each consumed swap path mapped to the target path it
// was restored to (empty when the swap was deleted).
func recoverRemoteSwaps(
	ctx context.Context,
	backend provider.Backend,
	rawDir string,
	logicalDir string,
	listed []provider.RemoteEntry,
	baseline map[string]BaselineEntry,
	out map[string]RemoteEntry,
	sizeFilter FileSizeFilter,
	normalizeNFC bool,
) (map[string]string, []PathIssue, error) {
	swaps := make([]provider.RemoteEntry, 0, 1)
	current := make(map[string]bool, len(listed))
	for _, it := range listed {
		if strings.HasPrefix(path.Base(it.RelPath), swapTempPrefix) {
			swaps = append(swaps, it)
			continue
		}
		current[NormalizeRelPathNFC(it.RelPath, normalizeNFC)] = true
	}
	if len(swaps) == 0 {
		return nil, nil, nil
	}

	baselineByFID := make(map[string]BaselineEntry)
	baselineInDir := 0
	for p, b := range baseline {
		if ParentPath(p) != logicalDir || b.EntryType != EntryFile {
			continue
		}
		baselineInDir++
		if b.RemoteID != "" {
			baselineByFID[b.RemoteID] = b
		}
	}

	resolved := make(map[string]string, len(swaps))
	var unmatched []provider.RemoteEntry
	for _, it := range swaps {
		b, ok := baselineByFID[it.RemoteID]
		if !ok || ParentPath(b.RelPath) != logicalDir {
			unmatched = append(unmatched, it)
			continue
		}
		delete(out, b.RelPath)
		delete(out, it.RelPath)
		if current[b.RelPath] {
			if err := scanRemoteRetry(ctx, backend, func() error {
				return backend.Delete(ctx, it.RelPath)
			}); err != nil && !errors.Is(err, provider.ErrNotFound) {
				return nil, nil, fmt.Errorf("remove published remote swap %q (replacement %q kept): %w", it.RelPath, b.RelPath, err)
			}
			resolved[it.RelPath] = ""
			slog.Info("removed leftover remote swap", "path", it.RelPath, "replacement", b.RelPath)
			continue
		}
		targetRaw := path.Base(b.RelPath)
		if rawDir != "" {
			targetRaw = rawDir + "/" + targetRaw
		}
		if err := scanRemoteRetry(ctx, backend, func() error {
			return backend.Move(ctx, it.RelPath, targetRaw)
		}); err != nil {
			return nil, nil, fmt.Errorf("restore remote swap %q to %q: %w", it.RelPath, targetRaw, err)
		}
		out[b.RelPath] = remoteEntryFromListed(b.RelPath, targetRaw, it, sizeFilter)
		current[b.RelPath] = true
		resolved[it.RelPath] = b.RelPath
		slog.Warn("restored interrupted remote overwrite", "path", b.RelPath, "swap", it.RelPath)
	}
	if len(unmatched) == 0 {
		return resolved, nil, nil
	}

	missing := 0
	for p, b := range baseline {
		if ParentPath(p) != logicalDir || b.EntryType != EntryFile {
			continue
		}
		if !current[p] {
			missing++
		}
	}
	if baselineInDir == 0 || missing > 0 {
		paths := make([]string, 0, len(unmatched))
		for _, it := range unmatched {
			paths = append(paths, it.RelPath)
		}
		return resolved, []PathIssue{{
			Kind:          PathIssueUnresolvedSwap,
			RelPath:       logicalDir,
			AffectedPaths: paths,
			Reason:        fmt.Sprintf("远端存在未完成的覆盖暂存文件：%s，且无法确认其对应的目标文件（基线不完整）", quoteRelPaths(paths)),
			Suggestion:    "请先在云端恢复这些暂存文件或删除它们，再重新同步；本轮已跳过该目录及其子树，不会删除或覆盖任何一侧文件。",
		}}, nil
	}
	for _, it := range unmatched {
		if err := scanRemoteRetry(ctx, backend, func() error {
			return backend.Delete(ctx, it.RelPath)
		}); err != nil && !errors.Is(err, provider.ErrNotFound) {
			return nil, nil, fmt.Errorf("remove leftover remote swap %q: %w", it.RelPath, err)
		}
		delete(out, it.RelPath)
		resolved[it.RelPath] = ""
		slog.Info("removed leftover remote swap", "path", it.RelPath)
	}
	return resolved, nil, nil
}

func remoteEntryFromListed(rel, rawRel string, it provider.RemoteEntry, sizeFilter FileSizeFilter) RemoteEntry {
	etype := EntryFile
	sz := it.Size
	if it.IsDir {
		etype = EntryDir
		sz = 0
	}
	entry := RemoteEntry{
		LogicalSize:    it.LogicalSize,
		HasLogicalSize: it.HasLogicalSize,
		RelPath:        rel,
		RawRelPath:     rawPathIfDiff(rawRel, rel),
		EntryType:      etype,
		RemoteID:       it.RemoteID,
		RemoteParentID: it.ParentID,
		Size:           sz,
		ModTimeNs:      timeToUnixNano(it.ModTime),
		HashAlgo:       normalizeHashAlgo(it.HashAlgo),
		Hash:           it.Hash,
		ETag:           it.ETag,
	}
	entry.Skipped = !it.IsDir && sizeFilter.Excludes(entry.filterSize())
	return entry
}

func isReservedRemotePath(relPath string) bool {
	base := path.Base(relPath)
	if base == TrashDir || strings.HasPrefix(base, TempPrefix) || strings.HasPrefix(base, ".opensync-up-") {
		return true
	}
	for _, anc := range AncestorDirs(relPath) {
		ab := path.Base(anc)
		if ab == TrashDir || strings.HasPrefix(ab, TempPrefix) {
			return true
		}
	}
	return false
}

func timeToUnixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func normalizeHashAlgo(algo provider.HashAlgo) string {
	if algo == "" || algo == provider.HashNone {
		return ""
	}
	return strings.ToLower(string(algo))
}

func applyRemoteSizeLimit(entries map[string]RemoteEntry, sizeFilter FileSizeFilter) map[string]RemoteEntry {
	out := make(map[string]RemoteEntry, len(entries))
	for k, v := range entries {
		if v.EntryType != EntryDir && sizeFilter.Excludes(v.filterSize()) {
			v.Skipped = true
		}
		out[k] = v
	}
	return out
}
