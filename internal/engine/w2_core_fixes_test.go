package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestHasMatchingAncestorAndQuarantine(t *testing.T) {
	var seen []string
	got := hasMatchingAncestor("a/b/c.txt", func(anc string) bool {
		seen = append(seen, anc)
		return anc == "a"
	})
	if !got || !slices.Equal(seen, []string{"a/b", "a"}) {
		t.Fatalf("hasMatchingAncestor = (%v, %v), want (true, [a/b a])", got, seen)
	}
	if hasMatchingAncestor("root.txt", func(string) bool { return true }) {
		t.Fatal("root file must have no ancestors")
	}
	q := map[string]string{"dir/sub": "ambiguous"}
	if !isQuarantinedRelPath("dir/sub/file.txt", q) {
		t.Fatal("descendant of quarantine root should be quarantined")
	}
	if isQuarantinedRelPath("dir/other.txt", q) {
		t.Fatal("sibling should not be quarantined")
	}
}

func TestBaselinePreFilteredFastPathWithIgnoreMatcher(t *testing.T) {
	// With BaselinePreFiltered=true and non-empty Ignore, ComputeDiff must NOT drop
	// pre-filtered baseline entries or re-filter them.
	base := map[string]BaselineEntry{
		"ignored.tmp": baseFile("ignored.tmp", 10, 100, "h1", 1, "r1"),
	}
	opts := defaultTestOpts()
	opts.Ignore = NewIgnoreMatcher([]string{"*.tmp"})
	opts.BaselinePreFiltered = true
	opts.SnapshotsPreFiltered = true
	res := ComputeDiff(base, map[string]LocalEntry{}, map[string]RemoteEntry{}, opts)
	if !slices.Equal(res.BaselineDeletes, []string{"ignored.tmp"}) {
		t.Fatalf("expected pre-filtered baseline entry to be retained for diff, got BaselineDeletes=%v", res.BaselineDeletes)
	}
}

func TestResolveCaseCollisionsRemoteWinsDirectoryIsSkipped(t *testing.T) {
	base := map[string]BaselineEntry{}
	local := map[string]LocalEntry{
		"Docs": {RelPath: "Docs", EntryType: EntryDir},
	}
	remote := map[string]RemoteEntry{
		"docs": {RelPath: "docs", EntryType: EntryDir},
	}
	opts := defaultTestOpts()
	opts.Mode = ModeBidirectional
	opts.ConflictPolicy = ConflictRemoteWins
	opts.Caps.CaseInsensitive = true
	res := ComputeDiff(base, local, remote, opts)
	if len(res.Conflicts) != 1 || res.Conflicts[0].ResolutionApplied != "skipped" {
		t.Fatalf("expected skipped resolution for directory case collision under remote_wins, got %+v", res.Conflicts)
	}
}

func TestMirrorCaseCollisionReportsActualPathsAndBaselineDeletes(t *testing.T) {
	local := map[string]LocalEntry{
		"Note.txt": locFile("Note.txt", 1, 100, "h1", 1),
		"note.txt": locFile("note.txt", 2, 100, "h2", 2),
		"live.txt": locFile("live.txt", 3, 100, "h3", 3),
	}
	baseline := map[string]BaselineEntry{
		"LIVE.TXT": baseFile("LIVE.TXT", 3, 100, "h3", 3, "r3"),
	}
	opts := defaultTestOpts()
	opts.Mode = ModeMirrorUpload
	opts.Caps.CaseInsensitive = true
	res := computeMirrorDiff(baseline, local, map[string]RemoteEntry{}, opts)
	var conflictPaths []string
	for _, c := range res.Conflicts {
		conflictPaths = append(conflictPaths, c.RelPath)
	}
	if !slices.Equal(conflictPaths, []string{"Note.txt", "note.txt"}) {
		t.Fatalf("collision conflict paths = %v, want [Note.txt note.txt]", conflictPaths)
	}
	if !slices.Equal(res.BaselineDeletes, []string{"LIVE.TXT"}) {
		t.Fatalf("expected case-mismatched baseline LIVE.TXT to be deleted, got %v", res.BaselineDeletes)
	}
}

