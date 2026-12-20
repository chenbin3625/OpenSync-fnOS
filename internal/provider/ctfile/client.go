package ctfile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	defaultAPI = "https://rest.ctfile.com/v1"
	userAgent  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36"
)

type Client struct {
	session, namespace, rootID, apiURL string
	httpClient                         *http.Client
	postClient                         *http.Client
	ownsHTTP                           bool
	pacer                              *provider.AdaptivePacer
	cache                              *dirCache
	parentLocksMu                      sync.Mutex
	parentLocks                        map[string]*refMutex
}

var (
	_ provider.Backend         = (*Client)(nil)
	_ provider.PacerProvider   = (*Client)(nil)
	_ provider.DirectoryCopier = (*Client)(nil)
)

// ValidateConfig validates the credentials and scope without contacting CtFile.
func ValidateConfig(session, cloudType, rootID string) error {
	if session = strings.TrimSpace(session); session == "" || session == "********" {
		return errors.New("请填写城通网盘「开放接口登录密钥管理」中的 Session")
	}
	switch strings.ToLower(strings.TrimSpace(cloudType)) {
	case "", "public", "private":
	default:
		return errors.New("城通网盘空间必须为 public 或 private")
	}
	if rootID = strings.TrimSpace(rootID); rootID != "" && normalizeID(rootID, 'd') == "" {
		return errors.New("城通网盘根目录 ID 必须为数字或 d 加数字")
	}
	return nil
}

func Open(_ context.Context, opts provider.CtFileOptions) (provider.Backend, error) {
	return NewClient(opts)
}

func NewClient(opts provider.CtFileOptions) (*Client, error) {
	if err := ValidateConfig(opts.Session, opts.CloudType, opts.RootFolderID); err != nil {
		return nil, err
	}
	space := strings.ToLower(strings.TrimSpace(opts.CloudType))
	if space == "" {
		space = "public"
	}
	root := normalizeID(strings.TrimSpace(opts.RootFolderID), 'd')
	if root == "" {
		root = "d0"
	}
	base := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if base == "" {
		base = defaultAPI
	}
	u, err := parseHTTPURL(base)
	if err != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("无效的城通网盘 API 地址")
	}
	client := opts.HTTPClient
	ownsHTTP := false
	if client == nil {
		client, err = provider.NewHTTPClient("", false, 0)
		if err != nil {
			return nil, err
		}
		ownsHTTP = true
	}
	post := *client
	// Session is sent in the control request body, so never forward that body on redirects.
	post.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	pacer := opts.Pacer
	if pacer == nil {
		caps := provider.DefaultCapabilities(provider.DriverCtFile)
		qps := opts.RateLimitQPS
		if qps <= 0 {
			qps = caps.DefaultQPS
		}
		pacer = provider.NewAdaptivePacer(qps, caps.DefaultConcurrency*2)
	}
	return &Client{
		session: strings.TrimSpace(opts.Session), namespace: space, rootID: root, apiURL: base,
		httpClient: client, postClient: &post, ownsHTTP: ownsHTTP, pacer: pacer,
		cache:       newDirCache(defaultCacheTTL),
		parentLocks: make(map[string]*refMutex),
	}, nil
}

func normalizeID(raw string, prefix byte) string {
	if len(raw) > 0 && raw[0] == prefix {
		raw = raw[1:]
	}
	if raw == "" || strings.Trim(raw, "0123456789") != "" {
		return ""
	}
	raw = strings.TrimLeft(raw, "0")
	if raw == "" {
		raw = "0"
	}
	return string(prefix) + raw
}

func parseHTTPURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("城通网盘返回了无效的 HTTP 地址")
	}
	return u, nil
}

func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverCtFile)
	if c.pacer != nil {
		caps.DefaultQPS = c.pacer.BaseQPS()
	}
	return caps
}

func (c *Client) Close() error {
	if c.ownsHTTP && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	return nil
}

func (c *Client) Pacer() *provider.AdaptivePacer { return c.pacer }

func (c *Client) TestConnection(ctx context.Context) error {
	if _, err := c.post(ctx, "/user/info/profile", nil); err != nil {
		return err
	}
	_, err := c.list(ctx, c.rootID, "", true)
	return err
}

