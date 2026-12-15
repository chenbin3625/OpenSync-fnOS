package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const testCheckpointJSON = `{"action":{"phase":30,"type":"conflict_keep_both","rel_path":"docs/report.txt","target_path":"docs/report.conflict.txt"},"steps":{"renamed":true}}`

func TestRecoverInterruptedRunsPreservesCheckpointedActionsAndCursor(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "remote-checkpoint", "task-checkpoint")
	if err := s.UpdateTaskStatus(ctx, task.ID, "running", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateTaskCursor(ctx, task.ID, "delta-cursor"); err != nil {
		t.Fatal(err)
	}
	run := SyncRun{ID: "run-checkpoint", TaskID: task.ID, Status: "running", StartedAt: 100}
	if err := s.CreateSyncRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	ids, err := s.InsertSyncActions(ctx, run.ID, task.ID, []SyncActionRow{
		{Phase: 30, ActionType: "conflict_keep_both", RelPath: "docs/report.txt", TargetPath: "docs/report.conflict.txt", State: "running", ProgressJSON: testCheckpointJSON},
		{Phase: 30, ActionType: "upload", RelPath: "plain.txt", State: "running"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if count, err := s.RecoverInterruptedRuns(ctx); err != nil || count != 1 {
		t.Fatalf("recover = %d, %v", count, err)
	}

	recovered, err := s.GetTaskRuntime(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Task.Status != "error" || !strings.Contains(recovered.Task.LastError, "校验断点") {
		t.Fatalf("task status after recovery = %+v", recovered.Task)
	}
	if recovered.RemoteCursor != "delta-cursor" || recovered.CursorUpdatedAt == 0 {
		t.Fatalf("checkpointed recovery cleared cursor: %+v", recovered)
	}

	runs, err := s.ListSyncRuns(ctx, task.ID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	if runs[0].Status != "cancelled" || !strings.Contains(runs[0].ErrorSummary, "校验断点") {
		t.Fatalf("run after recovery = %+v", runs[0])
	}

	var state, progress, errMsg string
	if err := s.readDB.QueryRowContext(ctx,
		"SELECT state, progress_json, error_msg FROM sync_actions WHERE id = ?", ids[0],
	).Scan(&state, &progress, &errMsg); err != nil {
		t.Fatal(err)
	}
	if state != "pending" || progress != testCheckpointJSON {
		t.Fatalf("checkpointed action after recovery: state=%q progress=%q", state, progress)
	}
	if errMsg != "" {
		t.Fatalf("checkpointed action error message = %q", errMsg)
	}

	resumable, err := s.ListResumableSyncActions(ctx, task.ID)
	if err != nil || len(resumable) != 1 || resumable[0].ID != ids[0] {
		t.Fatalf("resumable actions = %+v, %v", resumable, err)
	}
	if ok, err := s.HasResumableSyncActions(ctx, task.ID); err != nil || !ok {
		t.Fatalf("HasResumableSyncActions = %v, %v", ok, err)
	}

	var plainState string
	if err := s.readDB.QueryRowContext(ctx,
		"SELECT state FROM sync_actions WHERE id = ?", ids[1],
	).Scan(&plainState); err != nil {
		t.Fatal(err)
	}
	if plainState != "skipped" {
		t.Fatalf("progressless action state = %q, want skipped", plainState)
	}
}

func TestRecoverInterruptedRunsKeepsCheckpointAcrossRepeatedRecovery(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "remote-repeat", "task-repeat")
	if err := s.UpdateTaskStatus(ctx, task.ID, "running", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateTaskCursor(ctx, task.ID, "delta-cursor"); err != nil {
		t.Fatal(err)
	}
	run := SyncRun{ID: "run-repeat", TaskID: task.ID, Status: "running", StartedAt: 100}
	if err := s.CreateSyncRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	ids, err := s.InsertSyncActions(ctx, run.ID, task.ID, []SyncActionRow{
		{Phase: 30, ActionType: "conflict_keep_both", RelPath: "a.txt", TargetPath: "a.conflict.txt", State: "running", ProgressJSON: testCheckpointJSON},
	})
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 3; i++ {
		if _, err := s.RecoverInterruptedRuns(ctx); err != nil {
			t.Fatal(err)
		}
		resumable, err := s.ListResumableSyncActions(ctx, task.ID)
		if err != nil || len(resumable) != 1 || resumable[0].ID != ids[0] {
			t.Fatalf("iteration %d: resumable = %+v, %v", i, resumable, err)
		}
		taskState, err := s.GetTaskRuntime(ctx, task.ID)
		if err != nil || taskState.RemoteCursor != "delta-cursor" {
			t.Fatalf("iteration %d: cursor = %+v, %v", i, taskState, err)
		}
	}
}

func TestCheckpointSyncActionProgress(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "remote-ckpt", "task-ckpt")
	run := SyncRun{ID: "run-ckpt", TaskID: task.ID, Status: "running", StartedAt: 100}
	if err := s.CreateSyncRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	ids, err := s.InsertSyncActions(ctx, run.ID, task.ID, []SyncActionRow{
		{Phase: 20, ActionType: "move_local", RelPath: "a.txt", TargetPath: "dir/a.txt", State: "pending"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CheckpointSyncActionProgress(ctx, ids[0], testCheckpointJSON); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListPendingSyncActions(ctx, run.ID)
	if err != nil || len(rows) != 1 || rows[0].ProgressJSON != testCheckpointJSON {
		t.Fatalf("pending actions = %+v, %v", rows, err)
	}
	if err := s.UpdateSyncActionState(ctx, ids[0], "done", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckpointSyncActionProgress(ctx, ids[0], testCheckpointJSON); !errors.Is(err, ErrNotFound) {
		t.Fatalf("checkpoint done action = %v, want ErrNotFound", err)
	}
}

func TestClearSyncRunsPreservesResumableCheckpoint(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "remote-clear", "task-clear")
	run := SyncRun{ID: "run-resumable", TaskID: task.ID, Status: "running", StartedAt: 100}
	if err := s.CreateSyncRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	ids, err := s.InsertSyncActions(ctx, run.ID, task.ID, []SyncActionRow{
		{Phase: 30, ActionType: "conflict_keep_both", RelPath: "docs/report.txt", State: "running", ProgressJSON: testCheckpointJSON},
		{Phase: 20, ActionType: "upload", RelPath: "plain.txt", State: "pending"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecoverInterruptedRuns(ctx); err != nil {
		t.Fatal(err)
	}
	ordinary := SyncRun{ID: "run-ordinary", TaskID: task.ID, Status: "success", StartedAt: 101, FinishedAt: 101}
	if err := s.CreateSyncRun(ctx, ordinary); err != nil {
		t.Fatal(err)
	}

	deleted, err := s.ClearSyncRuns(ctx, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want only the ordinary run", deleted)
	}
	resumable, err := s.ListResumableSyncActions(ctx, task.ID)
	if err != nil || len(resumable) != 1 || resumable[0].ID != ids[0] {
		t.Fatalf("resumable actions after clear = %+v, %v", resumable, err)
	}
	var actionCount int
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_actions WHERE run_id = ?`, run.ID).Scan(&actionCount); err != nil {
		t.Fatal(err)
	}
	if actionCount != 2 {
		t.Fatalf("preserved run actions = %d, want complete checkpoint set", actionCount)
	}

	if err := s.UpdateSyncActionState(ctx, ids[0], "done", ""); err != nil {
		t.Fatal(err)
	}
	deleted, err = s.ClearSyncRuns(ctx, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("deleted after checkpoint completion = %d, want 1", deleted)
	}
	if ok, err := s.HasResumableSyncActions(ctx, task.ID); err != nil || ok {
		t.Fatalf("resumable after completed cleanup = %v, %v", ok, err)
	}
}

func TestCleanupOldRecordsPreservesResumableCheckpoint(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "remote-cleanup", "task-cleanup")
	old := time.Now().Add(-40 * 24 * time.Hour).Unix()
	protected := SyncRun{
		ID: "run-protected", TaskID: task.ID, Status: "cancelled",
		StartedAt: old - 10, FinishedAt: old,
	}
	if err := s.CreateSyncRun(ctx, protected); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InsertSyncActions(ctx, protected.ID, task.ID, []SyncActionRow{{
		Phase: 30, ActionType: "conflict_keep_both", RelPath: "docs/report.txt",
		State: "pending", ProgressJSON: testCheckpointJSON,
	}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 7; i++ {
		id := fmt.Sprintf("run-old-%d", i)
		if err := s.CreateSyncRun(ctx, SyncRun{
			ID: id, TaskID: task.ID, Status: "success", StartedAt: old + int64(i), FinishedAt: old + int64(i),
		}); err != nil {
			t.Fatal(err)
		}
	}

	if _, _, err := s.CleanupOldRecords(ctx, 30, 100000); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.HasResumableSyncActions(ctx, task.ID); err != nil || !ok {
		t.Fatalf("resumable after age cleanup = %v, %v", ok, err)
	}

	for i := 0; i < 7; i++ {
		id := fmt.Sprintf("run-recent-%d", i)
		if err := s.CreateSyncRun(ctx, SyncRun{
			ID: id, TaskID: task.ID, Status: "success", StartedAt: time.Now().Unix() + int64(i),
			FinishedAt: time.Now().Unix() + int64(i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.CleanupOldRecords(ctx, 365, 5); err != nil {
		t.Fatal(err)
	}
	runs, err := s.ListSyncRuns(ctx, task.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 6 {
		t.Fatalf("runs after cap cleanup = %d, want protected run plus 5 ordinary runs", len(runs))
	}
	if ok, err := s.HasResumableSyncActions(ctx, task.ID); err != nil || !ok {
		t.Fatalf("resumable after cap cleanup = %v, %v", ok, err)
	}
}

func TestPendingSyncActionsInvalidatedOnTaskRemoteAndResetEdits(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)

	seedPending := func(remoteID, taskID, runID string) (Remote, SyncTask, int64) {
		t.Helper()
		rem, task := seedRemoteAndTask(t, s, cipher, remoteID, taskID)
		run := SyncRun{ID: runID, TaskID: task.ID, Status: "cancelled", StartedAt: 100, FinishedAt: 101}
		if err := s.CreateSyncRun(ctx, run); err != nil {
			t.Fatal(err)
		}
		ids, err := s.InsertSyncActions(ctx, run.ID, task.ID, []SyncActionRow{{
			Phase: 20, ActionType: "move_remote", RelPath: "a.txt", TargetPath: "b.txt",
			State: "pending", ProgressJSON: testCheckpointJSON,
		}})
		if err != nil || len(ids) != 1 {
			t.Fatalf("insert pending action: ids=%v err=%v", ids, err)
		}
		return rem, task, ids[0]
	}

	assertSkipped := func(actionID int64, taskID string) {
		t.Helper()
		var state, errMsg string
		if err := s.readDB.QueryRowContext(ctx,
			`SELECT state, error_msg FROM sync_actions WHERE id = ?`, actionID,
		).Scan(&state, &errMsg); err != nil {
			t.Fatal(err)
		}
		if state != "skipped" || strings.TrimSpace(errMsg) == "" {
			t.Fatalf("action %d: state=%q error_msg=%q, want skipped with message", actionID, state, errMsg)
		}
		if has, err := s.HasResumableSyncActions(ctx, taskID); err != nil || has {
			t.Fatalf("HasResumableSyncActions(%s) = %v, %v; want false", taskID, has, err)
		}
	}

	// 1. UpdateTask non-mirror mode change (bidirectional -> download_only) invalidates pending actions.
	_, taskMode, modeActionID := seedPending("rem-mode-inv", "task-mode-inv", "run-mode-inv")
	_, otherTask, otherActionID := seedPending("rem-other-inv", "task-other-inv", "run-other-inv")
	taskMode.Mode = "download_only"
	if err := s.UpdateTask(ctx, taskMode); err != nil {
		t.Fatalf("UpdateTask mode change: %v", err)
	}
	assertSkipped(modeActionID, taskMode.ID)
	if has, err := s.HasResumableSyncActions(ctx, otherTask.ID); err != nil || !has {
		t.Fatalf("unrelated task pending action was cleared: has=%v err=%v", has, err)
	}
	_ = otherActionID

	// 2. UpdateTask scope change (IgnoreRules) invalidates pending actions.
	_, taskScope, scopeActionID := seedPending("rem-scope-inv", "task-scope-inv", "run-scope-inv")
	taskScope.IgnoreRules = []string{"*.tmp"}
	if err := s.UpdateTask(ctx, taskScope); err != nil {
		t.Fatalf("UpdateTask scope change: %v", err)
	}
	assertSkipped(scopeActionID, taskScope.ID)

	// 3. ResetTaskSyncState (resetTaskScanStateTx) invalidates pending actions.
	_, taskReset, resetActionID := seedPending("rem-reset-inv", "task-reset-inv", "run-reset-inv")
	if err := s.ResetTaskSyncState(ctx, taskReset.ID); err != nil {
		t.Fatalf("ResetTaskSyncState: %v", err)
	}
	assertSkipped(resetActionID, taskReset.ID)

	// 4. EditRemote with preserveSyncHistory=true preserves pending actions; changed && !preserveSyncHistory invalidates them.
	remEdit, taskRemote, remoteActionID := seedPending("rem-edit-inv", "task-edit-inv", "run-edit-inv")
	if _, err := s.EditRemote(ctx, cipher, remEdit.ID, true, func(r *Remote) error {
		if r.Config == nil {
			r.Config = map[string]string{}
		}
		r.Config["password"] = "rotated-secret"
		return nil
	}); err != nil {
		t.Fatalf("EditRemote preserveSyncHistory=true: %v", err)
	}
	if has, err := s.HasResumableSyncActions(ctx, taskRemote.ID); err != nil || !has {
		t.Fatalf("preserveSyncHistory=true cleared pending action: has=%v err=%v", has, err)
	}
	if _, err := s.EditRemote(ctx, cipher, remEdit.ID, false, func(r *Remote) error {
		if r.Config == nil {
			r.Config = map[string]string{}
		}
		r.Config["url"] = "https://changed.example.invalid"
		return nil
	}); err != nil {
		t.Fatalf("EditRemote preserveSyncHistory=false: %v", err)
	}
	assertSkipped(remoteActionID, taskRemote.ID)
}

func TestListCompletedMoveTargets(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "rem-mv-done", "task-mv-done")
	run := SyncRun{ID: "run-mv-done", TaskID: task.ID, Status: "cancelled", StartedAt: 100, FinishedAt: 101}
	if err := s.CreateSyncRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InsertSyncActions(ctx, run.ID, task.ID, []SyncActionRow{
		{Phase: 20, ActionType: "move_local", RelPath: "b.txt", TargetPath: "a.txt", State: "done"},
		{Phase: 20, ActionType: "move_remote", RelPath: "d.txt", TargetPath: "c.txt", State: "done"},
		{Phase: 20, ActionType: "move_local", RelPath: "tmp", TargetPath: "b.txt", State: "pending"},
		{Phase: 30, ActionType: "upload", RelPath: "u.txt", TargetPath: "u.txt", State: "done"},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListCompletedMoveTargets(ctx, run.ID)
	if err != nil {
		t.Fatalf("ListCompletedMoveTargets: %v", err)
	}
	if len(got) != 2 || got[0] != (CompletedMoveTarget{ActionType: "move_local", TargetPath: "a.txt"}) ||
		got[1] != (CompletedMoveTarget{ActionType: "move_remote", TargetPath: "c.txt"}) {
		t.Fatalf("ListCompletedMoveTargets = %+v, want move_local->a.txt and move_remote->c.txt", got)
	}
}
