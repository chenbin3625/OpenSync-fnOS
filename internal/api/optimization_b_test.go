package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestOptimizationBPathHistoryAndStaleRetry(t *testing.T) {
	srv, mux, db, cipher, root := newPhase3TestHarness(t)
	srv.registerOptimizationBRoutes(mux)
	ctx := t.Context()
	if err := db.CreateRemote(ctx, cipher, store.Remote{ID: "remote", Name: "Test", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateTask(ctx, store.SyncTask{ID: "task", RemoteID: "remote", Mode: "upload_only", Enabled: true,
		LocalPath: filepath.Join(root, "sync"), IgnoreRules: []string{"*.tmp"}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if err := db.BatchUpdateBaseline(ctx, "task", []store.TreeBaselineRow{{RelPath: "new.txt", EntryType: "file", Size: 4, RemoteSize: 4, SyncedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, log := range []store.TransferLog{
		{TaskID: "task", ActionType: "move_remote", RelPath: "old.txt", TargetPath: "new.txt", Status: "ok", CreatedAt: now},
		{TaskID: "task", ActionType: "upload", RelPath: "failed.txt", Status: "failed", ErrorMsg: "upload error", CreatedAt: now},
	} {
		if err := db.InsertTransferLog(ctx, log); err != nil {
			t.Fatal(err)
		}
	}
	check := func(path, want string) fileStatusResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/task/file-status?path="+url.QueryEscape(path), nil))
		var body struct {
			Data fileStatusResponse `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != http.StatusOK || err != nil || body.Data.Status != want {
			t.Fatalf("%q HTTP %d, %s (%v)", path, rec.Code, rec.Body.String(), err)
		}
		return body.Data
	}
	if old := check("old.txt", "moved"); old.Log == nil || old.Log.TargetPath != "new.txt" {
		t.Fatal(old)
	}
	if current := check("new.txt", "synced"); current.Baseline == nil || current.FreshAt != now {
		t.Fatal(current)
	}
	if failed := check("failed.txt", "failed"); failed.Error != "upload error" {
		t.Fatal(failed)
	}
	check("ignored.tmp", "ignored")
	check("unknown.txt", "not_scanned")
	logs, err := db.ListTransferLogs(ctx, "task", "failed", 1)
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs: %+v, %v", logs, err)
	}
	if _, err := db.RetryableTransferLog(ctx, "task", logs[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertTransferLog(ctx, store.TransferLog{TaskID: "task", RelPath: "failed.txt", ActionType: "upload", Status: "ok", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RetryableTransferLog(ctx, "task", logs[0].ID); err != store.ErrNotFound {
		t.Fatalf("older failure still accepted: %v", err)
	}
	if _, err := db.ClearTransferLogs(ctx, store.LogFilter{TaskID: "task"}); err != nil {
		t.Fatal(err)
	}
	if old := check("old.txt", "not_scanned"); old.Log != nil {
		t.Fatal(old)
	}
	if current := check("new.txt", "synced"); current.Log != nil {
		t.Fatal(current)
	}
	if err := db.UpdateTaskLastFullScanAt(ctx, "task", now+1); err != nil {
		t.Fatal(err)
	}
	task, err := db.GetTask(ctx, "task")
	if err != nil {
		t.Fatal(err)
	}
	task.DeletePolicy = "propagate"
	if err := db.UpdateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	check("new.txt", "pending")
	if err := db.ReplaceLocalTree(ctx, "task", 1, []store.TreeLocalRow{{RelPath: "new.txt", EntryType: "file", Size: 4}}); err != nil {
		t.Fatal(err)
	}
	check("new.txt", "pending")
	task.DeletePolicy = "ignore_delete"
	if err := db.UpdateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	check("new.txt", "missing")
	if err := db.ReplaceRemoteTree(ctx, "task", 1, []store.TreeRemoteRow{{RelPath: "new.txt", EntryType: "file", Size: 4}}); err != nil {
		t.Fatal(err)
	}
	check("new.txt", "synced")
	if err := db.ReplaceLocalTree(ctx, "task", 2, nil); err != nil {
		t.Fatal(err)
	}
	check("new.txt", "missing")
}

func TestOptimizationBPlanCSVFormulaCells(t *testing.T) {
	for _, text := range []string{"=1+1", " +2", "\tplain", "\rplain", "\nplain", "\ufeff@x", " -2"} {
		if got := safePlanCSV(text); got != "'"+text {
			t.Fatalf("unsafe cell %q -> %q", text, got)
		}
	}
	for _, text := range []string{" file.txt ", "folder/file, \"quoted\".txt", "目录/文件", ""} {
		if got := safePlanCSV(text); got != text || strings.HasPrefix(got, "'") {
			t.Fatalf("modified safe cell %q -> %q", text, got)
		}
	}
}
