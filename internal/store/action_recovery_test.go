package store

import (
	"errors"
	"strings"
	"testing"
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
