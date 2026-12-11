package aliyundrive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	// DefaultAPIBaseURL is the official AliyunDrive OpenAPI endpoint.
	DefaultAPIBaseURL = "https://openapi.alipan.com"

	// DefaultOAuthBaseURL is the official AliyunDrive OAuth endpoint.
	DefaultOAuthBaseURL = "https://openapi.alipan.com"

	// DefaultDriveType selects the resource drive by default.
	DefaultDriveType = "resource"

	// DefaultRootFolderID is the AliyunDrive root folder identifier.
	DefaultRootFolderID = "root"

	// DefaultRemoveWay moves deleted items into the recycle bin by default.
	DefaultRemoveWay = "trash"

	// DefaultUserAgent is sent on API and transfer requests when not overridden.
	DefaultUserAgent = "OpenSync-fnOS/1.0"

	// DefaultUploadConcurrency matches provider.DefaultCapabilities(DriverAliyunDrive).
	DefaultUploadConcurrency = 2

	// MaxUploadConcurrency bounds concurrent OSS part uploads per file.
	MaxUploadConcurrency = 8

	// DefaultPartSize is the default multipart chunk size (10 MiB).
	DefaultPartSize int64 = 10 << 20

	// MaxUploadParts is AliyunDrive / OSS maximum parts per multipart upload.
	MaxUploadParts = 10000

	// MaxPartSize is OSS maximum single part size (5 GiB).
	MaxPartSize int64 = 5 << 30

	// DefaultCacheTTL is the directory metadata cache TTL.
	DefaultCacheTTL = 30 * time.Second

	// DefaultUploadURLExpiry proactively refreshes presigned OSS upload URLs
	// before their 1-hour expiration window.
	DefaultUploadURLExpiry = 50 * time.Minute

	// DefaultDownloadExpireSec requests 4-hour presigned download links.
	DefaultDownloadExpireSec = 14400

	// DefaultListLimit is the per-page item count for /adrive/v1.0/openFile/list.
	DefaultListLimit = 200

	// tokenSafetyMargin refreshes OAuth access tokens slightly before expiry.
	tokenSafetyMargin = 5 * time.Minute

	// maxMemorySpoolBytes buffers non-seekable streams up to 4 MiB in memory.
	maxMemorySpoolBytes int64 = 4 << 20

	// internalUploadPublicHost / internalUploadInternalHost match Aliyun ECS
	// Beijing internal OSS endpoint rewriting.
	internalUploadPublicHost   = "https://cn-beijing-data.aliyundrive.net/"
	internalUploadInternalHost = "http://ccp-bj29-bj-1592982087.oss-cn-beijing-internal.aliyuncs.com/"
)

// VerifyResult contains account, drive, and persistable credential information
// returned by (*Client).Verify.
type VerifyResult struct {
	UserID          string            `json:"user_id,omitempty"`
	UserName        string            `json:"user_name,omitempty"`
	NickName        string            `json:"nick_name,omitempty"`
	DriveType       string            `json:"drive_type,omitempty"`
	DriveID         string            `json:"drive_id,omitempty"`
	DefaultDriveID  string            `json:"default_drive_id,omitempty"`
	ResourceDriveID string            `json:"resource_drive_id,omitempty"`
	BackupDriveID   string            `json:"backup_drive_id,omitempty"`
	Credentials     map[string]string `json:"credentials,omitempty"`
}

// APIError represents an error payload returned by AliyunDrive OpenAPI.
type APIError struct {
	HTTPStatus int
	Code       string
	Message    string
	RetryAfter time.Duration
	Endpoint   string
}

func (e *APIError) Error() string {
	msg := scrubSecrets(strings.TrimSpace(e.Message))
	code := strings.TrimSpace(e.Code)
	switch {
	case code != "" && msg != "":
		return fmt.Sprintf("aliyundrive api error (%s, http=%d): %s", code, e.HTTPStatus, msg)
	case code != "":
		return fmt.Sprintf("aliyundrive api error (%s, http=%d)", code, e.HTTPStatus)
	case msg != "":
		return fmt.Sprintf("aliyundrive api error (http=%d): %s", e.HTTPStatus, msg)
	default:
		return fmt.Sprintf("aliyundrive api error (http=%d)", e.HTTPStatus)
	}
}

