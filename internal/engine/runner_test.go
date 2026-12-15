package engine

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// --- Thread-Safe In-Memory Test Doubles ---

type recordedEvent struct {
	Type    string
	Payload any
}

type mockEventSink struct {
	mu     sync.Mutex
	events []recordedEvent
}

func (m *mockEventSink) Broadcast(eventType string, payload any) {
	m.mu.Lock()
	m.events = append(m.events, recordedEvent{Type: eventType, Payload: payload})
	m.mu.Unlock()
}

func (m *mockEventSink) snapshot() []recordedEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedEvent, len(m.events))
	copy(out, m.events)
	return out
}

func (m *mockEventSink) countType(eventType string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, e := range m.events {
		if e.Type == eventType {
			n++
		}
	}
	return n
}

type mockStateStore struct {
	mu              sync.Mutex
	tasks           map[string]TaskSpec
	taskStatus      map[string]string
	taskLastError   map[string]string
	taskLastSync    map[string]int64
	taskNextSync    map[string]int64
	remoteAuthErr   map[string]string
	baselines       map[string]map[string]BaselineEntry
	localTrees      map[string]map[string]LocalEntry
	remoteTrees     map[string]map[string]RemoteEntry
	runs            []RunRecord
	conflicts       []Conflict
	logs            []TransferLogEntry
	globalUpKBps    int
	globalDnKBps    int
	remoteBatchSize int
}

func newMockStateStore() *mockStateStore {
	return &mockStateStore{
		tasks:         make(map[string]TaskSpec),
		taskStatus:    make(map[string]string),
		taskLastError: make(map[string]string),
		taskLastSync:  make(map[string]int64),
		taskNextSync:  make(map[string]int64),
		remoteAuthErr: make(map[string]string),
		baselines:     make(map[string]map[string]BaselineEntry),
		localTrees:    make(map[string]map[string]LocalEntry),
		remoteTrees:   make(map[string]map[string]RemoteEntry),
	}
}

func (s *mockStateStore) addTask(spec TaskSpec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks[spec.ID] = spec
	s.taskStatus[spec.ID] = StatusIdle
}

func (s *mockStateStore) ListEnabledTasks(_ context.Context) ([]TaskSpec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []TaskSpec
	for _, t := range s.tasks {
		if t.Enabled {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *mockStateStore) GetTaskSpec(_ context.Context, taskID string) (TaskSpec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return TaskSpec{}, fmt.Errorf("task %q not found", taskID)
	}
	if lastSync, ok := s.taskLastSync[taskID]; ok {
		t.LastSyncAt = lastSync
	}
	return t, nil
}

func (s *mockStateStore) UpdateTaskStatus(_ context.Context, taskID, status, lastError string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.taskStatus[taskID] = status
	s.taskLastError[taskID] = lastError
	return nil
}

func (s *mockStateStore) UpdateTaskCursor(_ context.Context, taskID, cursor string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.tasks[taskID]; ok {
		t.RemoteCursor = cursor
		s.tasks[taskID] = t
	}
	return nil
}

func (s *mockStateStore) BindTaskLocalRoot(_ context.Context, taskID string, dev, ino, fsid uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	task := s.tasks[taskID]
	task.LocalRootDev, task.LocalRootIno, task.LocalRootFsid = dev, ino, fsid
	s.tasks[taskID] = task
	return nil
}

func (s *mockStateStore) UpdateTaskSyncTimes(_ context.Context, taskID string, lastSyncAt, nextSyncAt int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.taskLastSync[taskID] = lastSyncAt
	s.taskNextSync[taskID] = nextSyncAt
	return nil
}

func (s *mockStateStore) ResetTaskSyncState(_ context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.tasks[taskID]; ok {
		t.RemoteCursor = ""
		s.tasks[taskID] = t
	}
	delete(s.baselines, taskID)
	delete(s.localTrees, taskID)
	delete(s.remoteTrees, taskID)
	return nil
}

func (s *mockStateStore) MarkRemoteAuthExpired(_ context.Context, remoteID, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remoteAuthErr[remoteID] = errMsg
	return nil
}

func (s *mockStateStore) LoadBaseline(_ context.Context, taskID string) (map[string]BaselineEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.baselines[taskID]
	out := make(map[string]BaselineEntry, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out, nil
}

func (s *mockStateStore) BatchUpdateBaseline(_ context.Context, taskID string, upserts []BaselineEntry, deletes []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.baselines[taskID]
	if m == nil {
		m = make(map[string]BaselineEntry)
		s.baselines[taskID] = m
	}
	for _, d := range deletes {
		delete(m, d)
	}
	for _, u := range upserts {
		m[u.RelPath] = u
	}
	return nil
}

func (s *mockStateStore) LoadLocalTree(_ context.Context, taskID string) (map[string]LocalEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.localTrees[taskID]
	out := make(map[string]LocalEntry, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out, nil
}

func (s *mockStateStore) ReplaceLocalTree(_ context.Context, taskID string, entries map[string]LocalEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]LocalEntry, len(entries))
	for k, v := range entries {
		cp[k] = v
	}
	s.localTrees[taskID] = cp
	return nil
}

func (s *mockStateStore) LoadRemoteTree(_ context.Context, taskID string) (map[string]RemoteEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.remoteTrees[taskID]
	out := make(map[string]RemoteEntry, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out, nil
}

func (s *mockStateStore) ReplaceRemoteTree(_ context.Context, taskID string, entries map[string]RemoteEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]RemoteEntry, len(entries))
	for k, v := range entries {
		cp[k] = v
	}
	s.remoteTrees[taskID] = cp
	return nil
}

func (s *mockStateStore) CreateRun(_ context.Context, run RunRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs = append(s.runs, run)
	return nil
}

func (s *mockStateStore) UpdateRun(_ context.Context, run RunRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.runs {
		if s.runs[i].ID == run.ID {
			s.runs[i] = run
			return nil
		}
	}
	s.runs = append(s.runs, run)
	return nil
}

func (s *mockStateStore) FinalizeRun(ctx context.Context, run RunRecord, status, lastError string, nextSyncAt int64) (bool, error) {
	if err := s.UpdateRun(ctx, run); err != nil {
		return false, err
	}
	if err := s.UpdateTaskSyncTimes(ctx, run.TaskID, run.FinishedAt, nextSyncAt); err != nil {
		return false, err
	}
	return true, s.UpdateTaskStatus(ctx, run.TaskID, status, lastError)
}

func (s *mockStateStore) RecordConflict(_ context.Context, _ string, _ string, c Conflict) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conflicts = append(s.conflicts, c)
	return nil
}

func (s *mockStateStore) CommitFileBaseline(_ context.Context, taskID string, upsert *BaselineEntry, deletePath string, log TransferLogEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.baselines[taskID]
	if m == nil {
		m = make(map[string]BaselineEntry)
		s.baselines[taskID] = m
	}
	if deletePath != "" {
		delete(m, deletePath)
	}
	if upsert != nil {
		m[upsert.RelPath] = *upsert
	}
	s.logs = append(s.logs, log)
	return nil
}

func (s *mockStateStore) GlobalBandwidthLimits(_ context.Context) (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.globalUpKBps, s.globalDnKBps
}

// RemoteBatchSize implements RemoteBatchSizeProvider so tests can exercise
// both the batched and per-item remote mutation paths.
func (s *mockStateStore) RemoteBatchSize(_ context.Context) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remoteBatchSize > 0 {
		return s.remoteBatchSize
	}
	return 100
}

func (s *mockStateStore) getRuns() []RunRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RunRecord, len(s.runs))
	copy(out, s.runs)
	return out
}

func (s *mockStateStore) lastRun() RunRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.runs) == 0 {
		return RunRecord{}
	}
	return s.runs[len(s.runs)-1]
}

func (s *mockStateStore) statusOf(taskID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.taskStatus[taskID]
}

// --- In-Memory provider.Backend ---

type memRemoteNode struct {
	relPath  string
	remoteID string
	isDir    bool
	data     []byte
	modTime  time.Time
	etag     string
	mimeType string
}

