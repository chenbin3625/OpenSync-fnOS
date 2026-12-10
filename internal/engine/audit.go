package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Audit statuses describe one file-level content verification result.
const (
	AuditItemMatch        = "match"
	AuditItemMismatch     = "mismatch"
	AuditItemUnverifiable = "unverifiable"
	AuditItemSkipped      = "skipped"
	AuditItemError        = "error"
)

var (
	ErrAuditUnsupported = errors.New("audit store is not supported")
	ErrAuditNotRunning  = errors.New("hash audit is not running")
)

const (
	auditItemBatchSize     = 200
	auditProgressInterval  = 750 * time.Millisecond
	auditMaxItemPageSize   = 200
	auditDefaultItemPage   = 50
	auditDefaultRunListMax = 30
)

// AuditRun is the persisted summary of an on-demand full content-hash audit.
type AuditRun struct {
	ID                string `json:"id"`
	TaskID            string `json:"task_id"`
	TriggerType       string `json:"trigger_type"`
	Status            string `json:"status"`
	TotalFiles        int    `json:"total_files"`
	ProcessedFiles    int    `json:"processed_files"`
	MatchedFiles      int    `json:"matched_files"`
	MismatchFiles     int    `json:"mismatch_files"`
	UnverifiableFiles int    `json:"unverifiable_files"`
	SkippedFiles      int    `json:"skipped_files"`
	ErrorFiles        int    `json:"error_files"`
	LocalHashAlgo     string `json:"local_hash_algo"`
	ErrorSummary      string `json:"error_summary"`
	StartedAt         int64  `json:"started_at"`
	FinishedAt        int64  `json:"finished_at"`
}

// AuditItem is one file-level result. Baseline and current evidence are kept on
// separate fields so plaintext and ciphertext are never cross-compared.
type AuditItem struct {
	ID                     int64  `json:"id"`
	RunID                  string `json:"run_id"`
	TaskID                 string `json:"task_id"`
	RelPath                string `json:"rel_path"`
	Status                 string `json:"status"`
	Reason                 string `json:"reason"`
	Size                   int64  `json:"size"`
	LocalHashAlgo          string `json:"local_hash_algo"`
	LocalHash              string `json:"local_hash"`
	BaselineLocalHashAlgo  string `json:"baseline_local_hash_algo"`
	BaselineLocalHash      string `json:"baseline_local_hash"`
	RemoteHashAlgo         string `json:"remote_hash_algo"`
	RemoteHash             string `json:"remote_hash"`
	BaselineRemoteHashAlgo string `json:"baseline_remote_hash_algo"`
	BaselineRemoteHash     string `json:"baseline_remote_hash"`
	RemoteETag             string `json:"remote_etag"`
	BaselineRemoteETag     string `json:"baseline_remote_etag"`
	CreatedAt              int64  `json:"created_at"`
}

// AuditStore is the optional StateStore extension used by the scheduler to run
// audits independently of normal sync runs.
type AuditStore interface {
	CreateAuditRun(ctx context.Context, run AuditRun) error
	UpdateAuditRunProgress(ctx context.Context, runID string, total, processed, matched, mismatch, unverifiable, skipped, failed int) error
	FinalizeAuditRun(ctx context.Context, run AuditRun) error
	AppendAuditItems(ctx context.Context, items []AuditItem) error
	ListAuditRuns(ctx context.Context, taskID string, limit int) ([]AuditRun, error)
	LatestAuditRun(ctx context.Context, taskID string) (AuditRun, bool, error)
	GlobalAuditInterval(ctx context.Context) (time.Duration, error)
}

type auditLocalEntry struct {
	RelPath   string
	IsDir     bool
	Size      int64
	ModTimeNs int64
	HashAlgo  provider.HashAlgo
	Hash      string
	Skipped   bool
	Reason    string
	ErrMsg    string
}

type auditProgress struct {
	store     AuditStore
	events    EventSink
	run       *AuditRun
	lastWrite time.Time
	lastEvent time.Time
}

func (p *auditProgress) setScanned(discovered, processed int) {
	p.run.TotalFiles = discovered
	p.run.ProcessedFiles = processed
	p.flush(false)
}

