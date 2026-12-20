package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/compression"
)

// LogFilter defines server-side filtering and cursor pagination options for transfer logs.
type LogFilter struct {
	TaskID     string `json:"task_id,omitempty"`
	RemoteID   string `json:"remote_id,omitempty"`
	ActionType string `json:"action_type,omitempty"`
	Status     string `json:"status,omitempty"`
	Query      string `json:"query,omitempty"`
	BeforeID   int64  `json:"before_id,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

// LogSearchPage is a cursor-paginated transfer log search result.
type LogSearchPage struct {
	Items        []TransferLog `json:"items"`
	Total        int           `json:"total"`
	HasMore      bool          `json:"has_more"`
	NextBeforeID int64         `json:"next_before_id"`
}

// DailyStats aggregates file transfer counts and byte totals since local midnight.
type DailyStats struct {
	UploadedCnt   int   `json:"uploaded_cnt"`
	DownloadedCnt int   `json:"downloaded_cnt"`
	FailedCnt     int   `json:"failed_cnt"`
	BytesUp       int64 `json:"bytes_up"`
	BytesDown     int64 `json:"bytes_down"`
}

// RemotesSummary summarizes configured remotes grouped by health status.
type RemotesSummary struct {
	Total       int `json:"total"`
	Ready       int `json:"ready"`
	AuthExpired int `json:"auth_expired"`
	Error       int `json:"error"`
}

// UpdateTask updates editable configuration columns of an existing sync task by ID.
// Returns ErrNotFound if no task with t.ID exists, or LocalPathConflictError if LocalPath
// duplicates or nests with another task belonging to the same remote, or (when the folder
// or mode changes) overlaps a task on another remote where either task writes locally.
func (s *Store) UpdateTask(ctx context.Context, t SyncTask) error {
	t.LocalPath = NormalizeLocalPath(t.LocalPath)
	t.RemotePath = NormalizeRemotePath(t.RemotePath)
	if t.LocalPath == "" {
		return errors.New("源目录不能为空")
	}
	compressionMode, compressionLevel, err := compression.Normalize(t.CompressionEnabled, t.CompressionMode, t.CompressionLevel)
	if err != nil {
		return err
	}
	t.CompressionMode, t.CompressionLevel = compressionMode, compressionLevel
	priority, err := NormalizeTaskPriority(t.Priority)
	if err != nil {
		return err
	}
	t.Priority = priority
	mirror := applyMirrorTaskPolicies(&t)
	normalizeTaskCommonDefaults(&t)
	rulesJSON, err := json.Marshal(t.IgnoreRules)
	if err != nil {
		return fmt.Errorf("marshal ignore rules: %w", err)
	}
	categoriesJSON, err := encodeExcludedCategories(&t)
	if err != nil {
		return err
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var remoteID, oldLocalPath, oldRemotePath, oldMode, oldIgnoreRules, oldCategories, oldCompressionMode string
	var oldMinFileSizeBytes, oldMaxFileSizeBytes, lastSyncAt int64
	var oldCompressionEnabled, oldCompressionLevel, oldNormalizeNFC int
	err = tx.QueryRowContext(ctx, `
		SELECT remote_id, local_path, remote_path, mode, ignore_rules_json, excluded_categories_json,
		       min_file_size_bytes, max_file_size_bytes,
		       compression_enabled, compression_mode, compression_level, normalize_nfc, last_sync_at
		FROM sync_tasks WHERE id = ?`, t.ID).
		Scan(&remoteID, &oldLocalPath, &oldRemotePath, &oldMode, &oldIgnoreRules, &oldCategories,
			&oldMinFileSizeBytes, &oldMaxFileSizeBytes,
			&oldCompressionEnabled, &oldCompressionMode, &oldCompressionLevel, &oldNormalizeNFC, &lastSyncAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}

	// Only re-check the cross-remote mode rule when the folder or mode changes, so tasks
	// that overlapped before the rule existed remain editable.
	crossRemote := oldLocalPath != t.LocalPath || oldMode != t.Mode
	if err := ValidateTaskLocalPathTx(ctx, tx, remoteID, t.LocalPath, t.Mode, t.ID, crossRemote); err != nil {
		return err
	}
	normalizedOldRemotePath := NormalizeRemotePath(oldRemotePath)
	if normalizedOldRemotePath != t.RemotePath || oldMode != t.Mode {
		if err := ValidateTaskRemotePathTx(ctx, tx, remoteID, t.RemotePath, t.Mode, t.ID); err != nil {
			return err
		}
	}

	layoutChanged := (oldCompressionEnabled == 1) != t.CompressionEnabled ||
		(t.CompressionEnabled && oldCompressionMode != t.CompressionMode)
	if layoutChanged {
		if lastSyncAt > 0 {
			return ErrCompressionLayoutLocked
		}
		var hasBaseline int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tree_baseline WHERE task_id = ?)`, t.ID).Scan(&hasBaseline); err != nil {
			return fmt.Errorf("check baseline for %s: %w", t.ID, err)
		}
		if hasBaseline != 0 {
			return ErrCompressionLayoutLocked
		}
	}

	rootChanged := oldLocalPath != t.LocalPath || normalizedOldRemotePath != t.RemotePath
	scopeChanged := rootChanged || layoutChanged || oldIgnoreRules != string(rulesJSON) ||
		!slices.Equal(decodeExcludedCategories(oldCategories), t.ExcludedCategories) ||
		oldMinFileSizeBytes != t.MinFileSizeBytes || oldMaxFileSizeBytes != t.MaxFileSizeBytes ||
		(oldNormalizeNFC == 1) != t.NormalizeNFC
	mirrorModeChanged := oldMode != t.Mode && (mirror || oldMode == taskModeMirrorUpload || oldMode == taskModeMirrorDownload)
	now := time.Now().Unix()
	_, err = tx.ExecContext(ctx, `
		UPDATE sync_tasks
		SET local_path = ?,
		    remote_path = ?,
		    mode = ?,
		    priority = ?,
		    conflict_policy = ?,
		    delete_policy = ?,
		    ignore_rules_json = ?,
		    excluded_categories_json = ?,
		    watch_enabled = ?,
		    scan_interval_sec = ?,
		    delta_interval_sec = ?,
		    full_scan_interval_sec = ?,
		    concurrency = ?,
		    bandwidth_up_kbps = ?,
		    bandwidth_down_kbps = ?,
		    min_file_size_bytes = ?,
		    max_file_size_bytes = ?,
		    mass_delete_threshold = ?,
		    mass_delete_min_count = ?,
		    dir_delete_min_count = ?,
		    delete_guard_disabled = ?,
		    status = CASE WHEN ? = 1 AND status = 'circuit_open' THEN 'idle' ELSE status END,
		    last_error = CASE WHEN ? = 1 AND status = 'circuit_open' THEN '' ELSE last_error END,
		    compression_enabled = ?,
		    compression_mode = ?,
		    compression_level = ?,
		    normalize_nfc = ?,
		    mirror_pending = CASE WHEN ? THEN 1 WHEN ? THEN mirror_pending ELSE 0 END,
		    enabled = ?,
		    updated_at = ?
		WHERE id = ?;
	`,
		t.LocalPath,
		t.RemotePath,
		t.Mode,
		t.Priority,
		t.ConflictPolicy,
		t.DeletePolicy,
		string(rulesJSON),
		categoriesJSON,
		boolToInt(t.WatchEnabled),
		t.ScanIntervalSec,
		t.DeltaIntervalSec,
		t.FullScanIntervalSec,
		t.Concurrency,
		t.BandwidthUpKBps,
		t.BandwidthDownKBps,
		t.MinFileSizeBytes,
		t.MaxFileSizeBytes,
		t.MassDeleteThreshold,
		t.MassDeleteMinCount,
		t.DirDeleteMinCount,
		boolToInt(t.DeleteGuardDisabled),
		boolToInt(t.DeleteGuardDisabled),
		boolToInt(t.DeleteGuardDisabled),
		boolToInt(t.CompressionEnabled),
		t.CompressionMode,
		t.CompressionLevel,
		boolToInt(t.NormalizeNFC),
		boolToInt(mirror && (scopeChanged || mirrorModeChanged)),
		boolToInt(mirror),
		boolToInt(t.Enabled),
		now,
		t.ID,
	)
	if err != nil {
		return fmt.Errorf("update task %s: %w", t.ID, err)
	}
	if oldLocalPath != t.LocalPath {
		if _, err := tx.ExecContext(ctx, `UPDATE sync_tasks SET local_root_dev = 0, local_root_ino = 0, local_root_fsid = 0 WHERE id = ?`, t.ID); err != nil {
			return fmt.Errorf("clear local root binding for %s: %w", t.ID, err)
		}
	}
	// Narrowing a filter must rediscover files the cached trees and cursor never
	// recorded, otherwise a baseline entry with no remote/local copy reads as a deletion.
	if scopeChanged || mirrorModeChanged {
		if err := resetTaskScanStateTx(ctx, tx, t.ID); err != nil {
			return err
		}
	} else if oldMode != t.Mode {
		if err := skipPendingSyncActionsForTaskTx(ctx, tx, t.ID, now, "任务同步模式已变更，中断断点已失效"); err != nil {
			return err
		}
	}
	if rootChanged || layoutChanged {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tree_baseline WHERE task_id = ?`, t.ID); err != nil {
			return fmt.Errorf("clear baseline for %s: %w", t.ID, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE conflicts SET status = 'stale' WHERE task_id = ? AND status = 'open'`, t.ID); err != nil {
			return fmt.Errorf("invalidate conflicts for %s: %w", t.ID, err)
		}
	}
	return tx.Commit()
}

