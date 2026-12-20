package provider

import (
	"context"
	"errors"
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
	MutationMu     sync.RWMutex
	mu             sync.Mutex
	persistMu      sync.Mutex
	token          OAuthToken
	persist        func(map[string]string) error
	pending        map[string]string
	refreshing     bool
	refreshDone    chan struct{}
	lastRefreshErr error
	refreshSeq     uint64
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
	rid := strings.TrimSpace(spec.ID)
	opts := wopanOptions(func(key string) string { return spec.Config[key] })
	if spec.SkipCredentialRefresh || rid == "" {
		return NewWopanSession(opts.token(), nil)
	}
	f.wopanMu.Lock()
	defer f.wopanMu.Unlock()
	saved := f.wopanSessions[rid]
	if saved.session != nil && saved.revision == spec.Revision {
		return saved.session
	}
	var persist func(map[string]string) error
	if f.onConfigPersist != nil {
		persist = NewCredentialUpdater(spec, f.onConfigPersist)
	}
	session := NewWopanSession(opts.token(), persist)
	if saved.session == nil || saved.revision < spec.Revision {
		if f.wopanSessions == nil {
			f.wopanSessions = make(map[string]wopanRemoteSession)
		}
		f.wopanSessions[rid] = wopanRemoteSession{revision: spec.Revision, session: session}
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
	waitedSeq := uint64(0)
	waited := false
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		skipRefresh, _ := ctx.Value(wopanSkipRefreshKey{}).(bool)
		now := time.Now()
		s.mu.Lock()
		cur := s.token
		hasPending := len(s.pending) > 0 && s.persist != nil
		valid := len(cur.AccessToken) >= WopanMinAccessTokenLength && cur.AccessToken != rejected &&
			(cur.Expiry.IsZero() || now.Before(cur.Expiry))
		if skipRefresh {
			s.mu.Unlock()
			if valid {
				return cur.AccessToken, nil
			}
			return "", fmt.Errorf("%w: 沃盘需要先测试连接以更新令牌", ErrAuthExpired)
		}
		canReuse := valid && (cur.RefreshToken == "" || cur.Expiry.IsZero() || now.Add(time.Minute).Before(cur.Expiry))
		if canReuse {
			s.mu.Unlock()
			if hasPending {
				if err := s.persistPending(); err != nil {
					return "", err
				}
			}
			return cur.AccessToken, nil
		}
		if s.refreshing {
			done := s.refreshDone
			seq := s.refreshSeq
			s.mu.Unlock()
			select {
			case <-done:
				waited = true
				waitedSeq = seq
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		if waited && waitedSeq == s.refreshSeq && s.lastRefreshErr != nil {
			lastErr := s.lastRefreshErr
			s.mu.Unlock()
			return "", lastErr
		}
		refreshToken := cur.RefreshToken
		if refreshToken == "" {
			s.mu.Unlock()
			return "", fmt.Errorf("%w: 沃盘需要有效的 Refresh Token", ErrAuthExpired)
		}
		s.refreshing = true
		s.refreshSeq++
		s.lastRefreshErr = nil
		done := make(chan struct{})
		s.refreshDone = done
		s.mu.Unlock()

		if hasPending {
			if err := s.persistPending(); err != nil {
				s.mu.Lock()
				s.lastRefreshErr = err
				s.refreshing = false
				close(done)
				s.mu.Unlock()
				return "", err
			}
		}

		var (
			token      OAuthToken
			refreshErr error
			panicked   = true
		)
		func() {
			defer func() {
				if panicked {
					s.mu.Lock()
					s.lastRefreshErr = nil
					s.refreshing = false
					close(done)
					s.mu.Unlock()
				}
			}()
			token, refreshErr = refresh(ctx, refreshToken)
			panicked = false
		}()

		var persistErr error
		if refreshErr == nil {
			if len(token.AccessToken) < WopanMinAccessTokenLength {
				refreshErr = fmt.Errorf("%w: 沃盘返回了无效的 Access Token", ErrAuthExpired)
			} else {
				if token.RefreshToken == "" {
					token.RefreshToken = refreshToken
				}
				changes := map[string]string{
					"access_token":     token.AccessToken,
					"refresh_token":    token.RefreshToken,
					"token_expires_at": "",
				}
				if !token.Expiry.IsZero() {
					changes["token_expires_at"] = token.Expiry.UTC().Format(time.RFC3339)
				}
				s.mu.Lock()
				s.token = token
				if s.persist != nil {
					s.pending = changes
				}
				hasPersist := s.persist != nil
				s.mu.Unlock()
				if hasPersist {
					persistErr = s.persistPending()
				}
			}
		}

		s.mu.Lock()
		switch {
		case refreshErr != nil && (errors.Is(refreshErr, context.Canceled) || errors.Is(refreshErr, context.DeadlineExceeded)):
			s.lastRefreshErr = nil
		case refreshErr != nil:
			s.lastRefreshErr = refreshErr
		default:
			s.lastRefreshErr = persistErr
		}
		s.refreshing = false
		close(done)
		s.mu.Unlock()

		if refreshErr != nil {
			return "", refreshErr
		}
		if persistErr != nil {
			return "", persistErr
		}
		return token.AccessToken, nil
	}
}

func (s *WopanSession) persistPending() error {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	s.mu.Lock()
	if len(s.pending) == 0 || s.persist == nil {
		s.mu.Unlock()
		return nil
	}
	snapshot := cloneStringMap(s.pending)
	ref := s.pending
	persist := s.persist
	s.mu.Unlock()

	if err := persist(snapshot); err != nil {
		return fmt.Errorf("保存沃盘续期凭据: %w", err)
	}
	s.mu.Lock()
	if len(s.pending) == len(ref) && mapsEqual(s.pending, snapshot) {
		s.pending = nil
	}
	s.mu.Unlock()
	return nil
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}
