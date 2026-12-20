package provider

import (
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

	"github.com/rclone/rclone/backend/onedrive"
)

var (
	oauthTokenEndpointMu          sync.RWMutex
	oneDriveTokenEndpointOverride string
	gdriveTokenEndpointOverride   string
	dropboxTokenEndpointOverride  string
	huaweiTokenEndpointOverride   string
	aliyunTokenEndpointOverride   string
	baiduPanTokenEndpointOverride string
)

// SetOAuthTokenEndpointOverrides overrides the OneDrive and Google Drive OAuth token
// token endpoints (intended for tests) and returns a restore callback.
// Empty strings leave the production Microsoft/Google endpoints active.
func SetOAuthTokenEndpointOverrides(oneDriveEndpoint, gdriveEndpoint string) func() {
	oauthTokenEndpointMu.Lock()
	prevOD := oneDriveTokenEndpointOverride
	prevGD := gdriveTokenEndpointOverride
	oneDriveTokenEndpointOverride = strings.TrimSpace(oneDriveEndpoint)
	gdriveTokenEndpointOverride = strings.TrimSpace(gdriveEndpoint)
	oauthTokenEndpointMu.Unlock()

	return func() {
		oauthTokenEndpointMu.Lock()
		oneDriveTokenEndpointOverride = prevOD
		gdriveTokenEndpointOverride = prevGD
		oauthTokenEndpointMu.Unlock()
	}
}

// SetAdditionalOAuthTokenEndpointOverrides overrides the Dropbox and Huawei
// OAuth token endpoints (intended for tests) and returns a restore callback.
func SetAdditionalOAuthTokenEndpointOverrides(dropboxEndpoint, huaweiEndpoint string) func() {
	oauthTokenEndpointMu.Lock()
	prevDropbox := dropboxTokenEndpointOverride
	prevHuawei := huaweiTokenEndpointOverride
	dropboxTokenEndpointOverride = strings.TrimSpace(dropboxEndpoint)
	huaweiTokenEndpointOverride = strings.TrimSpace(huaweiEndpoint)
	oauthTokenEndpointMu.Unlock()

	return func() {
		oauthTokenEndpointMu.Lock()
		dropboxTokenEndpointOverride = prevDropbox
		huaweiTokenEndpointOverride = prevHuawei
		oauthTokenEndpointMu.Unlock()
	}
}

// SetCloudOAuthTokenEndpointOverrides overrides the Aliyun Drive and Baidu Pan
// OAuth token endpoints (intended for tests) and returns a restore callback.
func SetCloudOAuthTokenEndpointOverrides(aliyunEndpoint, baiduEndpoint string) func() {
	oauthTokenEndpointMu.Lock()
	prevAliyun := aliyunTokenEndpointOverride
	prevBaidu := baiduPanTokenEndpointOverride
	aliyunTokenEndpointOverride = strings.TrimSpace(aliyunEndpoint)
	baiduPanTokenEndpointOverride = strings.TrimSpace(baiduEndpoint)
	oauthTokenEndpointMu.Unlock()

	return func() {
		oauthTokenEndpointMu.Lock()
		aliyunTokenEndpointOverride = prevAliyun
		baiduPanTokenEndpointOverride = prevBaidu
		oauthTokenEndpointMu.Unlock()
	}
}

func resolveDropboxTokenEndpoint() string {
	oauthTokenEndpointMu.RLock()
	override := dropboxTokenEndpointOverride
	oauthTokenEndpointMu.RUnlock()
	if override != "" {
		return override
	}
	return DropboxTokenEndpoint
}

func resolveHuaweiDriveTokenEndpoint() string {
	oauthTokenEndpointMu.RLock()
	override := huaweiTokenEndpointOverride
	oauthTokenEndpointMu.RUnlock()
	if override != "" {
		return override
	}
	return huaweiDriveTokenURL
}