func (f LogFilter) whereClause() (string, []any) {
	var whereBuilder strings.Builder
	whereBuilder.WriteString(" WHERE 1=1")
	baseArgs := make([]any, 0, 6)

	if tid := strings.TrimSpace(f.TaskID); tid != "" {
		whereBuilder.WriteString(" AND task_id = ?")
		baseArgs = append(baseArgs, tid)
	}
	if rid := strings.TrimSpace(f.RemoteID); rid != "" {
		whereBuilder.WriteString(" AND task_id IN (SELECT id FROM sync_tasks WHERE remote_id = ?)")
		baseArgs = append(baseArgs, rid)
	}
	if st := strings.TrimSpace(f.Status); st != "" {
		whereBuilder.WriteString(" AND status = ?")
		baseArgs = append(baseArgs, st)
	}
	if at := strings.TrimSpace(f.ActionType); at != "" {
		whereBuilder.WriteString(" AND action_type = ?")
		baseArgs = append(baseArgs, at)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		pattern := "%" + escapeLikePattern(strings.ToLower(q)) + "%"
		whereBuilder.WriteString(` AND (LOWER(rel_path) LIKE ? ESCAPE '\' OR LOWER(error_msg) LIKE ? ESCAPE '\' OR LOWER(action_type) LIKE ? ESCAPE '\')`)
		baseArgs = append(baseArgs, pattern, pattern, pattern)
	}

	return whereBuilder.String(), baseArgs
}

