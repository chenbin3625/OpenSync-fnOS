package api

import (
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
)

// GatewayIdentity captures headers injected by the fnOS unified gateway.
type GatewayIdentity struct {
	UserID   string `json:"user_id"`
	Username string `json:"username"`
	IsAdmin  string `json:"is_admin"`
}

// ExtractGatewayIdentity reads fnOS gateway identity headers for diagnostics.
func ExtractGatewayIdentity(r *http.Request) GatewayIdentity {
	return GatewayIdentity{
		UserID:   r.Header.Get("X-Trim-Userid"),
		Username: r.Header.Get("X-Trim-Username"),
		IsAdmin:  r.Header.Get("X-Trim-Isadmin"),
	}
}

// StripGatewayPrefix allows the server to work identically whether fnOS gateway
// strips gatewayPrefix before forwarding over app.sock or preserves it.
func StripGatewayPrefix(prefix string) func(http.Handler) http.Handler {
	prefix = strings.TrimRight(strings.TrimSpace(prefix), "/")
	return func(next http.Handler) http.Handler {
		if prefix == "" || prefix == "/" {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == prefix {
				// Canonicalize exact prefix without trailing slash to prefix + "/"
				if r.Method == http.MethodGet || r.Method == http.MethodHead {
					target := prefix + "/"
					if r.URL.RawQuery != "" {
						target += "?" + r.URL.RawQuery
					}
					http.Redirect(w, r, target, http.StatusFound)
					return
				}
				r2 := new(http.Request)
				*r2 = *r
				u2 := new(url.URL)
				*u2 = *r.URL
				u2.Path = "/"
				u2.RawPath = ""
				r2.URL = u2
				next.ServeHTTP(w, r2)
				return
			}
			if strings.HasPrefix(r.URL.Path, prefix+"/") {
				r2 := new(http.Request)
				*r2 = *r
				u2 := new(url.URL)
				*u2 = *r.URL
				trimmed := strings.TrimPrefix(r.URL.Path, prefix)
				if trimmed == "" {
					trimmed = "/"
				}
				u2.Path = trimmed
				if u2.RawPath != "" {
					if strings.HasPrefix(u2.RawPath, prefix+"/") {
						trimmedRaw := strings.TrimPrefix(u2.RawPath, prefix)
						if trimmedRaw == "" {
							trimmedRaw = "/"
						}
						u2.RawPath = trimmedRaw
					} else {
						u2.RawPath = ""
					}
				}
				r2.URL = u2
				next.ServeHTTP(w, r2)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// isTrimAdmin accepts both "true" (case-insensitive) and "1" for fnOS gateway compatibility.
func isTrimAdmin(val string) bool {
	v := strings.TrimSpace(val)
	return strings.EqualFold(v, "true") || v == "1"
}

// AdminOnlyMiddleware enforces single-admin access via fnOS gateway headers.
// In dev mode (--dev), this check is bypassed for local UI/API development.
func AdminOnlyMiddleware(devMode bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if devMode {
				next.ServeHTTP(w, r)
				return
			}
			rawAdmin := r.Header.Get("X-Trim-Isadmin")
			if !isTrimAdmin(rawAdmin) {
				slog.Warn("blocked non-admin request",
					"path", r.URL.Path,
					"x_trim_isadmin", rawAdmin,
					"x_trim_userid", r.Header.Get("X-Trim-Userid"),
					"x_trim_username", r.Header.Get("X-Trim-Username"),
				)
				if !strings.HasPrefix(r.URL.Path, "/api/") && strings.Contains(r.Header.Get("Accept"), "text/html") {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					w.WriteHeader(http.StatusForbidden)
					_, _ = fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>无权访问</title></head>`+
						`<body style="font-family:system-ui,sans-serif;padding:32px;color:#333;">`+
						`<h2>仅限 fnOS 管理员访问</h2>`+
						`<p>当前请求未携带管理员标识（<code>X-Trim-Isadmin</code> 收到值：<code>%s</code>）。</p>`+
						`<p>请使用管理员账号通过 fnOS 桌面应用入口访问。</p></body></html>`,
						html.EscapeString(rawAdmin),
					)
					return
				}
				writeError(w, http.StatusForbidden, "FORBIDDEN", "仅限 fnOS 管理员访问")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
