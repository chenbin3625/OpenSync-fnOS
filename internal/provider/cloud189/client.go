package cloud189

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Compile-time checks that *Client implements provider.Backend and provider.PacerProvider.
var (
	_ provider.Backend       = (*Client)(nil)
	_ provider.PacerProvider = (*Client)(nil)
)

// Client is a pure-Go Tianyi Cloud (189PC) storage client implementing provider.Backend.
type Client struct {
	loginType         string
	username          string
	password          string
	validateCode      string
	smsCode           string
	clientSn          string
	jgOpenID          string
	spaceType         string // "personal" or "family"
	rootFolderID      string
	rapidUpload       bool
	familyTransfer    bool
	uploadConcurrency int
	userAgent         string
	rateLimitQPS      float64
	pageSize          int
	batchPollInterval time.Duration
	sliceSizeOverride int64 // non-zero only in unit tests

	apiBaseURL    string
	authBaseURL   string
	webBaseURL    string
	uploadBaseURL string

	httpClient       *http.Client
	streamClient     *http.Client
	noRedirectClient *http.Client
	pacer            *provider.AdaptivePacer

	onCredentialUpdate func(changes map[string]string) error

	authMu              sync.RWMutex
	refreshMu           sync.Mutex
	familyMu            sync.Mutex
	accessToken         string
	refreshToken        string
	sessionKey          string
	sessionSecret       string
	familySessionKey    string
	familySessionSecret string
	loginName           string
	deviceID            string
	userFinger          string
	familyID            string

	cache   *dirCache
	mkdirMu sync.Mutex
}

