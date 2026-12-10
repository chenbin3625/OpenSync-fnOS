package cloud189

import (
	"fmt"
	"strings"
)

// ValidateConfig checks the minimum credentials and options accepted by NewClient.
// The API uses the same validation for create, edit and verify entry points.
func ValidateConfig(config map[string]string) error {
	if config == nil {
		return fmt.Errorf("%w: 天翼云盘需要账号密码、Access/Refresh Token 或 SessionKey/SessionSecret", ErrInvalidConfig)
	}

	spaceType := strings.ToLower(strings.TrimSpace(config["type"]))
	if spaceType != "" && spaceType != TypePersonal && spaceType != TypeFamily {
		return fmt.Errorf("%w: unsupported space type %q (want %q or %q)", ErrInvalidConfig, config["type"], TypePersonal, TypeFamily)
	}
	loginType := strings.ToLower(strings.TrimSpace(config["login_type"]))
	if loginType != "" && loginType != LoginTypePassword && loginType != LoginTypeQRCode {
		return fmt.Errorf("%w: unsupported login_type %q", ErrInvalidConfig, config["login_type"])
	}

	hasPassword := usableCredential(config["username"]) && usableCredential(config["password"])
	hasSession := usableCredential(config["session_key"]) && usableCredential(config["session_secret"])
	hasToken := usableCredential(config["access_token"]) || usableCredential(config["refresh_token"])
	if !hasPassword && !hasSession && !hasToken {
		return fmt.Errorf("%w: 天翼云盘需要账号密码、Access/Refresh Token 或 SessionKey/SessionSecret", ErrInvalidConfig)
	}
	return nil
}

func usableCredential(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	for _, r := range value {
		if r != '*' {
			return true
		}
	}
	return false
}
