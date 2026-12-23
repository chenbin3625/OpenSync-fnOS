package baidupan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	stdpath "path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Client is a pure-Go Baidu Netdisk (xpan OpenAPI) storage backend client.
type Client struct {
	clientID             string
	clientSecret         string
	oauthTokenURL        string
	rootPath             string
	downloadAPI          string
	customCrackUA        string
	useDynamicUploadAPI  bool
	customUploadPartSize int64
	uploadConcurrency    int
	userAgent            string
	rateLimitQPS         float64
	listPageTimeout      time.Duration
	pacer                *provider.AdaptivePacer
	onTokenUpdate        func(accessToken, refreshToken string, expiresAt time.Time)
	session              *provider.BaiduPanSession
	skipRefresh          bool

	apiBaseURL         string
	oauthBaseURL       string
	uploadBaseURL      string
	pcsDownloadBaseURL string

	httpClient   *http.Client
	streamClient *http.Client
	ownsHTTP     bool

	vipMu   sync.RWMutex
	vipType int

	cache   *dirCache
	mkdirMu sync.Mutex
}

// NewClient constructs a Baidu Netdisk OpenAPI backend from BaiduPanOptions.
func NewClient(opts provider.BaiduPanOptions) (*Client, error) {
	accessTok := strings.TrimSpace(opts.AccessToken)
	refreshTok := strings.TrimSpace(opts.RefreshToken)
	clientID := strings.TrimSpace(opts.ClientID)
	clientSecret := strings.TrimSpace(opts.ClientSecret)
	oauthTokenURL := strings.TrimSpace(opts.OAuthTokenURL)
	session := opts.Session
	if session != nil {
		token := session.Tokens()
		if accessTok == "" {
			accessTok = strings.TrimSpace(token.AccessToken)
		}
		if refreshTok == "" {
			refreshTok = strings.TrimSpace(token.RefreshToken)
		}
	}

	if accessTok == "" && refreshTok == "" {
		return nil, errors.New("baidupan: access_token or refresh_token is required")
	}
	if accessTok == "" && refreshTok != "" && (clientID == "" || clientSecret == "") && oauthTokenURL == "" {
		return nil, errors.New("baidupan: client_id/client_secret or oauth_token_url is required when access_token is empty")
	}
	if session == nil {
		session = provider.NewBaiduPanSession(provider.OAuthToken{
			AccessToken:  accessTok,
			RefreshToken: refreshTok,
			Expiry:       opts.TokenExpiresAt,
		}, nil)
	}

	rootPath, err := normalizeRootPath(opts.RootPath)
	if err != nil {
		return nil, err
	}

	downloadAPI := strings.ToLower(strings.TrimSpace(opts.DownloadAPI))
	if downloadAPI == "" {
		downloadAPI = DownloadAPIOfficial
	}
	switch downloadAPI {
	case DownloadAPIOfficial, DownloadAPICrack:
	default:
		return nil, fmt.Errorf("baidupan: unsupported download_api %q (expected %q or %q)", opts.DownloadAPI, DownloadAPIOfficial, DownloadAPICrack)
	}

	crackUA := strings.TrimSpace(opts.CustomCrackUA)
	if crackUA == "" {
		crackUA = DefaultCrackUA
	}

	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = DefaultUserAgent
	}

	conc := opts.UploadConcurrency
	if conc <= 0 {
		conc = DefaultUploadConcurrency
	}
	if conc > MaxUploadConcurrency {
		conc = MaxUploadConcurrency
	}

	qps := opts.RateLimitQPS
	if qps <= 0 {
		qps = provider.DefaultCapabilities(provider.DriverBaiduPan).DefaultQPS
	}
	pacer := opts.Pacer
	if pacer == nil {
		pacer = provider.NewAdaptivePacer(qps, 0)
	}

	apiBaseURL := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBaseURL == "" {
		apiBaseURL = DefaultAPIBaseURL
	}

	oauthBaseURL := strings.TrimRight(strings.TrimSpace(opts.OAuthBaseURL), "/")
	if oauthBaseURL == "" {
		oauthBaseURL = DefaultOAuthBaseURL
	}

	uploadAPI := strings.TrimRight(strings.TrimSpace(opts.UploadAPI), "/")
	uploadBaseURL := strings.TrimRight(strings.TrimSpace(opts.UploadBaseURL), "/")
	if uploadBaseURL == "" {
		if uploadAPI != "" {
			uploadBaseURL = uploadAPI
		} else {
			uploadBaseURL = DefaultUploadBaseURL
		}
	}

	pcsDownloadBaseURL := DefaultPCSBaseURL
	if strings.TrimSpace(opts.UploadBaseURL) != "" {
		pcsDownloadBaseURL = uploadBaseURL
	} else if strings.TrimSpace(opts.APIBaseURL) != "" {
		pcsDownloadBaseURL = apiBaseURL
	}

	httpClient := opts.HTTPClient
	ownsHTTP := false
	if httpClient == nil {
		httpClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
		if err != nil {
			return nil, fmt.Errorf("baidupan: configure http client: %w", err)
		}
		ownsHTTP = true
	}

	cloned := *httpClient
	cloned.Timeout = 0
	streamClient := &cloned

	return &Client{
		clientID:             clientID,
		clientSecret:         clientSecret,
		oauthTokenURL:        oauthTokenURL,
		rootPath:             rootPath,
		downloadAPI:          downloadAPI,
		customCrackUA:        crackUA,
		useDynamicUploadAPI:  opts.UseDynamicUploadAPI,
		customUploadPartSize: opts.CustomUploadPartSize,
		uploadConcurrency:    conc,
		userAgent:            ua,
		rateLimitQPS:         qps,
		listPageTimeout:      DefaultListPageTimeout,
		pacer:                pacer,
		onTokenUpdate:        opts.OnTokenUpdate,
		session:              session,
		skipRefresh:          opts.SkipRefresh,
		apiBaseURL:           apiBaseURL,
		oauthBaseURL:         oauthBaseURL,
		uploadBaseURL:        uploadBaseURL,
		pcsDownloadBaseURL:   pcsDownloadBaseURL,
		httpClient:           httpClient,
		streamClient:         streamClient,
		ownsHTTP:             ownsHTTP,
		cache:                newDirCache(DefaultCacheTTL),
	}, nil
}

