package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	FileVersionSideLocal  = "local"
	FileVersionSideRemote = "remote"
)

// FileVersion records one archived copy of a regular file. StorageKey is a
// path relative to the app data directory's versions/ root.
type FileVersion struct {
	ID           string `json:"id"`
	TaskID       string `json:"task_id"`
	RelPath      string `json:"rel_path"`
	Side         string `json:"side"`
	CapturedAt   int64  `json:"captured_at"`
	Size         int64  `json:"size"`
	HashAlgo     string `json:"hash_algo"`
	Hash         string `json:"hash"`
	StorageKey   string `json:"-"`
	SourceAction string `json:"source_action"`
	RunID        string `json:"run_id"`
	ContentType  string `json:"content_type"`
	Status       string `json:"status"`
	MetadataJSON string `json:"metadata_json"`
}

// FileVersionFilter selects version history rows for pagination/search.
type FileVersionFilter struct {
	TaskID   string
	RemoteID string
	RelPath  string
	Side     string
	Query    string
	Limit    int
	Offset   int
}

// FileVersionPage is one page of version history rows.
type FileVersionPage struct {
	Items   []FileVersion `json:"items"`
	Total   int           `json:"total"`
	HasMore bool          `json:"has_more"`
	Offset  int           `json:"offset"`
	Limit   int           `json:"limit"`
}

func normalizeFileVersion(v FileVersion) (FileVersion, error) {
	v.TaskID = strings.TrimSpace(v.TaskID)
	v.RelPath = strings.TrimSpace(v.RelPath)
	v.Side = strings.ToLower(strings.TrimSpace(v.Side))
	if v.TaskID == "" {
		return v, errors.New("file version task_id is required")
	}
	if v.RelPath == "" {
		return v, errors.New("file version rel_path is required")
	}
	if v.Side != FileVersionSideLocal && v.Side != FileVersionSideRemote {
		return v, fmt.Errorf("invalid file version side %q", v.Side)
	}
	if v.CapturedAt == 0 {
		v.CapturedAt = time.Now().Unix()
	}
	if v.HashAlgo == "" {
		v.HashAlgo = "sha256"
	}
	if v.ContentType == "" {
		v.ContentType = "file"
	}
	if v.Status == "" {
		v.Status = "ready"
	}
	if v.MetadataJSON == "" {
		v.MetadataJSON = "{}"
	}
	return v, nil
}

// InsertFileVersion stores a version row. Archive bytes are managed by the caller.
func (s *Store) InsertFileVersion(ctx context.Context, v FileVersion) error {
	v, err := normalizeFileVersion(v)
	if err != nil {
		return err
	}
	if strings.TrimSpace(v.ID) == "" {
		return errors.New("file version id is required")
	}
	if strings.TrimSpace(v.StorageKey) == "" {
		return errors.New("file version storage_key is required")
	}
	_, err = s.writeDB.ExecContext(ctx, `
		INSERT INTO file_versions(
			id, task_id, rel_path, side, captured_at, size, hash_algo, hash,
			storage_key, source_action, run_id, content_type, status, metadata_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`, v.ID, v.TaskID, v.RelPath, v.Side, v.CapturedAt, v.Size, v.HashAlgo, v.Hash,
		v.StorageKey, v.SourceAction, v.RunID, v.ContentType, v.Status, v.MetadataJSON)
	if err != nil {
		return fmt.Errorf("insert file version %s: %w", v.ID, err)
	}
	return nil
}

// GetFileVersion loads one version row by ID.
func (s *Store) GetFileVersion(ctx context.Context, id string) (FileVersion, error) {
	var v FileVersion
	err := s.readDB.QueryRowContext(ctx, `
		SELECT id, task_id, rel_path, side, captured_at, size, hash_algo, hash,
		       storage_key, source_action, run_id, content_type, status, metadata_json
		FROM file_versions WHERE id = ?;
	`, id).Scan(
		&v.ID, &v.TaskID, &v.RelPath, &v.Side, &v.CapturedAt, &v.Size, &v.HashAlgo, &v.Hash,
		&v.StorageKey, &v.SourceAction, &v.RunID, &v.ContentType, &v.Status, &v.MetadataJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return FileVersion{}, ErrNotFound
	}
	if err != nil {
		return FileVersion{}, fmt.Errorf("get file version %s: %w", id, err)
	}
	return v, nil
}

// DeleteFileVersion removes one DB row and returns its storage key.
func (s *Store) DeleteFileVersion(ctx context.Context, id string) (string, error) {
	var key string
	err := s.writeDB.QueryRowContext(ctx,
		"SELECT storage_key FROM file_versions WHERE id = ?;", id).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("load file version storage key: %w", err)
	}
	if _, err := s.writeDB.ExecContext(ctx, "DELETE FROM file_versions WHERE id = ?;", id); err != nil {
		return "", fmt.Errorf("delete file version %s: %w", id, err)
	}
	return key, nil
}

