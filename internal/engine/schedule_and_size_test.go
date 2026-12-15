package engine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func makeEngineScheduleGrid(fill bool) [][]bool {
	g := make([][]bool, 7)
	for d := 0; d < 7; d++ {
		g[d] = make([]bool, 24)
		for h := 0; h < 24; h++ {
			g[d][h] = fill
		}
	}
	return g
}

func TestIsScheduleAllowedWeekdaysAndHours(t *testing.T) {
	// Disabled schedule always allows.
	allFalse := makeEngineScheduleGrid(false)
	mon9 := time.Date(2026, time.November, 23, 9, 30, 0, 0, time.UTC) // Monday
	if !IsScheduleAllowed(false, allFalse, mon9) {
		t.Fatalf("expected disabled schedule to allow")
	}
	// Nil or malformed grid always allows.
	if !IsScheduleAllowed(true, nil, mon9) {
		t.Fatalf("expected nil grid to allow")
	}
	if !IsScheduleAllowed(true, [][]bool{{false}}, mon9) {
		t.Fatalf("expected malformed grid to allow")
	}

	// Verify weekday mapping Mon=0 .. Sun=6 across all 7 days and boundary hours 0 and 23.
	// 2026-11-23 is Monday through 2026-11-29 Sunday.
	for dayOffset := 0; dayOffset < 7; dayOffset++ {
		dayDate := time.Date(2026, time.November, 23+dayOffset, 0, 0, 0, 0, time.UTC)
		for _, hour := range []int{0, 12, 23} {
			grid := makeEngineScheduleGrid(false)
			grid[dayOffset][hour] = true

			allowedAt := time.Date(dayDate.Year(), dayDate.Month(), dayDate.Day(), hour, 15, 0, 0, time.UTC)
			if !IsScheduleAllowed(true, grid, allowedAt) {
				t.Fatalf("expected allowed for dayOffset=%d (%s) hour=%d", dayOffset, allowedAt.Weekday(), hour)
			}

			otherHour := (hour + 1) % 24
			blockedAt := time.Date(dayDate.Year(), dayDate.Month(), dayDate.Day(), otherHour, 15, 0, 0, time.UTC)
			if IsScheduleAllowed(true, grid, blockedAt) {
				t.Fatalf("expected blocked for dayOffset=%d (%s) hour=%d", dayOffset, blockedAt.Weekday(), otherHour)
			}
		}
	}
}

func TestSchedulerResumesWhenScheduleAllows(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	spec := TaskSpec{
		ID: "scheduled", RemoteID: "remote", LocalPath: t.TempDir(), RemotePath: "/sync",
		Mode: ModeUploadOnly, Enabled: true, WatchEnabled: true,
		ScheduleEnabled: true, ScheduleGrid: makeEngineScheduleGrid(false),
	}
	st := newMockStateStore()
	st.addTask(spec)
	backend := newMockBackend(provider.DefaultCapabilities(provider.DriverWebDAV))
	sched := NewScheduler(st, backend, nil, WithTickInterval(time.Hour))
	defer sched.Stop()
	if err := sched.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sched.Pause(spec.ID); err != nil {
		t.Fatal(err)
	}
	writeLocalFile(t, spec.LocalPath, "pending.txt", "content")
	if err := sched.Resume(ctx, spec.ID); err != nil {
		t.Fatal(err)
	}
	sched.triggerDueTasks(time.Now())
	if err := sched.WaitTaskIdle(ctx, spec.ID); err != nil {
		t.Fatal(err)
	}
	if runs := st.getRuns(); len(runs) != 0 {
		t.Fatalf("expected no sync runs outside the schedule, got %+v", runs)
	}

	spec.ScheduleGrid = makeEngineScheduleGrid(true)
	st.addTask(spec)
	if err := sched.ReloadTasks(ctx); err != nil {
		t.Fatal(err)
	}
	sched.triggerDueTasks(time.Now())
	if err := sched.WaitTaskIdle(ctx, spec.ID); err != nil {
		t.Fatal(err)
	}
	if run := st.lastRun(); run.TriggerType != TriggerResume || run.Status != RunStatusSuccess {
		t.Fatalf("expected a successful resume run, got %+v", run)
	}
	if _, ok := backend.readFile("pending.txt"); !ok {
		t.Fatal("file created during pause was not synced")
	}
}

