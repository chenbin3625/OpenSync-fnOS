package store

import (
	"context"
	"fmt"
)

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
		SELECT id, run_id, task_id, phase, action_type, rel_path, target_path,
		       entry_type, size, state, retry_count, next_retry_at, error_msg,
		       progress_json, created_at, updated_at
		FROM sync_actions
		WHERE task_id = ?
		ORDER BY id DESC
		LIMIT ?;
	`, taskID, limit)
	if err != nil {
		return nil, fmt.Errorf("list sync actions for task %s: %w", taskID, err)
	}
	defer rows.Close()

	res := make([]SyncActionRow, 0)
	for rows.Next() {
		var a SyncActionRow
		if err := rows.Scan(
			&a.ID, &a.RunID, &a.TaskID, &a.Phase, &a.ActionType, &a.RelPath, &a.TargetPath,
			&a.EntryType, &a.Size, &a.State, &a.RetryCount, &a.NextRetryAt, &a.ErrorMsg,
			&a.ProgressJSON, &a.CreatedAt, &a.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan sync action: %w", err)
		}
		res = append(res, a)
	}
	return res, rows.Err()
}
