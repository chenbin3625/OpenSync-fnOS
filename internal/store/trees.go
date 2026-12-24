package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/cloud139"
)

// TreeBaselineRow maps directly to a row in the tree_baseline table.
type TreeBaselineRow struct {
	TaskID          string `json:"task_id"`
	RelPath         string `json:"rel_path"`
	ParentPath      string `json:"parent_path"`
	EntryType       string `json:"entry_type"`
	Size            int64  `json:"size"`
	LocalModTimeNs  int64  `json:"local_mtime_ns"`
	LocalDev        uint64 `json:"local_dev"`
	LocalIno        uint64 `json:"local_ino"`
	LocalHashAlgo   string `json:"local_hash_algo"`
	LocalHash       string `json:"local_hash"`
	RemoteID        string `json:"remote_id"`
	RemoteSize      int64  `json:"remote_size"`
	RemoteModTimeNs int64  `json:"remote_mtime_ns"`
	RemoteHashAlgo  string `json:"remote_hash_algo"`
	RemoteHash      string `json:"remote_hash"`
	RemoteETag      string `json:"remote_etag"`
	SyncedAt        int64  `json:"synced_at"`
}

// TreeLocalRow maps directly to a row in the tree_local table.
type TreeLocalRow struct {
	TaskID     string `json:"task_id"`
	RelPath    string `json:"rel_path"`
	RawRelPath string `json:"raw_rel_path,omitempty"`
	ParentPath string `json:"parent_path"`
	EntryType  string `json:"entry_type"`
	Size       int64  `json:"size"`
	ModTimeNs  int64  `json:"mtime_ns"`
	Dev        uint64 `json:"dev"`
	Ino        uint64 `json:"ino"`
	HashAlgo   string `json:"hash_algo"`
	Hash       string `json:"hash"`
	SnapshotID string `json:"snapshot_id,omitempty"`
	ScanGen    int64  `json:"scan_gen"`
	Dirty      bool   `json:"dirty"`
	Skipped    bool   `json:"skipped"`
}

// TreeRemoteRow maps directly to a row in the tree_remote table.
type TreeRemoteRow struct {
	TaskID         string `json:"task_id"`
	RelPath        string `json:"rel_path"`
	RawRelPath     string `json:"raw_rel_path,omitempty"`
	ParentPath     string `json:"parent_path"`
	EntryType      string `json:"entry_type"`
	RemoteID       string `json:"remote_id"`
	RemoteParentID string `json:"remote_parent_id"`
	Size           int64  `json:"size"`
	ModTimeNs      int64  `json:"mtime_ns"`
	HashAlgo       string `json:"hash_algo"`
	Hash           string `json:"hash"`
	ETag           string `json:"etag"`
	ScanGen        int64  `json:"scan_gen"`
	Skipped        bool   `json:"skipped"`
}

// TaskRuntimeState bundles a SyncTask with its incremental cursor and scan generation counters.
type TaskRuntimeState struct {
	Task            SyncTask `json:"task"`
	RemoteCursor    string   `json:"remote_cursor"`
	CursorUpdatedAt int64    `json:"cursor_updated_at"`
	LocalScanGen    int64    `json:"local_scan_gen"`
	RemoteScanGen   int64    `json:"remote_scan_gen"`
	LastFullScanAt  int64    `json:"last_full_scan_at"`
	LocalRootDev    uint64   `json:"-"`
	LocalRootIno    uint64   `json:"-"`
	LocalRootFsid   uint64   `json:"-"`
}

const (
	// treeWriteChunkSize bounds the number of row writes per SQLite transaction so
	// large 100k-file trees do not stall concurrent readers or cause unbounded WAL growth.
	treeWriteChunkSize = 5000

	// multiRowUpsertBatchSize groups multiple rows into one INSERT ... VALUES statement
	// inside each transaction chunk while staying strictly below SQLite's historical
	// 999 bind-parameter limit (50 * 17 baseline columns = 850 <= 999).
	multiRowUpsertBatchSize = 50

	// batchDeleteChunkSize bounds parameters for DELETE ... IN (?,...) statements
	// (1 task_id + 500 rel_paths = 501 <= 999).
	batchDeleteChunkSize = 500

	// maxInternCacheEntries caps per-load string interning maps so pathological trees
	// with tens of thousands of unique directories cannot bloat temporary heap memory.
	maxInternCacheEntries = 8192
)

const upsertBaselinePrefix = `
	INSERT INTO tree_baseline(
		task_id, rel_path, parent_path, entry_type, size,
		local_mtime_ns, local_dev, local_ino, local_hash_algo, local_hash,
		remote_id, remote_size, remote_mtime_ns, remote_hash_algo, remote_hash, remote_etag,
		synced_at
	) VALUES `

const upsertBaselineSuffix = `
	ON CONFLICT(task_id, rel_path) DO UPDATE SET
		parent_path      = excluded.parent_path,
		entry_type       = excluded.entry_type,
		size             = excluded.size,
		local_mtime_ns   = excluded.local_mtime_ns,
		local_dev        = excluded.local_dev,
		local_ino        = excluded.local_ino,
		local_hash_algo  = excluded.local_hash_algo,
		local_hash       = excluded.local_hash,
		remote_id        = excluded.remote_id,
		remote_size      = excluded.remote_size,
		remote_mtime_ns  = excluded.remote_mtime_ns,
		remote_hash_algo = excluded.remote_hash_algo,
		remote_hash      = excluded.remote_hash,
		remote_etag      = excluded.remote_etag,
		synced_at        = excluded.synced_at;
`

const upsertBaselineSQL = upsertBaselinePrefix + `(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)` + upsertBaselineSuffix

const upsertLocalTreePrefix = `
	INSERT INTO tree_local(
		task_id, rel_path, raw_rel_path, parent_path, entry_type, size, mtime_ns,
		dev, ino, hash_algo, hash, snapshot_id, scan_gen, dirty, skipped
	) VALUES `

const upsertLocalTreeSuffix = `
	ON CONFLICT(task_id, rel_path) DO UPDATE SET
		raw_rel_path = excluded.raw_rel_path,
		parent_path  = excluded.parent_path,
		entry_type   = excluded.entry_type,
		size         = excluded.size,
		mtime_ns     = excluded.mtime_ns,
		dev          = excluded.dev,
		ino          = excluded.ino,
		hash_algo    = excluded.hash_algo,
		hash         = excluded.hash,
		snapshot_id  = excluded.snapshot_id,
		scan_gen     = excluded.scan_gen,
		dirty        = excluded.dirty,
		skipped      = excluded.skipped;
`

const upsertLocalTreeSQL = upsertLocalTreePrefix + `(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)` + upsertLocalTreeSuffix

const upsertRemoteTreePrefix = `
	INSERT INTO tree_remote(
		task_id, rel_path, raw_rel_path, parent_path, entry_type, remote_id, remote_parent_id,
		size, mtime_ns, hash_algo, hash, etag, scan_gen, skipped
	) VALUES `

const upsertRemoteTreeSuffix = `
	ON CONFLICT(task_id, rel_path) DO UPDATE SET
		raw_rel_path     = excluded.raw_rel_path,
		parent_path      = excluded.parent_path,
		entry_type       = excluded.entry_type,
		remote_id        = excluded.remote_id,
		remote_parent_id = excluded.remote_parent_id,
		size             = excluded.size,
		mtime_ns         = excluded.mtime_ns,
		hash_algo        = excluded.hash_algo,
		hash             = excluded.hash,
		etag             = excluded.etag,
		scan_gen         = excluded.scan_gen,
		skipped          = excluded.skipped;
`

const upsertRemoteTreeSQL = upsertRemoteTreePrefix + `(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)` + upsertRemoteTreeSuffix

var (
	upsertBaselineBatchSQL   = buildMultiRowUpsertSQL(upsertBaselinePrefix, 17, multiRowUpsertBatchSize, upsertBaselineSuffix)
	upsertLocalTreeBatchSQL  = buildMultiRowUpsertSQL(upsertLocalTreePrefix, 15, multiRowUpsertBatchSize, upsertLocalTreeSuffix)
	upsertRemoteTreeBatchSQL = buildMultiRowUpsertSQL(upsertRemoteTreePrefix, 14, multiRowUpsertBatchSize, upsertRemoteTreeSuffix)

	deleteBaselineBatchSQL   = buildBatchDeleteSQL("tree_baseline", batchDeleteChunkSize)
	deleteLocalTreeBatchSQL  = buildBatchDeleteSQL("tree_local", batchDeleteChunkSize)
	deleteRemoteTreeBatchSQL = buildBatchDeleteSQL("tree_remote", batchDeleteChunkSize)
)

