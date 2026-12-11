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
	"time"
)

const (
	OneDriveRegionGlobal = "global"
	OneDriveRegionCN     = "cn"

	oneDriveGlobalAuthBase = "https://login.microsoftonline.com"
	oneDriveCNAuthBase     = "https://login.chinacloudapi.cn"

	// OneDriveLoopbackRedirectURI is the standard localhost redirect URI (matching rclone's default)
	// for OneDrive OAuth 2.0 Authorization Code Flow.
	OneDriveLoopbackRedirectURI = "http://localhost:53682/"

	// OneDriveDefaultScope requests read/write OneDrive access, refresh tokens, and basic user profile.
	OneDriveDefaultScope = "Files.ReadWrite.All offline_access User.Read"
)

// OneDriveDriveInfo describes the discovered OneDrive / SharePoint drive metadata required by rclone.
type OneDriveDriveInfo struct {
	DriveID    string `json:"drive_id"`
	DriveType  string `json:"drive_type"`
	DriveName  string `json:"drive_name,omitempty"`
	OwnerName  string `json:"owner_name,omitempty"`
	WebURL     string `json:"web_url,omitempty"`
	UsedBytes  int64  `json:"used_bytes,omitempty"`
	TotalBytes int64  `json:"total_bytes,omitempty"`
}

// DeviceCodeResponse holds the user-facing code and polling parameters returned by Microsoft Identity Platform.
type DeviceCodeResponse struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	Message         string `json:"message,omitempty"`
}

// DevicePollStatus represents the current state of an OAuth 2.0 Device Code authorization poll.
type DevicePollStatus string

const (
	DevicePollPending    DevicePollStatus = "pending"
	DevicePollSlowDown   DevicePollStatus = "slow_down"
	DevicePollExpired    DevicePollStatus = "expired"
	DevicePollAuthorized DevicePollStatus = "authorized"
	DevicePollDenied     DevicePollStatus = "denied"
)

// DevicePollResult is the outcome of a single PollDeviceToken attempt.
type DevicePollResult struct {
	Status  DevicePollStatus `json:"status"`
	Token   *OAuthToken      `json:"token,omitempty"`
	Message string           `json:"message,omitempty"`
}

// OneDriveAuthBaseURL maps a OneDrive cloud region ("global" or "cn") to its Microsoft login origin.
func OneDriveAuthBaseURL(region string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(region)) {
	case "", OneDriveRegionGlobal:
		return oneDriveGlobalAuthBase, nil
	case OneDriveRegionCN, "21vianet", "china":
		return oneDriveCNAuthBase, nil
	default:
		return "", fmt.Errorf("unsupported OneDrive region %q: expected %q or %q", region, OneDriveRegionGlobal, OneDriveRegionCN)
	}
}

// OneDriveGraphBaseURL maps a OneDrive cloud region ("global" or "cn") to its Microsoft Graph v1.0 base URL.
func OneDriveGraphBaseURL(region string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(region)) {
	case "", OneDriveRegionGlobal:
		return oneDriveGraphGlobalBase, nil
	case OneDriveRegionCN, "21vianet", "china":
		return oneDriveGraphCNBase, nil
	default:
		return "", fmt.Errorf("unsupported OneDrive region %q: expected %q or %q", region, OneDriveRegionGlobal, OneDriveRegionCN)
	}
}

func normalizeOneDriveTenant(tenant string) string {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return "common"
	}
	return tenant
}

// Device-code authorization uses a public client. Importing a token without an
// app ID uses rclone's client even when the connection has an older app secret.
func oneDriveClientSecret(cfg map[string]string) string {
	switch strings.ToLower(strings.TrimSpace(cfg["auth_flow"])) {
	case "device_code":
		return ""
	case "rclone_token":
		if strings.TrimSpace(cfg["client_id"]) == "" {
			return ""
		}
	}
	return strings.TrimSpace(cfg["client_secret"])
}

