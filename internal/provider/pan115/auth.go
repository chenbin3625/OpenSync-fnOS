package pan115

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// generateCodeVerifier generates a 64-character PKCE code_verifier using CSPRNG.
func generateCodeVerifier() (string, error) {
	buf := make([]byte, 48)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("pan115: generate PKCE code_verifier: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// computeCodeChallenge computes 115 Open's PKCE challenge:
// base64.StdEncoding(sha256(code_verifier)).
func computeCodeChallenge(codeVerifier string) string {
	sum := sha256.Sum256([]byte(codeVerifier))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func resolvePassportBase(passportBaseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(passportBaseURL), "/")
	if base == "" {
		return DefaultPassportBaseURL
	}
	return base
}

func resolveQRCodeBase(passportBaseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(passportBaseURL), "/")
	if base != "" {
		return base
	}
	return DefaultQRCodeBaseURL
}

// StartDeviceAuth initiates the 115 Open PKCE device-code QR authorization flow.
func StartDeviceAuth(ctx context.Context, clientID string, httpClient *http.Client, passportBaseURL string) (*DeviceAuthSession, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, errors.New("pan115: client_id is required to start device auth")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	codeVerifier, err := generateCodeVerifier()
	if err != nil {
		return nil, err
	}
	codeChallenge := computeCodeChallenge(codeVerifier)

	form := url.Values{
		"client_id":             {clientID},
		"code_challenge":        {codeChallenge},
		"code_challenge_method": {"sha256"},
	}

	endpoint := resolvePassportBase(passportBaseURL) + pathAuthDeviceCode
	var data authDeviceCodeData
	if err := doPassportFormRequest(ctx, httpClient, http.MethodPost, endpoint, form, &data); err != nil {
		return nil, fmt.Errorf("pan115 start device auth: %w", err)
	}
	if strings.TrimSpace(data.UID) == "" || strings.TrimSpace(data.QRCode) == "" {
		return nil, errors.New("pan115 start device auth: missing uid or qrcode in response")
	}

	return &DeviceAuthSession{
		ClientID:     clientID,
		UID:          data.UID,
		Time:         int64(data.Time),
		Sign:         data.Sign,
		QRCode:       data.QRCode,
		CodeVerifier: codeVerifier,
	}, nil
}

// PollDeviceAuth checks the QR-code scan status and exchanges the confirmed
// device code for OAuth tokens when authorized.
func PollDeviceAuth(ctx context.Context, session *DeviceAuthSession, httpClient *http.Client, passportBaseURL string) (*DeviceAuthPollResult, error) {
	if session == nil || strings.TrimSpace(session.UID) == "" || strings.TrimSpace(session.CodeVerifier) == "" {
		return nil, errors.New("pan115: invalid device auth session")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	query := url.Values{
		"uid":  {session.UID},
		"time": {strconv.FormatInt(session.Time, 10)},
		"sign": {session.Sign},
	}
	statusEndpoint := resolveQRCodeBase(passportBaseURL) + pathQRCodeStatus + "?" + query.Encode()

	rawResp, statusCode, retryAfter, err := doRawPassportRequest(ctx, httpClient, http.MethodGet, statusEndpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("pan115 poll device auth status: %w", err)
	}
	if statusCode == http.StatusTooManyRequests {
		return nil, &provider.RateLimitError{RetryAfter: retryAfter, Message: "115 QR status rate limited"}
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, &apiError{HTTPStatus: statusCode, Message: truncateSnippet(rawResp, 512)}
	}

	var env passportResp
	if err := json.Unmarshal(rawResp, &env); err != nil {
		return nil, fmt.Errorf("pan115 decode QR status response: %w", err)
	}

	errMsg := firstNonEmpty(env.Message, env.Error)
	if !bool(env.State) || env.Code != 0 || env.Errno != 0 {
		code := env.Code
		if code == 0 {
			code = env.Errno
		}
		lower := strings.ToLower(errMsg)
		if code == 40199002 || strings.Contains(lower, "expired") || strings.Contains(errMsg, "过期") || strings.Contains(errMsg, "失效") {
			return &DeviceAuthPollResult{
				Status:  DeviceAuthStatusExpired,
				Message: firstNonEmpty(errMsg, "QR code expired"),
			}, nil
		}
		if strings.Contains(lower, "cancel") || strings.Contains(errMsg, "取消") {
			return &DeviceAuthPollResult{
				Status:  DeviceAuthStatusCanceled,
				Message: firstNonEmpty(errMsg, "authorization canceled"),
			}, nil
		}
		return nil, &apiError{HTTPStatus: statusCode, Code: code, Message: errMsg}
	}

	var statusData qrCodeStatusData
	if len(env.Data) > 0 && string(env.Data) != "null" && string(env.Data) != "[]" {
		if err := json.Unmarshal(env.Data, &statusData); err != nil {
			return nil, fmt.Errorf("pan115 decode QR status data: %w", err)
		}
	}

	switch statusData.Status {
	case 0:
		return &DeviceAuthPollResult{
			Status:  DeviceAuthStatusPending,
			Message: statusData.Msg,
		}, nil
	case 1:
		return &DeviceAuthPollResult{
			Status:  DeviceAuthStatusScanned,
			Message: statusData.Msg,
		}, nil
	case 2:
		tokenEndpoint := resolvePassportBase(passportBaseURL) + pathDeviceCodeToken
		form := url.Values{
			"uid":           {session.UID},
			"code_verifier": {session.CodeVerifier},
		}
		var tok tokenData
		if err := doPassportFormRequest(ctx, httpClient, http.MethodPost, tokenEndpoint, form, &tok); err != nil {
			return nil, fmt.Errorf("pan115 exchange device code for token: %w", err)
		}
		if strings.TrimSpace(tok.AccessToken) == "" {
			return nil, errors.New("pan115 deviceCodeToToken returned empty access_token")
		}
		var expiresAt time.Time
		if tok.ExpiresIn > 0 {
			expiresAt = time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second)
		}
		return &DeviceAuthPollResult{
			Status:       DeviceAuthStatusAuthorized,
			Message:      statusData.Msg,
			AccessToken:  tok.AccessToken,
			RefreshToken: tok.RefreshToken,
			ExpiresIn:    int64(tok.ExpiresIn),
			ExpiresAt:    expiresAt,
		}, nil
	case -2:
		return &DeviceAuthPollResult{
			Status:  DeviceAuthStatusCanceled,
			Message: firstNonEmpty(statusData.Msg, "authorization canceled"),
		}, nil
	default:
		if statusData.Status < 0 {
			return &DeviceAuthPollResult{
				Status:  DeviceAuthStatusExpired,
				Message: firstNonEmpty(statusData.Msg, "QR code expired"),
			}, nil
		}
		return &DeviceAuthPollResult{
			Status:  DeviceAuthStatusPending,
			Message: statusData.Msg,
		}, nil
	}
}

func doRawPassportRequest(ctx context.Context, httpClient *http.Client, method, endpoint string, form url.Values) ([]byte, int, time.Duration, error) {
	var bodyReader io.Reader
	if form != nil {
		bodyReader = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set("User-Agent", DefaultUserAgent)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return nil, resp.StatusCode, 0, readErr
	}
	return raw, resp.StatusCode, provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()), nil
}

