package store

import "context"

// ListTrashLogs keeps the latest successful deletion record per trash path.
func (s *Store) ListTrashLogs(ctx context.Context, taskID string) (map[string]TransferLog, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT rel_path, target_path, created_at FROM transfer_logs
		WHERE task_id = ? AND action_type = 'trash_local' AND status = 'ok'
		ORDER BY created_at DESC, id DESC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	logs := make(map[string]TransferLog)
	for rows.Next() {
		var row TransferLog
		if err := rows.Scan(&row.RelPath, &row.TargetPath, &row.CreatedAt); err != nil {
			return nil, err
		}
		if _, exists := logs[row.TargetPath]; !exists {
			logs[row.TargetPath] = row
		}
	}
	return logs, rows.Err()
}
