package engine

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// memoryAuditStore layers in-memory audit persistence over mockStateStore so
// sampling audits can run end-to-end without SQLite.
type memoryAuditStore struct {
	*mockStateStore

	auditMu          sync.Mutex
	runs             map[string]AuditRun
	order            []string
	items            []AuditItem
	auditInterval    time.Duration
	hashlessInterval time.Duration
	samplePercent    int
}

func newMemoryAuditStore() *memoryAuditStore {
	return &memoryAuditStore{
		mockStateStore: newMockStateStore(),
		runs:           make(map[string]AuditRun),
		samplePercent:  100,
	}
}

func (m *memoryAuditStore) CreateAuditRun(_ context.Context, run AuditRun) error {
	m.auditMu.Lock()
	defer m.auditMu.Unlock()
	m.runs[run.ID] = run
	m.order = append(m.order, run.ID)
	return nil
}

func (m *memoryAuditStore) UpdateAuditRunProgress(_ context.Context, runID string, total, processed, matched, mismatch, unverifiable, skipped, failed int) error {
	m.auditMu.Lock()
	defer m.auditMu.Unlock()
	run, ok := m.runs[runID]
	if !ok {
		return nil
	}
	run.TotalFiles, run.ProcessedFiles = total, processed
	run.MatchedFiles, run.MismatchFiles = matched, mismatch
	run.UnverifiableFiles, run.SkippedFiles, run.ErrorFiles = unverifiable, skipped, failed
	m.runs[runID] = run
	return nil
}

func (m *memoryAuditStore) FinalizeAuditRun(_ context.Context, run AuditRun) error {
	m.auditMu.Lock()
	defer m.auditMu.Unlock()
	m.runs[run.ID] = run
	return nil
}

func (m *memoryAuditStore) AppendAuditItems(_ context.Context, items []AuditItem) error {
	m.auditMu.Lock()
	defer m.auditMu.Unlock()
	m.items = append(m.items, items...)
	return nil
}

func (m *memoryAuditStore) ListAuditRuns(_ context.Context, taskID string, limit int) ([]AuditRun, error) {
	m.auditMu.Lock()
	defer m.auditMu.Unlock()
	var out []AuditRun
	for i := len(m.order) - 1; i >= 0 && len(out) < limit; i-- {
		run := m.runs[m.order[i]]
		if run.TaskID == taskID {
			out = append(out, run)
		}
	}
	return out, nil
}

func (m *memoryAuditStore) LatestAuditRun(ctx context.Context, taskID string) (AuditRun, bool, error) {
	return m.latestByMode(taskID, "")
}

func (m *memoryAuditStore) LatestAuditRunByMode(_ context.Context, taskID, mode string) (AuditRun, bool, error) {
	return m.latestByMode(taskID, auditRunModeForTest(mode))
}

func (m *memoryAuditStore) latestByMode(taskID, mode string) (AuditRun, bool, error) {
	m.auditMu.Lock()
	defer m.auditMu.Unlock()
	for i := len(m.order) - 1; i >= 0; i-- {
		run := m.runs[m.order[i]]
		if run.TaskID != taskID {
			continue
		}
		if mode != "" && auditRunModeForTest(run.AuditMode) != mode {
			continue
		}
		return run, true, nil
	}
	return AuditRun{}, false, nil
}

func (m *memoryAuditStore) GlobalAuditInterval(context.Context) (time.Duration, error) {
	return m.auditInterval, nil
}

func (m *memoryAuditStore) GlobalHashlessAuditConfig(context.Context) (time.Duration, int, error) {
	return m.hashlessInterval, m.samplePercent, nil
}

func auditRunModeForTest(mode string) string {
	if mode == "" {
		return AuditModeFull
	}
	return mode
}

