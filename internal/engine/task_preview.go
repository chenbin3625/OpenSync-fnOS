package engine

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type DryRunResult struct {
	PlanID        string            `json:"plan_id"`
	Summary       DeletePlanSummary `json:"summary"`
	FilesScanned  int               `json:"files_scanned"`
	ScanComplete  bool              `json:"scan_complete"`
	ScanWarning   string            `json:"scan_warning,omitempty"`
	CircuitReason string            `json:"circuit_reason,omitempty"`
}

// PreviewTask uses fresh listings and the regular diff without entering the
// run queue or running either local or remote recovery.
func (s *Scheduler) PreviewTask(ctx context.Context, taskID string) (DryRunResult, error) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return DryRunResult{}, context.Canceled
	}
	if s.previewRunning[taskID] {
		s.mu.Unlock()
		return DryRunResult{}, ErrTaskAlreadyRunning
	}
	s.previewRunning[taskID] = true
	s.previewPlans[taskID].close()
	delete(s.previewPlans, taskID)
	stop := s.ctx
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.previewRunning, taskID)
		s.mu.Unlock()
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(stop, cancel)()
	release, err := s.acquireGlobalRunSlot(ctx)
	if err != nil {
		return DryRunResult{}, err
	}
	defer release()
	spec, err := s.store.GetTaskSpec(ctx, taskID)
	if err != nil {
		return DryRunResult{}, err
	}

	result, actions, local, remote, notes := s.previewDiff(ctx, spec)
	if err := ctx.Err(); err != nil {
		return DryRunResult{}, err
	}
	plan, err := buildDeletePlan(ctx, ulid.Make().String(), actions, local, remote, notes)
	if err != nil {
		return DryRunResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || s.stopped {
		plan.close()
		return DryRunResult{}, context.Canceled
	}
	s.previewPlans[taskID] = plan
	s.expirePlan(taskID, plan, true)
	result.PlanID, result.Summary = plan.id, plan.details.Summary
	return result, nil
}

