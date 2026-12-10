package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// Store manages split write (1 conn) and read (4 conns) SQLite WAL pools.
type Store struct {
	dbPath  string
	writeDB *sql.DB
	readDB  *sql.DB
}

// Open initializes SQLite WAL pools at dbPath and runs pending schema migrations.
func Open(ctx context.Context, dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	writeDSN := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=cache_size(-16000)&_pragma=temp_store(MEMORY)", dbPath)
	writeDB, err := sql.Open("sqlite", writeDSN)
	if err != nil {
		return nil, fmt.Errorf("open write db: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	if err := writeDB.PingContext(ctx); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("ping write db: %w", err)
	}

	readDSN := fmt.Sprintf("file:%s?_pragma=query_only(ON)&_pragma=busy_timeout(5000)&_pragma=cache_size(-8000)&_pragma=temp_store(MEMORY)", dbPath)
	readDB, err := sql.Open("sqlite", readDSN)
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("open read db: %w", err)
	}
	readDB.SetMaxOpenConns(4)
	readDB.SetMaxIdleConns(4)
	if err := readDB.PingContext(ctx); err != nil {
		_ = writeDB.Close()
		_ = readDB.Close()
		return nil, fmt.Errorf("ping read db: %w", err)
	}

	s := &Store{
		dbPath:  dbPath,
		writeDB: writeDB,
		readDB:  readDB,
	}
	if err := s.migrate(ctx); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("migrate db: %w", err)
	}
	return s, nil
}

// Close closes both read and write SQLite pools.
func (s *Store) Close() error {
	var firstErr error
	if s.readDB != nil {
		if err := s.readDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.writeDB != nil {
		if err := s.writeDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// DataDir returns the directory that holds state.db and app-managed files.
func (s *Store) DataDir() string {
	if s == nil || s.dbPath == "" {
		return ""
	}
	return filepath.Dir(s.dbPath)
}

// DBStats summarizes database status for system diagnostics.
type DBStats struct {
	Path          string `json:"path"`
	JournalMode   string `json:"journal_mode"`
	SchemaVersion int    `json:"schema_version"`
	FileSizeBytes int64  `json:"file_size_bytes"`
	RemotesCount  int    `json:"remotes_count"`
	TasksCount    int    `json:"tasks_count"`
	OpenConflicts int    `json:"open_conflicts"`
}

// Stats returns live SQLite health metrics.
func (s *Store) Stats(ctx context.Context) (DBStats, error) {
	st := DBStats{Path: s.dbPath}
	if fi, err := os.Stat(s.dbPath); err == nil {
		st.FileSizeBytes = fi.Size()
	}
	if err := s.readDB.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&st.JournalMode); err != nil {
		return DBStats{}, fmt.Errorf("read journal mode: %w", err)
	}
	if err := s.readDB.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations;").Scan(&st.SchemaVersion); err != nil {
		return DBStats{}, fmt.Errorf("read schema version: %w", err)
	}
	if err := s.readDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM remotes;").Scan(&st.RemotesCount); err != nil {
		return DBStats{}, fmt.Errorf("count remotes: %w", err)
	}
	if err := s.readDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM sync_tasks;").Scan(&st.TasksCount); err != nil {
		return DBStats{}, fmt.Errorf("count sync tasks: %w", err)
	}
	if err := s.readDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM conflicts WHERE status = 'open';").Scan(&st.OpenConflicts); err != nil {
		return DBStats{}, fmt.Errorf("count open conflicts: %w", err)
	}
	return st, nil
}
