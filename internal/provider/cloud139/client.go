package cloud139

import (
	"bytes"
	"context"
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

// Client implements provider.Backend for China Mobile Cloud Drive (中国移动云盘 / 139 云盘)
// using the new personal cloud API.
type Client struct {
	httpClient   *http.Client
	streamClient *http.Client
	ownsHTTP     bool

	routeBaseURL string
	refreshURL   string
	webOrigin    string
	userAgent    string
	rootFolderID string
	clientType   string // "pc" (500 GB cap) or "web" (50 GB cap)
	removeWay    string // "trash" or "delete"

	uploadPartSize    int64
	uploadConcurrency int
	rateLimitQPS      float64
	pacer             *provider.AdaptivePacer

	authMu            sync.RWMutex
	auth              AuthorizationInfo
	personalHost      string
	userDomainID      string
	lastForced        time.Time
	forcedOK          bool
	forcedErr         string
	onAuthUpdate      func(authorization string, expiresAt time.Time)
	onAuthUpdateError func(authorization string, expiresAt time.Time) error

	refreshMu sync.Mutex
	hostMu    sync.Mutex
	mkdirMu   sync.Mutex
	cache     *dirCache
}

var (
	_ provider.Backend       = (*Client)(nil)
	_ provider.PacerProvider = (*Client)(nil)
)

// NewClient constructs a China Mobile Cloud Drive (new personal cloud) backend.
func NewClient(opts provider.Cloud139Options) (*Client, error) {
	authInfo, err := ParseAuthorization(opts.Authorization)
	if err != nil {
		return nil, err
	}
	if !opts.TokenExpiresAt.IsZero() && authInfo.ExpiresAt.IsZero() {
		authInfo.ExpiresAt = opts.TokenExpiresAt.UTC()
	}

	httpClient := opts.HTTPClient
	ownsHTTP := false
	if httpClient == nil {
		httpClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
		if err != nil {
			return nil, fmt.Errorf("cloud139: configure http client: %w", err)
		}
		ownsHTTP = true
	}

	// Stream client has Timeout=0 so large uploads/downloads are governed strictly by ctx.
	streamClient := cloneStreamingHTTPClient(httpClient)

	qps := opts.RateLimitQPS
	if qps <= 0 {
		qps = DefaultRateLimitQPS
	}
	pacer := opts.Pacer
	if pacer == nil {
		pacer = provider.NewAdaptivePacer(qps, 6)
	}

	conc := opts.UploadConcurrency
	if conc <= 0 {
		conc = DefaultUploadConcurrency
	}
	if conc > MaxUploadConcurrency {
		conc = MaxUploadConcurrency
	}

	partSize := opts.CustomUploadPartSize
	if partSize > 0 {
		if partSize < MinPartSize {
			partSize = MinPartSize
		}
		if partSize > MaxPartSize {
			partSize = MaxPartSize
		}
		// Align down to a 64-byte SHA-256 block boundary for parallel upload compatibility.
		partSize = (partSize / 64) * 64
	}

	rootID := normalizeRootFolderID(opts.RootFolderID)

	return &Client{
		httpClient:        httpClient,
		streamClient:      streamClient,
		ownsHTTP:          ownsHTTP,
		routeBaseURL:      strings.TrimRight(firstNonEmpty(opts.RouteBaseURL, DefaultRouteBaseURL), "/"),
		refreshURL:        firstNonEmpty(opts.RefreshURL, DefaultRefreshURL),
		webOrigin:         strings.TrimRight(firstNonEmpty(opts.WebOrigin, DefaultWebOrigin), "/"),
		userAgent:         firstNonEmpty(opts.UserAgent, DefaultUserAgent),
		rootFolderID:      rootID,
		clientType:        normalizeClientType(opts.ClientType),
		removeWay:         normalizeRemoveWay(opts.RemoveWay),
		uploadPartSize:    partSize,
		uploadConcurrency: conc,
		rateLimitQPS:      qps,
		pacer:             pacer,
		auth:              authInfo,
		personalHost:      strings.TrimRight(strings.TrimSpace(opts.PersonalBaseURL), "/"),
		onAuthUpdate:      opts.OnAuthorizationUpdate,
		onAuthUpdateError: opts.OnAuthorizationUpdateError,
		cache:             newDirCache(rootID, DefaultCacheTTL),
	}, nil
}

func cloneStreamingHTTPClient(base *http.Client) *http.Client {
	if base == nil {
		return &http.Client{Timeout: 0}
	}
	cp := *base
	cp.Timeout = 0
	return &cp
}

// Pacer returns the shared AdaptivePacer for this client.
func (c *Client) Pacer() *provider.AdaptivePacer {
	return c.pacer
}

// Capabilities reports the behavioral properties of the China Mobile Cloud Drive backend.
func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverCloud139)
	if c.rateLimitQPS > 0 {
		caps.DefaultQPS = c.rateLimitQPS
	}
	return caps
}

