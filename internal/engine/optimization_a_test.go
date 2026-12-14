package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestReincludedFileMatchesPreviewAndExecution(t *testing.T) {
	for _, mode := range []SyncMode{ModeUploadOnly, ModeDownloadOnly, ModeBidirectional, ModeMirrorUpload, ModeMirrorDownload} {
		t.Run(string(mode), func(t *testing.T) {
			root := t.TempDir()
			store := newMockStateStore()
			remote := newMockBackend(provider.Capabilities{})
			const keep, skip = "sub/keep.txt", "sub/skip.txt"
			if mode.IsDownload() {
				remote.seedFile(keep, []byte("keep"), time.Now())
				remote.seedFile(skip, []byte("skip"), time.Now())
			} else {
				writeLocalFile(t, root, keep, "keep")
				writeLocalFile(t, root, skip, "skip")
			}
			store.addTask(TaskSpec{ID: "task", Mode: mode, LocalPath: root, Enabled: true, IgnoreRules: []string{"sub/", "!sub/keep.txt"}})
			s := NewScheduler(store, remote, nil)
			defer s.Stop()
			preview, err := s.PreviewTask(t.Context(), "task")
			if err != nil || !preview.ScanComplete || preview.Summary.TransferFiles != 1 {
				t.Fatalf("expected one included file: %+v %v", preview, err)
			}
			runAndWait(t, s, "task")
			run := store.lastRun()
			if run.Status != RunStatusSuccess || run.UploadedCnt+run.DownloadedCnt != 1 {
				t.Fatalf("unexpected sync result: %+v", run)
			}
			if mode.IsDownload() {
				if data, err := os.ReadFile(filepath.Join(root, keep)); err != nil || string(data) != "keep" {
					t.Fatalf("included file: %q %v", data, err)
				}
				if _, err := os.Stat(filepath.Join(root, skip)); !os.IsNotExist(err) {
					t.Fatalf("excluded file: %v", err)
				}
			} else {
				if data, ok := remote.readFile(keep); !ok || string(data) != "keep" {
					t.Fatalf("included file: %q", data)
				}
				if _, ok := remote.readFile(skip); ok {
					t.Fatal("uploaded excluded file")
				}
			}
			runAndWait(t, s, "task")
			if next := store.lastRun(); next.Status != RunStatusSuccess || next.DeletedCnt+next.UploadedCnt+next.DownloadedCnt != 0 {
				t.Fatalf("repeat sync changed the target: %+v", next)
			}
		})
	}
}

func TestScheduledWatchSeedsExistingFiles(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "before.txt", "existing")
	store := newMockStateStore()
	spec := TaskSpec{ID: "watch", Mode: ModeUploadOnly, LocalPath: root, Enabled: true, WatchEnabled: true, ScheduleEnabled: true, ScheduleGrid: makeEngineScheduleGrid(false)}
	store.addTask(spec)
	remote := newMockBackend(provider.Capabilities{})
	s := NewScheduler(store, remote, nil, WithTickInterval(time.Hour))
	defer s.Stop()
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.triggerDueTasks(time.Now())
	waitIdle(t, s, spec.ID)
	if len(store.getRuns()) != 0 {
		t.Fatal("task ran outside schedule")
	}
	spec.ScheduleGrid = makeEngineScheduleGrid(true)
	store.addTask(spec)
	if err := s.ReloadTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.triggerDueTasks(time.Now())
	waitIdle(t, s, spec.ID)
	if data, _ := remote.readFile("before.txt"); string(data) != "existing" {
		t.Fatalf("pre-existing file missed: %+v", store.getRuns())
	}
}

