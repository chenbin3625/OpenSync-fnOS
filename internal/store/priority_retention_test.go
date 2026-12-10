package store

import (
	"context"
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