func TestSchedulerConsumesWatchChangesWhenScheduleAllows(t *testing.T) {
	ctx := t.Context()
	spec := TaskSpec{
		ID: "scheduled-watch", RemoteID: "remote", LocalPath: t.TempDir(), RemotePath: "/sync",
		Mode: ModeUploadOnly, Enabled: true, WatchEnabled: true,
		ScheduleEnabled: true, ScheduleGrid: makeEngineScheduleGrid(false),
	}
	store := newMockStateStore()
	store.addTask(spec)
	backend := newMockBackend(provider.DefaultCapabilities(provider.DriverWebDAV))
	sched := NewScheduler(store, backend, nil, WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}))
	defer sched.Stop()
	if err := sched.Start(ctx); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, sched, spec.ID)
	path := writeLocalFile(t, spec.LocalPath, "pending.txt", "content")
	sched.watcher.markTaskDirty(spec.ID, path, "pending.txt", false)
	sched.handleWatchDirty(spec.ID)
	sched.triggerDueTasks(time.Now())
	waitIdle(t, sched, spec.ID)
	if runs := store.getRuns(); len(runs) != 1 {
		t.Fatalf("expected only the initial manual run during the closed window, got %+v", runs)
	}

	spec.ScheduleGrid = makeEngineScheduleGrid(true)
	store.addTask(spec)
	if err := sched.ReloadTasks(ctx); err != nil {
		t.Fatal(err)
	}
	sched.triggerDueTasks(time.Now())
	waitIdle(t, sched, spec.ID)
	if run := store.lastRun(); run.TriggerType != TriggerWatch || run.Status != RunStatusSuccess {
		t.Fatalf("expected a watch run when the window reopened, got %+v", run)
	}
	if data, ok := backend.readFile("pending.txt"); !ok || string(data) != "content" {
		t.Fatalf("file created during the closed window was not uploaded, got %q", data)
	}
}

