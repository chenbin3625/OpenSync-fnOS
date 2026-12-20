package guangyapan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func (c *Client) tokenForRequest(ctx context.Context, rejected string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c.authMu.RLock()
	current := c.auth.accessToken
	refreshToken := c.auth.refreshToken
	expiresAt := c.auth.expiresAt
	c.authMu.RUnlock()

	expired := !expiresAt.IsZero() && time.Until(expiresAt) <= tokenRefreshWindow
	if rejected == "" && current != "" && !expired {
		return current, nil
	}
	if rejected != "" && current != "" && current != rejected {
		return current, nil
	}
	if refreshToken == "" || c.skipRefresh {
		return "", fmt.Errorf("%w: 光鸭云盘 Access Token 已失效且无法刷新", provider.ErrAuthExpired)
	}
	if err := c.refreshAccessToken(ctx, rejected); err != nil {
		return "", err
	}
	c.authMu.RLock()
	current = c.auth.accessToken
	c.authMu.RUnlock()
	if current == "" {
		return "", fmt.Errorf("%w: 光鸭云盘刷新后 Access Token 为空", provider.ErrAuthExpired)
	}
	return current, nil
}

func (c *Client) refreshAccessToken(ctx context.Context, rejected string) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	c.authMu.RLock()
	snap := c.auth
	c.authMu.RUnlock()

	if rejected != "" && snap.accessToken != "" && snap.accessToken != rejected {
		return nil
	}
	if rejected == "" && snap.accessToken != "" && !snap.expiresAt.IsZero() &&
		time.Until(snap.expiresAt) > tokenRefreshWindow {
		return nil
	}
	if c.skipRefresh {
		return fmt.Errorf("%w: 光鸭云盘已禁用凭据刷新", provider.ErrAuthExpired)
	}
	refreshToken := snap.refreshToken
	if refreshToken == "" {
		return fmt.Errorf("%w: 光鸭云盘未配置 Refresh Token", provider.ErrAuthExpired)
	}

	payload := map[string]string{
		"client_id":     c.clientID,
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
	}
	if c.clientSecret != "" {
		payload["client_secret"] = c.clientSecret
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := c.waitPacer(ctx); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.accountBaseURL, "/")+"/v1/auth/token", bytes.NewReader(body))
	if err != nil {
		return errors.New("光鸭云盘刷新凭据请求地址无效")
	}
	req.Header = c.accountHeaders()
	req.ContentLength = int64(len(body))

	resp, err := c.http().Do(req)
	if err != nil {
		return fmt.Errorf("光鸭云盘刷新凭据请求失败: %w", unwrapURLError(err))
	}
	rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseSize))
	_ = resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("读取光鸭云盘刷新凭据响应失败: %w", readErr)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		apiErr := newHTTPAPIError(resp.StatusCode, resp.Header, rawBody, "POST /v1/auth/token")
		if apiErr.Msg == "" {
			apiErr.Msg = "刷新凭据被限频"
		}
		c.pacerRateLimit(apiErr.RetryAfter)
		return apiErr
	}

	var token tokenResponse
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if err := json.Unmarshal(rawBody, &token); err != nil {
			return fmt.Errorf("解析光鸭云盘刷新凭据响应失败: %w", err)
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || token.Error != "" || strings.TrimSpace(token.AccessToken) == "" {
		msg := truncateString(token.ErrorDescription)
		if msg == "" {
			msg = truncateString(token.Error)
		}
		if msg == "" {
			msg = truncateString(string(rawBody))
		}
		apiErr := &APIError{
			HTTPStatus: resp.StatusCode,
			Code:       token.ErrorCode,
			Msg:        msg,
			Operation:  "POST /v1/auth/token",
		}
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusForbidden || isOAuthInvalidGrant(token.Error) {
			return fmt.Errorf("%w: %w", provider.ErrAuthExpired, apiErr)
		}
		return apiErr
	}

	now := time.Now().UTC()
	nextAccessToken := strings.TrimSpace(token.AccessToken)
	nextRefreshToken := snap.refreshToken
	if token.RefreshToken != "" {
		nextRefreshToken = strings.TrimSpace(token.RefreshToken)
	}
	nextTokenType := snap.tokenType
	if token.TokenType != "" {
		nextTokenType = normalizeTokenType(token.TokenType)
	}
	nextSub := snap.sub
	if token.Sub != "" {
		nextSub = strings.TrimSpace(token.Sub)
	}
	nextExpiresAt := time.Time{}
	if token.ExpiresIn > 0 {
		nextExpiresAt = now.Add(time.Duration(token.ExpiresIn) * time.Second)
	}
	changes := map[string]string{
		"access_token":     nextAccessToken,
		"refresh_token":    nextRefreshToken,
		"token_expires_at": "",
	}
	if !nextExpiresAt.IsZero() {
		changes["token_expires_at"] = nextExpiresAt.Format(time.RFC3339)
	}
	if nextSub != "" {
		changes["sub"] = nextSub
	}
	if c.onCredentialUpdate != nil {
		if err := c.onCredentialUpdate(changes); err != nil {
			return fmt.Errorf("保存光鸭云盘刷新凭据: %w", err)
		}
	}
	c.authMu.Lock()
	c.auth.accessToken = nextAccessToken
	c.auth.refreshToken = nextRefreshToken
	c.auth.tokenType = nextTokenType
	c.auth.sub = nextSub
	c.auth.expiresAt = nextExpiresAt
	c.authMu.Unlock()
	return nil
}

