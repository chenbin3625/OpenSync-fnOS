package pikpak

import (
	"bytes"
	"container/list"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	defaultPlatform          = "web"
	defaultUploadConcurrency = 4
	defaultPartSize          = 8 << 20
	defaultSinglePutCutoff   = 8 << 20
	maxParts                 = 10000
	maxAPIResponse           = 8 << 20
	requestTimeout           = 60 * time.Second
	taskPollInterval         = 500 * time.Millisecond
	taskTimeout              = 5 * time.Minute
)

type platformProfile struct {
	name          string
	clientID      string
	clientSecret  string
	clientVersion string
	packageName   string
	userAgent     string
	salts         []string
}

var platformProfiles = map[string]platformProfile{
	"web": {
		name:          "web",
		clientID:      "YUMx5nI8ZU8Ap8pm",
		clientSecret:  "dbw2OtmVEeuUvIptb1Coyg",
		clientVersion: "2.0.0",
		packageName:   "mypikpak.com",
		userAgent:     "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/117.0.0.0 Safari/537.36",
		salts: []string{
			"C9qPpZLN8ucRTaTiUMWYS9cQvWOE",
			"+r6CQVxjzJV6LCV",
			"F",
			"pFJRC",
			"9WXYIDGrwTCz2OiVlgZa90qpECPD6olt",
			"/750aCr4lm/Sly/c",
			"RB+DT/gZCrbV",
			"",
			"CyLsf7hdkIRxRm215hl",
			"7xHvLi2tOYP0Y92b",
			"ZGTXXxu8E/MIWaEDB+Sm/",
			"1UI3",
			"E7fP5Pfijd+7K+t6Tg/NhuLq0eEUVChpJSkrKxpO",
			"ihtqpG6FMt65+Xk+tWUH2",
			"NhXXU9rg4XXdzo7u5o",
		},
	},
	"android": {
		name:          "android",
		clientID:      "YNxT9w7GMdWvEOKa",
		clientSecret:  "dbw2OtmVEeuUvIptb1Coyg",
		clientVersion: "1.53.2",
		packageName:   "com.pikcloud.pikpak",
		userAgent:     "ANDROID-com.pikcloud.pikpak/1.53.2",
		salts: []string{
			"SOP04dGzk0TNO7t7t9ekDbAmx+eq0OI1ovEx",
			"nVBjhYiND4hZ2NCGyV5beamIr7k6ifAsAbl",
			"Ddjpt5B/Cit6EDq2a6cXgxY9lkEIOw4yC1GDF28KrA",
			"VVCogcmSNIVvgV6U+AochorydiSymi68YVNGiz",
			"u5ujk5sM62gpJOsB/1Gu/zsfgfZO",
			"dXYIiBOAHZgzSruaQ2Nhrqc2im",
			"z5jUTBSIpBN9g4qSJGlidNAutX6",
			"KJE2oveZ34du/g1tiimm",
		},
	},
	"pc": {
		name:          "pc",
		clientID:      "YvtoWO6GNHiuCl7x",
		clientSecret:  "1NIH5R1IEe2pAxZE3hv3uA",
		clientVersion: "2.6.11.4955",
		packageName:   "mypikpak.com",
		userAgent:     "MainWindow Mozilla/5.0 (Windows NT 10.0; WOW64) AppleWebKit/537.36 (KHTML, like Gecko) PikPak/2.6.11.4955 Chrome/100.0.4896.160 Electron/18.3.15 Safari/537.36",
		salts: []string{
			"KHBJ07an7ROXDoK7Db",
			"G6n399rSWkl7WcQmw5rpQInurc1DkLmLJqE",
			"JZD1A3M4x+jBFN62hkr7VDhkkZxb9g3rWqRZqFAAb",
			"fQnw/AmSlbbI91Ik15gpddGgyU7U",
			"/Dv9JdPYSj3sHiWjouR95NTQff",
			"yGx2zuTjbWENZqecNI+edrQgqmZKP",
			"ljrbSzdHLwbqcRn",
			"lSHAsqCkGDGxQqqwrVu",
			"TsWXI81fD1",
			"vk7hBjawK/rOSrSWajtbMk95nfgf3",
		},
	},
}

func profileFor(platform string) (platformProfile, error) {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if platform == "" {
		platform = defaultPlatform
	}
	profile, ok := platformProfiles[platform]
	if !ok {
		return platformProfile{}, fmt.Errorf("不支持的 PikPak platform %q（可选 web、android、pc）", platform)
	}
	return profile, nil
}

