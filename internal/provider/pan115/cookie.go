package pan115

import (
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

	"github.com/SheltonZhu/115driver/pkg/crypto/m115"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	cookieWebAPI     = "https://webapi.115.com"
	cookieFileList   = "https://aps.115.com/natsort/files.php"
	cookieUploadAPI  = "https://uplb.115.com"
	cookieAccountAPI = "https://my.115.com"
	cookieAppVersion = "36.0.1"
)

func validateCredentials(mode, cookie, access, refresh string) (string, error) {
	switch mode {
	case "", "open":
		if !usableCredential(access) && !usableCredential(refresh) {
			return "", fmt.Errorf("%w: pan115 requires access_token or refresh_token", provider.ErrAuthExpired)
		}
		return "", nil
	case provider.Pan115LoginCookie:
		header, _, err := parseAccountCookie(cookie)
		return header, err
	default:
		return "", errors.New("115 网盘登录方式必须为 open 或 cookie")
	}
}

func parseAccountCookie(cookie string) (header, uid string, err error) {
	cookie = strings.TrimSpace(cookie)
	if len(cookie) >= len("Cookie:") && strings.EqualFold(cookie[:len("Cookie:")], "Cookie:") {
		cookie = strings.TrimSpace(cookie[len("Cookie:"):])
	}
	pairs, err := http.ParseCookie(strings.TrimRight(cookie, "; \t"))
	invalid := errors.New("请填写本人 115 账号的完整 Cookie，包含 UID、CID 和 SEID，有 KID 时一并粘贴")
	if err != nil {
		return "", "", invalid
	}
	keys := []string{"UID", "CID", "SEID", "KID"}
	values := make(map[string]*http.Cookie, len(keys))
	for _, pair := range pairs {
		name := strings.ToUpper(pair.Name)
		switch name {
		case "UID", "CID", "SEID", "KID":
			if values[name] != nil {
				return "", "", invalid
			}
			pair.Name = name
			values[name] = pair
		}
	}
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		if pair := values[key]; pair != nil && strings.TrimSpace(pair.Value) != "" {
			parts = append(parts, pair.String())
		} else if key != "KID" {
			return "", "", invalid
		}
	}
	return strings.Join(parts, "; "), values["UID"].Value, nil
}

// SameCookieAccount compares the account component of the 115 UID, ignoring session changes.
func SameCookieAccount(previous, next string) bool {
	_, oldUID, oldErr := parseAccountCookie(previous)
	_, newUID, newErr := parseAccountCookie(next)
	if oldErr != nil || newErr != nil {
		return false
	}
	oldID, _, _ := strings.Cut(oldUID, "_")
	newID, _, _ := strings.Cut(newUID, "_")
	id, err := strconv.ParseUint(oldID, 10, 64)
	return err == nil && id > 0 && oldID == newID
}

func (c *Client) verifyCookie(ctx context.Context) (*VerifyResult, error) {
	query := url.Values{"ct": {"ajax"}, "ac": {"nav"}, "_": {strconv.FormatInt(time.Now().Unix(), 10)}}
	var account struct {
		UserID   flexInt64 `json:"user_id"`
		UserName string    `json:"user_name"`
	}
	if _, err := c.cookieJSON(ctx, http.MethodGet, cookieAccountAPI+"/", query, nil, true, &account); err != nil {
		return nil, err
	}
	if account.UserID <= 0 {
		return nil, fmt.Errorf("%w: 115 Cookie 已失效，请更新 Cookie", provider.ErrAuthExpired)
	}
	if _, err := c.cookieFilesPage(ctx, c.rootFolderID, 1, 0); err != nil {
		return nil, err
	}
	var quota struct {
		Space struct {
			Total  userInfoSpaceSize `json:"all_total"`
			Used   userInfoSpaceSize `json:"all_use"`
			Remain userInfoSpaceSize `json:"all_remain"`
		} `json:"space_info"`
	}
	if _, err := c.cookieJSON(ctx, http.MethodGet, cookieWebAPI+"/files/index_info", nil, nil, true, &quota); err != nil {
		return nil, err
	}
	return &VerifyResult{
		UserID:      int64(account.UserID),
		UserName:    account.UserName,
		TotalSpace:  parseJSONNumberInt64(quota.Space.Total.Size),
		UsedSpace:   parseJSONNumberInt64(quota.Space.Used.Size),
		RemainSpace: parseJSONNumberInt64(quota.Space.Remain.Size),
	}, nil
}

