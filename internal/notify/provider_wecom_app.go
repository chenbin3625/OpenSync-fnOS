package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	defaultWeComAPIBaseURL  = "https://qyapi.weixin.qq.com"
	wecomTokenRefreshMargin = 120 * time.Second
	wecomDefaultTokenTTL    = 7200 * time.Second
)

type wecomTokenEntry struct {
	token     string
	expiresAt time.Time
}

type wecomAppProvider struct {
	baseURL    string
	mu         sync.Mutex
	tokenCache map[string]wecomTokenEntry
}

func init() {
	Register(&wecomAppProvider{})
}

func (p *wecomAppProvider) effectiveBaseURL() string {
	if base := strings.TrimRight(strings.TrimSpace(p.baseURL), "/"); base != "" {
		return base
	}
	return defaultWeComAPIBaseURL
}

func (p *wecomAppProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "wecom_app",
		Name:             "企业微信自建应用",
		Category:         "im",
		Description:      "通过企业微信自建应用向指定成员、部门或标签发送通知",
		SupportsProxy:    true,
		DefaultProxyMode: "direct",
		Fields: []FieldSchema{
			{
				Key:         "corp_id",
				Label:       "企业 ID (CorpID)",
				InputType:   InputText,
				Required:    true,
				Group:       "basic",
				Placeholder: "ww...",
			},
			{
				Key:         "agent_id",
				Label:       "应用 ID (AgentID)",
				InputType:   InputNumber,
				Required:    true,
				Group:       "basic",
				Placeholder: "1000002",
			},
			{
				Key:         "corp_secret",
				Label:       "应用 Secret",
				InputType:   InputPassword,
				Secret:      true,
				Required:    true,
				Group:       "security",
				Placeholder: "应用 Secret",
			},
			{
				Key:          "to_user",
				Label:        "接收成员",
				InputType:    InputText,
				DefaultValue: "@all",
				Group:        "basic",
				Placeholder:  "@all 或 user1|user2",
				Help:         "多个成员用 | 分隔；成员/部门/标签均留空时默认 @all",
			},
			{
				Key:         "to_party",
				Label:       "接收部门",
				InputType:   InputText,
				Group:       "advanced",
				Placeholder: "可选，部门 ID，多个用 | 分隔",
			},
			{
				Key:         "to_tag",
				Label:       "接收标签",
				InputType:   InputText,
				Group:       "advanced",
				Placeholder: "可选，标签 ID，多个用 | 分隔",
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

func (p *wecomAppProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := make(map[string]string)
	normSecrets := make(map[string]string)

	if v := strings.TrimSpace(cfg["corp_id"]); v != "" {
		normCfg["corp_id"] = v
	}
	if v := strings.TrimSpace(cfg["agent_id"]); v != "" {
		normCfg["agent_id"] = v
	}
	toUser := strings.TrimSpace(cfg["to_user"])
	toParty := strings.TrimSpace(cfg["to_party"])
	toTag := strings.TrimSpace(cfg["to_tag"])
	if toUser == "" && toParty == "" && toTag == "" {
		toUser = "@all"
	}
	if toUser != "" {
		normCfg["to_user"] = toUser
	}
	if toParty != "" {
		normCfg["to_party"] = toParty
	}
	if toTag != "" {
		normCfg["to_tag"] = toTag
	}
	msgType := strings.TrimSpace(cfg["msg_type"])
	if msgType == "" {
		msgType = "markdown"
	}
	normCfg["msg_type"] = msgType

	if v := strings.TrimSpace(secrets["corp_secret"]); v != "" {
		normSecrets["corp_secret"] = v
	}
	return normCfg, normSecrets
}

func (p *wecomAppProvider) Validate(cfg, secrets map[string]string) error {
	corpID := strings.TrimSpace(cfg["corp_id"])
	if corpID == "" {
		return errors.New("企业 ID (CorpID) 不能为空")
	}
	if containsWhitespaceOrControl(corpID) {
		return errors.New("企业 ID (CorpID) 不能包含空白或控制字符")
	}
	agentID, err := ParseIntRange(cfg["agent_id"], 0, 1, 2147483647)
	if err != nil {
		return fmt.Errorf("应用 ID (AgentID) 无效：%w", err)
	}
	if agentID < 1 {
		return errors.New("应用 ID (AgentID) 不能为空且必须大于 0")
	}
	corpSecret := strings.TrimSpace(secrets["corp_secret"])
	if corpSecret == "" {
		return errors.New("应用 Secret 不能为空")
	}
	if containsWhitespaceOrControl(corpSecret) {
		return errors.New("应用 Secret 不能包含空白或控制字符")
	}
	if err := ValidateNoCRLF(cfg["to_user"], cfg["to_party"], cfg["to_tag"]); err != nil {
		return err
	}
	switch strings.TrimSpace(cfg["msg_type"]) {
	case "", "markdown", "text":
	default:
		return errors.New("企业微信应用消息格式仅支持 markdown 或 text")
	}
	return nil
}

func (p *wecomAppProvider) SecretBindings() map[string][]string {
	return map[string][]string{
		"corp_secret": {"corp_id"},
	}
}

func (p *wecomAppProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}

	agentID, err := ParseIntRange(normCfg["agent_id"], 0, 1, 2147483647)
	if err != nil || agentID < 1 {
		return errors.New("应用 ID (AgentID) 无效")
	}

	baseURL := p.effectiveBaseURL()
	corpID := normCfg["corp_id"]
	corpSecret := normSecrets["corp_secret"]
	cacheKey := wecomTokenCacheKey(baseURL, corpID, corpSecret)

	payload := map[string]any{
		"agentid": agentID,
		"msgtype": normCfg["msg_type"],
	}
	if normCfg["to_user"] == "" && normCfg["to_party"] == "" && normCfg["to_tag"] == "" {
		payload["touser"] = "@all"
	} else {
		if v := normCfg["to_user"]; v != "" {
			payload["touser"] = v
		}
		if v := normCfg["to_party"]; v != "" {
			payload["toparty"] = v
		}
		if v := normCfg["to_tag"]; v != "" {
			payload["totag"] = v
		}
	}

	if normCfg["msg_type"] == "text" {
		payload["text"] = map[string]string{
			"content": FormatPlainText(msg),
		}
	} else {
		payload["markdown"] = map[string]string{
			"content": formatWeComMarkdown(msg),
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		token, err := p.getAccessToken(ctx, rt.HTTPClient, baseURL, cacheKey, corpID, corpSecret)
		if err != nil {
			return err
		}

		q := url.Values{}
		q.Set("access_token", token)
		endpoint := baseURL + "/cgi-bin/message/send?" + q.Encode()

		status, respBody, err := PostJSON(ctx, rt.HTTPClient, http.MethodPost, endpoint, nil, payload, DefaultMaxResponseBytes)
		if err != nil {
			return err
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("企业微信应用消息请求失败 (HTTP %d)", status)
		}

		var res struct {
			ErrCode *int `json:"errcode"`
		}
		if err := json.Unmarshal(respBody, &res); err != nil || res.ErrCode == nil {
			return errors.New("企业微信应用响应格式无效")
		}
		if *res.ErrCode == 0 {
			return nil
		}
		if attempt == 0 && (*res.ErrCode == 40014 || *res.ErrCode == 42001) {
			p.evictTokenIfEqual(cacheKey, token)
			continue
		}
		return fmt.Errorf("企业微信应用未接受通知 (errcode %d)", *res.ErrCode)
	}

	return errors.New("企业微信应用发送失败")
}

func (p *wecomAppProvider) getAccessToken(ctx context.Context, client *http.Client, baseURL, cacheKey, corpID, corpSecret string) (string, error) {
	p.mu.Lock()
	if entry, ok := p.tokenCache[cacheKey]; ok && entry.token != "" && time.Until(entry.expiresAt) >= wecomTokenRefreshMargin {
		p.mu.Unlock()
		return entry.token, nil
	}
	p.mu.Unlock()

	if client == nil {
		client = getDefaultSafeClient()
	}

	q := url.Values{}
	q.Set("corpid", corpID)
	q.Set("corpsecret", corpSecret)
	endpoint := baseURL + "/cgi-bin/gettoken?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", errors.New("企业微信应用获取令牌地址无效")
	}

	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return "", errors.New("企业微信应用获取令牌超时")
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return "", errors.New("企业微信应用获取令牌已取消")
		}
		return "", errors.New("企业微信应用令牌接口无法连接")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, DefaultMaxResponseBytes))
		_ = resp.Body.Close()
	}()

	data, err := io.ReadAll(io.LimitReader(resp.Body, DefaultMaxResponseBytes))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return "", errors.New("企业微信应用令牌响应读取超时")
		}
		return "", errors.New("企业微信应用令牌响应读取失败")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("企业微信应用获取令牌失败 (HTTP %d)", resp.StatusCode)
	}

	var res struct {
		ErrCode     *int   `json:"errcode"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(data, &res); err != nil || res.ErrCode == nil {
		return "", errors.New("企业微信应用令牌响应格式无效")
	}
	if *res.ErrCode != 0 {
		return "", fmt.Errorf("企业微信应用获取令牌被拒绝 (errcode %d)", *res.ErrCode)
	}
	if strings.TrimSpace(res.AccessToken) == "" {
		return "", errors.New("企业微信应用返回的令牌为空")
	}

	ttl := time.Duration(res.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = wecomDefaultTokenTTL
	}
	p.mu.Lock()
	if p.tokenCache == nil {
		p.tokenCache = make(map[string]wecomTokenEntry)
	}
	p.tokenCache[cacheKey] = wecomTokenEntry{
		token:     res.AccessToken,
		expiresAt: time.Now().Add(ttl),
	}
	p.mu.Unlock()
	return res.AccessToken, nil
}

func (p *wecomAppProvider) evictTokenIfEqual(cacheKey, token string) {
	p.mu.Lock()
	if entry, ok := p.tokenCache[cacheKey]; ok && entry.token == token {
		delete(p.tokenCache, cacheKey)
	}
	p.mu.Unlock()
}

func wecomTokenCacheKey(baseURL, corpID, corpSecret string) string {
	sum := sha256.Sum256([]byte(baseURL + "\x00" + corpID + "\x00" + corpSecret))
	return hex.EncodeToString(sum[:])
}

func containsWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
