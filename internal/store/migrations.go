package store

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"
)

type migration struct {
	version int
	name    string
	sql     string
	fn      func(ctx context.Context, tx *sql.Tx) error
}

var migrations = []migration{
	{
		version: 1,
		name:    "initial_schema_v1",
		sql: `
-- 1. 网盘连接配置
CREATE TABLE IF NOT EXISTS remotes (
    id                TEXT PRIMARY KEY,
    name              TEXT NOT NULL UNIQUE,
    driver            TEXT NOT NULL,
    config_enc        BLOB NOT NULL,
    proxy_url         TEXT NOT NULL DEFAULT '',
    crypt_enabled     INTEGER NOT NULL DEFAULT 0,
    crypt_config_enc  BLOB,
    rate_limit_qps    REAL NOT NULL DEFAULT 0,
    status            TEXT NOT NULL DEFAULT 'ready',
    last_error        TEXT NOT NULL DEFAULT '',
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL
);

-- 2. 同步任务
CREATE TABLE IF NOT EXISTS sync_tasks (
    id                    TEXT PRIMARY KEY,
    name                  TEXT NOT NULL,
    remote_id             TEXT NOT NULL REFERENCES remotes(id) ON DELETE RESTRICT,
    local_path            TEXT NOT NULL,
    remote_path           TEXT NOT NULL,
    mode                  TEXT NOT NULL,
    conflict_policy       TEXT NOT NULL DEFAULT 'keep_both_rename_local',
    delete_policy         TEXT NOT NULL DEFAULT 'propagate',
    ignore_rules_json     TEXT NOT NULL DEFAULT '[]',
    watch_enabled         INTEGER NOT NULL DEFAULT 1,
    scan_interval_sec     INTEGER NOT NULL DEFAULT 1800,
    delta_interval_sec    INTEGER NOT NULL DEFAULT 120,
    concurrency           INTEGER NOT NULL DEFAULT 3,
    bandwidth_up_kbps     INTEGER NOT NULL DEFAULT 0,
    bandwidth_down_kbps   INTEGER NOT NULL DEFAULT 0,
    mass_delete_threshold REAL NOT NULL DEFAULT 0.5,
    enabled               INTEGER NOT NULL DEFAULT 1,
    status                TEXT NOT NULL DEFAULT 'idle',
    last_error            TEXT NOT NULL DEFAULT '',
    remote_cursor         TEXT NOT NULL DEFAULT '',
    cursor_updated_at     INTEGER NOT NULL DEFAULT 0,
    local_scan_gen        INTEGER NOT NULL DEFAULT 0,
    remote_scan_gen       INTEGER NOT NULL DEFAULT 0,
    last_sync_at          INTEGER NOT NULL DEFAULT 0,
    next_sync_at          INTEGER NOT NULL DEFAULT 0,
    created_at            INTEGER NOT NULL,
    updated_at            INTEGER NOT NULL
);

-- 3. 基准树
CREATE TABLE IF NOT EXISTS tree_baseline (
    task_id          TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    rel_path         TEXT NOT NULL,
    parent_path      TEXT NOT NULL,
    entry_type       TEXT NOT NULL,
    size             INTEGER NOT NULL DEFAULT 0,
    local_mtime_ns   INTEGER NOT NULL DEFAULT 0,
    local_dev        INTEGER NOT NULL DEFAULT 0,
    local_ino        INTEGER NOT NULL DEFAULT 0,
    local_hash_algo  TEXT NOT NULL DEFAULT '',
    local_hash       TEXT NOT NULL DEFAULT '',
    remote_id        TEXT NOT NULL DEFAULT '',
    remote_size      INTEGER NOT NULL DEFAULT 0,
    remote_mtime_ns  INTEGER NOT NULL DEFAULT 0,
    remote_hash_algo TEXT NOT NULL DEFAULT '',
    remote_hash      TEXT NOT NULL DEFAULT '',
    remote_etag      TEXT NOT NULL DEFAULT '',
    synced_at        INTEGER NOT NULL,
    PRIMARY KEY (task_id, rel_path)
);
CREATE INDEX IF NOT EXISTS idx_base_parent    ON tree_baseline(task_id, parent_path);
CREATE INDEX IF NOT EXISTS idx_base_local_ino ON tree_baseline(task_id, local_dev, local_ino) WHERE local_ino != 0;
CREATE INDEX IF NOT EXISTS idx_base_remote_id ON tree_baseline(task_id, remote_id) WHERE remote_id != '';

-- 4. 本地树
CREATE TABLE IF NOT EXISTS tree_local (
    task_id      TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    rel_path     TEXT NOT NULL,
    parent_path  TEXT NOT NULL,
    entry_type   TEXT NOT NULL,
    size         INTEGER NOT NULL DEFAULT 0,
    mtime_ns     INTEGER NOT NULL DEFAULT 0,
    dev          INTEGER NOT NULL DEFAULT 0,
    ino          INTEGER NOT NULL DEFAULT 0,
    hash_algo    TEXT NOT NULL DEFAULT '',
    hash         TEXT NOT NULL DEFAULT '',
    scan_gen     INTEGER NOT NULL DEFAULT 0,
    dirty        INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (task_id, rel_path)
);
CREATE INDEX IF NOT EXISTS idx_local_parent ON tree_local(task_id, parent_path);
CREATE INDEX IF NOT EXISTS idx_local_gen    ON tree_local(task_id, scan_gen);
CREATE INDEX IF NOT EXISTS idx_local_ino    ON tree_local(task_id, dev, ino) WHERE ino != 0;

-- 5. 远端树
CREATE TABLE IF NOT EXISTS tree_remote (
    task_id          TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    rel_path         TEXT NOT NULL,
    parent_path      TEXT NOT NULL,
    entry_type       TEXT NOT NULL,
    remote_id        TEXT NOT NULL DEFAULT '',
    remote_parent_id TEXT NOT NULL DEFAULT '',
    size             INTEGER NOT NULL DEFAULT 0,
    mtime_ns         INTEGER NOT NULL DEFAULT 0,
    hash_algo        TEXT NOT NULL DEFAULT '',
    hash             TEXT NOT NULL DEFAULT '',
    etag             TEXT NOT NULL DEFAULT '',
    scan_gen         INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (task_id, rel_path)
);
CREATE INDEX IF NOT EXISTS idx_remote_parent ON tree_remote(task_id, parent_path);
CREATE INDEX IF NOT EXISTS idx_remote_gen    ON tree_remote(task_id, scan_gen);
CREATE INDEX IF NOT EXISTS idx_remote_id     ON tree_remote(task_id, remote_id) WHERE remote_id != '';

-- 6. 同步批次记录
CREATE TABLE IF NOT EXISTS sync_runs (
    id             TEXT PRIMARY KEY,
    task_id        TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    trigger_type   TEXT NOT NULL,
    status         TEXT NOT NULL,
    files_scanned  INTEGER NOT NULL DEFAULT 0,
    uploaded_cnt   INTEGER NOT NULL DEFAULT 0,
    downloaded_cnt INTEGER NOT NULL DEFAULT 0,
    moved_cnt      INTEGER NOT NULL DEFAULT 0,
    deleted_cnt    INTEGER NOT NULL DEFAULT 0,
    conflict_cnt   INTEGER NOT NULL DEFAULT 0,
    failed_cnt     INTEGER NOT NULL DEFAULT 0,
    bytes_up       INTEGER NOT NULL DEFAULT 0,
    bytes_down     INTEGER NOT NULL DEFAULT 0,
    error_summary  TEXT NOT NULL DEFAULT '',
    started_at     INTEGER NOT NULL,
    finished_at    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_runs_task ON sync_runs(task_id, started_at DESC);

-- 7. 持久化动作队列
CREATE TABLE IF NOT EXISTS sync_actions (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id        TEXT NOT NULL REFERENCES sync_runs(id) ON DELETE CASCADE,
    task_id       TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    phase         INTEGER NOT NULL,
    action_type   TEXT NOT NULL,
    rel_path      TEXT NOT NULL,
    target_path   TEXT NOT NULL DEFAULT '',
    entry_type    TEXT NOT NULL DEFAULT 'file',
    size          INTEGER NOT NULL DEFAULT 0,
    state         TEXT NOT NULL DEFAULT 'pending',
    retry_count   INTEGER NOT NULL DEFAULT 0,
    next_retry_at INTEGER NOT NULL DEFAULT 0,
    error_msg     TEXT NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_actions_run_phase ON sync_actions(run_id, state, phase, id);

-- 8. 冲突记录
CREATE TABLE IF NOT EXISTS conflicts (
    id                 TEXT PRIMARY KEY,
    task_id            TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    run_id             TEXT NOT NULL,
    rel_path           TEXT NOT NULL,
    conflict_type      TEXT NOT NULL,
    resolution_applied TEXT NOT NULL,
    conflict_copy_path TEXT NOT NULL DEFAULT '',
    local_meta_json    TEXT NOT NULL,
    remote_meta_json   TEXT NOT NULL,
    status             TEXT NOT NULL DEFAULT 'open',
    created_at         INTEGER NOT NULL,
    resolved_at        INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_conflicts_status ON conflicts(status, created_at DESC);

-- 9. 单文件传输与操作日志
CREATE TABLE IF NOT EXISTS transfer_logs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id     TEXT NOT NULL,
    run_id      TEXT NOT NULL,
    action_type TEXT NOT NULL,
    rel_path    TEXT NOT NULL,
    target_path TEXT NOT NULL DEFAULT '',
    bytes       INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    status      TEXT NOT NULL,
    error_msg   TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tlogs_task_time ON transfer_logs(task_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_tlogs_status    ON transfer_logs(status, created_at DESC);

-- 10. 全局配置（KV）
CREATE TABLE IF NOT EXISTS app_settings (
    key        TEXT PRIMARY KEY,
    value_json TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);
`,
	},
	{
		version: 2,
		name:    "version_remote_config_and_refresh_path_snapshots",
		sql: `
ALTER TABLE remotes ADD COLUMN config_revision INTEGER NOT NULL DEFAULT 0;
UPDATE sync_tasks SET remote_cursor = '', cursor_updated_at = 0;
CREATE INDEX IF NOT EXISTS idx_conflicts_created_id ON conflicts(created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_conflicts_status_created_id ON conflicts(status, created_at DESC, id DESC);
`,
	},
	{
		version: 3,
		name:    "remote_schedule_bandwidth_polling_and_task_max_file_size",
		sql: `
ALTER TABLE remotes ADD COLUMN polling_interval_sec INTEGER NOT NULL DEFAULT 120;
ALTER TABLE remotes ADD COLUMN bandwidth_up_kbps INTEGER NOT NULL DEFAULT 0;
ALTER TABLE remotes ADD COLUMN bandwidth_down_kbps INTEGER NOT NULL DEFAULT 0;
ALTER TABLE remotes ADD COLUMN schedule_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE remotes ADD COLUMN schedule_grid_json TEXT NOT NULL DEFAULT '';
ALTER TABLE sync_tasks ADD COLUMN max_file_size_mb INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 4,
		name:    "drop_task_name_and_unique_local_path",
		sql:     `ALTER TABLE sync_tasks DROP COLUMN name;`,
		fn:      migrateTaskLocalPathsUniqueTx,
	},
	{
		version: 5,
		name:    "scope_task_local_path_unique_by_remote",
		sql:     `DROP INDEX IF EXISTS idx_sync_tasks_local_path;`,
		fn:      migrateTaskLocalPathsUniqueByRemoteTx,
	},
	{
		version: 6,
		name:    "bind_sync_root_and_refresh_remote_scans",
		sql: `
ALTER TABLE sync_tasks ADD COLUMN local_root_dev INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sync_tasks ADD COLUMN local_root_ino INTEGER NOT NULL DEFAULT 0;
ALTER TABLE conflicts ADD COLUMN file_versions_json TEXT NOT NULL DEFAULT '{}';
UPDATE sync_tasks SET remote_cursor = '', cursor_updated_at = 0;
`,
	},
	{
		version: 7,
		name:    "persist_task_last_full_scan_at",
		sql: `
ALTER TABLE sync_tasks ADD COLUMN last_full_scan_at INTEGER NOT NULL DEFAULT 0;
UPDATE sync_tasks SET last_full_scan_at = last_sync_at WHERE last_sync_at > 0 AND last_full_scan_at = 0;
`,
	},
	{
		version: 8,
		name:    "task_file_size_limits_in_bytes",
		sql: `
ALTER TABLE sync_tasks ADD COLUMN min_file_size_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sync_tasks ADD COLUMN max_file_size_bytes INTEGER NOT NULL DEFAULT 0;
UPDATE sync_tasks SET max_file_size_bytes = max_file_size_mb * 1048576 WHERE max_file_size_mb > 0;
`,
	},
	{
		version: 9,
		name:    "drop_remote_polling_interval",
		sql:     `ALTER TABLE remotes DROP COLUMN polling_interval_sec;`,
	},
	{
		version: 10,
		name:    "restore_connection_polling_and_inherit_task_intervals",
		sql: `
ALTER TABLE remotes ADD COLUMN polling_interval_sec INTEGER NOT NULL DEFAULT 1800;
UPDATE remotes SET polling_interval_sec = CASE
    WHEN crypt_enabled = 0 AND driver IN ('onedrive', 'gdrive', 'huaweidrive') THEN 120
    ELSE 1800
END;
UPDATE sync_tasks SET scan_interval_sec = 0 WHERE scan_interval_sec = 1800;
UPDATE sync_tasks SET delta_interval_sec = 0 WHERE delta_interval_sec = 120;
`,
	},
	{
		version: 11,
		name:    "app_managed_file_version_history",
		// Retained as a migration marker for databases upgraded from releases
		// that created the file_versions table.
	},
	{
		version: 12,
		name:    "full_hash_audit_runs_and_items",
		sql: `
CREATE TABLE IF NOT EXISTS audit_runs (
    id                 TEXT PRIMARY KEY,
    task_id            TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    trigger_type       TEXT NOT NULL,
    status             TEXT NOT NULL,
    total_files        INTEGER NOT NULL DEFAULT 0,
    processed_files    INTEGER NOT NULL DEFAULT 0,
    matched_files      INTEGER NOT NULL DEFAULT 0,
    mismatch_files     INTEGER NOT NULL DEFAULT 0,
    unverifiable_files INTEGER NOT NULL DEFAULT 0,
    skipped_files      INTEGER NOT NULL DEFAULT 0,
    error_files        INTEGER NOT NULL DEFAULT 0,
    local_hash_algo    TEXT NOT NULL DEFAULT '',
    error_summary      TEXT NOT NULL DEFAULT '',
    started_at         INTEGER NOT NULL,
    finished_at        INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_audit_runs_task ON audit_runs(task_id, started_at DESC);

CREATE TABLE IF NOT EXISTS audit_items (
    id                       INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id                   TEXT NOT NULL REFERENCES audit_runs(id) ON DELETE CASCADE,
    task_id                  TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    rel_path                 TEXT NOT NULL,
    status                   TEXT NOT NULL,
    reason                   TEXT NOT NULL DEFAULT '',
    size                     INTEGER NOT NULL DEFAULT 0,
    local_hash_algo          TEXT NOT NULL DEFAULT '',
    local_hash               TEXT NOT NULL DEFAULT '',
    baseline_local_hash_algo TEXT NOT NULL DEFAULT '',
    baseline_local_hash      TEXT NOT NULL DEFAULT '',
    remote_hash_algo         TEXT NOT NULL DEFAULT '',
    remote_hash              TEXT NOT NULL DEFAULT '',
    baseline_remote_hash_algo TEXT NOT NULL DEFAULT '',
    baseline_remote_hash     TEXT NOT NULL DEFAULT '',
    remote_etag              TEXT NOT NULL DEFAULT '',
    baseline_remote_etag     TEXT NOT NULL DEFAULT '',
    created_at               INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_items_run_status_path ON audit_items(run_id, status, rel_path);
CREATE INDEX IF NOT EXISTS idx_audit_items_run_path ON audit_items(run_id, rel_path);
`,
	},
	{
		version: 13,
		name:    "task_client_side_compression",
		sql: `
ALTER TABLE sync_tasks ADD COLUMN compression_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sync_tasks ADD COLUMN compression_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE sync_tasks ADD COLUMN compression_level INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 14,
		name:    "task_priority",
		sql: `
ALTER TABLE sync_tasks ADD COLUMN priority TEXT NOT NULL DEFAULT 'medium';
`,
	},
	{
		version: 15,
		name:    "task_normalize_nfc",
		sql: `
ALTER TABLE sync_tasks ADD COLUMN normalize_nfc INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tree_local ADD COLUMN raw_rel_path TEXT NOT NULL DEFAULT '';
ALTER TABLE tree_remote ADD COLUMN raw_rel_path TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 16,
		name:    "task_delete_guard_counts",
		sql: `
ALTER TABLE sync_tasks ADD COLUMN mass_delete_min_count INTEGER NOT NULL DEFAULT 50;
ALTER TABLE sync_tasks ADD COLUMN dir_delete_min_count INTEGER NOT NULL DEFAULT 10;
`,
	},
	{
		version: 17,
		name:    "hashless_sample_audit",
		sql: `
ALTER TABLE audit_runs ADD COLUMN audit_mode TEXT NOT NULL DEFAULT 'full';
ALTER TABLE audit_runs ADD COLUMN sample_percent INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_runs ADD COLUMN candidate_files INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_runs ADD COLUMN conflict_files INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 18,
		name:    "conflict_path_quarantine_details",
		sql: `
ALTER TABLE conflicts ADD COLUMN reason TEXT NOT NULL DEFAULT '';
ALTER TABLE conflicts ADD COLUMN suggestion TEXT NOT NULL DEFAULT '';
		`,
	},
	{
		version: 19,
		name:    "action_step_checkpoints",
		sql: `
ALTER TABLE sync_actions ADD COLUMN progress_json TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_actions_task_state ON sync_actions(task_id, state);
`,
	},
	{
		version: 20,
		name:    "sync_run_local_scan_type",
		sql: `
ALTER TABLE sync_runs ADD COLUMN local_scan_type TEXT NOT NULL DEFAULT '';
ALTER TABLE sync_runs ADD COLUMN local_scan_reason TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 21,
		name:    "task_full_scan_interval",
		sql: `
ALTER TABLE sync_tasks ADD COLUMN full_scan_interval_sec INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 22,
		name:    "task_excluded_categories",
		sql: `
ALTER TABLE sync_tasks ADD COLUMN excluded_categories_json TEXT NOT NULL DEFAULT '[]';
`,
	},
	{
		version: 23,
		name:    "task_restore_pending",
		sql: `
ALTER TABLE sync_tasks ADD COLUMN restore_pending INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 24,
		name:    "task_sort_order",
		sql:     `ALTER TABLE sync_tasks ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0 CHECK (sort_order >= 0);`,
	},
	{
		version: 25,
		name:    "local_snapshot_cache",
		sql: `
CREATE TABLE IF NOT EXISTS local_snapshots (
    key          TEXT PRIMARY KEY,
    created_at   INTEGER NOT NULL,
    entry_count  INTEGER NOT NULL DEFAULT 0,
    report_json  TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_local_snapshots_created ON local_snapshots(created_at);

CREATE TABLE IF NOT EXISTS local_snapshot_entries (
    snapshot_key TEXT NOT NULL REFERENCES local_snapshots(key) ON DELETE CASCADE,
    rel_path     TEXT NOT NULL,
    raw_rel_path TEXT NOT NULL DEFAULT '',
    entry_type   TEXT NOT NULL,
    size         INTEGER NOT NULL DEFAULT 0,
    mod_time_ns  INTEGER NOT NULL DEFAULT 0,
    dev          INTEGER NOT NULL DEFAULT 0,
    ino          INTEGER NOT NULL DEFAULT 0,
    skipped      INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (snapshot_key, rel_path)
);
`,
	},
	{
		version: 26,
		name:    "tree_local_snapshot_id",
		sql: `
ALTER TABLE tree_local ADD COLUMN snapshot_id TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_local_snapshot ON tree_local(task_id, snapshot_id) WHERE snapshot_id != '';
`,
	},
	{
		version: 27,
		name:    "task_mirror_pending",
		sql:     `ALTER TABLE sync_tasks ADD COLUMN mirror_pending INTEGER NOT NULL DEFAULT 0;`,
	},
	{
		version: 28,
		name:    "remove_file_version_history",
		sql: `
DROP TABLE IF EXISTS file_versions;
UPDATE app_settings
SET value_json = json_remove(value_json, '$.version_history_enabled', '$.version_retention_days', '$.version_max_per_path')
WHERE key = 'global' AND json_valid(value_json);
`,
	},
	{
		version: 29,
		name:    "notifications_and_automatic_backups",
		sql: `
CREATE TABLE task_last_success (
    task_id      TEXT PRIMARY KEY REFERENCES sync_tasks(id) ON DELETE CASCADE,
    finished_at  INTEGER NOT NULL
);
INSERT INTO task_last_success(task_id,finished_at)
SELECT task_id,MAX(finished_at) FROM sync_runs WHERE trigger_type<>'file_retry' AND status='success' AND finished_at>0 GROUP BY task_id;
CREATE TRIGGER task_last_success_insert AFTER INSERT ON sync_runs
WHEN NEW.trigger_type<>'file_retry' AND NEW.status='success' AND NEW.finished_at>0 BEGIN
    INSERT INTO task_last_success(task_id,finished_at) VALUES(NEW.task_id,NEW.finished_at)
    ON CONFLICT(task_id) DO UPDATE SET finished_at=MAX(finished_at,excluded.finished_at);
END;
CREATE TRIGGER task_last_success_update AFTER UPDATE OF status,finished_at ON sync_runs
WHEN NEW.trigger_type<>'file_retry' AND NEW.status='success' AND NEW.finished_at>0 BEGIN
    INSERT INTO task_last_success(task_id,finished_at) VALUES(NEW.task_id,NEW.finished_at)
    ON CONFLICT(task_id) DO UPDATE SET finished_at=MAX(finished_at,excluded.finished_at);
END;

CREATE TABLE IF NOT EXISTS notification_events (
    id          TEXT PRIMARY KEY,
    event_type  TEXT NOT NULL,
    event_key   TEXT NOT NULL,
    title       TEXT NOT NULL,
    message     TEXT NOT NULL,
    status      TEXT NOT NULL DEFAULT 'open',
    remote_id   TEXT NOT NULL DEFAULT '',
    task_id     TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL,
    read_at     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_notification_events_status_time ON notification_events(status, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_notification_events_open ON notification_events(event_type,event_key) WHERE status='open';

CREATE TABLE IF NOT EXISTS notification_settings (
    key         TEXT PRIMARY KEY,
    value_json  TEXT NOT NULL,
    updated_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS notification_deliveries (
    event_id   TEXT NOT NULL REFERENCES notification_events(id) ON DELETE CASCADE,
    channel    TEXT NOT NULL,
    phase      TEXT NOT NULL,
    due_at     INTEGER NOT NULL,
    attempts   INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(event_id, channel, phase)
);
CREATE INDEX IF NOT EXISTS idx_notification_deliveries_due ON notification_deliveries(due_at);

CREATE TABLE IF NOT EXISTS automatic_backups (
    id          TEXT PRIMARY KEY,
    path        TEXT NOT NULL,
    size_bytes  INTEGER NOT NULL DEFAULT 0,
    checksum    TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_automatic_backups_created ON automatic_backups(created_at DESC);
`,
	},
	{
		version: 30,
		name:    "audit_read_budget_and_integrity",
		sql: `
ALTER TABLE audit_runs ADD COLUMN read_budget_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_runs ADD COLUMN read_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_runs ADD COLUMN budget_skipped_files INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_runs ADD COLUMN incomplete INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 31,
		name:    "retain_first_task_run",
		sql: `
CREATE TABLE task_first_run (
    task_id     TEXT PRIMARY KEY REFERENCES sync_tasks(id) ON DELETE CASCADE,
    finished_at INTEGER NOT NULL
);
INSERT INTO task_first_run(task_id,finished_at)
SELECT task_id,MIN(finished_at) FROM sync_runs
WHERE trigger_type<>'file_retry' AND status IN ('success','failed','partial','circuit_open') AND finished_at>0
GROUP BY task_id;
CREATE TRIGGER task_first_run_insert AFTER INSERT ON sync_runs
WHEN NEW.trigger_type<>'file_retry' AND NEW.status IN ('success','failed','partial','circuit_open') AND NEW.finished_at>0 BEGIN
    INSERT INTO task_first_run(task_id,finished_at) VALUES(NEW.task_id,NEW.finished_at)
    ON CONFLICT(task_id) DO UPDATE SET finished_at=excluded.finished_at WHERE excluded.finished_at<finished_at;
END;
CREATE TRIGGER task_first_run_update AFTER UPDATE OF status,finished_at ON sync_runs
WHEN NEW.trigger_type<>'file_retry' AND NEW.status IN ('success','failed','partial','circuit_open') AND NEW.finished_at>0 BEGIN
    INSERT INTO task_first_run(task_id,finished_at) VALUES(NEW.task_id,NEW.finished_at)
    ON CONFLICT(task_id) DO UPDATE SET finished_at=excluded.finished_at WHERE excluded.finished_at<finished_at;
END;
`,
	},
	{
		version: 32,
		name:    "bind_sync_root_filesystem_id",
		sql:     `ALTER TABLE sync_tasks ADD COLUMN local_root_fsid INTEGER NOT NULL DEFAULT 0;`,
	},
	{
		version: 33,
		name:    "task_delete_guard_disabled",
		sql:     `ALTER TABLE sync_tasks ADD COLUMN delete_guard_disabled INTEGER NOT NULL DEFAULT 0;`,
	},
	{
		version: 34,
		name:    "optimize_indexes_and_cleanup",
		sql: `
DROP INDEX IF EXISTS idx_base_parent;
DROP INDEX IF EXISTS idx_base_local_ino;
DROP INDEX IF EXISTS idx_base_remote_id;
DROP INDEX IF EXISTS idx_local_parent;
DROP INDEX IF EXISTS idx_local_ino;
DROP INDEX IF EXISTS idx_local_snapshot;
DROP INDEX IF EXISTS idx_remote_parent;
DROP INDEX IF EXISTS idx_remote_id;
DROP INDEX IF EXISTS idx_conflicts_status;

CREATE INDEX IF NOT EXISTS idx_tlogs_created_id ON transfer_logs(created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_tlogs_task_id ON transfer_logs(task_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_tlogs_status_id ON transfer_logs(status, id DESC);
CREATE INDEX IF NOT EXISTS idx_tlogs_trash_local ON transfer_logs(task_id, created_at DESC, id DESC) WHERE action_type = 'trash_local' AND status = 'ok';
CREATE INDEX IF NOT EXISTS idx_tlogs_task_rel_id ON transfer_logs(task_id, rel_path, id DESC);
CREATE INDEX IF NOT EXISTS idx_tlogs_task_target_id ON transfer_logs(task_id, target_path, id DESC) WHERE target_path != '';
CREATE INDEX IF NOT EXISTS idx_conflicts_task_status_created_id ON conflicts(task_id, status, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_conflicts_open_task_path ON conflicts(task_id, rel_path) WHERE status IN ('open', 'resolving');
CREATE INDEX IF NOT EXISTS idx_audit_items_task ON audit_items(task_id);
CREATE INDEX IF NOT EXISTS idx_actions_task_id ON sync_actions(task_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_actions_active ON sync_actions(task_id, run_id) WHERE state IN ('pending', 'running');
CREATE INDEX IF NOT EXISTS idx_actions_task_rel_id ON sync_actions(task_id, rel_path, id DESC);
CREATE INDEX IF NOT EXISTS idx_actions_task_target_id ON sync_actions(task_id, target_path, id DESC) WHERE target_path != '';
CREATE INDEX IF NOT EXISTS idx_runs_started_at ON sync_runs(started_at DESC);
CREATE INDEX IF NOT EXISTS idx_runs_task_rowid ON sync_runs(task_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_notification_events_status_updated ON notification_events(status, updated_at DESC, id DESC);
`,
		fn: dropSyncTasksMaxFileSizeMBTx,
	},
	{
		version: 35,
		name:    "notification_channels_v2",
		sql: `
CREATE TABLE IF NOT EXISTS notification_channels (
    id              TEXT PRIMARY KEY,
    name            TEXT NOT NULL,
    type            TEXT NOT NULL,
    enabled         INTEGER NOT NULL DEFAULT 1,
    config_json     TEXT NOT NULL DEFAULT '{}',
    secrets_enc     BLOB,
    events_json     TEXT NOT NULL DEFAULT '',
    proxy_url       TEXT NOT NULL DEFAULT '',
    sort_order      INTEGER NOT NULL DEFAULT 0,
    last_success_at INTEGER NOT NULL DEFAULT 0,
    last_error_at   INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_notification_channels_enabled
    ON notification_channels(enabled, sort_order, created_at);
`,
	},
	{
		version: 36,
		name:    "persist_tree_skipped_flag",
		sql: `
ALTER TABLE tree_local ADD COLUMN skipped INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tree_remote ADD COLUMN skipped INTEGER NOT NULL DEFAULT 0;
-- Cached mirror trees written before this migration lack transient Skipped flags
-- (e.g. Google virtual docs), so rebuild them from a full scan once.
DELETE FROM tree_local WHERE task_id IN (SELECT id FROM sync_tasks WHERE mode IN ('mirror_upload','mirror_download'));
DELETE FROM tree_remote WHERE task_id IN (SELECT id FROM sync_tasks WHERE mode IN ('mirror_upload','mirror_download'));
UPDATE sync_tasks
SET remote_cursor = '', cursor_updated_at = 0, last_full_scan_at = 0
WHERE mode IN ('mirror_upload','mirror_download');
`,
	},
}

func migrateTaskLocalPathsUniqueTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, local_path FROM sync_tasks;`)
	if err != nil {
		return fmt.Errorf("query existing task local_paths: %w", err)
	}
	type taskPath struct {
		id   string
		path string
	}
	var all []taskPath
	for rows.Next() {
		var tp taskPath
		if err := rows.Scan(&tp.id, &tp.path); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan task local_path: %w", err)
		}
		all = append(all, tp)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	seen := make(map[string]int, len(all))
	updates := make([]taskPath, 0)
	for _, tp := range all {
		clean := strings.TrimSpace(tp.path)
		if clean != "" {
			clean = filepath.Clean(clean)
		}
		seen[clean]++
		if clean != tp.path {
			updates = append(updates, taskPath{id: tp.id, path: clean})
		}
	}

	hasDupes := false
	for _, cnt := range seen {
		if cnt > 1 {
			hasDupes = true
			break
		}
	}

	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE sync_tasks SET local_path = ? WHERE id = ?;`, u.path, u.id); err != nil {
			return fmt.Errorf("normalize local_path for task %s: %w", u.id, err)
		}
	}

	if hasDupes {
		slog.Warn("legacy database contains duplicate sync_tasks.local_path rows; skipping unique index creation until duplicates are removed")
		return nil
	}

	if _, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_sync_tasks_local_path ON sync_tasks(local_path);`); err != nil {
		return fmt.Errorf("create unique index on sync_tasks.local_path: %w", err)
	}
	return nil
}

func migrateTaskLocalPathsUniqueByRemoteTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, remote_id, local_path FROM sync_tasks;`)
	if err != nil {
		return fmt.Errorf("query existing task local_paths by remote: %w", err)
	}
	type taskPath struct {
		id       string
		remoteID string
		path     string
	}
	var all []taskPath
	for rows.Next() {
		var tp taskPath
		if err := rows.Scan(&tp.id, &tp.remoteID, &tp.path); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan task local_path: %w", err)
		}
		all = append(all, tp)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	type remoteLocalKey struct {
		remoteID  string
		localPath string
	}
	seen := make(map[remoteLocalKey]int, len(all))
	updates := make([]taskPath, 0)
	for _, tp := range all {
		clean := NormalizeLocalPath(tp.path)
		seen[remoteLocalKey{remoteID: tp.remoteID, localPath: clean}]++
		if clean != tp.path {
			updates = append(updates, taskPath{id: tp.id, remoteID: tp.remoteID, path: clean})
		}
	}

	hasDupes := false
	for _, cnt := range seen {
		if cnt > 1 {
			hasDupes = true
			break
		}
	}

	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE sync_tasks SET local_path = ? WHERE id = ?;`, u.path, u.id); err != nil {
			return fmt.Errorf("normalize local_path for task %s: %w", u.id, err)
		}
	}

	if hasDupes {
		slog.Warn("legacy database contains duplicate sync_tasks(remote_id, local_path) rows; skipping unique index creation until duplicates are removed")
		return nil
	}

	if _, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_sync_tasks_remote_local_path ON sync_tasks(remote_id, local_path);`); err != nil {
		return fmt.Errorf("create unique index on sync_tasks(remote_id, local_path): %w", err)
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.writeDB.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			name       TEXT NOT NULL,
			applied_at INTEGER NOT NULL
		);
	`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	var current int
	if err := s.writeDB.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations;").Scan(&current); err != nil {
		return fmt.Errorf("read current migration version: %w", err)
	}

	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		if err := s.applyMigration(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

func dropSyncTasksMaxFileSizeMBTx(ctx context.Context, tx *sql.Tx) error {
	var cnt int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('sync_tasks') WHERE name = 'max_file_size_mb';`).Scan(&cnt); err != nil {
		return fmt.Errorf("check sync_tasks.max_file_size_mb column: %w", err)
	}
	if cnt == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE sync_tasks DROP COLUMN max_file_size_mb;`); err != nil {
		return fmt.Errorf("drop sync_tasks.max_file_size_mb column: %w", err)
	}
	return nil
}

func (s *Store) applyMigration(ctx context.Context, m migration) error {
	start := time.Now()
	slog.Info("applying database migration", "version", m.version, "name", m.name)
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %d: %w", m.version, err)
	}
	defer func() { _ = tx.Rollback() }()
	if strings.TrimSpace(m.sql) != "" {
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			return fmt.Errorf("exec migration %d (%s): %w", m.version, m.name, err)
		}
	}
	if m.fn != nil {
		if err := m.fn(ctx, tx); err != nil {
			return fmt.Errorf("run migration hook %d (%s): %w", m.version, m.name, err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?);",
		m.version, m.name, time.Now().Unix(),
	); err != nil {
		return fmt.Errorf("record migration %d: %w", m.version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %d: %w", m.version, err)
	}
	slog.Info("database migration applied", "version", m.version, "name", m.name, "duration_ms", time.Since(start).Milliseconds())
	return nil
}
