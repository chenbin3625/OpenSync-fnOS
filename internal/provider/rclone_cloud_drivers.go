package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
)

// Cloud189Options carries all settings required to construct a Tianyi Cloud (189PC) backend.
type Cloud189Options struct {
	LoginType          string // "password" (default) or "qrcode"
	Username           string
	Password           string
	ValidateCode       string
	SmsCode            string
	AccessToken        string
	RefreshToken       string
	SessionKey         string
	SessionSecret      string
	DeviceID           string
	ClientSn           string
	JgOpenId           string
	UserFinger         string
	Type               string // "personal" (default) or "family"
	FamilyID           string
	RootFolderID       string
	RapidUpload        bool
	FamilyTransfer     bool
	UploadConcurrency  int
	UserAgent          string
	HTTPClient         *http.Client
	ProxyURL           string
	InsecureSkipVerify bool
	RateLimitQPS       float64
	Pacer              *AdaptivePacer
	OnCredentialUpdate func(changes map[string]string) error

	// Optional endpoint overrides (for tests).
	APIBaseURL    string
	AuthBaseURL   string
	UploadBaseURL string
}

// Cloud189Opener constructs a Tianyi Cloud (189PC) Backend from Cloud189Options.
type Cloud189Opener func(ctx context.Context, opts Cloud189Options) (Backend, error)

// Cloud139Options carries all settings required to construct a China Mobile Cloud Drive
// (139 new personal cloud) backend.
type Cloud139Options struct {
	Authorization              string // base64("pc:<account>:<token>") with or without "Basic "
	TokenExpiresAt             time.Time
	RootFolderID               string // defaults to "/"
	ClientType                 string // "pc" (default, 500GB cap) or "web" (50GB cap)
	RemoveWay                  string // "trash" (default) or "delete"
	CustomUploadPartSize       int64
	UploadConcurrency          int
	UserAgent                  string
	HTTPClient                 *http.Client
	ProxyURL                   string
	InsecureSkipVerify         bool
	RateLimitQPS               float64
	Pacer                      *AdaptivePacer
	OnAuthorizationUpdate      func(authorization string, expiresAt time.Time)
	OnAuthorizationUpdateError func(authorization string, expiresAt time.Time) error

	// Optional endpoint overrides (for tests).
	RouteBaseURL    string
	PersonalBaseURL string
	RefreshURL      string
	WebOrigin       string
}

// Cloud139Opener constructs a China Mobile Cloud Drive Backend from Cloud139Options.
type Cloud139Opener func(ctx context.Context, opts Cloud139Options) (Backend, error)

const Pan115LoginCookie = "cookie"

// Pan115Options carries the settings for the 115 Open or Cookie backend.
type Pan115Options struct {
	LoginMode          string
	Cookie             string
	ClientID           string
	ClientSecret       string
	AccessToken        string
	RefreshToken       string
	TokenExpiresAt     time.Time
	RootFolderID       string
	PageSize           int
	UploadConcurrency  int
	UserAgent          string
	HTTPClient         *http.Client
	ProxyURL           string
	InsecureSkipVerify bool
	RateLimitQPS       float64
	Pacer              *AdaptivePacer
	OnTokenUpdate      func(accessToken, refreshToken string, expiresAt time.Time)

	// Optional endpoint overrides (for tests).
	APIBaseURL      string
	PassportBaseURL string
	UploadBaseURL   string
	CookieBaseURL   string
}

// Pan115Opener constructs a 115 backend from Pan115Options.
type Pan115Opener func(ctx context.Context, opts Pan115Options) (Backend, error)

// AliyunDriveOptions carries all settings required to construct an AliyunDrive Open backend.
type AliyunDriveOptions struct {
	DriveType          string // "resource" (default), "backup", "default"
	DriveID            string
	ClientID           string
	ClientSecret       string
	RefreshToken       string
	AccessToken        string
	TokenExpiresAt     time.Time
	OAuthTokenURL      string
	RootFolderID       string
	RemoveWay          string // "trash" (default) or "delete"
	RapidUpload        bool
	InternalUpload     bool
	UploadConcurrency  int
	UserAgent          string
	HTTPClient         *http.Client
	ProxyURL           string
	InsecureSkipVerify bool
	RateLimitQPS       float64
	Pacer              *AdaptivePacer
	OnCredentialUpdate func(changes map[string]string)

	// Optional endpoint overrides (for tests).
	APIBaseURL   string
	OAuthBaseURL string
}

// AliyunDriveOpener constructs an AliyunDrive Open Backend from AliyunDriveOptions.
type AliyunDriveOpener func(ctx context.Context, opts AliyunDriveOptions) (Backend, error)

// BaiduPanOptions carries all settings required to construct a Baidu Netdisk OpenAPI backend.
type BaiduPanOptions struct {
	ClientID             string
	ClientSecret         string
	RefreshToken         string
	AccessToken          string
	TokenExpiresAt       time.Time
	OAuthTokenURL        string
	RootPath             string // defaults to "/"
	DownloadAPI          string // "official" (default) or "crack"
	CustomCrackUA        string
	UploadAPI            string
	UseDynamicUploadAPI  bool
	CustomUploadPartSize int64
	UploadConcurrency    int
	UserAgent            string
	HTTPClient           *http.Client
	ProxyURL             string
	InsecureSkipVerify   bool
	RateLimitQPS         float64
	Pacer                *AdaptivePacer
	OnTokenUpdate        func(accessToken, refreshToken string, expiresAt time.Time)
	Session              *BaiduPanSession
	// SkipRefresh prevents read-only diagnostics from consuming a one-time
	// refresh token. Saved connections still refresh normally.
	SkipRefresh bool

	// Optional endpoint overrides (for tests).
	APIBaseURL    string
	OAuthBaseURL  string
	UploadBaseURL string
}

// BaiduPanOpener constructs a Baidu Netdisk Backend from BaiduPanOptions.
type BaiduPanOpener func(ctx context.Context, opts BaiduPanOptions) (Backend, error)

// BaiduPanDownload carries the filemetas checksum for this specific download link.
type BaiduPanDownload struct {
	io.ReadCloser
	RemoteID string
	MD5      string
}