func TestScanLocalAndScanRemoteMaxFileSizeFilter(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	// Create 3 files: 100 bytes (keep), 1024 bytes (exact limit -> keep), 1025 bytes (skip).
	if err := os.WriteFile(filepath.Join(root, "small.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "exact.bin"), make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "large.bin"), make([]byte, 1025), 0o644); err != nil {
		t.Fatal(err)
	}

	// With maxFileSizeBytes = 1024: large.bin must be skipped; sub dir, small.bin, exact.bin kept.
	localEntries, err := ScanLocal(ctx, root, nil, nil, provider.HashNone, FileSizeFilter{MaxBytes: 1024})
	if err != nil {
		t.Fatalf("ScanLocal: %v", err)
	}
	if _, ok := localEntries["small.bin"]; !ok {
		t.Fatalf("expected small.bin to be included")
	}
	if _, ok := localEntries["exact.bin"]; !ok {
		t.Fatalf("expected exact.bin at exact limit to be included")
	}
	if _, ok := localEntries["sub"]; !ok {
		t.Fatalf("expected directory sub to be included")
	}
	if !localEntries["sub/large.bin"].Skipped {
		t.Fatal("expected a skipped entry for sub/large.bin")
	}

	// Without limit (0), all files must be included.
	allLocal, err := ScanLocal(ctx, root, nil, nil, provider.HashNone)
	if err != nil {
		t.Fatalf("ScanLocal unlimited: %v", err)
	}
	if _, ok := allLocal["sub/large.bin"]; !ok {
		t.Fatalf("expected sub/large.bin when limit=0")
	}

	// Test ScanRemote full BFS and delta filtering.
	backend := &sizeFilterMockBackend{
		listEntries: map[string][]provider.RemoteEntry{
			"": {
				{Name: "sub", RelPath: "sub", IsDir: true, RemoteID: "d1"},
				{Name: "small.bin", RelPath: "small.bin", Size: 100, RemoteID: "f1"},
				{Name: "exact.bin", RelPath: "exact.bin", Size: 1024, RemoteID: "f2"},
				{Name: "huge.bin", RelPath: "huge.bin", Size: 2048, RemoteID: "f3"},
			},
			"sub": {
				{Name: "nested_huge.bin", RelPath: "sub/nested_huge.bin", Size: 4096, RemoteID: "f4"},
			},
		},
		deltaChanges: []provider.DeltaChange{
			{RemoteID: "f5", RelPath: "delta_small.bin", EntryType: "file", Size: 512},
			{RemoteID: "f6", RelPath: "delta_huge.bin", EntryType: "file", Size: 5000},
		},
	}

	remSnap, cur, err := ScanRemote(ctx, backend, nil, nil, "", false, FileSizeFilter{MaxBytes: 1024})
	if err != nil {
		t.Fatalf("ScanRemote BFS: %v", err)
	}
	if _, ok := remSnap["small.bin"]; !ok {
		t.Fatalf("expected small.bin in remote BFS")
	}
	if _, ok := remSnap["exact.bin"]; !ok {
		t.Fatalf("expected exact.bin in remote BFS")
	}
	if _, ok := remSnap["sub"]; !ok {
		t.Fatalf("expected sub dir in remote BFS")
	}
	if !remSnap["huge.bin"].Skipped {
		t.Fatal("expected a skipped entry for huge.bin in remote BFS")
	}
	if !remSnap["sub/nested_huge.bin"].Skipped {
		t.Fatal("expected a skipped entry for sub/nested_huge.bin in remote BFS")
	}

	// Delta pass with maxFileSizeBytes=1024
	remSnap2, _, err := ScanRemote(ctx, backend, nil, remSnap, cur, false, FileSizeFilter{MaxBytes: 1024})
	if err != nil {
		t.Fatalf("ScanRemote Delta: %v", err)
	}
	if _, ok := remSnap2["delta_small.bin"]; !ok {
		t.Fatalf("expected delta_small.bin in delta pass")
	}
	if !remSnap2["delta_huge.bin"].Skipped {
		t.Fatal("expected a skipped entry for delta_huge.bin in delta pass")
	}
}

func TestTransformedRemoteSizeLimitsPreserveStorageSize(t *testing.T) {
	filter := FileSizeFilter{MinBytes: 1, MaxBytes: 1024}
	for _, tc := range []struct {
		stored, plain int64
		skipped       bool
	}{
		{32, 0, true}, {1072, 1024, false}, {100, 1025, true},
	} {
		listed := provider.RemoteEntry{Size: tc.stored, LogicalSize: tc.plain, HasLogicalSize: true}
		entry := remoteEntryFromListed("f", "f", listed, filter)
		if entry.Size != tc.stored || entry.Skipped != tc.skipped {
			t.Fatalf("stored %d, plaintext %d: %+v", tc.stored, tc.plain, entry)
		}
		if tc.skipped {
			items := previewSkipItems(nil, map[string]RemoteEntry{"f": entry}, NewIgnoreMatcher(nil), filter, LocalScanReport{}, PathPrecheckReport{})
			if len(items) != 1 || items[0].Reason != "超出任务文件大小范围" {
				t.Fatalf("missing preview reason: %+v", items)
			}
		}
	}
}

func TestScanLocalAndScanRemoteMinFileSizeFilter(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	if err := os.WriteFile(filepath.Join(root, "empty.bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "one.bin"), []byte{1}, 0o644); err != nil {
		t.Fatal(err)
	}

	localEntries, err := ScanLocal(ctx, root, nil, nil, provider.HashNone, FileSizeFilter{MinBytes: 1})
	if err != nil {
		t.Fatalf("ScanLocal: %v", err)
	}
	if !localEntries["empty.bin"].Skipped {
		t.Fatal("expected empty.bin to be skipped by min size filter")
	}
	if localEntries["one.bin"].Skipped {
		t.Fatal("expected one.bin to be included by min size filter")
	}

	backend := &sizeFilterMockBackend{
		listEntries: map[string][]provider.RemoteEntry{
			"": {
				{Name: "empty.bin", RelPath: "empty.bin", Size: 0, RemoteID: "f0"},
				{Name: "one.bin", RelPath: "one.bin", Size: 1, RemoteID: "f1"},
			},
		},
	}
	remSnap, _, err := ScanRemote(ctx, backend, nil, nil, "", false, FileSizeFilter{MinBytes: 1})
	if err != nil {
		t.Fatalf("ScanRemote: %v", err)
	}
	if !remSnap["empty.bin"].Skipped {
		t.Fatal("expected remote empty.bin to be skipped by min size filter")
	}
	if remSnap["one.bin"].Skipped {
		t.Fatal("expected remote one.bin to be included by min size filter")
	}
}

func TestSchedulerScheduleEnforcementAndMidRunCancel(t *testing.T) {
	ctx := context.Background()
	localDir := t.TempDir()

	// Schedule grid where everything is suspended (all false).
	suspendedGrid := makeEngineScheduleGrid(false)

	spec := TaskSpec{
		ID:              "task-sched",
		RemoteID:        "rem-1",
		LocalPath:       localDir,
		RemotePath:      "/sync",
		Mode:            ModeUploadOnly,
		ScanIntervalSec: 60,
		Enabled:         true,
		Status:          StatusIdle,
		ScheduleEnabled: true,
		ScheduleGrid:    suspendedGrid,
	}

	st := newSchedTestStore(spec)
	var openCalls atomic.Int32
	blockCh := make(chan struct{})
	startedCh := make(chan struct{}, 4)

	opener := &schedTestOpener{
		openFn: func(openCtx context.Context, remoteID, remotePath string) (provider.Backend, bool, error) {
			openCalls.Add(1)
			startedCh <- struct{}{}
			select {
			case <-blockCh:
				return &sizeFilterMockBackend{}, false, nil
			case <-openCtx.Done():
				return nil, false, openCtx.Err()
			}
		},
	}

	sched := NewScheduler(st, opener, nil, WithTickInterval(time.Hour))
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("scheduler Start: %v", err)
	}
	defer sched.Stop()

	// Make task appear overdue for scheduled run.
	sched.mu.Lock()
	sched.tasks[spec.ID].lastFullAt = time.Now().Add(-2 * time.Hour)
	sched.mu.Unlock()

	// 1. triggerDueTasks during suspended hour must NOT start the task.
	sched.triggerDueTasks(time.Now())
	if openCalls.Load() != 0 {
		t.Fatalf("expected 0 runs during suspended hour, got %d", openCalls.Load())
	}

	// 2. handleWatchDirty during suspended hour must NOT start the task.
	sched.handleWatchDirty(spec.ID)
	if openCalls.Load() != 0 {
		t.Fatalf("expected 0 watch runs during suspended hour, got %d", openCalls.Load())
	}

	// 3. Running a scheduled job during an allowed hour, then transitioning into a suspended hour
	// must cancel the non-manual run cleanly with StatusIdle (NOT StatusError).
	allowedGrid := makeEngineScheduleGrid(true)
	spec.ScheduleGrid = allowedGrid
	st.setSpec(spec)
	if err := sched.ReloadTasks(ctx); err != nil {
		t.Fatalf("ReloadTasks: %v", err)
	}
	if err := sched.RunNow(ctx, spec.ID, TriggerSchedule); err != nil {
		t.Fatalf("RunNow scheduled: %v", err)
	}
	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for scheduled run to start")
	}

	// Flip grid to all-false and tick -> must cancel the running non-manual run cleanly.
	sched.mu.Lock()
	sched.tasks[spec.ID].spec.ScheduleGrid = suspendedGrid
	sched.mu.Unlock()
	sched.triggerDueTasks(time.Now())

	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := sched.WaitTaskIdle(waitCtx, spec.ID); err != nil {
		t.Fatalf("WaitTaskIdle after schedule cancel: %v", err)
	}
	if gotStatus := st.lastStatus(); gotStatus != StatusIdle && gotStatus != StatusPaused {
		t.Fatalf("expected idle or paused after schedule suspension cancel, got %q", gotStatus)
	}

	// 4. Manual runs must STILL be allowed during a suspended hour and NOT canceled by triggerDueTasks.
	spec.ScheduleGrid = suspendedGrid
	st.setSpec(spec)
	if err := sched.ReloadTasks(ctx); err != nil {
		t.Fatalf("ReloadTasks suspended: %v", err)
	}
	if err := sched.RunNow(ctx, spec.ID, TriggerManual); err != nil {
		t.Fatalf("RunNow manual during suspended hour: %v", err)
	}
	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for manual run to start")
	}
	// Tick during suspended hour must NOT cancel manual run.
	sched.triggerDueTasks(time.Now())
	sched.mu.Lock()
	stillRunning := sched.tasks[spec.ID].running
	sched.mu.Unlock()
	if !stillRunning {
		t.Fatalf("manual run should NOT be canceled by schedule suspension")
	}
	close(blockCh)
	if err := sched.WaitTaskIdle(waitCtx, spec.ID); err != nil {
		t.Fatalf("WaitTaskIdle manual: %v", err)
	}
}

