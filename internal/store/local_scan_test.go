package store

import (
	"context"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
)

func TestSyncRunPersistsLocalScanAndLatestPerTask(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-scan", "task-scan")

	runs := []SyncRun{
		{ID: "r1", TaskID: task.ID, TriggerType: "manual", Status: "running", StartedAt: 100},
		{ID: "r2", TaskID: task.ID, TriggerType: "watch", Status: "running", StartedAt: 200},
		{ID: "r3", TaskID: task.ID, TriggerType: "watch", Status: "running", StartedAt: 300},
	}
	for _, r := range runs {
		if err := st.CreateSyncRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	runs[0].Status, runs[0].FinishedAt = "success", 110
	runs[0].LocalScanType, runs[0].LocalScanReason = "full", "手动同步执行完整本地扫描"
	runs[1].Status, runs[1].FinishedAt = "success", 210
	runs[1].LocalScanType, runs[1].LocalScanReason = "partial", "合并为 5 个目录扫描"
	if _, err := st.FinalizeSyncRun(ctx, runs[0], "idle", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeSyncRun(ctx, runs[1], "idle", "", 0); err != nil {
		t.Fatal(err)
	}

	listed, err := st.ListSyncRuns(ctx, task.ID, 10)
	if err != nil || len(listed) != 3 {
		t.Fatalf("ListSyncRuns len=%d err=%v", len(listed), err)
	}
	if listed[1].ID != "r2" || listed[1].LocalScanType != "partial" || listed[1].LocalScanReason != "合并为 5 个目录扫描" {
		t.Fatalf("local scan not persisted: %+v", listed[1])
	}

	// r3 is still running without a recorded scan, so r2 is the latest scan.
	latest, err := st.LatestLocalScans(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := latest[task.ID]
	if !ok || got.RunID != "r2" || got.Type != "partial" || got.ScannedAt != 200 {
		t.Fatalf("latest scan = %+v ok=%v", got, ok)
	}
}

func TestSettingsClampWatchThresholds(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)
	s := config.DefaultAppSettings()
	s.WatchDirtyPathLimit = 3
	s.WatchDirtyDirLimit = 1 << 30
	s.WatchQuotaPercent = 0
	if err := st.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.WatchDirtyPathLimit != config.MinWatchDirtyPathLimit || got.WatchDirtyDirLimit != config.MaxWatchDirtyDirLimit || got.WatchQuotaPercent != 0 {
		t.Fatalf("thresholds not clamped: %+v", got)
	}
}
