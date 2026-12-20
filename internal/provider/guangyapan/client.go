package guangyapan

import (
	"bytes"
	"container/list"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	DefaultClientID       = "aMe-8VSlkrbQXpUR"
	DefaultAPIBaseURL     = "https://api.guangyapan.com"
	DefaultAccountBaseURL = "https://account.guangyapan.com"

	defaultUserAgent      = "GuangShanYun/1.0.0 Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.7339.41 Electron/38.0.0 Safari/537.36"
	maxJSONResponseSize   = 8 << 20
	tokenRefreshWindow    = 5 * time.Minute
	defaultTaskTimeout      = 5 * time.Minute
	defaultUploadPartSize   = int64(1 << 20)
	defaultCacheTTL         = 30 * time.Second
	defaultDirCacheCapacity = 1024
)

// Options configures the GuangYaPan client.
type Options struct {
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
	Pacer                 *provider.AdaptivePacer
	UploadConcurrency     int
	UploadPartSize        int64
	OnCredentialUpdate    func(map[string]string) error
	SkipCredentialRefresh bool
}

type authState struct {
	accessToken  string
	refreshToken string
	tokenType    string
	sub          string
	expiresAt    time.Time
}

type cachedDir struct {
	byName   map[string]provider.RemoteEntry
	complete bool
	expireAt time.Time
	gen      uint64
	orderEl  *list.Element
}

// Client implements provider.Backend for GuangYaPan.
type Client struct {
	apiBaseURL     string
	accountBaseURL string
	rootFolderID   string
	rootPath       string

	clientID     string
	clientSecret string
	deviceID     string
	deviceSign   string
	userAgent    string
	httpClient   *http.Client

	pacer             *provider.AdaptivePacer
	uploadConcurrency int
	uploadPartSize    int64

	onCredentialUpdate func(map[string]string) error
	skipRefresh        bool
	auth               authState
	authMu             sync.RWMutex
	refreshMu          sync.Mutex
	rootMu             sync.Mutex

	cacheMu  sync.Mutex
	cacheTTL time.Duration
	maxDirs  int
	dirCache map[string]*cachedDir
	dirOrder *list.List
	dirGens  map[string]uint64
	now      func() time.Time

	uploader     ossUploader
	uploaderOnce sync.Once
}

var (
	_ provider.Backend         = (*Client)(nil)
	_ provider.PacerProvider   = (*Client)(nil)
	_ provider.DirectoryCopier = (*Client)(nil)
)

// NewClient constructs a GuangYaPan client.
func NewClient(opts Options) (*Client, error) {
	accessToken := strings.TrimSpace(opts.AccessToken)
	refreshToken := strings.TrimSpace(opts.RefreshToken)
	if !usableCredential(accessToken) {
		accessToken = ""
	}
	if !usableCredential(refreshToken) {
		refreshToken = ""
	}
	if accessToken == "" && refreshToken == "" {
		return nil, fmt.Errorf("%w: 光鸭云盘需要 Access Token 或 Refresh Token", provider.ErrAuthExpired)
	}

	clientID := strings.TrimSpace(opts.ClientID)
	if clientID == "" {
		clientID = DefaultClientID
	}
	apiBaseURL := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBaseURL == "" {
		apiBaseURL = DefaultAPIBaseURL
	}
	accountBaseURL := strings.TrimRight(strings.TrimSpace(opts.AccountBaseURL), "/")
	if accountBaseURL == "" {
		accountBaseURL = DefaultAccountBaseURL
	}
	userAgent := strings.TrimSpace(opts.UserAgent)
	if userAgent == "" {
		userAgent = defaultUserAgent
	}
	deviceID := normalizeDeviceID(opts.DeviceID)
	deviceIDGenerated := false
	if deviceID == "" {
		seed := refreshToken
		if seed == "" {
			seed = accessToken
		}
		deviceID = newDeviceID(seed)
		deviceIDGenerated = true
	}
	deviceSign := strings.TrimSpace(opts.DeviceSign)
	if deviceSign == "" {
		deviceSign = "wdi10." + deviceID
	}
	rootPath, err := normalizeRootPath(opts.RootPath)
	if err != nil {
		return nil, err
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 0)
		if err != nil {
			return nil, err
		}
	}
	concurrency := opts.UploadConcurrency
	if concurrency <= 0 {
		concurrency = 3
	}
	if concurrency > 8 {
		concurrency = 8
	}
	partSize := opts.UploadPartSize
	if partSize <= 0 {
		partSize = defaultUploadPartSize
	}
	if partSize < 1<<20 {
		partSize = 1 << 20
	}
	pacer := opts.Pacer
	if pacer == nil {
		qps := opts.RateLimitQPS
		if qps <= 0 {
			qps = provider.DefaultCapabilities(provider.DriverGuangYaPan).DefaultQPS
		}
		pacer = provider.NewAdaptivePacer(qps, max(concurrency*2, 4))
	}
	tokenType := "Bearer"
	client := &Client{
		apiBaseURL:         apiBaseURL,
		accountBaseURL:     accountBaseURL,
		rootFolderID:       strings.TrimSpace(opts.RootFolderID),
		rootPath:           rootPath,
		clientID:           clientID,
		clientSecret:       strings.TrimSpace(opts.ClientSecret),
		deviceID:           deviceID,
		deviceSign:         deviceSign,
		userAgent:          userAgent,
		httpClient:         httpClient,
		pacer:              pacer,
		uploadConcurrency:  concurrency,
		uploadPartSize:     partSize,
		onCredentialUpdate: opts.OnCredentialUpdate,
		skipRefresh:        opts.SkipCredentialRefresh,
		cacheTTL:           defaultCacheTTL,
		maxDirs:            defaultDirCacheCapacity,
		dirCache:           make(map[string]*cachedDir),
		dirOrder:           list.New(),
		dirGens:            make(map[string]uint64),
		now:                time.Now,
		uploader:           newAliyunOSSUploader(httpClient, pacer),
		auth: authState{
			accessToken:  accessToken,
			refreshToken: refreshToken,
			tokenType:    tokenType,
			expiresAt:    opts.TokenExpiresAt,
		},
	}
	if deviceIDGenerated && client.onCredentialUpdate != nil {
		if err := client.onCredentialUpdate(map[string]string{"device_id": deviceID}); err != nil {
			return nil, fmt.Errorf("保存光鸭云盘设备 ID: %w", err)
		}
	}
	return client, nil
}