type mockBackend struct {
	mu             sync.Mutex
	caps           provider.Capabilities
	nodes          map[string]*memRemoteNode
	nextID         int
	nextETag       int
	failAuth       atomic.Bool
	failAuthOnPut  atomic.Bool
	putCount       atomic.Int32
	putDelay       time.Duration
	extraListItems map[string][]provider.RemoteEntry // inject duplicates / virtual docs for scanner tests
	deltaFn        func(ctx context.Context, cursor string) ([]provider.DeltaChange, string, bool, error)
}

func newMockBackend(caps provider.Capabilities) *mockBackend {
	return &mockBackend{
		caps:           caps,
		nodes:          make(map[string]*memRemoteNode),
		extraListItems: make(map[string][]provider.RemoteEntry),
	}
}

func (b *mockBackend) OpenBackend(_ context.Context, _, _ string) (provider.Backend, bool, error) {
	if b.failAuth.Load() {
		return nil, false, provider.ErrAuthExpired
	}
	return b, false, nil
}

func (b *mockBackend) Capabilities() provider.Capabilities {
	return b.caps
}

func (b *mockBackend) seedFile(relPath string, content []byte, modTime time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rel := NormalizeRelPath(relPath)
	for _, anc := range AncestorDirs(rel) {
		if _, ok := b.nodes[anc]; !ok {
			b.nextID++
			b.nodes[anc] = &memRemoteNode{
				relPath:  anc,
				remoteID: fmt.Sprintf("dir-%d", b.nextID),
				isDir:    true,
				modTime:  modTime,
			}
		}
	}
	b.nextID++
	b.nextETag++
	cp := append([]byte(nil), content...)
	if modTime.IsZero() {
		modTime = time.Now().UTC().Truncate(time.Second)
	}
	b.nodes[rel] = &memRemoteNode{
		relPath:  rel,
		remoteID: fmt.Sprintf("file-%d", b.nextID),
		isDir:    false,
		data:     cp,
		modTime:  modTime,
		etag:     fmt.Sprintf(`"e-%d"`, b.nextETag),
	}
}

func (b *mockBackend) readFile(relPath string) ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, ok := b.nodes[NormalizeRelPath(relPath)]
	if !ok || n.isDir {
		return nil, false
	}
	return append([]byte(nil), n.data...), true
}

func (b *mockBackend) deleteDirect(relPath string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.nodes, NormalizeRelPath(relPath))
}

func (b *mockBackend) listPaths() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.nodes))
	for p := range b.nodes {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func (b *mockBackend) toProviderEntry(n *memRemoteNode) provider.RemoteEntry {
	e := provider.RemoteEntry{
		RemoteID: n.remoteID,
		ParentID: ParentPath(n.relPath),
		Name:     path.Base(n.relPath),
		RelPath:  n.relPath,
		IsDir:    n.isDir,
		ModTime:  n.modTime,
		ETag:     n.etag,
		MimeType: n.mimeType,
	}
	if !n.isDir {
		e.Size = int64(len(n.data))
		if b.caps.PreferredHash == provider.HashMD5 {
			sum := md5.Sum(n.data)
			e.HashAlgo = provider.HashMD5
			e.Hash = hex.EncodeToString(sum[:])
		} else if b.caps.PreferredHash == provider.HashQuickXor {
			h := newQuickXorHash()
			_, _ = h.Write(n.data)
			e.HashAlgo = provider.HashQuickXor
			e.Hash = hex.EncodeToString(h.Sum(nil))
		}
	}
	return e
}

func (b *mockBackend) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.failAuth.Load() {
		return nil, provider.ErrAuthExpired
	}
	dir := NormalizeRelPath(remotePath)

	b.mu.Lock()
	defer b.mu.Unlock()

	var items []provider.RemoteEntry
	for _, n := range b.nodes {
		if ParentPath(n.relPath) == dir {
			items = append(items, b.toProviderEntry(n))
		}
	}
	if extra, ok := b.extraListItems[dir]; ok {
		items = append(items, extra...)
	}
	return items, nil
}

func (b *mockBackend) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	if err := ctx.Err(); err != nil {
		return provider.RemoteEntry{}, err
	}
	if b.failAuth.Load() {
		return provider.RemoteEntry{}, provider.ErrAuthExpired
	}
	rel := NormalizeRelPath(remotePath)

	b.mu.Lock()
	defer b.mu.Unlock()
	n, ok := b.nodes[rel]
	if !ok {
		return provider.RemoteEntry{}, provider.ErrNotFound
	}
	return b.toProviderEntry(n), nil
}

func (b *mockBackend) Put(ctx context.Context, remotePath string, r io.Reader, _ int64, modTime time.Time) (provider.RemoteEntry, error) {
	if err := ctx.Err(); err != nil {
		return provider.RemoteEntry{}, err
	}
	if b.failAuth.Load() || b.failAuthOnPut.Load() {
		return provider.RemoteEntry{}, provider.ErrAuthExpired
	}
	if b.putDelay > 0 {
		select {
		case <-ctx.Done():
			return provider.RemoteEntry{}, ctx.Err()
		case <-time.After(b.putDelay):
		}
	}

	data, err := io.ReadAll(r)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	b.putCount.Add(1)

	rel := NormalizeRelPath(remotePath)
	b.mu.Lock()
	defer b.mu.Unlock()

	for _, anc := range AncestorDirs(rel) {
		if _, ok := b.nodes[anc]; !ok {
			b.nextID++
			b.nodes[anc] = &memRemoteNode{
				relPath:  anc,
				remoteID: fmt.Sprintf("dir-%d", b.nextID),
				isDir:    true,
				modTime:  time.Now().UTC().Truncate(time.Second),
			}
		}
	}

	var rid string
	if prev, ok := b.nodes[rel]; ok && prev.remoteID != "" {
		rid = prev.remoteID
	} else {
		b.nextID++
		rid = fmt.Sprintf("file-%d", b.nextID)
	}
	b.nextETag++
	mt := modTime.UTC().Truncate(time.Second)
	if mt.IsZero() || !b.caps.SupportsSetModTime {
		mt = time.Now().UTC().Truncate(time.Second)
	}
	n := &memRemoteNode{
		relPath:  rel,
		remoteID: rid,
		isDir:    false,
		data:     data,
		modTime:  mt,
		etag:     fmt.Sprintf(`"e-%d"`, b.nextETag),
	}
	b.nodes[rel] = n
	return b.toProviderEntry(n), nil
}

func (b *mockBackend) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.failAuth.Load() {
		return nil, provider.ErrAuthExpired
	}
	rel := NormalizeRelPath(remotePath)

	b.mu.Lock()
	n, ok := b.nodes[rel]
	if !ok || n.isDir {
		b.mu.Unlock()
		return nil, provider.ErrNotFound
	}
	cp := append([]byte(nil), n.data...)
	b.mu.Unlock()

	if offset > 0 && offset <= int64(len(cp)) {
		cp = cp[offset:]
	}
	return io.NopCloser(bytes.NewReader(cp)), nil
}

func (b *mockBackend) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	if err := ctx.Err(); err != nil {
		return provider.RemoteEntry{}, err
	}
	if b.failAuth.Load() {
		return provider.RemoteEntry{}, provider.ErrAuthExpired
	}
	rel := NormalizeRelPath(remotePath)

	b.mu.Lock()
	defer b.mu.Unlock()
	if n, ok := b.nodes[rel]; ok {
		return b.toProviderEntry(n), nil
	}
	b.nextID++
	n := &memRemoteNode{
		relPath:  rel,
		remoteID: fmt.Sprintf("dir-%d", b.nextID),
		isDir:    true,
		modTime:  time.Now().UTC().Truncate(time.Second),
	}
	b.nodes[rel] = n
	return b.toProviderEntry(n), nil
}

func (b *mockBackend) Delete(ctx context.Context, remotePath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.failAuth.Load() {
		return provider.ErrAuthExpired
	}
	rel := NormalizeRelPath(remotePath)

	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.nodes[rel]; !ok {
		return provider.ErrNotFound
	}
	delete(b.nodes, rel)
	return nil
}