func resolveAliyunDriveTokenEndpoint() string {
	oauthTokenEndpointMu.RLock()
	override := aliyunTokenEndpointOverride
	oauthTokenEndpointMu.RUnlock()
	if override != "" {
		return override
	}
	return AliyunDriveTokenEndpoint
}

func resolveBaiduPanTokenEndpoint() string {
	oauthTokenEndpointMu.RLock()
	override := baiduPanTokenEndpointOverride
	oauthTokenEndpointMu.RUnlock()
	if override != "" {
		return override
	}
	return BaiduPanTokenEndpoint
}

func normalizeOAuthToken(tok *OAuthToken, now time.Time) {
	if tok == nil {
		return
	}
	if strings.TrimSpace(tok.TokenType) == "" {
		tok.TokenType = "Bearer"
	}
	if tok.Expiry.IsZero() {
		if tok.ExpiresIn > 0 {
			tok.Expiry = now.Add(time.Duration(tok.ExpiresIn) * time.Second)
		} else {
			// Avoid treating an opaque access token as valid forever when the
			// provider omits expires_in. A conservative one-hour window lets
			// the backend refresh proactively.
			tok.Expiry = now.Add(time.Hour)
		}
	}
}

func resolveOneDriveTokenEndpoint(region, tenant string) (string, error) {
	oauthTokenEndpointMu.RLock()
	override := oneDriveTokenEndpointOverride
	oauthTokenEndpointMu.RUnlock()
	if override != "" {
		return override, nil
	}

	authBase, err := OneDriveAuthBaseURL(region)
	if err != nil {
		return "", err
	}
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		tenant = "common"
	}
	return authBase + "/" + url.PathEscape(tenant) + "/oauth2/v2.0/token", nil
}

func resolveGDriveTokenEndpoint() string {
	oauthTokenEndpointMu.RLock()
	override := gdriveTokenEndpointOverride
	oauthTokenEndpointMu.RUnlock()
	if override != "" {
		return override
	}
	return GDriveTokenEndpoint
}

// RefreshOneDriveToken exchanges a Microsoft Identity Platform refresh_token for a new OAuthToken.
// It preserves refreshToken if Microsoft does not issue a rotated refresh_token, computes Expiry from
// expires_in, and wraps ErrAuthExpired on invalid_grant, interaction_required, or HTTP 400/401 auth errors.
func RefreshOneDriveToken(
	ctx context.Context,
	client *http.Client,
	region, tenant, clientID, clientSecret, refreshToken string,
) (*OAuthToken, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil, fmt.Errorf("%w: onedrive refresh_token must not be empty", ErrAuthExpired)
	}
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	useRcloneClient := clientID == ""
	if useRcloneClient {
		id, secret := onedrive.DefaultOAuthCredentials()
		clientID = id
		if clientSecret == "" {
			clientSecret = secret
		}
	}

	endpoint, err := resolveOneDriveTokenEndpoint(region, tenant)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = http.DefaultClient
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	if clientID != "" {
		form.Set("client_id", clientID)
	}
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	form.Set("refresh_token", refreshToken)
	if !useRcloneClient {
		form.Set("scope", OneDriveDefaultScope)
	}

	return postOAuthTokenRefresh(ctx, client, endpoint, form, refreshToken, "onedrive")
}

// RefreshGDriveToken exchanges a Google OAuth 2.0 refresh_token for a new OAuthToken.
// It preserves refreshToken when Google omits a rotated refresh_token, computes Expiry from
// expires_in, and wraps ErrAuthExpired on invalid_grant or HTTP 400/401 auth errors.
func RefreshGDriveToken(
	ctx context.Context,
	client *http.Client,
	clientID, clientSecret, refreshToken string,
) (*OAuthToken, error) {
	return refreshGDriveToken(ctx, client, resolveGDriveTokenEndpoint(), clientID, clientSecret, refreshToken)
}

