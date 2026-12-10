package pan115

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	DefaultAPIBaseURL      = "https://proapi.115.com"
	DefaultPassportBaseURL = "https://passportapi.115.com"
	DefaultQRCodeBaseURL   = "https://qrcodeapi.115.com"

	DefaultRootFolderID      = "0"
	DefaultPageSize          = 200
	MaxPageSize              = 1150
	DefaultUploadConcurrency = 2
	MaxUploadConcurrency     = 8
	DefaultRateLimitQPS      = 1.5
	DefaultUserAgent         = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

	DefaultCacheTTL        = 30 * time.Second
	TokenRefreshSafetyLead = 5 * time.Minute

	preHashSize            int64 = 128 << 10 // 128 KiB
	defaultPartSize        int64 = 20 << 20  // 20 MiB
	defaultMultipartThresh int64 = 20 << 20  // 20 MiB
	maxMemorySpoolBytes    int64 = 4 << 20   // 4 MiB
)

// 115 Open API paths.
const (
	pathAuthDeviceCode  = "/open/authDeviceCode"
	pathQRCodeStatus    = "/get/status/"
	pathDeviceCodeToken = "/open/deviceCodeToToken"
	pathRefreshToken    = "/open/refreshToken"

	pathUserInfo       = "/open/user/info"
	pathFilesList      = "/open/ufile/files"
	pathFolderAdd      = "/open/folder/add"
	pathFolderGetInfo  = "/open/folder/get_info"
	pathFileDownURL    = "/open/ufile/downurl"
	pathFileUpdate     = "/open/ufile/update"
	pathFileMove       = "/open/ufile/move"
	pathFileDelete     = "/open/ufile/delete"
	pathUploadInit     = "/open/upload/init"
	pathUploadGetToken = "/open/upload/get_token"
)

var (
	// ErrInvalidName is returned when a file or folder name contains illegal characters.
	ErrInvalidName = errors.New("pan115: invalid entry name")
	// ErrInconsistentListing is returned if a directory listing is invalidated mid-flight.
	ErrInconsistentListing = errors.New("pan115: directory listing invalidated during read")
)

// ValidateConfig checks the minimum persisted settings required to construct a
// 115 Open client without contacting the service.
func ValidateConfig(config map[string]string) error {
	if config == nil {
		return fmt.Errorf("%w: pan115 requires access_token or refresh_token", provider.ErrAuthExpired)
	}
	accessToken := strings.TrimSpace(config["access_token"])
	refreshToken := strings.TrimSpace(config["refresh_token"])
	if !usableCredential(accessToken) && !usableCredential(refreshToken) {
		return fmt.Errorf("%w: pan115 requires access_token or refresh_token", provider.ErrAuthExpired)
	}
	if rawExpiresAt := strings.TrimSpace(config["token_expires_at"]); rawExpiresAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, rawExpiresAt); err != nil {
			if _, errRFC3339 := time.Parse(time.RFC3339, rawExpiresAt); errRFC3339 != nil {
				return fmt.Errorf("pan115 token_expires_at must be RFC3339: %w", err)
			}
		}
	}
	if _, err := parseRootFolderID(config["root_folder_id"]); err != nil {
		return err
	}
	return nil
}

func usableCredential(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || value == "********" {
		return false
	}
	for _, r := range value {
		if r != '*' {
			return true
		}
	}
	return false
}

// DeviceAuthStatus represents the state of a 115 QR-code device authorization session.
type DeviceAuthStatus string

const (
	DeviceAuthStatusPending    DeviceAuthStatus = "pending"
	DeviceAuthStatusScanned    DeviceAuthStatus = "scanned"
	DeviceAuthStatusAuthorized DeviceAuthStatus = "authorized"
	DeviceAuthStatusExpired    DeviceAuthStatus = "expired"
	DeviceAuthStatusCanceled   DeviceAuthStatus = "canceled"
)

// DeviceAuthSession holds state produced by StartDeviceAuth for subsequent polling.
type DeviceAuthSession struct {
	ClientID     string `json:"client_id"`
	UID          string `json:"uid"`
	Time         int64  `json:"time"`
	Sign         string `json:"sign"`
	QRCode       string `json:"qrcode"`
	CodeVerifier string `json:"code_verifier"`
}

// DeviceAuthPollResult reports the outcome of a single PollDeviceAuth call.
type DeviceAuthPollResult struct {
	Status       DeviceAuthStatus `json:"status"`
	Message      string           `json:"message,omitempty"`
	AccessToken  string           `json:"access_token,omitempty"`
	RefreshToken string           `json:"refresh_token,omitempty"`
	ExpiresIn    int64            `json:"expires_in,omitempty"`
	ExpiresAt    time.Time        `json:"expires_at,omitempty"`
}

