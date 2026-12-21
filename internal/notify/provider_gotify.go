package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"
)

// GotifyProvider delivers notifications to a self-hosted Gotify server.
type GotifyProvider struct{}

func init() {
	Register(&GotifyProvider{})
}

func (p *GotifyProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "gotify",
		Name:             "Gotify",
		Category:         "push",
		Description:      "通过自建 Gotify 服务器发送 Markdown 通知消息",
		SupportsProxy:    true,
		DefaultProxyMode: "inherit",
		Fields: []FieldSchema{
			{
				Key:         "server_url",
				Label:       "服务器地址",
				InputType:   InputURL,
				Required:    true,
				Placeholder: "https://gotify.example.com",
				Help:        "修改服务器地址后需重新输入 App Token",
				Group:       "basic",
			},
			{
				Key:         "app_token",
				Label:       "App Token",
				InputType:   InputPassword,
				Secret:      true,
				Required:    true,
				Placeholder: "Gotify Application Token",
				Group:       "security",
			},
			{
				Key:          "priority",
				Label:        "优先级",
				InputType:    InputNumber,
				DefaultValue: "5",
				Help:         "消息优先级，范围 0–10",
				Group:        "advanced",
			},
		},
	}
}

func (p *GotifyProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := cloneStringMap(cfg)
	normSecrets := cloneStringMap(secrets)

	normCfg["server_url"] = strings.TrimRight(strings.TrimSpace(normCfg["server_url"]), "/")
	priority := strings.TrimSpace(normCfg["priority"])
	if priority == "" {
		priority = "5"
	}
	normCfg["priority"] = priority

	normSecrets["app_token"] = strings.TrimSpace(normSecrets["app_token"])
	return normCfg, normSecrets
}

func (p *GotifyProvider) SecretBindings() map[string][]string {
	return map[string][]string{
		"app_token": {"server_url"},
	}
}

func (p *GotifyProvider) Validate(cfg, secrets map[string]string) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)

	if _, err := ParseStrictURL(normCfg["server_url"], false, false); err != nil {
		return fmt.Errorf("Gotify 服务器地址无效：%s", err.Error())
	}
	token := normSecrets["app_token"]
	if token == "" {
		return errors.New("请填写 Gotify App Token")
	}
	if err := ValidateNoCRLF(token); err != nil || gotifyHasWhitespace(token) {
		return errors.New("Gotify App Token 不能包含空白或换行字符")
	}
	if _, err := ParseIntRange(normCfg["priority"], 5, 0, 10); err != nil {
		return fmt.Errorf("Gotify 优先级无效：%s", err.Error())
	}
	return nil
}

func (p *GotifyProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}
	priority, err := ParseIntRange(normCfg["priority"], 5, 0, 10)
	if err != nil {
		return fmt.Errorf("Gotify 优先级无效：%s", err.Error())
	}

	payload := map[string]any{
		"title":    msg.Title,
		"message":  FormatMarkdown(msg),
		"priority": priority,
		"extras": map[string]any{
			"client::display": map[string]string{
				"contentType": "text/markdown",
			},
		},
	}
	headers := map[string]string{
		"X-Gotify-Key": normSecrets["app_token"],
	}

	endpoint := normCfg["server_url"] + "/message"
	status, body, err := PostJSON(ctx, rt.HTTPClient, http.MethodPost, endpoint, headers, payload, DefaultMaxResponseBytes)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("Gotify 接口返回 HTTP %d", status)
	}

	var result struct {
		ID *int64 `json:"id"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.ID == nil || *result.ID <= 0 {
		return errors.New("Gotify 未接受通知")
	}
	return nil
}

func gotifyHasWhitespace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}