func TestScheduledWatchRetriesIncompleteFirstScan(t *testing.T) {
	for _, reason := range []string{"failed", "cancelled"} {
		t.Run(reason, func(t *testing.T) {
			root := t.TempDir()
			writeLocalFile(t, root, "before.txt", "existing")
			store := newMockStateStore()
			spec := TaskSpec{ID: "watch", Mode: ModeUploadOnly, LocalPath: root, Enabled: true, WatchEnabled: true,
				ScheduleEnabled: true, ScheduleGrid: makeEngineScheduleGrid(true)}
			store.addTask(spec)
			remote := &previewTestBackend{mockBackend: newMockBackend(provider.Capabilities{})}
			s := NewScheduler(store, remote, nil, WithTickInterval(time.Hour))
			defer s.Stop()
			if err := s.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			remote.list = func(ctx context.Context) error {
				if reason == "failed" {
					return os.ErrPermission
				}
				s.mu.Lock()
				s.tasks[spec.ID].spec.ScheduleGrid = makeEngineScheduleGrid(false)
				s.mu.Unlock()
				s.triggerDueTasks(time.Now())
				return ctx.Err()
			}
			s.triggerDueTasks(time.Now())
			waitIdle(t, s, spec.ID)
			if runs := store.getRuns(); len(runs) != 1 || runs[0].Status != reason {
				t.Fatalf("unexpected first attempt: %+v", runs)
			}
			remote.list = nil
			s.triggerDueTasks(time.Now())
			waitIdle(t, s, spec.ID)
			if len(store.getRuns()) != 1 {
				t.Fatal("retried during cooldown or outside schedule")
			}
			// Advance the elapsed cooldown without waiting a minute in the test.
			s.mu.Lock()
			tr := s.tasks[spec.ID]
			tr.retryAfter = time.Now().Add(-time.Second)
			tr.lastFullAttemptAt = time.Now().Add(-2 * defaultFailureBackoffBase)
			tr.spec.ScheduleGrid = makeEngineScheduleGrid(true)
			s.mu.Unlock()
			s.triggerDueTasks(time.Now())
			waitIdle(t, s, spec.ID)
			if data, _ := remote.readFile("before.txt"); string(data) != "existing" || len(store.getRuns()) != 2 {
				t.Fatalf("no successful retry without a new watch event: %+v", store.getRuns())
			}
		})
	}
}

func TestMirrorConflictRetainsFirstRunGuards(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "docs", "replacement")
	store := newMockStateStore()
	store.addTask(TaskSpec{ID: "mirror", Mode: ModeMirrorUpload, LocalPath: root, Enabled: true,
		MirrorPending: true, RestorePending: true, IgnoreRules: []string{"*.private"}})
	remote := newMockBackend(provider.Capabilities{})
	remote.seedFile("docs/keep.private", []byte("keep"), time.Now())
	s := NewScheduler(store, remote, nil)
	defer s.Stop()
	runAndWait(t, s, "mirror")
	task, err := store.GetTaskSpec(t.Context(), "mirror")
	if run := store.lastRun(); err != nil || run.Status != RunStatusPartial || !task.MirrorPending || !task.RestorePending {
		t.Fatalf("conflict cleared first-run guards: %+v %v", run, err)
	}
}

func TestMirrorTraversalOnlyDirectories(t *testing.T) {
	opts := DiffOptions{Mode: ModeMirrorUpload, Ignore: NewIgnoreMatcher([]string{"sub/", "!sub/keep.txt", "parent/private/", "!parent/private/keep.txt"})}
	local := map[string]LocalEntry{"sub": {EntryType: EntryDir}}
	remote := map[string]RemoteEntry{"parent": {EntryType: EntryDir}, "parent/private": {EntryType: EntryDir}}
	if diff := ComputeDiff(nil, local, remote, opts); len(diff.Actions) != 0 {
		t.Fatalf("unexpected creation or removal of excluded trees: %+v", diff.Actions)
	}
}

func TestIgnoreMatcherExcludedParent(t *testing.T) {
	for _, rules := range [][]string{{"sub/", "!keep.txt"}, {"!sub/keep.txt", "sub/"}} {
		m := NewIgnoreMatcher(rules)
		if !m.skipScan("sub", true) || !m.Match("sub/keep.txt", false) {
			t.Fatalf("preview must respect excluded parent for %v", rules)
		}
	}
}

func TestUploadOnlyIgnoreDeleteKeepsCloudCopy(t *testing.T) {
	const old = "photo.jpg"
	const renamed = "renamed.jpg"
	baseline := map[string]BaselineEntry{old: baseFile(old, 12, 10, "hash", 12, "rid")}
	local := map[string]LocalEntry{old: locFile(old, 12, 10, "hash", 12)}
	remote := map[string]RemoteEntry{old: remFile(old, 12, 10, "hash", "rid")}
	for _, tc := range []struct {
		name       string
		local      map[string]LocalEntry
		remote     map[string]RemoteEntry
		wantUpload string
	}{
		{"local deletion", nil, remote, ""},
		{"cloud deletion", local, nil, ""},
		{"local rename", map[string]LocalEntry{renamed: locFile(renamed, 12, 10, "hash", 12)}, remote, renamed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := ComputeDiff(baseline, tc.local, tc.remote, DiffOptions{
				Mode: ModeUploadOnly, DeletePolicy: DeleteIgnore, ConflictPolicy: ConflictSkip,
				Caps: ProviderCaps{SupportsServerMove: true},
			})
			if tc.wantUpload == "" {
				if len(result.Actions) != 0 {
					t.Fatalf("unexpected actions: %+v", result.Actions)
				}
			} else if len(result.Actions) != 1 || result.Actions[0].Type != ActionUpload || result.Actions[0].RelPath != tc.wantUpload {
				t.Fatalf("want upload of %q with original retained: %+v", tc.wantUpload, result.Actions)
			}
		})
	}
}
