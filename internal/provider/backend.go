package provider

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DriverType identifies a supported cloud storage backend.
type DriverType string

const (
	DriverWebDAV      DriverType = "webdav"
	DriverQuark       DriverType = "quark"
	DriverUC          DriverType = "uc"
	DriverPan123      DriverType = "pan123"
	DriverCloud189    DriverType = "cloud189"
	DriverCloud139    DriverType = "cloud139"
	DriverWopan       DriverType = "wopan"
	DriverPan115      DriverType = "pan115"
	DriverAliyunDrive DriverType = "aliyundrive"
	DriverBaiduPan    DriverType = "baidupan"
	DriverCtFile      DriverType = "ctfile"
	DriverHuaweiDrive DriverType = "huaweidrive"
	DriverWPS         DriverType = "wps"
	DriverXunlei      DriverType = "xunlei"
	DriverGuangYaPan  DriverType = "guangyapan"
	DriverPikPak      DriverType = "pikpak"
	DriverOneDrive    DriverType = "onedrive"
	DriverGDrive      DriverType = "gdrive"
	DriverDropbox     DriverType = "dropbox"
	DriverMega        DriverType = "mega"
	DriverPCloud      DriverType = "pcloud"
	DriverICloudDrive DriverType = "iclouddrive"
	DriverSFTP        DriverType = "sftp"
	DriverSMB         DriverType = "smb"
	DriverS3          DriverType = "s3"
	DriverBox         DriverType = "box"
	DriverAzureBlob   DriverType = "azureblob"
	DriverSeafile     DriverType = "seafile"
)

var supportedDrivers = [...]DriverType{
	DriverWebDAV,
	DriverQuark,
	DriverUC,
	DriverPan123,
	DriverCloud189,
	DriverCloud139,
	DriverWopan,
	DriverPan115,
	DriverAliyunDrive,
	DriverBaiduPan,
	DriverCtFile,
	DriverHuaweiDrive,
	DriverWPS,
	DriverXunlei,
	DriverGuangYaPan,
	DriverPikPak,
	DriverOneDrive,
	DriverGDrive,
	DriverDropbox,
	DriverMega,
	DriverPCloud,
	DriverICloudDrive,
	DriverSFTP,
	DriverSMB,
	DriverS3,
	DriverBox,
	DriverAzureBlob,
	DriverSeafile,
}

// SupportedDrivers returns a fresh slice containing every supported driver type.
func SupportedDrivers() []DriverType {
	out := make([]DriverType, len(supportedDrivers))
	copy(out, supportedDrivers[:])
	return out
}

// Valid reports whether d is a recognized driver type.
func (d DriverType) Valid() bool {
	switch d {
	case DriverWebDAV, DriverQuark, DriverUC, DriverPan123,
		DriverCloud189, DriverCloud139, DriverWopan, DriverPan115, DriverAliyunDrive, DriverBaiduPan, DriverCtFile,
		DriverHuaweiDrive, DriverWPS, DriverXunlei, DriverPikPak, DriverOneDrive, DriverGDrive,
		DriverGuangYaPan,
		DriverDropbox, DriverMega, DriverPCloud, DriverICloudDrive,
		DriverSFTP, DriverSMB, DriverS3, DriverBox, DriverAzureBlob, DriverSeafile:
		return true
	default:
		return false
	}
}

// ParseDriverType normalizes and validates a driver name.
func ParseDriverType(s string) (DriverType, error) {
	d := DriverType(strings.ToLower(strings.TrimSpace(s)))
	if !d.Valid() {
		return "", fmt.Errorf("unsupported storage driver: %q", s)
	}
	return d, nil
}

// HashAlgo represents a content hash algorithm supported by a backend.
type HashAlgo string

const (
	HashNone     HashAlgo = "none"
	HashMD5      HashAlgo = "md5"
	HashSHA1     HashAlgo = "sha1"
	HashSHA256   HashAlgo = "sha256"
	HashQuickXor HashAlgo = "quickxor"
	HashDropbox  HashAlgo = "dropbox"
)

