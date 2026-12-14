package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestOptimizationBPlanPagesAndLifecycle(t *testing.T) {
	ctx := t.Context()
	var actions []Action
	for i := range 61 {
		actions = append(actions, Action{Type: ActionDeleteRemote, RelPath: fmt.Sprintf("folder/file-%02d", i), EntryType: EntryFile, Size: 4})
	}
	actions = append(actions, Action{Type: ActionTrashLocal, RelPath: "local", EntryType: EntryFile, Size: -1},
		Action{Type: ActionUpload, RelPath: "replace", EntryType: EntryFile, Size: 0})
	plan, err := buildDeletePlan(ctx, "plan", actions, nil, map[string]RemoteEntry{"replace": {EntryType: EntryFile}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewScheduler(newMockStateStore(), nil, nil)
	defer scheduler.Stop()
	scheduler.tasks["task"] = &taskRuntime{circuitOpen: true, deletePlan: plan}
	page, err := scheduler.ReadPlan(ctx, "task", "plan", "delete_remote", "remote", "", "folder", 60, 10, nil)
	if err != nil || page.Total != 61 || len(page.Items) != 1 || page.Items[0].Path != "folder/file-60" || page.HasMore || page.Summary.OverwriteFiles != 1 || page.Summary.UnknownCleanup != 1 || page.Summary.CleanupBytes != 244 {
		t.Fatalf("plan page: %+v, %v", page, err)
	}
	count := 0
	_, err = scheduler.ReadPlan(ctx, "task", "plan", "", "", "", "", 0, 1, func(item DeletePlanItem) error { count++; return nil })
	if err != nil || count != 63 {
		t.Fatalf("export count=%d: %v", count, err)
	}
	scheduler.DiscardPlan("task", "plan")
	if _, err := scheduler.ReadPlan(ctx, "task", "plan", "", "", "", "", 0, 1, nil); !errors.Is(err, ErrDeletePlanChanged) {
		t.Fatalf("read discarded plan: %v", err)
	}
}

func TestOptimizationBPreviewModesAndIsolation(t *testing.T) {
	for _, mode := range []SyncMode{ModeUploadOnly, ModeDownloadOnly, ModeBidirectional, ModeMirrorUpload, ModeMirrorDownload} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			writeLocalFile(t, root, "local.txt", "local")
			writeLocalFile(t, root, "ignored.tmp", "ignored")
			store := newMockStateStore()
			remote := newMockBackend(provider.Capabilities{SupportsDelta: true})
			remote.seedFile("remote.txt", []byte("remote"), time.Now())
			store.addTask(TaskSpec{ID: "task", Mode: mode, LocalPath: root, Enabled: true, Status: StatusPaused, RemoteCursor: "saved", IgnoreRules: []string{"*.tmp"}})
			scheduler := NewScheduler(store, remote, nil)
			defer scheduler.Stop()
			before, _ := store.GetTaskSpec(ctx, "task")
			baselineBefore, _ := store.LoadBaseline(ctx, "task")
			treeBefore, _ := store.LoadRemoteTree(ctx, "task")
			pathsBefore := remote.listPaths()
			result, err := scheduler.PreviewTask(ctx, "task")
			if err != nil || !result.ScanComplete || result.PlanID == "" || result.Summary.TransferFiles == 0 {
				t.Fatalf("preview: %+v, %v", result, err)
			}
			page, err := scheduler.ReadPlan(ctx, "task", result.PlanID, "skip", "local", "ignored.tmp", "", 0, 20, nil)
			if err != nil || len(page.Items) != 1 || page.Items[0].Reason == "" {
				t.Fatalf("skips: %+v, %v", page, err)
			}
			after, _ := store.GetTaskSpec(ctx, "task")
			baselineAfter, _ := store.LoadBaseline(ctx, "task")
			treeAfter, _ := store.LoadRemoteTree(ctx, "task")
			if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(baselineBefore, baselineAfter) || !reflect.DeepEqual(treeBefore, treeAfter) || !reflect.DeepEqual(pathsBefore, remote.listPaths()) || store.lastRun().ID != "" {
				t.Fatal("preview modified task, baseline, tree, or history")
			}
			if err := scheduler.ApproveCircuit(ctx, "task", result.PlanID); !errors.Is(err, ErrDeletePlanChanged) {
				t.Fatalf("approved preview: %v", err)
			}
			writeLocalFile(t, root, "local.txt", "updated content")
			next, err := scheduler.PreviewTask(ctx, "task")
			if err != nil || next.PlanID == result.PlanID {
				t.Fatalf("replacement preview: %+v, %v", next, err)
			}
			if _, err := scheduler.ReadPlan(ctx, "task", result.PlanID, "", "", "", "", 0, 20, nil); !errors.Is(err, ErrDeletePlanChanged) {
				t.Fatal(err)
			}
		})
	}
}

type previewTestBackend struct {
	*mockBackend
	list    func(context.Context) error
	failPut bool
}

func (b *previewTestBackend) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *previewTestBackend) List(ctx context.Context, rel string) ([]provider.RemoteEntry, error) {
	if b.list != nil {
		if err := b.list(ctx); err != nil {
			return nil, err
		}
	}
	return b.mockBackend.List(ctx, rel)
}

func (b *previewTestBackend) Put(ctx context.Context, rel string, r io.Reader, size int64, mtime time.Time) (provider.RemoteEntry, error) {
	if b.failPut && rel == "failed.txt" {
		return provider.RemoteEntry{}, &nonRetryableError{err: errors.New("simulated failure")}
	}
	return b.mockBackend.Put(ctx, rel, r, size, mtime)
}

