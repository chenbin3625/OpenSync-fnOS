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

const defaultPushPlusEndpoint = "https://www.pushplus.plus/send"

var pushplusTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)

type pushplusProvider struct {
	endpoint string
}

func init() {
	Register(&pushplusProvider{})
}

func (p *pushplusProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "pushplus",
		Name:             "PushPlus",
		Category:         "im",
		Description:      "通过 PushPlus 向微信、企业微信、邮件等渠道推送通知",
		SupportsProxy:    true,
		DefaultProxyMode: "direct",
		Fields: []FieldSchema{
			{
				Key:         "token",
				Label:       "Token",
				InputType:   InputPassword,
				Secret:      true,
				Required:    true,
				Group:       "basic",
				Placeholder: "PushPlus Token",
			},
			{
				Key:          "channel",
				Label:        "推送渠道",
				InputType:    InputSelect,
				DefaultValue: "wechat",
				Group:        "basic",
				Options: []FieldOption{
					{Label: "微信公众号", Value: "wechat"},
					{Label: "Webhook", Value: "webhook"},
					{Label: "企业微信", Value: "cp"},
					{Label: "邮件", Value: "mail"},
					{Label: "短信", Value: "sms"},
				},
			},
			{
				Key:          "template",
				Label:        "消息模板",
				InputType:    InputSelect,
				DefaultValue: "markdown",
				Group:        "advanced",
				Options: []FieldOption{
					{Label: "Markdown", Value: "markdown"},
					{Label: "纯文本", Value: "txt"},
					{Label: "HTML", Value: "html"},
				},
			},
			{
				Key:         "topic",
				Label:       "群组编码",
				InputType:   InputText,
				Group:       "advanced",
				Placeholder: "可选，群组编码（一对多推送）",
			},
		},
	}
}

func (p *pushplusProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := make(map[string]string)
	normSecrets := make(map[string]string)

	channel := strings.TrimSpace(cfg["channel"])
	if channel == "" {
		channel = "wechat"
	}
	normCfg["channel"] = channel

	template := strings.TrimSpace(cfg["template"])
	if template == "" {
		template = "markdown"
	}
	normCfg["template"] = template

	if topic := strings.TrimSpace(cfg["topic"]); topic != "" {
		normCfg["topic"] = topic
	}
	if token := strings.TrimSpace(secrets["token"]); token != "" {
		normSecrets["token"] = token
	}
	return normCfg, normSecrets
}

func (p *pushplusProvider) Validate(cfg, secrets map[string]string) error {
	token := strings.TrimSpace(secrets["token"])
	if !pushplusTokenPattern.MatchString(token) {
		return errors.New("PushPlus Token 格式无效")
	}
	switch strings.TrimSpace(cfg["channel"]) {
	case "", "wechat", "webhook", "cp", "mail", "sms":
	default:
		return errors.New("PushPlus 推送渠道不支持")
	}
	switch strings.TrimSpace(cfg["template"]) {
	case "", "markdown", "txt", "html":
	default:
		return errors.New("PushPlus 消息模板仅支持 markdown、txt 或 html")
	}
	if err := ValidateNoCRLF(cfg["topic"]); err != nil {
		return err
	}
	return nil
}

func (p *pushplusProvider) SecretBindings() map[string][]string {
	return nil
}

func (p *pushplusProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}

	var content string
	switch normCfg["template"] {
	case "txt":
		content = FormatPlainText(msg)
	case "html":
		content = FormatHTML(msg)
	default:
		content = FormatMarkdown(msg)
	}

	payload := map[string]string{
		"token":    normSecrets["token"],
		"title":    msg.Title,
		"content":  content,
		"template": normCfg["template"],
		"channel":  normCfg["channel"],
	}
	if topic := normCfg["topic"]; topic != "" {
		payload["topic"] = topic
	}

	endpoint := strings.TrimSpace(p.endpoint)
	if endpoint == "" {
		endpoint = defaultPushPlusEndpoint
	}

	status, respBody, err := PostJSON(ctx, rt.HTTPClient, http.MethodPost, endpoint, nil, payload, DefaultMaxResponseBytes)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("PushPlus 请求失败 (HTTP %d)", status)
	}

	var res struct {
		Code *int `json:"code"`
	}
	if err := json.Unmarshal(respBody, &res); err != nil || res.Code == nil {
		return errors.New("PushPlus 响应格式无效")
	}
	if *res.Code != 200 {
		return fmt.Errorf("PushPlus 未接受通知 (code %d)", *res.Code)
	}
	return nil
}
