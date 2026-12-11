package provider

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

const WopanMinAccessTokenLength = 16

// NormalizeWopanToken treats masked values as missing credentials.
func NormalizeWopanToken(value string) string {
	value = strings.TrimSpace(value)
	if strings.Trim(value, "*") == "" || value == "[REDACTED]" {
		return ""
	}
	return value
}

// WopanSession coordinates rotating credentials and file publication across
// backend instances opened for the same saved connection revision.
type WopanSession struct {
	MutationMu sync.RWMutex
	mu         sync.Mutex
	token      OAuthToken
	persist    func(map[string]string) error
	pending    map[string]string
}

func NewWopanSession(token OAuthToken, persist func(map[string]string) error) *WopanSession {
	token.AccessToken = NormalizeWopanToken(token.AccessToken)
	token.RefreshToken = NormalizeWopanToken(token.RefreshToken)
	return &WopanSession{token: token, persist: persist}
}

type wopanRemoteSession struct {
	revision int64
	session  *WopanSession
}

func (f *Factory) wopanSession(spec RemoteSpec) *WopanSession {
	f.wopanMu.Lock()
	defer f.wopanMu.Unlock()
	saved := f.wopanSessions[spec.ID]
	if saved.session != nil && saved.revision == spec.Revision {
		return saved.session
	}
	opts := wopanOptions(func(key string) string { return spec.Config[key] })
	session := NewWopanSession(opts.token(), NewCredentialUpdater(spec, f.onConfigPersist))
	if saved.session == nil || saved.revision < spec.Revision {
		if f.wopanSessions == nil {
			f.wopanSessions = make(map[string]wopanRemoteSession)
		}
		f.wopanSessions[spec.ID] = wopanRemoteSession{revision: spec.Revision, session: session}
	}
	return session
}

type wopanSkipRefreshKey struct{}

// WithoutWopanRefresh prevents a proxy diagnostic from consuming a refresh token.
func WithoutWopanRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, wopanSkipRefreshKey{}, true)
}

// AccessToken renews expired credentials or a token rejected by the service.
// Concurrent callers reuse the result of a rotation, including across tasks.
func (s *WopanSession) AccessToken(ctx context.Context, rejected string, refresh func(context.Context, string) (OAuthToken, error)) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	skipRefresh, _ := ctx.Value(wopanSkipRefreshKey{}).(bool)
	now := time.Now()
	valid := len(s.token.AccessToken) >= WopanMinAccessTokenLength && s.token.AccessToken != rejected &&
		(s.token.Expiry.IsZero() || now.Before(s.token.Expiry))
	if skipRefresh {
		if valid {
			return s.token.AccessToken, nil
		}
		return "", fmt.Errorf("%w: 沃盘需要先测试连接以更新令牌", ErrAuthExpired)
	}
	if len(s.pending) > 0 {
		if err := s.persistPending(); err != nil {
			return "", err
		}
	}
	if valid && (s.token.RefreshToken == "" || s.token.Expiry.IsZero() || now.Add(time.Minute).Before(s.token.Expiry)) {
		return s.token.AccessToken, nil
	}
	if s.token.RefreshToken == "" {
		return "", fmt.Errorf("%w: 沃盘需要有效的 Refresh Token", ErrAuthExpired)
	}
	token, err := refresh(ctx, s.token.RefreshToken)
	if err != nil {
		return "", err
	}
	if len(token.AccessToken) < WopanMinAccessTokenLength {
		return "", fmt.Errorf("%w: 沃盘返回了无效的 Access Token", ErrAuthExpired)
	}
	if token.RefreshToken == "" {
		token.RefreshToken = s.token.RefreshToken
	}
	s.token = token
	if s.persist != nil {
		s.pending = map[string]string{
			"access_token":     token.AccessToken,
			"refresh_token":    token.RefreshToken,
			"token_expires_at": token.Expiry.UTC().Format(time.RFC3339),
		}
		if err := s.persistPending(); err != nil {
			return "", err
		}
	}
	return s.token.AccessToken, nil
}

func (s *WopanSession) persistPending() error {
	if err := s.persist(s.pending); err != nil {
		return fmt.Errorf("保存沃盘续期凭据: %w", err)
	}
	s.pending = nil
	return nil
}
