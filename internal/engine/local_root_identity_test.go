package engine

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// rebindMockStore records rebinds the way the SQLite store applies them.
type rebindMockStore struct {
	*mockStateStore
	rebinds int
}

func (s *rebindMockStore) RebindTaskLocalRoot(_ context.Context, taskID string, rootIno, oldRootDev, newRootDev, rootFsid uint64, devMap map[uint64]uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	task := s.tasks[taskID]
	if task.LocalRootIno != rootIno || task.LocalRootDev != oldRootDev {
		return errors.New("stale binding")
	}
	task.LocalRootDev, task.LocalRootFsid = newRootDev, rootFsid
	s.tasks[taskID] = task
	for p, b := range s.baselines[taskID] {
		if to, ok := devMap[b.LocalDev]; ok {
			b.LocalDev = to
			s.baselines[taskID][p] = b
		}
	}
	for p, l := range s.localTrees[taskID] {
		if to, ok := devMap[l.Dev]; ok {
			l.Dev = to
			s.localTrees[taskID][p] = l
		}
	}
	s.rebinds++
	return nil
}

func (s *rebindMockStore) task(id string) TaskSpec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tasks[id]
}

// shiftStoredDevices simulates a reboot that renumbered the anonymous device
// of the task's filesystem: the files are untouched, only st_dev differs.
func shiftStoredDevices(s *mockStateStore, taskID string, delta uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	task := s.tasks[taskID]
	task.LocalRootDev += delta
	s.tasks[taskID] = task
	for p, b := range s.baselines[taskID] {
		if b.LocalIno != 0 {
			b.LocalDev += delta
			s.baselines[taskID][p] = b
		}
	}
	for p, l := range s.localTrees[taskID] {
		if l.Ino != 0 {
			l.Dev += delta
			s.localTrees[taskID][p] = l
		}
	}
}

func openIdentityTestRoot(t *testing.T, dir string) (*os.Root, uint64, uint64) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	info, err := root.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	dev, ino := extractDevIno(info)
	if ino == 0 {
		t.Skip("platform does not report inode numbers")
	}
	return root, dev, ino
}

func baselineFromDisk(t *testing.T, root *os.Root, rels ...string) map[string]BaselineEntry {
	t.Helper()
	out := make(map[string]BaselineEntry, len(rels))
	for _, rel := range rels {
		info, err := root.Lstat(rel)
		if err != nil {
			t.Fatal(err)
		}
		dev, ino := extractDevIno(info)
		out[rel] = BaselineEntry{RelPath: rel, EntryType: EntryFile, Size: info.Size(), LocalModTimeNs: info.ModTime().UnixNano(), LocalDev: dev, LocalIno: ino}
	}
	return out
}

func TestReconcileLocalRootMigratesRenumberedDevice(t *testing.T) {
	dir := t.TempDir()
	writeLocalFile(t, dir, "a.txt", "a")
	writeLocalFile(t, dir, "sub/b.txt", "b")
	root, dev, ino := openIdentityTestRoot(t, dir)

	store := &rebindMockStore{mockStateStore: newMockStateStore()}
	store.addTask(TaskSpec{ID: "t", LocalPath: dir, LocalRootDev: dev, LocalRootIno: ino})
	store.baselines["t"] = baselineFromDisk(t, root, "a.txt", "sub/b.txt")
	shiftStoredDevices(store.mockStateStore, "t", 1000)

	got, err := ReconcileLocalRoot(t.Context(), store, "t", store.task("t").localRootBinding(), root)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got.Dev != dev || got.Ino != ino {
		t.Fatalf("identity = %+v, want dev %d ino %d", got, dev, ino)
	}
	if task := store.task("t"); task.LocalRootDev != dev || task.LocalRootFsid != got.Fsid {
		t.Fatalf("binding not migrated: %+v", task)
	}
	for p, b := range store.baselines["t"] {
		if b.LocalDev != dev {
			t.Fatalf("baseline %s dev = %d, want %d", p, b.LocalDev, dev)
		}
	}

	// Once migrated the binding matches and nothing is rewritten again.
	if _, err := ReconcileLocalRoot(t.Context(), store, "t", store.task("t").localRootBinding(), root); err != nil || store.rebinds != 1 {
		t.Fatalf("second reconcile err=%v rebinds=%d", err, store.rebinds)
	}
}

