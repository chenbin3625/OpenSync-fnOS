//go:build unix

package engine

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// TestNoChmodCallsInEngine statically verifies that no non-test Go file in
// internal/engine calls Chmod (os.Chmod, root.Chmod, file.Chmod, etc.).
// On fnOS TrimACL, chmod() invokes kernel trim_acl_chmod() and writes
// <exclude inheritance permissions>, severing folder inheritance.
func TestNoChmodCallsInEngine(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				if fn.Sel != nil && fn.Sel.Name == "Chmod" {
					pos := fset.Position(fn.Sel.Pos())
					t.Errorf("forbidden Chmod call at %s:%d (triggers fnOS trim_acl_chmod)", pos.Filename, pos.Line)
				}
			case *ast.Ident:
				if fn.Name == "Chmod" {
					pos := fset.Position(fn.Pos())
					t.Errorf("forbidden Chmod call at %s:%d (triggers fnOS trim_acl_chmod)", pos.Filename, pos.Line)
				}
			}
			return true
		})
	}
	if checked == 0 {
		t.Fatalf("expected non-test .go files in internal/engine")
	}
}

func TestFormatPermissionDeniedSummary(t *testing.T) {
	if got := formatPermissionDeniedSummary(LocalScanReport{}); got != "" {
		t.Fatalf("empty report summary = %q, want empty", got)
	}

	got := formatPermissionDeniedSummary(LocalScanReport{
		PermissionDeniedCount: 5,
		PermissionDeniedPaths: []string{"a/dir", "b/file.txt", "c/secret", "d/extra"},
	})
	for _, want := range []string{
		"跳过 5 个无访问权限的本地路径",
		"a/dir、b/file.txt、c/secret 等",
		"<exclude inheritance permissions>",
		"sudo /usr/trim/bin/trimacl -b",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary %q missing %q", got, want)
		}
	}
	if strings.Contains(got, "d/extra") {
		t.Fatalf("summary %q should cap sample paths to 3", got)
	}
}