func normalizeTokenType(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "bearer") {
		return "Bearer"
	}
	return value
}

func isOAuthInvalidGrant(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "invalid_grant", "invalid_token", "expired_token", "access_denied":
		return true
	default:
		return false
	}
}

func (c *Client) accountGET(ctx context.Context, path string, out any) error {
	return c.doAuthedJSON(ctx, c.accountBaseURL, http.MethodGet, path, nil, func(token string) http.Header {
		headers := c.accountHeaders()
		headers.Set("Authorization", c.authorizationScheme()+" "+token)
		return headers
	}, func(rawBody []byte) error {
		if out != nil && len(bytes.TrimSpace(rawBody)) > 0 {
			if err := json.Unmarshal(rawBody, out); err != nil {
				return fmt.Errorf("解析光鸭云盘账号响应失败: %w", err)
			}
		}
		return nil
	}, "账号请求被限频")
}

func (c *Client) accountProfile(ctx context.Context) (accountProfile, error) {
	var profile accountProfile
	if err := c.accountGET(ctx, "/v1/user/me", &profile); err != nil {
		return accountProfile{}, err
	}
	profile = profile.normalized()
	if profile.Sub == "" && profile.Name == "" && profile.Nickname == "" {
		return accountProfile{}, fmt.Errorf("%w: 光鸭云盘账号信息为空", provider.ErrAuthExpired)
	}
	return profile, nil
}

// AccountInfo returns the authenticated account identity and storage usage.
func (c *Client) AccountInfo(ctx context.Context) (AccountInfo, error) {
	profile, err := c.accountProfile(ctx)
	if err != nil {
		return AccountInfo{}, err
	}
	info := AccountInfo{
		Sub:      profile.Sub,
		Name:     profile.Name,
		Nickname: profile.Nickname,
	}
	if info.Sub == "" {
		c.authMu.RLock()
		info.Sub = c.auth.sub
		c.authMu.RUnlock()
	}
	// Quota is advisory: some accounts/regions may not expose the assets
	// endpoint even though the token itself is valid. Do not fail the
	// connection check because of it.
	if used, total, quotaErr := c.Quota(ctx); quotaErr == nil {
		info.UsedBytes = used
		info.TotalBytes = total
	}
	return info, nil
}

// Quota returns used and total storage bytes.
func (c *Client) Quota(ctx context.Context) (used, total int64, err error) {
	env, err := c.postAPI(ctx, "/nd.bizassets.s/v1/get_assets", map[string]any{})
	if err != nil {
		return 0, 0, err
	}
	if err := c.checkOK(env, "get assets"); err != nil {
		return 0, 0, err
	}
	var data assetsData
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			return 0, 0, fmt.Errorf("解析光鸭云盘容量信息失败: %w", err)
		}
	}
	return data.UsedSpaceSize, data.TotalSpaceSize, nil
}

// TestConnection verifies the token and the configured root path.
func (c *Client) TestConnection(ctx context.Context) error {
	if _, err := c.accountProfile(ctx); err != nil {
		return err
	}
	return c.CheckRoot(ctx)
}

// CheckRoot verifies that the effective root exists and is accessible.
// RootFolderID takes precedence over RootPath, matching ensureRoot; it is a
// no-op when the connection uses the drive root.
func (c *Client) CheckRoot(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if rootID := c.getRootFolderID(); rootID != "" {
		return c.verifyFolder(ctx, rootID)
	}
	if strings.TrimSpace(c.rootPath) == "" {
		return nil
	}
	_, err := c.ensureRoot(ctx)
	return err
}
