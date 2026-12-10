package xunlei

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

var defaultCaptchaAlgorithms = []string{
	"9uJNVj/wLmdwKrJaVj/omlQ",
	"Oz64Lp0GigmChHMf/6TNfxx7O9PyopcczMsnf",
	"Eb+L7Ce+Ej48u",
	"jKY0",
	"ASr0zCl6v8W4aidjPK5KHd1Lq3t+vBFf41dqv5+fnOd",
	"wQlozdg6r1qxh0eRmt3QgNXOvSZO6q/GXK",
	"gmirk+ciAvIgA/cxUUCema47jr/YToixTT+Q6O",
	"5IiCoM9B1/788ntB",
	"P07JH0h6qoM6TSUAK2aL9T5s2QBVeY9JWvalf",
	"+oK0AN",
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func captchaSignature(clientID, clientVersion, packageName, deviceID, timestamp string, algorithms []string) string {
	if len(algorithms) == 0 {
		algorithms = defaultCaptchaAlgorithms
	}
	value := clientID + clientVersion + packageName + deviceID + timestamp
	for _, algorithm := range algorithms {
		value = md5Hex(value + algorithm)
	}
	return "1." + value
}

func (c *Client) currentCaptchaSignature() (timestamp, signature string) {
	if c.captchaSign != "" && c.captchaTimestamp != "" {
		return c.captchaTimestamp, c.captchaSign
	}
	timestamp = fmt.Sprintf("%d", time.Now().UnixMilli())
	return timestamp, captchaSignature(c.clientID, c.clientVersion, c.packageName, c.deviceID, timestamp, c.captchaAlgorithms)
}

func (c *Client) refreshCaptchaToken(ctx context.Context, action string) error {
	c.auth.mu.Lock()
	defer c.auth.mu.Unlock()

	timestamp, signature := c.currentCaptchaSignature()
	request := captchaInitRequest{
		Action:       action,
		CaptchaToken: c.auth.captchaToken,
		ClientID:     c.clientID,
		DeviceID:     c.deviceID,
		Meta: map[string]string{
			"client_version": c.clientVersion,
			"package_name":   c.packageName,
			"user_id":        c.auth.userID,
			"timestamp":      timestamp,
			"captcha_sign":   signature,
		},
		RedirectURI: "xlaccsdk01://xunlei.com/callback?state=harbor",
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authBaseURL+"/shield/captcha/init", bytes.NewReader(payload))
	if err != nil {
		return errors.New("迅雷云盘验证码请求地址无效")
	}
	req.Header = c.baseHeaders()
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("迅雷云盘刷新验证码失败: %w", unwrapURLError(err))
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseSize))
	if readErr != nil {
		return fmt.Errorf("读取迅雷云盘验证码响应失败: %w", readErr)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return &provider.RateLimitError{
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			Message:    "迅雷云盘验证码接口被限频",
		}
	}
	if apiErr := parseAPIError(resp.StatusCode, body, "POST /shield/captcha/init"); apiErr != nil {
		return mapBackendError(apiErr)
	}
	var parsed captchaInitResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Errorf("解析迅雷云盘验证码响应失败: %w", err)
	}
	if strings.TrimSpace(parsed.URL) != "" {
		return fmt.Errorf("%w: 迅雷云盘要求人机验证，请先在迅雷客户端完成验证后重试", provider.ErrRecoveryRequired)
	}
	if strings.TrimSpace(parsed.CaptchaToken) == "" {
		return fmt.Errorf("%w: 迅雷云盘验证码接口返回空 token", provider.ErrRecoveryRequired)
	}
	c.auth.captchaToken = strings.TrimSpace(parsed.CaptchaToken)
	if parsed.ExpiresIn > 0 {
		c.auth.captchaExpiresAt = time.Now().UTC().Add(time.Duration(parsed.ExpiresIn) * time.Second)
	}
	if c.onCredentialUpdate != nil {
		changes := map[string]string{"captcha_token": c.auth.captchaToken}
		if !c.auth.captchaExpiresAt.IsZero() {
			changes["captcha_token_expires_at"] = c.auth.captchaExpiresAt.Format(time.RFC3339)
		}
		if err := c.onCredentialUpdate(changes); err != nil {
			return fmt.Errorf("保存迅雷云盘验证码凭据: %w", err)
		}
	}
	return nil
}
