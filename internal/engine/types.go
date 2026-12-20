package engine

import (
	"path"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
)

// EntryType distinguishes regular files from directories.
type EntryType string

const (
	EntryFile EntryType = "file"
	EntryDir  EntryType = "dir"
)

// FileSizeFilter bounds file sizes in bytes. A zero bound disables that side
// of the check, so files smaller than MinBytes (including 0-byte files when
// MinBytes > 0) are marked skipped during scans.
type FileSizeFilter struct {
	MinBytes int64
	MaxBytes int64
}

// Excludes reports whether a file of size bytes is outside the configured range.
func (f FileSizeFilter) Excludes(size int64) bool {
	if f.MinBytes > 0 && size < f.MinBytes {
		return true
	}
	return f.MaxBytes > 0 && size > f.MaxBytes
}

// SyncMode defines the sync directionality of a task.
type SyncMode string

const (
	ModeUploadOnly     SyncMode = "upload_only"
	ModeDownloadOnly   SyncMode = "download_only"
	ModeBidirectional  SyncMode = "bidirectional"
	ModeMirrorUpload   SyncMode = "mirror_upload"
	ModeMirrorDownload SyncMode = "mirror_download"
)

func (mode SyncMode) IsMirror() bool {
	return mode == ModeMirrorUpload || mode == ModeMirrorDownload
}

func (mode SyncMode) IsDownload() bool {
	return mode == ModeDownloadOnly || mode == ModeMirrorDownload
}

func (mode SyncMode) Valid() bool {
	return mode == ModeUploadOnly || mode.IsDownload() || mode == ModeBidirectional || mode == ModeMirrorUpload
}

// ConflictPolicy controls how the diff engine resolves conflicts.
type ConflictPolicy string

const (
	ConflictKeepBothRenameLocal ConflictPolicy = "keep_both_rename_local"
	ConflictLocalWins           ConflictPolicy = "local_wins"
	ConflictRemoteWins          ConflictPolicy = "remote_wins"
	ConflictSkip                ConflictPolicy = "skip"
)

// DeletePolicy controls how deletions are propagated.
type DeletePolicy string

const (
	DeletePropagate  DeletePolicy = "propagate"
	DeleteTrashLocal DeletePolicy = "trash_local"
	DeleteIgnore     DeletePolicy = "ignore_delete"
)

// ConflictType categorizes a sync conflict.
type ConflictType string

const (
	ConflictTypeModifyModify ConflictType = "modify_modify"
	ConflictTypeCreateCreate ConflictType = "create_create"
	ConflictTypeModifyDelete ConflictType = "modify_delete"
	ConflictTypeTypeMismatch ConflictType = "type_mismatch"
	ConflictTypeMoveMove     ConflictType = "move_move"
	// ConflictTypePathQuarantine marks a remote path that a scan pass skipped
	// without treating it as deleted, because its on-cloud state was ambiguous.
	ConflictTypePathQuarantine ConflictType = "path_quarantine"
)

// PathIssueKind categorizes a remote path problem that quarantines a subtree
// for the current scan pass instead of aborting the whole sync task.
type PathIssueKind string

const (
	PathIssueNFCConflict    PathIssueKind = "nfc_conflict"
	PathIssueDuplicatePath  PathIssueKind = "duplicate_path"
	PathIssueUnresolvedSwap PathIssueKind = "unresolved_swap"
)

// PathIssue is a remote path (and its subtree) skipped by one scan pass. The
// scheduler passes RelPath to the diff as a quarantine root so the path is
// never interpreted as deleted and no upload/overwrite touches it.
type PathIssue struct {
	Kind          PathIssueKind `json:"kind"`
	RelPath       string        `json:"rel_path"`
	AffectedPaths []string      `json:"affected_paths,omitempty"`
	Reason        string        `json:"reason"`
	Suggestion    string        `json:"suggestion"`
}

// ActionPhase enforces the topological execution order.
type ActionPhase int

const (
	PhaseMkdir          ActionPhase = 10
	PhaseMove           ActionPhase = 20
	PhaseTransfer       ActionPhase = 30
	PhaseMirrorRemove   ActionPhase = 35
	PhaseMirrorMkdir    ActionPhase = 36
	PhaseMirrorTransfer ActionPhase = 37
	PhaseDeleteFile     ActionPhase = 40
	PhaseRmdir          ActionPhase = 50
)

// ActionType identifies an executable filesystem or remote storage operation.
type ActionType string

const (
	ActionMkdirLocal       ActionType = "mkdir_local"
	ActionMkdirRemote      ActionType = "mkdir_remote"
	ActionMoveLocal        ActionType = "move_local"
	ActionMoveRemote       ActionType = "move_remote"
	ActionUpload           ActionType = "upload"
	ActionDownload         ActionType = "download"
	ActionDeleteLocal      ActionType = "delete_local"
	ActionTrashLocal       ActionType = "trash_local"
	ActionDeleteRemote     ActionType = "delete_remote"
	ActionConflictKeepBoth ActionType = "conflict_keep_both"
)

