package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestReadHealthMetricsSemantics(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, taskA := seedRemoteAndTask(t, st, cipher, "rem-a", "task-a")
	_, taskB := seedRemoteAndTask(t, st, cipher, "rem-b", "task-b")
	_, taskC := seedRemoteAndTask(t, st, cipher, "rem-c", "task-c")
	_, taskD := seedRemoteAndTask(t, st, cipher, "rem-d", "task-d")

	runs := []SyncRun{
		// task-a: historical failures before the latest success must not count.
		{ID: "a1", TaskID: taskA.ID, TriggerType: "manual", Status: "failed", ErrorSummary: "a-1", FinishedAt: 100},
		{ID: "a2", TaskID: taskA.ID, TriggerType: "schedule", Status: "failed", ErrorSummary: "a-2", FinishedAt: 101},
		{ID: "a3", TaskID: taskA.ID, TriggerType: "manual", Status: "success", FinishedAt: 102},
		{ID: "a4", TaskID: taskA.ID, TriggerType: "manual", Status: "failed", ErrorSummary: "a-3", FinishedAt: 103},
		{ID: "a5", TaskID: taskA.ID, TriggerType: "file_retry", Status: "failed", ErrorSummary: "retry-ignored", FinishedAt: 104},
		{ID: "a6", TaskID: taskA.ID, TriggerType: "manual", Status: "partial", ErrorSummary: "a-partial", FinishedAt: 105},
		{ID: "a7", TaskID: taskA.ID, TriggerType: "watch", Status: "failed", ErrorSummary: "a-latest", FinishedAt: 106},
		{ID: "a8", TaskID: taskA.ID, TriggerType: "manual", Status: "cancelled", FinishedAt: 107},
		{ID: "a9", TaskID: taskA.ID, TriggerType: "manual", Status: "running"},
		{ID: "a10", TaskID: taskA.ID, TriggerType: "manual", Status: "failed", ErrorSummary: "unfinished-ignored"},
		// task-b: never succeeded, so every terminal non-retry run is a failure.
		{ID: "b1", TaskID: taskB.ID, TriggerType: "manual", Status: "failed", ErrorSummary: "b-1", FinishedAt: 200},
		{ID: "b2", TaskID: taskB.ID, TriggerType: "manual", Status: "partial", ErrorSummary: "b-2", FinishedAt: 201},
		// task-c: circuit_open stops the trailing failure streak but is not a success.
		{ID: "c1", TaskID: taskC.ID, TriggerType: "manual", Status: "failed", ErrorSummary: "c-1", FinishedAt: 300},
		{ID: "c2", TaskID: taskC.ID, TriggerType: "manual", Status: "circuit_open", FinishedAt: 301},
		{ID: "c3", TaskID: taskC.ID, TriggerType: "manual", Status: "failed", ErrorSummary: "c-latest", FinishedAt: 302},
	}
	for _, run := range runs {
		if err := st.CreateSyncRun(ctx, run); err != nil {
			t.Fatalf("CreateSyncRun(%s): %v", run.ID, err)
		}
	}

	if _, err := st.writeDB.ExecContext(ctx, `
		INSERT INTO conflicts(id, task_id, run_id, rel_path, conflict_type, resolution_applied, local_meta_json, remote_meta_json, status, created_at) VALUES
		('cf-open', ?, 'a3', 'x.txt', 'both', 'skipped', '{}', '{}', 'open', 100),
		('cf-resolving', ?, 'a3', 'y.txt', 'both', 'skipped', '{}', '{}', 'resolving', 101),
		('cf-resolved', ?, 'a3', 'z.txt', 'both', 'skipped', '{}', '{}', 'resolved', 102)`,
		taskA.ID, taskA.ID, taskA.ID); err != nil {
		t.Fatalf("insert conflicts: %v", err)
	}
	if _, err := st.InsertSyncActions(ctx, "a9", taskA.ID, []SyncActionRow{
		{Phase: 20, ActionType: "upload", RelPath: "pending.txt", State: "pending"},
		{Phase: 20, ActionType: "upload", RelPath: "done.txt", State: "done"},
	}); err != nil {
		t.Fatalf("insert running actions: %v", err)
	}
	if _, err := st.InsertSyncActions(ctx, "a8", taskA.ID, []SyncActionRow{
		{Phase: 20, ActionType: "upload", RelPath: "checkpoint.txt", State: "pending", ProgressJSON: `{"step":1}`},
		{Phase: 20, ActionType: "upload", RelPath: "plain.txt", State: "pending"},
	}); err != nil {
		t.Fatalf("insert cancelled actions: %v", err)
	}

	metrics, err := st.ReadHealthMetrics(ctx)
	if err != nil {
		t.Fatalf("ReadHealthMetrics: %v", err)
	}
	want := map[string]TaskHealthMetrics{
		taskA.ID: {LastSuccessAt: 102, FirstRunAt: 100, Failures: 3, Conflicts: 2, PendingActions: 2, LatestStatus: "failed", LatestError: "a-latest"},
		taskB.ID: {FirstRunAt: 200, Failures: 2, LatestStatus: "partial", LatestError: "b-2"},
		taskC.ID: {FirstRunAt: 300, Failures: 1, LatestStatus: "failed", LatestError: "c-latest"},
		taskD.ID: {},
	}
	for id, expected := range want {
		if got := metrics[id]; got != expected {
			t.Errorf("task %s metrics = %+v, want %+v", id, got, expected)
		}
	}
	if len(metrics) != len(want) {
		t.Fatalf("metrics returned %d tasks, want %d: %+v", len(metrics), len(want), metrics)
	}
}

func TestReadHealthMetricsQueryPlanAndScaling(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-scale", "task-scale")

	rows, err := st.readDB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+readHealthMetricsSQL)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		if strings.Contains(strings.ToUpper(detail), "CORRELATED") {
			t.Fatalf("ReadHealthMetrics must not evaluate a correlated subquery per run row: %s", detail)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query plan rows: %v", err)
	}
	rows.Close()

	// Seed a large history (mostly ignored file_retry rows). With the old
	// correlated per-row subquery this took ~20s for 20k runs; the linear query
	// takes milliseconds.
	tx, err := st.writeDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO sync_runs(id,task_id,trigger_type,status,error_summary,started_at,finished_at) VALUES(?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20000; i++ {
		trigger, status, errSummary := "manual", "success", ""
		if i%5 != 0 {
			trigger, status, errSummary = "file_retry", "failed", "ignored retry"
		}
		if _, err := stmt.ExecContext(ctx, fmt.Sprintf("scale-%d", i), task.ID, trigger, status, errSummary, int64(1000+i), int64(1000+i)); err != nil {
			t.Fatal(err)
		}
	}
	for i, errSummary := range []string{"latest-1", "latest-2"} {
		if _, err := stmt.ExecContext(ctx, fmt.Sprintf("scale-fail-%d", i), task.ID, "watch", "failed", errSummary, int64(30000+i), int64(30000+i)); err != nil {
			t.Fatal(err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	metrics, err := st.ReadHealthMetrics(ctx)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ReadHealthMetrics: %v", err)
	}
	m := metrics[task.ID]
	if m.Failures != 2 || m.LatestStatus != "failed" || m.LatestError != "latest-2" {
		t.Fatalf("unexpected scaled metrics: %+v", m)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("ReadHealthMetrics took %v for 20k runs; query regressed to superlinear execution", elapsed)
	}
}
