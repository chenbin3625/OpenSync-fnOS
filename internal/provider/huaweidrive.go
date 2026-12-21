package provider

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

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
)

const (
	huaweiDriveAPI       = "https://driveapis.cloud.huawei.com.cn/drive/v1"
	huaweiDriveUploadAPI = "https://driveapis.cloud.huawei.com.cn/upload/drive/v1"
	huaweiDriveTokenURL  = "https://oauth-login.cloud.huawei.com/oauth2/v3/token"
	huaweiDriveRoot      = "root"
	huaweiDriveFolder    = "application/vnd.huawei-apps.folder"
	huaweiJSONType       = "application/json; charset=UTF-8"
	huaweiRequestTimeout = 60 * time.Second
	huaweiDirCacheTTL    = 30 * time.Second
	huaweiDirCacheCap    = 4096
)

type huaweiDriveEndpoints struct {
	api, upload, token string
}

type huaweiDirCacheEntry struct {
	file      huaweiDriveFile
	expiresAt time.Time
}

type huaweiDriveBackend struct {
	endpoints   huaweiDriveEndpoints
	http        *http.Client
	auth        *huaweiDriveCredentials
	pacer       *AdaptivePacer
	rootID      string
	rootPath    string
	accountID   string
	revision    int64
	skipRefresh bool

	dirCacheMu sync.RWMutex
	dirCache   map[string]huaweiDirCacheEntry
}

var (
	_ Backend       = (*huaweiDriveBackend)(nil)
	_ PacerProvider = (*huaweiDriveBackend)(nil)
)

// Share refreshes across the sync tasks and file browser for the same connection revision.
type huaweiDriveCredentials struct {
	mu           sync.RWMutex
	gate         chan struct{}
	revision     int64
	pending      string
	clientID     string
	clientSecret string
	token        OAuthToken
	persist      func(map[string]string) error
}

func parseHuaweiDriveConfig(config map[string]string) (OAuthToken, error) {
	if strings.TrimSpace(config["client_id"]) == "" || strings.TrimSpace(config["client_secret"]) == "" {
		return OAuthToken{}, errors.New("华为云空间需要填写同一个 OAuth 应用的 Client ID 和 Client Secret")
	}
	var token OAuthToken
	if err := json.Unmarshal([]byte(config["token"]), &token); err != nil || strings.TrimSpace(token.RefreshToken) == "" {
		return OAuthToken{}, fmt.Errorf("%w: 华为云空间需要包含 refresh_token 的 OAuth Token JSON", ErrAuthExpired)
	}
	if root := strings.TrimSpace(config["root_folder_id"]); root != "" && !validHuaweiID(root) {
		return OAuthToken{}, errors.New("华为云空间根目录 ID 无效")
	}
	return token, nil
}

// ValidateHuaweiDriveConfig checks the settings needed to refresh a Drive token.
func ValidateHuaweiDriveConfig(config map[string]string) error {
	_, err := parseHuaweiDriveConfig(config)
	return err
}

// ValidateHuaweiDriveConfigUpdate prevents carrying an old refresh token over to a different OAuth client.
func ValidateHuaweiDriveConfigUpdate(previous, config map[string]string) error {
	token, err := parseHuaweiDriveConfig(config)
	if err != nil {
		return err
	}
	if strings.TrimSpace(previous["client_id"]) == strings.TrimSpace(config["client_id"]) &&
		strings.TrimSpace(previous["client_secret"]) == strings.TrimSpace(config["client_secret"]) {
		return nil
	}
	var oldToken OAuthToken
	_ = json.Unmarshal([]byte(previous["token"]), &oldToken)
	if strings.TrimSpace(oldToken.RefreshToken) == strings.TrimSpace(token.RefreshToken) ||
		(strings.TrimSpace(oldToken.AccessToken) != "" && strings.TrimSpace(oldToken.AccessToken) == strings.TrimSpace(token.AccessToken)) {
		return fmt.Errorf("%w: 更新华为云空间 OAuth 应用凭据时，请同时填写该应用重新授权取得的 Token", ErrAuthExpired)
	}
	return nil
}

