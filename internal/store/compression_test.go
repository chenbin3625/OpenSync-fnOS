package store

import (
	"context"
	"errors"
	"testing"
)

func TestTaskCompressionPersistenceAndLayoutLock(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	seedRemoteAndTask(t, st, cipher, "remote-compress", "task-compress")

	task, err := st.GetTask(ctx, "task-compress")
	if err != nil {
		t.Fatal(err)
	}
	task.CompressionEnabled = true
	task.CompressionMode = "zstd"
	task.CompressionLevel = 3
	if err := st.UpdateTask(ctx, task); err != nil {
		t.Fatalf("enable compression: %v", err)
	}
	got, err := st.GetTask(ctx, "task-compress")
	if err != nil {
		t.Fatal(err)
	}
	if !got.CompressionEnabled || got.CompressionMode != "zstd" || got.CompressionLevel != 3 {
		t.Fatalf("compression not persisted: %+v", got)
	}

	got.CompressionMode = "gzip"
	if err := st.UpdateTask(ctx, got); err != nil {
		t.Fatalf("change mode before first sync: %v", err)
	}

	if _, err := st.writeDB.ExecContext(ctx, "UPDATE sync_tasks SET last_sync_at = 1 WHERE id = ?", got.ID); err != nil {
		t.Fatal(err)
	}
	got.CompressionEnabled = false
	if err := st.UpdateTask(ctx, got); !errors.Is(err, ErrCompressionLayoutLocked) {
		t.Fatalf("layout change after sync = %v, want ErrCompressionLayoutLocked", err)
	}
}

func TestTaskCompressionRejectsInvalidLevel(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	seedRemoteAndTask(t, st, cipher, "remote-bad-compress", "task-bad-compress")
	task, err := st.GetTask(ctx, "task-bad-compress")
	if err != nil {
		t.Fatal(err)
	}
	task.CompressionEnabled = true
	task.CompressionMode = "zstd"
	task.CompressionLevel = 9
	if err := st.UpdateTask(ctx, task); err == nil {
		t.Fatal("expected invalid zstd level to be rejected")
	}
}
