package provider

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// S3Preset describes a known S3-compatible provider flavor and the defaults
// OpenSync applies when the user does not override them.
type S3Preset struct {
	Key              string
	Label            string
	EndpointHint     string
	RegionDefault    string
	EndpointRequired bool
	ForcePathStyle   *bool
	ListVersion      string
	DisableHTTP2     bool
	ETagMD5          string
	Note             string
}

func s3PresetBool(v bool) *bool { return &v }

var s3UserAgentSuffixPattern = regexp.MustCompile(`^[A-Za-z0-9._-]*$`)

var s3Presets = []S3Preset{
	{
		Key: "AWS", Label: "AWS", EndpointHint: "留空使用区域默认端点",
		RegionDefault: "us-east-1", EndpointRequired: false,
		ForcePathStyle: s3PresetBool(false), ListVersion: "2", ETagMD5: "auto",
	},
	{
		Key: "Cloudflare", Label: "Cloudflare", EndpointHint: "https://<account_id>.r2.cloudflarestorage.com",
		RegionDefault: "auto", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(true), ListVersion: "2", ETagMD5: "auto",
	},
	{
		Key: "Minio", Label: "Minio", EndpointHint: "http://host:9000",
		RegionDefault: "us-east-1", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(true), ListVersion: "2", ETagMD5: "auto",
	},
	{
		Key: "Alibaba", Label: "Alibaba", EndpointHint: "https://oss-cn-hangzhou.aliyuncs.com",
		RegionDefault: "oss-cn-hangzhou", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(false), ListVersion: "2", ETagMD5: "auto",
	},
	{
		Key: "TencentCOS", Label: "TencentCOS", EndpointHint: "https://cos.ap-guangzhou.myqcloud.com",
		RegionDefault: "ap-guangzhou", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(false), ListVersion: "1", ETagMD5: "auto",
	},
	{
		Key: "Backblaze", Label: "Backblaze", EndpointHint: "https://s3.us-west-004.backblazeb2.com",
		RegionDefault: "us-west-004", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(false), ListVersion: "2", ETagMD5: "auto",
	},
	{
		Key: "Ceph", Label: "Ceph", EndpointHint: "https://host:7480",
		RegionDefault: "us-east-1", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(true), ListVersion: "1", ETagMD5: "auto",
	},
	{
		Key: "SeaweedFS", Label: "SeaweedFS", EndpointHint: "http://host:8333",
		RegionDefault: "us-east-1", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(true), ListVersion: "1", ETagMD5: "auto",
	},
	{
		Key: "Garage", Label: "Garage", EndpointHint: "http://host:3900",
		RegionDefault: "garage", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(true), ListVersion: "2", ETagMD5: "auto",
	},
	{
		Key: "RustFS", Label: "RustFS", EndpointHint: "http://host:9000",
		RegionDefault: "us-east-1", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(true), ListVersion: "2", ETagMD5: "auto",
	},
	{
		Key: "HuaweiOBS", Label: "HuaweiOBS", EndpointHint: "https://obs.cn-north-4.myhuaweicloud.com",
		RegionDefault: "cn-north-4", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(false), ListVersion: "1", ETagMD5: "auto",
	},
	{
		Key: "VolcengineTOS", Label: "VolcengineTOS", EndpointHint: "https://tos-s3-cn-beijing.volces.com",
		RegionDefault: "cn-beijing", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(false), ListVersion: "2", DisableHTTP2: true, ETagMD5: "auto",
	},
	{
		Key: "Other", Label: "Other", EndpointHint: "https://host:port",
		RegionDefault: "us-east-1", EndpointRequired: true,
		ForcePathStyle: s3PresetBool(true), ListVersion: "auto", ETagMD5: "auto",
	},
}

// S3Presets returns the preset registry in display order.
func S3Presets() []S3Preset {
	out := make([]S3Preset, len(s3Presets))
	copy(out, s3Presets)
	for i := range out {
		out[i] = cloneS3Preset(out[i])
	}
	return out
}

func cloneS3Preset(preset S3Preset) S3Preset {
	if preset.ForcePathStyle != nil {
		value := *preset.ForcePathStyle
		preset.ForcePathStyle = &value
	}
	return preset
}

