package wps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	// DefaultLoginBaseURL is the WPS account login-state endpoint host.
	DefaultLoginBaseURL = "https://account.kdocs.cn"
	// DefaultPersonalBaseURL is the WPS personal cloud drive host.
	DefaultPersonalBaseURL = "https://drive.wps.cn"
	// DefaultBusinessBaseURL is the WPS 365 business drive host.
	DefaultBusinessBaseURL = "https://365.kdocs.cn"

	defaultUserAgent   = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"
	defaultQPS         = 3.0
	apiRequestTimeout  = 60 * time.Second
	maxAPIBodyBytes    = 16 << 20
	maxErrorBodyBytes  = 64 << 10
	listPageSize       = 1000
	maxListPages       = 1000
	ModeAuto           = "auto"
	ModePersonal       = "personal"
	ModeBusiness       = "business"
	businessDrivePath  = "/3rd/drive"
	recoveryRetryDelay = 500 * time.Millisecond
	defaultCacheTTL    = 10 * time.Second
	maxCachedDirs      = 256
)

var errTaskDuplicated = errors.New("wps file task duplicated")

// NormalizeMode validates a WPS account mode.
func NormalizeMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ModeAuto:
		return ModeAuto, nil
	case ModePersonal, "personal_account":
		return ModePersonal, nil
	case ModeBusiness, "company", "enterprise":
		return ModeBusiness, nil
	default:
		return "", fmt.Errorf("WPS 模式必须是 auto、personal 或 business")
	}
}

// ValidateConfig checks the settings required to open a WPS backend.
func ValidateConfig(config map[string]string) error {
	return normalizeOptions(&provider.WPSOptions{
		Cookie:          config["cookie"],
		Mode:            config["mode"],
		UserAgent:       config["user_agent"],
		LoginBaseURL:    config["login_base_url"],
		PersonalBaseURL: config["personal_base_url"],
		BusinessBaseURL: config["business_base_url"],
	})
}

// MaskCookie redacts every cookie value while keeping cookie names readable.
func MaskCookie(cookie string) string {
	normalized := provider.NormalizeWPSCookie(cookie)
	if normalized == "" {
		return ""
	}
	parts := strings.Split(normalized, ";")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		name, _, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || strings.TrimSpace(name) == "" {
			continue
		}
		out = append(out, strings.TrimSpace(name)+"=****")
	}
	if len(out) == 0 {
		return "****"
	}
	return strings.Join(out, "; ")
}

// Client is a Cookie-authenticated WPS cloud drive protocol client.
type Client struct {
	loginBaseURL    string
	personalBaseURL string
	businessBaseURL string
	userAgent       string
	configuredMode  string

	apiClient  *http.Client
	dataClient *http.Client
	ownsHTTP   bool
	pacer      *provider.AdaptivePacer
	qps        float64

	session *provider.WPSSession

	mkdirMu sync.Mutex

	cacheMu          sync.Mutex
	cacheGen         uint64
	cacheTTL         time.Duration
	cacheMaxDirs     int
	now              func() time.Time
	groupCache       []Group
	groupCacheExpire time.Time
	dirCache         map[dirCacheKey]cachedDir

	resolveMu sync.Mutex
	resolved  bool
	stateMu   sync.RWMutex
	personal  bool
	companyID int64
	userID    int64
	isCompany bool
	isPlus    bool
}

type dirCacheKey struct {
	groupID  int64
	parentID int64
}

type cachedDir struct {
	nodes    []node
	expireAt time.Time
}

var (
	_ provider.Backend       = (*Client)(nil)
	_ provider.PacerProvider = (*Client)(nil)
)

type loginState struct {
	Result           string `json:"result"`
	Msg              string `json:"msg"`
	AccountNum       int    `json:"account_num"`
	CompanyID        int64  `json:"companyid"`
	CurrentCompanyID int64  `json:"current_companyid"`
	IsCompanyAccount bool   `json:"is_company_account"`
	IsPlus           bool   `json:"is_plus"`
	LoginMode        string `json:"loginmode"`
	UserID           int64  `json:"userid"`
}