func doPassportFormRequest(ctx context.Context, httpClient *http.Client, method, endpoint string, form url.Values, out any) error {
	raw, statusCode, retryAfter, err := doRawPassportRequest(ctx, httpClient, method, endpoint, form)
	if err != nil {
		return err
	}
	if statusCode == http.StatusTooManyRequests {
		return &apiError{HTTPStatus: statusCode, Message: "rate limited", RetryAfter: retryAfter}
	}
	if statusCode < 200 || statusCode >= 300 {
		return &apiError{HTTPStatus: statusCode, Message: truncateSnippet(raw, 512), RetryAfter: retryAfter}
	}

	var env passportResp
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("decode passport response: %w", err)
	}
	if env.Code != 0 {
		return &apiError{HTTPStatus: statusCode, Code: env.Code, Message: firstNonEmpty(env.Message, env.Error)}
	}
	if env.Error != "" || env.Errno != 0 {
		return &apiError{HTTPStatus: statusCode, Code: env.Errno, Message: firstNonEmpty(env.Error, env.Message)}
	}
	if !bool(env.State) && len(env.Data) == 0 {
		return &apiError{HTTPStatus: statusCode, Code: env.Code, Message: firstNonEmpty(env.Message, "passport request failed")}
	}
	if out != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("decode passport response data: %w", err)
		}
	}
	return nil
}

