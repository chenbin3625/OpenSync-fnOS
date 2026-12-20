package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
)

// Pan123Options carries all settings required to construct a dual-protocol 123Pan backend.
type Pan123Options struct {
	Protocol string // "open_api" (default) or "web"

	// OpenAPI credentials
	ClientID       string
	ClientSecret   string
	AccessToken    string
	TokenExpiresAt time.Time
	UseDirectLink  bool
	DirectLinkKey  string
	DirectLinkTTL  int // minutes

	// Personal Web credentials
	Username string
	Password string
	Platform string

	// Common options
	RootFolderID       string
	UserAgent          string
	HTTPClient         *http.Client
	ProxyURL           string
	InsecureSkipVerify bool
	RateLimitQPS       float64
	Pacer              *AdaptivePacer
	UploadConcurrency  int
	OnTokenUpdate      func(accessToken string, expiresAt time.Time)

	// Optional endpoint overrides (primarily for unit tests).
	OpenAPIBaseURL string
	WebLoginURL    string
	WebAPIURL      string
	WebOrigin      string
}

// Pan123Opener constructs a 123Pan Backend from Pan123Options.
// Registered via RegisterPan123Opener to keep internal/provider decoupled from
// internal/provider/pan123 without circular imports.
type Pan123Opener func(ctx context.Context, opts Pan123Options) (Backend, error)

var (
	pan123OpenerMu sync.RWMutex
	pan123OpenerFn Pan123Opener
)

// RegisterPan123Opener registers the global 123Pan backend constructor used by
// both Factory.Open and the registered rclone "pan123" fs.Fs backend.
func RegisterPan123Opener(opener Pan123Opener) {
	pan123OpenerMu.Lock()
	pan123OpenerFn = opener
	pan123OpenerMu.Unlock()
}

// GetPan123Opener returns the currently registered global Pan123Opener, or nil if unset.
func GetPan123Opener() Pan123Opener {
	pan123OpenerMu.RLock()
	fn := pan123OpenerFn
	pan123OpenerMu.RUnlock()
	return fn
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:        "pan123",
		Description: "123Pan (opensync dual-protocol backend)",
		NewFs:       newPan123Fs,
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{
				Name: "protocol",
				Help: "123Pan protocol mode: open_api (default) or web.",
			},
			{
				Name: "client_id",
				Help: "123Pan OpenAPI Client ID.",
			},
			{
				Name:      "client_secret",
				Help:      "123Pan OpenAPI Client Secret.",
				Sensitive: true,
			},
			{
				Name:      "access_token",
				Help:      "123Pan OpenAPI or personal Web Access Token.",
				Sensitive: true,
			},
			{
				Name:     "token_expires_at",
				Help:     "RFC3339 expiration timestamp of the cached access_token.",
				Advanced: true,
			},
			{
				Name:     "use_direct_link",
				Help:     "Enable OpenAPI direct-link download endpoint when true.",
				Advanced: true,
			},
			{
				Name:      "direct_link_key",
				Help:      "Private signing key for 123Pan direct-link auth_key.",
				Sensitive: true,
				Advanced:  true,
			},
			{
				Name:     "direct_link_ttl",
				Help:     "Direct-link signed URL validity duration in minutes.",
				Advanced: true,
			},
			{
				Name: "web_user",
				Help: "123Pan personal Web login username (phone or email).",
			},
			{
				Name:     "web_username",
				Help:     "Alias for web_user (123Pan personal Web login username).",
				Advanced: true,
			},
			{
				Name:      "web_password",
				Help:      "123Pan personal Web login password.",
				Sensitive: true,
			},
			{
				Name:     "platform",
				Help:     "123Pan personal Web platform header (defaults to web).",
				Advanced: true,
			},
			{
				Name:     "root_folder_id",
				Help:     "Root folder ID on 123Pan (defaults to 0).",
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
				Name:     "upload_concurrency",
				Help:     "Number of concurrent upload slices per file.",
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
			{
				Name:     "open_api_base_url",
				Help:     "Override 123Pan OpenAPI base URL (for testing).",
				Advanced: true,
			},
			{
				Name:     "web_login_url",
				Help:     "Override 123Pan Web login base URL (for testing).",
				Advanced: true,
			},
			{
				Name:     "web_api_url",
				Help:     "Override 123Pan Web API base URL (for testing).",
				Advanced: true,
			},
			{
				Name:     "web_origin",
				Help:     "Override 123Pan Web Origin/Referer URL (for testing).",
				Advanced: true,
			},
		},
	})
}

