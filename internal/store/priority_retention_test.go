package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTaskPriorityPersistence(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	seedRemoteAndTask(t, st, cipher, "remote-priority", "task-priority")
	task, err := st.GetTask(ctx, "task-priority")
	if err != nil {
		t.Fatal(err)
	}
	if task.Priority != TaskPriorityMedium {
		t.Fatalf("default priority = %q, want medium", task.Priority)
	}
	task.Priority = TaskPriorityHigh
	if err := st.UpdateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetTask(ctx, "task-priority")
	if err != nil || got.Priority != TaskPriorityHigh {
		t.Fatalf("priority after update = %q, %v", got.Priority, err)
	}
	got.Priority = "urgent"
	if err := st.UpdateTask(ctx, got); err == nil {
		t.Fatal("expected invalid priority to be rejected")
	}
}

func TestTaskOrderPersistence(t *testing.T) {
	ctx := t.Context()
	st, cipher := openTestStore(t)
	_, first := seedRemoteAndTask(t, st, cipher, "remote-order", "task-first")
	_, other := seedRemoteAndTask(t, st, cipher, "remote-other", "task-other")
	second := SyncTask{ID: "task-second", RemoteID: first.RemoteID, LocalPath: "/vol1/1000/second", RemotePath: "/Second", Mode: "upload_only", Priority: TaskPriorityLow}
	if err := st.CreateTask(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := st.ReorderTasks(ctx, first.RemoteID, []string{second.ID, first.ID}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		ids  []string
		want error
	}{
		{nil, ErrInvalidTaskOrder},
		{[]string{first.ID, first.ID}, ErrInvalidTaskOrder},
		{[]string{first.ID}, ErrConflict},
		{[]string{first.ID, other.ID}, ErrConflict}, // Roll back the first update when the second ID belongs elsewhere.
	} {
		if err := st.ReorderTasks(ctx, first.RemoteID, tc.ids); !errors.Is(err, tc.want) {
			t.Fatalf("ReorderTasks(%v) = %v, want %v", tc.ids, err, tc.want)
		}
	}

	added := SyncTask{ID: "task-added", RemoteID: first.RemoteID, LocalPath: "/vol1/1000/added", RemotePath: "/Added", Mode: "upload_only", Priority: TaskPriorityHigh}
	if err := st.CreateTask(ctx, added); err != nil {
		t.Fatal(err)
	}
	first.Priority = TaskPriorityLow // Legacy updates still accept priority, without replacing the saved order.
	if err := st.UpdateTask(ctx, first); err != nil {
		t.Fatal(err)
	}
	dbPath := st.dbPath
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, tc := range []struct {
		id       string
		order    int
		priority string
	}{
		{second.ID, 1, TaskPriorityLow},
		{first.ID, 2, TaskPriorityLow},
		{added.ID, 3, TaskPriorityHigh},
		{other.ID, 0, TaskPriorityMedium},
	} {
		got, err := st.GetTask(ctx, tc.id)
		if err != nil || got.SortOrder != tc.order || got.Priority != tc.priority {
			t.Fatalf("GetTask(%s) order=%d priority=%q err=%v, want %d %q", tc.id, got.SortOrder, got.Priority, err, tc.order, tc.priority)
		}
	}
}

func TestLogRetentionEntryCap(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	seedRemoteAndTask(t, st, cipher, "remote-logs", "task-logs")
	now := time.Now()
	for i := 0; i < 9; i++ {
		if err := st.InsertTransferLog(ctx, TransferLog{
			TaskID: "task-logs", RunID: "run", ActionType: "upload",
			RelPath: "file.txt", Status: "ok", CreatedAt: now.Add(time.Duration(i) * time.Second).Unix(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := st.CleanupOldRecords(ctx, 365, 5); err != nil {
		t.Fatal(err)
	}
	page, err := st.SearchTransferLogs(ctx, LogFilter{TaskID: "task-logs", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 5 {
		t.Fatalf("retained %d logs, want 5", page.Total)
	}
}
