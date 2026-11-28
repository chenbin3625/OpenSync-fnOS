package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
)

func TestConflictFollowUpWaitsForSchedule(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := newMockStateStore()
	spec := TaskSpec{ID: "task", RemoteID: "remote", LocalPath: t.TempDir(), Mode: ModeBidirectional, Enabled: true, ScheduleEnabled: true}
	for range 7 {
		spec.ScheduleGrid = append(spec.ScheduleGrid, make([]bool, 24))
	}
	store.addTask(spec)
	sched := NewScheduler(store, newMockBackend(provider.DefaultCapabilities(provider.DriverS3)), nil)
	t.Cleanup(sched.Stop)
	_, release, err := sched.AcquireTaskForConflict(ctx, spec.ID, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	release(true)
	sched.triggerDueTasks(time.Now())
	if runs := store.getRuns(); len(runs) != 0 {
		t.Fatalf("runs outside the allowed schedule = %v", runs)
	}
	if err := sched.UpdateRemoteSettings(spec.RemoteID, func() error {
		spec.ScheduleEnabled = false
		store.addTask(spec)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sched.triggerDueTasks(time.Now())
	if err := sched.WaitTaskIdle(ctx, spec.ID); err != nil {
		t.Fatal(err)
	}
	runs := store.getRuns()
	if len(runs) != 1 || runs[0].TriggerType != TriggerSchedule {
		t.Fatalf("runs after the schedule allows sync = %v; want one scheduled full scan", runs)
	}
}

func TestSchedulerStopCancelsConflictAndWaitsForRelease(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := newMockStateStore()
	store.addTask(TaskSpec{ID: "task", RemoteID: "remote", LocalPath: t.TempDir(), Enabled: true})
	sched := NewScheduler(store, newMockBackend(provider.DefaultCapabilities(provider.DriverS3)), nil)
	opCtx, release, err := sched.AcquireTaskForConflict(ctx, "task", time.Second)
	if err != nil {
		sched.Stop()
		t.Fatal(err)
	}
	releaseOnce := sync.OnceFunc(func() { release(false) })
	defer releaseOnce()
	stopped := make(chan struct{})
	go func() { sched.Stop(); close(stopped) }()
	select {
	case <-opCtx.Done():
	case <-ctx.Done():
		t.Fatal("scheduler did not cancel the conflict operation")
	}
	if ctx.Err() != nil {
		t.Fatal("operation was cancelled by the test deadline")
	}
	select {
	case <-stopped:
		t.Fatal("scheduler finished before the conflict released the task")
	default:
	}
	releaseOnce()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("scheduler did not stop after release")
	}
}
