package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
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
	// LocalScanType is incremental | partial | full; empty before the scan finished.
	LocalScanType   string `json:"local_scan_type"`
	LocalScanReason string `json:"local_scan_reason"`
}

// SyncActionRow maps directly to a row in the sync_actions table.
type SyncActionRow struct {
	ID           int64  `json:"id"`
	RunID        string `json:"run_id"`
	TaskID       string `json:"task_id"`
	Phase        int    `json:"phase"`
	ActionType   string `json:"action_type"`
	RelPath      string `json:"rel_path"`
	TargetPath   string `json:"target_path"`
	EntryType    string `json:"entry_type"`
	Size         int64  `json:"size"`
	State        string `json:"state"`
	RetryCount   int    `json:"retry_count"`
	NextRetryAt  int64  `json:"next_retry_at"`
	ErrorMsg     string `json:"error_msg"`
	ProgressJSON string `json:"progress_json"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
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
			bytes_up, bytes_down, error_summary, started_at, finished_at,
			local_scan_type, local_scan_reason
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`,
		run.ID, run.TaskID, run.TriggerType, run.Status,
		run.FilesScanned, run.UploadedCnt, run.DownloadedCnt, run.MovedCnt, run.DeletedCnt, run.ConflictCnt, run.FailedCnt,
		run.BytesUp, run.BytesDown, run.ErrorSummary, run.StartedAt, run.FinishedAt,
		run.LocalScanType, run.LocalScanReason,
	)
	if err != nil {
		return fmt.Errorf("create sync run %s: %w", run.ID, err)
	}
	return nil
}

const updateSyncRunSQL = `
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
		    finished_at = ?,
		    local_scan_type = ?,
		    local_scan_reason = ?
		WHERE id = ?`

func syncRunUpdateArgs(run SyncRun) []any {
	return []any{
		run.Status,
		run.FilesScanned, run.UploadedCnt, run.DownloadedCnt, run.MovedCnt, run.DeletedCnt, run.ConflictCnt, run.FailedCnt,
		run.BytesUp, run.BytesDown, run.ErrorSummary, run.FinishedAt,
		run.LocalScanType, run.LocalScanReason,
		run.ID,
	}
}