// Sentinel errors returned by storage providers for consistent engine classification.
var (
	ErrAuthExpired            = errors.New("provider authentication expired or invalid")
	ErrRateLimited            = errors.New("provider rate limited")
	ErrQuotaExceeded          = errors.New("provider quota exceeded")
	ErrPermissionDenied       = errors.New("provider permission denied")
	ErrNotFound               = errors.New("remote entry not found")
	ErrCursorExpired          = errors.New("delta cursor expired")
	ErrUnsupported            = errors.New("operation unsupported by provider")
	ErrRecoveryRequired       = errors.New("remote operation requires recovery before retrying")
	ErrInvalidS3Config        = errors.New("invalid S3 configuration")
	ErrInvalidBoxConfig       = errors.New("invalid Box configuration")
	ErrInvalidAzureBlobConfig = errors.New("invalid Azure Blob configuration")
	ErrInvalidSeafileConfig   = errors.New("invalid Seafile configuration")
)

// RateLimitError wraps ErrRateLimited with optional Retry-After metadata.
type RateLimitError struct {
	RetryAfter time.Duration
	Message    string
}

func (e *RateLimitError) Error() string {
	if e.Message != "" {
		if e.RetryAfter > 0 {
			return fmt.Sprintf("%s (retry after %s): %s", ErrRateLimited, e.RetryAfter, e.Message)
		}
		return fmt.Sprintf("%s: %s", ErrRateLimited, e.Message)
	}
	if e.RetryAfter > 0 {
		return fmt.Sprintf("%s (retry after %s)", ErrRateLimited, e.RetryAfter)
	}
	return ErrRateLimited.Error()
}

func (e *RateLimitError) Unwrap() error {
	return ErrRateLimited
}

// Capabilities describes behavioral properties of a storage provider.
// DirChangeTokenKind names a per-directory metadata token that changes whenever
// the directory's subtree changes. Scanners may reuse a cached subtree when the
// token of a directory is unchanged instead of re-listing it.
type DirChangeTokenKind string

const (
	// DirChangeTokenNone disables cached directory reuse; every directory is
	// listed on each scan.
	DirChangeTokenNone DirChangeTokenKind = ""
	// DirChangeTokenModTime compares the directory's modification timestamp.
	DirChangeTokenModTime DirChangeTokenKind = "mtime"
	// DirChangeTokenETag compares the directory's ETag.
	DirChangeTokenETag DirChangeTokenKind = "etag"
)

type Capabilities struct {
	HasFileID           bool     `json:"has_file_id"`
	SupportsServerMove  bool     `json:"supports_server_move"`
	SupportsDelta       bool     `json:"supports_delta"`
	SupportsSetModTime  bool     `json:"supports_set_mod_time"`
	PreferredHash       HashAlgo `json:"preferred_hash"`
	CaseInsensitive     bool     `json:"case_insensitive"`
	AllowsDuplicateName bool     `json:"allows_duplicate_name"`
	DefaultConcurrency  int      `json:"default_concurrency"`
	DefaultQPS          float64  `json:"default_qps"`
	CompressionEnabled  bool     `json:"compression_enabled"`
	// SupportsMultipartUpload indicates whether large uploads use separate parts.
	SupportsMultipartUpload bool `json:"supports_multipart_upload"`
	// SupportsUploadResume indicates whether uploads can use persisted part state.
	SupportsUploadResume bool `json:"supports_upload_resume"`
	// SupportsRapidUpload indicates whether the backend can skip uploading bytes
	// when the server already has matching content hashes.
	SupportsRapidUpload bool `json:"supports_rapid_upload"`
	// RemoteHashUnreliable reports that per-file hashes returned by the remote
	// (such as Baidu Netdisk multipart MD5) may not equal the raw file content
	// hash, even though they remain usable as opaque remote version markers.
	RemoteHashUnreliable bool `json:"remote_hash_unreliable,omitempty"`

	// DirChangeToken declares which directory metadata token is reliable for
	// change detection. Providers must only set this when the token changes for
	// any mutation anywhere below the directory; otherwise a cached subtree can
	// hide remote changes and the provider must keep DirChangeTokenNone.
	DirChangeToken DirChangeTokenKind `json:"dir_change_token,omitempty"`
}