func (p *auditProgress) beginCompare(total int) {
	p.run.TotalFiles = total
	p.run.ProcessedFiles = 0
	p.run.MatchedFiles = 0
	p.run.MismatchFiles = 0
	p.run.UnverifiableFiles = 0
	p.run.SkippedFiles = 0
	p.run.ErrorFiles = 0
	p.flush(true)
}

func (p *auditProgress) count(status string) {
	p.run.ProcessedFiles++
	switch status {
	case AuditItemMatch:
		p.run.MatchedFiles++
	case AuditItemMismatch:
		p.run.MismatchFiles++
	case AuditItemUnverifiable:
		p.run.UnverifiableFiles++
	case AuditItemSkipped:
		p.run.SkippedFiles++
	case AuditItemError:
		p.run.ErrorFiles++
	}
	p.flush(false)
}

func (p *auditProgress) flush(force bool) {
	now := time.Now()
	if !force && now.Sub(p.lastWrite) < auditProgressInterval {
		return
	}
	p.lastWrite = now
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := p.store.UpdateAuditRunProgress(ctx, p.run.ID, p.run.TotalFiles,
		p.run.ProcessedFiles, p.run.MatchedFiles, p.run.MismatchFiles,
		p.run.UnverifiableFiles, p.run.SkippedFiles, p.run.ErrorFiles)
	cancel()
	if err != nil {
		slog.Warn("could not persist audit progress", "audit_id", p.run.ID, "error", err)
	}
	if p.events != nil && (force || now.Sub(p.lastEvent) >= auditProgressInterval) {
		p.lastEvent = now
		p.events.Broadcast("audit.state", auditEventPayload(*p.run, "running"))
	}
}

func auditEventPayload(run AuditRun, phase string) map[string]any {
	return map[string]any{
		"audit_id":           run.ID,
		"run_id":             run.ID,
		"task_id":            run.TaskID,
		"trigger_type":       run.TriggerType,
		"status":             run.Status,
		"phase":              phase,
		"total_files":        run.TotalFiles,
		"processed_files":    run.ProcessedFiles,
		"matched_files":      run.MatchedFiles,
		"mismatch_files":     run.MismatchFiles,
		"unverifiable_files": run.UnverifiableFiles,
		"skipped_files":      run.SkippedFiles,
		"error_files":        run.ErrorFiles,
		"local_hash_algo":    run.LocalHashAlgo,
		"error_summary":      run.ErrorSummary,
		"started_at":         run.StartedAt,
		"finished_at":        run.FinishedAt,
	}
}

func (s *Scheduler) broadcastAuditState(run AuditRun, phase string) {
	if s.events == nil {
		return
	}
	s.events.Broadcast("audit.state", auditEventPayload(run, phase))
}

