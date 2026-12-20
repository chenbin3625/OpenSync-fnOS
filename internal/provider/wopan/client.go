package wopan

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	DefaultAPIBaseURL = "https://panservice.mail.wo.cn"
	defaultUploadURL  = "https://tjupload.pan.wo.cn"
	defaultUserAgent  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/114.0.0.0 Safari/537.36 Edg/114.0.1823.37"
	webOrigin         = "https://pan.wo.cn"
	clientID          = "1001000021"
	clientSecret      = "XFmi9GS2hzk98jGX" // WoPan web protocol constant, not an account secret.
	protocolIV        = "wNSOYIB1k1DjY5lA"
	pageSize          = 100
	defaultCacheTTL   = 10 * time.Second
	maxCachedDirs     = 256
	uploadFallbackTTL = 5 * time.Minute
	maxErrorBodyBytes = 64 << 10
)

type cachedDir struct {
	entries  []item
	expireAt time.Time
}

type Client struct {
	apiClient    *http.Client
	uploadClient *http.Client
	download     *http.Client
	ownsHTTP     bool
	apiBaseURL   string
	uploadURL    string
	userAgent    string
	rootID       string
	familyID     string
	spaceType    string
	qps          float64
	pacer        *provider.AdaptivePacer
	session      *provider.WopanSession

	metadataMu          sync.Mutex
	defaultFamilyID     string
	fileTypes           map[string]fileType
	uploadFallbackUntil time.Time

	cacheMu      sync.Mutex
	cacheGen     uint64
	cacheTTL     time.Duration
	cacheMaxDirs int
	now          func() time.Time
	dirCache     map[string]cachedDir
}

var (
	_ provider.Backend       = (*Client)(nil)
	_ provider.PacerProvider = (*Client)(nil)
)

// ValidateConfig checks the merged credentials and any newly entered Access Token.
// Older connections can still renew an unusable cached Access Token.
func ValidateConfig(config map[string]string, newAccessToken string) error {
	if token := provider.NormalizeWopanToken(newAccessToken); token != "" && len(token) < provider.WopanMinAccessTokenLength {
		return fmt.Errorf("沃盘 Access Token 至少需要 %d 字节", provider.WopanMinAccessTokenLength)
	}
	if err := validateCredentials(provider.NormalizeWopanToken(config["access_token"]), provider.NormalizeWopanToken(config["refresh_token"])); err != nil {
		return err
	}
	return validateSpaceIDs(config["root_folder_id"], config["family_id"])
}

func validateSpaceIDs(root, family string) error {
	if root = strings.TrimSpace(root); root != "" && !validIdentifier(root) {
		return fmt.Errorf("沃盘根目录 ID %q 无效", root)
	}
	if family = strings.TrimSpace(family); family != "" && !validIdentifier(family) {
		return fmt.Errorf("沃盘家庭空间 ID %q 无效", family)
	}
	return nil
}

// NormalizeConfig stores usable credentials and the canonical space selector.
func NormalizeConfig(config map[string]string) {
	if config == nil {
		return
	}
	for _, key := range []string{"access_token", "refresh_token", "token_expires_at"} {
		if value := provider.NormalizeWopanToken(config[key]); value != "" {
			config[key] = value
		} else {
			delete(config, key)
		}
	}
	root := strings.TrimSpace(config["root_folder_id"])
	if root == "" {
		root = "0"
	}
	config["root_folder_id"] = root
	if family := strings.TrimSpace(config["family_id"]); family != "" {
		config["family_id"] = family
	} else {
		delete(config, "family_id")
	}
}

func validIdentifier(value string) bool {
	return provider.ValidRelativePath(value) && !strings.Contains(value, "/") && !strings.ContainsFunc(value, unicode.IsControl)
}

func validateCredentials(accessToken, refreshToken string) error {
	if len(accessToken) < provider.WopanMinAccessTokenLength && refreshToken == "" {
		return fmt.Errorf("%w: 请填写沃盘 Refresh Token 或至少 %d 字节的 Access Token", provider.ErrAuthExpired, provider.WopanMinAccessTokenLength)
	}
	return nil
}