// HasContentHash reports whether the provider exposes per-file content hashes.
// Hashless providers (WebDAV, SFTP, SMB, several cloud drives) must compare
// bytes out of band to detect same-size/same-mtime content replacement.
func (c Capabilities) HasContentHash() bool {
	return c.PreferredHash != "" && c.PreferredHash != HashNone
}

// DefaultCapabilities returns the baseline capabilities for a given driver.
//
// No built-in driver currently declares DirChangeToken: WebDAV/SFTP/SMB
// directory mtimes only track direct entry changes, so reusing cached subtrees
// could hide remote content edits. Providers (or test doubles) that can
// guarantee a subtree-coherent token opt in explicitly.
func DefaultCapabilities(driver DriverType) Capabilities {
	switch driver {
	case DriverWebDAV:
		return Capabilities{
			HasFileID:           false,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashNone,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          0,
		}
	case DriverOneDrive:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       true,
			SupportsSetModTime:  true,
			PreferredHash:       HashQuickXor,
			CaseInsensitive:     true,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          0,

			SupportsMultipartUpload: true,
		}
	case DriverGDrive:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       true,
			SupportsSetModTime:  true,
			PreferredHash:       HashMD5,
			CaseInsensitive:     false,
			AllowsDuplicateName: true,
			DefaultConcurrency:  3,
			DefaultQPS:          0,

			SupportsMultipartUpload: true,
		}
	case DriverDropbox:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  true,
			PreferredHash:       HashDropbox,
			CaseInsensitive:     true,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          0,

			SupportsMultipartUpload: true,
		}
	case DriverMega:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashNone,
			CaseInsensitive:     false,
			AllowsDuplicateName: true,
			DefaultConcurrency:  2,
			DefaultQPS:          0,

			SupportsMultipartUpload: true,
		}
	case DriverPCloud:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  true,
			PreferredHash:       HashMD5,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          0,
		}
	case DriverICloudDrive:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  true,
			PreferredHash:       HashNone,
			CaseInsensitive:     true,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          0,
		}
	case DriverQuark, DriverUC:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashMD5,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  2,
			DefaultQPS:          2.0,

			SupportsMultipartUpload: true,
			SupportsUploadResume:    true,
			SupportsRapidUpload:     true,
		}
	case DriverPan123:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashMD5,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          3.0,

			SupportsMultipartUpload: true,
			SupportsUploadResume:    true,
			SupportsRapidUpload:     true,
		}
	case DriverCloud189:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashMD5,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          3.0,

			SupportsMultipartUpload: true,
			SupportsRapidUpload:     true,
		}
	case DriverCloud139:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashSHA256,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          3.0,

			SupportsMultipartUpload: true,
			SupportsUploadResume:    true,
			SupportsRapidUpload:     true,
		}
	case DriverPan115:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashSHA1,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  2,
			DefaultQPS:          1.5,

			SupportsMultipartUpload: true,
			SupportsRapidUpload:     true,
		}
	case DriverWopan:
		return Capabilities{
			HasFileID:          true,
			SupportsServerMove: true,
			PreferredHash:      HashNone,
			DefaultConcurrency: 2,
			DefaultQPS:         3.0,

			SupportsMultipartUpload: true,
		}
	case DriverAliyunDrive:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashSHA1,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  2,
			DefaultQPS:          3.0,

			SupportsMultipartUpload: true,
			SupportsUploadResume:    true,
			SupportsRapidUpload:     true,
		}
	case DriverBaiduPan:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashMD5,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          3.0,

			SupportsMultipartUpload: true,
			SupportsUploadResume:    true,
			SupportsRapidUpload:     true,
			RemoteHashUnreliable:    true,
		}
	case DriverCtFile:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashMD5,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          3.0,
			SupportsRapidUpload: true,
		}
	case DriverHuaweiDrive:
		return Capabilities{
			HasFileID:          true,
			SupportsServerMove: true,
			SupportsDelta:      true,
			PreferredHash:      HashSHA256,
			DefaultConcurrency: 2,
			DefaultQPS:         3.0,

			SupportsMultipartUpload: true,
			SupportsUploadResume:    true,
		}
	case DriverWPS:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashNone,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  2,
			DefaultQPS:          3.0,
		}
	case DriverXunlei:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashNone,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          3.0,

			SupportsMultipartUpload: true,
			SupportsRapidUpload:     true,
		}
	case DriverGuangYaPan:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashNone,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          2.0,

			SupportsMultipartUpload: true,
			SupportsRapidUpload:     true,
		}
	case DriverPikPak:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashMD5,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          3.0,

			SupportsMultipartUpload: true,
			SupportsUploadResume:    true,
			SupportsRapidUpload:     true,
		}
	case DriverSFTP:
		return Capabilities{
			HasFileID:           false,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  true,
			PreferredHash:       HashNone,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          0,
		}
	case DriverSMB:
		return Capabilities{
			HasFileID:           false,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  true,
			PreferredHash:       HashNone,
			CaseInsensitive:     true,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          0,
		}
	case DriverS3:
		return Capabilities{
			HasFileID:           false,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashMD5,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          0,

			SupportsMultipartUpload: true,
			SupportsUploadResume:    true,
		}
	case DriverBox:
		return Capabilities{
			HasFileID:           true,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  true,
			PreferredHash:       HashSHA1,
			CaseInsensitive:     true,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          0,

			SupportsMultipartUpload: true,
		}
	case DriverAzureBlob:
		return Capabilities{
			HasFileID: false,
			// Azure Blob has no native Move/DirMove. The adapter implements
			// moves as server-side Copy followed by Delete for plain remotes.
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  true,
			PreferredHash:       HashMD5,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          0,

			SupportsMultipartUpload: true,
		}
	case DriverSeafile:
		return Capabilities{
			HasFileID:           false,
			SupportsServerMove:  true,
			SupportsDelta:       false,
			SupportsSetModTime:  false,
			PreferredHash:       HashNone,
			CaseInsensitive:     false,
			AllowsDuplicateName: false,
			DefaultConcurrency:  3,
			DefaultQPS:          0,
		}
	default:
		return Capabilities{
			PreferredHash:      HashNone,
			DefaultConcurrency: 1,
		}
	}
}

