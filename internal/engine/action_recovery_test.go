package engine

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type actionDeltaQueueStore struct {
	*mockActionQueueStore
	localReplaceCalls  atomic.Int32
	remoteReplaceCalls atomic.Int32
}

var _ TreeDeltaStore = (*actionDeltaQueueStore)(nil)

func newActionDeltaQueueStore() *actionDeltaQueueStore {
	return &actionDeltaQueueStore{mockActionQueueStore: newMockActionQueueStore()}
}

func (s *actionDeltaQueueStore) ResetTaskSyncState(ctx context.Context, taskID string) error {
	if err := s.mockStateStore.UpdateTaskCursor(ctx, taskID, ""); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.localTrees, taskID)
	delete(s.remoteTrees, taskID)
	return nil
}

func (s *actionDeltaQueueStore) ReplaceLocalTree(ctx context.Context, taskID string, entries map[string]LocalEntry) error {
	s.localReplaceCalls.Add(1)
	return s.mockStateStore.ReplaceLocalTree(ctx, taskID, entries)
}

func (s *actionDeltaQueueStore) ReplaceRemoteTree(ctx context.Context, taskID string, entries map[string]RemoteEntry) error {
	s.remoteReplaceCalls.Add(1)
	return s.mockStateStore.ReplaceRemoteTree(ctx, taskID, entries)
}

func (s *actionDeltaQueueStore) ApplyLocalTreeDelta(ctx context.Context, taskID string, upserts []LocalEntry, deletes []string) error {
	s.mu.Lock()
	if s.localTrees[taskID] == nil {
		s.localTrees[taskID] = make(map[string]LocalEntry)
	}
	for _, rel := range deletes {
		delete(s.localTrees[taskID], rel)
	}
	for _, entry := range upserts {
		s.localTrees[taskID][entry.RelPath] = entry
	}
	s.mu.Unlock()
	return nil
}

func (s *actionDeltaQueueStore) ApplyRemoteTreeDelta(ctx context.Context, taskID string, upserts []RemoteEntry, deletes []string) error {
	s.mu.Lock()
	if s.remoteTrees[taskID] == nil {
		s.remoteTrees[taskID] = make(map[string]RemoteEntry)
	}
	for _, rel := range deletes {
		delete(s.remoteTrees[taskID], rel)
	}
	for _, entry := range upserts {
		s.remoteTrees[taskID][entry.RelPath] = entry
	}
	s.mu.Unlock()
	return nil
}

func resumeTestCaps() provider.Capabilities {
	return provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5}
}

func newResumeTestTask(root string) TaskSpec {
	return TaskSpec{
		ID: "task-resume", RemoteID: "remote", LocalPath: root,
		RemotePath: "/", Mode: ModeBidirectional, ConflictPolicy: ConflictKeepBothRenameLocal,
		Enabled: true,
	}
}

func localEntryAt(t *testing.T, root, rel string) LocalEntry {
	t.Helper()
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("stat local %q: %v", rel, err)
	}
	dev, ino := extractDevIno(info)
	return LocalEntry{
		RelPath: rel, EntryType: EntryFile, Size: info.Size(),
		ModTimeNs: info.ModTime().UnixNano(), Dev: dev, Ino: ino,
	}
}

func remoteEntryAt(t *testing.T, backend interface {
	Stat(context.Context, string) (provider.RemoteEntry, error)
}, rel string) RemoteEntry {
	t.Helper()
	st, err := backend.Stat(context.Background(), rel)
	if err != nil {
		t.Fatalf("stat remote %q: %v", rel, err)
	}
	return remoteEntryFromProvider(rel, st)
}

func baselineFrom(rel string, l LocalEntry, r RemoteEntry) BaselineEntry {
	return BaselineEntry{
		RelPath: rel, EntryType: EntryFile, Size: l.Size,
		LocalModTimeNs: l.ModTimeNs, LocalDev: l.Dev, LocalIno: l.Ino,
		LocalHashAlgo: l.HashAlgo, LocalHash: l.Hash,
		RemoteID: r.RemoteID, RemoteSize: r.Size, RemoteModTimeNs: r.ModTimeNs,
		RemoteHashAlgo: r.HashAlgo, RemoteHash: r.Hash, RemoteETag: r.ETag, SyncedAt: 1,
	}
}

