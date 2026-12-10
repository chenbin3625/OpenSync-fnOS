package baidupan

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
	DefaultAPIBaseURL    = "https://pan.baidu.com"
	DefaultOAuthBaseURL  = "https://openapi.baidu.com"
	DefaultUploadBaseURL = "https://d.pcs.baidu.com"
	DefaultPCSBaseURL    = "https://pcs.baidu.com"

	DownloadAPIOfficial = "official"
	DownloadAPICrack    = "crack"

	DefaultOfficialDownloadUA = "pan.baidu.com"
	DefaultCrackUA            = "netdisk"
	DefaultUserAgent          = "pan.baidu.com"

	DefaultListLimit         = 1000
	DefaultUploadConcurrency = 3
	MaxUploadConcurrency     = 32
	DefaultCacheTTL          = 30 * time.Second
	TokenRefreshLeeway       = provider.BaiduPanTokenRefreshLeeway

	DefaultSliceSize int64 = 4 << 20   // 4 MiB (normal user)
	VIPSliceSize     int64 = 16 << 20  // 16 MiB (normal VIP)
	SVIPSliceSize    int64 = 32 << 20  // 32 MiB (super VIP)
	SliceMD5Size     int64 = 256 << 10 // 256 KiB prefix hash for rapid upload
	MaxSliceCount          = 1024

	maxMemorySpoolBytes int64 = 4 << 20
	maxAPIResponseBytes int64 = 16 << 20
	maxRedirectHops           = 10
)

var (
	errUploadIDExpired = errors.New("baidupan uploadid expired")
)

// VerifyResult carries account identity, root path, and active OAuth credentials
// returned by Client.Verify.
type VerifyResult struct {
	UK           int64     `json:"uk"`
	BaiduName    string    `json:"baidu_name"`
	NetdiskName  string    `json:"netdisk_name"`
	AvatarURL    string    `json:"avatar_url,omitempty"`
	VIPType      int       `json:"vip_type"` // 0: normal, 1: VIP, 2: SVIP
	RootPath     string    `json:"root_path"`
	AccessToken  string    `json:"access_token,omitempty"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
}

type userInfoResp struct {
	Errno       int    `json:"errno"`
	Errmsg      string `json:"errmsg"`
	UK          int64  `json:"uk"`
	BaiduName   string `json:"baidu_name"`
	NetdiskName string `json:"netdisk_name"`
	AvatarURL   string `json:"avatar_url"`
	VIPType     int    `json:"vip_type"`
}

type baiduErrorEnvelope struct {
	Errno     int    `json:"errno"`
	Errmsg    string `json:"errmsg"`
	ErrorCode int    `json:"error_code"`
	ErrorMsg  string `json:"error_msg"`
}

type baiduFile struct {
	Category       int    `json:"category"`
	FsID           int64  `json:"fs_id"`
	Size           int64  `json:"size"`
	Path           string `json:"path"`
	ServerFilename string `json:"server_filename"`
	MD5            string `json:"md5"`
	IsDir          int    `json:"isdir"`
	ServerCtime    int64  `json:"server_ctime"`
	ServerMtime    int64  `json:"server_mtime"`
	LocalCtime     int64  `json:"local_ctime"`
	LocalMtime     int64  `json:"local_mtime"`
	Ctime          int64  `json:"ctime"`
	Mtime          int64  `json:"mtime"`
}

type listResp struct {
	Errno int         `json:"errno"`
	List  []baiduFile `json:"list"`
}

type fileMetasResp struct {
	Errno  int    `json:"errno"`
	Errmsg string `json:"errmsg"`
	List   []struct {
		FsID     int64  `json:"fs_id"`
		Filename string `json:"filename"`
		Path     string `json:"path"`
		Dlink    string `json:"dlink"`
		Size     int64  `json:"size"`
		MD5      string `json:"md5"`
	} `json:"list"`
}

type precreateResp struct {
	Errno      int       `json:"errno"`
	Errmsg     string    `json:"errmsg"`
	ReturnType int       `json:"return_type"`
	Path       string    `json:"path"`
	UploadID   string    `json:"uploadid"`
	BlockList  *[]int    `json:"block_list"`
	Info       baiduFile `json:"info"`
}

type createResp struct {
	Errno          int    `json:"errno"`
	Errmsg         string `json:"errmsg"`
	FsID           int64  `json:"fs_id"`
	MD5            string `json:"md5"`
	ServerFilename string `json:"server_filename"`
	Name           string `json:"name"`
	Path           string `json:"path"`
	Size           int64  `json:"size"`
	IsDir          int    `json:"isdir"`
	Ctime          int64  `json:"ctime"`
	Mtime          int64  `json:"mtime"`
}

type locateUploadResp struct {
	ErrorCode int    `json:"error_code"`
	ErrorMsg  string `json:"error_msg"`
	Errno     int    `json:"errno"`
	Host      string `json:"host"`
	Servers   []struct {
		Server string `json:"server"`
	} `json:"servers"`
	BakServers []struct {
		Server string `json:"server"`
	} `json:"bak_servers"`
}

type uploadSliceResp struct {
	MD5       string `json:"md5"`
	Errno     int    `json:"errno"`
	Errmsg    string `json:"errmsg"`
	ErrorCode int    `json:"error_code"`
	ErrorMsg  string `json:"error_msg"`
}

type fileManagerResp struct {
	Errno  int    `json:"errno"`
	Errmsg string `json:"errmsg"`
	Info   []struct {
		Errno int    `json:"errno"`
		Path  string `json:"path"`
	} `json:"info"`
}

type oauthTokenResp struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int    `json:"expires_in"`
	Scope            string `json:"scope"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
	Text             string `json:"text"`
}

