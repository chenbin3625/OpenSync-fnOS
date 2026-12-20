package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestTransferSpaceConcurrentVolumesAndExistingPartial(t *testing.T) {
	guard := newTransferCapacityGuard()
	var free atomic.Int64
	free.Store(100)
	guard.sample = func(dir *os.File) (uint64, int64, error) {
		if filepath.Base(dir.Name()) == "other" {
			return 2, 100, nil
		}
		return 1, free.Load(), nil
	}
	base := t.TempDir()
	openDir := func(name string) *os.File {
		t.Helper()
		dir := filepath.Join(base, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = file.Close() })
		return file
	}
	nas, data, otherDir := openDir("nas"), openDir("data"), openDir("other")
	// An existing download partial already occupies space. Only the 70 bytes
	// still to download reserve space on this volume.
	reservation, err := guard.reserveLocal(nas, "下载", 30, 70)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := guard.reserveLocal(data, "密文暂存", 30, 1)
		done <- err
	}()
	if err := <-done; !errors.Is(err, ErrInsufficientSpace) {
		t.Fatalf("same-volume spool should wait for space, got %v", err)
	}
	other, err := guard.reserveLocal(otherDir, "密文暂存", 30, 70)
	if err != nil {
		t.Fatalf("separate volume: %v", err)
	}
	other.consume(70)
	free.Store(55) // written bytes are already reflected by the filesystem
	reservation.consume(45)
	if got := guard.localReading(reservation.dir, 30); *got.AvailableBytes != 30 {
		t.Fatalf("write was counted twice: %+v", got)
	}
	reservation.consume(reservation.remaining)
	if _, err := guard.reserveLocal(reservation.dir, "下载", 30, 25); err != nil {
		t.Fatalf("released space should be reservable: %v", err)
	}
}

type cCapacityBackend struct {
	*mockBackend
	free int64
	err  error
}

func (b *cCapacityBackend) FreeSpace(context.Context) (int64, error) { return b.free, b.err }

func (b *cCapacityBackend) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return b, false, nil
}

func TestMirrorReplacementChecksTotalQuotaBeforeDeletion(t *testing.T) {
	for _, free := range []int64{7, 8} {
		root := t.TempDir()
		writeLocalFile(t, root, "docs/a", "1234")
		writeLocalFile(t, root, "docs/b", "5678")
		remote := &cCapacityBackend{mockBackend: newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5}), free: free}
		remote.seedFile("docs", []byte("old"), time.Now())
		store := newMockStateStore()
		store.addTask(TaskSpec{ID: "replace", Mode: ModeMirrorUpload, LocalPath: root, Enabled: true, MirrorPending: true})
		s := NewScheduler(store, remote, nil)
		t.Cleanup(s.Stop)
		runAndWait(t, s, "replace")
		approveMirrorPlan(t, s, "replace", s.DeletePlanID("replace"))
		run := store.lastRun()
		if free < 8 {
			if data, _ := remote.readFile("docs"); string(data) != "old" || run.DeletedCnt != 0 || !strings.Contains(run.ErrorSummary, CapacityErrorCode) {
				t.Fatalf("old target lost before quota check: %q, %+v", data, run)
			}
		} else if run.Status != RunStatusSuccess || run.UploadedCnt != 2 {
			t.Fatalf("replacement double counted reserved bytes: %+v", run)
		}
	}
}

type replacementTestBackend struct {
	*customTestBackend
	quotaErr error
	stored   int64
}

func (b *replacementTestBackend) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *replacementTestBackend) FreeSpace(context.Context) (int64, error) {
	return 100, b.quotaErr
}

func (b *replacementTestBackend) UploadStoredSize(int64) int64 { return b.stored }

