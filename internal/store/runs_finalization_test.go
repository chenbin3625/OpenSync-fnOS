package store

import "testing"

func TestRecoverInterruptedConflictCanBeClaimedAgain(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "remote-conflict", "task-conflict")
	record := ConflictRecord{ID: "conflict", TaskID: task.ID, RelPath: "file.txt"}
	if err := s.InsertConflict(ctx, record); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimConflict(ctx, record.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecoverInterruptedRuns(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimConflict(ctx, record.ID); err != nil {
		t.Fatalf("could not reclaim the interrupted conflict: %v", err)
	}
}

func TestRecoverInterruptedRunsClosesLegacyTerminalActions(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "legacy-remote", "legacy-task")
	if err := s.UpdateTaskStatus(ctx, task.ID, "paused", "keep this note"); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"cancelled", "success", "partial", "failed"} {
		run := SyncRun{ID: status, TaskID: task.ID, Status: status, StartedAt: 100, FinishedAt: 200, UploadedCnt: 1}
		if err := s.CreateSyncRun(ctx, run); err != nil {
			t.Fatal(err)
		}
		if _, err := s.InsertSyncActions(ctx, run.ID, task.ID, []SyncActionRow{
			{Phase: 20, ActionType: "upload", RelPath: "done", State: "done"},
			{Phase: 20, ActionType: "upload", RelPath: "failed", State: "failed", ErrorMsg: "original error"},
			{Phase: 20, ActionType: "upload", RelPath: "running", State: "running", ErrorMsg: "original error", NextRetryAt: 999},
			{Phase: 20, ActionType: "upload", RelPath: "pending", State: "pending", NextRetryAt: 999},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if count, err := s.RecoverInterruptedRuns(ctx); err != nil || count != 0 {
			t.Fatalf("historical recovery = %d, %v", count, err)
		}
		var skipped, preserved, failed int
		err := s.readDB.QueryRowContext(ctx, `SELECT
			SUM(state = 'skipped' AND next_retry_at = 0 AND error_msg != ''),
			SUM(state = 'skipped' AND error_msg = 'original error'),
			SUM(state = 'failed' AND error_msg = 'original error') FROM sync_actions`).Scan(&skipped, &preserved, &failed)
		if err != nil || skipped != 8 || preserved != 4 || failed != 4 {
			t.Fatalf("historical actions: skipped=%d preserved=%d failed=%d err=%v", skipped, preserved, failed, err)
		}
		recovered, err := s.GetTask(ctx, task.ID)
		if err != nil || recovered.Status != "paused" || recovered.LastError != "keep this note" {
			t.Fatalf("task changed: %+v, %v", recovered, err)
		}
		runs, err := s.ListSyncRuns(ctx, task.ID, 10)
		if err != nil || len(runs) != 4 {
			t.Fatalf("historical runs = %+v, %v", runs, err)
		}
		for _, run := range runs {
			if run.Status != run.ID || run.FinishedAt != 200 || run.UploadedCnt != 1 {
				t.Fatalf("historical run changed: %+v", run)
			}
		}
	}
}

func TestFinalizeSyncRunRollsBackAndIsIdempotent(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "remote-finalize", "task-finalize")
	run := SyncRun{ID: "run", TaskID: task.ID, Status: "running", StartedAt: 100}
	if err := s.CreateSyncRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InsertSyncActions(ctx, run.ID, task.ID, []SyncActionRow{
		{Phase: 20, ActionType: "upload", RelPath: "done.txt", State: "done"},
		{Phase: 20, ActionType: "upload", RelPath: "current.txt", State: "running"},
		{Phase: 20, ActionType: "upload", RelPath: "queued.txt", State: "pending"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writeDB.ExecContext(ctx, `CREATE TRIGGER fail_finalization BEFORE UPDATE OF last_sync_at ON sync_tasks
	 BEGIN SELECT RAISE(ABORT, 'injected finalization failure'); END;`); err != nil {
		t.Fatal(err)
	}
	run.Status, run.FinishedAt, run.UploadedCnt = "cancelled", 200, 1
	if applied, err := s.FinalizeSyncRun(ctx, run, "idle", "", 300); err == nil || applied {
		t.Fatalf("finalize with failing task write: applied=%v err=%v", applied, err)
	}
	rows, err := s.ListSyncRuns(ctx, task.ID, 10)
	if err != nil || len(rows) != 1 || rows[0].Status != "running" || rows[0].FinishedAt != 0 {
		t.Fatalf("run write survived rollback: rows=%+v err=%v", rows, err)
	}
	var unfinished int
	err = s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_actions WHERE run_id = ? AND state IN ('pending', 'running')`, run.ID).Scan(&unfinished)
	if err != nil || unfinished != 2 {
		t.Fatalf("action write survived rollback: unfinished=%d err=%v", unfinished, err)
	}
	if _, err := s.writeDB.ExecContext(ctx, "DROP TRIGGER fail_finalization"); err != nil {
		t.Fatal(err)
	}
	if applied, err := s.FinalizeSyncRun(ctx, run, "idle", "", 300); err != nil || !applied {
		t.Fatalf("finalize after recovery: applied=%v err=%v", applied, err)
	}
	if err := s.UpdateTaskStatus(ctx, task.ID, "paused", ""); err != nil {
		t.Fatal(err)
	}
	if applied, err := s.FinalizeSyncRun(ctx, run, "idle", "", 400); err != nil || applied {
		t.Fatalf("repeat finalization: applied=%v err=%v", applied, err)
	}
	updated, err := s.GetTask(ctx, task.ID)
	if err != nil || updated.Status != "paused" || updated.LastSyncAt != 200 || updated.NextSyncAt != 300 {
		t.Fatalf("task after retry: %+v err=%v", updated, err)
	}
	rows, err = s.ListSyncRuns(ctx, task.ID, 10)
	if err != nil || len(rows) != 1 || rows[0].Status != "cancelled" || rows[0].UploadedCnt != 1 || rows[0].FinishedAt != 200 {
		t.Fatalf("run after retry: rows=%+v err=%v", rows, err)
	}
	var done, skipped int
	err = s.readDB.QueryRowContext(ctx, `SELECT SUM(state = 'done'), SUM(state = 'skipped' AND error_msg != '' AND next_retry_at = 0) FROM sync_actions WHERE run_id = ?`, run.ID).Scan(&done, &skipped)
	if err != nil || done != 1 || skipped != 2 {
		t.Fatalf("actions after retry: done=%d skipped=%d err=%v", done, skipped, err)
	}
}

func TestFinalizeSyncRunDoesNotOverwriteNewerTaskState(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "remote-newer", "task-newer")
	old := SyncRun{ID: "old", TaskID: task.ID, StartedAt: 100}
	if err := s.CreateSyncRun(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSyncRun(ctx, SyncRun{ID: "new", TaskID: task.ID, StartedAt: 100}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateTaskStatus(ctx, task.ID, "scanning", ""); err != nil {
		t.Fatal(err)
	}
	old.Status, old.FinishedAt = "success", 101
	if applied, err := s.FinalizeSyncRun(ctx, old, "idle", "", 102); err != nil || applied {
		t.Fatalf("old run finalized: task changed=%v, err=%v", applied, err)
	}
	updated, err := s.GetTask(ctx, task.ID)
	if err != nil || updated.Status != "scanning" || updated.LastSyncAt != 0 || updated.NextSyncAt != 0 {
		t.Fatalf("newer task state overwritten: %+v err=%v", updated, err)
	}
	runs, err := s.ListSyncRuns(ctx, task.ID, 10)
	if err != nil || len(runs) != 2 || runs[0].Status != "running" || runs[1].Status != "success" {
		t.Fatalf("run states: %+v err=%v", runs, err)
	}
}

func TestRecoverInterruptedRunsPreservesControlStatesAndClearsCursor(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	for _, status := range []string{"running", "scanning", "diffing", "idle", "paused", "circuit_open", "auth_expired"} {
		_, task := seedRemoteAndTask(t, s, cipher, "remote-"+status, "task-"+status)
		if err := s.UpdateTaskStatus(ctx, task.ID, status, "existing note"); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateTaskCursor(ctx, task.ID, "delta-cursor"); err != nil {
			t.Fatal(err)
		}
		run := SyncRun{ID: "run-" + status, TaskID: task.ID, Status: "running"}
		if err := s.CreateSyncRun(ctx, run); err != nil {
			t.Fatal(err)
		}
		if _, err := s.InsertSyncActions(ctx, run.ID, task.ID, []SyncActionRow{
			{Phase: 10, ActionType: "mkdir_remote", RelPath: "dir", State: "done"},
			{Phase: 20, ActionType: "upload", RelPath: "dir/file", State: "running"},
			{Phase: 30, ActionType: "delete_remote", RelPath: "old", State: "pending"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if count, err := s.RecoverInterruptedRuns(ctx); err != nil || count != 7 {
		t.Fatalf("recover interrupted runs = %d, %v", count, err)
	}
	for before, after := range map[string]string{
		"running": "error", "scanning": "error", "diffing": "error", "idle": "idle",
		"paused": "paused", "circuit_open": "circuit_open", "auth_expired": "auth_expired",
	} {
		taskID := "task-" + before
		task, err := s.GetTaskRuntime(ctx, taskID)
		if err != nil || task.Task.Status != after || task.RemoteCursor != "" || task.CursorUpdatedAt != 0 {
			t.Fatalf("recover task with status %s: %+v err=%v", before, task, err)
		}
		if before == after && task.Task.LastError != "existing note" {
			t.Fatalf("recover task with status %s changed its note: %+v", before, task)
		}
		runs, err := s.ListSyncRuns(ctx, taskID, 10)
		if err != nil || len(runs) != 1 || runs[0].Status != "cancelled" || runs[0].FinishedAt == 0 || runs[0].ErrorSummary == "" {
			t.Fatalf("recover run for status %s: %+v err=%v", before, runs, err)
		}
		var done, skipped int
		err = s.readDB.QueryRowContext(ctx, `SELECT SUM(state = 'done'), SUM(state = 'skipped') FROM sync_actions WHERE run_id = ?;`, runs[0].ID).Scan(&done, &skipped)
		if err != nil || done != 1 || skipped != 2 {
			t.Fatalf("recover actions: done=%d skipped=%d err=%v", done, skipped, err)
		}
	}
	if count, err := s.RecoverInterruptedRuns(ctx); err != nil || count != 0 {
		t.Fatalf("repeat interrupted run recovery = %d, %v", count, err)
	}
}
