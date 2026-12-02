package engine

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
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
	maxFileSizeBytes ...int64,
) (entries map[string]RemoteEntry, nextCursor string, err error) {
	var maxBytes int64
	if len(maxFileSizeBytes) > 0 && maxFileSizeBytes[0] > 0 {
		maxBytes = maxFileSizeBytes[0]
	}
	entries, nextCursor, _, err = scanRemote(ctx, backend, ignore, existing, cursor, allowMissingRoot, maxBytes)
	return entries, nextCursor, err
}

func scanRemote(
	ctx context.Context,
	backend provider.Backend,
	ignore *IgnoreMatcher,
	existing map[string]RemoteEntry,
	cursor string,
	allowMissingRoot bool,
	maxBytes int64,
) (entries map[string]RemoteEntry, nextCursor string, full bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, "", false, err
	}
	caps := backend.Capabilities()

	// Fast path: incremental Delta/Changes sync when cursor is present.
	if caps.SupportsDelta && cursor != "" {
		changes, deltaNext, resetRequired, deltaErr := backend.DeltaList(ctx, cursor)
		if deltaErr != nil {
			if !errors.Is(deltaErr, provider.ErrCursorExpired) {
				return nil, cursor, false, deltaErr
			}
			// Expired cursor triggers full BFS fallback below.
			resetRequired = true
		}
		if !resetRequired {
			merged, needFull := applyDeltaChanges(existing, changes, ignore, maxBytes)
			if !needFull {
				if deltaNext == "" {
					deltaNext = cursor
				}
				return merged, deltaNext, false, nil
			}
		}
	}

	// Start the cursor before listing so changes during BFS remain replayable.
	if caps.SupportsDelta {
		_, initCursor, resetRequired, deltaErr := backend.DeltaList(ctx, "")
		if deltaErr != nil {
			if errors.Is(deltaErr, provider.ErrAuthExpired) {
				return nil, "", false, deltaErr
			}
			// Non-auth cursor initialization failure degrades cleanly to BFS next run.
		} else if !resetRequired {
			nextCursor = initCursor
		}
	}

	entries, err = scanRemoteFullBFS(ctx, backend, caps, ignore, allowMissingRoot, maxBytes)
	if err != nil {
		return nil, "", false, err
	}
	return entries, nextCursor, true, nil
}