// Pacer returns the shared account-level AdaptivePacer if configured.
func (c *Client) Pacer() *provider.AdaptivePacer {
	return c.pacer
}

func (c *Client) waitPacer(ctx context.Context) error {
	if c.pacer == nil {
		return ctx.Err()
	}
	return c.pacer.Wait(ctx)
}

func (c *Client) onPacerSuccess() {
	if c.pacer != nil {
		c.pacer.OnSuccess()
	}
}

func (c *Client) recordRateLimit(err error) error {
	if c.pacer == nil {
		return err
	}
	return c.pacer.RecordRateLimit(err)
}

func (c *Client) setVIPType(vipType int) {
	c.vipMu.Lock()
	c.vipType = vipType
	c.vipMu.Unlock()
}

func (c *Client) getVIPType() int {
	c.vipMu.RLock()
	v := c.vipType
	c.vipMu.RUnlock()
	return v
}

// Verify refreshes/validates the OAuth token, fetches Baidu user info & VIP level
// via /rest/2.0/xpan/nas?method=uinfo, and confirms root_path is accessible.
func (c *Client) Verify(ctx context.Context) (*VerifyResult, error) {
	var uinfo userInfoResp
	_, err := c.doXpanGet(ctx, "/rest/2.0/xpan/nas", map[string]string{
		"method": "uinfo",
	}, &uinfo)
	if err != nil {
		return nil, err
	}
	c.setVIPType(uinfo.VIPType)

	// Verify root_path exists and is accessible.
	var probe listResp
	_, err = c.doXpanGet(ctx, "/rest/2.0/xpan/file", map[string]string{
		"method": "list",
		"dir":    c.rootPath,
		"start":  "0",
		"limit":  "1",
		"web":    "web",
	}, &probe)
	if err != nil {
		return nil, err
	}

	accessTok, refreshTok, exp := c.currentTokens()
	return &VerifyResult{
		UK:           uinfo.UK,
		BaiduName:    uinfo.BaiduName,
		NetdiskName:  uinfo.NetdiskName,
		AvatarURL:    uinfo.AvatarURL,
		VIPType:      uinfo.VIPType,
		RootPath:     c.rootPath,
		AccessToken:  accessTok,
		RefreshToken: refreshTok,
		ExpiresAt:    exp,
	}, nil
}