func (s *loginState) apiEnvelope() apiResult {
	return apiResult{Result: s.Result, Msg: s.Msg}
}

// Group is a top-level WPS drive space (personal cloud, team space, etc.).
type Group struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// VerifyResult describes the authenticated WPS account and visible drive groups.
type VerifyResult struct {
	Mode             string  `json:"mode"`
	Personal         bool    `json:"personal"`
	CompanyID        int64   `json:"company_id,omitempty"`
	UserID           int64   `json:"user_id,omitempty"`
	IsCompanyAccount bool    `json:"is_company_account"`
	IsPlus           bool    `json:"is_plus"`
	Groups           []Group `json:"groups"`
}

// NewClient constructs a WPS cloud drive client.
func NewClient(opts provider.WPSOptions) (*Client, error) {
	if err := normalizeOptions(&opts); err != nil {
		return nil, err
	}
	httpClient := opts.HTTPClient
	ownsHTTP := false
	if httpClient == nil {
		var err error
		httpClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 0)
		if err != nil {
			return nil, err
		}
		ownsHTTP = true
	}
	apiClient := *httpClient
	if apiClient.Timeout == 0 {
		apiClient.Timeout = apiRequestTimeout
	}
	apiClient.Jar = nil
	// API requests carry a full browser Cookie. Follow same-host redirects, but
	// never replay credentials to a different host; cross-host login redirects
	// are classified as ErrAuthExpired by doJSON.
	apiClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("WPS API 跳转次数过多")
		}
		if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
			return http.ErrUseLastResponse
		}
		return nil
	}
	dataClient := *httpClient
	dataClient.Timeout = 0
	dataClient.Jar = nil
	dataClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Cookie")
		req.Header.Del("Authorization")
		if len(via) >= 10 {
			return errors.New("WPS 下载跳转次数过多")
		}
		return nil
	}
	qps := opts.RateLimitQPS
	if qps <= 0 {
		qps = defaultQPS
	}
	pacer := opts.Pacer
	if pacer == nil {
		pacer = provider.NewAdaptivePacer(qps, 4)
	} else {
		qps = pacer.BaseQPS()
	}
	session := opts.Session
	if session == nil {
		var persist func(string) error
		if opts.OnCookieUpdate != nil {
			persist = func(cookie string) error {
				opts.OnCookieUpdate(cookie)
				return nil
			}
		}
		session = provider.NewWPSSession(opts.Cookie, persist)
	}
	return &Client{
		loginBaseURL:    opts.LoginBaseURL,
		personalBaseURL: opts.PersonalBaseURL,
		businessBaseURL: opts.BusinessBaseURL,
		userAgent:       opts.UserAgent,
		configuredMode:  opts.Mode,
		apiClient:       &apiClient,
		dataClient:      &dataClient,
		ownsHTTP:        ownsHTTP,
		pacer:           pacer,
		qps:             qps,
		session:         session,
		cacheTTL:        defaultCacheTTL,
		cacheMaxDirs:    maxCachedDirs,
		dirCache:        make(map[dirCacheKey]cachedDir),
	}, nil
}

func normalizeOptions(opts *provider.WPSOptions) error {
	opts.Cookie = provider.NormalizeWPSCookie(opts.Cookie)
	if opts.Cookie == "" {
		return fmt.Errorf("%w: WPS 云盘需要包含有效 wps_sid 的浏览器 Cookie", provider.ErrAuthExpired)
	}
	var err error
	if opts.Mode, err = NormalizeMode(opts.Mode); err != nil {
		return err
	}
	if opts.LoginBaseURL, err = normalizeBaseURL(opts.LoginBaseURL, DefaultLoginBaseURL); err != nil {
		return fmt.Errorf("WPS 登录地址无效: %w", err)
	}
	if opts.PersonalBaseURL, err = normalizeBaseURL(opts.PersonalBaseURL, DefaultPersonalBaseURL); err != nil {
		return fmt.Errorf("WPS 个人云盘地址无效: %w", err)
	}
	if opts.BusinessBaseURL, err = normalizeBaseURL(opts.BusinessBaseURL, DefaultBusinessBaseURL); err != nil {
		return fmt.Errorf("WPS 企业云盘地址无效: %w", err)
	}
	opts.UserAgent = strings.TrimSpace(opts.UserAgent)
	if strings.IndexFunc(opts.UserAgent, func(r rune) bool { return (r < 0x20 && r != '\t') || r == 0x7f }) >= 0 {
		return errors.New("WPS User-Agent 包含无效字符")
	}
	if opts.UserAgent == "" {
		opts.UserAgent = defaultUserAgent
	}
	return nil
}

