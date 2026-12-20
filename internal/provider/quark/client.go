package quark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Client implements a Quark / UC Pan HTTP client and provider.Backend.
type Client struct {
	profile          ProviderProfile
	baseURL          string
	accountURL       string
	qrAuthURL        string
	rootFID          string
	userAgent        string
	httpClient       *http.Client
	streamClient     *http.Client
	cookies          *CookieStore
	limiter          *RateLimiter
	pacer            *provider.AdaptivePacer
	backoff          BackoffConfig
	pageSize         int
	partSizeOverride int64
	streamRapidLimit int64

	fidCache         *PathFIDCache
	dirCache         *dirListCache
	mkdirMu          sync.Mutex
	taskPollInterval time.Duration
	taskMaxPolls     int

	keepaliveMu       sync.Mutex
	lastKeepalive     time.Time
	keepaliveInterval time.Duration

	dlCacheMu             sync.Mutex
	dlCache               map[string]cachedDownloadLink
	dlInFlight            map[string]*dlFlight
	dlTTL                 time.Duration
	downloadSegmentBytes  int64
	pathLookupUnavailable atomic.Bool
}

type cachedDownloadLink struct {
	link     DownloadLink
	expireAt time.Time
}

type dlFlight struct {
	done chan struct{}
	link *DownloadLink
	err  error
}

// Compile-time checks that *Client implements provider.Backend and provider.PacerProvider.
var (
	_ provider.Backend       = (*Client)(nil)
	_ provider.PacerProvider = (*Client)(nil)
)

// NewClient constructs a Quark/UC Pan client with rate limiting, cookie rotation tracking,
// directory TTL + singleflight caching, download URL caching, and path LRU cache.
func NewClient(cfg Config) (*Client, error) {
	profile := ProfileFor(cfg.Provider)
	if profile.Name == ProviderUC {
		if err := ValidateUCConfig(cfg.Cookie, cfg.RootFolderID, cfg.BaseURL); err != nil {
			return nil, err
		}
	}

	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = profile.BaseURL
	}
	accountURL := strings.TrimRight(strings.TrimSpace(cfg.AccountURL), "/")
	if accountURL == "" {
		if cfg.BaseURL != "" && isLocalOrIPURL(baseURL) {
			accountURL = baseURL
		} else {
			accountURL = profile.AccountURL
		}
	}
	qrAuthURL := strings.TrimRight(strings.TrimSpace(cfg.QRAuthURL), "/")
	if qrAuthURL == "" {
		if cfg.BaseURL != "" && isLocalOrIPURL(baseURL) {
			qrAuthURL = baseURL
		} else {
			qrAuthURL = profile.QRAuthURL
		}
	}
	ua := strings.TrimSpace(cfg.UserAgent)
	if ua == "" {
		ua = profile.DefaultUA
	}
	rootFID := strings.TrimSpace(cfg.RootFolderID)
	if rootFID == "" {
		rootFID = RootFID
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		var err error
		httpClient, err = provider.NewHTTPClient("", false, 60*time.Second)
		if err != nil {
			return nil, err
		}
	}
	streamClient := *httpClient
	streamClient.Timeout = 0
	backoff := DefaultBackoffConfig()
	if cfg.Backoff != nil {
		backoff = *cfg.Backoff
	}
	pageSize := cfg.PageSize
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	pollInterval := cfg.TaskPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultTaskPollInterval
	}
	maxPolls := cfg.TaskMaxPolls
	if maxPolls <= 0 {
		maxPolls = defaultTaskMaxPolls
	}
	cacheTTL := cfg.CacheTTL
	if cacheTTL <= 0 {
		cacheTTL = DefaultCacheTTL
	}
	dlTTL := cfg.DownloadURLTTL
	if dlTTL <= 0 {
		dlTTL = DefaultDownloadURLTTL
	}

	client := &Client{
		profile:           profile,
		baseURL:           baseURL,
		accountURL:        accountURL,
		qrAuthURL:         qrAuthURL,
		rootFID:           rootFID,
		userAgent:         ua,
		httpClient:        httpClient,
		streamClient:      &streamClient,
		cookies:           NewCookieStore(cfg.Cookie, cfg.OnCookieUpdate),
		limiter:           NewRateLimiter(cfg.RateLimitQPS, cfg.RateLimitBurst),
		pacer:             cfg.Pacer,
		backoff:           backoff,
		pageSize:          pageSize,
		partSizeOverride:  cfg.PartSize,
		streamRapidLimit:  defaultStreamInMemoryRapidLimit,
		fidCache:          newPathFIDCacheWithRoot(cfg.CacheCapacity, rootFID),
		dirCache:          newDirListCache(cacheTTL),
		taskPollInterval:  pollInterval,
		taskMaxPolls:      maxPolls,
		lastKeepalive:     time.Now(),
		keepaliveInterval: KeepaliveInterval,
		dlCache:           make(map[string]cachedDownloadLink),
		dlInFlight:        make(map[string]*dlFlight),
		dlTTL:             dlTTL,
	}
	client.downloadSegmentBytes = defaultDownloadSegmentBytes
	return client, nil
}

func isLocalOrIPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || net.ParseIP(host) != nil
}

// Cookies returns the client's CookieStore.
func (c *Client) Cookies() *CookieStore {
	return c.cookies
}

// Pacer returns the shared account-level AdaptivePacer if configured.
func (c *Client) Pacer() *provider.AdaptivePacer {
	return c.pacer
}

func (c *Client) waitRateLimit(ctx context.Context) error {
	if c.pacer != nil {
		return c.pacer.Wait(ctx)
	}
	return c.limiter.Wait(ctx)
}