func NewClient(opts provider.WopanOptions) (*Client, error) {
	accessToken := provider.NormalizeWopanToken(opts.AccessToken)
	refreshToken := provider.NormalizeWopanToken(opts.RefreshToken)
	if err := validateCredentials(accessToken, refreshToken); err != nil {
		return nil, err
	}
	if err := validateSpaceIDs(opts.RootFolderID, opts.FamilyID); err != nil {
		return nil, err
	}
	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = DefaultAPIBaseURL
	}
	if _, err := transferURL(apiBase); err != nil {
		return nil, fmt.Errorf("沃盘 API 地址无效: %w", err)
	}
	uploadBase := strings.TrimRight(strings.TrimSpace(opts.UploadBaseURL), "/")
	if uploadBase != "" {
		if _, err := transferURL(uploadBase); err != nil {
			return nil, fmt.Errorf("沃盘上传地址无效: %w", err)
		}
	}
	userAgent := strings.TrimSpace(opts.UserAgent)
	if userAgent == "" {
		userAgent = defaultUserAgent
	}
	root := strings.TrimSpace(opts.RootFolderID)
	if root == "" {
		root = "0"
	}
	family := strings.TrimSpace(opts.FamilyID)
	space := "0"
	if family != "" {
		space = "1"
	}
	client := opts.HTTPClient
	ownsHTTP := client == nil
	if ownsHTTP {
		var err error
		client, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 0)
		if err != nil {
			return nil, err
		}
	}
	apiClient, uploadClient, download := *client, *client, *client
	if apiClient.Timeout == 0 {
		apiClient.Timeout = 45 * time.Second
	}
	uploadClient.Timeout = 0
	download.Timeout = 0
	// Dispatcher and upload requests carry credentials in headers or the body.
	apiClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	uploadClient.CheckRedirect = apiClient.CheckRedirect
	download.Jar = nil
	qps := opts.RateLimitQPS
	if qps <= 0 {
		qps = provider.DefaultCapabilities(provider.DriverWopan).DefaultQPS
	}
	pacer := opts.Pacer
	if pacer == nil {
		pacer = provider.NewAdaptivePacer(qps, 4)
	} else {
		qps = pacer.BaseQPS()
	}
	session := opts.Session
	if session == nil {
		session = provider.NewWopanSession(provider.OAuthToken{
			AccessToken: accessToken, RefreshToken: refreshToken, Expiry: opts.TokenExpiresAt,
		}, nil)
	}
	return &Client{
		apiClient: &apiClient, uploadClient: &uploadClient, download: &download, ownsHTTP: ownsHTTP,
		apiBaseURL: apiBase, uploadURL: uploadBase, userAgent: userAgent,
		rootID: root, familyID: family, spaceType: space, qps: qps, pacer: pacer, session: session,
		cacheTTL: defaultCacheTTL, cacheMaxDirs: maxCachedDirs, dirCache: make(map[string]cachedDir),
	}, nil
}

func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverWopan)
	caps.DefaultQPS = c.qps
	return caps
}

func (c *Client) Pacer() *provider.AdaptivePacer { return c.pacer }

func (c *Client) Close() error {
	if c.ownsHTTP {
		c.apiClient.CloseIdleConnections()
	}
	return nil
}

