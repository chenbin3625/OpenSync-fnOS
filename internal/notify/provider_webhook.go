package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// WebhookProvider delivers structured JSON notifications to an arbitrary HTTP(S) webhook.
type WebhookProvider struct{}

func init() {
	Register(&WebhookProvider{})
}

func (p *WebhookProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "webhook",
		Name:             "通用 Webhook",
		Category:         "webhook",
		Description:      "向自定义 HTTP/HTTPS 接口推送结构化 JSON 通知（可选 HMAC-SHA256 签名）",
		SupportsProxy:    true,
		DefaultProxyMode: "inherit",
		Fields: []FieldSchema{
			{
				Key:         "url",
				Label:       "Webhook 地址",
				InputType:   InputURL,
				Secret:      true,
				Required:    true,
				Placeholder: "https://example.com/webhook",
				Group:       "basic",
			},
			{
				Key:          "method",
				Label:        "请求方法",
				InputType:    InputSelect,
				DefaultValue: http.MethodPost,
				Options: []FieldOption{
					{Label: "POST", Value: http.MethodPost},
					{Label: "PUT", Value: http.MethodPut},
				},
				Group: "advanced",
			},
			{
				Key:         "signing_secret",
				Label:       "签名密钥",
				InputType:   InputPassword,
				Secret:      true,
				Required:    false,
				Placeholder: "可选，用于计算 X-OpenSync-Signature-256",
				Group:       "security",
			},
			{
				Key:         "auth_header",
				Label:       "Authorization 请求头",
				InputType:   InputPassword,
				Secret:      true,
				Required:    false,
				Placeholder: "可选，如 Bearer <token>",
				Group:       "security",
			},
		},
	}
}

func (p *WebhookProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := cloneStringMap(cfg)
	normSecrets := cloneStringMap(secrets)

	method := strings.ToUpper(strings.TrimSpace(normCfg["method"]))
	if method == "" {
		method = http.MethodPost
	}
	normCfg["method"] = method

	normSecrets["url"] = strings.TrimSpace(normSecrets["url"])
	return normCfg, normSecrets
}

func (p *WebhookProvider) SecretBindings() map[string][]string {
	return map[string][]string{
		"signing_secret": {"url"},
		"auth_header":    {"url"},
	}
}

func (p *WebhookProvider) Validate(cfg, secrets map[string]string) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)

	if _, err := ParseStrictURL(normSecrets["url"], false, true); err != nil {
		return fmt.Errorf("Webhook 地址无效：%s", err.Error())
	}
	switch normCfg["method"] {
	case http.MethodPost, http.MethodPut:
	default:
		return errors.New("Webhook 请求方法仅支持 POST 或 PUT")
	}
	if err := ValidateNoCRLF(normSecrets["signing_secret"], normSecrets["auth_header"]); err != nil {
		return errors.New("Webhook 签名密钥或 Authorization 请求头不能包含换行符或空字符")
	}
	return nil
}

func (p *WebhookProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}

	ts := msg.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	rawBody, err := json.Marshal(map[string]any{
		"id":         msg.ID,
		"event_type": msg.EventType,
		"phase":      string(msg.Phase),
		"severity":   string(msg.Severity),
		"title":      msg.Title,
		"message":    msg.Body,
		"timestamp":  ts.Unix(),
	})
	if err != nil {
		return errors.New("Webhook 请求体序列化失败")
	}

	headers := map[string]string{
		"Content-Type":    "application/json; charset=utf-8",
		"Idempotency-Key": msg.ID,
	}
	if auth := normSecrets["auth_header"]; auth != "" {
		headers["Authorization"] = auth
	}
	if secret := normSecrets["signing_secret"]; secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(rawBody)
		headers["X-OpenSync-Signature-256"] = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}

	status, _, err := PostJSON(ctx, rt.HTTPClient, normCfg["method"], normSecrets["url"], headers, rawBody, DefaultMaxResponseBytes)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("Webhook 接收端返回 HTTP %d", status)
	}
	return nil
}
