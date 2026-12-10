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
	pCloudHostUS   = "api.pcloud.com"
	pCloudHostEU   = "eapi.pcloud.com"
	iCloudRegionGL = "global"
	iCloudRegionCN = "china"
)

// NormalizePCloudHostname maps user-facing region aliases to pCloud API hosts.
func NormalizePCloudHostname(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "us", "global", pCloudHostUS:
		return pCloudHostUS
	case "eu", "europe", pCloudHostEU:
		return pCloudHostEU
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizePCloudRootFolderID(raw string) string {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "d0"
	}
	if id[0] >= '0' && id[0] <= '9' {
		return "d" + id
	}
	return id
}

// NormalizeICloudRegion validates the OpenSync region selector. rclone v1.76
// does not expose a region option and uses its built-in Apple endpoints.
func NormalizeICloudRegion(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", iCloudRegionGL:
		return iCloudRegionGL, nil
	case iCloudRegionCN:
		return iCloudRegionCN, nil
	default:
		return "", fmt.Errorf("invalid iCloud region %q: must be global or china", raw)
	}
}

func validateRcloneOAuthToken(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("OAuth token JSON is required")
	}
	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal([]byte(raw), &token); err != nil {
		return fmt.Errorf("OAuth token must be valid rclone token JSON: %w", err)
	}
	if strings.TrimSpace(token.AccessToken) == "" && strings.TrimSpace(token.RefreshToken) == "" {
		return errors.New("OAuth token JSON must contain access_token or refresh_token")
	}
	return nil
}

// ValidateInternationalRcloneConfig validates the four rclone-backed
// international drivers before credentials are persisted.
func ValidateInternationalRcloneConfig(driver DriverType, cfg map[string]string) error {
	if cfg == nil {
		cfg = map[string]string{}
	}
	switch driver {
	case DriverDropbox:
		if err := validateRcloneOAuthToken(cfg["token"]); err != nil {
			return fmt.Errorf("dropbox: %w", err)
		}
		if parseBoolFlag(cfg["shared_files"]) && parseBoolFlag(cfg["shared_folders"]) {
			return errors.New("dropbox shared_files and shared_folders cannot both be enabled")
		}
	case DriverMega:
		if strings.TrimSpace(cfg["user"]) == "" {
			return errors.New("mega: user is required")
		}
		if cfg["pass"] == "" {
			return errors.New("mega: pass is required")
		}
	case DriverPCloud:
		token := strings.TrimSpace(cfg["token"])
		username := strings.TrimSpace(cfg["username"])
		password := cfg["password"]
		authMode := strings.ToLower(strings.TrimSpace(cfg["auth_mode"]))
		if token != "" {
			if err := validateRcloneOAuthToken(token); err != nil {
				return fmt.Errorf("pcloud: %w", err)
			}
		}
		host := NormalizePCloudHostname(cfg["hostname"])
		if host != pCloudHostUS && host != pCloudHostEU {
			return fmt.Errorf("pcloud: hostname must be %s or %s", pCloudHostUS, pCloudHostEU)
		}
		switch authMode {
		case "token":
			if token == "" {
				return errors.New("pcloud: token is required in token mode")
			}
		case "password":
			if username == "" || password == "" {
				return errors.New("pcloud: username and password are required in password mode")
			}
		case "":
			if token == "" && (username == "" || password == "") {
				return errors.New("pcloud: token or username/password is required")
			}
		default:
			return fmt.Errorf("pcloud: unsupported auth_mode %q", authMode)
		}
		if (username == "") != (password == "") {
			return errors.New("pcloud: username and password must be provided together")
		}
	case DriverICloudDrive:
		if strings.TrimSpace(cfg["apple_id"]) == "" {
			return errors.New("iclouddrive: apple_id is required")
		}
		if cfg["password"] == "" {
			return errors.New("iclouddrive: password is required")
		}
		if strings.TrimSpace(cfg["trust_token"]) == "" {
			return errors.New("iclouddrive: trust_token is required")
		}
		if service := strings.ToLower(strings.TrimSpace(cfg["service"])); service != "" && service != "drive" {
			return errors.New("iclouddrive: only the drive service is supported")
		}
		if _, err := NormalizeICloudRegion(cfg["region"]); err != nil {
			return fmt.Errorf("iclouddrive: %w", err)
		}
	default:
		return fmt.Errorf("unsupported international rclone driver: %q", driver)
	}
	return nil
}

