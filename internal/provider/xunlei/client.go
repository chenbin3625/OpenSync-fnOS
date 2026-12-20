package xunlei

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	defaultAPIBaseURL        = "https://api-pan.xunlei.com/drive/v1"
	defaultAuthBaseURL       = "https://xluser-ssl.xunlei.com/v1"
	defaultClientID          = "Xp6vsxz_7IYVw2BB"
	defaultClientSecret      = "Xp6vsy4tN9toTVdMSpomVdXpRmES"
	defaultClientVersion     = "8.31.0.9726"
	defaultPackageName       = "com.xunlei.downloadprovider"
	defaultUserAgent         = "ANDROID-com.xunlei.downloadprovider/8.31.0.9726 netWorkType/5G appid/40 deviceName/Xiaomi_M2004j7ac deviceModel/M2004J7AC OSVersion/12 protocolVersion/301 platformVersion/10 sdkVersion/512000 Oauth2Client/0.9 (Linux 4_14_186-perf-gddfs8vbb238b) (JAVA 0)"
	defaultDownloadUserAgent = "Dalvik/2.1.0 (Linux; U; Android 12; M2004J7AC Build/SP1A.210812.016)"

	defaultUploadPartSize    = 8 << 20
	defaultUploadMinPartSize = 5 << 20
	defaultUploadConcurrency = 3
	maxJSONResponseSize      = 8 << 20
	tokenRefreshWindow       = 5 * time.Minute
	defaultCacheTTL          = 30 * time.Second
	maxCachedDirs            = 256
	apiRequestTimeout        = 60 * time.Second
)

// Options configures the Xunlei Pan client.
type Options struct {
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
	Pacer                 *provider.AdaptivePacer
	UploadConcurrency     int
	UploadChunkSize       int64
	UploadMinPartSize     int64
	OnCredentialUpdate    func(map[string]string) error
	SkipCredentialRefresh bool
}

type authState struct {
	mu           sync.Mutex
	accessToken  string
	refreshToken string
	tokenType    string
	expiresAt    time.Time
	userID       string
	captchaToken string
}

// Client implements provider.Backend for Xunlei Pan.
type Client struct {
	apiBaseURL         string
	authBaseURL        string
	rootFolderID       string
	space              string
	clientID           string
	clientSecret       string
	clientVersion      string
	packageName        string
	deviceID           string
	userAgent          string
	downloadUserAgent  string
	captchaAlgorithms  []string
	captchaSign        string
	captchaTimestamp   string
	apiClient          *http.Client
	httpClient         *http.Client
	ownsHTTP           bool
	pacer              *provider.AdaptivePacer
	uploadConcurrency  int
	uploadChunkSize    int64
	uploadMinPartSize  int64
	onCredentialUpdate func(map[string]string) error
	skipRefresh        bool
	auth               authState

	mkdirMu sync.Mutex

	cacheMu      sync.Mutex
	cacheGen     uint64
	cacheTTL     time.Duration
	cacheMaxDirs int
	now          func() time.Time
	dirCache     map[string]cachedDir
}

type cachedDir struct {
	entries  map[string]provider.RemoteEntry
	expireAt time.Time
}

var (
	_ provider.Backend         = (*Client)(nil)
	_ provider.PacerProvider   = (*Client)(nil)
	_ provider.DirectoryCopier = (*Client)(nil)
)

