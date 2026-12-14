package store

import (
	"context"
	"database/sql"
	"errors"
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
	var base TreeBaselineRow
	base.TaskID, base.RelPath = taskID, rel
	err := s.readDB.QueryRowContext(ctx, `SELECT entry_type, size, local_mtime_ns, remote_size, remote_mtime_ns, synced_at
		FROM tree_baseline WHERE task_id = ? AND rel_path = ?`, taskID, rel).Scan(
		&base.EntryType, &base.Size, &base.LocalModTimeNs, &base.RemoteSize, &base.RemoteModTimeNs, &base.SyncedAt)
	if err == nil {
		result.Baseline = &base
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	var local TreeLocalRow
	err = s.readDB.QueryRowContext(ctx, `SELECT entry_type, size, mtime_ns FROM tree_local WHERE task_id = ? AND rel_path = ?`, taskID, rel).
		Scan(&local.EntryType, &local.Size, &local.ModTimeNs)
	if err == nil {
		result.Local = &local
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	var remote TreeRemoteRow
	err = s.readDB.QueryRowContext(ctx, `SELECT entry_type, size, mtime_ns FROM tree_remote WHERE task_id = ? AND rel_path = ?`, taskID, rel).
		Scan(&remote.EntryType, &remote.Size, &remote.ModTimeNs)
	if err == nil {
		result.Remote = &remote
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	var action SyncActionRow
	action.TaskID = taskID
	err = s.readDB.QueryRowContext(ctx, `SELECT id, run_id, action_type, rel_path, target_path, entry_type, size, state, error_msg, created_at, updated_at
		FROM sync_actions WHERE task_id = ? AND (rel_path = ? OR target_path = ?) ORDER BY id DESC LIMIT 1`, taskID, rel, rel).
		Scan(&action.ID, &action.RunID, &action.ActionType, &action.RelPath, &action.TargetPath, &action.EntryType,
			&action.Size, &action.State, &action.ErrorMsg, &action.CreatedAt, &action.UpdatedAt)
	if err == nil {
		result.Action = &action
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	var log TransferLog
	log.TaskID = taskID
	err = s.readDB.QueryRowContext(ctx, `SELECT id, run_id, action_type, rel_path, target_path, bytes, status, error_msg, created_at
		FROM transfer_logs WHERE task_id = ? AND (rel_path = ? OR target_path = ?) ORDER BY id DESC LIMIT 1`, taskID, rel, rel).
		Scan(&log.ID, &log.RunID, &log.ActionType, &log.RelPath, &log.TargetPath, &log.Bytes, &log.Status, &log.ErrorMsg, &log.CreatedAt)
	if err == nil {
		result.Log = &log
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	return result, nil
}

// RetryableTransferLog only accepts the latest retained result for its path.
func (s *Store) RetryableTransferLog(ctx context.Context, taskID string, id int64) (TransferLog, error) {
	var log TransferLog
	err := s.readDB.QueryRowContext(ctx, `SELECT l.rel_path, l.action_type, l.created_at
		FROM transfer_logs l WHERE l.id = ? AND l.task_id = ? AND l.status IN ('failed', 'error')
		AND l.action_type IN ('upload', 'download') AND NOT EXISTS (
			SELECT 1 FROM transfer_logs n WHERE n.task_id = l.task_id AND n.id > l.id
			AND (n.rel_path = l.rel_path OR n.target_path = l.rel_path))
		AND NOT EXISTS (SELECT 1 FROM conflicts c WHERE c.task_id = l.task_id AND c.rel_path = l.rel_path
			AND c.status IN ('open', 'resolving'))
		AND NOT EXISTS (SELECT 1 FROM tree_baseline b WHERE b.task_id = l.task_id AND b.rel_path = l.rel_path AND b.synced_at > l.created_at)`,
		id, taskID).Scan(&log.RelPath, &log.ActionType, &log.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TransferLog{}, ErrNotFound
	}
	return log, err
}
