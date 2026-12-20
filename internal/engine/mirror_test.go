package engine

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	stdpath "path"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/baidupan"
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

type baiduStubFile struct {
	fsID  int64
	data  []byte
	md5   string
	mtime int64
}

type baiduMirrorStub struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	nextFsID int64
	nextVer  int64
	files    map[string]*baiduStubFile
	parts    map[string]map[int][]byte
	uploads  map[string]string
}

func newBaiduMirrorStub(t *testing.T, serverMtime int64) *baiduMirrorStub {
	t.Helper()
	st := &baiduMirrorStub{
		t:        t,
		nextFsID: 1000,
		files:    make(map[string]*baiduStubFile),
		parts:    make(map[string]map[int][]byte),
		uploads:  make(map[string]string),
	}
	st.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/file/dlink" {
			fidStr := r.URL.Query().Get("fid")
			st.mu.Lock()
			var data []byte
			for _, f := range st.files {
				if strconv.FormatInt(f.fsID, 10) == fidStr {
					data = append([]byte(nil), f.data...)
					break
				}
			}
			st.mu.Unlock()
			if data == nil {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
			return
		}
		if r.URL.Path == "/rest/2.0/pcs/superfile2" && r.URL.Query().Get("method") == "upload" {
			uid := r.URL.Query().Get("uploadid")
			partSeq, _ := strconv.Atoi(r.URL.Query().Get("partseq"))
			mr, err := r.MultipartReader()
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			part, err := mr.NextPart()
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			chunk, _ := io.ReadAll(part)
			st.mu.Lock()
			if st.parts[uid] == nil {
				st.parts[uid] = make(map[int][]byte)
			}
			st.parts[uid][partSeq] = chunk
			st.mu.Unlock()
			sum := md5.Sum(chunk)
			_ = json.NewEncoder(w).Encode(map[string]any{"md5": hex.EncodeToString(sum[:])})
			return
		}
		switch r.URL.Query().Get("method") {
		case "precreate":
			_ = r.ParseForm()
			var blockList []string
			_ = json.Unmarshal([]byte(r.FormValue("block_list")), &blockList)
			pending := make([]int, len(blockList))
			for i := range pending {
				pending[i] = i
			}
			st.mu.Lock()
			st.nextVer++
			uid := fmt.Sprintf("up-%d", st.nextVer)
			st.uploads[uid] = r.FormValue("path")
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":       0,
				"return_type": 1,
				"path":        r.FormValue("path"),
				"uploadid":    uid,
				"block_list":  pending,
			})
		case "create":
			_ = r.ParseForm()
			p := r.FormValue("path")
			uid := r.FormValue("uploadid")
			var blockList []string
			_ = json.Unmarshal([]byte(r.FormValue("block_list")), &blockList)
			st.mu.Lock()
			var assembled []byte
			for i := range blockList {
				assembled = append(assembled, st.parts[uid][i]...)
			}
			delete(st.parts, uid)
			delete(st.uploads, uid)
			st.nextFsID++
			st.nextVer++
			fid := st.nextFsID
			var recordedMD5 string
			if len(blockList) > 1 {
				// Simulate Baidu Netdisk returning a non-content pseudo-MD5 for multipart uploads.
				pseudo := md5.Sum([]byte(fmt.Sprintf("baidu-pseudo-%d-%s", st.nextVer, p)))
				recordedMD5 = hex.EncodeToString(pseudo[:])
			} else {
				real := md5.Sum(assembled)
				recordedMD5 = hex.EncodeToString(real[:])
			}
			st.files[p] = &baiduStubFile{fsID: fid, data: assembled, md5: recordedMD5, mtime: serverMtime}
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno": 0,
				"fs_id": fid,
				"path":  p,
				"size":  len(assembled),
				"md5":   recordedMD5,
				"mtime": serverMtime,
			})
		case "list":
			dir := stdpath.Clean("/" + r.URL.Query().Get("dir"))
			st.mu.Lock()
			var list []map[string]any
			for p, f := range st.files {
				if stdpath.Dir(p) != dir {
					continue
				}
				list = append(list, map[string]any{
					"fs_id":           f.fsID,
					"path":            p,
					"server_filename": stdpath.Base(p),
					"size":            len(f.data),
					"isdir":           0,
					"md5":             f.md5,
					"server_mtime":    f.mtime,
				})
			}
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": list})
		case "filemetas":
			var fsids []int64
			_ = json.Unmarshal([]byte(r.URL.Query().Get("fsids")), &fsids)
			st.mu.Lock()
			var list []map[string]any
			for _, id := range fsids {
				for _, f := range st.files {
					if f.fsID == id {
						list = append(list, map[string]any{
							"fs_id": f.fsID,
							"size":  len(f.data),
							"md5":   f.md5,
							"dlink": fmt.Sprintf("http://%s/file/dlink?fid=%d", r.Host, f.fsID),
						})
					}
				}
			}
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": list})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(st.server.Close)
	return st
}

