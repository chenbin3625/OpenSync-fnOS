package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

type PathHistory struct {
	Baseline *TreeBaselineRow `json:"baseline,omitempty"`
	Action   *SyncActionRow   `json:"last_action,omitempty"`
	Log      *TransferLog     `json:"last_log,omitempty"`
	Local    *TreeLocalRow    `json:"-"`
	Remote   *TreeRemoteRow   `json:"-"`
}

func (s *Store) ReadPathHistory(ctx context.Context, taskID, rel string) (PathHistory, error) {
	var result PathHistory
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()

	var base TreeBaselineRow
	base.TaskID, base.RelPath = taskID, rel
	err = tx.QueryRowContext(ctx, `SELECT entry_type, size, local_mtime_ns, remote_size, remote_mtime_ns, synced_at
		FROM tree_baseline WHERE task_id = ? AND rel_path = ?`, taskID, rel).Scan(
		&base.EntryType, &base.Size, &base.LocalModTimeNs, &base.RemoteSize, &base.RemoteModTimeNs, &base.SyncedAt)
	if err == nil {
		result.Baseline = &base
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	var local TreeLocalRow
	err = tx.QueryRowContext(ctx, `SELECT entry_type, size, mtime_ns FROM tree_local WHERE task_id = ? AND rel_path = ?`, taskID, rel).
		Scan(&local.EntryType, &local.Size, &local.ModTimeNs)
	if err == nil {
		result.Local = &local
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	var remote TreeRemoteRow
	err = tx.QueryRowContext(ctx, `SELECT entry_type, size, mtime_ns FROM tree_remote WHERE task_id = ? AND rel_path = ?`, taskID, rel).
		Scan(&remote.EntryType, &remote.Size, &remote.ModTimeNs)
	if err == nil {
		result.Remote = &remote
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	var action SyncActionRow
	action.TaskID = taskID
	err = tx.QueryRowContext(ctx, `SELECT id, run_id, action_type, rel_path, target_path, entry_type, size, state, error_msg, created_at, updated_at
		FROM (
			SELECT id, run_id, action_type, rel_path, target_path, entry_type, size, state, error_msg, created_at, updated_at
			FROM sync_actions WHERE task_id = ? AND rel_path = ?
			UNION ALL
			SELECT id, run_id, action_type, rel_path, target_path, entry_type, size, state, error_msg, created_at, updated_at
			FROM sync_actions WHERE task_id = ? AND target_path = ? AND target_path != ''
		) ORDER BY id DESC LIMIT 1`, taskID, rel, taskID, rel).
		Scan(&action.ID, &action.RunID, &action.ActionType, &action.RelPath, &action.TargetPath, &action.EntryType,
			&action.Size, &action.State, &action.ErrorMsg, &action.CreatedAt, &action.UpdatedAt)
	if err == nil {
		result.Action = &action
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	var log TransferLog
	log.TaskID = taskID
	err = tx.QueryRowContext(ctx, `SELECT id, run_id, action_type, rel_path, target_path, bytes, status, error_msg, created_at
		FROM (
			SELECT id, run_id, action_type, rel_path, target_path, bytes, status, error_msg, created_at
			FROM transfer_logs WHERE task_id = ? AND rel_path = ?
			UNION ALL
			SELECT id, run_id, action_type, rel_path, target_path, bytes, status, error_msg, created_at
			FROM transfer_logs WHERE task_id = ? AND target_path = ? AND target_path != ''
		) ORDER BY id DESC LIMIT 1`, taskID, rel, taskID, rel).
		Scan(&log.ID, &log.RunID, &log.ActionType, &log.RelPath, &log.TargetPath, &log.Bytes, &log.Status, &log.ErrorMsg, &log.CreatedAt)
	if err == nil {
		result.Log = &log
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	return result, nil
}

const retryableTransferLogPredicates = `
	l.task_id = ? AND l.status IN ('failed', 'error')
	AND l.action_type IN ('upload', 'download')
	AND NOT EXISTS (
		SELECT 1 FROM transfer_logs n
		WHERE n.task_id = l.task_id AND n.rel_path = l.rel_path AND n.id > l.id
	)
	AND NOT EXISTS (
		SELECT 1 FROM transfer_logs n
		WHERE n.task_id = l.task_id AND n.target_path = l.rel_path AND n.target_path != '' AND n.id > l.id
	)
	AND NOT EXISTS (
		SELECT 1 FROM conflicts c
		WHERE c.task_id = l.task_id AND c.rel_path = l.rel_path AND c.status IN ('open', 'resolving')
	)
	AND NOT EXISTS (
		SELECT 1 FROM tree_baseline b
		WHERE b.task_id = l.task_id AND b.rel_path = l.rel_path AND b.synced_at > l.created_at
	)`

// RetryableTransferLog only accepts the latest retained result for its path.
func (s *Store) RetryableTransferLog(ctx context.Context, taskID string, id int64) (TransferLog, error) {
	var log TransferLog
	err := s.readDB.QueryRowContext(ctx, `SELECT l.rel_path, l.action_type, l.created_at
		FROM transfer_logs l WHERE l.id = ? AND `+retryableTransferLogPredicates,
		id, taskID).Scan(&log.RelPath, &log.ActionType, &log.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TransferLog{}, ErrNotFound
	}
	return log, err
}

// RetryableTransferLogs returns retryable transfer logs for taskID keyed by log ID.
func (s *Store) RetryableTransferLogs(ctx context.Context, taskID string, ids []int64) (map[int64]TransferLog, error) {
	if len(ids) == 0 {
		return map[int64]TransferLog{}, nil
	}
	seen := make(map[int64]struct{}, len(ids))
	unique := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	out := make(map[int64]TransferLog, len(unique))
	for start := 0; start < len(unique); start += batchDeleteChunkSize {
		end := min(start+batchDeleteChunkSize, len(unique))
		chunk := unique[start:end]
		args := make([]any, 0, 1+len(chunk))
		args = append(args, taskID)
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := s.readDB.QueryContext(ctx, `SELECT l.id, l.task_id, l.rel_path, l.action_type, l.created_at
			FROM transfer_logs l WHERE `+retryableTransferLogPredicates+` AND l.id IN (`+placeholders(len(chunk))+`);`,
			args...)
		if err != nil {
			return nil, fmt.Errorf("query retryable transfer logs for %s: %w", taskID, err)
		}
		for rows.Next() {
			var log TransferLog
			if err := rows.Scan(&log.ID, &log.TaskID, &log.RelPath, &log.ActionType, &log.CreatedAt); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan retryable transfer log for %s: %w", taskID, err)
			}
			out[log.ID] = log
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
