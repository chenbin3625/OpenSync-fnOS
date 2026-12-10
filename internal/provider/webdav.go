package provider

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrInvalidWebDAVConfig identifies WebDAV configuration validation failures.
var ErrInvalidWebDAVConfig = errors.New("invalid WebDAV configuration")

type webDAVConfigError struct {
	message string
}

func (e *webDAVConfigError) Error() string { return e.message }

func (e *webDAVConfigError) Is(target error) bool { return target == ErrInvalidWebDAVConfig }

func invalidWebDAVConfig(format string, args ...any) error {
	return &webDAVConfigError{message: fmt.Sprintf(format, args...)}
}

// ValidateWebDAVConfig validates the URL and vendor fields shared by the
// WebDAV create, edit, and connection-test paths.
func ValidateWebDAVConfig(config map[string]string) error {
	if config == nil {
		config = map[string]string{}
	}
	vendor := strings.ToLower(strings.TrimSpace(config["vendor"]))
	rawURL := strings.TrimSpace(config["url"])
	if rawURL == "" {
		if vendor == "nutstore" {
			// Nutstore has its own backend and supplies the documented default URL.
			return nil
		}
		return invalidWebDAVConfig("WebDAV 服务地址不能为空")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return invalidWebDAVConfig("WebDAV 服务地址必须是有效的 HTTP 或 HTTPS URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if u.Host == "" || u.Hostname() == "" || (scheme != "http" && scheme != "https") {
		return invalidWebDAVConfig("WebDAV 服务地址必须是有效的 HTTP 或 HTTPS URL")
	}
	if vendor == "nutstore" && scheme != "https" {
		return invalidWebDAVConfig("坚果云 WebDAV 地址必须是 HTTPS URL")
	}
	if u.User != nil {
		return invalidWebDAVConfig("WebDAV 服务地址不能包含内嵌账号密码")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return invalidWebDAVConfig("WebDAV 服务地址不能包含查询参数或片段")
	}
	if config["pass"] == "********" || config["bearer_token"] == "********" {
		return invalidWebDAVConfig("WebDAV 凭据不能使用掩码占位符")
	}
	return nil
}
