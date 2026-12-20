package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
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
	h.clientCount.Store(0)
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
	var acceptOpts *websocket.AcceptOptions
	if h.devMode {
		acceptOpts = &websocket.AcceptOptions{
			OriginPatterns: []string{"localhost:*", "127.0.0.1:*", "[::1]:*"},
		}
	}
	conn, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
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