func TestVerifyMirrorFilesZeroByteAndFingerprintWeakETagWithHash(t *testing.T) {
	dir := t.TempDir()
	writeLocalFile(t, dir, "empty.txt", "")
	root, err := openLocalRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	var opens atomic.Int32
	b := &w2OpenCountingBackend{mockBackend: newMockBackend(provider.Capabilities{}), opens: &opens}
	local := map[string]LocalEntry{"empty.txt": {RelPath: "empty.txt", EntryType: EntryFile, Size: 0}}
	remote := map[string]RemoteEntry{"empty.txt": {RelPath: "empty.txt", EntryType: EntryFile, Size: 0, ETag: `W/"weak"`}}
	verified, err := verifyMirrorFiles(t.Context(), root, b, nil, local, remote, ProviderCaps{}, nil, nil)
	if err != nil || !verified["empty.txt"] || opens.Load() != 0 {
		t.Fatalf("0-byte verifyMirrorFiles = (%v, %v, opens=%d), want (true, nil, opens=0)", verified, err, opens.Load())
	}

	remote["hashed.txt"] = RemoteEntry{
		RelPath: "hashed.txt", EntryType: EntryFile, Size: 5,
		ETag: `W/"weak"`, HashAlgo: string(provider.HashMD5), Hash: "abc",
	}
	actions := []Action{{Type: ActionDeleteRemote, RelPath: "hashed.txt", EntryType: EntryFile}}
	if err := fingerprintMirrorPlan(t.Context(), b, actions, remote, nil, nil); err != nil {
		t.Fatalf("fingerprintMirrorPlan: %v", err)
	}
	if opens.Load() != 0 {
		t.Fatalf("expected weak ETag + valid hash to skip remote open, got opens=%d", opens.Load())
	}
}

type w2OpenCountingBackend struct {
	*mockBackend
	opens *atomic.Int32
}

func (b *w2OpenCountingBackend) Open(ctx context.Context, relPath string, offset int64) (io.ReadCloser, error) {
	b.opens.Add(1)
	return b.mockBackend.Open(ctx, relPath, offset)
}

func TestPrecheckPathsMergesCollisionsAndAllDriverNames(t *testing.T) {
	report := PrecheckPaths(provider.DriverOneDrive, "/", []string{"dir/Bad:Name.txt", "dir/bad:name.txt"})
	if report.IncompatibleCount != 2 {
		t.Fatalf("expected 2 incompatible items, got %+v", report.Items)
	}
	byPath := map[string]PathPrecheckIssue{}
	for _, it := range report.Items {
		byPath[it.RelPath] = it
	}
	second := byPath["dir/bad:name.txt"]
	if !strings.Contains(second.Reason, "冲突") || !strings.Contains(second.Reason, "不支持") {
		t.Fatalf("expected merged rule and collision reason, got %+v", second)
	}
	if second.Component != "bad:name.txt" {
		t.Fatalf("component = %q, want bad:name.txt", second.Component)
	}
	for _, drv := range []provider.DriverType{
		provider.DriverWebDAV, provider.DriverQuark, provider.DriverUC, provider.DriverPan123,
		provider.DriverCloud189, provider.DriverCloud139, provider.DriverWopan, provider.DriverPan115,
		provider.DriverAliyunDrive, provider.DriverBaiduPan, provider.DriverCtFile, provider.DriverHuaweiDrive,
		provider.DriverWPS, provider.DriverXunlei, provider.DriverGuangYaPan, provider.DriverPikPak,
		provider.DriverOneDrive, provider.DriverGDrive, provider.DriverDropbox, provider.DriverMega,
		provider.DriverPCloud, provider.DriverICloudDrive, provider.DriverSFTP, provider.DriverSMB,
		provider.DriverS3, provider.DriverBox, provider.DriverAzureBlob, provider.DriverSeafile,
	} {
		name := precheckDriverName(drv)
		if name == "" || name == string(drv) {
			t.Fatalf("driver %q missing friendly precheck name (got %q)", drv, name)
		}
	}
}

