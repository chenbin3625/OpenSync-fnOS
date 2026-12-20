package store

import (
	"context"
	"database/sql"
	"fmt"
)

const syncActionColumns = `id, run_id, task_id, phase, action_type, rel_path, target_path,
	entry_type, size, state, retry_count, next_retry_at, error_msg,
	progress_json, created_at, updated_at`

const syncActionColumnsA = `a.id, a.run_id, a.task_id, a.phase, a.action_type, a.rel_path, a.target_path,
	a.entry_type, a.size, a.state, a.retry_count, a.next_retry_at, a.error_msg,
	a.progress_json, a.created_at, a.updated_at`

func scanSyncActions(rows *sql.Rows, label string, capHint int) ([]SyncActionRow, error) {
	if capHint < 0 {
		capHint = 0
	}
	res := make([]SyncActionRow, 0, capHint)
	for rows.Next() {
		var a SyncActionRow
		if err := rows.Scan(
			&a.ID, &a.RunID, &a.TaskID, &a.Phase, &a.ActionType, &a.RelPath, &a.TargetPath,
			&a.EntryType, &a.Size, &a.State, &a.RetryCount, &a.NextRetryAt, &a.ErrorMsg,
			&a.ProgressJSON, &a.CreatedAt, &a.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan %s: %w", label, err)
		}
		res = append(res, a)
	}
	return res, rows.Err()
}

// ListTaskActions returns recent sync_actions rows for taskID ordered by id DESC.
// Defaults to limit 100 and caps at 500.
func (s *Store) ListTaskActions(ctx context.Context, taskID string, limit int) ([]SyncActionRow, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	rows, err := s.readDB.QueryContext(ctx, `
		SELECT `+syncActionColumns+`
		FROM sync_actions
		WHERE task_id = ?
		ORDER BY id DESC
		LIMIT ?;
	`, taskID, limit)
	if err != nil {
		return nil, fmt.Errorf("list sync actions for task %s: %w", taskID, err)
	}
	defer rows.Close()

	return scanSyncActions(rows, "sync action", limit)
}