// VerifyResult summarizes account verification and returns the latest active tokens.
type VerifyResult struct {
	UserID         int64     `json:"user_id"`
	UserName       string    `json:"user_name"`
	TotalSpace     int64     `json:"total_space"`
	UsedSpace      int64     `json:"used_space"`
	RemainSpace    int64     `json:"remain_space"`
	VIPLevel       string    `json:"vip_level,omitempty"`
	VIPExpire      int64     `json:"vip_expire,omitempty"`
	AccessToken    string    `json:"access_token"`
	RefreshToken   string    `json:"refresh_token"`
	TokenExpiresAt time.Time `json:"token_expires_at,omitempty"`
}

// Entry represents a normalized 115 file or directory entry.
type Entry struct {
	FID       string
	ParentFID string
	Name      string
	IsDir     bool
	Size      int64
	ModTime   time.Time
	SHA1      string
	PickCode  string
}

// apiError represents a structured error returned by 115 Open APIs.
type apiError struct {
	HTTPStatus int
	Code       int64
	Message    string
	RetryAfter time.Duration
}

func (e *apiError) Error() string {
	if e.HTTPStatus > 0 && e.Code != 0 {
		return fmt.Sprintf("pan115 api error (http=%d, code=%d): %s", e.HTTPStatus, e.Code, e.Message)
	}
	if e.Code != 0 {
		return fmt.Sprintf("pan115 api error (code=%d): %s", e.Code, e.Message)
	}
	if e.HTTPStatus > 0 {
		return fmt.Sprintf("pan115 http %d: %s", e.HTTPStatus, e.Message)
	}
	return fmt.Sprintf("pan115 error: %s", e.Message)
}

func (e *apiError) isAuthError() bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == 401 {
		return true
	}
	if e.Code == 99 {
		return true
	}
	return is401Code(e.Code)
}

func (e *apiError) isRateLimited() bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == 429 {
		return true
	}
	if e.Code == 429 || e.Code == 40500001 || e.Code == 40500002 {
		return true
	}
	lower := strings.ToLower(e.Message)
	return strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "频率") ||
		strings.Contains(lower, "频繁") ||
		strings.Contains(lower, "qps")
}

func (e *apiError) isNotFound() bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == 404 {
		return true
	}
	// 430004: object not found (from 115-sdk-go/error.go)
	// 50003 / 20018: file/folder not found
	return e.Code == 430004 || e.Code == 50003 || e.Code == 20018
}

func is401Code(code int64) bool {
	if code <= 0 {
		return false
	}
	return strings.HasPrefix(strconv.FormatInt(code, 10), "401")
}

// --- Wire response envelopes and flexible JSON decoders ---

type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*b = false
		return nil
	}
	switch string(trimmed) {
	case "true", "1", `"1"`, `"true"`, `"TRUE"`:
		*b = true
		return nil
	case "false", "0", `"0"`, `"false"`, `"FALSE"`, `""`:
		*b = false
		return nil
	}
	var num int64
	if err := json.Unmarshal(trimmed, &num); err == nil {
		*b = num != 0
		return nil
	}
	return fmt.Errorf("pan115: cannot unmarshal %s into bool", string(trimmed))
}

type flexString string

func (s *flexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = ""
		return nil
	}
	if trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err != nil {
			return err
		}
		*s = flexString(str)
		return nil
	}
	*s = flexString(trimmed)
	return nil
}

type flexInt64 int64

func (n *flexInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte(`""`)) {
		*n = 0
		return nil
	}
	if trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err != nil {
			return err
		}
		str = strings.TrimSpace(str)
		if str == "" {
			*n = 0
			return nil
		}
		if v, err := strconv.ParseInt(str, 10, 64); err == nil {
			*n = flexInt64(v)
			return nil
		}
		if f, err := strconv.ParseFloat(str, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			*n = flexInt64(int64(f))
			return nil
		}
		return fmt.Errorf("pan115: cannot parse %q as int64", str)
	}
	var v int64
	if err := json.Unmarshal(trimmed, &v); err == nil {
		*n = flexInt64(v)
		return nil
	}
	var f float64
	if err := json.Unmarshal(trimmed, &f); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		*n = flexInt64(int64(f))
		return nil
	}
	return fmt.Errorf("pan115: cannot unmarshal %s into int64", string(trimmed))
}

func parseJSONNumberInt64(v json.Number) int64 {
	if v == "" {
		return 0
	}
	if i, err := v.Int64(); err == nil {
		return i
	}
	if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return int64(f)
	}
	return 0
}

type passportResp struct {
	State   flexBool        `json:"state"`
	Code    int64           `json:"code"`
	Message string          `json:"message"`
	Error   string          `json:"error"`
	Errno   int64           `json:"errno"`
	Data    json.RawMessage `json:"data"`
}

