package aliyundrive

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func (c *Client) canRefreshToken() bool {
	c.tokenMu.RLock()
	rt := c.refreshToken
	c.tokenMu.RUnlock()
	if rt == "" {
		return false
	}
	return (c.clientID != "" && c.clientSecret != "") || c.oauthTokenURL != ""
}

func (c *Client) currentAccessToken() string {
	c.tokenMu.RLock()
	tok := c.accessToken
	c.tokenMu.RUnlock()
	return tok
}

func (c *Client) currentCredentialsSnapshot() map[string]string {
	c.tokenMu.RLock()
	accessTok := c.accessToken
	refreshTok := c.refreshToken
	expiresAt := c.tokenExpiresAt
	c.tokenMu.RUnlock()

	c.driveMu.RLock()
	driveID := c.driveID
	c.driveMu.RUnlock()

	creds := make(map[string]string, 4)
	if accessTok != "" {
		creds["access_token"] = accessTok
	}
	if refreshTok != "" {
		creds["refresh_token"] = refreshTok
	}
	if !expiresAt.IsZero() {
		creds["token_expires_at"] = expiresAt.UTC().Format(time.RFC3339)
	}
	if driveID != "" {
		creds["drive_id"] = driveID
	}
	return creds
}

func (c *Client) notifyCredentialUpdate(changes map[string]string) {
	if c.onCredentialUpdate == nil || len(changes) == 0 {
		return
	}
	cleaned := make(map[string]string, len(changes))
	for k, v := range changes {
		if strings.TrimSpace(v) != "" {
			cleaned[k] = v
		}
	}
	if len(cleaned) == 0 {
		return
	}
	c.onCredentialUpdate(cleaned)
}

func (c *Client) getAccessToken(ctx context.Context, forceRefresh bool, failedToken string) (string, error) {
	if !forceRefresh {
		c.tokenMu.RLock()
		tok := c.accessToken
		exp := c.tokenExpiresAt
		c.tokenMu.RUnlock()
		if tok != "" {
			if !c.canRefreshToken() || exp.IsZero() || time.Until(exp) > tokenSafetyMargin {
				return tok, nil
			}
		}
	}

	if !c.canRefreshToken() {
		if forceRefresh {
			return "", fmt.Errorf("%w: cannot refresh access token without refresh_token and oauth credentials", provider.ErrAuthExpired)
		}
		tok := c.currentAccessToken()
		if tok == "" {
			return "", fmt.Errorf("%w: missing access token", provider.ErrAuthExpired)
		}
		return tok, nil
	}

	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	// Double-check after acquiring refreshMu in case a peer goroutine already refreshed.
	c.tokenMu.RLock()
	curTok := c.accessToken
	curExp := c.tokenExpiresAt
	curRefresh := c.refreshToken
	c.tokenMu.RUnlock()

	if curTok != "" && curTok != failedToken {
		if !forceRefresh || failedToken != "" {
			if curExp.IsZero() || time.Until(curExp) > tokenSafetyMargin {
				return curTok, nil
			}
		}
	}
	if curRefresh == "" {
		return "", fmt.Errorf("%w: missing refresh token", provider.ErrAuthExpired)
	}

	newAccess, newRefresh, expiresAt, err := c.exchangeRefreshToken(ctx, curRefresh)
	if err != nil {
		return "", err
	}

	if newRefresh == "" {
		newRefresh = curRefresh
	} else {
		if err := verifyJWTSubMatch(curRefresh, newRefresh); err != nil {
			return "", fmt.Errorf("%w: %v", provider.ErrAuthExpired, err)
		}
	}

	c.tokenMu.Lock()
	c.accessToken = newAccess
	c.refreshToken = newRefresh
	c.tokenExpiresAt = expiresAt
	c.tokenMu.Unlock()

	c.notifyCredentialUpdate(map[string]string{
		"access_token":     newAccess,
		"refresh_token":    newRefresh,
		"token_expires_at": expiresAt.UTC().Format(time.RFC3339),
	})
	return newAccess, nil
}

