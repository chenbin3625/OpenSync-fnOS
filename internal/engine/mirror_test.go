package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func (s *mockStateStore) ClearTaskMirrorPending(_ context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	spec := s.tasks[taskID]
	spec.MirrorPending = false
	s.tasks[taskID] = spec
	return nil
}

func approveMirrorPlan(t *testing.T, scheduler *Scheduler, taskID, planID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := scheduler.ApproveCircuit(ctx, taskID, planID); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.WaitTaskIdle(ctx, taskID); err != nil {
		t.Fatal(err)
	}
}

func TestMirrorUploadConvergesAndRevalidatesApproval(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	backend := &cCapacityBackend{mockBackend: newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, SupportsSetModTime: true}), free: 1024}
	const taskID = "mirror-upload"
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: localRoot, RemotePath: "/copy", Mode: ModeMirrorUpload,
		IgnoreRules: []string{"*.tmp", "ignored/"}, MaxFileSizeBytes: 20, MirrorPending: true, Enabled: true,
	})
	defer func() {
		data, err := os.ReadFile(filepath.Join(localRoot, "change"))
		if err != nil || string(data) != "new" {
			t.Errorf("local source changed: %q, %v", data, err)
		}
	}()

	now := time.Now().Truncate(time.Second)
	changed := writeLocalFile(t, localRoot, "change", "new")
	if err := os.Chtimes(changed, now, now); err != nil {
		t.Fatal(err)
	}
	writeLocalFile(t, localRoot, "was-file/child", "child")
	writeLocalFile(t, localRoot, "was-dir", "single file")
	writeLocalFile(t, localRoot, "ignored/item", "ignore")
	if err := os.Symlink("change", filepath.Join(localRoot, "symlink")); err != nil {
		t.Fatal(err)
	}
	for rel, content := range map[string]string{
		"change": "old", "was-dir/stale": "remove", "was-file": "remove", "extra/file": "remove",
		"kept/old": "remove", "kept/stay.tmp": "keep", "kept/oversize": "01234567890123456789012345",
		"ignored": "keep", "symlink": "keep",
	} {
		backend.seedFile(rel, []byte(content), now)
	}
	scheduler := NewScheduler(store, backend, &mockEventSink{})
	defer scheduler.Stop()

	runAndWait(t, scheduler, taskID)
	firstID, preview := scheduler.DeletePlanPreview(taskID)
	if firstID == "" || preview == nil || preview.AddedFiles != 2 || preview.OverwrittenFiles != 1 ||
		preview.DeletedFiles != 4 || preview.DeletedDirs != 2 || len(preview.Deletions) != 6 {
		t.Fatalf("first mirror plan = %#v, run = %+v", preview, store.lastRun())
	}
	if data, _ := backend.readFile("change"); string(data) != "old" {
		t.Fatalf("overwrote before approval: %q", data)
	}
	backend.seedFile("extra/file", []byte("modified"), now)
	approveMirrorPlan(t, scheduler, taskID, firstID)
	secondID, _ := scheduler.DeletePlanPreview(taskID)
	if secondID == "" || secondID == firstID || store.lastRun().Status != RunStatusCircuitOpen {
		t.Fatalf("changed plan was not confirmed again: %q, %+v", secondID, store.lastRun())
	}
	if data, _ := backend.readFile("extra/file"); string(data) != "modified" {
		t.Fatalf("deleted despite changed plan: %q", data)
	}

	approveMirrorPlan(t, scheduler, taskID, secondID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 3 || run.DeletedCnt != 6 {
		t.Fatalf("mirror run = %+v", run)
	}
	expected := []string{"change", "ignored", "kept", "kept/oversize", "kept/stay.tmp", "symlink", "was-dir", "was-file", "was-file/child"}
	if actual := backend.listPaths(); !slices.Equal(actual, expected) {
		t.Fatalf("remote paths = %v, want %v", actual, expected)
	}

	backend.seedFile("change", []byte("bad"), now)
	backend.seedFile("foreign", []byte("extra"), now)
	backend.deleteDirect("was-file/child")
	if err := os.Rename(filepath.Join(localRoot, "was-dir"), filepath.Join(localRoot, "renamed")); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 3 || run.DeletedCnt != 2 {
		t.Fatalf("follow-up mirror run = %+v", run)
	}
	for rel, want := range map[string]string{"change": "new", "renamed": "single file", "was-file/child": "child"} {
		if data, _ := backend.readFile(rel); string(data) != want {
			t.Errorf("remote %s = %q, want %q", rel, data, want)
		}
	}
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 0 || run.DeletedCnt != 0 {
		t.Fatalf("idempotent mirror run = %+v", run)
	}
}