// ValidateConfig checks the minimum credentials accepted by GuangYaPan.
func ValidateConfig(config map[string]string) error {
	if config == nil {
		return fmt.Errorf("%w: 光鸭云盘需要 Access Token 或 Refresh Token", provider.ErrAuthExpired)
	}
	accessToken := strings.TrimSpace(config["access_token"])
	refreshToken := strings.TrimSpace(config["refresh_token"])
	if !usableCredential(accessToken) {
		accessToken = ""
	}
	if !usableCredential(refreshToken) {
		refreshToken = ""
	}
	if accessToken == "" && refreshToken == "" {
		return fmt.Errorf("%w: 光鸭云盘需要 Access Token 或 Refresh Token", provider.ErrAuthExpired)
	}
	if rawExpiresAt := strings.TrimSpace(config["token_expires_at"]); rawExpiresAt != "" {
		if _, err := time.Parse(time.RFC3339, rawExpiresAt); err != nil {
			if _, errNano := time.Parse(time.RFC3339Nano, rawExpiresAt); errNano != nil {
				return fmt.Errorf("光鸭云盘 token_expires_at 必须为 RFC3339 时间: %w", err)
			}
		}
	}
	if _, err := normalizeRootPath(config["root_path"]); err != nil {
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

func normalizeDeviceID(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.ReplaceAll(value, "-", "")
	if len(value) != 32 {
		return ""
	}
	for _, ch := range value {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return ""
		}
	}
	return value
}

func newDeviceID(seed string) string {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err == nil {
		return hex.EncodeToString(random)
	}
	sum := md5.Sum([]byte("opensync-guangyapan:" + seed))
	return hex.EncodeToString(sum[:])
}

func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverGuangYaPan)
	if c != nil {
		caps.DefaultConcurrency = c.uploadConcurrency
		if c.pacer != nil {
			caps.DefaultQPS = c.pacer.BaseQPS()
		}
	}
	return caps
}

// Pacer implements provider.PacerProvider.
func (c *Client) Pacer() *provider.AdaptivePacer {
	if c == nil {
		return nil
	}
	return c.pacer
}

// Close releases idle HTTP transport connections.
func (c *Client) Close() error {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	return nil
}

func (c *Client) http() *http.Client {
	if c != nil && c.httpClient != nil {
		return c.httpClient
	}
	return http.DefaultClient
}

func (c *Client) waitPacer(ctx context.Context) error {
	if c == nil || c.pacer == nil {
		return nil
	}
	return c.pacer.Wait(ctx)
}

func (c *Client) pacerSuccess() {
	if c != nil && c.pacer != nil {
		c.pacer.OnSuccess()
	}
}

func (c *Client) pacerRateLimit(retryAfter time.Duration) {
	if c != nil && c.pacer != nil {
		c.pacer.OnRateLimit(retryAfter)
	}
}

