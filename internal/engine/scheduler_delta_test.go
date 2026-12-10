package engine

import (
	"context"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestSchedulerSchedulesDeltaFromSpecAfterReload(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID:               "gdrive-delta",
		RemoteID:         "gdrive",
		LocalPath:        t.TempDir(),
		RemotePath:       "/",
		Mode:             ModeUploadOnly,
		WatchEnabled:     true,
		DeltaIntervalSec: 120,
		Enabled:          true,
		SupportsDelta:    true,
	})

	opened := make(chan string, 1)
	opener := &schedTestOpener{openFn: func(ctx context.Context, _, remotePath string) (provider.Backend, bool, error) {
		select {
		case opened <- remotePath:
		default:
		}
		return newMockBackend(provider.Capabilities{SupportsDelta: true}), false, nil
	}}

	sched := NewScheduler(store, opener, nil, WithTickInterval(time.Hour))
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("start scheduler: %v", err)
	}
	defer sched.Stop()

	sched.mu.Lock()
	tr := sched.tasks["gdrive-delta"]
	if tr == nil {
		sched.mu.Unlock()
		t.Fatal("task runtime was not loaded")
	}
	if !tr.supportsDelta {
		sched.mu.Unlock()
		t.Fatal("supportsDelta from TaskSpec was not applied after reload")
	}
	tr.lastDeltaAt = time.Now().Add(-time.Hour)
	sched.mu.Unlock()

	sched.triggerDueTasks(time.Now())

	select {
	case <-opened:
	case <-ctx.Done():
		t.Fatalf("delta run did not start: %v", ctx.Err())
	}
	if err := sched.WaitTaskIdle(ctx, "gdrive-delta"); err != nil {
		t.Fatalf("wait for delta run: %v", err)
	}
	runs := store.getRuns()
	if len(runs) != 1 {
		t.Fatalf("expected one run, got %d: %+v", len(runs), runs)
	}
	if runs[0].TriggerType != TriggerDelta || runs[0].Status != RunStatusSuccess {
		t.Fatalf("expected successful delta run, got %+v", runs[0])
	}
}
