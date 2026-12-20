package engine

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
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
	errAuditReadBudget  = errors.New("抽样回读预算已用尽")
)

// Audit run modes. A full audit checks every baseline path against metadata
// and remote hash evidence. A hashless sample audit periodically re-reads a
// configurable share of unchanged baseline files, downloads the remote bytes,
// and compares content so same-size/same-mtime replacements cannot hide.
const (
	AuditModeFull           = "full"
	AuditModeHashlessSample = "hashless_sample"
)

const (
	auditItemBatchSize    = 200
	auditProgressInterval = 750 * time.Millisecond
)

var auditHashBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 128*1024)
		return &b
	},
}

// AuditRun is the persisted summary of an on-demand full content-hash audit.
type AuditRun struct {
	ID                 string `json:"id"`
	TaskID             string `json:"task_id"`
	TriggerType        string `json:"trigger_type"`
	Status             string `json:"status"`
	TotalFiles         int    `json:"total_files"`
	ProcessedFiles     int    `json:"processed_files"`
	MatchedFiles       int    `json:"matched_files"`
	MismatchFiles      int    `json:"mismatch_files"`
	UnverifiableFiles  int    `json:"unverifiable_files"`
	SkippedFiles       int    `json:"skipped_files"`
	ErrorFiles         int    `json:"error_files"`
	LocalHashAlgo      string `json:"local_hash_algo"`
	AuditMode          string `json:"audit_mode"`
	SamplePercent      int    `json:"sample_percent"`
	CandidateFiles     int    `json:"candidate_files"`
	ConflictFiles      int    `json:"conflict_files"`
	ReadBudgetBytes    int64  `json:"read_budget_bytes"`
	ReadBytes          int64  `json:"read_bytes"`
	BudgetSkippedFiles int    `json:"budget_skipped_files"`
	Incomplete         bool   `json:"incomplete"`
	ErrorSummary       string `json:"error_summary"`
	StartedAt          int64  `json:"started_at"`
	FinishedAt         int64  `json:"finished_at"`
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
	LatestAuditRunByMode(ctx context.Context, taskID, mode string) (AuditRun, bool, error)
	GlobalAuditInterval(ctx context.Context) (time.Duration, error)
	// GlobalHashlessAuditConfig returns the sampling cadence and percentage for
	// hashless remotes. A zero cadence disables scheduled sampling audits.
	GlobalHashlessAuditConfig(ctx context.Context) (time.Duration, int, error)
}

type auditLocalEntry struct {
	RelPath string
	// RawRelPath keeps the on-disk path when NFC normalization changes the
	// logical rel path, so byte-level reads use the real file name.
	RawRelPath string
	IsDir      bool
	Size       int64
	ModTimeNs  int64
	Dev        uint64
	Ino        uint64
	HashAlgo   provider.HashAlgo
	Hash       string
	Skipped    bool
	Reason     string
	ErrMsg     string
}

func (e *auditLocalEntry) localPath() string {
	if e.RawRelPath != "" {
		return e.RawRelPath
	}
	return e.RelPath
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
}

func (p *auditProgress) appendItems(ctx context.Context, items []AuditItem) {
	if len(items) == 0 {
		return
	}
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), baselineCommitTimeout)
	defer cancel()
	if err := p.store.AppendAuditItems(commitCtx, items); err != nil {
		p.run.Incomplete = true
		slog.Warn("could not persist audit items", "audit_id", p.run.ID, "error", err)
		return
	}
	for _, item := range items {
		p.count(item.Status)
		if item.Status == AuditItemSkipped && item.Reason == errAuditReadBudget.Error() {
			p.run.BudgetSkippedFiles++
		}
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
	if err == nil {
		if store, ok := p.store.(interface {
			UpdateAuditReadProgress(context.Context, AuditRun) error
		}); ok && p.run.AuditMode == AuditModeHashlessSample {
			err = store.UpdateAuditReadProgress(ctx, *p.run)
		}
	}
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
		"audit_id":             run.ID,
		"run_id":               run.ID,
		"task_id":              run.TaskID,
		"trigger_type":         run.TriggerType,
		"status":               run.Status,
		"phase":                phase,
		"total_files":          run.TotalFiles,
		"processed_files":      run.ProcessedFiles,
		"matched_files":        run.MatchedFiles,
		"mismatch_files":       run.MismatchFiles,
		"unverifiable_files":   run.UnverifiableFiles,
		"skipped_files":        run.SkippedFiles,
		"error_files":          run.ErrorFiles,
		"local_hash_algo":      run.LocalHashAlgo,
		"audit_mode":           run.AuditMode,
		"sample_percent":       run.SamplePercent,
		"candidate_files":      run.CandidateFiles,
		"conflict_files":       run.ConflictFiles,
		"read_budget_bytes":    run.ReadBudgetBytes,
		"read_bytes":           run.ReadBytes,
		"budget_skipped_files": run.BudgetSkippedFiles,
		"incomplete":           run.Incomplete,
		"error_summary":        run.ErrorSummary,
		"started_at":           run.StartedAt,
		"finished_at":          run.FinishedAt,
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
	return s.startAudit(ctx, taskID, triggerType, AuditModeFull, 0)
}