func buildMultiRowUpsertSQL(prefix string, cols, rows int, suffix string) string {
	var b strings.Builder
	b.Grow(len(prefix) + rows*(2*cols+2) + len(suffix))
	b.WriteString(prefix)
	for r := 0; r < rows; r++ {
		if r > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('(')
		for c := 0; c < cols; c++ {
			if c > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
		}
		b.WriteByte(')')
	}
	b.WriteString(suffix)
	return b.String()
}

func buildBatchDeleteSQL(table string, count int) string {
	var b strings.Builder
	b.Grow(len(table) + 52 + count*2)
	b.WriteString("DELETE FROM ")
	b.WriteString(table)
	b.WriteString(" WHERE task_id = ? AND rel_path IN (")
	for i := 0; i < count; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
	}
	b.WriteString(");")
	return b.String()
}

func internEntryType(s string) string {
	switch s {
	case "file":
		return "file"
	case "dir":
		return "dir"
	default:
		return s
	}
}

func internHashAlgo(s string) string {
	switch s {
	case "":
		return ""
	case "sha1":
		return "sha1"
	case "md5":
		return "md5"
	case "sha256":
		return "sha256"
	case "quickxor":
		return "quickxor"
	default:
		return s
	}
}

func internShortCache(cache map[string]string, s string) string {
	if s == "" {
		return ""
	}
	if cached, ok := cache[s]; ok {
		return cached
	}
	if len(cache) < maxInternCacheEntries {
		cache[s] = s
	}
	return s
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func resolveParentPath(relPath, parentPath string) string {
	if parentPath != "" {
		return parentPath
	}
	dir := path.Dir(relPath)
	if dir == "." || dir == "/" {
		return ""
	}
	return dir
}

func appendBaselineUpsertArgs(dst []any, taskID string, row *TreeBaselineRow, now int64) []any {
	syncedAt := row.SyncedAt
	if syncedAt == 0 {
		syncedAt = now
	}
	return append(dst,
		taskID,
		row.RelPath,
		resolveParentPath(row.RelPath, row.ParentPath),
		row.EntryType,
		row.Size,
		row.LocalModTimeNs,
		int64(row.LocalDev),
		int64(row.LocalIno),
		row.LocalHashAlgo,
		row.LocalHash,
		row.RemoteID,
		row.RemoteSize,
		row.RemoteModTimeNs,
		row.RemoteHashAlgo,
		row.RemoteHash,
		row.RemoteETag,
		syncedAt,
	)
}

func baselineUpsertArgs(taskID string, row TreeBaselineRow, now int64) []any {
	return appendBaselineUpsertArgs(make([]any, 0, 17), taskID, &row, now)
}

func appendLocalTreeUpsertArgs(dst []any, taskID string, scanGen int64, row *TreeLocalRow) []any {
	return append(dst,
		taskID,
		row.RelPath,
		row.RawRelPath,
		resolveParentPath(row.RelPath, row.ParentPath),
		row.EntryType,
		row.Size,
		row.ModTimeNs,
		int64(row.Dev),
		int64(row.Ino),
		row.HashAlgo,
		row.Hash,
		row.SnapshotID,
		scanGen,
		boolToInt(row.Dirty),
		boolToInt(row.Skipped),
	)
}

func appendRemoteTreeUpsertArgs(dst []any, taskID string, scanGen int64, row *TreeRemoteRow) []any {
	gen := scanGen
	if gen == 0 {
		gen = row.ScanGen
	}
	return append(dst,
		taskID,
		row.RelPath,
		row.RawRelPath,
		resolveParentPath(row.RelPath, row.ParentPath),
		row.EntryType,
		row.RemoteID,
		row.RemoteParentID,
		row.Size,
		row.ModTimeNs,
		row.HashAlgo,
		row.Hash,
		row.ETag,
		gen,
		boolToInt(row.Skipped),
	)
}

const remoteMetadataColumns = `id, name, driver, proxy_url, crypt_enabled,
	rate_limit_qps, polling_interval_sec, bandwidth_up_kbps, bandwidth_down_kbps,
	schedule_enabled, schedule_grid_json,
	status, last_error, created_at, updated_at, config_revision`

func finalizeRemoteMetadata(r *Remote, schedGridJSON string, cryptFlag, schedFlag int) error {
	r.CryptEnabled = cryptFlag == 1
	r.ScheduleEnabled = schedFlag == 1
	if grid, gerr := decodeScheduleGrid(schedGridJSON); gerr != nil {
		return fmt.Errorf("decode remote %s schedule grid: %w", r.ID, gerr)
	} else {
		r.ScheduleGrid = grid
	}
	if r.ScheduleEnabled && r.ScheduleGrid == nil {
		return fmt.Errorf("remote %s has enabled schedule without a valid grid", r.ID)
	}
	return nil
}

// GetRemote loads a single remote by ID and decrypts its config and crypt config.
func (s *Store) GetRemote(ctx context.Context, cipher *config.Cipher, id string) (Remote, error) {
	return readRemote(ctx, s.readDB, cipher, id)
}

// GetRemoteMetadata loads remote metadata without decrypting config_enc or crypt_config_enc.
func (s *Store) GetRemoteMetadata(ctx context.Context, id string) (Remote, error) {
	var r Remote
	var cryptFlag, schedFlag int
	var schedGridJSON string
	err := s.readDB.QueryRowContext(ctx, `
		SELECT `+remoteMetadataColumns+`
		FROM remotes WHERE id = ?;
	`, id).Scan(
		&r.ID, &r.Name, &r.Driver, &r.ProxyURL, &cryptFlag,
		&r.RateLimitQPS, &r.PollingIntervalSec, &r.BandwidthUpKBps, &r.BandwidthDownKBps,
		&schedFlag, &schedGridJSON,
		&r.Status, &r.LastError, &r.CreatedAt, &r.UpdatedAt, &r.Revision,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Remote{}, ErrNotFound
	}
	if err != nil {
		return Remote{}, fmt.Errorf("query remote metadata %s: %w", id, err)
	}
	if err := finalizeRemoteMetadata(&r, schedGridJSON, cryptFlag, schedFlag); err != nil {
		return Remote{}, err
	}
	return r, nil
}

// ListRemoteMetadata returns metadata for all remotes without decrypting config_enc or crypt_config_enc.
func (s *Store) ListRemoteMetadata(ctx context.Context) ([]Remote, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT `+remoteMetadataColumns+`
		FROM remotes ORDER BY created_at DESC;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make([]Remote, 0)
	for rows.Next() {
		var r Remote
		var cryptFlag, schedFlag int
		var schedGridJSON string
		if err := rows.Scan(
			&r.ID, &r.Name, &r.Driver, &r.ProxyURL, &cryptFlag,
			&r.RateLimitQPS, &r.PollingIntervalSec, &r.BandwidthUpKBps, &r.BandwidthDownKBps,
			&schedFlag, &schedGridJSON,
			&r.Status, &r.LastError, &r.CreatedAt, &r.UpdatedAt, &r.Revision,
		); err != nil {
			return nil, err
		}
		if err := finalizeRemoteMetadata(&r, schedGridJSON, cryptFlag, schedFlag); err != nil {
			return nil, err
		}
		res = append(res, r)
	}
	return res, rows.Err()
}

type remoteQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readRemote(ctx context.Context, db remoteQuerier, cipher *config.Cipher, id string) (Remote, error) {
	if cipher == nil {
		return Remote{}, errors.New("cipher is required")
	}
	var r Remote
	var cfgEnc, cryptEnc []byte
	var cryptFlag, schedFlag int
	var schedGridJSON string
	err := db.QueryRowContext(ctx, `
		SELECT id, name, driver, config_enc, proxy_url, crypt_enabled, crypt_config_enc,
		       rate_limit_qps, polling_interval_sec, bandwidth_up_kbps, bandwidth_down_kbps,
		       schedule_enabled, schedule_grid_json,
		       status, last_error, created_at, updated_at, config_revision
		FROM remotes WHERE id = ?;
	`, id).Scan(
		&r.ID, &r.Name, &r.Driver, &cfgEnc, &r.ProxyURL, &cryptFlag, &cryptEnc,
		&r.RateLimitQPS, &r.PollingIntervalSec, &r.BandwidthUpKBps, &r.BandwidthDownKBps,
		&schedFlag, &schedGridJSON,
		&r.Status, &r.LastError, &r.CreatedAt, &r.UpdatedAt, &r.Revision,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Remote{}, ErrNotFound
	}
	if err != nil {
		return Remote{}, fmt.Errorf("query remote %s: %w", id, err)
	}
	if err := finalizeRemoteMetadata(&r, schedGridJSON, cryptFlag, schedFlag); err != nil {
		return Remote{}, err
	}
	if len(cfgEnc) > 0 {
		plain, err := cipher.Decrypt(cfgEnc)
		if err != nil {
			return Remote{}, fmt.Errorf("decrypt remote %s config: %w", r.ID, err)
		}
		if err := json.Unmarshal(plain, &r.Config); err != nil {
			return Remote{}, fmt.Errorf("decode remote %s config: %w", r.ID, err)
		}
	}
	if len(cryptEnc) > 0 {
		plain, err := cipher.Decrypt(cryptEnc)
		if err != nil {
			return Remote{}, fmt.Errorf("decrypt remote %s crypt config: %w", r.ID, err)
		}
		if err := json.Unmarshal(plain, &r.CryptConfig); err != nil {
			return Remote{}, fmt.Errorf("decode remote %s crypt config: %w", r.ID, err)
		}
	}
	return r, nil
}

// UpdateRemote re-encrypts config & crypt_config, updates remote fields and updated_at.
// Returns ErrNotFound if no matching remote exists.
func (s *Store) UpdateRemote(ctx context.Context, cipher *config.Cipher, r Remote) error {
	_, err := s.EditRemote(ctx, cipher, r.ID, false, func(current *Remote) error {
		if current.Revision != r.Revision {
			return ErrConflict
		}
		*current = r
		return nil
	})
	return err
}

// EditRemote applies a partial update to the current connection inside the write transaction.
func (s *Store) EditRemote(ctx context.Context, cipher *config.Cipher, id string, preserveSyncHistory bool, edit func(*Remote) error) (Remote, error) {
	if cipher == nil {
		return Remote{}, errors.New("cipher is required")
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return Remote{}, err
	}
	defer tx.Rollback()
	previous, err := readRemote(ctx, tx, cipher, id)
	if err != nil {
		return Remote{}, err
	}
	r := previous
	r.Config = maps.Clone(previous.Config)
	r.CryptConfig = maps.Clone(previous.CryptConfig)
	if err := edit(&r); err != nil {
		return Remote{}, err
	}
	if r.Status == "" {
		r.Status = previous.Status
	}
	if r.PollingIntervalSec <= 0 {
		r.PollingIntervalSec = previous.PollingIntervalSec
	}
	if r.PollingIntervalSec < 10 || r.PollingIntervalSec > 86400 {
		r.PollingIntervalSec = 1800
	}
	if r.BandwidthUpKBps < 0 {
		r.BandwidthUpKBps = 0
	}
	if r.BandwidthDownKBps < 0 {
		r.BandwidthDownKBps = 0
	}
	if r.ScheduleEnabled && len(r.ScheduleGrid) == 0 {
		return Remote{}, errors.New("schedule_enabled requires a valid 7x24 schedule_grid")
	}
	schedGridJSON, err := encodeScheduleGrid(r.ScheduleGrid)
	if err != nil {
		return Remote{}, err
	}
	cfgBytes, err := json.Marshal(r.Config)
	if err != nil {
		return Remote{}, fmt.Errorf("marshal remote config: %w", err)
	}
	cfgEnc, err := cipher.Encrypt(cfgBytes)
	if err != nil {
		return Remote{}, fmt.Errorf("encrypt remote config: %w", err)
	}

	var cryptEnc []byte
	if r.CryptEnabled && len(r.CryptConfig) > 0 {
		cb, err := json.Marshal(r.CryptConfig)
		if err != nil {
			return Remote{}, fmt.Errorf("marshal crypt config: %w", err)
		}
		cryptEnc, err = cipher.Encrypt(cb)
		if err != nil {
			return Remote{}, fmt.Errorf("encrypt crypt config: %w", err)
		}
	}

	settingsChanged := previous.Driver != r.Driver || previous.CryptEnabled != r.CryptEnabled ||
		(r.CryptEnabled && !maps.Equal(previous.CryptConfig, r.CryptConfig))
	changed := settingsChanged || !maps.Equal(previous.Config, r.Config)
	if preserveSyncHistory && (settingsChanged || !sameRemoteTargetConfig(r.Driver, previous.Config, r.Config)) {
		return Remote{}, errors.New("保留同步历史时只能更新同一账号的凭据")
	}
	now := time.Now().Unix()
	_, err = tx.ExecContext(ctx, `
		UPDATE remotes
		SET name = ?,
		    driver = ?,
		    config_enc = ?,
		    proxy_url = ?,
		    crypt_enabled = ?,
		    crypt_config_enc = ?,
		    rate_limit_qps = ?,
		    polling_interval_sec = ?,
		    bandwidth_up_kbps = ?,
		    bandwidth_down_kbps = ?,
		    schedule_enabled = ?,
		    schedule_grid_json = ?,
		    status = ?,
		    last_error = ?,
		    config_revision = config_revision + ?,
		    updated_at = ?
		WHERE id = ?;
	`, r.Name, r.Driver, cfgEnc, r.ProxyURL, boolToInt(r.CryptEnabled), cryptEnc,
		r.RateLimitQPS, r.PollingIntervalSec, r.BandwidthUpKBps, r.BandwidthDownKBps,
		boolToInt(r.ScheduleEnabled), schedGridJSON,
		r.Status, r.LastError, boolToInt(changed), now, id)
	if err != nil {
		return Remote{}, fmt.Errorf("update remote %s: %w", id, err)
	}
	if changed {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sync_tasks SET remote_cursor = '', cursor_updated_at = 0, remote_scan_gen = 0,
				last_full_scan_at = 0,
				local_scan_gen = CASE WHEN ? THEN local_scan_gen ELSE 0 END,
				mirror_pending = CASE WHEN NOT ? AND mode IN ('mirror_upload','mirror_download') THEN 1 ELSE mirror_pending END,
				status = CASE WHEN status = 'auth_expired' THEN 'idle' ELSE status END,
				last_error = CASE WHEN status = 'auth_expired' THEN '' ELSE last_error END,
				updated_at = ?
			WHERE remote_id = ?`, boolToInt(preserveSyncHistory), boolToInt(preserveSyncHistory), now, id); err != nil {
			return Remote{}, err
		}
		tables := []string{"tree_remote"}
		if !preserveSyncHistory {
			tables = append(tables, "tree_local", "tree_baseline")
		}
		for _, table := range tables {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE task_id IN (SELECT id FROM sync_tasks WHERE remote_id = ?)`, id); err != nil {
				return Remote{}, err
			}
		}
		if !preserveSyncHistory {
			if _, err := tx.ExecContext(ctx, `UPDATE conflicts SET status = 'stale' WHERE status IN ('open', 'resolving') AND task_id IN (SELECT id FROM sync_tasks WHERE remote_id = ?)`, id); err != nil {
				return Remote{}, err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE sync_actions
				SET state = 'skipped', error_msg = ?, next_retry_at = 0, updated_at = ?
				WHERE state IN ('pending', 'running') AND task_id IN (SELECT id FROM sync_tasks WHERE remote_id = ?)`,
				"云端连接配置已变更，中断断点已失效", now, id); err != nil {
				return Remote{}, fmt.Errorf("invalidate pending sync actions for remote %s: %w", id, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return Remote{}, err
	}
	r.Revision = previous.Revision + int64(boolToInt(changed))
	r.UpdatedAt = now
	return r, nil
}

// remoteRotatedCredentialKeys lists ephemeral/credential fields that may be
// rotated in place by UpdateRemoteConfig without changing the remote target.
var remoteRotatedCredentialKeys = map[string]struct{}{
	"cookie": {}, "cookies": {}, "token": {}, "access_token": {}, "refresh_token": {},
	"token_expires_at": {}, "trust_token": {}, "session_id": {}, "master_key": {},
	"session_key": {}, "session_secret": {}, "user_finger": {}, "authorization": {},
	"device_sign": {}, "device_id": {}, "captcha_token": {}, "captcha_token_expires_at": {},
}

func sameRemoteTargetConfig(driver string, previous, next map[string]string) bool {
	oldScope, newScope := maps.Clone(previous), maps.Clone(next)
	for key := range remoteRotatedCredentialKeys {
		delete(oldScope, key)
		delete(newScope, key)
	}
	for _, key := range []string{
		"bearer_token", "session_token", "session", "expires_at",
		"pass", "password", "web_password", "client_secret", "access_key_id", "secret_access_key",
		"key_pem", "key_file_pass", "direct_link_key", "2fa",
	} {
		delete(oldScope, key)
		delete(newScope, key)
	}
	if driver == "wopan" {
		for _, scope := range []map[string]string{oldScope, newScope} {
			delete(scope, "user_agent")
			if scope["root_folder_id"] == "0" || scope["root_folder_id"] == "" {
				delete(scope, "root_folder_id")
			}
			if scope["family_id"] == "" {
				delete(scope, "family_id")
			}
		}
	}
	if driver == "s3" {
		for _, scope := range []map[string]string{oldScope, newScope} {
			delete(scope, "user_agent_suffix")
			// The S3 editor submits these defaults for connections that omitted them.
			for key, defaultValue := range map[string]string{
				"storage_class": "", "server_side_encryption": "",
				"chunk_size": "8M", "insecure_skip_verify": "false",
			} {
				if value := strings.TrimSpace(scope[key]); value == "" || value == defaultValue {
					delete(scope, key)
				}
			}
		}
	}
	if driver == "cloud139" {
		if previous["authorization"] != next["authorization"] {
			oldAuth, oldErr := cloud139.ParseAuthorization(previous["authorization"])
			newAuth, newErr := cloud139.ParseAuthorization(next["authorization"])
			if oldErr != nil || newErr != nil || oldAuth.Account != newAuth.Account || oldAuth.Prefix != newAuth.Prefix {
				return false
			}
		}
		for _, scope := range []map[string]string{oldScope, newScope} {
			delete(scope, "authorization")
			delete(scope, "token_expires_at")
			delete(scope, "user_agent")
			if root := strings.TrimSpace(scope["root_folder_id"]); root == "" || root == "/" {
				delete(scope, "root_folder_id")
			}
			for key, defaultValue := range map[string]string{"client_type": "pc", "remove_way": "trash", "upload_concurrency": "2"} {
				if strings.EqualFold(strings.TrimSpace(scope[key]), defaultValue) || scope[key] == "" {
					delete(scope, key)
				}
			}
		}
	}
	if driver == "onedrive" && oldScope["drive_id"] != "" && oldScope["drive_id"] == newScope["drive_id"] {
		for _, scope := range []map[string]string{oldScope, newScope} {
			delete(scope, "auth_flow")
			delete(scope, "redirect_uri")
			delete(scope, "client_id")
			delete(scope, "token_expires_at")
		}
		if oldScope["drive_type"] == "" {
			delete(oldScope, "drive_type")
			delete(newScope, "drive_type")
		}
	}
	return maps.Equal(oldScope, newScope)
}

// UpdateRemoteConfig applies a credential rotation only to the exact configuration that produced it.
func (s *Store) UpdateRemoteConfig(ctx context.Context, cipher *config.Cipher, id string, revision int64, expected, changes map[string]string) error {
	if cipher == nil {
		return errors.New("cipher is required")
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var currentRevision int64
	var currentEnc []byte
	err = tx.QueryRowContext(ctx, `SELECT config_revision, config_enc FROM remotes WHERE id = ?`, id).
		Scan(&currentRevision, &currentEnc)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	current, err := decodeRemoteConfig(cipher, currentEnc)
	if err != nil {
		return err
	}
	if currentRevision != revision || !maps.Equal(current, expected) {
		return ErrConflict
	}
	for key, value := range changes {
		if _, ok := remoteRotatedCredentialKeys[key]; ok {
			current[key] = value
			continue
		}
		switch key {
		case "sub", "region", "user_id":
			current[key] = value
		case "drive_id", "drive_type":
			if current[key] == "" {
				current[key] = value
			}
		default:
			return fmt.Errorf("invalid credential update field %q", key)
		}
	}
	cfgBytes, err := json.Marshal(current)
	if err != nil {
		return fmt.Errorf("marshal remote config: %w", err)
	}
	cfgEnc, err := cipher.Encrypt(cfgBytes)
	if err != nil {
		return fmt.Errorf("encrypt remote config: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE remotes SET config_enc = ?, updated_at = ? WHERE id = ?;
	`, cfgEnc, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("update remote %s config: %w", id, err)
	}
	return tx.Commit()
}

func decodeRemoteConfig(cipher *config.Cipher, encoded []byte) (map[string]string, error) {
	values := make(map[string]string)
	if len(encoded) == 0 {
		return values, nil
	}
	plain, err := cipher.Decrypt(encoded)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(plain, &values); err != nil {
		return nil, err
	}
	if values == nil {
		values = make(map[string]string)
	}
	return values, nil
}

// UpdateRemoteStatus updates the status and last_error fields of a remote.
func (s *Store) UpdateRemoteStatus(ctx context.Context, id, status, lastError string) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE remotes SET status = ?, last_error = ?, updated_at = ? WHERE id = ?;
	`, status, lastError, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("update remote %s status: %w", id, err)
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

// UpdateRemoteStatusIfCurrent records health only while the configuration used by the operation is current.
// inheritedProxy is nil for a connection with its own proxy setting.
func (s *Store) UpdateRemoteStatusIfCurrent(ctx context.Context, remote Remote, inheritedProxy *string, status, lastError string) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE remotes SET status = ?, last_error = ?, updated_at = ?
		WHERE id = ? AND config_revision = ? AND proxy_url = ?
		  AND (? IS NULL OR COALESCE((
			SELECT json_extract(value_json, '$.proxy_url') FROM app_settings WHERE key = ?
		  ), '') = ?);
	`, status, lastError, time.Now().Unix(), remote.ID, remote.Revision, remote.ProxyURL, inheritedProxy, appSettingsKey, inheritedProxy)
	if err != nil {
		return fmt.Errorf("update current remote %s status: %w", remote.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrConflict
	}
	return nil
}

