package engine

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// --- ActionQueueStore test double wrapping mockStateStore ---

type actionStateUpdate struct {
	ActionID int64
	State    string
	ErrMsg   string
}

type mockActionQueueStore struct {
	*mockStateStore

	qMu       sync.Mutex
	nextID    int64
	inserted  []ActionRecord
	updates   []actionStateUpdate
	lastState map[int64]string
	lastErr   map[int64]string
}

var _ ActionQueueStore = (*mockActionQueueStore)(nil)
var _ ActionProgressStore = (*mockActionQueueStore)(nil)

func newMockActionQueueStore() *mockActionQueueStore {
	return &mockActionQueueStore{
		mockStateStore: newMockStateStore(),
		lastState:      make(map[int64]string),
		lastErr:        make(map[int64]string),
	}
}

func (s *mockActionQueueStore) InsertSyncActions(_ context.Context, runID, taskID string, actions []ActionRecord) ([]int64, error) {
	s.qMu.Lock()
	defer s.qMu.Unlock()
	ids := make([]int64, 0, len(actions))
	for _, a := range actions {
		s.nextID++
		id := s.nextID
		a.ID = id
		a.RunID = runID
		a.TaskID = taskID
		if a.State == "" {
			a.State = "pending"
		}
		s.inserted = append(s.inserted, a)
		s.lastState[id] = a.State
		ids = append(ids, id)
	}
	return ids, nil
}

func (s *mockActionQueueStore) UpdateSyncActionState(_ context.Context, actionID int64, state, errMsg string) error {
	s.qMu.Lock()
	defer s.qMu.Unlock()
	s.updates = append(s.updates, actionStateUpdate{
		ActionID: actionID,
		State:    state,
		ErrMsg:   errMsg,
	})
	s.lastState[actionID] = state
	s.lastErr[actionID] = errMsg
	for i := range s.inserted {
		if s.inserted[i].ID == actionID {
			s.inserted[i].State = state
			s.inserted[i].ErrorMsg = errMsg
		}
	}
	return nil
}

func (s *mockActionQueueStore) CheckpointActionProgress(_ context.Context, actionID int64, progressJSON string) error {
	s.qMu.Lock()
	defer s.qMu.Unlock()
	for i := range s.inserted {
		if s.inserted[i].ID == actionID {
			s.inserted[i].ProgressJSON = progressJSON
			return nil
		}
	}
	return ErrTestActionNotFound
}

func (s *mockActionQueueStore) ListResumableActions(_ context.Context, taskID string) ([]ResumableAction, error) {
	s.qMu.Lock()
	defer s.qMu.Unlock()
	var out []ResumableAction
	for _, a := range s.inserted {
		if a.TaskID != taskID || a.ProgressJSON == "" {
			continue
		}
		if a.State != "pending" && a.State != "running" {
			continue
		}
		out = append(out, ResumableAction{
			ID: a.ID, RunID: a.RunID, Phase: a.Phase, ActionType: a.ActionType,
			RelPath: a.RelPath, TargetPath: a.TargetPath, ProgressJSON: a.ProgressJSON,
		})
	}
	return out, nil
}

func (s *mockActionQueueStore) ListCompletedMoveTargets(_ context.Context, runID string) ([]CompletedMoveTarget, error) {
	s.qMu.Lock()
	defer s.qMu.Unlock()
	var out []CompletedMoveTarget
	for _, a := range s.inserted {
		if a.RunID != runID || a.State != "done" || a.TargetPath == "" {
			continue
		}
		if a.ActionType == string(ActionMoveLocal) || a.ActionType == string(ActionMoveRemote) {
			out = append(out, CompletedMoveTarget{
				ActionType: a.ActionType,
				TargetPath: a.TargetPath,
			})
		}
	}
	return out, nil
}

func (s *mockActionQueueStore) HasResumableActions(ctx context.Context, taskID string) (bool, error) {
	records, err := s.ListResumableActions(ctx, taskID)
	return len(records) > 0, err
}

var ErrTestActionNotFound = errors.New("test action not found")

// --- Custom mock backend wrapper for injecting controlled faults / inspecting calls ---

type customTestBackend struct {
	*mockBackend

	listCalls  atomic.Int32
	putCalls   atomic.Int32
	mkdirCalls atomic.Int32
	moveCalls  atomic.Int32
	openCalls  atomic.Int32

	listFn  func(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error)
	putFn   func(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error)
	openFn  func(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error)
	mkdirFn func(ctx context.Context, remotePath string) (provider.RemoteEntry, error)
	moveFn  func(ctx context.Context, srcPath, dstPath string) error

	logicalFn            func(ctx context.Context, remotePath string, rawSize int64) (provider.LogicalFileInfo, error)
	cryptResumeSupported bool
	putCryptResumableFn  func(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time, spoolPath, statePath string) (provider.RemoteEntry, error)
}

func newCustomTestBackend(caps provider.Capabilities) *customTestBackend {
	return &customTestBackend{
		mockBackend: newMockBackend(caps),
	}
}

func (b *customTestBackend) OpenBackend(ctx context.Context, remoteID, remotePath string) (provider.Backend, bool, error) {
	_, crypt, err := b.mockBackend.OpenBackend(ctx, remoteID, remotePath)
	if err != nil {
		return nil, crypt, err
	}
	return b, crypt, nil
}

func (b *customTestBackend) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	b.listCalls.Add(1)
	if b.listFn != nil {
		return b.listFn(ctx, remotePath)
	}
	return b.mockBackend.List(ctx, remotePath)
}

func (b *customTestBackend) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	b.putCalls.Add(1)
	if b.putFn != nil {
		return b.putFn(ctx, remotePath, r, size, modTime)
	}
	return b.mockBackend.Put(ctx, remotePath, r, size, modTime)
}

func (b *customTestBackend) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	b.openCalls.Add(1)
	if b.openFn != nil {
		return b.openFn(ctx, remotePath, offset)
	}
	return b.mockBackend.Open(ctx, remotePath, offset)
}

func (b *customTestBackend) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	b.mkdirCalls.Add(1)
	if b.mkdirFn != nil {
		return b.mkdirFn(ctx, remotePath)
	}
	return b.mockBackend.Mkdir(ctx, remotePath)
}

func (b *customTestBackend) Move(ctx context.Context, srcPath, dstPath string) error {
	b.moveCalls.Add(1)
	if b.moveFn != nil {
		return b.moveFn(ctx, srcPath, dstPath)
	}
	return b.mockBackend.Move(ctx, srcPath, dstPath)
}

func (b *customTestBackend) LogicalInfo(ctx context.Context, remotePath string, rawSize int64) (provider.LogicalFileInfo, error) {
	if b.logicalFn != nil {
		return b.logicalFn(ctx, remotePath, rawSize)
	}
	return provider.LogicalFileInfo{}, provider.ErrUnsupported
}

func (b *customTestBackend) CryptUploadResumeSupported() bool { return b.cryptResumeSupported }

func (b *customTestBackend) PutCryptResumable(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time, spoolPath, statePath string) (provider.RemoteEntry, error) {
	b.putCalls.Add(1)
	if b.putCryptResumableFn != nil {
		return b.putCryptResumableFn(ctx, remotePath, r, size, modTime, spoolPath, statePath)
	}
	return b.mockBackend.Put(ctx, remotePath, r, size, modTime)
}

// --- 1. Google Drive ParentID Multi-Pass Delta Reconstruction ---

