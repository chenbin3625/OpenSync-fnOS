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

// GuangYaPanOptions carries the settings required to construct the GuangYaPan client.
type GuangYaPanOptions struct {
	AccessToken           string
	RefreshToken          string
	TokenExpiresAt        time.Time
	ClientID              string
	ClientSecret          string
	DeviceID              string
	DeviceSign            string
	RootFolderID          string
	RootPath              string
	APIBaseURL            string
	AccountBaseURL        string
	UserAgent             string
	HTTPClient            *http.Client
	ProxyURL              string
	InsecureSkipVerify    bool
	RateLimitQPS          float64
	Pacer                 *AdaptivePacer
	UploadConcurrency     int
	OnCredentialUpdate    func(map[string]string) error
	SkipCredentialRefresh bool
}

// GuangYaPanOpener constructs a GuangYaPan Backend from GuangYaPanOptions.
// Registered via RegisterGuangYaPanOpener to keep internal/provider decoupled from
// internal/provider/guangyapan without circular imports.
type GuangYaPanOpener func(ctx context.Context, opts GuangYaPanOptions) (Backend, error)

var (
	guangYaPanOpenerMu sync.RWMutex
	guangYaPanOpenerFn GuangYaPanOpener
)

// RegisterGuangYaPanOpener registers the global GuangYaPan backend constructor used by Factory.Open.
func RegisterGuangYaPanOpener(opener GuangYaPanOpener) {
	guangYaPanOpenerMu.Lock()
	guangYaPanOpenerFn = opener
	guangYaPanOpenerMu.Unlock()
}

// GetGuangYaPanOpener returns the currently registered global GuangYaPanOpener, or nil if unset.
func GetGuangYaPanOpener() GuangYaPanOpener {
	guangYaPanOpenerMu.RLock()
	fn := guangYaPanOpenerFn
	guangYaPanOpenerMu.RUnlock()
	return fn
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:        string(DriverGuangYaPan),
		Description: "GuangYaPan Cloud Drive",
		Overview:    &overview.BackendConfig{},
		NewFs:       newGuangYaPanFs,
		Options: []fs.Option{
			{Name: "access_token", Help: "GuangYaPan access token.", Sensitive: true},
			{Name: "refresh_token", Help: "GuangYaPan refresh token.", Sensitive: true},
			{Name: "token_expires_at", Help: "RFC3339 access token expiry.", Advanced: true},
			{Name: "client_id", Help: "GuangYaPan OAuth client ID.", Advanced: true},
			{Name: "client_secret", Help: "GuangYaPan OAuth client secret.", Sensitive: true, Advanced: true},
			{Name: "device_id", Help: "GuangYaPan device ID.", Advanced: true},
			{Name: "device_sign", Help: "GuangYaPan device signature.", Sensitive: true, Advanced: true},
			{Name: "root_folder_id", Help: "GuangYaPan root folder ID.", Advanced: true},
			{Name: "root_path", Help: "GuangYaPan root folder path.", Advanced: true},
			{Name: "api_base_url", Help: "GuangYaPan API base URL.", Advanced: true},
			{Name: "account_base_url", Help: "GuangYaPan account base URL.", Advanced: true},
			{Name: "user_agent", Help: "GuangYaPan API User-Agent.", Advanced: true},
			{Name: "rate_limit_qps", Help: "API requests per second.", Advanced: true},
			{Name: "proxy_url", Help: "Per-remote proxy URL or direct.", Advanced: true},
			{Name: "insecure_skip_verify", Help: "Skip TLS verification.", Advanced: true},
			{Name: "upload_concurrency", Help: "Multipart upload concurrency.", Advanced: true},
			{Name: "skip_credential_refresh", Help: "Do not refresh an expired access token.", Advanced: true},
		},
	})
}

func guangYaPanOptions(get func(string) string) GuangYaPanOptions {
	return GuangYaPanOptions{
		AccessToken:           strings.TrimSpace(get("access_token")),
		RefreshToken:          strings.TrimSpace(get("refresh_token")),
		TokenExpiresAt:        parseRFC3339Time(get("token_expires_at")),
		ClientID:              strings.TrimSpace(get("client_id")),
		ClientSecret:          get("client_secret"),
		DeviceID:              strings.TrimSpace(get("device_id")),
		DeviceSign:            strings.TrimSpace(get("device_sign")),
		RootFolderID:          strings.TrimSpace(get("root_folder_id")),
		RootPath:              strings.TrimSpace(get("root_path")),
		APIBaseURL:            strings.TrimSpace(get("api_base_url")),
		AccountBaseURL:        strings.TrimSpace(get("account_base_url")),
		UserAgent:             strings.TrimSpace(get("user_agent")),
		ProxyURL:              strings.TrimSpace(get("proxy_url")),
		InsecureSkipVerify:    parseBoolFlag(get("insecure_skip_verify")),
		RateLimitQPS:          parsePositiveFloat(get("rate_limit_qps")),
		UploadConcurrency:     parsePositiveInt(get("upload_concurrency")),
		SkipCredentialRefresh: parseBoolFlag(get("skip_credential_refresh")),
	}
}

func newGuangYaPanFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener := openers.guangyapan
	if opener == nil {
		opener = GetGuangYaPanOpener()
	}
	if opener == nil {
		return nil, errors.New("guangyapan backend opener is not registered: call provider.RegisterGuangYaPanOpener first")
	}
	get := func(key string) string {
		value, _ := m.Get(key)
		return value
	}
	opts := guangYaPanOptions(get)
	opts.Pacer = openers.pacer
	if ci := fs.GetConfig(ctx); ci != nil {
		if opts.ProxyURL == "" {
			opts.ProxyURL = ci.HTTPProxy
		}
		opts.InsecureSkipVerify = opts.InsecureSkipVerify || ci.InsecureSkipVerify
	}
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
	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, err
	}
	return wrapBackendAsFs(ctx, DriverGuangYaPan, name, root, backend, hash.NewHashSet())
}