func newPan123Fs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener := openers.pan123
	if opener == nil {
		opener = GetPan123Opener()
	}
	if opener == nil {
		return nil, errors.New("pan123 backend opener is not registered: call provider.RegisterPan123Opener first")
	}

	protocol, _ := m.Get("protocol")
	clientID, _ := m.Get("client_id")
	clientSecret, _ := m.Get("client_secret")
	accessToken, _ := m.Get("access_token")
	tokenExpStr, _ := m.Get("token_expires_at")
	useDirectLinkStr, _ := m.Get("use_direct_link")
	directLinkKey, _ := m.Get("direct_link_key")
	directLinkTTLStr, _ := m.Get("direct_link_ttl")

	username, _ := m.Get("web_user")
	if strings.TrimSpace(username) == "" {
		username, _ = m.Get("web_username")
	}
	if strings.TrimSpace(username) == "" {
		username, _ = m.Get("username")
	}
	password, _ := m.Get("web_password")
	if password == "" {
		password, _ = m.Get("password")
	}
	platform, _ := m.Get("platform")

	rootFolderID, _ := m.Get("root_folder_id")
	userAgent, _ := m.Get("user_agent")
	proxyURL, _ := m.Get("proxy_url")
	qpsStr, _ := m.Get("rate_limit_qps")
	concStr, _ := m.Get("upload_concurrency")
	insecureStr, _ := m.Get("insecure_skip_verify")

	openAPIBaseURL, _ := m.Get("open_api_base_url")
	webLoginURL, _ := m.Get("web_login_url")
	webAPIURL, _ := m.Get("web_api_url")
	webOrigin, _ := m.Get("web_origin")

	ci := fs.GetConfig(ctx)
	if strings.TrimSpace(proxyURL) == "" && ci != nil && ci.HTTPProxy != "" {
		proxyURL = ci.HTTPProxy
	}
	insecure := parseBoolFlag(insecureStr) || (ci != nil && ci.InsecureSkipVerify)

	var tokenExpiresAt time.Time
	if rawExp := strings.TrimSpace(tokenExpStr); rawExp != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, rawExp); err == nil {
			tokenExpiresAt = parsed.UTC()
		} else if parsed, err := time.Parse(time.RFC3339, rawExp); err == nil {
			tokenExpiresAt = parsed.UTC()
		}
	}

	var directLinkTTL int
	if rawTTL := strings.TrimSpace(directLinkTTLStr); rawTTL != "" {
		if parsed, err := strconv.Atoi(rawTTL); err == nil && parsed > 0 {
			directLinkTTL = parsed
		}
	}

	var qps float64
	if strings.TrimSpace(qpsStr) != "" {
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(qpsStr), 64); err == nil && parsed > 0 {
			qps = parsed
		}
	}
	if openers.pacer != nil {
		qps = openers.pacer.BaseQPS()
	}

	var uploadConc int
	if strings.TrimSpace(concStr) != "" {
		if parsed, err := strconv.Atoi(strings.TrimSpace(concStr)); err == nil && parsed > 0 {
			uploadConc = parsed
		}
	}

	httpClient, err := NewHTTPClient(proxyURL, insecure, 60*time.Second)
	if err != nil {
		return nil, fmt.Errorf("configure pan123 http client: %w", err)
	}

	opts := Pan123Options{
		Protocol:           strings.TrimSpace(protocol),
		ClientID:           strings.TrimSpace(clientID),
		ClientSecret:       strings.TrimSpace(clientSecret),
		AccessToken:        strings.TrimSpace(accessToken),
		TokenExpiresAt:     tokenExpiresAt,
		UseDirectLink:      parseBoolFlag(useDirectLinkStr),
		DirectLinkKey:      strings.TrimSpace(directLinkKey),
		DirectLinkTTL:      directLinkTTL,
		Username:           strings.TrimSpace(username),
		Password:           password,
		Platform:           strings.TrimSpace(platform),
		RootFolderID:       strings.TrimSpace(rootFolderID),
		UserAgent:          strings.TrimSpace(userAgent),
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecure,
		RateLimitQPS:       qps,
		Pacer:              openers.pacer,
		UploadConcurrency:  uploadConc,
		OpenAPIBaseURL:     strings.TrimSpace(openAPIBaseURL),
		WebLoginURL:        strings.TrimSpace(webLoginURL),
		WebAPIURL:          strings.TrimSpace(webAPIURL),
		WebOrigin:          strings.TrimSpace(webOrigin),
		OnTokenUpdate: func(tok string, exp time.Time) {
			changes := map[string]string{
				"access_token":     tok,
				"token_expires_at": "",
			}
			if !exp.IsZero() {
				changes["token_expires_at"] = exp.UTC().Format(time.RFC3339)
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
		return nil, fmt.Errorf("open pan123 backend: %w", err)
	}

	return wrapBackendAsFs(ctx, DriverPan123, name, root, backend, hash.NewHashSet(hash.MD5))
}