func normalizeBaseURL(raw, fallback string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		raw = fallback
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("缺少主机名")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", errors.New("仅支持 http/https")
	}
	return raw, nil
}

// UpdateCookie replaces the browser Cookie under a lock and invalidates the
// cached personal/business account mode. Invalid input is ignored.
func (c *Client) UpdateCookie(cookie string) {
	normalized := provider.NormalizeWPSCookie(cookie)
	if normalized == "" {
		return
	}
	c.resolveMu.Lock()
	defer c.resolveMu.Unlock()
	if c.session.ReplaceCookie(normalized) {
		c.resolved = false
		c.invalidateAllCaches()
	}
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

func (c *Client) invalidateAllCaches() {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.cacheGen++
	c.groupCache = nil
	c.groupCacheExpire = time.Time{}
	clear(c.dirCache)
}

func (c *Client) invalidateDirCache(groupID, parentID int64) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.cacheGen++
	delete(c.dirCache, dirCacheKey{groupID: groupID, parentID: parentID})
}

func (c *Client) invalidateGroupDirs(groupID int64) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.cacheGen++
	for key := range c.dirCache {
		if key.groupID == groupID {
			delete(c.dirCache, key)
		}
	}
}

func (c *Client) cachedDirNodes(groupID, parentID int64, fresh bool) ([]node, bool) {
	if fresh {
		return nil, false
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	key := dirCacheKey{groupID: groupID, parentID: parentID}
	cached, ok := c.dirCache[key]
	if !ok {
		return nil, false
	}
	if !c.cacheNow().Before(cached.expireAt) {
		delete(c.dirCache, key)
		return nil, false
	}
	return slices.Clone(cached.nodes), true
}

func (c *Client) cacheDirNodesIfUnchanged(gen uint64, groupID, parentID int64, nodes []node) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.cacheGen != gen {
		return
	}
	if c.dirCache == nil {
		c.dirCache = make(map[dirCacheKey]cachedDir)
	}
	now := c.cacheNow()
	maxDirs := c.cacheMaxDirs
	if maxDirs <= 0 {
		maxDirs = maxCachedDirs
	}
	key := dirCacheKey{groupID: groupID, parentID: parentID}
	if _, exists := c.dirCache[key]; !exists && len(c.dirCache) >= maxDirs {
		var oldestKey dirCacheKey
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
	c.dirCache[key] = cachedDir{
		nodes:    slices.Clone(nodes),
		expireAt: now.Add(c.effectiveCacheTTL()),
	}
}

type apiResult struct {
	Result string `json:"result"`
	Msg    string `json:"msg"`
}

func (r apiResult) apiEnvelope() apiResult { return r }

type envelopeGetter interface {
	apiEnvelope() apiResult
}

type apiError struct {
	Status int
	Result string
	Msg    string
}

func (e *apiError) Error() string {
	details := strings.TrimSpace(strings.Join([]string{e.Result, e.Msg}, " "))
	if details == "" {
		return fmt.Sprintf("WPS API HTTP %d", e.Status)
	}
	return fmt.Sprintf("WPS API HTTP %d: %s", e.Status, details)
}

func (e *apiError) Unwrap() error {
	switch e.Status {
	case http.StatusUnauthorized:
		return provider.ErrAuthExpired
	case http.StatusNotFound:
		return provider.ErrNotFound
	default:
		return nil
	}
}

func classifyAPIError(status int, result, message string) error {
	lowerResult := strings.ToLower(strings.TrimSpace(result))
	lowerMessage := strings.ToLower(strings.TrimSpace(message))
	combined := lowerResult + " " + lowerMessage

	if strings.Contains(lowerResult, "filetaskduplicated") {
		return errTaskDuplicated
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden &&
		containsAny(combined, "login", "auth", "token", "session", "expired", "csrf", "cookie") {
		return fmt.Errorf("%w: %s", provider.ErrAuthExpired, strings.TrimSpace(result+" "+message))
	}
	if containsAny(lowerResult, "not_login", "notlogin", "login_expired", "session_expired", "invalid_token", "auth_failed") {
		return fmt.Errorf("%w: %s", provider.ErrAuthExpired, strings.TrimSpace(result+" "+message))
	}
	if status == http.StatusNotFound || containsAny(combined, "not_exist", "not_found", "notfound", "no such file") {
		return fmt.Errorf("%w: %s", provider.ErrNotFound, strings.TrimSpace(result+" "+message))
	}
	if containsAny(lowerResult, "not_support", "unsupported") {
		return fmt.Errorf("%w: %s", provider.ErrUnsupported, strings.TrimSpace(result+" "+message))
	}
	if containsAny(lowerResult, "duplicated_name", "file_exist", "name_conflict", "conflict") {
		return fmt.Errorf("%w: %s", provider.ErrRemoteChanged, strings.TrimSpace(result+" "+message))
	}
	if status >= 200 && status < 300 && (lowerResult == "" || lowerResult == "ok" || lowerResult == "success") {
		return nil
	}
	return &apiError{Status: status, Result: result, Msg: message}
}

func containsAny(haystack string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(haystack, needle) {
			return true
		}
	}
	return false
}

func (c *Client) fetchLogin(ctx context.Context) (loginState, error) {
	var state loginState
	if err := c.doJSON(ctx, http.MethodGet, c.loginBaseURL+"/api/v3/islogin", nil, &state); err != nil {
		return loginState{}, err
	}
	if state.AccountNum <= 0 && state.UserID <= 0 && !state.IsCompanyAccount && state.LoginMode == "" && state.Result == "" {
		return loginState{}, fmt.Errorf("%w: WPS 登录状态响应为空，Cookie 可能未包含 wps_sid", provider.ErrAuthExpired)
	}
	return state, nil
}

func (c *Client) applyLoginLocked(state loginState) error {
	personal := c.configuredMode == ModePersonal
	if c.configuredMode == ModeAuto {
		personal = !state.IsCompanyAccount
	}
	companyID := state.CurrentCompanyID
	if companyID == 0 {
		companyID = state.CompanyID
	}
	if !personal && companyID == 0 {
		c.resolved = false
		return fmt.Errorf("%w: WPS 企业账号缺少 company_id，请确认企业空间已激活", provider.ErrAuthExpired)
	}
	c.stateMu.Lock()
	c.personal = personal
	c.companyID = companyID
	c.userID = state.UserID
	c.isCompany = state.IsCompanyAccount
	c.isPlus = state.IsPlus
	c.stateMu.Unlock()
	c.resolved = true
	return nil
}

func (c *Client) ensureMode(ctx context.Context) error {
	c.resolveMu.Lock()
	defer c.resolveMu.Unlock()
	if c.resolved {
		return nil
	}
	state, err := c.fetchLogin(ctx)
	if err != nil {
		return err
	}
	return c.applyLoginLocked(state)
}

func (c *Client) isPersonal() bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.personal
}

