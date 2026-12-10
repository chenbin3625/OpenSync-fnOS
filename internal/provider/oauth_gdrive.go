package provider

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
	"strings"
	"time"
)

const (
	// GDriveLoopbackRedirectURI is the standard loopback redirect URI for Desktop App BYOC OAuth.
	GDriveLoopbackRedirectURI = "http://127.0.0.1:53682/"
	GDriveAuthEndpoint        = "https://accounts.google.com/o/oauth2/v2/auth"
	GDriveTokenEndpoint       = "https://oauth2.googleapis.com/token"
	GDriveDefaultScope        = "https://www.googleapis.com/auth/drive"
	GDriveAuthModeBYOC        = "byoc_desktop"
	GDriveAuthModeRclone      = "rclone_token"
)

// ValidateGDriveConfig checks credentials before saving a Drive connection.
func ValidateGDriveConfig(cfg map[string]string) error {
	mode := strings.ToLower(strings.TrimSpace(cfg["auth_mode"]))
	switch mode {
	case "":
		if parseBoolFlag(cfg["env_auth"]) || parseBoolFlag(cfg["client_credentials"]) ||
			strings.TrimSpace(cfg["service_account_file"]) != "" || strings.TrimSpace(cfg["service_account_credentials"]) != "" {
			return nil
		}
	case GDriveAuthModeBYOC:
		if strings.TrimSpace(cfg["client_id"]) == "" || strings.TrimSpace(cfg["client_secret"]) == "" {
			return errors.New("请填写 Google OAuth Client ID 与 Client Secret")
		}
	case GDriveAuthModeRclone:
	default:
		return errors.New("无效的 Google Drive 授权方式")
	}

	var tok OAuthToken
	if err := json.Unmarshal([]byte(cfg["token"]), &tok); err != nil ||
		(strings.TrimSpace(tok.RefreshToken) == "" &&
			(strings.TrimSpace(tok.AccessToken) == "" || (!tok.Expiry.IsZero() && !tok.Expiry.After(time.Now())))) {
		return errors.New("请先换取有效的 Google Drive Token，或导入有效的 rclone Token JSON")
	}
	return nil
}

// PKCEPair holds an RFC 7636 PKCE verifier and its S256 challenge.
type PKCEPair struct {
	Verifier  string `json:"verifier"`
	Challenge string `json:"challenge"`
	Method    string `json:"method"`
}

// GeneratePKCE creates a cryptographically random PKCE verifier and S256 challenge.
func GeneratePKCE() (PKCEPair, error) {
	raw := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return PKCEPair{}, fmt.Errorf("generate pkce entropy: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return PKCEPair{
		Verifier:  verifier,
		Challenge: challenge,
		Method:    "S256",
	}, nil
}

// BuildAuthURL builds the Google OAuth 2.0 authorization URL with PKCE and offline access.
// When redirectURI is empty, GDriveLoopbackRedirectURI ("http://127.0.0.1:53682/") is used.
func BuildAuthURL(clientID, state string, pkce PKCEPair, redirectURI string) (string, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return "", errors.New("gdrive client_id must not be empty")
	}
	if strings.TrimSpace(pkce.Challenge) == "" {
		return "", errors.New("gdrive pkce challenge must not be empty")
	}
	method := strings.TrimSpace(pkce.Method)
	if method == "" {
		method = "S256"
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = GDriveLoopbackRedirectURI
	}

	u, err := url.Parse(GDriveAuthEndpoint)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", GDriveDefaultScope)
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	q.Set("code_challenge", pkce.Challenge)
	q.Set("code_challenge_method", method)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// ParseCodeFromInput extracts an authorization code (and optional state) from either:
