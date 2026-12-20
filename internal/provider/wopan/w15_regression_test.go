package wopan

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestPutAcquiresMutationRLockForInitialFindChild(t *testing.T) {
	m := newWopanMock(t)
	c, err := NewClient(m.options())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Ensure root parent exists so Mkdir doesn't stall before the initial findChild.
	c.session.MutationMu.Lock()
	var (
		listStarted atomic.Bool
		putDone     = make(chan error, 1)
	)
	m.mu.Lock()
	origCalls := m.listCalls
	m.mu.Unlock()

	go func() {
		// Put calls Mkdir("") (which takes Lock) then RLock around initial findChild.
		_, putErr := c.Put(context.Background(), "locked.txt", strings.NewReader("hi"), 2, time.Time{})
		putDone <- putErr
	}()
	time.Sleep(40 * time.Millisecond)
	m.mu.Lock()
	callsWhileLocked := m.listCalls
	m.mu.Unlock()
	if callsWhileLocked != origCalls {
		listStarted.Store(true)
	}
	c.session.MutationMu.Unlock()
	if err := <-putDone; err != nil {
		t.Fatalf("Put: %v", err)
	}
	if listStarted.Load() {
		t.Fatal("Put executed initial findChild while MutationMu was write-locked")
	}
}

func TestUploadEndpointCachesFallbackWithTTL(t *testing.T) {
	var zoneCalls atomic.Int32
	now := time.Unix(1700000000, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Header dispatcherHeader `json:"header"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Header.Key == "GetZoneInfo" {
			zoneCalls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c, err := NewClient(provider.WopanOptions{
		AccessToken:  testAccess,
		APIBaseURL:   srv.URL,
		RateLimitQPS: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.now = func() time.Time { return now }

	ep1, err := c.uploadEndpoint(context.Background())
	if err != nil || ep1 != defaultUploadURL+"/openapi/client/upload2C" {
		t.Fatalf("first uploadEndpoint = %q, %v", ep1, err)
	}
	ep2, err := c.uploadEndpoint(context.Background())
	if err != nil || ep2 != ep1 {
		t.Fatalf("second uploadEndpoint = %q, %v", ep2, err)
	}
	if got := zoneCalls.Load(); got != 1 {
		t.Fatalf("GetZoneInfo calls before TTL = %d, want 1", got)
	}
	now = now.Add(uploadFallbackTTL + time.Second)
	if _, err := c.uploadEndpoint(context.Background()); err != nil {
		t.Fatalf("third uploadEndpoint: %v", err)
	}
	if got := zoneCalls.Load(); got != 2 {
		t.Fatalf("GetZoneInfo calls after TTL = %d, want 2", got)
	}
}

func TestFindChildShortCircuitsOnFirstMatchingPage(t *testing.T) {
	m := newWopanMock(t)
	m.mu.Lock()
	for i := range pageSize + 5 {
		name := "f-" + strings.Repeat("0", 3-len(string(rune('0'+i%10)))) + time.Duration(i).String()
		if i == 0 {
			name = "target.txt"
		}
		m.add("0", name, false, []byte("x"))
	}
	m.mu.Unlock()

	c, err := NewClient(m.options())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Replace with deterministic page tracking server to assert page 1 short-circuit.
	var mu sync.Mutex
	var pages []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Header dispatcherHeader `json:"header"`
			Body   struct {
				Param string `json:"param"`
			} `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		pages = append(pages, len(pages))
		mu.Unlock()
		files := make([]listedFile, pageSize)
		for i := range pageSize {
			name := "item-" + time.Duration(i).String()
			if i == 0 {
				name = "needle.txt"
			}
			files[i] = listedFile{ID: name, Name: name, Type: 1, Size: 1}
		}
		raw, _ := json.Marshal(map[string]any{"files": files})
		_ = json.NewEncoder(w).Encode(dispatcherResponse{
			Status: "200",
			Rsp: struct {
				Code string          `json:"RSP_CODE"`
				Data json.RawMessage `json:"DATA"`
			}{Code: "0000", Data: raw},
		})
	}))
	defer srv.Close()

	c2, err := NewClient(provider.WopanOptions{AccessToken: testAccess, APIBaseURL: srv.URL, RateLimitQPS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	got, err := c2.findChild(context.Background(), "0", "", "needle.txt")
	if err != nil || got.Name != "needle.txt" {
		t.Fatalf("findChild = %+v, %v", got, err)
	}
	mu.Lock()
	count := len(pages)
	mu.Unlock()
	if count != 1 {
		t.Fatalf("findChild fetched %d pages, want 1 (short-circuit)", count)
	}
}