// SearchTransferLogs performs server-side filtered, cursor-paginated queries over transfer_logs.
func (s *Store) SearchTransferLogs(ctx context.Context, f LogFilter) (LogSearchPage, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}

	whereClause, baseArgs := f.whereClause()
	page := LogSearchPage{
		Items: make([]TransferLog, 0, limit+1),
	}

	// Count total matching entries without cursor constraint.
	countSQL := "SELECT COUNT(*) FROM transfer_logs" + whereClause + ";"
	if err := s.readDB.QueryRowContext(ctx, countSQL, baseArgs...).Scan(&page.Total); err != nil {
		return LogSearchPage{}, fmt.Errorf("count transfer logs: %w", err)
	}

	// Fetch limit+1 rows to determine HasMore accurately.
	selectSQL := `
		SELECT id, task_id, run_id, action_type, rel_path, target_path,
		       bytes, duration_ms, status, error_msg, created_at
		FROM transfer_logs` + whereClause
	selectArgs := make([]any, 0, len(baseArgs)+2)
	selectArgs = append(selectArgs, baseArgs...)

	if f.BeforeID > 0 {
		selectSQL += " AND id < ?"
		selectArgs = append(selectArgs, f.BeforeID)
	}
	selectSQL += " ORDER BY id DESC LIMIT ?;"
	selectArgs = append(selectArgs, limit+1)

	rows, err := s.readDB.QueryContext(ctx, selectSQL, selectArgs...)
	if err != nil {
		return LogSearchPage{}, fmt.Errorf("search transfer logs: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var l TransferLog
		if err := rows.Scan(
			&l.ID, &l.TaskID, &l.RunID, &l.ActionType, &l.RelPath, &l.TargetPath,
			&l.Bytes, &l.DurationMs, &l.Status, &l.ErrorMsg, &l.CreatedAt,
		); err != nil {
			return LogSearchPage{}, fmt.Errorf("scan transfer log: %w", err)
		}
		page.Items = append(page.Items, l)
	}
	if err := rows.Err(); err != nil {
		return LogSearchPage{}, err
	}

	if len(page.Items) > limit {
		page.HasMore = true
		page.Items = page.Items[:limit]
		page.NextBeforeID = page.Items[len(page.Items)-1].ID
	}

	return page, nil
}