// ListFileVersions returns a filtered, offset-paginated page ordered newest first.
func (s *Store) ListFileVersions(ctx context.Context, f FileVersionFilter) (FileVersionPage, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	var where strings.Builder
	where.WriteString(" WHERE 1=1")
	args := make([]any, 0, 6)
	if tid := strings.TrimSpace(f.TaskID); tid != "" {
		where.WriteString(" AND task_id = ?")
		args = append(args, tid)
	}
	if rid := strings.TrimSpace(f.RemoteID); rid != "" {
		where.WriteString(" AND task_id IN (SELECT id FROM sync_tasks WHERE remote_id = ?)")
		args = append(args, rid)
	}
	if rel := strings.TrimSpace(f.RelPath); rel != "" {
		where.WriteString(" AND rel_path = ?")
		args = append(args, rel)
	}
	if side := strings.ToLower(strings.TrimSpace(f.Side)); side != "" {
		if side != FileVersionSideLocal && side != FileVersionSideRemote {
			return FileVersionPage{}, fmt.Errorf("invalid file version side %q", side)
		}
		where.WriteString(" AND side = ?")
		args = append(args, side)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		pattern := "%" + escapeLikePattern(strings.ToLower(q)) + "%"
		where.WriteString(` AND LOWER(rel_path) LIKE ? ESCAPE '\'`)
		args = append(args, pattern)
	}

	page := FileVersionPage{
		Items:  make([]FileVersion, 0),
		Limit:  limit,
		Offset: offset,
	}
	countSQL := "SELECT COUNT(*) FROM file_versions" + where.String() + ";"
	if err := s.readDB.QueryRowContext(ctx, countSQL, args...).Scan(&page.Total); err != nil {
		return FileVersionPage{}, fmt.Errorf("count file versions: %w", err)
	}

	querySQL := `
		SELECT id, task_id, rel_path, side, captured_at, size, hash_algo, hash,
		       storage_key, source_action, run_id, content_type, status, metadata_json
		FROM file_versions` + where.String() + `
		ORDER BY captured_at DESC, id DESC LIMIT ? OFFSET ?;`
	queryArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.readDB.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return FileVersionPage{}, fmt.Errorf("list file versions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v FileVersion
		if err := rows.Scan(
			&v.ID, &v.TaskID, &v.RelPath, &v.Side, &v.CapturedAt, &v.Size, &v.HashAlgo, &v.Hash,
			&v.StorageKey, &v.SourceAction, &v.RunID, &v.ContentType, &v.Status, &v.MetadataJSON,
		); err != nil {
			return FileVersionPage{}, fmt.Errorf("scan file version: %w", err)
		}
		page.Items = append(page.Items, v)
	}
	if err := rows.Err(); err != nil {
		return FileVersionPage{}, fmt.Errorf("iterate file versions: %w", err)
	}
	page.HasMore = offset+len(page.Items) < page.Total
	return page, nil
}

// PruneFileVersions removes rows older than retentionDays and keeps at most
// maxPerPath rows for each (task, path, side) group. It returns storage keys
// that the caller must delete from disk.
func (s *Store) PruneFileVersions(ctx context.Context, retentionDays, maxPerPath int, now time.Time) ([]string, error) {
	if retentionDays < 1 {
		retentionDays = 30
	}
	if maxPerPath < 1 {
		maxPerPath = 15
	}
	cutoff := now.Unix() - int64(retentionDays)*86400

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin file version prune: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	keys := make([]string, 0)
	expired, err := selectVersionKeys(ctx, tx, "captured_at < ?", cutoff)
	if err != nil {
		return nil, err
	}
	keys = append(keys, expired...)
	if err := deleteVersionKeysTx(ctx, tx, expired); err != nil {
		return nil, err
	}

	excess, err := selectExcessVersionKeys(ctx, tx, maxPerPath)
	if err != nil {
		return nil, err
	}
	keys = append(keys, excess...)
	if err := deleteVersionKeysTx(ctx, tx, excess); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit file version prune: %w", err)
	}
	return keys, nil
}

func selectVersionKeys(ctx context.Context, tx *sql.Tx, where string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT storage_key FROM file_versions WHERE "+where+";", args...)
	if err != nil {
		return nil, fmt.Errorf("select file version keys: %w", err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("scan file version key: %w", err)
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func selectExcessVersionKeys(ctx context.Context, tx *sql.Tx, maxPerPath int) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT storage_key FROM (
			SELECT storage_key,
			       ROW_NUMBER() OVER (
			           PARTITION BY task_id, rel_path, side
			           ORDER BY captured_at DESC, id DESC
			       ) AS rn
			FROM file_versions
		) WHERE rn > ?;`, maxPerPath)
	if err != nil {
		return nil, fmt.Errorf("select excess file versions: %w", err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("scan excess file version key: %w", err)
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func deleteVersionKeysTx(ctx context.Context, tx *sql.Tx, keys []string) error {
	for _, key := range keys {
		if _, err := tx.ExecContext(ctx, "DELETE FROM file_versions WHERE storage_key = ?;", key); err != nil {
			return fmt.Errorf("delete pruned file version %s: %w", key, err)
		}
	}
	return nil
}

// ListFileVersionStorageKeys returns every archive key referenced by the DB.
func (s *Store) ListFileVersionStorageKeys(ctx context.Context) ([]string, error) {
	rows, err := s.readDB.QueryContext(ctx, "SELECT storage_key FROM file_versions;")
	if err != nil {
		return nil, fmt.Errorf("list file version storage keys: %w", err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("scan file version storage key: %w", err)
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
