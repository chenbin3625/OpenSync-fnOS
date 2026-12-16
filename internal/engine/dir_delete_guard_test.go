package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// buildDirTrees seeds a baseline with dirFiles files under "photos/" plus
// otherFiles at the root, synced on both sides, and drops the first
// deleteInDir files of "photos/" from local.
func buildDirTrees(dirFiles, otherFiles, deleteInDir int) (map[string]BaselineEntry, map[string]LocalEntry, map[string]RemoteEntry) {
	base := map[string]BaselineEntry{}
	local := map[string]LocalEntry{}
	remote := map[string]RemoteEntry{}
	ino := uint64(1)
	add := func(p string, keepLocal bool) {
		h, rid := "h-"+p, "r-"+p
		base[p] = baseFile(p, 10, 100, h, ino, rid)
		remote[p] = remFile(p, 10, 100, h, rid)
		if keepLocal {
			local[p] = locFile(p, 10, 100, h, ino)
		}
		ino++
	}
	base["photos"] = BaselineEntry{RelPath: "photos", EntryType: EntryDir, RemoteID: "r-photos"}
	remote["photos"] = RemoteEntry{RelPath: "photos", EntryType: EntryDir, RemoteID: "r-photos"}
	if deleteInDir < dirFiles {
		local["photos"] = LocalEntry{RelPath: "photos", EntryType: EntryDir}
	}
	for i := 0; i < dirFiles; i++ {
		add(fmt.Sprintf("photos/p%03d.jpg", i), i >= deleteInDir)
	}
	for i := 0; i < otherFiles; i++ {
		add(fmt.Sprintf("doc%03d.txt", i), true)
	}
	return base, local, remote
}

func TestWholeDirectoryDeleteGuard(t *testing.T) {
	t.Run("whole_dir_of_20_trips", func(t *testing.T) {
		base, loc, rem := buildDirTrees(20, 200, 20) // 20/220 = 9%, below mass guard
		res := ComputeDiff(base, loc, rem, defaultTestOpts())
		if !res.CircuitOpen {
			t.Fatalf("expected whole-directory guard to trip")
		}
		if res.RemoteDeleteCount != 20 || !strings.Contains(res.CircuitReason, "photos") || !strings.Contains(res.CircuitReason, "远端") {
			t.Fatalf("unexpected circuit metadata: count=%d reason=%q", res.RemoteDeleteCount, res.CircuitReason)
		}
	})

	t.Run("partial_dir_delete_does_not_trip", func(t *testing.T) {
		base, loc, rem := buildDirTrees(20, 200, 19)
		if res := ComputeDiff(base, loc, rem, defaultTestOpts()); res.CircuitOpen {
			t.Fatalf("partial directory delete must not trip: %s", res.CircuitReason)
		}
	})

	t.Run("small_dir_below_min_does_not_trip", func(t *testing.T) {
		base, loc, rem := buildDirTrees(9, 200, 9)
		if res := ComputeDiff(base, loc, rem, defaultTestOpts()); res.CircuitOpen {
			t.Fatalf("9-file directory must not trip with default min 10: %s", res.CircuitReason)
		}
	})

	t.Run("custom_dir_min_count", func(t *testing.T) {
		base, loc, rem := buildDirTrees(20, 200, 20)
		opts := defaultTestOpts()
		opts.DirDeleteMinCount = 21
		if res := ComputeDiff(base, loc, rem, opts); res.CircuitOpen {
			t.Fatalf("20-file directory must not trip with min 21: %s", res.CircuitReason)
		}
		opts.DirDeleteMinCount = 5
		base, loc, rem = buildDirTrees(5, 200, 5)
		if res := ComputeDiff(base, loc, rem, opts); !res.CircuitOpen {
			t.Fatalf("5-file directory must trip with min 5")
		}
	})

	t.Run("nested_reports_shallowest_dir", func(t *testing.T) {
		base, loc, rem := buildDirTrees(0, 100, 0)
		for i := 0; i < 12; i++ {
			p := fmt.Sprintf("a/b/f%02d.txt", i)
			base[p] = baseFile(p, 1, 100, "h"+p, uint64(1000+i), "r"+p)
			rem[p] = remFile(p, 1, 100, "h"+p, "r"+p)
		}
		for _, d := range []string{"a", "a/b"} {
			base[d] = BaselineEntry{RelPath: d, EntryType: EntryDir, RemoteID: "r" + d}
			rem[d] = RemoteEntry{RelPath: d, EntryType: EntryDir, RemoteID: "r" + d}
		}
		res := ComputeDiff(base, loc, rem, defaultTestOpts())
		if !res.CircuitOpen || !strings.Contains(res.CircuitReason, `"a"`) {
			t.Fatalf("expected trip on shallowest dir \"a\", got open=%v reason=%q", res.CircuitOpen, res.CircuitReason)
		}
	})

	t.Run("local_side_delete_trips", func(t *testing.T) {
		// Remote removed the whole directory; local deletion is guarded too.
		base, loc, rem := buildDirTrees(15, 200, 0)
		for p := range rem {
			if p == "photos" || strings.HasPrefix(p, "photos/") {
				delete(rem, p)
			}
		}
		res := ComputeDiff(base, loc, rem, defaultTestOpts())
		if !res.CircuitOpen || res.LocalDeleteCount != 15 || !strings.Contains(res.CircuitReason, "本地") {
			t.Fatalf("expected local-side trip, got open=%v local=%d reason=%q", res.CircuitOpen, res.LocalDeleteCount, res.CircuitReason)
		}
	})

	t.Run("custom_mass_min_count", func(t *testing.T) {
		// 30 root files, all deleted, no subdirectories involved.
		base, loc, rem := buildDirTrees(0, 30, 0)
		for p := range loc {
			delete(loc, p)
		}
		opts := defaultTestOpts()
		if res := ComputeDiff(base, loc, rem, opts); res.CircuitOpen {
			t.Fatalf("30 root deletes must not trip with default min 50: %s", res.CircuitReason)
		}
		opts.MassDeleteMinCount = 30
		if res := ComputeDiff(base, loc, rem, opts); !res.CircuitOpen {
			t.Fatalf("30 root deletes must trip with min 30")
		}
	})

	t.Run("bypass_skips_dir_guard", func(t *testing.T) {
		base, loc, rem := buildDirTrees(20, 200, 20)
		opts := defaultTestOpts()
		opts.BypassMassDeleteGuard = true
		if res := ComputeDiff(base, loc, rem, opts); res.CircuitOpen {
			t.Fatalf("bypass must skip directory guard")
		}
	})
}

