package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const barkDefaultServerURL = "https://api.day.app"

var barkDeviceKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// BarkProvider delivers push notifications to iOS devices via Bark.
type BarkProvider struct{}

func init() {
	Register(&BarkProvider{})
}

func (p *BarkProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "bark",
		Name:             "Bark (iOS)",
		Category:         "push",
		Description:      "通过 Bark 推送通知到 iOS 设备",
		SupportsProxy:    true,
		DefaultProxyMode: "inherit",
		Fields: []FieldSchema{
			{
				Key:         "device_key",
				Label:       "Device Key",
				InputType:   InputPassword,
				Secret:      true,
				Required:    true,
				Placeholder: "单个或多个 Device Key（逗号分隔）",
				Group:       "basic",
			},
			{
				Key:          "server_url",
				Label:        "服务器地址",
				InputType:    InputURL,
				DefaultValue: barkDefaultServerURL,
				Placeholder:  barkDefaultServerURL,
				Help:         "修改服务器地址后需重新输入 Device Key",
				Group:        "advanced",
			},
			{
				Key:          "group",
				Label:        "消息分组",
				InputType:    InputText,
				DefaultValue: "OpenSync",
				Placeholder:  "OpenSync",
				Group:        "basic",
			},
			{
				Key:          "level",
				Label:        "通知级别",
				InputType:    InputSelect,
				DefaultValue: "active",
				Options: []FieldOption{
					{Label: "默认 (active)", Value: "active"},
					{Label: "时效性 (timeSensitive)", Value: "timeSensitive"},
					{Label: "静默 (passive)", Value: "passive"},
					{Label: "重要警告 (critical)", Value: "critical"},
				},
				Group: "advanced",
			},
			{
				Key:         "sound",
				Label:       "提示音",
				InputType:   InputText,
				Placeholder: "可选，如 alarm、bell",
				Group:       "advanced",
			},
			{
				Key:         "icon",
				Label:       "图标地址",
				InputType:   InputURL,
				Placeholder: "可选，图标 HTTP/HTTPS 地址",
				Group:       "advanced",
			},
			{
				Key:          "is_archive",
				Label:        "保存历史记录",
				InputType:    InputSwitch,
				DefaultValue: "true",
				Group:        "advanced",
			},
		},
	}
}

func (p *BarkProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := cloneStringMap(cfg)
	normSecrets := cloneStringMap(secrets)

	serverURL := strings.TrimSpace(normCfg["server_url"])
	if serverURL == "" {
		serverURL = barkDefaultServerURL
	}
	normCfg["server_url"] = strings.TrimRight(serverURL, "/")

	group := strings.TrimSpace(normCfg["group"])
	if group == "" {
		group = "OpenSync"
	}
	normCfg["group"] = group

	level := strings.TrimSpace(normCfg["level"])
	if level == "" {
		level = "active"
	}
	normCfg["level"] = level
	normCfg["sound"] = strings.TrimSpace(normCfg["sound"])
	normCfg["icon"] = strings.TrimSpace(normCfg["icon"])
	normCfg["is_archive"] = strconv.FormatBool(ParseBoolString(normCfg["is_archive"], true))

	normSecrets["device_key"] = strings.TrimSpace(normSecrets["device_key"])
	return normCfg, normSecrets
}

func (p *BarkProvider) SecretBindings() map[string][]string {
	return map[string][]string{
		"device_key": {"server_url"},
	}
}

func (p *BarkProvider) Validate(cfg, secrets map[string]string) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)

	if _, err := ParseStrictURL(normCfg["server_url"], false, false); err != nil {
		return fmt.Errorf("Bark 服务器地址无效：%s", err.Error())
	}
	if _, err := parseBarkDeviceKeys(normSecrets["device_key"]); err != nil {
		return err
	}
	switch normCfg["level"] {
	case "active", "timeSensitive", "passive", "critical":
	default:
		return errors.New("Bark 通知级别无效")
	}
	if normCfg["icon"] != "" {
		if _, err := ParseStrictURL(normCfg["icon"], false, true); err != nil {
			return fmt.Errorf("Bark 图标地址无效：%s", err.Error())
		}
	}
	if err := ValidateNoCRLF(normCfg["group"], normCfg["sound"]); err != nil {
		return errors.New("Bark 分组或提示音不能包含换行符或空字符")
	}
	return nil
}

func (p *BarkProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}
	keys, err := parseBarkDeviceKeys(normSecrets["device_key"])
	if err != nil {
		return err
	}

	isArchive := 0
	if ParseBoolString(normCfg["is_archive"], true) {
		isArchive = 1
	}
	payload := map[string]any{
		"title":     msg.Title,
		"body":      msg.Body,
		"group":     normCfg["group"],
		"level":     normCfg["level"],
		"isArchive": isArchive,
	}
	if normCfg["sound"] != "" {
		payload["sound"] = normCfg["sound"]
	}
	if normCfg["icon"] != "" {
		payload["icon"] = normCfg["icon"]
	}
	if len(keys) == 1 {
		payload["device_key"] = keys[0]
	} else {
		payload["device_keys"] = keys
	}

	endpoint := normCfg["server_url"] + "/push"
	status, body, err := PostJSON(ctx, rt.HTTPClient, http.MethodPost, endpoint, nil, payload, DefaultMaxResponseBytes)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("Bark 接口返回 HTTP %d", status)
	}

	var result struct {
		Code *int `json:"code"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.Code == nil || *result.Code != 200 {
		if result.Code != nil {
			return fmt.Errorf("Bark 未接受通知（错误码 %d）", *result.Code)
		}
		return errors.New("Bark 未接受通知")
	}
	return nil
}

func parseBarkDeviceKeys(raw string) ([]string, error) {
	if err := ValidateNoCRLF(raw); err != nil {
		return nil, errors.New("Bark Device Key 不能包含换行符或空字符")
	}
	parts := strings.Split(raw, ",")
	keys := make([]string, 0, len(parts))
	for _, p := range parts {
		k := strings.TrimSpace(p)
		if k == "" {
			continue
		}
		if !barkDeviceKeyRe.MatchString(k) {
			return nil, errors.New("Bark Device Key 格式无效，仅支持字母、数字、下划线和连字符")
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil, errors.New("请填写至少一个 Bark Device Key")
	}
	return keys, nil
}