func (e *APIError) isAuthError() bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == http.StatusUnauthorized {
		return true
	}
	switch e.Code {
	case "AccessTokenInvalid", "AccessTokenExpired", "I400JD", "TokenExpired",
		"RefreshTokenInvalid", "RefreshTokenExpired", "InvalidParameter.RefreshToken":
		return true
	default:
		return false
	}
}

func (e *APIError) isAccessTokenError() bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == http.StatusUnauthorized {
		return true
	}
	switch e.Code {
	case "AccessTokenInvalid", "AccessTokenExpired", "I400JD", "TokenExpired":
		return true
	default:
		return false
	}
}

func (e *APIError) isRateLimitError() bool {
	if e == nil {
		return false
	}
	if isRateLimitStatus(e.HTTPStatus) {
		return true
	}
	return isRateLimitText(e.Code+" "+e.Message)
}

func (e *APIError) isNotFoundError() bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == http.StatusNotFound {
		return true
	}
	switch e.Code {
	case "NotFound.File", "NotFound.FileId", "NotFound.ParentFileId", "NotFound.Drive":
		return true
	default:
		return strings.HasPrefix(e.Code, "NotFound.")
	}
}

func (e *APIError) isAlreadyExistsError() bool {
	if e == nil {
		return false
	}
	return e.Code == "AlreadyExist.File" || strings.HasPrefix(e.Code, "AlreadyExist.")
}

func (e *APIError) isExpiredUploadSession() bool {
	if e == nil {
		return false
	}
	switch e.Code {
	case "NotFound.UploadId", "InvalidParameter.UploadId", "NotFound.File", "NoSuchUpload", "UploadIdNotFound":
		return true
	}
	lower := strings.ToLower(e.Code + " " + e.Message)
	return strings.Contains(lower, "nosuchupload") ||
		strings.Contains(lower, "upload_id") && (strings.Contains(lower, "expired") || strings.Contains(lower, "not found") || strings.Contains(lower, "invalid"))
}

// mapError maps internal and AliyunDrive API errors onto canonical provider errors.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, provider.ErrNotFound) ||
		errors.Is(err, provider.ErrAuthExpired) ||
		errors.Is(err, provider.ErrRateLimited) ||
		errors.Is(err, provider.ErrCursorExpired) ||
		errors.Is(err, provider.ErrUnsupported) ||
		errors.Is(err, provider.ErrRecoveryRequired) ||
		errors.Is(err, provider.ErrRemoteChanged) {
		return err
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.isAuthError() {
			return fmt.Errorf("%w: %w", provider.ErrAuthExpired, err)
		}
		if apiErr.isRateLimitError() {
			return &provider.RateLimitError{
				RetryAfter: apiErr.RetryAfter,
				Message:    apiErr.Error(),
			}
		}
		if apiErr.isNotFoundError() {
			return fmt.Errorf("%w: %w", provider.ErrNotFound, err)
		}
	}
	return err
}

// --- AliyunDrive OpenAPI wire structures ---

type apiErrResp struct {
	Code             string `json:"code"`
	Message          string `json:"message"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
	Text             string `json:"text"`
}

type oauthTokenResp struct {
	TokenType    string `json:"token_type"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Code         string `json:"code"`
	Message      string `json:"message"`
	Text         string `json:"text"`
	Error        string `json:"error"`
}

type driveInfoResp struct {
	UserID          string `json:"user_id"`
	Name            string `json:"name"`
	UserName        string `json:"user_name"`
	NickName        string `json:"nick_name"`
	Avatar          string `json:"avatar"`
	DefaultDriveID  string `json:"default_drive_id"`
	ResourceDriveID string `json:"resource_drive_id"`
	BackupDriveID   string `json:"backup_drive_id"`
}

