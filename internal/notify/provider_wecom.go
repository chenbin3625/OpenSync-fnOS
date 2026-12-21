package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

const (
	wecomHost          = "qyapi.weixin.qq.com"
	wecomWebhookPath   = "/cgi-bin/webhook/send"
	wecomWebhookPrefix = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key="
)

var wecomKeyPattern = regexp.MustCompile(`^[A-Za-z0-9-]{8,128}$`)

type wecomProvider struct{}

func init() {
	Register(&wecomProvider{})
}

func (p *wecomProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "wecom",
		Name:             "企业微信机器人",
		Category:         "im",
		Description:      "通过企业微信群机器人发送 Markdown 或纯文本通知",
		SupportsProxy:    true,
		DefaultProxyMode: "direct",
		Fields: []FieldSchema{
			{
				Key:         "webhook_url",
				Label:       "Webhook 地址",
				InputType:   InputURL,
				Secret:      true,
				Required:    true,
				Group:       "basic",
				Placeholder: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=...",
				Help:        "仅支持企业微信官方群机器人 HTTPS 地址（也可直接粘贴 key）",
			},
			{
				Key:          "msg_type",
				Label:        "消息格式",
				InputType:    InputSelect,
				DefaultValue: "markdown",
				Group:        "advanced",
				Options: []FieldOption{
					{Label: "Markdown", Value: "markdown"},
					{Label: "纯文本", Value: "text"},
				},
			},
		},
	}
}

func (p *wecomProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := make(map[string]string)
	normSecrets := make(map[string]string)

	msgType := strings.TrimSpace(cfg["msg_type"])
	if msgType == "" {
		msgType = "markdown"
	}
	normCfg["msg_type"] = msgType

	rawURL := strings.TrimSpace(secrets["webhook_url"])
	if rawURL != "" {
		if !strings.Contains(rawURL, "://") && wecomKeyPattern.MatchString(rawURL) {
			rawURL = wecomWebhookPrefix + rawURL
		}
		normSecrets["webhook_url"] = rawURL
	}
	return normCfg, normSecrets
}

func (p *wecomProvider) Validate(cfg, secrets map[string]string) error {
	u, err := ParseStrictURL(secrets["webhook_url"], true, true)
	if err != nil {
		return fmt.Errorf("企业微信 Webhook %w", err)
	}
	if !strings.EqualFold(u.Host, wecomHost) || u.Path != wecomWebhookPath {
		return errors.New("仅支持企业微信官方群机器人地址 (https://qyapi.weixin.qq.com/cgi-bin/webhook/send)")
	}
	if strings.TrimSpace(u.Query().Get("key")) == "" {
		return errors.New("企业微信 Webhook 缺少 key 参数")
	}
	switch strings.TrimSpace(cfg["msg_type"]) {
	case "", "markdown", "text":
	default:
		return errors.New("企业微信消息格式仅支持 markdown 或 text")
	}
	return nil
}

func (p *wecomProvider) SecretBindings() map[string][]string {
	return nil
}

func (p *wecomProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}

	var payload map[string]any
	if normCfg["msg_type"] == "text" {
		payload = map[string]any{
			"msgtype": "text",
			"text": map[string]string{
				"content": FormatPlainText(msg),
			},
		}
	} else {
		payload = map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]string{
				"content": formatWeComMarkdown(msg),
			},
		}
	}

	status, respBody, err := PostJSON(ctx, rt.HTTPClient, http.MethodPost, normSecrets["webhook_url"], nil, payload, DefaultMaxResponseBytes)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("企业微信机器人请求失败 (HTTP %d)", status)
	}

	var res struct {
		ErrCode *int `json:"errcode"`
	}
	if err := json.Unmarshal(respBody, &res); err != nil || res.ErrCode == nil {
		return errors.New("企业微信机器人响应格式无效")
	}
	if *res.ErrCode != 0 {
		return fmt.Errorf("企业微信机器人未接受通知 (errcode %d)", *res.ErrCode)
	}
	return nil
}

func formatWeComMarkdown(msg Message) string {
	color := "info"
	switch msg.Severity {
	case SeverityCritical, SeverityWarning:
		color = "warning"
	case SeverityResolved, SeverityInfo:
		color = "info"
	}
	label := msg.EventLabel
	if label == "" {
		label = eventDisplayLabel(msg.EventType)
	}
	sevLabel := SeverityLabel(msg.Severity)
	if msg.Body == "" {
		return fmt.Sprintf("**<font color=\"%s\">%s</font>**\n> 事件：%s · 级别：%s", color, msg.Title, label, sevLabel)
	}
	return fmt.Sprintf("**<font color=\"%s\">%s</font>**\n%s\n> 事件：%s · 级别：%s", color, msg.Title, msg.Body, label, sevLabel)
}