// GetTask loads a single sync task by ID.
func (s *Store) GetTask(ctx context.Context, id string) (SyncTask, error) {
	rt, err := s.GetTaskRuntime(ctx, id)
	if err != nil {
		return SyncTask{}, err
	}
	return rt.Task, nil
}

// GetTaskRuntime loads a sync task along with its incremental cursor and scan generation counters.
func (s *Store) GetTaskRuntime(ctx context.Context, id string) (TaskRuntimeState, error) {
	var rt TaskRuntimeState
	var rulesRaw, categoriesRaw string
	var watchFlag, enabledFlag, compressionFlag, normalizeNFCFlag, restoreFlag, mirrorFlag, deleteGuardFlag int
	var rootDev, rootIno, rootFsid int64
	err := s.readDB.QueryRowContext(ctx, `
		SELECT id, remote_id, local_path, remote_path, priority, sort_order, mode,
		       conflict_policy, delete_policy, ignore_rules_json, excluded_categories_json, watch_enabled,
		       scan_interval_sec, delta_interval_sec, full_scan_interval_sec, concurrency,
		       bandwidth_up_kbps, bandwidth_down_kbps, min_file_size_bytes, max_file_size_bytes, mass_delete_threshold,
		       mass_delete_min_count, dir_delete_min_count, delete_guard_disabled,
		       compression_enabled, compression_mode, compression_level, normalize_nfc, restore_pending, mirror_pending,
		       enabled, status, last_error,
		       remote_cursor, cursor_updated_at, local_scan_gen, remote_scan_gen, last_full_scan_at, local_root_dev, local_root_ino, local_root_fsid,
		       last_sync_at, next_sync_at, created_at, updated_at
		FROM sync_tasks WHERE id = ?;
	`, id).Scan(
		&rt.Task.ID, &rt.Task.RemoteID, &rt.Task.LocalPath, &rt.Task.RemotePath, &rt.Task.Priority, &rt.Task.SortOrder, &rt.Task.Mode,
		&rt.Task.ConflictPolicy, &rt.Task.DeletePolicy, &rulesRaw, &categoriesRaw, &watchFlag,
		&rt.Task.ScanIntervalSec, &rt.Task.DeltaIntervalSec, &rt.Task.FullScanIntervalSec, &rt.Task.Concurrency,
		&rt.Task.BandwidthUpKBps, &rt.Task.BandwidthDownKBps, &rt.Task.MinFileSizeBytes, &rt.Task.MaxFileSizeBytes, &rt.Task.MassDeleteThreshold,
		&rt.Task.MassDeleteMinCount, &rt.Task.DirDeleteMinCount, &deleteGuardFlag,
		&compressionFlag, &rt.Task.CompressionMode, &rt.Task.CompressionLevel, &normalizeNFCFlag, &restoreFlag, &mirrorFlag,
		&enabledFlag, &rt.Task.Status, &rt.Task.LastError,
		&rt.RemoteCursor, &rt.CursorUpdatedAt, &rt.LocalScanGen, &rt.RemoteScanGen, &rt.LastFullScanAt, &rootDev, &rootIno, &rootFsid,
		&rt.Task.LastSyncAt, &rt.Task.NextSyncAt, &rt.Task.CreatedAt, &rt.Task.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskRuntimeState{}, ErrNotFound
	}
	if err != nil {
		return TaskRuntimeState{}, fmt.Errorf("query task %s: %w", id, err)
	}
	rt.Task.WatchEnabled = watchFlag == 1
	rt.Task.Enabled = enabledFlag == 1
	rt.Task.CompressionEnabled = compressionFlag == 1
	rt.Task.NormalizeNFC = normalizeNFCFlag == 1
	rt.Task.RestorePending = restoreFlag == 1
	rt.Task.MirrorPending = mirrorFlag == 1
	rt.Task.DeleteGuardDisabled = deleteGuardFlag == 1
	rt.LocalRootDev, rt.LocalRootIno, rt.LocalRootFsid = uint64(rootDev), uint64(rootIno), uint64(rootFsid)
	if err := json.Unmarshal([]byte(rulesRaw), &rt.Task.IgnoreRules); err != nil {
		return TaskRuntimeState{}, fmt.Errorf("decode task %s ignore rules: %w", id, err)
	}
	if rt.Task.IgnoreRules == nil {
		rt.Task.IgnoreRules = []string{}
	}
	rt.Task.ExcludedCategories = decodeExcludedCategories(categoriesRaw)
	return rt, nil
}

