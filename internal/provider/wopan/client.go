package wopan

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	DefaultAPIBaseURL = "https://panservice.mail.wo.cn"
	defaultUploadURL  = "https://tjupload.pan.wo.cn"
	defaultUserAgent  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/114.0.0.0 Safari/537.36 Edg/114.0.1823.37"
	webOrigin         = "https://pan.wo.cn"
	clientID          = "1001000021"
	clientSecret      = "XFmi9GS2hzk98jGX" // WoPan web protocol constant, not an account secret.
	protocolIV        = "wNSOYIB1k1DjY5lA"
	pageSize          = 100
)

type Client struct {
	apiClient    *http.Client
	uploadClient *http.Client
	download     *http.Client
	ownsHTTP     bool
	apiBaseURL   string
	uploadURL    string
	userAgent    string
	rootID       string
	familyID     string
	spaceType    string
	qps          float64
	pacer        *provider.AdaptivePacer
	session      *provider.WopanSession

	metadataMu      sync.Mutex
	defaultFamilyID string
	fileTypes       map[string]fileType
}

var (
	_ provider.Backend       = (*Client)(nil)
	_ provider.PacerProvider = (*Client)(nil)
)

func NewClient(opts provider.WopanOptions) (*Client, error) {
	accessToken := strings.TrimSpace(opts.AccessToken)
	refreshToken := strings.TrimSpace(opts.RefreshToken)
	if len(accessToken) < provider.WopanMinAccessTokenLength && refreshToken == "" {
		return nil, fmt.Errorf("%w: 请填写沃盘 Refresh Token 或至少 16 字节的 Access Token", provider.ErrAuthExpired)
	}
	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = DefaultAPIBaseURL
	}
	if _, err := transferURL(apiBase); err != nil {
		return nil, fmt.Errorf("沃盘 API 地址无效: %w", err)
	}
	uploadBase := strings.TrimRight(strings.TrimSpace(opts.UploadBaseURL), "/")
	if uploadBase != "" {
		if _, err := transferURL(uploadBase); err != nil {
			return nil, fmt.Errorf("沃盘上传地址无效: %w", err)
		}
	}
	userAgent := strings.TrimSpace(opts.UserAgent)
	if userAgent == "" {
		userAgent = defaultUserAgent
	}
	root := strings.TrimSpace(opts.RootFolderID)
	if root == "" {
		root = "0"
	}
	family := strings.TrimSpace(opts.FamilyID)
	space := "0"
	if family != "" {
		space = "1"
	}
	client := opts.HTTPClient
	ownsHTTP := client == nil
	if ownsHTTP {
		var err error
		client, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 0)
		if err != nil {
			return nil, err
		}
	}
	apiClient, uploadClient, download := *client, *client, *client
	if apiClient.Timeout == 0 {
		apiClient.Timeout = 45 * time.Second
	}
	uploadClient.Timeout = 0
	download.Timeout = 0
	// Dispatcher and upload requests carry credentials in headers or the body.
	apiClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	uploadClient.CheckRedirect = apiClient.CheckRedirect
	download.Jar = nil
	qps := opts.RateLimitQPS
	if qps <= 0 {
		qps = provider.DefaultCapabilities(provider.DriverWopan).DefaultQPS
	}
	pacer := opts.Pacer
	if pacer == nil {
		pacer = provider.NewAdaptivePacer(qps, 4)
	}
	session := opts.Session
	if session == nil {
		session = provider.NewWopanSession(provider.OAuthToken{
			AccessToken: accessToken, RefreshToken: refreshToken, Expiry: opts.TokenExpiresAt,
		}, nil)
	}
	return &Client{
		apiClient: &apiClient, uploadClient: &uploadClient, download: &download, ownsHTTP: ownsHTTP,
		apiBaseURL: apiBase, uploadURL: uploadBase, userAgent: userAgent,
		rootID: root, familyID: family, spaceType: space, qps: qps, pacer: pacer, session: session,
	}, nil
}

func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverWopan)
	caps.DefaultQPS = c.qps
	return caps
}

func (c *Client) Pacer() *provider.AdaptivePacer { return c.pacer }

func (c *Client) Close() error {
	if c.ownsHTTP {
		c.apiClient.CloseIdleConnections()
	}
	return nil
}