func (c *Client) accountHeaders() http.Header {
	headers := make(http.Header, 16)
	headers.Set("Accept", "application/json, text/plain, */*")
	headers.Set("Content-Type", "application/json")
	headers.Set("User-Agent", c.userAgent)
	headers.Set("X-Device-Model", "chrome%2F147.0.0.0")
	headers.Set("X-Device-Name", "PC-Chrome")
	headers.Set("X-Device-Sign", c.deviceSign)
	headers.Set("X-Net-Work-Type", "NONE")
	headers.Set("X-OS-Version", "MacIntel")
	headers.Set("X-Platform-Version", "1")
	headers.Set("X-Protocol-Version", "301")
	headers.Set("X-Provider-Name", "NONE")
	headers.Set("X-SDK-Version", "9.0.2")
	headers.Set("X-Client-Id", c.clientID)
	headers.Set("X-Client-Version", "0.0.1")
	headers.Set("X-Device-Id", c.deviceID)
	return headers
}

func (c *Client) apiHeaders(token string) http.Header {
	headers := make(http.Header, 6)
	headers.Set("Accept", "application/json, text/plain, */*")
	headers.Set("Content-Type", "application/json")
	headers.Set("User-Agent", c.userAgent)
	headers.Set("Did", c.deviceID)
	headers.Set("Dt", "4")
	if token != "" {
		headers.Set("Authorization", c.authorizationScheme()+" "+token)
	}
	return headers
}

func (c *Client) authorizationScheme() string {
	c.authMu.RLock()
	defer c.authMu.RUnlock()
	if strings.EqualFold(c.auth.tokenType, "bearer") || strings.TrimSpace(c.auth.tokenType) == "" {
		return "Bearer"
	}
	return strings.TrimSpace(c.auth.tokenType)
}

func (c *Client) getUploader() ossUploader {
	if c.uploader != nil {
		return c.uploader
	}
	c.uploaderOnce.Do(func() {
		if c.uploader == nil {
			c.uploader = newAliyunOSSUploader(c.http(), c.pacer)
		}
	})
	return c.uploader
}

func (c *Client) doAuthedJSON(ctx context.Context, baseURL, method, path string, body any, buildHeaders func(token string) http.Header, parse func(rawBody []byte) error, rateLimitMsg string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	fullURL := strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(path, "/")
	operation := method + " " + path

	rejected := ""
	refreshed := false
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.waitPacer(ctx); err != nil {
			return err
		}
		token, err := c.tokenForRequest(ctx, rejected)
		if err != nil {
			return err
		}
		var reader io.Reader
		if bodyBytes != nil {
			reader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
		if err != nil {
			return errors.New("光鸭云盘请求地址无效")
		}
		req.Header = buildHeaders(token)
		if bodyBytes != nil {
			req.ContentLength = int64(len(bodyBytes))
		}
		resp, err := c.http().Do(req)
		if err != nil {
			return fmt.Errorf("光鸭云盘请求失败: %w", unwrapURLError(err))
		}
		rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseSize))
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("读取光鸭云盘响应失败: %w", readErr)
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			if !refreshed {
				refreshed = true
				rejected = token
				if err := c.refreshAccessToken(ctx, rejected); err != nil {
					apiErr := newHTTPAPIError(resp.StatusCode, resp.Header, rawBody, operation)
					return fmt.Errorf("%w: %w", apiErr, err)
				}
				continue
			}
			return newHTTPAPIError(resp.StatusCode, resp.Header, rawBody, operation)
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			apiErr := newHTTPAPIError(resp.StatusCode, resp.Header, rawBody, operation)
			if apiErr.Msg == "" {
				apiErr.Msg = rateLimitMsg
			}
			c.pacerRateLimit(apiErr.RetryAfter)
			return apiErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return newHTTPAPIError(resp.StatusCode, resp.Header, rawBody, operation)
		}
		if parse != nil {
			if err := parse(rawBody); err != nil {
				return err
			}
		}
		c.pacerSuccess()
		return nil
	}
	return fmt.Errorf("%w: 光鸭云盘认证重试次数过多", provider.ErrAuthExpired)
}

// postAPI performs the HTTP request and auth refresh only. Business codes are
// validated by checkOK.
func (c *Client) postAPI(ctx context.Context, path string, body any) (*apiEnvelope, error) {
	env := &apiEnvelope{}
	err := c.doAuthedJSON(ctx, c.apiBaseURL, http.MethodPost, path, body, c.apiHeaders, func(rawBody []byte) error {
		if trimmed := bytes.TrimSpace(rawBody); len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, env); err != nil {
				return fmt.Errorf("解析光鸭云盘响应失败: %w", err)
			}
		}
		return nil
	}, "请求被限频")
	if err != nil {
		return nil, err
	}
	return env, nil
}

func unwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Unwrap()
	}
	return err
}