// BindTaskLocalRoot records the first verified directory identity for a task,
// or adds the filesystem id to an identity that was bound without one.
func (s *Store) BindTaskLocalRoot(ctx context.Context, id string, dev, ino, fsid uint64) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE sync_tasks SET local_root_dev = ?, local_root_ino = ?, local_root_fsid = ?
		WHERE id = ? AND (local_root_ino = 0 OR (local_root_dev = ? AND local_root_ino = ?))`,
		int64(dev), int64(ino), int64(fsid), id, int64(dev), int64(ino))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrConflict
	}
	return err
}

// RebindTaskLocalRoot moves a task's bound root from oldRootDev to newRootDev
// after the kernel renumbered the device of an unchanged directory, and
// rewrites every stored device number through devMap in one transaction.
// Each UPDATE maps old values with a single CASE so swapped numbers stay apart.
func (s *Store) RebindTaskLocalRoot(ctx context.Context, id string, rootIno, oldRootDev, newRootDev, rootFsid uint64, devMap map[uint64]uint64) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin rebind local root: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE sync_tasks SET local_root_dev = ?, local_root_fsid = ?
		WHERE id = ? AND local_root_ino = ? AND local_root_dev = ?`,
		int64(newRootDev), int64(rootFsid), id, int64(rootIno), int64(oldRootDev))
	if err != nil {
		return fmt.Errorf("rebind task %s root: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		// A concurrent caller may already have migrated this task.
		var dev, ino int64
		if err := tx.QueryRowContext(ctx, `SELECT local_root_dev, local_root_ino FROM sync_tasks WHERE id = ?`, id).Scan(&dev, &ino); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if uint64(dev) == newRootDev && uint64(ino) == rootIno {
			return nil
		}
		return ErrConflict
	}

	pairs := make([][2]int64, 0, len(devMap))
	for from, to := range devMap {
		if from != to {
			pairs = append(pairs, [2]int64{int64(from), int64(to)})
		}
	}
	if len(pairs) > 0 {
		var caseSQL strings.Builder
		caseArgs := make([]any, 0, len(pairs)*2)
		inArgs := make([]any, 0, len(pairs))
		caseSQL.WriteString("CASE %[1]s")
		for _, p := range pairs {
			caseSQL.WriteString(" WHEN ? THEN ?")
			caseArgs = append(caseArgs, p[0], p[1])
			inArgs = append(inArgs, p[0])
		}
		caseSQL.WriteString(" ELSE %[1]s END")
		in := placeholders(len(pairs))
		remap := func(table, col string) error {
			q := fmt.Sprintf("UPDATE %s SET %s = %s WHERE task_id = ? AND %s IN (%s)",
				table, col, fmt.Sprintf(caseSQL.String(), col), col, in)
			args := make([]any, 0, len(caseArgs)+1+len(inArgs))
			args = append(args, caseArgs...)
			args = append(args, id)
			args = append(args, inArgs...)
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				return fmt.Errorf("remap %s.%s for %s: %w", table, col, id, err)
			}
			return nil
		}
		if err := remap("tree_baseline", "local_dev"); err != nil {
			return err
		}
		if err := remap("tree_local", "dev"); err != nil {
			return err
		}
		// Unresolved conflicts compare the recorded local version on resolve.
		for _, field := range []struct{ col, path string }{
			{"local_meta_json", "$.dev"},
			{"file_versions_json", "$.copy.local_dev"},
			{"file_versions_json", "$.main.local_dev"},
			{"file_versions_json", "$.winner.local_dev"},
		} {
			extract := fmt.Sprintf("json_extract(%s, '%s')", field.col, field.path)
			q := fmt.Sprintf(`UPDATE conflicts SET %[1]s = json_set(%[1]s, '%[2]s', %[3]s)
				WHERE task_id = ? AND status IN ('open', 'resolving') AND json_valid(%[1]s) AND %[4]s IN (%[5]s)`,
				field.col, field.path, fmt.Sprintf(caseSQL.String(), extract), extract, in)
			args := append(append(append([]any{}, caseArgs...), id), inArgs...)
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				return fmt.Errorf("remap conflicts %s for %s: %w", field.path, id, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit rebind local root: %w", err)
	}
	return nil
}

// UpdateTaskStatus updates a task's status and last_error.
func (s *Store) UpdateTaskStatus(ctx context.Context, id, status, lastError string) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE sync_tasks SET status = ?, last_error = ?, updated_at = ? WHERE id = ?;
	`, status, lastError, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("update task %s status: %w", id, err)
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

// UpdateTaskCursor updates a task's remote incremental sync cursor and cursor_updated_at.
func (s *Store) UpdateTaskCursor(ctx context.Context, id, cursor string) error {
	now := time.Now().Unix()
	cursorUpdatedAt := now
	if cursor == "" {
		cursorUpdatedAt = 0
	}
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE sync_tasks SET remote_cursor = ?, cursor_updated_at = ?, updated_at = ? WHERE id = ?;
	`, cursor, cursorUpdatedAt, now, id)
	if err != nil {
		return fmt.Errorf("update task %s cursor: %w", id, err)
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

// ClearTaskRestorePending marks an imported task as having completed its first clean full sync.
func (s *Store) ClearTaskRestorePending(ctx context.Context, id string) error {
	_, err := s.writeDB.ExecContext(ctx, `
		UPDATE sync_tasks SET restore_pending = 0, updated_at = ? WHERE id = ? AND restore_pending = 1;
	`, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("clear task %s restore_pending: %w", id, err)
	}
	return nil
}

func (s *Store) ClearTaskMirrorPending(ctx context.Context, id string) error {
	_, err := s.writeDB.ExecContext(ctx, `UPDATE sync_tasks SET mirror_pending = 0, updated_at = ? WHERE id = ? AND mirror_pending = 1;`, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("clear task %s mirror_pending: %w", id, err)
	}
	return nil
}

// UpdateTaskLastFullScanAt persists the timestamp of the task's latest completed full rescan.
func (s *Store) UpdateTaskLastFullScanAt(ctx context.Context, id string, lastFullScanAt int64) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE sync_tasks SET last_full_scan_at = ?, updated_at = ? WHERE id = ?;
	`, lastFullScanAt, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("update task %s last_full_scan_at: %w", id, err)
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

// UpdateTaskSyncTimes updates a task's last_sync_at and next_sync_at timestamps.
func (s *Store) UpdateTaskSyncTimes(ctx context.Context, id string, lastSyncAt, nextSyncAt int64) error {
	res, err := s.writeDB.ExecContext(ctx, `
		UPDATE sync_tasks SET last_sync_at = ?, next_sync_at = ?, updated_at = ? WHERE id = ?;
	`, lastSyncAt, nextSyncAt, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("update task %s sync times: %w", id, err)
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

// NextLocalScanGen atomically increments and returns the task's local_scan_gen counter.
func (s *Store) NextLocalScanGen(ctx context.Context, id string) (int64, error) {
	var gen int64
	err := s.writeDB.QueryRowContext(ctx, `
		UPDATE sync_tasks
		SET local_scan_gen = local_scan_gen + 1, updated_at = ?
		WHERE id = ?
		RETURNING local_scan_gen;
	`, time.Now().Unix(), id).Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("increment local_scan_gen for %s: %w", id, err)
	}
	return gen, nil
}

// NextRemoteScanGen atomically increments and returns the task's remote_scan_gen counter.
func (s *Store) NextRemoteScanGen(ctx context.Context, id string) (int64, error) {
	var gen int64
	err := s.writeDB.QueryRowContext(ctx, `
		UPDATE sync_tasks
		SET remote_scan_gen = remote_scan_gen + 1, updated_at = ?
		WHERE id = ?
		RETURNING remote_scan_gen;
	`, time.Now().Unix(), id).Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("increment remote_scan_gen for %s: %w", id, err)
	}
	return gen, nil
}

// ResetTaskSyncState clears remote_cursor, tree_local, and tree_remote for a forced full rescan
// while keeping tree_baseline intact.
func (s *Store) ResetTaskSyncState(ctx context.Context, taskID string) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin reset task state: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := resetTaskScanStateTx(ctx, tx, taskID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit reset task state: %w", err)
	}
	return nil
}

func skipPendingSyncActionsForTaskTx(ctx context.Context, tx *sql.Tx, taskID string, now int64, reason string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE sync_actions
		SET state = 'skipped', error_msg = ?, next_retry_at = 0, updated_at = ?
		WHERE task_id = ? AND state = 'pending';
	`, reason, now, taskID); err != nil {
		return fmt.Errorf("invalidate pending sync actions for %s: %w", taskID, err)
	}
	return nil
}