var s3ProviderAliases = map[string]string{
	"aws":           "AWS",
	"amazon":        "AWS",
	"amazons3":      "AWS",
	"s3":            "AWS",
	"cloudflare":    "Cloudflare",
	"cloudflarer2":  "Cloudflare",
	"r2":            "Cloudflare",
	"minio":         "Minio",
	"minios3":       "Minio",
	"alibaba":       "Alibaba",
	"aliyun":        "Alibaba",
	"aliyunoss":     "Alibaba",
	"oss":           "Alibaba",
	"tencentcos":    "TencentCOS",
	"tencent":       "TencentCOS",
	"qcloud":        "TencentCOS",
	"cos":           "TencentCOS",
	"backblaze":     "Backblaze",
	"backblazeb2":   "Backblaze",
	"b2":            "Backblaze",
	"ceph":          "Ceph",
	"cephradosgw":   "Ceph",
	"radosgw":       "Ceph",
	"seaweedfs":     "SeaweedFS",
	"seaweed":       "SeaweedFS",
	"garage":        "Garage",
	"rustfs":        "RustFS",
	"huaweiobs":     "HuaweiOBS",
	"huawei":        "HuaweiOBS",
	"obs":           "HuaweiOBS",
	"volcenginetos": "VolcengineTOS",
	"volcengine":    "VolcengineTOS",
	"tos":           "VolcengineTOS",
	"other":         "Other",
	"custom":        "Other",
	"s3compatible":  "Other",
	"generic":       "Other",
}

// NormalizeS3Provider maps known aliases to their canonical preset key. An
// unknown provider is returned trimmed but otherwise unchanged.
func NormalizeS3Provider(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	key := strings.ToLower(trimmed)
	key = strings.NewReplacer("-", "", "_", "", " ", "", ".", "").Replace(key)
	if canonical, ok := s3ProviderAliases[key]; ok {
		return canonical
	}
	return trimmed
}

// S3PresetFor resolves a provider name (or alias) to its preset. Unknown
// providers fall back to Other with ok=false.
func S3PresetFor(raw string) (S3Preset, bool) {
	normalized := NormalizeS3Provider(raw)
	for _, preset := range s3Presets {
		if preset.Key == normalized {
			return cloneS3Preset(preset), true
		}
	}
	for _, preset := range s3Presets {
		if preset.Key == "Other" {
			return cloneS3Preset(preset), false
		}
	}
	return S3Preset{}, false
}

// NormalizeS3Config normalizes provider aliases, applies preset defaults,
// validates every supported S3 option, and returns a copy of cfg.
func NormalizeS3Config(cfg map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(cfg)+8)
	for key, value := range cfg {
		out[key] = value
	}

	endpoint := strings.TrimSpace(out["endpoint"])
	if endpoint != "" && !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	provider := NormalizeS3Provider(out["provider"])
	if provider == "" {
		if endpoint == "" {
			provider = "AWS"
		} else {
			provider = "Other"
		}
	}
	out["provider"] = provider
	out["endpoint"] = endpoint

	preset, _ := S3PresetFor(provider)
	if strings.TrimSpace(out["region"]) == "" {
		out["region"] = preset.RegionDefault
	} else {
		out["region"] = strings.TrimSpace(out["region"])
	}
	if _, exists := out["force_path_style"]; !exists {
		out["force_path_style"] = strconv.FormatBool(*preset.ForcePathStyle)
	}
	if strings.TrimSpace(out["list_version"]) == "" {
		out["list_version"] = preset.ListVersion
	}
	if strings.TrimSpace(out["disable_http2"]) == "" {
		out["disable_http2"] = strconv.FormatBool(preset.DisableHTTP2)
	}
	if strings.TrimSpace(out["etag_md5"]) == "" {
		out["etag_md5"] = preset.ETagMD5
	}

	out["bucket"] = strings.TrimSpace(out["bucket"])
	out["access_key_id"] = strings.TrimSpace(out["access_key_id"])
	out["session_token"] = strings.TrimSpace(out["session_token"])
	out["chunk_size"] = strings.TrimSpace(out["chunk_size"])
	out["upload_concurrency"] = strings.TrimSpace(out["upload_concurrency"])

	if err := validateS3ConfigFields(out, preset); err != nil {
		return nil, err
	}
	return out, nil
}

// ValidateS3Config validates an S3 configuration using the same rules as
// NormalizeS3Config without mutating the caller's map.
func ValidateS3Config(cfg map[string]string) error {
	_, err := NormalizeS3Config(cfg)
	return err
}