func (st *baiduMirrorStub) seed(absPath string, data []byte, customMD5 string, mtime int64) int64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.nextFsID++
	fid := st.nextFsID
	if customMD5 == "" {
		sum := md5.Sum(data)
		customMD5 = hex.EncodeToString(sum[:])
	}
	st.files[absPath] = &baiduStubFile{fsID: fid, data: append([]byte(nil), data...), md5: customMD5, mtime: mtime}
	return fid
}

func (st *baiduMirrorStub) snapshot(absPath string) (baiduStubFile, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	f, ok := st.files[absPath]
	if !ok {
		return baiduStubFile{}, false
	}
	return baiduStubFile{fsID: f.fsID, data: append([]byte(nil), f.data...), md5: f.md5, mtime: f.mtime}, true
}

func (st *baiduMirrorStub) mutate(absPath string, fn func(*baiduStubFile)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if f, ok := st.files[absPath]; ok {
		fn(f)
	}
}

type countingBaiduBackend struct {
	*baidupan.Client
	openCalls atomic.Int32
}

func (b *countingBaiduBackend) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *countingBaiduBackend) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	b.openCalls.Add(1)
	return b.Client.Open(ctx, remotePath, offset)
}

func md5HexString(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

func TestMirrorUploadBaiduPanMultipartMD5IdempotentAndDetectsChanges(t *testing.T) {
	const (
		partSize    int64 = 4096
		serverMtime int64 = 1720000500
	)
	localMtime := time.Unix(1710000000, 0).UTC()
	largeData := bytes.Repeat([]byte("A"), 5000) // > 4096 -> multipart upload
	smallData := []byte("small-single-part-file")

	stub := newBaiduMirrorStub(t, serverMtime)
	client, err := baidupan.NewClient(provider.BaiduPanOptions{
		AccessToken:          "tok",
		APIBaseURL:           stub.server.URL,
		UploadBaseURL:        stub.server.URL,
		CustomUploadPartSize: partSize,
		RateLimitQPS:         1000,
	})
	if err != nil {
		t.Fatalf("baidupan.NewClient: %v", err)
	}
	defer client.Close()
	backend := &countingBaiduBackend{Client: client}

	localRoot := t.TempDir()
	largeFile := writeLocalFile(t, localRoot, "large.bin", string(largeData))
	smallFile := writeLocalFile(t, localRoot, "small.txt", string(smallData))
	if err := os.Chtimes(largeFile, localMtime, localMtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(smallFile, localMtime, localMtime); err != nil {
		t.Fatal(err)
	}

	store := newMockStateStore()
	const taskID = "baidu-mirror-upload"
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", RemoteDriver: string(provider.DriverBaiduPan),
		LocalPath: localRoot, Mode: ModeMirrorUpload, Enabled: true,
	})
	scheduler := NewScheduler(store, backend, &mockEventSink{})
	defer scheduler.Stop()

	// 1. Initial upload records real local MD5 and Baidu's returned remote MD5/fs_id/server mtime.
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 2 {
		t.Fatalf("initial run = %+v", run)
	}
	remLarge, ok := stub.snapshot("/large.bin")
	if !ok {
		t.Fatal("large.bin not uploaded")
	}
	if remLarge.md5 == md5HexString(largeData) {
		t.Fatal("expected stub multipart MD5 to differ from real content MD5")
	}
	baseline, _ := store.LoadBaseline(context.Background(), taskID)
	bLarge := baseline["large.bin"]
	if bLarge.LocalHash != md5HexString(largeData) || bLarge.RemoteHash != remLarge.md5 ||
		bLarge.RemoteID != strconv.FormatInt(remLarge.fsID, 10) ||
		bLarge.RemoteModTimeNs != time.Unix(serverMtime, 0).UTC().UnixNano() {
		t.Fatalf("unexpected baseline after upload: %+v (remote=%+v)", bLarge, remLarge)
	}

	// 2. Next mirror run and PreviewTask are idempotent with zero uploads and zero downloads.
	backend.openCalls.Store(0)
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 0 || run.DeletedCnt != 0 {
		t.Fatalf("idempotent mirror run = %+v", run)
	}
	if got := backend.openCalls.Load(); got != 0 {
		t.Fatalf("unexpected remote Open calls on idempotent run: %d", got)
	}
	preview, err := scheduler.PreviewTask(context.Background(), taskID)
	if err != nil {
		t.Fatalf("PreviewTask: %v", err)
	}
	if preview.Summary.TransferFiles != 0 || preview.Summary.OverwriteFiles != 0 || backend.openCalls.Load() != 0 {
		t.Fatalf("unexpected preview: %+v (openCalls=%d)", preview, backend.openCalls.Load())
	}

	// 3. Upgraded legacy baseline (stale RemoteModTimeNs = local mtime) still skips re-upload and converges mtime.
	store.mu.Lock()
	legacy := store.baselines[taskID]["large.bin"]
	legacy.RemoteModTimeNs = localMtime.UnixNano()
	store.baselines[taskID]["large.bin"] = legacy
	store.mu.Unlock()
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 0 {
		t.Fatalf("legacy baseline run = %+v", run)
	}
	if got := backend.openCalls.Load(); got != 0 {
		t.Fatalf("unexpected Open calls for legacy baseline: %d", got)
	}
	baseline, _ = store.LoadBaseline(context.Background(), taskID)
	if baseline["large.bin"].RemoteModTimeNs != time.Unix(serverMtime, 0).UTC().UnixNano() {
		t.Fatalf("expected legacy RemoteModTimeNs to converge to server mtime, got %d", baseline["large.bin"].RemoteModTimeNs)
	}

	// 4. Real local edit with SAME size and SAME mtime is detected and re-uploaded, then idempotent again.
	modifiedLocal := bytes.Repeat([]byte("B"), len(largeData))
	if err := os.WriteFile(largeFile, modifiedLocal, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(largeFile, localMtime, localMtime); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 1 {
		t.Fatalf("local edit run = %+v", run)
	}
	if got, _ := stub.snapshot("/large.bin"); !bytes.Equal(got.data, modifiedLocal) {
		t.Fatal("remote large.bin was not updated with local edit")
	}
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 0 {
		t.Fatalf("post-edit idempotent run = %+v", run)
	}

	// 5. Real remote replacement with SAME size and new fs_id (RemoteID) is detected and re-uploaded.
	stub.mutate("/large.bin", func(f *baiduStubFile) {
		f.fsID += 99
		f.data = bytes.Repeat([]byte("C"), len(modifiedLocal))
	})
	backend.openCalls.Store(0)
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 1 {
		t.Fatalf("remote fs_id change run = %+v", run)
	}
	if backend.openCalls.Load() != 0 {
		t.Fatalf("expected 0 Open calls on remote fs_id change, got %d", backend.openCalls.Load())
	}

	// 6. Real remote replacement with SAME size and SAME fs_id but changed list MD5 is detected and re-uploaded.
	stub.mutate("/large.bin", func(f *baiduStubFile) {
		f.md5 = md5HexString([]byte("different-remote-list-md5"))
		f.data = bytes.Repeat([]byte("D"), len(modifiedLocal))
	})
	backend.openCalls.Store(0)
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 1 {
		t.Fatalf("remote list md5 change run = %+v", run)
	}
	if backend.openCalls.Load() != 0 {
		t.Fatalf("expected 0 Open calls on remote list md5 change, got %d", backend.openCalls.Load())
	}

	// 7. First mirror run with NO baseline: large mismatched file requires overwrite confirmation;
	// small file whose real MD5 matches converges with zero overwrites.
	const initTaskID = "baidu-mirror-init-no-baseline"
	initLocal := t.TempDir()
	writeLocalFile(t, initLocal, "preexisting-large.bin", string(largeData))
	writeLocalFile(t, initLocal, "preexisting-small.txt", string(smallData))
	stub2 := newBaiduMirrorStub(t, serverMtime)
	stub2.seed("/preexisting-large.bin", largeData, md5HexString([]byte("pseudo-no-baseline")), serverMtime)
	stub2.seed("/preexisting-small.txt", smallData, md5HexString(smallData), serverMtime)
	client2, err := baidupan.NewClient(provider.BaiduPanOptions{
		AccessToken:          "tok",
		APIBaseURL:           stub2.server.URL,
		UploadBaseURL:        stub2.server.URL,
		CustomUploadPartSize: partSize,
		RateLimitQPS:         1000,
	})
	if err != nil {
		t.Fatalf("baidupan.NewClient #2: %v", err)
	}
	defer client2.Close()
	backend2 := &countingBaiduBackend{Client: client2}
	store.addTask(TaskSpec{
		ID: initTaskID, RemoteID: "remote2", RemoteDriver: string(provider.DriverBaiduPan),
		LocalPath: initLocal, Mode: ModeMirrorUpload, MirrorPending: true, Enabled: true,
	})
	scheduler2 := NewScheduler(store, backend2, &mockEventSink{})
	defer scheduler2.Stop()

	runAndWait(t, scheduler2, initTaskID)
	planID, plan := scheduler2.DeletePlanPreview(initTaskID)
	if planID == "" || plan == nil || plan.OverwrittenFiles != 1 || plan.AddedFiles != 0 || plan.DeletedFiles != 0 {
		t.Fatalf("initial no-baseline plan = %q, %#v, run = %+v", planID, plan, store.lastRun())
	}
	if backend2.openCalls.Load() != 0 {
		t.Fatalf("expected 0 Open calls on no-baseline mirror upload, got %d", backend2.openCalls.Load())
	}
	approveMirrorPlan(t, scheduler2, initTaskID, planID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 1 {
		t.Fatalf("approved initial run = %+v", run)
	}
	runAndWait(t, scheduler2, initTaskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 0 {
		t.Fatalf("post-approval idempotent run = %+v", run)
	}
}

func TestMirrorUploadBaiduPanConcurrentVerifyRace(t *testing.T) {
	const (
		partSize    int64 = 4096
		serverMtime int64 = 1720000900
		fileCount         = 12
	)
	localMtime := time.Unix(1710000000, 0).UTC()

	stub := newBaiduMirrorStub(t, serverMtime)
	client, err := baidupan.NewClient(provider.BaiduPanOptions{
		AccessToken:          "tok",
		APIBaseURL:           stub.server.URL,
		UploadBaseURL:        stub.server.URL,
		CustomUploadPartSize: partSize,
		RateLimitQPS:         1000,
	})
	if err != nil {
		t.Fatalf("baidupan.NewClient: %v", err)
	}
	defer client.Close()
	backend := &countingBaiduBackend{Client: client}

	localRoot := t.TempDir()
	localPaths := make([]string, fileCount)
	origData := make([][]byte, fileCount)
	for i := 0; i < fileCount; i++ {
		data := bytes.Repeat([]byte{byte('A' + i)}, 5000)
		origData[i] = data
		p := writeLocalFile(t, localRoot, fmt.Sprintf("file-%02d.bin", i), string(data))
		if err := os.Chtimes(p, localMtime, localMtime); err != nil {
			t.Fatal(err)
		}
		localPaths[i] = p
	}

	store := newMockStateStore()
	const taskID = "baidu-mirror-concurrent"
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", RemoteDriver: string(provider.DriverBaiduPan),
		LocalPath: localRoot, Mode: ModeMirrorUpload, Enabled: true,
	})
	scheduler := NewScheduler(store, backend, &mockEventSink{})
	defer scheduler.Stop()

	// 1. Initial upload of all 12 multipart files.
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != fileCount {
		t.Fatalf("initial concurrent upload run = %+v, want %d uploads", run, fileCount)
	}

	// 2. Idempotent concurrent verification (workers = 3) produces 0 uploads and 0 Open calls.
	backend.openCalls.Store(0)
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 0 || run.DeletedCnt != 0 {
		t.Fatalf("idempotent concurrent run = %+v", run)
	}
	if got := backend.openCalls.Load(); got != 0 {
		t.Fatalf("unexpected remote Open calls on idempotent concurrent run: %d", got)
	}

	// 3. Mutate 6 files: 2 local same-size/same-mtime edits, 2 remote fs_id replacements,
	// 2 remote list-MD5 changes; 6 remain unchanged.
	for _, idx := range []int{0, 1} {
		edited := bytes.Repeat([]byte{byte('a' + idx)}, len(origData[idx]))
		if err := os.WriteFile(localPaths[idx], edited, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(localPaths[idx], localMtime, localMtime); err != nil {
			t.Fatal(err)
		}
	}
	for _, idx := range []int{2, 3} {
		abs := fmt.Sprintf("/file-%02d.bin", idx)
		stub.mutate(abs, func(f *baiduStubFile) {
			f.fsID += 500
			f.data = bytes.Repeat([]byte("R"), len(origData[idx]))
		})
	}
	for _, idx := range []int{4, 5} {
		abs := fmt.Sprintf("/file-%02d.bin", idx)
		stub.mutate(abs, func(f *baiduStubFile) {
			f.md5 = md5HexString([]byte(fmt.Sprintf("changed-md5-%d", idx)))
			f.data = bytes.Repeat([]byte("M"), len(origData[idx]))
		})
	}

	backend.openCalls.Store(0)
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 6 {
		t.Fatalf("mixed mutation concurrent run = %+v, want 6 uploads", run)
	}
	if got := backend.openCalls.Load(); got != 0 {
		t.Fatalf("unexpected Open calls on mixed mutation concurrent run: %d", got)
	}
	for _, idx := range []int{0, 1} {
		want := bytes.Repeat([]byte{byte('a' + idx)}, len(origData[idx]))
		if got, _ := stub.snapshot(fmt.Sprintf("/file-%02d.bin", idx)); !bytes.Equal(got.data, want) {
			t.Fatalf("file-%02d.bin remote content not updated after local edit", idx)
		}
	}
	for _, idx := range []int{2, 3, 4, 5} {
		if got, _ := stub.snapshot(fmt.Sprintf("/file-%02d.bin", idx)); !bytes.Equal(got.data, origData[idx]) {
			t.Fatalf("file-%02d.bin remote content not restored after remote mutation", idx)
		}
	}

	// 4. Next run is idempotent again.
	backend.openCalls.Store(0)
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 0 || backend.openCalls.Load() != 0 {
		t.Fatalf("post-mutation idempotent concurrent run = %+v (openCalls=%d)", run, backend.openCalls.Load())
	}
}

func TestMirrorDownloadBaiduPanMultipartMD5IdempotentAndDetectsChanges(t *testing.T) {
	const (
		partSize    int64 = 4096
		serverMtime int64 = 1720000800
	)
	remoteData := bytes.Repeat([]byte("R"), 5000)
	pseudoMD5 := md5HexString([]byte("remote-baidu-pseudo-md5"))

	stub := newBaiduMirrorStub(t, serverMtime)
	stub.seed("/archive.bin", remoteData, pseudoMD5, serverMtime)

	client, err := baidupan.NewClient(provider.BaiduPanOptions{
		AccessToken:          "tok",
		APIBaseURL:           stub.server.URL,
		UploadBaseURL:        stub.server.URL,
		CustomUploadPartSize: partSize,
		RateLimitQPS:         1000,
	})
	if err != nil {
		t.Fatalf("baidupan.NewClient: %v", err)
	}
	defer client.Close()
	backend := &countingBaiduBackend{Client: client}

	localRoot := t.TempDir()
	store := newMockStateStore()
	const taskID = "baidu-mirror-download"
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", RemoteDriver: string(provider.DriverBaiduPan),
		LocalPath: localRoot, Mode: ModeMirrorDownload, Enabled: true,
	})
	scheduler := NewScheduler(store, backend, &mockEventSink{})
	defer scheduler.Stop()

	// 1. Initial download commits real local MD5 and Baidu pseudo-MD5/fs_id.
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DownloadedCnt != 1 {
		t.Fatalf("initial download run = %+v", run)
	}
	rem, _ := stub.snapshot("/archive.bin")
	baseline, _ := store.LoadBaseline(context.Background(), taskID)
	b := baseline["archive.bin"]
	if b.LocalHash != md5HexString(remoteData) || b.RemoteHash != pseudoMD5 || b.RemoteID != strconv.FormatInt(rem.fsID, 10) {
		t.Fatalf("unexpected download baseline: %+v", b)
	}

	// 2. Next run is idempotent with 0 Open calls.
	backend.openCalls.Store(0)
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DownloadedCnt != 0 || backend.openCalls.Load() != 0 {
		t.Fatalf("idempotent download run = %+v (openCalls=%d)", run, backend.openCalls.Load())
	}

	// 3. Same-size/same-mtime local corruption is detected and repaired.
	localFile := filepath.Join(localRoot, "archive.bin")
	origInfo, err := os.Stat(localFile)
	if err != nil {
		t.Fatal(err)
	}
	corrupted := bytes.Repeat([]byte("X"), len(remoteData))
	if err := os.WriteFile(localFile, corrupted, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(localFile, origInfo.ModTime(), origInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DownloadedCnt != 1 {
		t.Fatalf("local corruption repair run = %+v", run)
	}
	if got, err := os.ReadFile(localFile); err != nil || !bytes.Equal(got, remoteData) {
		t.Fatalf("repaired file mismatch: err=%v", err)
	}

	// 4. Remote change (new RemoteID) is detected and re-downloaded.
	newDataV2 := bytes.Repeat([]byte("V"), len(remoteData))
	stub.mutate("/archive.bin", func(f *baiduStubFile) {
		f.fsID += 50
		f.data = newDataV2
	})
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DownloadedCnt != 1 {
		t.Fatalf("remote fs_id change download run = %+v", run)
	}
	if got, err := os.ReadFile(localFile); err != nil || !bytes.Equal(got, newDataV2) {
		t.Fatalf("downloaded v2 mismatch: err=%v", err)
	}

	// 5. Remote change (new list MD5) is detected and re-downloaded.
	newDataV3 := bytes.Repeat([]byte("W"), len(remoteData))
	newMD5V3 := md5HexString([]byte("remote-baidu-pseudo-md5-v3"))
	stub.mutate("/archive.bin", func(f *baiduStubFile) {
		f.md5 = newMD5V3
		f.data = newDataV3
	})
	runAndWait(t, scheduler, taskID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DownloadedCnt != 1 {
		t.Fatalf("remote md5 change download run = %+v", run)
	}
	if got, err := os.ReadFile(localFile); err != nil || !bytes.Equal(got, newDataV3) {
		t.Fatalf("downloaded v3 mismatch: err=%v", err)
	}
}

type staticHashOverrideBackend struct {
	*mockBackend
	overrideHash string
	openCalls    atomic.Int32
}

func (b *staticHashOverrideBackend) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *staticHashOverrideBackend) List(ctx context.Context, rel string) ([]provider.RemoteEntry, error) {
	entries, err := b.mockBackend.List(ctx, rel)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		if !entries[i].IsDir && b.overrideHash != "" {
			entries[i].HashAlgo = provider.HashMD5
			entries[i].Hash = b.overrideHash
		}
	}
	return entries, nil
}

func (b *staticHashOverrideBackend) Stat(ctx context.Context, rel string) (provider.RemoteEntry, error) {
	entry, err := b.mockBackend.Stat(ctx, rel)
	if err != nil {
		return entry, err
	}
	if !entry.IsDir && b.overrideHash != "" {
		entry.HashAlgo = provider.HashMD5
		entry.Hash = b.overrideHash
	}
	return entry, nil
}

func (b *staticHashOverrideBackend) Open(ctx context.Context, rel string, offset int64) (io.ReadCloser, error) {
	b.openCalls.Add(1)
	return b.mockBackend.Open(ctx, rel, offset)
}

func TestMirrorVerificationUnaffectedForReliableDriversAndTransformed(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	content := []byte("verified-mirror-content")
	realMD5 := md5HexString(content)
	wrongMD5 := md5HexString([]byte("mismatched-remote-md5"))

	t.Run("reliable driver still re-uploads when remote md5 disagrees", func(t *testing.T) {
		localRoot := t.TempDir()
		f := writeLocalFile(t, localRoot, "doc.bin", string(content))
		if err := os.Chtimes(f, now, now); err != nil {
			t.Fatal(err)
		}
		base := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, SupportsSetModTime: true})
		base.seedFile("doc.bin", content, now)
		st, _ := base.Stat(context.Background(), "doc.bin")
		backend := &staticHashOverrideBackend{mockBackend: base, overrideHash: wrongMD5}

		store := newMockStateStore()
		const taskID = "reliable-driver"
		store.addTask(TaskSpec{ID: taskID, LocalPath: localRoot, RemoteDriver: string(provider.DriverGDrive), Mode: ModeMirrorUpload, Enabled: true})
		store.baselines[taskID] = map[string]BaselineEntry{
			"doc.bin": {
				RelPath: "doc.bin", EntryType: EntryFile, Size: int64(len(content)),
				LocalHashAlgo: "md5", LocalHash: realMD5,
				RemoteID: st.RemoteID, RemoteSize: st.Size, RemoteModTimeNs: st.ModTime.UnixNano(),
				RemoteHashAlgo: "md5", RemoteHash: wrongMD5,
			},
		}
		scheduler := NewScheduler(store, backend, &mockEventSink{})
		defer scheduler.Stop()

		runAndWait(t, scheduler, taskID)
		if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 1 {
			t.Fatalf("reliable driver should re-upload on hash mismatch, got %+v", run)
		}
	})

	for _, tc := range []struct {
		name        string
		crypt       bool
		compression bool
	}{
		{"crypt enabled", true, false},
		{"compression enabled", false, true},
	} {
		t.Run("baidupan "+tc.name+" still verifies remote content stream", func(t *testing.T) {
			localRoot := t.TempDir()
			f := writeLocalFile(t, localRoot, "secret.bin", string(content))
			if err := os.Chtimes(f, now, now); err != nil {
				t.Fatal(err)
			}
			// Remote returns different decrypted/decompressed bytes even though baseline matches.
			base := newMockBackend(provider.DefaultCapabilities(provider.DriverBaiduPan))
			base.seedFile("secret.bin", []byte("corrupted-remote-bytes!"), now)
			st, _ := base.Stat(context.Background(), "secret.bin")
			backend := &staticHashOverrideBackend{mockBackend: base, overrideHash: wrongMD5}

			store := newMockStateStore()
			const taskID = "baidu-transformed"
			store.addTask(TaskSpec{
				ID: taskID, LocalPath: localRoot, RemoteDriver: string(provider.DriverBaiduPan),
				Mode: ModeMirrorUpload, CryptEnabled: tc.crypt, CompressionEnabled: tc.compression, Enabled: true,
			})
			store.baselines[taskID] = map[string]BaselineEntry{
				"secret.bin": {
					RelPath: "secret.bin", EntryType: EntryFile, Size: int64(len(content)),
					LocalHashAlgo: "md5", LocalHash: realMD5,
					RemoteID: st.RemoteID, RemoteSize: st.Size, RemoteModTimeNs: st.ModTime.UnixNano(),
					RemoteHashAlgo: "md5", RemoteHash: wrongMD5,
				},
			}
			scheduler := NewScheduler(store, backend, &mockEventSink{})
			defer scheduler.Stop()

			runAndWait(t, scheduler, taskID)
			if backend.openCalls.Load() == 0 {
				t.Fatal("expected transformed mirror verification to read remote content via Open")
			}
			if run := store.lastRun(); run.Status != RunStatusSuccess || run.UploadedCnt != 1 {
				t.Fatalf("transformed mirror run should re-upload mismatched content, got %+v", run)
			}
		})
	}
}