func TestDeletePlanMonotonicExpiryAndNilFileClose(t *testing.T) {
	plan, err := buildDeletePlan(t.Context(), "p1", []Action{
		{Type: ActionUpload, RelPath: "a/1.txt", EntryType: EntryFile, Size: 1},
		{Type: ActionUpload, RelPath: "b/2.txt", EntryType: EntryFile, Size: 2},
		{Type: ActionUpload, RelPath: "c/3.txt", EntryType: EntryFile, Size: 3},
	}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.valid() {
		t.Fatal("fresh plan should be valid")
	}
	if plan.details.Total != 3 || len(plan.details.Directories) != 3 {
		t.Fatalf("precomputed details = %+v", plan.details)
	}
	s := NewScheduler(newMockStateStore(), nil, nil)
	defer s.Stop()
	s.tasks["t"] = &taskRuntime{circuitOpen: true, deletePlan: plan}
	page, err := s.ReadPlan(t.Context(), "t", "p1", "", "", "", "", 1, 1, nil)
	if err != nil || page.Total != 3 || len(page.Items) != 1 || page.Items[0].Path != "b/2.txt" || !page.HasMore || page.NextOffset != 2 || len(page.Directories) != 3 {
		t.Fatalf("unfiltered ReadPlan page = %+v, err=%v", page, err)
	}
	plan.expiresAt = time.Now().Add(-time.Second)
	if plan.valid() {
		t.Fatal("expired plan should be invalid")
	}
	plan.close()
	plan.close() // double close must not panic
}

func TestTaskForControlInitializedByReloadAndLoadTaskLocked(t *testing.T) {
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: "t1", RemoteID: "r1", LocalPath: t.TempDir(), Mode: ModeUploadOnly,
		Enabled: true, SupportsDelta: true, Status: StatusCircuitOpen,
	})
	s := NewScheduler(store, newMockBackend(provider.Capabilities{SupportsDelta: true}), nil)
	defer s.Stop()

	// Create placeholder via taskForControl before ReloadTasks.
	tr := s.taskForControl("t1")
	if tr.initialized {
		t.Fatal("taskForControl placeholder must not be marked initialized")
	}
	if err := s.ReloadTasks(t.Context()); err != nil {
		t.Fatalf("ReloadTasks: %v", err)
	}
	if !tr.initialized || !tr.supportsDelta || !tr.circuitOpen || tr.spec.RemoteID != "r1" {
		t.Fatalf("ReloadTasks did not initialize placeholder taskRuntime: %+v", tr)
	}
}

func TestPendingFlagsPreservedOnPreExecutionFailure(t *testing.T) {
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: "t1", RemoteID: "r1", LocalPath: t.TempDir(), Mode: ModeBidirectional, Enabled: true,
	})
	failOpener := &schedTestOpener{openFn: func(context.Context, string, string) (provider.Backend, bool, error) {
		return nil, false, errors.New("network down")
	}}
	s := NewScheduler(store, failOpener, nil)
	defer s.Stop()
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	tr := s.tasks["t1"]
	tr.pendingResume = true
	tr.pendingWatch = true
	tr.partialRetryPending = true
	tr.conflictScanPending = true
	tr.resumePending = true
	tr.verificationPending = true
	s.mu.Unlock()

	runAndWait(t, s, "t1")

	s.mu.Lock()
	defer s.mu.Unlock()
	if !tr.pendingResume || !tr.pendingWatch || !tr.partialRetryPending || !tr.conflictScanPending || !tr.resumePending || !tr.verificationPending {
		t.Fatalf("pending flags were cleared despite pre-execution failure: resume=%v watch=%v partial=%v conflict=%v actionResume=%v verify=%v",
			tr.pendingResume, tr.pendingWatch, tr.partialRetryPending, tr.conflictScanPending, tr.resumePending, tr.verificationPending)
	}
}

type w2CountingDeltaStore struct {
	*mockStateStore
	baselineLoads atomic.Int32
	remoteLoads   atomic.Int32
	localLoads    atomic.Int32
}

func (s *w2CountingDeltaStore) LoadBaseline(ctx context.Context, taskID string) (map[string]BaselineEntry, error) {
	s.baselineLoads.Add(1)
	return s.mockStateStore.LoadBaseline(ctx, taskID)
}

func (s *w2CountingDeltaStore) LoadRemoteTree(ctx context.Context, taskID string) (map[string]RemoteEntry, error) {
	s.remoteLoads.Add(1)
	return s.mockStateStore.LoadRemoteTree(ctx, taskID)
}

func (s *w2CountingDeltaStore) LoadLocalTree(ctx context.Context, taskID string) (map[string]LocalEntry, error) {
	s.localLoads.Add(1)
	return s.mockStateStore.LoadLocalTree(ctx, taskID)
}