func TestMirrorApprovalRevalidatesHashlessTargets(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "overwrite", "local replacement")
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{HasFileID: true})
	const taskID = "mirror-hashless"
	store.addTask(TaskSpec{ID: taskID, LocalPath: localRoot, Mode: ModeMirrorUpload, MirrorPending: true, Enabled: true})
	now := time.Now().Truncate(time.Second)
	backend.seedFile("extra", []byte("old"), now)
	backend.seedFile("overwrite", []byte("old"), now)
	backend.mu.Lock()
	backend.nodes["extra"].etag = ""
	backend.nodes["overwrite"].etag = `W/"weak"`
	backend.mu.Unlock()
	scheduler := NewScheduler(store, backend, &mockEventSink{})
	defer scheduler.Stop()

	runAndWait(t, scheduler, taskID)
	planID, preview := scheduler.DeletePlanPreview(taskID)
	if planID == "" || preview == nil || preview.DeletedFiles != 1 || preview.OverwrittenFiles != 1 {
		t.Fatalf("initial mirror plan = %q, %#v, run = %+v", planID, preview, store.lastRun())
	}
	for _, rel := range []string{"extra", "overwrite"} {
		backend.mu.Lock()
		backend.nodes[rel].data = []byte("new")
		backend.mu.Unlock()
		approveMirrorPlan(t, scheduler, taskID, planID)
		nextID, _ := scheduler.DeletePlanPreview(taskID)
		if nextID == "" || nextID == planID || store.lastRun().Status != RunStatusCircuitOpen {
			t.Fatalf("content change at %q did not invalidate approval: %q, %+v", rel, nextID, store.lastRun())
		}
		if data, _ := backend.readFile(rel); string(data) != "new" {
			t.Fatalf("changed target %q was modified: %q", rel, data)
		}
		planID = nextID
	}

	approveMirrorPlan(t, scheduler, taskID, planID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 1 || run.DeletedCnt != 1 {
		t.Fatalf("approved mirror run = %+v", run)
	}
	if data, _ := backend.readFile("overwrite"); string(data) != "local replacement" {
		t.Fatalf("final overwrite = %q", data)
	}
	if _, exists := backend.readFile("extra"); exists {
		t.Fatal("extra file remained after approval")
	}
}

func TestMirrorDownloadComparesHashlessContentAndConfirmsEmptySource(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{HasFileID: true})
	const taskID = "mirror-download"
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: localRoot, RemotePath: "/source", Mode: ModeMirrorDownload,
		DeletePolicy: DeleteTrashLocal, IgnoreRules: []string{"*.tmp"}, MirrorPending: true, Enabled: true,
	})
	now := time.Now().Truncate(time.Second)
	backend.seedFile("existing", []byte("new"), now)
	backend.seedFile("file-to-dir/child", []byte("data"), now)
	backend.seedFile("dir-to-file", []byte("data"), now)
	writeLocalFile(t, localRoot, "foreign", "destination-only file")
	writeLocalFile(t, localRoot, "kept/stay.tmp", "excluded")
	writeLocalFile(t, localRoot, "file-to-dir", "old")
	writeLocalFile(t, localRoot, "dir-to-file/old", "old")
	existing := writeLocalFile(t, localRoot, "existing", "old")
	if err := os.Chtimes(existing, now, now); err != nil {
		t.Fatal(err)
	}
	scheduler := NewScheduler(store, backend, &mockEventSink{})
	defer scheduler.Stop()

	runAndWait(t, scheduler, taskID)
	planID, preview := scheduler.DeletePlanPreview(taskID)
	if planID == "" || preview == nil || preview.AddedFiles != 2 || preview.OverwrittenFiles != 1 || preview.DeletedFiles != 3 || preview.DeletedDirs != 1 {
		t.Fatalf("download plan = %#v, run = %+v", preview, store.lastRun())
	}
	approveMirrorPlan(t, scheduler, taskID, planID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DownloadedCnt != 3 || run.DeletedCnt != 4 {
		t.Fatalf("mirror run = %+v", run)
	}
	for rel, want := range map[string]string{"existing": "new", "file-to-dir/child": "data", "dir-to-file": "data", "kept/stay.tmp": "excluded"} {
		if data, err := os.ReadFile(filepath.Join(localRoot, rel)); err != nil || string(data) != want {
			t.Errorf("local %s = %q, %v, want %q", rel, data, err, want)
		}
	}
	trash, err := filepath.Glob(filepath.Join(localRoot, TrashDir, "*", "*", "foreign"))
	if err != nil || len(trash) != 1 {
		t.Fatalf("trashed files = %v, %v", trash, err)
	}
	if data, err := os.ReadFile(trash[0]); err != nil || string(data) != "destination-only file" {
		t.Fatalf("trash contents = %q, %v", data, err)
	}
	writeLocalFile(t, localRoot, "existing", "bad")
	if err := os.Chtimes(existing, now, now); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DownloadedCnt != 1 {
		t.Fatalf("hashless repair run = %+v", run)
	}
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DownloadedCnt != 0 || run.DeletedCnt != 0 {
		t.Fatalf("idempotent mirror run = %+v", run)
	}
	for _, rel := range backend.listPaths() {
		backend.deleteDirect(rel)
	}
	runAndWait(t, scheduler, taskID)
	planID, preview = scheduler.DeletePlanPreview(taskID)
	if planID == "" || preview == nil || preview.DeletedFiles != 3 {
		t.Fatalf("empty source plan = %#v", preview)
	}
	if _, err := os.Stat(existing); err != nil {
		t.Fatalf("cleanup before empty-source approval: %v", err)
	}
	approveMirrorPlan(t, scheduler, taskID, planID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DeletedCnt != 4 {
		t.Fatalf("approved empty-source cleanup = %+v", run)
	}
}

type failingMirrorBackend struct {
	*mockBackend
	rootMissing bool
	beforeOpen  func(string) error
	beforeStat  func(string)
}

func (b *failingMirrorBackend) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *failingMirrorBackend) List(ctx context.Context, rel string) ([]provider.RemoteEntry, error) {
	if b.rootMissing && rel == "" {
		return nil, provider.ErrNotFound
	}
	return b.mockBackend.List(ctx, rel)
}

