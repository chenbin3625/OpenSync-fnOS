package guangyapan

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// APIError describes a GuangYaPan HTTP or business-level API error.
type APIError struct {
	HTTPStatus int
	Code       int
	Msg        string
	Operation  string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	if e == nil {
		return "光鸭云盘请求失败"
	}
	parts := make([]string, 0, 5)
	if e.Operation != "" {
		parts = append(parts, e.Operation)
	}
	if e.HTTPStatus != 0 && (e.HTTPStatus < 200 || e.HTTPStatus >= 300) {
		parts = append(parts, fmt.Sprintf("HTTP %d", e.HTTPStatus))
	}
	if e.Code != 0 {
		parts = append(parts, fmt.Sprintf("code=%d", e.Code))
	}
	if msg := strings.TrimSpace(e.Msg); msg != "" {
		parts = append(parts, msg)
	}
	if len(parts) == 0 {
		return "光鸭云盘请求失败"
	}
	return "光鸭云盘: " + strings.Join(parts, ": ")
}

func (e *APIError) Unwrap() error {
	switch e.kind() {
	case apiErrorAuth:
		return provider.ErrAuthExpired
	case apiErrorNotFound:
		return provider.ErrNotFound
	case apiErrorUnsupported:
		return provider.ErrUnsupported
	case apiErrorRateLimit:
		return &provider.RateLimitError{RetryAfter: e.RetryAfter, Message: e.Error()}
	default:
		return nil
	}
}

type apiErrorKind int

const (
	apiErrorUnknown apiErrorKind = iota
	apiErrorAuth
	apiErrorNotFound
	apiErrorUnsupported
	apiErrorRateLimit
)

func (e *APIError) kind() apiErrorKind {
	if e == nil {
		return apiErrorUnknown
	}
	msg := strings.ToLower(strings.TrimSpace(e.Msg))
	switch {
	case e.HTTPStatus == http.StatusTooManyRequests || e.Code == http.StatusTooManyRequests:
		return apiErrorRateLimit
	case e.HTTPStatus == http.StatusUnauthorized || e.HTTPStatus == http.StatusForbidden:
		return apiErrorAuth
	case e.Code == 117 || e.Code == http.StatusUnauthorized || e.Code == http.StatusForbidden:
		return apiErrorAuth
	case e.HTTPStatus == http.StatusNotFound || e.Code == http.StatusNotFound:
		return apiErrorNotFound
	case strings.Contains(msg, "not support"), strings.Contains(msg, "unsupported"),
		strings.Contains(msg, "不支持"), strings.Contains(msg, "无法支持"):
		return apiErrorUnsupported
	case strings.Contains(msg, "not found"), strings.Contains(msg, "not exist"),
		strings.Contains(msg, "not_found"),
		strings.Contains(msg, "不存在"), strings.Contains(msg, "找不到"),
		strings.Contains(msg, "未找到"), strings.Contains(msg, "已删除"):
		return apiErrorNotFound
	case strings.Contains(msg, "too many"), strings.Contains(msg, "rate limit"),
		strings.Contains(msg, "rate_limit"), strings.Contains(msg, "too_many_requests"),
		strings.Contains(msg, "频繁"), strings.Contains(msg, "限流"), strings.Contains(msg, "请求过快"):
		return apiErrorRateLimit
	case strings.Contains(msg, "token expired"), strings.Contains(msg, "invalid token"),
		strings.Contains(msg, "invalid_token"), strings.Contains(msg, "token_expired"),
		strings.Contains(msg, "expired_token"),
		strings.Contains(msg, "unauthorized"), strings.Contains(msg, "登录失效"),
		strings.Contains(msg, "未登录"), strings.Contains(msg, "认证失败"),
		strings.Contains(msg, "invalid_grant"),
		strings.Contains(msg, "invalid_client"):
		return apiErrorAuth
	default:
		return apiErrorUnknown
	}
}

func (c *Client) checkOK(env *apiEnvelope, operation string) error {
	if env == nil {
		return &APIError{HTTPStatus: http.StatusBadGateway, Msg: "响应为空", Operation: operation}
	}
	if env.Code == 0 {
		return nil
	}
	apiErr := &APIError{
		HTTPStatus: http.StatusOK,
		Code:       env.Code,
		Msg:        truncateString(env.Msg),
		Operation:  operation,
	}
	if apiErr.kind() == apiErrorRateLimit && c != nil && c.pacer != nil {
		return c.pacer.RecordRateLimit(apiErr)
	}
	return apiErr
}

const maxErrorBodyBytes = 512

func truncateString(raw string) string {
	msg := strings.TrimSpace(raw)
	if len(msg) > maxErrorBodyBytes {
		return msg[:maxErrorBodyBytes]
	}
	return msg
}

func newHTTPAPIError(status int, header http.Header, body []byte, operation string) *APIError {
	apiErr := &APIError{
		HTTPStatus: status,
		Operation:  operation,
	}
	var env apiEnvelope
	if len(body) > 0 && json.Unmarshal(body, &env) == nil {
		apiErr.Code = env.Code
		apiErr.Msg = truncateString(env.Msg)
	}
	if apiErr.Msg == "" {
		apiErr.Msg = truncateString(string(body))
	}
	retryAfter := time.Duration(0)
	if header != nil {
		retryAfter = provider.ParseRetryAfter(header.Get("Retry-After"), time.Now())
	}
	apiErr.RetryAfter = retryAfter
	return apiErr
}

func isAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) &&
		(apiErr.HTTPStatus == http.StatusConflict || apiErr.Code == http.StatusConflict) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already exists") ||
		strings.Contains(msg, "already exist") ||
		strings.Contains(msg, "已存在") ||
		strings.Contains(msg, "同名")
}