type fileItem struct {
	DriveID       string    `json:"drive_id"`
	FileID        string    `json:"file_id"`
	ParentFileID  string    `json:"parent_file_id"`
	Name          string    `json:"name"`
	FileName      string    `json:"file_name"`
	Type          string    `json:"type"` // "file" or "folder"
	Size          int64     `json:"size"`
	ContentHash   string    `json:"content_hash"`
	MimeType      string    `json:"mime_type"`
	FileExtension string    `json:"file_extension"`
	Category      string    `json:"category"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (f fileItem) effectiveName() string {
	if f.Name != "" {
		return f.Name
	}
	return f.FileName
}

func (f fileItem) toEntry(fallbackParentID string) fileEntry {
	isDir := f.Type == "folder"
	sz := f.Size
	if isDir {
		sz = 0
	}
	modTime := f.UpdatedAt
	if modTime.IsZero() {
		modTime = f.CreatedAt
	}
	if !modTime.IsZero() {
		modTime = modTime.UTC()
	}
	parentID := f.ParentFileID
	if parentID == "" {
		parentID = fallbackParentID
	}
	hashVal := ""
	if !isDir {
		hashVal = normalizeSHA1(f.ContentHash)
	}
	return fileEntry{
		FileID:       f.FileID,
		ParentFileID: parentID,
		Name:         f.effectiveName(),
		IsDir:        isDir,
		Size:         sz,
		ModTime:      modTime,
		SHA1:         hashVal,
		MimeType:     f.MimeType,
	}
}

// fileEntry is the normalized internal representation of an AliyunDrive file or folder.
type fileEntry struct {
	FileID       string
	ParentFileID string
	Name         string
	IsDir        bool
	Size         int64
	ModTime      time.Time
	SHA1         string
	MimeType     string
}

func (e fileEntry) toRemoteEntry(relPath string) provider.RemoteEntry {
	hashAlgo := provider.HashNone
	hashVal := ""
	if !e.IsDir && e.SHA1 != "" {
		hashAlgo = provider.HashSHA1
		hashVal = e.SHA1
	}
	return provider.RemoteEntry{
		RemoteID: e.FileID,
		ParentID: e.ParentFileID,
		Name:     e.Name,
		RelPath:  relPath,
		IsDir:    e.IsDir,
		Size:     e.Size,
		ModTime:  e.ModTime,
		HashAlgo: hashAlgo,
		Hash:     hashVal,
		MimeType: e.MimeType,
	}
}

type listFilesResp struct {
	Items      []fileItem `json:"items"`
	NextMarker string     `json:"next_marker"`
}

type partInfo struct {
	PartNumber  int    `json:"part_number"`
	UploadURL   string `json:"upload_url,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	ETag        string `json:"etag,omitempty"`
}

type createFileResp struct {
	DriveID      string     `json:"drive_id"`
	FileID       string     `json:"file_id"`
	ParentFileID string     `json:"parent_file_id"`
	FileName     string     `json:"file_name"`
	Name         string     `json:"name"`
	Type         string     `json:"type"`
	UploadID     string     `json:"upload_id"`
	RapidUpload  bool       `json:"rapid_upload"`
	Exist        bool       `json:"exist"`
	PartInfoList []partInfo `json:"part_info_list"`
}

type getUploadURLResp struct {
	DriveID      string     `json:"drive_id"`
	FileID       string     `json:"file_id"`
	UploadID     string     `json:"upload_id"`
	PartInfoList []partInfo `json:"part_info_list"`
}

type getDownloadURLResp struct {
	URL        string            `json:"url"`
	Expiration string            `json:"expiration"`
	Method     string            `json:"method"`
	StreamsURL map[string]string `json:"streams_url"`
	// Some OpenAPI versions use camelCase streamsUrl.
	StreamsURLCamel map[string]string `json:"streamsUrl"`
}

type moveResp struct {
	DriveID string `json:"drive_id"`
	FileID  string `json:"file_id"`
	Exist   bool   `json:"exist"`
}

// --- Helper functions ---

func normalizeDriveType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "resource":
		return "resource", nil
	case "backup":
		return "backup", nil
	case "default":
		return "default", nil
	default:
		return "", fmt.Errorf("unsupported aliyundrive drive_type %q (expected resource, backup, or default)", raw)
	}
}

// ResolveOAuthTokenURL returns the configured renewal endpoint. The explicit
// oauth_token_url wins; api_url_address remains a compatibility alias for
// existing third-party renewal configurations.
func ResolveOAuthTokenURL(oauthTokenURL, apiURLAddress string) string {
	if value := strings.TrimSpace(oauthTokenURL); value != "" {
		return value
	}
	return strings.TrimSpace(apiURLAddress)
}