func (*failingMirrorBackend) Put(context.Context, string, io.Reader, int64, time.Time) (provider.RemoteEntry, error) {
	return provider.RemoteEntry{}, &nonRetryableError{err: errors.New("test upload failed")}
}

func (b *failingMirrorBackend) Open(ctx context.Context, rel string, offset int64) (io.ReadCloser, error) {
	if b.beforeOpen != nil {
		if err := b.beforeOpen(rel); err != nil {
			return nil, err
		}
	}
	return b.mockBackend.Open(ctx, rel, offset)
}

func (b *failingMirrorBackend) Stat(ctx context.Context, rel string) (provider.RemoteEntry, error) {
	if b.beforeStat != nil {
		b.beforeStat(rel)
	}
	return b.mockBackend.Stat(ctx, rel)
}

func TestMirrorAbortsCleanupAfterTransferOrScanFailure(t *testing.T) {
	for _, mode := range []SyncMode{ModeMirrorUpload, ModeMirrorDownload} {
		t.Run(string(mode), func(t *testing.T) {
			localRoot := t.TempDir()
			store := newMockStateStore()
			backend := &failingMirrorBackend{
				mockBackend: newMockBackend(provider.Capabilities{HasFileID: true}), rootMissing: mode.IsDownload(),
			}
			writeLocalFile(t, localRoot, "local-file", "local content")
			backend.seedFile("remote-file", []byte("remote content"), time.Time{})
			const taskID = "mirror"
			store.addTask(TaskSpec{ID: taskID, RemoteID: "remote", LocalPath: localRoot, Mode: mode, Enabled: true})
			scheduler := NewScheduler(store, backend, &mockEventSink{})
			defer scheduler.Stop()

			runAndWait(t, scheduler, taskID)
			if run := store.lastRun(); run.Status != RunStatusFailed || run.DeletedCnt != 0 {
				t.Fatalf("mirror run = %+v", run)
			}
			if _, ok := backend.readFile("remote-file"); !ok {
				t.Fatal("remote file was lost")
			}
			if _, err := os.Stat(filepath.Join(localRoot, "local-file")); err != nil {
				t.Fatalf("local file was lost: %v", err)
			}
		})
	}
}