// Capabilities returns Quark or UC Pan's provider capabilities.
func (c *Client) Capabilities() provider.Capabilities {
	driver := provider.DriverQuark
	if c.profile.Name == ProviderUC {
		driver = provider.DriverUC
	}
	caps := provider.DefaultCapabilities(driver)
	if c.pacer != nil {
		caps.DefaultQPS = c.pacer.BaseQPS()
	} else {
		caps.DefaultQPS = c.limiter.QPS()
	}
	return caps
}

// Close releases idle HTTP transport connections.
func (c *Client) Close() error {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	return nil
}

// TestConnection verifies cookie validity and the configured root folder.
func (c *Client) TestConnection(ctx context.Context) error {
	if _, err := c.VerifyAccount(ctx); err != nil {
		return err
	}
	if c.profile.Name == ProviderUC {
		// VerifyAccount already lists the configured root; UC has no path lookup
		// API that verifyRootFolder could use for a non-root FID.
		return nil
	}
	if err := c.verifyRootFolder(ctx); err != nil {
		return err
	}
	return nil
}

func (c *Client) verifyRootFolder(ctx context.Context) error {
	if c.rootFID == RootFID {
		if err := c.probeDir(ctx, c.rootFID); err != nil {
			return fmt.Errorf("verify quark root folder %q: %w", c.rootFID, err)
		}
		return nil
	}
	item, err := c.lookupFileFID(ctx, c.rootFID)
	if err != nil {
		return fmt.Errorf("verify quark root folder %q: %w", c.rootFID, err)
	}
	if !item.IsDir() {
		return fmt.Errorf("configured quark root folder %q is a file", c.rootFID)
	}
	return nil
}

