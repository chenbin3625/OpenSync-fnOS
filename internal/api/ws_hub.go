package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	wsTicketTTL  = 60 * time.Second
	wsMaxTickets = 256
)

// WSEvent is the JSON envelope broadcast to connected admin browser tabs.
type WSEvent struct {
	Type      string `json:"type"`
	Timestamp int64  `json:"timestamp"`
	Payload   any    `json:"payload"`
}

type wsClient struct {
	send     chan []byte
	snapshot chan []byte
}

// WSHub manages active admin WebSocket sessions and periodic heartbeats.
type WSHub struct {
	mu          sync.RWMutex
	clients     map[*wsClient]struct{}
	clientCount atomic.Int64
	done        chan struct{}
	devMode     bool

	ticketMu sync.Mutex
	tickets  map[string]time.Time
	now      func() time.Time
}

// NewWSHub creates and starts a WebSocket hub with 15s live heartbeat ticks.
func NewWSHub() *WSHub {
	h := &WSHub{
		clients: make(map[*wsClient]struct{}),
		done:    make(chan struct{}),
		tickets: make(map[string]time.Time),
		now:     time.Now,
	}
	go h.heartbeatLoop()
	return h
}

// Close shuts down the hub and drops all connected clients.
func (h *WSHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-h.done:
		return
	default:
		close(h.done)
	}
	clear(h.clients)
	h.clientCount.Store(0)
	h.ticketMu.Lock()
	clear(h.tickets)
	h.ticketMu.Unlock()
}

func (h *WSHub) nowTime() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// IssueTicket mints a short-lived single-use ticket for same-origin WebSocket upgrades.
func (h *WSHub) IssueTicket() (string, error) {
	select {
	case <-h.done:
		return "", errors.New("WebSocket hub is closed")
	default:
	}
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(buf[:])

	h.ticketMu.Lock()
	defer h.ticketMu.Unlock()
	if h.tickets == nil {
		h.tickets = make(map[string]time.Time)
	}
	now := h.nowTime()
	for k, exp := range h.tickets {
		if !exp.After(now) {
			delete(h.tickets, k)
		}
	}
	if len(h.tickets) >= wsMaxTickets {
		var oldestKey string
		var oldestExp time.Time
		for k, exp := range h.tickets {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
			}
		}
		if oldestKey != "" {
			delete(h.tickets, oldestKey)
		}
	}
	h.tickets[token] = now.Add(wsTicketTTL)
	return token, nil
}

func (h *WSHub) consumeTicket(token string) bool {
	h.ticketMu.Lock()
	defer h.ticketMu.Unlock()
	exp, ok := h.tickets[token]
	if !ok {
		return false
	}
	delete(h.tickets, token)
	return exp.After(h.nowTime())
}

func (h *WSHub) authorizeRequest(r *http.Request) error {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return errors.New("cross-site WebSocket request rejected")
	}
	if ticket := strings.TrimSpace(r.URL.Query().Get("ticket")); ticket != "" {
		if h.consumeTicket(ticket) {
			return nil
		}
		return errors.New("invalid or expired WebSocket ticket")
	}
	return h.checkOrigin(r)
}