func (c *Client) DeltaList(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

func (c *Client) TestConnection(ctx context.Context) error {
	_, err := c.listPage(ctx, c.rootID, 0)
	return err
}

type dispatcherHeader struct {
	Key     string `json:"key"`
	ResTime int64  `json:"resTime"`
	ReqSeq  int    `json:"reqSeq"`
	Channel string `json:"channel"`
	Sign    string `json:"sign"`
	Version string `json:"version"`
}

type dispatcherResponse struct {
	Status string `json:"STATUS"`
	Rsp    struct {
		Code string          `json:"RSP_CODE"`
		Data json.RawMessage `json:"DATA"`
	} `json:"RSP"`
}

func encryptParam(param map[string]any, key string) (string, error) {
	plain, err := json.Marshal(param)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return "", err
	}
	padding := aes.BlockSize - len(plain)%aes.BlockSize
	plain = append(plain, bytes.Repeat([]byte{byte(padding)}, padding)...)
	cipher.NewCBCEncrypter(block, []byte(protocolIV)).CryptBlocks(plain, plain)
	return base64.StdEncoding.EncodeToString(plain), nil
}

func decodeData(data json.RawMessage, key string, out any) error {
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return errors.New("响应缺少 DATA")
	}
	if data[0] == '"' {
		var encoded string
		if err := json.Unmarshal(data, &encoded); err != nil {
			return err
		}
		plain, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(plain) == 0 || len(plain)%aes.BlockSize != 0 {
			return errors.New("响应密文格式无效")
		}
		block, err := aes.NewCipher([]byte(key))
		if err != nil {
			return err
		}
		cipher.NewCBCDecrypter(block, []byte(protocolIV)).CryptBlocks(plain, plain)
		padding := int(plain[len(plain)-1])
		if padding < 1 || padding > aes.BlockSize || !bytes.Equal(plain[len(plain)-padding:], bytes.Repeat([]byte{byte(padding)}, padding)) {
			return errors.New("响应密文填充无效")
		}
		data = plain[:len(plain)-padding]
	}
	return json.Unmarshal(data, out)
}

func (c *Client) refresh(ctx context.Context, refreshToken string) (provider.OAuthToken, error) {
	var token provider.OAuthToken
	param := map[string]any{"refreshToken": refreshToken, "clientSecret": clientSecret}
	if err := c.dispatch(ctx, "api-user", "AppRefreshToken", "", param, &token); err != nil {
		return provider.OAuthToken{}, err
	}
	token.AccessToken = strings.TrimSpace(token.AccessToken)
	token.RefreshToken = strings.TrimSpace(token.RefreshToken)
	if token.ExpiresIn > 0 {
		token.Expiry = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second)
	}
	return token, nil
}

func (c *Client) home(ctx context.Context, op string, params map[string]any, out any, safeToRetry bool) error {
	return c.retry(ctx, safeToRetry, func() error {
		token, err := c.session.AccessToken(ctx, "", c.refresh)
		if err != nil {
			return err
		}
		err = c.dispatch(ctx, "wohome", op, token, params, out)
		if !errors.Is(err, provider.ErrAuthExpired) {
			return err
		}
		token, err = c.session.AccessToken(ctx, token, c.refresh)
		if err != nil {
			return err
		}
		return c.dispatch(ctx, "wohome", op, token, params, out)
	})
}

