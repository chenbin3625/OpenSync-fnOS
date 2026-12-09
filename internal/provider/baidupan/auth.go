package baidupan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func (c *Client) hasSelfOAuthCredentials() bool {
	return c.clientID != "" && c.clientSecret != ""
}

func (c *Client) canRefresh() bool {
	c.tokenMu.RLock()
	hasRefresh := c.refreshToken != ""
	c.tokenMu.RUnlock()
	if !hasRefresh {
		return false
	}
	return c.hasSelfOAuthCredentials() || c.oauthTokenURL != ""
}

func (c *Client) currentTokens() (accessToken, refreshToken string, expiresAt time.Time) {
	c.tokenMu.RLock()
	accessToken = c.accessToken
	refreshToken = c.refreshToken
	expiresAt = c.tokenExpiresAt
	c.tokenMu.RUnlock()
	return
}

// getAccessToken returns a usable OAuth access token, proactively refreshing
// when missing or within TokenRefreshLeeway of expiration.
func (c *Client) getAccessToken(ctx context.Context) (string, error) {
	access, refresh, exp := c.currentTokens()

	if access != "" && (exp.IsZero() || time.Until(exp) > TokenRefreshLeeway) {
		return access, nil
	}

	if refresh != "" && (c.hasSelfOAuthCredentials() || c.oauthTokenURL != "") {
		return c.refreshAccessToken(ctx, "")
	}

	if access != "" && (exp.IsZero() || time.Until(exp) > 0) {
		return access, nil
	}

	return "", fmt.Errorf("%w: access token missing or expired and cannot be refreshed", provider.ErrAuthExpired)
}

// refreshAccessToken refreshes the OAuth access token under a mutex so concurrent
// callers coalesce into a single upstream refresh call.
func (c *Client) refreshAccessToken(ctx context.Context, failedAccessToken string) (string, error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	// Double-check after acquiring refreshMu: another goroutine may have already refreshed.
	curAccess, curRefresh, curExp := c.currentTokens()
	if failedAccessToken != "" {
		if curAccess != "" && curAccess != failedAccessToken {
			return curAccess, nil
		}
	} else {
		if curAccess != "" && !curExp.IsZero() && time.Until(curExp) > TokenRefreshLeeway {
			return curAccess, nil
		}
	}

	if curRefresh == "" {
		return "", fmt.Errorf("%w: refresh token is empty", provider.ErrAuthExpired)
	}

	if err := c.waitPacer(ctx); err != nil {
		return "", err
	}

	var (
		newAccess  string
		newRefresh string
		newExp     time.Time
		err        error
	)

	switch {
	case c.hasSelfOAuthCredentials():
		newAccess, newRefresh, newExp, err = c.refreshViaBaiduOAuth(ctx, curRefresh)
	case c.oauthTokenURL != "":
		newAccess, newRefresh, newExp, err = c.refreshViaOnlineURL(ctx, curRefresh)
	default:
		return "", fmt.Errorf("%w: neither client credentials nor oauth_token_url configured", provider.ErrAuthExpired)
	}
	if err != nil {
		return "", err
	}

	if newRefresh == "" {
		newRefresh = curRefresh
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

func (c *Client) refreshViaBaiduOAuth(ctx context.Context, refreshToken string) (string, string, time.Time, error) {
	endpoint := c.oauthBaseURL + "/oauth/2.0/token"
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("baidupan oauth url: %w", err)
	}
	q := u.Query()
	q.Set("grant_type", "refresh_token")
	q.Set("refresh_token", refreshToken)
	q.Set("client_id", c.clientID)
	q.Set("client_secret", c.clientSecret)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", "", time.Time{}, err
	}
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", time.Time{}, wrapHTTPClientError(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return "", "", time.Time{}, err
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		ra := parseRetryAfter(resp.Header.Get("Retry-After"))
		c.onPacerRateLimit(ra)
		return "", "", time.Time{}, &provider.RateLimitError{
			RetryAfter: ra,
			Message:    fmt.Sprintf("baidupan oauth rate limited (http=%d)", resp.StatusCode),
		}
	}

	var parsed oauthTokenResp
	_ = json.Unmarshal(body, &parsed)

	if parsed.Error != "" {
		msg := parsed.Error
		if parsed.ErrorDescription != "" {
			msg += ": " + parsed.ErrorDescription
		}
		return "", "", time.Time{}, fmt.Errorf("%w: baidupan oauth refresh failed: %s", provider.ErrAuthExpired, scrubSecrets(msg))
	}
	if resp.StatusCode >= 400 {
		return "", "", time.Time{}, fmt.Errorf("%w: baidupan oauth refresh http %d", provider.ErrAuthExpired, resp.StatusCode)
	}

	accessTok := strings.TrimSpace(parsed.AccessToken)
	if accessTok == "" {
		return "", "", time.Time{}, fmt.Errorf("%w: baidupan oauth returned empty access_token", provider.ErrAuthExpired)
	}
	c.onPacerSuccess()

	var exp time.Time
	if parsed.ExpiresIn > 0 {
		exp = time.Now().UTC().Add(time.Duration(parsed.ExpiresIn) * time.Second)
	}
	return accessTok, strings.TrimSpace(parsed.RefreshToken), exp, nil
}

func (c *Client) refreshViaOnlineURL(ctx context.Context, refreshToken string) (string, string, time.Time, error) {
	u, err := url.Parse(c.oauthTokenURL)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("baidupan online token url: %w", err)
	}
	q := u.Query()
	q.Set("refresh_ui", refreshToken)
	q.Set("server_use", "true")
	q.Set("driver_txt", "baiduyun_go")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", "", time.Time{}, err
	}
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", time.Time{}, wrapHTTPClientError(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return "", "", time.Time{}, err
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		ra := parseRetryAfter(resp.Header.Get("Retry-After"))
		c.onPacerRateLimit(ra)
		return "", "", time.Time{}, &provider.RateLimitError{
			RetryAfter: ra,
			Message:    fmt.Sprintf("baidupan online token refresh rate limited (http=%d)", resp.StatusCode),
		}
	}

	var parsed oauthTokenResp
	_ = json.Unmarshal(body, &parsed)

	if parsed.Error != "" {
		msg := parsed.Error
		if parsed.ErrorDescription != "" {
			msg += ": " + parsed.ErrorDescription
		}
		return "", "", time.Time{}, fmt.Errorf("%w: baidupan online token refresh failed: %s", provider.ErrAuthExpired, scrubSecrets(msg))
	}
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(parsed.Text)
		if msg == "" {
			msg = fmt.Sprintf("http %d", resp.StatusCode)
		}
		return "", "", time.Time{}, fmt.Errorf("%w: baidupan online token refresh failed: %s", provider.ErrAuthExpired, scrubSecrets(msg))
	}

	accessTok := strings.TrimSpace(parsed.AccessToken)
	if accessTok == "" {
		msg := strings.TrimSpace(parsed.Text)
		if msg == "" {
			msg = "empty access_token from online oauth refresh service"
		}
		return "", "", time.Time{}, fmt.Errorf("%w: %s", provider.ErrAuthExpired, scrubSecrets(msg))
	}
	c.onPacerSuccess()

	var exp time.Time
	if parsed.ExpiresIn > 0 {
		exp = time.Now().UTC().Add(time.Duration(parsed.ExpiresIn) * time.Second)
	}
	return accessTok, strings.TrimSpace(parsed.RefreshToken), exp, nil
}
