package engine

import (
	"context"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func (s *mockStateStore) ClearTaskRestorePending(_ context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tasks[taskID]
	t.RestorePending = false
	s.tasks[taskID] = t
	return nil
}

func (s *mockStateStore) restorePending(taskID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tasks[taskID].RestorePending
}

func restoreTestBackend() *mockBackend {
	return newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 2,
	})
}

// An imported task on a fresh instance has an empty local directory and no baseline.
// Its first run must full-scan and download, never delete remote data, then clear the flag.
func TestRestorePendingFirstRunRebuildsBaselineWithoutDeleting(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	backend := restoreTestBackend()
	mtime := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	backend.seedFile("docs/a.txt", []byte("alpha"), mtime)
	backend.seedFile("docs/b.txt", []byte("bravo"), mtime)

	store.addTask(TaskSpec{
		ID: "task-restore", RemoteID: "rem-1", LocalPath: localRoot, RemotePath: "/r",
		Mode: ModeBidirectional, ConflictPolicy: ConflictKeepBothRenameLocal, DeletePolicy: DeletePropagate,
		Concurrency: 2, MassDeleteThreshold: 0.5, Enabled: true,
		RemoteCursor: "stale-cursor-from-old-instance", RestorePending: true,
	})
	sched := NewScheduler(store, backend, &mockEventSink{})
	defer sched.Stop()

	runAndWait(t, sched, "task-restore")
	run := store.lastRun()
	if run.Status != RunStatusSuccess || run.DownloadedCnt != 2 || run.DeletedCnt != 0 {
		t.Fatalf("first restored run = %+v, want success with 2 downloads and no deletes", run)
	}
	for _, rel := range []string{"docs/a.txt", "docs/b.txt"} {
		if _, ok := backend.readFile(rel); !ok {
			t.Fatalf("remote %s was deleted during the restored first run", rel)
		}
	}
	if store.restorePending("task-restore") {
		t.Fatal("restore_pending must clear after the first clean full sync")
	}
	if got := len(store.baselines["task-restore"]); got == 0 {
		t.Fatal("first restored run must establish a baseline")
	}
}

// Any deletion planned while restore_pending is set must open the circuit breaker even
// though the empty baseline keeps the ratio-based mass delete guard from firing.
func TestRestorePendingRequiresConfirmationForAnyDelete(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	backend := restoreTestBackend()
	backend.seedFile("x", []byte("remote file where local has a directory"), time.Now().UTC())
	writeLocalFile(t, localRoot, "x/inner.txt", "local content")

	store.addTask(TaskSpec{
		ID: "task-restore-del", RemoteID: "rem-1", LocalPath: localRoot, RemotePath: "/r",
		Mode: ModeUploadOnly, ConflictPolicy: ConflictLocalWins, DeletePolicy: DeletePropagate,
		Concurrency: 2, MassDeleteThreshold: 0.5, Enabled: true, RestorePending: true,
	})
	sched := NewScheduler(store, backend, &mockEventSink{})
	defer sched.Stop()

	runAndWait(t, sched, "task-restore-del")
	run := store.lastRun()
	if run.Status != RunStatusCircuitOpen || store.statusOf("task-restore-del") != StatusCircuitOpen {
		t.Fatalf("run = %+v, task status %q; want circuit_open", run, store.statusOf("task-restore-del"))
	}
	if data, ok := backend.readFile("x"); !ok || len(data) == 0 {
		t.Fatal("remote file must survive until the delete plan is confirmed")
	}
	if !store.restorePending("task-restore-del") {
		t.Fatal("restore_pending must stay set while the first sync is blocked")
	}

	planID := sched.DeletePlanID("task-restore-del")
	if planID == "" {
		t.Fatal("expected a delete plan to confirm")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sched.ApproveCircuit(ctx, "task-restore-del", planID); err != nil {
		t.Fatal(err)
	}
	if err := sched.WaitTaskIdle(ctx, "task-restore-del"); err != nil {
		t.Fatal(err)
	}
	if run := store.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("approved run = %+v, want success", run)
	}
	// A file->directory replacement deletes first and uploads the new subtree on the next pass.
	runAndWait(t, sched, "task-restore-del")
	if _, ok := backend.readFile("x/inner.txt"); !ok {
		t.Fatalf("approved run must upload the local directory; run=%+v remote=%v", store.lastRun(), backend.listPaths())
	}
	if store.restorePending("task-restore-del") {
		t.Fatal("restore_pending must clear after the approved full sync succeeds")
	}
}