func (b *mockBackend) Move(ctx context.Context, srcPath, dstPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.failAuth.Load() {
		return provider.ErrAuthExpired
	}
	src := NormalizeRelPath(srcPath)
	dst := NormalizeRelPath(dstPath)

	b.mu.Lock()
	defer b.mu.Unlock()
	n, ok := b.nodes[src]
	if !ok {
		return provider.ErrNotFound
	}
	delete(b.nodes, src)
	n.relPath = dst
	b.nodes[dst] = n
	return nil
}

func (b *mockBackend) DeltaList(ctx context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
	if b.failAuth.Load() {
		return nil, "", false, provider.ErrAuthExpired
	}
	if b.deltaFn != nil {
		return b.deltaFn(ctx, cursor)
	}
	return nil, "", false, provider.ErrUnsupported
}

func (b *mockBackend) TestConnection(_ context.Context) error { return nil }
func (b *mockBackend) Close() error                           { return nil }

// --- Test Helpers ---

func writeLocalFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", abs, err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatalf("write %q: %v", abs, err)
	}
	return abs
}

func runAndWait(t *testing.T, sched *Scheduler, taskID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sched.RunNow(ctx, taskID, TriggerManual); err != nil {
		t.Fatalf("RunNow(%s): %v", taskID, err)
	}
	if err := sched.WaitTaskIdle(ctx, taskID); err != nil {
		t.Fatalf("WaitTaskIdle(%s): %v", taskID, err)
	}
}

// --- 1. End-to-End upload_only ---

func TestEndToEndUploadOnly(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	sink := &mockEventSink{}
	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 2,
	})

	writeLocalFile(t, localRoot, "docs/2026/report.txt", "quarterly-report")
	writeLocalFile(t, localRoot, "photos/sunset.bin", "binary-photo-data")
	// Ignored & reserved files that must NEVER be uploaded.
	writeLocalFile(t, localRoot, ".DS_Store", "mac-meta")
	writeLocalFile(t, localRoot, "docs/scratch.tmp", "temp")
	writeLocalFile(t, localRoot, "ignored_dir/secret.txt", "secret")
	writeLocalFile(t, localRoot, ".opensync.tmp.stale", "partial")

	store.addTask(TaskSpec{
		ID:                  "task-up",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/backup",
		Mode:                ModeUploadOnly,
		ConflictPolicy:      ConflictLocalWins,
		DeletePolicy:        DeletePropagate,
		IgnoreRules:         []string{"*.tmp", "ignored_dir/"},
		Concurrency:         2,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	// Run 1: upload nested dirs & files, skip ignored files.
	runAndWait(t, sched, "task-up")

	run1 := store.lastRun()
	if run1.Status != RunStatusSuccess {
		t.Fatalf("run1 status = %q, err = %q, want success", run1.Status, run1.ErrorSummary)
	}
	if run1.UploadedCnt != 2 {
		t.Fatalf("run1 UploadedCnt = %d, want 2", run1.UploadedCnt)
	}

	gotReport, ok := backend.readFile("docs/2026/report.txt")
	if !ok || string(gotReport) != "quarterly-report" {
		t.Fatalf("remote report.txt = %q (ok=%v), want quarterly-report", string(gotReport), ok)
	}
	gotPhoto, ok := backend.readFile("photos/sunset.bin")
	if !ok || string(gotPhoto) != "binary-photo-data" {
		t.Fatalf("remote sunset.bin = %q (ok=%v)", string(gotPhoto), ok)
	}
	for _, skipped := range []string{".DS_Store", "docs/scratch.tmp", "ignored_dir/secret.txt", ".opensync.tmp.stale"} {
		if _, exists := backend.readFile(skipped); exists {
			t.Fatalf("ignored/reserved file %q was unexpectedly uploaded", skipped)
		}
	}

	// Run 2: idempotent no-op.
	runAndWait(t, sched, "task-up")
	run2 := store.lastRun()
	if run2.UploadedCnt != 0 || run2.DeletedCnt != 0 || run2.FailedCnt != 0 {
		t.Fatalf("expected idempotent run2, got %+v", run2)
	}

	// Delete local file and verify remote delete propagation.
	if err := os.Remove(filepath.Join(localRoot, "docs", "2026", "report.txt")); err != nil {
		t.Fatalf("remove local file: %v", err)
	}
	runAndWait(t, sched, "task-up")
	run3 := store.lastRun()
	if run3.Status != RunStatusSuccess || run3.DeletedCnt != 1 {
		t.Fatalf("run3 = %+v, want success with DeletedCnt=1", run3)
	}
	if _, exists := backend.readFile("docs/2026/report.txt"); exists {
		t.Fatalf("expected docs/2026/report.txt deleted on remote")
	}
	if _, exists := backend.readFile("photos/sunset.bin"); !exists {
		t.Fatalf("expected photos/sunset.bin preserved on remote")
	}
}

// --- 2. End-to-End download_only + atomic temp-file + trash_local ---

func TestEndToEndDownloadOnlyAndTrashLocal(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	sink := &mockEventSink{}
	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 2,
	})

	remoteMtime := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)
	backend.seedFile("music/track01.mp3", []byte("mp3-audio-payload"), remoteMtime)
	backend.seedFile("notes/todo.txt", []byte("buy milk"), remoteMtime)

	store.addTask(TaskSpec{
		ID:                  "task-dn",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/mirror",
		Mode:                ModeDownloadOnly,
		ConflictPolicy:      ConflictRemoteWins,
		DeletePolicy:        DeleteTrashLocal,
		Concurrency:         2,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	// Run 1: atomic downloads.
	runAndWait(t, sched, "task-dn")
	run1 := store.lastRun()
	if run1.Status != RunStatusSuccess || run1.DownloadedCnt != 2 {
		t.Fatalf("run1 = %+v, want success DownloadedCnt=2", run1)
	}

	gotBytes, err := os.ReadFile(filepath.Join(localRoot, "music", "track01.mp3"))
	if err != nil || string(gotBytes) != "mp3-audio-payload" {
		t.Fatalf("downloaded file mismatch: %q, err=%v", string(gotBytes), err)
	}
	fi, err := os.Stat(filepath.Join(localRoot, "music", "track01.mp3"))
	if err != nil {
		t.Fatalf("stat downloaded file: %v", err)
	}
	if diff := fi.ModTime().UTC().Sub(remoteMtime); diff < -time.Second || diff > time.Second {
		t.Fatalf("mtime not preserved: got %v, want %v", fi.ModTime().UTC(), remoteMtime)
	}

	// Ensure no stray .opensync.tmp.* files remain anywhere.
	_ = filepath.WalkDir(localRoot, func(p string, d os.DirEntry, _ error) error {
		if d != nil && strings.HasPrefix(d.Name(), TempPrefix) {
			t.Errorf("leftover temp file found: %s", p)
		}
		return nil
	})

	// Delete file on remote -> second run must move local file into .opensync_trash/<timestamp>/music/track01.mp3.
	backend.deleteDirect("music/track01.mp3")
	runAndWait(t, sched, "task-dn")
	run2 := store.lastRun()
	if run2.Status != RunStatusSuccess || run2.DeletedCnt != 1 {
		t.Fatalf("run2 = %+v, want success DeletedCnt=1", run2)
	}

	if _, err := os.Stat(filepath.Join(localRoot, "music", "track01.mp3")); !os.IsNotExist(err) {
		t.Fatalf("expected music/track01.mp3 removed from live path, stat err=%v", err)
	}

	// Verify file exists under .opensync_trash/<timestamp>/music/track01.mp3 with intact contents.
	trashRoot := filepath.Join(localRoot, TrashDir)
	var trashedFile string
	_ = filepath.WalkDir(trashRoot, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(filepath.ToSlash(p), "/music/track01.mp3") {
			trashedFile = p
		}
		return nil
	})
	if trashedFile == "" {
		t.Fatalf("expected trashed file under %s/<timestamp>/music/track01.mp3", trashRoot)
	}
	trashData, err := os.ReadFile(trashedFile)
	if err != nil || string(trashData) != "mp3-audio-payload" {
		t.Fatalf("trashed file contents mismatch: %q, err=%v", string(trashData), err)
	}

	// Run 3: idempotent (trash directory ignored).
	runAndWait(t, sched, "task-dn")
	run3 := store.lastRun()
	if run3.UploadedCnt != 0 || run3.DownloadedCnt != 0 || run3.DeletedCnt != 0 {
		t.Fatalf("expected idempotent run3 after trash_local, got %+v", run3)
	}
}

