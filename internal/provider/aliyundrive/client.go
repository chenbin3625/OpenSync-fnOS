package aliyundrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// Client is a pure-Go AliyunDrive OpenAPI client implementing provider.Backend.
type Client struct {
	driveType          string
	rootFolderID       string
	removeWay          string
	rapidUpload        bool
	internalUpload     bool
	uploadConcurrency  int
	rateLimitQPS       float64
	userAgent          string
	apiBaseURL         string
	oauthBaseURL       string
	oauthTokenURL      string
	clientID           string
	clientSecret       string
	onCredentialUpdate func(changes map[string]string)

	// Configurable tuning fields (overridable in unit tests).
	uploadPartSize  int64
	uploadURLExpiry time.Duration

	httpClient   *http.Client
	streamClient *http.Client
	pacer        *provider.AdaptivePacer

	tokenMu        sync.RWMutex
	accessToken    string
	refreshToken   string
	tokenExpiresAt time.Time
	refreshMu      sync.Mutex

	driveMu     sync.RWMutex
	driveID     string
	driveInitMu sync.Mutex

	cache   *dirCache
	mkdirMu sync.Mutex
}

// NewClient creates a new AliyunDrive OpenAPI backend client.
func NewClient(opts provider.AliyunDriveOptions) (*Client, error) {
	driveType, err := normalizeDriveType(opts.DriveType)
	if err != nil {
		return nil, err
	}
	removeWay, err := normalizeRemoveWay(opts.RemoveWay)
	if err != nil {
		return nil, err
	}

	rootFolderID := strings.TrimSpace(opts.RootFolderID)
	if rootFolderID == "" {
		rootFolderID = DefaultRootFolderID
	}

	clientID := strings.TrimSpace(opts.ClientID)
	clientSecret := strings.TrimSpace(opts.ClientSecret)
	accessToken := strings.TrimSpace(opts.AccessToken)
	refreshToken := strings.TrimSpace(opts.RefreshToken)
	oauthTokenURL := strings.TrimSpace(opts.OAuthTokenURL)

	if err := validateCredentials(accessToken, refreshToken, clientID, clientSecret, oauthTokenURL); err != nil {
		return nil, err
	}
	if oauthTokenURL != "" {
		if err := validateHTTPURL(oauthTokenURL, "oauth_token_url"); err != nil {
			return nil, err
		}
	}

	apiBaseURL := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBaseURL == "" {
		apiBaseURL = DefaultAPIBaseURL
	}
	oauthBaseURL := strings.TrimRight(strings.TrimSpace(opts.OAuthBaseURL), "/")
	if oauthBaseURL == "" {
		if strings.TrimSpace(opts.APIBaseURL) != "" {
			oauthBaseURL = apiBaseURL
		} else {
			oauthBaseURL = DefaultOAuthBaseURL
		}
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

	httpClient := opts.HTTPClient
	var streamClient *http.Client
	if httpClient == nil {
		httpClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
		if err != nil {
			return nil, fmt.Errorf("configure aliyundrive http client: %w", err)
		}
		streamClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 0)
		if err != nil {
			return nil, fmt.Errorf("configure aliyundrive stream client: %w", err)
		}
	} else {
		cloned := *httpClient
		cloned.Timeout = 0
		streamClient = &cloned
	}

	pacer := opts.Pacer
	if pacer == nil && opts.RateLimitQPS > 0 {
		pacer = provider.NewAdaptivePacer(opts.RateLimitQPS, 0)
	}

	return &Client{
		driveType:          driveType,
		driveID:            strings.TrimSpace(opts.DriveID),
		rootFolderID:       rootFolderID,
		removeWay:          removeWay,
		rapidUpload:        opts.RapidUpload,
		internalUpload:     opts.InternalUpload,
		uploadConcurrency:  conc,
		rateLimitQPS:       opts.RateLimitQPS,
		userAgent:          ua,
		apiBaseURL:         apiBaseURL,
		oauthBaseURL:       oauthBaseURL,
		oauthTokenURL:      oauthTokenURL,
		clientID:           clientID,
		clientSecret:       clientSecret,
		accessToken:        accessToken,
		refreshToken:       refreshToken,
		tokenExpiresAt:     opts.TokenExpiresAt,
		onCredentialUpdate: opts.OnCredentialUpdate,
		uploadPartSize:     DefaultPartSize,
		uploadURLExpiry:    DefaultUploadURLExpiry,
		httpClient:         httpClient,
		streamClient:       streamClient,
		pacer:              pacer,
		cache:              newDirCache(rootFolderID, DefaultCacheTTL),
	}, nil
}

// Pacer returns the AdaptivePacer associated with this client, if any.
func (c *Client) Pacer() *provider.AdaptivePacer {
	return c.pacer
}

func (c *Client) waitPacer(ctx context.Context) error {
	if c.pacer == nil {
		return nil
	}
	return c.pacer.Wait(ctx)
}

func (c *Client) recordRateLimit(retryAfter time.Duration) {
	if c.pacer != nil {
		c.pacer.OnRateLimit(retryAfter)
	}
}

func (c *Client) recordSuccess() {
	if c.pacer != nil {
		c.pacer.OnSuccess()
	}
}

// Capabilities implements provider.Backend.
func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverAliyunDrive)
	if c.rateLimitQPS > 0 {
		caps.DefaultQPS = c.rateLimitQPS
	}
	return caps
}