//   - a full redirected callback URL (e.g. "http://127.0.0.1:53682/?code=...&state=...")
//   - a raw query string (e.g. "code=...&state=...")
//   - a raw authorization code pasted directly by the user
//
// If input contains a query/URL and expectedState is non-empty, the state parameter must match.
func ParseCodeFromInput(input string, expectedState string) (code string, state string, err error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", "", errors.New("authorization input must not be empty")
	}

	isURLOrQuery := strings.HasPrefix(trimmed, "http://") ||
		strings.HasPrefix(trimmed, "https://") ||
		strings.HasPrefix(trimmed, "?") ||
		strings.Contains(trimmed, "code=") ||
		strings.Contains(trimmed, "error=")

	if isURLOrQuery {
		var q url.Values
		if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
			u, parseErr := url.Parse(trimmed)
			if parseErr != nil {
				return "", "", fmt.Errorf("parse redirect URL: %w", parseErr)
			}
			q = u.Query()
		} else {
			qs := strings.TrimPrefix(trimmed, "?")
			var parseErr error
			q, parseErr = url.ParseQuery(qs)
			if parseErr != nil {
				return "", "", fmt.Errorf("parse redirect query: %w", parseErr)
			}
		}

		if oauthErr := strings.TrimSpace(q.Get("error")); oauthErr != "" {
			desc := strings.TrimSpace(q.Get("error_description"))
			if desc != "" {
				return "", "", fmt.Errorf("oauth error %q: %s", oauthErr, desc)
			}
			return "", "", fmt.Errorf("oauth error: %s", oauthErr)
		}

		code = strings.TrimSpace(q.Get("code"))
		state = strings.TrimSpace(q.Get("state"))
		if code == "" {
			return "", "", errors.New("redirect URL does not contain a code parameter")
		}
		if expectedState != "" && state != expectedState {
			return "", "", fmt.Errorf("oauth state mismatch: got %q, expected %q", state, expectedState)
		}
		return code, state, nil
	}

	if strings.ContainsAny(trimmed, " \t\r\n") {
		return "", "", errors.New("raw authorization code must not contain whitespace")
	}
	return trimmed, "", nil
}

// ExchangeAuthCode exchanges a Google OAuth authorization code + PKCE verifier for tokens.
// When redirectURI is empty, GDriveLoopbackRedirectURI is used.
func ExchangeAuthCode(ctx context.Context, client *http.Client, clientID, clientSecret, code, verifier, redirectURI string) (*OAuthToken, error) {
	clientID = strings.TrimSpace(clientID)
	code = strings.TrimSpace(code)
	if clientID == "" {
		return nil, errors.New("gdrive client_id must not be empty")
	}
	if code == "" {
		return nil, errors.New("gdrive authorization code must not be empty")
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = GDriveLoopbackRedirectURI
	}
	if client == nil {
		client = http.DefaultClient
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", clientID)
	if strings.TrimSpace(clientSecret) != "" {
		form.Set("client_secret", strings.TrimSpace(clientSecret))
	}
	form.Set("code", code)
	if strings.TrimSpace(verifier) != "" {
		form.Set("code_verifier", strings.TrimSpace(verifier))
	}
	form.Set("redirect_uri", redirectURI)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resolveGDriveTokenEndpoint(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build gdrive token exchange request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("exchange gdrive auth code: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read gdrive token response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		var errBody oauthErrorPayload
		_ = json.Unmarshal(body, &errBody)
		if errBody.Error == "invalid_grant" || resp.StatusCode == http.StatusUnauthorized {
			return nil, fmt.Errorf("%w: %s (%s)", ErrAuthExpired, errBody.Error, errBody.ErrorDescription)
		}
		if errBody.Error != "" {
			return nil, fmt.Errorf("gdrive token exchange failed (%d %s): %s", resp.StatusCode, errBody.Error, errBody.ErrorDescription)
		}
		return nil, fmt.Errorf("gdrive token exchange failed with HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tok OAuthToken
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("decode gdrive token response: %w", err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, errors.New("gdrive token response missing access_token")
	}
	if tok.Expiry.IsZero() && tok.ExpiresIn > 0 {
		tok.Expiry = time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second)
	}
	return &tok, nil
}

// ParseRcloneTokenJSON imports the JSON output generated by `rclone authorize "drive"`.
// It accepts either raw JSON or the full terminal snippet containing `--->` and `<---` markers.
func ParseRcloneTokenJSON(raw string) (*OAuthToken, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("rclone token JSON must not be empty")
	}

	// Extract JSON object if wrapped in rclone's copy/paste banners.
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end < start {
		return nil, errors.New("rclone token input does not contain a JSON object")
	}
	jsonBlob := s[start : end+1]

	var tok OAuthToken
	if err := json.Unmarshal([]byte(jsonBlob), &tok); err != nil {
		return nil, fmt.Errorf("parse rclone token JSON: %w", err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" && strings.TrimSpace(tok.RefreshToken) == "" {
		return nil, errors.New("rclone token JSON missing both access_token and refresh_token")
	}
	if tok.TokenType == "" {
		tok.TokenType = "Bearer"
	}
	if tok.Expiry.IsZero() && tok.ExpiresIn > 0 {
		tok.Expiry = time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second)
	}
	return &tok, nil
}