var (
	cloud189OpenerMu    sync.RWMutex
	cloud189OpenerFn    Cloud189Opener
	cloud139OpenerMu    sync.RWMutex
	cloud139OpenerFn    Cloud139Opener
	pan115OpenerMu      sync.RWMutex
	pan115OpenerFn      Pan115Opener
	aliyundriveOpenerMu sync.RWMutex
	aliyundriveOpenerFn AliyunDriveOpener
	baidupanOpenerMu    sync.RWMutex
	baidupanOpenerFn    BaiduPanOpener
)

func RegisterCloud189Opener(opener Cloud189Opener) {
	cloud189OpenerMu.Lock()
	cloud189OpenerFn = opener
	cloud189OpenerMu.Unlock()
}

func GetCloud189Opener() Cloud189Opener {
	cloud189OpenerMu.RLock()
	fn := cloud189OpenerFn
	cloud189OpenerMu.RUnlock()
	return fn
}

func RegisterCloud139Opener(opener Cloud139Opener) {
	cloud139OpenerMu.Lock()
	cloud139OpenerFn = opener
	cloud139OpenerMu.Unlock()
}

func GetCloud139Opener() Cloud139Opener {
	cloud139OpenerMu.RLock()
	fn := cloud139OpenerFn
	cloud139OpenerMu.RUnlock()
	return fn
}

func RegisterPan115Opener(opener Pan115Opener) {
	pan115OpenerMu.Lock()
	pan115OpenerFn = opener
	pan115OpenerMu.Unlock()
}

func GetPan115Opener() Pan115Opener {
	pan115OpenerMu.RLock()
	fn := pan115OpenerFn
	pan115OpenerMu.RUnlock()
	return fn
}

func RegisterAliyunDriveOpener(opener AliyunDriveOpener) {
	aliyundriveOpenerMu.Lock()
	aliyundriveOpenerFn = opener
	aliyundriveOpenerMu.Unlock()
}

func GetAliyunDriveOpener() AliyunDriveOpener {
	aliyundriveOpenerMu.RLock()
	fn := aliyundriveOpenerFn
	aliyundriveOpenerMu.RUnlock()
	return fn
}

func RegisterBaiduPanOpener(opener BaiduPanOpener) {
	baidupanOpenerMu.Lock()
	baidupanOpenerFn = opener
	baidupanOpenerMu.Unlock()
}

