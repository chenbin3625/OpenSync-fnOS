package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
)

// QuarkOptions carries all settings required to construct a clean-room Quark/UC Pan backend.
type QuarkOptions struct {
	Provider           string
	BaseURL            string
	RootFolderID       string
	Cookie             string
	UserAgent          string
	HTTPClient         *http.Client
	ProxyURL           string
	InsecureSkipVerify bool
	RateLimitQPS       float64
	Pacer              *AdaptivePacer
	OnCookieUpdate     func(newCookie string)
}

// QuarkOpener constructs a Quark Pan Backend from QuarkOptions.
// Registered via RegisterQuarkOpener (or Factory.SetQuarkOpener) to keep internal/provider
// decoupled from internal/provider/quark without circular imports.
type QuarkOpener func(ctx context.Context, opts QuarkOptions) (Backend, error)

var (
	quarkOpenerMu sync.RWMutex
	quarkOpenerFn QuarkOpener
)

// RegisterQuarkOpener registers the global Quark Pan backend constructor used by
// both Factory.Open and the registered rclone "quark" fs.Fs backend.
func RegisterQuarkOpener(opener QuarkOpener) {
	quarkOpenerMu.Lock()
	quarkOpenerFn = opener
	quarkOpenerMu.Unlock()
}

// GetQuarkOpener returns the currently registered global QuarkOpener, or nil if unset.
func GetQuarkOpener() QuarkOpener {
	quarkOpenerMu.RLock()
	fn := quarkOpenerFn
	quarkOpenerMu.RUnlock()
	return fn
}

func init() {
	registerQuarkFamilyFs(
		string(DriverQuark),
		"Quark Pan (opensync clean-room backend)",
		"Browser Cookie header string for Quark Pan.",
		"Override Quark API base URL (optional, defaults to https://drive-pc.quark.cn).",
	)
	registerQuarkFamilyFs(
		string(DriverUC),
		"UC Pan (opensync clean-room backend)",
		"Browser Cookie header string for UC Pan.",
		"Override UC API base URL (optional, defaults to https://pc-api.uc.cn).",
	)
}

func registerQuarkFamilyFs(driverName, description, cookieHelp, baseURLHelp string) {
	fs.Register(&fs.RegInfo{
		Name:        driverName,
		Description: description,
		NewFs:       newQuarkFsFor(driverName),
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{
				Name:     "provider",
				Help:     "Cloud drive provider flavor: quark or uc.",
				Advanced: true,
			},
			{
				Name:      "cookie",
				Help:      cookieHelp,
				Sensitive: true,
			},
			{
				Name:     "root_folder_id",
				Help:     "Root folder FID (optional, defaults to 0).",
				Advanced: true,
			},
			{
				Name:     "base_url",
				Help:     baseURLHelp,
				Advanced: true,
			},
			{
				Name:     "user_agent",
				Help:     "Override User-Agent header.",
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
				Help:     "Skip TLS certificate verification if set to true.",
				Advanced: true,
			},
		},
	})
}

func newQuarkFsFor(defaultProvider string) func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	return func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
		openers := globalStorageRouter.openersFor(name)
		opener := openers.quark
		if opener == nil {
			opener = GetQuarkOpener()
		}
		if opener == nil {
			return nil, errors.New("quark backend opener is not registered: call provider.RegisterQuarkOpener first")
		}

		providerName, _ := m.Get("provider")
		providerName = strings.ToLower(strings.TrimSpace(providerName))
		if providerName == "" {
			providerName = defaultProvider
		}
		if providerName == "" {
			providerName = string(DriverQuark)
		}

		cookie, _ := m.Get("cookie")
		rootFolderID, _ := m.Get("root_folder_id")
		baseURL, _ := m.Get("base_url")
		userAgent, _ := m.Get("user_agent")
		proxyURL, _ := m.Get("proxy_url")
		qpsStr, _ := m.Get("rate_limit_qps")
		insecureStr, _ := m.Get("insecure_skip_verify")

		ci := fs.GetConfig(ctx)
		if strings.TrimSpace(proxyURL) == "" && ci != nil && ci.HTTPProxy != "" {
			proxyURL = ci.HTTPProxy
		}
		insecure := parseBoolFlag(insecureStr) || (ci != nil && ci.InsecureSkipVerify)

		var qps float64
		if strings.TrimSpace(qpsStr) != "" {
			if parsed, err := strconv.ParseFloat(strings.TrimSpace(qpsStr), 64); err == nil && parsed > 0 {
				qps = parsed
			}
		}

		httpClient, err := NewHTTPClient(proxyURL, insecure, 0)
		if err != nil {
			return nil, fmt.Errorf("configure %s http client: %w", providerName, err)
		}

		opts := QuarkOptions{
			Provider:           providerName,
			BaseURL:            strings.TrimSpace(baseURL),
			RootFolderID:       strings.TrimSpace(rootFolderID),
			Cookie:             cookie,
			UserAgent:          strings.TrimSpace(userAgent),
			HTTPClient:         httpClient,
			ProxyURL:           proxyURL,
			InsecureSkipVerify: insecure,
			RateLimitQPS:       qps,
			Pacer:              openers.pacer,
			OnCookieUpdate: func(newCookie string) {
				if openers.persist != nil {
					_ = openers.persist(map[string]string{"cookie": newCookie})
					return
				}
				// Persist rotated __puus session cookies through rclone configmap -> SQLiteConfigStorage.
				m.Set("cookie", newCookie)
			},
		}

		backend, err := opener(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("open %s backend: %w", providerName, err)
		}

		return wrapBackendAsFs(ctx, DriverType(providerName), name, root, backend, hash.NewHashSet(hash.MD5, hash.SHA1))
	}
}

type limitedReadCloser struct {
	io.Reader
	io.Closer
}
