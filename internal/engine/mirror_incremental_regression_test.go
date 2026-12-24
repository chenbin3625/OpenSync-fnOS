package engine

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestMirrorIncrementalNoChangeZeroTransfers(t *testing.T) {
	remoteMod := time.Unix(1700000000, 0)
	cases := []struct {
		name  string
		mode  SyncMode
		hash  provider.HashAlgo
		watch bool
	}{
		{name: "upload_md5_watch", mode: ModeMirrorUpload, hash: provider.HashMD5, watch: true},
		{name: "upload_hashless_watch", mode: ModeMirrorUpload, hash: provider.HashNone, watch: true},
		{name: "upload_md5_no_watch", mode: ModeMirrorUpload, hash: provider.HashMD5, watch: false},
		{name: "upload_hashless_no_watch", mode: ModeMirrorUpload, hash: provider.HashNone, watch: false},
		{name: "download_md5_watch", mode: ModeMirrorDownload, hash: provider.HashMD5, watch: true},
		{name: "download_hashless_watch", mode: ModeMirrorDownload, hash: provider.HashNone, watch: true},
		{name: "download_md5_no_watch", mode: ModeMirrorDownload, hash: provider.HashMD5, watch: false},
		{name: "download_hashless_no_watch", mode: ModeMirrorDownload, hash: provider.HashNone, watch: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			localRoot := t.TempDir()
			store := newMockStateStore()
			backend := newMockBackend(provider.Capabilities{
				SupportsDelta: true, HasFileID: true, PreferredHash: tc.hash,
				SupportsSetModTime: true,
			})
			const taskID = "mirror-zero"
			const rel = "doc.txt"
			const content = "stable-content"
			if tc.mode == ModeMirrorUpload {
				writeLocalFile(t, localRoot, rel, content)
			} else {
				backend.seedFile(rel, []byte(content), remoteMod)
			}
			var deltaCalls atomic.Int32
			backend.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
				deltaCalls.Add(1)
				if cursor == "" {
					return nil, "cursor-1", false, nil
				}
				return nil, cursor, false, nil
			}
			store.addTask(TaskSpec{
				ID: taskID, RemoteID: "remote", LocalPath: localRoot, RemotePath: "/mirror",
				Mode: tc.mode, WatchEnabled: tc.watch, Enabled: true, SupportsDelta: true,
			})
			s := NewScheduler(store, backend, &mockEventSink{}, WithTickInterval(time.Hour))
			if err := s.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			ctx := t.Context()

			runAndWait(t, s, taskID)
			if planID := s.DeletePlanID(taskID); planID != "" {
				approveMirrorPlan(t, s, taskID, planID)
			}
			initial := store.lastRun()
			if initial.Status != RunStatusSuccess {
				t.Fatalf("initial mirror run = %+v", initial)
			}
			if initial.UploadedCnt+initial.DownloadedCnt == 0 {
				t.Fatalf("expected initial transfer, got %+v", initial)
			}
			putBefore := backend.putCount.Load()

			trigger := TriggerDelta
			if tc.watch {
				complete, epoch := s.watcher.TaskWatchState(taskID)
				if !complete {
					t.Fatal("expected local watch to be complete")
				}
				s.watcher.TakeDirty(taskID)
				s.mu.Lock()
				tr := s.tasks[taskID]
				tr.localWatchSynced = true
				tr.localWatchEpoch = epoch
				s.mu.Unlock()
				trigger = TriggerWatch
			}
			beforeDelta := deltaCalls.Load()
			if err := s.RunNow(ctx, taskID, trigger); err != nil {
				t.Fatal(err)
			}
			waitIdle(t, s, taskID)
			last := store.lastRun()
			if last.Status == RunStatusCircuitOpen {
				if planID := s.DeletePlanID(taskID); planID != "" {
					approveMirrorPlan(t, s, taskID, planID)
				}
				last = store.lastRun()
			}
			if last.Status != RunStatusSuccess || last.UploadedCnt != 0 || last.DownloadedCnt != 0 || last.DeletedCnt != 0 {
				t.Fatalf("no-change incremental mirror run transferred: %+v", last)
			}
			if backend.putCount.Load() != putBefore {
				t.Fatalf("no-change mirror run issued Put: before=%d after=%d", putBefore, backend.putCount.Load())
			}
			if got := deltaCalls.Load() - beforeDelta; got != 1 {
				t.Fatalf("expected one incremental DeltaList call, got %d", got)
			}
		})
	}
}