// NewClient constructs a Xunlei Pan client.
func NewClient(opts Options) (*Client, error) {
	accessToken := strings.TrimSpace(opts.AccessToken)
	refreshToken := strings.TrimSpace(opts.RefreshToken)
	if err := validateClientConfig(accessToken, refreshToken, opts.APIBaseURL, opts.AuthBaseURL); err != nil {
		return nil, err
	}
	if !usableCredential(accessToken) {
		accessToken = ""
	}
	if !usableCredential(refreshToken) {
		refreshToken = ""
	}

	clientID := strings.TrimSpace(opts.ClientID)
	if clientID == "" {
		clientID = defaultClientID
	}
	clientSecret := strings.TrimSpace(opts.ClientSecret)
	if clientSecret == "" {
		clientSecret = defaultClientSecret
	}
	clientVersion := strings.TrimSpace(opts.ClientVersion)
	if clientVersion == "" {
		clientVersion = defaultClientVersion
	}
	packageName := strings.TrimSpace(opts.PackageName)
	if packageName == "" {
		packageName = defaultPackageName
	}
	deviceID := strings.TrimSpace(opts.DeviceID)
	if deviceID == "" {
		seed := refreshToken
		if seed == "" {
			seed = accessToken
		}
		sum := md5.Sum([]byte("opensync-xunlei:" + seed))
		deviceID = hex.EncodeToString(sum[:])
	}

	apiBaseURL := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBaseURL == "" {
		apiBaseURL = defaultAPIBaseURL
	}
	authBaseURL := strings.TrimRight(strings.TrimSpace(opts.AuthBaseURL), "/")
	if authBaseURL == "" {
		authBaseURL = defaultAuthBaseURL
	}
	userAgent := strings.TrimSpace(opts.UserAgent)
	if userAgent == "" {
		userAgent = defaultUserAgent
	}
	downloadUserAgent := strings.TrimSpace(opts.DownloadUserAgent)
	if downloadUserAgent == "" {
		downloadUserAgent = defaultDownloadUserAgent
	}

	httpClient := opts.HTTPClient
	ownsHTTP := httpClient == nil
	if ownsHTTP {
		var err error
		httpClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 0)
		if err != nil {
			return nil, err
		}
	}
	apiClient := *httpClient
	if apiClient.Timeout == 0 {
		apiClient.Timeout = apiRequestTimeout
	}
	downloadClient := *httpClient
	downloadClient.Timeout = 0

	concurrency := opts.UploadConcurrency
	if concurrency <= 0 {
		concurrency = defaultUploadConcurrency
	}
	if concurrency > 16 {
		concurrency = 16
	}
	chunkSize := opts.UploadChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultUploadPartSize
	}
	minPartSize := opts.UploadMinPartSize
	if minPartSize <= 0 {
		minPartSize = defaultUploadMinPartSize
	}
	if chunkSize < minPartSize {
		chunkSize = minPartSize
	}

	pacer := opts.Pacer
	if pacer == nil {
		qps := opts.RateLimitQPS
		if qps <= 0 {
			qps = provider.DefaultCapabilities(provider.DriverXunlei).DefaultQPS
		}
		pacer = provider.NewAdaptivePacer(qps, max(concurrency*2, 4))
	}

	tokenType := "Bearer"
	client := &Client{
		apiBaseURL:         apiBaseURL,
		authBaseURL:        authBaseURL,
		rootFolderID:       strings.TrimSpace(opts.RootFolderID),
		space:              strings.TrimSpace(opts.Space),
		clientID:           clientID,
		clientSecret:       clientSecret,
		clientVersion:      clientVersion,
		packageName:        packageName,
		deviceID:           deviceID,
		userAgent:          userAgent,
		downloadUserAgent:  downloadUserAgent,
		captchaAlgorithms:  append([]string(nil), opts.CaptchaAlgorithms...),
		captchaSign:        strings.TrimSpace(opts.CaptchaSign),
		captchaTimestamp:   strings.TrimSpace(opts.CaptchaTimestamp),
		apiClient:          &apiClient,
		httpClient:         &downloadClient,
		ownsHTTP:           ownsHTTP,
		pacer:              pacer,
		uploadConcurrency:  concurrency,
		uploadChunkSize:    chunkSize,
		uploadMinPartSize:  minPartSize,
		onCredentialUpdate: opts.OnCredentialUpdate,
		skipRefresh:        opts.SkipCredentialRefresh,
		dirCache:           make(map[string]cachedDir),
		cacheTTL:           defaultCacheTTL,
		cacheMaxDirs:       maxCachedDirs,
		auth: authState{
			accessToken:  accessToken,
			refreshToken: refreshToken,
			tokenType:    tokenType,
			expiresAt:    opts.TokenExpiresAt,
			userID:       strings.TrimSpace(opts.UserID),
			captchaToken: strings.TrimSpace(opts.CaptchaToken),
		},
	}
	if strings.TrimSpace(opts.DeviceID) == "" && client.onCredentialUpdate != nil {
		if err := client.onCredentialUpdate(map[string]string{"device_id": deviceID}); err != nil {
			return nil, fmt.Errorf("保存迅雷云盘设备 ID: %w", err)
		}
	}
	return client, nil
}

