package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
)

// WPSOptions carries all settings required to construct the WPS cloud drive backend.
type WPSOptions struct {
	Cookie             string
	Mode               string
	UserAgent          string
	HTTPClient         *http.Client
	ProxyURL           string
	InsecureSkipVerify bool
	RateLimitQPS       float64
	Pacer              *AdaptivePacer
	LoginBaseURL       string
	PersonalBaseURL    string
	BusinessBaseURL    string
	Session            *WPSSession
	OnCookieUpdate     func(newCookie string)
}

// WPSOpener constructs a WPS Backend from WPSOptions.
type WPSOpener func(ctx context.Context, opts WPSOptions) (Backend, error)

var (
	wpsOpenerMu sync.RWMutex
	wpsOpenerFn WPSOpener
)

// RegisterWPSOpener registers the global WPS backend constructor used by
// Factory.Open and the rclone "wps" fs backend.
func RegisterWPSOpener(opener WPSOpener) {
	wpsOpenerMu.Lock()
	wpsOpenerFn = opener
	wpsOpenerMu.Unlock()
}

// GetWPSOpener returns the currently registered global WPSOpener, or nil.
func GetWPSOpener() WPSOpener {
	wpsOpenerMu.RLock()
	opener := wpsOpenerFn
	wpsOpenerMu.RUnlock()
	return opener
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:        string(DriverWPS),
		Description: "WPS Cloud Drive (browser Cookie)",
		Overview:    &overview.BackendConfig{},
		NewFs: func(ctx context.Context, name, root string, mapper configmap.Mapper) (fs.Fs, error) {
			openers := globalStorageRouter.openersFor(name)
			opener := openers.wps
			if opener == nil {
				opener = GetWPSOpener()
			}
			if opener == nil {
				return nil, errors.New("WPS backend opener is not registered: call provider.RegisterWPSOpener first")
			}
			get := func(key string) string {
				value, _ := mapper.Get(key)
				return strings.TrimSpace(value)
			}
			proxyURL := get("proxy_url")
			insecure := parseBoolFlag(get("insecure_skip_verify"))
			if ci := fs.GetConfig(ctx); ci != nil {
				if proxyURL == "" {
					proxyURL = ci.HTTPProxy
				}
				insecure = insecure || ci.InsecureSkipVerify
			}
			backend, err := opener(ctx, WPSOptions{
				Cookie:             get("cookie"),
				Mode:               get("mode"),
				UserAgent:          get("user_agent"),
				ProxyURL:           proxyURL,
				InsecureSkipVerify: insecure,
				RateLimitQPS:       parsePositiveFloat(get("rate_limit_qps")),
				Pacer:              openers.pacer,
				LoginBaseURL:       get("login_base_url"),
				PersonalBaseURL:    get("personal_base_url"),
				BusinessBaseURL:    get("business_base_url"),
				OnCookieUpdate: func(newCookie string) {
					mapper.Set("cookie", newCookie)
				},
			})
			if err != nil {
				return nil, err
			}
			return wrapBackendAsFs(ctx, DriverWPS, name, root, backend, hash.NewHashSet())
		},
		Options: []fs.Option{
			{
				Name:      "cookie",
				Help:      "Browser Cookie header string for WPS (wps_sid).",
				Sensitive: true,
			},
			{
				Name:    "mode",
				Help:    "WPS account mode: auto, personal, or business.",
				Default: "auto",
			},
			{
				Name:     "user_agent",
				Help:     "Override User-Agent header.",
				Advanced: true,
			},
			{
				Name:     "login_base_url",
				Help:     "Override WPS login-state base URL (advanced/testing).",
				Advanced: true,
			},
			{
				Name:     "personal_base_url",
				Help:     "Override WPS personal drive base URL (advanced/testing).",
				Advanced: true,
			},
			{
				Name:     "business_base_url",
				Help:     "Override WPS 365 business drive base URL (advanced/testing).",
				Advanced: true,
			},
			{
				Name:     "rate_limit_qps",
				Help:     "API rate limit in requests per second.",
				Advanced: true,
			},
			{
				Name:     "proxy_url",
				Help:     "Per-remote HTTP/HTTPS/SOCKS5 proxy URL or 'direct'.",
				Advanced: true,
			},
			{
				Name:     "insecure_skip_verify",
				Help:     "Skip TLS certificate verification (not recommended).",
				Advanced: true,
			},
		},
	})
}