type uploadResumePathCtxKey struct{}

// WithUploadResumePath returns a derived context carrying a deterministic local
// state file path that multipart-capable backends can use
// to persist completed upload parts and resume seamlessly across restarts.
func WithUploadResumePath(ctx context.Context, statePath string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(statePath)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, uploadResumePathCtxKey{}, trimmed)
}

// UploadResumePathFromContext extracts the upload resume state file path attached
// via WithUploadResumePath, or "" when upload resume persistence is disabled.
func UploadResumePathFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(uploadResumePathCtxKey{}).(string)
	return strings.TrimSpace(v)
}

// UploadSource is optionally implemented by upload readers (such as the sync
// engine's throttled upload stream) so providers that perform local pre-upload
// hashing (e.g. Quark/123Pan rapid upload) can hash directly at disk speed
// without consuming network bandwidth tokens or skewing transfer progress.
type UploadSource interface {
	UnthrottledReaderAt() io.ReaderAt
	ThrottleBytes(ctx context.Context, n int) error
	ReportProgress(delta int64)
}

// ContentHashRecorder is optionally implemented by upload readers so backends
// that bypass streaming Read via UploadSource.UnthrottledReaderAt can report
// the actual local content hash they already computed during upload.
type ContentHashRecorder interface {
	RecordContentHash(algo HashAlgo, sum string)
}

// RemoteEntry represents metadata for a file or directory on a remote provider.
type RemoteEntry struct {
	LogicalSize    int64     `json:"-"`
	HasLogicalSize bool      `json:"-"`
	RemoteID       string    `json:"remote_id,omitempty"`
	ParentID       string    `json:"parent_id,omitempty"`
	Name           string    `json:"name"`
	RelPath        string    `json:"rel_path"`
	IsDir          bool      `json:"is_dir"`
	Size           int64     `json:"size"`
	ModTime        time.Time `json:"mod_time"`
	HashAlgo       HashAlgo  `json:"hash_algo,omitempty"`
	Hash           string    `json:"hash,omitempty"`
	ETag           string    `json:"etag,omitempty"`
	MimeType       string    `json:"mime_type,omitempty"`
}