func (c *Client) probeDir(ctx context.Context, dirFID string) error {
	dirFID = strings.TrimSpace(dirFID)
	if dirFID == "" {
		dirFID = c.rootFID
	}
	q := url.Values{}
	q.Set("pdir_fid", dirFID)
	q.Set("_page", "1")
	q.Set("_size", "1")
	q.Set("_fetch_total", "1")
	q.Set("_fetch_sub_dirs", "0")
	q.Set("_sort", "file_type:asc,updated_at:desc")

	env, err := c.doJSON(ctx, http.MethodGet, "/1/clouddrive/file/sort", q, nil)
	if err != nil {
		return err
	}
	var data struct {
		List json.RawMessage `json:"list"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil || len(data.List) == 0 {
		return fmt.Errorf("quark directory %s missing a valid file list", dirFID)
	}
	var items []FileItem
	if err := json.Unmarshal(data.List, &items); err != nil {
		return fmt.Errorf("decode quark file list: %w", err)
	}
	return nil
}

// DeltaList is unsupported by Quark/UC Pan; callers should use paginated List.
func (c *Client) DeltaList(ctx context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

// MaybeKeepalive sends a lightweight /1/clouddrive/member request when the
// keepalive interval (default KeepaliveInterval = 45m) has elapsed so __puus
// Set-Cookie rotation stays fresh during multi-hour uploads.
func (c *Client) MaybeKeepalive(ctx context.Context) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	c.keepaliveMu.Lock()
	interval := c.keepaliveInterval
	if interval <= 0 {
		interval = KeepaliveInterval
	}
	if !c.lastKeepalive.IsZero() && time.Since(c.lastKeepalive) < interval {
		c.keepaliveMu.Unlock()
		return
	}
	c.lastKeepalive = time.Now()
	c.keepaliveMu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	kaCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, _ = c.fetchMember(kaCtx)
}

func (c *Client) applyHeaders(req *http.Request) {
	req.Header.Set("Referer", c.profile.Referer)
	req.Header.Set("Origin", c.profile.Origin)
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	if cookie := c.cookies.Header(); cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
}

func (c *Client) validateDownloadURL(raw string) (*url.URL, bool, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil {
		return nil, false, errors.New("invalid quark download URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, false, errors.New("quark download URL must use HTTP or HTTPS")
	}
	base, baseErr := url.Parse(c.baseURL)
	sameOrigin := baseErr == nil && strings.EqualFold(base.Scheme, u.Scheme) && strings.EqualFold(base.Host, u.Host)
	if !sameOrigin && scheme != "https" {
		return nil, false, errors.New("cross-origin quark download URL must use HTTPS")
	}
	return u, sameOrigin, nil
}

// downloadHostMayReceiveCookies reports whether the download host belongs to
// the provider's first-party domain. Quark's CDN requires the browser session
// cookie (notably __puus) even though those hosts differ from the API origin.
func (c *Client) downloadHostMayReceiveCookies(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false
	}
	switch c.profile.Name {
	case ProviderQuark:
		return host == "quark.cn" || strings.HasSuffix(host, ".quark.cn")
	case ProviderUC:
		return host == "uc.cn" || strings.HasSuffix(host, ".uc.cn")
	default:
		return false
	}
}

func (c *Client) doJSON(ctx context.Context, method, endpoint string, query url.Values, payload any) (*apiEnvelope, error) {
	var bodyBytes []byte
	if payload != nil {
		var err error
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal quark request body: %w", err)
		}
	}

	fullURL := c.baseURL + endpoint
	q := url.Values{}
	for k, vals := range query {
		q[k] = vals
	}
	if q.Get("pr") == "" {
		q.Set("pr", c.profile.PR)
	}
	if q.Get("fr") == "" {
		q.Set("fr", "pc")
	}
	if !q.Has("uc_param_str") {
		q.Set("uc_param_str", "")
	}
	fullURL += "?" + q.Encode()

	maxAttempts := c.backoff.MaxRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	authRetried := false

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := c.waitRateLimit(ctx); err != nil {
			return nil, err
		}

		var bodyReader io.Reader
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
		if err != nil {
			return nil, fmt.Errorf("build quark request: %w", err)
		}
		c.applyHeaders(req)
		if len(bodyBytes) > 0 {
			req.Header.Set("Content-Type", "application/json;charset=UTF-8")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("quark http %s %s: %w", method, endpoint, err)
		}

		// Always capture cookie rotations (e.g., __puus) regardless of status code.
		cookieChanged, _ := c.cookies.UpdateFromResponse(resp)

		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read quark response %s: %w", endpoint, readErr)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			rlErr := &provider.RateLimitError{
				RetryAfter: retryAfter,
				Message:    fmt.Sprintf("HTTP 429 on %s", endpoint),
			}
			retry, err := c.handleRateLimit(ctx, attempt, maxAttempts, retryAfter, rlErr)
			if retry {
				continue
			}
			return nil, err
		}

		// Quark's API also uses 403 for WAF/anti-bot and transient
		// authorization failures that have nothing to do with the saved
		// cookie. Let the JSON classifier inspect those responses; treating
		// every 403 as an expired credential incorrectly halts all tasks for
		// the connection.
		if resp.StatusCode == http.StatusUnauthorized {
			// A stale drive session (__puus) can be refreshed by the same
			// response that rejected it. Retry once with the rotated cookie
			// before reporting the connection credential as expired.
			if !authRetried && cookieChanged {
				authRetried = true
				continue
			}
			return nil, fmt.Errorf("%w: HTTP %d on %s", provider.ErrAuthExpired, resp.StatusCode, endpoint)
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: HTTP 404 on %s", provider.ErrNotFound, endpoint)
		}

		var env apiEnvelope
		if err := json.Unmarshal(respBytes, &env); err != nil {
			if resp.StatusCode >= 400 {
				return nil, fmt.Errorf("quark HTTP %d on %s: %s", resp.StatusCode, endpoint, truncateSnippet(string(respBytes)))
			}
			return nil, fmt.Errorf("decode quark response %s: %w", endpoint, err)
		}

		if apiErr := classifyAPIError(resp.StatusCode, env, endpoint); apiErr != nil {
			if errors.Is(apiErr, provider.ErrRateLimited) {
				retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
				var rlErr *provider.RateLimitError
				if errors.As(apiErr, &rlErr) && retryAfter > rlErr.RetryAfter {
					rlErr.RetryAfter = retryAfter
				}
				retry, err := c.handleRateLimit(ctx, attempt, maxAttempts, retryAfter, rlErr)
				if retry {
					continue
				}
				if err != nil {
					return nil, err
				}
			}
			return nil, apiErr
		}
		if c.pacer != nil {
			c.pacer.OnSuccess()
		}
		return &env, nil
	}

	return nil, &provider.RateLimitError{Message: fmt.Sprintf("exhausted retries on %s", endpoint)}
}

const maxErrorSnippetBytes = 512

func truncateSnippet(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) <= maxErrorSnippetBytes {
		return s
	}
	return s[:maxErrorSnippetBytes] + "..."
}

func (c *Client) handleRateLimit(ctx context.Context, attempt, maxAttempts int, retryAfter time.Duration, rlErr *provider.RateLimitError) (bool, error) {
	delay := provider.JitterDuration(c.backoff.NextDelay(attempt, retryAfter))
	if c.backoff.Max > 0 && delay > c.backoff.Max {
		delay = c.backoff.Max
	}
	if c.pacer != nil {
		if pacerDelay := c.pacer.OnRateLimit(max(retryAfter, delay)); pacerDelay > delay {
			delay = pacerDelay
		}
	}
	if attempt < maxAttempts-1 && retryAfter <= provider.MaxInlineRetryAfter && delay <= provider.MaxInlineRetryAfter {
		if err := SleepBackoff(ctx, delay); err != nil {
			return false, err
		}
		return true, nil
	}
	if rlErr != nil {
		if c.pacer != nil {
			if rem := c.pacer.CooldownRemaining(); rem > rlErr.RetryAfter {
				rlErr.RetryAfter = rem
			}
		}
		if retryAfter > rlErr.RetryAfter {
			rlErr.RetryAfter = retryAfter
		}
		return false, rlErr
	}
	return false, &provider.RateLimitError{RetryAfter: max(retryAfter, delay)}
}

func classifyAPIError(httpStatus int, env apiEnvelope, endpoint string) error {
	if httpStatus >= 200 && httpStatus < 300 && (env.Status == 0 || (env.Status >= 200 && env.Status < 300)) && env.Code == 0 {
		return nil
	}

	msgLower := strings.ToLower(env.Message)
	if env.Status == http.StatusUnauthorized ||
		env.Code == 10001 || env.Code == 31001 || env.Code == 31002 || env.Code == 41001 ||
		strings.Contains(msgLower, "not login") ||
		strings.Contains(msgLower, "need login") ||
		strings.Contains(msgLower, "unauthorized") ||
		(strings.Contains(msgLower, "cookie") && strings.Contains(msgLower, "invalid")) ||
		strings.Contains(env.Message, "未登录") ||
		strings.Contains(env.Message, "登录失效") ||
		(strings.Contains(env.Message, "登录") && strings.Contains(env.Message, "失效")) {
		return fmt.Errorf("%w: code=%d status=%d message=%s (%s)", provider.ErrAuthExpired, env.Code, env.Status, env.Message, endpoint)
	}

	if env.Status == http.StatusTooManyRequests ||
		env.Code == 429 || env.Code == 31023 ||
		strings.Contains(msgLower, "too many") ||
		strings.Contains(msgLower, "rate limit") ||
		strings.Contains(msgLower, "frequent") ||
		strings.Contains(env.Message, "频繁") ||
		strings.Contains(env.Message, "限流") {
		return &provider.RateLimitError{
			Message: fmt.Sprintf("code=%d status=%d message=%s (%s)", env.Code, env.Status, env.Message, endpoint),
		}
	}

	if env.Status == http.StatusNotFound || env.Code == 31003 || strings.Contains(msgLower, "not found") {
		return fmt.Errorf("%w: code=%d status=%d message=%s (%s)", provider.ErrNotFound, env.Code, env.Status, env.Message, endpoint)
	}

	if httpStatus >= 400 || (env.Status != 0 && (env.Status < 200 || env.Status >= 300)) || env.Code != 0 {
		return fmt.Errorf("quark api error on %s: http=%d status=%d code=%d message=%s", endpoint, httpStatus, env.Status, env.Code, env.Message)
	}
	return nil
}

func (c *Client) fetchMember(ctx context.Context) (*AccountInfo, error) {
	q := url.Values{}
	q.Set("fetch_subscribe", "true")
	q.Set("fetch_identity", "true")
	env, err := c.doJSON(ctx, http.MethodGet, "/1/clouddrive/member", q, nil)
	if err != nil {
		return nil, err
	}
	c.keepaliveMu.Lock()
	c.lastKeepalive = time.Now()
	c.keepaliveMu.Unlock()
	var info AccountInfo
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &info); err != nil {
			return nil, fmt.Errorf("decode quark member data: %w", err)
		}
	}
	return &info, nil
}

// FetchAccountProfile fetches account nickname and avatar from <accountURL>/account/info?fr=pc&platform=pc.
func (c *Client) FetchAccountProfile(ctx context.Context) (*AccountInfo, error) {
	if err := c.waitRateLimit(ctx); err != nil {
		return nil, err
	}
	rawURL := c.accountURL + "/account/info?fr=pc&platform=pc"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build account profile request: %w", err)
	}
	c.applyHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch account profile: %w", err)
	}
	defer resp.Body.Close()

	c.cookies.UpdateFromResponse(resp)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read account profile response: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: account/info HTTP %d", provider.ErrAuthExpired, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("account/info returned HTTP %d", resp.StatusCode)
	}

	var parsed accountInfoResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode account/info response: %w", err)
	}
	nick := strings.TrimSpace(parsed.Data.Nickname)
	if !parsed.Success && nick == "" {
		return nil, fmt.Errorf("%w: account/info returned success=false", provider.ErrAuthExpired)
	}
	return &AccountInfo{
		Nickname: nick,
		Avatar:   strings.TrimSpace(parsed.Data.AvatarURI),
	}, nil
}

// VerifyAccount queries /1/clouddrive/member to validate session cookies and fetch quota info.
// When /member returns an empty Nickname, it best-effort enriches Nickname/Avatar from /account/info.
func (c *Client) VerifyAccount(ctx context.Context) (*AccountInfo, error) {
	info, err := c.fetchMember(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(info.Nickname) == "" {
		profCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if prof, profErr := c.FetchAccountProfile(profCtx); profErr == nil && prof != nil {
			if prof.Nickname != "" {
				info.Nickname = prof.Nickname
			}
			if prof.Avatar != "" {
				info.Avatar = prof.Avatar
			}
		}
	}
	// UC has no path lookup API, so probing the configured root is the only way
	// to prove the FID is accessible before saving or running tasks.
	if c.profile.Name == ProviderUC {
		if err := c.probeDir(provider.WithFreshMetadata(ctx), c.rootFID); err != nil {
			return nil, fmt.Errorf("verify UC root folder %q: %w", c.rootFID, err)
		}
	}
	return info, nil
}

// ListDir enumerates all children of dirFID by paginating /1/clouddrive/file/sort,
// using a short-term TTL cache with singleflight in-flight deduplication, HTML entity
// unescaping, unsafe-name filtering, and duplicate-name deduplication (keeping newest).
func (c *Client) ListDir(ctx context.Context, dirFID string) ([]FileItem, error) {
	dirFID = strings.TrimSpace(dirFID)
	if dirFID == "" {
		dirFID = c.rootFID
	}
	fresh := provider.FreshMetadataRequired(ctx)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !fresh {
			if cached, ok := c.dirCache.get(dirFID, provider.DirectorySnapshotEnabled(ctx)); ok {
				return cached, nil
			}
		}

		c.dirCache.mu.Lock()
		key := dirFlightKey{fid: dirFID, fresh: fresh, generation: c.dirCache.generation}
		if flight, exists := c.dirCache.inFlight[key]; exists {
			c.dirCache.mu.Unlock()
			select {
			case <-flight.done:
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded) {
					continue
				}
				if flight.err != nil {
					return nil, flight.err
				}
				out := make([]FileItem, len(flight.items))
				copy(out, flight.items)
				return out, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		flight := &dirFlight{done: make(chan struct{})}
		c.dirCache.inFlight[key] = flight
		c.dirCache.mu.Unlock()

		var (
			items []FileItem
			err   error
		)
		func() {
			defer func() {
				c.dirCache.mu.Lock()
				delete(c.dirCache.inFlight, key)
				flight.items = items
				flight.err = err
				close(flight.done)
				c.dirCache.mu.Unlock()
			}()
			items, err = c.fetchDirPages(ctx, dirFID)
			if err == nil && !fresh {
				c.dirCache.set(dirFID, items, key.generation)
			}
		}()

		if err != nil {
			return nil, err
		}
		out := make([]FileItem, len(items))
		copy(out, items)
		return out, nil
	}
}

var errUnstableDirectory = errors.New("unstable quark directory listing")

func (c *Client) fetchDirPages(ctx context.Context, dirFID string) ([]FileItem, error) {
	var err error
	for range 3 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		var items []FileItem
		items, err = c.fetchDirPagesOnce(ctx, dirFID)
		if !errors.Is(err, errUnstableDirectory) {
			return items, err
		}
	}
	return nil, err
}

func (c *Client) fetchDirPagesOnce(ctx context.Context, dirFID string) ([]FileItem, error) {
	var all []FileItem
	seenFIDs := make(map[string]struct{})
	seenNames := make(map[string]int)
	var total *int

	for page := 1; page <= 2000; page++ {
		q := url.Values{}
		q.Set("pdir_fid", dirFID)
		q.Set("_page", strconv.Itoa(page))
		q.Set("_size", strconv.Itoa(c.pageSize))
		q.Set("_fetch_total", "1")
		q.Set("_fetch_sub_dirs", "0")
		q.Set("_sort", "file_type:asc,updated_at:desc")

		env, err := c.doJSON(ctx, http.MethodGet, "/1/clouddrive/file/sort", q, nil)
		if err != nil {
			return nil, err
		}

		var data struct {
			List json.RawMessage `json:"list"`
		}
		if err := json.Unmarshal(env.Data, &data); err != nil || len(data.List) == 0 {
			return nil, fmt.Errorf("quark directory %s page %d missing a valid file list", dirFID, page)
		}
		var items []FileItem
		if err := json.Unmarshal(data.List, &items); err != nil {
			return nil, fmt.Errorf("decode quark file list: %w", err)
		}

		var meta struct {
			Total *int `json:"_total"`
		}
		if len(env.Metadata) > 0 {
			if err := json.Unmarshal(env.Metadata, &meta); err != nil {
				return nil, fmt.Errorf("decode quark file list metadata: %w", err)
			}
		}
		if meta.Total != nil {
			if *meta.Total < 0 {
				return nil, fmt.Errorf("quark directory %s returned a negative entry count", dirFID)
			}
			if total != nil && *total != *meta.Total {
				return nil, fmt.Errorf("%w: quark directory %s changed during pagination", errUnstableDirectory, dirFID)
			}
			total = meta.Total
		}

		for _, item := range items {
			if strings.TrimSpace(item.FID) == "" {
				return nil, fmt.Errorf("quark directory %s page %d contains an invalid entry", dirFID, page)
			}
			if _, dupFID := seenFIDs[item.FID]; dupFID {
				return nil, fmt.Errorf("%w: quark directory %s page %d repeated an entry", errUnstableDirectory, dirFID, page)
			}
			seenFIDs[item.FID] = struct{}{}
			item.FileName = html.UnescapeString(item.FileName)
			if !isSafeEntryName(item.FileName) {
				continue
			}
			if item.PdirFID == "" {
				item.PdirFID = dirFID
			}
			if item.IsDir() {
				item.Size = 0
			}
			if prevIdx, dupName := seenNames[item.FileName]; dupName {
				if item.ModTime().After(all[prevIdx].ModTime()) {
					all[prevIdx] = item
				}
				continue
			}
			seenNames[item.FileName] = len(all)
			all = append(all, item)
		}

		if total != nil {
			if len(seenFIDs) == *total {
				return all, nil
			}
			if len(items) == 0 || len(seenFIDs) > *total {
				return nil, fmt.Errorf("quark directory %s returned %d of %d entries", dirFID, len(seenFIDs), *total)
			}
		} else if len(items) < c.pageSize {
			return all, nil
		}
	}
	return nil, fmt.Errorf("quark directory %s exceeded the pagination limit", dirFID)
}

// ResolvePath resolves a POSIX relative/absolute remote path to its Quark/UC FID,
// leveraging the path -> fid LRU cache and directory listing cache.
func (c *Client) ResolvePath(ctx context.Context, remotePath string) (string, error) {
	norm := normalizePath(remotePath)
	if norm == "" {
		return c.rootFID, nil
	}
	if provider.FreshMetadataRequired(ctx) {
		item, err := c.lookupPath(ctx, norm)
		if !errors.Is(err, provider.ErrUnsupported) {
			return item.FID, err
		}
	}
	segments := strings.Split(norm, "/")
	// Walk backwards to find the deepest cached ancestor only for ordinary reads.
	// A fresh mutation precondition must resolve every parent from the root, since
	// an old directory FID can remain reachable after that directory was replaced.
	startIdx := 0
	curFID := c.rootFID
	if !provider.FreshMetadataRequired(ctx) {
		if fid, ok := c.fidCache.Get(norm); ok {
			return fid, nil
		}
		for i := len(segments) - 1; i >= 1; i-- {
			prefix := strings.Join(segments[:i], "/")
			if fid, ok := c.fidCache.Get(prefix); ok {
				curFID = fid
				startIdx = i
				break
			}
		}
	}

	resolveFrom := func(fromIdx int, fromFID string) (string, error) {
		fid := fromFID
		for i := fromIdx; i < len(segments); i++ {
			parentPrefix := strings.Join(segments[:i], "/")
			targetName := segments[i]

			items, err := c.ListDir(ctx, fid)
			if err != nil {
				return "", err
			}

			var foundFID string
			for _, item := range items {
				childPath := joinRelPath(parentPrefix, item.FileName)
				if previous, cached := c.fidCache.Get(childPath); cached && previous != item.FID {
					c.fidCache.DeletePrefix(childPath)
				}
				c.fidCache.Put(childPath, item.FID)
				if item.FileName == targetName && foundFID == "" {
					foundFID = item.FID
				}
			}
			if foundFID == "" {
				if provider.FreshMetadataRequired(ctx) {
					c.fidCache.DeletePrefix(norm)
				}
				return "", fmt.Errorf("%w: %s", provider.ErrNotFound, norm)
			}
			fid = foundFID
		}
		return fid, nil
	}

	fid, err := resolveFrom(startIdx, curFID)
	return fid, err
}

// List implements provider.Backend by listing all entries under remotePath.
func (c *Client) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	norm := normalizePath(remotePath)
	dirFID, err := c.ResolvePath(ctx, norm)
	if err != nil {
		return nil, err
	}
	items, err := c.ListDir(ctx, dirFID)
	if err != nil {
		return nil, err
	}

	entries := make([]provider.RemoteEntry, 0, len(items))
	for _, item := range items {
		relPath := joinRelPath(norm, item.FileName)
		c.fidCache.Put(relPath, item.FID)
		entries = append(entries, itemToRemoteEntry(item, dirFID, relPath))
	}
	return entries, nil
}

func (c *Client) statInDir(ctx context.Context, parentFID, parentPath, baseName string) (FileItem, error) {
	if provider.FreshMetadataRequired(ctx) {
		item, err := c.lookupPath(ctx, joinRelPath(parentPath, baseName))
		if !errors.Is(err, provider.ErrUnsupported) {
			if err == nil && item.PdirFID != parentFID {
				return FileItem{}, fmt.Errorf("%w: parent changed for %q", provider.ErrRemoteChanged, baseName)
			}
			return item, err
		}
	}
	if item, found, hit := c.dirCache.getChild(parentFID, baseName, provider.DirectorySnapshotEnabled(ctx)); hit && !provider.FreshMetadataRequired(ctx) {
		if !found {
			return FileItem{}, fmt.Errorf("%w: %s", provider.ErrNotFound, joinRelPath(parentPath, baseName))
		}
		c.fidCache.Put(joinRelPath(parentPath, item.FileName), item.FID)
		return item, nil
	}
	items, err := c.ListDir(ctx, parentFID)
	if err != nil {
		return FileItem{}, err
	}
	for _, item := range items {
		childPath := joinRelPath(parentPath, item.FileName)
		c.fidCache.Put(childPath, item.FID)
		if item.FileName == baseName {
			return item, nil
		}
	}
	return FileItem{}, fmt.Errorf("%w: %s", provider.ErrNotFound, joinRelPath(parentPath, baseName))
}

// Stat implements provider.Backend by retrieving metadata for a single remote path.
func (c *Client) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	norm := normalizePath(remotePath)
	if norm == "" {
		return provider.RemoteEntry{
			RemoteID: c.rootFID,
			Name:     "",
			RelPath:  "",
			IsDir:    true,
		}, nil
	}
	if provider.FreshMetadataRequired(ctx) {
		item, err := c.lookupPath(ctx, norm)
		if !errors.Is(err, provider.ErrUnsupported) {
			if err != nil {
				return provider.RemoteEntry{}, err
			}
			return itemToRemoteEntry(item, item.PdirFID, norm), nil
		}
	}
	parentPath, baseName := splitParentBase(norm)
	parentFID, err := c.ResolvePath(ctx, parentPath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	item, err := c.statInDir(ctx, parentFID, parentPath, baseName)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	return itemToRemoteEntry(item, parentFID, norm), nil
}

// MkdirFID creates a single folder inside parentFID and returns its new FID.
func (c *Client) MkdirFID(ctx context.Context, parentFID, name string) (string, error) {
	if strings.TrimSpace(parentFID) == "" {
		parentFID = c.rootFID
	}
	if name == "" {
		return "", errors.New("quark mkdir name must not be empty")
	}
	if !isSafeEntryName(name) {
		return "", fmt.Errorf("invalid quark folder name %q", name)
	}

	payload := map[string]any{
		"pdir_fid":      parentFID,
		"file_name":     name,
		"dir_path":      "",
		"dir_init_lock": false,
	}
	env, err := c.doJSON(ctx, http.MethodPost, "/1/clouddrive/file", nil, payload)
	if err != nil {
		c.dirCache.invalidate(parentFID)
		return "", err
	}
	var data struct {
		FID string `json:"fid"`
	}
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			return "", fmt.Errorf("decode quark mkdir response: %w", err)
		}
	}
	if data.FID == "" {
		c.dirCache.invalidate(parentFID)
		return "", errors.New("quark mkdir response missing fid")
	}
	c.dirCache.upsert(parentFID, FileItem{FID: data.FID, PdirFID: parentFID, FileName: name, Dir: true})
	return data.FID, nil
}

// Mkdir implements provider.Backend, creating remotePath and any missing parent directories.
// Concurrent calls are serialized via mkdirMu so Quark/UC never receives duplicate folders.
func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	norm := normalizePath(remotePath)
	if norm == "" {
		return provider.RemoteEntry{RemoteID: c.rootFID, IsDir: true}, nil
	}

	c.mkdirMu.Lock()
	defer c.mkdirMu.Unlock()

	segments := strings.Split(norm, "/")
	curFID := c.rootFID
	var parentFID string
	for i, seg := range segments {
		if !isSafeEntryName(seg) {
			return provider.RemoteEntry{}, fmt.Errorf("invalid quark directory name %q", seg)
		}
		curPath := strings.Join(segments[:i+1], "/")
		parentPath := strings.Join(segments[:i], "/")
		parentFID = curFID

		if existingFID, ok := c.fidCache.Get(curPath); ok {
			curFID = existingFID
			continue
		}

		items, err := c.ListDir(ctx, parentFID)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		var found *FileItem
		for idx := range items {
			childPath := joinRelPath(parentPath, items[idx].FileName)
			c.fidCache.Put(childPath, items[idx].FID)
			if items[idx].FileName == seg {
				found = &items[idx]
			}
		}
		if found != nil {
			if !found.IsDir() {
				return provider.RemoteEntry{}, fmt.Errorf("quark mkdir path %q conflicts with existing file", curPath)
			}
			curFID = found.FID
			continue
		}

		newFID, err := c.MkdirFID(ctx, parentFID, seg)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		c.fidCache.Put(curPath, newFID)
		curFID = newFID
	}

	return provider.RemoteEntry{
		RemoteID: curFID,
		ParentID: parentFID,
		Name:     segments[len(segments)-1],
		RelPath:  norm,
		IsDir:    true,
		ModTime:  time.Now().UTC(),
	}, nil
}

// Rename renames a file or folder by FID via /1/clouddrive/file/rename.
func (c *Client) Rename(ctx context.Context, fid, newName string) error {
	if strings.TrimSpace(fid) == "" || strings.TrimSpace(newName) == "" {
		return errors.New("quark rename requires non-empty fid and newName")
	}
	if !isSafeEntryName(newName) {
		return fmt.Errorf("invalid quark target name %q", newName)
	}
	payload := map[string]any{
		"fid":       fid,
		"file_name": newName,
	}
	if _, err := c.doJSON(ctx, http.MethodPost, "/1/clouddrive/file/rename", nil, payload); err != nil {
		c.dirCache.invalidateAll()
		return err
	}
	c.dirCache.rename(fid, newName)
	c.fidCache.DeleteFID(fid)
	return nil
}

// runFIDTask posts an async batch operation, waits for its task to finish,
// and evicts per-FID caches before applying onDone.
func (c *Client) runFIDTask(ctx context.Context, endpoint string, payload map[string]any, fids []string, onDone func([]string)) error {
	env, err := c.doJSON(ctx, http.MethodPost, endpoint, nil, payload)
	if err != nil {
		c.dirCache.invalidateAll()
		return err
	}
	var data struct {
		TaskID string `json:"task_id"`
		Finish bool   `json:"finish"`
	}
	if len(env.Data) > 0 {
		_ = json.Unmarshal(env.Data, &data)
	}
	if data.TaskID != "" && !data.Finish {
		if _, err := c.WaitTask(ctx, data.TaskID); err != nil {
			c.dirCache.invalidateAll()
			return err
		}
	}
	for _, fid := range fids {
		c.evictDownloadURL(fid)
		c.fidCache.DeleteFID(fid)
	}
	onDone(fids)
	return nil
}

// MoveFIDs moves one or more FIDs into toParentFID and waits for async task completion if needed.
func (c *Client) MoveFIDs(ctx context.Context, fids []string, toParentFID string) error {
	if len(fids) == 0 {
		return nil
	}
	if strings.TrimSpace(toParentFID) == "" {
		toParentFID = c.rootFID
	}
	payload := map[string]any{
		"action_type":  1,
		"to_pdir_fid":  toParentFID,
		"filelist":     fids,
		"exclude_fids": []string{},
	}
	return c.runFIDTask(ctx, "/1/clouddrive/file/move", payload, fids, func(fids []string) {
		c.dirCache.move(fids, toParentFID)
	})
}

// Move implements provider.Backend, supporting in-place rename, cross-directory move, or both.
func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	srcNorm := normalizePath(srcPath)
	dstNorm := normalizePath(dstPath)
	if srcNorm == "" || dstNorm == "" {
		return errors.New("quark move requires non-empty source and destination paths")
	}
	if srcNorm == dstNorm {
		return nil
	}
	if strings.HasPrefix(dstNorm, srcNorm+"/") {
		return fmt.Errorf("cannot move quark directory %q into its own descendant %q", srcNorm, dstNorm)
	}

	srcFID, err := c.ResolvePath(ctx, srcNorm)
	if err != nil {
		return err
	}

	srcParent, srcBase := splitParentBase(srcNorm)
	dstParent, dstBase := splitParentBase(dstNorm)
	if !isSafeEntryName(dstBase) {
		return fmt.Errorf("invalid quark destination name %q", dstBase)
	}

	switch {
	case srcParent != dstParent && srcBase != dstBase:
		srcParentFID, err := c.ResolvePath(ctx, srcParent)
		if err != nil {
			return err
		}
		dstParentFID, err := c.ResolvePath(ctx, dstParent)
		if err != nil {
			return err
		}
		stageName := ".opensync-mv-" + randomHex(6) + "-" + srcBase
		if err := c.Rename(ctx, srcFID, stageName); err != nil {
			return err
		}
		if err := c.MoveFIDs(ctx, []string{srcFID}, dstParentFID); err != nil {
			rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_ = c.Rename(rbCtx, srcFID, srcBase)
			cancel()
			return err
		}
		if err := c.Rename(ctx, srcFID, dstBase); err != nil {
			rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_ = c.MoveFIDs(rbCtx, []string{srcFID}, srcParentFID)
			_ = c.Rename(rbCtx, srcFID, srcBase)
			cancel()
			return err
		}
	case srcParent != dstParent:
		dstParentFID, err := c.ResolvePath(ctx, dstParent)
		if err != nil {
			return err
		}
		if err := c.MoveFIDs(ctx, []string{srcFID}, dstParentFID); err != nil {
			return err
		}
	case srcBase != dstBase:
		if err := c.Rename(ctx, srcFID, dstBase); err != nil {
			return err
		}
	}

	c.evictDownloadURL(srcFID)
	c.fidCache.DeletePrefix(srcNorm)
	c.fidCache.DeletePrefix(dstNorm)
	c.fidCache.Put(dstNorm, srcFID)
	return nil
}

// DeleteFIDs deletes one or more FIDs via /1/clouddrive/file/delete and polls WaitTask until done.
func (c *Client) DeleteFIDs(ctx context.Context, fids []string) error {
	if len(fids) == 0 {
		return nil
	}
	payload := map[string]any{
		"action_type":  2,
		"filelist":     fids,
		"exclude_fids": []string{},
	}
	return c.runFIDTask(ctx, "/1/clouddrive/file/delete", payload, fids, func(fids []string) {
		c.dirCache.remove(fids)
	})
}

// Delete implements provider.Backend by resolving remotePath and deleting its FID.
func (c *Client) Delete(ctx context.Context, remotePath string) error {
	return c.deletePath(ctx, remotePath, nil)
}

func (c *Client) DeleteIfUnchanged(ctx context.Context, remotePath string, expected provider.RemoteEntry) error {
	return c.deletePath(ctx, remotePath, &expected)
}

func (c *Client) deletePath(ctx context.Context, remotePath string, expected *provider.RemoteEntry) error {
	norm := normalizePath(remotePath)
	if norm == "" {
		return errors.New("cannot delete quark root directory")
	}
	ctx = provider.WithFreshMetadata(ctx)
	entry, err := c.Stat(ctx, norm)
	if err != nil {
		return err
	}
	if expected != nil {
		if !provider.MatchesRemoteVersion(*expected, entry) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, norm)
		}
		if entry.IsDir {
			children, err := c.ListDir(ctx, entry.RemoteID)
			if err != nil {
				return err
			}
			if len(children) != 0 {
				return fmt.Errorf("%w: directory %q is no longer empty", provider.ErrRemoteChanged, norm)
			}
		}
	}
	if err := c.DeleteFIDs(ctx, []string{entry.RemoteID}); err != nil {
		return err
	}
	c.fidCache.DeletePrefix(norm)
	return nil
}

// WaitTask polls /1/clouddrive/task until the asynchronous task reaches completion or failure.
func (c *Client) WaitTask(ctx context.Context, taskID string) (*TaskStatus, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, errors.New("quark task_id must not be empty")
	}

	for retryIdx := 0; retryIdx < c.taskMaxPolls; retryIdx++ {
		q := url.Values{}
		q.Set("task_id", taskID)
		q.Set("retry_index", strconv.Itoa(retryIdx))

		env, err := c.doJSON(ctx, http.MethodGet, "/1/clouddrive/task", q, nil)
		if err != nil {
			return nil, err
		}

		var st TaskStatus
		if len(env.Data) > 0 {
			if err := json.Unmarshal(env.Data, &st); err != nil {
				return nil, fmt.Errorf("decode quark task status: %w", err)
			}
		}
		if st.TaskID == "" {
			st.TaskID = taskID
		}

		// Quark task status: 2 indicates finished; 3 or negative indicates failure.
		if st.Status == 2 || st.Finished || st.Finish {
			st.Finished = true
			return &st, nil
		}
		if st.Status == 3 || st.Status < 0 {
			return &st, fmt.Errorf("quark async task %s failed (status=%d): %s", taskID, st.Status, st.Message)
		}

		if err := SleepBackoff(ctx, c.taskPollInterval); err != nil {
			return nil, err
		}
	}

	return nil, fmt.Errorf("quark async task %s did not complete after %d polls", taskID, c.taskMaxPolls)
}

func isSafeEntryName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return strings.IndexFunc(name, unicode.IsControl) < 0
}

func itemToRemoteEntry(item FileItem, parentFID, relPath string) provider.RemoteEntry {
	hashAlgo := provider.HashNone
	hashVal := ""
	if item.MD5 != "" {
		hashAlgo = provider.HashMD5
		hashVal = strings.ToLower(item.MD5)
	} else if item.SHA1 != "" {
		hashAlgo = provider.HashSHA1
		hashVal = strings.ToLower(item.SHA1)
	}
	pdir := item.PdirFID
	if pdir == "" {
		pdir = parentFID
	}
	return provider.RemoteEntry{
		RemoteID: item.FID,
		ParentID: pdir,
		Name:     item.FileName,
		RelPath:  relPath,
		IsDir:    item.IsDir(),
		Size:     item.Size,
		ModTime:  item.ModTime(),
		HashAlgo: hashAlgo,
		Hash:     hashVal,
		MimeType: item.FormatType,
	}
}

func normalizePath(p string) string {
	if p == "" || p == "/" || p == "." {
		return ""
	}
	cleaned := path.Clean("/" + p)
	return strings.TrimPrefix(cleaned, "/")
}

func joinRelPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

func splitParentBase(norm string) (string, string) {
	idx := strings.LastIndexByte(norm, '/')
	if idx < 0 {
		return "", norm
	}
	return norm[:idx], norm[idx+1:]
}