// DeltaList implements provider.Backend (AliyunDrive OpenAPI has no delta cursor).
func (c *Client) DeltaList(ctx context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

// Close implements provider.Backend by releasing idle HTTP connections.
func (c *Client) Close() error {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	if c.streamClient != nil {
		c.streamClient.CloseIdleConnections()
	}
	return nil
}

// Verify refreshes/validates the AccessToken, resolves drive_id and user info
// via /adrive/v1.0/user/getDriveInfo, verifies the root folder is accessible,
// and returns the latest persistable credentials map.
func (c *Client) Verify(ctx context.Context) (*VerifyResult, error) {
	if _, err := c.getAccessToken(ctx, false, ""); err != nil {
		return nil, mapError(err)
	}

	info, err := c.fetchDriveInfo(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	resolvedDriveID := c.selectDriveID(info)
	c.driveMu.Lock()
	if c.driveID == "" {
		c.driveID = resolvedDriveID
	}
	activeDriveID := c.driveID
	c.driveMu.Unlock()

	if activeDriveID == "" {
		return nil, fmt.Errorf("aliyundrive getDriveInfo returned empty drive_id for drive_type %q", c.driveType)
	}
	if resolvedDriveID != "" && activeDriveID == resolvedDriveID {
		c.notifyCredentialUpdate(map[string]string{"drive_id": activeDriveID})
	}

	// Confirm the configured root folder is accessible.
	var listResp listFilesResp
	if err := c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/openFile/list", map[string]any{
		"drive_id":       activeDriveID,
		"parent_file_id": c.rootFolderID,
		"limit":          1,
	}, &listResp); err != nil {
		return nil, mapError(err)
	}

	userName := strings.TrimSpace(info.UserName)
	if userName == "" {
		userName = strings.TrimSpace(info.Name)
	}
	nickName := strings.TrimSpace(info.NickName)
	if nickName == "" {
		nickName = userName
	}

	return &VerifyResult{
		UserID:          strings.TrimSpace(info.UserID),
		UserName:        userName,
		NickName:        nickName,
		DriveType:       c.driveType,
		DriveID:         activeDriveID,
		DefaultDriveID:  strings.TrimSpace(info.DefaultDriveID),
		ResourceDriveID: strings.TrimSpace(info.ResourceDriveID),
		BackupDriveID:   strings.TrimSpace(info.BackupDriveID),
		Credentials:     c.currentCredentialsSnapshot(),
	}, nil
}

// TestConnection implements provider.Backend by verifying credentials, drive info,
// and root folder accessibility.
func (c *Client) TestConnection(ctx context.Context) error {
	_, err := c.Verify(ctx)
	return err
}

// doAPI executes an authenticated AliyunDrive OpenAPI JSON request.
// It paces requests through c.pacer, classifies errors, and automatically
// refreshes the access token and retries once on AccessTokenInvalid /
// AccessTokenExpired / HTTP 401.
func (c *Client) doAPI(ctx context.Context, method, apiPath string, body any, out any) error {
	refreshed := false
	for {
		tok, err := c.getAccessToken(ctx, false, "")
		if err != nil {
			return err
		}
		err = c.doAPIOnce(ctx, method, apiPath, body, out, tok)
		if err == nil {
			return nil
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			if apiErr.isAccessTokenError() {
				if !refreshed && c.canRefreshToken() {
					refreshed = true
					if _, rErr := c.getAccessToken(ctx, true, tok); rErr != nil {
						return rErr
					}
					continue
				}
				return fmt.Errorf("%w: %w", provider.ErrAuthExpired, apiErr)
			}
			if apiErr.isRateLimitError() {
				c.recordRateLimit(apiErr.RetryAfter)
				return &provider.RateLimitError{
					RetryAfter: apiErr.RetryAfter,
					Message:    apiErr.Error(),
				}
			}
		}
		return err
	}
}

func (c *Client) doAPIOnce(ctx context.Context, method, apiPath string, body any, out any, accessToken string) error {
	if err := c.waitPacer(ctx); err != nil {
		return err
	}

	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(raw)
	}

	fullURL := c.apiBaseURL + apiPath
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}

	var errPayload apiErrResp
	if len(rawResp) > 0 {
		_ = json.Unmarshal(rawResp, &errPayload)
	}
	errCode := strings.TrimSpace(errPayload.Code)
	errMsg := strings.TrimSpace(errPayload.Message)
	if errCode == "" && errPayload.Error != "" {
		errCode = strings.TrimSpace(errPayload.Error)
	}
	if errMsg == "" && errPayload.ErrorDescription != "" {
		errMsg = strings.TrimSpace(errPayload.ErrorDescription)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || errCode != "" {
		if errMsg == "" {
			errMsg = strings.TrimSpace(string(rawResp))
		}
		return &APIError{
			HTTPStatus: resp.StatusCode,
			Code:       errCode,
			Message:    errMsg,
			RetryAfter: retryAfter,
			Endpoint:   apiPath,
		}
	}

	c.recordSuccess()

	if out != nil && len(rawResp) > 0 {
		if err := json.Unmarshal(rawResp, out); err != nil {
			return fmt.Errorf("decode aliyundrive response from %s: %w", apiPath, err)
		}
	}
	return nil
}
