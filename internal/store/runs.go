package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SyncRun maps directly to a row in the sync_runs table.
type SyncRun struct {
	ID            string `json:"id"`
	TaskID        string `json:"task_id"`
	TriggerType   string `json:"trigger_type"`
	Status        string `json:"status"`
	FilesScanned  int    `json:"files_scanned"`
	UploadedCnt   int    `json:"uploaded_cnt"`
	DownloadedCnt int    `json:"downloaded_cnt"`
	MovedCnt      int    `json:"moved_cnt"`
	DeletedCnt    int    `json:"deleted_cnt"`
	ConflictCnt   int    `json:"conflict_cnt"`
	FailedCnt     int    `json:"failed_cnt"`
	BytesUp       int64  `json:"bytes_up"`
	BytesDown     int64  `json:"bytes_down"`
	ErrorSummary  string `json:"error_summary"`
	StartedAt     int64  `json:"started_at"`
	FinishedAt    int64  `json:"finished_at"`
}

// SyncActionRow maps directly to a row in the sync_actions table.
type SyncActionRow struct {
	ID          int64  `json:"id"`
	RunID       string `json:"run_id"`
	TaskID      string `json:"task_id"`
	Phase       int    `json:"phase"`
	ActionType  string `json:"action_type"`
	RelPath     string `json:"rel_path"`
	TargetPath  string `json:"target_path"`
	EntryType   string `json:"entry_type"`
	Size        int64  `json:"size"`
	State       string `json:"state"`
	RetryCount  int    `json:"retry_count"`
	NextRetryAt int64  `json:"next_retry_at"`
	ErrorMsg    string `json:"error_msg"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

// CreateSyncRun inserts a new sync run record.
func (s *Store) CreateSyncRun(ctx context.Context, run SyncRun) error {
	if run.StartedAt == 0 {
		run.StartedAt = time.Now().Unix()
	}
	if run.Status == "" {
		run.Status = "running"
	}
	if run.TriggerType == "" {
		run.TriggerType = "manual"
	}
	_, err := s.writeDB.ExecContext(ctx, `
		INSERT INTO sync_runs(
			id, task_id, trigger_type, status,
			files_scanned, uploaded_cnt, downloaded_cnt, moved_cnt, deleted_cnt, conflict_cnt, failed_cnt,
			bytes_up, bytes_down, error_summary, started_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`,
		run.ID, run.TaskID, run.TriggerType, run.Status,
		run.FilesScanned, run.UploadedCnt, run.DownloadedCnt, run.MovedCnt, run.DeletedCnt, run.ConflictCnt, run.FailedCnt,
		run.BytesUp, run.BytesDown, run.ErrorSummary, run.StartedAt, run.FinishedAt,
	)
	if err != nil {
		return fmt.Errorf("create sync run %s: %w", run.ID, err)
	}
	return nil
}

// UpdateSyncRun updates progress counters, status, error_summary, and finished_at for a sync run.
func (s *Store) UpdateSyncRun(ctx context.Context, run SyncRun) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE sync_runs
		SET status = ?,
		    files_scanned = ?,
		    uploaded_cnt = ?,
		    downloaded_cnt = ?,
		    moved_cnt = ?,
		    deleted_cnt = ?,
		    conflict_cnt = ?,
		    failed_cnt = ?,
		    bytes_up = ?,
		    bytes_down = ?,
		    error_summary = ?,
		    finished_at = ?
		WHERE id = ?;
	`,
		run.Status,
		run.FilesScanned, run.UploadedCnt, run.DownloadedCnt, run.MovedCnt, run.DeletedCnt, run.ConflictCnt, run.FailedCnt,
		run.BytesUp, run.BytesDown, run.ErrorSummary, run.FinishedAt,
		run.ID,
	)
	if err != nil {
		return fmt.Errorf("update sync run %s: %w", run.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// ListSyncRuns returns recent sync runs optionally filtered by taskID.
func (s *Store) ListSyncRuns(ctx context.Context, taskID string, limit int) ([]SyncRun, error) {
	return s.ListSyncRunsByFilter(ctx, taskID, "", limit)
}

// ListSyncRunsByFilter returns recent sync runs optionally filtered by taskID and/or remoteID.
func (s *Store) ListSyncRunsByFilter(ctx context.Context, taskID, remoteID string, limit int) ([]SyncRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	query := `
		SELECT id, task_id, trigger_type, status,
		       files_scanned, uploaded_cnt, downloaded_cnt, moved_cnt, deleted_cnt, conflict_cnt, failed_cnt,
		       bytes_up, bytes_down, error_summary, started_at, finished_at
		FROM sync_runs WHERE 1=1
	`
	args := make([]any, 0, 3)
	if taskID != "" {
		query += " AND task_id = ?"
		args = append(args, taskID)
	}
	if remoteID != "" {
		query += " AND task_id IN (SELECT id FROM sync_tasks WHERE remote_id = ?)"
		args = append(args, remoteID)
	}
	query += " ORDER BY started_at DESC, rowid DESC LIMIT ?;"
	args = append(args, limit)

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sync runs: %w", err)
	}
	defer rows.Close()

	res := make([]SyncRun, 0)
	for rows.Next() {
		var r SyncRun
		if err := rows.Scan(
			&r.ID, &r.TaskID, &r.TriggerType, &r.Status,
			&r.FilesScanned, &r.UploadedCnt, &r.DownloadedCnt, &r.MovedCnt, &r.DeletedCnt, &r.ConflictCnt, &r.FailedCnt,
			&r.BytesUp, &r.BytesDown, &r.ErrorSummary, &r.StartedAt, &r.FinishedAt,
		); err != nil {
			return nil, fmt.Errorf("scan sync run: %w", err)
		}
		res = append(res, r)
	}
	return res, rows.Err()
}

// InsertSyncActions transactionally persists planned sync actions and returns their assigned autoincrement IDs.
func (s *Store) InsertSyncActions(ctx context.Context, runID, taskID string, actions []SyncActionRow) ([]int64, error) {
	if len(actions) == 0 {
		return []int64{}, nil
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin insert sync actions: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO sync_actions(
			run_id, task_id, phase, action_type, rel_path, target_path,
			entry_type, size, state, retry_count, next_retry_at, error_msg,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`)
	if err != nil {
		return nil, fmt.Errorf("prepare insert sync action: %w", err)
	}

	now := time.Now().Unix()
	ids := make([]int64, 0, len(actions))
	for _, a := range actions {
		entryType := a.EntryType
		if entryType == "" {
			entryType = "file"
		}
		state := a.State
		if state == "" {
			state = "pending"
		}
		createdAt := a.CreatedAt
		if createdAt == 0 {
			createdAt = now
		}
		updatedAt := a.UpdatedAt
		if updatedAt == 0 {
			updatedAt = now
		}
		res, err := stmt.ExecContext(ctx,
			runID, taskID, a.Phase, a.ActionType, a.RelPath, a.TargetPath,
			entryType, a.Size, state, a.RetryCount, a.NextRetryAt, a.ErrorMsg,
			createdAt, updatedAt,
		)
		if err != nil {
			_ = stmt.Close()
			return nil, fmt.Errorf("insert sync action %q: %w", a.RelPath, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			_ = stmt.Close()
			return nil, fmt.Errorf("last insert id for sync action: %w", err)
		}
		ids = append(ids, id)
	}
	if err := stmt.Close(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit insert sync actions: %w", err)
	}
	return ids, nil
}

// ListPendingSyncActions returns all pending actions for runID ordered strictly by phase ASC, id ASC.
func (s *Store) ListPendingSyncActions(ctx context.Context, runID string) ([]SyncActionRow, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT id, run_id, task_id, phase, action_type, rel_path, target_path,
		       entry_type, size, state, retry_count, next_retry_at, error_msg, created_at, updated_at
		FROM sync_actions
		WHERE run_id = ? AND state = 'pending'
		ORDER BY phase ASC, id ASC;
	`, runID)
	if err != nil {
		return nil, fmt.Errorf("list pending sync actions for run %s: %w", runID, err)
	}
	defer rows.Close()

	res := make([]SyncActionRow, 0)
	for rows.Next() {
		var a SyncActionRow
		if err := rows.Scan(
			&a.ID, &a.RunID, &a.TaskID, &a.Phase, &a.ActionType, &a.RelPath, &a.TargetPath,
			&a.EntryType, &a.Size, &a.State, &a.RetryCount, &a.NextRetryAt, &a.ErrorMsg, &a.CreatedAt, &a.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan sync action: %w", err)
		}
		res = append(res, a)
	}
	return res, rows.Err()
}

// UpdateSyncActionState updates the state and error_msg of a sync action.
// Transitions into 'failed' automatically increment retry_count.
func (s *Store) UpdateSyncActionState(ctx context.Context, actionID int64, state, errMsg string) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE sync_actions
		SET state = ?,
		    error_msg = ?,
		    retry_count = CASE WHEN ? = 'failed' THEN retry_count + 1 ELSE retry_count END,
		    updated_at = ?
		WHERE id = ?;
	`, state, errMsg, state, time.Now().Unix(), actionID)
	if err != nil {
		return fmt.Errorf("update sync action %d state: %w", actionID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// CommitActionResult atomically marks an action done, updates tree_baseline (delete then optional upsert),
// and appends a transfer_logs row inside a single SQLite transaction.
func (s *Store) CommitActionResult(ctx context.Context, taskID string, actionID int64, baselineUpsert *TreeBaselineRow, baselineDelete string, log TransferLog) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin commit action result: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().Unix()

	res, err := tx.ExecContext(ctx, `
		UPDATE sync_actions
		SET state = 'done', error_msg = '', updated_at = ?
		WHERE id = ? AND task_id = ?;
	`, now, actionID, taskID)
	if err != nil {
		return fmt.Errorf("mark sync action %d done: %w", actionID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	if baselineDelete != "" {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM tree_baseline WHERE task_id = ? AND rel_path = ?;",
			taskID, baselineDelete,
		); err != nil {
			return fmt.Errorf("delete tree_baseline %q: %w", baselineDelete, err)
		}
	}

	if baselineUpsert != nil {
		if _, err := tx.ExecContext(ctx, upsertBaselineSQL, baselineUpsertArgs(taskID, *baselineUpsert, now)...); err != nil {
			return fmt.Errorf("upsert tree_baseline %q: %w", baselineUpsert.RelPath, err)
		}
	}

	if log.TaskID == "" {
		log.TaskID = taskID
	}
	if log.Status == "" {
		log.Status = "success"
	}
	if log.CreatedAt == 0 {
		log.CreatedAt = now
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO transfer_logs(
			task_id, run_id, action_type, rel_path, target_path,
			bytes, duration_ms, status, error_msg, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`,
		log.TaskID, log.RunID, log.ActionType, log.RelPath, log.TargetPath,
		log.Bytes, log.DurationMs, log.Status, log.ErrorMsg, log.CreatedAt,
	); err != nil {
		return fmt.Errorf("insert transfer_log for action %d: %w", actionID, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit action result %d: %w", actionID, err)
	}
	return nil
}

// InsertConflict inserts a detected sync conflict record.
func (s *Store) InsertConflict(ctx context.Context, c ConflictRecord) error {
	if c.Status == "" {
		c.Status = "open"
	}
	if c.CreatedAt == 0 {
		c.CreatedAt = time.Now().Unix()
	}
	if c.LocalMetaJSON == "" {
		c.LocalMetaJSON = "{}"
	}
	if c.RemoteMetaJSON == "" {
		c.RemoteMetaJSON = "{}"
	}
	_, err := s.writeDB.ExecContext(ctx, `
		INSERT INTO conflicts(
			id, task_id, run_id, rel_path, conflict_type, resolution_applied,
			conflict_copy_path, local_meta_json, remote_meta_json, status, created_at, resolved_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`,
		c.ID, c.TaskID, c.RunID, c.RelPath, c.ConflictType, c.ResolutionApplied,
		c.ConflictCopyPath, c.LocalMetaJSON, c.RemoteMetaJSON, c.Status, c.CreatedAt, c.ResolvedAt,
	)
	if err != nil {
		return fmt.Errorf("insert conflict %s: %w", c.ID, err)
	}
	return nil
}

// RecordConflict persists a detected sync conflict while deduplicating repeated open
// skipped conflicts for the same (task_id, rel_path, conflict_type) so periodic runs
// do not accumulate unbounded identical open conflict rows.
func (s *Store) RecordConflict(ctx context.Context, c ConflictRecord) (inserted bool, err error) {
	if c.Status == "" {
		c.Status = "open"
	}
	if c.CreatedAt == 0 {
		c.CreatedAt = time.Now().Unix()
	}
	if c.LocalMetaJSON == "" {
		c.LocalMetaJSON = "{}"
	}
	if c.RemoteMetaJSON == "" {
		c.RemoteMetaJSON = "{}"
	}

	if c.Status != "open" || c.ResolutionApplied != "skipped" || c.ConflictCopyPath != "" {
		if err := s.InsertConflict(ctx, c); err != nil {
			return false, err
		}
		return true, nil
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin record conflict %s: %w", c.RelPath, err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM conflicts
		WHERE task_id = ? AND rel_path = ? AND conflict_type = ?
		  AND resolution_applied = 'skipped' AND conflict_copy_path = '' AND status = 'open'
		ORDER BY created_at DESC, rowid DESC;
	`, c.TaskID, c.RelPath, c.ConflictType)
	if err != nil {
		return false, fmt.Errorf("query existing open skipped conflicts for %q: %w", c.RelPath, err)
	}
	var existingIDs []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan existing conflict id: %w", scanErr)
		}
		existingIDs = append(existingIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}

	if len(existingIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE conflicts
			SET run_id = ?, local_meta_json = ?, remote_meta_json = ?, created_at = ?
			WHERE id = ?;
		`, c.RunID, c.LocalMetaJSON, c.RemoteMetaJSON, c.CreatedAt, existingIDs[0]); err != nil {
			return false, fmt.Errorf("update existing skipped conflict %s: %w", existingIDs[0], err)
		}
		for _, dupID := range existingIDs[1:] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM conflicts WHERE id = ?;`, dupID); err != nil {
				return false, fmt.Errorf("prune duplicate skipped conflict %s: %w", dupID, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit deduplicated conflict %q: %w", c.RelPath, err)
		}
		return false, nil
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO conflicts(
			id, task_id, run_id, rel_path, conflict_type, resolution_applied,
			conflict_copy_path, local_meta_json, remote_meta_json, status, created_at, resolved_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`,
		c.ID, c.TaskID, c.RunID, c.RelPath, c.ConflictType, c.ResolutionApplied,
		c.ConflictCopyPath, c.LocalMetaJSON, c.RemoteMetaJSON, c.Status, c.CreatedAt, c.ResolvedAt,
	); err != nil {
		return false, fmt.Errorf("insert conflict %s: %w", c.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit record conflict %s: %w", c.ID, err)
	}
	return true, nil
}

// ResolveOpenSkippedConflicts marks open skipped conflicts (without a conflict copy)
// as resolved once the affected relative paths have converged into tree_baseline.
func (s *Store) ResolveOpenSkippedConflicts(ctx context.Context, taskID string, relPaths []string) (int64, error) {
	if taskID == "" || len(relPaths) == 0 {
		return 0, nil
	}
	seen := make(map[string]struct{}, len(relPaths))
	unique := make([]string, 0, len(relPaths))
	for _, p := range relPaths {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		unique = append(unique, p)
	}
	if len(unique) == 0 {
		return 0, nil
	}

	now := time.Now().Unix()
	var total int64
	for start := 0; start < len(unique); start += batchDeleteChunkSize {
		end := start + batchDeleteChunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, 2+len(chunk))
		args = append(args, now, taskID)
		for _, p := range chunk {
			args = append(args, p)
		}
		res, err := s.writeDB.ExecContext(ctx, `
			UPDATE conflicts
			SET status = 'resolved', resolved_at = ?
			WHERE task_id = ?
			  AND status = 'open'
			  AND resolution_applied = 'skipped'
			  AND conflict_copy_path = ''
			  AND rel_path IN (`+placeholders+`);
		`, args...)
		if err != nil {
			return total, fmt.Errorf("resolve open skipped conflicts for %s: %w", taskID, err)
		}
		if affected, aerr := res.RowsAffected(); aerr == nil {
			total += affected
		}
	}
	return total, nil
}

// GetConflict retrieves a conflict record by ID.
func (s *Store) GetConflict(ctx context.Context, id string) (ConflictRecord, error) {
	var c ConflictRecord
	err := s.readDB.QueryRowContext(ctx, `
		SELECT id, task_id, run_id, rel_path, conflict_type, resolution_applied,
		       conflict_copy_path, local_meta_json, remote_meta_json, status, created_at, resolved_at
		FROM conflicts WHERE id = ?;
	`, id).Scan(
		&c.ID, &c.TaskID, &c.RunID, &c.RelPath, &c.ConflictType, &c.ResolutionApplied,
		&c.ConflictCopyPath, &c.LocalMetaJSON, &c.RemoteMetaJSON, &c.Status, &c.CreatedAt, &c.ResolvedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ConflictRecord{}, ErrNotFound
	}
	if err != nil {
		return ConflictRecord{}, fmt.Errorf("query conflict %s: %w", id, err)
	}
	return c, nil
}

// ResolveConflict updates a conflict's status (e.g., acknowledged or resolved) and resolved_at timestamp.
func (s *Store) ResolveConflict(ctx context.Context, id, status string) error {
	if status == "" {
		status = "resolved"
	}
	resolvedAt := time.Now().Unix()
	if status == "open" {
		resolvedAt = 0
	}
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE conflicts SET status = ?, resolved_at = ? WHERE id = ?;
	`, status, resolvedAt, id)
	if err != nil {
		return fmt.Errorf("resolve conflict %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// InsertTransferLog records a standalone file transfer or operation log entry.
func (s *Store) InsertTransferLog(ctx context.Context, l TransferLog) error {
	if l.Status == "" {
		l.Status = "success"
	}
	if l.CreatedAt == 0 {
		l.CreatedAt = time.Now().Unix()
	}
	_, err := s.writeDB.ExecContext(ctx, `
		INSERT INTO transfer_logs(
			task_id, run_id, action_type, rel_path, target_path,
			bytes, duration_ms, status, error_msg, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`,
		l.TaskID, l.RunID, l.ActionType, l.RelPath, l.TargetPath,
		l.Bytes, l.DurationMs, l.Status, l.ErrorMsg, l.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert transfer log: %w", err)
	}
	return nil
}
