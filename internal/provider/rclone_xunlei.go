package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
)

// XunleiOptions carries the settings required to construct the Xunlei Pan client.
type XunleiOptions struct {
	AccessToken           string
	RefreshToken          string
	TokenExpiresAt        time.Time
	ClientID              string
	ClientSecret          string
	ClientVersion         string
	PackageName           string
	DeviceID              string
	UserID                string
	UserAgent             string
	DownloadUserAgent     string
	APIBaseURL            string
	AuthBaseURL           string
	RootFolderID          string
	Space                 string
	CaptchaToken          string
	CaptchaAlgorithms     []string
	CaptchaSign           string
	CaptchaTimestamp      string
	HTTPClient            *http.Client
	ProxyURL              string
	InsecureSkipVerify    bool
	RateLimitQPS          float64
	Pacer                 *AdaptivePacer
	UploadConcurrency     int
	UploadChunkSize       int64
	UploadMinPartSize     int64
	OnCredentialUpdate    func(map[string]string) error
	SkipCredentialRefresh bool
}

// XunleiOpener constructs a Xunlei Pan Backend from XunleiOptions.
// Registered via RegisterXunleiOpener to keep internal/provider decoupled from
// internal/provider/xunlei without circular imports.
type XunleiOpener func(ctx context.Context, opts XunleiOptions) (Backend, error)

var (
	xunleiOpenerMu sync.RWMutex
	xunleiOpenerFn XunleiOpener
)

// RegisterXunleiOpener registers the global Xunlei Pan backend constructor used by Factory.Open.
func RegisterXunleiOpener(opener XunleiOpener) {
	xunleiOpenerMu.Lock()
	xunleiOpenerFn = opener
	xunleiOpenerMu.Unlock()
}

// GetXunleiOpener returns the currently registered global XunleiOpener, or nil if unset.
func GetXunleiOpener() XunleiOpener {
	xunleiOpenerMu.RLock()
	fn := xunleiOpenerFn
	xunleiOpenerMu.RUnlock()
	return fn
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:        string(DriverXunlei),
		Description: "Xunlei Cloud Drive",
		Overview:    &overview.BackendConfig{},
		NewFs:       newXunleiFs,
		Options: []fs.Option{
			{Name: "access_token", Help: "Xunlei access token.", Sensitive: true},
			{Name: "refresh_token", Help: "Xunlei refresh token.", Sensitive: true},
			{Name: "token_expires_at", Help: "RFC3339 access token expiry.", Advanced: true},
			{Name: "client_id", Help: "Xunlei client ID.", Advanced: true},
			{Name: "client_secret", Help: "Xunlei client secret.", Sensitive: true, Advanced: true},
			{Name: "client_version", Help: "Xunlei client version.", Advanced: true},
			{Name: "package_name", Help: "Xunlei Android package name.", Advanced: true},
			{Name: "device_id", Help: "Xunlei device ID.", Advanced: true},
			{Name: "user_id", Help: "Xunlei user ID.", Advanced: true},
			{Name: "user_agent", Help: "Xunlei API User-Agent.", Advanced: true},
			{Name: "download_user_agent", Help: "Xunlei download User-Agent.", Advanced: true},
			{Name: "api_base_url", Help: "Xunlei API base URL.", Advanced: true},
			{Name: "auth_base_url", Help: "Xunlei auth base URL.", Advanced: true},
			{Name: "root_folder_id", Help: "Xunlei root folder ID.", Advanced: true},
			{Name: "space", Help: "Xunlei drive space.", Advanced: true},
			{Name: "captcha_token", Help: "Xunlei captcha token.", Sensitive: true, Advanced: true},
			{Name: "captcha_algorithms", Help: "Comma-separated captcha signature algorithms.", Advanced: true},
			{Name: "captcha_sign", Help: "Precomputed captcha signature.", Advanced: true},
			{Name: "captcha_timestamp", Help: "Captcha signature timestamp.", Advanced: true},
			{Name: "upload_concurrency", Help: "Multipart upload concurrency.", Advanced: true},
			{Name: "upload_chunk_size_mb", Help: "Multipart upload chunk size in MiB.", Advanced: true},
			{Name: "upload_min_part_size_mb", Help: "Minimum multipart part size in MiB.", Advanced: true},
			{Name: "skip_credential_refresh", Help: "Do not refresh an expired access token.", Advanced: true},
			{Name: "rate_limit_qps", Help: "API requests per second.", Advanced: true},
			{Name: "proxy_url", Help: "Per-remote proxy URL or direct.", Advanced: true},
			{Name: "insecure_skip_verify", Help: "Skip TLS verification.", Advanced: true},
		},
	})
}