// TodayTransferStats aggregates upload, download, failure counts and transfer bytes
// recorded since local midnight today.
func (s *Store) TodayTransferStats(ctx context.Context) (DailyStats, error) {
	return s.TransferStatsForDay(ctx, time.Now())
}

// TransferStatsForDay reports transfer counts for one local calendar day.
func (s *Store) TransferStatsForDay(ctx context.Context, day time.Time) (DailyStats, error) {
	midnight := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, day.Location())

	var stats DailyStats
	err := s.readDB.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN action_type = 'upload'   AND status IN ('ok', 'success') THEN 1     ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN action_type = 'download' AND status IN ('ok', 'success') THEN 1     ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status IN ('failed', 'error')                            THEN 1     ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN action_type = 'upload'   AND status IN ('ok', 'success') THEN bytes ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN action_type = 'download' AND status IN ('ok', 'success') THEN bytes ELSE 0 END), 0)
		FROM transfer_logs
		WHERE created_at >= ? AND created_at < ?;
	`, midnight.Unix(), midnight.AddDate(0, 0, 1).Unix()).Scan(
		&stats.UploadedCnt,
		&stats.DownloadedCnt,
		&stats.FailedCnt,
		&stats.BytesUp,
		&stats.BytesDown,
	)
	if err != nil {
		return DailyStats{}, fmt.Errorf("aggregate today transfer stats: %w", err)
	}
	return stats, nil
}

// TodayTransferStatsByRemote aggregates today's transfer counts and bytes grouped by remote_id.
func (s *Store) TodayTransferStatsByRemote(ctx context.Context) (map[string]DailyStats, error) {
	now := time.Now()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()

	rows, err := s.readDB.QueryContext(ctx, `
		SELECT
			st.remote_id,
			COALESCE(SUM(CASE WHEN tl.action_type = 'upload'   AND tl.status IN ('ok', 'success') THEN 1        ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN tl.action_type = 'download' AND tl.status IN ('ok', 'success') THEN 1        ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN tl.status IN ('failed', 'error')                               THEN 1        ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN tl.action_type = 'upload'   AND tl.status IN ('ok', 'success') THEN tl.bytes ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN tl.action_type = 'download' AND tl.status IN ('ok', 'success') THEN tl.bytes ELSE 0 END), 0)
		FROM transfer_logs tl
		INNER JOIN sync_tasks st ON st.id = tl.task_id
		WHERE tl.created_at >= ?
		GROUP BY st.remote_id;
	`, midnight)
	if err != nil {
		return nil, fmt.Errorf("aggregate today transfer stats by remote: %w", err)
	}
	defer rows.Close()

	res := make(map[string]DailyStats)
	for rows.Next() {
		var remoteID string
		var stats DailyStats
		if err := rows.Scan(
			&remoteID,
			&stats.UploadedCnt,
			&stats.DownloadedCnt,
			&stats.FailedCnt,
			&stats.BytesUp,
			&stats.BytesDown,
		); err != nil {
			return nil, fmt.Errorf("scan today transfer stats by remote: %w", err)
		}
		res[remoteID] = stats
	}
	return res, rows.Err()
}

// GetRemotesSummary returns remote counts grouped by health status without decrypting secrets.
func (s *Store) GetRemotesSummary(ctx context.Context) (RemotesSummary, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT status, COUNT(*) FROM remotes GROUP BY status;`)
	if err != nil {
		return RemotesSummary{}, fmt.Errorf("query remotes summary: %w", err)
	}
	defer rows.Close()

	var summary RemotesSummary
	for rows.Next() {
		var status string
		var cnt int
		if err := rows.Scan(&status, &cnt); err != nil {
			return RemotesSummary{}, fmt.Errorf("scan remotes summary: %w", err)
		}
		summary.Total += cnt
		switch status {
		case "ready":
			summary.Ready += cnt
		case "auth_expired":
			summary.AuthExpired += cnt
		case "error":
			summary.Error += cnt
		}
	}
	return summary, rows.Err()
}