// Client is a pure-Go PikPak REST + Aliyun OSS multipart backend.
type Client struct {
	profile     platformProfile
	apiBaseURL  string
	authBaseURL string
	username    string
	password    string
	deviceID    string
	userID      string
	rootID      string
	userAgent   string

	apiHTTP      *http.Client
	downloadHTTP *http.Client
	uploadHTTP   *http.Client
	pacer        *provider.AdaptivePacer
	session      *provider.PikPakSession
	skipRefresh  bool

	uploadConcurrency int
	partSize          int64
	singlePutCutoff   int64

	captchaMu        sync.RWMutex
	captchaRefreshMu sync.Mutex
	captchaToken     string
	captchaExpiry    time.Time
	userMu           sync.Mutex

	parentLocksMu sync.Mutex
	parentLocks   map[string]*parentLock

	dirCacheMu  sync.Mutex
	dirCacheTTL time.Duration
	dirCacheMax int
	dirCacheGen uint64
	dirCache    map[string]*pikpakDirCacheEntry
	dirOrder    *list.List
}

type parentLock struct {
	mu   sync.Mutex
	refs int
}

type pikpakDirCacheEntry struct {
	entries  []provider.RemoteEntry
	expireAt time.Time
	orderEl  *list.Element
}

const (
	defaultDirCacheTTL = 30 * time.Second
	defaultDirCacheMax = 1024
)

func (c *Client) lockParents(keys ...string) func() {
	uniq := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		k = strings.Trim(k, "/")
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		uniq = append(uniq, k)
	}
	sort.Strings(uniq)

	c.parentLocksMu.Lock()
	if c.parentLocks == nil {
		c.parentLocks = make(map[string]*parentLock)
	}
	locks := make([]*parentLock, len(uniq))
	for i, k := range uniq {
		pl := c.parentLocks[k]
		if pl == nil {
			pl = &parentLock{}
			c.parentLocks[k] = pl
		}
		pl.refs++
		locks[i] = pl
	}
	c.parentLocksMu.Unlock()

	for _, pl := range locks {
		pl.mu.Lock()
	}
	return func() {
		for i := len(locks) - 1; i >= 0; i-- {
			locks[i].mu.Unlock()
		}
		c.parentLocksMu.Lock()
		for i, k := range uniq {
			pl := locks[i]
			pl.refs--
			if pl.refs == 0 {
				delete(c.parentLocks, k)
			}
		}
		c.parentLocksMu.Unlock()
	}
}

func (c *Client) ensureDirCacheLocked() {
	if c.dirCache == nil {
		c.dirCache = make(map[string]*pikpakDirCacheEntry)
	}
	if c.dirOrder == nil {
		c.dirOrder = list.New()
	}
}

func (c *Client) dirCacheSnapshotGen() uint64 {
	c.dirCacheMu.Lock()
	defer c.dirCacheMu.Unlock()
	return c.dirCacheGen
}

func (c *Client) getCachedDir(parentID, kind string) ([]provider.RemoteEntry, bool) {
	c.dirCacheMu.Lock()
	defer c.dirCacheMu.Unlock()
	entry, ok := c.dirCache[parentID]
	if !ok {
		return nil, false
	}
	if time.Now().After(entry.expireAt) {
		if entry.orderEl != nil {
			c.dirOrder.Remove(entry.orderEl)
		}
		delete(c.dirCache, parentID)
		return nil, false
	}
	if kind == "" {
		out := make([]provider.RemoteEntry, len(entry.entries))
		copy(out, entry.entries)
		return out, true
	}
	out := make([]provider.RemoteEntry, 0, len(entry.entries))
	for _, e := range entry.entries {
		if kind == kindFolder && !e.IsDir {
			continue
		}
		if kind == kindFile && e.IsDir {
			continue
		}
		out = append(out, e)
	}
	return out, true
}

func (c *Client) setCachedDir(parentID string, gen uint64, entries []provider.RemoteEntry) {
	ttl := c.dirCacheTTL
	if ttl <= 0 {
		ttl = defaultDirCacheTTL
	}
	maxDirs := c.dirCacheMax
	if maxDirs <= 0 {
		maxDirs = defaultDirCacheMax
	}
	copied := make([]provider.RemoteEntry, len(entries))
	copy(copied, entries)
	now := time.Now()
	c.dirCacheMu.Lock()
	defer c.dirCacheMu.Unlock()
	if c.dirCacheGen != gen {
		return
	}
	c.ensureDirCacheLocked()
	if old, ok := c.dirCache[parentID]; ok {
		if old.orderEl != nil {
			c.dirOrder.Remove(old.orderEl)
		}
		delete(c.dirCache, parentID)
	} else {
		for el := c.dirOrder.Back(); el != nil && len(c.dirCache) >= maxDirs; {
			prev := el.Prev()
			id := el.Value.(string)
			if e, ok := c.dirCache[id]; ok && now.After(e.expireAt) {
				c.dirOrder.Remove(el)
				delete(c.dirCache, id)
			}
			el = prev
		}
		for len(c.dirCache) >= maxDirs {
			tail := c.dirOrder.Back()
			if tail == nil {
				break
			}
			c.dirOrder.Remove(tail)
			delete(c.dirCache, tail.Value.(string))
		}
	}
	node := &pikpakDirCacheEntry{entries: copied, expireAt: now.Add(ttl)}
	node.orderEl = c.dirOrder.PushFront(parentID)
	c.dirCache[parentID] = node
}

