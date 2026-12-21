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
	"unicode"
)

const telegramDefaultAPIBaseURL = "https://api.telegram.org"

var telegramBotTokenRe = regexp.MustCompile(`^\d+:[A-Za-z0-9_-]+$`)

// TelegramProvider delivers notifications via the Telegram Bot API.
type TelegramProvider struct{}

func init() {
	Register(&TelegramProvider{})
}

func (p *TelegramProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "telegram",
		Name:             "Telegram Bot",
		Category:         "push",
		Description:      "通过 Telegram Bot 发送 HTML 格式通知消息",
		SupportsProxy:    true,
		DefaultProxyMode: "inherit",
		Fields: []FieldSchema{
			{
				Key:         "bot_token",
				Label:       "Bot Token",
				InputType:   InputPassword,
				Secret:      true,
				Required:    true,
				Placeholder: "123456:ABC-DEF...",
				Help:        "来自 @BotFather 的 Bot Token",
				Group:       "security",
			},
			{
				Key:         "chat_id",
				Label:       "Chat ID",
				InputType:   InputText,
				Required:    true,
				Placeholder: "-1001234567890 或 @channel",
				Group:       "basic",
			},
			{
				Key:          "api_base_url",
				Label:        "API 地址",
				InputType:    InputURL,
				DefaultValue: telegramDefaultAPIBaseURL,
				Placeholder:  telegramDefaultAPIBaseURL,
				Help:         "默认官方地址，如使用自建反代可修改（修改后需重新输入 Bot Token）",
				Group:        "advanced",
			},
			{
				Key:         "message_thread_id",
				Label:       "话题 ID",
				InputType:   InputNumber,
				Placeholder: "可选，群组话题 ID",
				Group:       "advanced",
			},
			{
				Key:          "disable_notification",
				Label:        "静默发送",
				InputType:    InputSwitch,
				DefaultValue: "false",
				Group:        "advanced",
			},
		},
	}
}

func (p *TelegramProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := cloneStringMap(cfg)
	normSecrets := cloneStringMap(secrets)

	baseURL := strings.TrimSpace(normCfg["api_base_url"])
	if baseURL == "" {
		baseURL = telegramDefaultAPIBaseURL
	}
	normCfg["api_base_url"] = strings.TrimRight(baseURL, "/")
	normCfg["chat_id"] = strings.TrimSpace(normCfg["chat_id"])
	normCfg["message_thread_id"] = strings.TrimSpace(normCfg["message_thread_id"])
	normCfg["disable_notification"] = strconv.FormatBool(ParseBoolString(normCfg["disable_notification"], false))

	normSecrets["bot_token"] = strings.TrimSpace(normSecrets["bot_token"])
	return normCfg, normSecrets
}

func (p *TelegramProvider) SecretBindings() map[string][]string {
	return map[string][]string{
		"bot_token": {"api_base_url"},
	}
}

func (p *TelegramProvider) Validate(cfg, secrets map[string]string) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)

	if _, err := ParseStrictURL(normCfg["api_base_url"], false, false); err != nil {
		return fmt.Errorf("Telegram API 地址无效：%s", err.Error())
	}
	token := normSecrets["bot_token"]
	if !telegramBotTokenRe.MatchString(token) {
		return errors.New("Telegram Bot Token 格式无效")
	}
	chatID := normCfg["chat_id"]
	if chatID == "" {
		return errors.New("请填写 Telegram Chat ID")
	}
	if err := ValidateNoCRLF(chatID); err != nil || telegramHasWhitespace(chatID) {
		return errors.New("Telegram Chat ID 不能包含空白或换行字符")
	}
	if _, err := ParseIntRange(normCfg["message_thread_id"], 0, 1, 2147483647); err != nil {
		return fmt.Errorf("Telegram 话题 ID 无效：%s", err.Error())
	}
	return nil
}

func (p *TelegramProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}
	tid, err := ParseIntRange(normCfg["message_thread_id"], 0, 1, 2147483647)
	if err != nil {
		return fmt.Errorf("Telegram 话题 ID 无效：%s", err.Error())
	}

	payload := map[string]any{
		"chat_id":                  normCfg["chat_id"],
		"text":                     FormatHTML(msg),
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
		"disable_notification":     ParseBoolString(normCfg["disable_notification"], false),
	}
	if tid > 0 {
		payload["message_thread_id"] = tid
	}

	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", normCfg["api_base_url"], normSecrets["bot_token"])
	status, body, err := PostJSON(ctx, rt.HTTPClient, http.MethodPost, endpoint, nil, payload, DefaultMaxResponseBytes)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("Telegram 接口返回 HTTP %d", status)
	}

	var result struct {
		OK        bool `json:"ok"`
		ErrorCode *int `json:"error_code"`
	}
	if err := json.Unmarshal(body, &result); err != nil || !result.OK {
		if result.ErrorCode != nil && *result.ErrorCode != 0 {
			return fmt.Errorf("Telegram 未接受通知（错误码 %d）", *result.ErrorCode)
		}
		return errors.New("Telegram 未接受通知")
	}
	return nil
}

func telegramHasWhitespace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}