type openAPIResp struct {
	State   flexBool        `json:"state"`
	Code    int64           `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type authDeviceCodeData struct {
	UID    string    `json:"uid"`
	Time   flexInt64 `json:"time"`
	QRCode string    `json:"qrcode"`
	Sign   string    `json:"sign"`
}

type qrCodeStatusData struct {
	Msg     string `json:"msg"`
	Status  int    `json:"status"`
	Version string `json:"version"`
}

type tokenData struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresIn    flexInt64 `json:"expires_in"`
}

type userInfoSpaceSize struct {
	Size       json.Number `json:"size"`
	SizeFormat string      `json:"size_format"`
}

type userInfoData struct {
	UserID      flexInt64 `json:"user_id"`
	UserName    string    `json:"user_name"`
	RtSpaceInfo struct {
		AllTotal  userInfoSpaceSize `json:"all_total"`
		AllRemain userInfoSpaceSize `json:"all_remain"`
		AllUse    userInfoSpaceSize `json:"all_use"`
	} `json:"rt_space_info"`
	VipInfo struct {
		LevelName string    `json:"level_name"`
		Expire    flexInt64 `json:"expire"`
	} `json:"vip_info"`
}

type fileItem struct {
	Fid  flexString `json:"fid"`
	Pid  flexString `json:"pid"`
	Fc   flexString `json:"fc"` // "0" = folder, "1" = file
	Fn   string     `json:"fn"`
	Pc   string     `json:"pc"`
	Upt  flexInt64  `json:"upt"`
	Uet  flexInt64  `json:"uet"`
	UpPt flexInt64  `json:"uppt"`
	Sha1 string     `json:"sha1"`
	FS   flexInt64  `json:"fs"`
}

type filesListResp struct {
	State   flexBool   `json:"state"`
	Code    int64      `json:"code"`
	Message string     `json:"message"`
	Data    []fileItem `json:"data"`
	Count   flexInt64  `json:"count"`
	Offset  flexInt64  `json:"offset"`
	Limit   flexInt64  `json:"limit"`
}

type mkdirData struct {
	FileName string     `json:"file_name"`
	FileID   flexString `json:"file_id"`
}

type downURLValue struct {
	URL string `json:"url"`
}

func (v *downURLValue) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		v.URL = s
		return nil
	}
	var obj struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return err
	}
	v.URL = obj.URL
	return nil
}

type downURLItem struct {
	FileName string       `json:"file_name"`
	FileSize flexInt64    `json:"file_size"`
	PickCode string       `json:"pick_code"`
	Sha1     string       `json:"sha1"`
	URL      downURLValue `json:"url"`
}

type callbackSpec struct {
	Callback    string `json:"callback"`
	CallbackVar string `json:"callback_var"`
}

// callbackField decodes 115's callback field, which may be an object, an empty
// array [], or null depending on upload init status.
type callbackField struct {
	Value *callbackSpec
}

func (cf *callbackField) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		cf.Value = nil
		return nil
	}
	if trimmed[0] == '[' {
		var arr []callbackSpec
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return err
		}
		if len(arr) > 0 {
			val := arr[0]
			cf.Value = &val
		} else {
			cf.Value = nil
		}
		return nil
	}
	var obj callbackSpec
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return err
	}
	cf.Value = &obj
	return nil
}

type uploadInitData struct {
	PickCode  string        `json:"pick_code"`
	Status    int           `json:"status"`
	SignKey   string        `json:"sign_key"`
	SignCheck string        `json:"sign_check"`
	FileID    flexString    `json:"file_id"`
	Target    string        `json:"target"`
	Bucket    string        `json:"bucket"`
	Object    string        `json:"object"`
	Callback  callbackField `json:"callback"`
}

type uploadTokenData struct {
	Endpoint        string `json:"endpoint"`
	AccessKeyID     string `json:"AccessKeyId"`
	AccessKeySecret string `json:"AccessKeySecret"`
	SecurityToken   string `json:"SecurityToken"`
	Expiration      string `json:"expiration"`
}

type ossCallbackResp struct {
	State   flexBool `json:"state"`
	Code    int64    `json:"code"`
	Message string   `json:"message"`
	Data    struct {
		PickCode string     `json:"pick_code"`
		FileName string     `json:"file_name"`
		FileSize flexInt64  `json:"file_size"`
		FileID   flexString `json:"file_id"`
		Sha1     string     `json:"sha1"`
		Cid      flexString `json:"cid"`
	} `json:"data"`
}

func normalizeSHA1(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 40 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return ""
		}
	}
	return s
}

func validateEntryName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	if strings.ContainsAny(name, `/\`+"\x00\r\n") {
		return fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	return nil
}

func parseRootFolderID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return DefaultRootFolderID, nil
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id < 0 {
		return "", fmt.Errorf("pan115: root_folder_id must be a non-negative integer, got %q", raw)
	}
	return strconv.FormatInt(id, 10), nil
}
