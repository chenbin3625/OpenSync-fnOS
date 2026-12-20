package guangyapan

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

type DeviceAuthConfig struct {
	ClientID       string
	AccountBaseURL string
	UserAgent      string
	HTTPClient     *http.Client
}

type DeviceAuthState string

const (
	DeviceAuthWaiting   DeviceAuthState = "waiting"
	DeviceAuthConfirmed DeviceAuthState = "confirmed"
	DeviceAuthExpired   DeviceAuthState = "expired"
	DeviceAuthDenied    DeviceAuthState = "denied"
	DeviceAuthSlowDown  DeviceAuthState = "slow_down"
)

type DeviceAuthResult struct {
	State        DeviceAuthState
	AccessToken  string
	RefreshToken string
	Sub          string
	ExpiresIn    int64
	Message      string
}

type DeviceAuthSession struct {
	mu sync.Mutex

	clientID       string
	accountBaseURL string
	userAgent      string
	httpClient     *http.Client

	deviceCode              string
	verificationURI         string
	verificationURIComplete string
	interval                time.Duration
	expiresAt               time.Time
	closed                  bool
}

type deviceCodeResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	VerificationURL         string `json:"verification_url"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
	Error                   string `json:"error"`
	ErrorDescription        string `json:"error_description"`
}

func deviceHeaders(userAgent string) http.Header {
	headers := make(http.Header, 3)
	headers.Set("Accept", "application/json, text/plain, */*")
	headers.Set("Content-Type", "application/json")
	headers.Set("User-Agent", userAgent)
	return headers
}

// StartDeviceAuth begins an RFC 8628 device authorization flow.
func StartDeviceAuth(ctx context.Context, cfg DeviceAuthConfig) (*DeviceAuthSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	clientID := strings.TrimSpace(cfg.ClientID)
	if clientID == "" {
		clientID = DefaultClientID
	}
	accountBaseURL := strings.TrimRight(strings.TrimSpace(cfg.AccountBaseURL), "/")
	if accountBaseURL == "" {
		accountBaseURL = DefaultAccountBaseURL
	}
	userAgent := strings.TrimSpace(cfg.UserAgent)
	if userAgent == "" {
		userAgent = defaultUserAgent
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		var err error
		httpClient, err = provider.NewHTTPClient("", false, 30*time.Second)
		if err != nil {
			return nil, err
		}
	}
	body, err := json.Marshal(map[string]string{"client_id": clientID})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, accountBaseURL+"/v1/auth/device/code", bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("光鸭云盘设备码请求地址无效")
	}
	req.Header = deviceHeaders(userAgent)
	req.ContentLength = int64(len(body))
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("光鸭云盘设备码请求失败: %w", unwrapURLError(err))
	}
	rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseSize))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("读取光鸭云盘设备码响应失败: %w", readErr)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		apiErr := newHTTPAPIError(resp.StatusCode, resp.Header, rawBody, "POST /v1/auth/device/code")
		if apiErr.Msg == "" {
			apiErr.Msg = "设备码请求被限频"
		}
		return nil, apiErr
	}
	var data deviceCodeResponse
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if err := json.Unmarshal(rawBody, &data); err != nil {
			return nil, fmt.Errorf("解析光鸭云盘设备码响应失败: %w", err)
		}
	}
	msg := strings.TrimSpace(data.ErrorDescription)
	if msg == "" {
		msg = strings.TrimSpace(data.Error)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || msg != "" || strings.TrimSpace(data.DeviceCode) == "" {
		apiErr := &APIError{
			HTTPStatus: resp.StatusCode,
			Msg:        msg,
			Operation:  "POST /v1/auth/device/code",
		}
		if apiErr.Msg == "" {
			apiErr.Msg = truncateString(string(rawBody))
		}
		return nil, apiErr
	}
	interval := time.Duration(data.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	expiresIn := data.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 600
	}
	verificationURI := strings.TrimSpace(data.VerificationURI)
	if verificationURI == "" {
		verificationURI = strings.TrimSpace(data.VerificationURL)
	}
	verificationURIComplete := strings.TrimSpace(data.VerificationURIComplete)
	if verificationURI == "" && verificationURIComplete == "" {
		return nil, errors.New("光鸭云盘设备码响应缺少验证地址")
	}
	if verificationURIComplete == "" && verificationURI != "" && strings.TrimSpace(data.UserCode) != "" {
		if parsed, parseErr := url.Parse(verificationURI); parseErr == nil {
			query := parsed.Query()
			query.Set("user_code", strings.TrimSpace(data.UserCode))
			parsed.RawQuery = query.Encode()
			verificationURIComplete = parsed.String()
		}
	}
	return &DeviceAuthSession{
		clientID:                clientID,
		accountBaseURL:          accountBaseURL,
		userAgent:               userAgent,
		httpClient:              httpClient,
		deviceCode:              strings.TrimSpace(data.DeviceCode),
		verificationURI:         verificationURI,
		verificationURIComplete: verificationURIComplete,
		interval:                interval,
		expiresAt:               time.Now().Add(time.Duration(expiresIn) * time.Second),
	}, nil
}

func (s *DeviceAuthSession) QRCodeURL() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.verificationURIComplete != "" {
		return s.verificationURIComplete
	}
	return s.verificationURI
}

func (s *DeviceAuthSession) ExpiresIn() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.expiresAt.IsZero() {
		return 0
	}
	remaining := time.Until(s.expiresAt)
	if remaining <= 0 {
		return 0
	}
	return int((remaining + time.Second - 1) / time.Second)
}

func (s *DeviceAuthSession) Interval() time.Duration {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.interval <= 0 {
		return 5 * time.Second
	}
	return s.interval
}

func (s *DeviceAuthSession) Poll(ctx context.Context) (DeviceAuthResult, error) {
	if s == nil {
		return DeviceAuthResult{}, errors.New("光鸭云盘设备码会话为空")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return DeviceAuthResult{}, errors.New("光鸭云盘设备码会话已关闭")
	}
	clientID := s.clientID
	accountBaseURL := s.accountBaseURL
	userAgent := s.userAgent
	httpClient := s.httpClient
	deviceCode := s.deviceCode
	expiresAt := s.expiresAt
	s.mu.Unlock()

	if httpClient == nil || strings.TrimSpace(accountBaseURL) == "" || strings.TrimSpace(deviceCode) == "" {
		return DeviceAuthResult{}, errors.New("光鸭云盘设备码会话未初始化")
	}
	if !expiresAt.IsZero() && time.Now().After(expiresAt) {
		return DeviceAuthResult{State: DeviceAuthExpired, Message: "设备码已过期"}, nil
	}
	body, err := json.Marshal(map[string]string{
		"client_id":   clientID,
		"grant_type":  "urn:ietf:params:oauth:grant-type:device_code",
		"device_code": deviceCode,
	})
	if err != nil {
		return DeviceAuthResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, accountBaseURL+"/v1/auth/token", bytes.NewReader(body))
	if err != nil {
		return DeviceAuthResult{}, errors.New("光鸭云盘设备码轮询地址无效")
	}
	req.Header = deviceHeaders(userAgent)
	req.ContentLength = int64(len(body))
	resp, err := httpClient.Do(req)
	if err != nil {
		return DeviceAuthResult{}, fmt.Errorf("光鸭云盘设备码轮询失败: %w", unwrapURLError(err))
	}
	rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseSize))
	_ = resp.Body.Close()
	if readErr != nil {
		return DeviceAuthResult{}, fmt.Errorf("读取光鸭云盘设备码轮询响应失败: %w", readErr)
	}
	var token tokenResponse
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if err := json.Unmarshal(rawBody, &token); err != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return DeviceAuthResult{}, fmt.Errorf("解析光鸭云盘设备码轮询响应失败: %w", err)
		}
	}
	if strings.TrimSpace(token.AccessToken) != "" {
		expiresIn := token.ExpiresIn
		if expiresIn <= 0 {
			expiresIn = 7200
		}
		return DeviceAuthResult{
			State:        DeviceAuthConfirmed,
			AccessToken:  strings.TrimSpace(token.AccessToken),
			RefreshToken: strings.TrimSpace(token.RefreshToken),
			Sub:          strings.TrimSpace(token.Sub),
			ExpiresIn:    expiresIn,
			Message:      "授权成功",
		}, nil
	}
	oauthError := strings.ToLower(strings.TrimSpace(token.Error))
	message := strings.TrimSpace(token.ErrorDescription)
	if message == "" {
		message = strings.TrimSpace(token.Error)
	}
	switch oauthError {
	case "authorization_pending":
		return DeviceAuthResult{State: DeviceAuthWaiting, Message: message}, nil
	case "slow_down":
		s.mu.Lock()
		s.interval += 5 * time.Second
		s.mu.Unlock()
		if message == "" {
			message = "轮询过快，请降低频率"
		}
		return DeviceAuthResult{State: DeviceAuthSlowDown, Message: message}, nil
	case "expired_token":
		if message == "" {
			message = "设备码已过期"
		}
		return DeviceAuthResult{State: DeviceAuthExpired, Message: message}, nil
	case "access_denied", "authorization_declined":
		if message == "" {
			message = "用户已拒绝授权"
		}
		return DeviceAuthResult{State: DeviceAuthDenied, Message: message}, nil
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		apiErr := newHTTPAPIError(resp.StatusCode, resp.Header, rawBody, "POST /v1/auth/token")
		if apiErr.Msg == "" {
			apiErr.Msg = "设备码轮询被限频"
		}
		return DeviceAuthResult{}, apiErr
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && token.Error == "" {
		if message == "" {
			message = "等待用户授权"
		}
		return DeviceAuthResult{State: DeviceAuthWaiting, Message: message}, nil
	}
	apiErr := &APIError{
		HTTPStatus: resp.StatusCode,
		Code:       token.ErrorCode,
		Msg:        message,
		Operation:  "POST /v1/auth/token",
	}
	if apiErr.Msg == "" {
		apiErr.Msg = truncateString(string(rawBody))
	}
	return DeviceAuthResult{}, apiErr
}

func (s *DeviceAuthSession) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}
