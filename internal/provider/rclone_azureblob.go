package provider

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/rclone/rclone/fs"
)

const (
	AzureBlobAuthKey              = "key"
	AzureBlobAuthSAS              = "sas"
	AzureBlobAuthConnectionString = "connection_string"
	AzureBlobAuthEntra            = "entra"
	AzureBlobAuthMSI              = "msi"
	AzureBlobAuthEnv              = "env"
)

// ValidateAzureBlobContainer checks the Azure container naming rules.
func ValidateAzureBlobContainer(container string) error {
	container = strings.TrimSpace(container)
	if len(container) < 3 || len(container) > 63 {
		return fmt.Errorf("%w: container 名称长度必须在 3 到 63 之间", ErrInvalidAzureBlobConfig)
	}
	if container[0] == '-' || container[len(container)-1] == '-' {
		return fmt.Errorf("%w: container 必须以小写字母或数字开头和结尾", ErrInvalidAzureBlobConfig)
	}
	previousDash := false
	for _, r := range container {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			previousDash = false
		case r == '-':
			if previousDash {
				return fmt.Errorf("%w: container 不能包含连续连字符", ErrInvalidAzureBlobConfig)
			}
			previousDash = true
		default:
			return fmt.Errorf("%w: container 只能包含小写字母、数字和连字符", ErrInvalidAzureBlobConfig)
		}
	}
	return nil
}

// NormalizeAzureBlobConfig validates and canonicalizes a saved Azure Blob
// connection. The container is kept in config for the UI and removed before
// the rclone section is built; the actual rclone root is container + task path.
func NormalizeAzureBlobConfig(cfg map[string]string) (map[string]string, error) {
	if cfg == nil {
		cfg = map[string]string{}
	}
	out := cloneStringMap(cfg)
	for key, value := range out {
		out[key] = strings.TrimSpace(value)
	}

	container := strings.Trim(strings.TrimSpace(out["container"]), "/")
	if err := ValidateAzureBlobContainer(container); err != nil {
		return nil, err
	}
	out["container"] = container

	mode := strings.ToLower(strings.TrimSpace(out["auth_mode"]))
	if mode == "" {
		switch {
		case out["connection_string"] != "":
			mode = AzureBlobAuthConnectionString
		case out["sas_url"] != "":
			mode = AzureBlobAuthSAS
		case out["account"] != "" && out["key"] != "":
			mode = AzureBlobAuthKey
		case out["account"] != "" && out["tenant"] != "" && out["client_id"] != "" && out["client_secret"] != "":
			mode = AzureBlobAuthEntra
		case parseBoolFlag(out["use_msi"]):
			mode = AzureBlobAuthMSI
		case parseBoolFlag(out["env_auth"]):
			mode = AzureBlobAuthEnv
		}
	}

	switch mode {
	case AzureBlobAuthKey:
		if out["account"] == "" || out["key"] == "" {
			return nil, fmt.Errorf("%w: 账号密钥模式需要 account 和 key", ErrInvalidAzureBlobConfig)
		}
		delete(out, "sas_url")
		delete(out, "connection_string")
		delete(out, "tenant")
		delete(out, "client_id")
		delete(out, "client_secret")
		delete(out, "use_msi")
		delete(out, "msi_object_id")
		delete(out, "msi_client_id")
		delete(out, "msi_mi_res_id")
		delete(out, "env_auth")
	case AzureBlobAuthSAS:
		if out["sas_url"] == "" {
			return nil, fmt.Errorf("%w: SAS 模式需要 sas_url", ErrInvalidAzureBlobConfig)
		}
		if err := validateAzureSASURL(out["sas_url"], container); err != nil {
			return nil, err
		}
		delete(out, "account")
		delete(out, "key")
		delete(out, "connection_string")
		delete(out, "tenant")
		delete(out, "client_id")
		delete(out, "client_secret")
		delete(out, "use_msi")
		delete(out, "msi_object_id")
		delete(out, "msi_client_id")
		delete(out, "msi_mi_res_id")
		delete(out, "env_auth")
	case AzureBlobAuthConnectionString:
		if out["connection_string"] == "" {
			return nil, fmt.Errorf("%w: 连接串模式需要 connection_string", ErrInvalidAzureBlobConfig)
		}
		delete(out, "account")
		delete(out, "key")
		delete(out, "sas_url")
		delete(out, "tenant")
		delete(out, "client_id")
		delete(out, "client_secret")
		delete(out, "use_msi")
		delete(out, "msi_object_id")
		delete(out, "msi_client_id")
		delete(out, "msi_mi_res_id")
		delete(out, "env_auth")
	case AzureBlobAuthEntra:
		if out["account"] == "" || out["tenant"] == "" || out["client_id"] == "" || out["client_secret"] == "" {
			return nil, fmt.Errorf("%w: Entra 模式需要 account、tenant、client_id 和 client_secret", ErrInvalidAzureBlobConfig)
		}
		delete(out, "key")
		delete(out, "sas_url")
		delete(out, "connection_string")
		delete(out, "use_msi")
		delete(out, "msi_object_id")
		delete(out, "msi_client_id")
		delete(out, "msi_mi_res_id")
		delete(out, "env_auth")
	case AzureBlobAuthMSI:
		if out["account"] == "" {
			return nil, fmt.Errorf("%w: MSI 模式需要 account", ErrInvalidAzureBlobConfig)
		}
		out["use_msi"] = "true"
		delete(out, "key")
		delete(out, "sas_url")
		delete(out, "connection_string")
		delete(out, "tenant")
		delete(out, "client_id")
		delete(out, "client_secret")
		delete(out, "env_auth")
		if out["msi_object_id"] != "" {
			return nil, fmt.Errorf("%w: rclone 当前不支持 MSI object ID，请使用 msi_client_id 或 msi_mi_res_id", ErrInvalidAzureBlobConfig)
		}
		set := 0
		for _, key := range []string{"msi_client_id", "msi_mi_res_id"} {
			if out[key] != "" {
				set++
			}
		}
		if set > 1 {
			return nil, fmt.Errorf("%w: msi_client_id 与 msi_mi_res_id 只能填写一个", ErrInvalidAzureBlobConfig)
		}
	case AzureBlobAuthEnv:
		if out["account"] == "" {
			return nil, fmt.Errorf("%w: env 模式仍建议填写 account，便于确定 Blob Endpoint", ErrInvalidAzureBlobConfig)
		}
		out["env_auth"] = "true"
		delete(out, "key")
		delete(out, "sas_url")
		delete(out, "connection_string")
		delete(out, "tenant")
		delete(out, "client_id")
		delete(out, "client_secret")
		delete(out, "use_msi")
		delete(out, "msi_object_id")
		delete(out, "msi_client_id")
		delete(out, "msi_mi_res_id")
	default:
		return nil, fmt.Errorf("%w: 需要选择有效的 Azure 认证方式", ErrInvalidAzureBlobConfig)
	}
	out["auth_mode"] = mode

	if endpoint := strings.TrimSpace(out["endpoint"]); endpoint != "" {
		parsed, err := url.Parse(endpoint)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
			parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, fmt.Errorf("%w: endpoint 必须是有效的 HTTP/HTTPS 地址，且不能包含账号、查询参数或片段", ErrInvalidAzureBlobConfig)
		}
		out["endpoint"] = strings.TrimRight(endpoint, "/")
	} else {
		delete(out, "endpoint")
	}

	if raw := strings.TrimSpace(out["chunk_size"]); raw != "" {
		var size fs.SizeSuffix
		if err := size.Set(raw); err != nil {
			return nil, fmt.Errorf("%w: chunk_size %q 无效", ErrInvalidAzureBlobConfig, raw)
		}
		if size < fs.Mebi || size > 256*fs.Mebi {
			return nil, fmt.Errorf("%w: chunk_size 必须在 1MiB 到 256MiB 之间", ErrInvalidAzureBlobConfig)
		}
		out["chunk_size"] = size.String()
	} else {
		out["chunk_size"] = "4Mi"
	}
	if raw := strings.TrimSpace(out["upload_concurrency"]); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 64 {
			return nil, fmt.Errorf("%w: upload_concurrency 必须在 1 到 64 之间", ErrInvalidAzureBlobConfig)
		}
		out["upload_concurrency"] = strconv.Itoa(value)
	} else {
		out["upload_concurrency"] = "16"
	}
	if raw := strings.TrimSpace(out["copy_cutoff"]); raw != "" {
		var size fs.SizeSuffix
		if err := size.Set(raw); err != nil || size <= 0 {
			return nil, fmt.Errorf("%w: copy_cutoff %q 无效", ErrInvalidAzureBlobConfig, raw)
		}
		out["copy_cutoff"] = size.String()
	}
	if raw := strings.TrimSpace(out["copy_concurrency"]); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 2048 {
			return nil, fmt.Errorf("%w: copy_concurrency 必须在 1 到 2048 之间", ErrInvalidAzureBlobConfig)
		}
		out["copy_concurrency"] = strconv.Itoa(value)
	}
	if raw := strings.TrimSpace(out["directory_markers"]); raw != "" {
		if _, err := parseOptionalBool(raw); err != nil {
			return nil, fmt.Errorf("%w: directory_markers 参数格式不正确", ErrInvalidAzureBlobConfig)
		}
		out["directory_markers"] = strconv.FormatBool(parseBoolFlag(raw))
	} else {
		out["directory_markers"] = "true"
	}
	if tier := strings.ToLower(strings.TrimSpace(out["access_tier"])); tier != "" {
		switch tier {
		case "hot", "cool", "cold", "archive":
			out["access_tier"] = tier
		default:
			return nil, fmt.Errorf("%w: access_tier 只能是 hot、cool、cold 或 archive", ErrInvalidAzureBlobConfig)
		}
	} else {
		delete(out, "access_tier")
	}

	return out, nil
}