// --- Client OAuth token management ---

func (c *Client) currentTokens() (accessToken, refreshToken string, expiresAt time.Time) {
	c.tokenMu.RLock()
	accessToken = c.accessToken
	refreshToken = c.refreshToken
	expiresAt = c.tokenExpiresAt
	c.tokenMu.RUnlock()
	return accessToken, refreshToken, expiresAt
}

func (c *Client) ensureAccessToken(ctx context.Context) (string, error) {
	access, refresh, exp := c.currentTokens()
	needsRefresh := access == ""
	if !needsRefresh && !exp.IsZero() && time.Now().Add(TokenRefreshSafetyLead).After(exp) && refresh != "" {
		needsRefresh = true
	}
	if !needsRefresh {
		return access, nil
	}
	if refresh == "" {
		if access != "" {
			return access, nil
		}
		return "", fmt.Errorf("%w: missing 115 access_token and refresh_token", provider.ErrAuthExpired)
	}
	return c.refreshAccessToken(ctx, access)
}

// RefreshToken forces a refresh of the OAuth token pair using the stored
// refresh_token and persists the rotated tokens via OnTokenUpdate.
func (c *Client) RefreshToken(ctx context.Context) (accessToken, refreshToken string, expiresAt time.Time, err error) {
	curAccess, _, _ := c.currentTokens()
	if _, err = c.refreshAccessToken(ctx, curAccess); err != nil {
		return "", "", time.Time{}, err
	}
	accessToken, refreshToken, expiresAt = c.currentTokens()
	return accessToken, refreshToken, expiresAt, nil
}

// refreshAccessToken refreshes the OAuth token pair with single-flight mutex
// protection. Because 115 refresh tokens are single-use, concurrent callers
// sharing the same failedAccessToken reuse the refreshed token instead of
// issuing duplicate refresh calls.
func (c *Client) refreshAccessToken(ctx context.Context, failedAccessToken string) (string, error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	curAccess, curRefresh, curExp := c.currentTokens()
	if curAccess != "" && curAccess != failedAccessToken {
		if curExp.IsZero() || time.Now().Add(TokenRefreshSafetyLead).Before(curExp) {
			return curAccess, nil
		}
	}
	if curRefresh == "" {
		return "", fmt.Errorf("%w: refresh_token is empty", provider.ErrAuthExpired)
	}

	if err := c.waitPacer(ctx); err != nil {
		return "", err
	}

	endpoint := c.passportBaseURL + pathRefreshToken
	form := url.Values{
		"refresh_token": {curRefresh},
	}
	var tok tokenData
	if err := doPassportFormRequest(ctx, c.httpClient, http.MethodPost, endpoint, form, &tok); err != nil {
		var aErr *apiError
		if errors.As(err, &aErr) {
			if aErr.isRateLimited() {
				c.onRateLimit(aErr.RetryAfter)
				return "", &provider.RateLimitError{RetryAfter: aErr.RetryAfter, Message: aErr.Error()}
			}
			// Any 4xx or 401xxx refresh failure means the refresh token is no longer usable.
			if aErr.isAuthError() || (aErr.HTTPStatus >= 400 && aErr.HTTPStatus < 500) || aErr.Code != 0 {
				return "", fmt.Errorf("%w: refresh token failed: %w", provider.ErrAuthExpired, aErr)
			}
		}
		return "", err
	}
	c.onSuccess()

	newAccess := strings.TrimSpace(tok.AccessToken)
	if newAccess == "" {
		return "", fmt.Errorf("%w: refresh token response missing access_token", provider.ErrAuthExpired)
	}
	newRefresh := strings.TrimSpace(tok.RefreshToken)
	if newRefresh == "" {
		// Preserve previous usable refresh token if response omits it.
		newRefresh = curRefresh
	}
	var newExp time.Time
	if tok.ExpiresIn > 0 {
		newExp = time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second)
	}

	c.tokenMu.Lock()
	c.accessToken = newAccess
	c.refreshToken = newRefresh
	c.tokenExpiresAt = newExp
	c.tokenMu.Unlock()

	if c.onTokenUpdate != nil {
		c.onTokenUpdate(newAccess, newRefresh, newExp)
	}
	return newAccess, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