func TestReconcileLocalRootRejectsReplacedDirectory(t *testing.T) {
	dir := t.TempDir()
	writeLocalFile(t, dir, "a.txt", "a")
	writeLocalFile(t, dir, "b.txt", "b")
	root, dev, ino := openIdentityTestRoot(t, dir)

	store := &rebindMockStore{mockStateStore: newMockStateStore()}
	store.addTask(TaskSpec{ID: "t", LocalPath: dir})
	// Same root inode on another device (e.g. a different Btrfs subvolume,
	// whose root is always inode 256) whose recorded files are not here.
	store.baselines["t"] = map[string]BaselineEntry{
		"a.txt": {RelPath: "a.txt", EntryType: EntryFile, LocalDev: dev + 7, LocalIno: 1 << 40},
		"b.txt": {RelPath: "b.txt", EntryType: EntryFile, LocalDev: dev + 7, LocalIno: 1<<40 + 1},
	}
	bound := LocalRootBinding{Dev: dev + 7, Ino: ino, Fsid: 0x5eed}
	if _, err := ReconcileLocalRoot(t.Context(), store, "t", bound, root); !errors.Is(err, ErrLocalRootReplaced) {
		t.Fatalf("err = %v, want ErrLocalRootReplaced", err)
	}
	if _, err := ReconcileLocalRoot(t.Context(), store, "t", LocalRootBinding{Dev: dev, Ino: ino + 1}, root); !errors.Is(err, ErrLocalRootReplaced) {
		t.Fatalf("different inode err = %v", err)
	}
	if store.rebinds != 0 {
		t.Fatalf("rebinds = %d, want 0", store.rebinds)
	}

	// Stores without rebind support keep the strict check.
	if _, err := ReconcileLocalRoot(t.Context(), store.mockStateStore, "t", LocalRootBinding{Dev: dev + 1, Ino: ino}, root); !errors.Is(err, ErrLocalRootReplaced) {
		t.Fatalf("plain store err = %v", err)
	}
}

func TestReconcileLocalRootTrustsMatchingFsid(t *testing.T) {
	dir := t.TempDir()
	writeLocalFile(t, dir, "a.txt", "a")
	root, dev, ino := openIdentityTestRoot(t, dir)
	fsid := localRootFsid(root)
	if fsid == 0 {
		t.Skip("filesystem id unavailable")
	}
	store := &rebindMockStore{mockStateStore: newMockStateStore()}
	store.addTask(TaskSpec{ID: "t", LocalPath: dir, LocalRootDev: dev + 3, LocalRootIno: ino, LocalRootFsid: fsid})
	// Every recorded file is gone, so only the filesystem id proves identity.
	store.baselines["t"] = map[string]BaselineEntry{
		"gone.txt": {RelPath: "gone.txt", EntryType: EntryFile, LocalDev: dev + 3, LocalIno: 1 << 40},
	}
	if _, err := ReconcileLocalRoot(t.Context(), store, "t", store.task("t").localRootBinding(), root); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if store.task("t").LocalRootDev != dev {
		t.Fatalf("binding not migrated")
	}
}

func TestSchedulerRecoversFromRenumberedLocalDevice(t *testing.T) {
	localRoot := t.TempDir()
	store := &rebindMockStore{mockStateStore: newMockStateStore()}
	backend := newMockBackend(provider.Capabilities{
		HasFileID: true, SupportsServerMove: true, SupportsSetModTime: true,
		PreferredHash: provider.HashMD5, DefaultConcurrency: 2,
	})
	writeLocalFile(t, localRoot, "docs/report.txt", "quarterly-report")
	writeLocalFile(t, localRoot, "photo.bin", "binary-photo-data")
	store.addTask(TaskSpec{
		ID: "task-renumber", RemoteID: "rem-1", LocalPath: localRoot, RemotePath: "/backup",
		Mode: ModeBidirectional, ConflictPolicy: ConflictLocalWins, DeletePolicy: DeletePropagate,
		Concurrency: 2, MassDeleteThreshold: 0.5, Enabled: true,
	})
	sched := NewScheduler(store, backend, &mockEventSink{})
	defer sched.Stop()

	runAndWait(t, sched, "task-renumber")
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 2 {
		t.Fatalf("first run = %+v", run)
	}
	bound := store.task("task-renumber")
	if bound.LocalRootIno == 0 {
		t.Skip("platform does not report inode numbers")
	}

	shiftStoredDevices(store.mockStateStore, "task-renumber", 1000)
	runAndWait(t, sched, "task-renumber")
	run := store.lastRun()
	if run.Status != RunStatusSuccess {
		t.Fatalf("run after renumbering = %q (%s)", run.Status, run.ErrorSummary)
	}
	if run.UploadedCnt != 0 || run.DownloadedCnt != 0 || run.DeletedCnt != 0 || run.ConflictCnt != 0 {
		t.Fatalf("renumbering caused transfers: %+v", run)
	}
	if got := store.task("task-renumber"); got.LocalRootDev != bound.LocalRootDev || store.rebinds != 1 {
		t.Fatalf("binding = %+v rebinds = %d, want dev %d", got, store.rebinds, bound.LocalRootDev)
	}
}