func TestEmptyBaselineTypeReplacementDeleteGuard(t *testing.T) {
	for _, tc := range []struct {
		fileCount int
		reason    string
	}{
		{10, "整目录删除保护"},
		{50, "mass delete guard"},
	} {
		t.Run(fmt.Sprintf("%d_files", tc.fileCount), func(t *testing.T) {
			const taskID = "task-empty-baseline"
			localRoot := t.TempDir()
			writeLocalFile(t, localRoot, "item", "local replacement")
			store := newMockStateStore()
			backend := restoreTestBackend()
			for i := 0; i < tc.fileCount; i++ {
				backend.seedFile(fmt.Sprintf("item/f%03d.txt", i), []byte("remote file"), fixedNow)
			}
			store.addTask(TaskSpec{
				ID: taskID, RemoteID: "rem-1", LocalPath: localRoot, RemotePath: "/dir",
				Mode: ModeBidirectional, ConflictPolicy: ConflictLocalWins, DeletePolicy: DeletePropagate,
				Concurrency: 2, Enabled: true,
			})
			sched := NewScheduler(store, backend, &mockEventSink{})
			defer sched.Stop()

			runAndWait(t, sched, taskID)
			if run := store.lastRun(); run.Status != RunStatusCircuitOpen || run.DeletedCnt != 0 || !strings.Contains(run.ErrorSummary, tc.reason) {
				t.Fatalf("first run = %+v, want circuit_open with %q and no deletions", run, tc.reason)
			}
			if status := store.statusOf(taskID); status != StatusCircuitOpen {
				t.Fatalf("task status = %q, want circuit_open", status)
			}
			planID := sched.DeletePlanID(taskID)
			if planID == "" {
				t.Fatal("expected a deletion plan for the directory replacement")
			}
			for i := 0; i < tc.fileCount; i++ {
				if _, ok := backend.readFile(fmt.Sprintf("item/f%03d.txt", i)); !ok {
					t.Fatalf("remote file %d was deleted before approval", i)
				}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := sched.ApproveCircuit(ctx, taskID, planID); err != nil {
				t.Fatalf("ApproveCircuit: %v", err)
			}
			if err := sched.WaitTaskIdle(ctx, taskID); err != nil {
				t.Fatal(err)
			}
			if run := store.lastRun(); run.Status != RunStatusSuccess || run.DeletedCnt != tc.fileCount+1 {
				t.Fatalf("approved run = %+v, want successful directory removal", run)
			}
			// The approved run removes the old directory and uploads the file in place.
			if paths := backend.listPaths(); !slices.Equal(paths, []string{"item"}) {
				t.Fatalf("remote paths after approval = %v, want [item]", paths)
			}
			if data, ok := backend.readFile("item"); !ok || string(data) != "local replacement" {
				t.Fatalf("approved replacement = %q, exists=%v, run=%+v", data, ok, store.lastRun())
			}
			runAndWait(t, sched, taskID)
			if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt+run.DeletedCnt != 0 {
				t.Fatalf("follow-up run = %+v, want no further actions", run)
			}
		})
	}
}

func TestWholeDirectoryDeleteCircuitAndApprove(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	sink := &mockEventSink{}
	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 4,
	})

	const dirFiles, otherFiles = 20, 100
	for i := 0; i < dirFiles; i++ {
		writeLocalFile(t, localRoot, fmt.Sprintf("album/img_%02d.jpg", i), fmt.Sprintf("img-%d", i))
	}
	for i := 0; i < otherFiles; i++ {
		writeLocalFile(t, localRoot, fmt.Sprintf("keep_%03d.txt", i), fmt.Sprintf("keep-%d", i))
	}
	store.addTask(TaskSpec{
		ID: "task-dir", RemoteID: "rem-1", LocalPath: localRoot, RemotePath: "/dir",
		Mode: ModeBidirectional, ConflictPolicy: ConflictKeepBothRenameLocal, DeletePolicy: DeletePropagate,
		Concurrency: 4, MassDeleteThreshold: 0.5, Enabled: true,
	})
	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	runAndWait(t, sched, "task-dir")
	remoteFiles := func() int {
		n := 0
		for _, p := range backend.listPaths() {
			if strings.HasSuffix(p, ".jpg") || strings.HasSuffix(p, ".txt") {
				n++
			}
		}
		return n
	}
	if got := remoteFiles(); got != dirFiles+otherFiles {
		t.Fatalf("initial upload: remote files = %d, want %d", got, dirFiles+otherFiles)
	}

	if err := os.RemoveAll(filepath.Join(localRoot, "album")); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, sched, "task-dir")
	if run := store.lastRun(); run.Status != RunStatusCircuitOpen || !strings.Contains(run.ErrorSummary, "album") {
		t.Fatalf("run status = %q summary=%q, want circuit_open mentioning album", run.Status, run.ErrorSummary)
	}
	if store.statusOf("task-dir") != StatusCircuitOpen {
		t.Fatalf("task status = %q, want %q", store.statusOf("task-dir"), StatusCircuitOpen)
	}
	if got := remoteFiles(); got != dirFiles+otherFiles {
		t.Fatalf("directory guard leaked deletes: remote files = %d", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	planID := sched.DeletePlanID("task-dir")
	if planID == "" {
		t.Fatal("expected a deletion plan")
	}
	if err := sched.ApproveCircuit(ctx, "task-dir", planID); err != nil {
		t.Fatalf("ApproveCircuit: %v", err)
	}
	if err := sched.WaitTaskIdle(ctx, "task-dir"); err != nil {
		t.Fatal(err)
	}
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DeletedCnt != dirFiles+1 { // files + the album directory
		t.Fatalf("approved run status=%q deleted=%d err=%q", run.Status, run.DeletedCnt, run.ErrorSummary)
	}
	if store.statusOf("task-dir") != StatusIdle {
		t.Fatalf("task status after approve = %q", store.statusOf("task-dir"))
	}
	for _, p := range backend.listPaths() {
		if strings.HasPrefix(strings.TrimPrefix(p, "/"), "album") {
			t.Fatalf("remote still has %q after approval", p)
		}
	}
	if got := remoteFiles(); got != otherFiles {
		t.Fatalf("remote files after approval = %d, want %d", got, otherFiles)
	}
}

// TestMassDeleteMinCountFromTaskSpec checks that the per-task minimum is read
// from the spec at the start of each run.
func TestMassDeleteMinCountFromTaskSpec(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{
		HasFileID: true, SupportsServerMove: true, SupportsSetModTime: true,
		PreferredHash: provider.HashMD5, DefaultConcurrency: 4,
	})
	for i := 0; i < 40; i++ {
		writeLocalFile(t, localRoot, fmt.Sprintf("f_%02d.txt", i), fmt.Sprintf("p-%d", i))
	}
	spec := TaskSpec{
		ID: "task-min", RemoteID: "rem-1", LocalPath: localRoot, RemotePath: "/min",
		Mode: ModeBidirectional, ConflictPolicy: ConflictKeepBothRenameLocal, DeletePolicy: DeletePropagate,
		Concurrency: 4, MassDeleteThreshold: 0.5, Enabled: true,
	}
	store.addTask(spec)
	sched := NewScheduler(store, backend, &mockEventSink{})
	defer sched.Stop()
	runAndWait(t, sched, "task-min")

	for i := 0; i < 30; i++ {
		if err := os.Remove(filepath.Join(localRoot, fmt.Sprintf("f_%02d.txt", i))); err != nil {
			t.Fatal(err)
		}
	}
	// Lower the threshold after the task is loaded; the next run must use it.
	spec.MassDeleteMinCount = 30
	store.mu.Lock()
	store.tasks[spec.ID] = spec
	store.mu.Unlock()

	runAndWait(t, sched, "task-min")
	if run := store.lastRun(); run.Status != RunStatusCircuitOpen {
		t.Fatalf("run status = %q, want circuit_open with min count 30 (30/40 deletes)", run.Status)
	}
	if got := len(backend.listPaths()); got != 40 {
		t.Fatalf("remote files = %d, want 40", got)
	}
}