// ValidateConfig checks the saved Xunlei credentials and endpoint settings.
func ValidateConfig(config map[string]string) error {
	if err := validateClientConfig(config["access_token"], config["refresh_token"], config["api_base_url"], config["auth_base_url"]); err != nil {
		return err
	}
	_, err := provider.ParseXunleiTokenExpiry(config["token_expires_at"])
	return err
}

func validateClientConfig(access, refresh, apiBaseURL, authBaseURL string) error {
	if !usableCredential(access) && !usableCredential(refresh) {
		return fmt.Errorf("%w: 迅雷云盘需要 Access Token 或 Refresh Token", provider.ErrAuthExpired)
	}
	for _, endpoint := range []struct{ field, value string }{
		{"api_base_url", apiBaseURL},
		{"auth_base_url", authBaseURL},
	} {
		value := strings.TrimSpace(endpoint.value)
		if value == "" {
			continue
		}
		u, err := url.Parse(value)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
			u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(value, "#") {
			return fmt.Errorf("迅雷云盘 %s 必须为不含凭据、查询参数或片段的 HTTP(S) 地址", endpoint.field)
		}
	}
	return nil
}

func usableCredential(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || value == "[REDACTED]" {
		return false
	}
	for _, r := range value {
		if r != '*' {
			return true
		}
	}
	return false
}

// Capabilities implements provider.Backend.
func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverXunlei)
	caps.DefaultConcurrency = c.uploadConcurrency
	if c.pacer != nil {
		caps.DefaultQPS = c.pacer.BaseQPS()
	}
	return caps
}

// Pacer implements provider.PacerProvider.
func (c *Client) Pacer() *provider.AdaptivePacer { return c.pacer }

// Close releases idle HTTP transport connections owned by this client.
func (c *Client) Close() error {
	if c.ownsHTTP {
		if c.apiClient != nil {
			c.apiClient.CloseIdleConnections()
		}
		if c.httpClient != nil {
			c.httpClient.CloseIdleConnections()
		}
	}
	return nil
}

func (c *Client) baseHeaders() http.Header {
	headers := make(http.Header, 6)
	headers.Set("User-Agent", c.userAgent)
	headers.Set("Accept", "application/json;charset=UTF-8")
	headers.Set("X-Device-Id", c.deviceID)
	headers.Set("X-Client-Id", c.clientID)
	headers.Set("X-Client-Version", c.clientVersion)
	return headers
}

func (c *Client) accessToken(ctx context.Context, rejected string) (string, error) {
	c.auth.mu.Lock()
	defer c.auth.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}

	needsRefresh := c.auth.accessToken == "" ||
		(rejected != "" && c.auth.accessToken == rejected) ||
		(!c.auth.expiresAt.IsZero() && time.Until(c.auth.expiresAt) <= tokenRefreshWindow)
	if !needsRefresh {
		return c.auth.accessToken, nil
	}
	if c.skipRefresh {
		return "", fmt.Errorf("%w: 请在迅雷云盘连接中刷新凭据后重新测试代理", provider.ErrAuthExpired)
	}
	if c.auth.refreshToken == "" {
		return "", fmt.Errorf("%w: 迅雷云盘 Access Token 已失效且未配置 Refresh Token", provider.ErrAuthExpired)
	}

	token, err := c.refreshAccessToken(ctx, c.auth.refreshToken)
	if err != nil {
		return "", err
	}
	c.auth.accessToken = token.AccessToken
	if token.TokenType != "" {
		c.auth.tokenType = token.TokenType
	}
	if token.RefreshToken != "" {
		c.auth.refreshToken = token.RefreshToken
	}
	if token.UserID != "" {
		c.auth.userID = token.UserID
	}
	if token.ExpiresIn > 0 {
		c.auth.expiresAt = time.Now().UTC().Add(time.Duration(token.ExpiresIn) * time.Second)
	} else {
		c.auth.expiresAt = time.Time{}
	}

	if c.onCredentialUpdate != nil {
		changes := map[string]string{
			"access_token":     c.auth.accessToken,
			"refresh_token":    c.auth.refreshToken,
			"token_expires_at": "",
		}
		if !c.auth.expiresAt.IsZero() {
			changes["token_expires_at"] = c.auth.expiresAt.Format(time.RFC3339)
		}
		if c.auth.userID != "" {
			changes["user_id"] = c.auth.userID
		}
		if err := c.onCredentialUpdate(changes); err != nil {
			return "", fmt.Errorf("保存迅雷云盘刷新凭据: %w", err)
		}
	}
	return c.auth.accessToken, nil
}

