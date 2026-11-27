package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// WSEvent is the JSON envelope broadcast to connected admin browser tabs.
type WSEvent struct {
	Type      string `json:"type"`
	Timestamp int64  `json:"timestamp"`
	Payload   any    `json:"payload"`
}

type wsClient struct {
	send chan []byte
}

// WSHub manages active admin WebSocket sessions and periodic heartbeats.
type WSHub struct {
	mu      sync.RWMutex
	clients map[*wsClient]struct{}
	done    chan struct{}
}

// NewWSHub creates and starts a WebSocket hub with 15s live heartbeat ticks.
func NewWSHub() *WSHub {
	h := &WSHub{
		clients: make(map[*wsClient]struct{}),
		done:    make(chan struct{}),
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
}

// ClientCount returns the number of active WebSocket connections.
func (h *WSHub) ClientCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// Broadcast serializes an event and delivers it non-blockingly to all clients.
func (h *WSHub) Broadcast(eventType string, payload any) {
	raw, err := json.Marshal(WSEvent{
		Type:      eventType,
		Timestamp: time.Now().UnixMilli(),
		Payload:   payload,
	})
	if err != nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		select {
		case c.send <- raw:
		default:
			// Slow consumer: drop transient progress frame rather than stalling sync.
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
			h.Broadcast("system.heartbeat", map[string]any{
				"clients": h.ClientCount(),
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
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Protected by Unix socket + fnOS gateway AdminOnlyMiddleware
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()

	client := &wsClient{send: make(chan []byte, 32)}
	h.mu.Lock()
	select {
	case <-h.done:
		h.mu.Unlock()
		return
	default:
	}

	// Send immediate hello frame so Phase 0 diagnostics confirm WS connectivity immediately.
	hello, _ := json.Marshal(WSEvent{
		Type:      "system.hello",
		Timestamp: time.Now().UnixMilli(),
		Payload: map[string]any{
			"clients": len(h.clients) + 1,
			"message": "connected to fn-cloudsync ws",
		},
	})
	client.send <- hello
	h.clients[client] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.clients, client)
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

	for {
		select {
		case <-ctx.Done():
			_ = conn.Close(websocket.StatusNormalClosure, "bye")
			return
		case <-h.done:
			_ = conn.Close(websocket.StatusGoingAway, "server shutting down")
			return
		case msg := <-client.send:
			wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
			err := conn.Write(wctx, websocket.MessageText, msg)
			wcancel()
			if err != nil {
				return
			}
		}
	}
}