func (c *Client) exchangeRefreshToken(ctx context.Context, refreshToken string) (string, string, time.Time, error) {
	if c.pacer != nil {
		if err := c.pacer.Wait(ctx); err != nil {
			return "", "", time.Time{}, err
		}
	}

	var (
		endpoint string
		payload  map[string]string
		useQuery bool
	)
	if c.clientID != "" && c.clientSecret != "" {
		endpoint = c.oauthBaseURL + "/oauth/access_token"
		payload = map[string]string{
			"client_id":     c.clientID,
			"client_secret": c.clientSecret,
			"grant_type":    "refresh_token",
			"refresh_token": refreshToken,
		}
	} else if c.oauthTokenURL != "" {
		endpoint = c.oauthTokenURL
		useQuery = true
	} else {
		return "", "", time.Time{}, fmt.Errorf("%w: oauth refresh endpoint not configured", provider.ErrAuthExpired)
	}

	var req *http.Request
	var err error
	if useQuery {
		// Third-party renewal services (e.g. api.oplist.org) expect GET query
		// parameters, not an OAuth JSON POST.
		var parsed *url.URL
		parsed, err = url.Parse(endpoint)
		if err != nil {
			return "", "", time.Time{}, fmt.Errorf("parse aliyundrive oauth refresh url: %w", err)
		}
		query := parsed.Query()
		query.Set("refresh_ui", refreshToken)
		query.Set("server_use", "true")
		query.Set("driver_txt", "alicloud_qr")
		parsed.RawQuery = query.Encode()
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	} else {
		var rawReq []byte
		rawReq, err = json.Marshal(payload)
		if err != nil {
			return "", "", time.Time{}, err
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawReq))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	if err != nil {
		return "", "", time.Time{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", time.Time{}, err
	}
	defer resp.Body.Close()

	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", "", time.Time{}, err
	}

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		if c.pacer != nil {
			c.pacer.OnRateLimit(retryAfter)
		}
		return "", "", time.Time{}, &provider.RateLimitError{
			RetryAfter: retryAfter,
			Message:    fmt.Sprintf("aliyundrive oauth refresh rate limited (http %d): %s", resp.StatusCode, scrubSecrets(strings.TrimSpace(string(rawResp)))),
		}
	}

	var parsed oauthTokenResp
	if len(rawResp) > 0 {
		_ = json.Unmarshal(rawResp, &parsed)
	}

	errCode := strings.TrimSpace(parsed.Code)
	if errCode == "" {
		errCode = strings.TrimSpace(parsed.Error)
	}
	errMsg := strings.TrimSpace(parsed.Message)
	if errMsg == "" {
		errMsg = strings.TrimSpace(parsed.Text)
	}
	if isRateLimitText(errCode + " " + errMsg) {
		if c.pacer != nil {
			c.pacer.OnRateLimit(retryAfter)
		}
		return "", "", time.Time{}, &provider.RateLimitError{
			RetryAfter: retryAfter,
			Message:    fmt.Sprintf("aliyundrive oauth refresh rate limited (%s): %s", errCode, scrubSecrets(errMsg)),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || errCode != "" {
		if errMsg == "" {
			errMsg = strings.TrimSpace(string(rawResp))
		}
		apiErr := &APIError{
			HTTPStatus: resp.StatusCode,
			Code:       errCode,
			Message:    errMsg,
			RetryAfter: retryAfter,
			Endpoint:   endpoint,
		}
		// Any 4xx or explicit OAuth error during token refresh indicates invalid/expired credentials.
		if (resp.StatusCode >= 400 && resp.StatusCode < 500) || apiErr.isAuthError() {
			return "", "", time.Time{}, fmt.Errorf("%w: %w", provider.ErrAuthExpired, apiErr)
		}
		return "", "", time.Time{}, apiErr
	}

	accessTok := strings.TrimSpace(parsed.AccessToken)
	if accessTok == "" {
		if errMsg != "" {
			return "", "", time.Time{}, fmt.Errorf("%w: oauth refresh response missing access_token: %s", provider.ErrAuthExpired, scrubSecrets(errMsg))
		}
		return "", "", time.Time{}, fmt.Errorf("%w: oauth refresh response missing access_token", provider.ErrAuthExpired)
	}
	refreshTok := strings.TrimSpace(parsed.RefreshToken)

	expiresIn := parsed.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 7200
	}
	expiresAt := time.Now().UTC().Add(time.Duration(expiresIn) * time.Second)

	if c.pacer != nil {
		c.pacer.OnSuccess()
	}
	return accessTok, refreshTok, expiresAt, nil
}

// verifyJWTSubMatch validates that if both oldTok and newTok are 3-segment JWTs
// containing a "sub" claim, those subjects match (preventing account swap from
// misbehaving online refresh proxies). Non-JWT opaque tokens are allowed.
func verifyJWTSubMatch(oldTok, newTok string) error {
	oldSub, okOld := extractJWTSub(oldTok)
	newSub, okNew := extractJWTSub(newTok)
	if okOld && okNew && oldSub != "" && newSub != "" && oldSub != newSub {
		return errors.New("refreshed token subject (sub) mismatch")
	}
	return nil
}

func extractJWTSub(token string) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.RawStdEncoding.DecodeString(parts[1])
		if err != nil {
			return "", false
		}
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", false
	}
	return claims.Sub, true
}

func (c *Client) fetchDriveInfo(ctx context.Context) (*driveInfoResp, error) {
	var info driveInfoResp
	if err := c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/user/getDriveInfo", map[string]any{}, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func (c *Client) selectDriveID(info *driveInfoResp) string {
	if info == nil {
		return ""
	}
	var selected string
	switch c.driveType {
	case "resource":
		selected = strings.TrimSpace(info.ResourceDriveID)
	case "backup":
		selected = strings.TrimSpace(info.BackupDriveID)
	case "default":
		selected = strings.TrimSpace(info.DefaultDriveID)
	}
	if selected == "" {
		selected = strings.TrimSpace(info.DefaultDriveID)
	}
	return selected
}

func (c *Client) ensureDriveID(ctx context.Context) (string, error) {
	c.driveMu.RLock()
	id := c.driveID
	c.driveMu.RUnlock()
	if id != "" {
		return id, nil
	}

	c.driveInitMu.Lock()
	defer c.driveInitMu.Unlock()

	c.driveMu.RLock()
	id = c.driveID
	c.driveMu.RUnlock()
	if id != "" {
		return id, nil
	}

	info, err := c.fetchDriveInfo(ctx)
	if err != nil {
		return "", err
	}
	resolved := c.selectDriveID(info)
	if resolved == "" {
		return "", fmt.Errorf("aliyundrive getDriveInfo returned empty drive_id for drive_type %q", c.driveType)
	}

	c.driveMu.Lock()
	c.driveID = resolved
	c.driveMu.Unlock()

	c.notifyCredentialUpdate(map[string]string{
		"drive_id": resolved,
	})
	return resolved, nil
}