func applyDeltaChanges(
	existing map[string]RemoteEntry,
	changes []provider.DeltaChange,
	ignore *IgnoreMatcher,
	maxFileSizeBytes int64,
) (map[string]RemoteEntry, bool /* needFullRescan */) {
	out := make(map[string]RemoteEntry, len(existing))
	idToPath := make(map[string]string, len(existing))
	ignoredIDToPath := make(map[string]string)
	rootParentIDs := make(map[string]bool)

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
		if isReservedRemotePath(p) || (ignore != nil && ignore.Match(p, e.EntryType == EntryDir)) {
			if e.RemoteID != "" {
				ignoredIDToPath[e.RemoteID] = p
			}
			continue
		}
		e.RelPath = p
		if e.EntryType != EntryDir && maxFileSizeBytes > 0 && e.Size > maxFileSizeBytes {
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

	resolveParentJoin := func(parentID, name string) (string, bool) {
		if name == "" || parentID == "" {
			return "", false
		}
		if parentRel, ok := idToPath[parentID]; ok && parentRel != "" {
			return parentRel + "/" + name, true
		}
		if parentRel, ok := ignoredIDToPath[parentID]; ok && parentRel != "" {
			return parentRel + "/" + name, true
		}
		if rootParentIDs[parentID] {
			return name, true
		}
		return "", false
	}

	resolveChangePath := func(ch provider.DeltaChange) string {
		if ch.RelPath != "" {
			return ch.RelPath
		}
		if ch.Deleted {
			if ch.RemoteID != "" {
				if p, ok := idToPath[ch.RemoteID]; ok && p != "" {
					return p
				}
				if p, ok := ignoredIDToPath[ch.RemoteID]; ok && p != "" {
					return p
				}
			}
			if rel, ok := resolveParentJoin(ch.ParentID, ch.Name); ok {
				return rel
			}
			return ""
		}
		if ch.ParentID != "" && ch.Name != "" {
			if rel, ok := resolveParentJoin(ch.ParentID, ch.Name); ok {
				return rel
			}
			// Defer to subsequent pass so a parent dir created in the same batch can register first.
			return ""
		}
		if ch.RemoteID != "" {
			if p, ok := idToPath[ch.RemoteID]; ok && p != "" {
				return p
			}
			if p, ok := ignoredIDToPath[ch.RemoteID]; ok && p != "" {
				return p
			}
		}
		return ""
	}

	applied := make([]bool, len(changes))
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

			rel := resolveChangePath(ch)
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
				continue
			}

			etype := EntryFile
			if strings.EqualFold(ch.EntryType, string(EntryDir)) {
				etype = EntryDir
			}

			var prevParentID string
			if existingAtRel, ok := out[rel]; ok {
				if existingAtRel.RemoteID != "" && ch.RemoteID != "" && existingAtRel.RemoteID != ch.RemoteID {
					return nil, true
				}
				prevParentID = existingAtRel.RemoteParentID
			}

			// Handle remote rename/move identified by stable RemoteID.
			if ch.RemoteID != "" {
				if oldPath, existed := idToPath[ch.RemoteID]; existed && oldPath != rel {
					oldEntry, hasOld := out[oldPath]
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
							child.RelPath = newChildPath
							if !isReservedRemotePath(newChildPath) && (ignore == nil || !ignore.Match(newChildPath, child.EntryType == EntryDir)) {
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
				}
			}

			if isReservedRemotePath(rel) || (ignore != nil && ignore.Match(rel, etype == EntryDir)) {
				delete(out, rel)
				if ch.RemoteID != "" {
					delete(idToPath, ch.RemoteID)
					ignoredIDToPath[ch.RemoteID] = rel
				}
				continue
			}

			// Ensure ancestor directory records exist for newly introduced nested paths.
			for _, anc := range AncestorDirs(rel) {
				if _, ok := out[anc]; !ok {
					out[anc] = RemoteEntry{
						RelPath:   anc,
						EntryType: EntryDir,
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
				EntryType:      etype,
				RemoteID:       ch.RemoteID,
				RemoteParentID: remoteParentID,
				Size:           sz,
				ModTimeNs:      timeToUnixNano(ch.ModTime),
				HashAlgo:       normalizeHashAlgo(ch.HashAlgo),
				Hash:           ch.Hash,
				ETag:           ch.ETag,
				Skipped:        etype == EntryFile && maxFileSizeBytes > 0 && sz > maxFileSizeBytes,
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

func scanRemoteFullBFS(
	ctx context.Context,
	backend provider.Backend,
	caps provider.Capabilities,
	ignore *IgnoreMatcher,
	allowMissingRoot bool,
	maxFileSizeBytes int64,
) (map[string]RemoteEntry, error) {
	out := make(map[string]RemoteEntry)
	queue := []string{""}
	visited := map[string]bool{"": true}

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir := queue[0]
		queue = queue[1:]

		rawItems, err := backend.List(ctx, dir)
		if err != nil {
			if dir == "" && allowMissingRoot && errors.Is(err, provider.ErrNotFound) {
				return out, nil
			}
			return nil, fmt.Errorf("list remote %q: %w", dir, err)
		}

		filtered := make([]provider.RemoteEntry, 0, len(rawItems))
		for _, it := range rawItems {
			if provider.IsGoogleVirtualDoc(it.MimeType) {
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

		if caps.AllowsDuplicateName && len(filtered) > 1 {
			filtered, _ = provider.DeduplicateGDriveEntries(filtered)
		}

		for _, it := range filtered {
			rel := it.RelPath
			if _, exists := out[rel]; exists {
				return nil, fmt.Errorf("duplicate remote path %q", rel)
			}
			if strings.HasPrefix(path.Base(rel), swapTempPrefix) {
				return nil, fmt.Errorf("unresolved remote swap at %q; recover it before syncing", rel)
			}
			if isReservedRemotePath(rel) {
				continue
			}
			if ignore != nil && ignore.Match(rel, it.IsDir) {
				continue
			}
			etype := EntryFile
			sz := it.Size
			if it.IsDir {
				etype = EntryDir
				sz = 0
			}

			out[rel] = RemoteEntry{
				RelPath:        rel,
				EntryType:      etype,
				RemoteID:       it.RemoteID,
				RemoteParentID: it.ParentID,
				Size:           sz,
				ModTimeNs:      timeToUnixNano(it.ModTime),
				HashAlgo:       normalizeHashAlgo(it.HashAlgo),
				Hash:           it.Hash,
				ETag:           it.ETag,
				Skipped:        !it.IsDir && maxFileSizeBytes > 0 && sz > maxFileSizeBytes,
			}

			if it.IsDir && !visited[rel] {
				visited[rel] = true
				queue = append(queue, rel)
			}
		}
	}

	return out, nil
}

func isReservedRemotePath(relPath string) bool {
	base := path.Base(relPath)
	if base == TrashDir || strings.HasPrefix(base, TempPrefix) || strings.HasPrefix(base, ".fncloudsync-up-") {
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
