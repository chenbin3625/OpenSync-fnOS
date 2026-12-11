package engine

import (
	"context"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestGlobalRunConcurrencyForMemory(t *testing.T) {
	const gib = int64(1) << 30
	cases := []struct {
		memory int64
		want   int
	}{
		{0, 2},
		{2 * gib, 1},
		{4 * gib, 2},
		{8 * gib, 3},
		{16 * gib, 0},
	}
	for _, tc := range cases {
		if got := globalRunConcurrencyForMemory(tc.memory); got != tc.want {
			t.Errorf("globalRunConcurrencyForMemory(%d) = %d, want %d", tc.memory, got, tc.want)
		}
	}
}

func TestAcquireGlobalRunSlotHonorsLimitAndCancellation(t *testing.T) {
	s := &Scheduler{globalRunSem: make(chan struct{}, 1)}
	release, err := s.acquireGlobalRunSlot(t.Context())
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := s.acquireGlobalRunSlot(waitCtx); err == nil {
		t.Fatal("second acquire succeeded while the only slot was held")
	}

	release()
	release()
	releaseAgain, err := s.acquireGlobalRunSlot(t.Context())
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	releaseAgain()
}

func TestSchedulerLimitsParallelFoldersPerRemote(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := newMockStateStore()
	primary := []string{"/first", "/second", "/third", "/fourth", "/to-pause"}
	release := make(map[string]chan struct{})
	for _, id := range append(primary, "/other-remote") {
		remote := "primary"
		if id == "/other-remote" {
			remote = "other"
		}
		store.addTask(TaskSpec{ID: id, RemoteID: remote, LocalPath: t.TempDir(), RemotePath: id, Mode: ModeUploadOnly, Enabled: true})
		release[id] = make(chan struct{})
	}
	started := make(chan string, len(release))
	opener := &schedTestOpener{openFn: func(ctx context.Context, _, path string) (provider.Backend, bool, error) {
		started <- path
		select {
		case <-release[path]:
			return newMockBackend(provider.Capabilities{}), false, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}}
	sched := NewScheduler(store, opener, nil)
	defer sched.Stop()

	run := func(id, trigger string) {
		t.Helper()
		if err := sched.RunNow(ctx, id, trigger); err != nil {
			t.Fatalf("submit %s: %v", id, err)
		}
	}
	waitStarted := func(want string) {
		t.Helper()
		select {
		case id := <-started:
			if id != want {
				t.Fatalf("started %s before %s", id, want)
			}
		case <-ctx.Done():
			t.Fatalf("waiting for %s to start: %v", want, ctx.Err())
		}
	}
	waitIdle := func(id string) {
		t.Helper()
		if err := sched.WaitTaskIdle(ctx, id); err != nil {
			t.Fatalf("waiting for %s to be idle: %v", id, err)
		}
	}
	setLimit := func(limit int) {
		t.Helper()
		if err := sched.UpdateSyncFolderLimit(limit, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}

	run("/first", TriggerManual)
	waitStarted("/first")
	run("/second", TriggerWatch)
	run("/third", TriggerSchedule)
	run("/fourth", TriggerManual)
	run("/to-pause", TriggerManual)
	for _, id := range primary[1:] {
		if !sched.TaskQueued(id) {
			t.Fatalf("%s should be queued with the default limit of 1", id)
		}
	}
	run("/other-remote", TriggerManual)
	waitStarted("/other-remote")
	if err := sched.Pause("/to-pause"); err != nil {
		t.Fatal(err)
	}
	waitIdle("/to-pause")

	if err := sched.UpdateSyncFolderLimit(3, func() error { return context.Canceled }); err != context.Canceled {
		t.Fatalf("update with a failed save returned %v", err)
	}
	if !sched.TaskQueued("/second") {
		t.Fatal("the queued task should not start when the concurrency setting could not be saved")
	}
	setLimit(2)
	waitStarted("/second")
	setLimit(3)
	waitStarted("/third")
	setLimit(1)
	for _, id := range primary[:2] {
		close(release[id])
		waitIdle(id)
	}
	if !sched.TaskQueued("/fourth") {
		t.Fatal("/fourth should wait for all existing runs on its remote after lowering the limit to 1")
	}
	close(release["/third"])
	waitStarted("/fourth")
	close(release["/fourth"])
	waitIdle("/fourth")
	if got := len(store.getRuns()); got != 5 {
		t.Fatalf("recorded %d runs, want 5 including the other remote and excluding the paused task", got)
	}
}
