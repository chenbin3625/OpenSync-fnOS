package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
)

type WopanOptions struct {
	AccessToken        string
	RefreshToken       string
	TokenExpiresAt     time.Time
	RootFolderID       string
	FamilyID           string
	UserAgent          string
	ProxyURL           string
	InsecureSkipVerify bool
	RateLimitQPS       float64
	HTTPClient         *http.Client
	Pacer              *AdaptivePacer
	Session            *WopanSession

	// Optional endpoints for protocol tests.
	APIBaseURL    string
	UploadBaseURL string
}

type WopanOpener func(context.Context, WopanOptions) (Backend, error)

var wopanRegistration struct {
	sync.RWMutex
	opener WopanOpener
}

func RegisterWopanOpener(opener WopanOpener) {
	wopanRegistration.Lock()
	defer wopanRegistration.Unlock()
	wopanRegistration.opener = opener
}

func resolveWopanOpener(opener WopanOpener) (WopanOpener, error) {
	if opener == nil {
		wopanRegistration.RLock()
		opener = wopanRegistration.opener
		wopanRegistration.RUnlock()
	}
	if opener == nil {
		return nil, fmt.Errorf("wopan backend opener is not registered")
	}
	return opener, nil
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:        string(DriverWopan),
		Description: "China Unicom Cloud Drive (WoPan)",
		NewFs:       newWopanFs,
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{Name: "refresh_token", Help: "WoPan refresh token.", Sensitive: true},
			{Name: "access_token", Help: "Optional WoPan access token.", Sensitive: true},
			{Name: "token_expires_at", Help: "RFC3339 access token expiry.", Advanced: true},
			{Name: "root_folder_id", Help: "WoPan root directory ID (defaults to 0).", Advanced: true},
			{Name: "family_id", Help: "Family space ID. Leave empty for personal space.", Advanced: true},
			{Name: "user_agent", Help: "Override the WoPan browser User-Agent.", Advanced: true},
			{Name: "rate_limit_qps", Help: "API requests per second.", Advanced: true},
			{Name: "proxy_url", Help: "Per-remote proxy URL or direct.", Advanced: true},
			{Name: "insecure_skip_verify", Help: "Skip TLS verification.", Advanced: true},
			{Name: "api_base_url", Help: "Override the dispatcher base URL for tests.", Advanced: true},
			{Name: "upload_base_url", Help: "Override the upload base URL for tests.", Advanced: true},
		},
	})
}

func wopanOptions(get func(string) string) WopanOptions {
	return WopanOptions{
		AccessToken:        strings.TrimSpace(get("access_token")),
		RefreshToken:       strings.TrimSpace(get("refresh_token")),
		TokenExpiresAt:     parseRFC3339Time(get("token_expires_at")),
		RootFolderID:       strings.TrimSpace(get("root_folder_id")),
		FamilyID:           strings.TrimSpace(get("family_id")),
		UserAgent:          strings.TrimSpace(get("user_agent")),
		ProxyURL:           strings.TrimSpace(get("proxy_url")),
		InsecureSkipVerify: parseBoolFlag(get("insecure_skip_verify")),
		RateLimitQPS:       parsePositiveFloat(get("rate_limit_qps")),
		APIBaseURL:         strings.TrimSpace(get("api_base_url")),
		UploadBaseURL:      strings.TrimSpace(get("upload_base_url")),
	}
}

func (opts WopanOptions) token() OAuthToken {
	return OAuthToken{AccessToken: opts.AccessToken, RefreshToken: opts.RefreshToken, Expiry: opts.TokenExpiresAt}
}

func newWopanFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener, err := resolveWopanOpener(openers.wopan)
	if err != nil {
		return nil, err
	}
	opts := wopanOptions(func(key string) string { v, _ := m.Get(key); return v })
	opts.Pacer = openers.pacer
	ci := fs.GetConfig(ctx)
	if opts.ProxyURL == "" {
		opts.ProxyURL = ci.HTTPProxy
	}
	opts.InsecureSkipVerify = opts.InsecureSkipVerify || ci.InsecureSkipVerify
	opts.Session = openers.wopanSession
	if opts.Session == nil {
		persist := openers.persist
		if persist == nil {
			persist = func(changes map[string]string) error {
				for key, value := range changes {
					m.Set(key, value)
				}
				return nil
			}
		}
		opts.Session = NewWopanSession(opts.token(), persist)
	}
	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, err
	}
	return wrapBackendAsFs(ctx, DriverWopan, name, root, backend, hash.Set(0))
}

func (f *Factory) openDirectWopan(ctx context.Context, spec RemoteSpec, proxyURL string, insecure bool, root string, pacer *AdaptivePacer) (Backend, error) {
	opener, err := resolveWopanOpener(f.wopanOpener)
	if err != nil {
		return nil, err
	}
	opts := wopanOptions(func(key string) string { return spec.Config[key] })
	opts.ProxyURL = proxyURL
	opts.InsecureSkipVerify = insecure
	opts.RateLimitQPS = EffectiveQPS(spec)
	opts.Pacer = pacer
	opts.Session = f.wopanSession(spec)
	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, err
	}
	if root != "" {
		backend = &rootScopedBackend{inner: backend, root: root, pacer: pacer}
	}
	return backend, nil
}