func (f *Factory) openHuaweiDrive(spec RemoteSpec, proxy string, insecure bool, rootPath string, pacer *AdaptivePacer, persist func(map[string]string) error) (*huaweiDriveBackend, error) {
	token, err := parseHuaweiDriveConfig(spec.Config)
	if err != nil {
		return nil, err
	}
	client, err := NewHTTPClient(proxy, insecure, 0)
	if err != nil {
		return nil, err
	}
	client.Transport.(*http.Transport).ResponseHeaderTimeout = huaweiRequestTimeout
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		first := via[0]
		if first.Method != http.MethodGet || len(via) >= 10 || (first.URL.Scheme == "https" && req.URL.Scheme != "https") {
			return http.ErrUseLastResponse
		}
		if req.URL.Host != first.URL.Host {
			req.Header.Del("Authorization")
		}
		return nil
	}
	endpoints := f.huaweiEndpoints
	if endpoints.api == "" {
		endpoints = huaweiDriveEndpoints{huaweiDriveAPI, huaweiDriveUploadAPI, resolveHuaweiDriveTokenEndpoint()}
	}
	rootID := strings.TrimSpace(spec.Config["root_folder_id"])
	if rootID == "" {
		rootID = huaweiDriveRoot
	}
	return &huaweiDriveBackend{
		endpoints:   endpoints,
		http:        client,
		auth:        f.huaweiDriveAuth(spec, token, persist),
		pacer:       pacer,
		rootID:      rootID,
		rootPath:    rootPath,
		accountID:   spec.ID,
		revision:    spec.Revision,
		skipRefresh: spec.SkipCredentialRefresh,
	}, nil
}

func (f *Factory) huaweiDriveAuth(spec RemoteSpec, token OAuthToken, persist func(map[string]string) error) *huaweiDriveCredentials {
	state := &huaweiDriveCredentials{
		gate: make(chan struct{}, 1), revision: spec.Revision, token: token, persist: persist,
		clientID: strings.TrimSpace(spec.Config["client_id"]), clientSecret: strings.TrimSpace(spec.Config["client_secret"]),
	}
	rid := strings.TrimSpace(spec.ID)
	if persist == nil || spec.SkipCredentialRefresh || rid == "" {
		return state
	}
	f.huaweiMu.Lock()
	defer f.huaweiMu.Unlock()
	if old := f.huaweiCredentials[rid]; old != nil {
		if old.revision > state.revision {
			return state
		}
		if old.revision == state.revision && old.clientID == state.clientID && old.clientSecret == state.clientSecret {
			return old
		}
	}
	if f.huaweiCredentials == nil {
		f.huaweiCredentials = make(map[string]*huaweiDriveCredentials)
	}
	f.huaweiCredentials[rid] = state
	return state
}

func (b *huaweiDriveBackend) accessToken(ctx context.Context, rejected string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	auth := b.auth
	auth.mu.RLock()
	tok := auth.token
	pending := auth.pending
	hasPersist := auth.persist != nil
	auth.mu.RUnlock()

	if b.skipRefresh {
		if tok.AccessToken == "" || tok.AccessToken == rejected ||
			(!tok.Expiry.IsZero() && time.Until(tok.Expiry) <= 0) {
			return "", fmt.Errorf("%w: 请在华为云空间连接中刷新凭据后重新测试代理", ErrAuthExpired)
		}
		return tok.AccessToken, nil
	}
	if tok.AccessToken != "" && tok.AccessToken != rejected &&
		(tok.Expiry.IsZero() || time.Until(tok.Expiry) >= 30*time.Second) &&
		(!hasPersist || pending == "") {
		return tok.AccessToken, nil
	}

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case auth.gate <- struct{}{}:
		defer func() { <-auth.gate }()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	auth.mu.RLock()
	tok = auth.token
	pending = auth.pending
	auth.mu.RUnlock()

	if tok.AccessToken == "" || tok.AccessToken == rejected ||
		(!tok.Expiry.IsZero() && time.Until(tok.Expiry) < 30*time.Second) {
		if err := b.pacer.Wait(ctx); err != nil {
			return "", err
		}
		refreshCtx, cancel := context.WithTimeout(ctx, huaweiRequestTimeout)
		form := url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {tok.RefreshToken},
			"client_id": {auth.clientID}, "client_secret": {auth.clientSecret},
		}
		updated, err := postHuaweiDriveToken(refreshCtx, b.http, b.endpoints.token, form, tok.RefreshToken)
		cancel()
		if err != nil {
			return "", b.pacer.RecordRateLimit(err)
		}
		b.pacer.OnSuccess()
		var nextPending string
		if auth.persist != nil {
			raw, err := json.Marshal(updated)
			if err != nil {
				return "", err
			}
			nextPending = string(raw)
		}
		auth.mu.Lock()
		auth.token = *updated
		tok = auth.token
		if auth.persist != nil {
			auth.pending = nextPending
			pending = nextPending
		}
		auth.mu.Unlock()
	}
	if auth.persist != nil && pending != "" {
		if err := auth.persist(map[string]string{"token": pending}); err != nil {
			return "", fmt.Errorf("保存华为云空间刷新凭据: %w", err)
		}
		auth.mu.Lock()
		if auth.pending == pending {
			auth.pending = ""
		}
		auth.mu.Unlock()
	}
	return tok.AccessToken, nil
}