// NewClient constructs a pure-Go Tianyi Cloud (189PC) backend client from opts.
func NewClient(opts provider.Cloud189Options) (*Client, error) {
	spaceType := strings.ToLower(strings.TrimSpace(opts.Type))
	if spaceType == "" {
		spaceType = TypePersonal
	}
	if spaceType != TypePersonal && spaceType != TypeFamily {
		return nil, fmt.Errorf("%w: unsupported space type %q (want %q or %q)", ErrInvalidConfig, opts.Type, TypePersonal, TypeFamily)
	}

	loginType := strings.ToLower(strings.TrimSpace(opts.LoginType))
	if loginType == "" {
		loginType = LoginTypePassword
	}
	if loginType != LoginTypePassword && loginType != LoginTypeQRCode {
		return nil, fmt.Errorf("%w: unsupported login_type %q", ErrInvalidConfig, opts.LoginType)
	}

	if err := ValidateConfig(map[string]string{
		"type":           opts.Type,
		"login_type":     opts.LoginType,
		"username":       opts.Username,
		"password":       opts.Password,
		"access_token":   opts.AccessToken,
		"refresh_token":  opts.RefreshToken,
		"session_key":    opts.SessionKey,
		"session_secret": opts.SessionSecret,
	}); err != nil {
		return nil, err
	}
	hasSession := strings.TrimSpace(opts.SessionKey) != "" && strings.TrimSpace(opts.SessionSecret) != ""

	rootID := strings.TrimSpace(opts.RootFolderID)
	if spaceType == TypeFamily {
		if rootID == DefaultPersonalRootID {
			rootID = DefaultFamilyRootID
		}
	} else {
		if rootID == "" {
			rootID = DefaultPersonalRootID
		}
	}

	conc := opts.UploadConcurrency
	if conc <= 0 {
		conc = DefaultUploadConcurrency
	}
	if conc > MaxUploadConcurrency {
		conc = MaxUploadConcurrency
	}

	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = DefaultUserAgent
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		var err error
		httpClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
		if err != nil {
			return nil, fmt.Errorf("cloud189: create http client: %w", err)
		}
	}

	// Build a streaming client with no overall request timeout that preserves Range/User-Agent across redirects.
	streamCloned := *httpClient
	streamCloned.Timeout = 0
	streamCloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 {
			prev := via[len(via)-1]
			if rng := prev.Header.Get("Range"); rng != "" && req.Header.Get("Range") == "" {
				req.Header.Set("Range", rng)
			}
			if prevUA := prev.Header.Get("User-Agent"); prevUA != "" && req.Header.Get("User-Agent") == "" {
				req.Header.Set("User-Agent", prevUA)
			}
		}
		return nil
	}

	noRedirectCloned := *httpClient
	noRedirectCloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	pacer := opts.Pacer
	qps := opts.RateLimitQPS
	if pacer == nil {
		baseQPS := qps
		if baseQPS <= 0 {
			baseQPS = provider.DefaultCapabilities(provider.DriverCloud189).DefaultQPS
		}
		pacer = provider.NewAdaptivePacer(baseQPS, 0)
	}

	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = DefaultAPIBaseURL
	}
	authBase := strings.TrimRight(strings.TrimSpace(opts.AuthBaseURL), "/")
	webBase := DefaultWebBaseURL
	if authBase == "" {
		authBase = DefaultAuthBaseURL
	} else {
		// When tests override AuthBaseURL, unifyLoginForPC also routes to the test auth server.
		webBase = authBase
	}
	uploadBase := strings.TrimRight(strings.TrimSpace(opts.UploadBaseURL), "/")
	if uploadBase == "" {
		uploadBase = DefaultUploadBaseURL
	}

	c := &Client{
		loginType:          loginType,
		username:           strings.TrimSpace(opts.Username),
		password:           opts.Password,
		validateCode:       strings.TrimSpace(opts.ValidateCode),
		smsCode:            strings.TrimSpace(opts.SmsCode),
		clientSn:           strings.TrimSpace(opts.ClientSn),
		jgOpenID:           strings.TrimSpace(opts.JgOpenId),
		spaceType:          spaceType,
		rootFolderID:       rootID,
		rapidUpload:        opts.RapidUpload,
		familyTransfer:     opts.FamilyTransfer,
		uploadConcurrency:  conc,
		userAgent:          ua,
		rateLimitQPS:       qps,
		pageSize:           DefaultPageSize,
		batchPollInterval:  DefaultBatchPollInterval,
		apiBaseURL:         apiBase,
		authBaseURL:        authBase,
		webBaseURL:         webBase,
		uploadBaseURL:      uploadBase,
		httpClient:         httpClient,
		streamClient:       &streamCloned,
		noRedirectClient:   &noRedirectCloned,
		pacer:              pacer,
		onCredentialUpdate: opts.OnCredentialUpdate,
		accessToken:        strings.TrimSpace(opts.AccessToken),
		refreshToken:       strings.TrimSpace(opts.RefreshToken),
		deviceID:           strings.TrimSpace(opts.DeviceID),
		userFinger:         strings.TrimSpace(opts.UserFinger),
		familyID:           strings.TrimSpace(opts.FamilyID),
		cache:              newDirCache(rootID, DefaultCacheTTL),
	}

	if hasSession {
		if spaceType == TypeFamily {
			c.familySessionKey = strings.TrimSpace(opts.SessionKey)
			c.familySessionSecret = strings.TrimSpace(opts.SessionSecret)
		} else {
			c.sessionKey = strings.TrimSpace(opts.SessionKey)
			c.sessionSecret = strings.TrimSpace(opts.SessionSecret)
		}
	}

	if c.userFinger == "" {
		c.userFinger = newUserFinger()
		if c.onCredentialUpdate != nil {
			if err := c.onCredentialUpdate(map[string]string{"user_finger": c.userFinger}); err != nil {
				return nil, fmt.Errorf("cloud189: persist user_finger: %w", err)
			}
		}
	}

	return c, nil
}

func (c *Client) isFamily() bool {
	return c.spaceType == TypeFamily
}

// Pacer returns the shared account-level AdaptivePacer.
func (c *Client) Pacer() *provider.AdaptivePacer {
	return c.pacer
}

// Close releases idle HTTP connections held by the client.
func (c *Client) Close() error {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	if c.streamClient != nil {
		c.streamClient.CloseIdleConnections()
	}
	if c.noRedirectClient != nil {
		c.noRedirectClient.CloseIdleConnections()
	}
	return nil
}

// Verify authenticates or refreshes the session, verifies root folder accessibility,
// queries account capacity information, and returns the latest persistable credentials.
func (c *Client) Verify(ctx context.Context) (*VerifyResult, error) {
	if err := c.ensureReady(ctx); err != nil {
		return nil, mapError(err)
	}

	var capInfo capacityResp
	if err := c.doSignedRequest(ctx, http.MethodGet, c.apiBaseURL+"/portal/getUserSizeInfo.action", nil, nil, nil, &capInfo, false); err != nil {
		return nil, mapError(err)
	}

	// Verify root folder accessibility with a lightweight 1-item page query.
	if _, err := c.getFilesWithPage(ctx, c.rootFolderID, c.isFamily(), 1, 1); err != nil {
		return nil, mapError(err)
	}

	res := &VerifyResult{
		Account:      capInfo.Account,
		LoginName:    c.getLoginName(),
		Type:         c.spaceType,
		FamilyID:     c.getFamilyIDValue(),
		RootFolderID: c.rootFolderID,
		Credentials:  c.Credentials(),
	}
	if c.isFamily() {
		res.TotalSpace = capInfo.FamilyCapacityInfo.TotalSize
		res.UsedSpace = capInfo.FamilyCapacityInfo.UsedSize
		res.FreeSpace = capInfo.FamilyCapacityInfo.FreeSize
	} else {
		res.TotalSpace = capInfo.CloudCapacityInfo.TotalSize
		res.UsedSpace = capInfo.CloudCapacityInfo.UsedSize
		res.FreeSpace = capInfo.CloudCapacityInfo.FreeSize
	}
	if res.FreeSpace == 0 && res.TotalSpace > res.UsedSpace {
		res.FreeSpace = res.TotalSpace - res.UsedSpace
	}
	return res, nil
}