func (c *Client) DeltaList(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

type apiResponse struct {
	Code        json.Number     `json:"code"`
	Message     string          `json:"message"`
	Results     json.RawMessage `json:"results"`
	FolderID    json.RawMessage `json:"folder_id"`
	DownloadURL string          `json:"download_url"`
	UploadURL   string          `json:"upload_url"`
	Exists      json.RawMessage `json:"exists"`
}

type apiError struct {
	endpoint string
	code     int
	message  string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("城通网盘 %s (%d): %s", e.endpoint, e.code, e.message)
}

func (e *apiError) Unwrap() error {
	message := strings.ToLower(e.message)
	if e.code == 401 || (e.code == 403 && isSessionMessage(message)) || (e.code == 400 && isSessionMessage(message)) {
		return provider.ErrAuthExpired
	}
	switch e.code {
	case 404:
		return provider.ErrNotFound
	case 405, 501:
		return provider.ErrUnsupported
	case 400:
		message := strings.ToLower(e.message)
		if strings.Contains(message, "不存在") || strings.Contains(message, "not found") {
			return provider.ErrNotFound
		}
	}
	return nil
}

func isSessionMessage(message string) bool {
	return strings.Contains(message, "session") || strings.Contains(message, "密钥") ||
		strings.Contains(message, "令牌") || strings.Contains(message, "token") ||
		strings.Contains(message, "登录")
}

func (c *Client) post(ctx context.Context, endpoint string, payload map[string]any) (apiResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if payload == nil {
		payload = make(map[string]any, 1)
	}
	payload["session"] = c.session
	body, err := json.Marshal(payload)
	if err != nil {
		return apiResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL+endpoint, bytes.NewReader(body))
	if err != nil {
		return apiResponse{}, errors.New("无法构造城通网盘 API 请求")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if err := c.pacer.Wait(ctx); err != nil {
		return apiResponse{}, err
	}
	resp, err := c.postClient.Do(req)
	if err != nil {
		return apiResponse{}, fmt.Errorf("城通网盘 %s: %w", endpoint, transportError(err))
	}
	defer resp.Body.Close()
	return c.decodeResponse(resp, endpoint, true)
}

func (c *Client) decodeResponse(resp *http.Response, endpoint string, controlAPI bool) (apiResponse, error) {
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	}()
	var result apiResponse
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&result)
	code := resp.StatusCode
	if code >= 200 && code < 300 {
		if decodeErr != nil {
			return apiResponse{}, fmt.Errorf("城通网盘 %s 返回了无效的 JSON 响应: %w", endpoint, decodeErr)
		}
		n, err := result.Code.Int64()
		if err != nil || n < 100 || n > 599 {
			return apiResponse{}, fmt.Errorf("城通网盘 %s 缺少有效的响应代码", endpoint)
		}
		code = int(n)
	}
	if code == http.StatusOK {
		c.pacer.OnSuccess()
		return result, nil
	}
	if code == http.StatusTooManyRequests {
		return result, c.rateLimit(resp)
	}
	message := http.StatusText(code)
	if controlAPI && code == http.StatusUnauthorized {
		message = "Session 无效或已过期，请在城通网盘后台重新生成开放接口登录密钥"
	} else if controlAPI && result.Message != "" {
		message = strings.ReplaceAll(result.Message, c.session, "********")
	}
	// The CDN can return 401 for an expired URL, independently of the OpenAPI Session.
	if !controlAPI {
		return result, fmt.Errorf("城通网盘 %s 请求失败 (%d)", endpoint, code)
	}
	return result, &apiError{endpoint, code, message}
}

func (c *Client) rateLimit(resp *http.Response) error {
	delay := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	return c.pacer.RecordRateLimit(&provider.RateLimitError{RetryAfter: delay, Message: "城通网盘请求过于频繁"})
}

func transportError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err // Keep signed upload and download URLs out of errors and logs.
	}
	return err
}

func (c *Client) postWithID(ctx context.Context, endpoint, field, id string, args map[string]any) (apiResponse, error) {
	args[field] = id[1:]
	result, err := c.post(ctx, endpoint, args)
	var apiErr *apiError
	if errors.As(err, &apiErr) && (apiErr.code == 400 || apiErr.code == 404) {
		args[field] = id
		return c.post(ctx, endpoint, args)
	}
	return result, err
}