func insertResumeAction(t *testing.T, store *mockActionQueueStore, a Action, steps map[string]bool) int64 {
	t.Helper()
	ids, err := store.InsertSyncActions(context.Background(), "run-resume", "task-resume", []ActionRecord{{
		RunID: "run-resume", TaskID: "task-resume", Phase: int(a.Phase), ActionType: string(a.Type),
		RelPath: a.RelPath, TargetPath: a.TargetPath, EntryType: string(a.EntryType), Size: a.Size,
		State: "pending", ProgressJSON: marshalActionCheckpoint(a, steps),
	}})
	if err != nil || len(ids) != 1 {
		t.Fatalf("insert resume action: ids=%v err=%v", ids, err)
	}
	return ids[0]
}

func actionState(t *testing.T, store *mockActionQueueStore, id int64) string {
	t.Helper()
	store.qMu.Lock()
	defer store.qMu.Unlock()
	return store.lastState[id]
}

func conflictResumeAction(rel, copyPath string, localSize, remoteSize int64) Action {
	return Action{
		Phase: PhaseTransfer, Type: ActionConflictKeepBoth, RelPath: rel, TargetPath: copyPath,
		EntryType: EntryFile, Size: localSize, LocalSideEntryType: EntryFile,
		RemoteSideEntryType: EntryFile, RemoteSize: remoteSize,
	}
}