func resetTaskScanStateTx(ctx context.Context, tx *sql.Tx, taskID string) error {
	now := time.Now().Unix()
	res, err := tx.ExecContext(ctx, `
		UPDATE sync_tasks SET remote_cursor = '', cursor_updated_at = 0,
		       local_scan_gen = 0, remote_scan_gen = 0, last_full_scan_at = 0, updated_at = ? WHERE id = ?;
	`, now, taskID)
	if err != nil {
		return fmt.Errorf("clear task %s cursor: %w", taskID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM tree_local WHERE task_id = ?;", taskID); err != nil {
		return fmt.Errorf("clear tree_local for %s: %w", taskID, err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM tree_remote WHERE task_id = ?;", taskID); err != nil {
		return fmt.Errorf("clear tree_remote for %s: %w", taskID, err)
	}
	if err := skipPendingSyncActionsForTaskTx(ctx, tx, taskID, now, "任务扫描状态已重置，中断断点已失效"); err != nil {
		return err
	}

	return nil
}

// LoadBaseline loads all baseline tree entries for taskID keyed by rel_path.
func (s *Store) LoadBaseline(ctx context.Context, taskID string) (map[string]TreeBaselineRow, error) {
	var count int
	if err := s.readDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tree_baseline WHERE task_id = ?;", taskID,
	).Scan(&count); err != nil {
		return nil, fmt.Errorf("count tree_baseline for %s: %w", taskID, err)
	}
	if count < 0 {
		count = 0
	}

	rows, err := s.readDB.QueryContext(ctx, `
		SELECT rel_path, parent_path, entry_type, size,
		       local_mtime_ns, local_dev, local_ino, local_hash_algo, local_hash,
		       remote_id, remote_size, remote_mtime_ns, remote_hash_algo, remote_hash, remote_etag,
		       synced_at
		FROM tree_baseline WHERE task_id = ?;
	`, taskID)
	if err != nil {
		return nil, fmt.Errorf("query tree_baseline for %s: %w", taskID, err)
	}
	defer rows.Close()

	res := make(map[string]TreeBaselineRow, count)
	parentIntern := make(map[string]string)
	var row TreeBaselineRow
	var localDev, localIno int64
	dest := []any{
		&row.RelPath, &row.ParentPath, &row.EntryType, &row.Size,
		&row.LocalModTimeNs, &localDev, &localIno, &row.LocalHashAlgo, &row.LocalHash,
		&row.RemoteID, &row.RemoteSize, &row.RemoteModTimeNs, &row.RemoteHashAlgo, &row.RemoteHash, &row.RemoteETag,
		&row.SyncedAt,
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan tree_baseline row: %w", err)
		}
		row.TaskID = taskID
		row.ParentPath = internShortCache(parentIntern, row.ParentPath)
		row.EntryType = internEntryType(row.EntryType)
		row.LocalHashAlgo = internHashAlgo(row.LocalHashAlgo)
		row.RemoteHashAlgo = internHashAlgo(row.RemoteHashAlgo)
		row.LocalDev = uint64(localDev)
		row.LocalIno = uint64(localIno)
		res[row.RelPath] = row
	}
	return res, rows.Err()
}

