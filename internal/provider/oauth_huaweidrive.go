package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// HuaweiDriveAuthEndpoint is the Huawei OAuth 2.0 authorization endpoint.
	HuaweiDriveAuthEndpoint = "https://oauth-login.cloud.huawei.com/oauth2/v3/authorize"
	// HuaweiDriveLoopbackRedirectURI is the loopback redirect URI used by the
	// rclone Huawei Drive setup guide.
	HuaweiDriveLoopbackRedirectURI = "http://127.0.0.1:53682/"
	// HuaweiDriveScope requests read/write access to Huawei Drive.
	HuaweiDriveScope = "openid https://www.huawei.com/auth/drive"
)

// BuildHuaweiDriveAuthURL builds a Huawei OAuth 2.0 authorization URL.
// access_type=offline is required to receive a refresh_token.
func BuildHuaweiDriveAuthURL(clientID, state string, pkce PKCEPair, redirectURI string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return "", errors.New("huaweidrive client_id must not be empty")
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = HuaweiDriveLoopbackRedirectURI
	}

	u, err := url.Parse(HuaweiDriveAuthEndpoint)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("client_id", clientID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", HuaweiDriveScope)
	q.Set("access_type", "offline")
	if challenge := strings.TrimSpace(pkce.Challenge); challenge != "" {
		method := strings.TrimSpace(pkce.Method)
		if method == "" {
			method = "plain"
		}
		q.Set("code_challenge", challenge)
		q.Set("code_challenge_method", method)
	}
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// ExchangeHuaweiDriveAuthCode exchanges a Huawei authorization code for an OAuth token.
func ExchangeHuaweiDriveAuthCode(
	ctx context.Context,
	client *http.Client,
	clientID, clientSecret, code, verifier, redirectURI string,
) (*OAuthToken, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	code = strings.TrimSpace(code)
	if clientID == "" {
		return nil, errors.New("huaweidrive client_id must not be empty")
	}
	if clientSecret == "" {
		return nil, errors.New("huaweidrive client_secret must not be empty")
	}
	if code == "" {
		return nil, errors.New("huaweidrive authorization code must not be empty")
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = HuaweiDriveLoopbackRedirectURI
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("redirect_uri", redirectURI)
	if strings.TrimSpace(verifier) != "" {
		form.Set("code_verifier", strings.TrimSpace(verifier))
	}

	return postHuaweiDriveToken(ctx, client, resolveHuaweiDriveTokenEndpoint(), form, "")
}

func postHuaweiDriveToken(ctx context.Context, client *http.Client, endpoint string, form url.Values, refreshToken string) (*OAuthToken, error) {
	operation := "token exchange"
	if refreshToken != "" {
		operation = "token refresh"
	}
	status, resp, body, err := postOAuthForm(ctx, client, endpoint, form, "huaweidrive", operation)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, classifyOAuthTokenEndpointError(resp, body, "huaweidrive", operation)
	}

	var tok OAuthToken
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("decode huaweidrive token response: %w", err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, errors.New("huaweidrive token response missing access_token")
	}
	if strings.TrimSpace(tok.RefreshToken) == "" {
		if refreshToken == "" {
			return nil, errors.New("huaweidrive token response missing refresh_token（请确认应用已开启 offline 授权）")
		}
		tok.RefreshToken = refreshToken
	}
	normalizeOAuthToken(&tok, time.Now().UTC())
	return &tok, nil
}