// Close releases idle HTTP connections if owned by this client.
func (c *Client) Close() error {
	if c.ownsHTTP && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	return nil
}

// DeltaList returns ErrUnsupported because 139 Cloud has no incremental delta cursor API.
func (c *Client) DeltaList(_ context.Context, _ string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

// Authorization returns the current (possibly refreshed) Authorization credential.
func (c *Client) Authorization() string {
	c.authMu.RLock()
	defer c.authMu.RUnlock()
	return c.auth.Authorization
}

// Account returns the logged-in account (phone number / identifier).
func (c *Client) Account() string {
	c.authMu.RLock()
	defer c.authMu.RUnlock()
	return c.auth.Account
}

// Verify validates credentials, refreshes if near expiry, resolves the personal cloud host,
// checks root directory accessibility, and queries storage quota (best-effort).
func (c *Client) Verify(ctx context.Context) (VerifyResult, error) {
	if err := c.EnsureFresh(ctx); err != nil {
		return VerifyResult{}, mapError(err)
	}
	host, err := c.ensurePersonalHost(ctx)
	if err != nil {
		return VerifyResult{}, mapError(err)
	}
	if _, err := c.listDirPage(ctx, c.rootFolderID, "", 1); err != nil {
		return VerifyResult{}, mapError(err)
	}

	c.authMu.RLock()
	info := c.auth
	c.authMu.RUnlock()

	res := VerifyResult{
		Account:       info.Account,
		PersonalHost:  host,
		RootFolderID:  c.rootFolderID,
		Authorization: info.Authorization,
		ExpiresAt:     info.ExpiresAt,
	}

	if quota, qErr := c.Quota(ctx); qErr == nil {
		res.TotalSpace = quota.Total
		res.UsedSpace = quota.Used
		res.FreeSpace = quota.Free
	}
	return res, nil
}

// TestConnection implements provider.Backend.
func (c *Client) TestConnection(ctx context.Context) error {
	_, err := c.Verify(ctx)
	return err
}

// Quota fetches the account's total/used/free storage space in bytes.
func (c *Client) Quota(ctx context.Context) (QuotaInfo, error) {
	if _, err := c.ensurePersonalHost(ctx); err != nil {
		return QuotaInfo{}, mapError(err)
	}
	c.authMu.RLock()
	account := c.auth.Account
	domainID := c.userDomainID
	c.authMu.RUnlock()

	payload := map[string]any{
		"commonAccountInfo": map[string]any{
			"account":     account,
			"accountType": 1,
		},
	}
	if domainID != "" {
		payload["userDomainId"] = domainID
	}

	var data quotaDetailData
	if err := c.userPost(ctx, pathQuotaDetail, payload, &data); err != nil {
		return QuotaInfo{}, mapError(err)
	}

	diskMiB, _ := data.DiskSize.Int64()
	freeMiB, _ := data.FreeDiskSize.Int64()
	total := max(diskMiB*quotaSizeUnit, 0)
	free := max(freeMiB*quotaSizeUnit, 0)
	used := max(total-free, 0)
	return QuotaInfo{
		Total: total,
		Used:  used,
		Free:  free,
	}, nil
}

func (c *Client) waitPacer(ctx context.Context) error {
	if c.pacer == nil {
		return ctx.Err()
	}
	return c.pacer.Wait(ctx)
}

// rateLimitError records a throttling response on the shared pacer exactly once
// and marks the error as already recorded so the engine/scanner does not count
// the same 429 again (which would halve QPS twice and double the cooldown).
func (c *Client) rateLimitError(retryAfter time.Duration, message string) error {
	err := &provider.RateLimitError{RetryAfter: retryAfter, Message: message}
	if c.pacer == nil {
		return err
	}
	return c.pacer.RecordRateLimit(err)
}

func (c *Client) clientInfoHeader() string {
	typeCode := "13" // PC client -> 500 GB single-file upload ceiling
	if c.clientType == ClientTypeWeb {
		typeCode = "9" // Web client -> 50 GB single-file upload ceiling
	}
	return "||" + typeCode + "|7.14.0|chrome|120.0.0.0|||windows 10||zh-CN|||dW5kZWZpbmVk||"
}

func buildMcloudHeaders(origin, referer, ua, version, deviceInfo, clientInfo, ts, nonce, bodyJSON string) http.Header {
	sign := calcSign(bodyJSON, ts, nonce)

	h := http.Header{}
	h.Set("Accept", "application/json, text/plain, */*")
	h.Set("Content-Type", "application/json;charset=UTF-8")
	h.Set("User-Agent", ua)
	h.Set("Origin", origin)
	h.Set("Referer", referer)
	h.Set("Caller", "web")
	h.Set("CMS-DEVICE", "default")
	h.Set("Inner-Hcy-Router-Https", "1")
	h.Set("mcloud-channel", "1000101")
	h.Set("mcloud-client", "10701")
	h.Set("mcloud-route", "001")
	h.Set("mcloud-version", version)
	h.Set("mcloud-sign", ts+","+nonce+","+sign)
	h.Set("x-DeviceInfo", deviceInfo)
	h.Set("x-huawei-channelSrc", "10000034")
	h.Set("x-inner-ntwk", "2")
	h.Set("x-m4c-caller", "PC")
	h.Set("x-m4c-src", "10002")
	h.Set("x-SvcType", "1")
	h.Set("x-yun-api-version", "v1")
	h.Set("x-yun-app-channel", "10000034")
	h.Set("x-yun-channel-source", "10000034")
	h.Set("x-yun-client-info", clientInfo)
	h.Set("x-yun-module-type", "100")
	h.Set("x-yun-svc-type", "1")
	return h
}

func (c *Client) signedHeaders(auth, bodyJSON string, personal bool) http.Header {
	referer := c.webOrigin + "/w/"
	if personal {
		referer = c.webOrigin + "/"
	}
	ts := time.Now().In(chinaLocation).Format("2006-01-02 15:04:05")
	nonce := randomAlphaNum(16)
	h := buildMcloudHeaders(
		c.webOrigin,
		referer,
		c.userAgent,
		"7.14.0",
		"||9|7.14.0|chrome|120.0.0.0|||windows 10||zh-CN|||",
		c.clientInfoHeader(),
		ts,
		nonce,
		bodyJSON,
	)
	h.Set("Authorization", "Basic "+auth)
	return h
}

func (c *Client) ensurePersonalHost(ctx context.Context) (string, error) {
	c.authMu.RLock()
	host := c.personalHost
	c.authMu.RUnlock()
	if host != "" {
		return host, nil
	}

	c.hostMu.Lock()
	defer c.hostMu.Unlock()

	c.authMu.RLock()
	host = c.personalHost
	account := c.auth.Account
	c.authMu.RUnlock()
	if host != "" {
		return host, nil
	}

	body := map[string]any{
		"userInfo": map[string]any{
			"userType":    1,
			"accountType": 1,
			"accountName": account,
		},
		"modAddrType": 1,
	}

	var route routePolicyData
	if err := c.signedPostWithRecovery(ctx, c.routeBaseURL+pathRoutePolicy, body, &route, false); err != nil {
		return "", err
	}

	var resolvedHost string
	domainID := strings.TrimSpace(route.UserDomainID)
	for _, item := range route.RoutePolicyList {
		if strings.TrimSpace(item.UserDomainID) != "" && domainID == "" {
			domainID = strings.TrimSpace(item.UserDomainID)
		}
		if strings.EqualFold(strings.TrimSpace(item.ModName), "personal") {
			candidate := strings.TrimRight(firstNonEmpty(item.HTTPSURL, item.HTTPURL), "/")
			if candidate != "" {
				resolvedHost = candidate
			}
		}
	}
	if resolvedHost == "" {
		return "", errors.New("cloud139: 路由策略未返回个人云主机地址")
	}

	c.authMu.Lock()
	c.personalHost = resolvedHost
	if domainID != "" {
		c.userDomainID = domainID
	}
	c.authMu.Unlock()
	return resolvedHost, nil
}

func (c *Client) dropPersonalHost() {
	c.authMu.Lock()
	c.personalHost = ""
	c.authMu.Unlock()
}

// personalPost sends a signed POST to the account's resolved personal-cloud host.
// On auth failure it attempts on-demand token refresh, and if that still fails,
// re-resolves the regional host once before giving up.
func (c *Client) personalPost(ctx context.Context, endpoint string, body, out any) error {
	if err := c.EnsureFresh(ctx); err != nil {
		return err
	}
	host, err := c.ensurePersonalHost(ctx)
	if err != nil {
		return err
	}
	err = c.signedPostWithRecovery(ctx, host+endpoint, body, out, true)
	if err == nil || !isAuthFailure(err) || ctx.Err() != nil {
		return err
	}

	// Re-resolve regional host once in case account routing migrated.
	c.dropPersonalHost()
	newHost, hostErr := c.ensurePersonalHost(ctx)
	if hostErr != nil || newHost == "" || newHost == host {
		return err
	}
	return c.signedPostWithRecovery(ctx, newHost+endpoint, body, out, true)
}

// userPost sends a signed POST to the user routing/quota service host.
func (c *Client) userPost(ctx context.Context, endpoint string, body, out any) error {
	if err := c.EnsureFresh(ctx); err != nil {
		return err
	}
	return c.signedPostWithRecovery(ctx, c.routeBaseURL+endpoint, body, out, false)
}

func (c *Client) signedPostWithRecovery(ctx context.Context, rawURL string, body, out any, personal bool) error {
	auth := c.Authorization()
	err := c.signedPostOnce(ctx, rawURL, auth, body, out, personal)
	if err == nil || !isAuthFailure(err) || ctx.Err() != nil {
		return err
	}
	if refreshErr := c.forceRefreshOnce(ctx, auth); refreshErr != nil {
		return refreshErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return c.signedPostOnce(ctx, rawURL, c.Authorization(), body, out, personal)
}

func isNonIdempotentPost(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return strings.HasSuffix(u.Path, pathCreate) || strings.HasSuffix(u.Path, pathMove)
}

func (c *Client) signedPostOnce(ctx context.Context, rawURL, auth string, body, out any, personal bool) error {
	maxTransientRetries := 3
	if isNonIdempotentPost(rawURL) {
		maxTransientRetries = 1
	}

	rawBody, err := json.Marshal(body)
	if err != nil {
		return err
	}

	var lastErr error
	for attempt := 0; attempt < maxTransientRetries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * 500 * time.Millisecond
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}

		if err := c.waitPacer(ctx); err != nil {
			return err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(rawBody))
		if err != nil {
			return err
		}
		req.Header = c.signedHeaders(auth, string(rawBody), personal)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
			continue
		}

		respData, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			return c.rateLimitError(retryAfter, fmt.Sprintf("cloud139 HTTP 429: %s", c.scrubSecrets(truncateSnippet(respData, 200))))
		}

		if resp.StatusCode >= 500 {
			lastErr = &APIError{
				HTTPStatus: resp.StatusCode,
				Message:    c.scrubSecrets(truncateSnippet(respData, 200)),
			}
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			var env apiEnvelope
			_ = json.Unmarshal(respData, &env)
			msg := strings.TrimSpace(env.Message)
			if msg == "" {
				msg = truncateSnippet(respData, 200)
			}
			return &APIError{
				HTTPStatus: resp.StatusCode,
				Code:       env.Code.String(),
				Message:    c.scrubSecrets(msg),
			}
		}

		trimmed := bytes.TrimSpace(respData)
		if len(trimmed) > 0 && trimmed[0] == '<' {
			return &APIError{
				HTTPStatus: resp.StatusCode,
				Message:    "unexpected non-JSON response from cloud139 gateway",
			}
		}

		var env apiEnvelope
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return fmt.Errorf("cloud139: decode api response: %w", err)
		}

		if env.Success != nil && !*env.Success {
			apiErr := &APIError{
				Code:    env.Code.String(),
				Message: c.scrubSecrets(strings.TrimSpace(env.Message)),
			}
			if apiErr.isRateLimit() {
				return c.rateLimitError(0, apiErr.Error())
			}
			return apiErr
		}

		if c.pacer != nil {
			c.pacer.OnSuccess()
		}

		if out != nil && len(env.Data) > 0 && !bytes.Equal(bytes.TrimSpace(env.Data), []byte("null")) {
			if err := json.Unmarshal(env.Data, out); err != nil {
				return fmt.Errorf("cloud139: decode api data: %w", err)
			}
		}
		return nil
	}

	return lastErr
}