func deletePathsTx(ctx context.Context, tx *sql.Tx, table, batchSQL, singleSQL, taskID string, deletes []string) error {
	if len(deletes) == 0 {
		return nil
	}
	i := 0
	if len(deletes) >= batchDeleteChunkSize {
		batchStmt, err := tx.PrepareContext(ctx, batchSQL)
		if err != nil {
			return fmt.Errorf("prepare %s batch delete: %w", table, err)
		}
		args := make([]any, 0, 1+batchDeleteChunkSize)
		for ; i+batchDeleteChunkSize <= len(deletes); i += batchDeleteChunkSize {
			args = args[:0]
			args = append(args, taskID)
			for _, p := range deletes[i : i+batchDeleteChunkSize] {
				args = append(args, p)
			}
			if _, err := batchStmt.ExecContext(ctx, args...); err != nil {
				_ = batchStmt.Close()
				return fmt.Errorf("batch delete %s: %w", table, err)
			}
		}
		if err := batchStmt.Close(); err != nil {
			return err
		}
	}
	if i < len(deletes) {
		delStmt, err := tx.PrepareContext(ctx, singleSQL)
		if err != nil {
			return fmt.Errorf("prepare %s delete: %w", table, err)
		}
		for ; i < len(deletes); i++ {
			if _, err := delStmt.ExecContext(ctx, taskID, deletes[i]); err != nil {
				_ = delStmt.Close()
				return fmt.Errorf("delete %s %q: %w", table, deletes[i], err)
			}
		}
		if err := delStmt.Close(); err != nil {
			return err
		}
	}
	return nil
}

