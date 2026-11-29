package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"opensync/internal/mapper"
	"opensync/internal/native"
)

func lockDirIfNonRoot(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		return
	}
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatalf("chmod 000 %s: %v", dir, err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o755)
	})
}

func setupAuthorizedLocalRoot(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", joinPathsEnv(dirs))
	t.Setenv("TRIM_PKGTMP", "")
	roots := native.AuthorizedRoots()
	out := make(map[string]string, len(roots))
	for _, r := range roots {
		out[r.Path] = "/" + native.Local + "/" + r.ID
	}
	for _, d := range dirs {
		clean := filepath.Clean(d)
		if _, ok := out[clean]; !ok {
			t.Fatalf("authorized root not found for %s (got %+v)", clean, out)
		}
	}
	return out
}

func joinPathsEnv(dirs []string) string {
	out := ""
	for i, d := range dirs {
		if i > 0 {
			out += string(os.PathListSeparator)
		}
		out += d
	}
	return out
}

func TestBuildNativeFullSyncSnapshotSkipsExcludedDirDescentAndProtectsDstAncestors(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "src")
	dst := filepath.Join(base, "dst")
	for _, dir := range []string{
		filepath.Join(src, "keep"),
		filepath.Join(src, "private_a"),
		filepath.Join(src, "sub", "private_b"),
		filepath.Join(dst, "parent", "private_a"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		filepath.Join(src, "root.txt"),
		filepath.Join(src, "keep", "ok.txt"),
		filepath.Join(src, "private_a", "secret.txt"),
		filepath.Join(src, "sub", "visible.txt"),
		filepath.Join(src, "sub", "private_b", "secret.txt"),
		filepath.Join(dst, "parent", "private_a", "keep-me.txt"),
	} {
		if err := os.WriteFile(rel, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	lockDirIfNonRoot(t, filepath.Join(src, "private_a"))
	lockDirIfNonRoot(t, filepath.Join(src, "sub", "private_b"))
	lockDirIfNonRoot(t, filepath.Join(dst, "parent", "private_a"))

	virt := setupAuthorizedLocalRoot(t, src, dst)
	job := map[string]interface{}{
		"exclude": "private_a/\nsub/private_b/",
		"method":  1,
	}
	spec := buildJobExcludeMatcher(job)

	srcSnap, exists, err := buildNativeFullSyncSnapshot(context.Background(), native.Config{}, virt[src], job, spec, nil, true, false, time.Now(), nil, nil)
	if err != nil || !exists {
		t.Fatalf("src buildNativeFullSyncSnapshot failed: exists=%v err=%v", exists, err)
	}
	if _, ok := srcSnap.dirs[""]["root.txt"]; !ok {
		t.Fatalf("expected root.txt in srcSnap, got %+v", srcSnap.dirs)
	}
	if _, ok := srcSnap.dirs["keep/"]["ok.txt"]; !ok {
		t.Fatalf("expected keep/ok.txt in srcSnap, got %+v", srcSnap.dirs)
	}
	if _, ok := srcSnap.dirs["sub/"]["visible.txt"]; !ok {
		t.Fatalf("expected sub/visible.txt in srcSnap, got %+v", srcSnap.dirs)
	}
	if _, ok := srcSnap.dirs["private_a/"]; ok {
		t.Fatalf("excluded dir private_a/ should not appear in srcSnap.dirs")
	}
	if _, ok := srcSnap.dirs["sub/private_b/"]; ok {
		t.Fatalf("excluded dir sub/private_b/ should not appear in srcSnap.dirs")
	}

	dstSnap, exists, err := buildNativeFullSyncSnapshot(context.Background(), native.Config{}, virt[dst], job, spec, nil, false, false, time.Now(), nil, nil)
	if err != nil || !exists {
		t.Fatalf("dst buildNativeFullSyncSnapshot failed: exists=%v err=%v", exists, err)
	}
	if _, ok := dstSnap.excluded["parent/private_a/"]; !ok {
		t.Fatalf("expected dstSnap.excluded to preserve excluded dir marker parent/private_a/, got %+v", dstSnap.excluded)
	}
	if _, ok := dstSnap.specExcluded["parent/private_a/"]; !ok {
		t.Fatalf("expected dstSnap.specExcluded to preserve parent/private_a/, got %+v", dstSnap.specExcluded)
	}
	if _, ok := dstSnap.protectedDirs["parent/"]; !ok {
		t.Fatalf("expected dstSnap.protectedDirs to protect ancestor parent/, got %+v", dstSnap.protectedDirs)
	}
}

func TestContinuousScanSyncRootSkipsExcludedLocalDirs(t *testing.T) {
	t.Setenv("OPENSYNC_DATA_DIR", t.TempDir())
	t.Setenv("TRIM_PKGVAR", "")
	defer setupNativeTestDB(t)()
	jobFSWatchers.ResetForTest()
	defer jobFSWatchers.ResetForTest()

	base := t.TempDir()
	src := filepath.Join(base, "src")
	dst := filepath.Join(base, "dst")
	for _, dir := range []string{
		filepath.Join(src, "keep"),
		filepath.Join(src, "private_a"),
		filepath.Join(src, "nested", "private_b"),
		dst,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		filepath.Join(src, "keep", "ok.txt"),
		filepath.Join(src, "private_a", "secret.txt"),
		filepath.Join(src, "nested", "private_b", "secret.txt"),
	} {
		if err := os.WriteFile(rel, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lockDirIfNonRoot(t, filepath.Join(src, "private_a"))
	lockDirIfNonRoot(t, filepath.Join(src, "nested", "private_b"))

	virt := setupAuthorizedLocalRoot(t, src, dst)
	if err := SaveNativeStorage(context.Background(), NativeStorageInput{}); err != nil {
		t.Fatal(err)
	}
	state, err := GetNativeStorageState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := CreateJobClient(map[string]interface{}{
		"alistId": state.EngineID,
		"remark":  "scanSyncRoot excluded local dirs",
		"srcPath": virt[src],
		"dstPath": virt[dst],
		"exclude": "private_a/\nnested/private_b/",
		"method":  1,
		"isCron":  3,
		"enable":  0,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = RemoveJobClient(jobID) }()
	job, err := mapper.GetJobByID(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := mapper.EnsureSyncState(jobID, "fp-excluded-dir-test"); err != nil {
		t.Fatal(err)
	}

	w := &jobWatcher{jobID: jobID}
	if _, err := w.scanSyncRoot(context.Background(), native.Config{}, job, virt[src], true, false); err != nil {
		t.Fatalf("scanSyncRoot failed with excluded local dir: %v", err)
	}
}

func TestScanBisyncTreeSkipsExcludedLocalDirs(t *testing.T) {
	dirA := t.TempDir()
	for _, dir := range []string{
		filepath.Join(dirA, "keep"),
		filepath.Join(dirA, "private_a"),
		filepath.Join(dirA, "nested", "private_b"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		filepath.Join(dirA, "keep", "ok.txt"),
		filepath.Join(dirA, "private_a", "secret.txt"),
		filepath.Join(dirA, "nested", "private_b", "secret.txt"),
	} {
		if err := os.WriteFile(rel, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lockDirIfNonRoot(t, filepath.Join(dirA, "private_a"))
	lockDirIfNonRoot(t, filepath.Join(dirA, "nested", "private_b"))

	virt := setupAuthorizedLocalRoot(t, dirA)
	job := map[string]interface{}{
		"exclude": "private_a/\nnested/private_b/",
		"method":  3,
	}
	spec := buildJobExcludeMatcher(job)

	nodes, excluded, rawCount, err := scanBisyncTree(context.Background(), native.Config{}, virt[dirA], job, spec, nil, false, time.Now(), nil)
	if err != nil {
		t.Fatalf("scanBisyncTree failed: %v", err)
	}
	if _, ok := nodes["keep/ok.txt"]; !ok {
		t.Fatalf("expected keep/ok.txt in bisync nodes, got %+v", nodes)
	}
	if !excluded["private_a"] {
		t.Fatalf("expected private_a in bisync excluded map, got %+v", excluded)
	}
	if !excluded["nested/private_b"] {
		t.Fatalf("expected nested/private_b in bisync excluded map, got %+v", excluded)
	}
	if rawCount != 1 {
		t.Fatalf("expected rawFileCount=1 (only non-excluded file), got %d", rawCount)
	}
}

func TestBuildTrackedDeletePlanSkipsExcludedLocalDirs(t *testing.T) {
	t.Setenv("OPENSYNC_DATA_DIR", t.TempDir())
	t.Setenv("TRIM_PKGVAR", "")
	defer setupNativeTestDB(t)()

	base := t.TempDir()
	src := filepath.Join(base, "src")
	dst := filepath.Join(base, "dst")
	for _, dir := range []string{
		filepath.Join(src, "private_a"),
		filepath.Join(dst, "private_a"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		filepath.Join(src, "keep.txt"),
		filepath.Join(src, "private_a", "secret.txt"),
		filepath.Join(dst, "keep.txt"),
		filepath.Join(dst, "removed.txt"),
		filepath.Join(dst, "private_a", "secret.txt"),
	} {
		if err := os.WriteFile(rel, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lockDirIfNonRoot(t, filepath.Join(src, "private_a"))
	lockDirIfNonRoot(t, filepath.Join(dst, "private_a"))

	virt := setupAuthorizedLocalRoot(t, src, dst)
	jobID := int64(9002)
	normSrc := normalizeDirPath(virt[src])
	normDst := normalizeDirPath(virt[dst])
	nowUnix := time.Now().Unix()
	if err := mapper.UpsertOnewayBaselineEntries(jobID, normSrc, normDst, []mapper.OnewayBaselineEntry{
		{RelPath: "keep.txt", Size: 5, ModTime: nowUnix},
		{RelPath: "removed.txt", Size: 5, ModTime: nowUnix},
		{RelPath: "private_a/secret.txt", Size: 5, ModTime: nowUnix},
	}); err != nil {
		t.Fatal(err)
	}

	job := map[string]interface{}{
		"id":      jobID,
		"srcPath": virt[src],
		"dstPath": virt[dst],
		"exclude": "private_a/",
		"method":  0,
	}
	plan, err := buildTrackedDeletePlanForPair(context.Background(), native.Config{}, job, jobID, normSrc, normDst)
	if err != nil {
		t.Fatalf("buildTrackedDeletePlanForPair failed: %v", err)
	}
	if len(plan.deleteCandidates) != 1 || plan.deleteCandidates[0] != "removed.txt" {
		t.Fatalf("expected deleteCandidates=[removed.txt], got %+v", plan.deleteCandidates)
	}
}

func TestDryRunNativeFullSyncSkipsExcludedLocalDirs(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "src")
	dst := filepath.Join(base, "dst")
	for _, dir := range []string{
		filepath.Join(src, "keep"),
		filepath.Join(src, "private_a"),
		filepath.Join(src, "private_b"),
		dst,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		filepath.Join(src, "keep", "ok.txt"),
		filepath.Join(src, "private_a", "secret.txt"),
		filepath.Join(src, "private_b", "secret.txt"),
	} {
		if err := os.WriteFile(rel, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lockDirIfNonRoot(t, filepath.Join(src, "private_a"))
	lockDirIfNonRoot(t, filepath.Join(src, "private_b"))

	virt := setupAuthorizedLocalRoot(t, src, dst)
	job := map[string]interface{}{
		"srcPath": virt[src],
		"dstPath": virt[dst],
		"exclude": "private_a/\nprivate_b/",
		"method":  1,
	}
	sess := &dryRunSession{
		result: DryRunResult{
			JobID:     9003,
			Status:    "running",
			Method:    1,
			StartedAt: time.Now().Unix(),
		},
	}
	if err := dryRunNativeFullSync(context.Background(), sess, native.Config{}, job); err != nil {
		t.Fatalf("dryRunNativeFullSync failed: %v", err)
	}
	snap := sess.snapshot()
	foundCopy := false
	for _, item := range snap.Items {
		if item.Action == "copy" && item.FileName == "ok.txt" {
			foundCopy = true
		}
		if item.FileName == "secret.txt" {
			t.Fatalf("excluded file secret.txt leaked into dry run items: %+v", snap.Items)
		}
	}
	if !foundCopy {
		t.Fatalf("expected copy item for ok.txt, got %+v", snap.Items)
	}
}

func TestContinuousMirrorSyncSkipsExcludedLocalDirs(t *testing.T) {
	if os.Getenv("OPENSYNC_RCLONE_BIN") == "" {
		t.Skip("set OPENSYNC_RCLONE_BIN for real-rclone continuous integration")
	}
	t.Setenv("OPENSYNC_DATA_DIR", t.TempDir())
	t.Setenv("TRIM_PKGVAR", "")
	defer setupNativeTestDB(t)()
	jobFSWatchers.ResetForTest()
	defer jobFSWatchers.ResetForTest()

	base := t.TempDir()
	src, dst := filepath.Join(base, "source"), filepath.Join(base, "target")
	for _, dir := range []string{
		filepath.Join(src, "keep"),
		filepath.Join(src, "private_a"),
		filepath.Join(src, "private_b"),
		dst,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		filepath.Join(src, "root.txt"),
		filepath.Join(src, "keep", "ok.txt"),
		filepath.Join(src, "private_a", "secret.txt"),
		filepath.Join(src, "private_b", "secret.txt"),
	} {
		if err := os.WriteFile(rel, []byte("payload"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lockDirIfNonRoot(t, filepath.Join(src, "private_a"))
	lockDirIfNonRoot(t, filepath.Join(src, "private_b"))

	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", src+":"+dst)
	t.Setenv("TRIM_PKGTMP", "")
	if err := SaveNativeStorage(context.Background(), NativeStorageInput{}); err != nil {
		t.Fatal(err)
	}
	state, err := GetNativeStorageState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	roots, err := GetChildPath(context.Background(), state.EngineID, "/"+native.Local)
	if err != nil {
		t.Fatal(err)
	}
	virtual := func(name string) string {
		for _, r := range roots {
			if filepath.Base(r["name"]) == name {
				return r["path"]
			}
		}
		t.Fatalf("root %s not found", name)
		return ""
	}

	job := map[string]interface{}{
		"alistId":    state.EngineID,
		"remark":     "continuous excluded local dirs",
		"srcPath":    virtual("source"),
		"dstPath":    virtual("target"),
		"exclude":    "private_a/\nprivate_b/",
		"method":     1,
		"isCron":     3,
		"enable":     1,
		"extraFlags": `{"watchDebounceSec":2,"syncPollIntervalSec":10,"syncAuditIntervalMin":60}`,
	}
	jobID, err := CreateJobClient(job)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = RemoveJobClient(jobID) }()

	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		s, sErr := mapper.GetSyncState(jobID)
		if sErr == nil && s.Error != "" {
			t.Fatalf("continuous sync recorded error: %+v", s)
		}
		b1, e1 := os.ReadFile(filepath.Join(dst, "root.txt"))
		b2, e2 := os.ReadFile(filepath.Join(dst, "keep", "ok.txt"))
		if e1 == nil && string(b1) == "payload" && e2 == nil && string(b2) == "payload" && sErr == nil && !s.Pending && s.LastSuccess > 0 {
			for _, forbidden := range []string{"private_a", "private_b"} {
				if _, statErr := os.Stat(filepath.Join(dst, forbidden)); !os.IsNotExist(statErr) {
					t.Fatalf("excluded dir %s should not be copied to dst (statErr=%v)", forbidden, statErr)
				}
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	s, _ := mapper.GetSyncState(jobID)
	t.Fatalf("continuous mirror sync timed out: %+v", s)
}