func (c *Client) dispatch(ctx context.Context, channel, op, token string, params map[string]any, out any) error {
	key := clientSecret
	if channel == "wohome" {
		key = token[:provider.WopanMinAccessTokenLength]
	}
	param, err := encryptParam(params, key)
	if err != nil {
		return fmt.Errorf("沃盘 %s: %w", op, err)
	}
	body := map[string]any{"param": param, "secret": true}
	if channel == "api-user" {
		body["clientId"] = clientID
	}
	if op == "ClassifyRule" || op == "GetZoneInfo" {
		delete(body, "secret")
		body["key"] = true
	}
	header := dispatcherHeader{Key: op, ResTime: time.Now().UnixMilli(), ReqSeq: 100000 + rand.IntN(8999), Channel: channel}
	header.Sign = fmt.Sprintf("%x", md5.Sum(fmt.Appendf(nil, "%s%d%d%s%s", header.Key, header.ResTime, header.ReqSeq, header.Channel, header.Version)))
	payload, err := json.Marshal(struct {
		Header dispatcherHeader `json:"header"`
		Body   map[string]any   `json:"body"`
	}{Header: header, Body: body})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBaseURL+"/"+channel+"/dispatcher", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	c.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Accesstoken", token)
	}
	var res dispatcherResponse
	if err := c.doJSON(req, c.apiClient, op, &res); err != nil {
		if op == "AppRefreshToken" && statusCode(err) == http.StatusBadRequest {
			return fmt.Errorf("%w: 沃盘拒绝了 Refresh Token", provider.ErrAuthExpired)
		}
		return err
	}
	if res.Status != "200" {
		if status, err := strconv.Atoi(res.Status); err == nil && status >= 400 && status < 600 {
			return responseError(op, status, "")
		}
		return fmt.Errorf("沃盘 %s 返回异常状态 %q", op, res.Status)
	}
	if res.Rsp.Code != "0000" {
		switch res.Rsp.Code {
		case "9999", "401", "invalid_grant", "invalid_token":
			return fmt.Errorf("%w: 沃盘 %s (代码 %s)", provider.ErrAuthExpired, op, res.Rsp.Code)
		case "429":
			c.pacer.OnRateLimit(0)
			return &provider.RateLimitError{Message: "沃盘 " + op}
		case "404":
			return fmt.Errorf("%w: 沃盘 %s", provider.ErrNotFound, op)
		default:
			return fmt.Errorf("沃盘 %s 失败 (代码 %q)", op, res.Rsp.Code)
		}
	}
	if out != nil {
		if err := decodeData(res.Rsp.Data, key, out); err != nil {
			return fmt.Errorf("解析沃盘 %s 响应: %w", op, err)
		}
	}
	return nil
}

func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Origin", webOrigin)
	req.Header.Set("Referer", webOrigin+"/")
}

func (c *Client) doJSON(req *http.Request, client *http.Client, op string, out any) error {
	resp, err := c.do(req, client, op)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return responseError(op, resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	const maxJSON = 8 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON+1))
	if err != nil {
		return &requestFailure{message: fmt.Sprintf("读取沃盘 %s 响应: %v", op, err), transient: true}
	}
	if len(data) > maxJSON {
		return fmt.Errorf("沃盘 %s 响应过大", op)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("解析沃盘 %s 响应: %w", op, err)
	}
	return nil
}

func (c *Client) do(req *http.Request, client *http.Client, op string) (*http.Response, error) {
	if err := c.pacer.Wait(req.Context()); err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		// A url.Error includes the signed download URL.
		return nil, &requestFailure{message: "沃盘 " + op + " 网络请求失败", transient: true}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		c.pacer.OnRateLimit(retryAfter(resp.Header.Get("Retry-After")))
	} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		c.pacer.OnSuccess()
	}
	return resp, nil
}

type requestFailure struct {
	message   string
	status    int
	transient bool
}

func (e *requestFailure) Error() string { return e.message }

func statusCode(err error) int {
	var failure *requestFailure
	if errors.As(err, &failure) {
		return failure.status
	}
	return 0
}

func responseError(op string, status int, retryHeader string) error {
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: 沃盘 %s 返回 HTTP 401", provider.ErrAuthExpired, op)
	case http.StatusTooManyRequests:
		return &provider.RateLimitError{RetryAfter: retryAfter(retryHeader), Message: "沃盘 " + op}
	case http.StatusNotFound:
		return fmt.Errorf("%w: 沃盘 %s 返回 HTTP 404", provider.ErrNotFound, op)
	case http.StatusForbidden:
		return &requestFailure{status: status, message: "沃盘 " + op + " 返回 HTTP 403，请检查 User-Agent、代理和访问权限"}
	default:
		return &requestFailure{
			status: status, transient: status == http.StatusRequestTimeout || status >= 500,
			message: fmt.Sprintf("沃盘 %s 返回 HTTP %d", op, status),
		}
	}
}

func retryAfter(value string) time.Duration {
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(time.Until(at), 0)
	}
	return 0
}

func (c *Client) retry(ctx context.Context, safeToRetry bool, fn func() error) error {
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil || !safeToRetry || attempt == 2 {
			return err
		}
		var retryable *requestFailure
		var rateLimit *provider.RateLimitError
		delay := time.Duration(1<<attempt) * 200 * time.Millisecond
		switch {
		case errors.As(err, &rateLimit):
			delay = max(delay, rateLimit.RetryAfter)
			if delay > 3*time.Second {
				return err
			}
		case errors.As(err, &retryable) && retryable.transient:
		default:
			return err
		}
		timer := time.NewTimer(provider.JitterDuration(delay))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func transferURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("需要有效的 HTTP(S) 地址")
	}
	return u, nil
}