func TestMirrorReplacementKeepsOriginalWhenCapacityIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		stored int64
	}{
		{"unsupported", provider.ErrUnsupported, 11},
		{"query failure", context.DeadlineExceeded, 11},
		{"compressed size unknown", nil, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeLocalFile(t, root, "docs", "replacement")
			remote := &replacementTestBackend{customTestBackend: newCustomTestBackend(provider.Capabilities{}), stored: tc.stored}
			remote.seedFile("docs/old", []byte("only copy"), time.Now())
			remote.putFn = func(context.Context, string, io.Reader, int64, time.Time) (provider.RemoteEntry, error) {
				return provider.RemoteEntry{}, provider.ErrQuotaExceeded
			}
			store := newMockStateStore()
			store.addTask(TaskSpec{ID: "replace", Mode: ModeMirrorUpload, LocalPath: root, Enabled: true, MirrorPending: true, CompressionEnabled: tc.stored < 0})
			s := NewScheduler(store, remote, nil)
			defer s.Stop()
			runAndWait(t, s, "replace")
			// A previous successful quota read must not authorize a later removal.
			if _, _, err := s.executor.capacity.cloudReading(t.Context(), "", remote, 0, 0, readQuota); err != nil {
				t.Fatal(err)
			}
			remote.quotaErr = tc.err
			approveMirrorPlan(t, s, "replace", s.DeletePlanID("replace"))
			run := store.lastRun()
			data, _ := remote.readFile("docs/old")
			if string(data) != "only copy" || run.DeletedCnt != 0 || remote.putCalls.Load() != 0 || run.Status != RunStatusFailed || !strings.Contains(run.ErrorSummary, "保留原目标") {
				t.Fatalf("expected untouched target, got %q, puts=%d, run=%+v", data, remote.putCalls.Load(), run)
			}
		})
	}
}

func TestMirrorReplacementStreamsWithoutCryptSpool(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "docs", "replacement")
	remote := &replacementTestBackend{customTestBackend: newCustomTestBackend(provider.Capabilities{}), stored: 60}
	remote.cryptResumeSupported = true
	remote.putCryptResumableFn = func(context.Context, string, io.Reader, int64, time.Time, string, string) (provider.RemoteEntry, error) {
		return provider.RemoteEntry{}, syscall.ENOSPC
	}
	remote.seedFile("docs/old", []byte("old"), time.Now())
	store := newMockStateStore()
	store.addTask(TaskSpec{ID: "replace", Mode: ModeMirrorUpload, LocalPath: root, Enabled: true, MirrorPending: true, CryptEnabled: true})
	s := NewScheduler(store, remote, nil, WithUploadResumeDir(t.TempDir()))
	defer s.Stop()
	runAndWait(t, s, "replace")
	approveMirrorPlan(t, s, "replace", s.DeletePlanID("replace"))
	if data, _ := remote.readFile("docs"); string(data) != "replacement" || store.lastRun().Status != RunStatusSuccess {
		t.Fatalf("encrypted replacement required local spool: %+v", store.lastRun())
	}
}

func TestTransferSpaceCloudQuotaUnknownAndRetry(t *testing.T) {
	ctx := context.Background()
	guard := newTransferCapacityGuard()
	backend := &cCapacityBackend{mockBackend: newMockBackend(provider.Capabilities{}), free: 100}
	_, release, err := guard.cloudReading(ctx, "known", backend, 10, 90, reserveUpload)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := guard.cloudReading(ctx, "known", backend, 10, 1, reserveUpload); !IsInsufficientSpace(err) {
		t.Fatalf("quota not reserved: %v", err)
	}
	release(0)
	backend.free = 101
	if _, _, err := guard.cloudReading(ctx, "known", backend, 10, 91, reserveUpload); err != nil {
		t.Fatalf("could not retry after quota was freed: %v", err)
	}
	backend.err = provider.ErrUnsupported
	report, _, err := guard.cloudReading(ctx, "unknown", backend, 0, 4096, reserveUpload)
	if err != nil || report.AvailableBytes != nil || report.Reason == "" {
		t.Fatalf("unsupported quota: %+v %v", report, err)
	}
}