func refreshGDriveToken(
	ctx context.Context,
	client *http.Client,
	endpoint, clientID, clientSecret, refreshToken string,
) (*OAuthToken, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil, fmt.Errorf("%w: gdrive refresh_token must not be empty", ErrAuthExpired)
	}
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)

	if client == nil {
		client = http.DefaultClient
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	if clientID != "" {
		form.Set("client_id", clientID)
	}
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	form.Set("refresh_token", refreshToken)

	return postOAuthTokenRefresh(ctx, client, endpoint, form, refreshToken, "gdrive")
}

func postOAuthForm(
	ctx context.Context,
	client *http.Client,
	endpoint string,
	form url.Values,
	providerName string,
	operation string,
) (int, *http.Response, []byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("build %s %s request: %w", providerName, operation, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("execute %s %s: %w", providerName, operation, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return resp.StatusCode, resp, nil, &RateLimitError{
			RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			Message:    providerName + " " + operation + " HTTP 429",
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, resp, nil, fmt.Errorf("read %s %s response: %w", providerName, operation, err)
	}
	return resp.StatusCode, resp, body, nil
}

func postOAuthTokenRefresh(
	ctx context.Context,
	client *http.Client,
	endpoint string,
	form url.Values,
	origRefreshToken string,
	providerName string,
) (*OAuthToken, error) {
	status, resp, body, err := postOAuthForm(ctx, client, endpoint, form, providerName, "token refresh")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, classifyOAuthTokenEndpointError(resp, body, providerName, "token refresh")
	}

	var tok OAuthToken
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("decode %s token refresh response: %w", providerName, err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, fmt.Errorf("%s token refresh response missing access_token", providerName)
	}
	if strings.TrimSpace(tok.RefreshToken) == "" {
		tok.RefreshToken = origRefreshToken
	}
	if tok.ExpiresIn > 0 {
		tok.Expiry = time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second)
	}
	normalizeOAuthToken(&tok, time.Now().UTC())
	return &tok, nil
}

func classifyOAuthTokenEndpointError(resp *http.Response, body []byte, providerName, operation string) error {
	var errBody oauthErrorPayload
	_ = json.Unmarshal(body, &errBody)

	errCode := strings.ToLower(strings.TrimSpace(errBody.Error))
	errDesc := strings.TrimSpace(errBody.ErrorDescription)

	if resp.StatusCode == http.StatusTooManyRequests {
		msg := errDesc
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		return &RateLimitError{
			RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			Message:    fmt.Sprintf("%s %s HTTP 429: %s", providerName, operation, msg),
		}
	}

	isAuthError := resp.StatusCode == http.StatusUnauthorized ||
		errCode == "invalid_grant" ||
		errCode == "interaction_required" ||
		errCode == "consent_required" ||
		errCode == "login_required" ||
		errCode == "invalid_token" ||
		errCode == "invalid_client" ||
		errCode == "unauthorized_client" ||
		errCode == "access_denied" ||
		(resp.StatusCode == http.StatusBadRequest && errCode != "temporarily_unavailable" && errCode != "server_error")

	if isAuthError {
		if errCode != "" && errDesc != "" {
			return fmt.Errorf("%w: %s %s failed (%d %s): %s", ErrAuthExpired, providerName, operation, resp.StatusCode, errCode, errDesc)
		}
		if errCode != "" {
			return fmt.Errorf("%w: %s %s failed (%d %s)", ErrAuthExpired, providerName, operation, resp.StatusCode, errCode)
		}
		return fmt.Errorf("%w: %s %s failed with HTTP %d: %s", ErrAuthExpired, providerName, operation, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	if errCode != "" {
		return fmt.Errorf("%s %s failed (%d %s): %s", providerName, operation, resp.StatusCode, errCode, errDesc)
	}
	if len(body) == 0 {
		return errors.New(providerName + " " + operation + " failed with empty HTTP " + fmt.Sprint(resp.StatusCode) + " response")
	}
	return fmt.Errorf("%s %s failed with HTTP %d: %s", providerName, operation, resp.StatusCode, strings.TrimSpace(string(body)))
}