func waitForAudit(t *testing.T, sched *Scheduler, taskID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for sched.AuditRunning(taskID) {
		if time.Now().After(deadline) {
			t.Fatalf("audit for %s did not finish", taskID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func seedHashlessSamplingTask(t *testing.T, store *memoryAuditStore, backend *mockBackend, localContent, remoteContent string) (string, string) {
	t.Helper()
	const taskID = "task-sample"
	localDir := t.TempDir()
	modTime := time.Unix(1_700_000_000, 0).UTC()
	localFile := writeLocalFile(t, localDir, "docs/report.txt", localContent)
	if err := os.Chtimes(localFile, modTime, modTime); err != nil {
		t.Fatalf("chtimes local: %v", err)
	}
	info, err := os.Stat(localFile)
	if err != nil {
		t.Fatalf("stat local: %v", err)
	}
	dev, ino := extractDevIno(info)

	backend.seedFile("docs/report.txt", []byte(remoteContent), modTime)

	store.addTask(TaskSpec{
		ID:                  taskID,
		LocalPath:           localDir,
		RemotePath:          "",
		Mode:                ModeBidirectional,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeleteIgnore,
		Enabled:             true,
		Status:              StatusIdle,
		RemoteHashAvailable: false,
	})
	store.baselines[taskID] = map[string]BaselineEntry{
		"docs/report.txt": {
			RelPath:         "docs/report.txt",
			EntryType:       EntryFile,
			Size:            int64(len(localContent)),
			LocalModTimeNs:  modTime.UnixNano(),
			LocalDev:        dev,
			LocalIno:        ino,
			RemoteSize:      int64(len(remoteContent)),
			RemoteModTimeNs: modTime.UnixNano(),
		},
	}
	store.conflicts = nil
	return taskID, localFile
}

func TestHashlessSamplingAuditDetectsSameSizeSameMtimeContentChange(t *testing.T) {
	ctx := context.Background()
	store := newMemoryAuditStore()
	backend := newMockBackend(provider.DefaultCapabilities(provider.DriverWebDAV))
	taskID, localFile := seedHashlessSamplingTask(t, store, backend, "AAAA", "BBBB")
	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()

	run, err := sched.StartSamplingAudit(ctx, taskID, TriggerManual, 100)
	if err != nil {
		t.Fatalf("StartSamplingAudit: %v", err)
	}
	if run.AuditMode != AuditModeHashlessSample || run.SamplePercent != 100 {
		t.Fatalf("unexpected run mode: %+v", run)
	}
	waitForAudit(t, sched, taskID)

	final, ok, err := store.LatestAuditRunByMode(ctx, taskID, AuditModeHashlessSample)
	if err != nil || !ok {
		t.Fatalf("LatestAuditRunByMode = %+v, %v, %v", final, ok, err)
	}
	if final.Status != RunStatusPartial {
		t.Fatalf("status = %q, want %q (%s)", final.Status, RunStatusPartial, final.ErrorSummary)
	}
	if final.CandidateFiles != 1 || final.ProcessedFiles != 1 {
		t.Fatalf("candidate/processed = %d/%d, want 1/1", final.CandidateFiles, final.ProcessedFiles)
	}
	if final.MismatchFiles != 1 || final.ConflictFiles != 1 {
		t.Fatalf("mismatch/conflict = %d/%d, want 1/1", final.MismatchFiles, final.ConflictFiles)
	}

	store.auditMu.Lock()
	items := append([]AuditItem(nil), store.items...)
	store.auditMu.Unlock()
	var mismatch *AuditItem
	for i := range items {
		if items[i].Status == AuditItemMismatch {
			mismatch = &items[i]
		}
	}
	if mismatch == nil || mismatch.LocalHash == "" || mismatch.RemoteHash == "" ||
		mismatch.LocalHash == mismatch.RemoteHash {
		t.Fatalf("mismatch audit item must carry both content hashes: %+v", items)
	}

	conflicts := append([]Conflict(nil), store.conflicts...)
	if len(conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want exactly 1", conflicts)
	}
	c := conflicts[0]
	if c.RelPath != "docs/report.txt" || c.ConflictType != ConflictTypeModifyModify || c.ResolutionApplied != "skipped" {
		t.Fatalf("unexpected conflict: %+v", c)
	}
	if !c.LocalMeta.Present || !c.RemoteMeta.Present || c.LocalMeta.Hash == "" {
		t.Fatalf("conflict must keep both sides: %+v", c)
	}
	if c.RemoteMeta.Size != int64(len("BBBB")) {
		t.Fatalf("remote conflict meta = %+v, want size 4", c.RemoteMeta)
	}
	// Hashless remotes have no provider hash; the computed content hashes stay
	// on the audit item instead so conflict resolution is not misled.
	if c.RemoteMeta.Hash != "" {
		t.Fatalf("remote conflict meta must not carry a provider hash: %+v", c.RemoteMeta)
	}

	// The audit is read-only: both sides keep their original bytes.
	localBytes, err := os.ReadFile(localFile)
	if err != nil {
		t.Fatalf("read local after audit: %v", err)
	}
	if string(localBytes) != "AAAA" {
		t.Fatalf("local content changed to %q", string(localBytes))
	}
	remoteBytes, ok := backend.readFile("docs/report.txt")
	if !ok || string(remoteBytes) != "BBBB" {
		t.Fatalf("remote content changed to %q", string(remoteBytes))
	}
}

func TestHashlessSamplingAuditMatchCreatesNoConflict(t *testing.T) {
	ctx := context.Background()
	store := newMemoryAuditStore()
	backend := newMockBackend(provider.DefaultCapabilities(provider.DriverWebDAV))
	taskID, _ := seedHashlessSamplingTask(t, store, backend, "same-bytes", "same-bytes")
	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()

	if _, err := sched.StartSamplingAudit(ctx, taskID, TriggerManual, 100); err != nil {
		t.Fatalf("StartSamplingAudit: %v", err)
	}
	waitForAudit(t, sched, taskID)

	final, ok, err := store.LatestAuditRunByMode(ctx, taskID, AuditModeHashlessSample)
	if err != nil || !ok {
		t.Fatalf("LatestAuditRunByMode = %+v, %v, %v", final, ok, err)
	}
	if final.Status != RunStatusSuccess || final.MatchedFiles != 1 || final.MismatchFiles != 0 {
		t.Fatalf("unexpected match result: %+v", final)
	}
	conflicts := len(store.conflicts)
	if conflicts != 0 {
		t.Fatalf("conflicts = %d, want 0", conflicts)
	}
}

func TestScheduledHashlessSamplingAuditRunsAndSkipsHashCapableTasks(t *testing.T) {
	ctx := context.Background()
	store := newMemoryAuditStore()
	store.hashlessInterval = 24 * time.Hour
	store.samplePercent = 100
	backend := newMockBackend(provider.DefaultCapabilities(provider.DriverWebDAV))
	hashlessTask, _ := seedHashlessSamplingTask(t, store, backend, "AAAA", "BBBB")

	// A hash-capable connection must not receive scheduled sampling audits.
	store.addTask(TaskSpec{
		ID:                  "task-hashful",
		LocalPath:           t.TempDir(),
		Mode:                ModeBidirectional,
		Enabled:             true,
		Status:              StatusIdle,
		RemoteHashAvailable: true,
	})
	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()
	if _, err := sched.loadTaskLocked(ctx, hashlessTask); err != nil {
		t.Fatalf("load hashless task: %v", err)
	}
	if _, err := sched.loadTaskLocked(ctx, "task-hashful"); err != nil {
		t.Fatalf("load hashful task: %v", err)
	}

	sched.triggerDueTasks(time.Now())
	waitForAudit(t, sched, hashlessTask)

	runs, err := store.ListAuditRuns(ctx, hashlessTask, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("hashless runs = %+v, %v", runs, err)
	}
	if runs[0].TriggerType != TriggerSchedule || runs[0].AuditMode != AuditModeHashlessSample {
		t.Fatalf("unexpected scheduled run: %+v", runs[0])
	}
	hashfulRuns, err := store.ListAuditRuns(ctx, "task-hashful", 10)
	if err != nil {
		t.Fatalf("list hashful runs: %v", err)
	}
	if len(hashfulRuns) != 0 {
		t.Fatalf("hash-capable task should not be sampled: %+v", hashfulRuns)
	}
}

func TestSampleAuditPathsIsBoundedAndDeterministic(t *testing.T) {
	paths := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}
	first := sampleAuditPaths(paths, 30, "run-1")
	if len(first) != 3 {
		t.Fatalf("sample size = %d, want 3", len(first))
	}
	second := sampleAuditPaths(paths, 30, "run-1")
	if len(second) != len(first) {
		t.Fatalf("deterministic sample size changed: %d vs %d", len(second), len(first))
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("deterministic sample differs at %d: %q vs %q", i, first[i], second[i])
		}
	}
	if all := sampleAuditPaths(paths, 100, "run-1"); len(all) != len(paths) {
		t.Fatalf("100%% sample size = %d, want %d", len(all), len(paths))
	}
	if none := sampleAuditPaths(nil, 50, "run-1"); len(none) != 0 {
		t.Fatalf("empty input sample = %v", none)
	}
}
