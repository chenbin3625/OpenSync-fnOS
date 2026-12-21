package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/compression"
	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/filecategory"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

var (
	ErrNotFound                = errors.New("record not found")
	ErrConflict                = errors.New("record conflict or in use")
	ErrCompressionLayoutLocked = errors.New("compression layout cannot be changed after the task has synced")
	ErrInvalidTaskOrder        = errors.New("task order must contain distinct, non-empty task IDs")
)

const (
	TaskPriorityHigh   = "high"
	TaskPriorityMedium = "medium"
	TaskPriorityLow    = "low"
)

// RemotePathConflictKind identifies an overlapping remote root used by tasks
// on the same connection.
type RemotePathConflictKind string

const (
	RemotePathConflictNone      RemotePathConflictKind = ""
	RemotePathConflictDuplicate RemotePathConflictKind = "duplicate"
	RemotePathConflictSubdir    RemotePathConflictKind = "subdir_of_synced_parent"
	RemotePathConflictParent    RemotePathConflictKind = "parent_of_synced_subdir"
)

// RemotePathConflictError prevents a mirror upload from sharing an equal or
// nested remote target with another task that also writes to that connection.
type RemotePathConflictError struct {
	Kind           RemotePathConflictKind `json:"kind"`
	RemoteID       string                 `json:"remote_id"`
	CandidatePath  string                 `json:"candidate_path"`
	CandidateMode  string                 `json:"candidate_mode"`
	ExistingTaskID string                 `json:"existing_task_id"`
	ExistingPath   string                 `json:"existing_path"`
	ExistingMode   string                 `json:"existing_mode"`
	Severity       string                 `json:"severity"`
	Suggestion     string                 `json:"suggestion"`
}

func (e *RemotePathConflictError) Error() string {
	return fmt.Sprintf("远端目录「%s」（%s）与同一连接任务「%s」的目录「%s」（%s）重叠。%s",
		e.CandidatePath, e.CandidateMode, e.ExistingTaskID, e.ExistingPath, e.ExistingMode, e.Suggestion)
}

func (e *RemotePathConflictError) Unwrap() error { return ErrConflict }

// NormalizeRemotePath canonicalizes a task root while retaining the root as "/".
func NormalizeRemotePath(p string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if trimmed == "" || trimmed == "." || trimmed == "/" {
		return "/"
	}
	return path.Clean("/" + strings.Trim(trimmed, "/"))
}

func remotePathOverlap(candidate, existing string, caseInsensitive bool) RemotePathConflictKind {
	c, e := NormalizeRemotePath(candidate), NormalizeRemotePath(existing)
	if caseInsensitive {
		c, e = strings.ToLower(c), strings.ToLower(e)
	}
	if c == e {
		return RemotePathConflictDuplicate
	}
	if e == "/" || strings.HasPrefix(c, e+"/") {
		return RemotePathConflictSubdir
	}
	if c == "/" || strings.HasPrefix(e, c+"/") {
		return RemotePathConflictParent
	}
	return RemotePathConflictNone
}

// ClassifyTaskRemotePath describes overlapping task roots on one connection.
func ClassifyTaskRemotePath(driver string, candidate, existing SyncTask) *RemotePathConflictError {
	if candidate.RemoteID != existing.RemoteID || (candidate.ID != "" && candidate.ID == existing.ID) {
		return nil
	}
	readOnly := func(mode string) bool { return mode == "download_only" || mode == taskModeMirrorDownload }
	readsA, readsB := readOnly(candidate.Mode), readOnly(existing.Mode)
	mirror := candidate.Mode == taskModeMirrorUpload || existing.Mode == taskModeMirrorUpload
	if readsA && readsB && !mirror {
		return nil
	}
	d := provider.DriverType(driver)
	kind := remotePathOverlap(candidate.RemotePath, existing.RemotePath,
		provider.NamingRulesFor(d).CaseInsensitive || provider.DefaultCapabilities(d).CaseInsensitive)
	if kind == RemotePathConflictNone {
		return nil
	}
	severity, suggestion := "warning", "两个任务可能分别修改或删除同一文件，建议选择独立目录。"
	if mirror {
		if readsA || readsB {
			suggestion = "镜像上传可能清理下载任务的源文件，建议分开目录。"
		} else {
			severity = "blocked"
			suggestion = "镜像上传可能清理其他任务的文件。请选择独立目录，或将镜像任务改为保留云端副本的仅上传。"
		}
	}
	return &RemotePathConflictError{Kind: kind, RemoteID: candidate.RemoteID, CandidatePath: NormalizeRemotePath(candidate.RemotePath),
		CandidateMode: candidate.Mode, ExistingTaskID: existing.ID, ExistingPath: NormalizeRemotePath(existing.RemotePath),
		ExistingMode: existing.Mode, Severity: severity, Suggestion: suggestion}
}

type taskPathReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func taskRemotePathIssues(ctx context.Context, db taskPathReader, driver string, candidate SyncTask) ([]RemotePathConflictError, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, remote_path, mode FROM sync_tasks WHERE remote_id = ? ORDER BY id`, candidate.RemoteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	issues := make([]RemotePathConflictError, 0)
	for rows.Next() {
		existing := SyncTask{RemoteID: candidate.RemoteID}
		if err := rows.Scan(&existing.ID, &existing.RemotePath, &existing.Mode); err != nil {
			return nil, err
		}
		if issue := ClassifyTaskRemotePath(driver, candidate, existing); issue != nil {
			issues = append(issues, *issue)
		}
	}
	return issues, rows.Err()
}

func (s *Store) TaskRemotePathIssues(ctx context.Context, driver string, candidate SyncTask) ([]RemotePathConflictError, error) {
	return taskRemotePathIssues(ctx, s.readDB, driver, candidate)
}

// BlockedMirrorUploads describes legacy conflicts without rewriting task status.
func (s *Store) BlockedMirrorUploads(ctx context.Context, tasks []SyncTask) (map[string]*RemotePathConflictError, error) {
	blocked := make(map[string]*RemotePathConflictError)
	neededIDs := make([]string, 0)
	seen := make(map[string]struct{})
	for _, task := range tasks {
		if task.Mode != taskModeMirrorUpload {
			continue
		}
		if _, ok := seen[task.RemoteID]; !ok {
			seen[task.RemoteID] = struct{}{}
			neededIDs = append(neededIDs, task.RemoteID)
		}
	}
	if len(neededIDs) == 0 {
		return blocked, nil
	}
	drivers := make(map[string]string, len(neededIDs))
	for start := 0; start < len(neededIDs); start += batchDeleteChunkSize {
		end := min(start+batchDeleteChunkSize, len(neededIDs))
		chunk := neededIDs[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := s.readDB.QueryContext(ctx, `SELECT id, driver FROM remotes WHERE id IN (`+placeholders(len(chunk))+`);`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, driver string
			if err := rows.Scan(&id, &driver); err != nil {
				_ = rows.Close()
				return nil, err
			}
			drivers[id] = driver
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	for _, task := range tasks {
		if task.Mode != taskModeMirrorUpload {
			continue
		}
		driver, ok := drivers[task.RemoteID]
		if !ok {
			continue // A connection and its tasks may have just been deleted.
		}
		for _, other := range tasks {
			if issue := ClassifyTaskRemotePath(driver, task, other); issue != nil && issue.Severity == "blocked" {
				blocked[task.ID] = issue
				break
			}
		}
	}
	return blocked, nil
}

// ValidateTaskRemotePathTx checks mirror-upload targets against other writing
// tasks on the same connection. Cross-connection storage identity is unknown.
func ValidateTaskRemotePathTx(ctx context.Context, tx *sql.Tx, remoteID, candidatePath, mode, excludeTaskID string) error {
	rid := strings.TrimSpace(remoteID)
	if rid == "" {
		return errors.New("关联网盘不能为空")
	}
	var driver string
	if err := tx.QueryRowContext(ctx, `SELECT driver FROM remotes WHERE id = ?`, rid).Scan(&driver); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("query remote driver for path validation: %w", err)
	}
	issues, err := taskRemotePathIssues(ctx, tx, driver, SyncTask{ID: excludeTaskID, RemoteID: rid, RemotePath: candidatePath, Mode: mode})
	if err != nil {
		return err
	}
	for i := range issues {
		if issues[i].Severity == "blocked" {
			return &issues[i]
		}
	}
	return nil
}

// NormalizeTaskPriority validates a task priority and defaults it to medium.
func NormalizeTaskPriority(priority string) (string, error) {
	switch p := strings.ToLower(strings.TrimSpace(priority)); p {
	case "":
		return TaskPriorityMedium, nil
	case TaskPriorityHigh, TaskPriorityMedium, TaskPriorityLow:
		return p, nil
	default:
		return "", fmt.Errorf("invalid task priority %q: supported values are high, medium, low", priority)
	}
}

const (
	// DefaultMassDeleteMinCount is the minimum deleted-file count for the
	// ratio-based mass delete guard.
	DefaultMassDeleteMinCount = 50
	// DefaultDirDeleteMinCount is the minimum file count of a directory whose
	// baseline files are all deleted in one run before the guard trips.
	DefaultDirDeleteMinCount = 10
)

func normalizeTaskDeleteGuard(t *SyncTask) {
	if t.MassDeleteMinCount <= 0 {
		t.MassDeleteMinCount = DefaultMassDeleteMinCount
	}
	if t.DirDeleteMinCount <= 0 {
		t.DirDeleteMinCount = DefaultDirDeleteMinCount
	}
}

// normalizeFullScanIntervalSec clamps a task-level full verification period.
// Zero means inherit the global full rescan interval.
func normalizeFullScanIntervalSec(sec int) int {
	if sec < 0 {
		return 0
	}
	if sec > 0 && sec < 10 {
		return 10
	}
	return sec
}

// LocalPathConflictKind identifies how a candidate task local_path conflicts with an existing task.
type LocalPathConflictKind string

const (
	PathConflictNone      LocalPathConflictKind = ""
	PathConflictDuplicate LocalPathConflictKind = "duplicate"
	PathConflictSubdir    LocalPathConflictKind = "subdir_of_synced_parent"
	PathConflictParent    LocalPathConflictKind = "parent_of_synced_subdir"
	// PathConflictModeExclusive marks an overlap with a task on another remote where
	// at least one task writes locally.
	PathConflictModeExclusive LocalPathConflictKind = "mode_exclusive"
)

const (
	TaskModeUploadOnly     = "upload_only"
	taskModeMirrorUpload   = "mirror_upload"
	taskModeMirrorDownload = "mirror_download"
)

// LocalPathConflictError is returned when a sync task's local_path duplicates or nests
// with an existing sync task's local_path on the same remote, or overlaps a task on
// another remote while either task writes locally.
type LocalPathConflictError struct {
	Kind           LocalPathConflictKind
	RemoteID       string
	CandidatePath  string
	ExistingTaskID string
	ExistingPath   string
	// ExistingKind is the geometric overlap (duplicate/subdir/parent) behind a
	// PathConflictModeExclusive error.
	ExistingKind LocalPathConflictKind
}

func (e *LocalPathConflictError) Error() string {
	switch e.Kind {
	case PathConflictModeExclusive:
		relation := "相同"
		switch e.ExistingKind {
		case PathConflictSubdir:
			relation = "位于其同步目录之下"
		case PathConflictParent:
			relation = "包含其同步目录"
		}
		return fmt.Sprintf("源目录「%s」与其他连接的任务目录「%s」%s，本地目录可由不同云盘的「仅上传」或「镜像上传」任务共用", e.CandidatePath, e.ExistingPath, relation)
	case PathConflictDuplicate:
		return fmt.Sprintf("当前网盘下源目录「%s」已存在同步任务，不能重复创建", e.ExistingPath)
	case PathConflictSubdir:
		return fmt.Sprintf("当前网盘下父目录「%s」已被同步，子目录「%s」禁止嵌套同步", e.ExistingPath, e.CandidatePath)
	case PathConflictParent:
		return fmt.Sprintf("当前网盘下子目录「%s」已被同步，父目录「%s」禁止嵌套同步，请先删除该子目录同步任务", e.ExistingPath, e.CandidatePath)
	default:
		return fmt.Sprintf("当前网盘下源目录「%s」与已有任务「%s」冲突", e.CandidatePath, e.ExistingPath)
	}
}

func (e *LocalPathConflictError) Unwrap() error {
	return ErrConflict
}

// NormalizeLocalPath returns a canonical cleaned local path string (empty if blank).
func NormalizeLocalPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	return filepath.Clean(trimmed)
}

func isStrictSubPath(child, parent string) bool {
	if child == "" || parent == "" || child == parent {
		return false
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// CheckLocalPathConflict checks whether candidate duplicates or nests with existing.
func CheckLocalPathConflict(candidate, existing string) LocalPathConflictKind {
	c := NormalizeLocalPath(candidate)
	e := NormalizeLocalPath(existing)
	if c == "" || e == "" {
		return PathConflictNone
	}
	if c == e {
		return PathConflictDuplicate
	}
	if isStrictSubPath(c, e) {
		return PathConflictSubdir
	}
	if isStrictSubPath(e, c) {
		return PathConflictParent
	}
	return PathConflictNone
}

// LocalPathOverlapAllowed reports whether two tasks on different remotes may have
// duplicate or nested local paths when the local tree is read-only for both tasks.
func LocalPathOverlapAllowed(modeA, modeB string) bool {
	modeA, modeB = strings.TrimSpace(modeA), strings.TrimSpace(modeB)
	return (modeA == TaskModeUploadOnly || modeA == taskModeMirrorUpload) &&
		(modeB == TaskModeUploadOnly || modeB == taskModeMirrorUpload)
}

// ClassifyTaskPathConflict applies the task overlap rules to a single existing task.
// Same remote: any duplicate or nesting conflicts. Different remote: overlap conflicts
// unless both are read-only locally; when checkCrossRemote is false the cross-remote rule is
// skipped so legacy tasks created before the rule can still be edited in place.
func ClassifyTaskPathConflict(candidatePath, candidateRemoteID, candidateMode, existingPath, existingRemoteID, existingMode string, checkCrossRemote bool) (kind, overlap LocalPathConflictKind) {
	overlap = CheckLocalPathConflict(candidatePath, existingPath)
	if overlap == PathConflictNone {
		return PathConflictNone, PathConflictNone
	}
	if strings.TrimSpace(candidateRemoteID) == strings.TrimSpace(existingRemoteID) {
		return overlap, overlap
	}
	if !checkCrossRemote || LocalPathOverlapAllowed(candidateMode, existingMode) {
		return PathConflictNone, PathConflictNone
	}
	return PathConflictModeExclusive, overlap
}

// ValidateTaskLocalPathTx verifies inside tx that candidatePath does not duplicate or nest
// with any existing sync task on the same remoteID (other than excludeTaskID), and, when
// checkCrossRemote is set, that it only overlaps tasks on other remotes if both tasks are
// read-only locally.
func ValidateTaskLocalPathTx(ctx context.Context, tx *sql.Tx, remoteID, candidatePath, mode, excludeTaskID string, checkCrossRemote bool) error {
	rid := strings.TrimSpace(remoteID)
	if rid == "" {
		return errors.New("关联网盘不能为空")
	}
	clean := NormalizeLocalPath(candidatePath)
	if clean == "" {
		return errors.New("源目录不能为空")
	}
	backup, err := readAutomaticBackupSettings(ctx, tx)
	if err != nil {
		return err
	}
	if backup.Enabled && CheckLocalPathConflict(clean, backup.Path) != PathConflictNone {
		return ErrBackupPathConflict
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, remote_id, local_path, mode FROM sync_tasks;`)
	if err != nil {
		return fmt.Errorf("query sync tasks for path validation: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id, existingRemoteID, existingPath, existingMode string
		if err := rows.Scan(&id, &existingRemoteID, &existingPath, &existingMode); err != nil {
			return fmt.Errorf("scan sync task path: %w", err)
		}
		if excludeTaskID != "" && id == excludeTaskID {
			continue
		}
		kind, overlap := ClassifyTaskPathConflict(clean, rid, mode, existingPath, existingRemoteID, existingMode, checkCrossRemote)
		if kind != PathConflictNone {
			return &LocalPathConflictError{
				Kind:           kind,
				RemoteID:       rid,
				CandidatePath:  clean,
				ExistingTaskID: id,
				ExistingPath:   NormalizeLocalPath(existingPath),
				ExistingKind:   overlap,
			}
		}
	}
	return rows.Err()
}

