package engine

import (
	"os"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// reviewRegressionSetup 构造一个只靠手动/定时触发运行的调度器：tick 与 watcher
// 防抖都拉长到 1 小时，避免后台触发干扰断言。
func reviewRegressionSetup(t *testing.T, mode SyncMode) (string, *mockStateStore, *spyBackend, *Scheduler) {
	t.Helper()
	root := t.TempDir()
	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID: "id", RemoteID: "r", LocalPath: root, RemotePath: "/sync",
		Mode: mode, ConflictPolicy: ConflictLocalWins, DeletePolicy: DeletePropagate,
		ScanIntervalSec: 1800, Enabled: true, WatchEnabled: true,
	})
	b := &spyBackend{mockBackend: newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5})}
	s := NewScheduler(store, b, nil, WithTickInterval(time.Hour), WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}))
	t.Cleanup(s.Stop)
	return root, store, b, s
}

func reviewRegressionSeed(t *testing.T, s *Scheduler, store *mockStateStore) {
	t.Helper()
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, s, "id")
	if run := store.lastRun(); run.Status != RunStatusSuccess {
		t.Fatalf("seed failure %+v", run)
	}
	if ok, _ := s.watcher.TaskWatchState("id"); !ok {
		t.Fatal("incomplete watch")
	}
}

// 本地文件被替换为同名目录（任务暂停期间发生）：恢复后必须删除远端旧文件并上传新目录子树。
func TestRegressionFileReplacedByDirectoryUploadsSubtree(t *testing.T) {
	root, store, b, s := reviewRegressionSetup(t, ModeUploadOnly)
	p := writeLocalFile(t, root, "report", "old")
	reviewRegressionSeed(t, s, store)
	if err := s.Pause("id"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	writeLocalFile(t, root, "report/new.txt", "new")
	if err := s.Resume(t.Context(), "id"); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, "id")
	if got, ok := b.readFile("report/new.txt"); !ok || string(got) != "new" {
		t.Fatalf("replacement run must upload new subtree; remote=%v run=%+v", b.listPaths(), store.lastRun())
	}
	// 再跑一次定时同步应当收敛，不再有动作也不回退。
	s.triggerDueTasks(time.Now().Add(time.Hour))
	waitIdle(t, s, "id")
	if _, ok := b.readFile("report/new.txt"); !ok {
		t.Fatalf("after scheduled run remote=%v runs=%d last=%+v", b.listPaths(), len(store.getRuns()), store.lastRun())
	}
}

// 下载后立即编辑：引擎写入产生的回声事件被抑制，但用户在抑制窗口内的真实修改必须上传。
func TestRegressionEditRightAfterDownloadIsUploaded(t *testing.T) {
	root, store, b, s := reviewRegressionSetup(t, ModeBidirectional)
	s.executor.echoSuppressTTL = 50 * time.Millisecond
	b.seedFile("readme.txt", []byte("old"), time.Now().Add(-time.Minute))
	reviewRegressionSeed(t, s, store)
	writeLocalFile(t, root, "readme.txt", "new text saved locally")
	time.Sleep(s.executor.effectiveEchoSuppressTTL() + 20*time.Millisecond)
	if err := s.runNow(t.Context(), "id", TriggerSchedule, "", false); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s, "id")
	if got, _ := b.readFile("readme.txt"); string(got) != "new text saved locally" {
		t.Fatalf("remote=%s dirty=%v run=%+v", got, s.watcher.HasDirty("id"), store.lastRun())
	}
}
