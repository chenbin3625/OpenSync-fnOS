package engine

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestRemoteRunQueueOrdersByPriorityThenFIFO(t *testing.T) {
	queue := &remoteRunQueue{}
	for _, tc := range []struct {
		id       string
		priority string
	}{
		{"medium-1", "medium"},
		{"low-1", "low"},
		{"high-1", "high"},
		{"medium-2", "medium"},
		{"high-2", "high"},
	} {
		enqueueRemoteRunLocked(queue, &taskRuntime{spec: TaskSpec{ID: tc.id, Priority: tc.priority}})
	}
	want := []string{"high-1", "high-2", "medium-1", "medium-2", "low-1"}
	for i, id := range want {
		if queue.waiting[i].spec.ID != id {
			t.Fatalf("queue[%d] = %s, want %s", i, queue.waiting[i].spec.ID, id)
		}
	}
}

func TestSchedulerRunNowBatchDispatchesByPriorityWhenSlotsOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := newMockStateStore()
	gate := make(chan struct{})
	started := make(chan string, 8)

	// Submit low-priority tasks first (mimicking created_at DESC order in ListTasks)
	// with two open slots: medium tasks must take the two initial slots before low tasks.
	store.addTask(TaskSpec{ID: "t-low-1", RemoteID: "r1", Priority: "low", LocalPath: t.TempDir(), RemotePath: "/comics", Mode: ModeUploadOnly, Enabled: true})
	store.addTask(TaskSpec{ID: "t-low-2", RemoteID: "r1", Priority: "low", LocalPath: t.TempDir(), RemotePath: "/eagle", Mode: ModeUploadOnly, Enabled: true})
	store.addTask(TaskSpec{ID: "t-med-1", RemoteID: "r1", Priority: "medium", LocalPath: t.TempDir(), RemotePath: "/docs", Mode: ModeUploadOnly, Enabled: true})
	store.addTask(TaskSpec{ID: "t-high-1", RemoteID: "r1", Priority: "high", LocalPath: t.TempDir(), RemotePath: "/photos", Mode: ModeUploadOnly, Enabled: true})

	opener := &schedTestOpener{openFn: func(ctx context.Context, _, path string) (provider.Backend, bool, error) {
		started <- path
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		return newMockBackend(provider.Capabilities{}), false, nil
	}}
	sched := NewScheduler(store, opener, nil)
	defer sched.Stop()
	if err := sched.UpdateSyncFolderLimit(2, func() error { return nil }); err != nil {
		t.Fatal(err)
	}

	triggered := sched.RunNowBatch(ctx, []string{"t-low-1", "t-low-2", "t-med-1", "t-high-1", "t-high-1"}, TriggerManual)
	if triggered != 4 {
		t.Fatalf("RunNowBatch triggered = %d, want 4", triggered)
	}

	firstTwo := []string{<-started, <-started}
	slices.Sort(firstTwo)
	wantFirstTwo := []string{"/docs", "/photos"}
	if !slices.Equal(firstTwo, wantFirstTwo) {
		t.Fatalf("initial dispatched tasks = %v, want %v", firstTwo, wantFirstTwo)
	}
	if !sched.TaskQueued("t-low-1") || !sched.TaskQueued("t-low-2") {
		t.Fatalf("expected low-priority tasks to remain queued while high/medium occupy slots")
	}

	close(gate)
	nextTwo := []string{<-started, <-started}
	slices.Sort(nextTwo)
	wantNextTwo := []string{"/comics", "/eagle"}
	if !slices.Equal(nextTwo, wantNextTwo) {
		t.Fatalf("subsequent dispatched tasks = %v, want %v", nextTwo, wantNextTwo)
	}
}

func TestSchedulerTriggerDueTasksDispatchesByPriority(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		testSchedulerDueTaskOrder(t, nil, []string{"/high", "/med", "/low"})
	})
	t.Run("custom", func(t *testing.T) {
		testSchedulerDueTaskOrder(t, map[string]int{"a-low": 1, "b-med": 3, "c-high": 2}, []string{"/low", "/high", "/med"})
	})
}

func testSchedulerDueTaskOrder(t *testing.T, order map[string]int, want []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := newMockStateStore()
	started := make(chan string, 4)
	release := make(chan struct{})

	store.addTask(TaskSpec{ID: "a-low", RemoteID: "r1", Priority: "low", SortOrder: order["a-low"], LocalPath: t.TempDir(), RemotePath: "/low", Mode: ModeUploadOnly, Enabled: true})
	store.addTask(TaskSpec{ID: "b-med", RemoteID: "r1", Priority: "medium", SortOrder: order["b-med"], LocalPath: t.TempDir(), RemotePath: "/med", Mode: ModeUploadOnly, Enabled: true})
	store.addTask(TaskSpec{ID: "c-high", RemoteID: "r1", Priority: "high", SortOrder: order["c-high"], LocalPath: t.TempDir(), RemotePath: "/high", Mode: ModeUploadOnly, Enabled: true})

	opener := &schedTestOpener{openFn: func(ctx context.Context, _, path string) (provider.Backend, bool, error) {
		started <- path
		if path == "/high" {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		return newMockBackend(provider.Capabilities{}), false, nil
	}}
	sched := NewScheduler(store, opener, nil, WithTickInterval(time.Hour))
	defer sched.Stop()
	if err := sched.UpdateSyncFolderLimit(1, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := sched.ReloadTasks(ctx); err != nil {
		t.Fatal(err)
	}

	// Mark all tasks due for a full scan simultaneously.
	sched.mu.Lock()
	for _, tr := range sched.tasks {
		tr.lastFullAt = time.Time{}
		tr.lastFullAttemptAt = time.Time{}
	}
	sched.mu.Unlock()

	sched.triggerDueTasks(time.Now())

	nextStarted := func() string {
		t.Helper()
		select {
		case p := <-started:
			return p
		case <-ctx.Done():
			t.Fatalf("timed out waiting for due task to start: %v", ctx.Err())
			return ""
		}
	}

	first := nextStarted()
	if first != want[0] {
		t.Fatalf("first due task started = %s, want %s", first, want[0])
	}
	close(release)
	second := nextStarted()
	third := nextStarted()
	if second != want[1] || third != want[2] {
		t.Fatalf("remaining due tasks order = [%s, %s], want %v", second, third, want[1:])
	}
}