func TestScanRemoteGDriveParentIDDeltaReconstruction(t *testing.T) {
	ctx := context.Background()
	t1 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)

	caps := provider.DefaultCapabilities(provider.DriverGDrive)
	backend := newCustomTestBackend(caps)

	const rootParentID = "gd-root-folder-0"

	// Initial BFS returns a top-level file and existing dir with real Google Drive ParentIDs.
	backend.listFn = func(_ context.Context, remotePath string) ([]provider.RemoteEntry, error) {
		switch NormalizeRelPath(remotePath) {
		case "":
			return []provider.RemoteEntry{
				{
					RemoteID: "gd-file-init",
					ParentID: rootParentID,
					Name:     "welcome.txt",
					RelPath:  "welcome.txt",
					Size:     11,
					ModTime:  t1,
					HashAlgo: provider.HashMD5,
					Hash:     "abc123",
				},
				{
					RemoteID: "gd-dir-existing",
					ParentID: rootParentID,
					Name:     "archive",
					RelPath:  "archive",
					IsDir:    true,
					ModTime:  t1,
				},
			}, nil
		case "archive":
			return []provider.RemoteEntry{
				{
					RemoteID: "gd-file-old",
					ParentID: "gd-dir-existing",
					Name:     "old.txt",
					RelPath:  "archive/old.txt",
					Size:     7,
					ModTime:  t1,
				},
			}, nil
		default:
			return nil, nil
		}
	}

	backend.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
		switch cursor {
		case "":
			return nil, "gdrive-token-1", false, nil
		case "gdrive-token-1":
			// Simulate Google Drive Changes API: RelPath is empty; ONLY RemoteID, ParentID, and Name are provided!
			// Intentionally deliver deep child BEFORE its newly created intermediate & top-level parent directories
			// to exercise multi-pass topological resolution.
			return []provider.DeltaChange{
				{
					RemoteID:  "gd-file-report",
					ParentID:  "gd-dir-2026",
					Name:      "report.pdf",
					RelPath:   "",
					EntryType: "file",
					Size:      2048,
					ModTime:   t2,
					HashAlgo:  provider.HashMD5,
					Hash:      "deadbeef",
				},
				{
					RemoteID:  "gd-dir-2026",
					ParentID:  "gd-dir-projects",
					Name:      "2026",
					RelPath:   "",
					EntryType: "dir",
					ModTime:   t2,
				},
				{
					RemoteID:  "gd-dir-projects",
					ParentID:  rootParentID,
					Name:      "projects",
					RelPath:   "",
					EntryType: "dir",
					ModTime:   t2,
				},
				// Also test moving/renaming an existing file into the newly created nested dir!
				{
					RemoteID:  "gd-file-old",
					ParentID:  "gd-dir-2026",
					Name:      "migrated.txt",
					RelPath:   "",
					EntryType: "file",
					Size:      7,
					ModTime:   t2,
				},
				// Deletion of an unrelated file outside our sync tree must NOT trigger full BFS.
				{
					RemoteID:  "gd-unrelated-deleted",
					ParentID:  "gd-some-other-drive-folder",
					Name:      "unrelated.bin",
					RelPath:   "",
					EntryType: "file",
					Deleted:   true,
				},
			}, "gdrive-token-2", false, nil
		case "gdrive-token-2":
			// Non-deleted item under an unknown parent MUST fall back to full BFS.
			return []provider.DeltaChange{
				{
					RemoteID:  "gd-orphan-file",
					ParentID:  "gd-unknown-parent-999",
					Name:      "orphan.txt",
					RelPath:   "",
					EntryType: "file",
					Size:      42,
					ModTime:   t2,
				},
			}, "gdrive-token-3", false, nil
		default:
			return nil, cursor, false, nil
		}
	}

	ignore := NewIgnoreMatcher(DefaultIgnoreRules())

	// Step 1: Initial BFS populates RemoteParentID on every RemoteEntry.
	snap1, cur1, err := ScanRemote(ctx, backend, ignore, nil, "", false)
	if err != nil {
		t.Fatalf("ScanRemote initial BFS: %v", err)
	}
	if cur1 != "gdrive-token-1" {
		t.Fatalf("cur1 = %q, want gdrive-token-1", cur1)
	}
	if got := snap1["welcome.txt"].RemoteParentID; got != rootParentID {
		t.Fatalf("welcome.txt RemoteParentID = %q, want %q", got, rootParentID)
	}
	if got := snap1["archive/old.txt"].RemoteParentID; got != "gd-dir-existing" {
		t.Fatalf("archive/old.txt RemoteParentID = %q, want gd-dir-existing", got)
	}

	// Reset List counter before incremental delta pass.
	backend.listCalls.Store(0)

	// Step 2: Incremental delta must reconstruct all nested paths with 0 BFS List calls!
	snap2, cur2, err := ScanRemote(ctx, backend, ignore, snap1, cur1, false)
	if err != nil {
		t.Fatalf("ScanRemote delta pass: %v", err)
	}
	if cur2 != "gdrive-token-2" {
		t.Fatalf("cur2 = %q, want gdrive-token-2", cur2)
	}
	if gotLists := backend.listCalls.Load(); gotLists != 0 {
		t.Fatalf("expected 0 BFS List fallback calls, got %d", gotLists)
	}

	proj, ok := snap2["projects"]
	if !ok || proj.EntryType != EntryDir || proj.RemoteID != "gd-dir-projects" || proj.RemoteParentID != rootParentID {
		t.Fatalf("unexpected projects entry: %+v (ok=%v)", proj, ok)
	}
	sub, ok := snap2["projects/2026"]
	if !ok || sub.EntryType != EntryDir || sub.RemoteID != "gd-dir-2026" || sub.RemoteParentID != "gd-dir-projects" {
		t.Fatalf("unexpected projects/2026 entry: %+v (ok=%v)", sub, ok)
	}
	rep, ok := snap2["projects/2026/report.pdf"]
	if !ok || rep.EntryType != EntryFile || rep.RemoteID != "gd-file-report" || rep.RemoteParentID != "gd-dir-2026" || rep.Size != 2048 || rep.Hash != "deadbeef" {
		t.Fatalf("unexpected projects/2026/report.pdf entry: %+v (ok=%v)", rep, ok)
	}
	if _, stillOld := snap2["archive/old.txt"]; stillOld {
		t.Fatalf("expected archive/old.txt moved away after ParentID+Name delta")
	}
	mig, ok := snap2["projects/2026/migrated.txt"]
	if !ok || mig.RemoteID != "gd-file-old" || mig.RemoteParentID != "gd-dir-2026" {
		t.Fatalf("unexpected migrated entry: %+v (ok=%v)", mig, ok)
	}

	// Step 3: Unresolvable non-deleted parent triggers full BFS fallback.
	_, _, err = ScanRemote(ctx, backend, ignore, snap2, cur2, false)
	if err != nil {
		t.Fatalf("ScanRemote orphan fallback: %v", err)
	}
	if gotLists := backend.listCalls.Load(); gotLists == 0 {
		t.Fatalf("expected full BFS fallback when non-deleted change has unknown ParentID")
	}
}

// --- 2. Action Queue Persistence & Transient Single-File Retry ---

func TestExecutorActionQueueAndTransientRetry(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockActionQueueStore()
	backend := newCustomTestBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 1,
	})

	writeLocalFile(t, localRoot, "retry.txt", "retry-payload-ok")
	writeLocalFile(t, localRoot, "perm.txt", "permission-denied-payload")

	var retryAttempts atomic.Int32
	var permAttempts atomic.Int32
	backend.putFn = func(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
		switch remotePath {
		case "retry.txt":
			n := retryAttempts.Add(1)
			if n == 1 {
				return provider.RemoteEntry{}, errors.New("transient 503 service unavailable")
			}
			if n == 2 {
				return provider.RemoteEntry{}, &provider.RateLimitError{
					RetryAfter: 5 * time.Millisecond,
					Message:    "slow down",
				}
			}
			return backend.mockBackend.Put(ctx, remotePath, r, size, modTime)
		case "perm.txt":
			permAttempts.Add(1)
			return provider.RemoteEntry{}, os.ErrPermission
		default:
			return backend.mockBackend.Put(ctx, remotePath, r, size, modTime)
		}
	}

	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	exec.retryBaseBackoff = 5 * time.Millisecond

	task := TaskSpec{
		ID:          "task-retry",
		RemoteID:    "rem-1",
		LocalPath:   localRoot,
		RemotePath:  "/sync",
		Concurrency: 1,
	}
	run := &RunRecord{
		ID:     "run-retry-1",
		TaskID: task.ID,
	}
	diff := DiffResult{
		Actions: []Action{
			{
				Phase:     PhaseTransfer,
				Type:      ActionUpload,
				RelPath:   "retry.txt",
				EntryType: EntryFile,
				Size:      int64(len("retry-payload-ok")),
			},
			{
				Phase:     PhaseTransfer,
				Type:      ActionUpload,
				RelPath:   "perm.txt",
				EntryType: EntryFile,
				Size:      int64(len("permission-denied-payload")),
			},
		},
	}

	authExp, err := exec.Execute(context.Background(), task, run, backend, diff, nil, nil, nil)
	if authExp {
		t.Fatalf("unexpected authExpired=true")
	}
	if err == nil {
		t.Fatalf("expected error from non-retryable perm.txt failure")
	}

	// retry.txt must have retried twice and succeeded on the 3rd attempt.
	if got := retryAttempts.Load(); got != 3 {
		t.Fatalf("retry.txt put attempts = %d, want 3", got)
	}
	data, ok := backend.readFile("retry.txt")
	if !ok || string(data) != "retry-payload-ok" {
		t.Fatalf("remote retry.txt = %q (ok=%v), want retry-payload-ok", string(data), ok)
	}
	if run.UploadedCnt != 1 {
		t.Fatalf("run.UploadedCnt = %d, want 1", run.UploadedCnt)
	}

	// perm.txt returned os.ErrPermission -> MUST NOT retry (exactly 1 attempt).
	if got := permAttempts.Load(); got != 1 {
		t.Fatalf("perm.txt put attempts = %d, want 1 (os.ErrPermission must not retry)", got)
	}
	if run.FailedCnt != 1 {
		t.Fatalf("run.FailedCnt = %d, want 1", run.FailedCnt)
	}

	// Verify ActionQueueStore persistence and state transitions.
	store.qMu.Lock()
	defer store.qMu.Unlock()
	if len(store.inserted) != 2 {
		t.Fatalf("inserted sync_actions = %d, want 2", len(store.inserted))
	}
	retryID := store.inserted[0].ID
	permID := store.inserted[1].ID

	if store.lastState[retryID] != "done" {
		t.Fatalf("retry.txt final action state = %q, want done (updates=%+v)", store.lastState[retryID], store.updates)
	}
	if store.lastState[permID] != "failed" {
		t.Fatalf("perm.txt final action state = %q, want failed", store.lastState[permID])
	}
	if !strings.Contains(store.lastErr[permID], "permission") {
		t.Fatalf("perm.txt action error = %q, want permission error", store.lastErr[permID])
	}

	// Confirm "running" was recorded before "done" for retry.txt.
	var retryStates []string
	for _, u := range store.updates {
		if u.ActionID == retryID {
			retryStates = append(retryStates, u.State)
		}
	}
	if len(retryStates) != 2 || retryStates[0] != "running" || retryStates[1] != "done" {
		t.Fatalf("retry.txt state transitions = %v, want [running done]", retryStates)
	}
}