func (c *Client) doXpanGet(ctx context.Context, path string, query map[string]string, out any) ([]byte, error) {
	return c.doAPIRequest(ctx, http.MethodGet, c.apiBaseURL+path, query, nil, out)
}

func (c *Client) doXpanPostForm(ctx context.Context, path string, query map[string]string, form map[string]string, out any) ([]byte, error) {
	return c.doAPIRequest(ctx, http.MethodPost, c.apiBaseURL+path, query, form, out)
}

func (c *Client) doAPIRequest(
	ctx context.Context,
	method string,
	endpoint string,
	query map[string]string,
	form map[string]string,
	out any,
) ([]byte, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.waitPacer(ctx); err != nil {
			return nil, err
		}

		tok, err := c.getAccessToken(ctx)
		if err != nil {
			return nil, err
		}

		u, err := url.Parse(endpoint)
		if err != nil {
			return nil, fmt.Errorf("baidupan: invalid endpoint url: %w", err)
		}
		q := u.Query()
		for k, v := range query {
			q.Set(k, v)
		}
		q.Set("access_token", tok)
		u.RawQuery = q.Encode()

		var bodyReader io.Reader
		if form != nil {
			vals := url.Values{}
			for k, v := range form {
				vals.Set(k, v)
			}
			bodyReader = strings.NewReader(vals.Encode())
		}

		req, err := http.NewRequestWithContext(ctx, method, u.String(), bodyReader)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", c.userAgent)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, wrapHTTPClientError(err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}

		var env baiduErrorEnvelope
		_ = json.Unmarshal(body, &env)

		retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		msg := env.Errmsg
		if msg == "" {
			msg = env.ErrorMsg
		}

		if isAuthErrno(resp.StatusCode, env.Errno, env.ErrorCode) {
			if attempt == 0 && c.canRefresh() {
				if _, rerr := c.refreshAccessToken(ctx, tok); rerr != nil {
					return nil, rerr
				}
				continue
			}
			return nil, mapAPIError(&apiError{
				HTTPStatus: resp.StatusCode,
				Errno:      env.Errno,
				ErrorCode:  env.ErrorCode,
				Message:    msg,
			})
		}

		if isRateLimitErrno(resp.StatusCode, env.Errno, env.ErrorCode) {
			return nil, c.recordRateLimit(mapAPIError(&apiError{
				HTTPStatus: resp.StatusCode,
				Errno:      env.Errno,
				ErrorCode:  env.ErrorCode,
				Message:    msg,
				RetryAfter: retryAfter,
			}))
		}

		if isNotFoundErrno(resp.StatusCode, env.Errno, env.ErrorCode) {
			return nil, mapAPIError(&apiError{
				HTTPStatus: resp.StatusCode,
				Errno:      env.Errno,
				ErrorCode:  env.ErrorCode,
				Message:    msg,
			})
		}

		if env.Errno != 0 || env.ErrorCode != 0 || resp.StatusCode >= 400 {
			if msg == "" && len(body) > 0 && len(body) <= 256 {
				msg = strings.TrimSpace(string(body))
			}
			return nil, &apiError{
				HTTPStatus: resp.StatusCode,
				Errno:      env.Errno,
				ErrorCode:  env.ErrorCode,
				Message:    msg,
				RawBody:    body,
			}
		}

		c.onPacerSuccess()

		if out != nil && len(body) > 0 {
			if err := json.Unmarshal(body, out); err != nil {
				return nil, fmt.Errorf("baidupan: decode response: %w", err)
			}
		}
		return body, nil
	}

	return nil, fmt.Errorf("%w: token refresh retry exhausted", provider.ErrAuthExpired)
}

