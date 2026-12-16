package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
)

func makeTestScheduleGrid(fill bool) [][]bool {
	grid := make([][]bool, 7)
	for d := 0; d < 7; d++ {
		grid[d] = make([]bool, 24)
		for h := 0; h < 24; h++ {
			grid[d][h] = fill
		}
	}
	return grid
}

func TestMigrationV3RemoteScheduleAndTaskMaxFileSize(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// 1. Default remote without schedule_grid should use the conservative processing period and nil ScheduleGrid.
	if err := st.CreateRemote(ctx, cipher, Remote{
		ID:     "rem-default",
		Name:   "Default Remote",
		Driver: "webdav",
		Config: map[string]string{"url": "https://dav.example.com"},
	}); err != nil {
		t.Fatalf("CreateRemote default: %v", err)
	}
	gotDef, err := st.GetRemote(ctx, cipher, "rem-default")
	if err != nil {
		t.Fatalf("GetRemote default: %v", err)
	}
	if gotDef.PollingIntervalSec != 86400 || gotDef.BandwidthUpKBps != 0 ||
		gotDef.BandwidthDownKBps != 0 || gotDef.ScheduleEnabled || gotDef.ScheduleGrid != nil {
		t.Fatalf("unexpected default remote fields: %+v", gotDef)
	}

	// 2. Remote with explicit processing period, bandwidth, and 7x24 schedule grid.
	grid := makeTestScheduleGrid(true)
	grid[0][2] = false  // Monday 02:00 suspended
	grid[6][23] = false // Sunday 23:00 suspended
	if err := st.CreateRemote(ctx, cipher, Remote{
		ID:                 "rem-sched",
		Name:               "Scheduled Remote",
		Driver:             "webdav",
		Config:             map[string]string{"url": "https://dav2.example.com"},
		PollingIntervalSec: 300,
		BandwidthUpKBps:    1024,
		BandwidthDownKBps:  2048,
		ScheduleEnabled:    true,
		ScheduleGrid:       grid,
	}); err != nil {
		t.Fatalf("CreateRemote scheduled: %v", err)
	}

	gotSched, err := st.GetRemote(ctx, cipher, "rem-sched")
	if err != nil {
		t.Fatalf("GetRemote scheduled: %v", err)
	}
	if gotSched.PollingIntervalSec != 300 || gotSched.BandwidthUpKBps != 1024 || gotSched.BandwidthDownKBps != 2048 ||
		!gotSched.ScheduleEnabled || len(gotSched.ScheduleGrid) != 7 || len(gotSched.ScheduleGrid[0]) != 24 ||
		gotSched.ScheduleGrid[0][2] || gotSched.ScheduleGrid[6][23] || !gotSched.ScheduleGrid[1][12] {
		t.Fatalf("unexpected scheduled remote: %+v", gotSched)
	}

	// Verify ListRemotes also returns all new columns cleanly.
	allRemotes, err := st.ListRemotes(ctx, cipher)
	if err != nil || len(allRemotes) != 2 {
		t.Fatalf("ListRemotes: len=%d err=%v", len(allRemotes), err)
	}
	var foundSched bool
	for _, rm := range allRemotes {
		if rm.ID == "rem-sched" {
			foundSched = true
			if rm.PollingIntervalSec != 300 || rm.BandwidthUpKBps != 1024 || !rm.ScheduleEnabled || len(rm.ScheduleGrid) != 7 {
				t.Fatalf("ListRemotes mismatch for rem-sched: %+v", rm)
			}
		}
	}
	if !foundSched {
		t.Fatalf("rem-sched missing from ListRemotes")
	}

	// 3. Invalid schedule grid shape must be rejected on CreateRemote & UpdateRemote.
	if err := st.CreateRemote(ctx, cipher, Remote{
		ID:           "rem-bad",
		Name:         "Bad Grid",
		Driver:       "webdav",
		Config:       map[string]string{},
		ScheduleGrid: [][]bool{{true, false}},
	}); err == nil {
		t.Fatalf("expected error for invalid schedule grid on CreateRemote")
	}

	// 4. UpdateRemote updates processing period, bandwidth, and schedule without bumping config_revision.
	prevRev := gotSched.Revision
	gotSched.PollingIntervalSec = 60
	gotSched.BandwidthUpKBps = 512
	gotSched.BandwidthDownKBps = 4096
	gotSched.ScheduleEnabled = false
	gotSched.ScheduleGrid = nil
	if err := st.UpdateRemote(ctx, cipher, gotSched); err != nil {
		t.Fatalf("UpdateRemote: %v", err)
	}
	afterUpd, err := st.GetRemote(ctx, cipher, "rem-sched")
	if err != nil {
		t.Fatalf("GetRemote after update: %v", err)
	}
	if afterUpd.PollingIntervalSec != 60 || afterUpd.BandwidthUpKBps != 512 || afterUpd.BandwidthDownKBps != 4096 ||
		afterUpd.ScheduleEnabled || afterUpd.ScheduleGrid != nil || afterUpd.Revision != prevRev {
		t.Fatalf("unexpected updated remote: %+v", afterUpd)
	}

	// 5. Task file size bounds create, read, list, update.
	if err := st.CreateTask(ctx, SyncTask{
		ID:               "task-size",
		RemoteID:         "rem-sched",
		LocalPath:        "/vol1/docs",
		RemotePath:       "/docs",
		Mode:             "bidirectional",
		MinFileSizeBytes: 1,
		MaxFileSizeBytes: 250 * 1024 * 1024,
		Enabled:          true,
	}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	gotTask, err := st.GetTask(ctx, "task-size")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if gotTask.MinFileSizeBytes != 1 || gotTask.MaxFileSizeBytes != 250*1024*1024 {
		t.Fatalf("expected file size bounds, got min=%d max=%d", gotTask.MinFileSizeBytes, gotTask.MaxFileSizeBytes)
	}
	tasks, err := st.ListTasks(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].MinFileSizeBytes != 1 || tasks[0].MaxFileSizeBytes != 250*1024*1024 {
		t.Fatalf("ListTasks file size bounds mismatch: %+v err=%v", tasks, err)
	}

	gotTask.MinFileSizeBytes = 0
	gotTask.MaxFileSizeBytes = 500 * 1024 * 1024
	if err := st.UpdateTask(ctx, gotTask); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	gotTask2, err := st.GetTask(ctx, "task-size")
	if err != nil || gotTask2.MinFileSizeBytes != 0 || gotTask2.MaxFileSizeBytes != 500*1024*1024 {
		t.Fatalf("expected updated file size bounds, got %+v err=%v", gotTask2, err)
	}
}

func TestConnectionLevelQueriesAndCascadeDelete(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Seed 2 remotes and 3 tasks (2 on remA, 1 on remB).
	for _, r := range []Remote{
		{ID: "remA", Name: "Remote A", Driver: "webdav", Config: map[string]string{}},
		{ID: "remB", Name: "Remote B", Driver: "webdav", Config: map[string]string{}},
	} {
		if err := st.CreateRemote(ctx, cipher, r); err != nil {
			t.Fatalf("CreateRemote %s: %v", r.ID, err)
		}
	}
	for _, tk := range []SyncTask{
		{ID: "tA1", RemoteID: "remA", LocalPath: "/a1", RemotePath: "/a1", Mode: "bidirectional", Enabled: true},
		{ID: "tA2", RemoteID: "remA", LocalPath: "/a2", RemotePath: "/a2", Mode: "upload_only", Enabled: true},
		{ID: "tB1", RemoteID: "remB", LocalPath: "/b1", RemotePath: "/b1", Mode: "download_only", Enabled: true},
	} {
		if err := st.CreateTask(ctx, tk); err != nil {
			t.Fatalf("CreateTask %s: %v", tk.ID, err)
		}
	}

	now := time.Now()
	todayTs := now.Unix()
	yesterdayTs := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Add(-2 * time.Hour).Unix()

	// Seed runs
	for _, run := range []SyncRun{
		{ID: "runA1", TaskID: "tA1", TriggerType: "manual", Status: "success", StartedAt: todayTs - 30, FinishedAt: todayTs - 20},
		{ID: "runA2", TaskID: "tA2", TriggerType: "schedule", Status: "success", StartedAt: todayTs - 10, FinishedAt: todayTs - 5},
		{ID: "runB1", TaskID: "tB1", TriggerType: "manual", Status: "failed", StartedAt: todayTs - 2, FinishedAt: todayTs},
	} {
		if err := st.CreateSyncRun(ctx, run); err != nil {
			t.Fatalf("CreateSyncRun %s: %v", run.ID, err)
		}
	}

	// Seed conflicts
	for _, c := range []ConflictRecord{
		{ID: "cA1", TaskID: "tA1", RunID: "runA1", RelPath: "doc1.txt", ConflictType: "modify_modify", ResolutionApplied: "keep_both_rename_local", Status: "open", CreatedAt: todayTs - 20},
		{ID: "cA2", TaskID: "tA2", RunID: "runA2", RelPath: "doc2.txt", ConflictType: "modify_modify", ResolutionApplied: "keep_both_rename_local", Status: "resolved", CreatedAt: todayTs - 10},
		{ID: "cB1", TaskID: "tB1", RunID: "runB1", RelPath: "photo.jpg", ConflictType: "create_create", ResolutionApplied: "skipped", Status: "open", CreatedAt: todayTs - 5},
	} {
		if err := st.InsertConflict(ctx, c); err != nil {
			t.Fatalf("InsertConflict %s: %v", c.ID, err)
		}
	}

	// Seed transfer logs
	for _, l := range []TransferLog{
		{TaskID: "tA1", RunID: "runA1", ActionType: "upload", RelPath: "a1.bin", Bytes: 1000, Status: "ok", CreatedAt: todayTs},
		{TaskID: "tA2", RunID: "runA2", ActionType: "upload", RelPath: "a2.bin", Bytes: 2500, Status: "success", CreatedAt: todayTs},
		{TaskID: "tA2", RunID: "runA2", ActionType: "download", RelPath: "a3.bin", Bytes: 500, Status: "ok", CreatedAt: todayTs},
		{TaskID: "tA1", RunID: "runA1", ActionType: "upload", RelPath: "a_fail.bin", Bytes: 999, Status: "failed", CreatedAt: todayTs},
		{TaskID: "tA1", RunID: "runA1", ActionType: "upload", RelPath: "a_old.bin", Bytes: 99999, Status: "ok", CreatedAt: yesterdayTs},
		{TaskID: "tB1", RunID: "runB1", ActionType: "download", RelPath: "b1.bin", Bytes: 7000, Status: "ok", CreatedAt: todayTs},
		{TaskID: "tB1", RunID: "runB1", ActionType: "download", RelPath: "b_err.bin", Bytes: 123, Status: "error", CreatedAt: todayTs},
	} {
		if err := st.InsertTransferLog(ctx, l); err != nil {
			t.Fatalf("InsertTransferLog: %v", err)
		}
	}

	// Verify ListSyncRunsByFilter
	runsA, err := st.ListSyncRunsByFilter(ctx, "", "remA", 10)
	if err != nil || len(runsA) != 2 || runsA[0].ID != "runA2" || runsA[1].ID != "runA1" {
		t.Fatalf("unexpected ListSyncRunsByFilter(remA): %+v err=%v", runsA, err)
	}
	runsA1, err := st.ListSyncRunsByFilter(ctx, "tA1", "remA", 10)
	if err != nil || len(runsA1) != 1 || runsA1[0].ID != "runA1" {
		t.Fatalf("unexpected ListSyncRunsByFilter(tA1, remA): %+v err=%v", runsA1, err)
	}

	// Verify ListConflicts & SearchConflicts with RemoteID
	confsA, err := st.ListConflicts(ctx, "", "", 50, "remA")
	if err != nil || len(confsA) != 2 {
		t.Fatalf("unexpected ListConflicts(remA): %+v err=%v", confsA, err)
	}
	confsAOpen, err := st.SearchConflicts(ctx, ConflictFilter{Status: "open", RemoteID: "remA", Limit: 50})
	if err != nil || len(confsAOpen.Items) != 1 || confsAOpen.Items[0].ID != "cA1" {
		t.Fatalf("unexpected SearchConflicts(open, remA): %+v err=%v", confsAOpen, err)
	}

	// Verify SearchTransferLogs with RemoteID
	logsB, err := st.SearchTransferLogs(ctx, LogFilter{RemoteID: "remB", Limit: 50})
	if err != nil || logsB.Total != 2 || len(logsB.Items) != 2 {
		t.Fatalf("unexpected SearchTransferLogs(remB): %+v err=%v", logsB, err)
	}

	// Verify TodayTransferStatsByRemote
	byRem, err := st.TodayTransferStatsByRemote(ctx)
	if err != nil {
		t.Fatalf("TodayTransferStatsByRemote: %v", err)
	}
	statA := byRem["remA"]
	if statA.UploadedCnt != 2 || statA.DownloadedCnt != 1 || statA.FailedCnt != 1 || statA.BytesUp != 3500 || statA.BytesDown != 500 {
		t.Fatalf("unexpected remA today stats: %+v", statA)
	}
	statB := byRem["remB"]
	if statB.UploadedCnt != 0 || statB.DownloadedCnt != 1 || statB.FailedCnt != 1 || statB.BytesUp != 0 || statB.BytesDown != 7000 {
		t.Fatalf("unexpected remB today stats: %+v", statB)
	}

	// Verify DeleteRemote still rejects in-use remote, while DeleteRemoteCascade deletes tasks/runs/conflicts & remote.
	if err := st.DeleteRemote(ctx, "remA"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict from DeleteRemote, got %v", err)
	}
	if err := st.DeleteRemoteCascade(ctx, "nonexistent"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from DeleteRemoteCascade, got %v", err)
	}
	if err := st.DeleteRemoteCascade(ctx, "remA"); err != nil {
		t.Fatalf("DeleteRemoteCascade(remA): %v", err)
	}
	if _, err := st.GetRemote(ctx, cipher, "remA"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected remA deleted, got %v", err)
	}
	remainingTasks, err := st.ListTasks(ctx)
	if err != nil || len(remainingTasks) != 1 || remainingTasks[0].ID != "tB1" {
		t.Fatalf("expected only tB1 remaining, got %+v err=%v", remainingTasks, err)
	}
	remainingRuns, err := st.ListSyncRuns(ctx, "", 50)
	if err != nil || len(remainingRuns) != 1 || remainingRuns[0].ID != "runB1" {
		t.Fatalf("expected only runB1 remaining, got %+v err=%v", remainingRuns, err)
	}
	remainingConfs, err := st.ListConflicts(ctx, "", "", 50)
	if err != nil || len(remainingConfs) != 1 || remainingConfs[0].ID != "cB1" {
		t.Fatalf("expected only cB1 remaining, got %+v err=%v", remainingConfs, err)
	}
}