// --- 3. Byte-Resumable Atomic Download on Mid-Stream Drop ---

type truncatedErrorReader struct {
	data []byte
	pos  int
	err  error
}

func (r *truncatedErrorReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, r.err
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func (r *truncatedErrorReader) Close() error { return nil }

func TestDownloadWithoutHashRestartsAfterInterruption(t *testing.T) {
	root := t.TempDir()
	backend := newCustomTestBackend(provider.Capabilities{})
	const name = "archive.bin"
	const current = "new-data"
	backend.openFn = func(_ context.Context, _ string, offset int64) (io.ReadCloser, error) {
		if backend.openCalls.Load() == 1 {
			return &truncatedErrorReader{data: []byte("old-"), err: io.ErrUnexpectedEOF}, nil
		}
		return io.NopCloser(strings.NewReader(current[offset:])), nil
	}
	exec := NewExecutor(newMockStateStore(), nil, nil, nil, nil, nil)
	exec.retryBaseBackoff = time.Millisecond
	task := TaskSpec{ID: "task", LocalPath: root}
	run := &RunRecord{ID: "run", TaskID: task.ID}
	diff := DiffResult{Actions: []Action{{Phase: PhaseTransfer, Type: ActionDownload, RelPath: name}}}
	remote := map[string]RemoteEntry{name: {Size: int64(len(current)), EntryType: EntryFile}}
	if _, err := exec.Execute(context.Background(), task, run, backend, diff, nil, remote, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil || string(got) != current {
		t.Fatalf("download = %q, %v; want %q", got, err, current)
	}
}

func TestDownloadHashMismatchPreservesExistingFile(t *testing.T) {
	root := t.TempDir()
	backend := newCustomTestBackend(provider.Capabilities{PreferredHash: provider.HashMD5})
	const name = "archive.bin"
	writeLocalFile(t, root, name, "original")
	backend.seedFile(name, []byte("changed"), time.Now())
	exec := NewExecutor(newMockStateStore(), nil, nil, nil, nil, nil)
	exec.retryBaseBackoff = time.Millisecond
	task := TaskSpec{ID: "task", LocalPath: root}
	run := &RunRecord{ID: "run", TaskID: task.ID}
	diff := DiffResult{Actions: []Action{{Phase: PhaseTransfer, Type: ActionDownload, RelPath: name}}}
	expected := md5.Sum([]byte("planned"))
	remote := map[string]RemoteEntry{name: {Size: 7, EntryType: EntryFile, HashAlgo: "md5", Hash: hex.EncodeToString(expected[:])}}
	if _, err := exec.Execute(context.Background(), task, run, backend, diff, nil, remote, nil); err == nil {
		t.Error("download with a mismatched hash succeeded")
	}
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil || string(got) != "original" {
		t.Fatalf("original file = %q, %v", got, err)
	}
}

func TestBaiduPanDownloadListMD5Mismatch(t *testing.T) {
	const name, content = "archive.bin", "new-content"
	listSum, actualSum := md5.Sum([]byte("wrong-value")), md5.Sum([]byte(content))
	listMD5, actualMD5 := hex.EncodeToString(listSum[:]), hex.EncodeToString(actualSum[:])
	for _, tc := range []struct {
		name, id, sum string
		resume, valid bool
	}{
		{"verified by filemetas", "42", actualMD5, false, true},
		{"verified after resume", "42", actualMD5, true, true},
		{"different file", "43", actualMD5, false, false},
		{"unreliable metadata md5", "42", listMD5, false, true},
		{"missing filemetas", "", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeLocalFile(t, root, name, "original")
			backend := newCustomTestBackend(provider.DefaultCapabilities(provider.DriverBaiduPan))
			backend.openFn = func(_ context.Context, _ string, offset int64) (io.ReadCloser, error) {
				if tc.resume && backend.openCalls.Load() == 1 {
					return &truncatedErrorReader{data: []byte(content[:4]), err: io.ErrUnexpectedEOF}, nil
				}
				if tc.resume && offset != 4 {
					t.Errorf("resumed at %d, want 4", offset)
				}
				rc := io.NopCloser(strings.NewReader(content[offset:]))
				if tc.sum == "" {
					return rc, nil
				}
				return &provider.BaiduPanDownload{ReadCloser: rc, RemoteID: tc.id, MD5: tc.sum}, nil
			}
			store := newMockStateStore()
			exec := NewExecutor(store, nil, nil, nil, nil, nil)
			exec.retryBaseBackoff = time.Millisecond
			task := TaskSpec{ID: "task", LocalPath: root, RemoteDriver: string(provider.DriverBaiduPan)}
			run := &RunRecord{ID: "run", TaskID: task.ID}
			diff := DiffResult{Actions: []Action{{Phase: PhaseTransfer, Type: ActionDownload, RelPath: name}}}
			remote := map[string]RemoteEntry{name: {RemoteID: "42", Size: int64(len(content)), EntryType: EntryFile, HashAlgo: "md5", Hash: listMD5}}
			_, err := exec.Execute(context.Background(), task, run, backend, diff, nil, remote, nil)
			if (err == nil) != tc.valid {
				t.Errorf("download error = %v, want success = %v", err, tc.valid)
			}
			wantCalls := int32(1)
			if tc.resume {
				wantCalls++
			}
			if got := backend.openCalls.Load(); got != wantCalls {
				t.Errorf("download attempts = %d, want %d", got, wantCalls)
			}
			want := "original"
			if tc.valid {
				want = content
				baseline, _ := store.LoadBaseline(context.Background(), task.ID)
				state, _ := classifyRemoteFile(remote[name], baseline[name], ProviderCaps{})
				loc := LocalEntry{
					RelPath: name, EntryType: EntryFile, Size: int64(len(content)),
					HashAlgo: "md5", Hash: actualMD5,
					ModTimeNs: baseline[name].LocalModTimeNs, Dev: baseline[name].LocalDev, Ino: baseline[name].LocalIno,
				}
				localState, _ := classifyLocalFile(loc, baseline[name], ProviderCaps{})
				if state != sideUnchanged || localState != sideUnchanged ||
					baseline[name].LocalHash != actualMD5 || baseline[name].RemoteHash != listMD5 {
					t.Errorf("unexpected baseline after download: %+v (remote=%v local=%v)", baseline[name], state, localState)
				}
			}
			if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != want {
				t.Fatalf("download = %q, %v; want %q", got, err, want)
			}
		})
	}
}

func TestFailedTransferSkipsDeletions(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "old.txt", "original")
	backend := newCustomTestBackend(provider.Capabilities{})
	backend.openFn = func(context.Context, string, int64) (io.ReadCloser, error) {
		return nil, provider.ErrNotFound
	}
	exec := NewExecutor(newMockStateStore(), nil, nil, nil, nil, nil)
	exec.retryBaseBackoff = time.Millisecond
	task := TaskSpec{ID: "task", LocalPath: root}
	run := &RunRecord{ID: "run", TaskID: task.ID}
	diff := DiffResult{Actions: []Action{
		{Phase: PhaseTransfer, Type: ActionDownload, RelPath: "new.txt", EntryType: EntryFile},
		{Phase: PhaseDeleteFile, Type: ActionDeleteLocal, RelPath: "old.txt", EntryType: EntryFile},
	}}
	if _, err := exec.Execute(context.Background(), task, run, backend, diff, nil, nil, nil); err == nil {
		t.Error("expected transfer failure")
	}
	got, err := os.ReadFile(filepath.Join(root, "old.txt"))
	if err != nil || string(got) != "original" {
		t.Fatalf("original file = %q, %v", got, err)
	}
}

