package notify

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ParseStrictURL parses and strictly validates an HTTP(S) endpoint URL.
// It rejects control characters, missing hostnames, embedded userinfo, fragments,
// disallowed schemes, and query strings when allowQuery is false.
func ParseStrictURL(raw string, requireHTTPS bool, allowQuery bool) (*url.URL, error) {
	if hasControlChar(raw) {
		return nil, errors.New("地址包含非法控制字符")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("地址不能为空")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, errors.New("地址格式无效")
	}
	scheme := strings.ToLower(u.Scheme)
	if requireHTTPS {
		if scheme != "https" {
			return nil, errors.New("地址必须使用 HTTPS 协议")
		}
	} else if scheme != "https" && scheme != "http" {
		return nil, errors.New("地址仅支持 HTTP 或 HTTPS 协议")
	}
	if u.Hostname() == "" {
		return nil, errors.New("地址缺少有效主机名")
	}
	if u.User != nil {
		return nil, errors.New("地址不允许包含用户名或密码")
	}
	if u.Fragment != "" {
		return nil, errors.New("地址不允许包含片段标识符")
	}
	if !allowQuery && (u.RawQuery != "" || u.ForceQuery) {
		return nil, errors.New("地址不允许包含查询参数")
	}
	return u, nil
}

// ValidateNoCRLF rejects values containing CR, LF, or NUL characters.
func ValidateNoCRLF(values ...string) error {
	for _, v := range values {
		if strings.ContainsAny(v, "\r\n\x00") {
			return errors.New("输入内容不能包含换行符或空字符")
		}
	}
	return nil
}

// ParseIntRange parses an integer string within [minVal, maxVal].
// An empty or whitespace-only string returns def.
func ParseIntRange(raw string, def, minVal, maxVal int) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return def, nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, errors.New("请输入有效整数")
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("数值必须在 %d 到 %d 之间", minVal, maxVal)
	}
	return v, nil
}

// ParseBoolString parses common boolean string representations and returns def otherwise.
func ParseBoolString(raw string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	default:
		return def
	}
}

// ClampErrorMessage sanitizes CR/LF characters into spaces and truncates s to at most maxRunes runes.
// Non-positive maxRunes defaults to 256.
func ClampErrorMessage(s string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = 256
	}
	cleaned := strings.ReplaceAll(s, "\r\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "\r", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.TrimSpace(cleaned)
	if utf8.RuneCountInString(cleaned) <= maxRunes {
		return cleaned
	}
	return string([]rune(cleaned)[:maxRunes])
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