// BaselineEntry represents the last known mutually-synced state of a path.
// Local and remote metadata are tracked independently so both plain and
// rclone crypt encrypted remotes work without cross-comparing plaintext and ciphertext.
type BaselineEntry struct {
	RelPath   string    `json:"rel_path"`
	EntryType EntryType `json:"entry_type"`

	// Local side metadata (plaintext).
	Size           int64  `json:"size"`
	LocalModTimeNs int64  `json:"local_mtime_ns"`
	LocalDev       uint64 `json:"local_dev"`
	LocalIno       uint64 `json:"local_ino"`
	LocalHashAlgo  string `json:"local_hash_algo,omitempty"`
	LocalHash      string `json:"local_hash,omitempty"`

	// Remote side metadata (ciphertext when CryptEnabled is true).
	RemoteID        string `json:"remote_id,omitempty"`
	RemoteSize      int64  `json:"remote_size"`
	RemoteModTimeNs int64  `json:"remote_mtime_ns"`
	RemoteHashAlgo  string `json:"remote_hash_algo,omitempty"`
	RemoteHash      string `json:"remote_hash,omitempty"`
	RemoteETag      string `json:"remote_etag,omitempty"`

	SyncedAt int64 `json:"synced_at,omitempty"`
}

// LocalEntry represents the currently scanned state of a local path.
type LocalEntry struct {
	RelPath      string    `json:"rel_path"`
	RawRelPath   string    `json:"raw_rel_path,omitempty"`
	EntryType    EntryType `json:"entry_type"`
	Size         int64     `json:"size"`
	ModTimeNs    int64     `json:"mtime_ns"`
	ChangeTimeNs int64     `json:"ctime_ns,omitempty"`
	Dev          uint64    `json:"dev"`
	Ino          uint64    `json:"ino"`
	HashAlgo     string    `json:"hash_algo,omitempty"`
	Hash         string    `json:"hash,omitempty"`
	SnapshotID   string    `json:"snapshot_id,omitempty"`
	Skipped      bool      `json:"-"`
}

// ActualPath returns the raw filesystem relative path when it differs from the
// NFC-normalized logical RelPath.
func (e LocalEntry) ActualPath() string {
	if e.RawRelPath != "" {
		return e.RawRelPath
	}
	return e.RelPath
}

// RemoteEntry represents the currently scanned state of a remote path.
type RemoteEntry struct {
	LogicalSize    int64     `json:"-"`
	HasLogicalSize bool      `json:"-"`
	RelPath        string    `json:"rel_path"`
	RawRelPath     string    `json:"raw_rel_path,omitempty"`
	EntryType      EntryType `json:"entry_type"`
	RemoteID       string    `json:"remote_id,omitempty"`
	RemoteParentID string    `json:"remote_parent_id,omitempty"`
	Size           int64     `json:"size"`
	ModTimeNs      int64     `json:"mtime_ns"`
	HashAlgo       string    `json:"hash_algo,omitempty"`
	Hash           string    `json:"hash,omitempty"`
	ETag           string    `json:"etag,omitempty"`
	Skipped        bool      `json:"-"`
	LogicalSHA256  string    `json:"-"`
}

// Size limits apply to the plaintext, while version comparisons use storage bytes.
func (e RemoteEntry) filterSize() int64 {
	if e.HasLogicalSize {
		return e.LogicalSize
	}
	return e.Size
}

// ActualPath returns the raw remote relative path when it differs from the
// NFC-normalized logical RelPath.
func (e RemoteEntry) ActualPath() string {
	if e.RawRelPath != "" {
		return e.RawRelPath
	}
	return e.RelPath
}

// ProviderCaps describes the storage backend capabilities relevant to diffing.
type ProviderCaps struct {
	HasFileID            bool  `json:"has_file_id"`
	SupportsServerMove   bool  `json:"supports_server_move"`
	SupportsSetModTime   bool  `json:"supports_set_mod_time"`
	ModTimeWindowSec     int64 `json:"mod_time_window_sec"`
	CaseInsensitive      bool  `json:"case_insensitive"`
	CryptEnabled         bool  `json:"crypt_enabled"`
	CompressionEnabled   bool  `json:"compression_enabled"`
	RemoteHashUnreliable bool  `json:"remote_hash_unreliable,omitempty"`
}

// ExecutorConfig configures optional runtime behavior for Executor.
type ExecutorConfig struct {
	// UploadResumeDir specifies a local directory for persisting cross-restart
	// multipart upload session state files. Empty disables upload resume persistence.
	UploadResumeDir string
}