func (c *Client) cookieFilesPage(ctx context.Context, cid string, limit, offset int64) (*filesListResp, error) {
	query := url.Values{
		"aid":      {"1"},
		"cid":      {cid},
		"limit":    {strconv.FormatInt(limit, 10)},
		"offset":   {strconv.FormatInt(offset, 10)},
		"show_dir": {"1"},
		"fc_mix":   {"0"},
		"natsort":  {"0"},
		"snap":     {"0"},
		"asc":      {"1"},
		"o":        {"file_name"},
		"format":   {"json"},
	}
	var out struct {
		CID   flexString `json:"cid"`
		Count flexInt64  `json:"count"`
		Files []struct {
			FID      flexString `json:"fid"`
			CID      flexString `json:"cid"`
			PID      flexString `json:"pid"`
			Name     string     `json:"n"`
			Size     flexInt64  `json:"s"`
			SHA1     string     `json:"sha"`
			PickCode string     `json:"pc"`
			Time     flexString `json:"t"`
			UploadAt flexInt64  `json:"tp"`
		} `json:"data"`
	}
	if _, err := c.cookieJSON(ctx, http.MethodGet, cookieFileList, query, nil, false, &out); err != nil {
		return nil, err
	}
	if string(out.CID) != cid {
		return nil, fmt.Errorf("%w: 115 Cookie 连接无法访问目录 CID %s", provider.ErrNotFound, cid)
	}
	page := &filesListResp{Count: out.Count, Data: make([]fileItem, 0, len(out.Files))}
	for _, file := range out.Files {
		fid, pid, kind := file.FID, file.CID, flexString("1")
		if fid == "" {
			fid, pid, kind = file.CID, file.PID, "0"
		}
		if fid == "" || file.Name == "" {
			return nil, errors.New("pan115 Cookie 文件列表缺少文件 ID 或名称")
		}
		mtime, err := strconv.ParseInt(string(file.Time), 10, 64)
		if err != nil {
			// The web file list returns local time for files and Unix time for folders.
			if parsed, err := time.ParseInLocation("2006-01-02 15:04", string(file.Time), time.FixedZone("UTC+8", 8*3600)); err == nil {
				mtime = parsed.Unix()
			}
		}
		page.Data = append(page.Data, fileItem{
			Fid: fid, Pid: pid, Fc: kind, Fn: file.Name, FS: file.Size,
			Sha1: file.SHA1, Pc: file.PickCode, Upt: flexInt64(mtime), UpPt: file.UploadAt,
		})
	}
	return page, nil
}

func (c *Client) cookieDownloadRequest(ctx context.Context, fileID, pickCode string) (*http.Request, error) {
	key := m115.GenerateKey()
	data, err := json.Marshal(map[string]string{"pickcode": pickCode})
	if err != nil {
		return nil, err
	}
	query := url.Values{"t": {strconv.FormatInt(time.Now().Unix(), 10)}}
	form := url.Values{"data": {m115.Encode(data, key)}}
	var encoded string
	headers, err := c.cookieJSON(ctx, http.MethodPost, DefaultAPIBaseURL+"/app/chrome/downurl", query, form, true, &encoded)
	if err != nil {
		return nil, err
	}
	decoded, err := decodeCookieDownload(encoded, key)
	if err != nil {
		return nil, err
	}
	link, err := decodeDownloadURL(decoded, fileID)
	if err != nil {
		if errors.Is(err, provider.ErrNotFound) {
			return nil, err
		}
		return nil, errors.New("pan115 Cookie API 返回了无效的下载链接数据")
	}
	return c.newCookieDownloadRequest(ctx, link, headers)
}

func (c *Client) newCookieDownloadRequest(ctx context.Context, link string, headers http.Header) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil || req.URL.Host == "" || req.URL.User != nil || (req.URL.Scheme != "https" && req.URL.Scheme != "http") {
		return nil, errors.New("pan115 Cookie 下载链接无效")
	}
	if req.URL.Scheme == "https" {
		host := strings.ToLower(req.URL.Hostname())
		if host == "115.com" || strings.HasSuffix(host, ".115.com") {
			req.Header.Set("Cookie", c.cookie)
		}
		if req.Header.Get("Cookie") != "" || host == "115cdn.com" || strings.HasSuffix(host, ".115cdn.com") {
			for _, cookie := range (&http.Response{Header: headers}).Cookies() {
				// Download grants are tied to the returned link. Keep account cookies scoped to 115.com.
				switch strings.ToUpper(cookie.Name) {
				case "UID", "CID", "SEID", "KID":
					continue
				}
				req.AddCookie(cookie)
			}
		}
	}
	return req, nil
}