func (c *Client) invalidateDirCache(parentID string) {
	c.dirCacheMu.Lock()
	defer c.dirCacheMu.Unlock()
	c.dirCacheGen++
	if c.dirCache == nil {
		return
	}
	if old, ok := c.dirCache[parentID]; ok {
		if old.orderEl != nil {
			c.dirOrder.Remove(old.orderEl)
		}
		delete(c.dirCache, parentID)
	}
}

func (c *Client) invalidateAllDirCache() {
	c.dirCacheMu.Lock()
	defer c.dirCacheMu.Unlock()
	c.dirCacheGen++
	clear(c.dirCache)
	if c.dirOrder != nil {
		c.dirOrder.Init()
	}
}

var (
	_ provider.Backend       = (*Client)(nil)
	_ provider.PacerProvider = (*Client)(nil)
)

// NewClient constructs a PikPak backend from provider.PikPakOptions.
func NewClient(opts provider.PikPakOptions) (*Client, error) {
	profile, err := profileFor(opts.Platform)
	if err != nil {
		return nil, err
	}
	username := strings.TrimSpace(opts.Username)
	password := opts.Password
	if (username == "") != (password == "") {
		return nil, errors.New("PikPak 用户名和密码必须同时填写")
	}

	apiBaseURL, err := normalizeBaseURL(opts.APIBaseURL, provider.DefaultPikPakAPIBaseURL)
	if err != nil {
		return nil, fmt.Errorf("PikPak API 地址无效: %w", err)
	}
	authBaseURL, err := normalizeBaseURL(opts.AuthBaseURL, provider.DefaultPikPakAuthBaseURL)
	if err != nil {
		return nil, fmt.Errorf("PikPak 认证地址无效: %w", err)
	}

	deviceID := strings.TrimSpace(opts.DeviceID)
	if deviceID == "" && opts.Session != nil {
		deviceID = opts.Session.DeviceID()
	}
	if deviceID == "" {
		deviceID = provider.NewPikPakDeviceID(username)
	}
	if len(deviceID) != 32 {
		return nil, errors.New("PikPak device_id 必须是 32 个字符")
	}

	session := opts.Session
	if session == nil {
		session = provider.NewPikPakSession(provider.PikPakToken{
			OAuthToken: provider.OAuthToken{
				AccessToken:  strings.TrimSpace(opts.AccessToken),
				RefreshToken: strings.TrimSpace(opts.RefreshToken),
				Expiry:       opts.TokenExpiresAt,
			},
		}, deviceID, nil)
	}
	session.SetDeviceID(deviceID)
	if snapshot := session.Snapshot(); snapshot.AccessToken == "" && snapshot.RefreshToken == "" &&
		strings.TrimSpace(opts.AccessToken) == "" && strings.TrimSpace(opts.RefreshToken) == "" &&
		(username == "" || password == "") {
		return nil, fmt.Errorf("%w: 请填写 PikPak Refresh Token、Access Token，或用户名和密码", provider.ErrAuthExpired)
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 0)
		if err != nil {
			return nil, err
		}
	}
	apiHTTP := *httpClient
	if apiHTTP.Timeout == 0 {
		apiHTTP.Timeout = requestTimeout
	}
	apiHTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	uploadHTTP := *httpClient
	uploadHTTP.Timeout = 0
	uploadHTTP.CheckRedirect = apiHTTP.CheckRedirect
	downloadHTTP := *httpClient
	downloadHTTP.Timeout = 0

	qps := opts.RateLimitQPS
	if qps <= 0 {
		qps = provider.DefaultCapabilities(provider.DriverPikPak).DefaultQPS
	}
	concurrency := opts.UploadConcurrency
	if concurrency <= 0 {
		concurrency = defaultUploadConcurrency
	}
	concurrency = min(max(concurrency, 1), 16)
	partSize := opts.PartSize
	if partSize <= 0 {
		partSize = defaultPartSize
	}
	singlePutCutoff := opts.SinglePutCutoff
	if singlePutCutoff <= 0 {
		singlePutCutoff = defaultSinglePutCutoff
	}
	pacer := opts.Pacer
	if pacer == nil {
		pacer = provider.NewAdaptivePacer(qps, max(concurrency*2, 4))
	}
	userAgent := strings.TrimSpace(opts.UserAgent)
	if userAgent == "" {
		userAgent = profile.userAgent
	}
	rootID := strings.TrimSpace(opts.RootFolderID)
	if err := provider.ValidatePikPakRootFolderID(rootID); err != nil {
		return nil, err
	}

	client := &Client{
		profile:           profile,
		apiBaseURL:        apiBaseURL,
		authBaseURL:       authBaseURL,
		username:          username,
		password:          password,
		deviceID:          deviceID,
		userID:            session.Snapshot().UserID,
		rootID:            rootID,
		userAgent:         userAgent,
		apiHTTP:           &apiHTTP,
		downloadHTTP:      &downloadHTTP,
		uploadHTTP:        &uploadHTTP,
		pacer:             pacer,
		session:           session,
		skipRefresh:       opts.SkipCredentialRefresh,
		uploadConcurrency: concurrency,
		partSize:          partSize,
		singlePutCutoff:   singlePutCutoff,
	}
	client.captchaToken, client.captchaExpiry = session.Captcha()
	if client.captchaToken == "" {
		client.captchaToken, client.captchaExpiry = parseCaptchaInput(opts.CaptchaToken)
	}
	if client.userID == "" {
		client.userID = userIDFromJWT(client.session.Snapshot().AccessToken)
	}
	return client, nil
}

