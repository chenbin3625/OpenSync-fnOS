package provider

import (
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// NormalizeWPSCookie accepts a Cookie header, a copied cURL header line, or a bare wps_sid.
func NormalizeWPSCookie(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 2 && (raw[0] == '\'' || raw[0] == '"') && raw[0] == raw[len(raw)-1] {
		raw = strings.TrimSpace(raw[1 : len(raw)-1])
	}
	if index := strings.Index(strings.ToLower(raw), "cookie:"); index >= 0 &&
		(index == 0 || raw[index-1] == '\'' || raw[index-1] == '"') {
		end := "\r\n"
		if index > 0 {
			end += string(raw[index-1])
		}
		raw = strings.TrimSpace(raw[index+len("cookie:"):])
		if cut := strings.IndexAny(raw, end); cut >= 0 {
			raw = raw[:cut]
		}
	}
	if raw == "" {
		return ""
	}
	if !strings.ContainsAny(raw, "=;\r\n \t") {
		raw = "wps_sid=" + raw
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ';' || r == '\r' || r == '\n' })
	trimmed := parts[:0]
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			trimmed = append(trimmed, part)
		}
	}
	value := strings.Join(trimmed, "; ")
	cookies, err := http.ParseCookie(value)
	if err != nil {
		return ""
	}
	for _, cookie := range cookies {
		if cookie.Name == "wps_sid" {
			if validWPSSessionID(cookie.Value) {
				return value
			}
			break
		}
	}
	return ""
}

func validWPSSessionID(value string) bool {
	value = strings.TrimSpace(value)
	return strings.Trim(value, "*") != "" && !strings.EqualFold(value, "[REDACTED]")
}

// WPSSession shares Cookie rotations across clients opened for one connection revision.
type WPSSession struct {
	mu         sync.Mutex
	persistMu  sync.Mutex
	cookie     string
	generation uint64
	persist    func(string) error
	pending    bool
}

// NewWPSSession starts a session with a normalized Cookie header.
func NewWPSSession(cookie string, persist func(string) error) *WPSSession {
	return &WPSSession{cookie: cookie, persist: persist}
}

func (s *WPSSession) persistLatest(expectedGen uint64, cookie string) bool {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	if s.persist == nil {
		return false
	}
	s.mu.Lock()
	if s.generation != expectedGen || !s.pending {
		s.mu.Unlock()
		return s.pending
	}
	persist := s.persist
	s.mu.Unlock()
	err := persist(cookie)
	s.mu.Lock()
	if s.generation == expectedGen {
		s.pending = err != nil
	}
	pending := s.pending
	s.mu.Unlock()
	return pending
}

// RequestCookie retries any pending write and returns the credentials used by the next request.
func (s *WPSSession) RequestCookie() (string, uint64) {
	s.mu.Lock()
	cookie, gen, pending := s.cookie, s.generation, s.pending
	s.mu.Unlock()
	if pending {
		_ = s.persistLatest(gen, cookie)
		s.mu.Lock()
		cookie, gen = s.cookie, s.generation
		s.mu.Unlock()
	}
	return cookie, gen
}

// ReplaceCookie replaces credentials supplied by the caller without persisting them.
func (s *WPSSession) ReplaceCookie(cookie string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cookie == s.cookie {
		return false
	}
	s.cookie = cookie
	s.generation++
	s.pending = false
	return true
}

// Rotate applies session cookies from a successful response to the credentials that sent it.
func (s *WPSSession) Rotate(generation uint64, cookies []*http.Cookie) {
	if len(cookies) == 0 {
		return
	}
	s.mu.Lock()
	if generation != s.generation {
		s.mu.Unlock()
		return
	}
	var parts []string
	if s.cookie != "" {
		parts = strings.Split(s.cookie, "; ")
	}
	now := time.Now()
	for _, cookie := range cookies {
		if cookie.Name != "wps_sid" && cookie.Name != "csrf" {
			continue
		}
		expired := cookie.MaxAge < 0 || (cookie.MaxAge == 0 && !cookie.Expires.IsZero() && !cookie.Expires.After(now))
		if expired ||
			(cookie.Name == "wps_sid" && !validWPSSessionID(cookie.Value)) {
			continue
		}
		pair := (&http.Cookie{Name: cookie.Name, Value: cookie.Value, Quoted: cookie.Quoted}).String()
		prefix := cookie.Name + "="
		found := false
		for i := range parts {
			if strings.HasPrefix(parts[i], prefix) {
				parts[i] = pair
				found = true
			}
		}
		if !found {
			parts = append(parts, pair)
		}
	}
	next := strings.Join(parts, "; ")
	if next == s.cookie {
		s.mu.Unlock()
		return
	}
	s.cookie = next
	s.generation++
	nextGen := s.generation
	hasPersist := s.persist != nil
	if hasPersist {
		s.pending = true
	}
	s.mu.Unlock()
	if hasPersist {
		// An unsuccessful write can be retried independently of the completed API operation.
		if s.persistLatest(nextGen, next) {
			slog.Warn("WPS Cookie 回写失败，将在下次 API 请求前重试")
		}
	}
}

type wpsRemoteSession struct {
	revision int64
	session  *WPSSession
}

func (f *Factory) wpsSession(spec RemoteSpec) *WPSSession {
	if spec.SkipCredentialRefresh {
		return nil
	}
	cookie := NormalizeWPSCookie(spec.Config["cookie"])
	if cookie == "" {
		return nil
	}
	rid := strings.TrimSpace(spec.ID)
	if rid == "" {
		return NewWPSSession(cookie, nil)
	}
	f.wpsMu.Lock()
	defer f.wpsMu.Unlock()
	saved := f.wpsSessions[rid]
	if saved.session != nil && saved.revision == spec.Revision {
		return saved.session
	}
	var persist func(string) error
	if f.onConfigPersist != nil {
		update := NewCredentialUpdater(spec, f.onConfigPersist)
		persist = func(cookie string) error {
			return update(map[string]string{"cookie": cookie})
		}
	}
	session := NewWPSSession(cookie, persist)
	if saved.session == nil || saved.revision < spec.Revision {
		if f.wpsSessions == nil {
			f.wpsSessions = make(map[string]wpsRemoteSession)
		}
		f.wpsSessions[rid] = wpsRemoteSession{revision: spec.Revision, session: session}
	}
	return session
}
