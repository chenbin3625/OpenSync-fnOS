package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
)

type TaskHealthMetrics struct {
	LastSuccessAt  int64
	FirstRunAt     int64
	Failures       int
	Conflicts      int
	PendingActions int
	LatestStatus   string
	LatestError    string
}

// readHealthMetricsSQL aggregates per-task health in one pass over the
// non-retry terminal runs. It intentionally avoids correlated subqueries:
// previously a per-row scalar subquery over sync_runs made this query O(N^2),
// pegging a core when the 30-second notification loop polled it against large
// run histories. The trailing failure streak is bounded by the newest
// success/circuit_open run, which the window's failure_end already finds.
const readHealthMetricsSQL = `
		WITH recent AS (
			SELECT r.task_id, r.status, r.error_summary,
				ROW_NUMBER() OVER (PARTITION BY r.task_id ORDER BY r.rowid DESC) AS position
			FROM sync_runs r
			WHERE r.trigger_type <> 'file_retry'
			  AND r.status IN ('success', 'failed', 'partial', 'circuit_open')
			  AND r.finished_at > 0
		), runs AS (
			SELECT task_id, MIN(CASE WHEN status NOT IN ('failed','partial') THEN position END) AS failure_end,
				COUNT(*) AS number, MAX(CASE WHEN position=1 THEN status END) AS latest,
				MAX(CASE WHEN position=1 THEN error_summary END) AS latest_error
			FROM recent GROUP BY task_id
		), conflict_counts AS (
			SELECT task_id, COUNT(*) AS number FROM conflicts WHERE status IN ('open','resolving') GROUP BY task_id
		), action_counts AS (
			SELECT a.task_id, COUNT(*) AS number FROM sync_actions a JOIN sync_runs r ON r.id=a.run_id
			WHERE a.state IN ('pending','running')
			  AND (r.status='running' OR (r.status='cancelled' AND a.state='pending' AND a.progress_json<>''))
			GROUP BY a.task_id
		)
		SELECT t.id, COALESCE(last.finished_at,0), COALESCE(first_run.finished_at,0), COALESCE(r.failure_end-1,r.number,0),
			COALESCE(c.number,0), COALESCE(a.number,0), COALESCE(r.latest,''), COALESCE(r.latest_error,'')
		FROM sync_tasks t LEFT JOIN runs r ON r.task_id=t.id LEFT JOIN task_last_success last ON last.task_id=t.id
		LEFT JOIN task_first_run first_run ON first_run.task_id=t.id
		LEFT JOIN conflict_counts c ON c.task_id=t.id LEFT JOIN action_counts a ON a.task_id=t.id`

func (s *Store) ReadHealthMetrics(ctx context.Context) (map[string]TaskHealthMetrics, error) {
	rows, err := s.readDB.QueryContext(ctx, readHealthMetricsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]TaskHealthMetrics)
	for rows.Next() {
		var id string
		var m TaskHealthMetrics
		if err := rows.Scan(&id, &m.LastSuccessAt, &m.FirstRunAt, &m.Failures, &m.Conflicts, &m.PendingActions, &m.LatestStatus, &m.LatestError); err != nil {
			return nil, err
		}
		result[id] = m
	}
	return result, rows.Err()
}

