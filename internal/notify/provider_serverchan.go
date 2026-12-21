package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const (
	defaultServerChanTurboBaseURL = "https://sctapi.ftqq.com"
	defaultServerChanSC3Suffix    = "push.ft07.com"
)

var (
	serverchanTurboPattern = regexp.MustCompile(`^SCT[A-Za-z0-9]+$`)
	serverchanSC3Pattern   = regexp.MustCompile(`^sctp(\d+)t[A-Za-z0-9]+$`)
)

type serverchanProvider struct {
	turboBaseURL    string
	sc3DomainSuffix string
}

func init() {
	Register(&serverchanProvider{})
}

func (p *serverchanProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "serverchan",
		Name:             "Server酱",
		Category:         "im",
		Description:      "通过 Server酱 Turbo 或 Server酱³ 推送通知消息",
		SupportsProxy:    true,
		DefaultProxyMode: "direct",
		Fields: []FieldSchema{
			{
				Key:         "send_key",
				Label:       "SendKey",
				InputType:   InputPassword,
				Secret:      true,
				Required:    true,
				Group:       "basic",
				Placeholder: "SCT... 或 sctp...",
				Help:        "支持 Server酱 Turbo (SCT...) 与 Server酱³ (sctp...)",
			},
			{
				Key:         "channel",
				Label:       "推送通道",
				InputType:   InputText,
				Group:       "advanced",
				Placeholder: "可选，如 9|66（仅 Turbo 版生效）",
			},
			{
				Key:         "tags",
				Label:       "标签",
				InputType:   InputText,
				Group:       "advanced",
				Placeholder: "可选，竖线分隔的标签（仅 Server酱³ 生效）",
			},
		},
	}
}

func (p *serverchanProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := make(map[string]string)
	normSecrets := make(map[string]string)

	if v := strings.TrimSpace(cfg["channel"]); v != "" {
		normCfg["channel"] = v
	}
	if v := strings.TrimSpace(cfg["tags"]); v != "" {
		normCfg["tags"] = v
	}
	if v := strings.TrimSpace(secrets["send_key"]); v != "" {
		normSecrets["send_key"] = v
	}
	return normCfg, normSecrets
}

func (p *serverchanProvider) Validate(cfg, secrets map[string]string) error {
	sendKey := strings.TrimSpace(secrets["send_key"])
	if !serverchanTurboPattern.MatchString(sendKey) && !serverchanSC3Pattern.MatchString(sendKey) {
		return errors.New("Server酱 SendKey 格式无效，仅支持 SCT... 或 sctp...t...")
	}
	if err := ValidateNoCRLF(cfg["channel"], cfg["tags"]); err != nil {
		return err
	}
	return nil
}

func (p *serverchanProvider) SecretBindings() map[string][]string {
	return nil
}

func (p *serverchanProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}

	sendKey := normSecrets["send_key"]
	payload := map[string]string{
		"title": msg.Title,
		"desp":  FormatMarkdown(msg),
	}

	var endpoint string
	if m := serverchanSC3Pattern.FindStringSubmatch(sendKey); m != nil {
		uid := m[1]
		suffix := strings.TrimSpace(p.sc3DomainSuffix)
		if suffix == "" {
			suffix = defaultServerChanSC3Suffix
		}
		endpoint = fmt.Sprintf("https://%s.%s/send/%s.send", uid, suffix, url.PathEscape(sendKey))
		if tags := normCfg["tags"]; tags != "" {
			payload["tags"] = tags
		}
	} else {
		base := strings.TrimRight(strings.TrimSpace(p.turboBaseURL), "/")
		if base == "" {
			base = defaultServerChanTurboBaseURL
		}
		endpoint = fmt.Sprintf("%s/%s.send", base, url.PathEscape(sendKey))
		if channel := normCfg["channel"]; channel != "" {
			payload["channel"] = channel
		}
	}

	status, respBody, err := PostJSON(ctx, rt.HTTPClient, http.MethodPost, endpoint, nil, payload, DefaultMaxResponseBytes)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("Server酱请求失败 (HTTP %d)", status)
	}

	var res struct {
		Code *int `json:"code"`
	}
	if err := json.Unmarshal(respBody, &res); err != nil || res.Code == nil {
		return errors.New("Server酱响应格式无效")
	}
	if *res.Code != 0 {
		return fmt.Errorf("Server酱未接受通知 (code %d)", *res.Code)
	}
	return nil
}