type apiError struct {
	HTTPStatus int
	Errno      int
	ErrorCode  int
	Message    string
	RetryAfter time.Duration
	RawBody    []byte
}

func (e *apiError) Error() string {
	var parts []string
	if e.HTTPStatus > 0 && e.HTTPStatus != http.StatusOK {
		parts = append(parts, fmt.Sprintf("http=%d", e.HTTPStatus))
	}
	if e.Errno != 0 {
		parts = append(parts, fmt.Sprintf("errno=%d", e.Errno))
	}
	if e.ErrorCode != 0 {
		parts = append(parts, fmt.Sprintf("error_code=%d", e.ErrorCode))
	}
	if e.Message != "" {
		parts = append(parts, scrubSecrets(e.Message))
	}
	if len(parts) == 0 {
		return "baidupan api error"
	}
	return "baidupan: " + strings.Join(parts, " ")
}

func isAuthErrno(httpStatus, errno, errorCode int) bool {
	if httpStatus == http.StatusUnauthorized {
		return true
	}
	switch errno {
	case -6, 111, 31024, 20016, 20017:
		return true
	}
	switch errorCode {
	case 110, 111, 31024:
		return true
	}
	return false
}

func isRateLimitErrno(httpStatus, errno, errorCode int) bool {
	if httpStatus == http.StatusTooManyRequests {
		return true
	}
	switch errno {
	case 31034, 31360:
		return true
	}
	switch errorCode {
	case 31034, 31360:
		return true
	}
	return false
}

func isNotFoundErrno(httpStatus, errno, errorCode int) bool {
	if httpStatus == http.StatusNotFound {
		return true
	}
	switch errno {
	case -9, 31066:
		return true
	}
	switch errorCode {
	case 31066:
		return true
	}
	return false
}

func isAlreadyExistsErrno(errno, errorCode int) bool {
	return errno == -8 || errno == 31061 || errorCode == 31061
}

func isUploadIDExpiredResponse(errno, errorCode int, rawBody string) bool {
	if errno == 31363 || errorCode == 31363 {
		return true
	}
	lower := strings.ToLower(rawBody)
	return strings.Contains(lower, "uploadid") &&
		(strings.Contains(lower, "invalid") ||
			strings.Contains(lower, "expired") ||
			strings.Contains(lower, "not found"))
}

func parseRetryAfter(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if secs, err := strconv.Atoi(s); err == nil {
		if secs > 0 {
			return time.Duration(secs) * time.Second
		}
		return 0
	}
	if t, err := http.ParseTime(s); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func mapAPIError(e *apiError) error {
	if e == nil {
		return nil
	}
	if isAuthErrno(e.HTTPStatus, e.Errno, e.ErrorCode) {
		return fmt.Errorf("%w: %s", provider.ErrAuthExpired, e.Error())
	}
	if isRateLimitErrno(e.HTTPStatus, e.Errno, e.ErrorCode) {
		return &provider.RateLimitError{
			RetryAfter: e.RetryAfter,
			Message:    e.Error(),
		}
	}
	if isNotFoundErrno(e.HTTPStatus, e.Errno, e.ErrorCode) {
		return fmt.Errorf("%w: %s", provider.ErrNotFound, e.Error())
	}
	return e
}

var (
	secretParamRE = regexp.MustCompile(`(?i)(access_token|refresh_token|client_secret|refresh_ui)=([^\s&"']+)`)
	rawURLRE      = regexp.MustCompile(`https?://[^\s"']+`)
)

func scrubSecrets(s string) string {
	s = secretParamRE.ReplaceAllString(s, "$1=REDACTED")
	return rawURLRE.ReplaceAllStringFunc(s, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.RawQuery == "" {
			return raw
		}
		q := u.Query()
		for _, key := range []string{"access_token", "refresh_token", "client_secret", "refresh_ui"} {
			if q.Has(key) {
				q.Set(key, "REDACTED")
			}
		}
		u.RawQuery = q.Encode()
		return u.String()
	})
}

func wrapHTTPClientError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("baidupan request failed: %s", scrubSecrets(err.Error()))
}

func normalizeMD5(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if isHex32(s) {
		return s
	}
	// Baidu occasionally returns an obfuscated 32-char MD5 where index 9 is 'g'..'v'.
	if len(s) == 32 {
		if dec := decryptBaiduMD5(s); isHex32(dec) {
			return dec
		}
	}
	return ""
}

func isHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < 32; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func decryptBaiduMD5(enc string) string {
	if len(enc) != 32 {
		return ""
	}
	var out strings.Builder
	out.Grow(32)
	for i := 0; i < 32; i++ {
		var n int64
		if i == 9 {
			ch := enc[i]
			if ch < 'g' || ch > 'v' {
				return ""
			}
			n = int64(ch - 'g')
		} else {
			v, err := strconv.ParseInt(enc[i:i+1], 16, 64)
			if err != nil {
				return ""
			}
			n = v
		}
		out.WriteString(strconv.FormatInt(n^int64(15&i), 16))
	}
	s := out.String()
	if len(s) != 32 {
		return ""
	}
	return s[8:16] + s[:8] + s[24:32] + s[16:24]
}
