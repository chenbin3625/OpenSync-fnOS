package cloud139

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	// DefaultRouteBaseURL is the account routing & quota service endpoint.
	DefaultRouteBaseURL = "https://user-njs.yun.139.com"
	// DefaultRefreshURL is the AAS token refresh endpoint.
	DefaultRefreshURL = "https://aas.caiyun.feixin.10086.cn/tellin/authTokenRefresh.do"
	// DefaultWebOrigin is the origin/referer used by the yun.139.com web/PC client.
	DefaultWebOrigin = "https://yun.139.com"
	// DefaultQRPublicKeyURL is the RSA public key endpoint used for optional mcloud-skey encryption.
	DefaultQRPublicKeyURL = "https://yun.139.com/orchestration/auth-rebuild/key/v1.0/getRsaPublicKey"

	// DefaultRootFolderID is the root directory identifier for the new personal cloud.
	DefaultRootFolderID = "/"
	// DefaultUserAgent mimics Chrome on desktop.
	DefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

	// DefaultListPageSize is the per-page size for /file/list.
	DefaultListPageSize = 100
	// DefaultCacheTTL is the directory listing cache TTL.
	DefaultCacheTTL = 30 * time.Second
	// DefaultRateLimitQPS is the default API rate limit for China Mobile Cloud Drive.
	DefaultRateLimitQPS = 3.0
	// DefaultUploadConcurrency is the default concurrent part upload worker count.
	DefaultUploadConcurrency = 2
	// MaxUploadConcurrency bounds concurrent part uploads.
	MaxUploadConcurrency = 6

	// ClientTypePC advertises the PC client in X-Yun-Client-Info (500 GB single-file upload cap).
	ClientTypePC = "pc"
	// ClientTypeWeb advertises the Web client in X-Yun-Client-Info (50 GB single-file upload cap).
	ClientTypeWeb = "web"

	// RemoveWayTrash moves deleted entries to recycle bin (/recyclebin/batchTrash).
	RemoveWayTrash = "trash"
	// RemoveWayDelete permanently deletes entries (/file/batchDelete).
	RemoveWayDelete = "delete"

	// DefaultPartSize is 100 MiB (must be a multiple of 64 bytes for parallel SHA-256 midstate).
	DefaultPartSize = int64(100 * 1024 * 1024)
	// LargePartSize is 512 MiB for files larger than LargeFileThreshold (30 GiB).
	LargePartSize = int64(512 * 1024 * 1024)
	// LargeFileThreshold switches default part size from 100 MiB to 512 MiB.
	LargeFileThreshold = int64(30 * 1024 * 1024 * 1024)
	// MaxPartSize caps custom part size below the EOS 5 GiB per-part limit.
	MaxPartSize = int64(4 * 1024 * 1024 * 1024)
	// MinPartSize is the minimum custom part size (1 MiB, multiple of 64 bytes).
	MinPartSize = int64(1 * 1024 * 1024)
	// MaxPartsPerRequest is the maximum number of partInfos per /file/create or /file/getUploadUrl call.
	MaxPartsPerRequest = 100
	// swapBackupPrefix names the old file moved aside during atomic overwrite. It must
	// match the engine's reserved swap prefix so leftovers are ignored and recoverable.
	swapBackupPrefix = ".opensync.tmp.swap.cloud139."

	// ProactiveRefreshThreshold renews tokens with fewer than 15 days left (30-day token lifetime).
	ProactiveRefreshThreshold = 15 * 24 * time.Hour
	// ForcedRefreshSuccessCooldown prevents concurrent/repeated refresh storms right after a refresh.
	ForcedRefreshSuccessCooldown = 30 * time.Second
	// ForcedRefreshFailureCooldown throttles repeated refreshes against a permanently broken token.
	ForcedRefreshFailureCooldown = 2 * time.Minute

	// API paths on the resolved personal cloud host.
	pathRoutePolicy     = "/user/route/qryRoutePolicy"
	pathQuotaDetail     = "/user/disk/quota/detail"
	pathFileList        = "/file/list"
	pathFileGet         = "/file/get"
	pathDownload        = "/file/getDownloadUrl"
	pathCreate          = "/file/create"
	pathTrash           = "/recyclebin/batchTrash"
	pathPermanentDelete = "/file/batchDelete"
	pathRename          = "/file/update"
	pathMove            = "/file/batchMove"
	pathCopy            = "/file/batchCopy"
	pathUploadURLs      = "/file/getUploadUrl"
	pathUploadComplete  = "/file/complete"

	// quotaSizeUnit converts /user/disk/quota/detail MiB fields into bytes.
	quotaSizeUnit = int64(1024 * 1024)
)

