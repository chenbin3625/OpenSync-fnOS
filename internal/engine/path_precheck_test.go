package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestPrecheckPathsReportsViolationsAndCaseCollisions(t *testing.T) {
	report := PrecheckPaths(provider.DriverOneDrive, "/", []string{
		"ok.txt",
		"bad:name?.txt",
		"dir/bad|name",
		"CON.txt",
		"Report.txt",
		"report.txt",
	})
	if !report.Applicable {
		t.Fatal("Applicable = false, want true")
	}
	if report.Driver != string(provider.DriverOneDrive) || report.DriverName != "OneDrive" {
		t.Fatalf("driver metadata = %+v", report)
	}
	if report.RulesSource == "" {
		t.Fatal("RulesSource must be populated")
	}
	if !report.DriverCaseInsensitive {
		t.Fatal("OneDrive should be marked case-insensitive")
	}
	if report.CheckedPaths != 6 {
		t.Fatalf("CheckedPaths = %d, want 6", report.CheckedPaths)
	}
	if report.IncompatibleCount != 4 {
		t.Fatalf("IncompatibleCount = %d, want 4: %+v", report.IncompatibleCount, report.Items)
	}
	byPath := make(map[string]PathPrecheckIssue, len(report.Items))
	for _, item := range report.Items {
		byPath[item.RelPath] = item
	}
	for _, want := range []string{"bad:name?.txt", "dir/bad|name", "CON.txt", "report.txt"} {
		if _, ok := byPath[want]; !ok {
			t.Fatalf("missing issue for %q: %+v", want, report.Items)
		}
	}
	if _, ok := byPath["Report.txt"]; ok {
		t.Fatal("lexicographically first case variant must be kept")
	}
	if byPath["report.txt"].Kind != "case_collision" {
		t.Fatalf("case collision kind = %q, want case_collision", byPath["report.txt"].Kind)
	}
}

func TestApplyPathPrecheckSkipsUploadsAndPreservesBaseline(t *testing.T) {
	const badPath = "bad:name?.txt"
	baseline := map[string]BaselineEntry{
		badPath: {
			RelPath:         badPath,
			EntryType:       EntryFile,
			Size:            5,
			LocalModTimeNs:  100,
			RemoteID:        "remote-id",
			RemoteModTimeNs: 100,
		},
	}
	// Both sides previously matched; then the remote side "lost" the entry.
	// Without a precheck the bidirectional diff would propagate that as a local
	// deletion. A path that cannot be represented on the driver must instead be
	// preserved on both sides.
	localSnap := map[string]LocalEntry{
		badPath: {
			RelPath:   badPath,
			EntryType: EntryFile,
			Size:      5,
			ModTimeNs: 100,
		},
		"good.txt": {
			RelPath:   "good.txt",
			EntryType: EntryFile,
			Size:      7,
			ModTimeNs: 200,
		},
	}
	remoteSnap := map[string]RemoteEntry{}
	opts := DiffOptions{
		Mode:           ModeBidirectional,
		ConflictPolicy: ConflictLocalWins,
		DeletePolicy:   DeletePropagate,
		Caps:           ProviderCaps{HasFileID: true, CaseInsensitive: true},
		Now:            time.Unix(1000, 0),
	}

	// Establish the failure mode this precheck prevents.
	rawDiff := ComputeDiff(baseline, localSnap, remoteSnap, opts)
	if !hasAction(rawDiff.Actions, ActionDeleteLocal, badPath) {
		t.Fatalf("test setup: expected raw diff to propagate remote deletion, actions = %+v", rawDiff.Actions)
	}

	report := applyPathPrecheck(provider.DriverOneDrive, "/", localSnap)
	if report.IncompatibleCount != 1 {
		t.Fatalf("IncompatibleCount = %d, want 1: %+v", report.IncompatibleCount, report.Items)
	}
	if !localSnap[badPath].Skipped {
		t.Fatal("incompatible local entry was not marked Skipped")
	}

	diff := ComputeDiff(baseline, localSnap, remoteSnap, opts)
	if hasAction(diff.Actions, ActionDeleteLocal, badPath) || hasAction(diff.Actions, ActionTrashLocal, badPath) {
		t.Fatalf("skipped path must not be deleted locally: %+v", diff.Actions)
	}
	if hasAction(diff.Actions, ActionUpload, badPath) {
		t.Fatalf("skipped path must not be uploaded: %+v", diff.Actions)
	}
	for _, p := range diff.BaselineDeletes {
		if p == badPath {
			t.Fatalf("skipped path must not be deleted from baseline: %+v", diff.BaselineDeletes)
		}
	}
	if !hasAction(diff.Actions, ActionUpload, "good.txt") {
		t.Fatalf("valid path should still upload, actions = %+v", diff.Actions)
	}
}