func TestClassifyRemoteFileUnreliableHashDoesNotCrossCompareLocalHash(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second).UnixNano()
	base := BaselineEntry{
		RelPath:         "big.bin",
		EntryType:       EntryFile,
		Size:            100,
		LocalHashAlgo:   "md5",
		LocalHash:       "real-local-md5",
		RemoteID:        "1001",
		RemoteSize:      100,
		RemoteModTimeNs: now,
	}
	rem := RemoteEntry{
		RelPath:   "big.bin",
		EntryType: EntryFile,
		RemoteID:  "1001",
		Size:      100,
		ModTimeNs: now,
		HashAlgo:  "md5",
		Hash:      "baidu-pseudo-md5",
	}

	stUnreliable, _ := classifyRemoteFile(rem, base, ProviderCaps{HasFileID: true, RemoteHashUnreliable: true, ModTimeWindowSec: 1})
	if stUnreliable != sideUnchanged {
		t.Fatalf("unreliable remote with empty baseline RemoteHash = %v, want sideUnchanged", stUnreliable)
	}
	stReliable, _ := classifyRemoteFile(rem, base, ProviderCaps{HasFileID: true, RemoteHashUnreliable: false, ModTimeWindowSec: 1})
	if stReliable != sideModified {
		t.Fatalf("reliable remote with empty baseline RemoteHash = %v, want sideModified", stReliable)
	}
}