func (c *Client) scrubSecrets(s string) string {
	if s == "" {
		return ""
	}
	c.authMu.RLock()
	auth := c.auth.Authorization
	tok := c.auth.Token
	c.authMu.RUnlock()
	if auth != "" {
		s = strings.ReplaceAll(s, auth, "[redacted]")
	}
	if tok != "" {
		s = strings.ReplaceAll(s, tok, "[redacted]")
	}
	return s
}

func isAuthFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, provider.ErrAuthExpired) {
		return true
	}
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.isAuthError()
}

func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, provider.ErrAuthExpired) ||
		errors.Is(err, provider.ErrNotFound) ||
		errors.Is(err, provider.ErrRateLimited) ||
		errors.Is(err, provider.ErrRemoteChanged) ||
		errors.Is(err, provider.ErrUnsupported) {
		return err
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.isAuthError():
			return fmt.Errorf("%w: %s", provider.ErrAuthExpired, apiErr.Error())
		case apiErr.isNotFound():
			return fmt.Errorf("%w: %s", provider.ErrNotFound, apiErr.Error())
		case apiErr.isRateLimit():
			return &provider.RateLimitError{Message: apiErr.Error()}
		}
	}
	return err
}

func truncateSnippet(data []byte, limit int) string {
	s := strings.TrimSpace(string(data))
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "..."
}