func (c *Client) DeltaList(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

func (c *Client) TestConnection(ctx context.Context) error {
	_, err := c.listPage(ctx, c.rootID, 0)
	return err
}

type dispatcherHeader struct {
	Key     string `json:"key"`
	ResTime int64  `json:"resTime"`
	ReqSeq  int    `json:"reqSeq"`
	Channel string `json:"channel"`
	Sign    string `json:"sign"`
	Version string `json:"version"`
}

type dispatcherResponse struct {
	Status string `json:"STATUS"`
	Rsp    struct {
		Code string          `json:"RSP_CODE"`
		Data json.RawMessage `json:"DATA"`
	} `json:"RSP"`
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

func (c *Client) currentCacheGen() uint64 {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	return c.cacheGen
}

func (c *Client) invalidateDirCache(ids ...string) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.cacheGen++
	for _, id := range ids {
		if id != "" {
			delete(c.dirCache, id)
		}
	}
}

func (c *Client) cachedDirItems(id string, fresh bool) ([]item, bool) {
	if fresh || id == "" {
		return nil, false
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	cached, ok := c.dirCache[id]
	if !ok {
		return nil, false
	}
	if !c.cacheNow().Before(cached.expireAt) {
		delete(c.dirCache, id)
		return nil, false
	}
	return slices.Clone(cached.entries), true
}

func (c *Client) cacheDirItemsIfUnchanged(gen uint64, id string, entries []item) {
	if id == "" {
		return
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.cacheGen != gen {
		return
	}
	if c.dirCache == nil {
		c.dirCache = make(map[string]cachedDir)
	}
	now := c.cacheNow()
	maxDirs := c.cacheMaxDirs
	if maxDirs <= 0 {
		maxDirs = maxCachedDirs
	}
	if _, exists := c.dirCache[id]; !exists && len(c.dirCache) >= maxDirs {
		var oldestID string
		var oldestExp time.Time
		hasOldest := false
		for k, v := range c.dirCache {
			if !now.Before(v.expireAt) {
				delete(c.dirCache, k)
				continue
			}
			if !hasOldest || v.expireAt.Before(oldestExp) {
				oldestID = k
				oldestExp = v.expireAt
				hasOldest = true
			}
		}
		if len(c.dirCache) >= maxDirs && hasOldest {
			delete(c.dirCache, oldestID)
		}
	}
	c.dirCache[id] = cachedDir{
		entries:  slices.Clone(entries),
		expireAt: now.Add(c.effectiveCacheTTL()),
	}
}

func encryptParam(param map[string]any, key string) (string, error) {
	plain, err := json.Marshal(param)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return "", err
	}
	padding := aes.BlockSize - len(plain)%aes.BlockSize
	padByte := byte(padding)
	for range padding {
		plain = append(plain, padByte)
	}
	cipher.NewCBCEncrypter(block, []byte(protocolIV)).CryptBlocks(plain, plain)
	return base64.StdEncoding.EncodeToString(plain), nil
}

func decodeData(data json.RawMessage, key string, out any) error {
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return errors.New("响应缺少 DATA")
	}
	if data[0] == '"' {
		var encoded string
		if err := json.Unmarshal(data, &encoded); err != nil {
			return err
		}
		plain, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(plain) == 0 || len(plain)%aes.BlockSize != 0 {
			return errors.New("响应密文格式无效")
		}
		block, err := aes.NewCipher([]byte(key))
		if err != nil {
			return err
		}
		cipher.NewCBCDecrypter(block, []byte(protocolIV)).CryptBlocks(plain, plain)
		padding := int(plain[len(plain)-1])
		if padding < 1 || padding > aes.BlockSize || padding > len(plain) {
			return errors.New("响应密文填充无效")
		}
		padByte := byte(padding)
		for _, b := range plain[len(plain)-padding:] {
			if b != padByte {
				return errors.New("响应密文填充无效")
			}
		}
		data = plain[:len(plain)-padding]
	}
	return json.Unmarshal(data, out)
}

func (c *Client) refresh(ctx context.Context, refreshToken string) (provider.OAuthToken, error) {
	var token provider.OAuthToken
	param := map[string]any{"refreshToken": refreshToken, "clientSecret": clientSecret}
	if err := c.dispatch(ctx, "api-user", "AppRefreshToken", "", param, &token); err != nil {
		return provider.OAuthToken{}, err
	}
	token.AccessToken = provider.NormalizeWopanToken(token.AccessToken)
	token.RefreshToken = provider.NormalizeWopanToken(token.RefreshToken)
	if token.ExpiresIn > 0 {
		token.Expiry = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second)
	}
	return token, nil
}

func (c *Client) home(ctx context.Context, op string, params map[string]any, out any, safeToRetry bool) error {
	return c.retry(ctx, safeToRetry, func() error {
		token, err := c.session.AccessToken(ctx, "", c.refresh)
		if err != nil {
			return err
		}
		err = c.dispatch(ctx, "wohome", op, token, params, out)
		if !errors.Is(err, provider.ErrAuthExpired) {
			return err
		}
		token, err = c.session.AccessToken(ctx, token, c.refresh)
		if err != nil {
			return err
		}
		return c.dispatch(ctx, "wohome", op, token, params, out)
	})
}