func TestComputeMirrorDiffUnreliableRemoteFallback(t *testing.T) {
	now := time.Unix(1720000000, 0).UTC()
	baseEntry := BaselineEntry{
		RelPath:         "big.bin",
		EntryType:       EntryFile,
		Size:            5000,
		LocalHashAlgo:   "md5",
		LocalHash:       "real-md5",
		RemoteID:        "fid-1",
		RemoteSize:      5000,
		RemoteModTimeNs: now.UnixNano(),
		RemoteHashAlgo:  "md5",
		RemoteHash:      "pseudo-md5",
		RemoteETag:      "etag-1",
	}
	locEntry := LocalEntry{
		RelPath:   "big.bin",
		EntryType: EntryFile,
		Size:      5000,
		HashAlgo:  "md5",
		Hash:      "real-md5",
	}
	remEntry := RemoteEntry{
		RelPath:   "big.bin",
		EntryType: EntryFile,
		RemoteID:  "fid-1",
		Size:      5000,
		ModTimeNs: now.UnixNano(),
		HashAlgo:  "md5",
		Hash:      "pseudo-md5",
		ETag:      "etag-1",
	}

	cases := []struct {
		name       string
		caps       ProviderCaps
		mutate     func(*BaselineEntry, *LocalEntry, *RemoteEntry)
		wantUpload bool
	}{
		{
			name:       "matches baseline with FileID",
			caps:       ProviderCaps{HasFileID: true, RemoteHashUnreliable: true, ModTimeWindowSec: 1},
			wantUpload: false,
		},
		{
			name:       "rejects modified local hash",
			caps:       ProviderCaps{HasFileID: true, RemoteHashUnreliable: true, ModTimeWindowSec: 1},
			mutate:     func(_ *BaselineEntry, l *LocalEntry, _ *RemoteEntry) { l.Hash = "edited-md5" },
			wantUpload: true,
		},
		{
			name:       "rejects changed remote id",
			caps:       ProviderCaps{HasFileID: true, RemoteHashUnreliable: true, ModTimeWindowSec: 1},
			mutate:     func(_ *BaselineEntry, _ *LocalEntry, r *RemoteEntry) { r.RemoteID = "fid-2" },
			wantUpload: true,
		},
		{
			name:       "rejects changed remote hash",
			caps:       ProviderCaps{HasFileID: true, RemoteHashUnreliable: true, ModTimeWindowSec: 1},
			mutate:     func(_ *BaselineEntry, _ *LocalEntry, r *RemoteEntry) { r.Hash = "pseudo-md5-v2" },
			wantUpload: true,
		},
		{
			name:       "rejects changed remote etag",
			caps:       ProviderCaps{HasFileID: true, RemoteHashUnreliable: true, ModTimeWindowSec: 1},
			mutate:     func(_ *BaselineEntry, _ *LocalEntry, r *RemoteEntry) { r.ETag = "etag-2" },
			wantUpload: true,
		},
		{
			name: "non-FileID matches by etag",
			caps: ProviderCaps{HasFileID: false, RemoteHashUnreliable: true, ModTimeWindowSec: 1},
			mutate: func(b *BaselineEntry, _ *LocalEntry, r *RemoteEntry) {
				b.RemoteID, r.RemoteID = "", ""
				r.ModTimeNs = now.Add(time.Hour).UnixNano()
			},
			wantUpload: false,
		},
		{
			name: "non-FileID matches by mtime when etag absent",
			caps: ProviderCaps{HasFileID: false, RemoteHashUnreliable: true, ModTimeWindowSec: 1},
			mutate: func(b *BaselineEntry, _ *LocalEntry, r *RemoteEntry) {
				b.RemoteID, r.RemoteID = "", ""
				b.RemoteETag, r.ETag = "", ""
			},
			wantUpload: false,
		},
		{
			name: "non-FileID rejects when neither etag nor mtime match",
			caps: ProviderCaps{HasFileID: false, RemoteHashUnreliable: true, ModTimeWindowSec: 1},
			mutate: func(b *BaselineEntry, _ *LocalEntry, r *RemoteEntry) {
				b.RemoteID, r.RemoteID = "", ""
				b.RemoteETag, r.ETag = "", ""
				r.ModTimeNs = now.Add(time.Hour).UnixNano()
			},
			wantUpload: true,
		},
		{
			name:       "reliable driver does not use fallback",
			caps:       ProviderCaps{HasFileID: true, RemoteHashUnreliable: false, ModTimeWindowSec: 1},
			wantUpload: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, l, r := baseEntry, locEntry, remEntry
			if tc.mutate != nil {
				tc.mutate(&b, &l, &r)
			}
			opts := defaultTestOpts()
			opts.Mode = ModeMirrorUpload
			opts.Caps = tc.caps
			opts.Now = now
			res := computeMirrorDiff(
				map[string]BaselineEntry{"big.bin": b},
				map[string]LocalEntry{"big.bin": l},
				map[string]RemoteEntry{"big.bin": r},
				opts,
			)
			gotUpload := false
			for _, a := range res.Actions {
				if a.Type == ActionUpload && a.RelPath == "big.bin" {
					gotUpload = true
				}
			}
			if gotUpload != tc.wantUpload {
				t.Fatalf("gotUpload=%v, want %v (actions=%+v)", gotUpload, tc.wantUpload, res.Actions)
			}
		})
	}
}