func (c *Client) driveHost() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	if c.personal {
		return c.personalBaseURL
	}
	return c.businessBaseURL
}

func (c *Client) driveURL(path string) string {
	c.stateMu.RLock()
	personal := c.personal
	host := c.businessBaseURL
	if personal {
		host = c.personalBaseURL
	}
	c.stateMu.RUnlock()
	if personal {
		return host + path
	}
	return host + businessDrivePath + path
}

func (c *Client) origin() string {
	return c.driveHost()
}

func (c *Client) setAPIHeaders(req *http.Request, hasBody bool) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	origin := c.origin()
	if req.URL != nil && req.URL.Scheme+"://"+req.URL.Host == origin {
		req.Header.Set("Origin", origin)
		req.Header.Set("Referer", origin+"/")
	}
}

func (c *Client) doJSON(ctx context.Context, method, endpoint string, body, out any) error {
	var payload []byte
	var err error
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	if err := c.pacer.Wait(ctx); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("WPS 请求地址无效")
	}
	c.setAPIHeaders(req, body != nil)
	cookie, generation := c.session.RequestCookie()
	req.Header.Set("Cookie", cookie)
	resp, err := c.apiClient.Do(req)
	if err != nil {
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err
		}
		return fmt.Errorf("WPS %s 请求: %w", method, err)
	}
	defer resp.Body.Close()

	bodyLimit := int64(maxAPIBodyBytes)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyLimit = maxErrorBodyBytes
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(data), []byte("\ufeff")))
	var envelope apiResult
	var decodeErr error
	outDecoded := false
	if len(trimmed) > 0 && trimmed[0] != '<' {
		if out != nil {
			if getter, ok := out.(envelopeGetter); ok {
				decodeErr = json.Unmarshal(trimmed, out)
				outDecoded = true
				envelope = getter.apiEnvelope()
			} else {
				decodeErr = json.Unmarshal(trimmed, &envelope)
			}
		} else {
			decodeErr = json.Unmarshal(trimmed, &envelope)
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return c.rateLimitError(resp, firstNonEmpty(envelope.Msg, "WPS API 触发限频"))
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		location := strings.ToLower(resp.Header.Get("Location"))
		if containsAny(location, "login", "sso", "passport", "auth", "signin", "account") {
			return fmt.Errorf("%w: WPS 会话已失效并跳转到登录页", provider.ErrAuthExpired)
		}
		return fmt.Errorf("WPS API 返回了未预期的跳转（HTTP %d）", resp.StatusCode)
	}
	if err := classifyAPIError(resp.StatusCode, envelope.Result, envelope.Msg); err != nil {
		return err
	}
	if len(trimmed) > 0 && trimmed[0] == '<' {
		return fmt.Errorf("%w: WPS 返回了 HTML 登录页，Cookie 可能已过期", provider.ErrAuthExpired)
	}
	if readErr != nil {
		return fmt.Errorf("读取 WPS 响应: %w", readErr)
	}
	if int64(len(data)) > bodyLimit {
		return errors.New("WPS 响应超出大小限制")
	}
	if decodeErr != nil {
		return fmt.Errorf("解析 WPS 响应: %w", decodeErr)
	}
	if out != nil {
		if len(trimmed) == 0 {
			return errors.New("WPS 响应为空")
		}
		if !outDecoded {
			if err := json.Unmarshal(trimmed, out); err != nil {
				return fmt.Errorf("解析 WPS 响应: %w", err)
			}
		}
	}
	c.session.Rotate(generation, resp.Cookies())
	c.pacer.OnSuccess()
	return nil
}