type sizeFilterMockBackend struct {
	listEntries  map[string][]provider.RemoteEntry
	deltaChanges []provider.DeltaChange
}

func (b *sizeFilterMockBackend) Capabilities() provider.Capabilities {
	return provider.Capabilities{SupportsDelta: true}
}
func (b *sizeFilterMockBackend) TestConnection(context.Context) error { return nil }
func (b *sizeFilterMockBackend) List(_ context.Context, relPath string) ([]provider.RemoteEntry, error) {
	return b.listEntries[relPath], nil
}
func (b *sizeFilterMockBackend) Stat(context.Context, string) (provider.RemoteEntry, error) {
	return provider.RemoteEntry{}, provider.ErrNotFound
}
func (b *sizeFilterMockBackend) DeltaList(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
	if cursor == "" {
		return nil, "cur-1", false, nil
	}
	return b.deltaChanges, "cur-2", false, nil
}
func (b *sizeFilterMockBackend) Mkdir(context.Context, string) (provider.RemoteEntry, error) {
	return provider.RemoteEntry{}, nil
}
func (b *sizeFilterMockBackend) Put(context.Context, string, io.Reader, int64, time.Time) (provider.RemoteEntry, error) {
	return provider.RemoteEntry{}, nil
}
func (b *sizeFilterMockBackend) Open(context.Context, string, int64) (io.ReadCloser, error) {
	return nil, provider.ErrNotFound
}
func (b *sizeFilterMockBackend) Move(context.Context, string, string) error {
	return nil
}
func (b *sizeFilterMockBackend) Delete(context.Context, string) error { return nil }
func (b *sizeFilterMockBackend) Close() error                         { return nil }