// NotificationEvent is a durable user-visible alert. event_type/event_key are
// unique so repeated scheduler observations update one alert instead of spamming.
type NotificationEvent struct {
	ID        string `json:"id"`
	EventType string `json:"event_type"`
	EventKey  string `json:"event_key"`
	Title     string `json:"title"`
	Message   string `json:"message"`
	Status    string `json:"status"`
	RemoteID  string `json:"remote_id,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
	ReadAt    int64  `json:"read_at,omitempty"`
}

// SaveNotificationEvent records a new episode or resolves the current one. Delivery
// jobs are committed with the transition, so they survive a service restart.
func (s *Store) SaveNotificationEvent(ctx context.Context, event NotificationEvent, channels []string) error {
	now := time.Now().Unix()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id string
	phase := event.Status
	if phase == "resolved" {
		err = tx.QueryRowContext(ctx, `UPDATE notification_events SET status='resolved', updated_at=?
			WHERE event_type=? AND event_key=? AND status='open' RETURNING id`, now, event.EventType, event.EventKey).Scan(&id)
	} else {
		if phase == "summary" {
			// A deterministic daily ID also deduplicates after a restart.
			res, execErr := tx.ExecContext(ctx, `INSERT INTO notification_events(id,event_type,event_key,title,message,status,created_at,updated_at)
				VALUES(?,?,?,?,?,'summary',?,?) ON CONFLICT(id) DO NOTHING`, event.ID, event.EventType, event.EventKey, event.Title, event.Message, now, now)
			if execErr != nil {
				return execErr
			}
			affected, affErr := res.RowsAffected()
			if affErr != nil {
				return affErr
			}
			if affected == 0 {
				return nil
			}
			id = event.ID
		} else {
			phase = "open"
			err = tx.QueryRowContext(ctx, `INSERT INTO notification_events(id,event_type,event_key,title,message,remote_id,task_id,created_at,updated_at)
				VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(event_type,event_key) WHERE status='open' DO NOTHING RETURNING id`,
				event.ID, event.EventType, event.EventKey, event.Title, event.Message, event.RemoteID, event.TaskID, now, now).Scan(&id)
			if err == sql.ErrNoRows {
				_, err = tx.ExecContext(ctx, `UPDATE notification_events SET title=?, message=?, updated_at=?
					WHERE event_type=? AND event_key=? AND status='open' AND (title<>? OR message<>?)`,
					event.Title, event.Message, now, event.EventType, event.EventKey, event.Title, event.Message)
				if err != nil {
					return err
				}
				return tx.Commit()
			}
		}
	}
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	for _, channel := range channels {
		if phase == "resolved" {
			// Recovery follows the original delivery and uses the same subscription.
			if _, err := tx.ExecContext(ctx, `INSERT INTO notification_deliveries(event_id,channel,phase,due_at)
				SELECT event_id,channel,'resolved',? FROM notification_deliveries WHERE event_id=? AND channel=? AND phase='open'
				ON CONFLICT DO NOTHING`, now, id, channel); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO notification_deliveries(event_id,channel,phase,due_at)
			VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, id, channel, phase, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const notificationEventColumns = `id,event_type,event_key,title,message,status,remote_id,task_id,created_at,updated_at,read_at`

// ListNotificationEvents returns newest events, optionally limited to open ones.
func (s *Store) ListNotificationEvents(ctx context.Context, openOnly bool, limit int) ([]NotificationEvent, error) {
	query := `SELECT ` + notificationEventColumns + ` FROM notification_events`
	if openOnly {
		query += ` WHERE status = 'open'`
	}
	return s.listNotificationEvents(ctx, query+` ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
}

// ListCenterNotifications keeps the same set of actionable events in both tabs.
// Filter before limiting history so routine messages cannot crowd out recoveries.
func (s *Store) ListCenterNotifications(ctx context.Context, resolved bool) ([]NotificationEvent, error) {
	const query = `SELECT ` + notificationEventColumns + ` FROM notification_events
		WHERE event_type IN ('credential_expired','credential_expiring','remote_error','conflicts',
			'circuit_open','capacity','task_error','backup_failed')`
	if resolved {
		return s.listNotificationEvents(ctx, query+` AND status='resolved' ORDER BY updated_at DESC, id DESC LIMIT ?`, 200)
	}
	return s.listNotificationEvents(ctx, query+` AND status='open' ORDER BY created_at DESC, id DESC LIMIT ?`, -1)
}