// Sentinel errors specific to cloud139.
var (
	ErrInvalidConfig = errors.New("cloud139: invalid configuration")
	ErrInvalidName   = errors.New("cloud139: invalid entry name")
)

// APIError captures an HTTP or business-level error returned by China Mobile Cloud Drive.
type APIError struct {
	HTTPStatus int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	msg := strings.TrimSpace(e.Message)
	switch {
	case e.HTTPStatus != 0 && e.Code != "":
		return fmt.Sprintf("cloud139 api error (http=%d, code=%s): %s", e.HTTPStatus, e.Code, msg)
	case e.Code != "":
		return fmt.Sprintf("cloud139 api error (code=%s): %s", e.Code, msg)
	case e.HTTPStatus != 0:
		return fmt.Sprintf("cloud139 http %d: %s", e.HTTPStatus, msg)
	default:
		return fmt.Sprintf("cloud139 error: %s", msg)
	}
}

func (e *APIError) isAuthError() bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == http.StatusUnauthorized {
		return true
	}
	switch strings.TrimSpace(e.Code) {
	case "401", "9000", "9008", "9100", "10401", "12002", "100002":
		return true
	}
	lower := strings.ToLower(e.Message)
	for _, kw := range []string{
		"token expired", "invalid token", "token does not exist",
		"unauthorized", "auth expired", "authorization expired",
		"令牌已过期", "令牌已失效", "认证已过期", "登录失效", "鉴权失败", "授权失败", "凭证失效",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func (e *APIError) isNotFound() bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == http.StatusNotFound {
		return true
	}
	switch strings.TrimSpace(e.Code) {
	case "404", "10404", "400004", "200010001":
		return true
	}
	lower := strings.ToLower(e.Message)
	return strings.Contains(lower, "not found") ||
		strings.Contains(lower, "not exist") ||
		strings.Contains(e.Message, "不存在") ||
		strings.Contains(e.Message, "找不到")
}

func (e *APIError) isRateLimit() bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == http.StatusTooManyRequests {
		return true
	}
	if strings.TrimSpace(e.Code) == "429" {
		return true
	}
	lower := strings.ToLower(e.Message)
	return strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(e.Message, "过于频繁") ||
		strings.Contains(e.Message, "限流")
}

func (e *APIError) isUploadSessionExpired() bool {
	if e == nil || e.HTTPStatus >= 500 || e.isAuthError() || e.isRateLimit() {
		return false
	}
	if e.isNotFound() || e.HTTPStatus == http.StatusGone || e.Code == "410" {
		return true
	}
	lower := strings.ToLower(e.Message)
	if strings.Contains(lower, "uploadid") || strings.Contains(lower, "upload session") {
		return strings.Contains(lower, "invalid") || strings.Contains(lower, "expired")
	}
	return strings.Contains(lower, "上传已过期") || (strings.Contains(lower, "上传会话") &&
		(strings.Contains(lower, "过期") || strings.Contains(lower, "无效") || strings.Contains(lower, "失效")))
}

// flexString decodes JSON string or number values cleanly into a string.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*f = flexString(strings.TrimSpace(s))
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(data, &num); err == nil {
		*f = flexString(strings.TrimSpace(num.String()))
		return nil
	}
	*f = flexString(strings.Trim(trimmed, `"`))
	return nil
}

func (f flexString) String() string {
	return strings.TrimSpace(string(f))
}

// VerifyResult summarizes account and storage quota metadata returned by Verify.
type VerifyResult struct {
	Account       string    `json:"account"`
	PersonalHost  string    `json:"personal_host,omitempty"`
	RootFolderID  string    `json:"root_folder_id"`
	TotalSpace    int64     `json:"total_space"`
	UsedSpace     int64     `json:"used_space"`
	FreeSpace     int64     `json:"free_space"`
	Authorization string    `json:"authorization,omitempty"`
	ExpiresAt     time.Time `json:"expires_at,omitempty"`
}

// QuotaInfo represents account storage space in bytes.
type QuotaInfo struct {
	Total int64
	Used  int64
	Free  int64
}