// ClearTransferLogs deletes matching logs, including standalone logs, while preserving
// logs belonging to in-flight sync runs.
func (s *Store) ClearTransferLogs(ctx context.Context, filter LogFilter) (int64, error) {
	where, args := filter.whereClause()
	res, err := s.writeDB.ExecContext(ctx, `DELETE FROM transfer_logs`+where+`
		AND NOT EXISTS (SELECT 1 FROM sync_runs WHERE id = transfer_logs.run_id AND status = 'running');
	`, args...)
	if err != nil {
		return 0, fmt.Errorf("clear transfer logs: %w", err)
	}
	return res.RowsAffected()
}

const resumableRunGuardSQL = `NOT (
	status = 'cancelled'
	AND EXISTS (
		SELECT 1
		FROM sync_actions a
		WHERE a.run_id = sync_runs.id
		  AND a.task_id = sync_runs.task_id
		  AND a.state IN ('pending', 'running')
		  AND a.progress_json <> ''
	)
)`

// ClearSyncRuns deletes historical runs and their associated actions via ON DELETE CASCADE.
// Cancelled runs with unfinished checkpoints remain until recovery succeeds or fails.
func (s *Store) ClearSyncRuns(ctx context.Context, taskID, remoteID string) (int64, error) {
	query := `DELETE FROM sync_runs WHERE status != 'running' AND ` + resumableRunGuardSQL
	args := make([]any, 0, 2)
	if taskID != "" {
		query += ` AND task_id = ?`
		args = append(args, taskID)
	}
	if remoteID != "" {
		query += ` AND task_id IN (SELECT id FROM sync_tasks WHERE remote_id = ?)`
		args = append(args, remoteID)
	}
	res, err := s.writeDB.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("clear sync runs: %w", err)
	}
	return res.RowsAffected()
}

const (
	cleanupChunkSize        = 5000
	auditRunKeepPerTask     = 50
)