type schedTestOpener struct {
	openFn func(ctx context.Context, remoteID, remotePath string) (provider.Backend, bool, error)
}

func (o *schedTestOpener) OpenBackend(ctx context.Context, remoteID, remotePath string) (provider.Backend, bool, error) {
	return o.openFn(ctx, remoteID, remotePath)
}

type schedTestStore struct {
	mu     sync.Mutex
	spec   TaskSpec
	status string
}

func newSchedTestStore(spec TaskSpec) *schedTestStore {
	return &schedTestStore{spec: spec, status: spec.Status}
}

func (s *schedTestStore) setSpec(spec TaskSpec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spec = spec
}

func (s *schedTestStore) lastStatus() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *schedTestStore) ListEnabledTasks(context.Context) ([]TaskSpec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.spec.Enabled {
		return nil, nil
	}
	return []TaskSpec{s.spec}, nil
}
func (s *schedTestStore) GetTaskSpec(context.Context, string) (TaskSpec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spec, nil
}
func (s *schedTestStore) UpdateTaskStatus(_ context.Context, _, status, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
	return nil
}
func (s *schedTestStore) UpdateTaskCursor(context.Context, string, string) error      { return nil }
func (s *schedTestStore) ResetTaskSyncState(context.Context, string) error            { return nil }
func (s *schedTestStore) MarkRemoteAuthExpired(context.Context, string, string) error { return nil }
func (s *schedTestStore) LoadBaseline(context.Context, string) (map[string]BaselineEntry, error) {
	return map[string]BaselineEntry{}, nil
}
func (s *schedTestStore) BatchUpdateBaseline(context.Context, string, []BaselineEntry, []string) error {
	return nil
}
func (s *schedTestStore) ReplaceLocalTree(context.Context, string, map[string]LocalEntry) error {
	return nil
}
func (s *schedTestStore) LoadRemoteTree(context.Context, string) (map[string]RemoteEntry, error) {
	return map[string]RemoteEntry{}, nil
}
func (s *schedTestStore) ReplaceRemoteTree(context.Context, string, map[string]RemoteEntry) error {
	return nil
}
func (s *schedTestStore) CreateRun(context.Context, RunRecord) error { return nil }
func (s *schedTestStore) FinalizeRun(ctx context.Context, run RunRecord, status, lastError string, _ int64) (bool, error) {
	return true, s.UpdateTaskStatus(ctx, run.TaskID, status, lastError)
}
func (s *schedTestStore) RecordConflict(context.Context, string, string, Conflict) error {
	return nil
}
func (s *schedTestStore) CommitFileBaseline(context.Context, string, *BaselineEntry, string, TransferLogEntry) error {
	return nil
}
func (s *schedTestStore) GlobalBandwidthLimits(context.Context) (int, int) { return 0, 0 }