// DiffOptions configures a single ComputeDiff run.
type DiffOptions struct {
	Mode                  SyncMode
	ConflictPolicy        ConflictPolicy
	DeletePolicy          DeletePolicy
	Caps                  ProviderCaps
	Ignore                *IgnoreMatcher
	MassDeleteMinCount    int     // default 50
	MassDeleteThreshold   float64 // default 0.5
	DirDeleteMinCount     int     // default 10; see wholeDirDeleteTrip
	BypassMassDeleteGuard bool    // set true only after explicit admin approval
	DisableDeleteGuards   bool    // task master switch: skip every deletion/overwrite guard

	// StrictHashVerification disables the hashless create-create size+mtime
	// fallback. Files that cannot be content-verified become conflicts for the
	// configured conflict policy instead of silently converging.
	StrictHashVerification bool
	MirrorPending          bool
	MirrorVerifiedFiles    map[string]bool

	// Quarantine lists logical paths (and implicitly their subtrees) whose
	// current remote state is ambiguous. Every side's entries under these roots
	// are excluded from classification so no delete or overwrite is planned.
	Quarantine map[string]string

	// SnapshotsPreFiltered indicates local and remote snapshots were produced
	// with the same ignore matcher, so they do not need to be filtered again.
	SnapshotsPreFiltered bool

	// BaselinePreFiltered indicates the baseline was already filtered with the
	// current ignore matcher and can be reused without another full copy.
	BaselinePreFiltered bool

	Now time.Time
}

// Action is a single planned operation emitted by ComputeDiff.
type Action struct {
	Phase      ActionPhase `json:"phase"`
	Type       ActionType  `json:"type"`
	RelPath    string      `json:"rel_path"`
	TargetPath string      `json:"target_path,omitempty"`
	EntryType  EntryType   `json:"entry_type"`
	Size       int64       `json:"size"`
	Overwrite  bool        `json:"overwrite,omitempty"`

	// IsTempMove is true for the first leg (src -> .opensync.tmp.*) of a
	// cycle-breaking swap or case-only 2-step rename. Executors should NOT commit
	// the temporary path to tree_baseline.
	IsTempMove bool `json:"is_temp_move,omitempty"`

	// FromTempMove is true for the final leg (.opensync.tmp.* -> dst) of a
	// cycle-breaking swap or case-only 2-step rename; OriginalSource carries the
	// logical source path so executors can reconcile baseline accurately.
	FromTempMove   bool   `json:"from_temp_move,omitempty"`
	OriginalSource string `json:"original_source,omitempty"`

	// LocalSideEntryType is populated on ActionConflictKeepBoth for type_mismatch
	// conflicts so the executor knows whether the local item being renamed to
	// TargetPath is a file or a directory tree.
	LocalSideEntryType  EntryType `json:"local_side_entry_type,omitempty"`
	RemoteSideEntryType EntryType `json:"remote_side_entry_type,omitempty"`
	// RemoteSize is populated on ActionConflictKeepBoth when the remote original
	// is materialized locally as part of the keep-both resolution.
	RemoteSize int64 `json:"remote_size,omitempty"`
}

// EntrySnapshot captures metadata at conflict detection time.
type EntrySnapshot struct {
	Dev          uint64    `json:"dev,omitempty"`
	Ino          uint64    `json:"ino,omitempty"`
	ChangeTimeNs int64     `json:"ctime_ns,omitempty"`
	Present      bool      `json:"present"`
	EntryType    EntryType `json:"entry_type,omitempty"`
	Size         int64     `json:"size,omitempty"`
	ModTimeNs    int64     `json:"mtime_ns,omitempty"`
	HashAlgo     string    `json:"hash_algo,omitempty"`
	Hash         string    `json:"hash,omitempty"`
	RemoteID     string    `json:"remote_id,omitempty"`
	ETag         string    `json:"etag,omitempty"`
}