func (s *Store) execChunkedDelete(ctx context.Context, label, query string, args ...any) (int64, error) {
	var total int64
	for {
		tx, err := s.writeDB.BeginTx(ctx, nil)
		if err != nil {
			return total, fmt.Errorf("begin %s: %w", label, err)
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			_ = tx.Rollback()
			return total, fmt.Errorf("%s: %w", label, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			_ = tx.Rollback()
			return total, fmt.Errorf("rows affected for %s: %w", label, err)
		}
		if err := tx.Commit(); err != nil {
			return total, fmt.Errorf("commit %s: %w", label, err)
		}
		total += affected
		if affected < cleanupChunkSize {
			return total, nil
		}
	}
}

// CleanupOldRecords purges transfer_logs and finished sync_runs older than
// logRetentionDays, trims each table to maxEntries newest rows, and prunes
// expired audit_runs (keeping the newest 50 per task) and resolved notification_events.
// Deletes run in 5,000-row transactions. In-flight sync_runs (status = 'running')
// and their transfer_logs are never deleted.
func (s *Store) CleanupOldRecords(ctx context.Context, logRetentionDays, maxEntries int) (logsDeleted int64, runsDeleted int64, err error) {
	if logRetentionDays < 1 {
		logRetentionDays = 30
	}
	if maxEntries < 5 {
		maxEntries = 100000
	} else if maxEntries > 100000 {
		maxEntries = 100000
	}
	cutoff := time.Now().Unix() - int64(logRetentionDays)*86400

	delLogs, err := s.execChunkedDelete(ctx, "cleanup old transfer_logs", `
		DELETE FROM transfer_logs
		WHERE id IN (
			SELECT id FROM transfer_logs
			WHERE created_at < ?
			  AND NOT EXISTS (SELECT 1 FROM sync_runs WHERE id = transfer_logs.run_id AND status = 'running')
			LIMIT ?
		);
	`, cutoff, cleanupChunkSize)
	if err != nil {
		return 0, 0, err
	}
	logsDeleted += delLogs

	trimLogs, err := s.execChunkedDelete(ctx, "trim transfer_logs", `
		DELETE FROM transfer_logs
		WHERE id IN (
			SELECT id FROM transfer_logs
			WHERE id NOT IN (
				SELECT id FROM transfer_logs
				ORDER BY created_at DESC, id DESC
				LIMIT ?
			)
			  AND NOT EXISTS (SELECT 1 FROM sync_runs WHERE id = transfer_logs.run_id AND status = 'running')
			LIMIT ?
		);
	`, maxEntries, cleanupChunkSize)
	if err != nil {
		return logsDeleted, 0, err
	}
	logsDeleted += trimLogs

	delRuns, err := s.execChunkedDelete(ctx, "cleanup old sync_runs", `
		DELETE FROM sync_runs
		WHERE id IN (
			SELECT id FROM sync_runs
			WHERE status != 'running'
			  AND `+resumableRunGuardSQL+`
			  AND ((finished_at > 0 AND finished_at < ?) OR (finished_at = 0 AND started_at < ?))
			LIMIT ?
		);
	`, cutoff, cutoff, cleanupChunkSize)
	if err != nil {
		return logsDeleted, 0, err
	}
	runsDeleted += delRuns

	trimRuns, err := s.execChunkedDelete(ctx, "trim sync_runs", `
		DELETE FROM sync_runs
		WHERE id IN (
			SELECT id FROM sync_runs
			WHERE status != 'running'
			  AND `+resumableRunGuardSQL+`
			  AND id NOT IN (
				SELECT id FROM sync_runs
				WHERE status != 'running'
				  AND `+resumableRunGuardSQL+`
				ORDER BY started_at DESC, id DESC
				LIMIT ?
			  )
			LIMIT ?
		);
	`, maxEntries, cleanupChunkSize)
	if err != nil {
		return logsDeleted, runsDeleted, err
	}
	runsDeleted += trimRuns

	if _, err := s.execChunkedDelete(ctx, "cleanup old audit_runs", `
		DELETE FROM audit_runs
		WHERE id IN (
			SELECT id FROM (
				SELECT id, status, finished_at, started_at,
				       ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY started_at DESC, id DESC) AS rn
				FROM audit_runs
			)
			WHERE rn > ?
			  AND status != 'running'
			  AND ((finished_at > 0 AND finished_at < ?) OR (finished_at = 0 AND started_at < ?))
			LIMIT ?
		);
	`, auditRunKeepPerTask, cutoff, cutoff, cleanupChunkSize); err != nil {
		return logsDeleted, runsDeleted, err
	}

	if _, err := s.execChunkedDelete(ctx, "cleanup resolved notification_events", `
		DELETE FROM notification_events
		WHERE id IN (
			SELECT id FROM notification_events
			WHERE status = 'resolved' AND updated_at < ?
			LIMIT ?
		);
	`, cutoff, cleanupChunkSize); err != nil {
		return logsDeleted, runsDeleted, err
	}

	return logsDeleted, runsDeleted, nil
}

// ListRecentRunsAll returns the most recent sync runs across all tasks.
func (s *Store) ListRecentRunsAll(ctx context.Context, limit int) ([]SyncRun, error) {
	if limit <= 0 {
		limit = 30
	}
	return s.ListSyncRuns(ctx, "", limit)
}

var likePatternEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeLikePattern(s string) string {
	return likePatternEscaper.Replace(s)
}