func TestOptimizationBPreviewSharesGlobalDownloadLimit(t *testing.T) {
	root := t.TempDir()
	store := newMockStateStore()
	store.globalDnKBps = 1
	store.addTask(TaskSpec{ID: "task", Mode: ModeMirrorDownload, LocalPath: root, Enabled: true})
	remote := newMockBackend(provider.Capabilities{})
	content := make([]byte, 4096)
	writeLocalFile(t, root, "same", string(content))
	remote.seedFile("same", content, time.Now())
	scheduler := NewScheduler(store, remote, nil)
	defer scheduler.Stop()
	scheduler.executor.refreshBandwidth(t.Context())
	result, err := scheduler.PreviewTask(t.Context(), "task")
	if err != nil || !result.ScanComplete {
		t.Fatalf("preview: %+v, %v", result, err)
	}
	// The hashless comparison should have spent the shared 4 KiB burst.
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if err := scheduler.globalDownLimiter.WaitN(ctx, len(content)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("preview did not consume the global download allowance: %v", err)
	}
}

func TestOptimizationBPreviewCancellationAndIncompleteScan(t *testing.T) {
	store := newMockStateStore()
	remote := &previewTestBackend{mockBackend: newMockBackend(provider.Capabilities{})}
	store.addTask(TaskSpec{ID: "task", Mode: ModeMirrorUpload, LocalPath: t.TempDir(), Enabled: true})
	scheduler := NewScheduler(store, remote, nil)
	defer scheduler.Stop()
	remote.list = func(context.Context) error { return fs.ErrPermission }
	result, err := scheduler.PreviewTask(t.Context(), "task")
	if err != nil || result.ScanComplete || result.ScanWarning == "" || result.Summary.TotalOperations != 0 {
		t.Fatalf("permission preview: %+v, %v", result, err)
	}
	entered := make(chan struct{})
	remote.list = func(ctx context.Context) error { close(entered); <-ctx.Done(); return ctx.Err() }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := scheduler.PreviewTask(ctx, "task"); done <- err }()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel preview: %v", err)
	}
	if len(scheduler.previewPlans) != 0 {
		t.Fatal("cancelled preview published a plan")
	}
}

func TestFileRetryPreservesScheduledWork(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "retry", "retry")
	writeLocalFile(t, root, "other", "other")
	store := newMockStateStore()
	spec := TaskSpec{ID: "task", LocalPath: root, Mode: ModeUploadOnly, Enabled: true, WatchEnabled: true,
		ScheduleEnabled: true, ScheduleGrid: makeEngineScheduleGrid(false), LastFullScanAt: time.Now().Unix()}
	store.addTask(spec)
	remote := &previewTestBackend{mockBackend: newMockBackend(provider.Capabilities{})}
	s := NewScheduler(store, remote, nil, WithTickInterval(time.Hour))
	defer s.Stop()
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	tr := s.tasks[spec.ID]
	tr.pendingWatch, tr.partialRetryPending, tr.verificationPending = true, true, true
	s.mu.Unlock()
	remote.list = func(ctx context.Context) error {
		s.triggerDueTasks(time.Now())
		return ctx.Err()
	}
	if err := s.RetryFailedPaths(t.Context(), spec.ID, map[string]ActionType{"retry": ActionUpload}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, spec.ID)
	s.mu.Lock()
	preserved := tr.pendingWatch && tr.partialRetryPending && tr.verificationPending && tr.lastFullAttemptAt.IsZero()
	s.mu.Unlock()
	if run := store.lastRun(); !preserved || run.Status != RunStatusSuccess || run.UploadedCnt != 1 {
		t.Fatalf("scheduled work preserved=%v, retry=%+v", preserved, run)
	}
	remote.list = nil
	spec.ScheduleGrid = makeEngineScheduleGrid(true)
	store.addTask(spec)
	if err := s.ReloadTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.triggerDueTasks(time.Now())
	waitIdle(t, s, spec.ID)
	if data, _ := remote.readFile("other"); string(data) != "other" {
		t.Fatal("missed change after window reopened")
	}
}

func TestOptimizationBRetryOnlySelectedFile(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store := newMockStateStore()
	remote := &previewTestBackend{mockBackend: newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5}), failPut: true}
	store.addTask(TaskSpec{ID: "task", Mode: ModeUploadOnly, ConflictPolicy: ConflictLocalWins, LocalPath: root, Enabled: true})
	writeLocalFile(t, root, "failed.txt", "first")
	writeLocalFile(t, root, "successful.txt", "successful")
	scheduler := NewScheduler(store, remote, nil)
	defer scheduler.Stop()
	runAndWait(t, scheduler, "task")
	if run := store.lastRun(); run.Status != RunStatusPartial || run.UploadedCnt != 1 {
		t.Fatalf("first run: %+v", run)
	}
	remote.failPut = false
	writeLocalFile(t, root, "failed.txt", "latest content")
	writeLocalFile(t, root, "successful.txt", "unrelated change")
	if err := scheduler.RetryFailedPaths(ctx, "task", map[string]ActionType{"failed.txt": ActionUpload}); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.WaitTaskIdle(ctx, "task"); err != nil {
		t.Fatal(err)
	}
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 1 || run.TriggerType != TriggerFileRetry {
		t.Fatalf("retry run: %+v", run)
	}
	if got, _ := remote.readFile("failed.txt"); string(got) != "latest content" {
		t.Fatalf("retry sent %q", got)
	}
	if got, _ := remote.readFile("successful.txt"); string(got) != "successful" {
		t.Fatalf("unrelated file transferred: %q", got)
	}
}
