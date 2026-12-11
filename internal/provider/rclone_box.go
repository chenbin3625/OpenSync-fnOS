package provider

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/rclone/rclone/fs"
)

// BoxAuthMode identifies the credential style used by the Box backend.
const (
	BoxAuthModeJWT   = "jwt"
	BoxAuthModeToken = "token"
)

type boxAppCredentials struct {
	BoxAppSettings struct {
		ClientID     string `json:"clientID"`
		ClientSecret string `json:"clientSecret"`
		AppAuth      struct {
			PublicKeyID string `json:"publicKeyID"`
			PrivateKey  string `json:"privateKey"`
			Passphrase  string `json:"passphrase"`
		} `json:"appAuth"`
	} `json:"boxAppSettings"`
	EnterpriseID string `json:"enterpriseID"`
}

// NormalizeBoxConfig validates and canonicalizes a saved Box connection.
//
// Box supports either a Box App config JSON (JWT server auth) or an rclone
// OAuth token JSON. The UI keeps auth_mode for editing, but rclone itself does
// not use it.
func NormalizeBoxConfig(cfg map[string]string) (map[string]string, error) {
	if cfg == nil {
		cfg = map[string]string{}
	}
	out := cloneStringMap(cfg)
	for key, value := range out {
		out[key] = strings.TrimSpace(value)
	}

	mode := strings.ToLower(strings.TrimSpace(out["auth_mode"]))
	if mode == "" {
		switch {
		case strings.TrimSpace(out["config_credentials"]) != "":
			mode = BoxAuthModeJWT
		case strings.TrimSpace(out["token"]) != "":
			mode = BoxAuthModeToken
		}
	}
	switch mode {
	case BoxAuthModeJWT:
		out["auth_mode"] = BoxAuthModeJWT
		delete(out, "token")
		delete(out, "client_id")
		delete(out, "client_secret")
		if err := validateBoxJWTCredentials(out["config_credentials"]); err != nil {
			return nil, err
		}
	case BoxAuthModeToken:
		out["auth_mode"] = BoxAuthModeToken
		delete(out, "config_credentials")
		delete(out, "impersonate")
		if err := validateRcloneOAuthToken(out["token"]); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidBoxConfig, err)
		}
		if (strings.TrimSpace(out["client_id"]) == "") != (strings.TrimSpace(out["client_secret"]) == "") {
			return nil, fmt.Errorf("%w: client_id 与 client_secret 必须同时填写", ErrInvalidBoxConfig)
		}
	default:
		return nil, fmt.Errorf("%w: 需要 Box App JWT 凭据或 OAuth Token", ErrInvalidBoxConfig)
	}

	boxSubType := strings.ToLower(strings.TrimSpace(out["box_sub_type"]))
	if boxSubType == "" {
		boxSubType = "user"
	}
	if boxSubType != "user" && boxSubType != "enterprise" {
		return nil, fmt.Errorf("%w: box_sub_type 只能是 user 或 enterprise", ErrInvalidBoxConfig)
	}
	out["box_sub_type"] = boxSubType

	rootFolderID := strings.TrimSpace(out["root_folder_id"])
	if rootFolderID == "" {
		rootFolderID = "0"
	}
	if _, err := strconv.ParseUint(rootFolderID, 10, 64); err != nil {
		return nil, fmt.Errorf("%w: root_folder_id 必须是非负整数", ErrInvalidBoxConfig)
	}
	out["root_folder_id"] = rootFolderID

	if raw := strings.TrimSpace(out["upload_cutoff"]); raw != "" {
		var size fs.SizeSuffix
		if err := size.Set(raw); err != nil {
			return nil, fmt.Errorf("%w: upload_cutoff %q 无效", ErrInvalidBoxConfig, raw)
		}
		if size < fs.SizeSuffix(50_000_000) {
			return nil, fmt.Errorf("%w: upload_cutoff 不能小于 50MB（50,000,000 字节）", ErrInvalidBoxConfig)
		}
		out["upload_cutoff"] = size.String()
	}
	if raw := strings.TrimSpace(out["commit_retries"]); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			return nil, fmt.Errorf("%w: commit_retries 必须是非负整数", ErrInvalidBoxConfig)
		}
		out["commit_retries"] = strconv.Itoa(value)
	}
	if raw := strings.TrimSpace(out["list_chunk"]); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 1000 {
			return nil, fmt.Errorf("%w: list_chunk 必须在 1 到 1000 之间", ErrInvalidBoxConfig)
		}
		out["list_chunk"] = strconv.Itoa(value)
	}

	return out, nil
}

// ValidateBoxConfig checks a Box configuration before it is persisted.
func ValidateBoxConfig(cfg map[string]string) error {
	_, err := NormalizeBoxConfig(cfg)
	return err
}

func validateBoxJWTCredentials(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("%w: 请填写 Box App config.json 内容", ErrInvalidBoxConfig)
	}
	var creds boxAppCredentials
	if err := json.Unmarshal([]byte(raw), &creds); err != nil {
		return fmt.Errorf("%w: Box App config.json 不是合法 JSON: %v", ErrInvalidBoxConfig, err)
	}
	if strings.TrimSpace(creds.BoxAppSettings.ClientID) == "" ||
		strings.TrimSpace(creds.BoxAppSettings.ClientSecret) == "" ||
		strings.TrimSpace(creds.BoxAppSettings.AppAuth.PublicKeyID) == "" ||
		strings.TrimSpace(creds.BoxAppSettings.AppAuth.PrivateKey) == "" {
		return fmt.Errorf("%w: Box App config.json 缺少 clientID、clientSecret、publicKeyID 或 privateKey", ErrInvalidBoxConfig)
	}
	if strings.TrimSpace(creds.EnterpriseID) == "" {
		return fmt.Errorf("%w: Box App config.json 缺少 enterpriseID", ErrInvalidBoxConfig)
	}
	return nil
}

// BoxAuthModeForConfig returns the effective auth mode for an existing config.
func BoxAuthModeForConfig(cfg map[string]string) string {
	mode := strings.ToLower(strings.TrimSpace(cfg["auth_mode"]))
	if mode == BoxAuthModeJWT || mode == BoxAuthModeToken {
		return mode
	}
	if strings.TrimSpace(cfg["config_credentials"]) != "" {
		return BoxAuthModeJWT
	}
	if strings.TrimSpace(cfg["token"]) != "" {
		return BoxAuthModeToken
	}
	return ""
}