// --- 3. End-to-End bidirectional conflict + idempotent follow-up ---

func TestEndToEndBidirectionalConflictAndIdempotency(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	sink := &mockEventSink{}
	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 2,
	})

	writeLocalFile(t, localRoot, "shared.txt", "initial-v1")

	store.addTask(TaskSpec{
		ID:                  "task-bi",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/sync",
		Mode:                ModeBidirectional,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		Concurrency:         2,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	// Run 1: converge initial version.
	runAndWait(t, sched, "task-bi")
	if got, ok := backend.readFile("shared.txt"); !ok || string(got) != "initial-v1" {
		t.Fatalf("initial sync failed: %q (ok=%v)", string(got), ok)
	}

	// Concurrent edits on both sides (bump mtime clearly past 1s tolerance window).
	future := time.Now().UTC().Add(10 * time.Second).Truncate(time.Second)
	absShared := writeLocalFile(t, localRoot, "shared.txt", "local-edit-v2")
	_ = os.Chtimes(absShared, future, future)
	backend.seedFile("shared.txt", []byte("remote-edit-v2-different"), future.Add(5*time.Second))

	// Run 2: conflict keep_both_rename_local.
	runAndWait(t, sched, "task-bi")
	run2 := store.lastRun()
	if run2.Status != RunStatusSuccess {
		t.Fatalf("run2 status = %q, err=%q", run2.Status, run2.ErrorSummary)
	}
	if run2.ConflictCnt != 1 {
		t.Fatalf("run2 ConflictCnt = %d, want 1", run2.ConflictCnt)
	}
	if sink.countType("conflict.new") != 1 {
		t.Fatalf("conflict.new event count = %d, want 1", sink.countType("conflict.new"))
	}

	store.mu.Lock()
	if len(store.conflicts) != 1 {
		t.Fatalf("stored conflicts = %d, want 1", len(store.conflicts))
	}
	copyPath := store.conflicts[0].ConflictCopyPath
	store.mu.Unlock()
	if copyPath == "" || !strings.Contains(copyPath, ".conflict-") {
		t.Fatalf("unexpected ConflictCopyPath = %q", copyPath)
	}

	// Verify local & remote both have remote original at shared.txt AND local edit at copyPath!
	locOrig, err := os.ReadFile(absShared)
	if err != nil || string(locOrig) != "remote-edit-v2-different" {
		t.Fatalf("local shared.txt = %q (err=%v), want remote-edit-v2-different", string(locOrig), err)
	}
	locCopy, err := os.ReadFile(filepath.Join(localRoot, filepath.FromSlash(copyPath)))
	if err != nil || string(locCopy) != "local-edit-v2" {
		t.Fatalf("local conflict copy %q = %q (err=%v), want local-edit-v2", copyPath, string(locCopy), err)
	}
	remOrig, ok := backend.readFile("shared.txt")
	if !ok || string(remOrig) != "remote-edit-v2-different" {
		t.Fatalf("remote shared.txt = %q (ok=%v)", string(remOrig), ok)
	}
	remCopy, ok := backend.readFile(copyPath)
	if !ok || string(remCopy) != "local-edit-v2" {
		t.Fatalf("remote conflict copy %q = %q (ok=%v)", copyPath, string(remCopy), ok)
	}

	// Run 3: follow-up run MUST emit 0 actions (fully idempotent!).
	runAndWait(t, sched, "task-bi")
	run3 := store.lastRun()
	if run3.Status != RunStatusSuccess ||
		run3.UploadedCnt != 0 ||
		run3.DownloadedCnt != 0 ||
		run3.MovedCnt != 0 ||
		run3.DeletedCnt != 0 ||
		run3.ConflictCnt != 0 ||
		run3.FailedCnt != 0 {
		t.Fatalf("expected 0-action idempotent follow-up run, got %+v", run3)
	}
}

// --- 4. Mass Delete Circuit Breaker + ApproveCircuit ---

func TestMassDeleteCircuitBreakerAndApprove(t *testing.T) {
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

	const totalFiles = 60
	const deleteFiles = 55
	for i := 0; i < totalFiles; i++ {
		writeLocalFile(t, localRoot, fmt.Sprintf("f_%03d.txt", i), fmt.Sprintf("payload-%d", i))
	}

	store.addTask(TaskSpec{
		ID:                  "task-cb",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/cb",
		Mode:                ModeBidirectional,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		Concurrency:         4,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	// Run 1: upload all 60 files.
	runAndWait(t, sched, "task-cb")
	if got := len(backend.listPaths()); got != totalFiles {
		t.Fatalf("remote file count after initial upload = %d, want %d", got, totalFiles)
	}
	if err := sched.ApproveCircuit(context.Background(), "task-cb", "unknown"); !errors.Is(err, ErrDeletePlanChanged) {
		t.Fatalf("approval without a deletion plan: %v", err)
	}

	// Delete 55 local files (> 50 files AND 91.7% >= 50%).
	for i := 0; i < deleteFiles; i++ {
		if err := os.Remove(filepath.Join(localRoot, fmt.Sprintf("f_%03d.txt", i))); err != nil {
			t.Fatalf("remove file %d: %v", i, err)
		}
	}

	// Run 2: MUST trip circuit_open and execute ZERO remote deletions!
	runAndWait(t, sched, "task-cb")
	run2 := store.lastRun()
	if run2.Status != RunStatusCircuitOpen {
		t.Fatalf("run2 status = %q, want %q", run2.Status, RunStatusCircuitOpen)
	}
	if store.statusOf("task-cb") != StatusCircuitOpen {
		t.Fatalf("task status = %q, want %q", store.statusOf("task-cb"), StatusCircuitOpen)
	}
	if got := len(backend.listPaths()); got != totalFiles {
		t.Fatalf("mass delete guard leaked deletes! remote count = %d, want %d", got, totalFiles)
	}
	if sink.countType("system.alert") == 0 {
		t.Fatalf("expected system.alert event when circuit opens")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	approvedID := sched.DeletePlanID("task-cb")
	if approvedID == "" {
		t.Fatal("expected a deletion plan")
	}
	// Keep the count unchanged while changing a target path.
	writeLocalFile(t, localRoot, "f_000.txt", "payload-0")
	if err := os.Remove(filepath.Join(localRoot, "f_055.txt")); err != nil {
		t.Fatal(err)
	}
	if err := sched.ApproveCircuit(ctx, "task-cb", approvedID); err != nil {
		t.Fatal(err)
	}
	if err := sched.WaitTaskIdle(ctx, "task-cb"); err != nil {
		t.Fatal(err)
	}
	newPlanID := sched.DeletePlanID("task-cb")
	if got := len(backend.listPaths()); got != totalFiles || newPlanID == "" || newPlanID == approvedID {
		t.Fatalf("changed plan: %d files left, plan %q", got, newPlanID)
	}
	if err := sched.ApproveCircuit(ctx, "task-cb", approvedID); !errors.Is(err, ErrDeletePlanChanged) {
		t.Fatalf("stale approval: %v", err)
	}
	if err := sched.ApproveCircuit(ctx, "task-cb", newPlanID); err != nil {
		t.Fatalf("ApproveCircuit: %v", err)
	}
	if err := sched.WaitTaskIdle(ctx, "task-cb"); err != nil {
		t.Fatalf("WaitTaskIdle after approve: %v", err)
	}

	run3 := store.lastRun()
	if run3.Status != RunStatusSuccess {
		t.Fatalf("run3 status = %q, err=%q, want success", run3.Status, run3.ErrorSummary)
	}
	if run3.DeletedCnt != deleteFiles {
		t.Fatalf("run3 DeletedCnt = %d, want %d", run3.DeletedCnt, deleteFiles)
	}
	if store.statusOf("task-cb") != StatusIdle {
		t.Fatalf("task status after approve = %q, want idle", store.statusOf("task-cb"))
	}
	if got := len(backend.listPaths()); got != totalFiles-deleteFiles {
		t.Fatalf("remote remaining files = %d, want %d", got, totalFiles-deleteFiles)
	}
	if err := sched.ApproveCircuit(ctx, "task-cb", newPlanID); !errors.Is(err, ErrDeletePlanChanged) {
		t.Fatalf("approval must be consumed: %v", err)
	}
}

// --- 5. LocalWatcher Auto-Sync & Echo Suppression ---

func TestLocalWatcherAutoSyncAndEchoSuppression(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	sink := &mockEventSink{}
	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 2,
	})

	// Seed a remote file so Run 1 performs a local download while watcher is active!
	backend.seedFile("from_cloud.txt", []byte("cloud-content"), time.Now().UTC().Truncate(time.Second))

	store.addTask(TaskSpec{
		ID:                  "task-watch",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/watch",
		Mode:                ModeBidirectional,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		WatchEnabled:        true,
		ScanIntervalSec:     3600, // disable scheduled tick during this test
		DeltaIntervalSec:    3600,
		Concurrency:         2,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(
		store,
		backend,
		sink,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{
			DebounceWindow:  100 * time.Millisecond,
			StabilityWindow: 25 * time.Millisecond,
		}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("sched.Start: %v", err)
	}
	defer sched.Stop()

	// Trigger initial sync that downloads from_cloud.txt onto watched localRoot.
	runAndWait(t, sched, "task-watch")
	if gotRuns := len(store.getRuns()); gotRuns != 1 {
		t.Fatalf("expected 1 run after initial sync, got %d", gotRuns)
	}
	if data, err := os.ReadFile(filepath.Join(localRoot, "from_cloud.txt")); err != nil || string(data) != "cloud-content" {
		t.Fatalf("from_cloud.txt missing after download: %q, err=%v", string(data), err)
	}

	// Wait > 3x debounce+stability window and assert echo-suppressed download did NOT re-trigger!
	time.Sleep(380 * time.Millisecond)
	if gotRuns := len(store.getRuns()); gotRuns != 1 {
		t.Fatalf("echo suppression failed: expected still 1 run after download, got %d (%+v)", gotRuns, store.getRuns())
	}

	// Now create a genuine local file -> watcher must debounce, verify stability, and auto-sync!
	writeLocalFile(t, localRoot, "from_local.txt", "hello-via-fsnotify")

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if data, ok := backend.readFile("from_local.txt"); ok && string(data) == "hello-via-fsnotify" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	data, ok := backend.readFile("from_local.txt")
	if !ok || string(data) != "hello-via-fsnotify" {
		t.Fatalf("expected watcher to auto-upload from_local.txt; remote paths=%v, runs=%+v", backend.listPaths(), store.getRuns())
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waitCancel()
	_ = sched.WaitTaskIdle(waitCtx, "task-watch")

	runs := store.getRuns()
	if len(runs) < 2 {
		t.Fatalf("expected at least 2 runs (manual + watch), got %d", len(runs))
	}
	if runs[1].TriggerType != TriggerWatch {
		t.Fatalf("second run trigger_type = %q, want %q", runs[1].TriggerType, TriggerWatch)
	}
}

// --- 6. Auth Expired Handling ---

func TestAuthExpiredHaltsTaskAndMarksRemote(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	sink := &mockEventSink{}
	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 1,
	})

	for i := 0; i < 5; i++ {
		writeLocalFile(t, localRoot, fmt.Sprintf("item_%d.txt", i), "secret-data")
	}
	backend.failAuthOnPut.Store(true)

	store.addTask(TaskSpec{
		ID:                  "task-auth",
		RemoteID:            "rem-quark-1",
		LocalPath:           localRoot,
		RemotePath:          "/auth",
		Mode:                ModeUploadOnly,
		ConflictPolicy:      ConflictLocalWins,
		DeletePolicy:        DeletePropagate,
		Concurrency:         1,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	runAndWait(t, sched, "task-auth")

	run := store.lastRun()
	if run.Status != RunStatusFailed {
		t.Fatalf("run status = %q, want failed", run.Status)
	}
	if store.statusOf("task-auth") != StatusAuthExpired {
		t.Fatalf("task status = %q, want %q", store.statusOf("task-auth"), StatusAuthExpired)
	}

	store.mu.Lock()
	authErr := store.remoteAuthErr["rem-quark-1"]
	store.mu.Unlock()
	if authErr == "" {
		t.Fatalf("expected remote rem-quark-1 marked auth_expired in StateStore")
	}
	if sink.countType("remote.alert") == 0 {
		t.Fatalf("expected remote.alert broadcast on auth expiry")
	}
	// Remaining files must not have been uploaded once auth failed on first attempt.
	if puts := backend.putCount.Load(); puts != 0 {
		t.Fatalf("expected 0 successful puts after ErrAuthExpired, got %d", puts)
	}
}

// --- 7. Level 1 Lazy Hashing + Pure-Go QuickXorHash ---

func TestScanLocalLazyHashAndQuickXor(t *testing.T) {
	// Verify QuickXorHash matches Microsoft's reference vector for empty and non-empty inputs.
	hEmpty := newQuickXorHash()
	if got := hex.EncodeToString(hEmpty.Sum(nil)); got != "0000000000000000000000000000000000000000" {
		t.Fatalf("QuickXorHash('') = %s, want all zeros", got)
	}
	// Verify deterministic non-empty hash consistency across chunk boundaries.
	payload := []byte("The quick brown fox jumps over the lazy dog 1234567890!")
	h1 := newQuickXorHash()
	_, _ = h1.Write(payload)
	h2 := newQuickXorHash()
	_, _ = h2.Write(payload[:7])
	_, _ = h2.Write(payload[7:29])
	_, _ = h2.Write(payload[29:])
	if !bytes.Equal(h1.Sum(nil), h2.Sum(nil)) {
		t.Fatalf("QuickXorHash streaming mismatch: %x vs %x", h1.Sum(nil), h2.Sum(nil))
	}

	// End-to-end Level 1 Lazy Hashing: drift local mtime without changing content -> 0 re-uploads!
	localRoot := t.TempDir()
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashQuickXor,
		DefaultConcurrency: 1,
	})

	absPath := writeLocalFile(t, localRoot, "doc.txt", "unchanged-content")
	store.addTask(TaskSpec{
		ID:                  "task-lazy",
		RemoteID:            "rem-od",
		LocalPath:           localRoot,
		RemotePath:          "/od",
		Mode:                ModeBidirectional,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		Concurrency:         1,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()

	runAndWait(t, sched, "task-lazy")
	if backend.putCount.Load() != 1 {
		t.Fatalf("expected 1 initial upload, got %d", backend.putCount.Load())
	}

	// Drift local mtime by +2 hours without modifying bytes.
	drifted := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(absPath, drifted, drifted); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	runAndWait(t, sched, "task-lazy")
	if backend.putCount.Load() != 1 {
		t.Fatalf("Level 1 lazy hash failed: file was needlessly re-uploaded (putCount=%d)", backend.putCount.Load())
	}
	if store.lastRun().UploadedCnt != 0 {
		t.Fatalf("expected 0 uploads on mtime-only drift, got %+v", store.lastRun())
	}
}

// --- 8. ScanRemote Incremental Delta + Reset Fallback + GDrive Filters ---

func TestScanRemoteDeltaAndGDriveFilters(t *testing.T) {
	ctx := context.Background()
	t1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Minute)

	backend := newMockBackend(provider.Capabilities{
		HasFileID:           true,
		SupportsDelta:       true,
		AllowsDuplicateName: true,
		PreferredHash:       provider.HashMD5,
	})
	backend.seedFile("keep.txt", []byte("ok"), t1)
	// Inject a Google Workspace virtual doc + duplicate name in root "".
	backend.extraListItems[""] = []provider.RemoteEntry{
		{
			RemoteID: "gdoc-1",
			ParentID: "",
			Name:     "OnlineDoc",
			RelPath:  "OnlineDoc",
			MimeType: "application/vnd.google-apps.document",
			ModTime:  t1,
		},
		{
			RemoteID: "dup-old",
			ParentID: "",
			Name:     "dup.txt",
			RelPath:  "dup.txt",
			Size:     5,
			ModTime:  t1,
		},
		{
			RemoteID: "dup-new",
			ParentID: "",
			Name:     "dup.txt",
			RelPath:  "dup.txt",
			Size:     9,
			ModTime:  t2,
		},
	}

	deltaCall := 0
	backend.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
		deltaCall++
		if cursor == "" {
			return nil, "cursor-1", false, nil
		}
		if cursor == "cursor-1" {
			return []provider.DeltaChange{
				{
					RemoteID:  "file-new",
					RelPath:   "sub/added.txt",
					EntryType: "file",
					Size:      12,
					ModTime:   t2,
				},
				{
					RemoteID:  "dup-new",
					RelPath:   "dup.txt",
					EntryType: "file",
					Deleted:   true,
				},
			}, "cursor-2", false, nil
		}
		// Simulate expired cursor forcing resetRequired=true fallback to full BFS.
		return nil, "", true, nil
	}

	ignore := NewIgnoreMatcher(DefaultIgnoreRules())

	// Pass 1: Full BFS (empty cursor) filters virtual docs, deduplicates dup.txt, obtains cursor-1.
	snap1, cur1, err := ScanRemote(ctx, backend, ignore, nil, "", false)
	if err != nil {
		t.Fatalf("ScanRemote pass1: %v", err)
	}
	if cur1 != "cursor-1" {
		t.Fatalf("cur1 = %q, want cursor-1", cur1)
	}
	if _, hasVirtual := snap1["OnlineDoc"]; hasVirtual {
		t.Fatalf("Google virtual doc was not filtered out")
	}
	if dup, ok := snap1["dup.txt"]; !ok || dup.RemoteID != "dup-new" {
		t.Fatalf("expected newest duplicate dup-new kept, got %+v (ok=%v)", dup, ok)
	}

	// Pass 2: Incremental delta from cursor-1 applies add + delete without BFS.
	snap2, cur2, err := ScanRemote(ctx, backend, ignore, snap1, cur1, false)
	if err != nil {
		t.Fatalf("ScanRemote pass2: %v", err)
	}
	if cur2 != "cursor-2" {
		t.Fatalf("cur2 = %q, want cursor-2", cur2)
	}
	if _, ok := snap2["sub/added.txt"]; !ok {
		t.Fatalf("expected delta-added file sub/added.txt in snap2")
	}
	if _, ok := snap2["sub"]; !ok {
		t.Fatalf("expected ancestor dir sub synthesized in snap2")
	}
	if _, stillHas := snap2["dup.txt"]; stillHas {
		t.Fatalf("expected delta-deleted dup.txt removed from snap2")
	}

	// Pass 3: resetRequired falls back to full BFS and re-acquires cursor-1.
	snap3, cur3, err := ScanRemote(ctx, backend, ignore, snap2, cur2, false)
	if err != nil {
		t.Fatalf("ScanRemote pass3: %v", err)
	}
	if cur3 != "cursor-1" {
		t.Fatalf("cur3 = %q, want cursor-1 after reset fallback", cur3)
	}
	if _, ok := snap3["keep.txt"]; !ok {
		t.Fatalf("expected keep.txt after full BFS fallback")
	}
}

// --- 9. Bandwidth Throttling + ProgressTracker ---

func TestRateLimitedReaderAndProgressTracker(t *testing.T) {
	sink := &mockEventSink{}
	pt := NewProgressTracker(sink, 30*time.Millisecond)
	defer pt.Close()

	data := bytes.Repeat([]byte("a"), 20*1024) // 20 KiB
	taskLim := NewBandwidthLimiter(128)        // 128 KiB/s
	globLim := NewBandwidthLimiter(256)        // 256 KiB/s

	txID := pt.StartTransfer("t1", "big.bin", "upload", int64(len(data)))
	rlr := NewRateLimitedReader(context.Background(), bytes.NewReader(data), taskLim, globLim, func(delta int64) {
		pt.AddBytes(txID, delta)
	})

	out, err := io.ReadAll(rlr)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(out) != len(data) {
		t.Fatalf("read %d bytes, want %d", len(out), len(data))
	}

	snapActive := pt.Snapshot()
	if len(snapActive.Transfers) != 1 || snapActive.Transfers[0].BytesDone != int64(len(data)) {
		t.Fatalf("unexpected active snapshot: %+v", snapActive)
	}

	pt.FinishTransfer(txID)

	snapIdle := pt.Snapshot()
	if len(snapIdle.Transfers) != 0 || snapIdle.UploadBPS != 0 || snapIdle.DownloadBPS != 0 {
		t.Fatalf("expected zero idle snapshot, got %+v", snapIdle)
	}
	if sink.countType("transfer.snapshot") == 0 {
		t.Fatalf("expected final zero transfer.snapshot broadcast")
	}

	// Context cancellation aborts wait promptly.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	slowLim := NewBandwidthLimiter(1)
	_, err = NewRateLimitedReader(cancelCtx, bytes.NewReader(data), slowLim, nil, nil).Read(make([]byte, 4096))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestProgressTrackerTaskBatch(t *testing.T) {
	sink := &mockEventSink{}
	pt := NewProgressTracker(sink, 30*time.Millisecond)
	defer pt.Close()

	pt.BeginTaskBatch("task-1", []TaskTransferBatchItem{
		{Direction: "upload", Files: 2, Bytes: 300},
	})

	snap := pt.Snapshot()
	if len(snap.TaskProgress) != 1 {
		t.Fatalf("expected one task progress entry, got %+v", snap.TaskProgress)
	}
	if got := snap.TaskProgress[0]; got.FilesDone != 0 || got.FilesTotal != 2 || got.BytesDone != 0 || got.BytesTotal != 300 {
		t.Fatalf("unexpected initial task progress: %+v", got)
	}

	txID := pt.StartTransfer("task-1", "first.bin", "upload", 100)
	pt.AddBytes(txID, 40)
	snap = pt.Snapshot()
	if got := snap.TaskProgress[0]; got.BytesDone != 40 || got.FilesDone != 0 {
		t.Fatalf("active bytes should be reflected before completion: %+v", got)
	}

	pt.FinishTransfer(txID)
	pt.CompleteTaskBatch("task-1", "upload", 100)
	snap = pt.Snapshot()
	if got := snap.TaskProgress[0]; got.FilesDone != 1 || got.BytesDone != 100 {
		t.Fatalf("completed task progress mismatch: %+v", got)
	}

	pt.FinishTaskBatch("task-1")
	snap = pt.Snapshot()
	if len(snap.TaskProgress) != 0 {
		t.Fatalf("expected task progress to clear after FinishTaskBatch, got %+v", snap.TaskProgress)
	}
}

// --- 10. Pause / Resume / Rescan & Watcher Quota Alert ---

func TestPauseResumeRescanAndInotifyQuotaAlert(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	sink := &mockEventSink{}
	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 1,
	})

	writeLocalFile(t, localRoot, "a.txt", "alpha")
	writeLocalFile(t, localRoot, "b.txt", "beta")
	backend.putDelay = 120 * time.Millisecond

	store.addTask(TaskSpec{
		ID:                  "task-ctrl",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/ctrl",
		Mode:                ModeUploadOnly,
		ConflictPolicy:      ConflictLocalWins,
		DeletePolicy:        DeletePropagate,
		Concurrency:         1,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	ctx := context.Background()
	if err := sched.RunNow(ctx, "task-ctrl", TriggerManual); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	// Concurrent RunNow must be rejected with ErrTaskAlreadyRunning.
	if err := sched.RunNow(ctx, "task-ctrl", TriggerManual); !errors.Is(err, ErrTaskAlreadyRunning) {
		t.Fatalf("expected ErrTaskAlreadyRunning, got %v", err)
	}

	// Pause mid-run.
	if err := sched.Pause("task-ctrl"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := sched.WaitTaskIdle(waitCtx, "task-ctrl"); err != nil {
		t.Fatalf("WaitTaskIdle after Pause: %v", err)
	}
	if store.statusOf("task-ctrl") != StatusPaused {
		t.Fatalf("status after pause = %q, want paused", store.statusOf("task-ctrl"))
	}

	// Resume completes remaining files.
	backend.putDelay = 0
	if err := sched.Resume(waitCtx, "task-ctrl"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := sched.WaitTaskIdle(waitCtx, "task-ctrl"); err != nil {
		t.Fatalf("WaitTaskIdle after Resume: %v", err)
	}
	if _, ok := backend.readFile("a.txt"); !ok {
		t.Fatalf("expected a.txt uploaded after resume")
	}
	if _, ok := backend.readFile("b.txt"); !ok {
		t.Fatalf("expected b.txt uploaded after resume")
	}

	// Rescan resets sync state and converges cleanly.
	if err := sched.Rescan(waitCtx, "task-ctrl"); err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	if err := sched.WaitTaskIdle(waitCtx, "task-ctrl"); err != nil {
		t.Fatalf("WaitTaskIdle after Rescan: %v", err)
	}
	if store.lastRun().Status != RunStatusSuccess {
		t.Fatalf("rescan run status = %q, want success", store.lastRun().Status)
	}

	// Verify inotify quota 80% cap emits system.alert cleanly.
	quotaDir := t.TempDir()
	for i := 0; i < 4; i++ {
		if err := os.MkdirAll(filepath.Join(quotaDir, fmt.Sprintf("d%d", i)), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	qSink := &mockEventSink{}
	w, err := NewLocalWatcher(nil, qSink, WatcherConfig{
		DebounceWindow: 50 * time.Millisecond,
		MaxWatchRatio:  0.80,
		MaxUserWatches: 3, // 80% of 3 => cap 2 watches!
	})
	if err != nil {
		t.Fatalf("NewLocalWatcher: %v", err)
	}
	defer w.Close()

	if err := w.AddTask("tq", quotaDir, NewIgnoreMatcher(DefaultIgnoreRules())); err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	watched, limit := w.WatchStats()
	if limit != 3 || watched > 2 {
		t.Fatalf("expected watched <= 2 (80%% of 3), got watched=%d limit=%d", watched, limit)
	}
	if qSink.countType("system.alert") != 1 {
		t.Fatalf("expected exactly 1 system.alert for inotify quota, got %d", qSink.countType("system.alert"))
	}
}

func TestInitialSyncAutoSkipsIdenticalFiles(t *testing.T) {
	t.Run("hash_backed_skips_identical_and_detects_real_conflict", func(t *testing.T) {
		sameMtime := time.Date(2026, 6, 15, 23, 50, 3, 0, time.UTC)
		diffMtime := sameMtime.Add(2 * time.Hour)

		for _, mode := range []SyncMode{ModeUploadOnly, ModeDownloadOnly, ModeBidirectional} {
			t.Run(string(mode), func(t *testing.T) {
				localRoot := t.TempDir()
				store := newMockStateStore()
				sink := &mockEventSink{}
				backend := newMockBackend(provider.Capabilities{
					HasFileID:          true,
					SupportsServerMove: true,
					SupportsSetModTime: true,
					PreferredHash:      provider.HashMD5,
					DefaultConcurrency: 2,
				})

				sameBytes := bytes.Repeat([]byte("apk-payload-0123456789"), 2048)
				diffMtimeBytes := []byte("identical-content-with-different-mtime")
				localDiffBytes := []byte("same-length-LOCAL-bytes!")
				remoteDiffBytes := []byte("same-length-CLOUD-bytes!")

				pSame := writeLocalFile(t, localRoot, "Blued_7.39.0.apk", string(sameBytes))
				_ = os.Chtimes(pSame, sameMtime, sameMtime)
				backend.seedFile("Blued_7.39.0.apk", sameBytes, sameMtime)

				pDiffMtime := writeLocalFile(t, localRoot, "sub/same_diff_mtime.bin", string(diffMtimeBytes))
				_ = os.Chtimes(pDiffMtime, sameMtime, sameMtime)
				backend.seedFile("sub/same_diff_mtime.bin", diffMtimeBytes, diffMtime)

				pEmpty := writeLocalFile(t, localRoot, "empty.txt", "")
				_ = os.Chtimes(pEmpty, sameMtime, sameMtime)
				backend.seedFile("empty.txt", nil, diffMtime)

				pConflict := writeLocalFile(t, localRoot, "conflict.bin", string(localDiffBytes))
				_ = os.Chtimes(pConflict, sameMtime, sameMtime)
				backend.seedFile("conflict.bin", remoteDiffBytes, sameMtime)

				store.addTask(TaskSpec{
					ID:                  "task-skip-" + string(mode),
					RemoteID:            "rem-gdrive",
					LocalPath:           localRoot,
					RemotePath:          "/temp",
					Mode:                mode,
					ConflictPolicy:      ConflictSkip,
					DeletePolicy:        DeletePropagate,
					Concurrency:         2,
					MassDeleteThreshold: 0.5,
					Enabled:             true,
				})

				sched := NewScheduler(store, backend, sink)
				defer sched.Stop()

				// Run 1: identical files MUST be automatically skipped and converged into baseline.
				runAndWait(t, sched, "task-skip-"+string(mode))
				run1 := store.lastRun()
				if run1.Status != RunStatusSuccess {
					t.Fatalf("run1 status = %q, err = %q", run1.Status, run1.ErrorSummary)
				}
				if run1.UploadedCnt != 0 || run1.DownloadedCnt != 0 || backend.putCount.Load() != 0 {
					t.Fatalf("expected 0 transfers for identical/skipped files, got run=%+v putCount=%d", run1, backend.putCount.Load())
				}
				if run1.ConflictCnt != 1 {
					t.Fatalf("expected exactly 1 real conflict (conflict.bin), got ConflictCnt=%d conflicts=%+v", run1.ConflictCnt, store.conflicts)
				}

				store.mu.Lock()
				c := store.conflicts[0]
				base := store.baselines["task-skip-"+string(mode)]
				store.mu.Unlock()

				if c.RelPath != "conflict.bin" || c.ConflictType != ConflictTypeCreateCreate {
					t.Fatalf("unexpected conflict record: %+v", c)
				}
				wantLocalSum := md5.Sum(localDiffBytes)
				if c.LocalMeta.HashAlgo != "md5" || c.LocalMeta.Hash != hex.EncodeToString(wantLocalSum[:]) {
					t.Fatalf("expected LocalMeta.Hash populated on real conflict, got %+v", c.LocalMeta)
				}
				for _, converged := range []string{"Blued_7.39.0.apk", "sub/same_diff_mtime.bin", "empty.txt"} {
					if _, ok := base[converged]; !ok {
						t.Fatalf("expected identical file %q converged into tree_baseline", converged)
					}
				}
				if _, ok := base["conflict.bin"]; ok {
					t.Fatalf("expected conflicted file conflict.bin NOT in tree_baseline")
				}

				// Run 2: converged identical files stay skipped with 0 transfers.
				runAndWait(t, sched, "task-skip-"+string(mode))
				run2 := store.lastRun()
				if run2.Status != RunStatusSuccess || run2.UploadedCnt != 0 || run2.DownloadedCnt != 0 || run2.ConflictCnt != 1 {
					t.Fatalf("unexpected run2: %+v", run2)
				}
			})
		}
	})

	t.Run("hashless_webdav_skips_matching_size_and_mtime", func(t *testing.T) {
		localRoot := t.TempDir()
		store := newMockStateStore()
		backend := newMockBackend(provider.Capabilities{
			HasFileID:          false,
			SupportsServerMove: true,
			SupportsSetModTime: true,
			PreferredHash:      provider.HashNone,
			DefaultConcurrency: 2,
		})

		sameMtime := time.Date(2026, 6, 15, 23, 50, 3, 0, time.UTC)
		payload := []byte("already-synced-webdav-file")
		p := writeLocalFile(t, localRoot, "archive.zip", string(payload))
		_ = os.Chtimes(p, sameMtime, sameMtime)
		backend.seedFile("archive.zip", payload, sameMtime)

		store.addTask(TaskSpec{
			ID:                  "task-dav-skip",
			RemoteID:            "rem-dav",
			LocalPath:           localRoot,
			RemotePath:          "/existing",
			Mode:                ModeBidirectional,
			ConflictPolicy:      ConflictKeepBothRenameLocal,
			DeletePolicy:        DeletePropagate,
			Concurrency:         2,
			MassDeleteThreshold: 0.5,
			Enabled:             true,
		})

		sched := NewScheduler(store, backend, nil)
		defer sched.Stop()

		runAndWait(t, sched, "task-dav-skip")
		run1 := store.lastRun()
		if run1.Status != RunStatusSuccess || run1.UploadedCnt != 0 || run1.DownloadedCnt != 0 || run1.ConflictCnt != 0 {
			t.Fatalf("expected hashless matching size+mtime file auto-skipped, got %+v", run1)
		}
	})

	t.Run("rescan_auto_skips_already_synced_files", func(t *testing.T) {
		localRoot := t.TempDir()
		store := newMockStateStore()
		backend := newMockBackend(provider.Capabilities{
			HasFileID:          true,
			SupportsServerMove: true,
			SupportsSetModTime: false, // like Quark/123Pan where remote mtime differs from local
			PreferredHash:      provider.HashMD5,
			DefaultConcurrency: 2,
		})

		writeLocalFile(t, localRoot, "movie.mkv", "video-bytes-unchanged")
		store.addTask(TaskSpec{
			ID:                  "task-rescan-skip",
			RemoteID:            "rem-quark",
			LocalPath:           localRoot,
			RemotePath:          "/movies",
			Mode:                ModeUploadOnly,
			ConflictPolicy:      ConflictSkip,
			DeletePolicy:        DeletePropagate,
			Concurrency:         2,
			MassDeleteThreshold: 0.5,
			Enabled:             true,
		})

		sched := NewScheduler(store, backend, nil)
		defer sched.Stop()

		// Run 1 uploads movie.mkv.
		runAndWait(t, sched, "task-rescan-skip")
		if backend.putCount.Load() != 1 {
			t.Fatalf("expected 1 upload on run1, got %d", backend.putCount.Load())
		}

		// Rescan clears baseline/trees; Run 2 must verify MD5 and skip with 0 uploads & 0 conflicts!
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := sched.Rescan(ctx, "task-rescan-skip"); err != nil {
			t.Fatalf("Rescan: %v", err)
		}
		if err := sched.WaitTaskIdle(ctx, "task-rescan-skip"); err != nil {
			t.Fatalf("WaitTaskIdle after Rescan: %v", err)
		}

		run2 := store.lastRun()
		if run2.Status != RunStatusSuccess || run2.UploadedCnt != 0 || run2.ConflictCnt != 0 || backend.putCount.Load() != 1 {
			t.Fatalf("expected rescan to auto-skip identical file, got run2=%+v putCount=%d", run2, backend.putCount.Load())
		}
	})

	t.Run("hashless_oneway_keeps_unverified_files_as_conflicts", func(t *testing.T) {
		oldTime := time.Date(2021, 10, 5, 16, 17, 14, 0, time.UTC)
		uploadTime := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

		for _, mode := range []SyncMode{ModeUploadOnly, ModeDownloadOnly} {
			t.Run(string(mode), func(t *testing.T) {
				localRoot := t.TempDir()
				store := newMockStateStore()
				sink := &mockEventSink{}
				backend := newMockBackend(provider.Capabilities{
					HasFileID:          true,
					SupportsServerMove: true,
					SupportsSetModTime: false,
					PreferredHash:      provider.HashNone, // like Quark/UC file/sort listing without hashes
					DefaultConcurrency: 2,
				})

				for i := 1; i <= 5; i++ {
					rel := fmt.Sprintf("MobileBackup/2021/10/IMG_%03d.JPG", i)
					data := []byte(fmt.Sprintf("photo-bytes-payload-%03d", i))
					abs := writeLocalFile(t, localRoot, rel, string(data))
					_ = os.Chtimes(abs, oldTime, oldTime)
					backend.seedFile(rel, data, uploadTime)
				}

				taskID := "task-quark-existing-" + string(mode)
				store.addTask(TaskSpec{
					ID:                  taskID,
					RemoteID:            "rem-quark",
					LocalPath:           localRoot,
					RemotePath:          "/MobileBackup",
					Mode:                mode,
					ConflictPolicy:      ConflictKeepBothRenameLocal,
					DeletePolicy:        DeleteIgnore,
					Concurrency:         2,
					MassDeleteThreshold: 0.5,
					Enabled:             true,
				})

				sched := NewScheduler(store, backend, sink)
				defer sched.Stop()

				runAndWait(t, sched, taskID)
				run1 := store.lastRun()
				if run1.Status != RunStatusSuccess || run1.UploadedCnt != 0 || run1.DownloadedCnt != 0 || run1.ConflictCnt != 5 {
					t.Fatalf("expected 5 unresolved conflicts and no transfer, got %+v", run1)
				}
				if sink.countType("conflict.new") != 1 {
					t.Fatalf("expected a coalesced conflict.new event, got %d", sink.countType("conflict.new"))
				}
				store.mu.Lock()
				_, verified := store.baselines[taskID]["MobileBackup/2021/10/IMG_001.JPG"]
				store.mu.Unlock()
				if verified {
					t.Fatal("unverified file was added to the baseline")
				}
			})
		}
	})
}

type dedupBatchMockStore struct {
	*mockStateStore
	seenSkipped map[string]bool
}

func (s *dedupBatchMockStore) RecordConflicts(_ context.Context, taskID, _ string, conflicts []Conflict) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seenSkipped == nil {
		s.seenSkipped = make(map[string]bool)
	}
	inserted := 0
	firstIdx := -1
	for i, c := range conflicts {
		if c.ResolutionApplied == "skipped" && c.ConflictCopyPath == "" {
			key := taskID + "|" + c.RelPath + "|" + string(c.ConflictType)
			if s.seenSkipped[key] {
				continue
			}
			s.seenSkipped[key] = true
		}
		s.conflicts = append(s.conflicts, c)
		if firstIdx < 0 {
			firstIdx = i
		}
		inserted++
	}
	return inserted, firstIdx, nil
}

func TestConflictNotificationsCoalescedAndDeduplicated(t *testing.T) {
	localRoot := t.TempDir()
	store := &dedupBatchMockStore{mockStateStore: newMockStateStore()}
	sink := &mockEventSink{}
	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 2,
	})

	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	for i := 1; i <= 10; i++ {
		rel := fmt.Sprintf("batch/file_%02d.txt", i)
		abs := writeLocalFile(t, localRoot, rel, fmt.Sprintf("local-v1-%02d", i))
		_ = os.Chtimes(abs, now, now)
		backend.seedFile(rel, []byte(fmt.Sprintf("remote-v2-%02d-different", i)), now)
	}

	store.addTask(TaskSpec{
		ID:                  "task-coalesce",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/batch",
		Mode:                ModeUploadOnly,
		ConflictPolicy:      ConflictSkip,
		DeletePolicy:        DeleteIgnore,
		Concurrency:         2,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, sink)
	defer sched.Stop()

	// Run 1: 10 genuinely new skipped conflicts must emit at most ONE coalesced conflict.new event.
	runAndWait(t, sched, "task-coalesce")
	run1 := store.lastRun()
	if run1.Status != RunStatusSuccess || run1.ConflictCnt != 10 {
		t.Fatalf("unexpected run1: %+v", run1)
	}
	if got := sink.countType("conflict.new"); got != 1 {
		t.Fatalf("run1 conflict.new event count = %d, want 1 coalesced event", got)
	}
	sink.mu.Lock()
	var countField any
	for _, ev := range sink.events {
		if ev.Type == "conflict.new" {
			if m, ok := ev.Payload.(map[string]any); ok {
				countField = m["count"]
			}
		}
	}
	sink.mu.Unlock()
	if countField != 10 {
		t.Fatalf("coalesced conflict.new count = %v, want 10", countField)
	}

	// Run 2: all 10 skipped conflicts already exist -> MUST emit 0 additional conflict.new events!
	runAndWait(t, sched, "task-coalesce")
	if got := sink.countType("conflict.new"); got != 1 {
		t.Fatalf("run2 must not re-emit conflict.new for already-recorded skipped conflicts, total = %d, want 1", got)
	}
}
