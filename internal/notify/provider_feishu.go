package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const feishuHookPathPrefix = "/open-apis/bot/v2/hook/"

type feishuProvider struct{}

func init() {
	Register(&feishuProvider{})
}

func (p *feishuProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "feishu",
		Name:             "飞书 / Lark 机器人",
		Category:         "im",
		Description:      "通过飞书或 Lark 群自定义机器人发送状态卡片或纯文本通知",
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
				Placeholder: "https://open.feishu.cn/open-apis/bot/v2/hook/...",
				Help:        "支持飞书 (open.feishu.cn) 与 Lark (open.larksuite.com) 官方 HTTPS 机器人地址",
			},
			{
				Key:         "secret",
				Label:       "签名校验密钥",
				InputType:   InputPassword,
				Secret:      true,
				Required:    false,
				Group:       "security",
				Placeholder: "签名校验密钥",
				Help:        "可选。如机器人开启「签名校验」，请填写密钥",
			},
			{
				Key:         "keyword",
				Label:       "自定义关键词",
				InputType:   InputText,
				Secret:      false,
				Required:    false,
				Group:       "security",
				Placeholder: "例如：OpenSync",
				Help:        "可选。如机器人开启「自定义关键词」，将自动补全到标题",
			},
			{
				Key:          "msg_type",
				Label:        "消息格式",
				InputType:    InputSelect,
				DefaultValue: "interactive",
				Group:        "advanced",
				Options: []FieldOption{
					{Label: "状态卡片", Value: "interactive"},
					{Label: "纯文本", Value: "text"},
				},
			},
		},
	}
}

func (p *feishuProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := make(map[string]string)
	normSecrets := make(map[string]string)

	if kw := strings.TrimSpace(cfg["keyword"]); kw != "" {
		normCfg["keyword"] = kw
	}
	msgType := strings.TrimSpace(cfg["msg_type"])
	if msgType == "" {
		msgType = "interactive"
	}
	normCfg["msg_type"] = msgType

	if u := strings.TrimSpace(secrets["webhook_url"]); u != "" {
		normSecrets["webhook_url"] = u
	}
	if sec := strings.TrimSpace(secrets["secret"]); sec != "" {
		normSecrets["secret"] = sec
	}
	return normCfg, normSecrets
}

func (p *feishuProvider) Validate(cfg, secrets map[string]string) error {
	u, err := ParseStrictURL(secrets["webhook_url"], true, false)
	if err != nil {
		return fmt.Errorf("飞书 Webhook %w", err)
	}
	host := strings.ToLower(u.Host)
	if host != "open.feishu.cn" && host != "open.larksuite.com" {
		return errors.New("仅支持飞书 (open.feishu.cn) 或 Lark (open.larksuite.com) 官方机器人地址")
	}
	if !strings.HasPrefix(u.Path, feishuHookPathPrefix) {
		return errors.New("飞书 Webhook 路径必须以 /open-apis/bot/v2/hook/ 开头")
	}
	hookID := strings.TrimPrefix(u.Path, feishuHookPathPrefix)
	if hookID == "" || strings.Contains(hookID, "/") {
		return errors.New("飞书 Webhook 缺少有效的 hook ID")
	}
	if err := ValidateNoCRLF(secrets["secret"], cfg["keyword"]); err != nil {
		return err
	}
	switch strings.TrimSpace(cfg["msg_type"]) {
	case "", "interactive", "text":
	default:
		return errors.New("飞书消息格式仅支持 interactive 或 text")
	}
	return nil
}

func (p *feishuProvider) SecretBindings() map[string][]string {
	return nil
}

func (p *feishuProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}

	title, body := ApplyKeyword(msg, normCfg["keyword"])
	keywordMsg := msg
	keywordMsg.Title = title
	keywordMsg.Body = body

	var payload map[string]any
	if normCfg["msg_type"] == "text" {
		payload = map[string]any{
			"msg_type": "text",
			"content": map[string]string{
				"text": FormatPlainText(keywordMsg),
			},
		}
	} else {
		label := msg.EventLabel
		if label == "" {
			label = eventDisplayLabel(msg.EventType)
		}
		content := fmt.Sprintf("**事件**：%s · **级别**：%s", label, SeverityLabel(msg.Severity))
		if body != "" {
			content = body + "\n\n" + content
		}
		payload = map[string]any{
			"msg_type": "interactive",
			"card": map[string]any{
				"header": map[string]any{
					"template": feishuHeaderColor(msg.Severity),
					"title": map[string]string{
						"tag":     "plain_text",
						"content": title,
					},
				},
				"elements": []map[string]string{
					{
						"tag":     "markdown",
						"content": content,
					},
				},
			},
		}
	}

	if secret := normSecrets["secret"]; secret != "" {
		tsTime := msg.Timestamp
		if tsTime.IsZero() {
			tsTime = time.Now()
		}
		ts := strconv.FormatInt(tsTime.Unix(), 10)
		stringToSign := ts + "\n" + secret
		mac := hmac.New(sha256.New, []byte(stringToSign))
		payload["timestamp"] = ts
		payload["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}

	status, respBody, err := PostJSON(ctx, rt.HTTPClient, http.MethodPost, normSecrets["webhook_url"], nil, payload, DefaultMaxResponseBytes)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("飞书机器人请求失败 (HTTP %d)", status)
	}

	var res struct {
		Code       *int `json:"code"`
		StatusCode *int `json:"StatusCode"`
	}
	if err := json.Unmarshal(respBody, &res); err != nil || (res.Code == nil && res.StatusCode == nil) {
		return errors.New("飞书机器人响应格式无效")
	}
	if res.Code != nil && *res.Code != 0 {
		return fmt.Errorf("飞书机器人未接受通知 (code %d)", *res.Code)
	}
	if res.StatusCode != nil && *res.StatusCode != 0 {
		return fmt.Errorf("飞书机器人未接受通知 (StatusCode %d)", *res.StatusCode)
	}
	return nil
}

func feishuHeaderColor(s Severity) string {
	switch s {
	case SeverityCritical:
		return "red"
	case SeverityWarning:
		return "orange"
	case SeverityResolved:
		return "green"
	case SeverityInfo:
		return "blue"
	default:
		return "blue"
	}
}