// TestConnection implements provider.Backend by verifying session, capacity, and root folder access.
func (c *Client) TestConnection(ctx context.Context) error {
	_, err := c.Verify(ctx)
	return err
}

// doSignedRequest signs and executes a 189PC API call, automatically refreshing
// the session and retrying once on session expiration errors.
func (c *Client) doSignedRequest(
	ctx context.Context,
	method string,
	endpointURL string,
	query map[string]string,
	formData map[string]string,
	encParams params,
	respOut any,
	isFamily bool,
) error {
	if err := c.ensureSession(ctx); err != nil {
		return mapError(err)
	}

	usedSessionKey, err := c.doSignedRequestOnce(ctx, method, endpointURL, query, formData, encParams, respOut, isFamily)
	if err == nil {
		return nil
	}

	if isSessionExpiredError(err) {
		if refreshErr := c.refreshSessionOnAuthError(ctx, usedSessionKey); refreshErr != nil {
			return mapError(refreshErr)
		}
		_, err = c.doSignedRequestOnce(ctx, method, endpointURL, query, formData, encParams, respOut, isFamily)
	}
	return mapError(err)
}

func (c *Client) doSignedRequestOnce(
	ctx context.Context,
	method string,
	endpointURL string,
	query map[string]string,
	formData map[string]string,
	encParams params,
	respOut any,
	isFamily bool,
) (string, error) {
	if err := c.pacer.Wait(ctx); err != nil {
		return "", err
	}

	sessionKey, sessionSecret := c.activeSession(isFamily)
	if sessionKey == "" || sessionSecret == "" {
		return "", fmt.Errorf("%w: missing active session credentials", provider.ErrAuthExpired)
	}

	u, err := url.Parse(endpointURL)
	if err != nil {
		return sessionKey, fmt.Errorf("cloud189: parse endpoint URL %q: %w", endpointURL, err)
	}

	q := u.Query()
	for k, v := range clientSuffix() {
		q.Set(k, v)
	}
	for k, v := range query {
		q.Set(k, v)
	}

	var encParamsHex string
	if len(encParams) > 0 {
		if len(sessionSecret) < 16 {
			return sessionKey, fmt.Errorf("%w: sessionSecret too short for AES-128 encryption", provider.ErrAuthExpired)
		}
		encParamsHex, err = aesECBEncrypt(encParams.Encode(), sessionSecret[:16])
		if err != nil {
			return sessionKey, err
		}
		q.Set("params", encParamsHex)
	}
	u.RawQuery = q.Encode()

	var bodyReader io.Reader
	if len(formData) > 0 {
		vals := url.Values{}
		for k, v := range formData {
			vals.Set(k, v)
		}
		bodyReader = strings.NewReader(vals.Encode())
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), bodyReader)
	if err != nil {
		return sessionKey, err
	}

	dateGMT := httpDateNow()
	sig := signatureOfHmac(sessionSecret, sessionKey, method, endpointURL, dateGMT, encParamsHex)

	req.Header.Set("Accept", "application/json;charset=UTF-8")
	req.Header.Set("Referer", DefaultWebBaseURL)
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Date", dateGMT)
	req.Header.Set("SessionKey", sessionKey)
	req.Header.Set("X-Request-ID", newUUIDv4())
	req.Header.Set("Signature", sig)
	if len(formData) > 0 {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return sessionKey, err
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return sessionKey, err
	}

	if apiErr := parseAPIError(resp.StatusCode, resp.Header, rawBody); apiErr != nil {
		if isRateLimitError(apiErr) {
			c.pacer.OnRateLimit(apiErr.RetryAfter)
			return sessionKey, &provider.RateLimitError{
				RetryAfter: apiErr.RetryAfter,
				Message:    apiErr.Error(),
			}
		}
		return sessionKey, apiErr
	}

	c.pacer.OnSuccess()

	if respOut != nil && len(bytes.TrimSpace(rawBody)) > 0 {
		trimmed := bytes.TrimSpace(rawBody)
		if trimmed[0] == '<' {
			if err := xml.Unmarshal(trimmed, respOut); err != nil {
				return sessionKey, fmt.Errorf("cloud189: decode XML response from %s: %w", u.Path, err)
			}
		} else {
			if err := json.Unmarshal(trimmed, respOut); err != nil {
				return sessionKey, fmt.Errorf("cloud189: decode JSON response from %s: %w", u.Path, err)
			}
		}
	}

	return sessionKey, nil
}