func TestTransferSpaceReportsFailureAndRespectsManualPause(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := newMockStateStore()
	events := &mockEventSink{}
	backend := newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5})
	backend.seedFile("photo", []byte("new image"), time.Now())
	const taskID = "capacity-status-task"
	store.addTask(TaskSpec{ID: taskID, RemoteID: "disk-mock", LocalPath: dir, Mode: ModeDownloadOnly, Enabled: true, DeletePolicy: DeleteIgnore})
	scheduler := NewScheduler(store, backend, events)
	defer scheduler.Stop()
	var free atomic.Int64
	scheduler.executor.capacity.sample = func(*os.File) (uint64, int64, error) { return 1, free.Load(), nil }
	runAndWait(t, scheduler, taskID)
	store.mu.Lock()
	status, lastError := store.taskStatus[taskID], store.taskLastError[taskID]
	store.mu.Unlock()
	if status != StatusError || !strings.HasPrefix(lastError, CapacityErrorCode) {
		t.Fatalf("capacity error not persisted: %s %q", status, lastError)
	}
	reported := false
	for _, event := range events.snapshot() {
		if event.Type == "task.state" && event.Payload.(map[string]any)["last_error"] == lastError {
			reported = true
		}
	}
	if !reported {
		t.Fatal("capacity failure missing from task.state")
	}
	if err := scheduler.Pause(taskID); err != nil {
		t.Fatal(err)
	}
	free.Store(1 << 20)
	if err := scheduler.RunNow(ctx, taskID, TriggerSchedule); !errors.Is(err, ErrTaskPaused) {
		t.Fatalf("automatic run accepted a manually paused task: %v", err)
	}
	if err := scheduler.Unpause(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, scheduler, taskID)
	if data, err := os.ReadFile(filepath.Join(dir, "photo")); err != nil || string(data) != "new image" {
		t.Fatalf("retry did not publish the file after unpausing: %q %v", data, err)
	}
}

func TestTransferSpaceDownloadKeepsOriginalAfterWriteExhaustion(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file := writeLocalFile(t, dir, "photo", "original")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	backend := &cUnknownSizeBackend{newMockBackend(provider.Capabilities{})}
	backend.seedFile("photo", bytes.Repeat([]byte("N"), 512<<10), time.Now())
	executor := NewExecutor(newMockStateStore(), nil, nil, nil, nil, nil)
	var readings atomic.Int32
	executor.capacity.sample = func(dir *os.File) (uint64, int64, error) {
		if readings.Add(1) <= 1 {
			return 1, 256 << 10, nil
		}
		return 1, 0, nil
	}
	run := &RunRecord{ID: "capacity-run"}
	task := TaskSpec{ID: "capacity-task", Mode: ModeDownloadOnly, LocalPath: dir}
	result := executor.executeWithOutcome(ctx, task, root, run, backend, DiffResult{Actions: []Action{{
		Type: ActionDownload, RelPath: "photo", EntryType: EntryFile, Phase: PhaseTransfer,
	}}}, nil, nil, nil)
	if !IsInsufficientSpace(result.err) || run.FailedCnt != 1 {
		t.Fatalf("space error missing: %+v, run %+v", result, run)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "original" {
		t.Fatalf("original was replaced: %q %v", data, err)
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, downloadTempPrefix+"*")); len(matches) != 0 {
		t.Fatalf("unusable partial should be removed: %v", matches)
	}
	if !isNonRetryableError(syscall.ENOSPC) || !IsInsufficientSpace(syscall.EDQUOT) {
		t.Fatal("filesystem exhaustion must be classified")
	}
	executor.capacity.sample = func(*os.File) (uint64, int64, error) { return 1, 1 << 20, nil }
	result = executor.executeWithOutcome(ctx, task, root, &RunRecord{ID: "retry"}, backend, DiffResult{Actions: []Action{{
		Type: ActionDownload, RelPath: "photo", EntryType: EntryFile, Phase: PhaseTransfer,
	}}}, nil, nil, nil)
	if result.err != nil {
		t.Fatalf("safe retry failed: %v", result.err)
	}
}

type cUnknownSizeBackend struct{ *mockBackend }

func (b *cUnknownSizeBackend) Stat(ctx context.Context, rel string) (provider.RemoteEntry, error) {
	entry, err := b.mockBackend.Stat(ctx, rel)
	entry.Size = -1
	return entry, err
}

type cAuditStore struct {
	*memoryAuditStore
	budget      int64
	itemsErr    error
	conflictErr error
}

func (s *cAuditStore) GlobalAuditReadBudget(context.Context) int64 { return s.budget }

func (s *cAuditStore) AppendAuditItems(ctx context.Context, items []AuditItem) error {
	if s.itemsErr != nil {
		return s.itemsErr
	}
	return s.memoryAuditStore.AppendAuditItems(ctx, items)
}

func (s *cAuditStore) RecordConflict(ctx context.Context, taskID, runID string, conflict Conflict) error {
	if s.conflictErr != nil {
		return s.conflictErr
	}
	return s.memoryAuditStore.RecordConflict(ctx, taskID, runID, conflict)
}

