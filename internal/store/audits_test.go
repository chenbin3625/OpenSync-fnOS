package store

import (
	"context"
	"testing"
	"time"
)

func TestAuditRunAndItemCRUD(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	seedRemoteAndTask(t, st, cipher, "remote-audit", "task-audit")

	now := time.Now().Unix()
	run := AuditRun{
		ID:          "audit-1",
		TaskID:      "task-audit",
		TriggerType: "manual",
		Status:      "running",
		StartedAt:   now,
	}
	if err := st.CreateAuditRun(ctx, run); err != nil {
		t.Fatalf("CreateAuditRun: %v", err)
	}
	if err := st.UpdateAuditRunProgress(ctx, run.ID, 3, 1, 1, 0, 0, 0, 0); err != nil {
		t.Fatalf("UpdateAuditRunProgress: %v", err)
	}
	if err := st.AppendAuditItems(ctx, []AuditItem{
		{
			RunID: run.ID, TaskID: run.TaskID, RelPath: "a.txt", Status: "match",
			LocalHashAlgo: "sha256", LocalHash: "aaa", CreatedAt: now,
		},
		{
			RunID: run.ID, TaskID: run.TaskID, RelPath: "b.txt", Status: "mismatch",
			Reason: "hash differs", CreatedAt: now,
		},
	}); err != nil {
		t.Fatalf("AppendAuditItems: %v", err)
	}

	run.MatchedFiles = 1
	run.MismatchFiles = 0
	run.ProcessedFiles = 2
	run.TotalFiles = 3
	run.LocalHashAlgo = "sha256"
	run.Status = "partial"
	run.FinishedAt = now + 1
	if err := st.FinalizeAuditRun(ctx, run); err != nil {
		t.Fatalf("FinalizeAuditRun: %v", err)
	}

	got, err := st.GetAuditRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetAuditRun: %v", err)
	}
	if got.Status != "partial" || got.FinishedAt != now+1 || got.LocalHashAlgo != "sha256" {
		t.Fatalf("unexpected finalized run: %+v", got)
	}
	latest, found, err := st.LatestAuditRun(ctx, run.TaskID)
	if err != nil || !found || latest.ID != run.ID {
		t.Fatalf("LatestAuditRun = %+v, %v, %v", latest, found, err)
	}
	runs, err := st.ListAuditRuns(ctx, run.TaskID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListAuditRuns = %+v, %v", runs, err)
	}

	page, err := st.SearchAuditItems(ctx, AuditItemFilter{RunID: run.ID, Limit: 1})
	if err != nil {
		t.Fatalf("SearchAuditItems: %v", err)
	}
	if page.Total != 2 || len(page.Items) != 1 || page.Items[0].RelPath != "a.txt" {
		t.Fatalf("unexpected first page: %+v", page)
	}
	page, err = st.SearchAuditItems(ctx, AuditItemFilter{RunID: run.ID, Status: "mismatch"})
	if err != nil || page.Total != 1 || page.Items[0].RelPath != "b.txt" {
		t.Fatalf("filtered mismatch page = %+v, %v", page, err)
	}
}