// UpdateSyncRun updates progress counters, status, error_summary, and finished_at for a sync run.
func (s *Store) UpdateSyncRun(ctx context.Context, run SyncRun) error {
	res, err := s.writeDB.ExecContext(ctx, updateSyncRunSQL, syncRunUpdateArgs(run)...)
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

// FinalizeSyncRun closes a batch and its action queue and updates its task in one transaction.
// The boolean is true only when this batch changed the current task state.
func (s *Store) FinalizeSyncRun(ctx context.Context, run SyncRun, taskStatus, taskError string, nextSyncAt int64) (bool, error) {
	if run.Status == "" || run.Status == "running" || run.FinishedAt <= 0 {
		return false, errors.New("finalize sync run: terminal result required")
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin sync run finalization: %w", err)
	}
	defer tx.Rollback()

	var rowID int64
	err = tx.QueryRowContext(ctx, updateSyncRunSQL+` AND task_id = ? AND status = 'running' RETURNING rowid`,
		append(syncRunUpdateArgs(run), run.TaskID)...).Scan(&rowID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("finalize sync run %s: %w", run.ID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE sync_actions
		SET state = 'skipped', error_msg = CASE WHEN error_msg = '' THEN ? ELSE error_msg END,
		    next_retry_at = 0, updated_at = ?
		WHERE run_id = ? AND state IN ('pending', 'running')`,
		"同步批次已结束，动作未完成或结果未确认", run.FinishedAt, run.ID); err != nil {
		return false, fmt.Errorf("finalize actions for sync run %s: %w", run.ID, err)
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE sync_tasks
		SET status = ?, last_error = ?, last_sync_at = ?, next_sync_at = ?, updated_at = ?
		WHERE id = ? AND NOT EXISTS (
			SELECT 1 FROM sync_runs WHERE task_id = sync_tasks.id AND rowid > ?
		)`, taskStatus, taskError, run.FinishedAt, nextSyncAt, time.Now().Unix(), run.TaskID, rowID)
	if err != nil {
		return false, fmt.Errorf("finalize task %s: %w", run.TaskID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit sync run %s finalization: %w", run.ID, err)
	}
	return affected > 0, nil
}

// RecoverInterruptedRuns must run with exclusive ownership of the data directory
// before any sync workers start.
//
// Multi-step actions (conflict keep-both, directory moves) checkpoint their
// completed steps in sync_actions.progress_json. When such a checkpoint exists,
// the interrupted batch keeps its remote cursor and the action stays pending so
// the next run can validate the recorded steps and finish the remaining ones.
// Everything else falls back to the previous behavior: unfinished actions are
// skipped and the next run rescans from scratch.
func (s *Store) RecoverInterruptedRuns(ctx context.Context) (int64, error) {
	const reason = "同步服务退出时批次尚未完成，下一次同步将重新扫描"
	const resumeReason = "同步服务退出时批次中断，下一次同步将校验断点后继续"
	now := time.Now().Unix()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin interrupted run recovery: %w", err)
	}
	defer tx.Rollback()

	// Identify tasks and runs whose interrupted actions carry step checkpoints.
	resumableTasks, resumableRuns, err := resumableCheckpointOwners(ctx, tx)
	if err != nil {
		return 0, err
	}

	if len(resumableTasks) == 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sync_tasks
			SET status = CASE WHEN status IN ('scanning', 'diffing', 'running') THEN 'error' ELSE status END,
			    last_error = CASE WHEN status IN ('scanning', 'diffing', 'running') THEN ? ELSE last_error END,
			    remote_cursor = '', cursor_updated_at = 0, updated_at = ?
			WHERE status IN ('scanning', 'diffing', 'running') OR id IN (
				SELECT task_id FROM sync_runs WHERE status = 'running'
			) OR id IN (
				SELECT task_id FROM conflicts WHERE status = 'resolving'
			)`, reason, now); err != nil {
			return 0, fmt.Errorf("recover interrupted tasks: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sync_tasks
			SET status = CASE WHEN status IN ('scanning', 'diffing', 'running') THEN 'error' ELSE status END,
			    last_error = CASE WHEN status IN ('scanning', 'diffing', 'running') THEN ? ELSE last_error END,
			    remote_cursor = '', cursor_updated_at = 0, updated_at = ?
			WHERE (status IN ('scanning', 'diffing', 'running') OR id IN (
				SELECT task_id FROM sync_runs WHERE status = 'running'
			) OR id IN (
				SELECT task_id FROM conflicts WHERE status = 'resolving'
			)) AND id NOT IN (`+placeholders(len(resumableTasks))+`)`,
			append([]any{reason, now}, sortedKeyArgs(resumableTasks)...)...); err != nil {
			return 0, fmt.Errorf("recover interrupted tasks: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sync_tasks
			SET status = CASE WHEN status IN ('scanning', 'diffing', 'running') THEN 'error' ELSE status END,
			    last_error = CASE WHEN status IN ('scanning', 'diffing', 'running') THEN ? ELSE last_error END,
			    updated_at = ?
			WHERE id IN (`+placeholders(len(resumableTasks))+`)`,
			append([]any{resumeReason, now}, sortedKeyArgs(resumableTasks)...)...); err != nil {
			return 0, fmt.Errorf("recover resumable tasks: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE conflicts SET status = 'open', resolved_at = 0 WHERE status = 'resolving'"); err != nil {
		return 0, fmt.Errorf("release interrupted conflicts: %w", err)
	}
	// Close leftovers from already-terminal batches, except checkpointed actions
	// whose run was preserved for action-level recovery.
	if _, err := tx.ExecContext(ctx, `
		UPDATE sync_actions SET state = 'skipped',
		    error_msg = CASE WHEN error_msg = '' THEN ? ELSE error_msg END,
		    next_retry_at = 0, updated_at = ?
		WHERE state IN ('pending', 'running') AND run_id IN (
			SELECT id FROM sync_runs WHERE status IN ('cancelled', 'success', 'partial', 'failed')
		) AND run_id NOT IN (
			SELECT id FROM sync_runs WHERE status = 'cancelled' AND error_summary = ?
		)`, "同步批次已结束，动作未完成或结果未确认", now, resumeReason); err != nil {
		return 0, fmt.Errorf("close unfinished historical actions: %w", err)
	}
	// Unfinished actions without a checkpoint follow the legacy rescan path.
	if _, err := tx.ExecContext(ctx, `
		UPDATE sync_actions SET state = 'skipped', error_msg = ?, next_retry_at = 0, updated_at = ?
		WHERE state IN ('pending', 'running') AND progress_json = '' AND run_id IN (
			SELECT id FROM sync_runs WHERE status = 'running'
		)`, reason, now); err != nil {
		return 0, fmt.Errorf("mark interrupted actions skipped: %w", err)
	}
	// Checkpointed actions stay resumable: normalize an in-flight state back to
	// pending while keeping the recorded step progress.
	if _, err := tx.ExecContext(ctx, `
		UPDATE sync_actions SET state = 'pending', updated_at = ?
		WHERE state = 'running' AND progress_json <> '' AND run_id IN (
			SELECT id FROM sync_runs WHERE status = 'running'
		)`, now); err != nil {
		return 0, fmt.Errorf("preserve checkpointed actions: %w", err)
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE sync_runs SET status = 'cancelled',
		    error_summary = CASE WHEN id IN (`+placeholders(len(resumableRuns))+`) THEN ? ELSE ? END,
		    finished_at = max(started_at, ?)
		WHERE status = 'running'`,
		append(sortedKeyArgs(resumableRuns), resumeReason, reason, now)...)
	if err != nil {
		return 0, fmt.Errorf("recover interrupted runs: %w", err)
	}
	count, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit interrupted run recovery: %w", err)
	}
	return count, nil
}

func resumableCheckpointOwners(ctx context.Context, tx *sql.Tx) (map[string]struct{}, map[string]struct{}, error) {
	tasks := make(map[string]struct{})
	runs := make(map[string]struct{})
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT a.run_id, a.task_id
		FROM sync_actions a
		JOIN sync_runs r ON r.id = a.run_id
		WHERE r.status = 'running' AND a.state IN ('pending', 'running') AND a.progress_json <> '';`)
	if err != nil {
		return nil, nil, fmt.Errorf("query resumable actions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var runID, taskID string
		if err := rows.Scan(&runID, &taskID); err != nil {
			return nil, nil, fmt.Errorf("scan resumable action owner: %w", err)
		}
		runs[runID] = struct{}{}
		tasks[taskID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return tasks, runs, nil
}

// placeholders returns n comma-separated SQL placeholders.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func sortedKeyArgs(set map[string]struct{}) []any {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	return args
}

// LocalScanInfo describes how a task's most recent finished run read the local tree.
type LocalScanInfo struct {
	RunID     string `json:"run_id"`
	Type      string `json:"type"`
	Reason    string `json:"reason"`
	ScannedAt int64  `json:"scanned_at"`
}

// LatestLocalScans returns, per task, the local scan of its most recent run that recorded one.
func (s *Store) LatestLocalScans(ctx context.Context) (map[string]LocalScanInfo, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT t.id, r.id, r.local_scan_type, r.local_scan_reason, r.started_at
		FROM sync_tasks t
		JOIN sync_runs r ON r.rowid = (
			SELECT x.rowid FROM sync_runs x
			WHERE x.task_id = t.id AND x.local_scan_type != ''
			ORDER BY x.started_at DESC, x.rowid DESC LIMIT 1
		);`)
	if err != nil {
		return nil, fmt.Errorf("query latest local scans: %w", err)
	}
	defer rows.Close()
	out := make(map[string]LocalScanInfo)
	for rows.Next() {
		var taskID string
		var info LocalScanInfo
		if err := rows.Scan(&taskID, &info.RunID, &info.Type, &info.Reason, &info.ScannedAt); err != nil {
			return nil, fmt.Errorf("scan latest local scan: %w", err)
		}
		out[taskID] = info
	}
	return out, rows.Err()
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
		       bytes_up, bytes_down, error_summary, started_at, finished_at,
		       local_scan_type, local_scan_reason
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
			&r.LocalScanType, &r.LocalScanReason,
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
			progress_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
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
			a.ProgressJSON, createdAt, updatedAt,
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
		       entry_type, size, state, retry_count, next_retry_at, error_msg,
		       progress_json, created_at, updated_at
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
			&a.EntryType, &a.Size, &a.State, &a.RetryCount, &a.NextRetryAt, &a.ErrorMsg,
			&a.ProgressJSON, &a.CreatedAt, &a.UpdatedAt,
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

// CheckpointSyncActionProgress persists step-level progress for a still-unfinished
// multi-step action so an interrupted process can validate and resume it.
func (s *Store) CheckpointSyncActionProgress(ctx context.Context, actionID int64, progressJSON string) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE sync_actions SET progress_json = ?, updated_at = ?
		WHERE id = ? AND state IN ('pending', 'running');
	`, progressJSON, time.Now().Unix(), actionID)
	if err != nil {
		return fmt.Errorf("checkpoint sync action %d: %w", actionID, err)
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

// ListResumableSyncActions returns unfinished actions of interrupted (cancelled)
// runs that carry a step checkpoint, ordered by phase and id.
func (s *Store) ListResumableSyncActions(ctx context.Context, taskID string) ([]SyncActionRow, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT id, run_id, task_id, phase, action_type, rel_path, target_path,
		       entry_type, size, state, retry_count, next_retry_at, error_msg,
		       progress_json, created_at, updated_at
		FROM sync_actions
		WHERE task_id = ? AND state IN ('pending', 'running') AND progress_json <> ''
		  AND run_id IN (SELECT id FROM sync_runs WHERE status = 'cancelled')
		ORDER BY phase ASC, id ASC;
	`, taskID)
	if err != nil {
		return nil, fmt.Errorf("list resumable sync actions for task %s: %w", taskID, err)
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
			return nil, fmt.Errorf("scan resumable sync action: %w", err)
		}
		res = append(res, a)
	}
	return res, rows.Err()
}