// TestPermissionDeniedScanAndSyncRealKernelEACCES exercises real Linux kernel
// EACCES errors during ScanLocalWithReport, populateCrossSideLocalHashes,
// full Scheduler sync runs, and Executor local actions.
//
// When go test runs as root (euid == 0), chmod 0000 does not block reads; in
// that case this test re-execs the compiled test binary as uid/gid 65534
// (nobody) inside a temporary directory under /tmp so real EACCES is verified.
func TestPermissionDeniedScanAndSyncRealKernelEACCES(t *testing.T) {
	if os.Geteuid() == 0 && os.Getenv("OPENSYNC_TEST_UNPRIV_HELPER") == "" {
		runTestAsUnprivilegedUser(t, "TestPermissionDeniedScanAndSyncRealKernelEACCES")
		return
	}
	if os.Geteuid() == 0 {
		t.Fatalf("unprivileged helper still running as root (euid=0)")
	}

	t.Run("ScanLocalWithReport_PreservesBaselineAndSkipsUnreadable", func(t *testing.T) {
		ctx := context.Background()
		localRoot := t.TempDir()

		writeLocalFile(t, localRoot, "good.txt", "readable content")
		writeLocalFile(t, localRoot, "blocked_dir/nested.txt", "nested secret")
		writeLocalFile(t, localRoot, "blocked_dir/sub/deep.txt", "deep secret")
		writeLocalFile(t, localRoot, "blocked_file.txt", "same-len-file")

		initialEntries, initReport, err := ScanLocalWithReport(ctx, localRoot, nil, nil, provider.HashMD5)
		if err != nil {
			t.Fatalf("initial ScanLocalWithReport: %v", err)
		}
		if initReport.PermissionDeniedCount != 0 {
			t.Fatalf("initial PermissionDeniedCount = %d, want 0", initReport.PermissionDeniedCount)
		}

		baseline := make(map[string]BaselineEntry, len(initialEntries))
		for k, e := range initialEntries {
			baseline[k] = BaselineEntry{
				RelPath:        e.RelPath,
				EntryType:      e.EntryType,
				Size:           e.Size,
				LocalModTimeNs: e.ModTimeNs,
				LocalDev:       e.Dev,
				LocalIno:       e.Ino,
				LocalHashAlgo:  string(provider.HashMD5),
				LocalHash:      "deadbeef",
			}
		}

		// Drift blocked_file.txt mtime relative to baseline so Level 1 lazy hash
		// tries to open it and receives kernel EACCES.
		blockedFile := filepath.Join(localRoot, "blocked_file.txt")
		drifted := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
		if err := os.Chtimes(blockedFile, drifted, drifted); err != nil {
			t.Fatalf("chtimes blocked_file.txt: %v", err)
		}
		if err := os.Chmod(blockedFile, 0o000); err != nil {
			t.Fatalf("chmod blocked_file.txt: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(blockedFile, 0o644) })

		blockedDir := filepath.Join(localRoot, "blocked_dir")
		if err := os.Chmod(blockedDir, 0o000); err != nil {
			t.Fatalf("chmod blocked_dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(blockedDir, 0o755) })

		entries, report, err := ScanLocalWithReport(ctx, localRoot, nil, baseline, provider.HashMD5)
		if err != nil {
			t.Fatalf("ScanLocalWithReport should not abort on single-entry EACCES, got: %v", err)
		}
		if report.PermissionDeniedCount != 2 {
			t.Fatalf("PermissionDeniedCount = %d, want 2 (paths=%v)", report.PermissionDeniedCount, report.PermissionDeniedPaths)
		}
		for _, wantPath := range []string{"blocked_dir", "blocked_file.txt"} {
			if !slices.Contains(report.PermissionDeniedPaths, wantPath) {
				t.Fatalf("PermissionDeniedPaths = %v, missing %q", report.PermissionDeniedPaths, wantPath)
			}
		}

		good, ok := entries["good.txt"]
		if !ok || good.Skipped {
			t.Fatalf("good.txt entry = %+v (ok=%v), want present and not skipped", good, ok)
		}
		for _, protectedPath := range []string{
			"blocked_dir",
			"blocked_dir/nested.txt",
			"blocked_dir/sub",
			"blocked_dir/sub/deep.txt",
			"blocked_file.txt",
		} {
			e, ok := entries[protectedPath]
			if !ok {
				t.Fatalf("expected protected baseline entry %q to be preserved in scan snapshot", protectedPath)
			}
			if !e.Skipped {
				t.Fatalf("expected protected entry %q to have Skipped=true, got %+v", protectedPath, e)
			}
			base := baseline[protectedPath]
			if e.EntryType != base.EntryType || e.Size != base.Size || e.ModTimeNs != base.LocalModTimeNs {
				t.Fatalf("protected entry %q metadata mismatch: got %+v, baseline %+v", protectedPath, e, base)
			}
		}
	})

	for _, mode := range []SyncMode{ModeBidirectional, ModeUploadOnly} {
		t.Run("FullSync_"+string(mode)+"_DeletePropagate_ZeroRemoteDeletes", func(t *testing.T) {
			localRoot := t.TempDir()
			writeLocalFile(t, localRoot, "keep_ok.txt", "always readable")
			writeLocalFile(t, localRoot, "blocked_dir/nested.txt", "nested important data")
			writeLocalFile(t, localRoot, "blocked_file.txt", "protected regular file")

			store := newMockStateStore()
			backend := newMockBackend(provider.Capabilities{
				PreferredHash:      provider.HashMD5,
				DefaultConcurrency: 2,
				SupportsSetModTime: true,
			})
			taskID := "task-perm-" + string(mode)
			store.addTask(TaskSpec{
				ID:                  taskID,
				RemoteID:            "rem-1",
				LocalPath:           localRoot,
				RemotePath:          "/sync",
				Mode:                mode,
				ConflictPolicy:      ConflictLocalWins,
				DeletePolicy:        DeletePropagate,
				Concurrency:         2,
				MassDeleteThreshold: 0.9,
				Enabled:             true,
			})

			sched := NewScheduler(store, backend, nil)
			defer sched.Stop()

			// Run 1: Clean initial sync populates baseline and remote.
			runAndWait(t, sched, taskID)
			if got := store.lastRun().Status; got != RunStatusSuccess {
				t.Fatalf("initial run status = %q, want success (err=%q)", got, store.lastRun().ErrorSummary)
			}

			// Now simulate fnOS TrimACL blocking a subdir and regular files:
			// 1) blocked_dir becomes unreadable (contains baseline nested.txt)
			// 2) blocked_file.txt has drifted mtime + unreadable (Level 1 lazy hash EACCES)
			// 3) cross_blocked.txt exists on both local & remote with same size (cross-side hash EACCES)
			// 4) new_readable.txt is a brand new readable local file that must still upload.
			writeLocalFile(t, localRoot, "new_readable.txt", "fresh readable file")
			writeLocalFile(t, localRoot, "cross_blocked.txt", "cross-size-123")
			backend.seedFile("cross_blocked.txt", []byte("cross-size-999"), time.Now().UTC())

			blockedFile := filepath.Join(localRoot, "blocked_file.txt")
			drifted := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
			if err := os.Chtimes(blockedFile, drifted, drifted); err != nil {
				t.Fatalf("chtimes blocked_file.txt: %v", err)
			}
			if err := os.Chmod(blockedFile, 0o000); err != nil {
				t.Fatalf("chmod blocked_file.txt: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(blockedFile, 0o644) })

			crossBlocked := filepath.Join(localRoot, "cross_blocked.txt")
			if err := os.Chmod(crossBlocked, 0o000); err != nil {
				t.Fatalf("chmod cross_blocked.txt: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(crossBlocked, 0o644) })

			blockedDir := filepath.Join(localRoot, "blocked_dir")
			if err := os.Chmod(blockedDir, 0o000); err != nil {
				t.Fatalf("chmod blocked_dir: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(blockedDir, 0o755) })

			// Run 2: Full sync with DeletePropagate must upload new_readable.txt,
			// emit ZERO remote deletions, and finish with RunStatusPartial + TrimACL hint.
			runAndWait(t, sched, taskID)
			run := store.lastRun()
			if run.Status != RunStatusPartial {
				t.Fatalf("run status = %q, want partial (err=%q)", run.Status, run.ErrorSummary)
			}
			if run.DeletedCnt != 0 {
				t.Fatalf("DeletedCnt = %d, want 0 (must never delete permission-denied paths)", run.DeletedCnt)
			}
			if gotData, ok := backend.readFile("new_readable.txt"); !ok || string(gotData) != "fresh readable file" {
				t.Fatalf("new_readable.txt was not synced: ok=%v data=%q", ok, string(gotData))
			}
			for _, mustSurvive := range []string{
				"keep_ok.txt",
				"blocked_dir/nested.txt",
				"blocked_file.txt",
				"cross_blocked.txt",
			} {
				if _, ok := backend.readFile(mustSurvive); !ok {
					t.Fatalf("remote file %q was accidentally deleted!", mustSurvive)
				}
			}
			for _, wantHint := range []string{
				"跳过 3 个无访问权限的本地路径",
				"<exclude inheritance permissions>",
				"sudo /usr/trim/bin/trimacl -b",
			} {
				if !strings.Contains(run.ErrorSummary, wantHint) {
					t.Fatalf("ErrorSummary %q missing %q", run.ErrorSummary, wantHint)
				}
			}
		})
	}

	t.Run("FullSync_NoReadableChangesStillPartial", func(t *testing.T) {
		localRoot := t.TempDir()
		writeLocalFile(t, localRoot, "keep_ok.txt", "steady")
		writeLocalFile(t, localRoot, "blocked_dir/nested.txt", "nested")

		store := newMockStateStore()
		backend := newMockBackend(provider.Capabilities{
			PreferredHash:      provider.HashMD5,
			DefaultConcurrency: 1,
		})
		store.addTask(TaskSpec{
			ID:                  "task-perm-no-changes",
			RemoteID:            "rem-1",
			LocalPath:           localRoot,
			RemotePath:          "/sync",
			Mode:                ModeBidirectional,
			ConflictPolicy:      ConflictLocalWins,
			DeletePolicy:        DeletePropagate,
			Concurrency:         1,
			MassDeleteThreshold: 0.9,
			Enabled:             true,
		})
		sched := NewScheduler(store, backend, nil)
		defer sched.Stop()

		runAndWait(t, sched, "task-perm-no-changes")
		if got := store.lastRun().Status; got != RunStatusSuccess {
			t.Fatalf("initial run status = %q, want success", got)
		}

		blockedDir := filepath.Join(localRoot, "blocked_dir")
		if err := os.Chmod(blockedDir, 0o000); err != nil {
			t.Fatalf("chmod blocked_dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(blockedDir, 0o755) })

		runAndWait(t, sched, "task-perm-no-changes")
		run := store.lastRun()
		if run.Status != RunStatusPartial {
			t.Fatalf("run status = %q, want partial even with 0 transfers (err=%q)", run.Status, run.ErrorSummary)
		}
		if !strings.Contains(run.ErrorSummary, "blocked_dir") || !strings.Contains(run.ErrorSummary, "sudo /usr/trim/bin/trimacl -b") {
			t.Fatalf("ErrorSummary = %q, want blocked_dir + TrimACL hint", run.ErrorSummary)
		}
		if _, ok := backend.readFile("blocked_dir/nested.txt"); !ok {
			t.Fatalf("remote blocked_dir/nested.txt was accidentally deleted")
		}
	})

	t.Run("ExecutorPermissionHintsPreserveErrPermission", func(t *testing.T) {
		ctx := context.Background()
		localRoot := t.TempDir()

		// 1) execUpload on an unreadable file (0000).
		unreadable := filepath.Join(localRoot, "upload_denied.txt")
		if err := os.WriteFile(unreadable, []byte("secret"), 0o644); err != nil {
			t.Fatalf("write upload_denied.txt: %v", err)
		}
		if err := os.Chmod(unreadable, 0o000); err != nil {
			t.Fatalf("chmod upload_denied.txt: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o644) })

		// 2) Read-only parent directory (0555) blocks execMkdirLocal and execDownload.
		roDir := filepath.Join(localRoot, "ro_dir")
		if err := os.Mkdir(roDir, 0o755); err != nil {
			t.Fatalf("mkdir ro_dir: %v", err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatalf("chmod ro_dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

		store := newMockStateStore()
		backend := newMockBackend(provider.Capabilities{
			PreferredHash:      provider.HashMD5,
			DefaultConcurrency: 1,
		})
		backend.seedFile("ro_dir/dl.txt", []byte("remote data"), time.Now().UTC())

		exec := NewExecutor(store, nil, nil, NewProgressTracker(nil, time.Second), nil, nil)
		task := TaskSpec{
			ID:        "task-exec-perm",
			RemoteID:  "rem-1",
			LocalPath: localRoot,
			Mode:      ModeBidirectional,
		}

		assertPermHintErr := func(t *testing.T, label string, err error) {
			t.Helper()
			if err == nil {
				t.Fatalf("%s: expected permission error, got nil", label)
			}
			if !errors.Is(err, os.ErrPermission) {
				t.Fatalf("%s: errors.Is(err, os.ErrPermission) = false for %v", label, err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "<exclude inheritance permissions>") || !strings.Contains(msg, "sudo /usr/trim/bin/trimacl -b") {
				t.Fatalf("%s: error %q missing TrimACL remediation hint", label, msg)
			}
		}

		// Upload EACCES
		runUp := RunRecord{ID: "run-up", TaskID: task.ID}
		_, errUp := exec.Execute(ctx, task, &runUp, backend, DiffResult{
			Actions: []Action{{Phase: PhaseTransfer, Type: ActionUpload, RelPath: "upload_denied.txt", EntryType: EntryFile}},
		}, nil, nil, nil)
		assertPermHintErr(t, "execUpload", errUp)

		// MkdirLocal EACCES
		runMkdir := RunRecord{ID: "run-mkdir", TaskID: task.ID}
		_, errMkdir := exec.Execute(ctx, task, &runMkdir, backend, DiffResult{
			Actions: []Action{{Phase: PhaseMkdir, Type: ActionMkdirLocal, RelPath: "ro_dir/new_sub", EntryType: EntryDir}},
		}, nil, nil, nil)
		assertPermHintErr(t, "execMkdirLocal", errMkdir)

		// Download EACCES
		runDl := RunRecord{ID: "run-dl", TaskID: task.ID}
		_, errDl := exec.Execute(ctx, task, &runDl, backend, DiffResult{
			Actions: []Action{{Phase: PhaseTransfer, Type: ActionDownload, RelPath: "ro_dir/dl.txt", EntryType: EntryFile}},
		}, nil, map[string]RemoteEntry{
			"ro_dir/dl.txt": {RelPath: "ro_dir/dl.txt", EntryType: EntryFile, Size: 11},
		}, nil)
		assertPermHintErr(t, "execDownload", errDl)
	})
}

func runTestAsUnprivilegedUser(t *testing.T, testName string) {
	t.Helper()
	const (
		nobodyUID = 65534
		nobodyGID = 65534
	)

	baseDir, err := os.MkdirTemp("", "opensync-unpriv-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() {
		// Restore directory/file modes as root so RemoveAll never fails.
		_ = filepath.WalkDir(baseDir, func(p string, d os.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
		_ = os.RemoveAll(baseDir)
	})
	if err := os.Chmod(baseDir, 0o755); err != nil {
		t.Fatalf("chmod baseDir: %v", err)
	}
	if err := os.Chown(baseDir, nobodyUID, nobodyGID); err != nil {
		t.Fatalf("chown baseDir: %v", err)
	}

	// Copy the test binary into baseDir so nobody can execute it even when
	// go test placed the original binary under a 0700 root-owned build dir.
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	childExe := filepath.Join(baseDir, "engine.test")
	src, err := os.Open(selfExe)
	if err != nil {
		t.Fatalf("open self exe: %v", err)
	}
	dst, err := os.OpenFile(childExe, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		_ = src.Close()
		t.Fatalf("create child exe: %v", err)
	}
	_, copyErr := io.Copy(dst, src)
	closeSrcErr := src.Close()
	closeDstErr := dst.Close()
	if copyErr != nil || closeSrcErr != nil || closeDstErr != nil {
		t.Fatalf("copy test binary: copy=%v src=%v dst=%v", copyErr, closeSrcErr, closeDstErr)
	}
	if err := os.Chown(childExe, nobodyUID, nobodyGID); err != nil {
		t.Fatalf("chown childExe: %v", err)
	}

	workTmp := filepath.Join(baseDir, "tmp")
	if err := os.Mkdir(workTmp, 0o755); err != nil {
		t.Fatalf("mkdir workTmp: %v", err)
	}
	if err := os.Chown(workTmp, nobodyUID, nobodyGID); err != nil {
		t.Fatalf("chown workTmp: %v", err)
	}

	cmd := exec.Command(childExe, "-test.v", "-test.run=^"+testName+"$")
	cmd.Dir = baseDir
	cmd.Env = append(os.Environ(),
		"OPENSYNC_TEST_UNPRIV_HELPER=1",
		"TMPDIR="+workTmp,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{
			Uid: nobodyUID,
			Gid: nobodyGID,
		},
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("unprivileged test subprocess failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "--- PASS: "+testName) {
		t.Fatalf("expected unprivileged subprocess to PASS %s, output:\n%s", testName, string(out))
	}
}

// TestInheritParentOwnerAsRoot verifies that when OpenSync runs as root
// (fnOS Scheme 3), newly created directories, downloaded files, trash dirs,
// and conflict copies inherit their parent directory's UID/GID without calling Chmod.
func TestInheritParentOwnerAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root (euid == 0) to verify Lchown ownership inheritance")
	}

	const (
		userUID  uint32 = 1000
		userGID  uint32 = 1001
		otherUID uint32 = 2000
		otherGID uint32 = 2002
	)

	localRoot := t.TempDir()
	if err := os.Chown(localRoot, int(userUID), int(userGID)); err != nil {
		t.Fatalf("chown localRoot: %v", err)
	}

	// Create a nested subfolder owned by a second user to verify per-parent inheritance.
	otherSub := filepath.Join(localRoot, "other_user")
	if err := os.Mkdir(otherSub, 0o755); err != nil {
		t.Fatalf("mkdir other_user: %v", err)
	}
	if err := os.Chown(otherSub, int(otherUID), int(otherGID)); err != nil {
		t.Fatalf("chown other_user: %v", err)
	}

	// Pre-create local files for trash and conflict_keep_both.
	writeLocalFile(t, localRoot, "to_trash.txt", "trash me")
	if err := os.Chown(filepath.Join(localRoot, "to_trash.txt"), int(userUID), int(userGID)); err != nil {
		t.Fatalf("chown to_trash.txt: %v", err)
	}
	writeLocalFile(t, localRoot, "conflict.txt", "local version")
	if err := os.Chown(filepath.Join(localRoot, "conflict.txt"), int(userUID), int(userGID)); err != nil {
		t.Fatalf("chown conflict.txt: %v", err)
	}

	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 1,
	})
	now := time.Now().UTC().Truncate(time.Second)
	backend.seedFile("dl/nested/hello.txt", []byte("downloaded from remote"), now)
	backend.seedFile("other_user/deep/item.txt", []byte("other user file"), now)
	backend.seedFile("conflict.txt", []byte("remote version"), now)

	exec := NewExecutor(store, nil, nil, NewProgressTracker(nil, time.Second), nil, nil)
	task := TaskSpec{
		ID:        "task-chown",
		RemoteID:  "rem-1",
		LocalPath: localRoot,
		Mode:      ModeBidirectional,
	}
	run := RunRecord{ID: "run-chown", TaskID: task.ID}

	remoteSnap := map[string]RemoteEntry{
		"dl/nested/hello.txt":      {RelPath: "dl/nested/hello.txt", EntryType: EntryFile, Size: int64(len("downloaded from remote")), ModTimeNs: now.UnixNano()},
		"other_user/deep/item.txt": {RelPath: "other_user/deep/item.txt", EntryType: EntryFile, Size: int64(len("other user file")), ModTimeNs: now.UnixNano()},
		"conflict.txt":             {RelPath: "conflict.txt", EntryType: EntryFile, Size: int64(len("remote version")), ModTimeNs: now.UnixNano()},
	}
	diff := DiffResult{
		Actions: []Action{
			{Phase: PhaseMkdir, Type: ActionMkdirLocal, RelPath: "mk/sub/leaf", EntryType: EntryDir},
			{Phase: PhaseTransfer, Type: ActionDownload, RelPath: "dl/nested/hello.txt", EntryType: EntryFile},
			{Phase: PhaseTransfer, Type: ActionDownload, RelPath: "other_user/deep/item.txt", EntryType: EntryFile},
			{
				Phase:               PhaseTransfer,
				Type:                ActionConflictKeepBoth,
				RelPath:             "conflict.txt",
				TargetPath:          "conflict_copy_dir/conflict.conflict.txt",
				EntryType:           EntryFile,
				LocalSideEntryType:  EntryFile,
				RemoteSideEntryType: EntryFile,
			},
			{Phase: PhaseDeleteFile, Type: ActionTrashLocal, RelPath: "to_trash.txt", EntryType: EntryFile},
		},
	}

	if _, err := exec.Execute(context.Background(), task, &run, backend, diff, nil, remoteSnap, nil); err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	assertOwner := func(rel string, wantUID, wantGID uint32) {
		t.Helper()
		fi, err := os.Lstat(filepath.Join(localRoot, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("lstat %q: %v", rel, err)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatalf("lstat %q: unexpected sys type", rel)
		}
		if st.Uid != wantUID || st.Gid != wantGID {
			t.Fatalf("owner of %q = %d:%d, want %d:%d", rel, st.Uid, st.Gid, wantUID, wantGID)
		}
	}

	for _, rel := range []string{
		"mk",
		"mk/sub",
		"mk/sub/leaf",
		"dl",
		"dl/nested",
		"dl/nested/hello.txt",
		"conflict_copy_dir",
		"conflict.txt",
		TrashDir,
	} {
		assertOwner(rel, userUID, userGID)
	}
	for _, rel := range []string{
		"other_user/deep",
		"other_user/deep/item.txt",
	} {
		assertOwner(rel, otherUID, otherGID)
	}
}