func TestAuditReadBudgetAndWriteFailures(t *testing.T) {
	writeErr := errors.New("simulated SQLite write error")
	for _, tc := range []struct {
		name                         string
		budget                       int64
		itemsErr, conflictErr        error
		skipped, compared, conflicts int
		read                         int64
		incomplete                   bool
	}{
		{name: "large file skipped", budget: 3, skipped: 1, compared: 1},
		{name: "detail transaction fails", budget: 10, itemsErr: writeErr, conflicts: 1, read: 4, incomplete: true},
		{name: "conflict transaction fails", budget: 10, conflictErr: writeErr, compared: 1, read: 4, incomplete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := &cAuditStore{memoryAuditStore: newMemoryAuditStore(), budget: tc.budget, itemsErr: tc.itemsErr, conflictErr: tc.conflictErr}
			backend := newMockBackend(provider.DefaultCapabilities(provider.DriverWebDAV))
			taskID, _ := seedHashlessSamplingTask(t, store.memoryAuditStore, backend, "AAAA", "BBBB")
			sched := NewScheduler(store, backend, nil)
			defer sched.Stop()
			if _, err := sched.StartSamplingAudit(ctx, taskID, TriggerManual, 100); err != nil {
				t.Fatal(err)
			}
			waitForAudit(t, sched, taskID)
			run, ok, err := store.LatestAuditRun(ctx, taskID)
			if err != nil || !ok || run.Status != RunStatusPartial || run.Incomplete != tc.incomplete || run.BudgetSkippedFiles != tc.skipped ||
				run.ProcessedFiles != tc.compared || run.ConflictFiles != tc.conflicts || run.ReadBytes != tc.read || run.ReadBudgetBytes != tc.budget {
				t.Fatalf("unexpected audit result: %+v, %v", run, err)
			}
		})
	}
}

func TestAuditAndDownloadWaitOnSameBandwidthLimiter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	global := NewBandwidthLimiter(1)
	// A normal download consumes the available global burst.
	if _, err := io.Copy(io.Discard, NewRateLimitedReader(ctx, bytes.NewReader(make([]byte, 4096)), nil, global, nil)); err != nil {
		t.Fatal(err)
	}
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile("audit", make([]byte, 4096), time.Now())
	taskLimit := NewBandwidthLimiter(1)
	if err := taskLimit.WaitN(ctx, 4096); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, n, err := hashRemoteContent(ctx, backend, "audit", provider.HashSHA256, taskLimit, global, 4097)
		if err == nil && n != 4096 {
			err = errors.New("wrong read count")
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("audit bypassed task limit: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	taskLimit.SetLimitKBps(0)
	select {
	case err := <-done:
		t.Fatalf("audit bypassed shared global limit: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	global.SetLimitKBps(0)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("active read did not react to new limits")
	}
	_, n, err := hashRemoteContent(ctx, backend, "audit", provider.HashSHA256, nil, global, 9)
	if n != 9 || !errors.Is(err, errAuditReadBudget) {
		t.Fatalf("read budget crossed: %d, %v", n, err)
	}
}

func TestBandwidthWeeklyScheduleTimeZoneAndMidnight(t *testing.T) {
	grid := make([][]bool, 7)
	for day := range grid {
		grid[day] = make([]bool, 24)
	}
	grid[6][23], grid[0][0] = true, true
	settings := config.AppSettings{BandwidthUpKBps: 100, BandwidthDownKBps: 200,
		BandwidthSchedule: &config.BandwidthSchedule{Enabled: true, Grid: grid, TimeZone: "Asia/Shanghai", UpKBps: 300, DownKBps: 400}}
	for _, hour := range []int{15, 16} {
		if up, down := settings.EffectiveBandwidthLimits(time.Date(2026, 12, 13, hour, 0, 0, 0, time.UTC)); up != 300 || down != 400 {
			t.Fatalf("week boundary at UTC hour %d: got %d/%d", hour, up, down)
		}
	}
	if up, down := settings.EffectiveBandwidthLimits(time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)); up != 100 || down != 200 {
		t.Fatalf("outside window: got %d/%d", up, down)
	}
	settings.BandwidthSchedule.Enabled = false
	if up, down := settings.EffectiveBandwidthLimits(time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC)); up != 100 || down != 200 {
		t.Fatalf("disabled schedule: got %d/%d", up, down)
	}
}