// ValidRelativePath validates a non-root storage path without changing any name.
func ValidRelativePath(p string) bool {
	return p != "." && fs.ValidPath(p) && !strings.ContainsAny(p, "\\\x00")
}

// ValidTaskRoot accepts root or a path with optional surrounding slash separators.
func ValidTaskRoot(p string) bool {
	return p == "" || p == "/" || ValidRelativePath(strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/"))
}

// ValidSMBTaskRoot requires the first path segment to name an SMB share.
// The share's existence is verified separately against the server.
func ValidSMBTaskRoot(p string) bool {
	if !ValidTaskRoot(p) {
		return false
	}
	clean := strings.Trim(strings.TrimSpace(p), "/")
	return clean != ""
}

// DeltaChange represents an incremental change returned by Delta/Changes APIs.
type DeltaChange struct {
	RemoteID  string    `json:"remote_id,omitempty"`
	ParentID  string    `json:"parent_id,omitempty"`
	Name      string    `json:"name,omitempty"`
	RelPath   string    `json:"rel_path,omitempty"`
	EntryType string    `json:"entry_type"` // "file" | "dir"
	Deleted   bool      `json:"deleted"`
	Size      int64     `json:"size"`
	ModTime   time.Time `json:"mod_time"`
	HashAlgo  HashAlgo  `json:"hash_algo,omitempty"`
	Hash      string    `json:"hash,omitempty"`
	ETag      string    `json:"etag,omitempty"`
}

// OAuthToken holds OAuth 2.0 credentials for cloud providers such as OneDrive and Google Drive.
type OAuthToken struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	ExpiresIn    int       `json:"expires_in,omitempty"`
	Expiry       time.Time `json:"expiry,omitempty"`
}

// DeltaCursorInitializer optionally obtains a starting delta cursor positioned
// at the current remote state without enumerating existing items. Callers that
// immediately run a full BFS use this to avoid walking the remote tree twice.
type DeltaCursorInitializer interface {
	InitDeltaCursor(ctx context.Context) (cursor string, err error)
}

// Backend defines the unified storage abstraction over all cloud providers.
type Backend interface {
	Capabilities() Capabilities
	List(ctx context.Context, remotePath string) ([]RemoteEntry, error)
	Stat(ctx context.Context, remotePath string) (RemoteEntry, error)
	Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (RemoteEntry, error)
	Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error)
	Mkdir(ctx context.Context, remotePath string) (RemoteEntry, error)
	Delete(ctx context.Context, remotePath string) error
	Move(ctx context.Context, srcPath, dstPath string) error
	DeltaList(ctx context.Context, cursor string) (changes []DeltaChange, nextCursor string, resetRequired bool, err error)
	TestConnection(ctx context.Context) error
	Close() error
}

// DirectoryCopier optionally copies a file or directory into another directory on the same backend.
type DirectoryCopier interface {
	Copy(ctx context.Context, srcPath, dstDir string) error
}

// ValidateProxySetting checks whether a setting can be used by provider transports.
func ValidateProxySetting(raw string) error {
	_, err := parseProxySetting(strings.TrimSpace(raw))
	return err
}

func parseProxySetting(raw string) (*url.URL, error) {
	if raw == "" || strings.EqualFold(raw, "direct") {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL %q: %w", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q: must be http, https, socks5, socks5h, or direct", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("invalid proxy URL %q: missing host", raw)
	}
	return u, nil
}

// HTTPClientOptions configures an isolated provider HTTP client.
type HTTPClientOptions struct {
	ProxyURL           string
	InsecureSkipVerify bool
	Timeout            time.Duration
	DisableHTTP2       bool
}

