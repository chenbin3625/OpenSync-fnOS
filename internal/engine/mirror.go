package engine

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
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
	collisions := make(map[string][]string)
	addCollision := func(key, a, b string) {
		existing := collisions[key]
		if a != "" && !slices.Contains(existing, a) {
			existing = append(existing, a)
		}
		if b != "" && !slices.Contains(existing, b) {
			existing = append(existing, b)
		}
		collisions[key] = existing
	}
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
			addCollision(key, pair.local, rel)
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
			addCollision(key, pair.remote, rel)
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
		if colliding := collisions[key]; len(colliding) > 0 {
			sort.Strings(colliding)
			for _, rel := range colliding {
				result.Conflicts = append(result.Conflicts, Conflict{
					RelPath: rel, ConflictType: ConflictTypePathQuarantine, ResolutionApplied: "skipped",
					Reason: "存在仅大小写不同的同名路径，目标端无法区分",
				})
			}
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
			if sourceType == EntryFile {
				if opts.MirrorVerifiedFiles != nil {
					equal = opts.MirrorVerifiedFiles[sourcePath]
				} else if !equal && !opts.Caps.CryptEnabled && !opts.Caps.CompressionEnabled && opts.Caps.RemoteHashUnreliable && loc.Hash != "" {
					if base, hasBase := baseline[sourcePath]; hasBase {
						equal = mirrorBaselineMatchesUnreliableRemote(base, loc, rem, provider.HashAlgo(loc.HashAlgo), loc.Hash, opts.Caps)
					}
				}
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
		key := pathKey(rel, fold)
		pair, present := paths[key]
		missing := !present || (fold && pair.local != rel && pair.remote != rel && len(collisions[key]) == 0)
		if missing && !isQuarantinedRelPath(rel, opts.Quarantine) {
			result.BaselineDeletes = append(result.BaselineDeletes, rel)
		}
	}
	sort.Strings(result.BaselineDeletes)
	slices.SortFunc(result.Actions, func(left, right Action) int {
		if left.Phase != right.Phase {
			return cmp.Compare(left.Phase, right.Phase)
		}
		leftDepth, rightDepth := PathDepth(left.RelPath), PathDepth(right.RelPath)
		if leftDepth != rightDepth {
			switch left.Phase {
			case PhaseMirrorRemove, PhaseRmdir:
				return cmp.Compare(rightDepth, leftDepth)
			case PhaseMkdir, PhaseMirrorMkdir:
				return cmp.Compare(leftDepth, rightDepth)
			}
		}
		return cmp.Compare(left.RelPath, right.RelPath)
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

func mirrorBaselineMatchesUnreliableRemote(base BaselineEntry, loc LocalEntry, rem RemoteEntry, algo provider.HashAlgo, localSum string, caps ProviderCaps) bool {
	if base.EntryType != EntryFile || loc.Size != rem.Size {
		return false
	}
	if loc.Size != base.Size || base.LocalHash == "" || !hashAlgoCompatible(string(algo), base.LocalHashAlgo) || !strings.EqualFold(localSum, base.LocalHash) {
		return false
	}
	if rem.Size != base.RemoteSize {
		return false
	}
	if base.RemoteHash == "" || rem.Hash == "" || !hashAlgoCompatible(rem.HashAlgo, base.RemoteHashAlgo) || !strings.EqualFold(rem.Hash, base.RemoteHash) {
		return false
	}
	if base.RemoteETag != "" && rem.ETag != "" && rem.ETag != base.RemoteETag {
		return false
	}
	if caps.HasFileID {
		return base.RemoteID != "" && rem.RemoteID != "" && rem.RemoteID == base.RemoteID
	}
	return (base.RemoteETag != "" && rem.ETag == base.RemoteETag) ||
		(base.RemoteModTimeNs != 0 && mtimeEqual(rem.ModTimeNs, base.RemoteModTimeNs, caps.ModTimeWindowSec))
}

func verifyMirrorFiles(ctx context.Context, root *os.Root, backend provider.Backend, baseline map[string]BaselineEntry, local map[string]LocalEntry, remote map[string]RemoteEntry, caps ProviderCaps, taskLimit, globalLimit *BandwidthLimiter) (map[string]bool, error) {
	verified := make(map[string]bool)
	transformed := caps.CryptEnabled || caps.CompressionEnabled
	type verifyJob struct {
		rel               string
		loc               LocalEntry
		rem               RemoteEntry
		base              BaselineEntry
		hasBase           bool
		algo              provider.HashAlgo
		sum               string
		fromRemoteContent bool
	}
	var jobs []verifyJob
	for rel, loc := range local {
		rem, ok := remote[rel]
		if !ok || loc.Skipped || rem.Skipped || loc.EntryType != EntryFile || rem.EntryType != EntryFile {
			continue
		}
		if !transformed {
			if loc.Size != rem.Size {
				continue
			}
			if loc.Size == 0 {
				verified[rel] = true
				continue
			}
		}
		algo := provider.HashAlgo(rem.HashAlgo)
		sum := rem.Hash
		fromRemoteContent := transformed || sum == "" || !isSupportedHashAlgo(algo)
		if fromRemoteContent {
			algo = provider.HashSHA256
			sum = ""
		}
		base, hasBase := baseline[rel]
		jobs = append(jobs, verifyJob{
			rel:               rel,
			loc:               loc,
			rem:               rem,
			base:              base,
			hasBase:           hasBase,
			algo:              algo,
			sum:               sum,
			fromRemoteContent: fromRemoteContent,
		})
	}
	if len(jobs) == 0 {
		return verified, nil
	}
	type verifyOutcome struct {
		done          bool
		match         bool
		logicalSHA256 string
		algo          provider.HashAlgo
		localSum      string
	}
	outcomes := make([]verifyOutcome, len(jobs))
	workers := remoteListConcurrency(backend, backend.Capabilities())
	if workers > len(jobs) {
		workers = len(jobs)
	}
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobCh := make(chan int)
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
	runJob := func(idx int) error {
		job := jobs[idx]
		sum := job.sum
		out := verifyOutcome{algo: job.algo}
		if job.fromRemoteContent {
			fingerprint, size, err := readMirrorRemoteFingerprint(workerCtx, backend, job.rem, taskLimit, globalLimit)
			if err != nil {
				return err
			}
			sum = fingerprint
			out.logicalSHA256 = sum
			if size != job.loc.Size {
				outcomes[idx] = out
				return nil
			}
		}
		localPath := filepath.FromSlash(job.loc.ActualPath())
		localSum, stable, err := computeVerifiedFileHash(workerCtx, root, localPath, job.algo, job.loc.Size, job.loc.ModTimeNs)
		if err != nil {
			return fmt.Errorf("读取本地镜像文件 %q 内容: %w", job.rel, err)
		}
		info, err := root.Lstat(localPath)
		if err != nil {
			return err
		}
		if !stable || !MatchesLocalVersion(job.loc, info) {
			return fmt.Errorf("本地镜像文件 %q 在扫描后发生变更", job.rel)
		}
		equal := strings.EqualFold(localSum, sum)
		if !equal && !job.fromRemoteContent && caps.RemoteHashUnreliable && job.hasBase {
			equal = mirrorBaselineMatchesUnreliableRemote(job.base, job.loc, job.rem, job.algo, localSum, caps)
		}
		out.done = true
		out.match = equal
		out.localSum = localSum
		outcomes[idx] = out
		return nil
	}
	if workers <= 1 {
		for idx := range jobs {
			if err := runJob(idx); err != nil {
				return nil, err
			}
		}
	} else {
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for idx := range jobCh {
					if workerCtx.Err() != nil {
						return
					}
					if err := runJob(idx); err != nil {
						fail(err)
						return
					}
				}
			}()
		}
	sendLoop:
		for idx := range jobs {
			select {
			case <-workerCtx.Done():
				break sendLoop
			case jobCh <- idx:
			}
		}
		close(jobCh)
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}
	for idx, job := range jobs {
		out := outcomes[idx]
		if out.logicalSHA256 != "" {
			rem := remote[job.rel]
			rem.LogicalSHA256 = out.logicalSHA256
			remote[job.rel] = rem
		}
		if out.done {
			verified[job.rel] = out.match
			loc := local[job.rel]
			loc.HashAlgo, loc.Hash = string(out.algo), out.localSum
			local[job.rel] = loc
		}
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
	var jobs []RemoteEntry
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
		hasStrongETag := etag != "" && !strings.HasPrefix(etag, "W/")
		hasValidHash := entry.Hash != "" && isSupportedHashAlgo(provider.HashAlgo(entry.HashAlgo))
		if hasStrongETag || hasValidHash {
			continue
		}
		jobs = append(jobs, entry)
	}
	if len(jobs) == 0 {
		return nil
	}
	sums := make([]string, len(jobs))
	workers := remoteListConcurrency(backend, backend.Capabilities())
	if workers > len(jobs) {
		workers = len(jobs)
	}
	if workers <= 1 {
		for idx, entry := range jobs {
			sum, _, err := readMirrorRemoteFingerprint(ctx, backend, entry, taskLimit, globalLimit)
			if err != nil {
				return err
			}
			sums[idx] = sum
		}
	} else {
		workerCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		jobCh := make(chan int)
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
		for range workers {
			go func() {
				defer wg.Done()
				for idx := range jobCh {
					if workerCtx.Err() != nil {
						return
					}
					sum, _, err := readMirrorRemoteFingerprint(workerCtx, backend, jobs[idx], taskLimit, globalLimit)
					if err != nil {
						fail(err)
						return
					}
					sums[idx] = sum
				}
			}()
		}
	sendLoop:
		for idx := range jobs {
			select {
			case <-workerCtx.Done():
				break sendLoop
			case jobCh <- idx:
			}
		}
		close(jobCh)
		wg.Wait()
		if firstErr != nil {
			return firstErr
		}
	}
	for idx, entry := range jobs {
		cur := remote[entry.RelPath]
		cur.LogicalSHA256 = sums[idx]
		remote[entry.RelPath] = cur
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
	if upload {
		for parent, missing := range parents {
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
		}
		return nil
	}
	dirKeys := make([]string, 0, len(parents))
	batch := make([]bfsRemoteDir, 0, len(parents))
	for parent := range parents {
		dirKeys = append(dirKeys, parent)
		batch = append(batch, bfsRemoteDir{rawDir: s.actualRemotePath(parent), logicalDir: parent})
	}
	listed, err := listRemoteDirBatch(provider.WithFreshMetadata(s.execCtx), s.backend, batch, remoteListConcurrency(s.backend, s.caps))
	if err != nil {
		return fmt.Errorf("清理前无法核对镜像源目录: %w", err)
	}
	for i, entries := range listed {
		parent := dirKeys[i]
		missing := parents[parent]
		normalized, err := normalizeListedItems(batch[i].rawDir, entries, s.caps, true)
		if err != nil {
			return err
		}
		for _, entry := range normalized {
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