// ValidateAzureBlobConfig checks an Azure Blob configuration before persistence.
func ValidateAzureBlobConfig(cfg map[string]string) error {
	_, err := NormalizeAzureBlobConfig(cfg)
	return err
}

func validateAzureSASURL(raw, container string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("%w: sas_url 必须是有效的 HTTP/HTTPS 地址", ErrInvalidAzureBlobConfig)
	}
	if parsed.RawQuery == "" {
		return fmt.Errorf("%w: sas_url 缺少 SAS 查询参数", ErrInvalidAzureBlobConfig)
	}
	path := strings.Trim(parsed.Path, "/")
	if path != "" {
		first, _, _ := strings.Cut(path, "/")
		if first != container {
			return fmt.Errorf("%w: 容器级 SAS URL 中的 container %q 与配置的 %q 不一致", ErrInvalidAzureBlobConfig, first, container)
		}
	}
	return nil
}

func parseOptionalBool(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid bool %q", raw)
	}
}

// AzureBlobRoot joins the configured container with a task remote path.
func AzureBlobRoot(container, remoteRoot string) string {
	container = strings.Trim(strings.TrimSpace(container), "/")
	remoteRoot = strings.Trim(strings.TrimSpace(remoteRoot), "/")
	if container == "" {
		return remoteRoot
	}
	if remoteRoot == "" {
		return container
	}
	return container + "/" + remoteRoot
}
