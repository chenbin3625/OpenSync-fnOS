package provider

import (
	"context"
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
	mu      sync.Mutex
	token   OAuthToken
	persist func(OAuthToken) error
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

// Refresh rotates the token at most once for concurrent callers. If another
// client already replaced rejected, the newer token is returned without an
// upstream request. refreshed reports whether this call performed the rotation.
func (s *BaiduPanSession) Refresh(
	ctx context.Context,
	rejected string,
	refresh func(context.Context, string) (OAuthToken, error),
) (token OAuthToken, refreshed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return OAuthToken{}, false, err
	}
	if rejected != "" {
		if s.token.AccessToken != "" && s.token.AccessToken != rejected {
			return s.token, false, nil
		}
	} else if s.token.AccessToken != "" &&
		(s.token.Expiry.IsZero() || time.Until(s.token.Expiry) > BaiduPanTokenRefreshLeeway) {
		return s.token, false, nil
	}

	if s.token.RefreshToken == "" {
		return OAuthToken{}, false, fmt.Errorf("%w: refresh token is empty", ErrAuthExpired)
	}

	next, err := refresh(ctx, s.token.RefreshToken)
	if err != nil {
		return OAuthToken{}, false, err
	}
	next.AccessToken = strings.TrimSpace(next.AccessToken)
	next.RefreshToken = strings.TrimSpace(next.RefreshToken)
	if next.AccessToken == "" {
		return OAuthToken{}, false, fmt.Errorf("%w: refresh returned an empty access token", ErrAuthExpired)
	}
	if next.RefreshToken == "" {
		next.RefreshToken = s.token.RefreshToken
	}
	if !next.Expiry.IsZero() {
		next.Expiry = next.Expiry.UTC()
	}
	s.token = next

	if s.persist != nil {
		if err := s.persist(next); err != nil {
			return next, true, fmt.Errorf("保存百度网盘续期凭据: %w", err)
		}
	}
	return next, true, nil
}

type baidupanRemoteSession struct {
	revision int64
	session  *BaiduPanSession
}

func (f *Factory) baidupanSession(spec RemoteSpec) *BaiduPanSession {
	f.baidupanMu.Lock()
	defer f.baidupanMu.Unlock()

	saved := f.baidupanSessions[spec.ID]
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
		f.baidupanSessions[spec.ID] = baidupanRemoteSession{revision: spec.Revision, session: session}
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