// Remote represents a configured cloud storage remote.
type Remote struct {
	ID                 string            `json:"id"`
	Revision           int64             `json:"-"`
	Name               string            `json:"name"`
	Driver             string            `json:"driver"` // webdav | quark | uc | pan123 | onedrive | gdrive
	Config             map[string]string `json:"config,omitempty"`
	ProxyURL           string            `json:"proxy_url"`
	CryptEnabled       bool              `json:"crypt_enabled"`
	CryptConfig        map[string]string `json:"crypt_config,omitempty"`
	RateLimitQPS       float64           `json:"rate_limit_qps"`
	PollingIntervalSec int               `json:"polling_interval_sec"`
	BandwidthUpKBps    int               `json:"bandwidth_up_kbps"`
	BandwidthDownKBps  int               `json:"bandwidth_down_kbps"`
	ScheduleEnabled    bool              `json:"schedule_enabled"`
	ScheduleGrid       [][]bool          `json:"schedule_grid,omitempty"`
	Status             string            `json:"status"`
	LastError          string            `json:"last_error"`
	CreatedAt          int64             `json:"created_at"`
	UpdatedAt          int64             `json:"updated_at"`
}

// SyncTask represents a sync job binding a local NAS path to a remote path.
// (RemoteID, LocalPath) is unique. Tasks on different remotes can share a local
// directory if they only upload from it.
type SyncTask struct {
	ID                  string   `json:"id"`
	RemoteID            string   `json:"remote_id"`
	LocalPath           string   `json:"local_path"`
	RemotePath          string   `json:"remote_path"`
	Priority            string   `json:"priority"`
	SortOrder           int      `json:"sort_order"` // Zero uses the legacy priority.
	Mode                string   `json:"mode"`
	ConflictPolicy      string   `json:"conflict_policy"`
	DeletePolicy        string   `json:"delete_policy"`
	IgnoreRules         []string `json:"ignore_rules"`
	ExcludedCategories  []string `json:"excluded_categories"`
	WatchEnabled        bool     `json:"watch_enabled"`
	ScanIntervalSec     int      `json:"scan_interval_sec"`
	DeltaIntervalSec    int      `json:"delta_interval_sec"`
	FullScanIntervalSec int      `json:"full_scan_interval_sec"`
	Concurrency         int      `json:"concurrency"`
	BandwidthUpKBps     int      `json:"bandwidth_up_kbps"`
	BandwidthDownKBps   int      `json:"bandwidth_down_kbps"`
	MinFileSizeBytes    int64    `json:"min_file_size_bytes"`
	MaxFileSizeBytes    int64    `json:"max_file_size_bytes"`
	MassDeleteThreshold float64  `json:"mass_delete_threshold"`
	MassDeleteMinCount  int      `json:"mass_delete_min_count"`
	DirDeleteMinCount   int      `json:"dir_delete_min_count"`
	// DeleteGuardDisabled turns off every deletion/overwrite confirmation guard for the task.
	DeleteGuardDisabled bool   `json:"delete_guard_disabled"`
	CompressionEnabled  bool   `json:"compression_enabled"`
	CompressionMode     string `json:"compression_mode"`
	CompressionLevel    int    `json:"compression_level"`
	NormalizeNFC        bool   `json:"normalize_nfc"`
	// RestorePending marks a task imported from a configuration backup that has not yet
	// completed its first clean full sync; deletions in that run require confirmation.
	RestorePending bool   `json:"restore_pending"`
	MirrorPending  bool   `json:"-"`
	Enabled        bool   `json:"enabled"`
	Status         string `json:"status"`
	LastError      string `json:"last_error"`
	LastSyncAt     int64  `json:"last_sync_at"`
	NextSyncAt     int64  `json:"next_sync_at"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`
}

