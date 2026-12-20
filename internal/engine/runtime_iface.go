package engine

import (
	"context"
	"errors"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Task status constants aligned with sync_tasks.status and WebSocket task.state events.
const (
	StatusIdle        = "idle"
	StatusScanning    = "scanning"
	StatusDiffing     = "diffing"
	StatusRunning     = "running"
	StatusPaused      = "paused"
	StatusCircuitOpen = "circuit_open"
	StatusError       = "error"
	StatusAuthExpired = "auth_expired"
)

// StatusQueued is a transient task status while waiting for a remote run slot.
const StatusQueued = "queued"

// Run status constants aligned with sync_runs.status.
const (
	RunStatusRunning     = "running"
	RunStatusSuccess     = "success"
	RunStatusPartial     = "partial"
	RunStatusFailed      = "failed"
	RunStatusCancelled   = "cancelled"
	RunStatusCircuitOpen = "circuit_open"
)

// Trigger type constants aligned with sync_runs.trigger_type.
const (
	TriggerManual    = "manual"
	TriggerResume    = "resume"
	TriggerSchedule  = "schedule"
	TriggerWatch     = "watch"
	TriggerDelta     = "delta"
	TriggerFileRetry = "file_retry"
)

// Sentinel errors returned by runtime scheduler operations.
var (
	ErrTaskAlreadyRunning = errors.New("sync task is already running")
	ErrTaskPaused         = errors.New("sync task is paused")
	ErrFileRetryBlocked   = errors.New("file retry is blocked until the task is rechecked")
)

// TaskSpec carries all configuration fields required by the runtime sync engine
// to execute a sync task without coupling internal/engine to internal/store.
type TaskSpec struct {
	ID             string `json:"id"`
	RemoteID       string `json:"remote_id"`
	RemoteRevision int64  `json:"-"`
	// RemoteDriver is the configured cloud driver; the scheduler uses it for
	// the pre-diff path compatibility precheck.
	RemoteDriver        string         `json:"-"`
	LocalPath           string         `json:"local_path"`
	LocalRootDev        uint64         `json:"-"`
	LocalRootIno        uint64         `json:"-"`
	LocalRootFsid       uint64         `json:"-"`
	RemotePath          string         `json:"remote_path"`
	Mode                SyncMode       `json:"mode"`
	Priority            string         `json:"priority"`
	SortOrder           int            `json:"sort_order"`
	ConflictPolicy      ConflictPolicy `json:"conflict_policy"`
	DeletePolicy        DeletePolicy   `json:"delete_policy"`
	IgnoreRules         []string       `json:"ignore_rules"`
	WatchEnabled        bool           `json:"watch_enabled"`
	ScanIntervalSec     int            `json:"scan_interval_sec"`
	DeltaIntervalSec    int            `json:"delta_interval_sec"`
	FullScanIntervalSec int            `json:"full_scan_interval_sec"`
	Concurrency         int            `json:"concurrency"`
	BandwidthUpKBps     int            `json:"bandwidth_up_kbps"`
	BandwidthDownKBps   int            `json:"bandwidth_down_kbps"`
	ScheduleEnabled     bool           `json:"schedule_enabled"`
	ScheduleGrid        [][]bool       `json:"schedule_grid,omitempty"`
	MinFileSizeBytes    int64          `json:"min_file_size_bytes"`
	MaxFileSizeBytes    int64          `json:"max_file_size_bytes"`
	MassDeleteThreshold float64        `json:"mass_delete_threshold"`
	MassDeleteMinCount  int            `json:"mass_delete_min_count"`
	DirDeleteMinCount   int            `json:"dir_delete_min_count"`
	DeleteGuardDisabled bool           `json:"delete_guard_disabled"`
	Enabled             bool           `json:"enabled"`
	Status              string         `json:"status"`
	CryptEnabled        bool           `json:"crypt_enabled"`
	CompressionEnabled  bool           `json:"compression_enabled"`
	CompressionMode     string         `json:"compression_mode"`
	CompressionLevel    int            `json:"compression_level"`
	NormalizeNFC        bool           `json:"normalize_nfc"`
	// RestorePending requires a clean full sync and confirmation of any deletion after import.
	RestorePending bool `json:"restore_pending"`
	MirrorPending  bool `json:"-"`
	SupportsDelta  bool `json:"-"`
	// RemoteHashAvailable is false when the connection's provider exposes no
	// per-file content hash, so scheduled sampling audits should protect it.
	RemoteHashAvailable bool `json:"-"`
	// PreferredHash seeds the remote's preferred content hash before the first run
	// opens the backend (corrected from the live backend on every run).
	PreferredHash  provider.HashAlgo `json:"-"`
	RemoteCursor   string            `json:"remote_cursor"`
	LastFullScanAt int64             `json:"last_full_scan_at,omitempty"`
	LastSyncAt     int64             `json:"last_sync_at,omitempty"`

	// StrictHashVerification is resolved from global settings and disables the
	// hashless create-create size+mtime fallback for this task.
	StrictHashVerification bool `json:"strict_hash_verification"`
}

// RunRecord captures summary metrics and status for a single sync execution pass.
type RunRecord struct {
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
	// LocalScanType is how the local tree was read (incremental | partial | full).
	LocalScanType   string `json:"local_scan_type"`
	LocalScanReason string `json:"local_scan_reason"`
}

// Local scan types recorded on each sync run.
const (
	LocalScanIncremental = "incremental" // cached tree plus individually tracked changed paths
	LocalScanPartial     = "partial"     // changed paths merged and rescanned per directory
	LocalScanFull        = "full"        // whole local tree walked
)

// TransferLogEntry represents a single executed file/dir operation for audit logging.
type TransferLogEntry struct {
	TaskID     string `json:"task_id"`
	RunID      string `json:"run_id"`
	ActionType string `json:"action_type"`
	RelPath    string `json:"rel_path"`
	TargetPath string `json:"target_path"`
	Bytes      int64  `json:"bytes"`
	DurationMs int64  `json:"duration_ms"`
	Status     string `json:"status"` // ok | failed | skipped
	ErrorMsg   string `json:"error_msg"`
	CreatedAt  int64  `json:"created_at"`
}

// ActionRecord represents a persisted planned/executed sync action in sync_actions.
type ActionRecord struct {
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
	ErrorMsg     string `json:"error_msg"`
	ProgressJSON string `json:"progress_json"`
}

// ActionQueueStore is an optional extension of StateStore for persisting per-action
// execution state and retries into SQLite sync_actions.
type ActionQueueStore interface {
	InsertSyncActions(ctx context.Context, runID, taskID string, actions []ActionRecord) ([]int64, error)
	UpdateSyncActionState(ctx context.Context, actionID int64, state, errMsg string) error
}

// ResumableAction is the persisted checkpoint of one unfinished multi-step action
// left behind by an interrupted sync run.
type ResumableAction struct {
	ID           int64  `json:"id"`
	RunID        string `json:"run_id"`
	Phase        int    `json:"phase"`
	ActionType   string `json:"action_type"`
	RelPath      string `json:"rel_path"`
	TargetPath   string `json:"target_path"`
	ProgressJSON string `json:"progress_json"`
}

// CompletedMoveTarget identifies a move action that already finished in an
// interrupted run so swap-cycle recovery knows which paths already hold live
// baseline rows.
type CompletedMoveTarget struct {
	ActionType string
	TargetPath string
}

// ActionProgressStore is an optional extension of StateStore for checkpointing
// step-level progress of multi-step actions and loading it after a restart.
type ActionProgressStore interface {
	CheckpointActionProgress(ctx context.Context, actionID int64, progressJSON string) error
	ListResumableActions(ctx context.Context, taskID string) ([]ResumableAction, error)
	ListCompletedMoveTargets(ctx context.Context, runID string) ([]CompletedMoveTarget, error)
	HasResumableActions(ctx context.Context, taskID string) (bool, error)
}

// ActionCommitStore is an optional extension of StateStore for atomically
// committing action execution results and deferring pending actions on cancel.
type ActionCommitStore interface {
	CommitActionResult(ctx context.Context, taskID string, actionID int64, baselineUpsert *BaselineEntry, baselineDelete string, log TransferLogEntry) error
	DeferPendingSyncActions(ctx context.Context, runID, reason string) error
}

// LocalTreeLoader is an optional extension of StateStore that loads the previously
// persisted tree_local snapshot so incremental watch/delta passes and cross-side
// content verification can reuse cached local entries and hashes.
type LocalTreeLoader interface {
	LoadLocalTree(ctx context.Context, taskID string) (map[string]LocalEntry, error)
}

// LocalSnapshotRecord is one raw shared local scan persisted across restarts.
type LocalSnapshotRecord struct {
	Key        string
	CreatedAt  int64
	Entries    []LocalEntry
	ReportJSON []byte
}

// LocalSnapshotStore is an optional extension of StateStore for persisting raw
// shared local scans. Persisted snapshots are only used behind the scheduler's
// restart safety gates.
type LocalSnapshotStore interface {
	SaveLocalSnapshot(ctx context.Context, record LocalSnapshotRecord) error
	LoadLocalSnapshot(ctx context.Context, key string) (LocalSnapshotRecord, bool, error)
	PruneLocalSnapshots(ctx context.Context, before int64, maxSnapshots int) error
}

// LocalSnapshotMetaStore is an optional extension that lets the scheduler
// reject an expired persisted snapshot before loading all of its entries.
type LocalSnapshotMetaStore interface {
	LoadLocalSnapshotMeta(ctx context.Context, key string) (createdAt int64, ok bool, err error)
}

// TreeDeltaStore is an optional extension of StateStore for persisting incremental
// tree_local and tree_remote changes (upserts + deletes) instead of rewriting the
// full persisted tree on every sync pass.
type TreeDeltaStore interface {
	ApplyLocalTreeDelta(ctx context.Context, taskID string, upserts []LocalEntry, deletes []string) error
	ApplyRemoteTreeDelta(ctx context.Context, taskID string, upserts []RemoteEntry, deletes []string) error
}

// FullRescanStore is an optional extension of StateStore for reading the global
// periodic full-rescan interval and persisting each task's last_full_scan_at timestamp.
type FullRescanStore interface {
	GlobalFullRescanInterval(ctx context.Context) time.Duration
	UpdateTaskLastFullScanAt(ctx context.Context, taskID string, ts int64) error
}

// WatchThresholdStore loads the saved local watch thresholds when the scheduler starts.
type WatchThresholdStore interface {
	GlobalWatchThresholds(ctx context.Context) (WatchThresholds, error)
}

// RestorePendingStore is an optional extension of StateStore that clears a task's
// restore_pending flag after its first clean full sync following a config import.
type RestorePendingStore interface {
	ClearTaskRestorePending(ctx context.Context, taskID string) error
}

type MirrorPendingStore interface {
	ClearTaskMirrorPending(ctx context.Context, taskID string) error
}

// SyncFolderLimitStore loads the saved per-remote limit when the scheduler is initialized.
type SyncFolderLimitStore interface {
	GlobalSyncFoldersPerRemote(ctx context.Context) (int, error)
}

type LocalRootStore interface {
	BindTaskLocalRoot(ctx context.Context, taskID string, dev, ino, fsid uint64) error
}

// ConflictBatchStore is an optional extension of StateStore for persisting detected
// conflicts in chunked transactions and reporting how many rows were newly inserted.
type ConflictBatchStore interface {
	RecordConflicts(ctx context.Context, taskID, runID string, conflicts []Conflict) (inserted int, firstInserted int, err error)
}

// StateStore abstracts SQLite persistence for the sync engine so internal/engine
// stays free of import cycles with internal/store or internal/api.
type StateStore interface {
	ListEnabledTasks(ctx context.Context) ([]TaskSpec, error)
	GetTaskSpec(ctx context.Context, taskID string) (TaskSpec, error)
	UpdateTaskStatus(ctx context.Context, taskID, status, lastError string) error
	UpdateTaskCursor(ctx context.Context, taskID, cursor string) error
	ResetTaskSyncState(ctx context.Context, taskID string) error
	MarkRemoteAuthExpired(ctx context.Context, remoteID, errMsg string) error
	LoadBaseline(ctx context.Context, taskID string) (map[string]BaselineEntry, error)
	BatchUpdateBaseline(ctx context.Context, taskID string, upserts []BaselineEntry, deletes []string) error
	ReplaceLocalTree(ctx context.Context, taskID string, entries map[string]LocalEntry) error
	LoadRemoteTree(ctx context.Context, taskID string) (map[string]RemoteEntry, error)
	ReplaceRemoteTree(ctx context.Context, taskID string, entries map[string]RemoteEntry) error
	CreateRun(ctx context.Context, run RunRecord) error
	// FinalizeRun atomically closes the run and updates the task if it still describes that run.
	FinalizeRun(ctx context.Context, run RunRecord, taskStatus, taskError string, nextSyncAt int64) (taskUpdated bool, err error)
	RecordConflict(ctx context.Context, taskID, runID string, c Conflict) error
	CommitFileBaseline(ctx context.Context, taskID string, upsert *BaselineEntry, deletePath string, log TransferLogEntry) error
	GlobalBandwidthLimits(ctx context.Context) (upKBps int, downKBps int)
}

// PathPrecheckLogStore is an optional StateStore extension used to persist
// per-path precheck skip records efficiently. When unavailable the scheduler
// falls back to CommitFileBaseline.
type PathPrecheckLogStore interface {
	AppendTransferLog(ctx context.Context, entry TransferLogEntry) error
}

// BackendOpener instantiates a provider.Backend scoped to remotePath for a remoteID.
type BackendOpener interface {
	OpenBackend(ctx context.Context, remoteID, remotePath string) (provider.Backend, bool /* cryptEnabled */, error)
}

// TaskBackendOpener optionally receives task-level compression settings when
// opening a backend. Implementations that do not support compression can keep
// implementing only BackendOpener.
type TaskBackendOpener interface {
	OpenTaskBackend(ctx context.Context, remoteID, remotePath string, compressionEnabled bool, compressionMode string, compressionLevel int) (provider.Backend, bool /* cryptEnabled */, error)
}

// EventSink broadcasts live sync events (transfer.snapshot, task.state, conflict.new,
// remote.alert, system.alert) to connected WebSocket clients.
type EventSink interface {
	Broadcast(eventType string, payload any)
}

// ActiveTransfer represents one currently active upload or download in flight.
type ActiveTransfer struct {
	TaskID     string `json:"task_id"`
	RelPath    string `json:"rel_path"`
	Direction  string `json:"direction"` // "upload" | "download"
	BytesDone  int64  `json:"bytes_done"`
	BytesTotal int64  `json:"bytes_total"`
	SpeedBPS   int64  `json:"speed_bps"`
	ETASec     int64  `json:"eta_sec"`
}

// TaskTransferProgress aggregates the planned and completed items for one
// task/direction batch. It lets the overview show whole-task progress instead
// of only individual in-flight files.
type TaskTransferProgress struct {
	TaskID     string `json:"task_id"`
	Direction  string `json:"direction"` // "upload" | "download"
	FilesDone  int    `json:"files_done"`
	FilesTotal int    `json:"files_total"`
	BytesDone  int64  `json:"bytes_done"`
	BytesTotal int64  `json:"bytes_total"`
}

// TaskScanProgress describes live remote scan or diff stage progress for a task.
type TaskScanProgress struct {
	TaskID    string `json:"task_id"`
	Phase     string `json:"phase"`
	Message   string `json:"message,omitempty"`
	Pages     int    `json:"pages,omitempty"`
	Dirs      int    `json:"dirs,omitempty"`
	Items     int    `json:"items,omitempty"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
}

// TransferSnapshot is the aggregate live bandwidth and active transfers payload
// served by GET /api/v1/transfers/active and pushed on WebSocket transfer.snapshot.
type TransferSnapshot struct {
	UploadBPS    int64                  `json:"upload_bps"`
	DownloadBPS  int64                  `json:"download_bps"`
	Transfers    []ActiveTransfer       `json:"transfers"`
	TaskProgress []TaskTransferProgress `json:"task_progress"`
	ScanProgress []TaskScanProgress     `json:"scan_progress,omitempty"`
}

// ProviderCapsFromBackend maps provider.Capabilities + crypt state into diff engine ProviderCaps.
func ProviderCapsFromBackend(caps provider.Capabilities, cryptEnabled bool) ProviderCaps {
	return ProviderCaps{
		HasFileID:            caps.HasFileID,
		SupportsServerMove:   caps.SupportsServerMove,
		SupportsSetModTime:   caps.SupportsSetModTime,
		ModTimeWindowSec:     1,
		CaseInsensitive:      caps.CaseInsensitive,
		CryptEnabled:         cryptEnabled,
		CompressionEnabled:   caps.CompressionEnabled,
		RemoteHashUnreliable: caps.RemoteHashUnreliable,
	}
}
