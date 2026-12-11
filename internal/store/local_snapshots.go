package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// LocalSnapshotRow is the persisted metadata for one raw shared local scan.
type LocalSnapshotRow struct {
	Key        string
	CreatedAt  int64
	EntryCount int
	ReportJSON string
}

// LocalSnapshotEntryRow is one path in a persisted raw local scan.
type LocalSnapshotEntryRow struct {
	RelPath    string
	RawRelPath string
	EntryType  string
	Size       int64
	ModTimeNs  int64
	Dev        uint64
	Ino        uint64
	Skipped    bool
}

// SaveLocalSnapshot atomically replaces one persisted raw scan.
func (s *Store) SaveLocalSnapshot(ctx context.Context, meta LocalSnapshotRow, entries []LocalSnapshotEntryRow) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin save local snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO local_snapshots(key, created_at, entry_count, report_json)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			created_at = excluded.created_at,
			entry_count = excluded.entry_count,
			report_json = excluded.report_json;
	`, meta.Key, meta.CreatedAt, len(entries), meta.ReportJSON); err != nil {
		return fmt.Errorf("upsert local snapshot %s: %w", meta.Key, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM local_snapshot_entries WHERE snapshot_key = ?;`, meta.Key); err != nil {
		return fmt.Errorf("clear local snapshot entries %s: %w", meta.Key, err)
	}
	const insertBatchSize = 100
	for start := 0; start < len(entries); start += insertBatchSize {
		end := min(start+insertBatchSize, len(entries))
		placeholders := make([]string, 0, end-start)
		args := make([]any, 0, (end-start)*9)
		for _, entry := range entries[start:end] {
			placeholders = append(placeholders, "(?, ?, ?, ?, ?, ?, ?, ?, ?)")
			args = append(args,
				meta.Key, entry.RelPath, entry.RawRelPath, entry.EntryType, entry.Size,
				entry.ModTimeNs, int64(entry.Dev), int64(entry.Ino), boolToInt(entry.Skipped),
			)
		}
		query := `INSERT INTO local_snapshot_entries(
				snapshot_key, rel_path, raw_rel_path, entry_type, size,
				mod_time_ns, dev, ino, skipped
			) VALUES ` + strings.Join(placeholders, ", ") + `;`
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("insert local snapshot entries starting at %d: %w", start, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit local snapshot %s: %w", meta.Key, err)
	}
	return nil
}

// LoadLocalSnapshotMeta loads only the metadata needed to reject an expired
// snapshot before reading every entry row.
func (s *Store) LoadLocalSnapshotMeta(ctx context.Context, key string) (int64, bool, error) {
	var createdAt int64
	err := s.readDB.QueryRowContext(ctx, `SELECT created_at FROM local_snapshots WHERE key = ?;`, key).Scan(&createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("load local snapshot meta %s: %w", key, err)
	}
	return createdAt, true, nil
}

// LoadLocalSnapshot loads one persisted raw scan by its stable key.
func (s *Store) LoadLocalSnapshot(ctx context.Context, key string) (LocalSnapshotRow, []LocalSnapshotEntryRow, bool, error) {
	var meta LocalSnapshotRow
	err := s.readDB.QueryRowContext(ctx, `
		SELECT key, created_at, entry_count, report_json
		FROM local_snapshots WHERE key = ?;
	`, key).Scan(&meta.Key, &meta.CreatedAt, &meta.EntryCount, &meta.ReportJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return LocalSnapshotRow{}, nil, false, nil
	}
	if err != nil {
		return LocalSnapshotRow{}, nil, false, fmt.Errorf("load local snapshot %s: %w", key, err)
	}

	rows, err := s.readDB.QueryContext(ctx, `
		SELECT rel_path, raw_rel_path, entry_type, size, mod_time_ns, dev, ino, skipped
		FROM local_snapshot_entries WHERE snapshot_key = ?;
	`, key)
	if err != nil {
		return LocalSnapshotRow{}, nil, false, fmt.Errorf("load local snapshot entries %s: %w", key, err)
	}
	defer rows.Close()

	entries := make([]LocalSnapshotEntryRow, 0, meta.EntryCount)
	for rows.Next() {
		var entry LocalSnapshotEntryRow
		var dev, ino int64
		var skipped int
		if err := rows.Scan(
			&entry.RelPath, &entry.RawRelPath, &entry.EntryType, &entry.Size,
			&entry.ModTimeNs, &dev, &ino, &skipped,
		); err != nil {
			return LocalSnapshotRow{}, nil, false, fmt.Errorf("scan local snapshot entry %s: %w", key, err)
		}
		entry.Dev = uint64(dev)
		entry.Ino = uint64(ino)
		entry.Skipped = skipped != 0
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return LocalSnapshotRow{}, nil, false, fmt.Errorf("iterate local snapshot entries %s: %w", key, err)
	}
	return meta, entries, true, nil
}

// PruneLocalSnapshots removes expired snapshots and keeps only the newest maxSnapshots.
func (s *Store) PruneLocalSnapshots(ctx context.Context, before int64, maxSnapshots int) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin prune local snapshots: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if before > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM local_snapshots WHERE created_at < ?;`, before); err != nil {
			return fmt.Errorf("delete expired local snapshots: %w", err)
		}
	}
	if maxSnapshots > 0 {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM local_snapshots
			WHERE key NOT IN (
				SELECT key FROM local_snapshots ORDER BY created_at DESC LIMIT ?
			);
		`, maxSnapshots); err != nil {
			return fmt.Errorf("trim local snapshots to %d: %w", maxSnapshots, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit prune local snapshots: %w", err)
	}
	return nil
}
