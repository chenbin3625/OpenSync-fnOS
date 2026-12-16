package engine

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func computeMirrorDiff(baseline map[string]BaselineEntry, local map[string]LocalEntry, remote map[string]RemoteEntry, opts DiffOptions) DiffResult {
	upload := opts.Mode == ModeMirrorUpload
	fold := upload && opts.Caps.CaseInsensitive
	type mirrorPath struct {
		local, remote string
	}
	paths := make(map[string]mirrorPath, max(len(local), len(remote)))
	blocked := make(map[string]bool)
	protectedDirs := make(map[string]bool)
	traversalDirs := make(map[string]bool)
	collisions := make(map[string]bool)
	protectAncestors := func(key string) {
		for parent := ParentPath(key); parent != ""; parent = ParentPath(parent) {
			protectedDirs[parent] = true
		}
	}
	protect := func(key string) {
		blocked[key] = true
		protectAncestors(key)
	}
	checkEntry := func(key, rel string, skipped, isDir bool) {
		if skipped || isReservedRemotePath(rel) || opts.Ignore.skipScan(rel, isDir) {
			protect(key)
		} else if isDir && opts.Ignore.Match(rel, true) {
			traversalDirs[key] = true
			protectAncestors(key)
		}
	}
	for rel := range opts.Quarantine {
		protect(pathKey(rel, fold))
	}
	for rel, entry := range local {
		key := pathKey(rel, fold)
		pair := paths[key]
		if pair.local != "" {
			collisions[key] = true
			protect(key)
		}
		pair.local = rel
		paths[key] = pair
		checkEntry(key, rel, entry.Skipped, entry.EntryType == EntryDir)
	}
	for rel, entry := range remote {
		key := pathKey(rel, fold)
		pair := paths[key]
		if pair.remote != "" {
			collisions[key] = true
			protect(key)
		}
		pair.remote = rel
		paths[key] = pair
		checkEntry(key, rel, entry.Skipped, entry.EntryType == EntryDir)
	}
	keys := make([]string, 0, len(paths))
	for key := range paths {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var result DiffResult
	var deletes []Action
	targetFiles := make(map[string]BaselineEntry)
	replacements := make(map[string]bool)
	pendingParents := make(map[string]Action)
	sourceCount := 0
	for _, key := range keys {
		pair := paths[key]
		loc, rem := local[pair.local], remote[pair.remote]
		if collisions[key] {
			result.Conflicts = append(result.Conflicts, Conflict{
				RelPath: key, ConflictType: ConflictTypePathQuarantine, ResolutionApplied: "skipped",
				Reason: "存在仅大小写不同的同名路径，目标端无法区分",
			})
		}
		if blocked[""] || blocked[key] {
			continue
		}
		deferred, replace := false, false
		for parent := ParentPath(key); parent != ""; parent = ParentPath(parent) {
			deferred = deferred || blocked[parent]
			replace = replace || replacements[parent]
		}
		if deferred {
			continue
		}

		sourcePath, targetPath := pair.remote, pair.local
		sourceType, targetType := rem.EntryType, loc.EntryType
		sourceSize, targetSize := rem.Size, loc.Size
		if upload {
			sourcePath, targetPath = pair.local, pair.remote
			sourceType, targetType = loc.EntryType, rem.EntryType
			sourceSize, targetSize = loc.Size, rem.Size
		}
		// A directory traversed only for a negated rule must never be
		// deleted or replaced just because it is absent on the other side.
		if traversalDirs[key] {
			if sourceType == EntryFile || targetType == EntryFile || sourcePath != "" && targetPath != "" && sourcePath != targetPath {
				blocked[key] = true
				continue
			}
			if sourcePath == "" || targetPath != "" {
				continue
			}
		} else if sourcePath != "" {
			sourceCount++
		}
		if targetType == EntryFile {
			targetFiles[targetPath] = BaselineEntry{EntryType: EntryFile}
		}
		if !replace && sourcePath != "" && targetPath != "" && (sourcePath != targetPath || sourceType != targetType) {
			if protectedDirs[key] {
				blocked[key] = true
				result.Conflicts = append(result.Conflicts, Conflict{
					RelPath: sourcePath, ConflictType: ConflictTypeTypeMismatch, ResolutionApplied: "skipped",
					Reason: "同名路径包含排除项，无法替换目录",
				})
				continue
			}
			replacements[key] = true
			replace = true
		}

		if targetPath != "" && (sourcePath == "" || replace) {
			if targetType != EntryDir || !protectedDirs[key] {
				action := localFileDeleteAction(targetPath, targetSize, opts.DeletePolicy)
				if targetType == EntryDir {
					action.Type = ActionDeleteLocal
					action.Phase = PhaseRmdir
					action.EntryType = EntryDir
				}
				if upload {
					action.Type = ActionDeleteRemote
				}
				if replace {
					action.Phase = PhaseMirrorRemove
				}
				result.Actions = append(result.Actions, action)
				deletes = append(deletes, action)
			}
		}
		if sourcePath == "" {
			continue
		}

		if targetPath != "" && !replace {
			equal := sourceType == EntryDir || sameFileContent(loc, rem, opts.Caps)
			if sourceType == EntryFile && opts.MirrorVerifiedFiles != nil {
				equal = opts.MirrorVerifiedFiles[sourcePath]
			}
			if equal {
				prev, hasPrev := baseline[sourcePath]
				current := mergeBaseline(sourcePath, prev, hasPrev, loc, rem, opts.Now)
				current.SyncedAt = prev.SyncedAt
				if !hasPrev || current != prev {
					current.SyncedAt = opts.Now.Unix()
					result.BaselineUpdates = append(result.BaselineUpdates, current)
				}
				continue
			}
		}

		action := Action{RelPath: sourcePath, EntryType: sourceType, Size: sourceSize}
		if sourceType == EntryDir {
			action.Type, action.Phase = ActionMkdirLocal, PhaseMkdir
			if upload {
				action.Type = ActionMkdirRemote
			}
			if replace {
				action.Phase = PhaseMirrorMkdir
			}
		} else {
			action.Type, action.Phase = ActionDownload, PhaseTransfer
			if upload {
				action.Type = ActionUpload
			}
			if replace {
				action.Phase = PhaseMirrorTransfer
			}
			action.Overwrite = targetPath != "" && !replace
		}
		if traversalDirs[key] {
			pendingParents[sourcePath] = action
			continue
		}
		// Create excluded parents only for an actual included descendant.
		if len(pendingParents) > 0 {
			for parent := ParentPath(sourcePath); parent != ""; parent = ParentPath(parent) {
				if mkdir, ok := pendingParents[parent]; ok {
					result.Actions = append(result.Actions, mkdir)
					delete(pendingParents, parent)
				}
			}
		}
		result.Actions = append(result.Actions, action)
	}
	for rel := range baseline {
		if _, present := paths[pathKey(rel, fold)]; !present && !isQuarantinedRelPath(rel, opts.Quarantine) {
			result.BaselineDeletes = append(result.BaselineDeletes, rel)
		}
	}
	sort.Strings(result.BaselineDeletes)
	sort.Slice(result.Actions, func(i, j int) bool {
		left, right := result.Actions[i], result.Actions[j]
		if left.Phase != right.Phase {
			return left.Phase < right.Phase
		}
		leftDepth, rightDepth := PathDepth(left.RelPath), PathDepth(right.RelPath)
		if leftDepth != rightDepth {
			switch left.Phase {
			case PhaseMirrorRemove, PhaseRmdir:
				return leftDepth > rightDepth
			case PhaseMkdir, PhaseMirrorMkdir:
				return leftDepth < rightDepth
			}
		}
		return left.RelPath < right.RelPath
	})
	checkDeleteGuards(&result, targetFiles, deletes, opts)
	if !opts.DisableDeleteGuards && !result.CircuitOpen {
		if len(deletes) > 0 && sourceCount == 0 {
			result.CircuitOpen = true
			result.CircuitReason = "镜像源目录在同步范围内为空，请确认目标目录清理计划"
		} else if opts.MirrorPending {
			for _, action := range result.Actions {
				if len(deletes) > 0 || action.Overwrite {
					result.CircuitOpen = true
					result.CircuitReason = "首次镜像同步将删除或覆盖目标端内容，请确认执行计划"
					break
				}
			}
		}
	}
	return result
}

func verifyMirrorFiles(ctx context.Context, root *os.Root, backend provider.Backend, local map[string]LocalEntry, remote map[string]RemoteEntry, caps ProviderCaps, taskLimit, globalLimit *BandwidthLimiter) (map[string]bool, error) {
	verified := make(map[string]bool)
	transformed := caps.CryptEnabled || caps.CompressionEnabled
	for rel, loc := range local {
		rem, ok := remote[rel]
		if !ok || loc.Skipped || rem.Skipped || loc.EntryType != EntryFile || rem.EntryType != EntryFile {
			continue
		}
		if !transformed && loc.Size != rem.Size {
			continue
		}
		algo := provider.HashAlgo(rem.HashAlgo)
		sum := rem.Hash
		if transformed || sum == "" || !isSupportedHashAlgo(algo) {
			algo = provider.HashSHA256
			fingerprint, size, err := readMirrorRemoteFingerprint(ctx, backend, rem, taskLimit, globalLimit)
			if err != nil {
				return nil, err
			}
			sum = fingerprint
			rem.LogicalSHA256 = sum
			remote[rel] = rem
			if size != loc.Size {
				continue
			}
		}
		localPath := filepath.FromSlash(loc.ActualPath())
		localSum, stable, err := computeVerifiedFileHash(ctx, root, localPath, algo, loc.Size, loc.ModTimeNs)
		if err != nil {
			return nil, fmt.Errorf("读取本地镜像文件 %q 内容: %w", rel, err)
		}
		info, err := root.Lstat(localPath)
		if err != nil {
			return nil, err
		}
		if !stable || !MatchesLocalVersion(loc, info) {
			return nil, fmt.Errorf("本地镜像文件 %q 在扫描后发生变更", rel)
		}
		verified[rel] = strings.EqualFold(localSum, sum)
		loc.HashAlgo, loc.Hash = string(algo), localSum
		local[rel] = loc
	}
	return verified, nil
}

func readMirrorRemoteFingerprint(ctx context.Context, backend provider.Backend, entry RemoteEntry, taskLimit, globalLimit *BandwidthLimiter) (string, int64, error) {
	ctx = provider.WithFreshMetadata(ctx)
	actual := entry.ActualPath()
	var sum string
	var size int64
	err := scanRemoteRetry(ctx, backend, func() error {
		var readErr error
		sum, size, readErr = hashRemoteContent(ctx, backend, actual, provider.HashSHA256, taskLimit, globalLimit)
		return readErr
	})
	if err != nil {
		return "", 0, fmt.Errorf("读取镜像文件 %q 内容: %w", entry.RelPath, err)
	}
	version := observedRemoteVersion(entry)
	if err := provider.CheckRemoteVersion(ctx, backend, actual, &version); err != nil {
		return "", 0, err
	}
	return sum, size, nil
}

func fingerprintMirrorPlan(ctx context.Context, backend provider.Backend, actions []Action, remote map[string]RemoteEntry, taskLimit, globalLimit *BandwidthLimiter) error {
	for _, action := range actions {
		switch action.Type {
		case ActionDeleteRemote:
		case ActionUpload, ActionDownload:
			if !action.Overwrite && action.Phase != PhaseMirrorTransfer {
				continue
			}
		default:
			continue
		}
		entry := remote[action.RelPath]
		if entry.EntryType != EntryFile || entry.Skipped || entry.LogicalSHA256 != "" {
			continue
		}
		etag := strings.TrimSpace(entry.ETag)
		if etag != "" && !strings.HasPrefix(etag, "W/") ||
			etag == "" && entry.Hash != "" && isSupportedHashAlgo(provider.HashAlgo(entry.HashAlgo)) {
			continue
		}
		sum, _, err := readMirrorRemoteFingerprint(ctx, backend, entry, taskLimit, globalLimit)
		if err != nil {
			return err
		}
		entry.LogicalSHA256 = sum
		remote[action.RelPath] = entry
	}
	return nil
}

func (s *execState) verifyMirrorCleanup(files, dirs []queuedAction) error {
	upload := s.task.Mode == ModeMirrorUpload
	fold := upload && s.caps.CaseInsensitive
	parents := make(map[string]map[string]bool)
	for _, actions := range [][]queuedAction{files, dirs} {
		for _, item := range actions {
			missing := item.action.RelPath
			parent := ParentPath(missing)
			for parent != "" {
				if upload && s.localSnap[parent].EntryType == EntryDir || !upload && s.remoteSnap[parent].EntryType == EntryDir {
					break
				}
				missing, parent = parent, ParentPath(parent)
			}
			if parents[parent] == nil {
				parents[parent] = make(map[string]bool)
			}
			parents[parent][pathKey(missing, fold)] = true
		}
	}
	for parent, missing := range parents {
		if upload {
			actual := s.actualLocalPath(parent)
			if actual == "" {
				actual = "."
			}
			entries, err := fs.ReadDir(s.localRoot.FS(), actual)
			if err != nil {
				return fmt.Errorf("清理前无法核对镜像源目录 %q: %w", parent, err)
			}
			for _, entry := range entries {
				rel := NormalizeRelPathNFC(path.Join(parent, entry.Name()), s.task.NormalizeNFC)
				if missing[pathKey(rel, fold)] {
					return fmt.Errorf("清理前发现镜像源路径 %q 已出现，请重新同步", rel)
				}
			}
			continue
		}
		actual := s.actualRemotePath(parent)
		var entries []provider.RemoteEntry
		if err := scanRemoteRetry(s.execCtx, s.backend, func() error {
			var err error
			entries, err = s.backend.List(provider.WithFreshMetadata(s.execCtx), actual)
			return err
		}); err != nil {
			return fmt.Errorf("清理前无法核对镜像源目录 %q: %w", parent, err)
		}
		entries, err := normalizeListedItems(actual, entries, s.caps, true)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			rel := NormalizeRelPathNFC(path.Join(parent, entry.Name), s.task.NormalizeNFC)
			if missing[rel] {
				return fmt.Errorf("清理前发现镜像源路径 %q 已出现，请重新同步", rel)
			}
		}
	}
	return nil
}

