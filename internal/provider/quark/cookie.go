package quark

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// CookieStore manages a Quark/UC Cookie header string, safely merges Set-Cookie rotations
// (such as refreshed __puus tokens), and notifies a persistence callback on any change.
type CookieStore struct {
	mu        sync.RWMutex
	persistMu sync.Mutex
	order     []string
	values    map[string]string
	onUpdate  func(newCookie string)
}

// NewCookieStore parses an initial browser Cookie header string and binds an optional
// persistence callback invoked whenever Set-Cookie updates modify the stored cookies.
func NewCookieStore(rawCookie string, onUpdate func(newCookie string)) *CookieStore {
	order, values := parseCookieHeader(rawCookie)
	return &CookieStore{
		order:    order,
		values:   values,
		onUpdate: onUpdate,
	}
}

// Header serializes all active cookies into a standard HTTP Cookie header value.
func (cs *CookieStore) Header() string {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return formatCookieHeader(cs.order, cs.values)
}

// Get returns the value of a specific cookie key (for example "__puus").
func (cs *CookieStore) Get(name string) (string, bool) {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	v, ok := cs.values[name]
	return v, ok
}

// Set replaces or adds a single cookie pair and invokes OnCookieUpdate if changed.
func (cs *CookieStore) Set(name, value string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	cs.mu.Lock()
	old, exists := cs.values[name]
	if exists && old == value {
		cs.mu.Unlock()
		return false
	}
	if !exists {
		cs.order = append(cs.order, name)
	}
	cs.values[name] = value
	updated := formatCookieHeader(cs.order, cs.values)
	cs.mu.Unlock()

	cs.publish(updated)
	return true
}

// UpdateFromResponse inspects Set-Cookie headers from resp, merges any rotated cookies,
// and triggers the OnCookieUpdate callback outside the internal lock if anything changed.
func (cs *CookieStore) UpdateFromResponse(resp *http.Response) (changed bool, updated string) {
	if resp == nil {
		return false, ""
	}
	setCookies := resp.Cookies()
	if len(setCookies) == 0 {
		return false, ""
	}
	return cs.Merge(setCookies)
}

// Merge applies parsed Set-Cookie entries into the store and fires OnCookieUpdate if changed.
func (cs *CookieStore) Merge(setCookies []*http.Cookie) (changed bool, updated string) {
	if len(setCookies) == 0 {
		return false, ""
	}
	now := time.Now()

	cs.mu.Lock()
	for _, c := range setCookies {
		if c == nil {
			continue
		}
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}
		val := strings.TrimSpace(c.Value)

		expired := c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(now))
		if expired && (val == "" || strings.EqualFold(val, "deleted")) {
			if _, exists := cs.values[name]; exists {
				delete(cs.values, name)
				cs.order = removeString(cs.order, name)
				changed = true
			}
			continue
		}
		if val == "" || strings.EqualFold(val, "deleted") {
			continue
		}

		oldVal, exists := cs.values[name]
		if !exists {
			cs.order = append(cs.order, name)
			cs.values[name] = val
			changed = true
		} else if oldVal != val {
			cs.values[name] = val
			changed = true
		}
	}

	if changed {
		updated = formatCookieHeader(cs.order, cs.values)
	}
	cs.mu.Unlock()

	if changed {
		cs.publish(updated)
	}
	return changed, updated
}

func (cs *CookieStore) publish(updated string) {
	if cs.onUpdate == nil {
		return
	}
	cs.persistMu.Lock()
	defer cs.persistMu.Unlock()
	if cs.Header() == updated {
		cs.onUpdate(updated)
	}
}

// MergeCookieString is a pure helper that merges Set-Cookie entries into an existing raw Cookie string.
func MergeCookieString(existing string, setCookies []*http.Cookie) (merged string, changed bool) {
	store := NewCookieStore(existing, nil)
	changed, updated := store.Merge(setCookies)
	if !changed {
		return store.Header(), false
	}
	return updated, true
}

// ValidateCookieFormat checks that raw looks like a valid Quark/UC cookie string.
func ValidateCookieFormat(raw string) bool {
	order, values := parseCookieHeader(raw)
	if len(order) == 0 {
		return false
	}
	for _, k := range order {
		switch k {
		case "__puus", "__pus", "b-user-id", "__kp", "__kps", "__ktd", "__uid":
			if values[k] != "" {
				return true
			}
		}
	}
	return len(order) >= 2
}

func parseCookieHeader(raw string) ([]string, map[string]string) {
	values := make(map[string]string)
	order := make([]string, 0)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return order, values
	}
	// Accept optional leading "Cookie:" prefix copied from browser DevTools.
	if len(raw) > 7 && strings.EqualFold(raw[:7], "cookie:") {
		raw = strings.TrimSpace(raw[7:])
	}
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			continue
		}
		if _, exists := values[k]; !exists {
			order = append(order, k)
		}
		values[k] = v
	}
	return order, values
}

func formatCookieHeader(order []string, values map[string]string) string {
	if len(order) == 0 {
		return ""
	}
	var b strings.Builder
	first := true
	for _, k := range order {
		v, ok := values[k]
		if !ok {
			continue
		}
		if !first {
			b.WriteString("; ")
		}
		first = false
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(v)
	}
	return b.String()
}

func removeString(slice []string, target string) []string {
	for i, s := range slice {
		if s == target {
			return append(slice[:i], slice[i+1:]...)
		}
	}
	return slice
}