func TestTriggerDeltaZeroChangeFastPathSkipsTreeLoads(t *testing.T) {
	dir := t.TempDir()
	baseStore := newMockStateStore()
	baseStore.addTask(TaskSpec{
		ID: "d1", RemoteID: "r1", LocalPath: dir, Mode: ModeBidirectional,
		WatchEnabled: true, SupportsDelta: true, RemoteCursor: "cur-1", Enabled: true,
	})
	store := &w2CountingDeltaStore{mockStateStore: baseStore}
	b := newMockBackend(provider.Capabilities{SupportsDelta: true})
	var deltaCalls atomic.Int32
	b.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
		deltaCalls.Add(1)
		if cursor != "cur-1" {
			return nil, "", false, errors.New("unexpected cursor: " + cursor)
		}
		return nil, "cur-2", false, nil
	}
	s := NewScheduler(store, b, nil, WithTickInterval(time.Hour))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()

	// Mark cached local state as synced with current watcher epoch.
	watchComplete, epoch := s.watcher.TaskWatchState("d1")
	if !watchComplete {
		t.Fatal("expected watch complete on temp dir")
	}
	s.mu.Lock()
	tr := s.tasks["d1"]
	tr.hasCompletedFull = true
	tr.localWatchSynced = true
	tr.localWatchEpoch = epoch
	s.mu.Unlock()

	if err := s.RunNow(t.Context(), "d1", TriggerDelta); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, "d1")
	if run := baseStore.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("delta fast path run = %+v", run)
	}
	if deltaCalls.Load() != 1 {
		t.Fatalf("expected 1 DeltaList call, got %d", deltaCalls.Load())
	}
	if spec, err := baseStore.GetTaskSpec(t.Context(), "d1"); err != nil || spec.RemoteCursor != "cur-2" {
		t.Fatalf("expected cursor advanced to cur-2, got spec=%+v err=%v", spec, err)
	}
	if store.baselineLoads.Load() != 0 || store.remoteLoads.Load() != 0 || store.localLoads.Load() != 0 {
		t.Fatalf("expected zero SQLite tree loads on zero-change delta fast path, got base=%d rem=%d loc=%d",
			store.baselineLoads.Load(), store.remoteLoads.Load(), store.localLoads.Load())
	}
}

func TestResumeInterruptedActionsCancelDoesNotSkip(t *testing.T) {
	dir := t.TempDir()
	store := &w2CancelActionStore{mockStateStore: newMockStateStore()}
	store.actions = []ResumableAction{{
		ID: 1, RunID: "old", ActionType: string(ActionMoveLocal), RelPath: "a", TargetPath: "b",
		ProgressJSON: marshalActionCheckpoint(Action{Type: ActionMoveLocal, RelPath: "a", TargetPath: "b", EntryType: EntryFile}, nil),
	}}
	root, err := openLocalRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	exec := NewExecutor(store, nil, nil, NewProgressTracker(nil, time.Second), nil, nil)
	res := exec.ResumeInterruptedActions(ctx, TaskSpec{ID: "t", LocalPath: dir, Mode: ModeBidirectional}, root, &RunRecord{ID: "r"}, newMockBackend(provider.Capabilities{}), nil, nil, nil)
	if !res.Canceled || res.Fallback {
		t.Fatalf("expected Canceled=true Fallback=false, got %+v", res)
	}
	if store.skippedCount != 0 {
		t.Fatalf("canceled recovery must not mark actions skipped, got %d", store.skippedCount)
	}
}

type w2CancelActionStore struct {
	*mockStateStore
	actions      []ResumableAction
	skippedCount int
}

func (s *w2CancelActionStore) CheckpointActionProgress(context.Context, int64, string) error {
	return nil
}
func (s *w2CancelActionStore) ListResumableActions(context.Context, string) ([]ResumableAction, error) {
	return s.actions, nil
}
func (s *w2CancelActionStore) ListCompletedMoveTargets(context.Context, string) ([]CompletedMoveTarget, error) {
	return nil, nil
}
func (s *w2CancelActionStore) HasResumableActions(context.Context, string) (bool, error) {
	return len(s.actions) > 0, nil
}
func (s *w2CancelActionStore) InsertSyncActions(context.Context, string, string, []ActionRecord) ([]int64, error) {
	return nil, nil
}
func (s *w2CancelActionStore) UpdateSyncActionState(_ context.Context, _ int64, state, _ string) error {
	if state == "skipped" {
		s.skippedCount++
	}
	return nil
}

