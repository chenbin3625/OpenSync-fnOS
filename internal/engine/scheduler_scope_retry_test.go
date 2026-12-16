package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// newWatchedScheduler starts a watch-enabled propagate task whose watcher only
// reports changes the test injects, then runs one seed sync.
func newWatchedScheduler(t *testing.T, mode SyncMode, seed func(root string)) (string, *mockStateStore, *spyBackend, *Scheduler) {
	t.Helper()
	root := t.TempDir()
	seed(root)
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: "id", RemoteID: "r", LocalPath: root, RemotePath: "/sync", Mode: mode,
		ConflictPolicy: ConflictLocalWins, DeletePolicy: DeletePropagate,
		ScanIntervalSec: 1800, Enabled: true, WatchEnabled: true,
	})
	b := &spyBackend{mockBackend: newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})}
	s := NewScheduler(store, b, nil, WithTickInterval(time.Hour), WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}))
	t.Cleanup(s.Stop)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, s, "id")
	if run := store.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("seed run = %+v, want success", run)
	}
	if ok, _ := s.watcher.TaskWatchState("id"); !ok {
		t.Fatal("seed run left the watch incomplete")
	}
	return root, store, b, s
}

// A filter edit resets the cached trees, so the next watch run must not refresh
// only the dirty remote directories and read unscanned files as remote deletions.
func TestScanScopeEditForcesFullRescanBeforeDeletes(t *testing.T) {
	root, store, b, s := newWatchedScheduler(t, ModeBidirectional, func(root string) {
		writeLocalFile(t, root, "keep.txt", "important")
		writeLocalFile(t, root, "docs/old.txt", "old")
	})
	keep := filepath.Join(root, "keep.txt")
	// Mirror what the store does on a scope edit: drop both trees and the cursor.
	if err := s.UpdateTaskConfig("id", func() error {
		store.mu.Lock()
		defer store.mu.Unlock()
		spec := store.tasks["id"]
		spec.IgnoreRules = []string{"*.bak"}
		spec.LastFullScanAt = 0
		spec.RemoteCursor = ""
		store.tasks["id"] = spec
		delete(store.localTrees, "id")
		delete(store.remoteTrees, "id")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReloadTasks(t.Context()); err != nil {
		t.Fatal(err)
	}

	abs := writeLocalFile(t, root, "docs/new.txt", "new")
	s.watcher.markTaskDirty("id", abs, "docs/new.txt", false)
	s.handleWatchDirty("id")
	waitIdle(t, s, "id")

	run := store.lastRun()
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("untouched local keep.txt was deleted: %v; run=%+v", err, run)
	}
	if _, ok := b.readFile("keep.txt"); !ok {
		t.Fatalf("remote keep.txt missing; run=%+v", run)
	}
	if run.DeletedCnt != 0 || run.LocalScanType != LocalScanFull {
		t.Fatalf("run after scope edit = %+v, want a full scan without deletions", run)
	}
	if _, ok := b.readFile("docs/new.txt"); !ok {
		t.Fatalf("docs/new.txt not uploaded; run=%+v", run)
	}
}

// A failed upload_only transfer must be retried once its backoff expires, even
// though the watch is complete and the dirty path was already consumed.
func TestUploadOnlyFailedTransferRetriesAfterBackoff(t *testing.T) {
	root, store, b, s := newWatchedScheduler(t, ModeUploadOnly, func(root string) {
		writeLocalFile(t, root, "docs/old.txt", "old")
	})
	rel := "docs/pending.txt"
	abs := filepath.Join(root, rel)
	// Keep real fsnotify events from scheduling another run behind the test.
	s.watcher.Suppress(abs, time.Hour)
	writeLocalFile(t, root, rel, "new")
	s.watcher.markTaskDirty("id", abs, rel, false)
	b.putFn = func(context.Context, string, io.Reader, int64, time.Time) (provider.RemoteEntry, error) {
		return provider.RemoteEntry{}, errors.New("connection reset by peer")
	}
	s.handleWatchDirty("id")
	waitIdle(t, s, "id")
	if run := store.lastRun(); run.Status != RunStatusFailed || run.FailedCnt != 1 {
		t.Fatalf("watch run = %+v, want one failed transfer", run)
	}

	b.putFn = nil
	s.mu.Lock()
	s.tasks["id"].retryAfter = time.Now().Add(-time.Second)
	s.mu.Unlock()
	s.triggerDueTasks(time.Now())
	waitIdle(t, s, "id")
	if _, ok := b.readFile(rel); !ok {
		t.Fatalf("%s not uploaded after backoff; runs=%d last=%+v", rel, len(store.getRuns()), store.lastRun())
	}
}
