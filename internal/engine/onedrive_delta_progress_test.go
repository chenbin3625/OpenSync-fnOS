package engine

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type initCursorMockBackend struct {
	*mockBackend
	initCalls    atomic.Int32
	fullDeltaHit atomic.Int32
	initCursor   string
	resetOnFirst atomic.Bool
	deltaSeen    []string
	mu           sync.Mutex
}

var _ provider.DeltaCursorInitializer = (*initCursorMockBackend)(nil)

func (b *initCursorMockBackend) InitDeltaCursor(ctx context.Context) (string, error) {
	b.initCalls.Add(1)
	provider.ReportScanProgress(ctx, provider.ScanProgress{Stage: "delta_init", Pages: 1, Items: 0})
	return b.initCursor, nil
}

func (b *initCursorMockBackend) DeltaList(ctx context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
	b.mu.Lock()
	b.deltaSeen = append(b.deltaSeen, cursor)
	b.mu.Unlock()
	if cursor == "" {
		b.fullDeltaHit.Add(1)
		return nil, "", false, nil
	}
	if b.resetOnFirst.CompareAndSwap(true, false) {
		return nil, "", true, nil
	}
	provider.ReportScanProgress(ctx, provider.ScanProgress{Stage: "delta_sync", Pages: 1, Items: 1})
	return nil, "scoped-v2", false, nil
}

func TestScanRemoteUsesInitDeltaCursorAndMigratesReset(t *testing.T) {
	base := newMockBackend(provider.Capabilities{SupportsDelta: true})
	base.seedFile("a.txt", []byte("hello"), time.Now())
	backend := &initCursorMockBackend{
		mockBackend: base,
		initCursor:  "scoped-v1",
	}

	// 1. Initial scan (cursor == "") must call InitDeltaCursor instead of DeltaList("").
	entries, nextCursor, err := ScanRemote(t.Context(), backend, nil, nil, "", false)
	if err != nil {
		t.Fatalf("initial ScanRemote: %v", err)
	}
	if nextCursor != "scoped-v1" || len(entries) != 1 {
		t.Fatalf("initial ScanRemote = cursor=%q entries=%d", nextCursor, len(entries))
	}
	if backend.initCalls.Load() != 1 || backend.fullDeltaHit.Load() != 0 {
		t.Fatalf("expected InitDeltaCursor=1 and DeltaList('')=0, got init=%d full=%d", backend.initCalls.Load(), backend.fullDeltaHit.Load())
	}

	// 2. Legacy cursor returning resetRequired=true must re-init via InitDeltaCursor + BFS.
	backend.resetOnFirst.Store(true)
	backend.initCursor = "scoped-after-reset"
	entries, nextCursor, err = ScanRemote(t.Context(), backend, nil, entries, "http://graph/v1.0/drives/d/root/delta?token=legacy", false)
	if err != nil {
		t.Fatalf("reset ScanRemote: %v", err)
	}
	if nextCursor != "scoped-after-reset" || len(entries) != 1 {
		t.Fatalf("reset ScanRemote = cursor=%q entries=%d", nextCursor, len(entries))
	}
	if backend.initCalls.Load() != 2 || backend.fullDeltaHit.Load() != 0 {
		t.Fatalf("expected InitDeltaCursor=2 and DeltaList('')=0 after reset, got init=%d full=%d", backend.initCalls.Load(), backend.fullDeltaHit.Load())
	}
}

func TestScanRemoteFullBFSReportsProgress(t *testing.T) {
	caps := provider.Capabilities{DefaultConcurrency: 4}
	backend := newMockBackend(caps)
	now := time.Now()
	backend.seedFile("dir1/a.txt", []byte("a"), now)
	backend.seedFile("dir2/b.txt", []byte("b"), now)

	var (
		mu     sync.Mutex
		events []provider.ScanProgress
	)
	ctx := provider.WithScanProgress(t.Context(), func(p provider.ScanProgress) {
		mu.Lock()
		events = append(events, p)
		mu.Unlock()
	})
	entries, issues, err := scanRemoteFullBFS(ctx, backend, caps, nil, false, nil, FileSizeFilter{}, false, nil, false, false, false)
	if err != nil || len(issues) != 0 || len(entries) != 4 {
		t.Fatalf("scanRemoteFullBFS = entries=%d issues=%v err=%v", len(entries), issues, err)
	}

	mu.Lock()
	defer mu.Unlock()
	var maxDirs, maxItems int
	for _, ev := range events {
		if ev.Stage != "remote_bfs" {
			t.Fatalf("unexpected stage %q in BFS progress event %+v", ev.Stage, ev)
		}
		if ev.Dirs > maxDirs {
			maxDirs = ev.Dirs
		}
		if ev.Items > maxItems {
			maxItems = ev.Items
		}
	}
	if len(events) < 2 || maxDirs < 1 || maxItems < 2 {
		t.Fatalf("expected remote_bfs progress with dirs>=1 and items>=2, got events=%+v", events)
	}
}