// --- API wire types ---

type apiEnvelope struct {
	Success *bool           `json:"success"`
	Code    flexString      `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type routePolicyData struct {
	UserDomainID    string            `json:"userDomainId"`
	RoutePolicyList []routePolicyItem `json:"routePolicyList"`
}

type routePolicyItem struct {
	ModName      string `json:"modName"`
	HTTPSURL     string `json:"httpsUrl"`
	HTTPURL      string `json:"httpUrl"`
	UserDomainID string `json:"userDomainId"`
}

type quotaDetailData struct {
	DiskSize     json.Number `json:"diskSize"`
	FreeDiskSize json.Number `json:"freeDiskSize"`
}

type listData struct {
	Items          []rawFileItem `json:"items"`
	NextPageCursor string        `json:"nextPageCursor"`
}

type rawFileItem struct {
	FileID               flexString  `json:"fileId"`
	CatalogID            flexString  `json:"catalogId"`
	ParentFileID         flexString  `json:"parentFileId"`
	Name                 string      `json:"name"`
	CatalogName          string      `json:"catalogName"`
	Size                 json.Number `json:"size"`
	Type                 string      `json:"type"`
	CreatedAt            any         `json:"createdAt"`
	UpdatedAt            any         `json:"updatedAt"`
	ContentHash          string      `json:"contentHash"`
	ContentHashAlgorithm string      `json:"contentHashAlgorithm"`
}

type fileEntry struct {
	FileID       string
	ParentFileID string
	Name         string
	Size         int64
	IsDir        bool
	CreatedAt    time.Time
	ModTime      time.Time
	HashAlgo     provider.HashAlgo
	Hash         string
}

func (r rawFileItem) toEntry(fallbackParentID string) fileEntry {
	id := r.FileID.String()
	if id == "" {
		id = r.CatalogID.String()
	}
	parentID := r.ParentFileID.String()
	if parentID == "" {
		parentID = fallbackParentID
	}
	name := strings.TrimSpace(r.Name)
	if name == "" {
		name = strings.TrimSpace(r.CatalogName)
	}
	size, _ := r.Size.Int64()
	isDir := strings.EqualFold(strings.TrimSpace(r.Type), "folder")
	if isDir {
		size = 0
	}
	modTime := parseCloudTime(r.UpdatedAt)
	createdAt := parseCloudTime(r.CreatedAt)
	if modTime.IsZero() {
		modTime = createdAt
	}

	var (
		hashAlgo provider.HashAlgo
		hashVal  string
	)
	if !isDir {
		rawHash := strings.ToLower(strings.TrimSpace(r.ContentHash))
		rawAlgo := strings.ToUpper(strings.TrimSpace(r.ContentHashAlgorithm))
		if rawHash != "" {
			switch {
			case rawAlgo == "SHA256" || (rawAlgo == "" && len(rawHash) == 64):
				hashAlgo = provider.HashSHA256
				hashVal = rawHash
			case rawAlgo == "MD5" || (rawAlgo == "" && len(rawHash) == 32):
				hashAlgo = provider.HashMD5
				hashVal = rawHash
			case rawAlgo == "SHA1" || (rawAlgo == "" && len(rawHash) == 40):
				hashAlgo = provider.HashSHA1
				hashVal = rawHash
			}
		}
	}

	return fileEntry{
		FileID:       id,
		ParentFileID: parentID,
		Name:         name,
		Size:         size,
		IsDir:        isDir,
		CreatedAt:    createdAt,
		ModTime:      modTime,
		HashAlgo:     hashAlgo,
		Hash:         hashVal,
	}
}

func (e fileEntry) toRemoteEntry(relPath string) provider.RemoteEntry {
	return provider.RemoteEntry{
		RemoteID: e.FileID,
		ParentID: e.ParentFileID,
		Name:     e.Name,
		RelPath:  relPath,
		IsDir:    e.IsDir,
		Size:     e.Size,
		ModTime:  e.ModTime,
		HashAlgo: e.HashAlgo,
		Hash:     e.Hash,
	}
}

type downloadData struct {
	CDNURL   string      `json:"cdnUrl"`
	URL      string      `json:"url"`
	FileName string      `json:"fileName"`
	Size     json.Number `json:"size"`
}

type createFolderData struct {
	FileID   flexString `json:"fileId"`
	Name     string     `json:"name"`
	FileName string     `json:"fileName"`
}

type parallelHashCtx struct {
	H          []uint32 `json:"h,omitempty"`
	PartOffset int64    `json:"partOffset"`
}

type uploadPartSpec struct {
	PartNumber      int              `json:"partNumber"`
	PartSize        int64            `json:"partSize"`
	ParallelHashCtx *parallelHashCtx `json:"parallelHashCtx,omitempty"`
	offset          int64
}

type uploadPartURL struct {
	PartNumber int    `json:"partNumber"`
	UploadURL  string `json:"uploadUrl"`
}

type uploadCreateData struct {
	FileID        flexString      `json:"fileId"`
	FileName      string          `json:"fileName"`
	UploadID      string          `json:"uploadId"`
	PartInfos     []uploadPartURL `json:"partInfos"`
	RapidUpload   bool            `json:"rapidUpload"`
	InstantUpload bool            `json:"instantUpload"`
	Exist         bool            `json:"exist"`
}

type uploadURLsData struct {
	PartInfos []uploadPartURL `json:"partInfos"`
}

type refreshTokenResponse struct {
	Return      string `xml:"return"`
	Token       string `xml:"token"`
	AccessToken string `xml:"accessToken"`
	ExpireTime  string `xml:"expiretime"`
	Desc        string `xml:"desc"`
}

func parseCloudTime(raw any) time.Time {
	switch value := raw.(type) {
	case nil:
		return time.Time{}
	case float64:
		return parseEpochNumber(int64(value))
	case int64:
		return parseEpochNumber(value)
	case json.Number:
		if n, err := value.Int64(); err == nil {
			return parseEpochNumber(n)
		}
	case string:
		s := strings.TrimSpace(value)
		if s == "" {
			return time.Time{}
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02 15:04:05",
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05.000",
		} {
			if parsed, err := time.ParseInLocation(layout, s, chinaLocation); err == nil {
				return parsed.UTC()
			}
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return parseEpochNumber(n)
		}
	}
	return time.Time{}
}

func parseEpochNumber(n int64) time.Time {
	if n <= 0 {
		return time.Time{}
	}
	if n >= 1e12 {
		return time.UnixMilli(n).UTC()
	}
	return time.Unix(n, 0).UTC()
}

func validateEntryName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("%w: %q contains forbidden path separator or NUL byte", ErrInvalidName, name)
	}
	return nil
}

func normalizeRootFolderID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" || strings.EqualFold(s, "root") || s == "/" {
		return DefaultRootFolderID
	}
	return s
}

// NormalizeRootFolderID canonicalizes the configured personal-cloud root.
func NormalizeRootFolderID(raw string) string {
	return normalizeRootFolderID(raw)
}

// ValidateConfig validates the credential and enum fields accepted by the API and UI.
func ValidateConfig(config map[string]string) error {
	auth := firstNonEmpty(config["authorization"], config["access_token"])
	if auth == "" || auth == "********" {
		return fmt.Errorf("%w: Authorization 不能为空", ErrInvalidConfig)
	}
	if _, err := ParseAuthorization(auth); err != nil {
		return err
	}
	if raw := strings.TrimSpace(config["token_expires_at"]); raw != "" {
		if _, err := time.Parse(time.RFC3339Nano, raw); err != nil {
			if _, err = time.Parse(time.RFC3339, raw); err != nil {
				return fmt.Errorf("%w: token_expires_at 必须为 RFC3339 时间", ErrInvalidConfig)
			}
		}
	}
	if raw := strings.TrimSpace(config["client_type"]); raw != "" {
		switch strings.ToLower(raw) {
		case ClientTypePC, ClientTypeWeb, "9", "13":
		default:
			return fmt.Errorf("%w: client_type 必须为 pc 或 web", ErrInvalidConfig)
		}
	}
	if raw := strings.TrimSpace(config["remove_way"]); raw != "" {
		switch strings.ToLower(raw) {
		case RemoveWayTrash, RemoveWayDelete:
		default:
			return fmt.Errorf("%w: remove_way 必须为 trash 或 delete", ErrInvalidConfig)
		}
	}
	return nil
}

func normalizeClientType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ClientTypeWeb, "9":
		return ClientTypeWeb
	default:
		return ClientTypePC
	}
}

func normalizeRemoveWay(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), RemoveWayDelete) {
		return RemoveWayDelete
	}
	return RemoveWayTrash
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