func TestMirrorDownloadPreservesTargetUntilReplacementIsReady(t *testing.T) {
	localRoot := t.TempDir()
	oldFile := writeLocalFile(t, localRoot, "docs/old", "only copy")
	store := newMockStateStore()
	backend := &failingMirrorBackend{
		mockBackend: newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5}),
		beforeOpen: func(string) error {
			return &nonRetryableError{err: errors.New("source cannot be read")}
		},
	}
	backend.seedFile("docs", []byte("replacement"), time.Time{})
	const taskID = "download-replace"
	store.addTask(TaskSpec{ID: taskID, LocalPath: localRoot, Mode: ModeMirrorDownload, MirrorPending: true, Enabled: true})
	scheduler := NewScheduler(store, backend, &mockEventSink{})
	defer scheduler.Stop()

	runAndWait(t, scheduler, taskID)
	approveMirrorPlan(t, scheduler, taskID, scheduler.DeletePlanID(taskID))
	if run := store.lastRun(); run.Status != RunStatusFailed || run.DeletedCnt != 0 || run.FailedCnt != 1 {
		t.Fatalf("replacement run = %+v", run)
	}
	if data, err := os.ReadFile(oldFile); err != nil || string(data) != "only copy" {
		t.Fatalf("old target lost: %q, %v", data, err)
	}
}

func TestMirrorDownloadRechecksSourceBeforeCleanup(t *testing.T) {
	localRoot := t.TempDir()
	oldFile := writeLocalFile(t, localRoot, "shared", "local content")
	store := newMockStateStore()
	backend := &failingMirrorBackend{mockBackend: newMockBackend(provider.Capabilities{})}
	backend.seedFile("download", []byte("wanted"), time.Time{})
	backend.beforeOpen = func(rel string) error {
		if rel == "download" {
			backend.seedFile("shared", []byte("appeared after scanning"), time.Time{})
		}
		return nil
	}
	const taskID = "download-cleanup"
	store.addTask(TaskSpec{ID: taskID, LocalPath: localRoot, Mode: ModeMirrorDownload, MirrorPending: true, Enabled: true})
	scheduler := NewScheduler(store, backend, &mockEventSink{})
	defer scheduler.Stop()

	runAndWait(t, scheduler, taskID)
	approveMirrorPlan(t, scheduler, taskID, scheduler.DeletePlanID(taskID))
	if run := store.lastRun(); run.Status != RunStatusPartial || run.DeletedCnt != 0 || run.DownloadedCnt != 1 {
		t.Fatalf("cleanup run = %+v", run)
	}
	if data, err := os.ReadFile(oldFile); err != nil || string(data) != "local content" {
		t.Fatalf("local target was cleaned despite the source path appearing: %q, %v", data, err)
	}
}

func TestMirrorDownloadRechecksTargetAfterSourceVersionCheck(t *testing.T) {
	localRoot := t.TempDir()
	target := writeLocalFile(t, localRoot, "file", "old")
	store := newMockStateStore()
	backend := &failingMirrorBackend{mockBackend: newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5})}
	backend.seedFile("file", []byte("new"), time.Time{})
	statCount := 0
	backend.beforeStat = func(rel string) {
		if rel == "file" {
			statCount++
			if statCount == 2 {
				if err := os.WriteFile(target, []byte("concurrent write"), 0o644); err != nil {
					t.Error(err)
				}
			}
		}
	}
	const taskID = "download-overwrite"
	store.addTask(TaskSpec{ID: taskID, LocalPath: localRoot, Mode: ModeMirrorDownload, MirrorPending: true, Enabled: true})
	scheduler := NewScheduler(store, backend, &mockEventSink{})
	defer scheduler.Stop()

	runAndWait(t, scheduler, taskID)
	approveMirrorPlan(t, scheduler, taskID, scheduler.DeletePlanID(taskID))
	if run := store.lastRun(); run.Status != RunStatusFailed || run.DownloadedCnt != 0 {
		t.Fatalf("overwrite run = %+v", run)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "concurrent write" {
		t.Fatalf("new target version lost: %q, %v", data, err)
	}
}

func TestMirrorUploadRecoversKnownRemoteSwap(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "doc", "original")
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{PreferredHash: provider.HashMD5})
	const taskID = "upload-swap"
	store.addTask(TaskSpec{ID: taskID, LocalPath: localRoot, Mode: ModeMirrorUpload, Enabled: true})
	scheduler := NewScheduler(store, backend, &mockEventSink{})
	defer scheduler.Stop()

	runAndWait(t, scheduler, taskID)
	swap := swapTempPrefix + "test"
	moveRemoteNode(t, backend, "doc", swap)
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 0 || run.DeletedCnt != 0 {
		t.Fatalf("swap recovery run = %+v", run)
	}
	if data, _ := backend.readFile("doc"); string(data) != "original" {
		t.Fatalf("remote doc = %q", data)
	}
	if _, exists := backend.readFile(swap); exists {
		t.Fatal("known remote swap was not restored")
	}
}