func (s *Scheduler) previewDiff(ctx context.Context, spec TaskSpec) (DryRunResult, []Action, map[string]LocalEntry, map[string]RemoteEntry, []DeletePlanItem) {
	fail := func(err error) (DryRunResult, []Action, map[string]LocalEntry, map[string]RemoteEntry, []DeletePlanItem) {
		return DryRunResult{ScanWarning: err.Error()}, nil, nil, nil, nil
	}
	if err := s.checkLocalPath(spec.LocalPath); err != nil {
		return fail(err)
	}
	root, err := openLocalRoot(spec.LocalPath)
	if err != nil {
		return fail(err)
	}
	defer root.Close()
	if err := s.checkLocalPath(spec.LocalPath); err != nil {
		return fail(err)
	}
	info, err := root.Stat(".")
	if err != nil {
		return fail(err)
	}
	dev, ino := extractDevIno(info)
	if spec.LocalRootIno != 0 && (spec.LocalRootIno != ino || spec.LocalRootDev != dev) {
		return fail(fmt.Errorf("本地同步根目录已更换，请恢复原目录或修改任务的本地目录"))
	}
	var backend provider.Backend
	var crypt bool
	if opener, ok := s.opener.(interface {
		OpenPreviewBackend(context.Context, TaskSpec) (provider.Backend, bool, error)
	}); ok {
		backend, crypt, err = opener.OpenPreviewBackend(ctx, spec)
	} else if opener, ok := s.opener.(TaskBackendOpener); ok {
		backend, crypt, err = opener.OpenTaskBackend(ctx, spec.RemoteID, spec.RemotePath, spec.CompressionEnabled, spec.CompressionMode, spec.CompressionLevel)
	} else {
		backend, crypt, err = s.opener.OpenBackend(ctx, spec.RemoteID, spec.RemotePath)
	}
	if err != nil {
		return fail(err)
	}
	defer backend.Close()
	ctx = provider.WithFreshMetadata(provider.WithDirectorySnapshot(ctx))
	baseline, err := s.store.LoadBaseline(ctx, spec.ID)
	if err != nil {
		return fail(err)
	}
	var allowMissing bool
	if !spec.Mode.IsDownload() {
		allowMissing = spec.Mode.IsMirror()
		if !allowMissing && len(baseline) == 0 && spec.RemoteCursor == "" {
			previous, err := s.store.LoadRemoteTree(ctx, spec.ID)
			if err != nil {
				return fail(err)
			}
			allowMissing = len(previous) == 0
		}
	}
	ignore := buildTaskIgnoreMatcher(spec.IgnoreRules)
	filter := FileSizeFilter{MinBytes: spec.MinFileSizeBytes, MaxBytes: spec.MaxFileSizeBytes}
	caps := backend.Capabilities()
	mirror := spec.Mode.IsMirror()
	preferredHash, localBaseline := caps.PreferredHash, baseline
	if mirror {
		preferredHash, localBaseline = provider.HashNone, nil
	}
	local, report, err := scanLocalRootWithExclusions(ctx, root, ignore, localBaseline, preferredHash, filter, spec.NormalizeNFC, true)
	if err != nil {
		return fail(err)
	}
	remote, issues, err := scanRemoteFullBFS(ctx, backend, caps, ignore, allowMissing, baseline, filter, spec.NormalizeNFC, nil, false, true, false)
	if err != nil {
		return fail(err)
	}
	diffCaps := ProviderCapsFromBackend(caps, spec.CryptEnabled || crypt)
	diffCaps.CompressionEnabled = caps.CompressionEnabled || spec.CompressionEnabled
	if !mirror && !diffCaps.CryptEnabled && !diffCaps.CompressionEnabled {
		if err := populateCrossSideLocalHashes(ctx, root, baseline, nil, local, remote, diffCaps, &report); err != nil {
			return fail(err)
		}
	}
	driver := provider.DriverType(spec.RemoteDriver)
	var precheck PathPrecheckReport
	if driver.Valid() && !spec.Mode.IsDownload() {
		precheck = applyPathPrecheck(driver, spec.RemotePath, local)
	}
	result := DryRunResult{
		FilesScanned: len(local) + len(remote),
		ScanComplete: report.PermissionDeniedCount == 0 && len(issues) == 0,
		ScanWarning:  joinSummaryParts(formatPermissionDeniedSummary(report), formatPathIssueSummary(issues), FormatPathPrecheckSummary(precheck)),
	}
	notes := previewSkipItems(local, remote, ignore, filter, report, precheck)
	opts := DiffOptions{
		Mode: spec.Mode, ConflictPolicy: spec.ConflictPolicy, DeletePolicy: spec.DeletePolicy, Caps: diffCaps,
		Ignore: ignore, MassDeleteThreshold: spec.MassDeleteThreshold, MassDeleteMinCount: spec.MassDeleteMinCount,
		DirDeleteMinCount: spec.DirDeleteMinCount, StrictHashVerification: spec.StrictHashVerification,
		Quarantine: quarantineRoots(issues), MirrorPending: spec.MirrorPending || spec.RestorePending || spec.Status == StatusCircuitOpen,
		Now: time.Now().UTC(),
	}
	var diff DiffResult
	if !mirror || result.ScanComplete {
		if mirror {
			s.mu.Lock()
			executor := s.executor
			s.mu.Unlock()
			executor.refreshBandwidth(ctx)
			opts.MirrorVerifiedFiles, err = verifyMirrorFiles(ctx, root, backend, local, remote, diffCaps,
				NewBandwidthLimiter(spec.BandwidthDownKBps), s.globalDownLimiter)
			if err != nil {
				return fail(err)
			}
		}
		diff = ComputeDiff(baseline, local, remote, opts)
		if spec.LocalRootIno == 0 && len(local) == 0 && diff.RemoteDeleteCount > 0 {
			diff.CircuitOpen, diff.CircuitReason = true, "本地目录为空且尚未绑定，远端删除需要确认"
		}
		if spec.RestorePending && !diff.CircuitOpen && countDeleteActions(diff.Actions) > 0 {
			diff.CircuitReason = "导入后首次全量扫描涉及删除，需要确认"
		}
	}
	for _, conflict := range append(diff.Conflicts, pathIssueConflicts(issues)...) {
		notes = append(notes, DeletePlanItem{Operation: "conflict", Direction: "both", Path: conflict.RelPath,
			TargetPath: conflict.ConflictCopyPath, Reason: joinSummaryParts(string(conflict.ConflictType), conflict.ResolutionApplied, conflict.Reason)})
	}
	result.CircuitReason = diff.CircuitReason
	return result, diff.Actions, local, remote, notes
}

func previewSkipItems(local map[string]LocalEntry, remote map[string]RemoteEntry, ignore *IgnoreMatcher, filter FileSizeFilter, report LocalScanReport, precheck PathPrecheckReport) []DeletePlanItem {
	reasons := make(map[string]string)
	for _, issue := range precheck.Items {
		reasons[issue.RelPath] = issue.Reason
	}
	for _, denied := range report.denied {
		reasons[denied.RelPath] = "本地路径权限不足"
	}
	for _, unsupported := range report.unsupported {
		reasons[unsupported.RelPath] = "不支持的本地文件类型"
	}
	var items []DeletePlanItem
	add := func(side, rel string, typ EntryType, size int64, specific string) {
		if specific == "" {
			switch {
			case ignore.Match(rel, typ == EntryDir) || isReservedRemotePath(rel):
				specific = "忽略规则或保留路径"
			case typ == EntryFile && size >= 0 && filter.Excludes(size):
				specific = "超出任务文件大小范围"
			default:
				specific = "扫描已跳过此路径"
			}
		}
		items = append(items, DeletePlanItem{Operation: "skip", Direction: side, Path: rel, EntryType: typ, Reason: specific})
	}
	for rel, entry := range local {
		if entry.Skipped {
			add("local", rel, entry.EntryType, entry.Size, reasons[rel])
		}
	}
	for rel, entry := range remote {
		if entry.Skipped {
			add("remote", rel, entry.EntryType, entry.Size, "")
		}
	}
	slices.SortFunc(items, func(a, b DeletePlanItem) int {
		if a.Path < b.Path || a.Path == b.Path && a.Direction < b.Direction {
			return -1
		}
		if a.Path > b.Path || a.Path == b.Path && a.Direction > b.Direction {
			return 1
		}
		return 0
	})
	return items
}