type oauthErrorPayload struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func formatOneDriveOAuthError(op string, statusCode int, errCode, errDesc string) error {
	base := fmt.Sprintf("onedrive %s failed (%d %s): %s", op, statusCode, errCode, errDesc)
	combined := strings.ToLower(errCode + " " + errDesc)
	switch {
	case strings.Contains(combined, "aadsts70002") && strings.Contains(combined, "mobile"):
		return fmt.Errorf("%s（提示：该 Azure 应用未开启公共客户端流。若使用设备码，请在 Azure 门户「身份验证 → 高级设置」将「允许公共客户端流」设为「是」；若已创建客户端密钥，请改用「OAuth 授权码（客户端密钥）」方式授权）", base)
	case strings.Contains(combined, "aadsts7000215"):
		return fmt.Errorf("%s（提示：客户端密钥无效，请确认粘贴的是 Azure「证书和密码」中的「值 / Value」，而不是「机密 ID / Secret ID」）", base)
	case strings.Contains(combined, "aadsts7000218"):
		return fmt.Errorf("%s（提示：当前 Azure 应用为机密客户端，请填写客户端密钥 Client Secret）", base)
	case strings.Contains(combined, "aadsts50011"):
		return fmt.Errorf("%s（提示：回调地址 Redirect URI 与 Azure 应用「身份验证 → 重定向 URI」配置不一致）", base)
	case strings.Contains(combined, "aadsts50194"):
		return fmt.Errorf("%s（提示：该 Azure 应用为单租户应用，请填写对应的 Tenant ID / 目录租户 ID）", base)
	default:
		return errors.New(base)
	}
}