func (c *Client) rateLimitError(resp *http.Response, message string) error {
	limited := &provider.RateLimitError{
		RetryAfter: provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		Message:    message,
	}
	err := c.pacer.RecordRateLimit(limited)
	if limited.RetryAfter <= 0 {
		limited.RetryAfter = c.pacer.CooldownRemaining()
	}
	return err
}

// Verify performs a real login-state check and lists the visible drive groups.
func (c *Client) Verify(ctx context.Context) (VerifyResult, error) {
	c.resolveMu.Lock()
	state, err := c.fetchLogin(ctx)
	if err == nil {
		err = c.applyLoginLocked(state)
	}
	result := VerifyResult{
		Mode:             c.accountModeLocked(),
		Personal:         c.personal,
		CompanyID:        c.companyID,
		UserID:           c.userID,
		IsCompanyAccount: c.isCompany,
		IsPlus:           c.isPlus,
	}
	c.resolveMu.Unlock()
	if err != nil {
		return VerifyResult{}, err
	}
	groups, err := c.listGroups(provider.WithFreshMetadata(ctx))
	if err != nil {
		return VerifyResult{}, err
	}
	result.Groups = groups
	return result, nil
}

func (c *Client) accountModeLocked() string {
	if c.personal {
		return ModePersonal
	}
	return ModeBusiness
}