func (c *Client) refreshAccessToken(ctx context.Context, refreshToken string) (*tokenResponse, error) {
	payload, err := json.Marshal(map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
		"client_id":     c.clientID,
		"client_secret": c.clientSecret,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authBaseURL+"/auth/token", bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("迅雷云盘刷新凭据请求地址无效")
	}
	req.Header = c.baseHeaders()
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.doPaced(req)
	if err != nil {
		return nil, fmt.Errorf("迅雷云盘刷新凭据请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseSize))
	if readErr != nil {
		return nil, fmt.Errorf("读取迅雷云盘刷新凭据响应失败: %w", readErr)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w: 迅雷云盘 Refresh Token 已失效", provider.ErrAuthExpired)
	}
	apiErr := parseAPIError(resp.StatusCode, body, "POST /auth/token")
	if apiErr != nil {
		if apiErr.StatusCode == http.StatusBadRequest || apiErr.StatusCode == http.StatusUnauthorized {
			return nil, fmt.Errorf("%w: %s", provider.ErrAuthExpired, apiErr.Error())
		}
		return nil, apiErr
	}
	var token tokenResponse
	if err := json.Unmarshal(body, &token); err != nil {
		return nil, fmt.Errorf("解析迅雷云盘刷新凭据响应失败: %w", err)
	}
	if strings.TrimSpace(token.AccessToken) == "" {
		return nil, fmt.Errorf("%w: 迅雷云盘刷新凭据返回空 Access Token", provider.ErrAuthExpired)
	}
	c.pacer.OnSuccess()
	return &token, nil
}

func (c *Client) doPaced(req *http.Request) (*http.Response, error) {
	client := c.apiClient
	if client == nil {
		client = c.httpClient
	}
	return c.doPacedWithClient(req, client)
}

func (c *Client) doPacedWithClient(req *http.Request, client *http.Client) (*http.Response, error) {
	if err := c.pacer.Wait(req.Context()); err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, unwrapURLError(err)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return nil, c.pacer.RecordRateLimit(&provider.RateLimitError{RetryAfter: retryAfter, Message: "迅雷云盘请求被限频"})
	}
	return resp, nil
}

func (c *Client) do(
	ctx context.Context,
	method string,
	rawURL string,
	query url.Values,
	payload any,
	out any,
	withAuth bool,
) error {
	var bodyBytes []byte
	if payload != nil {
		var err error
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	fullURL, err := appendQuery(rawURL, query)
	if err != nil {
		return err
	}
	operation := method + " " + requestPath(fullURL)
	captchaAction := method + ":" + requestPath(fullURL)

	var (
		rejected       string
		authRetried    bool
		captchaRetried bool
	)
	for attempt := 0; attempt < 3; attempt++ {
		token := ""
		if withAuth {
			token, err = c.accessToken(ctx, rejected)
			if err != nil {
				return err
			}
		}

		var body io.Reader
		if bodyBytes != nil {
			body = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
		if err != nil {
			return errors.New("迅雷云盘请求地址无效")
		}
		req.Header = c.baseHeaders()
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
			req.ContentLength = int64(len(bodyBytes))
		}
		if withAuth {
			c.auth.mu.Lock()
			tokenType := c.auth.tokenType
			captchaToken := c.auth.captchaToken
			c.auth.mu.Unlock()
			if tokenType == "" {
				tokenType = "Bearer"
			}
			req.Header.Set("Authorization", tokenType+" "+token)
			if captchaToken != "" {
				req.Header.Set("X-Captcha-Token", captchaToken)
			}
		}

		resp, err := c.doPaced(req)
		if err != nil {
			return fmt.Errorf("迅雷云盘 %s 请求失败: %w", method, err)
		}
		rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseSize))
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("读取迅雷云盘 %s 响应失败: %w", method, readErr)
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			apiErr := parseAPIError(resp.StatusCode, rawBody, operation)
			if apiErr == nil {
				if out != nil && len(bytes.TrimSpace(rawBody)) > 0 {
					if err := json.Unmarshal(rawBody, out); err != nil {
						return fmt.Errorf("解析迅雷云盘响应失败: %w", err)
					}
				}
				c.pacer.OnSuccess()
				return nil
			}
			if withAuth && apiErr.requiresAuthRefresh() && !authRetried {
				authRetried = true
				rejected = token
				continue
			}
			if withAuth && apiErr.requiresCaptcha() && !captchaRetried {
				captchaRetried = true
				if err := c.refreshCaptchaToken(ctx, captchaAction); err != nil {
					return err
				}
				continue
			}
			return apiErr
		}

		apiErr := parseAPIError(resp.StatusCode, rawBody, operation)
		if apiErr == nil {
			apiErr = &APIError{StatusCode: resp.StatusCode, Operation: operation}
		}
		if withAuth && (resp.StatusCode == http.StatusUnauthorized || apiErr.requiresAuthRefresh()) && !authRetried {
			authRetried = true
			rejected = token
			continue
		}
		if withAuth && apiErr.requiresCaptcha() && !captchaRetried {
			captchaRetried = true
			if err := c.refreshCaptchaToken(ctx, captchaAction); err != nil {
				return err
			}
			continue
		}
		return apiErr
	}
	return fmt.Errorf("%w: 迅雷云盘认证重试次数过多", provider.ErrAuthExpired)
}