func openTestRoot(t *testing.T, root string) *os.Root {
	t.Helper()
	r, err := openLocalRoot(root)
	if err != nil {
		t.Fatalf("open local root: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func fileContent(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return string(data)
}

func TestResumeConflictAfterRenameCheckpoint(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	rel := "docs/report.txt"
	copyPath := "docs/report (冲突副本).txt"
	writeLocalFile(t, root, rel, "local-edit")
	backend := newMockBackend(resumeTestCaps())
	backend.seedFile(rel, []byte("remote-edit"), time.Unix(1700000000, 0))

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	baseline := map[string]BaselineEntry{rel: baselineFrom(rel, localBefore, remoteBefore)}
	localSnap := map[string]LocalEntry{rel: localBefore}
	remoteSnap := map[string]RemoteEntry{rel: remoteBefore}

	// Simulate a crash right after the local rename leg.
	if err := os.Rename(filepath.Join(root, rel), filepath.Join(root, copyPath)); err != nil {
		t.Fatal(err)
	}

	store := newMockActionQueueStore()
	a := conflictResumeAction(rel, copyPath, int64(len("local-edit")), int64(len("remote-edit")))
	id := insertResumeAction(t, store, a, map[string]bool{stepConflictRenamed: true})
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	run := &RunRecord{ID: "run-resume", TaskID: "task-resume"}

	res := exec.ResumeInterruptedActions(ctx, newResumeTestTask(root), openTestRoot(t, root), run, backend, baseline, localSnap, remoteSnap)
	if res.Fallback || res.Resumed != 1 || res.Err != nil {
		t.Fatalf("resume result = %+v", res)
	}
	if got := fileContent(t, filepath.Join(root, copyPath)); got != "local-edit" {
		t.Fatalf("conflict copy content = %q", got)
	}
	if got := fileContent(t, filepath.Join(root, rel)); got != "remote-edit" {
		t.Fatalf("materialized original content = %q", got)
	}
	if data, ok := backend.readFile(copyPath); !ok || string(data) != "local-edit" {
		t.Fatalf("remote conflict copy = %q, %v", data, ok)
	}
	if data, ok := backend.readFile(rel); !ok || string(data) != "remote-edit" {
		t.Fatalf("remote original changed: %q, %v", data, ok)
	}
	entries, err := os.ReadDir(filepath.Join(root, "docs"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("docs entries = %v, %v (expected original + one copy)", entries, err)
	}
	if _, ok := baseline[copyPath]; !ok {
		t.Fatalf("copy baseline was not committed: %+v", baseline)
	}
	if _, ok := baseline[rel]; !ok {
		t.Fatalf("original baseline was not refreshed: %+v", baseline)
	}
	if state := actionState(t, store, id); state != "done" {
		t.Fatalf("action state = %q, want done", state)
	}
	if _, ok := localSnap[copyPath]; !ok {
		t.Fatalf("local snapshot was not advanced: %+v", localSnap)
	}
}

func TestResumeConflictAfterRenameWithoutCheckpoint(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	rel := "docs/report.txt"
	copyPath := "docs/report (冲突副本).txt"
	writeLocalFile(t, root, rel, "local-edit")
	backend := newMockBackend(resumeTestCaps())
	backend.seedFile(rel, []byte("remote-edit"), time.Unix(1700000000, 0))

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	baseline := map[string]BaselineEntry{rel: baselineFrom(rel, localBefore, remoteBefore)}
	localSnap := map[string]LocalEntry{rel: localBefore}
	remoteSnap := map[string]RemoteEntry{rel: remoteBefore}

	if err := os.Rename(filepath.Join(root, rel), filepath.Join(root, copyPath)); err != nil {
		t.Fatal(err)
	}

	store := newMockActionQueueStore()
	a := conflictResumeAction(rel, copyPath, int64(len("local-edit")), int64(len("remote-edit")))
	id := insertResumeAction(t, store, a, nil) // crash between rename and checkpoint write
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	run := &RunRecord{ID: "run-resume", TaskID: "task-resume"}

	res := exec.ResumeInterruptedActions(ctx, newResumeTestTask(root), openTestRoot(t, root), run, backend, baseline, localSnap, remoteSnap)
	if res.Fallback || res.Resumed != 1 || res.Err != nil {
		t.Fatalf("resume result = %+v", res)
	}
	if got := fileContent(t, filepath.Join(root, copyPath)); got != "local-edit" {
		t.Fatalf("conflict copy content = %q", got)
	}
	if got := fileContent(t, filepath.Join(root, rel)); got != "remote-edit" {
		t.Fatalf("materialized original content = %q", got)
	}
	if state := actionState(t, store, id); state != "done" {
		t.Fatalf("action state = %q, want done", state)
	}
}

func TestResumeConflictAfterCopyUploadCheckpoint(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	rel := "docs/report.txt"
	copyPath := "docs/report (冲突副本).txt"
	writeLocalFile(t, root, rel, "local-edit")
	backend := newMockBackend(resumeTestCaps())
	backend.seedFile(rel, []byte("remote-edit"), time.Unix(1700000000, 0))

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	baseline := map[string]BaselineEntry{rel: baselineFrom(rel, localBefore, remoteBefore)}
	localSnap := map[string]LocalEntry{rel: localBefore}
	remoteSnap := map[string]RemoteEntry{rel: remoteBefore}

	if err := os.Rename(filepath.Join(root, rel), filepath.Join(root, copyPath)); err != nil {
		t.Fatal(err)
	}
	backend.seedFile(copyPath, []byte("local-edit"), time.Unix(1700000100, 0))
	copyLocal := localEntryAt(t, root, copyPath)
	copyRemote := remoteEntryAt(t, backend, copyPath)
	baseline[copyPath] = baselineFrom(copyPath, copyLocal, copyRemote)

	store := newMockActionQueueStore()
	a := conflictResumeAction(rel, copyPath, int64(len("local-edit")), int64(len("remote-edit")))
	id := insertResumeAction(t, store, a, map[string]bool{
		stepConflictRenamed: true, stepConflictCopyUploaded: true,
	})
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	run := &RunRecord{ID: "run-resume", TaskID: "task-resume"}

	res := exec.ResumeInterruptedActions(ctx, newResumeTestTask(root), openTestRoot(t, root), run, backend, baseline, localSnap, remoteSnap)
	if res.Fallback || res.Resumed != 1 || res.Err != nil {
		t.Fatalf("resume result = %+v", res)
	}
	if puts := backend.putCount.Load(); puts != 0 {
		t.Fatalf("completed upload was repeated: putCount=%d", puts)
	}
	if got := fileContent(t, filepath.Join(root, rel)); got != "remote-edit" {
		t.Fatalf("materialized original content = %q", got)
	}
	if data, ok := backend.readFile(copyPath); !ok || string(data) != "local-edit" {
		t.Fatalf("remote conflict copy = %q, %v", data, ok)
	}
	if state := actionState(t, store, id); state != "done" {
		t.Fatalf("action state = %q, want done", state)
	}
}

func TestResumeConflictDetectsCompletedDownloadWithoutCheckpoint(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	rel := "docs/report.txt"
	copyPath := "docs/report (冲突副本).txt"
	writeLocalFile(t, root, rel, "local-edit")
	backend := newMockBackend(resumeTestCaps())
	backend.seedFile(rel, []byte("remote-edit"), time.Unix(1700000000, 0))

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	baseline := map[string]BaselineEntry{rel: baselineFrom(rel, localBefore, remoteBefore)}
	localSnap := map[string]LocalEntry{rel: localBefore}
	remoteSnap := map[string]RemoteEntry{rel: remoteBefore}

	if err := os.Rename(filepath.Join(root, rel), filepath.Join(root, copyPath)); err != nil {
		t.Fatal(err)
	}
	backend.seedFile(copyPath, []byte("local-edit"), time.Unix(1700000100, 0))
	copyLocal := localEntryAt(t, root, copyPath)
	baseline[copyPath] = baselineFrom(copyPath, copyLocal, remoteEntryAt(t, backend, copyPath))
	// Simulate the atomic download rename landing just before the process died.
	writeLocalFile(t, root, rel, "remote-edit")
	mt := time.Unix(1700000000, 0)
	if err := os.Chtimes(filepath.Join(root, rel), mt, mt); err != nil {
		t.Fatal(err)
	}

	counter := newCustomTestBackend(resumeTestCaps())
	counter.mockBackend.seedFile(rel, []byte("remote-edit"), time.Unix(1700000000, 0))
	counter.mockBackend.seedFile(copyPath, []byte("local-edit"), time.Unix(1700000100, 0))

	store := newMockActionQueueStore()
	a := conflictResumeAction(rel, copyPath, int64(len("local-edit")), int64(len("remote-edit")))
	id := insertResumeAction(t, store, a, map[string]bool{
		stepConflictRenamed: true, stepConflictCopyUploaded: true,
	})
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	run := &RunRecord{ID: "run-resume", TaskID: "task-resume"}

	res := exec.ResumeInterruptedActions(ctx, newResumeTestTask(root), openTestRoot(t, root), run, counter, baseline, localSnap, remoteSnap)
	if res.Fallback || res.Resumed != 1 || res.Err != nil {
		t.Fatalf("resume result = %+v", res)
	}
	if calls := counter.openCalls.Load(); calls != 0 {
		t.Fatalf("already materialized original was downloaded again: openCalls=%d", calls)
	}
	if state := actionState(t, store, id); state != "done" {
		t.Fatalf("action state = %q, want done", state)
	}
	if got := fileContent(t, filepath.Join(root, rel)); got != "remote-edit" {
		t.Fatalf("materialized original content = %q", got)
	}
}

func TestResumeConflictRedoesInterruptedCopyUpload(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	rel := "docs/report.txt"
	copyPath := "docs/report (冲突副本).txt"
	writeLocalFile(t, root, rel, "local-edit")
	backend := newMockBackend(resumeTestCaps())
	backend.seedFile(rel, []byte("remote-edit"), time.Unix(1700000000, 0))

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	baseline := map[string]BaselineEntry{rel: baselineFrom(rel, localBefore, remoteBefore)}
	localSnap := map[string]LocalEntry{rel: localBefore}
	remoteSnap := map[string]RemoteEntry{rel: remoteBefore}

	if err := os.Rename(filepath.Join(root, rel), filepath.Join(root, copyPath)); err != nil {
		t.Fatal(err)
	}
	// A partially uploaded copy exists remotely and no baseline was committed.
	backend.seedFile(copyPath, []byte("local"), time.Unix(1700000100, 0))

	store := newMockActionQueueStore()
	a := conflictResumeAction(rel, copyPath, int64(len("local-edit")), int64(len("remote-edit")))
	id := insertResumeAction(t, store, a, map[string]bool{stepConflictRenamed: true})
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	run := &RunRecord{ID: "run-resume", TaskID: "task-resume"}

	res := exec.ResumeInterruptedActions(ctx, newResumeTestTask(root), openTestRoot(t, root), run, backend, baseline, localSnap, remoteSnap)
	if res.Fallback || res.Resumed != 1 || res.Err != nil {
		t.Fatalf("resume result = %+v", res)
	}
	if puts := backend.putCount.Load(); puts != 1 {
		t.Fatalf("interrupted copy upload was not retried exactly once: putCount=%d", puts)
	}
	if data, ok := backend.readFile(copyPath); !ok || string(data) != "local-edit" {
		t.Fatalf("remote conflict copy = %q, %v", data, ok)
	}
	if got := fileContent(t, filepath.Join(root, rel)); got != "remote-edit" {
		t.Fatalf("materialized original content = %q", got)
	}
	if state := actionState(t, store, id); state != "done" {
		t.Fatalf("action state = %q, want done", state)
	}
}

func TestResumeConflictBeforeRename(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	rel := "docs/report.txt"
	copyPath := "docs/report (冲突副本).txt"
	writeLocalFile(t, root, rel, "local-edit")
	backend := newMockBackend(resumeTestCaps())
	backend.seedFile(rel, []byte("remote-edit"), time.Unix(1700000000, 0))

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	baseline := map[string]BaselineEntry{rel: baselineFrom(rel, localBefore, remoteBefore)}
	localSnap := map[string]LocalEntry{rel: localBefore}
	remoteSnap := map[string]RemoteEntry{rel: remoteBefore}

	store := newMockActionQueueStore()
	a := conflictResumeAction(rel, copyPath, int64(len("local-edit")), int64(len("remote-edit")))
	id := insertResumeAction(t, store, a, nil)
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	run := &RunRecord{ID: "run-resume", TaskID: "task-resume"}

	res := exec.ResumeInterruptedActions(ctx, newResumeTestTask(root), openTestRoot(t, root), run, backend, baseline, localSnap, remoteSnap)
	if res.Fallback || res.Resumed != 1 || res.Err != nil {
		t.Fatalf("resume result = %+v", res)
	}
	if got := fileContent(t, filepath.Join(root, copyPath)); got != "local-edit" {
		t.Fatalf("conflict copy content = %q", got)
	}
	if got := fileContent(t, filepath.Join(root, rel)); got != "remote-edit" {
		t.Fatalf("materialized original content = %q", got)
	}
	if state := actionState(t, store, id); state != "done" {
		t.Fatalf("action state = %q, want done", state)
	}
}

func TestResumeConflictValidationFailureFallsBack(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	rel := "docs/report.txt"
	copyPath := "docs/report (冲突副本).txt"
	writeLocalFile(t, root, rel, "local-edit")
	writeLocalFile(t, root, copyPath, "unexpected-copy")
	backend := newMockBackend(resumeTestCaps())
	backend.seedFile(rel, []byte("remote-edit"), time.Unix(1700000000, 0))

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	baseline := map[string]BaselineEntry{rel: baselineFrom(rel, localBefore, remoteBefore)}
	localSnap := map[string]LocalEntry{rel: localBefore}
	remoteSnap := map[string]RemoteEntry{rel: remoteBefore}

	store := newMockActionQueueStore()
	a := conflictResumeAction(rel, copyPath, int64(len("local-edit")), int64(len("remote-edit")))
	id := insertResumeAction(t, store, a, map[string]bool{stepConflictRenamed: true})
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	run := &RunRecord{ID: "run-resume", TaskID: "task-resume"}

	res := exec.ResumeInterruptedActions(ctx, newResumeTestTask(root), openTestRoot(t, root), run, backend, baseline, localSnap, remoteSnap)
	if !res.Fallback || res.Resumed != 0 {
		t.Fatalf("resume result = %+v, want fallback", res)
	}
	if state := actionState(t, store, id); state != "skipped" {
		t.Fatalf("action state = %q, want skipped", state)
	}
	if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
		t.Fatalf("original local file was lost: %v", err)
	}
}

func TestResumeLocalMoveAfterRenameCheckpoint(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	rel := "inbox/report.txt"
	dst := "archive/report.txt"
	writeLocalFile(t, root, rel, "payload")
	backend := newMockBackend(resumeTestCaps())
	backend.seedFile(rel, []byte("payload"), time.Unix(1700000000, 0))
	backend.seedFile(dst, []byte("payload"), time.Unix(1700000000, 0))

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	remoteDst := remoteEntryAt(t, backend, dst)
	baseline := map[string]BaselineEntry{rel: baselineFrom(rel, localBefore, remoteBefore)}
	localSnap := map[string]LocalEntry{rel: localBefore}
	remoteSnap := map[string]RemoteEntry{rel: remoteBefore, dst: remoteDst}

	if err := os.MkdirAll(filepath.Join(root, "archive"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, rel), filepath.Join(root, dst)); err != nil {
		t.Fatal(err)
	}

	store := newMockActionQueueStore()
	a := Action{
		Phase: PhaseMove, Type: ActionMoveLocal, RelPath: rel, TargetPath: dst,
		EntryType: EntryFile, Size: localBefore.Size,
	}
	id := insertResumeAction(t, store, a, map[string]bool{stepMoveApplied: true})
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	run := &RunRecord{ID: "run-resume", TaskID: "task-resume"}

	res := exec.ResumeInterruptedActions(ctx, newResumeTestTask(root), openTestRoot(t, root), run, backend, baseline, localSnap, remoteSnap)
	if res.Fallback || res.Resumed != 1 || res.Err != nil {
		t.Fatalf("resume result = %+v", res)
	}
	if got := fileContent(t, filepath.Join(root, dst)); got != "payload" {
		t.Fatalf("moved file content = %q", got)
	}
	if _, ok := baseline[dst]; !ok {
		t.Fatalf("move baseline was not committed: %+v", baseline)
	}
	if _, ok := baseline[rel]; ok {
		t.Fatalf("old baseline path survived the move: %+v", baseline)
	}
	if state := actionState(t, store, id); state != "done" {
		t.Fatalf("action state = %q, want done", state)
	}
}

func TestResumeLocalMoveAfterRenameWithoutCheckpoint(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	rel := "inbox/report.txt"
	dst := "archive/report.txt"
	writeLocalFile(t, root, rel, "payload")
	backend := newMockBackend(resumeTestCaps())
	backend.seedFile(rel, []byte("payload"), time.Unix(1700000000, 0))
	backend.seedFile(dst, []byte("payload"), time.Unix(1700000000, 0))

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	remoteDst := remoteEntryAt(t, backend, dst)
	baseline := map[string]BaselineEntry{rel: baselineFrom(rel, localBefore, remoteBefore)}
	localSnap := map[string]LocalEntry{rel: localBefore}
	remoteSnap := map[string]RemoteEntry{rel: remoteBefore, dst: remoteDst}

	if err := os.MkdirAll(filepath.Join(root, "archive"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, rel), filepath.Join(root, dst)); err != nil {
		t.Fatal(err)
	}

	store := newMockActionQueueStore()
	a := Action{
		Phase: PhaseMove, Type: ActionMoveLocal, RelPath: rel, TargetPath: dst,
		EntryType: EntryFile, Size: localBefore.Size,
	}
	id := insertResumeAction(t, store, a, nil) // crash between rename and checkpoint write
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	run := &RunRecord{ID: "run-resume", TaskID: "task-resume"}

	res := exec.ResumeInterruptedActions(ctx, newResumeTestTask(root), openTestRoot(t, root), run, backend, baseline, localSnap, remoteSnap)
	if res.Fallback || res.Resumed != 1 || res.Err != nil {
		t.Fatalf("resume result = %+v", res)
	}
	if _, ok := baseline[dst]; !ok {
		t.Fatalf("move baseline was not committed: %+v", baseline)
	}
	if state := actionState(t, store, id); state != "done" {
		t.Fatalf("action state = %q, want done", state)
	}
}

func TestResumeLocalMoveBeforeRename(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	rel := "inbox/report.txt"
	dst := "archive/report.txt"
	writeLocalFile(t, root, rel, "payload")
	backend := newMockBackend(resumeTestCaps())
	backend.seedFile(rel, []byte("payload"), time.Unix(1700000000, 0))

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	baseline := map[string]BaselineEntry{rel: baselineFrom(rel, localBefore, remoteBefore)}
	localSnap := map[string]LocalEntry{rel: localBefore}
	remoteSnap := map[string]RemoteEntry{rel: remoteBefore}

	store := newMockActionQueueStore()
	a := Action{
		Phase: PhaseMove, Type: ActionMoveLocal, RelPath: rel, TargetPath: dst,
		EntryType: EntryFile, Size: localBefore.Size,
	}
	id := insertResumeAction(t, store, a, nil)
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	run := &RunRecord{ID: "run-resume", TaskID: "task-resume"}

	res := exec.ResumeInterruptedActions(ctx, newResumeTestTask(root), openTestRoot(t, root), run, backend, baseline, localSnap, remoteSnap)
	if res.Fallback || res.Resumed != 1 || res.Err != nil {
		t.Fatalf("resume result = %+v", res)
	}
	if got := fileContent(t, filepath.Join(root, dst)); got != "payload" {
		t.Fatalf("moved file content = %q", got)
	}
	if state := actionState(t, store, id); state != "done" {
		t.Fatalf("action state = %q, want done", state)
	}
}

func TestSchedulerResumesCheckpointedConflictWithoutClearingCursor(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	rel := "docs/report.txt"
	copyPath := "docs/report (冲突副本).txt"
	writeLocalFile(t, root, rel, "local-edit")
	backend := newCustomTestBackend(resumeTestCaps())
	backend.caps.SupportsDelta = true
	backend.seedFile(rel, []byte("remote-edit"), time.Unix(1700000000, 0))
	backend.deltaFn = func(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
		return nil, "delta-2", false, nil
	}

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	baseline := map[string]BaselineEntry{rel: baselineFrom(rel, localBefore, remoteBefore)}

	if err := os.Rename(filepath.Join(root, rel), filepath.Join(root, copyPath)); err != nil {
		t.Fatal(err)
	}

	store := newMockActionQueueStore()
	task := newResumeTestTask(root)
	task.SupportsDelta = true
	task.RemoteCursor = "delta-1"
	task.LastFullScanAt = time.Now().Add(-48 * time.Hour).Unix()
	store.addTask(task)
	store.baselines[task.ID] = baseline
	store.localTrees[task.ID] = map[string]LocalEntry{rel: localBefore}
	store.remoteTrees[task.ID] = map[string]RemoteEntry{
		"docs": remoteEntryAt(t, backend, "docs"),
		rel:    remoteBefore,
	}

	a := conflictResumeAction(rel, copyPath, int64(len("local-edit")), int64(len("remote-edit")))
	id := insertResumeAction(t, store, a, map[string]bool{stepConflictRenamed: true})

	sched := NewScheduler(store, backend, nil, WithTickInterval(time.Hour))
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("start scheduler: %v", err)
	}
	t.Cleanup(sched.Stop)

	// Recovery makes the task due immediately instead of waiting for its delta interval.
	sched.triggerDueTasks(time.Now())
	if err := sched.WaitTaskIdle(ctx, task.ID); err != nil {
		t.Fatalf("wait for recovered run: %v", err)
	}

	runs := store.getRuns()
	if len(runs) != 1 || runs[0].Status != RunStatusSuccess {
		t.Fatalf("runs = %+v", runs)
	}
	if state := actionState(t, store, id); state != "done" {
		t.Fatalf("action state = %q, want done", state)
	}
	entries, err := os.ReadDir(filepath.Join(root, "docs"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("docs entries = %v, %v (duplicate conflict copy?)", entries, err)
	}
	if got := fileContent(t, filepath.Join(root, rel)); got != "remote-edit" {
		t.Fatalf("materialized original content = %q", got)
	}
	if data, ok := backend.readFile(copyPath); !ok || string(data) != "local-edit" {
		t.Fatalf("remote conflict copy = %q, %v", data, ok)
	}
	if calls := backend.listCalls.Load(); calls != 0 {
		t.Fatalf("recovery run fell back to a full remote BFS: listCalls=%d", calls)
	}
	got, err := store.GetTaskSpec(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.RemoteCursor != "delta-2" {
		t.Fatalf("remote cursor after recovery = %q, want delta-2 (must not be cleared)", got.RemoteCursor)
	}
}

func TestSchedulerCheckpointFallbackRebuildsCompleteTrees(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	rel := "docs/report.txt"
	copyPath := "docs/report (冲突副本).txt"
	writeLocalFile(t, root, rel, "local-edit")
	writeLocalFile(t, root, copyPath, "unexpected-copy")

	backend := newCustomTestBackend(resumeTestCaps())
	backend.caps.SupportsDelta = true
	backend.seedFile(rel, []byte("remote-edit"), time.Unix(1700000000, 0))
	backend.deltaFn = func(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
		return nil, "delta-2", false, nil
	}

	localBefore := localEntryAt(t, root, rel)
	remoteBefore := remoteEntryAt(t, backend, rel)
	store := newActionDeltaQueueStore()
	task := newResumeTestTask(root)
	task.SupportsDelta = true
	task.RemoteCursor = "delta-1"
	store.addTask(task)
	store.baselines[task.ID] = map[string]BaselineEntry{
		rel: baselineFrom(rel, localBefore, remoteBefore),
	}
	store.localTrees[task.ID] = map[string]LocalEntry{rel: localBefore}
	store.remoteTrees[task.ID] = map[string]RemoteEntry{rel: remoteBefore}

	action := conflictResumeAction(rel, copyPath, int64(len("local-edit")), int64(len("remote-edit")))
	insertResumeAction(t, store.mockActionQueueStore, action, map[string]bool{stepConflictRenamed: true})

	sched := NewScheduler(store, backend, nil, WithTickInterval(time.Hour))
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("start scheduler: %v", err)
	}
	t.Cleanup(sched.Stop)
	if err := sched.RunNow(ctx, task.ID, TriggerSchedule); err != nil {
		t.Fatalf("run fallback: %v", err)
	}
	if err := sched.WaitTaskIdle(ctx, task.ID); err != nil {
		t.Fatalf("wait for fallback run: %v", err)
	}

	store.mu.Lock()
	localTree := maps.Clone(store.localTrees[task.ID])
	remoteTree := maps.Clone(store.remoteTrees[task.ID])
	taskState := store.tasks[task.ID]
	store.mu.Unlock()
	if _, ok := localTree[rel]; !ok {
		t.Fatalf("local tree was not fully rebuilt after reset: %v", localTree)
	}
	if _, ok := remoteTree[rel]; !ok {
		t.Fatalf("remote tree was not fully rebuilt after reset: %v", remoteTree)
	}
	if taskState.RemoteCursor != "delta-2" {
		t.Fatalf("cursor = %q, want delta-2", taskState.RemoteCursor)
	}
	if store.localReplaceCalls.Load() == 0 {
		t.Fatal("checkpoint fallback did not perform a full local tree replacement")
	}
}

func TestResumeRemoteMoveAfterServerMove(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	rel := "inbox/report.txt"
	dst := "archive/report.txt"
	backend := newMockBackend(resumeTestCaps())
	backend.seedFile(rel, []byte("payload"), time.Unix(1700000000, 0))

	remoteBefore := remoteEntryAt(t, backend, rel)
	baseline := map[string]BaselineEntry{
		rel: {
			RelPath: rel, EntryType: EntryFile, Size: int64(len("payload")),
			RemoteID: remoteBefore.RemoteID, RemoteSize: remoteBefore.Size,
			RemoteModTimeNs: remoteBefore.ModTimeNs, RemoteHashAlgo: remoteBefore.HashAlgo,
			RemoteHash: remoteBefore.Hash, RemoteETag: remoteBefore.ETag, SyncedAt: 1,
		},
	}
	localSnap := map[string]LocalEntry{}
	remoteSnap := map[string]RemoteEntry{rel: remoteBefore}
	moveRemoteNode(t, backend, rel, dst)

	store := newMockActionQueueStore()
	a := Action{
		Phase: PhaseMove, Type: ActionMoveRemote, RelPath: rel, TargetPath: dst,
		EntryType: EntryFile, Size: remoteBefore.Size,
	}
	id := insertResumeAction(t, store, a, map[string]bool{stepMoveApplied: true})
	exec := NewExecutor(store, nil, nil, nil, nil, nil)
	run := &RunRecord{ID: "run-resume", TaskID: "task-resume"}

	res := exec.ResumeInterruptedActions(ctx, newResumeTestTask(root), openTestRoot(t, root), run, backend, baseline, localSnap, remoteSnap)
	if res.Fallback || res.Resumed != 1 || res.Err != nil {
		t.Fatalf("resume result = %+v", res)
	}
	if _, ok := backend.readFile(rel); ok {
		t.Fatal("remote source still exists after resume")
	}
	if data, ok := backend.readFile(dst); !ok || string(data) != "payload" {
		t.Fatalf("remote target = %q, %v", data, ok)
	}
	if _, ok := baseline[dst]; !ok {
		t.Fatalf("remote move baseline was not committed: %+v", baseline)
	}
	if _, ok := baseline[rel]; ok {
		t.Fatalf("old remote baseline path survived: %+v", baseline)
	}
	if state := actionState(t, store, id); state != "done" {
		t.Fatalf("action state = %q, want done", state)
	}
	if !strings.Contains(remoteSnap[dst].RelPath, "report") {
		t.Fatalf("remote snapshot was not advanced: %+v", remoteSnap)
	}
}
