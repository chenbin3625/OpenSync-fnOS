package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestMirrorTaskAPIAndBackup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	share := t.TempDir()
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", share)
	instance := newBackupTestInstance(t, share)
	st := instance.srv.store
	dav := newMiniWebDAV()
	davServer := httptest.NewServer(dav)
	defer davServer.Close()

	factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, nil)
	adapter := NewStoreEngineAdapter(st, instance.srv.cipher, factory)
	scheduler := engine.NewScheduler(adapter, adapter, instance.srv.WSHub(), engine.WithTickInterval(time.Hour))
	instance.srv.SetRuntime(factory, scheduler)
	if err := scheduler.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer scheduler.Stop()
	if err := st.CreateRemote(ctx, instance.srv.cipher, store.Remote{
		ID: "remote-mirror", Name: "WebDAV", Driver: "webdav",
		Config: map[string]string{"url": davServer.URL, "vendor": "standard"},
	}); err != nil {
		t.Fatal(err)
	}
	writeLocalTestFile(t, share, "source.txt", []byte("source"))
	dav.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/sync/extra.txt", strings.NewReader("extra")))

	taskRequest := map[string]any{"remote_id": "remote-mirror", "local_path": share, "remote_path": "/sync", "mode": "upload_only"}
	rec := instance.do(t, http.MethodPost, "/api/v1/tasks", taskRequest)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	taskID := created.Data.ID
	endpoint := "/api/v1/tasks/" + taskID
	if run := triggerAndWaitSyncRun(t, ctx, instance.handler, scheduler, taskID); run.UploadedCnt != 1 || run.DeletedCnt != 0 {
		t.Fatalf("original upload: %+v", run)
	}

	rec = instance.do(t, http.MethodPut, endpoint, map[string]string{"mode": "mirror_upload", "delete_policy": "ignore_delete"})
	if rec.Code != http.StatusOK {
		t.Fatalf("switch to mirror upload: %d %s", rec.Code, rec.Body.String())
	}
	spec, err := adapter.GetTaskSpec(ctx, taskID)
	if err != nil || !spec.MirrorPending || spec.DeletePolicy != engine.DeletePropagate || spec.ConflictPolicy != engine.ConflictLocalWins {
		t.Fatalf("mirror upload spec = %+v, %v", spec, err)
	}
	rec = instance.do(t, http.MethodPost, endpoint+"/run", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start mirror run: %d %s", rec.Code, rec.Body.String())
	}
	if err := scheduler.WaitTaskIdle(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	rec = instance.do(t, http.MethodGet, "/api/v1/tasks", nil)
	var listed struct {
		Data []struct {
			Status  string                    `json:"status"`
			PlanID  string                    `json:"delete_plan_id"`
			Plan    *engine.MirrorPlanPreview `json:"mirror_plan"`
			Summary *engine.DeletePlanSummary `json:"plan_summary"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil || rec.Code != http.StatusOK || len(listed.Data) != 1 {
		t.Fatalf("list tasks: %d %s, %v", rec.Code, rec.Body.String(), err)
	}
	task := listed.Data[0]
	if task.Status != engine.StatusCircuitOpen || task.PlanID == "" || task.Plan == nil ||
		task.Plan.DeletedFiles != 1 || len(task.Plan.Deletions) != 0 || task.Summary == nil || task.Summary.DeleteFiles != 1 {
		t.Fatalf("mirror preview = %+v, %#v", task, task.Plan)
	}
	rec = instance.do(t, http.MethodGet, endpoint+"/plans/"+task.PlanID+"?operation=delete_remote", nil)
	var details struct {
		Data engine.DeletePlanDetails `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &details); err != nil || rec.Code != http.StatusOK || len(details.Data.Items) != 1 || details.Data.Items[0].Path != "extra.txt" {
		t.Fatalf("mirror plan details: %d %s, %v", rec.Code, rec.Body.String(), err)
	}
	// Hold the remote scan so the task list is read during the recheck.
	func() {
		dav.mu.Lock()
		defer dav.mu.Unlock()
		rec = instance.do(t, http.MethodPost, endpoint+"/circuit/approve", map[string]string{"plan_id": task.PlanID})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("approve mirror run: %d %s", rec.Code, rec.Body.String())
		}
		listed.Data = nil
		rec = instance.do(t, http.MethodGet, "/api/v1/tasks", nil)
		if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil || rec.Code != http.StatusOK || len(listed.Data) != 1 ||
			listed.Data[0].Status != engine.StatusRunning || listed.Data[0].PlanID != "" {
			t.Fatalf("rechecking mirror plan: %d %s, %v", rec.Code, rec.Body.String(), err)
		}
	}()
	if err := scheduler.WaitTaskIdle(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	dav.mu.RLock()
	_, extraExists := dav.files["/sync/extra.txt"]
	_, sourceExists := dav.files["/sync/source.txt"]
	dav.mu.RUnlock()
	if extraExists || !sourceExists {
		t.Fatalf("after mirror upload extra exists = %t, source exists = %t", extraExists, sourceExists)
	}
	spec, err = adapter.GetTaskSpec(ctx, taskID)
	if err != nil || spec.MirrorPending || spec.Status != engine.StatusIdle {
		t.Fatalf("completed mirror spec = %+v, %v", spec, err)
	}

	rec = instance.do(t, http.MethodPut, endpoint, map[string]string{"mode": "mirror_download", "delete_policy": "trash_local"})
	if rec.Code != http.StatusOK {
		t.Fatalf("switch to mirror download: %d %s", rec.Code, rec.Body.String())
	}
	taskRequest["mode"] = "mirror_download"
	rec = instance.do(t, http.MethodPost, "/api/v1/tasks/precheck", taskRequest)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"applicable":false`) {
		t.Fatalf("mirror download path precheck: %d %s", rec.Code, rec.Body.String())
	}
	rec = instance.do(t, http.MethodPost, "/api/v1/system/config/export", map[string]string{
		"passphrase": testBackupPassphrase, "admin_password": testBackupAdminPassword,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}
	restored := newBackupTestInstance(t, share)
	rec = restored.do(t, http.MethodPost, "/api/v1/system/config/import", map[string]string{
		"backup": rec.Body.String(), "passphrase": testBackupPassphrase,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("import: %d %s", rec.Code, rec.Body.String())
	}
	tasks, err := restored.srv.store.ListTasks(ctx)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("imported tasks count = %d, %v", len(tasks), err)
	}
	runtime, err := restored.srv.store.GetTaskRuntime(ctx, tasks[0].ID)
	if err != nil || runtime.Task.Mode != "mirror_download" || runtime.Task.DeletePolicy != "trash_local" ||
		runtime.Task.ConflictPolicy != "remote_wins" || !runtime.Task.MirrorPending || !runtime.Task.RestorePending ||
		runtime.Task.Status != engine.StatusPaused {
		t.Fatalf("restored mirror task = %+v, %v", runtime, err)
	}
	if content, err := os.ReadFile(filepath.Join(share, "source.txt")); err != nil || string(content) != "source" {
		t.Fatalf("local source = %q, %v", content, err)
	}
}