func (c *Client) listGroups(ctx context.Context) ([]Group, error) {
	if err := c.ensureMode(ctx); err != nil {
		return nil, err
	}
	fresh := provider.FreshMetadataRequired(ctx)
	if !fresh {
		c.cacheMu.Lock()
		if len(c.groupCache) > 0 && c.cacheNow().Before(c.groupCacheExpire) {
			cached := slices.Clone(c.groupCache)
			c.cacheMu.Unlock()
			return cached, nil
		}
		c.cacheMu.Unlock()
	}
	gen := c.currentCacheGen()
	var groups []Group
	var err error
	if c.isPersonal() {
		groups, err = c.listDriveGroups(ctx)
	} else {
		groups, err = c.listBusinessGroups(ctx)
		if err != nil && errors.Is(err, provider.ErrNotFound) {
			groups, err = c.listDriveGroups(ctx)
		}
	}
	if err != nil {
		return nil, err
	}
	seenIDs := make(map[int64]bool, len(groups))
	seenNames := make(map[string]bool, len(groups))
	for i := range groups {
		group := &groups[i]
		group.Name = strings.TrimSpace(group.Name)
		if group.ID <= 0 || !provider.ValidRelativePath(group.Name) {
			return nil, fmt.Errorf("%w: WPS 返回了无效的空间条目 %q", provider.ErrRemoteChanged, group.Name)
		}
		if seenIDs[group.ID] || seenNames[group.Name] {
			return nil, fmt.Errorf("%w: WPS 返回了重复的空间条目 %q", provider.ErrRemoteChanged, group.Name)
		}
		seenIDs[group.ID] = true
		seenNames[group.Name] = true
	}
	c.cacheMu.Lock()
	if c.cacheGen == gen {
		c.groupCache = slices.Clone(groups)
		c.groupCacheExpire = c.cacheNow().Add(c.effectiveCacheTTL())
	}
	c.cacheMu.Unlock()
	return groups, nil
}

type groupListResponse struct {
	apiResult
	Groups []struct {
		GroupID int64  `json:"group_id"`
		ID      int64  `json:"id"`
		Name    string `json:"name"`
	} `json:"groups"`
}

func (r groupListResponse) toGroups() []Group {
	groups := make([]Group, 0, len(r.Groups))
	for _, group := range r.Groups {
		id := group.GroupID
		if id == 0 {
			id = group.ID
		}
		groups = append(groups, Group{ID: id, Name: group.Name})
	}
	return groups
}

func (c *Client) listBusinessGroups(ctx context.Context) ([]Group, error) {
	c.stateMu.RLock()
	companyID := c.companyID
	c.stateMu.RUnlock()
	endpoint := fmt.Sprintf("%s/3rd/plus/groups/v1/companies/%d/users/self/groups/private", c.businessBaseURL, companyID)
	var response groupListResponse
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &response); err != nil {
		return nil, err
	}
	return response.toGroups(), nil
}

func (c *Client) listDriveGroups(ctx context.Context) ([]Group, error) {
	var response groupListResponse
	if err := c.doJSON(ctx, http.MethodGet, c.driveURL("/api/v3/groups"), nil, &response); err != nil {
		return nil, err
	}
	return response.toGroups(), nil
}

// Pacer returns the account-level adaptive pacer shared by this remote.
func (c *Client) Pacer() *provider.AdaptivePacer { return c.pacer }

// Close releases idle HTTP connections owned by this client.
func (c *Client) Close() error {
	if c.ownsHTTP {
		c.apiClient.CloseIdleConnections()
		c.dataClient.CloseIdleConnections()
	}
	return nil
}

// DeltaList is unsupported by the WPS behavior-compatible protocol.
func (c *Client) DeltaList(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

// TestConnection performs a login-state check and lists drive groups.
func (c *Client) TestConnection(ctx context.Context) error {
	_, err := c.Verify(ctx)
	return err
}
