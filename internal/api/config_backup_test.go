package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const testBackupPassphrase = "nas-backup-passphrase"
const testBackupAdminPassword = "admin-export-passphrase"

type backupTestInstance struct {
	srv     *Server
	handler http.Handler
	share   string
}

// newBackupTestInstance starts an independent OpenSync instance with its own master key and database.
func newBackupTestInstance(t *testing.T, share string) backupTestInstance {
	t.Helper()
	dir := t.TempDir()
	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := NewServer(true, "/app/opensync", st, cipher, fnos.NewManager(true, []string{share}))
	srv.verifyAdminPassword = func(_ context.Context, _, password string) error {
		if password == testBackupAdminPassword {
			return nil
		}
		return errAdminPasswordInvalid
	}
	t.Cleanup(srv.Close)
	return backupTestInstance{srv: srv, handler: srv.Handler(), share: share}
}

func (b backupTestInstance) do(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	rec := httptest.NewRecorder()
	b.handler.ServeHTTP(rec, httptest.NewRequest(method, path, reader))
	return rec
}

func newQuarkAccountMock(t *testing.T, wantCookie string) *httptest.Server {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/1/clouddrive/member" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Cookie") != wantCookie {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"status":401,"code":31001,"message":"require login"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":200,"code":0,"data":{"nickname":"restored account"}}`)
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

func TestConfigBackupExportImportAcrossInstances(t *testing.T) {
	ctx := context.Background()
	share := t.TempDir()
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", share)
	photos := filepath.Join(share, "photos")
	docs := filepath.Join(share, "docs")
	for _, dir := range []string{photos, docs} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	const cookie = "__pus=SECRET-PUS-MARKER; __puus=SECRET-PUUS-MARKER"
	const cryptPassword = "CRYPT-PASSWORD-MARKER"
	upstream := newQuarkAccountMock(t, cookie)

	src := newBackupTestInstance(t, share)
	remote := store.Remote{
		ID: "src-quark", Name: "夸克网盘", Driver: "quark", Status: "ready",
		Config:       map[string]string{"base_url": upstream.URL, "cookie": cookie},
		CryptEnabled: true,
		CryptConfig:  map[string]string{"password": cryptPassword, "password2": "CRYPT-SALT-MARKER", "filename_encryption": "standard"},
	}
	if err := src.srv.store.CreateRemote(ctx, src.srv.cipher, remote); err != nil {
		t.Fatal(err)
	}
	for _, task := range []store.SyncTask{
		{ID: "src-task-photos", RemoteID: remote.ID, LocalPath: photos, RemotePath: "/photos", Mode: "bidirectional", Enabled: true, Priority: "high", SortOrder: 2},
		{ID: "src-task-docs", RemoteID: remote.ID, LocalPath: docs, RemotePath: "/docs", Mode: "upload_only", Enabled: true,
			ExcludedCategories: []string{"video"}, FullScanIntervalSec: 3600, MassDeleteMinCount: 24, DirDeleteMinCount: 6, SortOrder: 1},
	} {
		if err := src.srv.store.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	settings := config.DefaultAppSettings()
	settings.ProxyURL = "http://proxy-user:PROXY-PASS-MARKER@127.0.0.1:3128"
	settings.LogRetentionDays = 45
	if err := src.srv.store.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}

	if rec := src.do(t, http.MethodPost, "/api/v1/system/config/export", map[string]any{"passphrase": "short"}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "BACKUP_PASSPHRASE_TOO_SHORT") {
		t.Fatalf("short passphrase export: %d %s", rec.Code, rec.Body.String())
	}
	if rec := src.do(t, http.MethodPost, "/api/v1/system/config/export", map[string]any{"passphrase": testBackupPassphrase}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ADMIN_PASSWORD_REQUIRED") {
		t.Fatalf("export without administrator reauthentication: %d %s", rec.Code, rec.Body.String())
	}
	rec := src.do(t, http.MethodPost, "/api/v1/system/config/export", map[string]any{"passphrase": testBackupPassphrase, "admin_password": testBackupAdminPassword})
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, ".osbak") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	backup := rec.Body.String()

	// Acceptance 1: no plaintext token, cookie or password anywhere in the exported file.
	for _, secret := range []string{"SECRET-PUS-MARKER", "SECRET-PUUS-MARKER", cryptPassword, "CRYPT-SALT-MARKER", "PROXY-PASS-MARKER", "__pus", photos} {
		if strings.Contains(backup, secret) {
			t.Fatalf("exported backup contains plaintext %q", secret)
		}
	}

	// A fresh instance with a different master key; the old local paths exist on this NAS.
	dst := newBackupTestInstance(t, share)

	// Acceptance 4: wrong passphrase gives a clear error and imports nothing.
	rec = dst.do(t, http.MethodPost, "/api/v1/system/config/import", map[string]any{"backup": backup, "passphrase": "not-the-passphrase"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "BACKUP_PASSPHRASE_INVALID") ||
		!strings.Contains(rec.Body.String(), "备份口令错误") {
		t.Fatalf("wrong passphrase import: %d %s", rec.Code, rec.Body.String())
	}
	if remotes, _ := dst.srv.store.ListRemotes(ctx, dst.srv.cipher); len(remotes) != 0 {
		t.Fatalf("failed import must not create remotes, got %d", len(remotes))
	}
	rec = dst.do(t, http.MethodPost, "/api/v1/system/config/import/preview", map[string]any{"backup": "garbage", "passphrase": testBackupPassphrase})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "BACKUP_FORMAT_INVALID") {
		t.Fatalf("garbage backup preview: %d %s", rec.Code, rec.Body.String())
	}

	rec = dst.do(t, http.MethodPost, "/api/v1/system/config/import/preview", map[string]any{"backup": backup, "passphrase": testBackupPassphrase})
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "SECRET-PUS-MARKER") || strings.Contains(rec.Body.String(), cryptPassword) {
		t.Fatalf("preview response leaks credentials: %s", rec.Body.String())
	}
	var preview struct {
		Data configImportPlan `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if len(preview.Data.Remotes) != 1 || len(preview.Data.Tasks) != 2 || !preview.Data.HasSettings {
		t.Fatalf("preview = %+v", preview.Data)
	}
	for _, task := range preview.Data.Tasks {
		if task.Status != "ready" {
			t.Fatalf("preview task %s status = %q (%s), want ready", task.SourceID, task.Status, task.Message)
		}
	}

	rec = dst.do(t, http.MethodPost, "/api/v1/system/config/import", map[string]any{
		"backup": backup, "passphrase": testBackupPassphrase, "import_settings": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("import: %d %s", rec.Code, rec.Body.String())
	}
	var imported struct {
		Data configImportPlan `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &imported); err != nil {
		t.Fatal(err)
	}
	if !imported.Data.SettingsImported {
		t.Fatal("settings were not imported")
	}
	gotSettings, err := dst.srv.store.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if gotSettings.LogRetentionDays != 45 || gotSettings.ProxyURL != settings.ProxyURL {
		t.Fatalf("restored settings = %+v", gotSettings)
	}

	remotes, err := dst.srv.store.ListRemotes(ctx, dst.srv.cipher)
	if err != nil || len(remotes) != 1 {
		t.Fatalf("restored remotes = %d, err %v", len(remotes), err)
	}
	restored := remotes[0]
	if restored.Name != "夸克网盘" || restored.Config["cookie"] != cookie || restored.CryptConfig["password"] != cryptPassword {
		t.Fatalf("restored remote = %+v", restored)
	}

	// Acceptance 2: the restored connection passes its connectivity test without reauthorization.
	restoredDirect := restored
	restoredDirect.ProxyURL = "direct"
	if err := dst.srv.store.UpdateRemote(ctx, dst.srv.cipher, restoredDirect); err != nil {
		t.Fatal(err)
	}
	rec = dst.do(t, http.MethodPost, "/api/v1/remotes/"+restored.ID+"/test", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "restored account") {
		t.Fatalf("connectivity test on restored remote: %d %s", rec.Code, rec.Body.String())
	}

	// Acceptance 3: imported tasks are paused and pending a full baseline rebuild.
	tasks, err := dst.srv.store.ListTasks(ctx)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("restored tasks = %d, err %v", len(tasks), err)
	}
	wantOrder := map[string]int{"/docs": 1, "/photos": 2}
	for _, task := range tasks {
		if task.Status != engine.StatusPaused || !task.RestorePending || task.RemoteID != restored.ID {
			t.Fatalf("restored task %+v must be paused with restore_pending on the new remote", task)
		}
		if task.RemotePath == "/docs" && (len(task.ExcludedCategories) != 1 || task.ExcludedCategories[0] != "video" ||
			task.FullScanIntervalSec != 3600 || task.MassDeleteMinCount != 24 || task.DirDeleteMinCount != 6) {
			t.Fatalf("restored upload task lost filter or protection settings: %+v", task)
		}
		spec, err := NewStoreEngineAdapter(dst.srv.store, dst.srv.cipher, nil).GetTaskSpec(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !spec.RestorePending || spec.Status != engine.StatusPaused || spec.SortOrder != wantOrder[task.RemotePath] {
			t.Fatalf("engine spec for %s = %+v", task.ID, spec)
		}
	}

	// The copied connection can share the upload-only root. The bidirectional root stays exclusive.
	rec = dst.do(t, http.MethodPost, "/api/v1/system/config/import/preview", map[string]any{"backup": backup, "passphrase": testBackupPassphrase})
	if rec.Code != http.StatusOK {
		t.Fatalf("second preview: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if !preview.Data.Remotes[0].Renamed || preview.Data.Remotes[0].Name == "夸克网盘" {
		t.Fatalf("duplicate remote name not renamed: %+v", preview.Data.Remotes[0])
	}
	for _, task := range preview.Data.Tasks {
		if task.SourceID == "src-task-docs" && task.Status == "ready" {
			continue
		}
		if task.Status != "conflict" || !strings.Contains(task.Message, "已有任务") {
			t.Fatalf("second import task %s = %q %q, want conflict with existing task", task.SourceID, task.Status, task.Message)
		}
	}
}

func TestConfigBackupImportChecksLocalPaths(t *testing.T) {
	ctx := context.Background()
	share := t.TempDir()
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", share)
	existing := filepath.Join(share, "existing")
	nested := filepath.Join(existing, "nested")
	relocated := filepath.Join(share, "relocated")
	for _, dir := range []string{existing, nested, relocated} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	src := newBackupTestInstance(t, share)
	remote := store.Remote{ID: "src-dav", Name: "WebDAV", Driver: "webdav", Config: map[string]string{"url": "http://127.0.0.1:1", "pass": "x"}}
	if err := src.srv.store.CreateRemote(ctx, src.srv.cipher, remote); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(share, "missing")
	if err := os.MkdirAll(missing, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, task := range []store.SyncTask{
		{ID: "t-missing", RemoteID: remote.ID, LocalPath: missing, RemotePath: "/missing", Mode: "upload_only", Enabled: true},
		{ID: "t-nested", RemoteID: remote.ID, LocalPath: nested, RemotePath: "/nested", Mode: "upload_only", Enabled: true},
	} {
		if err := src.srv.store.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	rec := src.do(t, http.MethodPost, "/api/v1/system/config/export", map[string]any{
		"passphrase": testBackupPassphrase, "admin_password": testBackupAdminPassword, "include_settings": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}
	backup := rec.Body.String()
	if err := os.Remove(missing); err != nil {
		t.Fatal(err)
	}

	dst := newBackupTestInstance(t, share)
	other := store.Remote{ID: "dst-dav", Name: "Other", Driver: "webdav", Config: map[string]string{"url": "http://127.0.0.1:2"}}
	if err := dst.srv.store.CreateRemote(ctx, dst.srv.cipher, other); err != nil {
		t.Fatal(err)
	}
	if err := dst.srv.store.CreateTask(ctx, store.SyncTask{ID: "dst-existing", RemoteID: other.ID, LocalPath: existing, RemotePath: "/e", Mode: "bidirectional", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	rec = dst.do(t, http.MethodPost, "/api/v1/system/config/import/preview", map[string]any{"backup": backup, "passphrase": testBackupPassphrase})
	var preview struct {
		Data configImportPlan `json:"data"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &preview) != nil {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	if preview.Data.HasSettings {
		t.Fatal("include_settings=false must omit global settings")
	}
	got := map[string]configImportTaskPlan{}
	for _, task := range preview.Data.Tasks {
		got[task.SourceID] = task
	}
	if got["t-missing"].Status != "missing_path" || !strings.Contains(got["t-missing"].Message, "不存在") {
		t.Fatalf("missing path task = %+v", got["t-missing"])
	}
	// Overlap is checked across all remotes on this instance, not only the same connection.
	if got["t-nested"].Status != "conflict" || !strings.Contains(got["t-nested"].Message, "目录内") {
		t.Fatalf("nested path task = %+v", got["t-nested"])
	}

	// Import with a relocated directory for the missing task and skip the conflicting one.
	rec = dst.do(t, http.MethodPost, "/api/v1/system/config/import", map[string]any{
		"backup": backup, "passphrase": testBackupPassphrase,
		"task_ids":             []string{"t-missing"},
		"local_path_overrides": map[string]string{"t-missing": relocated},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("import: %d %s", rec.Code, rec.Body.String())
	}
	tasks, err := dst.srv.store.ListTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var restoredPaths []string
	for _, task := range tasks {
		if task.ID != "dst-existing" {
			restoredPaths = append(restoredPaths, task.LocalPath)
			if task.Status != engine.StatusPaused || !task.RestorePending {
				t.Fatalf("imported task %+v must be paused", task)
			}
		}
	}
	wantRelocated, _ := filepath.EvalSymlinks(relocated)
	if len(restoredPaths) != 1 || restoredPaths[0] != wantRelocated {
		t.Fatalf("restored paths = %v, want [%s]", restoredPaths, wantRelocated)
	}
}

func TestConfigBackupIncludesNotificationsAcrossInstances(t *testing.T) {
	ctx := context.Background()
	share := t.TempDir()
	src := newBackupTestInstance(t, share)

	const (
		dingToken = "DING-ACCESS-TOKEN-SECRET"
		dingSign  = "SEC-DING-SIGNING-SECRET"
		tgToken   = "123456:TG-BOT-TOKEN-SECRET"
		barkKey   = "BARK_DEVICE_KEY_SECRET"
	)

	if rec := src.do(t, http.MethodPut, "/api/v1/system/notification-settings", notificationGlobalSettingsDTO{
		Enabled: true,
		Events:  map[string]bool{"capacity": true, "task_error": true},
	}); rec.Code != http.StatusOK {
		t.Fatalf("save global notification settings: %d %s", rec.Code, rec.Body)
	}

	channelReqs := []notificationChannelUpsertRequest{
		{
			Name: "钉钉告警", Type: "dingtalk", Enabled: true, ProxyURL: "direct",
			Config:  map[string]string{"msg_type": "markdown", "keyword": "OpenSync"},
			Secrets: map[string]string{"webhook_url": "https://oapi.dingtalk.com/robot/send?access_token=" + dingToken, "secret": dingSign},
		},
		{
			Name: "Telegram 告警", Type: "telegram", Enabled: true, ProxyURL: "",
			Config:  map[string]string{"chat_id": "-10012345", "api_base_url": "https://api.telegram.org"},
			Secrets: map[string]string{"bot_token": tgToken},
			Events:  map[string]bool{"capacity": true},
		},
		{
			Name: "Bark iOS", Type: "bark", Enabled: false, ProxyURL: "direct",
			Config:  map[string]string{"server_url": "https://api.day.app", "group": "OpenSync"},
			Secrets: map[string]string{"device_key": barkKey},
			Events:  map[string]bool{},
		},
	}
	var createdIDs []string
	for _, req := range channelReqs {
		rec := src.do(t, http.MethodPost, "/api/v1/system/notification-channels", req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", req.Type, rec.Code, rec.Body)
		}
		createdIDs = append(createdIDs, decodeChannelData(t, rec.Body.Bytes()).ID)
	}

	// Export with settings + notifications included.
	exportRec := src.do(t, http.MethodPost, "/api/v1/system/config/export", map[string]any{
		"passphrase": testBackupPassphrase, "admin_password": testBackupAdminPassword, "include_settings": true,
	})
	if exportRec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", exportRec.Code, exportRec.Body)
	}
	backup := exportRec.Body.String()
	for _, secret := range []string{dingToken, dingSign, tgToken, barkKey} {
		if strings.Contains(backup, secret) {
			t.Fatalf("backup contains plaintext secret %q", secret)
		}
	}

	// Export with include_settings: false must omit notifications.
	exportNoSettings := src.do(t, http.MethodPost, "/api/v1/system/config/export", map[string]any{
		"passphrase": testBackupPassphrase, "admin_password": testBackupAdminPassword, "include_settings": false,
	})
	if exportNoSettings.Code != http.StatusOK {
		t.Fatalf("export without settings: %d %s", exportNoSettings.Code, exportNoSettings.Body)
	}
	backupNoSettings := exportNoSettings.Body.String()

	// Fresh instance with a different master key.
	dst := newBackupTestInstance(t, share)

	// Preview must report notifications metadata without leaking secrets.
	prevRec := dst.do(t, http.MethodPost, "/api/v1/system/config/import/preview", map[string]any{
		"backup": backup, "passphrase": testBackupPassphrase,
	})
	if prevRec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", prevRec.Code, prevRec.Body)
	}
	for _, secret := range []string{dingToken, dingSign, tgToken, barkKey} {
		if strings.Contains(prevRec.Body.String(), secret) {
			t.Fatalf("preview leaked secret %q", secret)
		}
	}
	var preview struct {
		Data configImportPlan `json:"data"`
	}
	if err := json.Unmarshal(prevRec.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if !preview.Data.HasNotifications || preview.Data.NotificationChannelCount != 3 {
		t.Fatalf("unexpected preview notification metadata: %+v", preview.Data)
	}

	// Preview of backup with include_settings: false has no notifications.
	prevNoSet := dst.do(t, http.MethodPost, "/api/v1/system/config/import/preview", map[string]any{
		"backup": backupNoSettings, "passphrase": testBackupPassphrase,
	})
	if err := json.Unmarshal(prevNoSet.Body.Bytes(), &preview); err != nil || prevNoSet.Code != http.StatusOK {
		t.Fatalf("preview no settings: %d %s", prevNoSet.Code, prevNoSet.Body)
	}
	if preview.Data.HasNotifications || preview.Data.NotificationChannelCount != 0 {
		t.Fatalf("expected no notifications when include_settings=false, got %+v", preview.Data)
	}

	// Importing with import_notifications: false skips notifications even when import_settings: true.
	falseVal := false
	impSkip := dst.do(t, http.MethodPost, "/api/v1/system/config/import", map[string]any{
		"backup": backup, "passphrase": testBackupPassphrase, "import_settings": true, "import_notifications": &falseVal,
	})
	var imported struct {
		Data configImportPlan `json:"data"`
	}
	if impSkip.Code != http.StatusOK || json.Unmarshal(impSkip.Body.Bytes(), &imported) != nil || imported.Data.NotificationsImported {
		t.Fatalf("import skip notifications: %d %s", impSkip.Code, impSkip.Body)
	}
	if chs, err := dst.srv.store.ListNotificationChannels(ctx, dst.srv.cipher); err != nil || len(chs) != 0 {
		t.Fatalf("expected 0 channels after skipped import, got %d (%v)", len(chs), err)
	}

	// Import with import_settings: true restores global settings and all 3 channels with decrypted secrets.
	impOK := dst.do(t, http.MethodPost, "/api/v1/system/config/import", map[string]any{
		"backup": backup, "passphrase": testBackupPassphrase, "import_settings": true,
	})
	if impOK.Code != http.StatusOK || json.Unmarshal(impOK.Body.Bytes(), &imported) != nil || !imported.Data.NotificationsImported {
		t.Fatalf("import notifications: %d %s", impOK.Code, impOK.Body)
	}
	gotGlobal, err := dst.srv.store.GetNotificationGlobalSettings(ctx)
	if err != nil || !gotGlobal.Enabled || !gotGlobal.Events["capacity"] || !gotGlobal.Events["task_error"] {
		t.Fatalf("restored global settings mismatch: %+v %v", gotGlobal, err)
	}
	gotChannels, err := dst.srv.store.ListNotificationChannels(ctx, dst.srv.cipher)
	if err != nil || len(gotChannels) != 3 {
		t.Fatalf("restored channels = %d, err %v", len(gotChannels), err)
	}
	byType := map[string]store.NotificationChannelRecord{}
	for _, ch := range gotChannels {
		byType[ch.Type] = ch
	}
	if byType["dingtalk"].Secrets["secret"] != dingSign || !strings.Contains(byType["dingtalk"].Secrets["webhook_url"], dingToken) || byType["dingtalk"].Events != nil {
		t.Fatalf("restored dingtalk mismatch: %+v", byType["dingtalk"])
	}
	if byType["telegram"].Secrets["bot_token"] != tgToken || !byType["telegram"].Events["capacity"] || len(byType["telegram"].Events) != 1 {
		t.Fatalf("restored telegram mismatch: %+v", byType["telegram"])
	}
	if byType["bark"].Secrets["device_key"] != barkKey || byType["bark"].Enabled || byType["bark"].Events == nil || len(byType["bark"].Events) != 0 {
		t.Fatalf("restored bark mismatch: %+v", byType["bark"])
	}

	// Verify ChangedSinceBackup ignores transient health metrics but detects notification config edits.
	backupDir := filepath.Join(share, "auto-backup")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if r := src.do(t, http.MethodPut, "/api/v1/system/config/auto-backup", map[string]any{
		"enabled": true, "path": backupDir, "retain": 2, "interval_hours": 24,
		"passphrase": "independent-recovery-phrase", "admin_password": testBackupAdminPassword,
	}); r.Code != http.StatusOK {
		t.Fatal(r.Body)
	}
	if _, err := src.srv.runAutomaticBackup(ctx, false); err != nil {
		t.Fatal(err)
	}
	getChanged := func() bool {
		t.Helper()
		r := src.do(t, http.MethodGet, "/api/v1/system/config/auto-backup", nil)
		var decoded struct {
			Data automaticBackupResponse `json:"data"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &decoded); err != nil || r.Code != http.StatusOK || decoded.Data.ChangedSinceBackup == nil {
			t.Fatalf("auto-backup status: %d %s", r.Code, r.Body)
		}
		return *decoded.Data.ChangedSinceBackup
	}
	if getChanged() {
		t.Fatal("fresh backup reported as changed")
	}
	if err := src.srv.store.RecordNotificationChannelHealth(ctx, createdIDs[0], true, "", 1700000000); err != nil {
		t.Fatal(err)
	}
	if getChanged() {
		t.Fatal("transient channel health update must not mark backup changed")
	}
	if r := src.do(t, http.MethodPut, "/api/v1/system/notification-channels/"+createdIDs[0], notificationChannelUpsertRequest{
		Name: "钉钉告警（已改名）", Type: "dingtalk", Enabled: true, ProxyURL: "direct",
		Config: map[string]string{"msg_type": "markdown", "keyword": "OpenSync"},
	}); r.Code != http.StatusOK {
		t.Fatal(r.Body)
	}
	if !getChanged() {
		t.Fatal("notification channel edit did not mark backup changed")
	}
}