// ParseXunleiTokenExpiry parses the optional access token expiry used by Xunlei connections.
func ParseXunleiTokenExpiry(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		expiresAt, err = time.Parse(time.RFC3339, value)
		if err != nil {
			return time.Time{}, errors.New("迅雷云盘 token_expires_at 必须为 RFC3339 时间")
		}
	}
	return expiresAt.UTC(), nil
}

func xunleiOptions(get func(string) string) (XunleiOptions, error) {
	expiresAt, err := ParseXunleiTokenExpiry(get("token_expires_at"))
	if err != nil {
		return XunleiOptions{}, err
	}
	var algorithms []string
	for _, item := range strings.Split(get("captcha_algorithms"), ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			algorithms = append(algorithms, trimmed)
		}
	}
	var chunkSize int64
	if mb := parsePositiveInt(get("upload_chunk_size_mb")); mb > 0 {
		chunkSize = int64(mb) << 20
	}
	var minPartSize int64
	if mb := parsePositiveInt(get("upload_min_part_size_mb")); mb > 0 {
		minPartSize = int64(mb) << 20
	}
	return XunleiOptions{
		AccessToken:           strings.TrimSpace(get("access_token")),
		RefreshToken:          strings.TrimSpace(get("refresh_token")),
		TokenExpiresAt:        expiresAt,
		ClientID:              strings.TrimSpace(get("client_id")),
		ClientSecret:          get("client_secret"),
		ClientVersion:         strings.TrimSpace(get("client_version")),
		PackageName:           strings.TrimSpace(get("package_name")),
		DeviceID:              strings.TrimSpace(get("device_id")),
		UserID:                strings.TrimSpace(get("user_id")),
		UserAgent:             strings.TrimSpace(get("user_agent")),
		DownloadUserAgent:     strings.TrimSpace(get("download_user_agent")),
		APIBaseURL:            strings.TrimSpace(get("api_base_url")),
		AuthBaseURL:           strings.TrimSpace(get("auth_base_url")),
		RootFolderID:          strings.TrimSpace(get("root_folder_id")),
		Space:                 strings.TrimSpace(get("space")),
		CaptchaToken:          strings.TrimSpace(get("captcha_token")),
		CaptchaAlgorithms:     algorithms,
		CaptchaSign:           strings.TrimSpace(get("captcha_sign")),
		CaptchaTimestamp:      strings.TrimSpace(get("captcha_timestamp")),
		ProxyURL:              strings.TrimSpace(get("proxy_url")),
		InsecureSkipVerify:    parseBoolFlag(get("insecure_skip_verify")),
		RateLimitQPS:          parsePositiveFloat(get("rate_limit_qps")),
		UploadConcurrency:     parsePositiveInt(get("upload_concurrency")),
		UploadChunkSize:       chunkSize,
		UploadMinPartSize:     minPartSize,
		SkipCredentialRefresh: parseBoolFlag(get("skip_credential_refresh")),
	}, nil
}

func newXunleiFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener := openers.xunlei
	if opener == nil {
		opener = GetXunleiOpener()
	}
	if opener == nil {
		return nil, errors.New("xunlei backend opener is not registered: call provider.RegisterXunleiOpener first")
	}
	get := func(key string) string {
		value, _ := m.Get(key)
		return value
	}
	opts, err := xunleiOptions(get)
	if err != nil {
		return nil, err
	}
	opts.Pacer = openers.pacer
	ci := fs.GetConfig(ctx)
	if ci != nil {
		if opts.ProxyURL == "" {
			opts.ProxyURL = ci.HTTPProxy
		}
		opts.InsecureSkipVerify = opts.InsecureSkipVerify || ci.InsecureSkipVerify
	}
	if !opts.SkipCredentialRefresh {
		if openers.persist != nil {
			opts.OnCredentialUpdate = openers.persist
		} else {
			opts.OnCredentialUpdate = func(changes map[string]string) error {
				for key, value := range changes {
					m.Set(key, value)
				}
				return nil
			}
		}
	}
	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, err
	}
	return wrapBackendAsFs(ctx, DriverXunlei, name, root, backend, hash.NewHashSet())
}