// ValidateScheduleGrid validates that a schedule grid is a 7x24 boolean matrix
// (Mon=0..Sun=6, hour 0..23).
func ValidateScheduleGrid(grid [][]bool) error {
	if len(grid) != 7 {
		return fmt.Errorf("schedule_grid must have 7 rows, got %d", len(grid))
	}
	for i, row := range grid {
		if len(row) != 24 {
			return fmt.Errorf("schedule_grid row %d must have 24 columns, got %d", i, len(row))
		}
	}
	return nil
}

func encodeScheduleGrid(grid [][]bool) (string, error) {
	if len(grid) == 0 {
		return "", nil
	}
	if err := ValidateScheduleGrid(grid); err != nil {
		return "", err
	}
	raw, err := json.Marshal(grid)
	if err != nil {
		return "", fmt.Errorf("marshal schedule_grid: %w", err)
	}
	return string(raw), nil
}

func decodeScheduleGrid(raw string) ([][]bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var grid [][]bool
	if err := json.Unmarshal([]byte(trimmed), &grid); err != nil {
		return nil, fmt.Errorf("decode schedule_grid: %w", err)
	}
	if len(grid) == 0 {
		return nil, nil
	}
	if err := ValidateScheduleGrid(grid); err != nil {
		return nil, err
	}
	return grid, nil
}

// ConflictRecord tracks unresolved or resolved sync conflicts.
type ConflictRecord struct {
	ID                string `json:"id"`
	TaskID            string `json:"task_id"`
	RunID             string `json:"run_id"`
	RelPath           string `json:"rel_path"`
	ConflictType      string `json:"conflict_type"`
	ResolutionApplied string `json:"resolution_applied"`
	ConflictCopyPath  string `json:"conflict_copy_path"`
	LocalMetaJSON     string `json:"local_meta_json"`
	RemoteMetaJSON    string `json:"remote_meta_json"`
	FileVersionsJSON  string `json:"-"`
	Status            string `json:"status"`
	CreatedAt         int64  `json:"created_at"`
	ResolvedAt        int64  `json:"resolved_at"`
	Reason            string `json:"reason,omitempty"`
	Suggestion        string `json:"suggestion,omitempty"`
}

// TransferLog records individual file sync actions.
type TransferLog struct {
	ID         int64  `json:"id"`
	TaskID     string `json:"task_id"`
	RunID      string `json:"run_id"`
	ActionType string `json:"action_type"`
	RelPath    string `json:"rel_path"`
	TargetPath string `json:"target_path"`
	Bytes      int64  `json:"bytes"`
	DurationMs int64  `json:"duration_ms"`
	Status     string `json:"status"`
	ErrorMsg   string `json:"error_msg"`
	CreatedAt  int64  `json:"created_at"`
}

// MaskRemoteSecrets redacts sensitive credential fields before sending to UI.
func MaskRemoteSecrets(r Remote) Remote {
	mask := func(key, value string) string {
		if value != "" && IsRemoteSecretKey(key) {
			return "********"
		}
		return value
	}
	if len(r.Config) > 0 {
		masked := make(map[string]string, len(r.Config))
		for k, v := range r.Config {
			masked[k] = mask(k, v)
		}
		r.Config = masked
	}
	if len(r.CryptConfig) > 0 {
		masked := make(map[string]string, len(r.CryptConfig))
		for k, v := range r.CryptConfig {
			masked[k] = mask(k, v)
		}
		r.CryptConfig = masked
	}
	return r
}

// IsRemoteSecretKey identifies credentials stored in a remote configuration.
func IsRemoteSecretKey(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	switch key {
	case "auth_flow", "auth_mode", "token_expires_at", "captcha_token_expires_at", "password_obscured":
		return false
	case "pass", "passwd", "direct_link_key", "session", "session_key", "session_id", "master_key",
		"key_pem", "key_file_pass", "2fa", "user_finger", "device_sign", "sub",
		"key", "connection_string", "sas_url", "config_credentials", "library_key", "impersonate":
		return true
	}
	for _, part := range []string{"token", "secret", "password", "cookie", "api_key", "private_key", "auth"} {
		if strings.Contains(key, part) {
			return true
		}
	}
	return false
}

const appSettingsKey = "global"

// GetSettings loads global settings or returns defaults.
func (s *Store) GetSettings(ctx context.Context) (config.AppSettings, error) {
	settings := config.DefaultAppSettings()
	var raw string
	err := s.readDB.QueryRowContext(ctx, "SELECT value_json FROM app_settings WHERE key = ?;", appSettingsKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, nil
	}
	if err != nil {
		return settings, fmt.Errorf("query settings: %w", err)
	}
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return settings, fmt.Errorf("decode settings: %w", err)
	}
	if settings.FullRescanIntervalDays < 1 {
		settings.FullRescanIntervalDays = config.DefaultFullRescanIntervalDays
	} else if settings.FullRescanIntervalDays > 365 {
		settings.FullRescanIntervalDays = 365
	}
	if settings.LogRetentionMaxEntries < 5 {
		settings.LogRetentionMaxEntries = 100000
	} else if settings.LogRetentionMaxEntries > 100000 {
		settings.LogRetentionMaxEntries = 100000
	}
	settings.SyncFoldersPerRemote = min(max(1, settings.SyncFoldersPerRemote), config.MaxSyncFoldersPerRemote)
	settings.RemoteBatchSize = settings.EffectiveRemoteBatchSize()
	if settings.AuditIntervalDays < 0 {
		settings.AuditIntervalDays = 0
	} else if settings.AuditIntervalDays > 365 {
		settings.AuditIntervalDays = 365
	}
	if settings.HashlessAuditIntervalDays < 0 {
		settings.HashlessAuditIntervalDays = 0
	} else if settings.HashlessAuditIntervalDays > 365 {
		settings.HashlessAuditIntervalDays = 365
	}
	settings.HashlessAuditSamplePercent = config.NormalizeHashlessAuditSamplePercent(settings.HashlessAuditSamplePercent)
	settings.NormalizeWatchThresholds()
	settings.CategoryExtensions = filecategory.SanitizeCustomExtensions(settings.CategoryExtensions)
	return settings, nil
}

