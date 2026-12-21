package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
)

func openNotificationV2TestStore(t *testing.T) (*Store, *config.Cipher) {
	t.Helper()
	dir := t.TempDir()
	st, err := Open(context.Background(), filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("LoadOrCreateCipher: %v", err)
	}
	return st, cipher
}

func TestMigration35NotificationChannelsSchema(t *testing.T) {
	ctx := context.Background()
	st, _ := openNotificationV2TestStore(t)

	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.SchemaVersion < 35 {
		t.Fatalf("SchemaVersion = %d, want >= 35", stats.SchemaVersion)
	}

	var tableCnt, idxCnt int
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='notification_channels'`).Scan(&tableCnt); err != nil {
		t.Fatal(err)
	}
	if tableCnt != 1 {
		t.Fatalf("notification_channels table count = %d, want 1", tableCnt)
	}
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_notification_channels_enabled'`).Scan(&idxCnt); err != nil {
		t.Fatal(err)
	}
	if idxCnt != 1 {
		t.Fatalf("idx_notification_channels_enabled index count = %d, want 1", idxCnt)
	}

	// Verify expected columns exist.
	rows, err := st.readDB.QueryContext(ctx, `PRAGMA table_info('notification_channels')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"id", "name", "type", "enabled", "config_json", "secrets_enc",
		"events_json", "proxy_url", "sort_order", "last_success_at",
		"last_error_at", "last_error", "created_at", "updated_at",
	} {
		if !cols[want] {
			t.Fatalf("missing column %q in notification_channels", want)
		}
	}
}

func TestEnsureNotificationSettingsV2EmptyDB(t *testing.T) {
	ctx := context.Background()
	st, cipher := openNotificationV2TestStore(t)

	// Calling Get before Ensure returns v2 defaults without modifying DB.
	got, err := st.GetNotificationGlobalSettings(ctx)
	if err != nil {
		t.Fatalf("GetNotificationGlobalSettings: %v", err)
	}
	if got.SchemaVersion != 2 || got.Enabled || got.Events == nil || len(got.Events) != 0 {
		t.Fatalf("unexpected default global settings: %+v", got)
	}

	if err := st.EnsureNotificationSettingsV2(ctx, cipher); err != nil {
		t.Fatalf("EnsureNotificationSettingsV2: %v", err)
	}

	var raw string
	if err := st.readDB.QueryRowContext(ctx, `SELECT value_json FROM notification_settings WHERE key='global'`).Scan(&raw); err != nil {
		t.Fatalf("read global row: %v", err)
	}
	var persisted NotificationGlobalSettings
	if err := json.Unmarshal([]byte(raw), &persisted); err != nil {
		t.Fatalf("unmarshal global row: %v", err)
	}
	if persisted.SchemaVersion != 2 || persisted.Enabled || persisted.Events == nil {
		t.Fatalf("unexpected persisted global row: %+v (raw=%s)", persisted, raw)
	}
}

func TestEnsureNotificationSettingsV2LegacyMigrationAndIdempotency(t *testing.T) {
	ctx := context.Background()
	st, cipher := openNotificationV2TestStore(t)

	encHex := func(secret string) string {
		enc, err := cipher.Encrypt([]byte(secret))
		if err != nil {
			t.Fatalf("Encrypt: %v", err)
		}
		return hex.EncodeToString(enc)
	}

	autoBackup := AutomaticBackupSettings{
		Enabled:       true,
		Path:          "/mnt/backups",
		IntervalHours: 12,
		Retain:        5,
	}
	if err := st.SaveAutomaticBackupSettings(ctx, autoBackup); err != nil {
		t.Fatalf("SaveAutomaticBackupSettings: %v", err)
	}
	exportStatus := ConfigExportStatus{
		ExportedAt:      1700000123,
		IncludeSettings: true,
		Fingerprint:     "fp-abc",
	}
	if err := st.SaveConfigExportStatus(ctx, exportStatus); err != nil {
		t.Fatalf("SaveConfigExportStatus: %v", err)
	}

	legacyJSON := map[string]any{
		"enabled": true,
		"events": map[string]bool{
			"task_error":   true,
			"remote_error": false,
		},
		"channels": map[string]any{
			"webhook": map[string]any{
				"enabled":    true,
				"credential": encHex("https://hooks.example.com/notify"),
			},
			"wecom": map[string]any{
				"enabled":    false,
				"credential": encHex("https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=secret"),
			},
			"smtp": map[string]any{
				"enabled":    true,
				"credential": encHex("smtp-secret-pass"),
				"address":    "smtp.example.com:465",
				"username":   "bot@example.com",
				"sender":     "OpenSync <bot@example.com>",
				"recipient":  "ops@example.com",
			},
		},
	}
	legacyBytes, err := json.Marshal(legacyJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveNotificationSettings(ctx, string(legacyBytes)); err != nil {
		t.Fatalf("SaveNotificationSettings: %v", err)
	}

	// Seed in-flight deliveries referencing legacy channel IDs.
	ev := NotificationEvent{
		ID:        "evt-legacy-1",
		EventType: "task_error",
		EventKey:  "task:1",
		Title:     "Task Failed",
		Message:   "boom",
		Status:    "open",
	}
	if err := st.SaveNotificationEvent(ctx, ev, []string{"webhook", "wecom", "smtp"}); err != nil {
		t.Fatalf("SaveNotificationEvent: %v", err)
	}

	if err := st.EnsureNotificationSettingsV2(ctx, cipher); err != nil {
		t.Fatalf("EnsureNotificationSettingsV2: %v", err)
	}

	// Verify global settings migrated.
	global, err := st.GetNotificationGlobalSettings(ctx)
	if err != nil {
		t.Fatalf("GetNotificationGlobalSettings: %v", err)
	}
	if global.SchemaVersion != 2 || !global.Enabled || !global.Events["task_error"] || global.Events["remote_error"] {
		t.Fatalf("unexpected migrated global settings: %+v", global)
	}

	// Verify channels migrated with exact legacy IDs, deterministic order, and nil Events (inherit).
	channels, err := st.ListNotificationChannels(ctx, cipher)
	if err != nil {
		t.Fatalf("ListNotificationChannels: %v", err)
	}
	if len(channels) != 3 {
		t.Fatalf("got %d channels, want 3: %+v", len(channels), channels)
	}

	if ch := channels[0]; ch.ID != "webhook" || ch.Type != "webhook" || ch.Name != "Webhook" || !ch.Enabled ||
		ch.SortOrder != 0 || ch.ProxyURL != "" || ch.Events != nil ||
		ch.Config["method"] != "POST" || ch.Secrets["url"] != "https://hooks.example.com/notify" {
		t.Fatalf("unexpected webhook channel: %+v", ch)
	}
	if ch := channels[1]; ch.ID != "wecom" || ch.Type != "wecom" || ch.Name != "企业微信机器人" || ch.Enabled ||
		ch.SortOrder != 1 || ch.ProxyURL != "direct" || ch.Events != nil ||
		ch.Config["msg_type"] != "text" || ch.Secrets["webhook_url"] != "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=secret" {
		t.Fatalf("unexpected wecom channel: %+v", ch)
	}
	if ch := channels[2]; ch.ID != "smtp" || ch.Type != "smtp" || ch.Name != "SMTP 邮件" || !ch.Enabled ||
		ch.SortOrder != 2 || ch.ProxyURL != "" || ch.Events != nil ||
		ch.Config["address"] != "smtp.example.com:465" || ch.Config["username"] != "bot@example.com" ||
		ch.Config["sender"] != "OpenSync <bot@example.com>" || ch.Config["recipient"] != "ops@example.com" ||
		ch.Config["tls_mode"] != "auto" || ch.Secrets["password"] != "smtp-secret-pass" {
		t.Fatalf("unexpected smtp channel: %+v", ch)
	}

	// Verify pending deliveries remain intact for legacy channel IDs.
	counts, err := st.CountPendingNotificationDeliveriesByChannel(ctx)
	if err != nil {
		t.Fatalf("CountPendingNotificationDeliveriesByChannel: %v", err)
	}
	if counts["webhook"] != 1 || counts["wecom"] != 1 || counts["smtp"] != 1 {
		t.Fatalf("unexpected pending counts after migration: %+v", counts)
	}

	// Verify automatic_backup and manual_export rows were untouched.
	gotBackup, err := st.GetAutomaticBackupSettings(ctx)
	if err != nil {
		t.Fatalf("GetAutomaticBackupSettings: %v", err)
	}
	if !gotBackup.Enabled || gotBackup.Path != "/mnt/backups" || gotBackup.IntervalHours != 12 || gotBackup.Retain != 5 {
		t.Fatalf("automatic_backup modified: %+v", gotBackup)
	}
	gotExport, err := st.GetConfigExportStatus(ctx)
	if err != nil {
		t.Fatalf("GetConfigExportStatus: %v", err)
	}
	if gotExport != exportStatus {
		t.Fatalf("manual_export modified: got %+v want %+v", gotExport, exportStatus)
	}

	// Delete a channel and verify a second EnsureNotificationSettingsV2 is a safe no-op.
	if err := st.DeleteNotificationChannel(ctx, "wecom"); err != nil {
		t.Fatalf("DeleteNotificationChannel: %v", err)
	}
	if err := st.EnsureNotificationSettingsV2(ctx, cipher); err != nil {
		t.Fatalf("second EnsureNotificationSettingsV2: %v", err)
	}
	channels, err = st.ListNotificationChannels(ctx, cipher)
	if err != nil {
		t.Fatalf("ListNotificationChannels after rerun: %v", err)
	}
	if len(channels) != 2 {
		t.Fatalf("expected 2 channels after idempotent rerun, got %d", len(channels))
	}
}

func TestNotificationChannelCRUDAndEventsSemantics(t *testing.T) {
	ctx := context.Background()
	st, cipher := openNotificationV2TestStore(t)

	// Empty list returns non-nil slice.
	empty, err := st.ListNotificationChannels(ctx, cipher)
	if err != nil {
		t.Fatalf("ListNotificationChannels empty: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", empty)
	}

	// Missing Get/Update/Delete return sql.ErrNoRows.
	if _, err := st.GetNotificationChannel(ctx, cipher, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("Get missing err = %v, want sql.ErrNoRows", err)
	}
	if err := st.UpdateNotificationChannel(ctx, cipher, NotificationChannelRecord{ID: "missing"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("Update missing err = %v, want sql.ErrNoRows", err)
	}
	if err := st.DeleteNotificationChannel(ctx, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("Delete missing err = %v, want sql.ErrNoRows", err)
	}

	chInherit := NotificationChannelRecord{
		ID:        "ch-inherit",
		Name:      "Inherit",
		Type:      "webhook",
		Enabled:   true,
		Config:    map[string]string{"method": "POST"},
		Secrets:   map[string]string{"url": "https://example.com/a", "empty": ""},
		Events:    nil, // inherit global
		SortOrder: 20,
	}
	chEmptyOverride := NotificationChannelRecord{
		ID:        "ch-empty",
		Name:      "Empty Override",
		Type:      "webhook",
		Enabled:   true,
		Config:    nil,
		Secrets:   map[string]string{"url": ""}, // all empty -> NULL blob
		Events:    map[string]bool{},            // custom empty override (distinct from nil)
		SortOrder: 10,
	}
	chCustom := NotificationChannelRecord{
		ID:        "ch-custom",
		Name:      "Custom",
		Type:      "wecom",
		Enabled:   false,
		Config:    map[string]string{"msg_type": "text"},
		Secrets:   map[string]string{"webhook_url": "https://qyapi.example.com/hook"},
		Events:    map[string]bool{"capacity": true},
		ProxyURL:  "direct",
		SortOrder: 10,
		CreatedAt: 100,
		UpdatedAt: 100,
	}

	for _, ch := range []NotificationChannelRecord{chInherit, chEmptyOverride, chCustom} {
		if err := st.CreateNotificationChannel(ctx, cipher, ch); err != nil {
			t.Fatalf("CreateNotificationChannel(%s): %v", ch.ID, err)
		}
	}

	// Verify secrets_enc is NULL when all secret values are empty and ciphertext otherwise.
	var emptyBlob, inheritBlob []byte
	if err := st.readDB.QueryRowContext(ctx, `SELECT secrets_enc FROM notification_channels WHERE id='ch-empty'`).Scan(&emptyBlob); err != nil {
		t.Fatal(err)
	}
	if emptyBlob != nil {
		t.Fatalf("expected NULL secrets_enc for empty secrets, got %v", emptyBlob)
	}
	if err := st.readDB.QueryRowContext(ctx, `SELECT secrets_enc FROM notification_channels WHERE id='ch-inherit'`).Scan(&inheritBlob); err != nil {
		t.Fatal(err)
	}
	if len(inheritBlob) == 0 || bytes.Contains(inheritBlob, []byte("https://example.com/a")) {
		t.Fatalf("expected encrypted secrets_enc blob, got %q", inheritBlob)
	}

	// Ordering: sort_order ASC, created_at ASC, id ASC -> ch-custom (10,100), ch-empty (10,now), ch-inherit (20,now).
	list, err := st.ListNotificationChannels(ctx, cipher)
	if err != nil {
		t.Fatalf("ListNotificationChannels: %v", err)
	}
	if len(list) != 3 || list[0].ID != "ch-custom" || list[1].ID != "ch-empty" || list[2].ID != "ch-inherit" {
		t.Fatalf("unexpected channel order: %+v", list)
	}
	if list[0].Events == nil || !list[0].Events["capacity"] {
		t.Fatalf("expected custom events override, got %#v", list[0].Events)
	}
	if list[1].Events == nil || len(list[1].Events) != 0 {
		t.Fatalf("expected non-nil empty events override, got %#v", list[1].Events)
	}
	if list[1].Config == nil || list[1].Secrets == nil {
		t.Fatalf("expected non-nil config and secrets maps, got %#v %#v", list[1].Config, list[1].Secrets)
	}
	if list[2].Events != nil {
		t.Fatalf("expected nil events (inherit), got %#v", list[2].Events)
	}
	if list[2].Secrets["url"] != "https://example.com/a" || list[2].Secrets["empty"] != "" {
		t.Fatalf("unexpected decrypted secrets: %#v", list[2].Secrets)
	}

	// Record health then update config; health fields and created_at must remain intact.
	if err := st.RecordNotificationChannelHealth(ctx, "ch-custom", true, "", 200); err != nil {
		t.Fatalf("RecordNotificationChannelHealth success: %v", err)
	}
	chCustom.Name = "Custom Renamed"
	chCustom.Enabled = true
	chCustom.Events = nil
	if err := st.UpdateNotificationChannel(ctx, cipher, chCustom); err != nil {
		t.Fatalf("UpdateNotificationChannel: %v", err)
	}
	got, err := st.GetNotificationChannel(ctx, cipher, "ch-custom")
	if err != nil {
		t.Fatalf("GetNotificationChannel: %v", err)
	}
	if got.Name != "Custom Renamed" || !got.Enabled || got.Events != nil || got.LastSuccessAt != 200 || got.CreatedAt != 100 {
		t.Fatalf("unexpected updated channel: %+v", got)
	}

	// Delete cleans pending deliveries (due_at > 0) while retaining completed deliveries (due_at == 0).
	evPending := NotificationEvent{ID: "ev-p", EventType: "task_error", EventKey: "k1", Title: "P", Message: "m", Status: "open"}
	evDone := NotificationEvent{ID: "ev-d", EventType: "task_error", EventKey: "k2", Title: "D", Message: "m", Status: "open"}
	if err := st.SaveNotificationEvent(ctx, evPending, []string{"ch-custom"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveNotificationEvent(ctx, evDone, []string{"ch-custom"}); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishNotificationDelivery(ctx, NotificationDelivery{EventID: "ev-d", Channel: "ch-custom", Phase: "open"}, 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteNotificationChannel(ctx, "ch-custom"); err != nil {
		t.Fatalf("DeleteNotificationChannel: %v", err)
	}
	var pendingCnt, doneCnt int
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_deliveries WHERE event_id='ev-p' AND channel='ch-custom'`).Scan(&pendingCnt); err != nil {
		t.Fatal(err)
	}
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_deliveries WHERE event_id='ev-d' AND channel='ch-custom'`).Scan(&doneCnt); err != nil {
		t.Fatal(err)
	}
	if pendingCnt != 0 || doneCnt != 1 {
		t.Fatalf("pendingCnt=%d doneCnt=%d, want 0 and 1", pendingCnt, doneCnt)
	}
}

func TestNotificationHealthAndDeliveryHelpers(t *testing.T) {
	ctx := context.Background()
	st, cipher := openNotificationV2TestStore(t)

	if err := st.CreateNotificationChannel(ctx, cipher, NotificationChannelRecord{
		ID: "ch1", Name: "CH1", Type: "webhook", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	if err := st.RecordNotificationChannelHealth(ctx, "ch1", true, "", 1000); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordNotificationChannelHealth(ctx, "ch1", false, "timeout", 1010); err != nil {
		t.Fatal(err)
	}
	ch, err := st.GetNotificationChannel(ctx, cipher, "ch1")
	if err != nil {
		t.Fatal(err)
	}
	if ch.LastSuccessAt != 1000 || ch.LastErrorAt != 1010 || ch.LastError != "timeout" {
		t.Fatalf("unexpected health after error: %+v", ch)
	}

	if err := st.RecordNotificationChannelHealth(ctx, "ch1", true, "", 0); err != nil {
		t.Fatal(err)
	}
	ch, err = st.GetNotificationChannel(ctx, cipher, "ch1")
	if err != nil {
		t.Fatal(err)
	}
	if ch.LastSuccessAt < 1010 || ch.LastErrorAt != 0 || ch.LastError != "" {
		t.Fatalf("unexpected health after recovery: %+v", ch)
	}

	// Create 3 events across 2 channels:
	// - ev1 on ch1: pending (due_at > 0, no error)
	// - ev2 on ch1: exhausted failure (due_at = 0, last_error = "500")
	// - ev3 on ch2: succeeded (due_at = 0, last_error = "")
	// - ev4 on ch2: retrying failure (due_at > 0, last_error = "502")
	for _, item := range []struct {
		ev       NotificationEvent
		channels []string
	}{
		{NotificationEvent{ID: "ev1", EventType: "task_error", EventKey: "k1", Title: "Pending", Message: "m1", Status: "open"}, []string{"ch1"}},
		{NotificationEvent{ID: "ev2", EventType: "remote_error", EventKey: "k2", Title: "Failed", Message: "m2", Status: "open"}, []string{"ch1"}},
		{NotificationEvent{ID: "ev3", EventType: "capacity", EventKey: "k3", Title: "Done", Message: "m3", Status: "open"}, []string{"ch2"}},
		{NotificationEvent{ID: "ev4", EventType: "task_error", EventKey: "k4", Title: "Retrying", Message: "m4", Status: "open"}, []string{"ch2"}},
	} {
		if err := st.SaveNotificationEvent(ctx, item.ev, item.channels); err != nil {
			t.Fatal(err)
		}
	}
	futureDue := time.Now().Unix() + 3600
	if err := st.FinishNotificationDelivery(ctx, NotificationDelivery{EventID: "ev1", Channel: "ch1", Phase: "open"}, futureDue, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishNotificationDelivery(ctx, NotificationDelivery{EventID: "ev2", Channel: "ch1", Phase: "open"}, 0, "HTTP 500"); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishNotificationDelivery(ctx, NotificationDelivery{EventID: "ev3", Channel: "ch2", Phase: "open"}, 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishNotificationDelivery(ctx, NotificationDelivery{EventID: "ev4", Channel: "ch2", Phase: "open"}, futureDue+10, "HTTP 502"); err != nil {
		t.Fatal(err)
	}

	counts, err := st.CountPendingNotificationDeliveriesByChannel(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts["ch1"] != 1 || counts["ch2"] != 1 {
		t.Fatalf("unexpected pending counts: %+v", counts)
	}

	deliveries, err := st.ListNotificationDeliveries(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 3 {
		t.Fatalf("got %d deliveries, want 3: %+v", len(deliveries), deliveries)
	}
	// Pending rows ordered first by due_at ASC, failed last.
	if deliveries[0].EventID != "ev1" || deliveries[1].EventID != "ev4" || deliveries[2].EventID != "ev2" {
		t.Fatalf("unexpected delivery order: %+v", deliveries)
	}

	// Retry single item (ev2).
	n, err := st.RetryNotificationDeliveries(ctx, "ev2", "ch1", "open")
	if err != nil || n != 1 {
		t.Fatalf("Retry single = %d, err = %v", n, err)
	}
	// Retry by channel (ch2) hits only ev4 (not succeeded ev3).
	n, err = st.RetryNotificationDeliveries(ctx, "", "ch2", "")
	if err != nil || n != 1 {
		t.Fatalf("Retry channel = %d, err = %v", n, err)
	}
	// Retry all hits ev1, ev2, ev4 (3 total, not ev3).
	n, err = st.RetryNotificationDeliveries(ctx, "", "", "")
	if err != nil || n != 3 {
		t.Fatalf("Retry all = %d, err = %v", n, err)
	}

	// Clear failed records clears ev2 and ev4 (last_error <> ''), leaves ev1 pending.
	cleared, err := st.ClearFailedNotificationDeliveries(ctx)
	if err != nil || cleared != 2 {
		t.Fatalf("ClearFailed = %d, err = %v", cleared, err)
	}
	deliveries, err = st.ListNotificationDeliveries(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 1 || deliveries[0].EventID != "ev1" {
		t.Fatalf("expected only ev1 remaining after clear, got %+v", deliveries)
	}
}

func TestImportConfigWithNotificationsCrossCipherAndRollback(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	srcStore, err := Open(ctx, filepath.Join(srcDir, "src.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer srcStore.Close()
	srcCipher, err := config.LoadOrCreateCipher(filepath.Join(srcDir, "src.key"))
	if err != nil {
		t.Fatal(err)
	}

	dstDir := t.TempDir()
	dstStore, err := Open(ctx, filepath.Join(dstDir, "dst.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dstStore.Close()
	dstCipher, err := config.LoadOrCreateCipher(filepath.Join(dstDir, "dst.key"))
	if err != nil {
		t.Fatal(err)
	}

	// Prepare source notification bundle encrypted with srcCipher.
	if err := srcStore.SaveNotificationGlobalSettings(ctx, NotificationGlobalSettings{
		Enabled: true,
		Events:  map[string]bool{"task_error": true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := srcStore.CreateNotificationChannel(ctx, srcCipher, NotificationChannelRecord{
		ID:      "src-ch-1",
		Name:    "Restored Webhook",
		Type:    "webhook",
		Enabled: true,
		Config:  map[string]string{"method": "POST"},
		Secrets: map[string]string{"url": "https://restored.example.com/hook"},
		Events:  map[string]bool{"task_error": true},
	}); err != nil {
		t.Fatal(err)
	}
	srcGlobal, err := srcStore.GetNotificationGlobalSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	srcChannels, err := srcStore.ListNotificationChannels(ctx, srcCipher)
	if err != nil {
		t.Fatal(err)
	}

	// Seed destination store with existing channel, pending+done delivery, and automatic_backup.
	if err := dstStore.SaveAutomaticBackupSettings(ctx, AutomaticBackupSettings{
		Enabled: true, Path: "/dst/backups", IntervalHours: 6, Retain: 3,
	}); err != nil {
		t.Fatal(err)
	}
	if err := dstStore.CreateNotificationChannel(ctx, dstCipher, NotificationChannelRecord{
		ID:      "old-ch",
		Name:    "Old Channel",
		Type:    "wecom",
		Enabled: true,
		Secrets: map[string]string{"webhook_url": "https://old.example.com/hook"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := dstStore.SaveNotificationEvent(ctx, NotificationEvent{
		ID: "dst-ev-pending", EventType: "task_error", EventKey: "p", Title: "P", Message: "m", Status: "open",
	}, []string{"old-ch"}); err != nil {
		t.Fatal(err)
	}
	if err := dstStore.SaveNotificationEvent(ctx, NotificationEvent{
		ID: "dst-ev-done", EventType: "task_error", EventKey: "d", Title: "D", Message: "m", Status: "open",
	}, []string{"old-ch"}); err != nil {
		t.Fatal(err)
	}
	if err := dstStore.FinishNotificationDelivery(ctx, NotificationDelivery{
		EventID: "dst-ev-done", Channel: "old-ch", Phase: "open",
	}, 0, ""); err != nil {
		t.Fatal(err)
	}

	// First attempt fails due to duplicate channel ID -> entire transaction must roll back.
	badBundle := &NotificationBackupBundle{
		Global: NotificationGlobalSettings{Enabled: false, Events: map[string]bool{"capacity": true}},
		Channels: []NotificationChannelRecord{
			{ID: "dup", Name: "Dup1", Type: "webhook", Enabled: true},
			{ID: "dup", Name: "Dup2", Type: "webhook", Enabled: true},
		},
	}
	err = dstStore.ImportConfigWithNotifications(ctx, dstCipher, []Remote{
		{ID: "rem-rollback", Name: "Rollback", Driver: "webdav", Config: map[string]string{"url": "https://x.test"}},
	}, nil, nil, nil, badBundle)
	if err == nil {
		t.Fatal("expected error for duplicate notification channel ID")
	}

	// Confirm rollback kept dst state intact.
	remotes, err := dstStore.ListRemotes(ctx, dstCipher)
	if err != nil || len(remotes) != 0 {
		t.Fatalf("expected 0 remotes after rollback, got %d err=%v", len(remotes), err)
	}
	dstChannels, err := dstStore.ListNotificationChannels(ctx, dstCipher)
	if err != nil || len(dstChannels) != 1 || dstChannels[0].ID != "old-ch" {
		t.Fatalf("expected old-ch preserved after rollback, got %+v err=%v", dstChannels, err)
	}
	counts, err := dstStore.CountPendingNotificationDeliveriesByChannel(ctx)
	if err != nil || counts["old-ch"] != 1 {
		t.Fatalf("expected pending delivery preserved after rollback, got %+v err=%v", counts, err)
	}

	// Valid cross-cipher import succeeds atomically.
	bundle := &NotificationBackupBundle{Global: srcGlobal, Channels: srcChannels}
	if err := dstStore.ImportConfigWithNotifications(ctx, dstCipher, []Remote{
		{ID: "rem-ok", Name: "OK", Driver: "webdav", Config: map[string]string{"url": "https://ok.test"}},
	}, nil, nil, nil, bundle); err != nil {
		t.Fatalf("ImportConfigWithNotifications: %v", err)
	}

	// Decrypt succeeds with dstCipher and fails with srcCipher.
	restored, err := dstStore.ListNotificationChannels(ctx, dstCipher)
	if err != nil {
		t.Fatalf("ListNotificationChannels dstCipher: %v", err)
	}
	if len(restored) != 1 || restored[0].ID != "src-ch-1" || restored[0].Secrets["url"] != "https://restored.example.com/hook" {
		t.Fatalf("unexpected restored channels: %+v", restored)
	}
	if _, err := dstStore.ListNotificationChannels(ctx, srcCipher); err == nil {
		t.Fatal("expected srcCipher to fail decrypting channel re-encrypted with dstCipher")
	}

	// Pending delivery cleared, completed delivery retained, automatic_backup preserved.
	var pendingCnt, doneCnt int
	if err := dstStore.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_deliveries WHERE due_at > 0`).Scan(&pendingCnt); err != nil {
		t.Fatal(err)
	}
	if err := dstStore.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_deliveries WHERE event_id='dst-ev-done'`).Scan(&doneCnt); err != nil {
		t.Fatal(err)
	}
	if pendingCnt != 0 || doneCnt != 1 {
		t.Fatalf("pendingCnt=%d doneCnt=%d, want 0 and 1", pendingCnt, doneCnt)
	}
	backup, err := dstStore.GetAutomaticBackupSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !backup.Enabled || backup.Path != "/dst/backups" || backup.IntervalHours != 6 || backup.Retain != 3 {
		t.Fatalf("automatic_backup altered by import: %+v", backup)
	}
	gotGlobal, err := dstStore.GetNotificationGlobalSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if gotGlobal.SchemaVersion != 2 || !gotGlobal.Enabled || !gotGlobal.Events["task_error"] {
		t.Fatalf("unexpected restored global settings: %+v", gotGlobal)
	}

	// Calling ImportConfig with nil bundle leaves notifications untouched.
	if err := dstStore.ImportConfig(ctx, dstCipher, nil, nil, nil, nil); err != nil {
		t.Fatalf("ImportConfig nil bundle: %v", err)
	}
	afterNil, err := dstStore.ListNotificationChannels(ctx, dstCipher)
	if err != nil || len(afterNil) != 1 || afterNil[0].ID != "src-ch-1" {
		t.Fatalf("ImportConfig changed notifications: %+v err=%v", afterNil, err)
	}
}