func appendQuery(rawURL string, query url.Values) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	return u.String(), nil
}

func requestPath(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if u.Path == "" {
		return "/"
	}
	return u.Path
}

func unwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// APIError represents a Xunlei API error response.
type APIError struct {
	StatusCode int
	Code       int64
	Message    string
	Operation  string
}

func (e *APIError) Error() string {
	parts := make([]string, 0, 4)
	if e.Operation != "" {
		parts = append(parts, e.Operation)
	}
	if e.StatusCode != 0 && (e.StatusCode < 200 || e.StatusCode >= 300) {
		parts = append(parts, fmt.Sprintf("HTTP %d", e.StatusCode))
	}
	if e.Code != 0 {
		parts = append(parts, fmt.Sprintf("error_code=%d", e.Code))
	}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	if len(parts) == 0 {
		return "迅雷云盘请求失败"
	}
	return "迅雷云盘: " + strings.Join(parts, ": ")
}

func (e *APIError) requiresAuthRefresh() bool {
	if e == nil {
		return false
	}
	if e.requiresCaptcha() {
		return false
	}
	if e.StatusCode == http.StatusUnauthorized {
		return true
	}
	switch e.Code {
	case 4122, 4121, 10, 16:
		return true
	}
	lower := strings.ToLower(e.Message)
	return strings.Contains(lower, "token expired") || strings.Contains(lower, "invalid token")
}

func (e *APIError) requiresCaptcha() bool {
	if e == nil {
		return false
	}
	if e.Code == 9 {
		return true
	}
	return strings.Contains(strings.ToLower(e.Message), "captcha_required")
}

func parseAPIError(status int, body []byte, operation string) *APIError {
	var parsed apiErrorBody
	_ = json.Unmarshal(body, &parsed)
	message := strings.TrimSpace(parsed.ErrorDescription)
	if message == "" {
		message = strings.TrimSpace(parsed.Error)
	}
	if message == "success" && parsed.ErrorCode == 0 {
		message = ""
	}
	hasAPIError := parsed.ErrorCode != 0 || (message != "" && message != "success")
	if status >= 200 && status < 300 && !hasAPIError {
		return nil
	}
	err := &APIError{StatusCode: status, Code: parsed.ErrorCode.Int64(), Message: message, Operation: operation}
	return err
}

func mapBackendError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	lower := strings.ToLower(apiErr.Message)
	switch {
	case apiErr.StatusCode == http.StatusNotFound || strings.Contains(lower, "not found") || strings.Contains(lower, "not exist"):
		return fmt.Errorf("%w: %v", provider.ErrNotFound, err)
	case apiErr.StatusCode == http.StatusUnauthorized || apiErr.requiresAuthRefresh():
		return fmt.Errorf("%w: %v", provider.ErrAuthExpired, err)
	case apiErr.StatusCode == http.StatusTooManyRequests:
		return &provider.RateLimitError{Message: err.Error()}
	case apiErr.requiresCaptcha():
		return fmt.Errorf("%w: %v", provider.ErrRecoveryRequired, err)
	case apiErr.StatusCode == http.StatusForbidden || apiErr.StatusCode == http.StatusConflict:
		return fmt.Errorf("%w: %v", provider.ErrRecoveryRequired, err)
	default:
		return err
	}
}

func isLocalHost(host string) bool {
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	return net.ParseIP(host) != nil
}

