package cloud139

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// chinaLocation is fixed UTC+8 so mcloud-sign timestamps are always China Standard Time
// even when OpenSync runs inside a UTC container.
var chinaLocation = time.FixedZone("CST", 8*3600)

// AuthorizationInfo holds parsed fields from a 139 Cloud web/PC Authorization header.
type AuthorizationInfo struct {
	Authorization string // canonical base64("pc:<account>:<token>") without "Basic " prefix
	Prefix        string
	Account       string
	Token         string
	ExpiresAt     time.Time
}

// NormalizeAuthorization trims whitespace and strips any leading "Basic " prefix.
func NormalizeAuthorization(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 6 && strings.EqualFold(s[:6], "Basic ") {
		s = strings.TrimSpace(s[6:])
	}
	return s
}

// ParseAuthorization validates and normalizes a 139 Cloud Authorization credential.
// It accepts:
//   - "Basic <base64(pc:account:token)>"
//   - "<base64(pc:account:token)>"
//   - raw decoded "pc:account:token"
func ParseAuthorization(raw string) (AuthorizationInfo, error) {
	norm := NormalizeAuthorization(raw)
	if norm == "" {
		return AuthorizationInfo{}, fmt.Errorf("%w: Authorization 不能为空", ErrInvalidConfig)
	}

	var decoded string
	if b, err := base64.StdEncoding.DecodeString(norm); err == nil && strings.Count(string(b), ":") >= 2 {
		decoded = string(b)
	} else if strings.Count(norm, ":") >= 2 {
		// Tolerate plaintext "pc:account:token" pasted directly.
		decoded = norm
	} else {
		return AuthorizationInfo{}, fmt.Errorf("%w: Authorization 格式无效，应为 base64(\"pc:账号:令牌\")", ErrInvalidConfig)
	}

	parts := strings.SplitN(decoded, ":", 3)
	if len(parts) != 3 {
		return AuthorizationInfo{}, fmt.Errorf("%w: Authorization 令牌格式不完整", ErrInvalidConfig)
	}
	prefix := strings.TrimSpace(parts[0])
	if prefix == "" {
		prefix = "pc"
	}
	account := strings.TrimSpace(parts[1])
	token := strings.TrimSpace(parts[2])
	if account == "" || token == "" {
		return AuthorizationInfo{}, fmt.Errorf("%w: Authorization 缺少账号或令牌", ErrInvalidConfig)
	}

	var expiresAt time.Time
	tokenSegs := strings.Split(token, "|")
	if len(tokenSegs) >= 4 {
		if millis, err := strconv.ParseInt(strings.TrimSpace(tokenSegs[3]), 10, 64); err == nil && millis > 0 {
			expiresAt = time.UnixMilli(millis).UTC()
		}
	}

	canonical := base64.StdEncoding.EncodeToString([]byte(prefix + ":" + account + ":" + token))
	return AuthorizationInfo{
		Authorization: canonical,
		Prefix:        prefix,
		Account:       account,
		Token:         token,
		ExpiresAt:     expiresAt,
	}, nil
}

// encodeURIComponent mirrors JavaScript's encodeURIComponent as expected by
// 139 Cloud's Mcloud-Sign algorithm. Note that Go's url.QueryEscape escapes
// '!', single quotes, parentheses and '*' and encodes spaces as '+', whereas
// JS keeps those five characters literal and encodes spaces as '%20'.
func encodeURIComponent(s string) string {
	r := url.QueryEscape(s)
	return strings.NewReplacer(
		"+", "%20",
		"%21", "!",
		"%27", "'",
		"%28", "(",
		"%29", ")",
		"%2A", "*",
	).Replace(r)
}

