package notify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"
)

const ntfyDefaultServerURL = "https://ntfy.sh"

// NtfyProvider delivers notifications via ntfy JSON publish API.
type NtfyProvider struct{}

func init() {
	Register(&NtfyProvider{})
}

func (p *NtfyProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "ntfy",
		Name:             "ntfy",
		Category:         "push",
		Description:      "通过 ntfy 服务以 JSON 格式推送通知到指定主题",
		SupportsProxy:    true,
		DefaultProxyMode: "inherit",
		Fields: []FieldSchema{
			{
				Key:          "server_url",
				Label:        "服务器地址",
				InputType:    InputURL,
				DefaultValue: ntfyDefaultServerURL,
				Placeholder:  ntfyDefaultServerURL,
				Help:         "修改服务器地址后需重新输入 Access Token",
				Group:        "basic",
			},
			{
				Key:         "topic",
				Label:       "主题",
				InputType:   InputText,
				Required:    true,
				Placeholder: "opensync-alerts",
				Group:       "basic",
			},
			{
				Key:         "access_token",
				Label:       "Access Token",
				InputType:   InputPassword,
				Secret:      true,
				Required:    false,
				Placeholder: "可选，Bearer Access Token",
				Group:       "security",
			},
			{
				Key:          "priority",
				Label:        "优先级",
				InputType:    InputSelect,
				DefaultValue: "3",
				Options: []FieldOption{
					{Label: "1 - 最低", Value: "1"},
					{Label: "2 - 低", Value: "2"},
					{Label: "3 - 默认", Value: "3"},
					{Label: "4 - 高", Value: "4"},
					{Label: "5 - 紧急", Value: "5"},
				},
				Group: "advanced",
			},
			{
				Key:         "tags",
				Label:       "标签",
				InputType:   InputText,
				Placeholder: "可选，逗号分隔，如 warning,backup",
				Group:       "advanced",
			},
		},
	}
}

func (p *NtfyProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := cloneStringMap(cfg)
	normSecrets := cloneStringMap(secrets)

	serverURL := strings.TrimSpace(normCfg["server_url"])
	if serverURL == "" {
		serverURL = ntfyDefaultServerURL
	}
	normCfg["server_url"] = strings.TrimRight(serverURL, "/")
	normCfg["topic"] = strings.TrimSpace(normCfg["topic"])
	priority := strings.TrimSpace(normCfg["priority"])
	if priority == "" {
		priority = "3"
	}
	normCfg["priority"] = priority
	normCfg["tags"] = strings.TrimSpace(normCfg["tags"])

	normSecrets["access_token"] = strings.TrimSpace(normSecrets["access_token"])
	return normCfg, normSecrets
}

func (p *NtfyProvider) SecretBindings() map[string][]string {
	return map[string][]string{
		"access_token": {"server_url"},
	}
}

func (p *NtfyProvider) Validate(cfg, secrets map[string]string) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)

	if _, err := ParseStrictURL(normCfg["server_url"], false, false); err != nil {
		return fmt.Errorf("ntfy 服务器地址无效：%s", err.Error())
	}
	topic := normCfg["topic"]
	if topic == "" {
		return errors.New("请填写 ntfy 主题")
	}
	if err := ValidateNoCRLF(topic); err != nil || hasControlChar(topic) || ntfyHasWhitespace(topic) || strings.ContainsAny(topic, "/?#") {
		return errors.New("ntfy 主题不能包含空白、控制字符或 / ? #")
	}
	if token := normSecrets["access_token"]; token != "" {
		if err := ValidateNoCRLF(token); err != nil || ntfyHasWhitespace(token) {
			return errors.New("ntfy Access Token 不能包含空白或换行字符")
		}
	}
	if _, err := ParseIntRange(normCfg["priority"], 3, 1, 5); err != nil {
		return fmt.Errorf("ntfy 优先级无效：%s", err.Error())
	}
	if err := ValidateNoCRLF(normCfg["tags"]); err != nil {
		return errors.New("ntfy 标签不能包含换行符或空字符")
	}
	return nil
}

func (p *NtfyProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}
	priority, err := ParseIntRange(normCfg["priority"], 3, 1, 5)
	if err != nil {
		return fmt.Errorf("ntfy 优先级无效：%s", err.Error())
	}

	payload := map[string]any{
		"topic":    normCfg["topic"],
		"title":    msg.Title,
		"message":  msg.Body,
		"priority": priority,
	}
	if tags := parseNtfyTags(normCfg["tags"]); len(tags) > 0 {
		payload["tags"] = tags
	}

	var headers map[string]string
	if normSecrets["access_token"] != "" {
		headers = map[string]string{
			"Authorization": "Bearer " + normSecrets["access_token"],
		}
	}

	status, _, err := PostJSON(ctx, rt.HTTPClient, http.MethodPost, normCfg["server_url"], headers, payload, DefaultMaxResponseBytes)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("ntfy 接口返回 HTTP %d", status)
	}
	return nil
}

func ntfyHasWhitespace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func parseNtfyTags(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	tags := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			tags = append(tags, t)
		}
	}
	return tags
}