func (s *Store) listNotificationEvents(ctx context.Context, query string, limit int) ([]NotificationEvent, error) {
	rows, err := s.readDB.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("list notification events: %w", err)
	}
	defer rows.Close()
	events := make([]NotificationEvent, 0)
	for rows.Next() {
		var event NotificationEvent
		if err := rows.Scan(&event.ID, &event.EventType, &event.EventKey, &event.Title, &event.Message, &event.Status, &event.RemoteID, &event.TaskID, &event.CreatedAt, &event.UpdatedAt, &event.ReadAt); err != nil {
			return nil, fmt.Errorf("scan notification event: %w", err)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// MarkNotificationEventsRead acknowledges alerts without deleting their history.
func (s *Store) MarkNotificationEventsRead(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	now := time.Now().Unix()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for start := 0; start < len(ids); start += batchDeleteChunkSize {
		end := min(start+batchDeleteChunkSize, len(ids))
		chunk := ids[start:end]
		args := make([]any, 0, 1+len(chunk))
		args = append(args, now)
		for _, id := range chunk {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE notification_events SET read_at = ? WHERE read_at = 0 AND id IN (`+placeholders(len(chunk))+`);`,
			args...); err != nil {
			return fmt.Errorf("mark notification events read: %w", err)
		}
	}
	return tx.Commit()
}

type NotificationDelivery struct {
	EventID, Channel, Phase, EventType, Title, Message string
	Attempts                                           int
}

func (s *Store) DueNotificationDeliveries(ctx context.Context, now int64) ([]NotificationDelivery, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT d.event_id,d.channel,d.phase,e.event_type,e.title,e.message,d.attempts
		FROM notification_deliveries d JOIN notification_events e ON e.id=d.event_id
		WHERE d.due_at BETWEEN 1 AND ?
		AND (d.phase != 'resolved' OR NOT EXISTS (
			SELECT 1 FROM notification_deliveries first
			WHERE first.event_id=d.event_id AND first.channel=d.channel AND first.phase='open' AND first.due_at>0
		))
		ORDER BY d.due_at LIMIT 24`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []NotificationDelivery
	for rows.Next() {
		var row NotificationDelivery
		if err := rows.Scan(&row.EventID, &row.Channel, &row.Phase, &row.EventType, &row.Title, &row.Message, &row.Attempts); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (s *Store) FinishNotificationDelivery(ctx context.Context, d NotificationDelivery, dueAt int64, failure string) error {
	_, err := s.writeDB.ExecContext(ctx, `UPDATE notification_deliveries SET due_at=?,attempts=attempts+1,last_error=?
		WHERE event_id=? AND channel=? AND phase=?`, dueAt, failure, d.EventID, d.Channel, d.Phase)
	return err
}

// NotificationSettings stores channel configuration as a single JSON object.
func (s *Store) GetNotificationSettings(ctx context.Context) (string, error) {
	var value string
	err := s.readDB.QueryRowContext(ctx, `SELECT value_json FROM notification_settings WHERE key='global'`).Scan(&value)
	if err == sql.ErrNoRows {
		return `{"enabled":false,"events":{}}`, nil
	}
	if err != nil {
		return "", fmt.Errorf("get notification settings: %w", err)
	}
	return value, nil
}

func (s *Store) SaveNotificationSettings(ctx context.Context, value string) error {
	_, err := s.writeDB.ExecContext(ctx, `
		INSERT INTO notification_settings(key,value_json,updated_at) VALUES('global',?,?)
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, updated_at=excluded.updated_at
	`, value, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("save notification settings: %w", err)
	}
	return nil
}

type AutomaticBackupSettings struct {
	Enabled           bool   `json:"enabled"`
	Path              string `json:"path"`
	IntervalHours     int    `json:"interval_hours"`
	Retain            int    `json:"retain"`
	PassphraseEnc     string `json:"passphrase_enc,omitempty"`
	LastSuccessAt     int64  `json:"last_success_at"`
	LastError         string `json:"last_error,omitempty"`
	LastAttemptAt     int64  `json:"last_attempt_at,omitempty"`
	ConfigFingerprint string `json:"config_fingerprint,omitempty"`
}

type ConfigExportStatus struct {
	ExportedAt      int64  `json:"exported_at"`
	IncludeSettings bool   `json:"include_settings"`
	Fingerprint     string `json:"fingerprint"`
}

func (s *Store) GetConfigExportStatus(ctx context.Context) (ConfigExportStatus, error) {
	var result ConfigExportStatus
	var raw string
	err := s.readDB.QueryRowContext(ctx, `SELECT value_json FROM notification_settings WHERE key='manual_export'`).Scan(&raw)
	if err == sql.ErrNoRows {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	err = json.Unmarshal([]byte(raw), &result)
	return result, err
}

func (s *Store) SaveConfigExportStatus(ctx context.Context, status ConfigExportStatus) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	_, err = s.writeDB.ExecContext(ctx, `INSERT INTO notification_settings(key,value_json,updated_at) VALUES('manual_export',?,?)
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, updated_at=excluded.updated_at
		WHERE excluded.updated_at >= notification_settings.updated_at`, string(raw), status.ExportedAt)
	return err
}

var ErrBackupPathConflict = errors.New("自动备份目录不能与同步目录相同或互相包含")

func (s *Store) GetAutomaticBackupSettings(ctx context.Context) (AutomaticBackupSettings, error) {
	return readAutomaticBackupSettings(ctx, s.readDB)
}

func readAutomaticBackupSettings(ctx context.Context, db remoteQuerier) (AutomaticBackupSettings, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value_json FROM notification_settings WHERE key='automatic_backup'`).Scan(&raw)
	if err == sql.ErrNoRows {
		return AutomaticBackupSettings{IntervalHours: 24, Retain: 7}, nil
	}
	if err != nil {
		return AutomaticBackupSettings{}, err
	}
	var settings AutomaticBackupSettings
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return AutomaticBackupSettings{}, err
	}
	if settings.IntervalHours < 1 {
		settings.IntervalHours = 24
	}
	if settings.Retain < 1 {
		settings.Retain = 7
	}
	return settings, nil
}

func (s *Store) SaveAutomaticBackupSettings(ctx context.Context, settings AutomaticBackupSettings) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if settings.Enabled {
		if err := validateBackupPath(ctx, tx, settings.Path); err != nil {
			return err
		}
	}
	if err := saveAutomaticBackupSettings(ctx, tx, settings); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ValidateBackupPath(ctx context.Context, path string) error {
	return validateBackupPath(ctx, s.readDB, path)
}

func validateBackupPath(ctx context.Context, db taskPathReader, path string) error {
	rows, err := db.QueryContext(ctx, "SELECT local_path FROM sync_tasks")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var local string
		if err := rows.Scan(&local); err != nil {
			return err
		}
		if CheckLocalPathConflict(path, local) != PathConflictNone {
			return ErrBackupPathConflict
		}
	}
	return rows.Err()
}

func saveAutomaticBackupSettings(ctx context.Context, db sqlExecer, settings AutomaticBackupSettings) error {
	if settings.IntervalHours < 1 {
		settings.IntervalHours = 24
	}
	if settings.Retain < 1 {
		settings.Retain = 7
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO notification_settings(key,value_json,updated_at) VALUES('automatic_backup',?,?)
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, updated_at=excluded.updated_at
	`, string(raw), time.Now().Unix())
	return err
}

func EncryptAutomaticBackupPassphrase(cipher *config.Cipher, passphrase string) (string, error) {
	if passphrase == "" {
		return "", nil
	}
	if cipher == nil {
		return "", errors.New("cipher is required to encrypt backup passphrase")
	}
	enc, err := cipher.Encrypt([]byte(passphrase))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(enc), nil
}

func DecryptAutomaticBackupPassphrase(cipher *config.Cipher, encoded string) (string, error) {
	if encoded == "" {
		return "", nil
	}
	if cipher == nil {
		return "", errors.New("cipher is required to decrypt backup passphrase")
	}
	enc, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	plain, err := cipher.Decrypt(enc)
	if err != nil {
		return "", err
	}
	defer clear(plain)
	return string(plain), nil
}

type AutomaticBackup struct {
	ID        string `json:"id"`
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	Checksum  string `json:"checksum"`
	CreatedAt int64  `json:"created_at"`
}

func (s *Store) RecordAutomaticBackup(ctx context.Context, backup AutomaticBackup, settings AutomaticBackupSettings) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO automatic_backups(id,path,size_bytes,checksum,created_at) VALUES(?,?,?,?,?)`, backup.ID, backup.Path, backup.SizeBytes, backup.Checksum, backup.CreatedAt); err != nil {
		return err
	}
	if err := saveAutomaticBackupSettings(ctx, tx, settings); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ListAutomaticBackups(ctx context.Context, limit int) ([]AutomaticBackup, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT id,path,size_bytes,checksum,created_at FROM automatic_backups ORDER BY created_at DESC,id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]AutomaticBackup, 0)
	for rows.Next() {
		var backup AutomaticBackup
		if err := rows.Scan(&backup.ID, &backup.Path, &backup.SizeBytes, &backup.Checksum, &backup.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, backup)
	}
	return result, rows.Err()
}

func (s *Store) ForgetAutomaticBackup(ctx context.Context, id string) error {
	_, err := s.writeDB.ExecContext(ctx, `DELETE FROM automatic_backups WHERE id=?`, id)
	return err
}

// NotificationGlobalSettings stores global notification enablement and default event subscriptions (v2).
type NotificationGlobalSettings struct {
	SchemaVersion int             `json:"schema_version"`
	Enabled       bool            `json:"enabled"`
	Events        map[string]bool `json:"events"`
}

// NotificationChannelRecord represents a configured notification channel instance (v2).
type NotificationChannelRecord struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	Enabled       bool              `json:"enabled"`
	Config        map[string]string `json:"config"`
	Secrets       map[string]string `json:"secrets,omitempty"`
	Events        map[string]bool   `json:"events"` // nil = inherit global; non-nil = custom override
	ProxyURL      string            `json:"proxy_url"`
	SortOrder     int               `json:"sort_order"`
	LastSuccessAt int64             `json:"last_success_at"`
	LastErrorAt   int64             `json:"last_error_at"`
	LastError     string            `json:"last_error"`
	CreatedAt     int64             `json:"created_at"`
	UpdatedAt     int64             `json:"updated_at"`
}

// NotificationDeliveryRecord is an inspection view of pending or failed notification deliveries.
type NotificationDeliveryRecord struct {
	EventID        string `json:"event_id"`
	Channel        string `json:"channel"`
	Phase          string `json:"phase"`
	EventType      string `json:"event_type"`
	Title          string `json:"title"`
	Message        string `json:"message"`
	DueAt          int64  `json:"due_at"`
	Attempts       int    `json:"attempts"`
	LastError      string `json:"last_error"`
	EventCreatedAt int64  `json:"event_created_at"`
}

// NotificationBackupBundle carries v2 notification settings and channels for backup/restore.
type NotificationBackupBundle struct {
	Global   NotificationGlobalSettings  `json:"global"`
	Channels []NotificationChannelRecord `json:"channels"`
}

func encryptNotificationSecrets(cipher *config.Cipher, secrets map[string]string) ([]byte, error) {
	if len(secrets) == 0 {
		return nil, nil
	}
	filtered := make(map[string]string, len(secrets))
	for k, v := range secrets {
		if v != "" {
			filtered[k] = v
		}
	}
	if len(filtered) == 0 {
		return nil, nil
	}
	if cipher == nil {
		return nil, errors.New("cipher is required to encrypt notification secrets")
	}
	plain, err := json.Marshal(filtered)
	if err != nil {
		return nil, fmt.Errorf("marshal notification secrets: %w", err)
	}
	defer clear(plain)
	return cipher.Encrypt(plain)
}

func decryptNotificationSecrets(cipher *config.Cipher, enc []byte) (map[string]string, error) {
	if len(enc) == 0 {
		return map[string]string{}, nil
	}
	if cipher == nil {
		return nil, errors.New("cipher is required to decrypt notification secrets")
	}
	plain, err := cipher.Decrypt(enc)
	if err != nil {
		return nil, fmt.Errorf("decrypt notification secrets: %w", err)
	}
	defer clear(plain)
	var secrets map[string]string
	if err := json.Unmarshal(plain, &secrets); err != nil {
		return nil, fmt.Errorf("decode notification secrets: %w", err)
	}
	if secrets == nil {
		secrets = map[string]string{}
	}
	return secrets, nil
}

func encodeNotificationConfig(cfg map[string]string) (string, error) {
	if len(cfg) == 0 {
		return "{}", nil
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("marshal notification config: %w", err)
	}
	return string(raw), nil
}

func decodeNotificationConfig(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}, nil
	}
	var cfg map[string]string
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("decode notification config: %w", err)
	}
	if cfg == nil {
		cfg = map[string]string{}
	}
	return cfg, nil
}

func encodeNotificationEvents(events map[string]bool) (string, error) {
	if events == nil {
		return "", nil
	}
	raw, err := json.Marshal(events)
	if err != nil {
		return "", fmt.Errorf("marshal notification events: %w", err)
	}
	return string(raw), nil
}

func decodeNotificationEvents(raw string) (map[string]bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	events := make(map[string]bool)
	if err := json.Unmarshal([]byte(trimmed), &events); err != nil {
		return nil, fmt.Errorf("decode notification events: %w", err)
	}
	return events, nil
}

func saveNotificationGlobalSettingsTx(ctx context.Context, db sqlExecer, settings NotificationGlobalSettings) error {
	settings.SchemaVersion = 2
	if settings.Events == nil {
		settings.Events = map[string]bool{}
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("encode notification global settings: %w", err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO notification_settings(key, value_json, updated_at) VALUES('global', ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, updated_at=excluded.updated_at
	`, string(raw), time.Now().Unix())
	if err != nil {
		return fmt.Errorf("save notification global settings: %w", err)
	}
	return nil
}

func insertNotificationChannelTx(ctx context.Context, db sqlExecer, cipher *config.Cipher, rec NotificationChannelRecord, orIgnore bool) error {
	now := time.Now().Unix()
	if rec.CreatedAt == 0 {
		rec.CreatedAt = now
	}
	if rec.UpdatedAt == 0 {
		rec.UpdatedAt = now
	}
	cfgJSON, err := encodeNotificationConfig(rec.Config)
	if err != nil {
		return err
	}
	secretsEnc, err := encryptNotificationSecrets(cipher, rec.Secrets)
	if err != nil {
		return err
	}
	eventsJSON, err := encodeNotificationEvents(rec.Events)
	if err != nil {
		return err
	}
	verb := "INSERT"
	if orIgnore {
		verb = "INSERT OR IGNORE"
	}
	_, err = db.ExecContext(ctx, verb+` INTO notification_channels(
		id, name, type, enabled, config_json, secrets_enc, events_json,
		proxy_url, sort_order, last_success_at, last_error_at, last_error,
		created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.Name, rec.Type, boolToInt(rec.Enabled), cfgJSON, secretsEnc, eventsJSON,
		rec.ProxyURL, rec.SortOrder, rec.LastSuccessAt, rec.LastErrorAt, rec.LastError,
		rec.CreatedAt, rec.UpdatedAt,
	)
	return err
}

// EnsureNotificationSettingsV2 idempotently upgrades legacy v1 notification settings
// into v2 global settings plus rows in notification_channels without modifying other
// notification_settings keys (such as automatic_backup or manual_export).
func (s *Store) EnsureNotificationSettingsV2(ctx context.Context, cipher *config.Cipher) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin notification v2 migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value_json FROM notification_settings WHERE key='global'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		if err := saveNotificationGlobalSettingsTx(ctx, tx, NotificationGlobalSettings{
			SchemaVersion: 2,
			Enabled:       false,
			Events:        map[string]bool{},
		}); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err != nil {
		return fmt.Errorf("read notification settings: %w", err)
	}

	var probe struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal([]byte(raw), &probe); err != nil {
		return fmt.Errorf("parse notification settings version: %w", err)
	}
	if probe.SchemaVersion >= 2 {
		return nil
	}

	var legacy struct {
		Enabled  bool            `json:"enabled"`
		Events   map[string]bool `json:"events"`
		Channels map[string]struct {
			Enabled    bool   `json:"enabled"`
			Credential string `json:"credential"`
			Sender     string `json:"sender"`
			Recipient  string `json:"recipient"`
			Address    string `json:"address"`
			Username   string `json:"username"`
		} `json:"channels"`
	}
	if err := json.Unmarshal([]byte(raw), &legacy); err != nil {
		return fmt.Errorf("decode legacy notification settings: %w", err)
	}

	now := time.Now().Unix()
	sortOrder := 0
	for _, id := range []string{"webhook", "wecom", "smtp"} {
		ch, ok := legacy.Channels[id]
		if !ok {
			continue
		}
		if !ch.Enabled && ch.Credential == "" && ch.Address == "" && ch.Sender == "" && ch.Recipient == "" && ch.Username == "" {
			continue
		}

		var plain string
		if ch.Credential != "" {
			if cipher == nil {
				return fmt.Errorf("cipher is required to migrate legacy %s credential", id)
			}
			encoded, err := hex.DecodeString(ch.Credential)
			if err != nil {
				return fmt.Errorf("decode legacy %s credential: %w", id, err)
			}
			plainBytes, err := cipher.Decrypt(encoded)
			if err != nil {
				return fmt.Errorf("decrypt legacy %s credential: %w", id, err)
			}
			plain = string(plainBytes)
			clear(plainBytes)
		}

		rec := NotificationChannelRecord{
			ID:        id,
			Type:      id,
			Enabled:   ch.Enabled,
			Config:    map[string]string{},
			Secrets:   map[string]string{},
			SortOrder: sortOrder,
			CreatedAt: now,
			UpdatedAt: now,
		}
		switch id {
		case "webhook":
			rec.Name = "Webhook"
			rec.Config["method"] = "POST"
			if plain != "" {
				rec.Secrets["url"] = plain
			}
		case "wecom":
			rec.Name = "企业微信机器人"
			rec.Config["msg_type"] = "text"
			rec.ProxyURL = "direct"
			if plain != "" {
				rec.Secrets["webhook_url"] = plain
			}
		case "smtp":
			rec.Name = "SMTP 邮件"
			rec.Config["address"] = ch.Address
			rec.Config["username"] = ch.Username
			rec.Config["sender"] = ch.Sender
			rec.Config["recipient"] = ch.Recipient
			rec.Config["tls_mode"] = "auto"
			if plain != "" {
				rec.Secrets["password"] = plain
			}
		}
		sortOrder++
		if err := insertNotificationChannelTx(ctx, tx, cipher, rec, true); err != nil {
			return fmt.Errorf("migrate legacy notification channel %s: %w", id, err)
		}
	}

	events := legacy.Events
	if events == nil {
		events = map[string]bool{}
	}
	if err := saveNotificationGlobalSettingsTx(ctx, tx, NotificationGlobalSettings{
		SchemaVersion: 2,
		Enabled:       legacy.Enabled,
		Events:        events,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// GetNotificationGlobalSettings loads v2 global notification settings.
func (s *Store) GetNotificationGlobalSettings(ctx context.Context) (NotificationGlobalSettings, error) {
	var raw string
	err := s.readDB.QueryRowContext(ctx, `SELECT value_json FROM notification_settings WHERE key='global'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return NotificationGlobalSettings{
			SchemaVersion: 2,
			Enabled:       false,
			Events:        map[string]bool{},
		}, nil
	}
	if err != nil {
		return NotificationGlobalSettings{}, fmt.Errorf("get notification global settings: %w", err)
	}
	var settings NotificationGlobalSettings
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return NotificationGlobalSettings{}, fmt.Errorf("decode notification global settings: %w", err)
	}
	if settings.Events == nil {
		settings.Events = map[string]bool{}
	}
	return settings, nil
}

// SaveNotificationGlobalSettings persists v2 global notification settings with schema_version=2.
func (s *Store) SaveNotificationGlobalSettings(ctx context.Context, settings NotificationGlobalSettings) error {
	return saveNotificationGlobalSettingsTx(ctx, s.writeDB, settings)
}

const notificationChannelColumns = `id, name, type, enabled, config_json, secrets_enc, events_json,
	proxy_url, sort_order, last_success_at, last_error_at, last_error, created_at, updated_at`

func scanNotificationChannel(scan func(dest ...any) error, cipher *config.Cipher) (NotificationChannelRecord, error) {
	var rec NotificationChannelRecord
	var enabledFlag int
	var cfgJSON, eventsJSON string
	var secretsEnc []byte
	if err := scan(
		&rec.ID, &rec.Name, &rec.Type, &enabledFlag, &cfgJSON, &secretsEnc, &eventsJSON,
		&rec.ProxyURL, &rec.SortOrder, &rec.LastSuccessAt, &rec.LastErrorAt, &rec.LastError,
		&rec.CreatedAt, &rec.UpdatedAt,
	); err != nil {
		return NotificationChannelRecord{}, err
	}
	rec.Enabled = enabledFlag == 1
	cfg, err := decodeNotificationConfig(cfgJSON)
	if err != nil {
		return NotificationChannelRecord{}, fmt.Errorf("channel %s: %w", rec.ID, err)
	}
	rec.Config = cfg
	secrets, err := decryptNotificationSecrets(cipher, secretsEnc)
	if err != nil {
		return NotificationChannelRecord{}, fmt.Errorf("channel %s: %w", rec.ID, err)
	}
	rec.Secrets = secrets
	events, err := decodeNotificationEvents(eventsJSON)
	if err != nil {
		return NotificationChannelRecord{}, fmt.Errorf("channel %s: %w", rec.ID, err)
	}
	rec.Events = events
	return rec, nil
}

// ListNotificationChannels returns all notification channels ordered by sort_order, created_at, id.
func (s *Store) ListNotificationChannels(ctx context.Context, cipher *config.Cipher) ([]NotificationChannelRecord, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+notificationChannelColumns+`
		FROM notification_channels ORDER BY sort_order ASC, created_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list notification channels: %w", err)
	}
	defer rows.Close()
	result := make([]NotificationChannelRecord, 0)
	for rows.Next() {
		rec, err := scanNotificationChannel(rows.Scan, cipher)
		if err != nil {
			return nil, err
		}
		result = append(result, rec)
	}
	return result, rows.Err()
}

// GetNotificationChannel loads a single notification channel by ID, returning sql.ErrNoRows if missing.
func (s *Store) GetNotificationChannel(ctx context.Context, cipher *config.Cipher, id string) (NotificationChannelRecord, error) {
	row := s.readDB.QueryRowContext(ctx, `SELECT `+notificationChannelColumns+` FROM notification_channels WHERE id=?`, id)
	return scanNotificationChannel(row.Scan, cipher)
}

// CreateNotificationChannel encrypts secrets and inserts a new notification channel.
func (s *Store) CreateNotificationChannel(ctx context.Context, cipher *config.Cipher, rec NotificationChannelRecord) error {
	return insertNotificationChannelTx(ctx, s.writeDB, cipher, rec, false)
}

// UpdateNotificationChannel updates an existing notification channel, returning sql.ErrNoRows if missing.
func (s *Store) UpdateNotificationChannel(ctx context.Context, cipher *config.Cipher, rec NotificationChannelRecord) error {
	cfgJSON, err := encodeNotificationConfig(rec.Config)
	if err != nil {
		return err
	}
	secretsEnc, err := encryptNotificationSecrets(cipher, rec.Secrets)
	if err != nil {
		return err
	}
	eventsJSON, err := encodeNotificationEvents(rec.Events)
	if err != nil {
		return err
	}
	res, err := s.writeDB.ExecContext(ctx, `UPDATE notification_channels SET
		name=?, type=?, enabled=?, config_json=?, secrets_enc=?, events_json=?,
		proxy_url=?, sort_order=?, updated_at=?
		WHERE id=?`,
		rec.Name, rec.Type, boolToInt(rec.Enabled), cfgJSON, secretsEnc, eventsJSON,
		rec.ProxyURL, rec.SortOrder, time.Now().Unix(), rec.ID,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// DeleteNotificationChannel removes a channel and cancels its pending deliveries in one transaction.
func (s *Store) DeleteNotificationChannel(ctx context.Context, id string) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM notification_channels WHERE id=?`, id)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM notification_deliveries WHERE channel=? AND due_at > 0`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordNotificationChannelHealth updates last delivery success/error metadata for a channel.
func (s *Store) RecordNotificationChannelHealth(ctx context.Context, id string, success bool, errMsg string, ts int64) error {
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	var err error
	if success {
		_, err = s.writeDB.ExecContext(ctx,
			`UPDATE notification_channels SET last_success_at=?, last_error='', last_error_at=0 WHERE id=?`,
			ts, id)
	} else {
		_, err = s.writeDB.ExecContext(ctx,
			`UPDATE notification_channels SET last_error_at=?, last_error=? WHERE id=?`,
			ts, errMsg, id)
	}
	return err
}

// CountPendingNotificationDeliveriesByChannel returns pending delivery counts grouped by channel ID.
func (s *Store) CountPendingNotificationDeliveriesByChannel(ctx context.Context) (map[string]int, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT channel, COUNT(*) FROM notification_deliveries WHERE due_at > 0 GROUP BY channel`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]int)
	for rows.Next() {
		var channel string
		var cnt int
		if err := rows.Scan(&channel, &cnt); err != nil {
			return nil, err
		}
		counts[channel] = cnt
	}
	return counts, rows.Err()
}

