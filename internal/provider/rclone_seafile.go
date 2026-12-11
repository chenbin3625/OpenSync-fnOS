package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// SeafileAuthError describes an account-token exchange failure. Requires2FA is
// set when the server rejected the request because an OTP is needed.
type SeafileAuthError struct {
	Requires2FA bool
	Message     string
}

func (e *SeafileAuthError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// NormalizeSeafileConfig validates and canonicalizes a saved Seafile remote.
// Passwords are only used transiently by ExchangeSeafileAuthToken; persisted
// connections must carry an account auth_token.
func NormalizeSeafileConfig(cfg map[string]string) (map[string]string, error) {
	if cfg == nil {
		cfg = map[string]string{}
	}
	out := cloneStringMap(cfg)
	for key, value := range out {
		out[key] = strings.TrimSpace(value)
	}

	normalizedURL, err := NormalizeSeafileURL(out["url"])
	if err != nil {
		return nil, err
	}
	out["url"] = normalizedURL
	if out["user"] == "" {
		return nil, fmt.Errorf("%w: 请填写 Seafile 用户名", ErrInvalidSeafileConfig)
	}
	if out["auth_token"] == "" {
		return nil, fmt.Errorf("%w: 请先通过 Seafile 认证接口获取 auth_token", ErrInvalidSeafileConfig)
	}
	out["library"] = strings.TrimSpace(out["library"])
	if out["library_key"] != "" && out["library"] == "" {
		return nil, fmt.Errorf("%w: 加密资料库必须同时指定 library", ErrInvalidSeafileConfig)
	}
	if raw := strings.TrimSpace(out["create_library"]); raw != "" {
		if _, err := parseOptionalBool(raw); err != nil {
			return nil, fmt.Errorf("%w: create_library 参数格式不正确", ErrInvalidSeafileConfig)
		}
		out["create_library"] = strconv.FormatBool(parseBoolFlag(raw))
	} else {
		out["create_library"] = "false"
	}
	delete(out, "pass")
	delete(out, "password")
	delete(out, "2fa")
	delete(out, "otp")
	return out, nil
}

// ValidateSeafileConfig checks a Seafile configuration before persistence.
func ValidateSeafileConfig(cfg map[string]string) error {
	_, err := NormalizeSeafileConfig(cfg)
	return err
}

// NormalizeSeafileURL validates the base URL and ensures a trailing slash so
// rclone can append API paths consistently.
func NormalizeSeafileURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%w: 请填写 Seafile 服务地址", ErrInvalidSeafileConfig)
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("%w: Seafile 服务地址必须是有效的 HTTP/HTTPS URL", ErrInvalidSeafileConfig)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: Seafile 服务地址不能包含账号、查询参数或片段", ErrInvalidSeafileConfig)
	}
	if !strings.HasSuffix(parsed.Path, "/") {
		parsed.Path += "/"
	}
	return parsed.String(), nil
}

// ExchangeSeafileAuthToken exchanges a username/password/OTP for the account
// auth token used by rclone. The password is never persisted by OpenSync.
func ExchangeSeafileAuthToken(
	ctx context.Context,
	client *http.Client,
	baseURL, user, password, otp string,
) (string, error) {
	normalizedURL, err := NormalizeSeafileURL(baseURL)
	if err != nil {
		return "", err
	}
	user = strings.TrimSpace(user)
	if user == "" {
		return "", fmt.Errorf("%w: 请填写 Seafile 用户名", ErrInvalidSeafileConfig)
	}
	if password == "" {
		return "", fmt.Errorf("%w: 请填写 Seafile 密码", ErrInvalidSeafileConfig)
	}
	if client == nil {
		client = http.DefaultClient
	}
	authClient := *client
	authClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many Seafile auth redirects")
		}
		previous := via[len(via)-1].URL
		if !strings.EqualFold(req.URL.Host, previous.Host) {
			return fmt.Errorf("Seafile auth redirect to a different host is not allowed")
		}
		if strings.EqualFold(previous.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
			return fmt.Errorf("Seafile auth redirect from HTTPS to HTTP is not allowed")
		}
		return nil
	}

	body, err := json.Marshal(map[string]string{
		"username": user,
		"password": password,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, normalizedURL+"api2/auth-token/", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if code := strings.TrimSpace(otp); code != "" {
		req.Header.Set("X-SEAFILE-OTP", code)
	}

	resp, err := authClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("seafile auth request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read seafile auth response: %w", err)
	}

	var result struct {
		Token          string   `json:"token"`
		NonFieldErrors []string `json:"non_field_errors"`
		Errors         []string `json:"errors"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &result)
	}
	message := strings.TrimSpace(strings.Join(append(result.NonFieldErrors, result.Errors...), "; "))

	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", &RateLimitError{
			RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			Message:    "Seafile 认证请求被限流",
		}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		if strings.TrimSpace(otp) == "" && looksLikeSeafile2FA(message, raw) {
			return "", &SeafileAuthError{Requires2FA: true, Message: "该 Seafile 账号启用了两步验证，请输入 6 位动态验证码"}
		}
		if message == "" {
			message = "Seafile 账号或密码错误"
		}
		return "", &SeafileAuthError{Message: message}
	case resp.StatusCode == http.StatusBadRequest:
		requiresOTP := strings.EqualFold(strings.TrimSpace(resp.Header.Get("X-Seafile-OTP")), "required")
		if strings.TrimSpace(otp) == "" && (requiresOTP || looksLikeSeafile2FA(message, raw)) {
			return "", &SeafileAuthError{Requires2FA: true, Message: "该 Seafile 账号启用了两步验证，请输入 6 位动态验证码"}
		}
		if message == "" {
			message = "Seafile 认证失败：账号、密码或动态验证码不正确"
		}
		return "", &SeafileAuthError{Message: message}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		if message == "" {
			message = fmt.Sprintf("Seafile 认证失败（HTTP %d）", resp.StatusCode)
		}
		return "", errors.New(message)
	case result.Token == "":
		if looksLikeSeafile2FA(message, raw) {
			return "", &SeafileAuthError{Requires2FA: true, Message: "该 Seafile 账号启用了两步验证，请输入 6 位动态验证码"}
		}
		if message == "" {
			message = "Seafile 认证失败：服务端未返回 token"
		}
		return "", &SeafileAuthError{Message: message}
	}
	return result.Token, nil
}

// SeafileRequires2FA reports whether err means the user must supply an OTP.
func SeafileRequires2FA(err error) bool {
	var authErr *SeafileAuthError
	return errors.As(err, &authErr) && authErr.Requires2FA
}

func looksLikeSeafile2FA(message string, raw []byte) bool {
	text := strings.ToLower(message + " " + string(raw))
	return strings.Contains(text, "two factor") ||
		strings.Contains(text, "two-factor") ||
		strings.Contains(text, "2fa") ||
		strings.Contains(text, "one time") ||
		strings.Contains(text, "otp")
}