func TestMirrorPairUnchangedRejectsRemoteHashMismatch(t *testing.T) {
	now := time.Now().UnixNano()
	base := BaselineEntry{
		EntryType: EntryFile, Size: 10, LocalModTimeNs: now, LocalDev: 1, LocalIno: 2,
		RemoteSize: 10, RemoteModTimeNs: now, RemoteID: "r1", RemoteHash: "abc", RemoteETag: "etag1",
	}
	loc := LocalEntry{EntryType: EntryFile, Size: 10, ModTimeNs: now, Dev: 1, Ino: 2}
	rem := RemoteEntry{EntryType: EntryFile, Size: 10, ModTimeNs: now, RemoteID: "r1", Hash: "abc", ETag: "etag1"}
	if !mirrorPairUnchangedSinceBaseline(base, true, loc, rem, ProviderCaps{}) {
		t.Fatal("expected matching baseline hash to skip verification")
	}
	rem.Hash = "def"
	if mirrorPairUnchangedSinceBaseline(base, true, loc, rem, ProviderCaps{}) {
		t.Fatal("remote hash mismatch must not be treated as unchanged")
	}
}

func TestMirrorBaselineRemoteHashMismatchIsNotSkipped(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{
		SupportsDelta: true, HasFileID: true, PreferredHash: provider.HashMD5,
		SupportsSetModTime: true,
	})
	const taskID = "mirror-hash-mismatch"
	const rel = "sync.txt"
	writeLocalFile(t, localRoot, rel, "aaaa")

	var pendingDelta []provider.DeltaChange
	backend.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
		if cursor == "" {
			return nil, "cursor-1", false, nil
		}
		ch := pendingDelta
		pendingDelta = nil
		return ch, "cursor-2", false, nil
	}
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: localRoot, RemotePath: "/mirror",
		Mode: ModeMirrorUpload, WatchEnabled: false, Enabled: true, SupportsDelta: true,
	})
	s := NewScheduler(store, backend, &mockEventSink{}, WithTickInterval(time.Hour))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	ctx := t.Context()

	runAndWait(t, s, taskID)
	if planID := s.DeletePlanID(taskID); planID != "" {
		approveMirrorPlan(t, s, taskID, planID)
	}
	if initial := store.lastRun(); initial.Status != RunStatusSuccess || initial.UploadedCnt != 1 {
		t.Fatalf("initial mirror run = %+v", initial)
	}
	baseline, err := store.LoadBaseline(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	base, ok := baseline[rel]
	if !ok || base.RemoteHash == "" {
		t.Fatalf("expected baseline with remote hash, got %+v", base)
	}

	// 远端内容变为同大小的另一份文本，但元数据（ID/大小/时间/ETag）保持不变。
	backend.mu.Lock()
	node := backend.nodes[rel]
	if node == nil {
		backend.mu.Unlock()
		t.Fatal("remote node missing")
	}
	node.data = []byte("bbbb")
	remoteID, modTime, etag := node.remoteID, node.modTime, node.etag
	backend.mu.Unlock()
	pendingDelta = []provider.DeltaChange{{
		RemoteID: remoteID, Name: rel, RelPath: rel, EntryType: string(EntryFile),
		Size: 4, ModTime: modTime, Hash: md5HexString([]byte("bbbb")),
		HashAlgo: provider.HashMD5, ETag: etag,
	}}
	putBefore := backend.putCount.Load()

	if err := s.RunNow(ctx, taskID, TriggerDelta); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, taskID)
	last := store.lastRun()
	if last.Status != RunStatusSuccess || last.UploadedCnt != 1 {
		t.Fatalf("hash mismatch incremental run must re-verify and upload local source: %+v", last)
	}
	if backend.putCount.Load() != putBefore+1 {
		t.Fatalf("expected one corrective upload, putCount=%d", backend.putCount.Load())
	}
	if data, ok := backend.readFile(rel); !ok || string(data) != "aaaa" {
		t.Fatalf("remote content not restored from local source: %q %v", data, ok)
	}
}