func decodeCookieDownload(encoded string, key m115.Key) (data []byte, err error) {
	// The upstream codec can panic on a truncated RSA payload.
	defer func() {
		if recover() != nil {
			err = errors.New("pan115 Cookie 下载链接解码失败")
		}
	}()
	return m115.Decode(encoded, key)
}

// cookieJSON checks the Cookie API envelope before decoding response fields.
func (c *Client) cookieJSON(ctx context.Context, method, endpoint string, query, form url.Values, extractData bool, out any) (http.Header, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	raw, headers, err := c.cookieRequest(ctx, method, endpoint, query, body)
	if err != nil {
		return nil, err
	}
	var env struct {
		State   *flexBool       `json:"state"`
		Errno   flexInt64       `json:"errno"`
		Code    flexInt64       `json:"code"`
		Error   flexString      `json:"error"`
		Msg     string          `json:"msg"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil || env.State == nil {
		return nil, errors.New("pan115 Cookie API 返回了无效响应")
	}
	if !bool(*env.State) {
		code := int64(env.Errno)
		if code == 0 {
			code = int64(env.Code)
		}
		return nil, c.cookieAPIError(code, firstNonEmpty(string(env.Error), env.Msg, env.Message), headers)
	}
	if extractData {
		raw = env.Data
	}
	if out != nil && json.Unmarshal(raw, out) != nil {
		return nil, errors.New("pan115 Cookie API 返回了无法读取的数据")
	}
	c.onSuccess()
	return headers, nil
}

func (c *Client) cookieAPIError(code int64, message string, headers http.Header) error {
	retryAfter := provider.ParseRetryAfter(headers.Get("Retry-After"), time.Now())
	aErr := &apiError{Code: code, Message: message, RetryAfter: retryAfter}
	switch {
	case aErr.isAuthError() || code == 990001 || strings.Contains(message, "请先登录") || strings.Contains(message, "请重新登录"):
		return fmt.Errorf("%w: 115 Cookie 已失效，请更新 Cookie", provider.ErrAuthExpired)
	case aErr.isRateLimited():
		c.onRateLimit(retryAfter)
		return &provider.RateLimitError{RetryAfter: retryAfter, Message: "115 Cookie API 请求过于频繁"}
	case code == 70005 || code == 231011 || code == 50015:
		return fmt.Errorf("%w: 115 Cookie 文件不存在 (code=%d)", provider.ErrNotFound, code)
	case isAlreadyExistsError(aErr):
		return &apiError{Code: 20004, Message: "115 目录已存在"}
	default:
		// 115 error bodies sometimes carry request parameters. Keep only the code.
		return &apiError{Code: code, Message: "115 Cookie API 请求失败"}
	}
}

func (c *Client) cookieRequest(ctx context.Context, method, endpoint string, query url.Values, body io.Reader) ([]byte, http.Header, error) {
	if err := c.waitPacer(ctx); err != nil {
		return nil, nil, err
	}
	if c.cookieBaseURL != "" {
		parsed, err := url.Parse(endpoint)
		if err != nil {
			return nil, nil, err
		}
		endpoint = c.cookieBaseURL + parsed.Path
	}
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Cookie", c.cookie)
	req.Header.Set("User-Agent", c.userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, nil, fmt.Errorf("pan115 Cookie API: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return nil, nil, fmt.Errorf("%w: 115 Cookie 已失效，请更新 Cookie", provider.ErrAuthExpired)
	case http.StatusTooManyRequests:
		retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		c.onRateLimit(retryAfter)
		return nil, nil, &provider.RateLimitError{RetryAfter: retryAfter, Message: "115 Cookie API 请求过于频繁"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, &apiError{HTTPStatus: resp.StatusCode, Message: "115 Cookie API 请求失败"}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return raw, resp.Header, err
}