func (b *huaweiDriveBackend) Capabilities() Capabilities {
	caps := DefaultCapabilities(DriverHuaweiDrive)
	caps.DefaultQPS = b.pacer.BaseQPS()
	return caps
}

func (b *huaweiDriveBackend) Pacer() *AdaptivePacer { return b.pacer }

func (b *huaweiDriveBackend) Close() error {
	b.http.CloseIdleConnections()
	return nil
}

// request can replay the same request once after a 401, including buffered upload parts.
func (b *huaweiDriveBackend) request(ctx context.Context, method, endpoint string, headers http.Header, body []byte) (*http.Response, error) {
	var rejected string
	for attempt := 0; ; attempt++ {
		token, err := b.accessToken(ctx, rejected)
		if err != nil {
			return nil, err
		}
		if err := b.pacer.Wait(ctx); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, errors.New("华为云空间请求地址无效")
		}
		if headers != nil {
			req.Header = headers.Clone()
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := b.http.Do(req)
		if err != nil {
			var requestErr *url.Error
			if errors.As(err, &requestErr) {
				err = requestErr.Err
			}
			return nil, fmt.Errorf("华为云空间 %s 请求: %w", method, err)
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			drainAndClose(resp.Body)
			rejected = token
			continue
		}
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			drainAndClose(resp.Body)
			return nil, b.pacer.RecordRateLimit(&RateLimitError{
				RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
				Message:    "华为云空间 HTTP 429",
			})
		case resp.StatusCode < 300 || resp.StatusCode == http.StatusPermanentRedirect:
			b.pacer.OnSuccess()
		}
		return resp, nil
	}
}

type huaweiDriveError struct {
	status  int
	reason  string
	message string
}

func (e *huaweiDriveError) Error() string {
	return fmt.Sprintf("华为云空间 HTTP %d %s", e.status, strings.TrimSpace(e.reason+" "+e.message))
}

func (e *huaweiDriveError) Unwrap() error {
	switch e.status {
	case http.StatusUnauthorized:
		return ErrAuthExpired
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusConflict, http.StatusPreconditionFailed:
		return ErrRemoteChanged
	default:
		return nil
	}
}

func huaweiResponseError(resp *http.Response) error {
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&payload)
	err := &huaweiDriveError{status: resp.StatusCode, message: payload.Error.Message}
	if len(payload.Error.Errors) != 0 {
		err.reason = payload.Error.Errors[0].Reason
	}
	return err
}

func (b *huaweiDriveBackend) jsonRequest(ctx context.Context, method, endpoint string, metadata, result any) error {
	return b.jsonRequestWithHeaders(ctx, method, endpoint, nil, metadata, result)
}

func (b *huaweiDriveBackend) jsonRequestWithHeaders(ctx context.Context, method, endpoint string, headers http.Header, metadata, result any) error {
	ctx, cancel := context.WithTimeout(ctx, huaweiRequestTimeout)
	defer cancel()
	var body []byte
	if metadata != nil {
		var err error
		body, err = json.Marshal(metadata)
		if err != nil {
			return err
		}
		if headers == nil {
			headers = make(http.Header)
		}
		headers.Set("Content-Type", huaweiJSONType)
	}
	resp, err := b.request(ctx, method, endpoint, headers, body)
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return huaweiResponseError(resp)
	}
	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		return fmt.Errorf("读取华为云空间响应: %w", err)
	}
	return nil
}

func huaweiFields() url.Values { return url.Values{"fields": {"*"}} }

func init() {
	fs.Register(&fs.RegInfo{
		Name:        string(DriverHuaweiDrive),
		Description: "Huawei Drive",
		Overview:    &overview.BackendConfig{},
		NewFs: func(ctx context.Context, name, root string, _ configmap.Mapper) (fs.Fs, error) {
			open := globalStorageRouter.openersFor(name).huaweidrive
			if open == nil {
				return nil, errors.New("华为云空间连接未配置")
			}
			backend, err := open()
			if err != nil {
				return nil, err
			}
			return wrapBackendAsFs(ctx, DriverHuaweiDrive, name, root, backend, hash.NewHashSet(hash.SHA256))
		},
	})
}