func TestMirrorPeriodicFullRescanUpdatesLastFullScanAt(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "periodic.txt", "payload")
	const taskID = "mirror-periodic"
	const remoteRoot = "/mirror"

	mock := newMockBackend(provider.Capabilities{
		SupportsDelta: true, HasFileID: true, PreferredHash: provider.HashMD5,
		SupportsSetModTime: true,
	})
	var listCalls atomic.Int32
	var deltaCalls atomic.Int32
	backend := &spyBackend{
		mockBackend: mock,
		listFn: func(ctx context.Context, dir string) ([]provider.RemoteEntry, error) {
			listCalls.Add(1)
			return mock.List(ctx, dir)
		},
	}
	mock.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
		deltaCalls.Add(1)
		if cursor == "" {
			return nil, "cursor-1", false, nil
		}
		return nil, cursor, false, nil
	}
	store := &deltaTrackingStore{
		mockStateStore:     newMockStateStore(),
		fullRescanInterval: 72 * time.Hour,
	}
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: localRoot, RemotePath: remoteRoot,
		Mode: ModeMirrorUpload, WatchEnabled: true, Enabled: true, SupportsDelta: true,
	})
	s := NewScheduler(store, backend, nil, WithTickInterval(time.Hour))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()

	runAndWait(t, s, taskID)
	if planID := s.DeletePlanID(taskID); planID != "" {
		approveMirrorPlan(t, s, taskID, planID)
	}
	if initial := store.lastRun(); initial.Status != RunStatusSuccess {
		t.Fatalf("initial mirror run = %+v", initial)
	}
	if store.lastFullPersisted.Load() == 0 {
		t.Fatal("expected initial full scan to persist last_full_scan_at")
	}
	listBefore := listCalls.Load()
	deltaBefore := deltaCalls.Load()
	runsBefore := len(store.getRuns())
	store.lastFullPersisted.Store(0)

	s.mu.Lock()
	tr := s.tasks[taskID]
	tr.lastFullAt = time.Now().Add(-96 * time.Hour)
	s.mu.Unlock()

	s.triggerDueTasks(time.Now())
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.WaitTaskIdle(waitCtx, taskID); err != nil {
		t.Fatal(err)
	}
	runs := store.getRuns()
	if len(runs) != runsBefore+1 {
		t.Fatalf("expected one scheduled full rescan, runs=%d want %d", len(runs), runsBefore+1)
	}
	last := runs[len(runs)-1]
	if last.TriggerType != TriggerSchedule || last.Status != RunStatusSuccess {
		t.Fatalf("periodic full rescan run = %+v", last)
	}
	if listCalls.Load() <= listBefore {
		t.Fatal("expected full remote BFS List calls for periodic mirror rescan")
	}
	// 游标在 BFS 之前初始化，但周期全量期间不应以旧游标调用 DeltaList。
	if got := deltaCalls.Load() - deltaBefore; got != 1 {
		t.Fatalf("expected one cursor-init DeltaList call during full rescan, got %d", got)
	}
	if store.lastFullPersisted.Load() == 0 {
		t.Fatal("expected last_full_scan_at to advance after periodic full rescan")
	}
}

func TestMirrorFullBFSInitializesCursorBeforeListing(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "a.txt", "alpha")
	const taskID = "mirror-cursor-order"

	backend := newCustomTestBackend(provider.Capabilities{
		SupportsDelta: true, HasFileID: true, PreferredHash: provider.HashMD5,
	})
	var (
		mu       sync.Mutex
		events   []string
		initSeen int32
	)
	backend.listFn = func(ctx context.Context, dir string) ([]provider.RemoteEntry, error) {
		mu.Lock()
		events = append(events, "list:"+dir)
		mu.Unlock()
		return backend.mockBackend.List(ctx, dir)
	}
	backend.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
		mu.Lock()
		events = append(events, "delta:"+cursor)
		mu.Unlock()
		if cursor == "" {
			if backend.listCalls.Load() == 0 {
				atomic.StoreInt32(&initSeen, 1)
			}
			return nil, "init-cursor", false, nil
		}
		return nil, cursor, false, nil
	}
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: taskID, RemoteID: "remote", LocalPath: localRoot, RemotePath: "/mirror",
		Mode: ModeMirrorUpload, Enabled: true, SupportsDelta: true,
	})
	s := NewScheduler(store, backend, &mockEventSink{}, WithTickInterval(time.Hour))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()

	runAndWait(t, s, taskID)
	if planID := s.DeletePlanID(taskID); planID != "" {
		approveMirrorPlan(t, s, taskID, planID)
	}
	if run := store.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("initial mirror run = %+v", run)
	}
	if atomic.LoadInt32(&initSeen) != 1 {
		t.Fatal("delta cursor must be initialized before the full remote BFS starts")
	}
	mu.Lock()
	first := ""
	if len(events) > 0 {
		first = events[0]
	}
	mu.Unlock()
	if first != "delta:" {
		t.Fatalf("expected cursor init before any remote List, events=%v", events)
	}
	spec, err := store.GetTaskSpec(t.Context(), taskID)
	if err != nil || spec.RemoteCursor != "init-cursor" {
		t.Fatalf("expected initialized cursor persisted, spec=%+v err=%v", spec, err)
	}
}