func TestRemoteDirectoryDeletionChecksUnfilteredChildren(t *testing.T) {
	root := t.TempDir()
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile("dir/ignored.txt", []byte("keep"), time.Now())
	ctx := context.Background()
	exec := NewExecutor(newMockStateStore(), nil, nil, nil, nil, nil)
	task := TaskSpec{ID: "task", LocalPath: root}
	run := &RunRecord{ID: "run", TaskID: task.ID}
	diff := DiffResult{Actions: []Action{{Phase: PhaseRmdir, Type: ActionDeleteRemote, RelPath: "dir", EntryType: EntryDir}}}
	if _, err := exec.Execute(ctx, task, run, backend, diff, nil, nil, nil); err == nil {
		t.Error("nonempty remote directory deletion was allowed")
	}
	if _, err := backend.Stat(ctx, "dir"); err != nil {
		t.Fatalf("remote directory was removed: %v", err)
	}
}

func TestDeletionPreservesFileReplacedAfterScan(t *testing.T) {
	root := t.TempDir()
	const name = "report.txt"
	file := writeLocalFile(t, root, name, "first revision")
	ctx := context.Background()
	local, err := ScanLocal(ctx, root, nil, nil, provider.HashNone)
	if err != nil {
		t.Fatal(err)
	}
	replacement := writeLocalFile(t, root, "replacement", "other revision")
	if err := os.Rename(replacement, file); err != nil {
		t.Fatal(err)
	}
	exec := NewExecutor(newMockStateStore(), nil, nil, nil, nil, nil)
	task := TaskSpec{ID: "task", LocalPath: root}
	run := &RunRecord{ID: "run", TaskID: task.ID}
	diff := DiffResult{Actions: []Action{{Phase: PhaseDeleteFile, Type: ActionDeleteLocal, RelPath: name, EntryType: EntryFile}}}
	if _, err := exec.Execute(ctx, task, run, newMockBackend(provider.Capabilities{}), diff, local, nil, nil); err == nil {
		t.Error("deletion of a replaced file was allowed")
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "other revision" {
		t.Fatalf("replacement was not preserved: %q, %v", got, err)
	}
}

func TestMissingRemoteRootAfterRescanPreservesLocalFiles(t *testing.T) {
	root := t.TempDir()
	const name = "existing.txt"
	const body = "keep"
	file := writeLocalFile(t, root, name, body)
	fi, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	backend := newCustomTestBackend(provider.Capabilities{})
	backend.listFn = func(context.Context, string) ([]provider.RemoteEntry, error) { return nil, provider.ErrNotFound }
	store := newMockStateStore()
	store.addTask(TaskSpec{ID: "task", LocalPath: root, Mode: ModeDownloadOnly, DeletePolicy: DeletePropagate, Enabled: true})
	if err := store.BatchUpdateBaseline(ctx, "task", []BaselineEntry{{RelPath: name, Size: fi.Size(), LocalModTimeNs: fi.ModTime().UnixNano(), EntryType: EntryFile, RemoteSize: fi.Size()}}, nil); err != nil {
		t.Fatal(err)
	}
	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()
	runAndWait(t, sched, "task")
	if got, err := os.ReadFile(file); err != nil || string(got) != body {
		t.Errorf("file after missing remote root = %q, %v", got, err)
	}
	if run := store.lastRun(); run.Status != RunStatusFailed {
		t.Errorf("run status = %s, want %s", run.Status, RunStatusFailed)
	}
}

func TestDeltaBootstrapPrecedesFullListing(t *testing.T) {
	backend := newCustomTestBackend(provider.Capabilities{SupportsDelta: true})
	backend.listFn = func(context.Context, string) ([]provider.RemoteEntry, error) {
		return nil, nil
	}
	backend.deltaFn = func(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
		if backend.listCalls.Load() != 0 {
			t.Error("cursor acquired after full listing, leaving uncaptured changes")
		}
		return nil, "start", false, nil
	}
	if _, _, err := ScanRemote(context.Background(), backend, nil, nil, "", false); err != nil {
		t.Fatal(err)
	}
}

func TestStartupAndScanPreserveInterruptedSwap(t *testing.T) {
	root := t.TempDir()
	name := TempPrefix + "swap.20261127-180000.1"
	writeLocalFile(t, root, name, "only copy")
	sched := NewScheduler(newMockStateStore(), newMockBackend(provider.Capabilities{}), nil)
	sched.tasks["task"] = &taskRuntime{spec: TaskSpec{LocalPath: root}}
	sched.sweepStartupTempFiles(context.Background())
	if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != "only copy" {
		t.Errorf("swap data = %q, %v", got, err)
	}
	if _, err := ScanLocal(context.Background(), root, nil, nil, provider.HashNone); err == nil {
		t.Error("expected scan to stop on an unresolved swap")
	}
}

func TestScanLocalRejectsSymlinkRoot(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanLocal(context.Background(), alias, nil, nil, provider.HashNone); err == nil {
		t.Fatal("a symlink root was reported as a successfully scanned directory")
	}
}

func TestDownloadStaysWithinSyncRoot(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	if err := os.Symlink(other, filepath.Join(root, "sub")); err != nil {
		t.Fatal(err)
	}
	const path = "sub/download.txt"
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile(path, []byte("download"), time.Now())
	exec := NewExecutor(newMockStateStore(), nil, nil, nil, nil, nil)
	exec.retryBaseBackoff = time.Millisecond
	task := TaskSpec{ID: "task", LocalPath: root}
	run := &RunRecord{ID: "run", TaskID: task.ID}
	diff := DiffResult{Actions: []Action{{Phase: PhaseTransfer, Type: ActionDownload, RelPath: path, EntryType: EntryFile}}}
	if _, err := exec.Execute(context.Background(), task, run, backend, diff, nil, nil, nil); err == nil {
		t.Error("expected download to fail at the directory boundary")
	}
	if _, err := os.Stat(filepath.Join(other, "download.txt")); !os.IsNotExist(err) {
		t.Fatalf("file outside task folder: %v", err)
	}
}

func TestScanLocalPreservesWhitespaceInNames(t *testing.T) {
	root := t.TempDir()
	writeLocalFile(t, root, "report.txt", "first")
	writeLocalFile(t, root, "report.txt ", "second")
	entries, err := ScanLocal(context.Background(), root, nil, nil, provider.HashNone)
	if err != nil || entries["report.txt"].Size != 5 || entries["report.txt "].Size != 6 {
		t.Fatalf("distinct names were not preserved: %+v, %v", entries, err)
	}
}

func TestScanRemotePreservesWhitespaceAndRejectsAmbiguousPaths(t *testing.T) {
	ctx := context.Background()
	backend := newCustomTestBackend(provider.Capabilities{})
	backend.listFn = func(_ context.Context, dir string) ([]provider.RemoteEntry, error) {
		if dir == "" {
			return []provider.RemoteEntry{{Name: "report", RelPath: "report"}, {Name: "report ", RelPath: "report "}, {Name: "dir ", RelPath: "dir ", IsDir: true}}, nil
		}
		return []provider.RemoteEntry{{Name: "note", RelPath: dir + "/note"}}, nil
	}
	entries, _, err := ScanRemote(ctx, backend, nil, nil, "", false)
	if err != nil || len(entries) != 4 || entries["report "].RelPath != "report " || entries["dir /note"].RelPath != "dir /note" {
		t.Errorf("distinct remote paths were not preserved: %+v, %v", entries, err)
	}
	backend.listFn = func(context.Context, string) ([]provider.RemoteEntry, error) {
		return []provider.RemoteEntry{{Name: `dir\note`, RelPath: `dir\note`}}, nil
	}
	if _, _, err := ScanRemote(ctx, backend, nil, nil, "", false); err == nil {
		t.Error("a remote name containing a backslash should stop the scan")
	}
}

func TestExecutorResumableDownloadMidStreamDrop(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockActionQueueStore()
	backend := newCustomTestBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 1,
	})

	// Build a deterministic 64 KiB binary payload so every byte offset is distinct.
	payload := make([]byte, 64*1024)
	for i := range payload {
		payload[i] = byte((i*31 + 17) & 0xff)
	}
	half := len(payload) / 2
	expectedMD5Sum := md5.Sum(payload)
	expectedMD5 := hex.EncodeToString(expectedMD5Sum[:])
	modTime := time.Date(2026, 8, 10, 9, 30, 0, 0, time.UTC)

	backend.seedFile("videos/clip.bin", payload, modTime)

	var mu sync.Mutex
	var openOffsets []int64
	backend.openFn = func(_ context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
		mu.Lock()
		openOffsets = append(openOffsets, offset)
		callNum := len(openOffsets)
		mu.Unlock()

		if callNum == 1 {
			// Attempt 1: serve exactly 50% then drop abruptly with io.ErrUnexpectedEOF.
			return &truncatedErrorReader{
				data: payload[:half],
				err:  io.ErrUnexpectedEOF,
			}, nil
		}
		// Attempt 2+: honor byte offset cleanly.
		if offset < 0 || offset > int64(len(payload)) {
			return nil, errors.New("invalid resume offset")
		}
		return io.NopCloser(bytes.NewReader(payload[offset:])), nil
	}

	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	exec.retryBaseBackoff = 5 * time.Millisecond

	task := TaskSpec{
		ID:          "task-resume-dl",
		RemoteID:    "rem-1",
		LocalPath:   localRoot,
		RemotePath:  "/media",
		Concurrency: 1,
	}
	run := &RunRecord{
		ID:     "run-resume-1",
		TaskID: task.ID,
	}
	remoteSnap := map[string]RemoteEntry{
		"videos/clip.bin": {
			RelPath:   "videos/clip.bin",
			EntryType: EntryFile,
			RemoteID:  "file-clip",
			Size:      int64(len(payload)),
			ModTimeNs: modTime.UnixNano(),
			HashAlgo:  "md5",
			Hash:      expectedMD5,
		},
	}
	diff := DiffResult{
		Actions: []Action{
			{
				Phase:     PhaseTransfer,
				Type:      ActionDownload,
				RelPath:   "videos/clip.bin",
				EntryType: EntryFile,
				Size:      int64(len(payload)),
			},
		},
	}

	authExp, err := exec.Execute(context.Background(), task, run, backend, diff, nil, remoteSnap, nil)
	if authExp || err != nil {
		t.Fatalf("Execute failed: authExp=%v err=%v", authExp, err)
	}

	// Verify exact Open offsets: first 0, then 50% (half).
	mu.Lock()
	gotOffsets := append([]int64(nil), openOffsets...)
	mu.Unlock()
	if len(gotOffsets) != 2 || gotOffsets[0] != 0 || gotOffsets[1] != int64(half) {
		t.Fatalf("Open offsets = %v, want [0 %d]", gotOffsets, half)
	}

	// Verify downloaded file matches 100% byte-for-byte.
	gotData, err := os.ReadFile(filepath.Join(localRoot, "videos", "clip.bin"))
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if !bytes.Equal(gotData, payload) {
		t.Fatalf("downloaded payload mismatch (got %d bytes, want %d bytes)", len(gotData), len(payload))
	}

	// Verify baseline LocalHash is the FULL payload MD5 (not just the resumed second half!).
	baseline, _ := store.LoadBaseline(context.Background(), task.ID)
	be, ok := baseline["videos/clip.bin"]
	if !ok {
		t.Fatalf("expected baseline entry for videos/clip.bin")
	}
	if be.LocalHash != expectedMD5 {
		t.Fatalf("baseline LocalHash = %q, want full MD5 %q", be.LocalHash, expectedMD5)
	}
	if run.DownloadedCnt != 1 || run.BytesDown != int64(len(payload)) {
		t.Fatalf("run stats = DownloadedCnt=%d BytesDown=%d, want 1 / %d", run.DownloadedCnt, run.BytesDown, len(payload))
	}

	// Verify no leftover .opensync.tmp.* files remain.
	_ = filepath.WalkDir(localRoot, func(p string, d os.DirEntry, _ error) error {
		if d != nil && strings.HasPrefix(d.Name(), TempPrefix) {
			t.Errorf("leftover temp file after resumed download: %s", p)
		}
		return nil
	})

	// Crypt downloads can resume from a plaintext offset because the logical
	// size/hash are resolved through LogicalStatter instead of the ciphertext
	// metadata recorded in the remote snapshot.
	t.Run("CryptResumesAtPlaintextOffset", func(t *testing.T) {
		cryptRoot := t.TempDir()
		cryptStore := newMockStateStore()
		cryptBackend := newCustomTestBackend(provider.Capabilities{
			HasFileID:     true,
			PreferredHash: provider.HashMD5,
		})
		cryptPayload := []byte("encrypted-plaintext-stream-0123456789")
		cryptHalf := len(cryptPayload) / 2
		cryptBackend.logicalFn = func(context.Context, string, int64) (provider.LogicalFileInfo, error) {
			return provider.LogicalFileInfo{Size: int64(len(cryptPayload))}, nil
		}

		var cMu sync.Mutex
		var cOffsets []int64
		cryptBackend.openFn = func(_ context.Context, _ string, offset int64) (io.ReadCloser, error) {
			cMu.Lock()
			cOffsets = append(cOffsets, offset)
			n := len(cOffsets)
			cMu.Unlock()

			if n == 1 {
				if offset != 0 {
					return nil, errors.New("first attempt must start at zero")
				}
				return &truncatedErrorReader{data: cryptPayload[:cryptHalf], err: io.ErrUnexpectedEOF}, nil
			}
			if offset < 0 || int(offset) > len(cryptPayload) {
				return nil, errors.New("crypt offset out of range")
			}
			return io.NopCloser(bytes.NewReader(cryptPayload[offset:])), nil
		}

		cExec := NewExecutor(cryptStore, nil, nil, nil, nil, nil)
		cExec.retryBaseBackoff = 5 * time.Millisecond
		cTask := TaskSpec{
			ID:           "task-crypt-dl",
			RemoteID:     "rem-crypt",
			LocalPath:    cryptRoot,
			CryptEnabled: true,
			Concurrency:  1,
		}
		cRun := &RunRecord{ID: "run-crypt-1", TaskID: cTask.ID}
		cRemote := map[string]RemoteEntry{
			"secret.dat": {
				RelPath:   "secret.dat",
				EntryType: EntryFile,
				Size:      int64(len(cryptPayload) + 64), // ciphertext overhead
				ModTimeNs: modTime.UnixNano(),
			},
		}
		cDiff := DiffResult{
			Actions: []Action{
				{Phase: PhaseTransfer, Type: ActionDownload, RelPath: "secret.dat", EntryType: EntryFile},
			},
		}

		if aExp, cErr := cExec.Execute(context.Background(), cTask, cRun, cryptBackend, cDiff, nil, cRemote, nil); aExp || cErr != nil {
			t.Fatalf("crypt Execute failed: authExp=%v err=%v", aExp, cErr)
		}
		gotCrypt, err := os.ReadFile(filepath.Join(cryptRoot, "secret.dat"))
		if err != nil || !bytes.Equal(gotCrypt, cryptPayload) {
			t.Fatalf("crypt downloaded file mismatch: got %q err=%v", string(gotCrypt), err)
		}
		cMu.Lock()
		gotCOffsets := append([]int64(nil), cOffsets...)
		cMu.Unlock()
		if len(gotCOffsets) != 2 || gotCOffsets[0] != 0 || gotCOffsets[1] != int64(cryptHalf) {
			t.Fatalf("crypt Open offsets = %v, want [0 %d]", gotCOffsets, cryptHalf)
		}
	})
}