// StartSamplingAudit submits an asynchronous content-sampling audit for a
// hashless remote. It re-reads a configurable percentage of unchanged baseline
// files, downloads the remote bytes, and records a conflict on any content
// mismatch without modifying either side.
func (s *Scheduler) StartSamplingAudit(ctx context.Context, taskID, triggerType string, samplePercent int) (AuditRun, error) {
	return s.startAudit(ctx, taskID, triggerType, AuditModeHashlessSample, samplePercent)
}

func (s *Scheduler) startAudit(ctx context.Context, taskID, triggerType, mode string, samplePercent int) (AuditRun, error) {
	auditStore, ok := s.store.(AuditStore)
	if !ok {
		return AuditRun{}, ErrAuditUnsupported
	}
	if triggerType == "" {
		triggerType = TriggerManual
	}
	if mode == "" {
		mode = AuditModeFull
	}
	if mode == AuditModeHashlessSample && samplePercent <= 0 {
		samplePercent = config.DefaultHashlessAuditSamplePercent
	}
	if mode == AuditModeFull {
		samplePercent = 0
	}

	spec, fullAudit, hashlessAudit, hasResumable, hasResumableKnown, err := s.prepareTaskSpec(ctx, taskID)
	if err != nil {
		return AuditRun{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.ctx == nil || s.ctx.Err() != nil {
		return AuditRun{}, context.Canceled
	}
	tr, _ := s.upsertTaskRuntimeLocked(spec, time.Now(), fullAudit, hashlessAudit, hasResumable, hasResumableKnown)
	if tr.busy() {
		return AuditRun{}, ErrTaskAlreadyRunning
	}

	now := time.Now()
	run := AuditRun{
		ID:            ulid.Make().String(),
		TaskID:        taskID,
		TriggerType:   triggerType,
		Status:        RunStatusRunning,
		AuditMode:     mode,
		SamplePercent: samplePercent,
		StartedAt:     now.Unix(),
	}
	if err := auditStore.CreateAuditRun(ctx, run); err != nil {
		return AuditRun{}, fmt.Errorf("create audit run: %w", err)
	}

	runCtx, cancel := context.WithCancel(s.ctx)
	tr.auditRunning = true
	tr.auditCancel = cancel
	tr.auditIdleCh = make(chan struct{})
	spec = tr.spec
	s.wg.Add(1)
	s.broadcastAuditState(run, "queued")

	go func() {
		defer s.wg.Done()
		defer cancel()
		completed := false
		defer func() { s.finishAudit(tr, run.AuditMode, completed) }()
		completed = s.executeAudit(runCtx, tr, spec, run, auditStore)
	}()
	return run, nil
}

func (s *Scheduler) finishAudit(tr *taskRuntime, mode string, completed bool) {
	s.mu.Lock()
	tr.auditRunning = false
	tr.auditCancel = nil
	if completed {
		if mode == AuditModeHashlessSample {
			tr.lastHashlessAuditAt = time.Now()
		} else {
			tr.lastAuditAt = time.Now()
		}
	}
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

func (s *Scheduler) latestAuditTime(ctx context.Context, taskID, mode string) time.Time {
	store, ok := s.store.(AuditStore)
	if !ok {
		return time.Time{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	run, found, err := store.LatestAuditRunByMode(ctx, taskID, mode)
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

func (s *Scheduler) effectiveHashlessAudit(ctx context.Context) (time.Duration, int) {
	store, ok := s.store.(AuditStore)
	if !ok {
		return 0, config.DefaultHashlessAuditSamplePercent
	}
	if ctx == nil {
		ctx = context.Background()
	}
	d, percent, err := store.GlobalHashlessAuditConfig(ctx)
	if err != nil || d <= 0 {
		return 0, config.NormalizeHashlessAuditSamplePercent(percent)
	}
	return d, config.NormalizeHashlessAuditSamplePercent(percent)
}

func (s *Scheduler) executeAudit(runCtx context.Context, tr *taskRuntime, spec TaskSpec, run AuditRun, auditStore AuditStore) bool {
	progress := &auditProgress{store: auditStore, events: s.events, run: &run}
	completed := false
	finish := func(status, summary string) {
		if run.Incomplete {
			if status == RunStatusSuccess {
				status = RunStatusPartial
			}
			if summary != "" {
				summary += "。"
			}
			summary += "审计记录写入失败，结果不完整"
		}
		run.Status = status
		run.ErrorSummary = summary
		run.FinishedAt = time.Now().Unix()
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), baselineCommitTimeout)
		defer cancel()
		if err := auditStore.FinalizeAuditRun(commitCtx, run); err != nil {
			slog.Warn("could not finalize audit run", "audit_id", run.ID, "task_id", spec.ID, "error", err)
			return
		}
		if status != RunStatusFailed && status != RunStatusCancelled {
			completed = true
		}
		s.broadcastAuditState(run, "finished")
	}

	progress.flush(true)
	releaseSlot, err := s.acquireGlobalRunSlot(runCtx)
	if err != nil {
		finish(RunStatusCancelled, "校验已取消")
		return false
	}
	defer releaseSlot()

	if err := s.checkLocalPath(spec.LocalPath); err != nil {
		finish(RunStatusFailed, fmt.Sprintf("validate local path: %v", err))
		return false
	}
	localRoot, err := openLocalRoot(spec.LocalPath)
	if err != nil {
		finish(RunStatusFailed, fmt.Sprintf("open local root: %v", err))
		return false
	}
	defer localRoot.Close()
	if err := s.checkLocalPath(spec.LocalPath); err != nil {
		finish(RunStatusFailed, fmt.Sprintf("validate local path after open: %v", err))
		return false
	}
	// Reconcile before loading the baseline so a renumbered device does not
	// show up as every file having been replaced.
	if _, err := ReconcileLocalRoot(runCtx, s.store, spec.ID, spec.localRootBinding(), localRoot); err != nil {
		finish(RunStatusFailed, err.Error())
		return false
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
			if markOK := s.markAuthExpired(runCtx, tr, spec, err); markOK {
				finish(RunStatusFailed, err.Error())
				return false
			}
		}
		finish(RunStatusFailed, fmt.Sprintf("open remote backend: %v", err))
		return false
	}
	defer backend.Close()
	runCtx = provider.WithFreshMetadata(provider.WithDirectorySnapshot(runCtx))

	caps := backend.Capabilities()
	transformed := spec.CryptEnabled || cryptEnabled || spec.CompressionEnabled || caps.CompressionEnabled
	algo := auditHashAlgo(caps)
	run.LocalHashAlgo = string(algo)

	ignore := buildTaskIgnoreMatcher(spec.IgnoreRules)
	sizeFilter := FileSizeFilter{MinBytes: spec.MinFileSizeBytes, MaxBytes: spec.MaxFileSizeBytes}
	baseline, err := s.store.LoadBaseline(runCtx, spec.ID)
	if err != nil {
		finish(RunStatusFailed, fmt.Sprintf("load baseline: %v", err))
		return false
	}

	if run.AuditMode == AuditModeHashlessSample {
		s.executeHashlessSampleAudit(runCtx, tr, spec, localRoot, backend, caps, transformed, ignore, sizeFilter, baseline, progress, finish)
		return completed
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
		localSnap, localErr = scanLocalForAudit(scanCtx, localRoot, ignore, sizeFilter, algo, spec.NormalizeNFC, true, func() {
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
		allowMissingRoot := len(baseline) == 0 && !spec.Mode.IsDownload()
		remoteSnap, remoteErr = scanRemoteForAudit(scanCtx, backend, caps, ignore, allowMissingRoot, spec.NormalizeNFC)
		if remoteErr != nil {
			cancelScan()
		}
	}()
	wg.Wait()

	if runCtx.Err() != nil {
		finish(RunStatusCancelled, "校验已取消")
		return false
	}
	if localErr != nil {
		finish(RunStatusFailed, fmt.Sprintf("local audit scan: %v", localErr))
		return false
	}
	if remoteErr != nil {
		if errors.Is(remoteErr, provider.ErrAuthExpired) {
			s.markAuthExpired(runCtx, tr, spec, remoteErr)
		}
		finish(RunStatusFailed, fmt.Sprintf("remote audit scan: %v", remoteErr))
		return false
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
		progress.appendItems(runCtx, pending)
		pending = pending[:0]
	}

	for _, relPath := range paths {
		if runCtx.Err() != nil {
			flushItems(true)
			finish(RunStatusCancelled, "校验已取消")
			return false
		}
		item := buildAuditItem(run.ID, spec.ID, relPath, localSnap[relPath], remoteSnap[relPath], baseline[relPath], hasBaseline(baseline, relPath), transformed, sizeFilter)
		pending = append(pending, item)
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
	return completed
}

// executeHashlessSampleAudit re-reads a deterministic sample of baseline files
// whose local and remote metadata still match the synced baseline. It compares
// local bytes with downloaded remote bytes, because same-size/same-mtime
// content replacement is invisible to hashless metadata comparison. The audit
// is strictly read-only: a content mismatch becomes an open "skipped" conflict
// and both sides keep their data.
func (s *Scheduler) executeHashlessSampleAudit(
	runCtx context.Context,
	tr *taskRuntime,
	spec TaskSpec,
	localRoot *os.Root,
	backend provider.Backend,
	caps provider.Capabilities,
	crypt bool,
	ignore *IgnoreMatcher,
	sizeFilter FileSizeFilter,
	baseline map[string]BaselineEntry,
	progress *auditProgress,
	finish func(status, summary string),
) {
	run := progress.run
	// Sampling compares plaintext bytes downloaded through the backend layer,
	// so SHA-256 is a stable choice regardless of the provider's preferred hash.
	algo := provider.HashSHA256
	run.AuditMode = AuditModeHashlessSample
	run.LocalHashAlgo = string(algo)
	hasBaselineFile := false
	for _, base := range baseline {
		if base.EntryType == EntryFile {
			hasBaselineFile = true
			break
		}
	}
	if !hasBaselineFile {
		run.CandidateFiles = 0
		progress.beginCompare(0)
		finish(RunStatusSuccess, "抽样审计完成：候选 0 个，抽样 0 个")
		return
	}
	run.ReadBudgetBytes = int64(config.DefaultAuditReadBudgetMiB) << 20
	if store, ok := s.store.(interface{ GlobalAuditReadBudget(context.Context) int64 }); ok {
		run.ReadBudgetBytes = max(0, store.GlobalAuditReadBudget(runCtx))
	}
	s.mu.Lock()
	executor := s.executor
	s.mu.Unlock()
	executor.refreshBandwidth(runCtx)
	taskDown := NewBandwidthLimiter(spec.BandwidthDownKBps)
	if run.SamplePercent <= 0 {
		run.SamplePercent = config.DefaultHashlessAuditSamplePercent
	}
	progress.flush(true)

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
		var discovered int
		localSnap, localErr = scanLocalForAudit(scanCtx, localRoot, ignore, sizeFilter, algo, spec.NormalizeNFC, false, func() {
			discovered++
			progress.setScanned(discovered, discovered)
		})
		if localErr != nil {
			cancelScan()
		}
	}()
	go func() {
		defer wg.Done()
		allowMissingRoot := len(baseline) == 0 && !spec.Mode.IsDownload()
		remoteSnap, remoteErr = scanRemoteForAudit(scanCtx, backend, caps, ignore, allowMissingRoot, spec.NormalizeNFC)
		if remoteErr != nil {
			cancelScan()
		}
	}()
	wg.Wait()

	if runCtx.Err() != nil {
		finish(RunStatusCancelled, "抽样审计已取消")
		return
	}
	if localErr != nil {
		finish(RunStatusFailed, fmt.Sprintf("本地抽样扫描: %v", localErr))
		return
	}
	if remoteErr != nil {
		if errors.Is(remoteErr, provider.ErrAuthExpired) {
			s.markAuthExpired(runCtx, tr, spec, remoteErr)
		}
		finish(RunStatusFailed, fmt.Sprintf("远端抽样扫描: %v", remoteErr))
		return
	}

	candidates := make([]string, 0, len(baseline))
	for relPath, base := range baseline {
		if base.EntryType != EntryFile {
			continue
		}
		loc := localSnap[relPath]
		rem, remOK := remoteSnap[relPath]
		if loc == nil || loc.IsDir || loc.ErrMsg != "" || loc.Skipped {
			continue
		}
		if !remOK || rem.EntryType != EntryFile || rem.Skipped {
			continue
		}
		if !hashlessSampleCandidate(loc, rem, base, crypt, caps, sizeFilter) {
			continue
		}
		candidates = append(candidates, relPath)
	}
	sort.Strings(candidates)
	run.CandidateFiles = len(candidates)

	sampled := sampleAuditPaths(candidates, run.SamplePercent, run.ID)
	progress.beginCompare(len(sampled))

	pending := make([]AuditItem, 0, auditItemBatchSize)
	flushItems := func(force bool) {
		if len(pending) == 0 {
			return
		}
		if !force && len(pending) < auditItemBatchSize {
			return
		}
		progress.appendItems(runCtx, pending)
		pending = pending[:0]
	}

	for _, relPath := range sampled {
		if runCtx.Err() != nil {
			flushItems(true)
			finish(RunStatusCancelled, "抽样审计已取消")
			return
		}
		loc := localSnap[relPath]
		rem := remoteSnap[relPath]
		item := buildSamplingAuditItem(run.ID, spec.ID, relPath, loc, rem, baseline[relPath], algo)
		remaining := run.ReadBudgetBytes - run.ReadBytes
		if remaining <= 0 || loc.Size > remaining {
			item.Status = AuditItemSkipped
			item.Reason = errAuditReadBudget.Error()
			pending = append(pending, item)
			flushItems(false)
			continue
		}

		localSum, matches, hashErr := computeVerifiedFileHash(
			runCtx, localRoot, filepath.FromSlash(loc.localPath()), algo, loc.Size, loc.ModTimeNs,
		)
		if hashErr != nil || !matches {
			if runCtx.Err() != nil {
				flushItems(true)
				finish(RunStatusCancelled, "抽样审计已取消")
				return
			}
			item.Status = AuditItemError
			item.Reason = "本地文件在校验过程中发生变化"
			if hashErr != nil {
				item.Reason = fmt.Sprintf("读取本地文件失败: %v", hashErr)
			}
			pending = append(pending, item)
			flushItems(false)
			continue
		}
		item.LocalHashAlgo = string(algo)
		item.LocalHash = localSum

		remoteSum, remoteSize, readErr := hashRemoteContent(runCtx, backend, rem.ActualPath(), algo, taskDown, s.globalDownLimiter, remaining)
		run.ReadBytes += remoteSize
		if readErr != nil {
			if runCtx.Err() != nil {
				flushItems(true)
				finish(RunStatusCancelled, "抽样审计已取消")
				return
			}
			item.Status = AuditItemError
			item.Reason = fmt.Sprintf("下载远端文件失败: %v", readErr)
			if errors.Is(readErr, errAuditReadBudget) {
				item.Status = AuditItemSkipped
				item.Reason = errAuditReadBudget.Error()
			} else if errors.Is(readErr, provider.ErrAuthExpired) {
				s.markAuthExpired(runCtx, tr, spec, readErr)
				pending = append(pending, item)
				flushItems(true)
				finish(RunStatusFailed, "远端授权已过期，抽样审计未完成")
				return
			}
			pending = append(pending, item)
			flushItems(false)
			continue
		}
		item.RemoteHashAlgo = string(algo)
		item.RemoteHash = remoteSum
		if remoteSize != loc.Size {
			// Downloaded plaintext size must equal the local plaintext size.
			// For crypt/compression, rem.Size is the representation size and
			// is intentionally not used here.
			item.Status = AuditItemError
			item.Reason = "远端文件在校验过程中发生变化"
			pending = append(pending, item)
			flushItems(false)
			continue
		}

		if strings.EqualFold(localSum, remoteSum) {
			item.Status = AuditItemMatch
			item.Reason = "抽样内容一致"
		} else {
			item.Status = AuditItemMismatch
			item.Reason = "同大小同修改时间的文件内容不一致"
			if err := s.recordHashlessAuditConflict(runCtx, spec.ID, run.ID, relPath, loc, rem, localSum); err != nil {
				run.Incomplete = true
				item.Reason += "，冲突记录写入失败"
				slog.Warn("could not record hashless audit conflict", "audit_id", run.ID, "rel_path", relPath, "error", err)
			} else {
				run.ConflictFiles++
				item.Reason += "，已保存或已有冲突记录"
			}
		}
		pending = append(pending, item)
		flushItems(false)
	}
	flushItems(true)

	status := RunStatusSuccess
	summary := fmt.Sprintf("抽样审计完成：候选 %d 个，抽样 %d 个", run.CandidateFiles, len(sampled))
	switch {
	case run.MismatchFiles > 0:
		status = RunStatusPartial
		summary = fmt.Sprintf("抽样审计发现 %d 个文件内容不一致，%d 个有冲突记录", run.MismatchFiles, run.ConflictFiles)
	case run.ErrorFiles > 0:
		status = RunStatusPartial
		summary = fmt.Sprintf("抽样审计中有 %d 个文件读取失败", run.ErrorFiles)
	}
	if run.BudgetSkippedFiles > 0 {
		status = RunStatusPartial
		summary += fmt.Sprintf("。%d 个文件因回读预算未检查", run.BudgetSkippedFiles)
	}
	if runCtx.Err() != nil {
		finish(RunStatusCancelled, "抽样审计已取消")
		return
	}
	finish(status, summary)
}

// hashlessSampleCandidate reports whether a baseline file still looks unchanged
// on both sides. Only these files need byte-level sampling: any metadata drift
// would already be handled by the regular sync pass.
func hashlessSampleCandidate(
	loc *auditLocalEntry,
	rem RemoteEntry,
	base BaselineEntry,
	crypt bool,
	caps provider.Capabilities,
	filter FileSizeFilter,
) bool {
	if filter.Excludes(base.Size) {
		return false
	}
	if loc.Size != base.Size {
		return false
	}
	if base.LocalModTimeNs != 0 && loc.ModTimeNs != base.LocalModTimeNs {
		return false
	}
	if base.LocalIno != 0 && loc.Ino != 0 && (loc.Dev != base.LocalDev || loc.Ino != base.LocalIno) {
		return false
	}

	expSize := base.RemoteSize
	expMod := base.RemoteModTimeNs
	if !crypt && !caps.CompressionEnabled {
		if expSize == 0 && base.Size > 0 && base.RemoteModTimeNs == 0 && base.RemoteETag == "" && base.RemoteHash == "" {
			expSize = base.Size
		}
		if expMod == 0 && base.LocalModTimeNs != 0 {
			expMod = base.LocalModTimeNs
		}
	}
	if rem.Size != expSize {
		return false
	}
	if caps.HasFileID && rem.RemoteID != "" && base.RemoteID != "" && rem.RemoteID != base.RemoteID {
		return false
	}
	if rem.ETag != "" && base.RemoteETag != "" && rem.ETag != base.RemoteETag {
		return false
	}
	if expMod != 0 && !mtimeEqual(rem.ModTimeNs, expMod, ProviderCapsFromBackend(caps, crypt).ModTimeWindowSec) {
		return false
	}
	return true
}

func buildSamplingAuditItem(runID, taskID, relPath string, loc *auditLocalEntry, rem RemoteEntry, base BaselineEntry, algo provider.HashAlgo) AuditItem {
	item := AuditItem{
		RunID:                  runID,
		TaskID:                 taskID,
		RelPath:                relPath,
		Size:                   loc.Size,
		LocalHashAlgo:          string(algo),
		BaselineLocalHashAlgo:  base.LocalHashAlgo,
		BaselineLocalHash:      base.LocalHash,
		BaselineRemoteHashAlgo: base.RemoteHashAlgo,
		BaselineRemoteHash:     base.RemoteHash,
		BaselineRemoteETag:     base.RemoteETag,
		RemoteETag:             rem.ETag,
		CreatedAt:              time.Now().Unix(),
	}
	if item.Size == 0 {
		item.Size = base.Size
	}
	if item.Size == 0 {
		item.Size = rem.Size
	}
	return item
}

// sampleAuditPaths chooses a deterministic sample of percent% from sorted paths.
// Seeding from the audit run ID keeps a single run reproducible while varying
// which files are sampled between runs.
func sampleAuditPaths(paths []string, percent int, seed string) []string {
	if len(paths) == 0 {
		return nil
	}
	if percent <= 0 {
		percent = config.DefaultHashlessAuditSamplePercent
	}
	if percent >= 100 {
		return append([]string(nil), paths...)
	}
	count := int(math.Ceil(float64(len(paths)) * float64(percent) / 100))
	if count < 1 {
		count = 1
	}
	if count >= len(paths) {
		return append([]string(nil), paths...)
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(seed))
	rng := rand.New(rand.NewSource(int64(h.Sum64())))
	out := append([]string(nil), paths...)
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out[:count]
}

func hashRemoteContent(ctx context.Context, backend provider.Backend, relPath string, algo provider.HashAlgo, taskLimit, globalLimit *BandwidthLimiter, budget ...int64) (string, int64, error) {
	hasher := newContentHasher(algo)
	if hasher == nil {
		return "", 0, fmt.Errorf("unsupported hash algorithm %q", algo)
	}
	rc, err := backend.Open(ctx, relPath, 0)
	if err != nil {
		return "", 0, err
	}
	defer rc.Close()

	var reader io.Reader = rc
	if taskLimit != nil || globalLimit != nil {
		reader = NewRateLimitedReader(ctx, rc, taskLimit, globalLimit, nil)
	}
	bufPtr := auditHashBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer auditHashBufPool.Put(bufPtr)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", total, err
		}
		readBuf := buf
		if len(budget) > 0 {
			remaining := budget[0] - total
			if remaining <= 0 {
				return "", total, errAuditReadBudget
			}
			readBuf = buf[:min(int64(len(buf)), remaining)]
		}
		n, readErr := reader.Read(readBuf)
		if n > 0 {
			total += int64(n)
			_, _ = hasher.Write(buf[:n])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", total, readErr
		}
	}
	return hex.EncodeToString(hasher.Sum(nil)), total, nil
}

func (s *Scheduler) recordHashlessAuditConflict(
	ctx context.Context,
	taskID, runID, relPath string,
	loc *auditLocalEntry,
	rem RemoteEntry,
	localHash string,
) error {
	if s.store == nil {
		return fmt.Errorf("conflict store is not available")
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), baselineCommitTimeout)
	defer cancel()
	return s.store.RecordConflict(writeCtx, taskID, runID, Conflict{
		RelPath:           relPath,
		ConflictType:      ConflictTypeModifyModify,
		ResolutionApplied: "skipped",
		LocalMeta: EntrySnapshot{
			Present: true, EntryType: EntryFile, Size: loc.Size, ModTimeNs: loc.ModTimeNs,
			HashAlgo: string(provider.HashSHA256), Hash: localHash,
		},
		RemoteMeta: EntrySnapshot{
			// Hashless remotes have no provider-side hash to re-verify, so keep
			// the snapshot hash empty; otherwise later conflict resolution would
			// treat the provider's empty hash as remote drift.
			Present: true, EntryType: EntryFile, Size: rem.Size, ModTimeNs: rem.ModTimeNs,
			RemoteID: rem.RemoteID, ETag: rem.ETag,
		},
	})
}

func auditHashAlgo(caps provider.Capabilities) provider.HashAlgo {
	if isSupportedHashAlgo(caps.PreferredHash) {
		return caps.PreferredHash
	}
	return provider.HashSHA256
}

// scanLocalForAudit hashes every regular file regardless of cached tree hashes,
// while still honoring ignore rules, reserved paths, and file-size filters. When
// hashContent is false only size/mtime/identity metadata is captured, which is
// enough to pick sampling-audit candidates without reading every file.
func scanLocalForAudit(
	ctx context.Context,
	root *os.Root,
	ignore *IgnoreMatcher,
	sizeFilter FileSizeFilter,
	algo provider.HashAlgo,
	normalizeNFC bool,
	hashContent bool,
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
			if os.IsNotExist(walkErr) {
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			base := path.Base(rawRelPath)
			isDir := d == nil || d.IsDir()
			if isReservedLocalName(base) && !strings.HasPrefix(base, swapTempPrefix) {
				if isDir {
					return filepath.SkipDir
				}
				return nil
			}
			if ignore != nil && ignore.skipScan(relPath, isDir) {
				if isDir {
					return filepath.SkipDir
				}
				return nil
			}
			if isPermissionError(walkErr) {
				out[relPath] = &auditLocalEntry{RelPath: relPath, IsDir: isDir, ErrMsg: walkErr.Error()}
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
		if strings.HasPrefix(base, swapTempPrefix) {
			return fmt.Errorf("unresolved local swap at %q; recover it before auditing", relPath)
		}
		if isReservedLocalName(base) {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}
		modeType := d.Type()
		if modeType&os.ModeSymlink != 0 || (!isDir && !modeType.IsRegular()) {
			return nil
		}
		if ignore != nil && ignore.skipScan(relPath, isDir) {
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
		dev, ino := extractDevIno(info)
		entry := &auditLocalEntry{
			RelPath: relPath, RawRelPath: rawRelPath,
			Size: info.Size(), ModTimeNs: info.ModTime().UnixNano(),
			Dev: dev, Ino: ino, HashAlgo: algo,
		}
		if sizeFilter.Excludes(info.Size()) {
			entry.Skipped = true
			entry.Reason = "文件大小超出任务同步范围"
			out[relPath] = entry
			afterFile()
			return nil
		}
		if !hashContent {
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
	workers := remoteListConcurrency(backend, caps)
	lowerSwapPrefix := strings.ToLower(swapTempPrefix)
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		frontier := queue
		queue = nil
		listed, err := listRemoteDirBatch(ctx, backend, frontier, workers)
		if err != nil {
			if len(frontier) == 1 && frontier[0].rawDir == "" && allowMissingRoot && errors.Is(err, provider.ErrNotFound) {
				return out, nil
			}
			return nil, err
		}
		for i, cur := range frontier {
			filtered, err := normalizeListedItems(cur.rawDir, listed[i], caps, false)
			if err != nil {
				return nil, err
			}
			for _, it := range filtered {
				rawRel := it.RelPath
				rel := NormalizeRelPathNFC(rawRel, normalizeNFC)
				if isReservedRemotePath(rel) || strings.HasPrefix(strings.ToLower(path.Base(rawRel)), lowerSwapPrefix) {
					continue
				}
				if prev, exists := out[rel]; exists {
					if prev.ActualPath() != rawRel {
						return nil, fmt.Errorf("NFC 文件名冲突: 云端存在 %q 与 %q（规范化后均为 %q）", prev.ActualPath(), rawRel, rel)
					}
					return nil, fmt.Errorf("duplicate remote path %q", rel)
				}
				if ignore != nil && ignore.skipScan(rel, it.IsDir) {
					continue
				}
				out[rel] = remoteEntryFromListed(rel, rawRel, it, FileSizeFilter{})
				if it.IsDir && !visited[rel] {
					visited[rel] = true
					queue = append(queue, bfsRemoteDir{rawDir: rawRel, logicalDir: rel})
				}
			}
		}
	}
	return out, nil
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
	transformed bool,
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
	case local == nil && remote.EntryType == EntryFile && filter.Excludes(remote.filterSize()):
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
		if remote.EntryType == EntryFile && !transformed && local != nil && local.Hash != "" && remote.Hash != "" &&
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
	remoteVerified, remoteMismatch, remoteReason := auditRemoteEvidence(remote, base, transformed)
	switch {
	case localMismatch || remoteMismatch:
		item.Status = AuditItemMismatch
		item.Reason = joinAuditReasons(localReason, remoteReason)
	case localVerified && remoteVerified:
		item.Status = AuditItemMatch
		item.Reason = "本地与远端证据均匹配同步基准"
	case !transformed && remoteVerified && local != nil && local.Hash != "" &&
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

func auditRemoteEvidence(remote RemoteEntry, base BaselineEntry, transformed bool) (verified, mismatch bool, reason string) {
	expectedAlgo, expectedHash := base.RemoteHashAlgo, base.RemoteHash
	if !transformed && expectedHash == "" {
		// Non-encrypted, uncompressed backends share one plaintext hash namespace,
		// so legacy baselines may only carry LocalHash. Never do this for crypt
		// or compressed remotes.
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
