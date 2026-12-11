package quark

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode"
)

// ValidateUCConfig checks settings shared by saved connections, verification and the UC client.
func ValidateUCConfig(cookie, rootFolderID, baseURL string) error {
	cookie = strings.TrimSpace(cookie)
	const prefix = "Cookie:"
	if len(cookie) >= len(prefix) && strings.EqualFold(cookie[:len(prefix)], prefix) {
		cookie = strings.TrimSpace(cookie[len(prefix):])
	}
	pairs, err := http.ParseCookie(strings.TrimRight(cookie, "; \t"))
	if err != nil || strings.ContainsAny(cookie, "\r\n") {
		return errors.New("请填写有效的 UC 网盘浏览器 Cookie")
	}
	var pus, puus string
	for _, pair := range pairs {
		switch pair.Name {
		case "__pus":
			pus = strings.TrimSpace(pair.Value)
		case "__puus":
			puus = strings.TrimSpace(pair.Value)
		}
	}
	if pus == "" && puus == "" {
		return errors.New("UC 网盘 Cookie 缺少 __pus 或 __puus 登录态字段")
	}

	root := strings.TrimSpace(rootFolderID)
	if root == "." || root == ".." || strings.ContainsAny(root, "/\\?#") ||
		strings.ContainsFunc(root, unicode.IsSpace) || strings.ContainsFunc(root, unicode.IsControl) {
		return errors.New("UC 网盘根目录必须填写目录 FID，留空使用网盘根目录")
	}
	if endpoint := strings.TrimSpace(baseURL); endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(endpoint, "#") {
			return errors.New("UC 网盘 API 地址必须是无凭据、查询参数和片段的 HTTP(S) URL")
		}
	}
	return nil
}