func TestApplyPathPrecheckMarksDescendantsOfInvalidDirectory(t *testing.T) {
	localSnap := map[string]LocalEntry{
		"bad|dir": {
			RelPath:   "bad|dir",
			EntryType: EntryDir,
		},
		"bad|dir/child.txt": {
			RelPath:   "bad|dir/child.txt",
			EntryType: EntryFile,
			Size:      1,
		},
		"keep/child.txt": {
			RelPath:   "keep/child.txt",
			EntryType: EntryFile,
			Size:      1,
		},
	}
	report := applyPathPrecheck(provider.DriverOneDrive, "/", localSnap)
	if report.IncompatibleCount != 2 {
		t.Fatalf("IncompatibleCount = %d, want 2: %+v", report.IncompatibleCount, report.Items)
	}
	if !localSnap["bad|dir"].Skipped || !localSnap["bad|dir/child.txt"].Skipped {
		t.Fatalf("invalid directory subtree not fully skipped: %+v", localSnap)
	}
	if localSnap["keep/child.txt"].Skipped {
		t.Fatal("valid path was incorrectly skipped")
	}
}

func TestPrecheckLocalDirectoryScansNamesOnlyAndHonorsIgnores(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("good.txt", "ok")
	write("bad:name?.txt", "bad")
	write("bad|dir/child.txt", "bad child")
	write(".DS_Store", "ignored")

	report, err := PrecheckLocalDirectory(context.Background(), root, provider.DriverOneDrive, "/", nil, false)
	if err != nil {
		t.Fatalf("PrecheckLocalDirectory: %v", err)
	}
	if report.CheckedPaths != 4 {
		t.Fatalf("CheckedPaths = %d, want 4 (ignored .DS_Store excluded): %+v", report.CheckedPaths, report.Items)
	}
	if report.IncompatibleCount != 3 {
		t.Fatalf("IncompatibleCount = %d, want 3: %+v", report.IncompatibleCount, report.Items)
	}
	for _, item := range report.Items {
		if item.RelPath == ".DS_Store" {
			t.Fatalf("default-ignored path was reported: %+v", report.Items)
		}
	}

	// Download-only tasks never write local names to the remote; the caller
	// must report them as not applicable rather than scanning.
	notApplicable := NewPathPrecheckReport(provider.DriverOneDrive)
	if notApplicable.Applicable || notApplicable.IncompatibleCount != 0 {
		t.Fatalf("download-only report = %+v", notApplicable)
	}
}

func hasAction(actions []Action, actionType ActionType, relPath string) bool {
	for _, action := range actions {
		if action.Type == actionType && action.RelPath == relPath {
			return true
		}
	}
	return false
}

func TestSchedulerPathPrecheckSkipsBadFileAndCompletesRest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	writeLocalFile(t, root, "bad:name?.txt", "bad-content")
	writeLocalFile(t, root, "good.txt", "good-content")

	st := newMockStateStore()
	st.addTask(TaskSpec{
		ID:           "task-precheck",
		RemoteID:     "remote",
		RemoteDriver: string(provider.DriverOneDrive),
		LocalPath:    root,
		RemotePath:   "/",
		Mode:         ModeUploadOnly,
		Enabled:      true,
		Concurrency:  1,
	})
	backend := newMockBackend(provider.DefaultCapabilities(provider.DriverWebDAV))
	sched := NewScheduler(st, backend, nil)
	t.Cleanup(sched.Stop)

	if err := sched.RunNow(ctx, "task-precheck", TriggerManual); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	if err := sched.WaitTaskIdle(ctx, "task-precheck"); err != nil {
		t.Fatalf("WaitTaskIdle: %v", err)
	}

	run := st.lastRun()
	if run.UploadedCnt != 1 {
		t.Fatalf("UploadedCnt = %d, want 1 (only good.txt)", run.UploadedCnt)
	}
	if run.Status != RunStatusPartial {
		t.Fatalf("run status = %q, want partial", run.Status)
	}
	if !strings.Contains(run.ErrorSummary, "跳过 1 个") {
		t.Fatalf("run summary = %q, want precheck skip note", run.ErrorSummary)
	}
	if got := backend.putCount.Load(); got != 1 {
		t.Fatalf("backend Put calls = %d, want 1", got)
	}
	if _, ok := backend.readFile("bad:name?.txt"); ok {
		t.Fatal("incompatible file must not be uploaded")
	}
	if data, ok := backend.readFile("good.txt"); !ok || string(data) != "good-content" {
		t.Fatalf("good.txt upload = %q, ok=%v", string(data), ok)
	}

	st.mu.Lock()
	logs := append([]TransferLogEntry(nil), st.logs...)
	st.mu.Unlock()
	var skipped *TransferLogEntry
	for i := range logs {
		if logs[i].ActionType == "path_precheck" && logs[i].RelPath == "bad:name?.txt" {
			skipped = &logs[i]
		}
	}
	if skipped == nil {
		t.Fatalf("missing path_precheck skip log: %+v", logs)
	}
	if skipped.Status != "skipped" || skipped.ErrorMsg == "" {
		t.Fatalf("skip log = %+v", skipped)
	}
}
