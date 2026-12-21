package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultMaxResponseBytes is the default cap for reading notification HTTP responses.
const DefaultMaxResponseBytes int64 = 8192

const (
	defaultHTTPTimeout           = 10 * time.Second
	defaultResponseHeaderTimeout = 8 * time.Second
	defaultIdleConnTimeout       = 60 * time.Second
)

var (
	defaultSafeClientOnce sync.Once
	defaultSafeClient     *http.Client
)

// ClientPool caches outbound *http.Client instances keyed by proxy setting.
// Callers retain ownership of baseClient passed to NewClientPool.
type ClientPool struct {
	mu         sync.Mutex
	baseClient *http.Client
	clients    map[string]*http.Client
}

// NewClientPool creates a ClientPool using baseClient for empty proxy settings.
// When baseClient is nil, a safe default client inheriting environment proxy settings is created.
func NewClientPool(baseClient *http.Client) *ClientPool {
	if baseClient == nil {
		baseClient, _ = buildHTTPClient("")
	}
	return &ClientPool{
		baseClient: baseClient,
		clients:    make(map[string]*http.Client),
	}
}

// ClientForProxy returns a cached *http.Client configured for proxyURL.
// Empty string returns baseClient; "direct" disables proxies; http, https, socks5,
// and socks5h URLs route through the specified proxy.
func (p *ClientPool) ClientForProxy(proxyURL string) (*http.Client, error) {
	key := strings.TrimSpace(proxyURL)
	if strings.EqualFold(key, "direct") {
		key = "direct"
	}
	if key == "" {
		return p.baseClient, nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.clients[key]; ok {
		return c, nil
	}
	c, err := buildHTTPClient(key)
	if err != nil {
		return nil, err
	}
	p.clients[key] = c
	return c, nil
}

// Close closes idle connections on all proxy clients created by this pool.
// It does not close the caller-owned baseClient.
func (p *ClientPool) Close() {
	p.mu.Lock()
	clients := make([]*http.Client, 0, len(p.clients))
	for _, c := range p.clients {
		clients = append(clients, c)
	}
	p.clients = make(map[string]*http.Client)
	p.mu.Unlock()

	for _, c := range clients {
		c.CloseIdleConnections()
	}
}

// PostJSON sends an HTTP request with an optional JSON payload (or raw []byte body
// passed through unchanged) and reads up to maxRespBytes of the response body.
// Error messages intentionally omit the endpoint URL and secrets.
func PostJSON(ctx context.Context, client *http.Client, method, endpoint string, headers map[string]string, payload any, maxRespBytes int64) (int, []byte, error) {
	if client == nil {
		client = getDefaultSafeClient()
	}
	if method == "" {
		method = http.MethodPost
	}
	if maxRespBytes <= 0 {
		maxRespBytes = DefaultMaxResponseBytes
	}

	var bodyReader io.Reader
	if payload != nil {
		var bodyBytes []byte
		if raw, ok := payload.([]byte); ok {
			bodyBytes = raw
		} else {
			var err error
			bodyBytes, err = json.Marshal(payload)
			if err != nil {
				return 0, nil, errors.New("请求体序列化失败")
			}
		}
		bodyReader = bytes.NewReader(bodyBytes)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, nil, errors.New("通知请求地址无效")
	}

	hasContentType := false
	for k, v := range headers {
		if strings.EqualFold(k, "Content-Type") {
			hasContentType = true
		}
		req.Header.Set(k, v)
	}
	if payload != nil && !hasContentType {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}

	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return 0, nil, errors.New("通知请求超时")
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return 0, nil, errors.New("通知请求已取消")
		}
		return 0, nil, errors.New("通知接收端无法连接")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, DefaultMaxResponseBytes))
		_ = resp.Body.Close()
	}()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return resp.StatusCode, nil, errors.New("通知响应读取超时")
		}
		return resp.StatusCode, nil, errors.New("通知响应读取失败")
	}
	return resp.StatusCode, data, nil
}

func getDefaultSafeClient() *http.Client {
	defaultSafeClientOnce.Do(func() {
		defaultSafeClient, _ = buildHTTPClient("")
	})
	return defaultSafeClient
}

func blockRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func parseProxyURL(raw string) (*url.URL, error) {
	if raw == "" || strings.EqualFold(raw, "direct") {
		return nil, nil
	}
	if hasControlChar(raw) {
		return nil, errors.New("代理地址包含非法控制字符")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("代理地址格式无效")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, errors.New("代理协议仅支持 http、https、socks5、socks5h 或 direct")
	}
	if u.Hostname() == "" {
		return nil, errors.New("代理地址缺少有效主机名")
	}
	return u, nil
}

func buildHTTPClient(proxyURL string) (*http.Client, error) {
	raw := strings.TrimSpace(proxyURL)
	proxy, err := parseProxyURL(raw)
	if err != nil {
		return nil, err
	}

	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		transport = base.Clone()
	} else {
		transport = &http.Transport{
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			MaxIdleConns:          100,
		}
	}

	switch {
	case raw == "":
		transport.Proxy = http.ProxyFromEnvironment
	case proxy == nil:
		transport.Proxy = nil
	default:
		transport.Proxy = http.ProxyURL(proxy)
	}

	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		tlsCfg := transport.TLSClientConfig.Clone()
		if tlsCfg.MinVersion < tls.VersionTLS12 {
			tlsCfg.MinVersion = tls.VersionTLS12
		}
		transport.TLSClientConfig = tlsCfg
	}
	transport.ResponseHeaderTimeout = defaultResponseHeaderTimeout
	transport.IdleConnTimeout = defaultIdleConnTimeout

	return &http.Client{
		Transport:     transport,
		Timeout:       defaultHTTPTimeout,
		CheckRedirect: blockRedirects,
	}, nil
}