func TestMirrorPrefetchedCursorResetAvoidsDuplicateDeltaCall(t *testing.T) {
	for _, tc := range []struct {
		name      string
		expired   bool
		resetFlag bool
	}{
		{name: "cursor_expired", expired: true},
		{name: "reset_required", resetFlag: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localRoot := t.TempDir()
			writeLocalFile(t, localRoot, "a.txt", "alpha")
			const taskID = "mirror-prefetch-reset"

			backend := newCustomTestBackend(provider.Capabilities{
				SupportsDelta: true, HasFileID: true, PreferredHash: provider.HashMD5,
			})
			var (
				mu           sync.Mutex
				cur1Calls    int
				initCalls    int
				listBefore   int32
				initAfterMux bool
				initialRun   int32
			)
			backend.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
				mu.Lock()
				defer mu.Unlock()
				switch cursor {
				case "":
					if atomic.LoadInt32(&initialRun) == 1 {
						initCalls++
						if backend.listCalls.Load() > atomic.LoadInt32(&listBefore) {
							initAfterMux = true
						}
						return nil, "fresh-cursor", false, nil
					}
					return nil, "old-cursor", false, nil
				case "old-cursor":
					cur1Calls++
					if tc.expired {
						return nil, "", true, provider.ErrCursorExpired
					}
					return nil, "", tc.resetFlag, nil
				default:
					return nil, cursor, false, nil
				}
			}
			store := newMockStateStore()
			store.addTask(TaskSpec{
				ID: taskID, RemoteID: "remote", LocalPath: localRoot, RemotePath: "/mirror",
				Mode: ModeMirrorUpload, WatchEnabled: true, Enabled: true, SupportsDelta: true,
			})
			s := NewScheduler(store, backend, &mockEventSink{}, WithTickInterval(time.Hour))
			if err := s.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			ctx := t.Context()

			runAndWait(t, s, taskID)
			if planID := s.DeletePlanID(taskID); planID != "" {
				approveMirrorPlan(t, s, taskID, planID)
			}
			if run := store.lastRun(); run.Status != RunStatusSuccess {
				t.Fatalf("initial mirror run = %+v", run)
			}
			complete, epoch := s.watcher.TaskWatchState(taskID)
			if !complete {
				t.Fatal("expected local watch to be complete")
			}
			s.watcher.TakeDirty(taskID)
			s.mu.Lock()
			tr := s.tasks[taskID]
			tr.localWatchSynced = true
			tr.localWatchEpoch = epoch
			s.mu.Unlock()
			atomic.StoreInt32(&listBefore, backend.listCalls.Load())
			atomic.StoreInt32(&initialRun, 1)

			if err := s.RunNow(ctx, taskID, TriggerDelta); err != nil {
				t.Fatal(err)
			}
			waitIdle(t, s, taskID)
			if run := store.lastRun(); run.Status == RunStatusCircuitOpen {
				if planID := s.DeletePlanID(taskID); planID != "" {
					approveMirrorPlan(t, s, taskID, planID)
				}
			}
			if run := store.lastRun(); run.Status != RunStatusSuccess {
				t.Fatalf("cursor reset run = %+v", run)
			}
			mu.Lock()
			defer mu.Unlock()
			if cur1Calls != 1 {
				t.Fatalf("stale cursor queried %d times, want exactly 1 (prefetch only)", cur1Calls)
			}
			if initCalls != 1 {
				t.Fatalf("expected one fresh cursor init, got %d", initCalls)
			}
			if initAfterMux {
				t.Fatal("fresh cursor must be initialized before the fallback full BFS")
			}
			spec, err := store.GetTaskSpec(ctx, taskID)
			if err != nil || spec.RemoteCursor != "fresh-cursor" {
				t.Fatalf("expected fresh cursor persisted, spec=%+v err=%v", spec, err)
			}
		})
	}
}