func GetBaiduPanOpener() BaiduPanOpener {
	baidupanOpenerMu.RLock()
	fn := baidupanOpenerFn
	baidupanOpenerMu.RUnlock()
	return fn
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:        string(DriverCloud189),
		Description: "Tianyi Cloud 189PC (opensync pure-Go backend)",
		NewFs:       newCloud189Fs,
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{Name: "login_type", Help: "Login type: password or qrcode."},
			{Name: "username", Help: "Tianyi Cloud username / phone number."},
			{Name: "password", Help: "Tianyi Cloud password.", Sensitive: true},
			{Name: "validate_code", Help: "Optional image captcha code.", Advanced: true},
			{Name: "sms_code", Help: "Optional SMS second-device verification code.", Advanced: true},
			{Name: "access_token", Help: "Cached access token.", Sensitive: true},
			{Name: "refresh_token", Help: "Cached refresh token.", Sensitive: true},
			{Name: "session_key", Help: "Cached PC session key.", Sensitive: true, Advanced: true},
			{Name: "session_secret", Help: "Cached PC session secret.", Sensitive: true, Advanced: true},
			{Name: "device_id", Help: "DEVICEID cookie from verification.", Advanced: true},
			{Name: "client_sn", Help: "Optional client serial number.", Advanced: true},
			{Name: "jg_open_id", Help: "Optional push open ID.", Advanced: true},
			{Name: "user_finger", Help: "Device fingerprint.", Advanced: true},
			{Name: "type", Help: "Space type: personal or family."},
			{Name: "family_id", Help: "Family cloud ID when type=family.", Advanced: true},
			{Name: "root_folder_id", Help: "Root folder ID (defaults to -11).", Advanced: true},
			{Name: "rapid_upload", Help: "Enable rapid upload.", Advanced: true},
			{Name: "family_transfer", Help: "Enable family cloud transfer upload.", Advanced: true},
			{Name: "upload_concurrency", Help: "Concurrent upload parts.", Advanced: true},
			{Name: "user_agent", Help: "Override User-Agent.", Advanced: true},
			{Name: "rate_limit_qps", Help: "API rate limit QPS.", Advanced: true},
			{Name: "proxy_url", Help: "Per-remote proxy URL.", Advanced: true},
			{Name: "insecure_skip_verify", Help: "Skip TLS verification.", Advanced: true},
			{Name: "api_base_url", Help: "Override API base URL (for testing).", Advanced: true},
			{Name: "auth_base_url", Help: "Override Auth base URL (for testing).", Advanced: true},
			{Name: "upload_base_url", Help: "Override Upload base URL (for testing).", Advanced: true},
		},
	})

	fs.Register(&fs.RegInfo{
		Name:        string(DriverCloud139),
		Description: "China Mobile Cloud Drive 139 New Personal (opensync pure-Go backend)",
		NewFs:       newCloud139Fs,
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{Name: "authorization", Help: "China Mobile Cloud Drive Authorization token (Basic base64).", Sensitive: true},
			{Name: "token_expires_at", Help: "RFC3339 token expiration timestamp.", Advanced: true},
			{Name: "root_folder_id", Help: "Root folder ID (defaults to /).", Advanced: true},
			{Name: "client_type", Help: "Client type header: pc (500GB cap) or web (50GB cap).", Advanced: true},
			{Name: "remove_way", Help: "Deletion mode: trash or delete.", Advanced: true},
			{Name: "custom_upload_part_size", Help: "Custom upload part size in bytes.", Advanced: true},
			{Name: "upload_concurrency", Help: "Concurrent upload parts (1-6).", Advanced: true},
			{Name: "user_agent", Help: "Override User-Agent.", Advanced: true},
			{Name: "rate_limit_qps", Help: "API rate limit QPS.", Advanced: true},
			{Name: "proxy_url", Help: "Per-remote proxy URL.", Advanced: true},
			{Name: "insecure_skip_verify", Help: "Skip TLS verification.", Advanced: true},
			{Name: "route_base_url", Help: "Override Route base URL (for testing).", Advanced: true},
			{Name: "personal_base_url", Help: "Override Personal cloud base URL (for testing).", Advanced: true},
			{Name: "refresh_url", Help: "Override AAS refresh URL (for testing).", Advanced: true},
			{Name: "web_origin", Help: "Override Web origin header (for testing).", Advanced: true},
		},
	})

	fs.Register(&fs.RegInfo{
		Name:        string(DriverPan115),
		Description: "115 Pan (opensync pure-Go backend)",
		NewFs:       newPan115Fs,
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{Name: "login_mode", Help: "115 login mode: open (default) or cookie."},
			{Name: "cookie", Help: "115 account Cookie.", Sensitive: true},
			{Name: "client_id", Help: "115 OpenAPI Client ID (AppID)."},
			{Name: "client_secret", Help: "115 OpenAPI Client Secret.", Sensitive: true},
			{Name: "access_token", Help: "115 OpenAPI Access Token.", Sensitive: true},
			{Name: "refresh_token", Help: "115 OpenAPI Refresh Token.", Sensitive: true},
			{Name: "token_expires_at", Help: "RFC3339 token expiration timestamp.", Advanced: true},
			{Name: "root_folder_id", Help: "Root folder ID (defaults to 0).", Advanced: true},
			{Name: "page_size", Help: "List page size (defaults to 200).", Advanced: true},
			{Name: "upload_concurrency", Help: "Concurrent OSS upload parts.", Advanced: true},
			{Name: "user_agent", Help: "Override User-Agent.", Advanced: true},
			{Name: "rate_limit_qps", Help: "API rate limit QPS.", Advanced: true},
			{Name: "proxy_url", Help: "Per-remote proxy URL.", Advanced: true},
			{Name: "insecure_skip_verify", Help: "Skip TLS verification.", Advanced: true},
			{Name: "api_base_url", Help: "Override API base URL (for testing).", Advanced: true},
			{Name: "passport_base_url", Help: "Override Passport base URL (for testing).", Advanced: true},
			{Name: "upload_base_url", Help: "Override Upload base URL (for testing).", Advanced: true},
		},
	})

	fs.Register(&fs.RegInfo{
		Name:        string(DriverAliyunDrive),
		Description: "AliyunDrive OpenAPI (opensync pure-Go backend)",
		NewFs:       newAliyunDriveFs,
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{Name: "drive_type", Help: "Drive space: resource, backup, or default."},
			{Name: "drive_id", Help: "Resolved AliyunDrive drive_id.", Advanced: true},
			{Name: "client_id", Help: "AliyunDrive OpenAPI Client ID."},
			{Name: "client_secret", Help: "AliyunDrive OpenAPI Client Secret.", Sensitive: true},
			{Name: "refresh_token", Help: "AliyunDrive OAuth Refresh Token.", Sensitive: true},
			{Name: "access_token", Help: "Cached Access Token.", Sensitive: true},
			{Name: "token_expires_at", Help: "RFC3339 token expiration timestamp.", Advanced: true},
			{Name: "oauth_token_url", Help: "Optional online token renew URL.", Advanced: true},
			{Name: "root_folder_id", Help: "Root folder ID (defaults to root).", Advanced: true},
			{Name: "remove_way", Help: "Deletion mode: trash or delete.", Advanced: true},
			{Name: "rapid_upload", Help: "Enable SHA1/proof_code rapid upload.", Advanced: true},
			{Name: "internal_upload", Help: "Use Aliyun Beijing internal OSS endpoint.", Advanced: true},
			{Name: "upload_concurrency", Help: "Concurrent upload parts.", Advanced: true},
			{Name: "user_agent", Help: "Override User-Agent.", Advanced: true},
			{Name: "rate_limit_qps", Help: "API rate limit QPS.", Advanced: true},
			{Name: "proxy_url", Help: "Per-remote proxy URL.", Advanced: true},
			{Name: "insecure_skip_verify", Help: "Skip TLS verification.", Advanced: true},
			{Name: "api_base_url", Help: "Override API base URL (for testing).", Advanced: true},
			{Name: "oauth_base_url", Help: "Override OAuth base URL (for testing).", Advanced: true},
		},
	})

	fs.Register(&fs.RegInfo{
		Name:        string(DriverBaiduPan),
		Description: "Baidu Netdisk OpenAPI (opensync pure-Go backend)",
		NewFs:       newBaiduPanFs,
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{Name: "client_id", Help: "Baidu Netdisk OpenAPI AppKey (client_id)."},
			{Name: "client_secret", Help: "Baidu Netdisk OpenAPI SecretKey (client_secret).", Sensitive: true},
			{Name: "refresh_token", Help: "Baidu Netdisk OAuth Refresh Token.", Sensitive: true},
			{Name: "access_token", Help: "Cached Access Token.", Sensitive: true},
			{Name: "token_expires_at", Help: "RFC3339 token expiration timestamp.", Advanced: true},
			{Name: "oauth_token_url", Help: "Optional online token renew URL.", Advanced: true},
			{Name: "root_path", Help: "Root path on Baidu Netdisk (defaults to /).", Advanced: true},
			{Name: "download_api", Help: "Download API mode: official or crack.", Advanced: true},
			{Name: "custom_crack_ua", Help: "Custom UA for crack download API.", Advanced: true},
			{Name: "upload_api", Help: "Fallback PCS upload API domain.", Advanced: true},
			{Name: "use_dynamic_upload_api", Help: "Dynamically resolve upload server.", Advanced: true},
			{Name: "custom_upload_part_size", Help: "Custom upload slice size in bytes.", Advanced: true},
			{Name: "upload_concurrency", Help: "Concurrent upload slices.", Advanced: true},
			{Name: "user_agent", Help: "Override User-Agent.", Advanced: true},
			{Name: "rate_limit_qps", Help: "API rate limit QPS.", Advanced: true},
			{Name: "proxy_url", Help: "Per-remote proxy URL.", Advanced: true},
			{Name: "insecure_skip_verify", Help: "Skip TLS verification.", Advanced: true},
			{Name: "api_base_url", Help: "Override API base URL (for testing).", Advanced: true},
			{Name: "oauth_base_url", Help: "Override OAuth base URL (for testing).", Advanced: true},
			{Name: "upload_base_url", Help: "Override Upload base URL (for testing).", Advanced: true},
			{Name: "skip_credential_refresh", Help: "Do not refresh an expired access token.", Advanced: true},
		},
	})
}