// NewHTTPClientWithOptions creates an isolated *http.Client with optional proxy,
// TLS, timeout, and HTTP/2 settings. ProxyURL accepts:
//   - "" (empty): inherits system environment proxy settings (http.ProxyFromEnvironment)
//   - "direct": disables all proxies including environment variables
//   - "http://...", "https://...", "socks5://...", "socks5h://...": routes through the specified proxy
func NewHTTPClientWithOptions(opts HTTPClientOptions) (*http.Client, error) {
	raw := strings.TrimSpace(opts.ProxyURL)
	proxy, err := parseProxySetting(raw)
	if err != nil {
		return nil, err
	}
	baseTransport, ok := http.DefaultTransport.(*http.Transport)
	var transport *http.Transport
	if ok && baseTransport != nil {
		transport = baseTransport.Clone()
	} else {
		transport = &http.Transport{
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          100,
		}
	}

	switch {
	case raw == "":
		transport.Proxy = http.ProxyFromEnvironment
	case proxy == nil:
		transport.Proxy = nil
	default:
		transport.Proxy = http.ProxyURL(proxy)
	}

	if opts.InsecureSkipVerify {
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		}
		transport.TLSClientConfig.InsecureSkipVerify = true
	}
	if opts.DisableHTTP2 {
		transport.ForceAttemptHTTP2 = false
		transport.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	}

	return &http.Client{
		Transport: transport,
		Timeout:   opts.Timeout,
	}, nil
}

// NewHTTPClient creates an isolated *http.Client with optional proxy and TLS settings.
func NewHTTPClient(proxyURL string, insecureSkipVerify bool, timeout time.Duration) (*http.Client, error) {
	return NewHTTPClientWithOptions(HTTPClientOptions{
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecureSkipVerify,
		Timeout:            timeout,
	})
}

// ValidateOneDriveFilename checks whether a single path component (file or folder name)
// satisfies Microsoft OneDrive naming restrictions.
func ValidateOneDriveFilename(name string) error {
	if v := NamingRulesFor(DriverOneDrive).ValidateComponent(name); v != nil {
		return errors.New(v.Reason)
	}
	return nil
}

const (
	googleAppsMimePrefix   = "application/vnd.google-apps."
	googleAppsFolderMime   = "application/vnd.google-apps.folder"
	googleAppsShortcutMime = "application/vnd.google-apps.shortcut"
)

// IsGoogleVirtualDoc reports whether mimeType denotes a native Google Workspace virtual document
// (Docs, Sheets, Slides, Forms, Drawings, etc.) that cannot be synced as a raw binary file.
// Folders and shortcuts return false.
func IsGoogleVirtualDoc(mimeType string) bool {
	mt := strings.ToLower(strings.TrimSpace(mimeType))
	if !strings.HasPrefix(mt, googleAppsMimePrefix) {
		return false
	}
	if mt == googleAppsFolderMime || mt == googleAppsShortcutMime {
		return false
	}
	return true
}

// DeduplicateGDriveEntries resolves Google Drive duplicate names within the same parent folder.
// For entries sharing the same (ParentID, Name), it keeps the entry with the latest ModTime
// (breaking ties by keeping the first encountered) and returns the remaining duplicates in skipped.
func DeduplicateGDriveEntries(entries []RemoteEntry) (kept []RemoteEntry, skipped []RemoteEntry) {
	type dedupKey struct {
		parentID string
		name     string
	}

	bestIdx := make(map[dedupKey]int, len(entries))
	for i, e := range entries {
		k := dedupKey{parentID: e.ParentID, name: e.Name}
		prev, exists := bestIdx[k]
		if !exists || e.ModTime.After(entries[prev].ModTime) {
			bestIdx[k] = i
		}
	}

	kept = make([]RemoteEntry, 0, len(bestIdx))
	skipped = make([]RemoteEntry, 0, len(entries)-len(bestIdx))
	for i, e := range entries {
		k := dedupKey{parentID: e.ParentID, name: e.Name}
		if bestIdx[k] == i {
			kept = append(kept, e)
		} else {
			skipped = append(skipped, e)
		}
	}
	return kept, skipped
}