// ListNotificationDeliveries returns pending and failed notification deliveries for inspection.
func (s *Store) ListNotificationDeliveries(ctx context.Context, limit int) ([]NotificationDeliveryRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.readDB.QueryContext(ctx, `SELECT d.event_id, d.channel, d.phase, e.event_type, e.title, e.message,
			d.due_at, d.attempts, d.last_error, e.created_at
		FROM notification_deliveries d
		JOIN notification_events e ON e.id = d.event_id
		WHERE d.due_at > 0 OR d.last_error <> ''
		ORDER BY CASE WHEN d.due_at > 0 THEN 0 ELSE 1 END, d.due_at ASC, d.attempts DESC, e.created_at DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]NotificationDeliveryRecord, 0)
	for rows.Next() {
		var rec NotificationDeliveryRecord
		if err := rows.Scan(
			&rec.EventID, &rec.Channel, &rec.Phase, &rec.EventType, &rec.Title, &rec.Message,
			&rec.DueAt, &rec.Attempts, &rec.LastError, &rec.EventCreatedAt,
		); err != nil {
			return nil, err
		}
		result = append(result, rec)
	}
	return result, rows.Err()
}

// RetryNotificationDeliveries reschedules matching pending/failed deliveries to run immediately.
func (s *Store) RetryNotificationDeliveries(ctx context.Context, eventID, channel, phase string) (int64, error) {
	now := time.Now().Unix()
	var (
		res sql.Result
		err error
	)
	switch {
	case eventID != "":
		res, err = s.writeDB.ExecContext(ctx,
			`UPDATE notification_deliveries SET due_at=? WHERE event_id=? AND channel=? AND phase=? AND (due_at > 0 OR last_error <> '')`,
			now, eventID, channel, phase)
	case channel != "":
		res, err = s.writeDB.ExecContext(ctx,
			`UPDATE notification_deliveries SET due_at=? WHERE channel=? AND (due_at > 0 OR last_error <> '')`,
			now, channel)
	default:
		res, err = s.writeDB.ExecContext(ctx,
			`UPDATE notification_deliveries SET due_at=? WHERE last_error <> '' OR due_at > 0`,
			now)
	}
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ClearFailedNotificationDeliveries clears error markers and pending retry schedules for failed deliveries.
func (s *Store) ClearFailedNotificationDeliveries(ctx context.Context) (int64, error) {
	res, err := s.writeDB.ExecContext(ctx,
		`UPDATE notification_deliveries SET due_at=0, last_error='' WHERE last_error <> ''`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
