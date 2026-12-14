package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AuditRun is the persisted summary of a full content-hash audit.
type AuditRun struct {
	ID                 string `json:"id"`
	TaskID             string `json:"task_id"`
	TriggerType        string `json:"trigger_type"`
	Status             string `json:"status"`
	TotalFiles         int    `json:"total_files"`
	ProcessedFiles     int    `json:"processed_files"`
	MatchedFiles       int    `json:"matched_files"`
	MismatchFiles      int    `json:"mismatch_files"`
	UnverifiableFiles  int    `json:"unverifiable_files"`
	SkippedFiles       int    `json:"skipped_files"`
	ErrorFiles         int    `json:"error_files"`
	LocalHashAlgo      string `json:"local_hash_algo"`
	AuditMode          string `json:"audit_mode"`
	SamplePercent      int    `json:"sample_percent"`
	CandidateFiles     int    `json:"candidate_files"`
	ConflictFiles      int    `json:"conflict_files"`
	ReadBudgetBytes    int64  `json:"read_budget_bytes"`
	ReadBytes          int64  `json:"read_bytes"`
	BudgetSkippedFiles int    `json:"budget_skipped_files"`
	Incomplete         bool   `json:"incomplete"`
	ErrorSummary       string `json:"error_summary"`
	StartedAt          int64  `json:"started_at"`
	FinishedAt         int64  `json:"finished_at"`
}

// AuditItem is one file-level audit result. Plaintext and ciphertext hash
// evidence are stored in separate columns by design.
type AuditItem struct {
	ID                     int64  `json:"id"`
	RunID                  string `json:"run_id"`
	TaskID                 string `json:"task_id"`
	RelPath                string `json:"rel_path"`
	Status                 string `json:"status"`
	Reason                 string `json:"reason"`
	Size                   int64  `json:"size"`
	LocalHashAlgo          string `json:"local_hash_algo"`
	LocalHash              string `json:"local_hash"`
	BaselineLocalHashAlgo  string `json:"baseline_local_hash_algo"`
	BaselineLocalHash      string `json:"baseline_local_hash"`
	RemoteHashAlgo         string `json:"remote_hash_algo"`
	RemoteHash             string `json:"remote_hash"`
	BaselineRemoteHashAlgo string `json:"baseline_remote_hash_algo"`
	BaselineRemoteHash     string `json:"baseline_remote_hash"`
	RemoteETag             string `json:"remote_etag"`
	BaselineRemoteETag     string `json:"baseline_remote_etag"`
	CreatedAt              int64  `json:"created_at"`
}

// AuditItemFilter selects a page of audit items for API browsing.
type AuditItemFilter struct {
	RunID  string
	Status string
	Query  string
	Limit  int
	Offset int
}

// AuditItemPage is a filtered page of audit items.
type AuditItemPage struct {
	Items  []AuditItem `json:"items"`
	Total  int         `json:"total"`
	Limit  int         `json:"limit"`
	Offset int         `json:"offset"`
}

func auditRunMode(mode string) string {
	if mode == "" {
		return "full"
	}
	return mode
}

func (s *Store) CreateAuditRun(ctx context.Context, run AuditRun) error {
	_, err := s.writeDB.ExecContext(ctx, `
		INSERT INTO audit_runs(
			id, task_id, trigger_type, status, total_files, processed_files,
			matched_files, mismatch_files, unverifiable_files, skipped_files,
			error_files, local_hash_algo, audit_mode, sample_percent, candidate_files, conflict_files,
			read_budget_bytes, read_bytes, budget_skipped_files, incomplete, error_summary, started_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`, run.ID, run.TaskID, run.TriggerType, run.Status, run.TotalFiles, run.ProcessedFiles,
		run.MatchedFiles, run.MismatchFiles, run.UnverifiableFiles, run.SkippedFiles,
		run.ErrorFiles, run.LocalHashAlgo, auditRunMode(run.AuditMode), run.SamplePercent, run.CandidateFiles, run.ConflictFiles,
		run.ReadBudgetBytes, run.ReadBytes, run.BudgetSkippedFiles, run.Incomplete, run.ErrorSummary, run.StartedAt, run.FinishedAt)
	if err != nil {
		return fmt.Errorf("create audit run %s: %w", run.ID, err)
	}
	return nil
}