func TestSweepStartupTempFilesSkipsUploadOnlyAndMirrorUpload(t *testing.T) {
	upDir := t.TempDir()
	mirDir := t.TempDir()
	biDir := t.TempDir()
	upTmp := writeLocalFile(t, upDir, downloadTempPrefix+"keep1", "x")
	mirTmp := writeLocalFile(t, mirDir, downloadTempPrefix+"keep2", "y")
	biTmp := writeLocalFile(t, biDir, downloadTempPrefix+"rm", "z")

	s := NewScheduler(newMockStateStore(), nil, nil)
	defer s.Stop()
	s.tasks["up"] = &taskRuntime{spec: TaskSpec{ID: "up", LocalPath: upDir, Mode: ModeUploadOnly}}
	s.tasks["mir"] = &taskRuntime{spec: TaskSpec{ID: "mir", LocalPath: mirDir, Mode: ModeMirrorUpload}}
	s.tasks["bi"] = &taskRuntime{spec: TaskSpec{ID: "bi", LocalPath: biDir, Mode: ModeBidirectional}}
	s.sweepStartupTempFiles(t.Context())

	if _, err := os.Stat(upTmp); err != nil {
		t.Fatalf("upload_only temp file should not be swept: %v", err)
	}
	if _, err := os.Stat(mirTmp); err != nil {
		t.Fatalf("mirror_upload temp file should not be swept: %v", err)
	}
	if _, err := os.Stat(biTmp); !os.IsNotExist(err) {
		t.Fatalf("bidirectional download temp file should be swept, got err=%v", err)
	}
}

func TestPreviewSkipItemsInheritsParentReason(t *testing.T) {
	local := map[string]LocalEntry{
		"bad:dir":           {RelPath: "bad:dir", EntryType: EntryDir, Skipped: true},
		"bad:dir/child.txt": {RelPath: "bad:dir/child.txt", EntryType: EntryFile, Skipped: true},
	}
	precheck := PathPrecheckReport{
		Items: []PathPrecheckIssue{{RelPath: "bad:dir", Reason: "父目录不兼容"}},
	}
	items := previewSkipItems(local, nil, NewIgnoreMatcher(nil), FileSizeFilter{}, LocalScanReport{}, precheck)
	if len(items) != 2 || items[1].Reason != "父目录不兼容" {
		t.Fatalf("expected child to inherit parent skip reason, got %+v", items)
	}
}

func TestFinishAuditOnlyAdvancesTimestampOnCompletedRun(t *testing.T) {
	s := NewScheduler(newMockStateStore(), nil, nil)
	defer s.Stop()
	tr := &taskRuntime{}
	s.finishAudit(tr, AuditModeFull, false)
	if !tr.lastAuditAt.IsZero() {
		t.Fatal("failed/canceled audit must not advance lastAuditAt")
	}
	s.finishAudit(tr, AuditModeFull, true)
	if tr.lastAuditAt.IsZero() {
		t.Fatal("completed audit must advance lastAuditAt")
	}
}

func TestRepairRootWatchesBackoffAndAlertSuppression(t *testing.T) {
	events := &mockEventSink{}
	s := NewScheduler(newMockStateStore(), nil, events)
	defer s.Stop()
	tr := &taskRuntime{initialized: true, spec: TaskSpec{ID: "t1", WatchEnabled: true, Enabled: true}}
	s.tasks["t1"] = tr
	s.recordWatchFailure("t1", filepath.Join(t.TempDir(), "root"), errors.New("enosys"))
	s.recordWatchFailure("t1", filepath.Join(t.TempDir(), "root"), errors.New("enosys"))
	events.mu.Lock()
	alertCount := len(events.events)
	events.mu.Unlock()
	if alertCount != 1 {
		t.Fatalf("expected duplicate alert suppression (1 alert), got %d", alertCount)
	}
	if tr.watchRepairAfter.IsZero() || tr.watchRepairFailures != 2 {
		t.Fatalf("expected backoff state, got failures=%d after=%v", tr.watchRepairFailures, tr.watchRepairAfter)
	}
}