func TestCompressionDownloadResumesAndVerifiesPlaintextHash(t *testing.T) {
	localRoot := t.TempDir()
	backend := newCustomTestBackend(provider.Capabilities{PreferredHash: provider.HashMD5})
	payload := []byte("compressed-plaintext-stream-that-must-round-trip-across-resume")
	half := len(payload) / 2
	wantMD5 := md5.Sum(payload)
	backend.logicalFn = func(context.Context, string, int64) (provider.LogicalFileInfo, error) {
		return provider.LogicalFileInfo{
			Size:     int64(len(payload)),
			HashAlgo: provider.HashMD5,
			Hash:     hex.EncodeToString(wantMD5[:]),
		}, nil
	}

	var mu sync.Mutex
	var offsets []int64
	backend.openFn = func(_ context.Context, _ string, offset int64) (io.ReadCloser, error) {
		mu.Lock()
		offsets = append(offsets, offset)
		n := len(offsets)
		mu.Unlock()
		if n == 1 {
			return &truncatedErrorReader{data: payload[:half], err: io.ErrUnexpectedEOF}, nil
		}
		if offset < 0 || int(offset) > len(payload) {
			return nil, errors.New("compression offset out of range")
		}
		return io.NopCloser(bytes.NewReader(payload[offset:])), nil
	}

	exec := NewExecutor(newMockStateStore(), nil, nil, nil, nil, nil)
	exec.retryBaseBackoff = time.Millisecond
	task := TaskSpec{ID: "task-compress-dl", LocalPath: localRoot, CompressionEnabled: true, Concurrency: 1}
	run := &RunRecord{ID: "run-compress-1", TaskID: task.ID}
	remote := map[string]RemoteEntry{
		"doc.bin": {
			RelPath:   "doc.bin",
			EntryType: EntryFile,
			Size:      int64(len(payload) - 20), // stored compressed size differs from plaintext
			HashAlgo:  "md5",
			Hash:      "raw-compressed-hash-that-must-not-be-compared",
			ModTimeNs: time.Now().UnixNano(),
		},
	}
	diff := DiffResult{Actions: []Action{{Phase: PhaseTransfer, Type: ActionDownload, RelPath: "doc.bin", EntryType: EntryFile}}}
	if aExp, err := exec.Execute(context.Background(), task, run, backend, diff, nil, remote, nil); aExp || err != nil {
		t.Fatalf("compression Execute failed: authExp=%v err=%v", aExp, err)
	}
	got, err := os.ReadFile(filepath.Join(localRoot, "doc.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("compression download = %q, %v; want %q", string(got), err, string(payload))
	}
	mu.Lock()
	gotOffsets := append([]int64(nil), offsets...)
	mu.Unlock()
	if len(gotOffsets) != 2 || gotOffsets[0] != 0 || gotOffsets[1] != int64(half) {
		t.Fatalf("compression Open offsets = %v, want [0 %d]", gotOffsets, half)
	}
}

// --- 4. OneDrive Illegal Filename Pre-check ---

func TestExecutorOneDriveFilenamePrecheck(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockActionQueueStore()
	backend := newCustomTestBackend(provider.DefaultCapabilities(provider.DriverOneDrive))

	writeLocalFile(t, localRoot, "bad:file?.txt", "illegal-name-content")
	writeLocalFile(t, localRoot, "good.txt", "valid-content")
	writeLocalFile(t, localRoot, "conflict.txt", "local-conflict-content")

	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	exec.retryBaseBackoff = 5 * time.Millisecond

	task := TaskSpec{
		ID:          "task-od-guard",
		RemoteID:    "rem-od",
		LocalPath:   localRoot,
		RemotePath:  "/onedrive",
		Concurrency: 1,
	}
	run := &RunRecord{
		ID:     "run-od-1",
		TaskID: task.ID,
	}
	diff := DiffResult{
		Actions: []Action{
			{
				Phase:     PhaseMkdir,
				Type:      ActionMkdirRemote,
				RelPath:   "CON",
				EntryType: EntryDir,
			},
			{
				Phase:      PhaseMove,
				Type:       ActionMoveRemote,
				RelPath:    "good.txt",
				TargetPath: "dir/trailing.",
				EntryType:  EntryFile,
			},
			{
				Phase:     PhaseTransfer,
				Type:      ActionUpload,
				RelPath:   "bad:file?.txt",
				EntryType: EntryFile,
				Size:      int64(len("illegal-name-content")),
			},
			{
				Phase:      PhaseTransfer,
				Type:       ActionConflictKeepBoth,
				RelPath:    "conflict.txt",
				TargetPath: "conflict*.copy.txt",
				EntryType:  EntryFile,
			},
		},
	}

	authExp, err := exec.Execute(context.Background(), task, run, backend, diff, nil, nil, nil)
	if authExp {
		t.Fatalf("unexpected authExpired=true")
	}
	if err == nil {
		t.Fatalf("expected OneDrive filename validation error")
	}
	if !strings.Contains(err.Error(), "OneDrive 不支持的文件名") {
		t.Fatalf("error = %q, want Chinese OneDrive filename error", err.Error())
	}

	// Zero remote backend calls must have been made — every illegal action failed immediately before touching backend!
	if got := backend.putCalls.Load(); got != 0 {
		t.Fatalf("backend Put calls = %d, want 0", got)
	}
	if got := backend.mkdirCalls.Load(); got != 0 {
		t.Fatalf("backend Mkdir calls = %d, want 0", got)
	}
	if got := backend.moveCalls.Load(); got != 0 {
		t.Fatalf("backend Move calls = %d, want 0", got)
	}
	if run.FailedCnt != 4 {
		t.Fatalf("run.FailedCnt = %d, want 4", run.FailedCnt)
	}

	// Conflict local file must remain untouched because pre-check ran BEFORE local rename!
	if _, statErr := os.Stat(filepath.Join(localRoot, "conflict.txt")); statErr != nil {
		t.Fatalf("conflict.txt should not have been renamed before OneDrive pre-check: %v", statErr)
	}

	// Verify every action was persisted as failed with the clear Chinese error.
	store.qMu.Lock()
	if len(store.inserted) != 4 {
		store.qMu.Unlock()
		t.Fatalf("inserted actions = %d, want 4", len(store.inserted))
	}
	for _, rec := range store.inserted {
		if store.lastState[rec.ID] != "failed" {
			st := store.lastState[rec.ID]
			store.qMu.Unlock()
			t.Fatalf("action %q state = %q, want failed", rec.RelPath, st)
		}
		if !strings.Contains(store.lastErr[rec.ID], "OneDrive 不支持的文件名") {
			em := store.lastErr[rec.ID]
			store.qMu.Unlock()
			t.Fatalf("action %q error = %q, want OneDrive Chinese message", rec.RelPath, em)
		}
	}
	store.qMu.Unlock()

	// Verify a valid filename on OneDrive still uploads cleanly in 1 Put call.
	run2 := &RunRecord{ID: "run-od-2", TaskID: task.ID}
	diff2 := DiffResult{
		Actions: []Action{
			{Phase: PhaseTransfer, Type: ActionUpload, RelPath: "good.txt", EntryType: EntryFile, Size: int64(len("valid-content"))},
		},
	}
	if aExp, err2 := exec.Execute(context.Background(), task, run2, backend, diff2, nil, nil, nil); aExp || err2 != nil {
		t.Fatalf("valid OneDrive upload failed: authExp=%v err=%v", aExp, err2)
	}
	if got := backend.putCalls.Load(); got != 1 {
		t.Fatalf("expected 1 Put call for valid file, got %d", got)
	}
}

// --- 5. Seekable RateLimitedReader + teeReadSeeker (Zero-Spill Upload) ---

func TestRateLimitedTeeReadSeekerPreservesSeek(t *testing.T) {
	payload := bytes.Repeat([]byte("QuarkZeroSpillPayload-0123456789!"), 1024) // ~33 KiB
	wantSum := md5.Sum(payload)
	wantMD5 := hex.EncodeToString(wantSum[:])
	emptySum := md5.Sum(nil)
	emptyMD5 := hex.EncodeToString(emptySum[:])

	var progressTotal int64
	rl := NewRateLimitedReader(context.Background(), bytes.NewReader(payload), nil, nil, func(delta int64) {
		progressTotal += delta
	})
	hasher := md5.New()
	var rs io.ReadSeeker = newTeeReadSeeker(rl, hasher)

	// Pass 1: Pre-upload hash pass (simulating Quark hashAndPrepareReplay).
	startPos, err := rs.Seek(0, io.SeekCurrent)
	if err != nil || startPos != 0 {
		t.Fatalf("initial Seek(0, SeekCurrent) = %d, %v; want 0, nil", startPos, err)
	}
	pass1Bytes, err := io.ReadAll(rs)
	if err != nil {
		t.Fatalf("pass1 ReadAll: %v", err)
	}
	if !bytes.Equal(pass1Bytes, payload) {
		t.Fatalf("pass1 bytes mismatch")
	}
	if got := hex.EncodeToString(hasher.Sum(nil)); got != wantMD5 {
		t.Fatalf("pass1 hash = %s, want %s", got, wantMD5)
	}
	if progressTotal != int64(len(payload)) {
		t.Fatalf("progress after pass1 = %d, want %d", progressTotal, len(payload))
	}

	// Rewind to 0: must reset hash cleanly and delegate Seek to underlying reader.
	rewound, err := rs.Seek(0, io.SeekStart)
	if err != nil || rewound != 0 {
		t.Fatalf("Seek(0, SeekStart) = %d, %v; want 0, nil", rewound, err)
	}
	if gotAfterReset := hex.EncodeToString(hasher.Sum(nil)); gotAfterReset != emptyMD5 {
		t.Fatalf("hash right after Seek(0, SeekStart) = %s, want empty MD5 %s", gotAfterReset, emptyMD5)
	}

	// Pass 2: Actual upload pass. Hash must equal MD5(payload) (NOT doubled),
	// and progressTotal must remain len(payload) (NOT 2x!).
	pass2Bytes, err := io.ReadAll(rs)
	if err != nil {
		t.Fatalf("pass2 ReadAll: %v", err)
	}
	if !bytes.Equal(pass2Bytes, payload) {
		t.Fatalf("pass2 bytes mismatch")
	}
	if got := hex.EncodeToString(hasher.Sum(nil)); got != wantMD5 {
		t.Fatalf("pass2 hash = %s, want %s", got, wantMD5)
	}
	if progressTotal != int64(len(payload)) {
		t.Fatalf("progress after rewind+pass2 = %d, want %d (must not double-count)", progressTotal, len(payload))
	}

	// Verify non-seekable underlying reader returns an error on Seek.
	nonSeek := NewRateLimitedReader(context.Background(), io.NopCloser(bytes.NewReader(payload)), nil, nil, nil)
	if _, err := nonSeek.Seek(0, io.SeekStart); err == nil {
		t.Fatalf("expected error calling Seek on non-seekable underlying reader")
	}

	// Verify Executor.uploadFile passes an io.ReadSeeker end-to-end to Backend.Put
	// and preserves LocalHash even if the backend rewinds and rapid-uploads without re-reading.
	localRoot := t.TempDir()
	store := newMockStateStore()
	writeLocalFile(t, localRoot, "large.bin", string(payload))

	var sawReadSeeker atomic.Bool
	backend := newCustomTestBackend(provider.DefaultCapabilities(provider.DriverQuark))
	backend.putFn = func(_ context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
		rsPut, ok := r.(io.ReadSeeker)
		if !ok {
			return provider.RemoteEntry{}, errors.New("expected io.ReadSeeker passed to Backend.Put")
		}
		sawReadSeeker.Store(true)

		// Pre-hash pass then rewind to 0 and simulate rapid upload (do NOT read a second time).
		h := md5.New()
		n, copyErr := io.Copy(h, rsPut)
		if copyErr != nil {
			return provider.RemoteEntry{}, copyErr
		}
		if _, seekErr := rsPut.Seek(0, io.SeekStart); seekErr != nil {
			return provider.RemoteEntry{}, seekErr
		}
		return provider.RemoteEntry{
			RemoteID: "quark-fid-rapid",
			Name:     path.Base(remotePath),
			RelPath:  remotePath,
			Size:     n,
			ModTime:  modTime,
			HashAlgo: provider.HashMD5,
			Hash:     hex.EncodeToString(h.Sum(nil)),
		}, nil
	}

	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	task := TaskSpec{ID: "task-seek-up", RemoteID: "rem-quark", LocalPath: localRoot, Concurrency: 1}
	run := &RunRecord{ID: "run-seek-1", TaskID: task.ID}
	diff := DiffResult{
		Actions: []Action{
			{Phase: PhaseTransfer, Type: ActionUpload, RelPath: "large.bin", EntryType: EntryFile, Size: int64(len(payload))},
		},
	}

	if aExp, err := exec.Execute(context.Background(), task, run, backend, diff, nil, nil, nil); aExp || err != nil {
		t.Fatalf("Execute seekable upload failed: authExp=%v err=%v", aExp, err)
	}
	if !sawReadSeeker.Load() {
		t.Fatalf("Backend.Put did not receive io.ReadSeeker")
	}
	bl, _ := store.LoadBaseline(context.Background(), task.ID)
	if got := bl["large.bin"].LocalHash; got != wantMD5 {
		t.Fatalf("baseline LocalHash after rapid-upload rewind = %q, want %q", got, wantMD5)
	}
}

// --- 6. Cross-Restart Upload Resume Dir Plumbing ---

func TestExecutorUploadResumeDirPlumbing(t *testing.T) {
	t.Run("NonCryptPassesResumePathAndCleansResidualState", func(t *testing.T) {
		localRoot := t.TempDir()
		resumeDir := filepath.Join(t.TempDir(), "upload-resume")
		writeLocalFile(t, localRoot, "docs/video.bin", "plain-upload-payload")

		store := newMockStateStore()
		backend := newCustomTestBackend(provider.DefaultCapabilities(provider.DriverQuark))

		var observedPath string
		backend.putFn = func(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
			observedPath = provider.UploadResumePathFromContext(ctx)
			if observedPath == "" {
				return provider.RemoteEntry{}, errors.New("expected non-empty upload resume path")
			}
			// Simulate a backend leaving a residual resume state file on disk.
			if err := os.WriteFile(observedPath, []byte(`{"parts":[{"part_number":1}]}`), 0o600); err != nil {
				return provider.RemoteEntry{}, err
			}
			return backend.mockBackend.Put(ctx, remotePath, r, size, modTime)
		}

		exec := NewExecutor(store, nil, nil, nil, nil, nil, ExecutorConfig{UploadResumeDir: resumeDir})
		task := TaskSpec{
			ID:           "task-resume-plain",
			RemoteID:     "rem-quark",
			LocalPath:    localRoot,
			CryptEnabled: false,
			Concurrency:  1,
		}
		run := &RunRecord{ID: "run-1", TaskID: task.ID}
		diff := DiffResult{
			Actions: []Action{
				{Phase: PhaseTransfer, Type: ActionUpload, RelPath: "docs/video.bin", EntryType: EntryFile},
			},
		}

		if aExp, err := exec.Execute(context.Background(), task, run, backend, diff, nil, nil, nil); aExp || err != nil {
			t.Fatalf("Execute failed: authExp=%v err=%v", aExp, err)
		}
		if observedPath == "" || !strings.HasPrefix(observedPath, resumeDir) || !strings.HasSuffix(observedPath, ".json") {
			t.Fatalf("unexpected upload resume path: %q (dir=%q)", observedPath, resumeDir)
		}
		if _, err := os.Stat(observedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected residual resume state file deleted after successful upload, stat err=%v", err)
		}
	})

	t.Run("CryptEnabledPassesEmptyResumePath", func(t *testing.T) {
		localRoot := t.TempDir()
		resumeDir := filepath.Join(t.TempDir(), "upload-resume-crypt")
		writeLocalFile(t, localRoot, "secret.bin", "encrypted-upload-payload")

		store := newMockStateStore()
		backend := newCustomTestBackend(provider.DefaultCapabilities(provider.DriverQuark))

		var observedPath string
		backend.putFn = func(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
			observedPath = provider.UploadResumePathFromContext(ctx)
			return backend.mockBackend.Put(ctx, remotePath, r, size, modTime)
		}

		exec := NewExecutor(store, nil, nil, nil, nil, nil, ExecutorConfig{UploadResumeDir: resumeDir})
		task := TaskSpec{
			ID:           "task-resume-crypt",
			RemoteID:     "rem-crypt",
			LocalPath:    localRoot,
			CryptEnabled: true,
			Concurrency:  1,
		}
		run := &RunRecord{ID: "run-crypt", TaskID: task.ID}
		diff := DiffResult{
			Actions: []Action{
				{Phase: PhaseTransfer, Type: ActionUpload, RelPath: "secret.bin", EntryType: EntryFile},
			},
		}

		if aExp, err := exec.Execute(context.Background(), task, run, backend, diff, nil, nil, nil); aExp || err != nil {
			t.Fatalf("crypt Execute failed: authExp=%v err=%v", aExp, err)
		}
		if observedPath != "" {
			t.Fatalf("crypt-enabled upload must receive empty resume path, got %q", observedPath)
		}
	})

	t.Run("CancelledUploadPreservesStateFileForRetry", func(t *testing.T) {
		localRoot := t.TempDir()
		resumeDir := filepath.Join(t.TempDir(), "upload-resume-cancel")
		writeLocalFile(t, localRoot, "big/archive.tar", "cancelled-then-resumed-payload")

		store := newMockStateStore()
		backend := newCustomTestBackend(provider.DefaultCapabilities(provider.DriverQuark))

		exec := NewExecutor(store, nil, nil, nil, nil, nil, ExecutorConfig{UploadResumeDir: resumeDir})
		exec.retryBaseBackoff = time.Millisecond

		task := TaskSpec{
			ID:           "task-resume-cancel",
			RemoteID:     "rem-quark",
			LocalPath:    localRoot,
			CryptEnabled: false,
			Concurrency:  1,
		}
		diff := DiffResult{
			Actions: []Action{
				{Phase: PhaseTransfer, Type: ActionUpload, RelPath: "big/archive.tar", EntryType: EntryFile},
			},
		}

		// Run 1: backend persists state and run is cancelled mid-upload.
		run1Ctx, cancelRun1 := context.WithCancel(context.Background())
		var pathRun1 string
		backend.putFn = func(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
			pathRun1 = provider.UploadResumePathFromContext(ctx)
			if pathRun1 == "" {
				return provider.RemoteEntry{}, errors.New("missing resume path on run 1")
			}
			if err := os.WriteFile(pathRun1, []byte(`{"upload_id":"u1","parts":[1]}`), 0o600); err != nil {
				return provider.RemoteEntry{}, err
			}
			cancelRun1()
			return provider.RemoteEntry{}, context.Canceled
		}

		run1 := &RunRecord{ID: "run-cancel-1", TaskID: task.ID}
		if _, err := exec.Execute(run1Ctx, task, run1, backend, diff, nil, nil, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on run 1, got %v", err)
		}
		preserved, err := os.ReadFile(pathRun1)
		if err != nil {
			t.Fatalf("expected resume state file preserved after cancellation: %v", err)
		}
		if string(preserved) != `{"upload_id":"u1","parts":[1]}` {
			t.Fatalf("unexpected preserved resume state: %q", string(preserved))
		}

		// Run 2: retry receives the exact same deterministic path, sees preserved state, completes, and removes it.
		var pathRun2 string
		var sawPreservedState bool
		backend.putFn = func(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
			pathRun2 = provider.UploadResumePathFromContext(ctx)
			if data, readErr := os.ReadFile(pathRun2); readErr == nil && string(data) == `{"upload_id":"u1","parts":[1]}` {
				sawPreservedState = true
			}
			return backend.mockBackend.Put(ctx, remotePath, r, size, modTime)
		}

		run2 := &RunRecord{ID: "run-cancel-2", TaskID: task.ID}
		if aExp, err := exec.Execute(context.Background(), task, run2, backend, diff, nil, nil, nil); aExp || err != nil {
			t.Fatalf("retry Execute failed: authExp=%v err=%v", aExp, err)
		}
		if pathRun2 != pathRun1 {
			t.Fatalf("resume path not deterministic across retries: run1=%q run2=%q", pathRun1, pathRun2)
		}
		if !sawPreservedState {
			t.Fatalf("retry upload did not observe preserved resume state at %q", pathRun2)
		}
		if _, err := os.Stat(pathRun2); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected resume state file cleaned up after retry completion, stat err=%v", err)
		}
	})

	t.Run("CryptResumePlumbsSpoolAndPreservesStateAcrossRuns", func(t *testing.T) {
		localRoot := t.TempDir()
		resumeDir := filepath.Join(t.TempDir(), "upload-resume-crypt")
		writeLocalFile(t, localRoot, "big/secret.bin", strings.Repeat("ciphertext-source", 512))

		store := newMockStateStore()
		backend := newCustomTestBackend(provider.Capabilities{PreferredHash: provider.HashNone})
		backend.cryptResumeSupported = true

		var run1Spool, run1State string
		var cancelRun1 context.CancelFunc
		backend.putCryptResumableFn = func(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time, spoolPath, statePath string) (provider.RemoteEntry, error) {
			run1Spool, run1State = spoolPath, statePath
			if got := provider.UploadResumePathFromContext(ctx); got != statePath {
				return provider.RemoteEntry{}, errors.New("resume context path does not match spool state path")
			}
			if err := os.WriteFile(statePath, []byte(`{"resumed":true}`), 0o600); err != nil {
				return provider.RemoteEntry{}, err
			}
			if err := os.WriteFile(spoolPath, []byte("ciphertext-spool"), 0o600); err != nil {
				return provider.RemoteEntry{}, err
			}
			cancelRun1()
			return provider.RemoteEntry{}, context.Canceled
		}

		task := TaskSpec{
			ID:           "task-crypt-resume",
			RemoteID:     "rem-s3",
			LocalPath:    localRoot,
			CryptEnabled: true,
			Concurrency:  1,
		}
		diff := DiffResult{
			Actions: []Action{
				{Phase: PhaseTransfer, Type: ActionUpload, RelPath: "big/secret.bin", EntryType: EntryFile},
			},
		}
		exec := NewExecutor(store, nil, nil, nil, nil, nil, ExecutorConfig{UploadResumeDir: resumeDir})
		exec.retryBaseBackoff = time.Millisecond

		run1Ctx, cancel1 := context.WithCancel(context.Background())
		cancelRun1 = cancel1
		defer cancelRun1()
		run1 := &RunRecord{ID: "run-crypt-1", TaskID: task.ID}
		if _, err := exec.Execute(run1Ctx, task, run1, backend, diff, nil, nil, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on run 1, got %v", err)
		}
		if run1Spool == "" || run1State == "" || run1Spool != run1State+".cipher" {
			t.Fatalf("unexpected crypt resume paths: spool=%q state=%q", run1Spool, run1State)
		}
		if !strings.HasPrefix(run1Spool, resumeDir) || !strings.HasPrefix(run1State, resumeDir) {
			t.Fatalf("crypt resume paths not under upload resume dir: spool=%q state=%q", run1Spool, run1State)
		}
		if _, err := os.Stat(run1State); err != nil {
			t.Fatalf("crypt resume state not preserved after cancellation: %v", err)
		}
		if _, err := os.Stat(run1Spool); err != nil {
			t.Fatalf("crypt spool not preserved after cancellation: %v", err)
		}

		var run2Spool, run2State string
		var sawState bool
		backend.putCryptResumableFn = func(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time, spoolPath, statePath string) (provider.RemoteEntry, error) {
			run2Spool, run2State = spoolPath, statePath
			if data, err := os.ReadFile(statePath); err == nil && string(data) == `{"resumed":true}` {
				sawState = true
			}
			return backend.mockBackend.Put(ctx, remotePath, r, size, modTime)
		}
		run2 := &RunRecord{ID: "run-crypt-2", TaskID: task.ID}
		if aExp, err := exec.Execute(context.Background(), task, run2, backend, diff, nil, nil, nil); aExp || err != nil {
			t.Fatalf("crypt retry Execute failed: authExp=%v err=%v", aExp, err)
		}
		if run2Spool != run1Spool || run2State != run1State {
			t.Fatalf("crypt resume paths not deterministic: run1=(%q,%q) run2=(%q,%q)", run1Spool, run1State, run2Spool, run2State)
		}
		if !sawState {
			t.Fatalf("retry upload did not observe preserved crypt resume state")
		}
		if _, err := os.Stat(run2State); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("crypt resume state not cleaned up after success: %v", err)
		}
		if _, err := os.Stat(run2Spool); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("crypt spool not cleaned up after success: %v", err)
		}
	})
}