func (c *Client) dispatch(ctx context.Context, channel, op, token string, params map[string]any, out any) error {
	key := clientSecret
	if channel == "wohome" {
		key = token[:provider.WopanMinAccessTokenLength]
	}
	param, err := encryptParam(params, key)
	if err != nil {
		return fmt.Errorf("沃盘 %s: %w", op, err)
	}
	body := map[string]any{"param": param, "secret": true}
	if channel == "api-user" {
		body["clientId"] = clientID
	}
	if op == "ClassifyRule" || op == "GetZoneInfo" {
		delete(body, "secret")
		body["key"] = true
	}
	header := dispatcherHeader{Key: op, ResTime: time.Now().UnixMilli(), ReqSeq: 100000 + rand.IntN(8999), Channel: channel}
	header.Sign = fmt.Sprintf("%x", md5.Sum(fmt.Appendf(nil, "%s%d%d%s%s", header.Key, header.ResTime, header.ReqSeq, header.Channel, header.Version)))
	payload, err := json.Marshal(struct {
		Header dispatcherHeader `json:"header"`
		Body   map[string]any   `json:"body"`
	}{Header: header, Body: body})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBaseURL+"/"+channel+"/dispatcher", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	c.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Accesstoken", token)
	}
	var res dispatcherResponse
	retryHeader, err := c.doJSON(req, c.apiClient, op, &res)
	if err != nil {
		if op == "AppRefreshToken" && statusCode(err) == http.StatusBadRequest {
			return fmt.Errorf("%w: 沃盘拒绝了 Refresh Token", provider.ErrAuthExpired)
		}
		return err
	}
	if res.Status == "429" || res.Rsp.Code == "429" {
		return c.rateLimited(op, retryHeader)
	}
	if res.Status != "200" {
		if status, err := strconv.Atoi(res.Status); err == nil && status >= 400 && status < 600 {
			return responseError(op, status)
		}
		return fmt.Errorf("沃盘 %s 返回异常状态 %q", op, res.Status)
	}
	if res.Rsp.Code != "0000" {
		switch res.Rsp.Code {
		case "9999", "401", "invalid_grant", "invalid_token":
			return fmt.Errorf("%w: 沃盘 %s (代码 %s)", provider.ErrAuthExpired, op, res.Rsp.Code)
		case "404":
			return fmt.Errorf("%w: 沃盘 %s", provider.ErrNotFound, op)
		default:
			return fmt.Errorf("沃盘 %s 失败 (代码 %q)", op, res.Rsp.Code)
		}
	}
	if out != nil {
		if err := decodeData(res.Rsp.Data, key, out); err != nil {
			return fmt.Errorf("解析沃盘 %s 响应: %w", op, err)
		}
	}
	c.pacer.OnSuccess()
	return nil
}

func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Origin", webOrigin)
	req.Header.Set("Referer", webOrigin+"/")
}

func (c *Client) doJSON(req *http.Request, client *http.Client, op string, out any) (string, error) {
	resp, err := c.do(req, client, op)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return "", responseError(op, resp.StatusCode)
	}
	const maxJSON = 8 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON+1))
	if err != nil {
		return "", &requestFailure{message: fmt.Sprintf("读取沃盘 %s 响应: %v", op, err), transient: true}
	}
	if len(data) > maxJSON {
		return "", fmt.Errorf("沃盘 %s 响应过大", op)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return "", fmt.Errorf("解析沃盘 %s 响应: %w", op, err)
	}
	return resp.Header.Get("Retry-After"), nil
}

func (c *Client) do(req *http.Request, client *http.Client, op string) (*http.Response, error) {
	if err := c.pacer.Wait(req.Context()); err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		// A url.Error includes the signed download URL.
		return nil, &requestFailure{message: "沃盘 " + op + " 网络请求失败", transient: true}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		resp.Body.Close()
		return nil, c.rateLimited(op, resp.Header.Get("Retry-After"))
	}
	return resp, nil
}

type requestFailure struct {
	message   string
	status    int
	transient bool
}

func (e *requestFailure) Error() string { return e.message }

func statusCode(err error) int {
	var failure *requestFailure
	if errors.As(err, &failure) {
		return failure.status
	}
	return 0
}

func responseError(op string, status int) error {
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: 沃盘 %s 返回 HTTP 401", provider.ErrAuthExpired, op)
	case http.StatusNotFound:
		return fmt.Errorf("%w: 沃盘 %s 返回 HTTP 404", provider.ErrNotFound, op)
	case http.StatusForbidden:
		return &requestFailure{status: status, message: "沃盘 " + op + " 返回 HTTP 403，请检查 User-Agent、代理和访问权限"}
	default:
		return &requestFailure{
			status: status, transient: status == http.StatusRequestTimeout || status >= 500,
			message: fmt.Sprintf("沃盘 %s 返回 HTTP %d", op, status),
		}
	}
}

func (c *Client) rateLimited(op, retryHeader string) error {
	return c.pacer.RecordRateLimit(&provider.RateLimitError{
		RetryAfter: provider.ParseRetryAfter(retryHeader, time.Now()),
		Message:    "沃盘 " + op,
	})
}

func (c *Client) retry(ctx context.Context, safeToRetry bool, fn func() error) error {
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil || !safeToRetry || attempt == 2 {
			return err
		}
		var retryable *requestFailure
		delay := time.Duration(1<<attempt) * 200 * time.Millisecond
		switch {
		case errors.Is(err, provider.ErrRateLimited):
			if max(provider.RateLimitRetryAfter(err), c.pacer.CooldownRemaining()) > provider.MaxInlineRetryAfter {
				return err
			}
			continue // The next HTTP request waits through the shared cooldown.
		case errors.As(err, &retryable) && retryable.transient:
		default:
			return err
		}
		timer := time.NewTimer(provider.JitterDuration(delay))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func transferURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("需要有效的 HTTP(S) 地址")
	}
	return u, nil
}