func (s *Store) UpdateAuditRunProgress(ctx context.Context, runID string, total, processed, matched, mismatch, unverifiable, skipped, failed int) error {
	_, err := s.writeDB.ExecContext(ctx, `
		UPDATE audit_runs
		SET total_files = ?, processed_files = ?, matched_files = ?, mismatch_files = ?,
		    unverifiable_files = ?, skipped_files = ?, error_files = ?
		WHERE id = ?;
	`, total, processed, matched, mismatch, unverifiable, skipped, failed, runID)
	if err != nil {
		return fmt.Errorf("update audit progress %s: %w", runID, err)
	}
	return nil
}

func (s *Store) FinalizeAuditRun(ctx context.Context, run AuditRun) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE audit_runs
		SET status = ?, total_files = ?, processed_files = ?, matched_files = ?,
		    mismatch_files = ?, unverifiable_files = ?, skipped_files = ?, error_files = ?,
		    local_hash_algo = ?, audit_mode = ?, sample_percent = ?, candidate_files = ?, conflict_files = ?,
		    read_budget_bytes = ?, read_bytes = ?, budget_skipped_files = ?, incomplete = ?,
		    error_summary = ?, finished_at = ?
		WHERE id = ?;
	`, run.Status, run.TotalFiles, run.ProcessedFiles, run.MatchedFiles,
		run.MismatchFiles, run.UnverifiableFiles, run.SkippedFiles, run.ErrorFiles,
		run.LocalHashAlgo, auditRunMode(run.AuditMode), run.SamplePercent, run.CandidateFiles, run.ConflictFiles,
		run.ReadBudgetBytes, run.ReadBytes, run.BudgetSkippedFiles, run.Incomplete, run.ErrorSummary, run.FinishedAt, run.ID)
	if err != nil {
		return fmt.Errorf("finalize audit run %s: %w", run.ID, err)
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

func (s *Store) UpdateAuditReadProgress(ctx context.Context, run AuditRun) error {
	_, err := s.writeDB.ExecContext(ctx, `UPDATE audit_runs
		SET read_budget_bytes = ?, read_bytes = ?, budget_skipped_files = ?, incomplete = ?, conflict_files = ?, candidate_files = ?
		WHERE id = ?`, run.ReadBudgetBytes, run.ReadBytes, run.BudgetSkippedFiles, run.Incomplete, run.ConflictFiles, run.CandidateFiles, run.ID)
	return err
}

func (s *Store) AppendAuditItems(ctx context.Context, items []AuditItem) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO audit_items(
			run_id, task_id, rel_path, status, reason, size,
			local_hash_algo, local_hash, baseline_local_hash_algo, baseline_local_hash,
			remote_hash_algo, remote_hash, baseline_remote_hash_algo, baseline_remote_hash,
			remote_etag, baseline_remote_etag, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().Unix()
	for _, item := range items {
		createdAt := item.CreatedAt
		if createdAt == 0 {
			createdAt = now
		}
		if _, err := stmt.ExecContext(ctx,
			item.RunID, item.TaskID, item.RelPath, item.Status, item.Reason, item.Size,
			item.LocalHashAlgo, item.LocalHash, item.BaselineLocalHashAlgo, item.BaselineLocalHash,
			item.RemoteHashAlgo, item.RemoteHash, item.BaselineRemoteHashAlgo, item.BaselineRemoteHash,
			item.RemoteETag, item.BaselineRemoteETag, createdAt,
		); err != nil {
			return fmt.Errorf("insert audit item %s %s: %w", item.RunID, item.RelPath, err)
		}
	}
	return tx.Commit()
}

func (s *Store) ListAuditRuns(ctx context.Context, taskID string, limit int) ([]AuditRun, error) {
	if limit <= 0 {
		limit = 30
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT id, task_id, trigger_type, status, total_files, processed_files,
		       matched_files, mismatch_files, unverifiable_files, skipped_files,
		       error_files, local_hash_algo, audit_mode, sample_percent, candidate_files, conflict_files,
		       read_budget_bytes, read_bytes, budget_skipped_files, incomplete, error_summary, started_at, finished_at
		FROM audit_runs
		WHERE task_id = ?
		ORDER BY started_at DESC, id DESC
		LIMIT ?;
	`, taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AuditRun, 0)
	for rows.Next() {
		var run AuditRun
		if err := rows.Scan(
			&run.ID, &run.TaskID, &run.TriggerType, &run.Status, &run.TotalFiles, &run.ProcessedFiles,
			&run.MatchedFiles, &run.MismatchFiles, &run.UnverifiableFiles, &run.SkippedFiles,
			&run.ErrorFiles, &run.LocalHashAlgo, &run.AuditMode, &run.SamplePercent, &run.CandidateFiles, &run.ConflictFiles,
			&run.ReadBudgetBytes, &run.ReadBytes, &run.BudgetSkippedFiles, &run.Incomplete, &run.ErrorSummary, &run.StartedAt, &run.FinishedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

func (s *Store) LatestAuditRun(ctx context.Context, taskID string) (AuditRun, bool, error) {
	var run AuditRun
	err := s.readDB.QueryRowContext(ctx, `
		SELECT id, task_id, trigger_type, status, total_files, processed_files,
		       matched_files, mismatch_files, unverifiable_files, skipped_files,
		       error_files, local_hash_algo, audit_mode, sample_percent, candidate_files, conflict_files,
		       read_budget_bytes, read_bytes, budget_skipped_files, incomplete, error_summary, started_at, finished_at
		FROM audit_runs
		WHERE task_id = ?
		ORDER BY started_at DESC, id DESC
		LIMIT 1;
	`, taskID).Scan(
		&run.ID, &run.TaskID, &run.TriggerType, &run.Status, &run.TotalFiles, &run.ProcessedFiles,
		&run.MatchedFiles, &run.MismatchFiles, &run.UnverifiableFiles, &run.SkippedFiles,
		&run.ErrorFiles, &run.LocalHashAlgo, &run.AuditMode, &run.SamplePercent, &run.CandidateFiles, &run.ConflictFiles,
		&run.ReadBudgetBytes, &run.ReadBytes, &run.BudgetSkippedFiles, &run.Incomplete, &run.ErrorSummary, &run.StartedAt, &run.FinishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AuditRun{}, false, nil
	}
	if err != nil {
		return AuditRun{}, false, err
	}
	return run, true, nil
}

func (s *Store) LatestAuditRunByMode(ctx context.Context, taskID, mode string) (AuditRun, bool, error) {
	var run AuditRun
	err := s.readDB.QueryRowContext(ctx, `
		SELECT id, task_id, trigger_type, status, total_files, processed_files,
		       matched_files, mismatch_files, unverifiable_files, skipped_files,
		       error_files, local_hash_algo, audit_mode, sample_percent, candidate_files, conflict_files,
		       read_budget_bytes, read_bytes, budget_skipped_files, incomplete, error_summary, started_at, finished_at
		FROM audit_runs
		WHERE task_id = ? AND audit_mode = ?
		ORDER BY started_at DESC, id DESC
		LIMIT 1;
	`, taskID, auditRunMode(mode)).Scan(
		&run.ID, &run.TaskID, &run.TriggerType, &run.Status, &run.TotalFiles, &run.ProcessedFiles,
		&run.MatchedFiles, &run.MismatchFiles, &run.UnverifiableFiles, &run.SkippedFiles,
		&run.ErrorFiles, &run.LocalHashAlgo, &run.AuditMode, &run.SamplePercent, &run.CandidateFiles, &run.ConflictFiles,
		&run.ReadBudgetBytes, &run.ReadBytes, &run.BudgetSkippedFiles, &run.Incomplete, &run.ErrorSummary, &run.StartedAt, &run.FinishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AuditRun{}, false, nil
	}
	if err != nil {
		return AuditRun{}, false, err
	}
	return run, true, nil
}

func (s *Store) GetAuditRun(ctx context.Context, id string) (AuditRun, error) {
	var run AuditRun
	err := s.readDB.QueryRowContext(ctx, `
		SELECT id, task_id, trigger_type, status, total_files, processed_files,
		       matched_files, mismatch_files, unverifiable_files, skipped_files,
		       error_files, local_hash_algo, audit_mode, sample_percent, candidate_files, conflict_files,
		       read_budget_bytes, read_bytes, budget_skipped_files, incomplete, error_summary, started_at, finished_at
		FROM audit_runs WHERE id = ?;
	`, id).Scan(
		&run.ID, &run.TaskID, &run.TriggerType, &run.Status, &run.TotalFiles, &run.ProcessedFiles,
		&run.MatchedFiles, &run.MismatchFiles, &run.UnverifiableFiles, &run.SkippedFiles,
		&run.ErrorFiles, &run.LocalHashAlgo, &run.AuditMode, &run.SamplePercent, &run.CandidateFiles, &run.ConflictFiles,
		&run.ReadBudgetBytes, &run.ReadBytes, &run.BudgetSkippedFiles, &run.Incomplete, &run.ErrorSummary, &run.StartedAt, &run.FinishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AuditRun{}, ErrNotFound
	}
	if err != nil {
		return AuditRun{}, err
	}
	return run, nil
}

// SearchAuditItems returns a filtered, offset-paginated page ordered by path.
func (s *Store) SearchAuditItems(ctx context.Context, filter AuditItemFilter) (AuditItemPage, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	where := []string{"run_id = ?"}
	args := []any{filter.RunID}
	if status := strings.TrimSpace(filter.Status); status != "" && status != "all" {
		where = append(where, "status = ?")
		args = append(args, status)
	}
	if q := strings.TrimSpace(filter.Query); q != "" {
		where = append(where, `rel_path LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLike(q)+"%")
	}
	clause := strings.Join(where, " AND ")

	var total int
	if err := s.readDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_items WHERE "+clause+";", args...).Scan(&total); err != nil {
		return AuditItemPage{}, err
	}
	queryArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT id, run_id, task_id, rel_path, status, reason, size,
		       local_hash_algo, local_hash, baseline_local_hash_algo, baseline_local_hash,
		       remote_hash_algo, remote_hash, baseline_remote_hash_algo, baseline_remote_hash,
		       remote_etag, baseline_remote_etag, created_at
		FROM audit_items
		WHERE `+clause+`
		ORDER BY rel_path ASC, id ASC
		LIMIT ? OFFSET ?;
	`, queryArgs...)
	if err != nil {
		return AuditItemPage{}, err
	}
	defer rows.Close()
	items := make([]AuditItem, 0)
	for rows.Next() {
		var item AuditItem
		if err := rows.Scan(
			&item.ID, &item.RunID, &item.TaskID, &item.RelPath, &item.Status, &item.Reason, &item.Size,
			&item.LocalHashAlgo, &item.LocalHash, &item.BaselineLocalHashAlgo, &item.BaselineLocalHash,
			&item.RemoteHashAlgo, &item.RemoteHash, &item.BaselineRemoteHashAlgo, &item.BaselineRemoteHash,
			&item.RemoteETag, &item.BaselineRemoteETag, &item.CreatedAt,
		); err != nil {
			return AuditItemPage{}, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return AuditItemPage{}, err
	}
	return AuditItemPage{Items: items, Total: total, Limit: limit, Offset: offset}, nil
}

func escapeLike(raw string) string {
	raw = strings.ReplaceAll(raw, `\`, `\\`)
	raw = strings.ReplaceAll(raw, `%`, `\%`)
	raw = strings.ReplaceAll(raw, `_`, `\_`)
	return raw
}