func parseRFC3339Time(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return parsed.UTC()
	}
	if parsed, err := time.Parse(time.RFC3339, s); err == nil {
		return parsed.UTC()
	}
	return time.Time{}
}

func parsePositiveFloat(raw string) float64 {
	if s := strings.TrimSpace(raw); s != "" {
		if parsed, err := strconv.ParseFloat(s, 64); err == nil && parsed > 0 {
			return parsed
		}
	}
	return 0
}

func parsePositiveInt(raw string) int {
	if s := strings.TrimSpace(raw); s != "" {
		if parsed, err := strconv.Atoi(s); err == nil && parsed > 0 {
			return parsed
		}
	}
	return 0
}

func parsePositiveInt64(raw string) int64 {
	if s := strings.TrimSpace(raw); s != "" {
		if parsed, err := strconv.ParseInt(s, 10, 64); err == nil && parsed > 0 {
			return parsed
		}
	}
	return 0
}

func parseBoolDefault(raw string, def bool) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return def
	}
	return parseBoolFlag(s)
}

func resolveRcloneHTTPClient(ctx context.Context, m configmap.Mapper, timeout time.Duration) (string, bool, *http.Client, error) {
	proxyURL, _ := m.Get("proxy_url")
	insecureStr, _ := m.Get("insecure_skip_verify")
	ci := fs.GetConfig(ctx)
	if strings.TrimSpace(proxyURL) == "" && ci != nil && ci.HTTPProxy != "" {
		proxyURL = ci.HTTPProxy
	}
	insecure := parseBoolFlag(insecureStr) || (ci != nil && ci.InsecureSkipVerify)
	client, err := NewHTTPClient(proxyURL, insecure, timeout)
	if err != nil {
		return "", false, nil, err
	}
	return proxyURL, insecure, client, nil
}

func newCloud189Fs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener := openers.cloud189
	if opener == nil {
		opener = GetCloud189Opener()
	}
	if opener == nil {
		return nil, errors.New("cloud189 backend opener is not registered: call provider.RegisterCloud189Opener first")
	}

	proxyURL, insecure, httpClient, err := resolveRcloneHTTPClient(ctx, m, 60*time.Second)
	if err != nil {
		return nil, fmt.Errorf("configure cloud189 http client: %w", err)
	}

	get := func(k string) string { v, _ := m.Get(k); return v }
	onCredUpdate := openers.persist
	if onCredUpdate == nil {
		onCredUpdate = func(changes map[string]string) error {
			for k, v := range changes {
				if v != "" {
					m.Set(k, v)
				}
			}
			return nil
		}
	}
	opts := Cloud189Options{
		LoginType:          strings.TrimSpace(get("login_type")),
		Username:           strings.TrimSpace(get("username")),
		Password:           get("password"),
		ValidateCode:       strings.TrimSpace(get("validate_code")),
		SmsCode:            strings.TrimSpace(get("sms_code")),
		AccessToken:        strings.TrimSpace(get("access_token")),
		RefreshToken:       strings.TrimSpace(get("refresh_token")),
		SessionKey:         strings.TrimSpace(get("session_key")),
		SessionSecret:      strings.TrimSpace(get("session_secret")),
		DeviceID:           strings.TrimSpace(get("device_id")),
		ClientSn:           strings.TrimSpace(get("client_sn")),
		JgOpenId:           strings.TrimSpace(get("jg_open_id")),
		UserFinger:         strings.TrimSpace(get("user_finger")),
		Type:               strings.TrimSpace(get("type")),
		FamilyID:           strings.TrimSpace(get("family_id")),
		RootFolderID:       strings.TrimSpace(get("root_folder_id")),
		RapidUpload:        parseBoolDefault(get("rapid_upload"), true),
		FamilyTransfer:     parseBoolFlag(get("family_transfer")),
		UploadConcurrency:  parsePositiveInt(get("upload_concurrency")),
		UserAgent:          strings.TrimSpace(get("user_agent")),
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecure,
		RateLimitQPS:       parsePositiveFloat(get("rate_limit_qps")),
		Pacer:              openers.pacer,
		APIBaseURL:         strings.TrimSpace(get("api_base_url")),
		AuthBaseURL:        strings.TrimSpace(get("auth_base_url")),
		UploadBaseURL:      strings.TrimSpace(get("upload_base_url")),
		OnCredentialUpdate: onCredUpdate,
	}

	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("open cloud189 backend: %w", err)
	}
	return wrapBackendAsFs(ctx, DriverCloud189, name, root, backend, hash.NewHashSet(hash.MD5))
}

func newCloud139Fs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener := openers.cloud139
	if opener == nil {
		opener = GetCloud139Opener()
	}
	if opener == nil {
		return nil, errors.New("cloud139 backend opener is not registered: call provider.RegisterCloud139Opener first")
	}

	proxyURL, insecure, httpClient, err := resolveRcloneHTTPClient(ctx, m, 60*time.Second)
	if err != nil {
		return nil, fmt.Errorf("configure cloud139 http client: %w", err)
	}

	get := func(k string) string { v, _ := m.Get(k); return v }
	auth := strings.TrimSpace(get("authorization"))
	if auth == "" {
		auth = strings.TrimSpace(get("access_token"))
	}
	opts := Cloud139Options{
		Authorization:        auth,
		TokenExpiresAt:       parseRFC3339Time(get("token_expires_at")),
		RootFolderID:         strings.TrimSpace(get("root_folder_id")),
		ClientType:           strings.TrimSpace(get("client_type")),
		RemoveWay:            strings.TrimSpace(get("remove_way")),
		CustomUploadPartSize: parsePositiveInt64(get("custom_upload_part_size")),
		UploadConcurrency:    parsePositiveInt(get("upload_concurrency")),
		UserAgent:            strings.TrimSpace(get("user_agent")),
		HTTPClient:           httpClient,
		ProxyURL:             proxyURL,
		InsecureSkipVerify:   insecure,
		RateLimitQPS:         parsePositiveFloat(get("rate_limit_qps")),
		Pacer:                openers.pacer,
		RouteBaseURL:         strings.TrimSpace(get("route_base_url")),
		PersonalBaseURL:      strings.TrimSpace(get("personal_base_url")),
		RefreshURL:           strings.TrimSpace(get("refresh_url")),
		WebOrigin:            strings.TrimSpace(get("web_origin")),
		OnAuthorizationUpdate: func(newAuth string, exp time.Time) {
			changes := make(map[string]string, 2)
			if newAuth != "" {
				changes["authorization"] = newAuth
			}
			if !exp.IsZero() {
				changes["token_expires_at"] = exp.UTC().Format(time.RFC3339)
			} else {
				changes["token_expires_at"] = ""
			}
			if openers.persist != nil {
				_ = openers.persist(changes)
				return
			}
			for k, v := range changes {
				m.Set(k, v)
			}
		},
	}

	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("open cloud139 backend: %w", err)
	}
	return wrapBackendAsFs(ctx, DriverCloud139, name, root, backend, hash.NewHashSet(hash.SHA256))
}

