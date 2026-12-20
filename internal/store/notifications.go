package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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

func (s *Store) ReadHealthMetrics(ctx context.Context) (map[string]TaskHealthMetrics, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		WITH recent AS (
			SELECT r.task_id, r.status, r.error_summary,
				ROW_NUMBER() OVER (PARTITION BY r.task_id ORDER BY r.rowid DESC) AS position
			FROM sync_runs r
			WHERE r.trigger_type <> 'file_retry'
			  AND r.status IN ('success', 'failed', 'partial', 'circuit_open')
			  AND r.finished_at > 0
			  AND r.rowid >= COALESCE((
				SELECT MAX(ok.rowid) FROM sync_runs ok
				WHERE ok.task_id = r.task_id
				  AND ok.trigger_type <> 'file_retry'
				  AND ok.status IN ('success', 'circuit_open')
				  AND ok.finished_at > 0
			  ), 0)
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
		LEFT JOIN conflict_counts c ON c.task_id=t.id LEFT JOIN action_counts a ON a.task_id=t.id`)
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