// LookupRawRelPaths returns stored raw_rel_path values for the requested rel_paths
// from tree_local or tree_remote.
func (s *Store) LookupRawRelPaths(ctx context.Context, table, taskID string, paths []string) (map[string]string, error) {
	if table != "tree_local" && table != "tree_remote" {
		return nil, fmt.Errorf("invalid tree table %q", table)
	}
	if len(paths) == 0 {
		return map[string]string{}, nil
	}
	out := make(map[string]string, len(paths))
	for start := 0; start < len(paths); start += batchDeleteChunkSize {
		end := min(start+batchDeleteChunkSize, len(paths))
		chunk := paths[start:end]
		args := make([]any, 0, 1+len(chunk))
		args = append(args, taskID)
		for _, p := range chunk {
			args = append(args, p)
		}
		rows, err := s.readDB.QueryContext(ctx,
			"SELECT rel_path, raw_rel_path FROM "+table+" WHERE task_id = ? AND raw_rel_path <> '' AND rel_path IN ("+placeholders(len(chunk))+");",
			args...)
		if err != nil {
			return nil, fmt.Errorf("lookup raw_rel_path in %s: %w", table, err)
		}
		for rows.Next() {
			var rel, raw string
			if err := rows.Scan(&rel, &raw); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan raw_rel_path in %s: %w", table, err)
			}
			out[rel] = raw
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

func upsertChunkTx[T any](
	ctx context.Context,
	tx *sql.Tx,
	label string,
	cols int,
	batchSQL, singleSQL string,
	rows []T,
	appendArgs func(dst []any, row *T) []any,
	rowKey func(row *T) string,
) error {
	if len(rows) == 0 {
		return nil
	}
	i := 0
	if len(rows) >= multiRowUpsertBatchSize {
		batchStmt, err := tx.PrepareContext(ctx, batchSQL)
		if err != nil {
			return fmt.Errorf("prepare %s batch upsert: %w", label, err)
		}
		args := make([]any, 0, multiRowUpsertBatchSize*cols)
		for ; i+multiRowUpsertBatchSize <= len(rows); i += multiRowUpsertBatchSize {
			args = args[:0]
			for j := i; j < i+multiRowUpsertBatchSize; j++ {
				args = appendArgs(args, &rows[j])
			}
			if _, err := batchStmt.ExecContext(ctx, args...); err != nil {
				_ = batchStmt.Close()
				return fmt.Errorf("batch upsert %s: %w", label, err)
			}
		}
		if err := batchStmt.Close(); err != nil {
			return err
		}
	}
	if i < len(rows) {
		stmt, err := tx.PrepareContext(ctx, singleSQL)
		if err != nil {
			return fmt.Errorf("prepare %s upsert: %w", label, err)
		}
		args := make([]any, 0, cols)
		for ; i < len(rows); i++ {
			args = appendArgs(args[:0], &rows[i])
			if _, err := stmt.ExecContext(ctx, args...); err != nil {
				_ = stmt.Close()
				return fmt.Errorf("upsert %s %q: %w", label, rowKey(&rows[i]), err)
			}
		}
		if err := stmt.Close(); err != nil {
			return err
		}
	}
	return nil
}

func upsertBaselineChunkTx(ctx context.Context, tx *sql.Tx, taskID string, upserts []TreeBaselineRow, now int64) error {
	return upsertChunkTx(ctx, tx, "baseline", 17, upsertBaselineBatchSQL, upsertBaselineSQL, upserts,
		func(dst []any, row *TreeBaselineRow) []any {
			return appendBaselineUpsertArgs(dst, taskID, row, now)
		},
		func(row *TreeBaselineRow) string { return row.RelPath },
	)
}

func (s *Store) batchUpdateBaselineTx(ctx context.Context, taskID string, upserts []TreeBaselineRow, deletes []string, now int64) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin batch update baseline: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := deletePathsTx(ctx, tx, "tree_baseline", deleteBaselineBatchSQL,
		"DELETE FROM tree_baseline WHERE task_id = ? AND rel_path = ?;", taskID, deletes); err != nil {
		return err
	}
	if err := upsertBaselineChunkTx(ctx, tx, taskID, upserts, now); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit batch update baseline: %w", err)
	}
	return nil
}

// BatchUpdateBaseline applies baseline deletes and upserts for taskID.
// Batches up to 5,000 operations execute in a single atomic transaction; larger updates are chunked.
func (s *Store) BatchUpdateBaseline(ctx context.Context, taskID string, upserts []TreeBaselineRow, deletes []string) error {
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil
	}
	now := time.Now().Unix()
	if len(upserts)+len(deletes) <= treeWriteChunkSize {
		return s.batchUpdateBaselineTx(ctx, taskID, upserts, deletes, now)
	}
	for start := 0; start < len(deletes); start += treeWriteChunkSize {
		end := min(start+treeWriteChunkSize, len(deletes))
		if err := s.batchUpdateBaselineTx(ctx, taskID, nil, deletes[start:end], now); err != nil {
			return err
		}
	}
	for start := 0; start < len(upserts); start += treeWriteChunkSize {
		end := min(start+treeWriteChunkSize, len(upserts))
		if err := s.batchUpdateBaselineTx(ctx, taskID, upserts[start:end], nil, now); err != nil {
			return err
		}
	}
	return nil
}

// LoadLocalTree loads all local tree entries for taskID keyed by rel_path.
func (s *Store) LoadLocalTree(ctx context.Context, taskID string) (map[string]TreeLocalRow, error) {
	var count int
	if err := s.readDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tree_local WHERE task_id = ?;", taskID,
	).Scan(&count); err != nil {
		return nil, fmt.Errorf("count tree_local for %s: %w", taskID, err)
	}
	if count < 0 {
		count = 0
	}

	rows, err := s.readDB.QueryContext(ctx, `
			SELECT rel_path, raw_rel_path, parent_path, entry_type, size, mtime_ns,
			       dev, ino, hash_algo, hash, snapshot_id, scan_gen, dirty, skipped
		FROM tree_local WHERE task_id = ?;
	`, taskID)
	if err != nil {
		return nil, fmt.Errorf("query tree_local for %s: %w", taskID, err)
	}
	defer rows.Close()

	res := make(map[string]TreeLocalRow, count)
	parentIntern := make(map[string]string)
	var row TreeLocalRow
	var dev, ino int64
	var dirtyFlag, skippedFlag int
	dest := []any{
		&row.RelPath, &row.RawRelPath, &row.ParentPath, &row.EntryType, &row.Size, &row.ModTimeNs,
		&dev, &ino, &row.HashAlgo, &row.Hash, &row.SnapshotID, &row.ScanGen, &dirtyFlag, &skippedFlag,
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan tree_local row: %w", err)
		}
		row.TaskID = taskID
		row.ParentPath = internShortCache(parentIntern, row.ParentPath)
		row.EntryType = internEntryType(row.EntryType)
		row.HashAlgo = internHashAlgo(row.HashAlgo)
		row.Dev = uint64(dev)
		row.Ino = uint64(ino)
		row.Dirty = dirtyFlag != 0
		row.Skipped = skippedFlag != 0
		res[row.RelPath] = row
	}
	return res, rows.Err()
}

func upsertLocalTreeChunkTx(ctx context.Context, tx *sql.Tx, taskID string, scanGen int64, chunk []TreeLocalRow) error {
	return upsertChunkTx(ctx, tx, "tree_local", 15, upsertLocalTreeBatchSQL, upsertLocalTreeSQL, chunk,
		func(dst []any, row *TreeLocalRow) []any {
			return appendLocalTreeUpsertArgs(dst, taskID, scanGen, row)
		},
		func(row *TreeLocalRow) string { return row.RelPath },
	)
}

func (s *Store) replaceLocalTreeChunk(ctx context.Context, taskID string, scanGen int64, chunk []TreeLocalRow, pruneStale bool) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin replace local tree: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := upsertLocalTreeChunkTx(ctx, tx, taskID, scanGen, chunk); err != nil {
		return err
	}

	if pruneStale {
		if _, err := tx.ExecContext(ctx, "DELETE FROM tree_local WHERE task_id = ? AND scan_gen < ?;", taskID, scanGen); err != nil {
			return fmt.Errorf("prune stale tree_local rows: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit replace local tree: %w", err)
	}
	return nil
}