func (h *WSHub) checkOrigin(r *http.Request) error {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return nil
	}
	u, err := url.Parse(origin)
	if err != nil {
		return fmt.Errorf("failed to parse Origin header %q: %w", origin, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("request Origin %q is not a valid HTTP(S) origin", origin)
	}
	originHost, originPort, ok := splitHostAuthority(u.Host)
	if !ok || originHost == "" {
		return fmt.Errorf("request Origin %q is not a valid origin host", origin)
	}
	originEffectivePort := originPort
	if originEffectivePort == "" {
		if scheme == "https" {
			originEffectivePort = "443"
		} else {
			originEffectivePort = "80"
		}
	}
	if h.devMode && isLoopbackHost(originHost) {
		return nil
	}

	candidates := make([]string, 0, 4)
	if host := strings.TrimSpace(r.Host); host != "" {
		candidates = append(candidates, host)
	}
	for _, raw := range r.Header.Values("X-Forwarded-Host") {
		for _, part := range strings.Split(raw, ",") {
			if p := strings.TrimSpace(part); p != "" {
				candidates = append(candidates, p)
			}
		}
	}
	candidates = append(candidates, extractForwardedHosts(r.Header.Values("Forwarded"))...)
	forwardedPort := firstForwardedPort(r)

	for _, cand := range candidates {
		candHost, candPort, ok := splitHostAuthority(cand)
		if !ok || !sameHostName(originHost, candHost) {
			continue
		}
		if candPort != "" {
			if candPort == originEffectivePort {
				return nil
			}
			continue
		}
		if forwardedPort != "" {
			if forwardedPort == originEffectivePort {
				return nil
			}
			continue
		}
		return nil
	}
	return fmt.Errorf("request Origin %q is not authorized for Host %q", u.Host, r.Host)
}

func splitHostAuthority(authority string) (host, port string, ok bool) {
	authority = strings.TrimSpace(authority)
	if authority == "" {
		return "", "", false
	}
	if strings.HasPrefix(authority, "[") {
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return "", "", false
		}
		ipStr := authority[1:end]
		if ipStr == "" || net.ParseIP(ipStr) == nil {
			return "", "", false
		}
		rest := authority[end+1:]
		if rest == "" {
			return ipStr, "", true
		}
		if !strings.HasPrefix(rest, ":") {
			return "", "", false
		}
		p := rest[1:]
		if !isValidPort(p) {
			return "", "", false
		}
		return ipStr, p, true
	}
	if strings.Count(authority, ":") == 1 {
		h, p, err := net.SplitHostPort(authority)
		if err != nil || h == "" || !isValidPort(p) {
			return "", "", false
		}
		return h, p, true
	}
	if strings.Count(authority, ":") > 1 {
		if net.ParseIP(authority) == nil {
			return "", "", false
		}
		return authority, "", true
	}
	return authority, "", true
}

func isValidPort(p string) bool {
	if p == "" {
		return false
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

func sameHostName(a, b string) bool {
	ipA := net.ParseIP(a)
	ipB := net.ParseIP(b)
	if ipA != nil && ipB != nil {
		return ipA.Equal(ipB)
	}
	return strings.EqualFold(a, b)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func extractForwardedHosts(values []string) []string {
	var hosts []string
	for _, header := range values {
		for _, elem := range strings.Split(header, ",") {
			for _, param := range strings.Split(elem, ";") {
				key, val, ok := strings.Cut(param, "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(key), "host") {
					continue
				}
				val = strings.TrimSpace(val)
				if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
					val = val[1 : len(val)-1]
				}
				if val != "" {
					hosts = append(hosts, val)
				}
			}
		}
	}
	return hosts
}

func firstForwardedPort(r *http.Request) string {
	for _, raw := range r.Header.Values("X-Forwarded-Port") {
		for _, part := range strings.Split(raw, ",") {
			p := strings.TrimSpace(part)
			if isValidPort(p) {
				return p
			}
		}
	}
	return ""
}

// ClientCount returns the number of active WebSocket connections.
func (h *WSHub) ClientCount() int {
	return int(h.clientCount.Load())
}

// Broadcast serializes an event and delivers it non-blockingly to all clients.
// Transient transfer.snapshot frames are coalesced in a dedicated 1-slot buffer
// per client so critical events are never dropped.
func (h *WSHub) Broadcast(eventType string, payload any) {
	if h.clientCount.Load() == 0 {
		return
	}
	raw, err := json.Marshal(WSEvent{
		Type:      eventType,
		Timestamp: time.Now().UnixMilli(),
		Payload:   payload,
	})
	if err != nil {
		return
	}
	isSnapshot := eventType == "transfer.snapshot"
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		if isSnapshot {
			select {
			case <-c.snapshot:
			default:
			}
			select {
			case c.snapshot <- raw:
			default:
			}
			continue
		}
		select {
		case c.send <- raw:
		default:
			// Slow consumer: avoid stalling sync when critical queue is completely full.
		}
	}
}

func (h *WSHub) heartbeatLoop() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-h.done:
			return
		case <-ticker.C:
			count := h.clientCount.Load()
			if count == 0 {
				continue
			}
			h.Broadcast("system.heartbeat", map[string]any{
				"clients": int(count),
				"status":  "ok",
			})
		}
	}
}