func validateS3ConfigFields(cfg map[string]string, preset S3Preset) error {
	if strings.TrimSpace(cfg["bucket"]) == "" {
		return s3ConfigError("bucket is required")
	}
	if strings.TrimSpace(cfg["access_key_id"]) == "" {
		return s3ConfigError("access_key_id is required")
	}
	if strings.TrimSpace(cfg["secret_access_key"]) == "" {
		return s3ConfigError("secret_access_key is required")
	}

	if err := validateS3Endpoint(cfg["endpoint"], preset.EndpointRequired); err != nil {
		return err
	}

	if rawForcePathStyle := strings.TrimSpace(cfg["force_path_style"]); rawForcePathStyle != "" {
		if strings.EqualFold(rawForcePathStyle, "auto") {
			cfg["force_path_style"] = ""
		} else {
			forcePathStyle, err := normalizeS3Bool(rawForcePathStyle)
			if err != nil {
				return s3ConfigError("force_path_style: %v", err)
			}
			cfg["force_path_style"] = forcePathStyle
		}
	}

	disableHTTP2, err := normalizeS3Bool(cfg["disable_http2"])
	if err != nil {
		return s3ConfigError("disable_http2: %v", err)
	}
	cfg["disable_http2"] = disableHTTP2

	for _, key := range []string{"insecure_skip_verify", "directory_markers"} {
		if strings.TrimSpace(cfg[key]) == "" {
			continue
		}
		value, err := normalizeS3Bool(cfg[key])
		if err != nil {
			return s3ConfigError("%s: %v", key, err)
		}
		cfg[key] = value
	}

	switch strings.ToLower(strings.TrimSpace(cfg["list_version"])) {
	case "", "auto":
		cfg["list_version"] = ""
	case "1", "2":
		cfg["list_version"] = strings.TrimSpace(cfg["list_version"])
	default:
		return s3ConfigError("list_version must be 1, 2, or auto")
	}

	switch mode := canonicalS3ETagMD5Mode(cfg["etag_md5"]); mode {
	case "auto", "always", "never":
		cfg["etag_md5"] = mode
	default:
		return s3ConfigError("etag_md5 must be auto, always, or never")
	}

	if raw := strings.TrimSpace(cfg["chunk_size"]); raw != "" {
		if _, err := parseConfiguredS3ChunkSize(raw); err != nil {
			return s3ConfigError("%v", err)
		}
	}

	if raw := strings.TrimSpace(cfg["upload_concurrency"]); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 16 {
			return s3ConfigError("upload_concurrency must be an integer between 1 and 16")
		}
		cfg["upload_concurrency"] = strconv.Itoa(value)
	}
	userAgentSuffix, err := NormalizeS3UserAgentSuffix(cfg["user_agent_suffix"])
	if err != nil {
		return err
	}
	if userAgentSuffix == "" {
		delete(cfg, "user_agent_suffix")
	} else {
		cfg["user_agent_suffix"] = userAgentSuffix
	}
	return nil
}

// NormalizeS3UserAgentSuffix validates the optional label appended to the OpenSync User-Agent.
func NormalizeS3UserAgentSuffix(raw string) (string, error) {
	suffix := strings.TrimSpace(raw)
	if !s3UserAgentSuffixPattern.MatchString(suffix) {
		return "", s3ConfigError("User-Agent 后缀只能包含英文字母、数字、点、下划线和连字符")
	}
	return suffix, nil
}

func validateS3Endpoint(raw string, required bool) error {
	endpoint := strings.TrimSpace(raw)
	if endpoint == "" {
		if required {
			return s3ConfigError("endpoint is required for this provider")
		}
		return nil
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return s3ConfigError("endpoint is not a valid URL: %v", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return s3ConfigError("endpoint scheme must be http or https")
	}
	if parsed.Host == "" {
		return s3ConfigError("endpoint must include a host")
	}
	return nil
}

func normalizeS3Bool(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return "true", nil
	case "0", "false", "no", "off":
		return "false", nil
	default:
		return "", fmt.Errorf("invalid boolean value %q", raw)
	}
}

// canonicalS3ETagMD5Mode maps the user-facing on/off spellings to the values
// accepted by the S3 core (auto, always, never). Unknown values are returned
// trimmed so the core can report them.
func canonicalS3ETagMD5Mode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "auto"
	case "on", "true", "always":
		return "always"
	case "off", "false", "never":
		return "never"
	default:
		return strings.TrimSpace(raw)
	}
}

func s3ConfigError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidS3Config, fmt.Sprintf(format, args...))
}