func newPan115Fs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener := openers.pan115
	if opener == nil {
		opener = GetPan115Opener()
	}
	if opener == nil {
		return nil, errors.New("pan115 backend opener is not registered: call provider.RegisterPan115Opener first")
	}

	proxyURL, insecure, httpClient, err := resolveRcloneHTTPClient(ctx, m, 60*time.Second)
	if err != nil {
		return nil, fmt.Errorf("configure pan115 http client: %w", err)
	}

	get := func(k string) string { v, _ := m.Get(k); return v }
	opts := Pan115Options{
		LoginMode:          get("login_mode"),
		Cookie:             get("cookie"),
		ClientID:           strings.TrimSpace(get("client_id")),
		ClientSecret:       strings.TrimSpace(get("client_secret")),
		AccessToken:        strings.TrimSpace(get("access_token")),
		RefreshToken:       strings.TrimSpace(get("refresh_token")),
		TokenExpiresAt:     parseRFC3339Time(get("token_expires_at")),
		RootFolderID:       strings.TrimSpace(get("root_folder_id")),
		PageSize:           parsePositiveInt(get("page_size")),
		UploadConcurrency:  parsePositiveInt(get("upload_concurrency")),
		UserAgent:          strings.TrimSpace(get("user_agent")),
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecure,
		RateLimitQPS:       parsePositiveFloat(get("rate_limit_qps")),
		Pacer:              openers.pacer,
		APIBaseURL:         strings.TrimSpace(get("api_base_url")),
		PassportBaseURL:    strings.TrimSpace(get("passport_base_url")),
		UploadBaseURL:      strings.TrimSpace(get("upload_base_url")),
		OnTokenUpdate: func(accessTok, refreshTok string, exp time.Time) {
			changes := make(map[string]string, 3)
			if accessTok != "" {
				changes["access_token"] = accessTok
			}
			if refreshTok != "" {
				changes["refresh_token"] = refreshTok
			}
			if !exp.IsZero() {
				changes["token_expires_at"] = exp.UTC().Format(time.RFC3339)
			} else {
				changes["token_expires_at"] = ""
			}
			if openers.persist != nil {
				_ = openers.persist(changes)
				return
			}
			for k, v := range changes {
				m.Set(k, v)
			}
		},
	}

	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("open pan115 backend: %w", err)
	}
	return wrapBackendAsFs(ctx, DriverPan115, name, root, backend, hash.NewHashSet(hash.SHA1))
}

func newAliyunDriveFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener := openers.aliyundrive
	if opener == nil {
		opener = GetAliyunDriveOpener()
	}
	if opener == nil {
		return nil, errors.New("aliyundrive backend opener is not registered: call provider.RegisterAliyunDriveOpener first")
	}

	proxyURL, insecure, httpClient, err := resolveRcloneHTTPClient(ctx, m, 60*time.Second)
	if err != nil {
		return nil, fmt.Errorf("configure aliyundrive http client: %w", err)
	}

	get := func(k string) string { v, _ := m.Get(k); return v }
	oauthURL := strings.TrimSpace(get("oauth_token_url"))
	if oauthURL == "" {
		oauthURL = strings.TrimSpace(get("api_url_address"))
	}
	opts := AliyunDriveOptions{
		DriveType:          strings.TrimSpace(get("drive_type")),
		DriveID:            strings.TrimSpace(get("drive_id")),
		ClientID:           strings.TrimSpace(get("client_id")),
		ClientSecret:       strings.TrimSpace(get("client_secret")),
		RefreshToken:       strings.TrimSpace(get("refresh_token")),
		AccessToken:        strings.TrimSpace(get("access_token")),
		TokenExpiresAt:     parseRFC3339Time(get("token_expires_at")),
		OAuthTokenURL:      oauthURL,
		RootFolderID:       strings.TrimSpace(get("root_folder_id")),
		RemoveWay:          strings.TrimSpace(get("remove_way")),
		RapidUpload:        parseBoolDefault(get("rapid_upload"), true),
		InternalUpload:     parseBoolFlag(get("internal_upload")),
		UploadConcurrency:  parsePositiveInt(get("upload_concurrency")),
		UserAgent:          strings.TrimSpace(get("user_agent")),
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecure,
		RateLimitQPS:       parsePositiveFloat(get("rate_limit_qps")),
		Pacer:              openers.pacer,
		APIBaseURL:         strings.TrimSpace(get("api_base_url")),
		OAuthBaseURL:       strings.TrimSpace(get("oauth_base_url")),
		OnCredentialUpdate: func(changes map[string]string) {
			if openers.persist != nil {
				_ = openers.persist(changes)
				return
			}
			for k, v := range changes {
				if v != "" {
					m.Set(k, v)
				}
			}
		},
	}

	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("open aliyundrive backend: %w", err)
	}
	return wrapBackendAsFs(ctx, DriverAliyunDrive, name, root, backend, hash.NewHashSet(hash.SHA1))
}

func newBaiduPanFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener := openers.baidupan
	if opener == nil {
		opener = GetBaiduPanOpener()
	}
	if opener == nil {
		return nil, errors.New("baidupan backend opener is not registered: call provider.RegisterBaiduPanOpener first")
	}

	proxyURL, insecure, httpClient, err := resolveRcloneHTTPClient(ctx, m, 60*time.Second)
	if err != nil {
		return nil, fmt.Errorf("configure baidupan http client: %w", err)
	}

	get := func(k string) string { v, _ := m.Get(k); return v }
	oauthURL := strings.TrimSpace(get("oauth_token_url"))
	if oauthURL == "" {
		oauthURL = strings.TrimSpace(get("api_url_address"))
	}
	skipRefresh := parseBoolFlag(get("skip_credential_refresh"))
	session := openers.baidupanSession
	if session == nil {
		var persist func(OAuthToken) error
		if !skipRefresh {
			persist = func(token OAuthToken) error {
				changes := map[string]string{
					"access_token":     token.AccessToken,
					"refresh_token":    token.RefreshToken,
					"token_expires_at": "",
				}
				if !token.Expiry.IsZero() {
					changes["token_expires_at"] = token.Expiry.UTC().Format(time.RFC3339)
				}
				if openers.persist != nil {
					return openers.persist(changes)
				}
				for k, v := range changes {
					m.Set(k, v)
				}
				return nil
			}
		}
		session = NewBaiduPanSession(OAuthToken{
			AccessToken:  strings.TrimSpace(get("access_token")),
			RefreshToken: strings.TrimSpace(get("refresh_token")),
			Expiry:       parseRFC3339Time(get("token_expires_at")),
		}, persist)
	}
	opts := BaiduPanOptions{
		ClientID:             strings.TrimSpace(get("client_id")),
		ClientSecret:         strings.TrimSpace(get("client_secret")),
		RefreshToken:         strings.TrimSpace(get("refresh_token")),
		AccessToken:          strings.TrimSpace(get("access_token")),
		TokenExpiresAt:       parseRFC3339Time(get("token_expires_at")),
		OAuthTokenURL:        oauthURL,
		RootPath:             strings.TrimSpace(get("root_path")),
		DownloadAPI:          strings.TrimSpace(get("download_api")),
		CustomCrackUA:        strings.TrimSpace(get("custom_crack_ua")),
		UploadAPI:            strings.TrimSpace(get("upload_api")),
		UseDynamicUploadAPI:  parseBoolDefault(get("use_dynamic_upload_api"), true),
		CustomUploadPartSize: parsePositiveInt64(get("custom_upload_part_size")),
		UploadConcurrency:    parsePositiveInt(get("upload_concurrency")),
		UserAgent:            strings.TrimSpace(get("user_agent")),
		HTTPClient:           httpClient,
		ProxyURL:             proxyURL,
		InsecureSkipVerify:   insecure,
		RateLimitQPS:         parsePositiveFloat(get("rate_limit_qps")),
		APIBaseURL:           strings.TrimSpace(get("api_base_url")),
		OAuthBaseURL:         strings.TrimSpace(get("oauth_base_url")),
		UploadBaseURL:        strings.TrimSpace(get("upload_base_url")),
		Session:              session,
		SkipRefresh:          skipRefresh,
		Pacer:                openers.pacer,
	}

	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("open baidupan backend: %w", err)
	}
	return wrapBackendAsFs(ctx, DriverBaiduPan, name, root, backend, hash.NewHashSet(hash.MD5))
}

// providerFs adapts any provider.Backend to rclone's fs.Fs so rclone/backend/crypt
// can transparently wrap pure-Go cloud drive backends.
type providerFs struct {
	driver              DriverType
	name                string
	root                string
	backend             Backend
	hashes              hash.Set
	features            *fs.Features
	mkdirParentsOnWrite bool
	confirmedDirsMu     sync.Mutex
	confirmedDirs       map[string]struct{}
}

type putStreamProviderFs struct {
	*providerFs
}

func (f *putStreamProviderFs) PutStream(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.Put(ctx, in, src, options...)
}

func unwrapProviderFs(src fs.Fs) *providerFs {
	switch v := src.(type) {
	case *providerFs:
		return v
	case *putStreamProviderFs:
		return v.providerFs
	default:
		return nil
	}
}

type providerObject struct {
	fs     *providerFs
	remote string
	entry  RemoteEntry
}

var (
	_ fs.Fs          = (*providerFs)(nil)
	_ fs.Mover       = (*providerFs)(nil)
	_ fs.DirMover    = (*providerFs)(nil)
	_ fs.Shutdowner  = (*providerFs)(nil)
	_ fs.PutStreamer = (*putStreamProviderFs)(nil)
	_ BatchDeleter   = (*providerFs)(nil)
	_ BatchMover     = (*providerFs)(nil)
	_ fs.Object      = (*providerObject)(nil)
	_ fs.IDer        = (*providerObject)(nil)
)

const providerConfirmedDirsCap = 4096

func driverMkdirParentsOnWrite(driver DriverType) bool {
	switch driver {
	case DriverPan123, DriverS3, DriverWebDAV, DriverHuaweiDrive:
		return false
	default:
		return true
	}
}

func wrapBackendAsFs(ctx context.Context, driver DriverType, name, root string, backend Backend, hashes hash.Set) (fs.Fs, error) {
	return wrapBackendAsFsWithOptions(ctx, driver, name, root, backend, hashes, true, false)
}

func wrapBackendAsFsWithOptions(
	ctx context.Context,
	driver DriverType,
	name, root string,
	backend Backend,
	hashes hash.Set,
	canHaveEmptyDirs bool,
	putStream bool,
) (fs.Fs, error) {
	normRoot := normalizeRemotePath(root)
	pf := &providerFs{
		driver:              driver,
		name:                name,
		root:                normRoot,
		backend:             backend,
		hashes:              hashes,
		mkdirParentsOnWrite: driverMkdirParentsOnWrite(driver),
	}
	var out fs.Fs = pf
	if putStream {
		out = &putStreamProviderFs{providerFs: pf}
	}
	pf.features = (&fs.Features{
		CanHaveEmptyDirectories: canHaveEmptyDirs,
	}).Fill(ctx, out)

	if normRoot != "" {
		entry, statErr := backend.Stat(ctx, normRoot)
		if statErr == nil && !entry.IsDir {
			parent, _ := splitRemoteParentBase(normRoot)
			pf.root = parent
			return out, fs.ErrorIsFile
		}
	}
	return out, nil
}

