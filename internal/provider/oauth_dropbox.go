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
	// DropboxAuthEndpoint is the Dropbox OAuth 2.0 authorization endpoint.
	DropboxAuthEndpoint = "https://www.dropbox.com/oauth2/authorize"
	// DropboxTokenEndpoint is the Dropbox OAuth 2.0 token endpoint.
	DropboxTokenEndpoint = "https://api.dropboxapi.com/oauth2/token"
	// DropboxLoopbackRedirectURI is the loopback redirect URI used by rclone.
	DropboxLoopbackRedirectURI = "http://127.0.0.1:53682/"
	// DropboxDefaultScope requests the file, sharing, and account scopes used by the
	// Dropbox backend.
	DropboxDefaultScope = "files.metadata.write files.content.write files.content.read sharing.write account_info.read"
)

// BuildDropboxAuthURL builds a Dropbox OAuth 2.0 authorization URL.
// The token_access_type=offline parameter ensures a refresh_token is issued.
func BuildDropboxAuthURL(clientID, state string, pkce PKCEPair, redirectURI string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return "", errors.New("dropbox client_id must not be empty")
	}
	if strings.TrimSpace(pkce.Challenge) == "" {
		return "", errors.New("dropbox pkce challenge must not be empty")
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = DropboxLoopbackRedirectURI
	}
	method := strings.TrimSpace(pkce.Method)
	if method == "" {
		method = "S256"
	}

	u, err := url.Parse(DropboxAuthEndpoint)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("client_id", clientID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", redirectURI)
	q.Set("token_access_type", "offline")
	q.Set("scope", DropboxDefaultScope)
	q.Set("code_challenge", pkce.Challenge)
	q.Set("code_challenge_method", method)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// ExchangeDropboxAuthCode exchanges a Dropbox authorization code for an OAuth token.
// A client_secret may be empty for public clients using PKCE.
func ExchangeDropboxAuthCode(
	ctx context.Context,
	client *http.Client,
	clientID, clientSecret, code, verifier, redirectURI string,
) (*OAuthToken, error) {
	clientID = strings.TrimSpace(clientID)
	code = strings.TrimSpace(code)
	if clientID == "" {
		return nil, errors.New("dropbox client_id must not be empty")
	}
	if code == "" {
		return nil, errors.New("dropbox authorization code must not be empty")
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = DropboxLoopbackRedirectURI
	}
	if client == nil {
		client = http.DefaultClient
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("client_id", clientID)
	form.Set("redirect_uri", redirectURI)
	if strings.TrimSpace(clientSecret) != "" {
		form.Set("client_secret", strings.TrimSpace(clientSecret))
	}
	if strings.TrimSpace(verifier) != "" {
		form.Set("code_verifier", strings.TrimSpace(verifier))
	}

	endpoint := resolveDropboxTokenEndpoint()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build dropbox token exchange request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("exchange dropbox authorization code: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read dropbox token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, classifyOAuthTokenEndpointError(resp, body, "dropbox", "token exchange")
	}

	var tok OAuthToken
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("decode dropbox token response: %w", err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, errors.New("dropbox token response missing access_token")
	}
	if strings.TrimSpace(tok.RefreshToken) == "" {
		return nil, errors.New("dropbox token response missing refresh_token（请确认授权时使用了 token_access_type=offline）")
	}
	normalizeOAuthToken(&tok, time.Now().UTC())
	return &tok, nil
}