// --- Error parsing and sentinel classification ---

func parseAPIError(statusCode int, headers http.Header, body []byte) *RespErr {
	trimmed := bytes.TrimSpace(body)
	var apiErr RespErr
	apiErr.HTTPStatus = statusCode
	apiErr.RetryAfter = parseRetryAfterHeader(headers.Get("Retry-After"))

	if len(trimmed) > 0 {
		if trimmed[0] == '{' {
			_ = json.Unmarshal(trimmed, &apiErr)
		} else if trimmed[0] == '<' {
			_ = xml.Unmarshal(trimmed, &apiErr)
		}
	}

	// Detect plain-text session expiration markers used by 189PC servers.
	if !apiErr.HasError() && len(trimmed) > 0 {
		bodyStr := string(trimmed)
		if strings.Contains(bodyStr, "userSessionBO is null") {
			apiErr.Code = "InvalidSessionKey"
			apiErr.Message = "userSessionBO is null"
		} else if strings.Contains(bodyStr, "InvalidSessionKey") {
			apiErr.Code = "InvalidSessionKey"
			apiErr.Message = bodyStr
		}
	}

	if apiErr.HasError() || statusCode >= 400 {
		return &apiErr
	}
	return nil
}

func parseRetryAfterHeader(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(s); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func isSessionExpiredError(err error) bool {
	if err == nil {
		return false
	}
	var respErr *RespErr
	if !errors.As(err, &respErr) {
		return false
	}
	if respErr.HTTPStatus == http.StatusUnauthorized {
		return true
	}
	text := respErr.combinedText()
	for _, marker := range []string{
		"invalidsessionkey",
		"userinvalidopentoken",
		"usersessionbo is null",
		"invalidaccesstoken",
		"sessionexpired",
		"notlogin",
		"loginexpired",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func isRateLimitError(respErr *RespErr) bool {
	if respErr == nil {
		return false
	}
	if respErr.HTTPStatus == http.StatusTooManyRequests {
		return true
	}
	if strings.TrimSpace(respErr.ResCodeString()) == "429" || strings.TrimSpace(respErr.Code) == "429" {
		return true
	}
	text := respErr.combinedText()
	for _, marker := range []string{
		"userdayflowoverlimited",
		"flow is out",
		"ratelimit",
		"toomanyrequests",
		"requestlimit",
		"freqlimit",
		"operationtoofrequent",
		"systembusy",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func isNotFoundError(respErr *RespErr) bool {
	if respErr == nil {
		return false
	}
	if respErr.HTTPStatus == http.StatusNotFound {
		return true
	}
	text := respErr.combinedText()
	for _, marker := range []string{
		"filenotfound",
		"foldernotfound",
		"infonotfound",
		"objectnotfound",
		"filenotexist",
		"foldernotexist",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func isAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}
	var respErr *RespErr
	if !errors.As(err, &respErr) {
		return false
	}
	text := respErr.combinedText()
	return strings.Contains(text, "alreadyexists") || strings.Contains(text, "already exist")
}

func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, provider.ErrNotFound) ||
		errors.Is(err, provider.ErrAuthExpired) ||
		errors.Is(err, provider.ErrRateLimited) ||
		errors.Is(err, provider.ErrCursorExpired) ||
		errors.Is(err, provider.ErrUnsupported) {
		return err
	}
	var respErr *RespErr
	if errors.As(err, &respErr) {
		if isSessionExpiredError(respErr) {
			return fmt.Errorf("%w: %w", provider.ErrAuthExpired, err)
		}
		if isRateLimitError(respErr) {
			return &provider.RateLimitError{
				RetryAfter: respErr.RetryAfter,
				Message:    respErr.Error(),
			}
		}
		if isNotFoundError(respErr) {
			return fmt.Errorf("%w: %w", provider.ErrNotFound, err)
		}
	}
	return err
}