func (f *providerFs) Name() string             { return f.name }
func (f *providerFs) Root() string             { return f.root }
func (f *providerFs) String() string           { return fmt.Sprintf("%s:%s", f.driver, f.root) }
func (f *providerFs) Precision() time.Duration { return fs.ModTimeNotSupported }
func (f *providerFs) Hashes() hash.Set         { return f.hashes }
func (f *providerFs) Features() *fs.Features   { return f.features }

func (f *providerFs) fullPath(rel string) string {
	norm := normalizeRemotePath(rel)
	if f.root == "" {
		return norm
	}
	if norm == "" {
		return f.root
	}
	return f.root + "/" + norm
}

func (f *providerFs) stripRoot(rel string) string {
	norm := normalizeRemotePath(rel)
	if f.root == "" {
		return norm
	}
	return strings.TrimPrefix(norm, f.root+"/")
}

func (f *providerFs) ensureParentDir(ctx context.Context, target string) error {
	if !f.mkdirParentsOnWrite {
		return nil
	}
	parent, _ := splitRemoteParentBase(target)
	if parent == "" {
		return nil
	}
	if !FreshMetadataRequired(ctx) {
		f.confirmedDirsMu.Lock()
		_, ok := f.confirmedDirs[parent]
		f.confirmedDirsMu.Unlock()
		if ok {
			return nil
		}
	}
	if _, err := f.backend.Mkdir(ctx, parent); err != nil {
		return err
	}
	f.markDirConfirmed(parent)
	return nil
}

func (f *providerFs) markDirConfirmed(dir string) {
	if !f.mkdirParentsOnWrite || dir == "" {
		return
	}
	f.confirmedDirsMu.Lock()
	if f.confirmedDirs == nil || len(f.confirmedDirs) >= providerConfirmedDirsCap {
		f.confirmedDirs = make(map[string]struct{})
	}
	f.confirmedDirs[dir] = struct{}{}
	f.confirmedDirsMu.Unlock()
}

func (f *providerFs) invalidateDir(dir string) {
	if dir == "" {
		return
	}
	prefix := dir + "/"
	f.confirmedDirsMu.Lock()
	if f.confirmedDirs != nil {
		delete(f.confirmedDirs, dir)
		for k := range f.confirmedDirs {
			if strings.HasPrefix(k, prefix) {
				delete(f.confirmedDirs, k)
			}
		}
	}
	f.confirmedDirsMu.Unlock()
}

// BatchDeleteLimit/IfUnchanged expose the native backend's multi-ID deletion
// capability through the rclone fs wrapper.
func (f *providerFs) BatchDeleteLimit() int {
	if bd, ok := f.backend.(BatchDeleter); ok {
		return bd.BatchDeleteLimit()
	}
	return 0
}

func (f *providerFs) BatchDeleteIfUnchanged(ctx context.Context, reqs []BatchDeleteRequest) []error {
	bd, ok := f.backend.(BatchDeleter)
	if !ok {
		return unsupportedBatchDeleteErrors(len(reqs))
	}
	scoped := make([]BatchDeleteRequest, len(reqs))
	for i, req := range reqs {
		scoped[i] = BatchDeleteRequest{Path: f.fullPath(req.Path), Expected: req.Expected}
	}
	return bd.BatchDeleteIfUnchanged(ctx, scoped)
}

// BatchMoveLimit/IfUnchanged expose the native backend's multi-ID move
// capability through the rclone fs wrapper.
func (f *providerFs) BatchMoveLimit() int {
	if bm, ok := f.backend.(BatchMover); ok {
		return bm.BatchMoveLimit()
	}
	return 0
}

func (f *providerFs) BatchMoveIfUnchanged(ctx context.Context, reqs []BatchMoveRequest) []BatchMoveResult {
	bm, ok := f.backend.(BatchMover)
	if !ok {
		return unsupportedBatchMoveResults(len(reqs))
	}
	scoped := make([]BatchMoveRequest, len(reqs))
	for i, req := range reqs {
		scoped[i] = BatchMoveRequest{Src: f.fullPath(req.Src), Dst: f.fullPath(req.Dst), Expected: req.Expected}
	}
	out := bm.BatchMoveIfUnchanged(ctx, scoped)
	for i := range out {
		if out[i].Err == nil {
			out[i].Entry.RelPath = f.stripRoot(out[i].Entry.RelPath)
		}
	}
	return out
}

func (f *providerFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	dirNorm := normalizeRemotePath(dir)
	entries, err := f.backend.List(ctx, f.fullPath(dirNorm))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fs.ErrorDirNotFound
		}
		return nil, err
	}

	out := make(fs.DirEntries, 0, len(entries))
	for _, e := range entries {
		rel := e.Name
		if dirNorm != "" {
			rel = dirNorm + "/" + e.Name
		}
		if e.IsDir {
			d := fs.NewDir(rel, e.ModTime)
			if e.RemoteID != "" {
				d.SetID(e.RemoteID)
			}
			if e.ParentID != "" {
				d.SetParentID(e.ParentID)
			}
			out = append(out, d)
		} else {
			out = append(out, &providerObject{fs: f, remote: rel, entry: e})
		}
	}
	return out, nil
}

func (f *providerFs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	rel := normalizeRemotePath(remote)
	if rel == "" {
		return nil, fs.ErrorIsDir
	}
	entry, err := f.backend.Stat(ctx, f.fullPath(rel))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	if entry.IsDir {
		return nil, fs.ErrorIsDir
	}
	return &providerObject{fs: f, remote: rel, entry: entry}, nil
}

func (f *providerFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	rel := normalizeRemotePath(src.Remote())
	if rel == "" {
		return nil, fmt.Errorf("%s put requires non-empty remote path", f.driver)
	}
	target := f.fullPath(rel)
	if err := f.ensureParentDir(ctx, target); err != nil {
		return nil, err
	}
	entry, err := f.backend.Put(ctx, target, in, src.Size(), src.ModTime(ctx))
	if err != nil {
		if parent, _ := splitRemoteParentBase(target); parent != "" && errors.Is(err, ErrNotFound) {
			f.invalidateDir(parent)
		}
		return nil, err
	}
	return &providerObject{fs: f, remote: rel, entry: entry}, nil
}