func md5HexLower(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// calcSign computes the third component of the Mcloud-Sign header:
//
//	"<timestamp>,<nonce>,<calcSign(bodyJSON, timestamp, nonce)>"
func calcSign(bodyJSON, timestamp, nonce string) string {
	encoded := encodeURIComponent(bodyJSON)
	chars := strings.Split(encoded, "")
	sort.Strings(chars)
	sorted := strings.Join(chars, "")
	b64 := base64.StdEncoding.EncodeToString([]byte(sorted))
	combined := md5HexLower(b64) + md5HexLower(timestamp+":"+nonce)
	return strings.ToUpper(md5HexLower(combined))
}

func randomAlphaNum(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	buf := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		fallback := strconv.FormatInt(time.Now().UnixNano(), 36)
		for len(fallback) < n {
			fallback += fallback
		}
		return fallback[:n]
	}
	for i := range buf {
		buf[i] = alphabet[int(buf[i])%len(alphabet)]
	}
	return string(buf)
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf)
}

func xmlEscape(value string) string {
	var out strings.Builder
	if err := xml.EscapeText(&out, []byte(value)); err != nil {
		return value
	}
	return out.String()
}

// EnsureFresh proactively renews the Authorization token when its remaining
// lifetime falls below ProactiveRefreshThreshold (15 days for 30-day tokens).
func (c *Client) EnsureFresh(ctx context.Context) error {
	c.authMu.RLock()
	info := c.auth
	c.authMu.RUnlock()

	if info.Authorization == "" {
		return fmt.Errorf("%w: cloud139 Authorization 未配置", provider.ErrAuthExpired)
	}
	if info.ExpiresAt.IsZero() {
		return nil
	}
	remaining := time.Until(info.ExpiresAt)
	if remaining > ProactiveRefreshThreshold {
		return nil
	}
	return c.RefreshToken(ctx)
}

// RefreshToken renews the 139 Cloud token via AAS authTokenRefresh.do.
// Following fnos-cmccyun, it tries both the full token blob and its leading
// '|'-delimited segment to handle AAS deployment variations.
func (c *Client) RefreshToken(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	return c.refreshTokenLocked(ctx)
}

func (c *Client) refreshTokenLocked(ctx context.Context) error {
	c.authMu.RLock()
	info := c.auth
	c.authMu.RUnlock()

	if info.Authorization == "" || info.Account == "" || info.Token == "" {
		return fmt.Errorf("%w: cloud139 Authorization 未配置", provider.ErrAuthExpired)
	}

	candidates := []string{info.Token}
	if segs := strings.Split(info.Token, "|"); len(segs) > 1 && strings.TrimSpace(segs[0]) != "" {
		candidates = append(candidates, strings.TrimSpace(segs[0]))
	}

	var lastErr error
	for _, ticket := range candidates {
		newToken, retryFallback, err := c.postTokenRefresh(ctx, ticket, info.Account)
		if err != nil {
			lastErr = err
			if !retryFallback || ctx.Err() != nil {
				break
			}
			continue
		}

		prefix := info.Prefix
		if prefix == "" {
			prefix = "pc"
		}
		rawNew := base64.StdEncoding.EncodeToString([]byte(prefix + ":" + info.Account + ":" + newToken))
		newInfo, parseErr := ParseAuthorization(rawNew)
		if parseErr != nil {
			return fmt.Errorf("cloud139 refresh: invalid refreshed token: %w", parseErr)
		}

		c.authMu.Lock()
		c.auth = newInfo
		c.lastRefresh = time.Now()
		c.lastForced = time.Time{}
		c.forcedOK = true
		c.forcedErr = ""
		c.authMu.Unlock()

		if err := c.persistAuthUpdate(newInfo); err != nil {
			return fmt.Errorf("cloud139 refresh: persist refreshed Authorization: %w", err)
		}
		return nil
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("%w: cloud139 令牌续期失败", provider.ErrAuthExpired)
	}
	return lastErr
}

func (c *Client) persistAuthUpdate(info AuthorizationInfo) error {
	if c.onAuthUpdateError != nil {
		if err := c.onAuthUpdateError(info.Authorization, info.ExpiresAt); err != nil {
			return err
		}
	} else if c.onAuthUpdate != nil {
		c.onAuthUpdate(info.Authorization, info.ExpiresAt)
	}
	return nil
}