// ValidateConfig validates the credential and Aliyun-specific metadata fields
// without contacting the remote API. oauth_token_url is preferred when both
// endpoint names are present, while api_url_address remains a compatibility
// alias for existing third-party renewal configurations.
func ValidateConfig(config map[string]string) error {
	if config == nil {
		return fmt.Errorf("%w: aliyundrive credentials are required", provider.ErrAuthExpired)
	}
	if _, err := normalizeDriveType(config["drive_type"]); err != nil {
		return err
	}
	if _, err := normalizeRemoveWay(config["remove_way"]); err != nil {
		return err
	}

	accessToken := strings.TrimSpace(config["access_token"])
	refreshToken := strings.TrimSpace(config["refresh_token"])
	clientID := strings.TrimSpace(config["client_id"])
	clientSecret := strings.TrimSpace(config["client_secret"])
	oauthURL := ResolveOAuthTokenURL(config["oauth_token_url"], config["api_url_address"])
	if err := validateCredentials(accessToken, refreshToken, clientID, clientSecret, oauthURL); err != nil {
		return err
	}
	if oauthURL != "" {
		if err := validateHTTPURL(oauthURL, "oauth_token_url"); err != nil {
			return err
		}
	}
	if rawExpiry := strings.TrimSpace(config["token_expires_at"]); rawExpiry != "" {
		if _, err := time.Parse(time.RFC3339Nano, rawExpiry); err != nil {
			if _, err = time.Parse(time.RFC3339, rawExpiry); err != nil {
				return fmt.Errorf("aliyundrive token_expires_at must be RFC3339: %w", err)
			}
		}
	}
	return nil
}

func validateCredentials(accessToken, refreshToken, clientID, clientSecret, oauthURL string) error {
	accessToken = usableCredential(accessToken)
	refreshToken = usableCredential(refreshToken)
	clientID = usableCredential(clientID)
	clientSecret = usableCredential(clientSecret)
	if accessToken == "" && refreshToken == "" {
		return fmt.Errorf("%w: aliyundrive requires access_token or refresh_token", provider.ErrAuthExpired)
	}
	if accessToken == "" && refreshToken != "" && !(clientID != "" && clientSecret != "" || oauthURL != "") {
		return fmt.Errorf("%w: aliyundrive requires client_id + client_secret or oauth_token_url when access_token is empty", provider.ErrAuthExpired)
	}
	return nil
}

func usableCredential(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "********" {
		return ""
	}
	for _, ch := range raw {
		if ch != '*' {
			return raw
		}
	}
	return ""
}

func validateHTTPURL(raw, field string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("aliyundrive %s must be an absolute HTTP(S) URL", field)
	}
	return nil
}

func isRateLimitText(raw string) bool {
	lower := strings.ToLower(raw)
	for _, marker := range []string{
		"toomanyrequests", "rate limit", "ratelimit", "rate_limit", "rate-limit",
		"requesttoo", "requestlimit", "requestfrequent", "freqlimit", "flowcontrol",
		"flowoverlimited", "userdayflowoverlimited", "operationtoofrequent", "throttl",
		"slowdown", "serviceunavailable", "systembusy", "qps", "频率", "频繁", "限流",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isRateLimitStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
}

func normalizeRemoveWay(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "trash":
		return "trash", nil
	case "delete":
		return "delete", nil
	default:
		return "", fmt.Errorf("unsupported aliyundrive remove_way %q (expected trash or delete)", raw)
	}
}

func normalizeSHA1(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 40 {
		return s
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return ""
		}
	}
	return s
}

func parseRetryAfter(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(s); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

var (
	bearerRE = regexp.MustCompile(`(?i)bearer\s+[a-z0-9._~+/=-]+`)
	secretRE = regexp.MustCompile(`(?i)(access_token|refresh_token|client_secret|token|authorization|signature)=([^\s&"']+)`)
	urlRE    = regexp.MustCompile(`https?://[^\s"']+`)
)

func scrubSecrets(input string) string {
	input = bearerRE.ReplaceAllString(input, "Bearer REDACTED")
	input = secretRE.ReplaceAllString(input, "$1=REDACTED")
	return urlRE.ReplaceAllStringFunc(input, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.RawQuery == "" {
			return raw
		}
		u.RawQuery = "REDACTED"
		return u.String()
	})
}

func validateEntryName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid aliyundrive entry name %q", name)
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("invalid aliyundrive entry name %q", name)
	}
	return nil
}
