package engine

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
)

type finalizationTestStore struct {
	*mockStateStore
	blocked atomic.Bool
}

func (s *finalizationTestStore) FinalizeRun(ctx context.Context, run RunRecord, status, lastError string, nextSyncAt int64) (bool, error) {
	if s.blocked.Load() {
		return false, errors.New("injected finalization write failure")
	}
	return s.mockStateStore.FinalizeRun(ctx, run, status, lastError, nextSyncAt)
}

func TestSchedulerRetriesFinalizationWithoutRepeatingFileOperations(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	writeLocalFile(t, root, "report.txt", "content")
	store := &finalizationTestStore{mockStateStore: newMockStateStore()}
	store.blocked.Store(true)
	store.addTask(TaskSpec{
		ID: "task-finalize", RemoteID: "remote", LocalPath: root,
		Mode: ModeUploadOnly, Enabled: true,
	})
	backend := newMockBackend(provider.DefaultCapabilities(provider.DriverS3))
	events := &mockEventSink{}
	sched := NewScheduler(store, backend, events)
	t.Cleanup(sched.Stop)

	if err := sched.RunNow(ctx, "task-finalize", TriggerManual); err != nil {
		t.Fatal(err)
	}
	// Only the run worker is active. It exits after the initial write attempts.
	sched.wg.Wait()
	run := store.lastRun()
	if run.Status != RunStatusRunning || backend.putCount.Load() != 1 {
		t.Fatalf("before persistence recovery: run=%+v uploads=%d", run, backend.putCount.Load())
	}
	for _, event := range events.snapshot() {
		if event.Type == "task.state" && event.Payload.(map[string]any)["status"] == StatusIdle {
			t.Fatal("task reported completion before the finalization write succeeded")
		}
	}
	if err := sched.RunNow(ctx, run.TaskID, TriggerManual); !errors.Is(err, ErrTaskAlreadyRunning) {
		t.Fatalf("RunNow while finalization pending = %v, want ErrTaskAlreadyRunning", err)
	}
	waitCtx, stopWaiting := context.WithTimeout(ctx, 30*time.Millisecond)
	err := sched.WaitTaskIdle(waitCtx, run.TaskID)
	stopWaiting()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitTaskIdle while finalization pending = %v, want deadline exceeded", err)
	}
	if err := sched.Pause(run.TaskID); err != nil {
		t.Fatalf("pause while finalization pending: %v", err)
	}

	idle := make(chan error, 1)
	go func() { idle <- sched.WaitTaskIdle(ctx, run.TaskID) }()
	store.blocked.Store(false)
	sched.triggerDueTasks(time.Now())
	if err := <-idle; err != nil {
		t.Fatalf("WaitTaskIdle after persistence recovery = %v, want nil", err)
	}
	got := store.lastRun()
	if got.ID != run.ID || got.Status != RunStatusSuccess || got.UploadedCnt != 1 || got.FinishedAt == 0 {
		t.Fatalf("recovered run = %+v, want original run finalized with one upload", got)
	}
	if got := store.statusOf(run.TaskID); got != StatusPaused {
		t.Fatalf("task status = %s, want paused", got)
	}
	if calls := backend.putCount.Load(); calls != 1 {
		t.Fatalf("upload was repeated, got %d calls", calls)
	}
	var terminalStatus any
	for _, event := range events.snapshot() {
		if event.Type == "task.state" {
			payload := event.Payload.(map[string]any)
			if payload["run_id"] == run.ID {
				terminalStatus = payload["status"]
			}
		}
	}
	if terminalStatus != StatusPaused {
		t.Fatalf("final task event status = %v, want paused", terminalStatus)
	}
}

func TestSchedulerWaitTaskIdleCancelsOnShutdownWithFinalizationPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := &finalizationTestStore{mockStateStore: newMockStateStore()}
	store.blocked.Store(true)
	store.addTask(TaskSpec{
		ID: "task-shutdown", RemoteID: "remote", LocalPath: t.TempDir(),
		Mode: ModeUploadOnly, Enabled: true,
	})
	sched := NewScheduler(store, newMockBackend(provider.DefaultCapabilities(provider.DriverS3)), nil)
	t.Cleanup(sched.Stop)
	if err := sched.RunNow(ctx, "task-shutdown", TriggerManual); err != nil {
		t.Fatal(err)
	}
	sched.wg.Wait()
	idle := make(chan error, 1)
	go func() { idle <- sched.WaitTaskIdle(ctx, "task-shutdown") }()
	sched.Stop()
	if err := <-idle; !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitTaskIdle after scheduler stop = %v, want canceled", err)
	}
	if got := store.lastRun().Status; got != RunStatusRunning {
		t.Fatalf("run status = %s, want running for startup recovery", got)
	}
}

type gatedTerminalEventSink struct {
	*mockEventSink
	reached chan struct{}
	release chan struct{}
}

func (s *gatedTerminalEventSink) Broadcast(eventType string, payload any) {
	if eventType == "task.state" && payload.(map[string]any)["status"] == StatusIdle {
		close(s.reached)
		<-s.release
	}
	s.mockEventSink.Broadcast(eventType, payload)
}

func TestSchedulerPublishesConcurrentPauseAfterCommittedRunEvent(t *testing.T) {
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: "task-paused", RemoteID: "remote", LocalPath: t.TempDir(),
		Mode: ModeUploadOnly, Enabled: true,
	})
	sink := &gatedTerminalEventSink{
		mockEventSink: &mockEventSink{}, reached: make(chan struct{}), release: make(chan struct{}),
	}
	sched := NewScheduler(store, newMockBackend(provider.DefaultCapabilities(provider.DriverS3)), sink)
	t.Cleanup(sched.Stop)
	t.Cleanup(func() {
		select {
		case <-sink.release:
		default:
			close(sink.release)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := sched.RunNow(ctx, "task-paused", TriggerManual); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sink.reached:
	case <-ctx.Done():
		t.Fatal("terminal event did not start")
	}
	if got := store.lastRun().Status; got != RunStatusSuccess {
		t.Fatalf("read status while terminal event was pending = %q, want success", got)
	}
	paused := make(chan error, 1)
	go func() { paused <- sched.Pause("task-paused") }()
	select {
	case <-paused:
		t.Fatal("pause overtook publication of the previously committed result")
	case <-time.After(100 * time.Millisecond):
	}
	close(sink.release)
	select {
	case err := <-paused:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("pause did not complete")
	}
	if err := sched.WaitTaskIdle(ctx, "task-paused"); err != nil {
		t.Fatal(err)
	}
	var eventStatus any
	for _, ev := range sink.snapshot() {
		if ev.Type == "task.state" {
			eventStatus = ev.Payload.(map[string]any)["status"]
		}
	}
	if got := store.statusOf("task-paused"); got != StatusPaused || eventStatus != StatusPaused {
		t.Fatalf("last event = %v, stored task status = %s, want paused", eventStatus, got)
	}
}