func (s *execState) prepareMirrorDownloads(actions []queuedAction) string {
	s.preparedDownloads = make(map[string]stagedDownload, len(actions))
	for _, qa := range actions {
		rel := qa.action.RelPath
		parent := ParentPath(rel)
		for parent != "" && s.localSnap[parent].EntryType != EntryDir {
			parent = ParentPath(parent)
		}
		dirName := filepath.FromSlash(s.actualLocalPath(parent))
		started := time.Now()
		s.setActionState(qa.id, "running", "")
		err := s.execWithRetry(func() error {
			staged, err := s.stageDownload(rel, dirName)
			if err != nil {
				return err
			}
			if err := s.verifyRemoteVersion(rel); err != nil {
				_ = s.localRoot.Remove(staged.name)
				return err
			}
			s.preparedDownloads[rel] = staged
			return nil
		})
		if err != nil {
			s.failAction(qa, started, err)
			return rel
		}
	}
	return ""
}

func (s *execState) verifyMirrorReplacementSources(directories, transfers []queuedAction) error {
	if s.task.Mode == ModeMirrorDownload {
		for _, qa := range directories {
			if err := s.verifyRemoteVersion(qa.action.RelPath); err != nil {
				return err
			}
		}
		return nil
	}
	for _, actions := range [][]queuedAction{directories, transfers} {
		for _, qa := range actions {
			if err := s.verifyLocalVersion(qa.action.RelPath, false, false); err != nil {
				return err
			}
		}
	}
	return nil
}