// ReplaceLocalTree upserts all scanned local rows stamped with scanGen and prunes
// stale entries where scan_gen < scanGen.
// When writing > 5,000 rows, upserts are chunked into 5,000-row transactions and
// stale-generation pruning runs inside the final transaction only after all upsert
// chunks succeed so an interrupted write never prematurely deletes live rows.
func (s *Store) ReplaceLocalTree(ctx context.Context, taskID string, scanGen int64, rows []TreeLocalRow) error {
	if len(rows) == 0 {
		return s.replaceLocalTreeChunk(ctx, taskID, scanGen, nil, true)
	}
	for start := 0; start < len(rows); start += treeWriteChunkSize {
		end := start + treeWriteChunkSize
		if end > len(rows) {
			end = len(rows)
		}
		if err := s.replaceLocalTreeChunk(ctx, taskID, scanGen, rows[start:end], end == len(rows)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) applyLocalDeltaTx(ctx context.Context, taskID string, scanGen int64, upserts []TreeLocalRow, deletes []string) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin apply local delta: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := deletePathsTx(ctx, tx, "tree_local", deleteLocalTreeBatchSQL,
		"DELETE FROM tree_local WHERE task_id = ? AND rel_path = ?;", taskID, deletes); err != nil {
		return err
	}
	if err := upsertLocalTreeChunkTx(ctx, tx, taskID, scanGen, upserts); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit apply local delta: %w", err)
	}
	return nil
}

// ApplyLocalDelta applies incremental local deletions and upserts without pruning untouched rows.
// Batches up to 5,000 operations execute in a single atomic transaction; larger deltas are chunked.
func (s *Store) ApplyLocalDelta(ctx context.Context, taskID string, scanGen int64, upserts []TreeLocalRow, deletes []string) error {
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil
	}
	if len(upserts)+len(deletes) <= treeWriteChunkSize {
		return s.applyLocalDeltaTx(ctx, taskID, scanGen, upserts, deletes)
	}

	for start := 0; start < len(deletes); start += treeWriteChunkSize {
		end := start + treeWriteChunkSize
		if end > len(deletes) {
			end = len(deletes)
		}
		if err := s.applyLocalDeltaTx(ctx, taskID, scanGen, nil, deletes[start:end]); err != nil {
			return err
		}
	}
	for start := 0; start < len(upserts); start += treeWriteChunkSize {
		end := start + treeWriteChunkSize
		if end > len(upserts) {
			end = len(upserts)
		}
		if err := s.applyLocalDeltaTx(ctx, taskID, scanGen, upserts[start:end], nil); err != nil {
			return err
		}
	}
	return nil
}

// LoadRemoteTree loads all remote tree entries for taskID keyed by rel_path.
func (s *Store) LoadRemoteTree(ctx context.Context, taskID string) (map[string]TreeRemoteRow, error) {
	var count int
	if err := s.readDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tree_remote WHERE task_id = ?;", taskID,
	).Scan(&count); err != nil {
		return nil, fmt.Errorf("count tree_remote for %s: %w", taskID, err)
	}
	if count < 0 {
		count = 0
	}

	rows, err := s.readDB.QueryContext(ctx, `
		SELECT rel_path, raw_rel_path, parent_path, entry_type, remote_id, remote_parent_id,
		       size, mtime_ns, hash_algo, hash, etag, scan_gen, skipped
		FROM tree_remote WHERE task_id = ?;
	`, taskID)
	if err != nil {
		return nil, fmt.Errorf("query tree_remote for %s: %w", taskID, err)
	}
	defer rows.Close()

	res := make(map[string]TreeRemoteRow, count)
	parentIntern := make(map[string]string)
	remoteParentIntern := make(map[string]string)
	var row TreeRemoteRow
	var skippedFlag int
	dest := []any{
		&row.RelPath, &row.RawRelPath, &row.ParentPath, &row.EntryType, &row.RemoteID, &row.RemoteParentID,
		&row.Size, &row.ModTimeNs, &row.HashAlgo, &row.Hash, &row.ETag, &row.ScanGen, &skippedFlag,
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan tree_remote row: %w", err)
		}
		row.TaskID = taskID
		row.ParentPath = internShortCache(parentIntern, row.ParentPath)
		row.RemoteParentID = internShortCache(remoteParentIntern, row.RemoteParentID)
		row.EntryType = internEntryType(row.EntryType)
		row.HashAlgo = internHashAlgo(row.HashAlgo)
		row.Skipped = skippedFlag != 0
		res[row.RelPath] = row
	}
	return res, rows.Err()
}

func upsertRemoteTreeChunkTx(ctx context.Context, tx *sql.Tx, taskID string, scanGen int64, chunk []TreeRemoteRow) error {
	return upsertChunkTx(ctx, tx, "tree_remote", 14, upsertRemoteTreeBatchSQL, upsertRemoteTreeSQL, chunk,
		func(dst []any, row *TreeRemoteRow) []any {
			return appendRemoteTreeUpsertArgs(dst, taskID, scanGen, row)
		},
		func(row *TreeRemoteRow) string { return row.RelPath },
	)
}

func (s *Store) replaceRemoteTreeChunk(ctx context.Context, taskID string, scanGen int64, chunk []TreeRemoteRow, pruneStale bool) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin replace remote tree: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := upsertRemoteTreeChunkTx(ctx, tx, taskID, scanGen, chunk); err != nil {
		return err
	}

	if pruneStale {
		if _, err := tx.ExecContext(ctx, "DELETE FROM tree_remote WHERE task_id = ? AND scan_gen < ?;", taskID, scanGen); err != nil {
			return fmt.Errorf("prune stale tree_remote rows: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit replace remote tree: %w", err)
	}
	return nil
}

// ReplaceRemoteTree upserts all scanned remote rows stamped with scanGen and prunes
// stale entries where scan_gen < scanGen.
// When writing > 5,000 rows, upserts are chunked into 5,000-row transactions and
// stale-generation pruning runs inside the final transaction only after all upsert
// chunks succeed so an interrupted write never prematurely deletes live rows.
func (s *Store) ReplaceRemoteTree(ctx context.Context, taskID string, scanGen int64, rows []TreeRemoteRow) error {
	if len(rows) == 0 {
		return s.replaceRemoteTreeChunk(ctx, taskID, scanGen, nil, true)
	}
	for start := 0; start < len(rows); start += treeWriteChunkSize {
		end := start + treeWriteChunkSize
		if end > len(rows) {
			end = len(rows)
		}
		if err := s.replaceRemoteTreeChunk(ctx, taskID, scanGen, rows[start:end], end == len(rows)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) applyRemoteDeltaTx(ctx context.Context, taskID string, scanGen int64, upserts []TreeRemoteRow, deletes []string) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin apply remote delta: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := deletePathsTx(ctx, tx, "tree_remote", deleteRemoteTreeBatchSQL,
		"DELETE FROM tree_remote WHERE task_id = ? AND rel_path = ?;", taskID, deletes); err != nil {
		return err
	}
	if err := upsertRemoteTreeChunkTx(ctx, tx, taskID, scanGen, upserts); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit apply remote delta: %w", err)
	}
	return nil
}

// ApplyRemoteDelta applies incremental remote deletions and upserts without pruning untouched rows.
// Batches up to 5,000 operations execute in a single atomic transaction; larger deltas are chunked.
func (s *Store) ApplyRemoteDelta(ctx context.Context, taskID string, scanGen int64, upserts []TreeRemoteRow, deletes []string) error {
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil
	}
	if len(upserts)+len(deletes) <= treeWriteChunkSize {
		return s.applyRemoteDeltaTx(ctx, taskID, scanGen, upserts, deletes)
	}

	for start := 0; start < len(deletes); start += treeWriteChunkSize {
		end := start + treeWriteChunkSize
		if end > len(deletes) {
			end = len(deletes)
		}
		if err := s.applyRemoteDeltaTx(ctx, taskID, scanGen, nil, deletes[start:end]); err != nil {
			return err
		}
	}
	for start := 0; start < len(upserts); start += treeWriteChunkSize {
		end := start + treeWriteChunkSize
		if end > len(upserts) {
			end = len(upserts)
		}
		if err := s.applyRemoteDeltaTx(ctx, taskID, scanGen, upserts[start:end], nil); err != nil {
			return err
		}
	}
	return nil
}
