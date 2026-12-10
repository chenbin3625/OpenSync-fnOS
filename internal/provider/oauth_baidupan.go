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
	// BaiduPanAuthEndpoint is the Baidu OAuth 2.0 authorization endpoint.
	BaiduPanAuthEndpoint = "https://openapi.baidu.com/oauth/2.0/authorize"
	// BaiduPanTokenEndpoint is the Baidu OAuth 2.0 token endpoint.
	BaiduPanTokenEndpoint = "https://openapi.baidu.com/oauth/2.0/token"
	// BaiduPanOOBRedirectURI uses Baidu's out-of-band flow: the authorization
	// page displays a code that the user pastes back into OpenSync.
	BaiduPanOOBRedirectURI = "oob"
	// BaiduPanDefaultScope requests account identity and netdisk access.
	BaiduPanDefaultScope = "basic,netdisk"
)

type baiduPanOAuthTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int    `json:"expires_in"`
	Scope            string `json:"scope"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
	Text             string `json:"text"`
}

// BuildBaiduPanAuthURL builds a Baidu OAuth 2.0 authorization URL.
func BuildBaiduPanAuthURL(clientID, state string, pkce PKCEPair, redirectURI string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return "", errors.New("baidupan client_id must not be empty")
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = BaiduPanOOBRedirectURI
	}

	u, err := url.Parse(BaiduPanAuthEndpoint)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", BaiduPanDefaultScope)
	if challenge := strings.TrimSpace(pkce.Challenge); challenge != "" {
		method := strings.TrimSpace(pkce.Method)
		if method == "" {
			method = "S256"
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

// ExchangeBaiduPanAuthCode exchanges a Baidu authorization code for OAuth
// credentials. Baidu's token endpoint expects GET query parameters.
func ExchangeBaiduPanAuthCode(
	ctx context.Context,
	client *http.Client,
	clientID, clientSecret, code, verifier, redirectURI string,
) (*OAuthToken, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	code = strings.TrimSpace(code)
	if clientID == "" {
		return nil, errors.New("baidupan client_id must not be empty")
	}
	if clientSecret == "" {
		return nil, errors.New("baidupan client_secret must not be empty")
	}
	if code == "" {
		return nil, errors.New("baidupan authorization code must not be empty")
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = BaiduPanOOBRedirectURI
	}
	if client == nil {
		client = http.DefaultClient
	}

	endpoint := resolveBaiduPanTokenEndpoint()
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("parse baidupan token endpoint: %w", err)
	}
	q := u.Query()
	q.Set("grant_type", "authorization_code")
	q.Set("code", code)
	q.Set("client_id", clientID)
	q.Set("client_secret", clientSecret)
	q.Set("redirect_uri", redirectURI)
	if verifier := strings.TrimSpace(verifier); verifier != "" {
		q.Set("code_verifier", verifier)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build baidupan token exchange request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "pan.baidu.com")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("exchange baidupan authorization code: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read baidupan token response: %w", err)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{
			RetryAfter: parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now()),
			Message:    "baidupan token exchange rate limited",
		}
	}

	var parsed baiduPanOAuthTokenResponse
	_ = json.Unmarshal(body, &parsed)
	if parsed.Error != "" {
		message := parsed.ErrorDescription
		if strings.TrimSpace(message) == "" {
			message = parsed.Text
		}
		return nil, fmt.Errorf("%w: baidupan token exchange failed (%s): %s", ErrAuthExpired, parsed.Error, strings.TrimSpace(message))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, classifyOAuthTokenEndpointError(resp, body, "baidupan", "token exchange")
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return nil, errors.New("baidupan token response missing access_token")
	}
	if strings.TrimSpace(parsed.RefreshToken) == "" {
		return nil, errors.New("baidupan token response missing refresh_token（请确认应用已开通离线授权）")
	}

	tok := OAuthToken{
		AccessToken:  parsed.AccessToken,
		RefreshToken: parsed.RefreshToken,
		Scope:        parsed.Scope,
		ExpiresIn:    parsed.ExpiresIn,
	}
	normalizeOAuthToken(&tok, time.Now().UTC())
	return &tok, nil
}