// StartAudit submits an asynchronous full content-hash audit. It takes the same
// task-level reservation as sync/conflict operations, so sync and restore cannot
// race with the audit while it captures baseline, local, and remote evidence.
func (s *Scheduler) StartAudit(ctx context.Context, taskID, triggerType string) (AuditRun, error) {
	auditStore, ok := s.store.(AuditStore)
	if !ok {
		return AuditRun{}, ErrAuditUnsupported
	}
	if triggerType == "" {
		triggerType = TriggerManual
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.ctx == nil || s.ctx.Err() != nil {
		return AuditRun{}, context.Canceled
	}
	tr, err := s.loadTaskLocked(ctx, taskID)
	if err != nil {
		return AuditRun{}, err
	}
	if tr.running || tr.finalization != nil || tr.resolvingConflict || tr.auditRunning {
		return AuditRun{}, ErrTaskAlreadyRunning
	}

	now := time.Now()
	run := AuditRun{
		ID:          ulid.Make().String(),
		TaskID:      taskID,
		TriggerType: triggerType,
		Status:      RunStatusRunning,
		StartedAt:   now.Unix(),
	}
	if err := auditStore.CreateAuditRun(ctx, run); err != nil {
		return AuditRun{}, fmt.Errorf("create audit run: %w", err)
	}

	runCtx, cancel := context.WithCancel(s.ctx)
	tr.auditRunning = true
	tr.auditCancel = cancel
	tr.auditIdleCh = make(chan struct{})
	spec := tr.spec
	s.wg.Add(1)
	s.broadcastAuditState(run, "queued")

	go func() {
		defer s.wg.Done()
		defer cancel()
		defer s.finishAudit(tr)
		s.executeAudit(runCtx, spec, run, auditStore)
	}()
	return run, nil
}

func (s *Scheduler) finishAudit(tr *taskRuntime) {
	s.mu.Lock()
	tr.auditRunning = false
	tr.auditCancel = nil
	tr.lastAuditAt = time.Now()
	if tr.auditIdleCh != nil {
		close(tr.auditIdleCh)
		tr.auditIdleCh = nil
	}
	s.mu.Unlock()
}

// CancelAudit requests cancellation of the active audit for taskID.
func (s *Scheduler) CancelAudit(taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := s.tasks[taskID]
	if tr == nil || !tr.auditRunning || tr.auditCancel == nil {
		return ErrAuditNotRunning
	}
	tr.auditCancel()
	return nil
}

// AuditRunning reports whether taskID currently has an audit in flight.
func (s *Scheduler) AuditRunning(taskID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := s.tasks[taskID]
	return tr != nil && tr.auditRunning
}

func (s *Scheduler) effectiveAuditInterval(ctx context.Context) time.Duration {
	store, ok := s.store.(AuditStore)
	if !ok {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	d, err := store.GlobalAuditInterval(ctx)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

func (s *Scheduler) latestAuditTime(ctx context.Context, taskID string) time.Time {
	store, ok := s.store.(AuditStore)
	if !ok {
		return time.Time{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	run, found, err := store.LatestAuditRun(ctx, taskID)
	if err != nil || !found {
		return time.Time{}
	}
	ts := run.FinishedAt
	if ts <= 0 {
		ts = run.StartedAt
	}
	if ts <= 0 {
		return time.Time{}
	}
	return time.Unix(ts, 0)
}

func (s *Scheduler) executeAudit(runCtx context.Context, spec TaskSpec, run AuditRun, auditStore AuditStore) {
	progress := &auditProgress{store: auditStore, events: s.events, run: &run}
	finish := func(status, summary string) {
		run.Status = status
		run.ErrorSummary = summary
		run.FinishedAt = time.Now().Unix()
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), baselineCommitTimeout)
		defer cancel()
		if err := auditStore.FinalizeAuditRun(commitCtx, run); err != nil {
			slog.Warn("could not finalize audit run", "audit_id", run.ID, "task_id", spec.ID, "error", err)
			return
		}
		s.broadcastAuditState(run, "finished")
	}

	progress.flush(true)
	if err := s.checkLocalPath(spec.LocalPath); err != nil {
		finish(RunStatusFailed, fmt.Sprintf("validate local path: %v", err))
		return
	}
	localRoot, err := openLocalRoot(spec.LocalPath)
	if err != nil {
		finish(RunStatusFailed, fmt.Sprintf("open local root: %v", err))
		return
	}
	defer localRoot.Close()
	if err := s.checkLocalPath(spec.LocalPath); err != nil {
		finish(RunStatusFailed, fmt.Sprintf("validate local path after open: %v", err))
		return
	}

	var (
		backend      provider.Backend
		cryptEnabled bool
	)
	if taskOpener, ok := s.opener.(TaskBackendOpener); ok {
		backend, cryptEnabled, err = taskOpener.OpenTaskBackend(
			runCtx, spec.RemoteID, spec.RemotePath,
			spec.CompressionEnabled, spec.CompressionMode, spec.CompressionLevel,
		)
	} else {
		backend, cryptEnabled, err = s.opener.OpenBackend(runCtx, spec.RemoteID, spec.RemotePath)
	}
	if err != nil {
		if errors.Is(err, provider.ErrAuthExpired) {
			if markOK := s.markRemoteAuthExpiredForAudit(runCtx, spec, err); markOK {
				finish(RunStatusFailed, err.Error())
				return
			}
		}
		finish(RunStatusFailed, fmt.Sprintf("open remote backend: %v", err))
		return
	}
	defer backend.Close()

	caps := backend.Capabilities()
	crypt := spec.CryptEnabled || cryptEnabled
	algo := auditHashAlgo(caps)
	run.LocalHashAlgo = string(algo)
	progress.run.LocalHashAlgo = string(algo)

	ignore := buildTaskIgnoreMatcher(spec.IgnoreRules)
	sizeFilter := FileSizeFilter{MinBytes: spec.MinFileSizeBytes, MaxBytes: spec.MaxFileSizeBytes}
	baseline, err := s.store.LoadBaseline(runCtx, spec.ID)
	if err != nil {
		finish(RunStatusFailed, fmt.Sprintf("load baseline: %v", err))
		return
	}

	scanCtx, cancelScan := context.WithCancel(runCtx)
	defer cancelScan()
	var (
		localSnap  map[string]*auditLocalEntry
		remoteSnap map[string]RemoteEntry
		localErr   error
		remoteErr  error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		var discovered, processed int
		localSnap, localErr = scanLocalForAudit(scanCtx, localRoot, ignore, sizeFilter, algo, spec.NormalizeNFC, func() {
			discovered++
			processed++
			progress.setScanned(discovered, processed)
		})
		if localErr != nil {
			cancelScan()
		}
	}()
	go func() {
		defer wg.Done()
		allowMissingRoot := len(baseline) == 0 && spec.Mode != ModeDownloadOnly
		remoteSnap, remoteErr = scanRemoteForAudit(scanCtx, backend, caps, ignore, allowMissingRoot, spec.NormalizeNFC)
		if remoteErr != nil {
			cancelScan()
		}
	}()
	wg.Wait()

	if runCtx.Err() != nil {
		finish(RunStatusCancelled, "校验已取消")
		return
	}
	if localErr != nil {
		finish(RunStatusFailed, fmt.Sprintf("local audit scan: %v", localErr))
		return
	}
	if remoteErr != nil {
		if errors.Is(remoteErr, provider.ErrAuthExpired) {
			s.markRemoteAuthExpiredForAudit(runCtx, spec, remoteErr)
		}
		finish(RunStatusFailed, fmt.Sprintf("remote audit scan: %v", remoteErr))
		return
	}

	paths := collectAuditPaths(localSnap, remoteSnap, baseline)
	progress.beginCompare(len(paths))

	pending := make([]AuditItem, 0, auditItemBatchSize)
	flushItems := func(force bool) {
		if len(pending) == 0 {
			return
		}
		if !force && len(pending) < auditItemBatchSize {
			return
		}
		items := append([]AuditItem(nil), pending...)
		pending = pending[:0]
		if err := auditStore.AppendAuditItems(context.WithoutCancel(runCtx), items); err != nil {
			slog.Warn("could not persist audit items", "audit_id", run.ID, "error", err)
		}
	}

	for _, relPath := range paths {
		if runCtx.Err() != nil {
			flushItems(true)
			finish(RunStatusCancelled, "校验已取消")
			return
		}
		item := buildAuditItem(run.ID, spec.ID, relPath, localSnap[relPath], remoteSnap[relPath], baseline[relPath], hasBaseline(baseline, relPath), crypt, sizeFilter)
		pending = append(pending, item)
		progress.count(item.Status)
		flushItems(false)
	}
	flushItems(true)

	status := RunStatusSuccess
	summary := ""
	switch {
	case run.MismatchFiles > 0:
		status = RunStatusPartial
		summary = fmt.Sprintf("发现 %d 个内容或基准不一致文件", run.MismatchFiles)
	case run.ErrorFiles > 0:
		status = RunStatusPartial
		summary = fmt.Sprintf("%d 个文件校验失败", run.ErrorFiles)
	case run.UnverifiableFiles > 0:
		status = RunStatusPartial
		summary = fmt.Sprintf("%d 个文件缺少可用的远端哈希证据，无法完成校验", run.UnverifiableFiles)
	}
	finish(status, summary)
}

func (s *Scheduler) markRemoteAuthExpiredForAudit(ctx context.Context, spec TaskSpec, err error) bool {
	if s.store == nil {
		return false
	}
	statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), baselineCommitTimeout)
	defer cancel()
	if writeErr := s.store.MarkRemoteAuthExpired(statusCtx, spec.RemoteID, err.Error()); writeErr != nil {
		slog.Warn("could not save remote auth status from audit", "remote_id", spec.RemoteID, "error", writeErr)
		return false
	}
	if s.events != nil {
		s.events.Broadcast("remote.alert", map[string]any{
			"remote_id": spec.RemoteID,
			"task_id":   spec.ID,
			"status":    StatusAuthExpired,
			"error":     err.Error(),
		})
	}
	return true
}

func auditHashAlgo(caps provider.Capabilities) provider.HashAlgo {
	if isSupportedHashAlgo(caps.PreferredHash) {
		return caps.PreferredHash
	}
	return provider.HashSHA256
}

// scanLocalForAudit hashes every regular file regardless of cached tree hashes,
// while still honoring ignore rules, reserved paths, and file-size filters.
func scanLocalForAudit(
	ctx context.Context,
	root *os.Root,
	ignore *IgnoreMatcher,
	sizeFilter FileSizeFilter,
	algo provider.HashAlgo,
	normalizeNFC bool,
	afterFile func(),
) (map[string]*auditLocalEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]*auditLocalEntry)
	rawByLogical := make(map[string]string)
	err := fs.WalkDir(root.FS(), ".", func(rawRelPath string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		relPath := NormalizeRelPathNFC(rawRelPath, normalizeNFC)
		if walkErr != nil {
			if rawRelPath == "." {
				return wrapPermissionHint("audit local root", root.Name(), walkErr)
			}
			if isPermissionError(walkErr) || os.IsNotExist(walkErr) {
				out[relPath] = &auditLocalEntry{RelPath: relPath, IsDir: d == nil || d.IsDir(), ErrMsg: walkErr.Error()}
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			return walkErr
		}
		if rawRelPath == "." {
			return nil
		}
		base := d.Name()
		isDir := d.IsDir()
		if isReservedLocalName(base) {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(base, swapTempPrefix) {
			return fmt.Errorf("unresolved local swap at %q; recover it before auditing", relPath)
		}
		modeType := d.Type()
		if modeType&os.ModeSymlink != 0 || (!isDir && !modeType.IsRegular()) {
			return nil
		}
		if ignore != nil && ignore.Match(relPath, isDir) {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}
		if prevRaw, exists := rawByLogical[relPath]; exists && prevRaw != rawRelPath {
			return fmt.Errorf("NFC 文件名冲突: 本地存在 %q 与 %q（规范化后均为 %q）", prevRaw, rawRelPath, relPath)
		}
		rawByLogical[relPath] = rawRelPath
		if isDir {
			return nil
		}
		if !provider.ValidRelativePath(rawRelPath) || !provider.ValidRelativePath(relPath) {
			out[relPath] = &auditLocalEntry{RelPath: relPath, ErrMsg: "本地路径包含无法表示的字符"}
			afterFile()
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			out[relPath] = &auditLocalEntry{RelPath: relPath, ErrMsg: err.Error()}
			afterFile()
			return nil
		}
		entry := &auditLocalEntry{RelPath: relPath, Size: info.Size(), ModTimeNs: info.ModTime().UnixNano(), HashAlgo: algo}
		if sizeFilter.Excludes(info.Size()) {
			entry.Skipped = true
			entry.Reason = "文件大小超出任务同步范围"
			out[relPath] = entry
			afterFile()
			return nil
		}
		sum, matches, hashErr := computeVerifiedFileHash(ctx, root, filepath.FromSlash(rawRelPath), algo, info.Size(), info.ModTime().UnixNano())
		if hashErr != nil {
			entry.ErrMsg = hashErr.Error()
		} else if !matches {
			entry.ErrMsg = "文件在校验过程中发生变化"
		} else {
			entry.Hash = sum
		}
		out[relPath] = entry
		afterFile()
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := verifyOpenedLocalRoot(root); err != nil {
		return nil, err
	}
	return out, nil
}

// scanRemoteForAudit is intentionally read-only: unlike sync BFS it never
// recovers or deletes remote swap files. Metadata is the only remote evidence
// used; remote content is not downloaded solely for auditing.
func scanRemoteForAudit(
	ctx context.Context,
	backend provider.Backend,
	caps provider.Capabilities,
	ignore *IgnoreMatcher,
	allowMissingRoot bool,
	normalizeNFC bool,
) (map[string]RemoteEntry, error) {
	out := make(map[string]RemoteEntry)
	queue := []bfsRemoteDir{{rawDir: "", logicalDir: ""}}
	visited := map[string]bool{"": true}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := queue[0]
		queue = queue[1:]

		var rawItems []provider.RemoteEntry
		err := scanRemoteRetry(ctx, backend, func() error {
			var lerr error
			rawItems, lerr = backend.List(ctx, cur.rawDir)
			return lerr
		})
		if err != nil {
			if cur.rawDir == "" && allowMissingRoot && errors.Is(err, provider.ErrNotFound) {
				return out, nil
			}
			return nil, fmt.Errorf("list remote %q: %w", cur.rawDir, err)
		}
		filtered, err := normalizeListedItems(cur.rawDir, rawItems, caps)
		if err != nil {
			return nil, err
		}
		for _, it := range filtered {
			rawRel := it.RelPath
			rel := NormalizeRelPathNFC(rawRel, normalizeNFC)
			if isReservedRemotePath(rel) || strings.HasPrefix(strings.ToLower(pathBase(rawRel)), strings.ToLower(swapTempPrefix)) {
				continue
			}
			if prev, exists := out[rel]; exists {
				if prev.ActualPath() != rawRel {
					return nil, fmt.Errorf("NFC 文件名冲突: 云端存在 %q 与 %q（规范化后均为 %q）", prev.ActualPath(), rawRel, rel)
				}
				return nil, fmt.Errorf("duplicate remote path %q", rel)
			}
			if ignore != nil && ignore.Match(rel, it.IsDir) {
				continue
			}
			out[rel] = remoteEntryFromListed(rel, rawRel, it, FileSizeFilter{})
			if it.IsDir && !visited[rel] {
				visited[rel] = true
				queue = append(queue, bfsRemoteDir{rawDir: rawRel, logicalDir: rel})
			}
		}
	}
	return out, nil
}

func pathBase(relPath string) string {
	if i := strings.LastIndex(relPath, "/"); i >= 0 {
		return relPath[i+1:]
	}
	return relPath
}

func collectAuditPaths(local map[string]*auditLocalEntry, remote map[string]RemoteEntry, baseline map[string]BaselineEntry) []string {
	seen := make(map[string]struct{}, len(local)+len(remote)+len(baseline))
	for p, entry := range local {
		if entry.IsDir && entry.ErrMsg == "" {
			continue
		}
		seen[p] = struct{}{}
	}
	for p, entry := range remote {
		if entry.EntryType == EntryFile {
			seen[p] = struct{}{}
		}
	}
	for p, entry := range baseline {
		if entry.EntryType == EntryFile {
			seen[p] = struct{}{}
		}
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

func hasBaseline(baseline map[string]BaselineEntry, relPath string) bool {
	_, ok := baseline[relPath]
	return ok
}

func buildAuditItem(
	runID, taskID, relPath string,
	local *auditLocalEntry,
	remote RemoteEntry,
	base BaselineEntry,
	hasBase bool,
	crypt bool,
	filter FileSizeFilter,
) AuditItem {
	item := AuditItem{RunID: runID, TaskID: taskID, RelPath: relPath, CreatedAt: time.Now().Unix()}
	if local != nil {
		item.Size = local.Size
		item.LocalHashAlgo = string(local.HashAlgo)
		item.LocalHash = local.Hash
	}
	if hasBase {
		item.BaselineLocalHashAlgo = base.LocalHashAlgo
		item.BaselineLocalHash = base.LocalHash
		item.BaselineRemoteHashAlgo = base.RemoteHashAlgo
		item.BaselineRemoteHash = base.RemoteHash
		item.BaselineRemoteETag = base.RemoteETag
		if item.Size == 0 {
			item.Size = base.Size
		}
	}
	item.RemoteHashAlgo = remote.HashAlgo
	item.RemoteHash = remote.Hash
	item.RemoteETag = remote.ETag

	switch {
	case local != nil && local.ErrMsg != "":
		item.Status = AuditItemError
		item.Reason = local.ErrMsg
		return item
	case local != nil && local.Skipped:
		item.Status = AuditItemSkipped
		item.Reason = local.Reason
		return item
	case local == nil && remote.EntryType == EntryFile && filter.Excludes(remote.Size):
		item.Status = AuditItemSkipped
		item.Reason = "文件大小超出任务同步范围"
		return item
	case local == nil && !hasBase && remote.EntryType == EntryFile:
		item.Status = AuditItemUnverifiable
		item.Reason = "远端文件尚未纳入同步基准"
		return item
	case local == nil && hasBase:
		if remote.EntryType == EntryFile {
			item.Status = AuditItemMismatch
			item.Reason = "本地文件缺失"
		} else {
			item.Status = AuditItemMismatch
			item.Reason = "本地与远端文件均缺失"
		}
		return item
	}

	if local != nil && local.IsDir {
		item.Status = AuditItemUnverifiable
		item.Reason = "路径不是常规文件"
		return item
	}
	if !hasBase {
		item.Status = AuditItemUnverifiable
		if remote.EntryType == EntryFile && !crypt && local != nil && local.Hash != "" && remote.Hash != "" &&
			hashAlgoCompatible(string(local.HashAlgo), remote.HashAlgo) && strings.EqualFold(local.Hash, remote.Hash) {
			item.Reason = "文件尚未纳入同步基准（已确认两端当前哈希一致）"
		} else {
			item.Reason = "文件尚未纳入同步基准"
		}
		return item
	}
	if remote.EntryType != EntryFile {
		item.Status = AuditItemMismatch
		item.Reason = "远端文件缺失"
		return item
	}

	localVerified, localMismatch, localReason := auditLocalEvidence(local, base)
	remoteVerified, remoteMismatch, remoteReason := auditRemoteEvidence(remote, base, crypt)
	switch {
	case localMismatch || remoteMismatch:
		item.Status = AuditItemMismatch
		item.Reason = joinAuditReasons(localReason, remoteReason)
	case localVerified && remoteVerified:
		item.Status = AuditItemMatch
		item.Reason = "本地与远端证据均匹配同步基准"
	case !crypt && remoteVerified && local != nil && local.Hash != "" &&
		hashAlgoCompatible(string(local.HashAlgo), remote.HashAlgo) && strings.EqualFold(local.Hash, remote.Hash):
		item.Status = AuditItemMatch
		item.Reason = "本地基准缺少哈希；已与远端哈希交叉验证一致"
	default:
		item.Status = AuditItemUnverifiable
		item.Reason = joinAuditReasons(localReason, remoteReason)
	}
	return item
}

func auditLocalEvidence(local *auditLocalEntry, base BaselineEntry) (verified, mismatch bool, reason string) {
	if local == nil || local.Hash == "" {
		return false, false, "本地未能计算内容哈希"
	}
	if base.LocalHash == "" {
		return false, false, "同步基准缺少本地哈希"
	}
	if !hashAlgoCompatible(string(local.HashAlgo), base.LocalHashAlgo) {
		return false, false, "本地哈希算法与基准不一致"
	}
	if !strings.EqualFold(local.Hash, base.LocalHash) {
		return false, true, "本地文件哈希与同步基准不一致"
	}
	return true, false, ""
}

func auditRemoteEvidence(remote RemoteEntry, base BaselineEntry, crypt bool) (verified, mismatch bool, reason string) {
	expectedAlgo, expectedHash := base.RemoteHashAlgo, base.RemoteHash
	if !crypt && expectedHash == "" {
		// Non-encrypted backends share one plaintext hash namespace, so legacy
		// baselines may only carry LocalHash. Never do this for crypt remotes.
		expectedAlgo, expectedHash = base.LocalHashAlgo, base.LocalHash
	}
	if remote.Hash != "" && expectedHash != "" {
		if hashAlgoCompatible(remote.HashAlgo, expectedAlgo) {
			if !strings.EqualFold(remote.Hash, expectedHash) {
				return false, true, "远端文件哈希与同步基准不一致"
			}
			return true, false, ""
		}
		reason = "远端哈希算法与基准不一致"
	}
	if remote.ETag != "" && base.RemoteETag != "" {
		if remote.ETag != base.RemoteETag {
			return false, true, "远端 ETag 与同步基准不一致"
		}
		return true, false, ""
	}
	if reason == "" {
		reason = "远端未提供可用的哈希或 ETag 证据"
	}
	return false, false, reason
}

func joinAuditReasons(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		dup := false
		for _, existing := range out {
			if existing == part {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, part)
		}
	}
	return strings.Join(out, "；")
}
