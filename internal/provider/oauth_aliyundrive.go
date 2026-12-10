package provider

import (
	"bytes"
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
	// AliyunDriveAuthEndpoint is the Aliyun Drive OpenAPI OAuth authorization endpoint.
	AliyunDriveAuthEndpoint = "https://openapi.alipan.com/oauth/authorize"
	// AliyunDriveTokenEndpoint is the Aliyun Drive OpenAPI OAuth token endpoint.
	AliyunDriveTokenEndpoint = "https://openapi.alipan.com/oauth/access_token"
	// AliyunDriveOOBRedirectURI uses Aliyun's out-of-band flow: the authorization
	// page displays a code that the user pastes back into OpenSync.
	AliyunDriveOOBRedirectURI = "oob"
	// AliyunDriveDefaultScope requests the user profile and full file read/write.
	AliyunDriveDefaultScope = "user:base,file:all:read,file:all:write"
)

type aliyunDriveOAuthTokenResponse struct {
	TokenType    string `json:"token_type"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Code         string `json:"code"`
	Message      string `json:"message"`
	Text         string `json:"text"`
	Error        string `json:"error"`
}

// BuildAliyunDriveAuthURL builds an Aliyun Drive OAuth 2.0 authorization URL.
func BuildAliyunDriveAuthURL(clientID, state string, pkce PKCEPair, redirectURI string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return "", errors.New("aliyundrive client_id must not be empty")
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = AliyunDriveOOBRedirectURI
	}

	u, err := url.Parse(AliyunDriveAuthEndpoint)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("client_id", clientID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", AliyunDriveDefaultScope)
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

// ExchangeAliyunDriveAuthCode exchanges an Aliyun Drive authorization code for
// OAuth credentials. Aliyun's OpenAPI expects a JSON POST body.
func ExchangeAliyunDriveAuthCode(
	ctx context.Context,
	client *http.Client,
	clientID, clientSecret, code, verifier, redirectURI string,
) (*OAuthToken, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	code = strings.TrimSpace(code)
	if clientID == "" {
		return nil, errors.New("aliyundrive client_id must not be empty")
	}
	if clientSecret == "" {
		return nil, errors.New("aliyundrive client_secret must not be empty")
	}
	if code == "" {
		return nil, errors.New("aliyundrive authorization code must not be empty")
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = AliyunDriveOOBRedirectURI
	}
	if client == nil {
		client = http.DefaultClient
	}

	payload := map[string]string{
		"client_id":     clientID,
		"client_secret": clientSecret,
		"grant_type":    "authorization_code",
		"code":          code,
		"redirect_uri":  redirectURI,
	}
	if verifier := strings.TrimSpace(verifier); verifier != "" {
		payload["code_verifier"] = verifier
	}
	rawReq, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode aliyundrive token request: %w", err)
	}

	endpoint := resolveAliyunDriveTokenEndpoint()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawReq))
	if err != nil {
		return nil, fmt.Errorf("build aliyundrive token exchange request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("exchange aliyundrive authorization code: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read aliyundrive token response: %w", err)
	}

	var parsed aliyunDriveOAuthTokenResponse
	_ = json.Unmarshal(body, &parsed)
	errCode := firstNonEmptyOAuth(parsed.Error, parsed.Code)
	errMessage := firstNonEmptyOAuth(parsed.Message, parsed.Text, strings.TrimSpace(string(body)))
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{
			RetryAfter: parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now()),
			Message:    "aliyundrive token exchange rate limited",
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || errCode != "" {
		if (resp.StatusCode >= 400 && resp.StatusCode < 500) || errCode != "" {
			return nil, fmt.Errorf("%w: aliyundrive token exchange failed (%d %s): %s", ErrAuthExpired, resp.StatusCode, errCode, errMessage)
		}
		return nil, fmt.Errorf("aliyundrive token exchange failed (%d %s): %s", resp.StatusCode, errCode, errMessage)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return nil, errors.New("aliyundrive token response missing access_token")
	}
	if strings.TrimSpace(parsed.RefreshToken) == "" {
		return nil, errors.New("aliyundrive token response missing refresh_token（请确认应用已开通离线授权）")
	}

	tok := OAuthToken{
		AccessToken:  parsed.AccessToken,
		RefreshToken: parsed.RefreshToken,
		TokenType:    parsed.TokenType,
		ExpiresIn:    parsed.ExpiresIn,
	}
	normalizeOAuthToken(&tok, time.Now().UTC())
	return &tok, nil
}

func firstNonEmptyOAuth(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
