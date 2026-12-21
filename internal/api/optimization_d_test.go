package api

import (
	"archive/zip"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/notify"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

type notificationMockTransport func(*http.Request) (*http.Response, error)

func (mock notificationMockTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return mock(r)
}

func decodeChannelData(t *testing.T, body []byte) notificationChannelResponse {
	t.Helper()
	var resp struct {
		Data notificationChannelResponse `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode channel response: %v (%s)", err, body)
	}
	return resp.Data
}

func TestNotificationSMTPPasswordBoundToAccount(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())

	// SMTP: address/username -> password
	smtpReq := notificationChannelUpsertRequest{
		Name:    "SMTP 主邮箱",
		Type:    "smtp",
		Enabled: true,
		Config: map[string]string{
			"address":   "smtp.example.org:465",
			"username":  "sender",
			"sender":    "sender@example.org",
			"recipient": "recipient@example.org",
		},
		Secrets: map[string]string{"password": "test-password"},
	}
	rec := instance.do(t, http.MethodPost, "/api/v1/system/notification-channels", smtpReq)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "test-password") {
		t.Fatalf("create SMTP channel: %d %s", rec.Code, rec.Body)
	}
	smtpID := decodeChannelData(t, rec.Body.Bytes()).ID
	updateSMTP := func(req notificationChannelUpsertRequest, want int, wantCode string) {
		t.Helper()
		r := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+smtpID, req)
		if r.Code != want || strings.Contains(r.Body.String(), "test-password") || (wantCode != "" && !strings.Contains(r.Body.String(), wantCode)) {
			t.Fatalf("update SMTP: %d %s", r.Code, r.Body)
		}
	}
	smtpReq.Secrets = nil
	smtpReq.Config["recipient"] = "second@example.org"
	updateSMTP(smtpReq, http.StatusOK, "")
	smtpReq.Config["username"] = "another"
	updateSMTP(smtpReq, http.StatusBadRequest, "NOTIFICATION_SECRET_REQUIRED")
	smtpReq.Config["username"] = "sender"
	smtpReq.Config["address"] = "mail.example.org:587"
	updateSMTP(smtpReq, http.StatusBadRequest, "NOTIFICATION_SECRET_REQUIRED")
	smtpReq.Secrets = map[string]string{"password": "new-test-password"}
	updateSMTP(smtpReq, http.StatusOK, "")

	// Telegram: api_base_url -> bot_token
	tgReq := notificationChannelUpsertRequest{
		Name:    "Telegram",
		Type:    "telegram",
		Enabled: true,
		Config:  map[string]string{"chat_id": "123456", "api_base_url": "https://api.telegram.org"},
		Secrets: map[string]string{"bot_token": "123456:SECRET_TG_TOKEN"},
	}
	rec = instance.do(t, http.MethodPost, "/api/v1/system/notification-channels", tgReq)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "SECRET_TG_TOKEN") {
		t.Fatalf("create Telegram: %d %s", rec.Code, rec.Body)
	}
	tgID := decodeChannelData(t, rec.Body.Bytes()).ID
	tgReq.Secrets = nil
	tgReq.Config["chat_id"] = "789012"
	if r := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+tgID, tgReq); r.Code != http.StatusOK {
		t.Fatalf("update Telegram chat_id: %d %s", r.Code, r.Body)
	}
	tgReq.Config["api_base_url"] = "https://tg-proxy.example.org"
	if r := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+tgID, tgReq); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "NOTIFICATION_SECRET_REQUIRED") {
		t.Fatalf("expected Telegram reentry error: %d %s", r.Code, r.Body)
	}
	tgReq.Secrets = map[string]string{"bot_token": "123456:NEW_TG_TOKEN"}
	if r := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+tgID, tgReq); r.Code != http.StatusOK {
		t.Fatalf("update Telegram with new token: %d %s", r.Code, r.Body)
	}

	// Bark: server_url -> device_key
	barkReq := notificationChannelUpsertRequest{
		Name:    "Bark",
		Type:    "bark",
		Enabled: true,
		Config:  map[string]string{"server_url": "https://api.day.app", "group": "OpenSync"},
		Secrets: map[string]string{"device_key": "bark_secret_key"},
	}
	rec = instance.do(t, http.MethodPost, "/api/v1/system/notification-channels", barkReq)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "bark_secret_key") {
		t.Fatalf("create Bark: %d %s", rec.Code, rec.Body)
	}
	barkID := decodeChannelData(t, rec.Body.Bytes()).ID
	barkReq.Secrets = nil
	barkReq.Config["group"] = "NAS"
	if r := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+barkID, barkReq); r.Code != http.StatusOK {
		t.Fatalf("update Bark group: %d %s", r.Code, r.Body)
	}
	barkReq.Config["server_url"] = "https://bark.example.org"
	if r := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+barkID, barkReq); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "NOTIFICATION_SECRET_REQUIRED") {
		t.Fatalf("expected Bark reentry error: %d %s", r.Code, r.Body)
	}
	barkReq.Secrets = map[string]string{"device_key": "bark_new_key"}
	if r := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+barkID, barkReq); r.Code != http.StatusOK {
		t.Fatalf("update Bark with new key: %d %s", r.Code, r.Body)
	}

	// Webhook: url -> signing_secret & auth_header
	whReq := notificationChannelUpsertRequest{
		Name:    "Webhook",
		Type:    "webhook",
		Enabled: true,
		Config:  map[string]string{"method": "POST"},
		Secrets: map[string]string{
			"url":            "https://hook1.example.org/notify",
			"signing_secret": "wh-signing-secret",
			"auth_header":    "Bearer wh-auth-token",
		},
	}
	rec = instance.do(t, http.MethodPost, "/api/v1/system/notification-channels", whReq)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "wh-signing-secret") || strings.Contains(rec.Body.String(), "wh-auth-token") {
		t.Fatalf("create Webhook: %d %s", rec.Code, rec.Body)
	}
	whID := decodeChannelData(t, rec.Body.Bytes()).ID
	whReq.Secrets = nil
	whReq.Config["method"] = "PUT"
	if r := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+whID, whReq); r.Code != http.StatusOK {
		t.Fatalf("update Webhook method: %d %s", r.Code, r.Body)
	}
	whReq.Secrets = map[string]string{"url": "https://hook2.example.org/notify"}
	if r := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+whID, whReq); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "NOTIFICATION_SECRET_REQUIRED") {
		t.Fatalf("expected Webhook reentry error: %d %s", r.Code, r.Body)
	}
	whReq.ClearSecrets = []string{"signing_secret", "auth_header"}
	r := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+whID, whReq)
	if r.Code != http.StatusOK {
		t.Fatalf("update Webhook with clear_secrets: %d %s", r.Code, r.Body)
	}
	updatedWH := decodeChannelData(t, r.Body.Bytes())
	if !updatedWH.SecretStatus["url"] || updatedWH.SecretStatus["signing_secret"] || updatedWH.SecretStatus["auth_header"] {
		t.Fatalf("unexpected Webhook secret_status: %+v", updatedWH.SecretStatus)
	}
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
	rec := instance.do(t, http.MethodPut, "/api/v1/system/notification-settings", notificationGlobalSettingsDTO{
		Enabled: true,
		Events:  map[string]bool{"capacity": true, "daily_summary": true},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("settings response: %d %s", rec.Code, rec.Body)
	}
	whReq := notificationChannelUpsertRequest{
		Name:    "Webhook",
		Type:    "webhook",
		Enabled: true,
		Config:  map[string]string{"method": "POST"},
		Secrets: map[string]string{"url": "http://127.0.0.1/notify?token=" + credential},
	}
	rec = instance.do(t, http.MethodPost, "/api/v1/system/notification-channels", whReq)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), credential) {
		t.Fatalf("channel response: %d %s", rec.Code, rec.Body)
	}
	whID := decodeChannelData(t, rec.Body.Bytes()).ID
	rawDB, err := os.ReadFile(filepath.Join(s.store.DataDir(), "state.db"))
	if err != nil || bytes.Contains(rawDB, []byte(credential)) {
		t.Fatalf("stored channel credential was not encrypted: %v", err)
	}
	whReq.Secrets = nil
	if r := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+whID, whReq); r.Code != http.StatusOK {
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

func TestNotificationProvidersAndChannelLifecycle(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())
	s := instance.srv
	ctx := t.Context()

	// Providers are returned in canonical order (all 12).
	rec := instance.do(t, http.MethodGet, "/api/v1/system/notification-providers", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get providers: %d %s", rec.Code, rec.Body)
	}
	var providersResp struct {
		Data []notify.ProviderMeta `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &providersResp); err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{
		"dingtalk", "feishu", "wecom", "wecom_app",
		"telegram", "bark", "serverchan", "pushplus",
		"gotify", "ntfy", "smtp", "webhook",
	}
	gotOrder := make([]string, len(providersResp.Data))
	for i, m := range providersResp.Data {
		gotOrder[i] = m.Type
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("provider order = %v, want %v", gotOrder, wantOrder)
	}

	// Reject non-official IM domains and invalid proxies.
	badCases := []struct {
		name string
		req  notificationChannelUpsertRequest
		code string
	}{
		{
			name: "dingtalk non-official",
			req: notificationChannelUpsertRequest{
				Name: "Bad DingTalk", Type: "dingtalk", Enabled: true,
				Secrets: map[string]string{"webhook_url": "https://evil.example.org/robot/send?access_token=abc"},
			},
			code: "INVALID_NOTIFICATION_CHANNEL",
		},
		{
			name: "feishu non-official",
			req: notificationChannelUpsertRequest{
				Name: "Bad Feishu", Type: "feishu", Enabled: true,
				Secrets: map[string]string{"webhook_url": "https://evil.example.org/open-apis/bot/v2/hook/abc"},
			},
			code: "INVALID_NOTIFICATION_CHANNEL",
		},
		{
			name: "wecom non-official",
			req: notificationChannelUpsertRequest{
				Name: "Bad WeCom", Type: "wecom", Enabled: true,
				Secrets: map[string]string{"webhook_url": "https://evil.example.org/cgi-bin/webhook/send?key=abc"},
			},
			code: "INVALID_NOTIFICATION_CHANNEL",
		},
		{
			name: "invalid proxy scheme",
			req: notificationChannelUpsertRequest{
				Name: "Bad Proxy", Type: "webhook", Enabled: true, ProxyURL: "ftp://proxy.example.org:21",
				Secrets: map[string]string{"url": "https://hook.example.org/notify"},
			},
			code: "INVALID_PROXY_URL",
		},
	}
	for _, tc := range badCases {
		r := instance.do(t, http.MethodPost, "/api/v1/system/notification-channels", tc.req)
		if r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), tc.code) {
			t.Fatalf("%s: got %d %s, want 400 %s", tc.name, r.Code, r.Body, tc.code)
		}
	}

	// Create DingTalk, Telegram, Bark, Webhook channels.
	dingRec := instance.do(t, http.MethodPost, "/api/v1/system/notification-channels", notificationChannelUpsertRequest{
		Name: "钉钉群", Type: "dingtalk", Enabled: true, ProxyURL: "DIRECT",
		Config:  map[string]string{"msg_type": "markdown", "keyword": "OpenSync"},
		Secrets: map[string]string{"webhook_url": "https://oapi.dingtalk.com/robot/send?access_token=ding-secret", "secret": "SEC123456"},
	})
	if dingRec.Code != http.StatusCreated || strings.Contains(dingRec.Body.String(), "ding-secret") || strings.Contains(dingRec.Body.String(), "SEC123456") {
		t.Fatalf("create dingtalk: %d %s", dingRec.Code, dingRec.Body)
	}
	ding := decodeChannelData(t, dingRec.Body.Bytes())
	if ding.ProxyURL != "direct" || !ding.SecretStatus["webhook_url"] || !ding.SecretStatus["secret"] {
		t.Fatalf("unexpected dingtalk response: %+v", ding)
	}

	// Clear optional secret on DingTalk.
	updDing := instance.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+ding.ID, notificationChannelUpsertRequest{
		Name: "钉钉群", Type: "dingtalk", Enabled: true, ProxyURL: "direct",
		Config:       map[string]string{"msg_type": "markdown", "keyword": "OpenSync"},
		ClearSecrets: []string{"secret"},
	})
	if updDing.Code != http.StatusOK {
		t.Fatalf("clear dingtalk secret: %d %s", updDing.Code, updDing.Body)
	}
	ding = decodeChannelData(t, updDing.Body.Bytes())
	if !ding.SecretStatus["webhook_url"] || ding.SecretStatus["secret"] {
		t.Fatalf("expected secret cleared: %+v", ding.SecretStatus)
	}

	// Draft test works without persisting anything to DB, and saved test sends without mutating config.
	var draftHits int
	s.notificationHTTP = &http.Client{Transport: notificationMockTransport(func(r *http.Request) (*http.Response, error) {
		draftHits++
		if r.URL.Host == "oapi.dingtalk.com" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"errcode":0}`))}, nil
		}
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})}
	draftResp := instance.do(t, http.MethodPost, "/api/v1/system/notification-channels/test", notificationChannelDraftTestRequest{
		Type:    "webhook",
		Config:  map[string]string{"method": "POST"},
		Secrets: map[string]string{"url": "https://draft.example.org/hook"},
	})
	if draftResp.Code != http.StatusOK || draftHits != 1 {
		t.Fatalf("draft test: %d %s hits=%d", draftResp.Code, draftResp.Body, draftHits)
	}
	channels, err := s.store.ListNotificationChannels(ctx, s.cipher)
	if err != nil || len(channels) != 1 {
		t.Fatalf("draft test must not persist channel, got %d (%v)", len(channels), err)
	}

	// Draft test with existing ID merges stored secret without modifying DB health/config.
	draftExisting := instance.do(t, http.MethodPost, "/api/v1/system/notification-channels/test", notificationChannelDraftTestRequest{
		ID:     ding.ID,
		Type:   "dingtalk",
		Config: map[string]string{"msg_type": "text"},
	})
	if draftExisting.Code != http.StatusOK || draftHits != 2 {
		t.Fatalf("draft test with id: %d %s hits=%d", draftExisting.Code, draftExisting.Body, draftHits)
	}
	afterDraft, err := s.store.GetNotificationChannel(ctx, s.cipher, ding.ID)
	if err != nil || afterDraft.Config["msg_type"] != "markdown" || afterDraft.LastSuccessAt != 0 {
		t.Fatalf("draft test mutated saved channel: %+v %v", afterDraft, err)
	}

	// Saved test updates last_success_at.
	savedTest := instance.do(t, http.MethodPost, "/api/v1/system/notification-channels/"+ding.ID+"/test", nil)
	if savedTest.Code != http.StatusOK || draftHits != 3 {
		t.Fatalf("saved test: %d %s", savedTest.Code, savedTest.Body)
	}
	afterSaved, err := s.store.GetNotificationChannel(ctx, s.cipher, ding.ID)
	if err != nil || afterSaved.LastSuccessAt == 0 {
		t.Fatalf("saved test did not record health: %+v %v", afterSaved, err)
	}

	// Per-channel event overrides: inherit (nil), custom ({capacity:true}), empty ({}).
	global := store.NotificationGlobalSettings{
		SchemaVersion: 2,
		Enabled:       true,
		Events:        map[string]bool{"task_error": true, "capacity": true},
	}
	chInherit := store.NotificationChannelRecord{ID: "inherit", Enabled: true, Events: nil}
	chCapOnly := store.NotificationChannelRecord{ID: "cap", Enabled: true, Events: map[string]bool{"capacity": true}}
	chNone := store.NotificationChannelRecord{ID: "none", Enabled: true, Events: map[string]bool{}}
	gotTask := resolveNotificationChannels(global, []store.NotificationChannelRecord{chInherit, chCapOnly, chNone}, "task_error")
	gotCap := resolveNotificationChannels(global, []store.NotificationChannelRecord{chInherit, chCapOnly, chNone}, "capacity")
	if !reflect.DeepEqual(gotTask, []string{"inherit"}) {
		t.Fatalf("task_error channels = %v, want [inherit]", gotTask)
	}
	if !reflect.DeepEqual(gotCap, []string{"inherit", "cap"}) {
		t.Fatalf("capacity channels = %v, want [inherit cap]", gotCap)
	}

	// Delete channel.
	delResp := instance.do(t, http.MethodDelete, "/api/v1/system/notification-channels/"+ding.ID, nil)
	if delResp.Code != http.StatusOK || !strings.Contains(delResp.Body.String(), `"deleted":true`) {
		t.Fatalf("delete channel: %d %s", delResp.Code, delResp.Body)
	}
	listResp := instance.do(t, http.MethodGet, "/api/v1/system/notification-channels", nil)
	var listData struct {
		Data []notificationChannelResponse `json:"data"`
	}
	if err := json.Unmarshal(listResp.Body.Bytes(), &listData); err != nil || len(listData.Data) != 0 {
		t.Fatalf("expected 0 channels after delete, got %d (%s)", len(listData.Data), listResp.Body)
	}
}

func TestNotificationLegacyV1MigrationViaAPI(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())
	s := instance.srv
	ctx := t.Context()

	encHex := func(plain string) string {
		t.Helper()
		enc, err := s.cipher.Encrypt([]byte(plain))
		if err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(enc)
	}
	const webhookURL = "http://127.0.0.1/legacy-hook"
	const wecomURL = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=legacy-wecom-key"
	const smtpPass = "legacy-smtp-pass"

	legacyJSON, err := json.Marshal(map[string]any{
		"enabled": true,
		"events":  map[string]bool{"capacity": true},
		"channels": map[string]any{
			"webhook": map[string]any{"enabled": true, "credential": encHex(webhookURL)},
			"wecom":   map[string]any{"enabled": true, "credential": encHex(wecomURL)},
			"smtp": map[string]any{
				"enabled": true, "address": "smtp.example.org:465", "username": "u",
				"credential": encHex(smtpPass), "sender": "a@example.org", "recipient": "b@example.org",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.SaveNotificationSettings(ctx, string(legacyJSON)); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SaveNotificationEvent(ctx, newAlert("capacity", "legacy-task", "空间不足", "请检查"), []string{"webhook"}); err != nil {
		t.Fatal(err)
	}

	rec := instance.do(t, http.MethodGet, "/api/v1/system/notification-channels", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list channels after v1 seed: %d %s", rec.Code, rec.Body)
	}
	for _, secret := range []string{webhookURL, "legacy-wecom-key", smtpPass} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("migrated API response leaked %q", secret)
		}
	}
	var resp struct {
		Data []notificationChannelResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Data) != 3 {
		t.Fatalf("expected 3 migrated channels, got %+v (%v)", resp.Data, err)
	}
	var delivered int
	s.notificationHTTP = &http.Client{Transport: notificationMockTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != webhookURL {
			t.Errorf("unexpected webhook target: %s", r.URL.String())
		}
		delivered++
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})}
	if err := s.flushNotificationDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
	if delivered != 1 {
		t.Fatalf("expected pending legacy webhook delivery to flush once, got %d", delivered)
	}
}

func TestNotificationBoundedRetryAndHealth(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())
	s := instance.srv
	ctx := t.Context()

	if err := s.store.SaveNotificationGlobalSettings(ctx, store.NotificationGlobalSettings{
		SchemaVersion: 2, Enabled: true, Events: map[string]bool{"task_error": true},
	}); err != nil {
		t.Fatal(err)
	}
	ch := store.NotificationChannelRecord{
		ID: "ch-bounded", Name: "重试测试渠道", Type: "webhook", Enabled: true,
		Config:  map[string]string{"method": "POST"},
		Secrets: map[string]string{"url": "http://127.0.0.1/bounded"},
	}
	if err := s.store.CreateNotificationChannel(ctx, s.cipher, ch); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SaveNotificationEvent(ctx, newAlert("task_error", "task-1", "同步失败", "模拟失败"), []string{ch.ID}); err != nil {
		t.Fatal(err)
	}

	failMode := true
	s.notificationHTTP = &http.Client{Transport: notificationMockTransport(func(r *http.Request) (*http.Response, error) {
		if failMode {
			return &http.Response{StatusCode: 500, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})}

	for attempt := 1; attempt <= maxNotificationDeliveryAttempts; attempt++ {
		if err := s.flushNotificationDeliveries(ctx); err != nil {
			t.Fatal(err)
		}
		deliveries, err := s.store.ListNotificationDeliveries(ctx, 10)
		if err != nil || len(deliveries) != 1 {
			t.Fatalf("attempt %d: deliveries=%+v err=%v", attempt, deliveries, err)
		}
		if deliveries[0].Attempts != attempt {
			t.Fatalf("attempt %d: got attempts=%d", attempt, deliveries[0].Attempts)
		}
		if attempt < maxNotificationDeliveryAttempts {
			if deliveries[0].DueAt == 0 {
				t.Fatalf("attempt %d stopped retrying too early", attempt)
			}
			// Pull due_at back to now for the next iteration.
			if _, err := s.store.RetryNotificationDeliveries(ctx, deliveries[0].EventID, deliveries[0].Channel, deliveries[0].Phase); err != nil {
				t.Fatal(err)
			}
		} else if deliveries[0].DueAt != 0 || deliveries[0].LastError == "" {
			t.Fatalf("attempt %d did not cap retry with last_error retained: %+v", attempt, deliveries[0])
		}
	}

	// Verify channel health recorded failure.
	afterFail, err := s.store.GetNotificationChannel(ctx, s.cipher, ch.ID)
	if err != nil || afterFail.LastErrorAt == 0 || afterFail.LastError == "" {
		t.Fatalf("expected failure health recorded: %+v %v", afterFail, err)
	}

	// GET /notification-deliveries includes channel_name.
	rec := instance.do(t, http.MethodGet, "/api/v1/system/notification-deliveries", nil)
	var listResp struct {
		Data []notificationDeliveryResponse `json:"data"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &listResp) != nil || len(listResp.Data) != 1 || listResp.Data[0].ChannelName != ch.Name {
		t.Fatalf("list deliveries: %d %s", rec.Code, rec.Body)
	}

	// Manual retry reschedules capped delivery; clearing removes failed record.
	retryResp := instance.do(t, http.MethodPost, "/api/v1/system/notification-deliveries/retry", map[string]string{
		"event_id": listResp.Data[0].EventID, "channel": ch.ID, "phase": listResp.Data[0].Phase,
	})
	if retryResp.Code != http.StatusOK || !strings.Contains(retryResp.Body.String(), `"retried":1`) {
		t.Fatalf("retry deliveries: %d %s", retryResp.Code, retryResp.Body)
	}
	clearResp := instance.do(t, http.MethodDelete, "/api/v1/system/notification-deliveries", nil)
	if clearResp.Code != http.StatusOK || !strings.Contains(clearResp.Body.String(), `"cleared":1`) {
		t.Fatalf("clear deliveries: %d %s", clearResp.Code, clearResp.Body)
	}
	rec = instance.do(t, http.MethodGet, "/api/v1/system/notification-deliveries", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil || len(listResp.Data) != 0 {
		t.Fatalf("expected empty deliveries after clear: %s", rec.Body)
	}

	// Subsequent success updates channel health and clears error.
	failMode = false
	if err := s.store.SaveNotificationEvent(ctx, newAlert("task_error", "task-2", "同步失败", "恢复测试"), []string{ch.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.flushNotificationDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
	afterOK, err := s.store.GetNotificationChannel(ctx, s.cipher, ch.ID)
	if err != nil || afterOK.LastSuccessAt == 0 || afterOK.LastError != "" || afterOK.LastErrorAt != 0 {
		t.Fatalf("expected success health cleared error: %+v %v", afterOK, err)
	}
}

func TestNotificationProxyRouting(t *testing.T) {
	instance := newBackupTestInstance(t, t.TempDir())
	s := instance.srv
	ctx := t.Context()

	var proxiedHits int
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxiedHits++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxySrv.Close()

	directTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer directTarget.Close()

	settings := config.DefaultAppSettings()
	settings.ProxyURL = proxySrv.URL
	if err := s.store.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}

	// direct -> Proxy == nil
	directClient, err := s.notifyClientForProxy(s.resolveProxy(ctx, "direct"))
	if err != nil {
		t.Fatal(err)
	}
	if tr, ok := directClient.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatalf("direct client should disable proxy, got transport %#v", directClient.Transport)
	}

	// inherit ("") -> resolves to global proxy URL
	inheritClient, err := s.notifyClientForProxy(s.resolveProxy(ctx, ""))
	if err != nil {
		t.Fatal(err)
	}
	testReq, _ := http.NewRequest(http.MethodPost, "http://example.invalid/hook", nil)
	if tr, ok := inheritClient.Transport.(*http.Transport); !ok || tr.Proxy == nil {
		t.Fatalf("inherit client missing proxy func")
	} else if gotProxy, err := tr.Proxy(testReq); err != nil || gotProxy == nil || gotProxy.String() != proxySrv.URL {
		t.Fatalf("inherit proxy = %v (%v), want %s", gotProxy, err, proxySrv.URL)
	}

	// custom proxy routes real webhook HTTP request through mock proxy server.
	customProxy := "http://" + proxySrv.Listener.Addr().String()
	parsedCustom, _ := url.Parse(customProxy)
	customClient, err := s.notifyClientForProxy(s.resolveProxy(ctx, customProxy))
	if err != nil {
		t.Fatal(err)
	}
	if tr, ok := customClient.Transport.(*http.Transport); !ok || tr.Proxy == nil {
		t.Fatalf("custom proxy client missing proxy func")
	} else if gotProxy, err := tr.Proxy(testReq); err != nil || gotProxy == nil || gotProxy.Host != parsedCustom.Host {
		t.Fatalf("custom proxy = %v (%v), want host %s", gotProxy, err, parsedCustom.Host)
	}
	if err := s.deliverToChannel(ctx, store.NotificationChannelRecord{
		ID: "proxy-wh", Type: "webhook", Enabled: true, ProxyURL: customProxy,
		Config:  map[string]string{"method": "POST"},
		Secrets: map[string]string{"url": directTarget.URL + "/hook"},
	}, notify.BuildMessage("m1", "test", string(notify.PhaseTest), "t", "b", time.Now())); err != nil {
		t.Fatalf("deliver via proxy: %v", err)
	}
	if proxiedHits != 1 {
		t.Fatalf("expected 1 proxied request, got %d", proxiedHits)
	}
}
