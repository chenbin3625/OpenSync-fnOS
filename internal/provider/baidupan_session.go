package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// BaiduPanTokenRefreshLeeway is how long before expiry a Baidu access token is
// proactively renewed. It is shared with the Baidu Netdisk client.
const BaiduPanTokenRefreshLeeway = 5 * time.Minute

// BaiduPanSession coordinates OAuth token rotation across backend instances
// opened for the same saved connection. Baidu refresh tokens are one-time-use,
// so concurrent clients must not refresh the same token independently.
type BaiduPanSession struct {
	mu             sync.Mutex
	persistMu      sync.Mutex
	token          OAuthToken
	persist        func(OAuthToken) error
	pendingPersist bool
	refreshing     bool
	refreshDone    chan struct{}
	lastRefreshErr error
	refreshSeq     uint64
}

func NewBaiduPanSession(token OAuthToken, persist func(OAuthToken) error) *BaiduPanSession {
	token.AccessToken = strings.TrimSpace(token.AccessToken)
	token.RefreshToken = strings.TrimSpace(token.RefreshToken)
	return &BaiduPanSession{token: token, persist: persist}
}

// Tokens returns the latest access/refresh tokens held by this session.
func (s *BaiduPanSession) Tokens() OAuthToken {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

func (s *BaiduPanSession) retryPendingPersist() error {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	s.mu.Lock()
	if !s.pendingPersist || s.persist == nil {
		s.mu.Unlock()
		return nil
	}
	tok := s.token
	persist := s.persist
	s.mu.Unlock()

	if err := persist(tok); err != nil {
		return fmt.Errorf("保存百度网盘续期凭据: %w", err)
	}
	s.mu.Lock()
	if s.token == tok {
		s.pendingPersist = false
	}
	s.mu.Unlock()
	return nil
}

// Refresh rotates the token at most once for concurrent callers. If another
// client already replaced rejected, the newer token is returned without an
// upstream request. refreshed reports whether this call performed the rotation.
func (s *BaiduPanSession) Refresh(
	ctx context.Context,
	rejected string,
	refresh func(context.Context, string) (OAuthToken, error),
) (token OAuthToken, refreshed bool, err error) {
	waitedSeq := uint64(0)
	waited := false
	for {
		if err := ctx.Err(); err != nil {
			return OAuthToken{}, false, err
		}
		s.mu.Lock()
		pending := s.pendingPersist && s.persist != nil
		cur := s.token
		valid := false
		if rejected != "" {
			valid = cur.AccessToken != "" && cur.AccessToken != rejected
		} else {
			valid = cur.AccessToken != "" &&
				(cur.Expiry.IsZero() || time.Until(cur.Expiry) > BaiduPanTokenRefreshLeeway)
		}
		if valid {
			s.mu.Unlock()
			if pending {
				if perr := s.retryPendingPersist(); perr != nil {
					return cur, false, perr
				}
			}
			return cur, false, nil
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
				return OAuthToken{}, false, ctx.Err()
			}
		}
		if waited && waitedSeq == s.refreshSeq && s.lastRefreshErr != nil {
			lastErr := s.lastRefreshErr
			s.mu.Unlock()
			return OAuthToken{}, false, lastErr
		}
		refreshToken := cur.RefreshToken
		if refreshToken == "" {
			s.mu.Unlock()
			return OAuthToken{}, false, fmt.Errorf("%w: refresh token is empty", ErrAuthExpired)
		}
		s.refreshing = true
		s.refreshSeq++
		s.lastRefreshErr = nil
		done := make(chan struct{})
		s.refreshDone = done
		s.mu.Unlock()

		var (
			next       OAuthToken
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
			next, refreshErr = refresh(ctx, refreshToken)
			panicked = false
		}()

		var persistErr error
		if refreshErr == nil {
			next.AccessToken = strings.TrimSpace(next.AccessToken)
			next.RefreshToken = strings.TrimSpace(next.RefreshToken)
			if next.AccessToken == "" {
				refreshErr = fmt.Errorf("%w: refresh returned an empty access token", ErrAuthExpired)
			} else {
				if next.RefreshToken == "" {
					next.RefreshToken = refreshToken
				}
				if !next.Expiry.IsZero() {
					next.Expiry = next.Expiry.UTC()
				}
				s.persistMu.Lock()
				s.mu.Lock()
				s.token = next
				persist := s.persist
				if persist != nil {
					s.pendingPersist = true
				}
				s.mu.Unlock()
				if persist != nil {
					if err := persist(next); err != nil {
						persistErr = fmt.Errorf("保存百度网盘续期凭据: %w", err)
					} else {
						s.mu.Lock()
						if s.token == next {
							s.pendingPersist = false
						}
						s.mu.Unlock()
					}
				}
				s.persistMu.Unlock()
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
			return OAuthToken{}, false, refreshErr
		}
		if persistErr != nil {
			return next, true, persistErr
		}
		return next, true, nil
	}
}

type baidupanRemoteSession struct {
	revision int64
	session  *BaiduPanSession
}

func (f *Factory) baidupanSession(spec RemoteSpec) *BaiduPanSession {
	rid := strings.TrimSpace(spec.ID)
	if spec.SkipCredentialRefresh || rid == "" {
		return NewBaiduPanSession(OAuthToken{
			AccessToken:  strings.TrimSpace(spec.Config["access_token"]),
			RefreshToken: strings.TrimSpace(spec.Config["refresh_token"]),
			Expiry:       parseRFC3339Time(spec.Config["token_expires_at"]),
		}, nil)
	}

	f.baidupanMu.Lock()
	defer f.baidupanMu.Unlock()

	saved := f.baidupanSessions[rid]
	if saved.session != nil && saved.revision == spec.Revision {
		return saved.session
	}

	var persist func(OAuthToken) error
	if f.onConfigPersist != nil {
		update := NewCredentialUpdater(spec, f.onConfigPersist)
		persist = func(token OAuthToken) error {
			values := map[string]string{
				"access_token":     token.AccessToken,
				"refresh_token":    token.RefreshToken,
				"token_expires_at": "",
			}
			if !token.Expiry.IsZero() {
				values["token_expires_at"] = token.Expiry.UTC().Format(time.RFC3339)
			}
			return update(values)
		}
	}

	session := NewBaiduPanSession(OAuthToken{
		AccessToken:  strings.TrimSpace(spec.Config["access_token"]),
		RefreshToken: strings.TrimSpace(spec.Config["refresh_token"]),
		Expiry:       parseRFC3339Time(spec.Config["token_expires_at"]),
	}, persist)

	if saved.session == nil || saved.revision < spec.Revision {
		if f.baidupanSessions == nil {
			f.baidupanSessions = make(map[string]baidupanRemoteSession)
		}
		f.baidupanSessions[rid] = baidupanRemoteSession{revision: spec.Revision, session: session}
	}
	return session
}

// BaiduPanSessionFor returns the shared token session for spec. Callers that
// open a saved connection outside Factory.Open (for example connection tests)
// should use this to avoid consuming the same refresh token concurrently.
func (f *Factory) BaiduPanSessionFor(spec RemoteSpec) *BaiduPanSession {
	return f.baidupanSession(spec)
}

// HasCredentialPersistence reports whether refreshes handled by this factory
// are written back to storage.
func (f *Factory) HasCredentialPersistence() bool {
	return f != nil && f.onConfigPersist != nil
}
