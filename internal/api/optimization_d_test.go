package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

type notificationMockTransport func(*http.Request) (*http.Response, error)

func (mock notificationMockTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return mock(r)
}

func TestNotificationSMTPPasswordBoundToAccount(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())
	channel := notificationChannel{Enabled: true, Address: "smtp.example.org:465", Username: "sender", Credential: "test-password", Sender: "sender@example.org", Recipient: "recipient@example.org"}
	save := func(channel notificationChannel, want int) {
		t.Helper()
		settings := notificationSettings{Channels: map[string]notificationChannel{"smtp": channel}}
		r := instance.do(t, http.MethodPut, "/api/v1/system/notification-settings", settings)
		if r.Code != want || strings.Contains(r.Body.String(), "test-password") {
			t.Fatalf("SMTP settings: %d %s", r.Code, r.Body)
		}
	}
	save(channel, http.StatusOK)
	channel.Credential = ""
	channel.Recipient = "second@example.org"
	save(channel, http.StatusOK)
	channel.Username = "another"
	save(channel, http.StatusBadRequest)
	channel.Username = "sender"
	channel.Address = "mail.example.org:587"
	save(channel, http.StatusBadRequest)
	channel.Credential = "new-test-password"
	save(channel, http.StatusOK)
}

func TestPendingCenterImportantNotifications(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())
	db := instance.srv.store
	ctx := t.Context()
	save := func(event store.NotificationEvent) {
		t.Helper()
		if err := db.SaveNotificationEvent(ctx, event, nil); err != nil {
			t.Fatal(err)
		}
	}
	check := func(path string, want int, id string) {
		t.Helper()
		rec := instance.do(t, http.MethodGet, "/api/v1/"+path, nil)
		var response struct {
			Data struct {
				Items []pendingItem `json:"items"`
				Count int           `json:"count"`
			} `json:"data"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil ||
			len(response.Data.Items) != want || strings.HasPrefix(path, "system/pending") && response.Data.Count != want ||
			id != "" && response.Data.Items[0].ID != id {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	for _, kind := range []string{"stale_sync", "watch_degraded", "test", "daily_summary", "unknown"} {
		save(newAlert(kind, "other", kind, ""))
	}
	for _, kind := range []string{"credential_expired", "credential_expiring", "remote_error", "circuit_open", "capacity", "task_error", "backup_failed"} {
		save(newAlert(kind, kind, kind, ""))
	}
	first := newAlert("conflicts", "task1", "冲突", "")
	first.RemoteID, first.TaskID = "remote1", "task1"
	save(first)
	save(first)
	second := newAlert("conflicts", "task2", "冲突", "")
	second.RemoteID, second.TaskID = "remote2", "task2"
	save(second)
	if err := db.MarkNotificationEventsRead(ctx, []string{first.ID}); err != nil {
		t.Fatal(err)
	}
	check("system/pending", 9, "")
	check("system/pending?remote_id=remote1", 1, first.ID)
	check("system/pending?task_id=task2", 1, second.ID)
	check("notifications?view=center-history", 0, "")
	first.Status = "resolved"
	save(first)
	routine := newAlert("watch_degraded", "other", "", "")
	routine.Status = "resolved"
	save(routine)
	check("system/pending", 8, "")
	check("system/pending?remote_id=remote1", 0, "")
	check("notifications?view=center-history", 1, first.ID)
	check("notifications?status=all", 14, "")
}

func TestOptimizationDNotificationRetryRecoveryAndHealth(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())
	s := instance.srv
	ctx := t.Context()
	const credential = "notification-credential-private"
	settings := notificationSettings{Enabled: true, Events: map[string]bool{"capacity": true, "daily_summary": true},
		Channels: map[string]notificationChannel{"webhook": {Enabled: true, Credential: "http://127.0.0.1/notify?token=" + credential}}}
	rec := instance.do(t, http.MethodPut, "/api/v1/system/notification-settings", settings)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), credential) {
		t.Fatalf("settings response: %d %s", rec.Code, rec.Body)
	}
	raw, err := s.store.GetNotificationSettings(ctx)
	if err != nil || strings.Contains(raw, credential) {
		t.Fatalf("stored settings were not encrypted: %v", err)
	}
	settings.Channels["webhook"] = notificationChannel{Enabled: true}
	if r := instance.do(t, http.MethodPut, "/api/v1/system/notification-settings", settings); r.Code != http.StatusOK {
		t.Fatal(r.Body)
	}
	remote := store.Remote{ID: "remote", Name: "private connection", Driver: "webdav", Config: map[string]string{"pass": "cloud-password-private"}}
	if err := s.store.CreateRemote(ctx, s.cipher, remote); err != nil {
		t.Fatal(err)
	}
	task := store.SyncTask{ID: "task", RemoteID: remote.ID, LocalPath: instance.share, RemotePath: "/private-remote", Mode: "upload_only", Enabled: true, Status: "error"}
	if err := s.store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, run := range []store.SyncRun{
		{ID: "success", TaskID: task.ID, Status: "success", FinishedAt: now - 60},
		{ID: "failed", TaskID: task.ID, Status: "failed", FinishedAt: now, ErrorSummary: "SPACE_INSUFFICIENT /secret/file"},
	} {
		if err := s.store.CreateSyncRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := s.refreshPersistentAlerts(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var pending struct {
		Data struct {
			Items []pendingItem `json:"items"`
		} `json:"data"`
	}
	rec = instance.do(t, http.MethodGet, "/api/v1/system/pending?task_id=task", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &pending); err != nil || len(pending.Data.Items) != 1 || pending.Data.Items[0].Kind != "capacity" {
		t.Fatalf("pending response: %d %s", rec.Code, rec.Body)
	}
	rec = instance.do(t, http.MethodPost, "/api/v1/notifications/read", map[string]any{"ids": []string{pending.Data.Items[0].ID}})
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	if err := s.refreshPersistentAlerts(ctx); err != nil {
		t.Fatal(err)
	}
	events, err := s.store.ListNotificationEvents(ctx, false, 100)
	if err != nil || len(events) != 2 {
		t.Fatalf("events = %#v, %v", events, err)
	}
	for _, event := range events {
		if event.EventType == "capacity" && (event.ReadAt == 0 || event.Status != "open") {
			t.Fatalf("read changed the issue state: %+v", event)
		}
	}
	var deliveries []string
	s.notificationHTTP = &http.Client{Transport: notificationMockTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "127.0.0.1" || r.URL.Query().Get("token") != credential {
			t.Errorf("incorrect mock destination")
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		for _, value := range []string{credential, remote.Name, task.RemotePath, "/secret/file", remote.Config["pass"]} {
			if bytes.Contains(data, []byte(value)) {
				t.Errorf("private value in notification: %s", data)
			}
		}
		id := r.Header.Get("Idempotency-Key")
		deliveries = append(deliveries, id)
		if len(deliveries) == 1 {
			return nil, errors.New("simulated disconnect")
		}
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})}
	if err := s.flushNotificationDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
	jobs, err := s.store.DueNotificationDeliveries(ctx, now+120)
	if err != nil || len(jobs) != 1 || jobs[0].Attempts != 1 {
		t.Fatalf("retry queue = %+v, %v", jobs, err)
	}
	// Open a second store handle with the same master key to verify persistence.
	reopened, err := store.Open(ctx, filepath.Join(s.store.DataDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	retryServer := NewServer(true, "/app/opensync", reopened, s.cipher, s.fnosMgr)
	defer retryServer.Close()
	retryServer.notificationHTTP = s.notificationHTTP
	if err := reopened.FinishNotificationDelivery(ctx, jobs[0], now, "模拟断线"); err != nil {
		t.Fatal(err)
	}
	if err := retryServer.flushNotificationDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 3 || deliveries[0] != deliveries[2] {
		t.Fatalf("unexpected deliveries %v", deliveries)
	}
	rec = instance.do(t, http.MethodGet, "/api/v1/system/health", nil)
	var health struct {
		Data healthReport `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil || len(health.Data.Tasks) != 1 || health.Data.Tasks[0].LastSuccessAt != now-60 || health.Data.Tasks[0].ConsecutiveFailures != 1 {
		t.Fatalf("health: %d %s", rec.Code, rec.Body)
	}
	if _, err := s.store.ClearSyncRuns(ctx, task.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.refreshPersistentAlerts(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.flushNotificationDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 4 || !strings.HasSuffix(deliveries[3], "-resolved") {
		t.Fatalf("recovery deliveries: %v", deliveries)
	}
	metrics, err := s.store.ReadHealthMetrics(ctx)
	if err != nil || metrics[task.ID].LastSuccessAt != now-60 {
		t.Fatalf("success after history cleanup: %+v %v", metrics, err)
	}
}

func TestOptimizationDRecoveryWaitsForOriginalDelivery(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())
	db, ctx := instance.srv.store, t.Context()
	alert := newAlert("capacity", "task", "空间不足", "请检查存储")
	now := time.Now().Unix()
	if err := db.SaveNotificationEvent(ctx, alert, []string{"webhook"}); err != nil {
		t.Fatal(err)
	}
	jobs, err := db.DueNotificationDeliveries(ctx, now+10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("initial queue: %+v %v", jobs, err)
	}
	if err := db.FinishNotificationDelivery(ctx, jobs[0], now+60, "模拟离线"); err != nil {
		t.Fatal(err)
	}
	alert.Status = "resolved"
	if err := db.SaveNotificationEvent(ctx, alert, []string{"webhook"}); err != nil {
		t.Fatal(err)
	}
	if pending, err := db.DueNotificationDeliveries(ctx, now+90); err != nil || len(pending) != 1 || pending[0].Phase != "open" {
		t.Fatalf("recovery can overtake pending alert: %+v %v", pending, err)
	}
	if err := db.FinishNotificationDelivery(ctx, jobs[0], 0, ""); err != nil {
		t.Fatal(err)
	}
	if pending, err := db.DueNotificationDeliveries(ctx, now+90); err != nil || len(pending) != 1 || pending[0].Phase != "resolved" {
		t.Fatalf("missing recovery after delivery: %+v %v", pending, err)
	}
}

func TestHealthExcludesFileRetriesAndTracksFailedRuns(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())
	s, ctx := instance.srv, t.Context()
	if err := s.store.CreateRemote(ctx, s.cipher, store.Remote{ID: "r", Name: "r", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	task := store.SyncTask{ID: "task", RemoteID: "r", LocalPath: instance.share, RemotePath: "/sync", Mode: "upload_only", Enabled: true, CreatedAt: now.Add(-10 * 24 * time.Hour).Unix()}
	if err := s.store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	task.LastSyncAt = now.Unix()
	if syncOverdue(task, store.TaskHealthMetrics{}, now) {
		t.Fatal("a task with pruned history has no reliable failure span")
	}
	for _, run := range []store.SyncRun{
		{ID: "failed", TaskID: task.ID, Status: "failed", FinishedAt: now.Add(-8 * 24 * time.Hour).Unix()},
		{ID: "partial", TaskID: task.ID, Status: "partial", FinishedAt: now.Unix() - 10},
		{ID: "retry", TaskID: task.ID, TriggerType: "file_retry", Status: "success", FinishedAt: now.Unix()},
		{ID: "retry2", TaskID: task.ID, TriggerType: "file_retry", Status: "running"},
	} {
		if err := s.store.CreateSyncRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.UpdateSyncRun(ctx, store.SyncRun{ID: "retry2", TaskID: task.ID, Status: "success", FinishedAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	m, err := s.store.ReadHealthMetrics(ctx)
	if err != nil || m[task.ID].Failures != 2 || m[task.ID].LastSuccessAt != 0 || !syncOverdue(task, m[task.ID], now) {
		t.Fatalf("unexpected task health: %+v, %v", m, err)
	}
	if _, _, err := s.store.CleanupOldRecords(ctx, 1, 100); err != nil {
		t.Fatal(err)
	}
	m, err = s.store.ReadHealthMetrics(ctx)
	if err != nil || !syncOverdue(task, m[task.ID], now) {
		t.Fatalf("retention reset the unsuccessful interval: %+v, %v", m, err)
	}
	if _, err := s.store.ClearSyncRuns(ctx, task.ID, ""); err != nil {
		t.Fatal(err)
	}
	m, err = s.store.ReadHealthMetrics(ctx)
	if err != nil || !syncOverdue(task, m[task.ID], now) {
		t.Fatalf("clearing history reset the unsuccessful interval: %+v, %v", m, err)
	}
}

func TestOptimizationDScheduleDoesNotResolveStaleAlert(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())
	s, ctx := instance.srv, t.Context()
	grid := make([][]bool, 7)
	for i := range grid {
		grid[i] = make([]bool, 24)
	}
	remote := store.Remote{ID: "remote", Name: "remote", Driver: "webdav", ScheduleEnabled: true, ScheduleGrid: grid}
	if err := s.store.CreateRemote(ctx, s.cipher, remote); err != nil {
		t.Fatal(err)
	}
	task := store.SyncTask{ID: "task", RemoteID: remote.ID, LocalPath: instance.share, RemotePath: "/sync", Mode: "upload_only", Enabled: true, CreatedAt: time.Now().Add(-8 * 24 * time.Hour).Unix()}
	if err := s.store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	check := func(wantOpen int) {
		t.Helper()
		if err := s.refreshPersistentAlerts(ctx); err != nil {
			t.Fatal(err)
		}
		events, err := s.store.ListNotificationEvents(ctx, true, -1)
		if err != nil || len(events) != wantOpen || wantOpen > 0 && events[0].EventType != "stale_sync" {
			t.Fatalf("want %d open alerts, got %+v, %v", wantOpen, events, err)
		}
	}
	check(0)
	alert := newAlert("stale_sync", task.ID, "长时间未成功同步", "请检查任务")
	alert.TaskID = task.ID
	if err := s.store.SaveNotificationEvent(ctx, alert, nil); err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := s.store.CreateSyncRun(ctx, store.SyncRun{ID: "success", TaskID: task.ID, Status: "success", FinishedAt: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	check(0)
}

func TestAutomaticBackupExcludesLaterTasks(t *testing.T) {
	share := t.TempDir()
	backup := filepath.Join(share, "backup")
	child := filepath.Join(backup, "child")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	instance := newBackupTestInstance(t, share)
	s := instance.srv
	ctx := t.Context()
	if err := s.store.CreateRemote(ctx, s.cipher, store.Remote{ID: "r", Name: "r", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	settings := map[string]any{"enabled": true, "path": backup, "passphrase": "independent-recovery-phrase"}
	if r := instance.do(t, http.MethodPut, "/api/v1/system/config/auto-backup", settings); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "ADMIN_PASSWORD_REQUIRED") {
		t.Fatalf("settings without confirmation: %d %s", r.Code, r.Body)
	}
	settings["admin_password"] = testBackupAdminPassword
	if r := instance.do(t, http.MethodPut, "/api/v1/system/config/auto-backup", settings); r.Code != http.StatusOK {
		t.Fatal(r.Body)
	}
	if r := instance.do(t, http.MethodPost, "/api/v1/system/config/auto-backup/run", map[string]string{}); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "ADMIN_PASSWORD_REQUIRED") {
		t.Fatalf("manual run without confirmation: %d %s", r.Code, r.Body)
	}
	for _, dir := range []string{backup, child, share} {
		task := store.SyncTask{ID: "task", RemoteID: "r", LocalPath: dir, RemotePath: "/docs", Mode: "mirror_download"}
		if r := instance.do(t, http.MethodPost, "/api/v1/tasks/precheck", task); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "AUTO_BACKUP_PATH_CONFLICT") {
			t.Fatalf("precheck %s: %d %s", dir, r.Code, r.Body)
		}
		if err := s.store.CreateTask(ctx, task); err == nil || !strings.Contains(err.Error(), "自动备份") {
			t.Fatalf("create %s: %v", dir, err)
		}
	}
	task := store.SyncTask{ID: "task", RemoteID: "r", LocalPath: backup + "-other", RemotePath: "/docs", Mode: "upload_only"}
	if err := s.store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	task.LocalPath = backup
	if err := s.store.UpdateTask(ctx, task); err == nil || !strings.Contains(err.Error(), "自动备份") {
		t.Fatalf("task moved into backup directory: %v", err)
	}
}

func TestOptimizationDAutomaticBackupRotationAndRestore(t *testing.T) {
	share := t.TempDir()
	backupDir := filepath.Join(share, "backup")
	syncDir := filepath.Join(share, "sync")
	for _, dir := range []string{backupDir, syncDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	instance := newBackupTestInstance(t, share)
	s := instance.srv
	ctx := t.Context()
	const recovery = "independent-recovery-phrase"
	remote := store.Remote{ID: "remote", Name: "本地模拟 WebDAV", Driver: "webdav", Config: map[string]string{"url": "http://127.0.0.1/webdav", "pass": "fake-cloud-password"}}
	if err := s.store.CreateRemote(ctx, s.cipher, remote); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateTask(ctx, store.SyncTask{ID: "task", RemoteID: remote.ID, LocalPath: syncDir, RemotePath: "/docs", Mode: "upload_only", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	settings := map[string]any{"enabled": true, "path": syncDir, "retain": 1, "interval_hours": 24, "passphrase": recovery, "admin_password": testBackupAdminPassword}
	if r := instance.do(t, http.MethodPut, "/api/v1/system/config/auto-backup", settings); r.Code != http.StatusBadRequest {
		t.Fatalf("sync path accepted: %d %s", r.Code, r.Body)
	}
	settings["path"] = backupDir
	if r := instance.do(t, http.MethodPut, "/api/v1/system/config/auto-backup", settings); r.Code != http.StatusOK {
		t.Fatal(r.Body)
	}
	stored, err := s.store.GetAutomaticBackupSettings(ctx)
	if err != nil || stored.PassphraseEnc == "" || strings.Contains(stored.PassphraseEnc, recovery) {
		t.Fatalf("encrypted passphrase not persisted: %v", err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, "opensync-auto-unrelated.osbak"), []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, ".opensync-auto-interrupted.osbak.tmp"), []byte("interrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := s.runAutomaticBackup(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.runAutomaticBackup(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired backup still exists: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(backupDir, "opensync-auto-unrelated.osbak")); err != nil || string(data) != "unrelated" {
		t.Fatalf("unrelated backup changed: %v", err)
	}
	sealed, err := os.ReadFile(second.Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.OpenBackup("wrong-password", sealed); !errors.Is(err, config.ErrBackupPassphrase) {
		t.Fatalf("wrong password error: %v", err)
	}
	plain, err := config.OpenBackup(recovery, sealed)
	if err != nil || bytes.Contains(plain, []byte(recovery)) || bytes.Contains(plain, []byte("passphrase_enc")) {
		t.Fatalf("backup exclusion failed: %v", err)
	}
	dst := newBackupTestInstance(t, share)
	if r := instance.do(t, http.MethodPost, "/api/v1/system/config/import/preview", map[string]any{
		"backup": string(sealed), "passphrase": recovery, "local_path_overrides": map[string]string{"task": backupDir},
	}); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "自动备份目录") || !strings.Contains(r.Body.String(), `"status":"conflict"`) {
		t.Fatalf("backup path conflict missing from preview: %d %s", r.Code, r.Body)
	}
	if r := dst.do(t, http.MethodPost, "/api/v1/system/config/import/preview", map[string]any{"backup": string(sealed), "passphrase": recovery}); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"status":"ready"`) {
		t.Fatalf("cross-instance preview: %d %s", r.Code, r.Body)
	}
	if r := dst.do(t, http.MethodPost, "/api/v1/system/config/import", map[string]any{"backup": string(sealed), "passphrase": recovery, "import_settings": true}); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"settings_imported":true`) {
		t.Fatalf("cross-instance import: %d %s", r.Code, r.Body)
	}
	get := func() automaticBackupResponse {
		r := instance.do(t, http.MethodGet, "/api/v1/system/config/auto-backup", nil)
		var decoded struct {
			Data automaticBackupResponse `json:"data"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &decoded); err != nil || r.Code != http.StatusOK || strings.Contains(r.Body.String(), recovery) {
			t.Fatalf("backup status: %d %s", r.Code, r.Body)
		}
		return decoded.Data
	}
	status := get()
	if status.ChangedSinceBackup == nil || *status.ChangedSinceBackup {
		t.Fatalf("unchanged config was reported as changed: %+v", status)
	}
	settingsChange := config.DefaultAppSettings()
	settingsChange.LogRetentionDays = 43
	if err := s.store.SaveSettings(ctx, settingsChange); err != nil {
		t.Fatal(err)
	}
	status = get()
	if status.ChangedSinceBackup == nil || !*status.ChangedSinceBackup {
		t.Fatalf("configuration change not detected: %+v", status)
	}
	if err := os.Rename(backupDir, backupDir+"-removed"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.runAutomaticBackup(ctx, false); err == nil || get().LastError == "" {
		t.Fatalf("lost directory did not record failure: %v", err)
	}
}

func TestOptimizationDDiagnosticSharing(t *testing.T) {
	share := filepath.Join(t.TempDir(), "private-local-folder")
	if err := os.Mkdir(share, 0o700); err != nil {
		t.Fatal(err)
	}
	instance := newBackupTestInstance(t, share)
	s := instance.srv
	ctx := t.Context()
	remote := store.Remote{ID: "remote", Name: "private-connection-name", Driver: "webdav", Config: map[string]string{"pass": "opaque-secret-phrase", "url": "http://127.0.0.1/private-url"}}
	if err := s.store.CreateRemote(ctx, s.cipher, remote); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateTask(ctx, store.SyncTask{ID: "task", RemoteID: remote.ID, LocalPath: share, RemotePath: "/private-remote-root", Mode: "upload_only"}); err != nil {
		t.Fatal(err)
	}
	fixturePath := "private nested/private-document.txt"
	if err := s.store.InsertConflict(ctx, store.ConflictRecord{ID: "conflict", TaskID: "task", RelPath: fixturePath, Status: "open", LocalMetaJSON: `{"inner":{"value":"opaque-secret-phrase"}}`}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.InsertTransferLog(ctx, store.TransferLog{TaskID: "task", RelPath: fixturePath, Status: "failed", ErrorMsg: "opaque-secret-phrase " + fixturePath}); err != nil {
		t.Fatal(err)
	}
	rec := instance.do(t, http.MethodGet, "/api/v1/system/diagnostics", nil)
	z, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("diagnostic ZIP: %d %v", rec.Code, err)
	}
	aliases := map[string]string{}
	for _, entry := range z.File {
		f, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"private-local-folder", remote.Name, "private-url", "private-remote-root", "private-document.txt", "opaque-secret-phrase"} {
			if bytes.Contains(data, []byte(forbidden)) {
				t.Fatalf("%s leaks %s", entry.Name, forbidden)
			}
		}
		if strings.HasSuffix(entry.Name, ".json") && !json.Valid(data) {
			t.Fatalf("bad JSON in %s", entry.Name)
		}
		if entry.Name == "open_conflicts.json" || entry.Name == "recent_errors.json" {
			var rows []struct {
				Path string `json:"rel_path"`
			}
			if err := json.Unmarshal(data, &rows); err != nil || len(rows) != 1 {
				t.Fatalf("%s: %s", entry.Name, data)
			}
			aliases[entry.Name] = rows[0].Path
		}
	}
	if aliases["open_conflicts.json"] == "" || aliases["open_conflicts.json"] != aliases["recent_errors.json"] {
		t.Fatalf("inconsistent path aliases: %v", aliases)
	}
}

func TestOptimizationDCredentialExpiryAndSchedule(t *testing.T) {
	now := time.Now()
	remote := store.Remote{ID: "r", Driver: "onedrive", Config: map[string]string{"token": `{"expiry":"` + now.Add(24*time.Hour).Format(time.RFC3339) + `","refresh_token":"fake"}`}}
	if item := getCredentialExpiry(remote, now); item.Status != "expiring" || !item.AutoRefresh {
		t.Fatalf("expiry: %+v", item)
	}
	remote.Config["token"] = `{"expiry":"` + now.Add(24*30*time.Hour).Format(time.RFC3339) + `","refresh_token":"fake"}`
	if item := getCredentialExpiry(remote, now); item.Status != "valid" {
		t.Fatalf("refreshed expiry: %+v", item)
	}
	remote.Driver = "quark"
	remote.Config["expires_at"] = now.Add(time.Hour).Format(time.RFC3339)
	if item := getCredentialExpiry(remote, now); item.Status != "unknown" || item.ExpiresAt != 0 {
		t.Fatalf("inferred cookie expiry: %+v", item)
	}
	task := store.SyncTask{Enabled: true, CreatedAt: now.Add(-8 * 24 * time.Hour).Unix()}
	grid := make([][]bool, 7)
	for i := range grid {
		grid[i] = make([]bool, 24)
	}
	if longWithoutSuccess(task, store.Remote{ScheduleEnabled: true, ScheduleGrid: grid}, store.TaskHealthMetrics{}, now) {
		t.Fatal("schedule caused false stale alert")
	}
	task.Enabled = false
	if longWithoutSuccess(task, store.Remote{}, store.TaskHealthMetrics{}, now) {
		t.Fatal("paused task caused false stale alert")
	}
}

func TestOptimizationDAutoRefreshSkipsCredentialExpiringAlert(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())
	s := instance.srv
	ctx := t.Context()
	now := time.Now()

	remotes := []store.Remote{
		{
			ID:     "gdrive-auto",
			Name:   "Google Drive",
			Driver: "gdrive",
			Status: "connected",
			Config: map[string]string{
				"token": `{"expiry":"` + now.Add(time.Hour).Format(time.RFC3339) + `","refresh_token":"rt"}`,
			},
		},
		{
			ID:     "gdrive-manual",
			Name:   "Google Drive Manual",
			Driver: "gdrive",
			Status: "connected",
			Config: map[string]string{
				"token": `{"expiry":"` + now.Add(time.Hour).Format(time.RFC3339) + `"}`,
			},
		},
		{
			ID:     "gdrive-auth-expired",
			Name:   "Google Drive Expired",
			Driver: "gdrive",
			Status: "auth_expired",
			Config: map[string]string{
				"token": `{"expiry":"` + now.Add(time.Hour).Format(time.RFC3339) + `","refresh_token":"rt"}`,
			},
		},
		{
			ID:     "gdrive-error",
			Name:   "Google Drive Error",
			Driver: "gdrive",
			Status: "error",
			Config: map[string]string{
				"token": `{"expiry":"` + now.Add(time.Hour).Format(time.RFC3339) + `","refresh_token":"rt"}`,
			},
		},
	}
	for _, remote := range remotes {
		if err := s.store.CreateRemote(ctx, s.cipher, remote); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.refreshPersistentAlerts(ctx); err != nil {
		t.Fatal(err)
	}

	events, err := s.store.ListNotificationEvents(ctx, true, 100)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]string, len(events))
	for _, ev := range events {
		got[ev.RemoteID] = ev.EventType
	}
	if evType, exists := got["gdrive-auto"]; exists {
		t.Fatalf("expected no alert for auto-refresh remote, got %q", evType)
	}
	if got["gdrive-manual"] != "credential_expiring" {
		t.Fatalf("expected credential_expiring for manual remote, got %q", got["gdrive-manual"])
	}
	if got["gdrive-auth-expired"] != "credential_expired" {
		t.Fatalf("expected credential_expired for auth_expired remote, got %q", got["gdrive-auth-expired"])
	}
	if got["gdrive-error"] != "remote_error" {
		t.Fatalf("expected remote_error for error remote with auto-refresh, got %q", got["gdrive-error"])
	}
}
