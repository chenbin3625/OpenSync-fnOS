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

func TestAuditRunSamplingModePersistenceAndLatestByMode(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	seedRemoteAndTask(t, st, cipher, "remote-sampling", "task-sampling")

	full := AuditRun{
		ID: "audit-full", TaskID: "task-sampling", TriggerType: "schedule",
		Status: "success", AuditMode: "full", StartedAt: 100, FinishedAt: 110,
	}
	sample := AuditRun{
		ID: "audit-sample", TaskID: "task-sampling", TriggerType: "schedule",
		Status: "partial", AuditMode: "hashless_sample", SamplePercent: 35,
		CandidateFiles: 40, ConflictFiles: 2, MismatchFiles: 2,
		StartedAt: 200, FinishedAt: 210,
	}
	if err := st.CreateAuditRun(ctx, full); err != nil {
		t.Fatalf("CreateAuditRun(full): %v", err)
	}
	if err := st.CreateAuditRun(ctx, sample); err != nil {
		t.Fatalf("CreateAuditRun(sample): %v", err)
	}

	got, found, err := st.LatestAuditRunByMode(ctx, "task-sampling", "full")
	if err != nil || !found || got.ID != full.ID {
		t.Fatalf("LatestAuditRunByMode(full) = %+v, %v, %v", got, found, err)
	}
	got, found, err = st.LatestAuditRunByMode(ctx, "task-sampling", "hashless_sample")
	if err != nil || !found {
		t.Fatalf("LatestAuditRunByMode(sample) = %+v, %v, %v", got, found, err)
	}
	if got.SamplePercent != 35 || got.CandidateFiles != 40 || got.ConflictFiles != 2 || got.AuditMode != "hashless_sample" {
		t.Fatalf("sampling run fields not persisted: %+v", got)
	}
	// Unset mode is treated as the legacy full mode.
	got, found, err = st.LatestAuditRunByMode(ctx, "task-sampling", "")
	if err != nil || !found || got.ID != full.ID {
		t.Fatalf("LatestAuditRunByMode(default) = %+v, %v, %v", got, found, err)
	}
	if _, found, err := st.LatestAuditRunByMode(ctx, "task-sampling", "unknown"); err != nil || found {
		t.Fatalf("unknown mode should have no run: found=%v err=%v", found, err)
	}
}

func TestSettingsNormalizeHashlessAuditFields(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)
	settings, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	settings.HashlessAuditIntervalDays = 999
	settings.HashlessAuditSamplePercent = 0
	if err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	got, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings after save: %v", err)
	}
	if got.HashlessAuditIntervalDays != 365 {
		t.Fatalf("interval = %d, want 365", got.HashlessAuditIntervalDays)
	}
	if got.HashlessAuditSamplePercent != 20 {
		t.Fatalf("sample percent = %d, want default 20", got.HashlessAuditSamplePercent)
	}
}