func (f *providerFs) Mkdir(ctx context.Context, dir string) error {
	target := f.fullPath(dir)
	if target == "" {
		return nil
	}
	if _, err := f.backend.Mkdir(ctx, target); err != nil {
		return err
	}
	f.markDirConfirmed(target)
	return nil
}

func (f *providerFs) Rmdir(ctx context.Context, dir string) error {
	target := f.fullPath(dir)
	if target == "" {
		return nil
	}
	ctx = WithFreshMetadata(ctx)
	entry, err := f.backend.Stat(ctx, target)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			f.invalidateDir(target)
			return fs.ErrorDirNotFound
		}
		return err
	}
	if !entry.IsDir {
		return fs.ErrorIsFile
	}
	entries, err := f.backend.List(ctx, target)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			f.invalidateDir(target)
			return fs.ErrorDirNotFound
		}
		return err
	}
	if len(entries) > 0 {
		return fs.ErrorDirectoryNotEmpty
	}
	if err := DeleteIfUnchanged(ctx, f.backend, target, entry); err != nil {
		if errors.Is(err, ErrNotFound) {
			f.invalidateDir(target)
			return fs.ErrorDirNotFound
		}
		return err
	}
	f.invalidateDir(target)
	return nil
}

func (f *providerFs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*providerObject)
	if !ok || srcObj.fs.backend != f.backend {
		return nil, fs.ErrorCantMove
	}
	dstRel := normalizeRemotePath(remote)
	if dstRel == "" {
		return nil, fs.ErrorCantMove
	}
	srcFull := srcObj.fs.fullPath(srcObj.remote)
	dstFull := f.fullPath(dstRel)
	if err := f.ensureParentDir(ctx, dstFull); err != nil {
		return nil, err
	}
	if err := MoveIfUnchanged(WithFreshMetadata(ctx), f.backend, srcFull, dstFull, srcObj.entry); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	updated := srcObj.entry
	updated.RelPath = dstFull
	updated.Name = path.Base(dstRel)
	return &providerObject{fs: f, remote: dstRel, entry: updated}, nil
}

func (f *providerFs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs := unwrapProviderFs(src)
	if srcFs == nil || srcFs.backend != f.backend {
		return fs.ErrorCantDirMove
	}
	srcFull := srcFs.fullPath(srcRemote)
	dstFull := f.fullPath(dstRemote)
	if srcFull == "" || dstFull == "" {
		return fs.ErrorCantDirMove
	}
	ctx = WithFreshMetadata(ctx)
	srcEntry, err := f.backend.Stat(ctx, srcFull)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return fs.ErrorDirNotFound
		}
		return err
	}
	if !srcEntry.IsDir {
		return fs.ErrorIsFile
	}
	if _, err := f.backend.Stat(ctx, dstFull); err == nil {
		return fs.ErrorDirExists
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := f.ensureParentDir(ctx, dstFull); err != nil {
		return err
	}
	if err := MoveIfUnchanged(ctx, f.backend, srcFull, dstFull, srcEntry); err != nil {
		if errors.Is(err, ErrNotFound) {
			return fs.ErrorDirNotFound
		}
		return err
	}
	srcFs.invalidateDir(srcFull)
	f.markDirConfirmed(dstFull)
	return nil
}

func (f *providerFs) Shutdown(ctx context.Context) error {
	if f.backend != nil {
		return f.backend.Close()
	}
	return nil
}

func (o *providerObject) Fs() fs.Info                           { return o.fs }
func (o *providerObject) String() string                        { return o.remote }
func (o *providerObject) Remote() string                        { return o.remote }
func (o *providerObject) ModTime(ctx context.Context) time.Time { return o.entry.ModTime }
func (o *providerObject) Size() int64                           { return o.entry.Size }
func (o *providerObject) ID() string                            { return o.entry.RemoteID }
func (o *providerObject) ParentID() string                      { return o.entry.ParentID }
func (o *providerObject) Storable() bool                        { return true }
func (o *providerObject) SetModTime(ctx context.Context, t time.Time) error {
	return fs.ErrorCantSetModTime
}

func (o *providerObject) ETag() string { return o.entry.ETag }

func (o *providerObject) Hash(ctx context.Context, ty hash.Type) (string, error) {
	switch ty {
	case hash.MD5:
		if o.entry.HashAlgo == HashMD5 {
			return o.entry.Hash, nil
		}
		return "", nil
	case hash.SHA1:
		if o.entry.HashAlgo == HashSHA1 {
			return o.entry.Hash, nil
		}
		return "", nil
	case hash.SHA256:
		if o.entry.HashAlgo == HashSHA256 {
			return o.entry.Hash, nil
		}
		return "", nil
	default:
		return "", hash.ErrUnsupported
	}
}

func (o *providerObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	var offset int64
	var limit int64 = -1

	for _, opt := range options {
		switch x := opt.(type) {
		case *fs.RangeOption:
			offset, limit = x.Decode(o.Size())
		case *fs.SeekOption:
			offset = x.Offset
		}
	}
	if offset < 0 {
		offset = 0
	}

	rc, err := o.fs.backend.Open(ctx, o.fs.fullPath(o.remote), offset)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	if limit >= 0 {
		return &limitedReadCloser{
			Reader: io.LimitReader(rc, limit),
			Closer: rc,
		}, nil
	}
	return rc, nil
}

func (o *providerObject) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	entry, err := o.fs.backend.Put(ctx, o.fs.fullPath(o.remote), in, src.Size(), src.ModTime(ctx))
	if err != nil {
		return err
	}
	o.entry = entry
	return nil
}

func (o *providerObject) Remove(ctx context.Context) error {
	err := DeleteIfUnchanged(WithFreshMetadata(ctx), o.fs.backend, o.fs.fullPath(o.remote), o.entry)
	if errors.Is(err, ErrNotFound) {
		return fs.ErrorObjectNotFound
	}
	return err
}