// Conflict records a detected conflict and the policy resolution applied.
type Conflict struct {
	RelPath           string        `json:"rel_path"`
	ConflictType      ConflictType  `json:"conflict_type"`
	ResolutionApplied string        `json:"resolution_applied"`
	ConflictCopyPath  string        `json:"conflict_copy_path,omitempty"`
	LocalMeta         EntrySnapshot `json:"local_meta"`
	RemoteMeta        EntrySnapshot `json:"remote_meta"`
	// Reason and Suggestion explain path-level quarantine records so the
	// problem list can tell the user what happened and how to recover.
	Reason     string `json:"reason,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
}

// DiffResult is the complete, deterministic output of ComputeDiff.
type DiffResult struct {
	Actions   []Action   `json:"actions"`
	Conflicts []Conflict `json:"conflicts"`

	// BaselineUpdates and BaselineDeletes capture zero-transfer convergences
	// (e.g., Level 1 mtime-only drift, both sides identical, both sides deleted,
	// or both sides moved to the same target) that the executor should persist
	// to tree_baseline without performing file transfers.
	BaselineUpdates []BaselineEntry `json:"baseline_updates,omitempty"`
	BaselineDeletes []string        `json:"baseline_deletes,omitempty"`

	// CircuitOpen is true when the Mass Delete Guard trips. When true, the caller
	// MUST NOT execute Actions unless explicitly approved by an administrator.
	CircuitOpen       bool   `json:"circuit_open"`
	CircuitReason     string `json:"circuit_reason,omitempty"`
	LocalDeleteCount  int    `json:"local_delete_count"`
	RemoteDeleteCount int    `json:"remote_delete_count"`
	BaselineFileCount int    `json:"baseline_file_count"`
}

const (
	// TempPrefix is the reserved filename prefix for temporary downloads and swap legs.
	TempPrefix         = ".opensync.tmp."
	downloadTempPrefix = TempPrefix + "dl."
	swapTempPrefix     = TempPrefix + "swap."
	// TrashDir is the reserved local recycle directory for DeleteTrashLocal.
	TrashDir = fnos.TrashDirName
)

// NormalizeRelPath converts a relative path into canonical POSIX form with no
// leading or trailing slashes. Root or empty paths return "".
func NormalizeRelPath(p string) string {
	if p == "" || p == "." || p == "/" {
		return ""
	}
	if isCleanRelPath(p) {
		return p
	}
	cleaned := path.Clean("/" + p)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

// isCleanRelPath reports whether p is already a normalized POSIX relative path.
// It avoids the allocation performed by path.Clean for the overwhelmingly
// common case where scanner and database paths are already canonical.
func isCleanRelPath(p string) bool {
	if p == "" || p == "." || p == "/" {
		return false
	}
	if p[0] == '/' || p[len(p)-1] == '/' {
		return false
	}
	start := 0
	for i := 0; i <= len(p); i++ {
		if i < len(p) && p[i] != '/' {
			continue
		}
		segment := p[start:i]
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		start = i + 1
	}
	return true
}

// NormalizeRelPathNFC converts relPath to Unicode NFC when normalizeNFC is true.
func NormalizeRelPathNFC(relPath string, normalizeNFC bool) string {
	if !normalizeNFC || relPath == "" || norm.NFC.IsNormalString(relPath) {
		return relPath
	}
	return norm.NFC.String(relPath)
}

// isQuarantinedRelPath reports whether relPath is one of the quarantine roots
// or lives inside one of their subtrees. An empty root would quarantine the
// whole tree; callers use that only when the ambiguity covers the sync root.
func isQuarantinedRelPath(relPath string, quarantine map[string]string) bool {
	if len(quarantine) == 0 {
		return false
	}
	if _, ok := quarantine[relPath]; ok {
		return true
	}
	if hasMatchingAncestor(relPath, func(anc string) bool {
		_, ok := quarantine[anc]
		return ok
	}) {
		return true
	}
	_, ok := quarantine[""]
	return ok
}

// hasMatchingAncestor walks ancestors of a normalized POSIX relative path
// from deepest to shallowest without allocating a slice.
func hasMatchingAncestor(cleanRelPath string, match func(string) bool) bool {
	for i := strings.LastIndexByte(cleanRelPath, '/'); i >= 0; i = strings.LastIndexByte(cleanRelPath[:i], '/') {
		if match(cleanRelPath[:i]) {
			return true
		}
	}
	return false
}

func rawPathIfDiff(rawRelPath, logicalRelPath string) string {
	if rawRelPath != "" && rawRelPath != logicalRelPath {
		return rawRelPath
	}
	return ""
}

// ParentPath returns the POSIX parent relative path, or "" for root-level entries.
func ParentPath(relPath string) string {
	dir := path.Dir(relPath)
	if dir == "." || dir == "/" {
		return ""
	}
	return dir
}

// PathDepth returns the number of path segments (root-level "a.txt" => 1, "a/b.txt" => 2).
func PathDepth(relPath string) int {
	if relPath == "" {
		return 0
	}
	return strings.Count(relPath, "/") + 1
}

// AncestorDirs returns all ancestor directory paths from shallowest to deepest.
// For "a/b/c.txt", returns ["a", "a/b"].
func AncestorDirs(relPath string) []string {
	var dirs []string
	cur := ParentPath(relPath)
	for cur != "" {
		dirs = append(dirs, cur)
		cur = ParentPath(cur)
	}
	// Reverse to shallowest-first.
	for i, j := 0, len(dirs)-1; i < j; i, j = i+1, j-1 {
		dirs[i], dirs[j] = dirs[j], dirs[i]
	}
	return dirs
}