func (c *Client) cacheNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) effectiveCacheTTL() time.Duration {
	if c.cacheTTL > 0 {
		return c.cacheTTL
	}
	return defaultCacheTTL
}

func (c *Client) effectiveCacheMaxDirs() int {
	if c.cacheMaxDirs > 0 {
		return c.cacheMaxDirs
	}
	return maxCachedDirs
}

func (c *Client) currentCacheGen() uint64 {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	return c.cacheGen
}

func (c *Client) evictDirCacheLocked(now time.Time) {
	maxDirs := c.effectiveCacheMaxDirs()
	if len(c.dirCache) < maxDirs {
		return
	}
	var oldestKey string
	var oldestExp time.Time
	hasOldest := false
	for k, v := range c.dirCache {
		if !now.Before(v.expireAt) {
			delete(c.dirCache, k)
			continue
		}
		if !hasOldest || v.expireAt.Before(oldestExp) {
			oldestKey = k
			oldestExp = v.expireAt
			hasOldest = true
		}
	}
	if len(c.dirCache) >= maxDirs && hasOldest {
		delete(c.dirCache, oldestKey)
	}
}

// invalidateCache drops prefix and its descendants and advances the mutation
// generation so in-flight listings cannot write back entries observed earlier.
func (c *Client) invalidateCache(prefix string) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.cacheGen++
	if c.dirCache == nil {
		return
	}
	if prefix == "" {
		clear(c.dirCache)
		return
	}
	delete(c.dirCache, prefix)
	childPrefix := prefix + "/"
	for key := range c.dirCache {
		if strings.HasPrefix(key, childPrefix) {
			delete(c.dirCache, key)
		}
	}
	parent, base := splitParentBase(prefix)
	if dir, ok := c.dirCache[parent]; ok {
		delete(dir.entries, base)
	}
}

// invalidateChildren drops cached descendants of parent and advances the
// mutation generation.
func (c *Client) invalidateChildren(parent string) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.cacheGen++
	if c.dirCache == nil {
		return
	}
	if parent == "" {
		clear(c.dirCache)
		return
	}
	delete(c.dirCache, parent)
	childPrefix := parent + "/"
	for key := range c.dirCache {
		if strings.HasPrefix(key, childPrefix) {
			delete(c.dirCache, key)
		}
	}
}

func (c *Client) cacheDirIfUnchanged(gen uint64, parentPath string, entries []provider.RemoteEntry) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.cacheGen != gen {
		return
	}
	if c.dirCache == nil {
		c.dirCache = make(map[string]cachedDir)
	}
	now := c.cacheNow()
	if _, exists := c.dirCache[parentPath]; !exists {
		c.evictDirCacheLocked(now)
	}
	dirMap := make(map[string]provider.RemoteEntry, len(entries))
	for _, entry := range entries {
		if entry.Name == "" {
			continue
		}
		dirMap[entry.Name] = entry
	}
	c.dirCache[parentPath] = cachedDir{
		entries:  dirMap,
		expireAt: now.Add(c.effectiveCacheTTL()),
	}
}

func (c *Client) cacheEntry(path string, entry provider.RemoteEntry) {
	if path == "" {
		return
	}
	parent, base := splitParentBase(path)
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.dirCache == nil {
		c.dirCache = make(map[string]cachedDir)
	}
	now := c.cacheNow()
	dir, ok := c.dirCache[parent]
	if !ok || !now.Before(dir.expireAt) {
		if !ok {
			c.evictDirCacheLocked(now)
		}
		dir = cachedDir{
			entries:  make(map[string]provider.RemoteEntry),
			expireAt: now.Add(c.effectiveCacheTTL()),
		}
		c.dirCache[parent] = dir
	} else {
		dir.expireAt = now.Add(c.effectiveCacheTTL())
		c.dirCache[parent] = dir
	}
	dir.entries[base] = entry
}

func (c *Client) cachedEntry(path string, fresh bool) (provider.RemoteEntry, bool) {
	if fresh || path == "" {
		return provider.RemoteEntry{}, false
	}
	parent, base := splitParentBase(path)
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	dir, ok := c.dirCache[parent]
	if !ok {
		return provider.RemoteEntry{}, false
	}
	if !c.cacheNow().Before(dir.expireAt) {
		delete(c.dirCache, parent)
		return provider.RemoteEntry{}, false
	}
	entry, ok := dir.entries[base]
	return entry, ok
}