func TestProgressTrackerScanProgressLifecycle(t *testing.T) {
	sink := &mockEventSink{}
	tracker := NewProgressTracker(sink, 50*time.Millisecond)
	defer tracker.Close()

	tracker.SetScanProgress(TaskScanProgress{
		TaskID:  "task-1",
		Phase:   "delta_sync",
		Message: "正在拉取云端增量变更（第 1 页，已扫描 200 项）",
		Pages:   1,
		Items:   200,
	})
	if got := tracker.Snapshot().ScanProgress; len(got) != 1 || got[0].Pages != 1 || got[0].Items != 200 {
		t.Fatalf("unexpected initial scan progress: %+v", got)
	}
	if sink.countType("transfer.snapshot") != 1 {
		t.Fatalf("expected immediate broadcast on first scan progress, got %d", sink.countType("transfer.snapshot"))
	}

	// Same phase within throttle interval updates snapshot but does not broadcast again.
	tracker.SetScanProgress(TaskScanProgress{
		TaskID:  "task-1",
		Phase:   "delta_sync",
		Message: "正在拉取云端增量变更（第 2 页，已扫描 400 项）",
		Pages:   2,
		Items:   400,
	})
	if got := tracker.Snapshot().ScanProgress; len(got) != 1 || got[0].Pages != 2 || got[0].Items != 400 {
		t.Fatalf("expected latest counters in Snapshot(), got %+v", got)
	}
	if sink.countType("transfer.snapshot") != 1 {
		t.Fatalf("expected throttled broadcast within interval, got %d", sink.countType("transfer.snapshot"))
	}

	// Phase transition broadcasts immediately.
	tracker.SetScanProgress(TaskScanProgress{
		TaskID:  "task-1",
		Phase:   "diffing",
		Message: "正在比对变更（本地 1 项，云端 1 项）",
		Items:   2,
	})
	if sink.countType("transfer.snapshot") != 2 {
		t.Fatalf("expected immediate broadcast on phase change, got %d", sink.countType("transfer.snapshot"))
	}

	// Clearing broadcasts immediately and empties ScanProgress.
	tracker.ClearScanProgress("task-1")
	if got := tracker.Snapshot().ScanProgress; len(got) != 0 {
		t.Fatalf("expected empty ScanProgress after clear, got %+v", got)
	}
	if sink.countType("transfer.snapshot") != 3 {
		t.Fatalf("expected broadcast on clear, got %d", sink.countType("transfer.snapshot"))
	}
}

func TestSchedulerEmitsAndClearsScanProgressPhases(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	dir := t.TempDir()
	writeLocalFile(t, dir, "hello.txt", "hello")

	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID:            "od-progress",
		RemoteID:      "od",
		LocalPath:     dir,
		RemotePath:    "/Sync",
		Mode:          ModeBidirectional,
		Enabled:       true,
		SupportsDelta: true,
	})
	sink := &mockEventSink{}
	base := newMockBackend(provider.Capabilities{SupportsDelta: true})
	backend := &initCursorMockBackend{
		mockBackend: base,
		initCursor:  "scoped-1",
	}
	opener := &schedTestOpener{openFn: func(context.Context, string, string) (provider.Backend, bool, error) {
		return backend, false, nil
	}}

	sched := NewScheduler(store, opener, sink, WithTickInterval(time.Hour), WithProgressInterval(time.Millisecond))
	if err := sched.Start(ctx); err != nil {
		t.Fatalf("start scheduler: %v", err)
	}
	defer sched.Stop()

	if err := sched.RunNow(ctx, "od-progress", TriggerManual); err != nil {
		t.Fatalf("trigger sync: %v", err)
	}
	if err := sched.WaitTaskIdle(ctx, "od-progress"); err != nil {
		t.Fatalf("wait idle: %v", err)
	}
	if got := sched.ActiveTransfers().ScanProgress; len(got) != 0 {
		t.Fatalf("expected scan progress cleared after run, got %+v", got)
	}
	var sawScanning, sawDeltaInit, sawDiffing bool
	for _, ev := range sink.snapshot() {
		if ev.Type != "transfer.snapshot" {
			continue
		}
		snap, ok := ev.Payload.(TransferSnapshot)
		if !ok {
			continue
		}
		for _, sc := range snap.ScanProgress {
			if sc.TaskID != "od-progress" {
				continue
			}
			switch sc.Phase {
			case "scanning":
				sawScanning = true
			case "delta_init":
				sawDeltaInit = strings.Contains(sc.Message, "增量游标")
			case "diffing":
				sawDiffing = strings.Contains(sc.Message, "比对变更")
			}
		}
	}
	if !sawScanning || !sawDeltaInit || !sawDiffing {
		t.Fatalf("missing scan progress phases: scanning=%v delta_init=%v diffing=%v", sawScanning, sawDeltaInit, sawDiffing)
	}
}