type pCloudUserInfoResponse struct {
	Result      int    `json:"result"`
	ErrorString string `json:"error"`
	Auth        string `json:"auth"`
}

func fetchPCloudAuthToken(
	ctx context.Context,
	hostname string,
	username string,
	password string,
	proxyURL string,
	insecureSkipVerify bool,
) (string, error) {
	hostname = NormalizePCloudHostname(hostname)
	if hostname != pCloudHostUS && hostname != pCloudHostEU {
		return "", fmt.Errorf("invalid pcloud hostname %q", hostname)
	}
	return fetchPCloudAuthTokenAt(
		ctx,
		"https://"+hostname,
		username,
		password,
		proxyURL,
		insecureSkipVerify,
	)
}

func fetchPCloudAuthTokenAt(
	ctx context.Context,
	baseURL string,
	username string,
	password string,
	proxyURL string,
	insecureSkipVerify bool,
) (string, error) {
	client, err := NewHTTPClient(proxyURL, insecureSkipVerify, 30*time.Second)
	if err != nil {
		return "", fmt.Errorf("configure pcloud login client: %w", err)
	}
	defer client.CloseIdleConnections()

	authURL, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("parse pcloud auth base URL: %w", err)
	}
	authURL.Path = "/userinfo"
	query := authURL.Query()
	query.Set("getauth", "1")
	query.Set("logout", "1")
	query.Set("username", username)
	query.Set("password", password)
	authURL.RawQuery = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, authURL.String(), strings.NewReader(query.Encode()))
	if err != nil {
		return "", fmt.Errorf("create pcloud login request: %s", redactPCloudLoginError(err.Error(), username, password))
	}
	req.Header.Set("User-Agent", "OpenSync-fnOS")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("pcloud login request: %s", redactPCloudLoginError(err.Error(), username, password))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read pcloud login response: HTTP %d: %w", resp.StatusCode, err)
	}
	var result pCloudUserInfoResponse
	if err := json.Unmarshal(body, &result); err != nil {
		if resp.StatusCode == http.StatusTooManyRequests {
			return "", classifyPCloudLoginStatus(resp)
		}
		if resp.StatusCode >= 500 {
			return "", fmt.Errorf("pcloud login temporarily unavailable: HTTP %d: %w", resp.StatusCode, err)
		}
		return "", fmt.Errorf("decode pcloud login response: HTTP %d: %w", resp.StatusCode, err)
	}
	if resp.StatusCode == http.StatusTooManyRequests || result.Result/1000 == 4 {
		return "", classifyPCloudLoginStatus(resp)
	}
	if resp.StatusCode >= 500 || result.Result/1000 == 5 {
		return "", fmt.Errorf("pcloud login temporarily unavailable: HTTP %d: %s",
			resp.StatusCode, redactPCloudLoginError(strings.TrimSpace(string(body)), username, password))
	}
	if resp.StatusCode != http.StatusOK || result.Result != 0 {
		message := strings.TrimSpace(result.ErrorString)
		if message == "" {
			message = resp.Status
		}
		return "", fmt.Errorf("%w: pcloud login failed: %s", ErrAuthExpired, redactPCloudLoginError(message, username, password))
	}
	if strings.TrimSpace(result.Auth) == "" {
		return "", fmt.Errorf("%w: pcloud login response did not contain an auth token", ErrAuthExpired)
	}
	token, err := json.Marshal(map[string]string{
		"access_token": result.Auth,
		"token_type":   "bearer",
	})
	if err != nil {
		return "", fmt.Errorf("encode pcloud token: %w", err)
	}
	return string(token), nil
}

func classifyPCloudLoginStatus(resp *http.Response) error {
	return &RateLimitError{
		RetryAfter: parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now()),
		Message:    "pcloud login rate limited: " + strings.TrimSpace(resp.Status),
	}
}

func redactPCloudLoginError(message, username, password string) string {
	for _, secret := range []string{
		password,
		url.QueryEscape(password),
		username,
		url.QueryEscape(username),
	} {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[REDACTED]")
		}
	}
	return message
}