// ServeHTTP upgrades an HTTP request to WebSocket and streams events until disconnect.
func (h *WSHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case <-h.done:
		http.Error(w, "WebSocket hub is closed", http.StatusServiceUnavailable)
		return
	default:
	}
	if err := h.authorizeRequest(r); err != nil {
		slog.Warn("rejected WebSocket handshake",
			"reason", err.Error(),
			"host", r.Host,
			"origin", r.Header.Get("Origin"),
			"x_forwarded_host", r.Header.Get("X-Forwarded-Host"),
			"x_forwarded_port", r.Header.Get("X-Forwarded-Port"),
			"sec_fetch_site", r.Header.Get("Sec-Fetch-Site"),
			"has_ticket", strings.TrimSpace(r.URL.Query().Get("ticket")) != "",
		)
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	// Ticket or proxy-aware origin check already passed in authorizeRequest.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		slog.Warn("failed to upgrade WebSocket connection",
			"err", err,
			"host", r.Host,
			"origin", r.Header.Get("Origin"),
		)
		return
	}
	defer conn.CloseNow()

	// Marshal hello outside h.mu.Lock() to avoid blocking broadcasts during JSON encoding.
	hello, _ := json.Marshal(WSEvent{
		Type:      "system.hello",
		Timestamp: time.Now().UnixMilli(),
		Payload: map[string]any{
			"clients": int(h.clientCount.Load()) + 1,
			"message": "connected to opensync ws",
		},
	})

	client := &wsClient{
		send:     make(chan []byte, 32),
		snapshot: make(chan []byte, 1),
	}
	client.send <- hello

	h.mu.Lock()
	select {
	case <-h.done:
		h.mu.Unlock()
		return
	default:
	}
	h.clients[client] = struct{}{}
	h.clientCount.Store(int64(len(h.clients)))
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.clients, client)
		h.clientCount.Store(int64(len(h.clients)))
		h.mu.Unlock()
	}()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Reader goroutine handles client ping/echo frames and detects disconnects.
	go func() {
		defer cancel()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var incoming map[string]any
			if json.Unmarshal(data, &incoming) == nil && incoming["type"] == "ping" {
				pong, _ := json.Marshal(WSEvent{
					Type:      "pong",
					Timestamp: time.Now().UnixMilli(),
					Payload: map[string]any{
						"echo": incoming["echo"],
					},
				})
				select {
				case client.send <- pong:
				default:
				}
			}
		}
	}()

	writeMsg := func(msg []byte) error {
		wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
		err := conn.Write(wctx, websocket.MessageText, msg)
		wcancel()
		return err
	}

	for {
		// Prioritize critical events over coalesced transfer snapshots.
		select {
		case msg := <-client.send:
			if err := writeMsg(msg); err != nil {
				return
			}
			continue
		default:
		}
		select {
		case <-ctx.Done():
			_ = conn.Close(websocket.StatusNormalClosure, "bye")
			return
		case <-h.done:
			_ = conn.Close(websocket.StatusGoingAway, "server shutting down")
			return
		case msg := <-client.send:
			if err := writeMsg(msg); err != nil {
				return
			}
		case msg := <-client.snapshot:
			if err := writeMsg(msg); err != nil {
				return
			}
		}
	}
}