func (c *Client) listDirAbs(ctx context.Context, absDir string) ([]baiduFile, error) {
	fresh := provider.FreshMetadataRequired(ctx)
	if !fresh {
		if entries, ok := c.cache.getDir(absDir); ok {
			return entries, nil
		}
	}

	// Fresh requests supersede older listings. Invalidation detaches the
	// flight, so a response that predates a mutation cannot repopulate the cache.
	c.cache.mu.Lock()
	if flight := c.cache.inFlight[absDir]; !fresh && flight != nil {
		c.cache.mu.Unlock()
		select {
		case <-flight.done:
			return append([]baiduFile(nil), flight.entries...), flight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	flight := &dirFlight{done: make(chan struct{})}
	c.cache.inFlight[absDir] = flight
	c.cache.mu.Unlock()

	go func() {
		// Each page has its own timeout inside fetchDirAbs, so large directories
		// are not cut off by a single deadline covering the whole listing.
		entries, err := c.fetchDirAbs(context.WithoutCancel(ctx), absDir)
		c.cache.mu.Lock()
		if c.cache.inFlight[absDir] == flight {
			delete(c.cache.inFlight, absDir)
			if err == nil {
				c.cache.setDirLocked(absDir, entries)
			} else if errors.Is(err, provider.ErrNotFound) {
				c.cache.invalidateSubtreeLocked(absDir)
			}
		}
		c.cache.mu.Unlock()
		flight.entries = entries
		flight.err = err
		close(flight.done)
	}()

	select {
	case <-flight.done:
		return append([]baiduFile(nil), flight.entries...), flight.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Client) fetchDirAbs(ctx context.Context, absDir string) ([]baiduFile, error) {
	const maxListPages = 10000
	start := 0
	limit := DefaultListLimit
	pageTimeout := c.listPageTimeout
	if pageTimeout <= 0 {
		pageTimeout = DefaultListPageTimeout
	}
	var all []baiduFile

	for page := 0; page < maxListPages; page++ {
		// Reset the timeout on every page so large directories can finish as
		// long as each individual page responds in time.
		pageCtx, cancel := context.WithTimeout(ctx, pageTimeout)
		var resp listResp
		_, err := c.doXpanGet(pageCtx, "/rest/2.0/xpan/file", map[string]string{
			"method": "list",
			"dir":    absDir,
			"start":  strconv.Itoa(start),
			"limit":  strconv.Itoa(limit),
			"web":    "web",
		}, &resp)
		cancel()
		if err != nil {
			return nil, err
		}
		if len(resp.List) == 0 {
			return all, nil
		}
		all = append(all, resp.List...)
		if len(resp.List) < limit {
			return all, nil
		}
		start += len(resp.List)
	}
	return nil, fmt.Errorf("baidupan: directory %q exceeded maximum page limit (%d)", absDir, maxListPages)
}

func (c *Client) statAbs(ctx context.Context, absPath string) (baiduFile, error) {
	parentAbs, base := splitAbsParentBase(absPath)
	if base == "" {
		return baiduFile{
			Path:           "/",
			ServerFilename: "",
			IsDir:          1,
		}, nil
	}

	if !provider.FreshMetadataRequired(ctx) {
		if f, found, cached := c.cache.getChild(parentAbs, base); cached {
			if !found {
				return baiduFile{}, fmt.Errorf("%w: %s", provider.ErrNotFound, absPath)
			}
			return f, nil
		}
	}

	entries, err := c.listDirAbs(ctx, parentAbs)
	if err != nil {
		return baiduFile{}, err
	}
	for _, f := range entries {
		if fileDisplayName(f) == base {
			return f, nil
		}
	}
	return baiduFile{}, fmt.Errorf("%w: %s", provider.ErrNotFound, absPath)
}

func normalizeRootPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "/" {
		return "/", nil
	}
	if strings.ContainsAny(s, "\\\x00") {
		return "", fmt.Errorf("baidupan: invalid root_path %q", raw)
	}
	trimmed := strings.Trim(s, "/")
	if trimmed == "" {
		return "/", nil
	}
	if !provider.ValidRelativePath(trimmed) {
		return "", fmt.Errorf("baidupan: invalid root_path %q", raw)
	}
	return "/" + trimmed, nil
}

func normalizeRelPath(raw string) (string, error) {
	s := raw
	if s == "" || s == "/" || s == "." {
		return "", nil
	}
	if strings.ContainsAny(s, "\\\x00") {
		return "", fmt.Errorf("baidupan: invalid remote path %q", raw)
	}
	trimmed := strings.Trim(s, "/")
	if trimmed == "" || trimmed == "." {
		return "", nil
	}
	if !provider.ValidRelativePath(trimmed) {
		return "", fmt.Errorf("baidupan: invalid remote path %q", raw)
	}
	return trimmed, nil
}

func (c *Client) toAbsPath(remotePath string) (rel string, abs string, err error) {
	rel, err = normalizeRelPath(remotePath)
	if err != nil {
		return "", "", err
	}
	if rel == "" {
		return "", c.rootPath, nil
	}
	if c.rootPath == "/" {
		return rel, "/" + rel, nil
	}
	return rel, c.rootPath + "/" + rel, nil
}

func splitAbsParentBase(abs string) (parentAbs, base string) {
	cleaned := stdpath.Clean("/" + abs)
	if cleaned == "/" {
		return "/", ""
	}
	parentAbs = stdpath.Dir(cleaned)
	base = stdpath.Base(cleaned)
	return parentAbs, base
}

func fileDisplayName(f baiduFile) string {
	if f.ServerFilename != "" {
		return f.ServerFilename
	}
	if f.Path != "" && f.Path != "/" {
		return stdpath.Base(f.Path)
	}
	return ""
}

func fileModTime(f baiduFile) time.Time {
	switch {
	case f.ServerMtime > 0:
		return time.Unix(f.ServerMtime, 0).UTC()
	case f.Mtime > 0:
		return time.Unix(f.Mtime, 0).UTC()
	case f.LocalMtime > 0:
		return time.Unix(f.LocalMtime, 0).UTC()
	default:
		return time.Time{}
	}
}

func fileToRemoteEntry(f baiduFile, relPath string) provider.RemoteEntry {
	isDir := f.IsDir == 1
	name := fileDisplayName(f)
	if name == "" && relPath != "" {
		name = stdpath.Base(relPath)
	}

	var (
		hashAlgo = provider.HashNone
		hashVal  = ""
		size     = f.Size
	)
	if isDir {
		size = 0
	} else if md5Val := normalizeMD5(f.MD5); md5Val != "" {
		hashAlgo = provider.HashMD5
		hashVal = md5Val
	}

	var remoteID string
	if f.FsID > 0 {
		remoteID = strconv.FormatInt(f.FsID, 10)
	}

	return provider.RemoteEntry{
		RemoteID: remoteID,
		Name:     name,
		RelPath:  relPath,
		IsDir:    isDir,
		Size:     size,
		ModTime:  fileModTime(f),
		HashAlgo: hashAlgo,
		Hash:     hashVal,
	}
}