func normalizeBaseURL(raw, fallback string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = fallback
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q", parsed.Scheme)
	}
	if parsed.Host == "" || parsed.User != nil {
		return "", errors.New("missing or invalid host")
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

func parseCaptchaInput(raw string) (string, time.Time) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", time.Time{}
	}
	if strings.HasPrefix(raw, "{") {
		var payload struct {
			Token     string    `json:"captcha_token"`
			ExpiresIn int64     `json:"expires_in"`
			Expiry    time.Time `json:"expiry"`
		}
		if json.Unmarshal([]byte(raw), &payload) == nil && strings.TrimSpace(payload.Token) != "" {
			expiry := payload.Expiry
			if expiry.IsZero() && payload.ExpiresIn > 0 {
				expiry = time.Now().Add(time.Duration(payload.ExpiresIn) * time.Second)
			}
			return strings.TrimSpace(payload.Token), expiry
		}
	}
	return raw, time.Time{}
}

func userIDFromJWT(token string) string {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var body struct {
		Sub string `json:"sub"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return ""
	}
	return strings.TrimSpace(body.Sub)
}

// Capabilities returns PikPak's provider capabilities.
func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverPikPak)
	caps.DefaultQPS = c.pacer.BaseQPS()
	caps.DefaultConcurrency = c.uploadConcurrency
	return caps
}

// Pacer returns the shared account-level AdaptivePacer.
func (c *Client) Pacer() *provider.AdaptivePacer { return c.pacer }

// Close releases idle HTTP connections.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	if c.apiHTTP != nil {
		c.apiHTTP.CloseIdleConnections()
	}
	if c.downloadHTTP != nil {
		c.downloadHTTP.CloseIdleConnections()
	}
	if c.uploadHTTP != nil {
		c.uploadHTTP.CloseIdleConnections()
	}
	return nil
}

// Credentials returns the current account credentials for verification responses.
func (c *Client) Credentials() provider.PikPakToken {
	if c == nil || c.session == nil {
		return provider.PikPakToken{}
	}
	token := c.session.Snapshot()
	if token.UserID == "" {
		token.UserID = c.currentUserID()
	}
	return token
}

// DeviceID returns the device ID used for this connection.
func (c *Client) DeviceID() string { return c.deviceID }

// TestConnection verifies the token and drive access with a lightweight quota call.
func (c *Client) TestConnection(ctx context.Context) error {
	var about aboutResponse
	if err := c.doAPI(ctx, "查询账号", http.MethodGet, "/drive/v1/about", nil, nil, &about, true); err != nil {
		return err
	}
	if c.rootID == "" || c.rootID == "root" {
		return nil
	}
	file, err := c.getFile(ctx, c.rootID)
	if err != nil {
		if errors.Is(err, provider.ErrNotFound) {
			return fmt.Errorf("%w: PikPak 根目录 %q 不存在或不可访问: %v", provider.ErrNotFound, c.rootID, err)
		}
		return fmt.Errorf("PikPak 根目录 %q 不可访问: %w", c.rootID, err)
	}
	if file.Kind != kindFolder {
		return fmt.Errorf("%w: PikPak 根目录 %q 不是文件夹", provider.ErrNotFound, c.rootID)
	}
	return nil
}

func (c *Client) accessToken(ctx context.Context, rejected string) (string, error) {
	token, err := c.session.AccessToken(ctx, rejected, c.skipRefresh, c.refreshCredential)
	if err != nil {
		return "", err
	}
	if c.currentUserID() == "" {
		c.setUserID(userIDFromJWT(token))
	}
	return token, nil
}

func (c *Client) currentUserID() string {
	c.userMu.Lock()
	defer c.userMu.Unlock()
	return c.userID
}

func (c *Client) setUserID(userID string) {
	if userID == "" {
		return
	}
	c.userMu.Lock()
	c.userID = userID
	c.userMu.Unlock()
}

func (c *Client) refreshCredential(ctx context.Context, refreshToken string) (provider.PikPakToken, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		if c.username != "" && c.password != "" && !c.skipRefresh {
			return c.login(ctx)
		}
		return provider.PikPakToken{}, fmt.Errorf("%w: PikPak 缺少 Refresh Token", provider.ErrAuthExpired)
	}
	payload := map[string]string{
		"client_id":     c.profile.clientID,
		"client_secret": c.profile.clientSecret,
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
	}
	var response tokenResponse
	err := c.postAuthJSON(ctx, "刷新登录", "/v1/auth/token", url.Values{"client_id": {c.profile.clientID}}, payload, "", &response)
	if err == nil {
		token, tokenErr := c.tokenFromResponse(response)
		if tokenErr == nil {
			return token, nil
		}
		err = tokenErr
	}
	if isInvalidGrant(err) && c.username != "" && c.password != "" && !c.skipRefresh {
		return c.login(ctx)
	}
	if errors.Is(err, provider.ErrRateLimited) {
		return provider.PikPakToken{}, err
	}
	if isAuthFailure(err) {
		return provider.PikPakToken{}, fmt.Errorf("%w: PikPak 刷新令牌失败: %v", provider.ErrAuthExpired, err)
	}
	return provider.PikPakToken{}, fmt.Errorf("PikPak 刷新令牌失败: %w", err)
}

func (c *Client) login(ctx context.Context) (provider.PikPakToken, error) {
	if c.username == "" || c.password == "" {
		return provider.PikPakToken{}, fmt.Errorf("%w: PikPak 需要用户名和密码重新登录", provider.ErrAuthExpired)
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		captcha, err := c.captchaFor(ctx, "POST:/v1/auth/signin", true)
		if err != nil {
			return provider.PikPakToken{}, err
		}
		payload := map[string]string{
			"client_id":     c.profile.clientID,
			"client_secret": c.profile.clientSecret,
			"grant_type":    "password",
			"username":      c.username,
			"password":      c.password,
			"captcha_token": captcha,
		}
		var response tokenResponse
		err = c.postAuthJSON(ctx, "账号登录", "/v1/auth/signin", url.Values{"client_id": {c.profile.clientID}}, payload, captcha, &response)
		if err == nil {
			token, tokenErr := c.tokenFromResponse(response)
			if tokenErr != nil {
				return provider.PikPakToken{}, tokenErr
			}
			c.setUserID(token.UserID)
			c.invalidateCaptcha()
			return token, nil
		}
		if isCaptchaError(err) {
			c.invalidateCaptcha()
			lastErr = err
			continue
		}
		return provider.PikPakToken{}, mapAuthError("PikPak 账号登录", err)
	}
	return provider.PikPakToken{}, fmt.Errorf("%w: PikPak 登录需要验证码或人工验证: %v", provider.ErrAuthExpired, lastErr)
}

func (c *Client) tokenFromResponse(response tokenResponse) (provider.PikPakToken, error) {
	accessToken := strings.TrimSpace(response.AccessToken)
	if accessToken == "" {
		return provider.PikPakToken{}, fmt.Errorf("%w: PikPak 返回了空的 Access Token", provider.ErrAuthExpired)
	}
	expiry := time.Time{}
	if response.ExpiresIn > 0 {
		expiry = time.Now().Add(time.Duration(response.ExpiresIn) * time.Second)
	}
	userID := strings.TrimSpace(response.Sub)
	if userID == "" {
		userID = userIDFromJWT(accessToken)
	}
	return provider.PikPakToken{
		OAuthToken: provider.OAuthToken{
			AccessToken:  accessToken,
			RefreshToken: strings.TrimSpace(response.RefreshToken),
			TokenType:    strings.TrimSpace(response.TokenType),
			ExpiresIn:    int(response.ExpiresIn),
			Expiry:       expiry,
		},
		UserID: userID,
	}, nil
}

func (c *Client) captchaFor(ctx context.Context, action string, login bool) (string, error) {
	c.captchaMu.RLock()
	token := c.captchaToken
	expiry := c.captchaExpiry
	c.captchaMu.RUnlock()
	if token != "" && (expiry.IsZero() || time.Now().Add(10*time.Second).Before(expiry)) {
		return token, nil
	}

	c.captchaRefreshMu.Lock()
	defer c.captchaRefreshMu.Unlock()

	c.captchaMu.RLock()
	prevToken := c.captchaToken
	prevExpiry := c.captchaExpiry
	c.captchaMu.RUnlock()
	if prevToken != "" && (prevExpiry.IsZero() || time.Now().Add(10*time.Second).Before(prevExpiry)) {
		return prevToken, nil
	}

	meta := map[string]string{}
	if login {
		meta["username"] = c.username
	} else {
		timestamp, sign := c.captchaSign()
		meta["client_version"] = c.profile.clientVersion
		meta["package_name"] = c.profile.packageName
		meta["user_id"] = c.currentUserID()
		meta["timestamp"] = timestamp
		meta["captcha_sign"] = sign
	}
	payload := map[string]any{
		"action":        action,
		"captcha_token": prevToken,
		"client_id":     c.profile.clientID,
		"device_id":     c.deviceID,
		"meta":          meta,
		"redirect_uri":  "xlaccsdk01://xbase.cloud/callback?state=harbor",
	}
	var response captchaResponse
	query := url.Values{"client_id": {c.profile.clientID}}
	if err := c.postAuthJSON(ctx, "获取验证码令牌", "/v1/shield/captcha/init", query, payload, "", &response); err != nil {
		return "", fmt.Errorf("获取 PikPak 验证码令牌: %w", err)
	}
	token = strings.TrimSpace(response.CaptchaToken)
	if token == "" {
		return "", fmt.Errorf("%w: PikPak 未返回验证码令牌", provider.ErrAuthExpired)
	}
	if strings.TrimSpace(response.URL) != "" {
		return "", fmt.Errorf("%w: PikPak 要求人工验证，请先完成验证: %s", provider.ErrAuthExpired, strings.TrimSpace(response.URL))
	}
	expiry = time.Time{}
	if response.ExpiresIn > 0 {
		expiry = time.Now().Add(time.Duration(response.ExpiresIn) * time.Second)
	}
	c.captchaMu.Lock()
	c.captchaToken, c.captchaExpiry = token, expiry
	c.captchaMu.Unlock()
	if !login {
		if err := c.session.SetCaptcha(token, expiry); err != nil {
			return "", err
		}
	}
	return token, nil
}

func (c *Client) invalidateCaptcha() {
	c.captchaMu.Lock()
	c.captchaToken, c.captchaExpiry = "", time.Time{}
	c.captchaMu.Unlock()
	c.session.InvalidateCaptcha()
}

func (c *Client) captchaSign() (string, string) {
	timestamp := strconv.FormatInt(time.Now().UnixMilli(), 10)
	value := c.profile.clientID + c.profile.clientVersion + c.profile.packageName + c.deviceID + timestamp
	for _, salt := range c.profile.salts {
		sum := md5.Sum([]byte(value + salt))
		value = hex.EncodeToString(sum[:])
	}
	return timestamp, "1." + value
}

type apiCallError struct {
	Status int
	API    *APIError
}

func (e *apiCallError) Error() string {
	if e == nil {
		return "PikPak API error"
	}
	status := http.StatusText(e.Status)
	if status == "" {
		status = strconv.Itoa(e.Status)
	}
	if e.API != nil && (e.API.Code != 0 || e.API.Reason != "" || e.API.Description != "") {
		return fmt.Sprintf("HTTP %s: %v", status, e.API)
	}
	return "HTTP " + status
}

func (c *Client) doAPI(
	ctx context.Context,
	op, method, path string,
	query url.Values,
	payload, out any,
	safeToRetry bool,
) error {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("%s: 编码请求失败: %w", op, err)
		}
	}
	action := method + ":" + path
	authRetried, captchaRetried := false, false
	transientAttempts := 0
	rejected := ""

	for {
		token, err := c.accessToken(ctx, rejected)
		if err != nil {
			return err
		}
		captcha, err := c.captchaFor(ctx, action, false)
		if err != nil {
			return err
		}
		if err := c.pacer.Wait(ctx); err != nil {
			return err
		}
		endpoint := c.apiBaseURL + path
		if len(query) > 0 {
			endpoint += "?" + query.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("%s: 构造请求失败: %w", op, err)
		}
		c.setAPIHeaders(req)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Captcha-Token", captcha)
		if body != nil {
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		}

		resp, err := c.apiHTTP.Do(req)
		if err != nil {
			err = unwrapURLError(err)
			if safeToRetry && transientAttempts < 3 && ctx.Err() == nil {
				transientAttempts++
				if sleepErr := sleepContext(ctx, provider.JitterDuration(time.Duration(transientAttempts)*300*time.Millisecond)); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			if !safeToRetry {
				return fmt.Errorf("%w: %s 请求结果未知: %v", provider.ErrRecoveryRequired, op, err)
			}
			return fmt.Errorf("%s 请求失败: %w", op, err)
		}
		decodeErr := decodeAPIResponse(resp, out)

		if decodeErr == nil {
			c.pacer.OnSuccess()
			return nil
		}
		var callErr *apiCallError
		if !errors.As(decodeErr, &callErr) {
			return fmt.Errorf("%s: %w", op, decodeErr)
		}
		switch {
		case callErr.Status == http.StatusUnauthorized || isAuthAPIError(callErr.API):
			if authRetried {
				return fmt.Errorf("%w: %s 凭据无效: %v", provider.ErrAuthExpired, op, callErr)
			}
			authRetried = true
			rejected = token
			continue
		case callErr.Status == http.StatusTooManyRequests || isRateLimitAPIError(callErr.API):
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			if retryAfter <= 0 {
				retryAfter = 5 * time.Second
			}
			c.pacer.OnRateLimit(retryAfter)
			return &provider.RateLimitError{RetryAfter: retryAfter, Message: fmt.Sprintf("%s HTTP 429: %v", op, callErr.API)}
		case isCaptchaAPIError(callErr.API):
			if captchaRetried {
				return fmt.Errorf("%w: %s 需要重新完成 PikPak 人工验证: %v", provider.ErrAuthExpired, op, callErr)
			}
			captchaRetried = true
			c.invalidateCaptcha()
			continue
		case callErr.Status >= 500:
			if safeToRetry && transientAttempts < 3 && ctx.Err() == nil {
				transientAttempts++
				if sleepErr := sleepContext(ctx, provider.JitterDuration(time.Duration(transientAttempts)*400*time.Millisecond)); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			if !safeToRetry {
				return fmt.Errorf("%w: %s 服务端错误: %v", provider.ErrRecoveryRequired, op, callErr)
			}
			return fmt.Errorf("%s 服务端错误: %v", op, callErr)
		default:
			return mapPikPakAPICallError(op, callErr)
		}
	}
}

func (c *Client) postAuthJSON(
	ctx context.Context,
	op, path string,
	query url.Values,
	payload any,
	captcha string,
	out any,
) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("%s: 编码请求失败: %w", op, err)
	}
	for attempt := 0; attempt < 3; attempt++ {
		if err := c.pacer.Wait(ctx); err != nil {
			return err
		}
		endpoint := c.authBaseURL + path
		if len(query) > 0 {
			endpoint += "?" + query.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("%s: 构造请求失败: %w", op, err)
		}
		c.setAPIHeaders(req)
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		if captcha != "" {
			req.Header.Set("X-Captcha-Token", captcha)
		}
		resp, err := c.apiHTTP.Do(req)
		if err != nil {
			err = unwrapURLError(err)
			if attempt < 2 && ctx.Err() == nil {
				if sleepErr := sleepContext(ctx, provider.JitterDuration(time.Duration(attempt+1)*300*time.Millisecond)); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return fmt.Errorf("%s 请求失败: %w", op, err)
		}
		decodeErr := decodeAPIResponse(resp, out)
		if decodeErr == nil {
			c.pacer.OnSuccess()
			return nil
		}
		var callErr *apiCallError
		if errors.As(decodeErr, &callErr) {
			if callErr.Status == http.StatusTooManyRequests || isRateLimitAPIError(callErr.API) {
				retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
				if retryAfter <= 0 {
					retryAfter = 5 * time.Second
				}
				c.pacer.OnRateLimit(retryAfter)
				return &provider.RateLimitError{RetryAfter: retryAfter, Message: fmt.Sprintf("%s HTTP 429", op)}
			}
			if callErr.Status >= 500 && attempt < 2 && ctx.Err() == nil {
				if sleepErr := sleepContext(ctx, provider.JitterDuration(time.Duration(attempt+1)*400*time.Millisecond)); sleepErr != nil {
					return sleepErr
				}
				continue
			}
		}
		return fmt.Errorf("%s: %w", op, decodeErr)
	}
	return fmt.Errorf("%s: 请求失败", op)
}

func (c *Client) setAPIHeaders(req *http.Request) {
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Referer", "https://mypikpak.com/")
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("X-Client-Id", c.profile.clientID)
	req.Header.Set("X-Client-Version", c.profile.clientVersion)
	req.Header.Set("X-Device-Id", c.deviceID)
}

func decodeAPIResponse(resp *http.Response, out any) error {
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponse))
	if err != nil {
		return fmt.Errorf("读取响应失败: %w", err)
	}
	if resp.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(data)) == 0 {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		return &apiCallError{Status: resp.StatusCode, API: &APIError{Code: resp.StatusCode, Reason: resp.Status}}
	}
	var apiErr APIError
	parseErr := json.Unmarshal(data, &apiErr)
	hasAPIError := parseErr == nil && (apiErr.Code != 0 || apiErr.Reason != "" || apiErr.Description != "")
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || hasAPIError {
		if parseErr != nil {
			return &apiCallError{Status: resp.StatusCode, API: &APIError{Code: resp.StatusCode, Reason: resp.Status}}
		}
		if apiErr.Code == 0 {
			apiErr.Code = resp.StatusCode
		}
		if apiErr.Reason == "" {
			apiErr.Reason = resp.Status
		}
		return &apiCallError{Status: resp.StatusCode, API: &apiErr}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("解析 PikPak 响应失败: %w", err)
	}
	return nil
}

func isAuthAPIError(apiErr *APIError) bool {
	if apiErr == nil {
		return false
	}
	switch apiErr.Code {
	case 16, 4121, 4122, 4126:
		return true
	}
	reason := strings.ToLower(apiErr.Reason)
	return strings.Contains(reason, "unauthenticated") ||
		strings.Contains(reason, "invalid_grant") ||
		strings.Contains(reason, "invalid_token") ||
		strings.Contains(reason, "token_expired")
}

func isCaptchaError(err error) bool {
	var callErr *apiCallError
	if !errors.As(err, &callErr) {
		return false
	}
	return isCaptchaAPIError(callErr.API)
}

func isCaptchaAPIError(apiErr *APIError) bool {
	if apiErr == nil {
		return false
	}
	if apiErr.Code == 9 || apiErr.Code == 4002 {
		return true
	}
	reason := strings.ToLower(apiErr.Reason)
	return strings.Contains(reason, "captcha")
}

func isRateLimitAPIError(apiErr *APIError) bool {
	if apiErr == nil {
		return false
	}
	switch apiErr.Code {
	case 10, 429:
		return true
	}
	reason := strings.ToLower(apiErr.Reason + " " + apiErr.Description)
	return strings.Contains(reason, "too many") ||
		strings.Contains(reason, "too frequent") ||
		strings.Contains(reason, "frequent") ||
		strings.Contains(reason, "rate limit") ||
		strings.Contains(reason, "limit exceeded")
}

func isInvalidGrant(err error) bool {
	var callErr *apiCallError
	if errors.As(err, &callErr) && callErr.API != nil {
		if callErr.API.Code == 4126 {
			return true
		}
		text := strings.ToLower(callErr.API.Reason + " " + callErr.API.Description)
		return strings.Contains(text, "invalid_grant")
	}
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "invalid_grant")
}

func mapAuthError(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, provider.ErrRateLimited) {
		return err
	}
	if isAuthFailure(err) {
		return fmt.Errorf("%w: %s: %v", provider.ErrAuthExpired, op, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func isAuthFailure(err error) bool {
	if isInvalidGrant(err) {
		return true
	}
	var callErr *apiCallError
	if !errors.As(err, &callErr) {
		return false
	}
	if isAuthAPIError(callErr.API) || isCaptchaAPIError(callErr.API) {
		return true
	}
	switch callErr.Status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return true
	}
	return false
}

func mapPikPakAPICallError(op string, callErr *apiCallError) error {
	if callErr == nil {
		return errors.New(op + " 失败")
	}
	apiErr := callErr.API
	reason := ""
	if apiErr != nil {
		reason = strings.ToLower(apiErr.Reason + " " + apiErr.Description)
	}
	switch {
	case callErr.Status == http.StatusNotFound ||
		strings.Contains(reason, "not_found") ||
		strings.Contains(reason, "not found") ||
		strings.Contains(reason, "file_not_exist"):
		return fmt.Errorf("%w: %s: %v", provider.ErrNotFound, op, apiErr)
	case apiErr != nil && (apiErr.Code == 4002 || apiErr.Code == 9):
		return fmt.Errorf("%w: %s 需要重新完成验证: %v", provider.ErrAuthExpired, op, apiErr)
	case strings.Contains(reason, "file_move_or_copy_to_cur") ||
		strings.Contains(reason, "not supported") ||
		strings.Contains(reason, "unsupported"):
		return fmt.Errorf("%w: %s: %v", provider.ErrUnsupported, op, apiErr)
	case strings.Contains(reason, "file_duplicated_name") ||
		strings.Contains(reason, "already exists") ||
		callErr.Status == http.StatusConflict:
		return fmt.Errorf("%w: %s: %v", provider.ErrRemoteChanged, op, apiErr)
	case callErr.Status == http.StatusUnauthorized || callErr.Status == http.StatusForbidden || isAuthAPIError(apiErr):
		return fmt.Errorf("%w: %s: %v", provider.ErrAuthExpired, op, apiErr)
	default:
		if apiErr != nil {
			return fmt.Errorf("%s: %v", op, apiErr)
		}
		return fmt.Errorf("%s: %s", op, callErr.Error())
	}
}

func unwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err
	}
	return err
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
