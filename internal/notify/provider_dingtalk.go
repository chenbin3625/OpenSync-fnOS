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
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	dingtalkHost = "oapi.dingtalk.com"
	dingtalkPath = "/robot/send"
)

type dingtalkProvider struct{}

func init() {
	Register(&dingtalkProvider{})
}

func (p *dingtalkProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "dingtalk",
		Name:             "钉钉机器人",
		Category:         "im",
		Description:      "通过钉钉群自定义机器人发送 Markdown 或纯文本通知",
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
				Placeholder: "https://oapi.dingtalk.com/robot/send?access_token=...",
				Help:        "仅支持钉钉官方 HTTPS 机器人地址",
			},
			{
				Key:         "secret",
				Label:       "加签密钥",
				InputType:   InputPassword,
				Secret:      true,
				Required:    false,
				Group:       "security",
				Placeholder: "SEC...",
				Help:        "可选。如机器人开启「加签」安全设置，请填写 SEC 开头的密钥",
			},
			{
				Key:         "keyword",
				Label:       "自定义关键词",
				InputType:   InputText,
				Secret:      false,
				Required:    false,
				Group:       "security",
				Placeholder: "例如：OpenSync",
				Help:        "可选。如机器人开启「自定义关键词」，消息标题不含关键词时将自动前置",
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

func (p *dingtalkProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := make(map[string]string)
	normSecrets := make(map[string]string)

	if kw := strings.TrimSpace(cfg["keyword"]); kw != "" {
		normCfg["keyword"] = kw
	}
	msgType := strings.TrimSpace(cfg["msg_type"])
	if msgType == "" {
		msgType = "markdown"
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

func (p *dingtalkProvider) Validate(cfg, secrets map[string]string) error {
	u, err := ParseStrictURL(secrets["webhook_url"], true, true)
	if err != nil {
		return fmt.Errorf("钉钉 Webhook %w", err)
	}
	if !strings.EqualFold(u.Host, dingtalkHost) || u.Path != dingtalkPath {
		return errors.New("仅支持钉钉官方机器人地址 (https://oapi.dingtalk.com/robot/send)")
	}
	if strings.TrimSpace(u.Query().Get("access_token")) == "" {
		return errors.New("钉钉 Webhook 缺少 access_token 参数")
	}
	if err := ValidateNoCRLF(secrets["secret"], cfg["keyword"]); err != nil {
		return err
	}
	switch strings.TrimSpace(cfg["msg_type"]) {
	case "", "markdown", "text":
	default:
		return errors.New("钉钉消息格式仅支持 markdown 或 text")
	}
	return nil
}

func (p *dingtalkProvider) SecretBindings() map[string][]string {
	return nil
}

func (p *dingtalkProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}

	u, err := url.Parse(normSecrets["webhook_url"])
	if err != nil {
		return errors.New("钉钉 Webhook 地址无效")
	}

	title, body := ApplyKeyword(msg, normCfg["keyword"])
	keywordMsg := msg
	keywordMsg.Title = title
	keywordMsg.Body = body

	if secret := normSecrets["secret"]; secret != "" {
		tsTime := msg.Timestamp
		if tsTime.IsZero() {
			tsTime = time.Now()
		}
		ts := strconv.FormatInt(tsTime.UnixMilli(), 10)
		stringToSign := ts + "\n" + secret
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(stringToSign))
		sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))

		q := u.Query()
		q.Set("timestamp", ts)
		q.Set("sign", sign)
		u.RawQuery = q.Encode()
	}

	var payload map[string]any
	if normCfg["msg_type"] == "text" {
		payload = map[string]any{
			"msgtype": "text",
			"text": map[string]string{
				"content": FormatPlainText(keywordMsg),
			},
		}
	} else {
		payload = map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]string{
				"title": title,
				"text":  FormatMarkdown(keywordMsg),
			},
		}
	}

	status, respBody, err := PostJSON(ctx, rt.HTTPClient, http.MethodPost, u.String(), nil, payload, DefaultMaxResponseBytes)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("钉钉机器人请求失败 (HTTP %d)", status)
	}

	var res struct {
		ErrCode *int `json:"errcode"`
	}
	if err := json.Unmarshal(respBody, &res); err != nil || res.ErrCode == nil {
		return errors.New("钉钉机器人响应格式无效")
	}
	if *res.ErrCode != 0 {
		return fmt.Errorf("钉钉机器人未接受通知 (errcode %d)", *res.ErrCode)
	}
	return nil
}
