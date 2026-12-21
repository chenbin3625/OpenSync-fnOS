package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
	"github.com/oklog/ulid/v2"
)

func TestTrashBrowseRestoreAndAuthorization(t *testing.T) {
	srv, _, db, cipher, allowed := newPhase3TestHarness(t)
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", allowed)
	ctx := context.Background()
	handler := srv.Handler()
	local := filepath.Join(allowed, "source")
	target := filepath.Join(allowed, "recovered")
	stamp := time.Now().UTC().Format(fnos.TrashStampLayout)
	trash := filepath.Join(local, engine.TrashDir)
	run := ulid.Make().String()
	archive := filepath.Join(trash, stamp, run)
	for _, name := range []string{archive, target} {
		if err := os.MkdirAll(name, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CreateRemote(ctx, cipher, store.Remote{ID: "trash-remote", Name: "Mock", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateTask(ctx, store.SyncTask{ID: "mirror", RemoteID: "trash-remote", LocalPath: local, Mode: "mirror_download", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(archive, "escape")); err != nil {
		t.Fatal(err)
	}
	storedName := "photo.jpg." + ulid.Make().String()
	if err := os.WriteFile(filepath.Join(archive, storedName), []byte("trash"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(archive, "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel := filepath.ToSlash(filepath.Join(stamp, run, storedName))
	if err := db.InsertTransferLog(ctx, store.TransferLog{TaskID: "mirror", ActionType: "trash_local", Status: "ok", RelPath: "album/photo.jpg", TargetPath: engine.TrashDir + "/" + rel}); err != nil {
		t.Fatal(err)
	}
	request := func(method, url string, payload any, want int) []byte {
		t.Helper()
		var body []byte
		if payload != nil {
			var err error
			body, err = json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(method, url, bytes.NewReader(body)))
		if recorder.Code != want {
			t.Fatalf("%s %s: got %d, want %d, %s", method, url, recorder.Code, want, recorder.Body)
		}
		return recorder.Body.Bytes()
	}
	const url = "/api/v1/tasks/mirror/trash"
	var page struct {
		Data struct{ Items []trashItem }
	}
	if err := json.Unmarshal(request(http.MethodGet, url, nil, http.StatusOK), &page); err != nil || len(page.Data.Items) != 2 {
		t.Fatalf("browse archive: %+v %v", page, err)
	}
	if page.Data.Items[0].OriginalPath != "" || page.Data.Items[1].OriginalPath != "album/photo.jpg" || page.Data.Items[1].Size != 5 || page.Data.Items[1].ExpiresAt <= page.Data.Items[1].DeletedAt {
		t.Fatalf("archive evidence: %+v", page.Data.Items)
	}
	file := page.Data.Items[1]
	if err := json.Unmarshal(request(http.MethodGet, url+"?q=album", nil, http.StatusOK), &page); err != nil || len(page.Data.Items) != 1 {
		t.Fatalf("search by recorded original: %+v %v", page, err)
	}
	payload := map[string]any{"items": []trashRestoreItem{{file.Path, file.Version}}, "confirm_mirror": true}
	request(http.MethodPost, url+"/restore", payload, http.StatusConflict)
	payload["destination"] = outside
	request(http.MethodPost, url+"/restore", payload, http.StatusForbidden)
	other := filepath.Join(allowed, "recover")
	nested := filepath.Join(other, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateTask(ctx, store.SyncTask{ID: "other", RemoteID: "trash-remote", LocalPath: other, RemotePath: "/other", Mode: "mirror_download", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{other, nested} {
		payload["destination"] = dir
		output := request(http.MethodPost, url+"/restore", payload, http.StatusConflict)
		if !bytes.Contains(output, []byte("TRASH_OTHER_MIRROR")) {
			t.Fatalf("expected another mirror to block restore: %s", output)
		}
		if data, err := os.ReadFile(filepath.Join(archive, storedName)); err != nil || string(data) != "trash" {
			t.Fatalf("blocked restore changed trash item: %q %v", data, err)
		}
	}
	payload["destination"] = target
	payload["items"] = []trashRestoreItem{{stamp + "/../escape", file.Version}}
	request(http.MethodPost, url+"/restore", payload, http.StatusBadRequest)
	payload["items"] = []trashRestoreItem{{stamp + "/" + run + "/escape/keep.txt", file.Version}}
	if output := request(http.MethodPost, url+"/restore", payload, http.StatusOK); !bytes.Contains(output, []byte("符号链接")) {
		t.Fatalf("source escaped via symlink: %s", output)
	}
	payload["items"] = []trashRestoreItem{{file.Path, file.Version}}
	destination := filepath.Join(target, "photo.jpg")
	if err := os.WriteFile(destination, []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output := request(http.MethodPost, url+"/restore", payload, http.StatusOK); !bytes.Contains(output, []byte("同名")) {
		t.Fatalf("same name not rejected: %s", output)
	}
	if data, err := os.ReadFile(destination); err != nil || string(data) != "existing" {
		t.Fatalf("overwrote destination: %q %v", data, err)
	}
	if err := os.Remove(destination); err != nil {
		t.Fatal(err)
	}
	request(http.MethodPost, url+"/restore", payload, http.StatusOK)
	if data, err := os.ReadFile(destination); err != nil || string(data) != "trash" {
		t.Fatalf("explicit recovery failed: %q %v", data, err)
	}
	if output := request(http.MethodPost, url+"/restore", payload, http.StatusOK); !bytes.Contains(output, []byte("文件已恢复或已被清理")) {
		t.Fatalf("restored item was still mutable: %s", output)
	}
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", target)
	request(http.MethodGet, url, nil, http.StatusForbidden)
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", allowed)
	request(http.MethodGet, url, nil, http.StatusOK)

	oldDir := filepath.Join(trash, "20200101-120000")
	if err := os.Mkdir(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "old-photo"), []byte("archived"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(request(http.MethodGet, url+"?q=old-photo", nil, http.StatusOK), &page); err != nil || len(page.Data.Items) != 1 {
		t.Fatalf("read old trash item: %+v %v", page, err)
	}
	old := page.Data.Items[0]
	payload["items"] = []trashRestoreItem{{old.Path, old.Version}}
	cleanup := make(chan error, 1)
	go func() {
		_, _, _, err := srv.RunMaintenanceCleanup(ctx)
		cleanup <- err
	}()
	output := request(http.MethodPost, url+"/restore", payload, http.StatusOK)
	if err := <-cleanup; err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(target, "old-photo"))
	if err == nil && string(data) != "archived" || err != nil && (!os.IsNotExist(err) || !bytes.Contains(output, []byte("已被清理"))) {
		t.Fatalf("cleanup and restore left inconsistent results: %s %q %v", output, data, err)
	}
}

func TestTrashCrossVolumeAndCancelledRestore(t *testing.T) {
	source := t.TempDir()
	stamp := time.Now().UTC().Format(fnos.TrashStampLayout)
	name := stamp + "/original"
	if err := os.Mkdir(filepath.Join(source, stamp), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, name), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	info, err := root.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	item := trashRestoreItem{name, trashVersion(info)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := restoreTrashFile(ctx, root, root, item, "cancelled"); err == nil {
		t.Fatal("cancelled restore moved a file")
	}
	other, err := os.MkdirTemp("/dev/shm", "opensync-c-test-")
	if err != nil {
		t.Skipf("second volume unavailable: %v", err)
	}
	defer os.RemoveAll(other)
	destination, err := os.OpenRoot(other)
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	if err := restoreTrashFile(context.Background(), root, destination, item, "recover"); err == nil || !strings.Contains(err.Error(), "另一个卷") {
		t.Fatalf("cross-volume restore: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(source, name)); err != nil || string(data) != "original" {
		t.Fatalf("cross-volume rejection removed source: %q %v", data, err)
	}
}

func TestAuditReadSummaryPersistsInSQLite(t *testing.T) {
	_, _, db, cipher, allowed := newPhase3TestHarness(t)
	ctx := context.Background()
	if err := db.CreateRemote(ctx, cipher, store.Remote{ID: "audit-remote", Name: "Audit Mock", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateTask(ctx, store.SyncTask{ID: "audit-task", RemoteID: "audit-remote", LocalPath: allowed, Mode: "download_only"}); err != nil {
		t.Fatal(err)
	}
	run := store.AuditRun{ID: "audit-budget", TaskID: "audit-task", AuditMode: engine.AuditModeHashlessSample, ReadBudgetBytes: 2048}
	if err := db.CreateAuditRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	run.ReadBytes, run.BudgetSkippedFiles, run.Incomplete = 123, 2, true
	if err := db.UpdateAuditReadProgress(ctx, run); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetAuditRun(ctx, run.ID)
	if err != nil || got.ReadBudgetBytes != 2048 || got.ReadBytes != 123 || got.BudgetSkippedFiles != 2 || !got.Incomplete {
		t.Fatalf("read persisted progress: %+v %v", got, err)
	}
	run.Status = engine.RunStatusPartial
	if err := db.FinalizeAuditRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	got, ok, err := db.LatestAuditRunByMode(ctx, run.TaskID, run.AuditMode)
	if err != nil || !ok || got.Status != engine.RunStatusPartial || got.ReadBytes != 123 || !got.Incomplete {
		t.Fatalf("read finalized audit: %+v %v", got, err)
	}
}

type cNotificationTransport func(*http.Request) (*http.Response, error)

func (transport cNotificationTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestTransferSpaceTriggersLocalNotification(t *testing.T) {
	srv, _, db, cipher, allowed := newPhase3TestHarness(t)
	ctx := context.Background()
	if err := db.CreateRemote(ctx, cipher, store.Remote{ID: "notice-remote", Name: "Notice Mock", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	const taskID = "notice-task"
	if err := db.CreateTask(ctx, store.SyncTask{ID: taskID, RemoteID: "notice-remote", LocalPath: allowed, Mode: "download_only", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveNotificationGlobalSettings(ctx, store.NotificationGlobalSettings{
		SchemaVersion: 2,
		Enabled:       true,
		Events:        map[string]bool{"capacity": true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateNotificationChannel(ctx, cipher, store.NotificationChannelRecord{
		ID:      "webhook",
		Name:    "Webhook",
		Type:    "webhook",
		Enabled: true,
		Config:  map[string]string{"method": "POST"},
		Secrets: map[string]string{"url": "http://127.0.0.1/mock-webhook"},
	}); err != nil {
		t.Fatal(err)
	}
	var webhookCalls int
	srv.notificationHTTP = &http.Client{Transport: cNotificationTransport(func(request *http.Request) (*http.Response, error) {
		webhookCalls++
		defer request.Body.Close()
		body, err := io.ReadAll(request.Body)
		if err != nil || !bytes.Contains(body, []byte("存储空间不足")) || bytes.Contains(body, []byte(allowed)) {
			t.Fatalf("capacity alert was not delivered with a redacted message: %s %v", body, err)
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})}
	if err := db.UpdateTaskStatus(ctx, taskID, engine.StatusError, engine.CapacityErrorCode+": "+allowed); err != nil {
		t.Fatal(err)
	}
	if err := srv.refreshPersistentAlerts(ctx); err != nil {
		t.Fatal(err)
	}
	if err := srv.flushNotificationDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
	if webhookCalls != 1 {
		t.Fatalf("capacity webhook received %d calls", webhookCalls)
	}
}