// SaveSettings persists global settings.
func (s *Store) SaveSettings(ctx context.Context, settings config.AppSettings) error {
	return saveSettings(ctx, s.writeDB, settings)
}

// SaveSettingsAndResetTasks persists global settings and, in the same
// transaction, clears the cached scan state of taskIDs whose effective ignore
// rules changed with them, so the next run rediscovers files from scratch.
func (s *Store) SaveSettingsAndResetTasks(ctx context.Context, settings config.AppSettings, taskIDs []string) error {
	if len(taskIDs) == 0 {
		return s.SaveSettings(ctx, settings)
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := saveSettingsAndResetTasksTx(ctx, tx, settings, taskIDs); err != nil {
		return err
	}
	return tx.Commit()
}

func saveSettings(ctx context.Context, db sqlExecer, settings config.AppSettings) error {
	settings.AuditIntervalDays = max(0, min(365, settings.AuditIntervalDays))
	settings.HashlessAuditIntervalDays = max(0, min(365, settings.HashlessAuditIntervalDays))
	settings.HashlessAuditSamplePercent = config.NormalizeHashlessAuditSamplePercent(settings.HashlessAuditSamplePercent)
	raw, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("encode settings: %w", err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO app_settings(key, value_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at;
	`, appSettingsKey, string(raw), time.Now().Unix())
	return err
}

func saveSettingsAndResetTasksTx(ctx context.Context, tx *sql.Tx, settings config.AppSettings, taskIDs []string) error {
	if err := saveSettings(ctx, tx, settings); err != nil {
		return err
	}
	for _, id := range taskIDs {
		// A changed category can bring previously excluded targets into mirror scope.
		if _, err := tx.ExecContext(ctx, `UPDATE sync_tasks SET mirror_pending = 1
			WHERE id = ? AND mode IN ('mirror_upload','mirror_download')`, id); err != nil {
			return err
		}
		if err := resetTaskScanStateTx(ctx, tx, id); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return nil
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// CreateRemote encrypts sensitive config fields and stores a remote.
func (s *Store) CreateRemote(ctx context.Context, cipher *config.Cipher, r Remote) error {
	return insertRemote(ctx, s.writeDB, cipher, r)
}

func insertRemote(ctx context.Context, db sqlExecer, cipher *config.Cipher, r Remote) error {
	now := time.Now().Unix()
	if r.CreatedAt == 0 {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	if r.Status == "" {
		r.Status = "ready"
	}
	if r.PollingIntervalSec < 10 || r.PollingIntervalSec > 86400 {
		r.PollingIntervalSec = config.DefaultPollingIntervalSec
	}
	if r.BandwidthUpKBps < 0 {
		r.BandwidthUpKBps = 0
	}
	if r.BandwidthDownKBps < 0 {
		r.BandwidthDownKBps = 0
	}
	if r.ScheduleEnabled && len(r.ScheduleGrid) == 0 {
		return errors.New("schedule_enabled requires a valid 7x24 schedule_grid")
	}
	schedGridJSON, err := encodeScheduleGrid(r.ScheduleGrid)
	if err != nil {
		return err
	}

	cfgBytes, err := json.Marshal(r.Config)
	if err != nil {
		return fmt.Errorf("marshal remote config: %w", err)
	}
	cfgEnc, err := cipher.Encrypt(cfgBytes)
	if err != nil {
		return fmt.Errorf("encrypt remote config: %w", err)
	}

	var cryptEnc []byte
	if r.CryptEnabled && len(r.CryptConfig) > 0 {
		cb, err := json.Marshal(r.CryptConfig)
		if err != nil {
			return fmt.Errorf("marshal crypt config: %w", err)
		}
		cryptEnc, err = cipher.Encrypt(cb)
		if err != nil {
			return fmt.Errorf("encrypt crypt config: %w", err)
		}
	}

	cryptFlag := 0
	if r.CryptEnabled {
		cryptFlag = 1
	}
	schedFlag := 0
	if r.ScheduleEnabled {
		schedFlag = 1
	}

	_, err = db.ExecContext(ctx, `
		INSERT INTO remotes(
			id, name, driver, config_enc, proxy_url, crypt_enabled, crypt_config_enc,
			rate_limit_qps, polling_interval_sec, bandwidth_up_kbps, bandwidth_down_kbps,
			schedule_enabled, schedule_grid_json,
			status, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`, r.ID, r.Name, r.Driver, cfgEnc, r.ProxyURL, cryptFlag, cryptEnc,
		r.RateLimitQPS, r.PollingIntervalSec, r.BandwidthUpKBps, r.BandwidthDownKBps,
		schedFlag, schedGridJSON,
		r.Status, r.LastError, r.CreatedAt, r.UpdatedAt)
	return err
}

// ListRemotes returns all configured remotes with decrypted configs (callers must mask before returning to UI).
func (s *Store) ListRemotes(ctx context.Context, cipher *config.Cipher) ([]Remote, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT id, name, driver, config_enc, proxy_url, crypt_enabled, crypt_config_enc,
		       rate_limit_qps, polling_interval_sec, bandwidth_up_kbps, bandwidth_down_kbps,
		       schedule_enabled, schedule_grid_json,
		       status, last_error, created_at, updated_at, config_revision
		FROM remotes ORDER BY created_at DESC;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make([]Remote, 0)
	for rows.Next() {
		var r Remote
		var cfgEnc, cryptEnc []byte
		var cryptFlag, schedFlag int
		var schedGridJSON string
		if err := rows.Scan(
			&r.ID, &r.Name, &r.Driver, &cfgEnc, &r.ProxyURL, &cryptFlag, &cryptEnc,
			&r.RateLimitQPS, &r.PollingIntervalSec, &r.BandwidthUpKBps, &r.BandwidthDownKBps,
			&schedFlag, &schedGridJSON,
			&r.Status, &r.LastError, &r.CreatedAt, &r.UpdatedAt, &r.Revision,
		); err != nil {
			return nil, err
		}
		if err := finalizeRemoteMetadata(&r, schedGridJSON, cryptFlag, schedFlag); err != nil {
			return nil, err
		}
		if len(cfgEnc) > 0 {
			plain, err := cipher.Decrypt(cfgEnc)
			if err != nil {
				return nil, fmt.Errorf("decrypt remote %s config: %w", r.ID, err)
			}
			if err := json.Unmarshal(plain, &r.Config); err != nil {
				return nil, fmt.Errorf("decode remote %s config: %w", r.ID, err)
			}
		}
		if len(cryptEnc) > 0 {
			plain, err := cipher.Decrypt(cryptEnc)
			if err != nil {
				return nil, fmt.Errorf("decrypt remote %s crypt config: %w", r.ID, err)
			}
			if err := json.Unmarshal(plain, &r.CryptConfig); err != nil {
				return nil, fmt.Errorf("decode remote %s crypt config: %w", r.ID, err)
			}
		}
		res = append(res, r)
	}
	return res, rows.Err()
}

// DeleteRemote deletes a remote if no sync tasks reference it.
func (s *Store) DeleteRemote(ctx context.Context, id string) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete remote %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sync_tasks WHERE remote_id = ?);", id).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return ErrConflict
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM remotes WHERE id = ?;", id)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// DeleteRemoteCascade deletes all child sync tasks (which cascade-delete trees, runs,
// actions, and conflicts) and the remote row inside a single transaction.
func (s *Store) DeleteRemoteCascade(ctx context.Context, id string) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete remote cascade %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT 1 FROM remotes WHERE id = ?;", id).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("check remote %s: %w", id, err)
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM sync_tasks WHERE remote_id = ?;", id); err != nil {
		return fmt.Errorf("delete child sync_tasks for remote %s: %w", id, err)
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM remotes WHERE id = ?;", id)
	if err != nil {
		return fmt.Errorf("delete remote %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete remote cascade %s: %w", id, err)
	}
	return nil
}

func applyMirrorTaskPolicies(t *SyncTask) bool {
	switch t.Mode {
	case taskModeMirrorUpload:
		t.ConflictPolicy = "local_wins"
		t.DeletePolicy = "propagate"
	case taskModeMirrorDownload:
		t.ConflictPolicy = "remote_wins"
		if t.DeletePolicy != "propagate" {
			t.DeletePolicy = "trash_local"
		}
	default:
		return false
	}
	return true
}

// CreateTask inserts a new sync task after validating overlapping local paths.
func (s *Store) CreateTask(ctx context.Context, t SyncTask) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := insertTaskTx(ctx, tx, t); err != nil {
		return err
	}
	return tx.Commit()
}

// normalizeTaskCommonDefaults applies validation-independent defaults and
// clamping shared by task creation and updates.
func normalizeTaskCommonDefaults(t *SyncTask) {
	if t.ConflictPolicy == "" {
		switch t.Mode {
		case "upload_only":
			t.ConflictPolicy = "local_wins"
		case "download_only":
			t.ConflictPolicy = "remote_wins"
		default:
			t.ConflictPolicy = "keep_both_rename_local"
		}
	}
	if t.DeletePolicy == "" {
		t.DeletePolicy = "propagate"
	}
	if t.BandwidthUpKBps < 0 {
		t.BandwidthUpKBps = 0
	}
	if t.BandwidthDownKBps < 0 {
		t.BandwidthDownKBps = 0
	}
	if t.ScanIntervalSec < 0 {
		t.ScanIntervalSec = 0
	} else if t.ScanIntervalSec > 0 && t.ScanIntervalSec < 10 {
		t.ScanIntervalSec = 10
	}
	if t.DeltaIntervalSec < 0 {
		t.DeltaIntervalSec = 0
	} else if t.DeltaIntervalSec > 0 && t.DeltaIntervalSec < 10 {
		t.DeltaIntervalSec = 10
	}
	if t.Concurrency <= 0 {
		t.Concurrency = 3
	}
	if t.MinFileSizeBytes < 0 {
		t.MinFileSizeBytes = 0
	}
	if t.MaxFileSizeBytes < 0 {
		t.MaxFileSizeBytes = 0
	}
	if t.MaxFileSizeBytes > 0 && t.MinFileSizeBytes > t.MaxFileSizeBytes {
		t.MinFileSizeBytes = t.MaxFileSizeBytes
	}
	if t.MassDeleteThreshold <= 0 {
		t.MassDeleteThreshold = 0.5
	}
	normalizeTaskDeleteGuard(t)
	t.FullScanIntervalSec = normalizeFullScanIntervalSec(t.FullScanIntervalSec)
	if t.IgnoreRules == nil {
		t.IgnoreRules = []string{}
	}
}

// insertTaskTx normalizes t, validates its local path against existing tasks, and inserts it.
func insertTaskTx(ctx context.Context, tx *sql.Tx, t SyncTask) error {
	t.RemoteID = strings.TrimSpace(t.RemoteID)
	t.LocalPath = NormalizeLocalPath(t.LocalPath)
	t.RemotePath = NormalizeRemotePath(t.RemotePath)
	if t.SortOrder < 0 {
		t.SortOrder = 0
	}
	if t.RemoteID == "" {
		return errors.New("关联网盘不能为空")
	}
	if t.LocalPath == "" {
		return errors.New("源目录不能为空")
	}
	priority, err := NormalizeTaskPriority(t.Priority)
	if err != nil {
		return err
	}
	t.Priority = priority
	compressionMode, compressionLevel, err := compression.Normalize(t.CompressionEnabled, t.CompressionMode, t.CompressionLevel)
	if err != nil {
		return err
	}
	t.CompressionMode, t.CompressionLevel = compressionMode, compressionLevel
	now := time.Now().Unix()
	if t.CreatedAt == 0 {
		t.CreatedAt = now
	}
	t.UpdatedAt = now
	if t.Status == "" {
		t.Status = "idle"
	}
	t.MirrorPending = applyMirrorTaskPolicies(&t)
	normalizeTaskCommonDefaults(&t)
	rulesJSON, err := json.Marshal(t.IgnoreRules)
	if err != nil {
		return err
	}
	categoriesJSON, err := encodeExcludedCategories(&t)
	if err != nil {
		return err
	}
	watchFlag, enabledFlag := 0, 0
	if t.WatchEnabled {
		watchFlag = 1
	}
	if t.Enabled {
		enabledFlag = 1
	}

	if err := ValidateTaskLocalPathTx(ctx, tx, t.RemoteID, t.LocalPath, t.Mode, "", true); err != nil {
		return err
	}
	if err := ValidateTaskRemotePathTx(ctx, tx, t.RemoteID, t.RemotePath, t.Mode, ""); err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO sync_tasks(
			id, remote_id, local_path, remote_path, mode,
			priority, conflict_policy, delete_policy, ignore_rules_json, excluded_categories_json, watch_enabled,
			scan_interval_sec, delta_interval_sec, full_scan_interval_sec, concurrency,
			bandwidth_up_kbps, bandwidth_down_kbps, min_file_size_bytes, max_file_size_bytes, mass_delete_threshold,
			mass_delete_min_count, dir_delete_min_count, delete_guard_disabled,
			compression_enabled, compression_mode, compression_level, normalize_nfc, restore_pending, mirror_pending,
			enabled, status, last_error, created_at, updated_at, sort_order
		) VALUES (
			?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?,
			COALESCE(NULLIF(?, 0), (SELECT COALESCE(NULLIF(MAX(sort_order), 0) + 1, 0) FROM sync_tasks WHERE remote_id = ?))
		);
	`,
		t.ID, t.RemoteID, t.LocalPath, t.RemotePath, t.Mode,
		t.Priority, t.ConflictPolicy, t.DeletePolicy, string(rulesJSON), categoriesJSON, watchFlag,
		t.ScanIntervalSec, t.DeltaIntervalSec, t.FullScanIntervalSec, t.Concurrency,
		t.BandwidthUpKBps, t.BandwidthDownKBps, t.MinFileSizeBytes, t.MaxFileSizeBytes, t.MassDeleteThreshold,
		t.MassDeleteMinCount, t.DirDeleteMinCount, boolToInt(t.DeleteGuardDisabled),
		boolToInt(t.CompressionEnabled), t.CompressionMode, t.CompressionLevel, boolToInt(t.NormalizeNFC), boolToInt(t.RestorePending), boolToInt(t.MirrorPending),
		enabledFlag, t.Status, t.LastError, t.CreatedAt, t.UpdatedAt, t.SortOrder, t.RemoteID,
	)
	return err
}

// ImportConfig inserts restored remotes and tasks, and optionally replaces global settings,
// in a single transaction so a failed import leaves no partial configuration behind.
func (s *Store) ImportConfig(ctx context.Context, cipher *config.Cipher, remotes []Remote, tasks []SyncTask, settings *config.AppSettings, resetTaskIDs []string) error {
	return s.ImportConfigWithNotifications(ctx, cipher, remotes, tasks, settings, resetTaskIDs, nil)
}

// ImportConfigWithNotifications inserts restored remotes and tasks, and optionally replaces
// global settings and v2 notification settings/channels, in a single transaction.
func (s *Store) ImportConfigWithNotifications(ctx context.Context, cipher *config.Cipher, remotes []Remote, tasks []SyncTask, settings *config.AppSettings, resetTaskIDs []string, notifBundle *NotificationBackupBundle) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin config import: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range remotes {
		if err := insertRemote(ctx, tx, cipher, r); err != nil {
			return fmt.Errorf("import remote %q: %w", r.Name, err)
		}
	}
	for _, t := range tasks {
		if err := insertTaskTx(ctx, tx, t); err != nil {
			return fmt.Errorf("import task %q: %w", t.LocalPath, err)
		}
	}
	if settings != nil {
		if err := saveSettingsAndResetTasksTx(ctx, tx, *settings, resetTaskIDs); err != nil {
			return fmt.Errorf("import settings: %w", err)
		}
	}
	if notifBundle != nil {
		if err := saveNotificationGlobalSettingsTx(ctx, tx, notifBundle.Global); err != nil {
			return fmt.Errorf("import notification global settings: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM notification_deliveries WHERE due_at > 0;`); err != nil {
			return fmt.Errorf("clear pending notification deliveries: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM notification_channels;`); err != nil {
			return fmt.Errorf("clear notification channels: %w", err)
		}
		for _, ch := range notifBundle.Channels {
			if err := insertNotificationChannelTx(ctx, tx, cipher, ch, false); err != nil {
				return fmt.Errorf("import notification channel %q: %w", ch.ID, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit config import: %w", err)
	}
	return nil
}

// ListTasks returns all sync tasks.
func (s *Store) ListTasks(ctx context.Context) ([]SyncTask, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT id, remote_id, local_path, remote_path, priority, sort_order, mode,
		       conflict_policy, delete_policy, ignore_rules_json, excluded_categories_json, watch_enabled,
		       scan_interval_sec, delta_interval_sec, full_scan_interval_sec, concurrency,
		       bandwidth_up_kbps, bandwidth_down_kbps, min_file_size_bytes, max_file_size_bytes, mass_delete_threshold,
		       mass_delete_min_count, dir_delete_min_count, delete_guard_disabled,
		       compression_enabled, compression_mode, compression_level, normalize_nfc, restore_pending, mirror_pending,
		       enabled, status, last_error, last_sync_at, next_sync_at, created_at, updated_at
		FROM sync_tasks ORDER BY created_at DESC;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make([]SyncTask, 0)
	for rows.Next() {
		var t SyncTask
		var rulesRaw, categoriesRaw string
		var watchFlag, enabledFlag, compressionFlag, normalizeNFCFlag, restoreFlag, mirrorFlag, deleteGuardFlag int
		if err := rows.Scan(
			&t.ID, &t.RemoteID, &t.LocalPath, &t.RemotePath, &t.Priority, &t.SortOrder, &t.Mode,
			&t.ConflictPolicy, &t.DeletePolicy, &rulesRaw, &categoriesRaw, &watchFlag,
			&t.ScanIntervalSec, &t.DeltaIntervalSec, &t.FullScanIntervalSec, &t.Concurrency,
			&t.BandwidthUpKBps, &t.BandwidthDownKBps, &t.MinFileSizeBytes, &t.MaxFileSizeBytes, &t.MassDeleteThreshold,
			&t.MassDeleteMinCount, &t.DirDeleteMinCount, &deleteGuardFlag,
			&compressionFlag, &t.CompressionMode, &t.CompressionLevel, &normalizeNFCFlag, &restoreFlag, &mirrorFlag,
			&enabledFlag, &t.Status, &t.LastError, &t.LastSyncAt, &t.NextSyncAt, &t.CreatedAt, &t.UpdatedAt,
		); err != nil {
			return nil, err
		}
		t.WatchEnabled = watchFlag == 1
		t.Enabled = enabledFlag == 1
		t.CompressionEnabled = compressionFlag == 1
		t.NormalizeNFC = normalizeNFCFlag == 1
		t.RestorePending = restoreFlag == 1
		t.MirrorPending = mirrorFlag == 1
		t.DeleteGuardDisabled = deleteGuardFlag == 1
		if err := json.Unmarshal([]byte(rulesRaw), &t.IgnoreRules); err != nil {
			return nil, fmt.Errorf("decode task %s ignore rules: %w", t.ID, err)
		}
		if t.IgnoreRules == nil {
			t.IgnoreRules = []string{}
		}
		t.ExcludedCategories = decodeExcludedCategories(categoriesRaw)
		res = append(res, t)
	}
	return res, rows.Err()
}

// ReorderTasks replaces the sync order for all tasks on a connection in one transaction.
func (s *Store) ReorderTasks(ctx context.Context, remoteID string, taskIDs []string) error {
	if len(taskIDs) == 0 {
		return ErrInvalidTaskOrder
	}
	seen := make(map[string]bool, len(taskIDs))
	for _, id := range taskIDs {
		if strings.TrimSpace(id) == "" || seen[id] {
			return ErrInvalidTaskOrder
		}
		seen[id] = true
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var taskCount int
	err = tx.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM sync_tasks WHERE remote_id = remotes.id)
		FROM remotes WHERE id = ?`, remoteID).Scan(&taskCount)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if taskCount != len(taskIDs) {
		return ErrConflict
	}

	stmt, err := tx.PrepareContext(ctx, `UPDATE sync_tasks SET sort_order = ? WHERE remote_id = ? AND id = ?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, id := range taskIDs {
		res, err := stmt.ExecContext(ctx, i+1, remoteID, id)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return ErrConflict
		}
	}
	return tx.Commit()
}

// DeleteTask deletes a sync task (cascading its trees, runs, actions, and conflicts).
func (s *Store) DeleteTask(ctx context.Context, id string) error {
	res, err := s.writeDB.ExecContext(ctx, "DELETE FROM sync_tasks WHERE id = ?;", id)
	if err != nil {
		return err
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

// ListConflicts returns conflict records filtered by optional status, taskID, and optional remoteID.
func (s *Store) ListConflicts(ctx context.Context, status, taskID string, limit int, remoteID ...string) ([]ConflictRecord, error) {
	var rid string
	if len(remoteID) > 0 {
		rid = strings.TrimSpace(remoteID[0])
	}
	page, err := s.SearchConflicts(ctx, ConflictFilter{Status: status, TaskID: taskID, RemoteID: rid, Limit: limit})
	return page.Items, err
}

type ConflictFilter struct {
	Status, TaskID, RemoteID, Query, BeforeID string
	BeforeCreatedAt                           int64
	Limit                                     int
}

type ConflictPage struct {
	Items         []ConflictRecord `json:"items"`
	NextID        string           `json:"next_id,omitempty"`
	NextCreatedAt int64            `json:"next_created_at,omitempty"`
}

func (s *Store) SearchConflicts(ctx context.Context, f ConflictFilter) (ConflictPage, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	query := `
		SELECT id, task_id, run_id, rel_path, conflict_type, resolution_applied,
		       conflict_copy_path, local_meta_json, remote_meta_json, status, created_at, resolved_at,
		       reason, suggestion
		FROM conflicts WHERE 1=1
	`
	args := make([]any, 0, 8)
	if f.Status != "" {
		query += " AND status = ?"
		args = append(args, f.Status)
	}
	if f.TaskID != "" {
		query += " AND task_id = ?"
		args = append(args, f.TaskID)
	}
	if rid := strings.TrimSpace(f.RemoteID); rid != "" {
		query += " AND task_id IN (SELECT id FROM sync_tasks WHERE remote_id = ?)"
		args = append(args, rid)
	}
	if text := strings.TrimSpace(f.Query); text != "" {
		pattern := "%" + escapeLikePattern(strings.ToLower(text)) + "%"
		query += ` AND (LOWER(rel_path) LIKE ? ESCAPE '\' OR LOWER(conflict_copy_path) LIKE ? ESCAPE '\')`
		args = append(args, pattern, pattern)
	}
	if f.BeforeID != "" {
		query += " AND (created_at, id) < (?, ?)"
		args = append(args, f.BeforeCreatedAt, f.BeforeID)
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ?;"
	args = append(args, f.Limit+1)

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return ConflictPage{}, err
	}
	defer rows.Close()

	page := ConflictPage{Items: make([]ConflictRecord, 0, f.Limit+1)}
	for rows.Next() {
		var c ConflictRecord
		if err := rows.Scan(
			&c.ID, &c.TaskID, &c.RunID, &c.RelPath, &c.ConflictType, &c.ResolutionApplied,
			&c.ConflictCopyPath, &c.LocalMetaJSON, &c.RemoteMetaJSON, &c.Status, &c.CreatedAt, &c.ResolvedAt,
			&c.Reason, &c.Suggestion,
		); err != nil {
			return ConflictPage{}, err
		}
		page.Items = append(page.Items, c)
	}
	if err := rows.Err(); err != nil {
		return ConflictPage{}, err
	}
	if len(page.Items) > f.Limit {
		page.Items = page.Items[:f.Limit]
		last := page.Items[len(page.Items)-1]
		page.NextID = last.ID
		page.NextCreatedAt = last.CreatedAt
	}
	return page, nil
}

// ListTransferLogs returns recent transfer logs.
func (s *Store) ListTransferLogs(ctx context.Context, taskID, status string, limit int) ([]TransferLog, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	query := `
		SELECT id, task_id, run_id, action_type, rel_path, target_path, bytes, duration_ms, status, error_msg, created_at
		FROM transfer_logs WHERE 1=1
	`
	args := make([]any, 0, 3)
	if taskID != "" {
		query += " AND task_id = ?"
		args = append(args, taskID)
	}
	if status != "" {
		query += " AND status = ?"
		args = append(args, status)
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ?;"
	args = append(args, limit)

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make([]TransferLog, 0, limit)
	for rows.Next() {
		var l TransferLog
		if err := rows.Scan(
			&l.ID, &l.TaskID, &l.RunID, &l.ActionType, &l.RelPath, &l.TargetPath,
			&l.Bytes, &l.DurationMs, &l.Status, &l.ErrorMsg, &l.CreatedAt,
		); err != nil {
			return nil, err
		}
		res = append(res, l)
	}
	return res, rows.Err()
}