// CompletedMoveTarget identifies a move action that already finished in a run.
type CompletedMoveTarget struct {
	ActionType string
	TargetPath string
}

// ListCompletedMoveTargets returns the action_type and target_path of all 'done'
// move actions recorded under runID.
func (s *Store) ListCompletedMoveTargets(ctx context.Context, runID string) ([]CompletedMoveTarget, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT action_type, target_path
		FROM sync_actions
		WHERE run_id = ? AND state = 'done'
		  AND action_type IN ('move_local', 'move_remote')
		  AND target_path <> ''
		ORDER BY id ASC;
	`, runID)
	if err != nil {
		return nil, fmt.Errorf("list completed move targets for run %s: %w", runID, err)
	}
	defer rows.Close()

	res := make([]CompletedMoveTarget, 0)
	for rows.Next() {
		var item CompletedMoveTarget
		if err := rows.Scan(&item.ActionType, &item.TargetPath); err != nil {
			return nil, fmt.Errorf("scan completed move target: %w", err)
		}
		res = append(res, item)
	}
	return res, rows.Err()
}

// HasResumableSyncActions reports whether taskID has checkpointed actions from an
// interrupted run waiting for recovery.
func (s *Store) HasResumableSyncActions(ctx context.Context, taskID string) (bool, error) {
	var exists int
	err := s.readDB.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM sync_actions
			WHERE task_id = ? AND state IN ('pending', 'running') AND progress_json <> ''
			  AND run_id IN (SELECT id FROM sync_runs WHERE status = 'cancelled')
		);`, taskID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check resumable sync actions for task %s: %w", taskID, err)
	}
	return exists != 0, nil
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

