package provider

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ValidateBaiduPanConfig checks the credentials and path settings required to
// create or update a Baidu Netdisk connection without contacting the service.
func ValidateBaiduPanConfig(config map[string]string) error {
	if config == nil {
		return fmt.Errorf("%w: 百度网盘需要 Access Token 或 Refresh Token", ErrAuthExpired)
	}
	access := usableBaiduPanCredential(config["access_token"])
	refresh := usableBaiduPanCredential(config["refresh_token"])
	if !access && !refresh {
		return fmt.Errorf("%w: 百度网盘需要 Access Token 或 Refresh Token", ErrAuthExpired)
	}

	if !access && refresh {
		clientID := strings.TrimSpace(config["client_id"])
		clientSecret := strings.TrimSpace(config["client_secret"])
		oauthURL := strings.TrimSpace(config["oauth_token_url"])
		if oauthURL == "" {
			oauthURL = strings.TrimSpace(config["api_url_address"])
		}
		if (clientID == "" || clientSecret == "") && oauthURL == "" {
			return errors.New("baidupan: client_id/client_secret or oauth_token_url is required when access_token is empty")
		}
	}

	root := strings.TrimSpace(config["root_path"])
	if root != "" && root != "/" {
		if strings.ContainsAny(root, "\\\x00") {
			return fmt.Errorf("baidupan: invalid root_path %q", root)
		}
		trimmed := strings.Trim(root, "/")
		if trimmed == "" || !ValidRelativePath(trimmed) {
			return fmt.Errorf("baidupan: invalid root_path %q", root)
		}
	}

	switch downloadAPI := strings.ToLower(strings.TrimSpace(config["download_api"])); downloadAPI {
	case "", "official", "crack":
	default:
		return fmt.Errorf("baidupan: unsupported download_api %q (expected \"official\" or \"crack\")", downloadAPI)
	}

	if rawExpiry := strings.TrimSpace(config["token_expires_at"]); rawExpiry != "" {
		if _, err := time.Parse(time.RFC3339Nano, rawExpiry); err != nil {
			if _, err = time.Parse(time.RFC3339, rawExpiry); err != nil {
				return fmt.Errorf("baidupan: token_expires_at must be RFC3339: %w", err)
			}
		}
	}
	return nil
}

func usableBaiduPanCredential(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || value == "********" {
		return false
	}
	for _, r := range value {
		if r != '*' {
			return true
		}
	}
	return false
}