// BuildOneDriveAuthURL constructs a Microsoft Identity Platform v2.0 OAuth 2.0 Authorization Code URL
// with PKCE (RFC 7636). It works for both Confidential Web Clients (with client_secret) and Public Clients.
func BuildOneDriveAuthURL(region, tenant, clientID, state string, pkce PKCEPair, redirectURI string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return "", errors.New("onedrive client_id must not be empty")
	}
	if strings.TrimSpace(pkce.Challenge) == "" {
		return "", errors.New("onedrive pkce challenge must not be empty")
	}
	baseURL, err := OneDriveAuthBaseURL(region)
	if err != nil {
		return "", err
	}
	method := strings.TrimSpace(pkce.Method)
	if method == "" {
		method = "S256"
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = OneDriveLoopbackRedirectURI
	}

	endpoint := baseURL + "/" + url.PathEscape(normalizeOneDriveTenant(tenant)) + "/oauth2/v2.0/authorize"
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("client_id", clientID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", redirectURI)
	q.Set("response_mode", "query")
	q.Set("scope", OneDriveDefaultScope)
	q.Set("code_challenge", pkce.Challenge)
	q.Set("code_challenge_method", method)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// ExchangeOneDriveAuthCode exchanges an authorization code (plus optional client_secret and PKCE verifier)
// for a Microsoft Identity Platform v2.0 OAuthToken.
func ExchangeOneDriveAuthCode(
	ctx context.Context,
	client *http.Client,
	region, tenant, clientID, clientSecret, code, verifier, redirectURI string,
) (*OAuthToken, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	code = strings.TrimSpace(code)
	if clientID == "" {
		return nil, errors.New("onedrive client_id must not be empty")
	}
	if code == "" {
		return nil, errors.New("onedrive authorization code must not be empty")
	}
	baseURL, err := OneDriveAuthBaseURL(region)
	if err != nil {
		return nil, err
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = OneDriveLoopbackRedirectURI
	}
	if client == nil {
		client = http.DefaultClient
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", clientID)
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("scope", OneDriveDefaultScope)
	if strings.TrimSpace(verifier) != "" {
		form.Set("code_verifier", strings.TrimSpace(verifier))
	}

	endpoint := baseURL + "/" + url.PathEscape(normalizeOneDriveTenant(tenant)) + "/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build onedrive token exchange request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("exchange onedrive auth code: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read onedrive token response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		var errBody oauthErrorPayload
		_ = json.Unmarshal(body, &errBody)
		if errBody.Error != "" {
			formatted := formatOneDriveOAuthError("token exchange", resp.StatusCode, errBody.Error, errBody.ErrorDescription)
			if errBody.Error == "invalid_grant" || resp.StatusCode == http.StatusUnauthorized {
				return nil, fmt.Errorf("%w: %s", ErrAuthExpired, formatted.Error())
			}
			return nil, formatted
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, fmt.Errorf("%w: onedrive token exchange failed with HTTP %d: %s", ErrAuthExpired, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return nil, fmt.Errorf("onedrive token exchange failed with HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tok OAuthToken
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("decode onedrive token response: %w", err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, errors.New("onedrive token response missing access_token")
	}
	if strings.TrimSpace(tok.TokenType) == "" {
		tok.TokenType = "Bearer"
	}
	if tok.Expiry.IsZero() && tok.ExpiresIn > 0 {
		tok.Expiry = time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second)
	}
	return &tok, nil
}

// DiscoverOneDriveDrive queries Microsoft Graph /me/drive to obtain drive_id, drive_type,
// display name, owner, and quota information needed by rclone's OneDrive backend.
func DiscoverOneDriveDrive(ctx context.Context, client *http.Client, region, graphBaseOverride, accessToken string) (*OneDriveDriveInfo, error) {
	return DiscoverOneDriveDriveByID(ctx, client, region, graphBaseOverride, "", accessToken)
}

// DiscoverOneDriveDriveByID looks up the selected drive, or the account default when driveID is empty.
func DiscoverOneDriveDriveByID(ctx context.Context, client *http.Client, region, graphBaseOverride, driveID, accessToken string) (*OneDriveDriveInfo, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, fmt.Errorf("%w: missing OneDrive access token", ErrAuthExpired)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(graphBaseOverride), "/")
	if baseURL == "" {
		var err error
		baseURL, err = OneDriveGraphBaseURL(region)
		if err != nil {
			return nil, err
		}
	}
	if client == nil {
		client = http.DefaultClient
	}

	driveID = strings.TrimSpace(driveID)
	drivePath := "/me/drive"
	if driveID != "" {
		drivePath = "/drives/" + url.PathEscape(driveID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+drivePath, nil)
	if err != nil {
		return nil, fmt.Errorf("build onedrive drive discovery request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request onedrive %s: %w", drivePath, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read onedrive %s response: %w", drivePath, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, parseHTTPStatusError(resp, body, "onedrive "+drivePath)
	}

	var payload struct {
		ID        string `json:"id"`
		DriveType string `json:"driveType"`
		Name      string `json:"name"`
		WebURL    string `json:"webUrl"`
		Owner     struct {
			User struct {
				DisplayName string `json:"displayName"`
			} `json:"user"`
		} `json:"owner"`
		Quota struct {
			Used  int64 `json:"used"`
			Total int64 `json:"total"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode onedrive %s response: %w", drivePath, err)
	}
	payload.ID = strings.TrimSpace(payload.ID)
	payload.DriveType = strings.TrimSpace(payload.DriveType)
	if payload.ID == "" || payload.DriveType == "" {
		return nil, fmt.Errorf("onedrive %s response missing id or driveType", drivePath)
	}
	if driveID != "" && payload.ID != driveID {
		return nil, fmt.Errorf("onedrive %s response returned a different drive ID", drivePath)
	}

	return &OneDriveDriveInfo{
		DriveID:    payload.ID,
		DriveType:  payload.DriveType,
		DriveName:  strings.TrimSpace(payload.Name),
		OwnerName:  strings.TrimSpace(payload.Owner.User.DisplayName),
		WebURL:     strings.TrimSpace(payload.WebURL),
		UsedBytes:  payload.Quota.Used,
		TotalBytes: payload.Quota.Total,
	}, nil
}

// StartDeviceCode initiates Microsoft Identity Platform OAuth 2.0 Device Code Flow using the "common" tenant.
func StartDeviceCode(ctx context.Context, client *http.Client, region, clientID string) (*DeviceCodeResponse, error) {
	return StartDeviceCodeWithTenant(ctx, client, region, "common", clientID)
}

// StartDeviceCodeWithTenant initiates Microsoft Identity Platform OAuth 2.0 Device Code Flow
// against the specified tenant (defaulting to "common" when empty).
func StartDeviceCodeWithTenant(ctx context.Context, client *http.Client, region, tenant, clientID string) (*DeviceCodeResponse, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, errors.New("onedrive client_id must not be empty")
	}
	baseURL, err := OneDriveAuthBaseURL(region)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = http.DefaultClient
	}

	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("scope", OneDriveDefaultScope)

	endpoint := baseURL + "/" + url.PathEscape(normalizeOneDriveTenant(tenant)) + "/oauth2/v2.0/devicecode"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build devicecode request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request device code: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read device code response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		var errBody oauthErrorPayload
		_ = json.Unmarshal(body, &errBody)
		if errBody.Error != "" {
			return nil, formatOneDriveOAuthError("devicecode", resp.StatusCode, errBody.Error, errBody.ErrorDescription)
		}
		return nil, fmt.Errorf("onedrive devicecode failed with HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out DeviceCodeResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode device code response: %w", err)
	}
	if out.DeviceCode == "" || out.UserCode == "" {
		return nil, errors.New("onedrive devicecode response missing device_code or user_code")
	}
	if out.Interval <= 0 {
		out.Interval = 5
	}
	return &out, nil
}

// PollDeviceToken checks once whether the user has completed authorization for the given deviceCode
// using the "common" tenant.
func PollDeviceToken(ctx context.Context, client *http.Client, region, clientID, deviceCode string) (*DevicePollResult, error) {
	return PollDeviceTokenWithTenant(ctx, client, region, "common", clientID, deviceCode)
}

// PollDeviceTokenWithTenant checks once whether the user has completed authorization for the given deviceCode
// against the specified tenant (defaulting to "common" when empty).
// Expected authorization states, including expiration and denial, return a nil error.
func PollDeviceTokenWithTenant(ctx context.Context, client *http.Client, region, tenant, clientID, deviceCode string) (*DevicePollResult, error) {
	clientID = strings.TrimSpace(clientID)
	deviceCode = strings.TrimSpace(deviceCode)
	if clientID == "" {
		return nil, errors.New("onedrive client_id must not be empty")
	}
	if deviceCode == "" {
		return nil, errors.New("onedrive device_code must not be empty")
	}
	baseURL, err := OneDriveAuthBaseURL(region)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = http.DefaultClient
	}

	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
	form.Set("client_id", clientID)
	form.Set("device_code", deviceCode)

	endpoint := baseURL + "/" + url.PathEscape(normalizeOneDriveTenant(tenant)) + "/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build token poll request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("poll device token: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read token poll response: %w", err)
	}

	if resp.StatusCode == http.StatusOK {
		var tok OAuthToken
		if err := json.Unmarshal(body, &tok); err != nil {
			return nil, fmt.Errorf("decode token response: %w", err)
		}
		if tok.AccessToken == "" {
			return nil, errors.New("onedrive token response missing access_token")
		}
		if strings.TrimSpace(tok.TokenType) == "" {
			tok.TokenType = "Bearer"
		}
		if tok.Expiry.IsZero() && tok.ExpiresIn > 0 {
			tok.Expiry = time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second)
		}
		return &DevicePollResult{
			Status: DevicePollAuthorized,
			Token:  &tok,
		}, nil
	}

	var errBody oauthErrorPayload
	_ = json.Unmarshal(body, &errBody)
	switch errBody.Error {
	case "authorization_pending":
		return &DevicePollResult{
			Status:  DevicePollPending,
			Message: errBody.ErrorDescription,
		}, nil
	case "slow_down":
		return &DevicePollResult{
			Status:  DevicePollSlowDown,
			Message: errBody.ErrorDescription,
		}, nil
	case "expired_token":
		return &DevicePollResult{
			Status:  DevicePollExpired,
			Message: errBody.ErrorDescription,
		}, nil
	case "authorization_declined", "access_denied":
		return &DevicePollResult{
			Status:  DevicePollDenied,
			Message: errBody.ErrorDescription,
		}, nil
	default:
		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, &RateLimitError{Message: errBody.ErrorDescription}
		}
		if errBody.Error != "" {
			return nil, formatOneDriveOAuthError("token poll", resp.StatusCode, errBody.Error, errBody.ErrorDescription)
		}
		return nil, fmt.Errorf("onedrive token poll failed with HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
}