// CommitFileBaselineAndLog atomically updates one baseline row and appends its transfer log.
func (s *Store) CommitFileBaselineAndLog(ctx context.Context, taskID string, upsert *TreeBaselineRow, deletePath string, log TransferLog) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin commit file baseline: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if deletePath != "" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM tree_baseline WHERE task_id = ? AND rel_path = ?;", taskID, deletePath); err != nil {
			return fmt.Errorf("delete tree_baseline %q: %w", deletePath, err)
		}
	}
	if upsert != nil {
		if _, err := tx.ExecContext(ctx, upsertBaselineSQL, baselineUpsertArgs(taskID, *upsert, time.Now().Unix())...); err != nil {
			return fmt.Errorf("upsert tree_baseline %q: %w", upsert.RelPath, err)
		}
		if log.RunID != "" && log.TargetPath != "" && log.RelPath == upsert.RelPath {
			var field, original, copyPath string
			switch log.ActionType {
			case "upload":
				field, original, copyPath = "$.copy", log.TargetPath, log.RelPath
			case "conflict_keep_both":
				field, original, copyPath = "$.main", log.RelPath, log.TargetPath
			}
			if field != "" {
				version, err := json.Marshal(upsert)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE conflicts SET file_versions_json = json_set(file_versions_json, ?, json(?))
					WHERE task_id = ? AND run_id = ? AND rel_path = ? AND conflict_copy_path = ?
					  AND resolution_applied = 'keep_both_rename_local' AND status = 'open'
					  AND json_type(file_versions_json, ?) IS NULL`, field, string(version),
					taskID, log.RunID, original, copyPath, field); err != nil {
					return fmt.Errorf("record conflict file version: %w", err)
				}
			}
		}
	}
	if log.TaskID == "" {
		log.TaskID = taskID
	}
	if log.Status == "" {
		log.Status = "success"
	}
	if log.CreatedAt == 0 {
		log.CreatedAt = time.Now().Unix()
	}
	if log.ActionType != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transfer_logs(
				task_id, run_id, action_type, rel_path, target_path,
				bytes, duration_ms, status, error_msg, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
		`, log.TaskID, log.RunID, log.ActionType, log.RelPath, log.TargetPath,
			log.Bytes, log.DurationMs, log.Status, log.ErrorMsg, log.CreatedAt); err != nil {
			return fmt.Errorf("insert transfer log: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit file baseline and log: %w", err)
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
			conflict_copy_path, local_meta_json, remote_meta_json, status, created_at, resolved_at,
			reason, suggestion
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`,
		c.ID, c.TaskID, c.RunID, c.RelPath, c.ConflictType, c.ResolutionApplied,
		c.ConflictCopyPath, c.LocalMetaJSON, c.RemoteMetaJSON, c.Status, c.CreatedAt, c.ResolvedAt,
		c.Reason, c.Suggestion,
	)
	if err != nil {
		return fmt.Errorf("insert conflict %s: %w", c.ID, err)
	}
	return nil
}

func normalizeConflictRecord(c ConflictRecord) ConflictRecord {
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
	return c
}

func recordConflictTx(ctx context.Context, tx *sql.Tx, c ConflictRecord) (inserted bool, err error) {
	c = normalizeConflictRecord(c)

	if c.Status == "open" && c.ResolutionApplied == "skipped" && c.ConflictCopyPath == "" {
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
				SET run_id = ?, local_meta_json = ?, remote_meta_json = ?, created_at = ?,
				    reason = ?, suggestion = ?
				WHERE id = ?;
			`, c.RunID, c.LocalMetaJSON, c.RemoteMetaJSON, c.CreatedAt, c.Reason, c.Suggestion, existingIDs[0]); err != nil {
				return false, fmt.Errorf("update existing skipped conflict %s: %w", existingIDs[0], err)
			}
			for _, dupID := range existingIDs[1:] {
				if _, err := tx.ExecContext(ctx, `DELETE FROM conflicts WHERE id = ?;`, dupID); err != nil {
					return false, fmt.Errorf("prune duplicate skipped conflict %s: %w", dupID, err)
				}
			}
			return false, nil
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO conflicts(
			id, task_id, run_id, rel_path, conflict_type, resolution_applied,
			conflict_copy_path, local_meta_json, remote_meta_json, status, created_at, resolved_at,
			reason, suggestion
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`,
		c.ID, c.TaskID, c.RunID, c.RelPath, c.ConflictType, c.ResolutionApplied,
		c.ConflictCopyPath, c.LocalMetaJSON, c.RemoteMetaJSON, c.Status, c.CreatedAt, c.ResolvedAt,
		c.Reason, c.Suggestion,
	); err != nil {
		return false, fmt.Errorf("insert conflict %s: %w", c.ID, err)
	}
	return true, nil
}

// RecordConflict persists a detected sync conflict while deduplicating repeated open
// skipped conflicts for the same (task_id, rel_path, conflict_type) so periodic runs
// do not accumulate unbounded identical open conflict rows.
func (s *Store) RecordConflict(ctx context.Context, c ConflictRecord) (inserted bool, err error) {
	c = normalizeConflictRecord(c)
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

	inserted, err = recordConflictTx(ctx, tx, c)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit record conflict %q: %w", c.RelPath, err)
	}
	return inserted, nil
}

type conflictDedupKey struct {
	taskID       string
	relPath      string
	conflictType string
}

// RecordConflicts persists a batch of sync conflicts in a single transaction while
// preserving open-skipped deduplication in O(N + M) time, returning how many rows
// were newly inserted and the index of the first newly inserted record (or -1).
func (s *Store) RecordConflicts(ctx context.Context, records []ConflictRecord) (inserted int, firstInsertedIdx int, err error) {
	firstInsertedIdx = -1
	if len(records) == 0 {
		return 0, -1, nil
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, -1, fmt.Errorf("begin record conflicts batch: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Preload existing open skipped conflicts once per distinct task_id so large
	// batches deduplicate in memory without O(N^2) per-row table scans.
	dedupTasks := make(map[string]struct{})
	for i := range records {
		c := normalizeConflictRecord(records[i])
		if c.Status == "open" && c.ResolutionApplied == "skipped" && c.ConflictCopyPath == "" {
			dedupTasks[c.TaskID] = struct{}{}
		}
	}

	existingByKey := make(map[conflictDedupKey][]string)
	for taskID := range dedupTasks {
		rows, qErr := tx.QueryContext(ctx, `
			SELECT id, rel_path, conflict_type FROM conflicts
			WHERE task_id = ? AND resolution_applied = 'skipped'
			  AND conflict_copy_path = '' AND status = 'open'
			ORDER BY created_at DESC, rowid DESC;
		`, taskID)
		if qErr != nil {
			return 0, -1, fmt.Errorf("preload open skipped conflicts for task %s: %w", taskID, qErr)
		}
		for rows.Next() {
			var id, relPath, ctype string
			if scanErr := rows.Scan(&id, &relPath, &ctype); scanErr != nil {
				_ = rows.Close()
				return 0, -1, fmt.Errorf("scan preloaded conflict: %w", scanErr)
			}
			k := conflictDedupKey{taskID: taskID, relPath: relPath, conflictType: ctype}
			existingByKey[k] = append(existingByKey[k], id)
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return 0, -1, rErr
		}
		if cErr := rows.Close(); cErr != nil {
			return 0, -1, cErr
		}
	}

	insertStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO conflicts(
			id, task_id, run_id, rel_path, conflict_type, resolution_applied,
			conflict_copy_path, local_meta_json, remote_meta_json, status, created_at, resolved_at,
			reason, suggestion
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`)
	if err != nil {
		return 0, -1, fmt.Errorf("prepare conflict insert: %w", err)
	}
	defer insertStmt.Close()

	updateStmt, err := tx.PrepareContext(ctx, `
		UPDATE conflicts
		SET run_id = ?, local_meta_json = ?, remote_meta_json = ?, created_at = ?,
		    reason = ?, suggestion = ?
		WHERE id = ?;
	`)
	if err != nil {
		return 0, -1, fmt.Errorf("prepare conflict update: %w", err)
	}
	defer updateStmt.Close()

	deleteStmt, err := tx.PrepareContext(ctx, `DELETE FROM conflicts WHERE id = ?;`)
	if err != nil {
		return 0, -1, fmt.Errorf("prepare conflict delete: %w", err)
	}
	defer deleteStmt.Close()

	for i, raw := range records {
		c := normalizeConflictRecord(raw)
		if c.Status == "open" && c.ResolutionApplied == "skipped" && c.ConflictCopyPath == "" {
			k := conflictDedupKey{taskID: c.TaskID, relPath: c.RelPath, conflictType: c.ConflictType}
			if existingIDs := existingByKey[k]; len(existingIDs) > 0 {
				if _, err := updateStmt.ExecContext(ctx, c.RunID, c.LocalMetaJSON, c.RemoteMetaJSON, c.CreatedAt, c.Reason, c.Suggestion, existingIDs[0]); err != nil {
					return 0, -1, fmt.Errorf("update existing skipped conflict %s: %w", existingIDs[0], err)
				}
				for _, dupID := range existingIDs[1:] {
					if _, err := deleteStmt.ExecContext(ctx, dupID); err != nil {
						return 0, -1, fmt.Errorf("prune duplicate skipped conflict %s: %w", dupID, err)
					}
				}
				existingByKey[k] = existingIDs[:1]
				continue
			}
			if _, err := insertStmt.ExecContext(ctx,
				c.ID, c.TaskID, c.RunID, c.RelPath, c.ConflictType, c.ResolutionApplied,
				c.ConflictCopyPath, c.LocalMetaJSON, c.RemoteMetaJSON, c.Status, c.CreatedAt, c.ResolvedAt,
				c.Reason, c.Suggestion,
			); err != nil {
				return 0, -1, fmt.Errorf("insert conflict %s: %w", c.ID, err)
			}
			existingByKey[k] = []string{c.ID}
			if firstInsertedIdx < 0 {
				firstInsertedIdx = i
			}
			inserted++
			continue
		}

		if _, err := insertStmt.ExecContext(ctx,
			c.ID, c.TaskID, c.RunID, c.RelPath, c.ConflictType, c.ResolutionApplied,
			c.ConflictCopyPath, c.LocalMetaJSON, c.RemoteMetaJSON, c.Status, c.CreatedAt, c.ResolvedAt,
			c.Reason, c.Suggestion,
		); err != nil {
			return 0, -1, fmt.Errorf("insert conflict %s: %w", c.ID, err)
		}
		if firstInsertedIdx < 0 {
			firstInsertedIdx = i
		}
		inserted++
	}

	if err := tx.Commit(); err != nil {
		return 0, -1, fmt.Errorf("commit record conflicts batch: %w", err)
	}
	return inserted, firstInsertedIdx, nil
}

// AcknowledgeAllConflicts marks all matching open conflicts as acknowledged.
func (s *Store) AcknowledgeAllConflicts(ctx context.Context, remoteID, taskID string) (int64, error) {
	now := time.Now().Unix()
	query := `UPDATE conflicts SET status = 'acknowledged', resolved_at = ? WHERE status = 'open'`
	args := []any{now}
	if tid := strings.TrimSpace(taskID); tid != "" {
		query += ` AND task_id = ?`
		args = append(args, tid)
	}
	if rid := strings.TrimSpace(remoteID); rid != "" {
		query += ` AND task_id IN (SELECT id FROM sync_tasks WHERE remote_id = ?)`
		args = append(args, rid)
	}
	query += `;`
	res, err := s.writeDB.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("acknowledge all conflicts: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return affected, nil
}

// OpenConflictsByRemote returns the count of open conflicts grouped by remote_id.
func (s *Store) OpenConflictsByRemote(ctx context.Context) (map[string]int, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT t.remote_id, COUNT(*)
		FROM conflicts c
		JOIN sync_tasks t ON t.id = c.task_id
		WHERE c.status = 'open'
		GROUP BY t.remote_id;
	`)
	if err != nil {
		return nil, fmt.Errorf("query open conflicts by remote: %w", err)
	}
	defer rows.Close()

	out := make(map[string]int)
	for rows.Next() {
		var rid string
		var cnt int
		if err := rows.Scan(&rid, &cnt); err != nil {
			return nil, fmt.Errorf("scan open conflicts by remote: %w", err)
		}
		out[rid] = cnt
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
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
		       conflict_copy_path, local_meta_json, remote_meta_json, status, created_at, resolved_at, file_versions_json,
		       reason, suggestion
		FROM conflicts WHERE id = ?;
	`, id).Scan(
		&c.ID, &c.TaskID, &c.RunID, &c.RelPath, &c.ConflictType, &c.ResolutionApplied,
		&c.ConflictCopyPath, &c.LocalMetaJSON, &c.RemoteMetaJSON, &c.Status, &c.CreatedAt, &c.ResolvedAt, &c.FileVersionsJSON,
		&c.Reason, &c.Suggestion,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ConflictRecord{}, ErrNotFound
	}
	if err != nil {
		return ConflictRecord{}, fmt.Errorf("query conflict %s: %w", id, err)
	}
	return c, nil
}

// RecordConflictWinner checkpoints the published remote winner before the local
// copy is moved. A retry can finish publishing and cleaning up the same version.
func (s *Store) RecordConflictWinner(ctx context.Context, id string, winner TreeBaselineRow) error {
	version, err := json.Marshal(winner)
	if err != nil {
		return err
	}
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE conflicts SET file_versions_json = json_set(file_versions_json, '$.winner', json(?))
		WHERE id = ? AND status = 'resolving' AND json_type(file_versions_json, '$.winner') IS NULL
	`, string(version), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrConflict
	}
	return err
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
		UPDATE conflicts SET status = ?, resolved_at = ?
		WHERE id = ? AND status IN ('open', 'resolving');
	`, status, resolvedAt, id)
	if err != nil {
		return fmt.Errorf("resolve conflict %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		var exists int
		if qerr := s.readDB.QueryRowContext(ctx, "SELECT 1 FROM conflicts WHERE id = ?;", id).Scan(&exists); errors.Is(qerr, sql.ErrNoRows) {
			return ErrNotFound
		}
		return ErrConflict
	}
	return nil
}

// ClaimConflict atomically reserves an open conflict for one resolver.
func (s *Store) ClaimConflict(ctx context.Context, id string) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE conflicts SET status = 'resolving'
		WHERE id = ? AND status = 'open';
	`, id)
	if err != nil {
		return fmt.Errorf("claim conflict %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected > 0 {
		return nil
	}
	var status string
	if err := s.readDB.QueryRowContext(ctx, "SELECT status FROM conflicts WHERE id = ?;", id).Scan(&status); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	return ErrConflict
}

// ReleaseConflict returns a claimed conflict to the open state after a failed resolution attempt.
func (s *Store) ReleaseConflict(ctx context.Context, id string) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE conflicts SET status = 'open', resolved_at = 0
		WHERE id = ? AND status = 'resolving';
	`, id)
	if err != nil {
		return fmt.Errorf("release conflict %s: %w", id, err)
	}
	if affected, err := res.RowsAffected(); err == nil && affected == 0 {
		return ErrConflict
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