// forceRefreshOnce serializes on-demand token recovery across concurrent requests
// and enforces a cooldown so broken credentials do not hammer the AAS endpoint.
func (c *Client) forceRefreshOnce(ctx context.Context, failedAuth string) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	c.authMu.RLock()
	curAuth := c.auth.Authorization
	lastForced := c.lastForced
	forcedOK := c.forcedOK
	forcedErr := c.forcedErr
	c.authMu.RUnlock()

	// Another concurrent goroutine already refreshed the token.
	if curAuth != "" && curAuth != failedAuth {
		return nil
	}

	cooldown := ForcedRefreshSuccessCooldown
	if !forcedOK {
		cooldown = ForcedRefreshFailureCooldown
	}
	if !lastForced.IsZero() && time.Since(lastForced) < cooldown {
		if forcedErr != "" {
			return fmt.Errorf("%w: %s", provider.ErrAuthExpired, forcedErr)
		}
		return fmt.Errorf("%w: cloud139 令牌刚刚续期过但仍被拒绝，请重新扫码或更新 Authorization", provider.ErrAuthExpired)
	}

	err := c.refreshTokenLocked(ctx)
	c.authMu.Lock()
	c.lastForced = time.Now()
	c.forcedOK = err == nil
	if err != nil {
		c.forcedErr = err.Error()
	} else {
		c.forcedErr = ""
	}
	c.authMu.Unlock()
	return err
}

func (c *Client) postTokenRefresh(ctx context.Context, ticket, account string) (token string, canTryNextCandidate bool, err error) {
	if err := c.waitPacer(ctx); err != nil {
		return "", false, err
	}

	xmlBody := "<root><token>" + xmlEscape(ticket) + "</token><account>" + xmlEscape(account) + "</account><clienttype>656</clienttype></root>"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.refreshURL, strings.NewReader(xmlBody))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/xml;charset=UTF-8")
	req.Header.Set("Referer", c.webOrigin+"/")
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()

	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return "", false, readErr
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		if c.pacer != nil {
			c.pacer.OnRateLimit(retryAfter)
		}
		return "", false, &provider.RateLimitError{
			RetryAfter: retryAfter,
			Message:    "cloud139 令牌续期请求过于频繁 (HTTP 429)",
		}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", false, fmt.Errorf("%w: cloud139 令牌续期被拒绝 (HTTP %d)", provider.ErrAuthExpired, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, &APIError{
			HTTPStatus: resp.StatusCode,
			Message:    fmt.Sprintf("令牌续期返回 HTTP %d", resp.StatusCode),
		}
	}

	var refreshed refreshTokenResponse
	if err := xml.Unmarshal(data, &refreshed); err != nil {
		return "", false, fmt.Errorf("cloud139 refresh: decode XML failed: %w", err)
	}

	retCode := strings.TrimSpace(refreshed.Return)
	if retCode != "0" {
		desc := strings.TrimSpace(refreshed.Desc)
		lower := strings.ToLower(desc)
		switch {
		case strings.Contains(lower, "too many requests"), strings.Contains(desc, "频繁"), strings.Contains(desc, "限流"):
			if c.pacer != nil {
				c.pacer.OnRateLimit(0)
			}
			return "", false, &provider.RateLimitError{Message: "cloud139 认证请求过于频繁"}
		case strings.Contains(lower, "token does not exist"),
			strings.Contains(lower, "token expired"),
			strings.Contains(lower, "invalid token"),
			strings.Contains(desc, "令牌已失效"),
			strings.Contains(desc, "令牌已过期"),
			strings.Contains(desc, "不存在"):
			// Allow trying the alternate candidate format before declaring ErrAuthExpired.
			return "", true, fmt.Errorf("%w: 移动云盘令牌不存在或已过期 (%s)", provider.ErrAuthExpired, c.scrubSecrets(desc))
		default:
			if desc == "" {
				desc = "return=" + retCode
			}
			return "", true, fmt.Errorf("%w: 移动云盘续期失败 (%s)", provider.ErrAuthExpired, c.scrubSecrets(desc))
		}
	}

	newToken := firstNonEmpty(refreshed.Token, refreshed.AccessToken)
	if newToken == "" {
		return "", false, errors.New("cloud139 refresh: 续期成功但未返回新令牌")
	}
	if c.pacer != nil {
		c.pacer.OnSuccess()
	}
	return newToken, false, nil
}