func TestScanMirrorRemoteDeltaMissingRootFallback(t *testing.T) {
	for _, tc := range []struct {
		name             string
		allowMissingRoot bool
		wantErr          bool
	}{
		{name: "mirror_upload", allowMissingRoot: true},
		{name: "mirror_download", allowMissingRoot: false, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newCustomTestBackend(provider.Capabilities{SupportsDelta: true})
			backend.listFn = func(_ context.Context, remotePath string) ([]provider.RemoteEntry, error) {
				if remotePath == "" {
					return nil, provider.ErrNotFound
				}
				return nil, nil
			}
			backend.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
				if cursor == "expired" {
					return nil, "", true, provider.ErrCursorExpired
				}
				return nil, "fresh", false, nil
			}
			entries, next, full, _, err := scanMirrorRemoteDeltaWithIssues(
				context.Background(), backend, nil, map[string]RemoteEntry{},
				"expired", nil, FileSizeFilter{}, false, false, tc.allowMissingRoot,
			)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected missing remote root error when allowMissingRoot=false")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !full || next != "fresh" || len(entries) != 0 {
				t.Fatalf("fallback result full=%v next=%q entries=%d", full, next, len(entries))
			}
		})
	}
}

func TestMirrorTaskSchedulesDeltaAfterReload(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: "mirror-delta", RemoteID: "remote", LocalPath: localRoot, RemotePath: "/mirror",
		Mode: ModeMirrorUpload, WatchEnabled: true, DeltaIntervalSec: 120,
		Enabled: true, SupportsDelta: true,
	})
	backend := newMockBackend(provider.Capabilities{SupportsDelta: true})
	backend.deltaFn = func(_ context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
		if cursor == "" {
			return nil, "cursor-1", false, nil
		}
		return nil, cursor, false, nil
	}
	s := NewScheduler(store, backend, nil, WithTickInterval(time.Hour))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()

	s.mu.Lock()
	tr := s.tasks["mirror-delta"]
	if tr == nil || !tr.supportsDelta {
		s.mu.Unlock()
		t.Fatal("mirror task supportsDelta from TaskSpec was not applied on reload")
	}
	tr.lastDeltaAt = time.Now().Add(-time.Hour)
	s.mu.Unlock()

	s.triggerDueTasks(time.Now())
	waitIdle(t, s, "mirror-delta")
	runs := store.getRuns()
	if len(runs) != 1 {
		t.Fatalf("expected one delta run, got %d: %+v", len(runs), runs)
	}
	if runs[0].TriggerType != TriggerDelta || runs[0].Status != RunStatusSuccess {
		t.Fatalf("expected scheduled delta run, got %+v", runs[0])
	}
}

func TestMirrorModeSwitchUpdatesSupportsDelta(t *testing.T) {
	store := newMockStateStore()
	s := NewScheduler(store, newMockBackend(provider.Capabilities{SupportsDelta: true}), nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	first := TaskSpec{ID: "m", Mode: ModeUploadOnly, SupportsDelta: true, Enabled: true}
	tr, _ := s.upsertTaskRuntimeLocked(first, now, time.Time{}, time.Time{}, false, false)
	if !tr.supportsDelta {
		t.Fatal("upload_only task should support delta")
	}
	switched := TaskSpec{ID: "m", Mode: ModeMirrorUpload, SupportsDelta: true, Enabled: true}
	tr, _ = s.upsertTaskRuntimeLocked(switched, now, time.Time{}, time.Time{}, false, false)
	if !tr.supportsDelta {
		t.Fatal("switching to mirror mode must keep spec delta support")
	}
}
