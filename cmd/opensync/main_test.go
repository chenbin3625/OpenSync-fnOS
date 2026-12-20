package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestParseGatewayIDs(t *testing.T) {
	tests := []struct {
		name    string
		uidRaw  string
		gidRaw  string
		wantUID uint32
		wantGID int64
		wantErr bool
	}{
		{"default root no group", "0", "-1", 0, -1, false},
		{"whitespace trimmed", " 1000 ", " 1001 ", 1000, 1001, false},
		{"high uint32 gid", "0", "2147483648", 0, 2147483648, false},
		{"max uint32 gid", "4294967295", "4294967295", 4294967295, 4294967295, false},
		{"gid below -1 rejected", "0", "-2", 0, -1, true},
		{"gid overflow rejected", "0", "4294967296", 0, -1, true},
		{"invalid uid rejected", "abc", "-1", 0, -1, true},
		{"invalid gid rejected", "0", "xyz", 0, -1, true},
		{"empty gid rejected", "0", "", 0, -1, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uid, gid, err := parseGatewayIDs(tc.uidRaw, tc.gidRaw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseGatewayIDs(%q, %q) succeeded (%d, %d), want error", tc.uidRaw, tc.gidRaw, uid, gid)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseGatewayIDs(%q, %q) unexpected error: %v", tc.uidRaw, tc.gidRaw, err)
			}
			if uid != tc.wantUID || gid != tc.wantGID {
				t.Fatalf("got (%d, %d), want (%d, %d)", uid, gid, tc.wantUID, tc.wantGID)
			}
		})
	}
}

func TestRunLifecycleServesBeforeSchedulerAndOrdersShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	serving := make(chan struct{})
	releaseSched := make(chan struct{})
	stoppedServe := make(chan struct{})

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Start()
	defer srv.Close()

	done := make(chan error, 1)
	go func() {
		done <- runLifecycle(ctx, lifecycleHooks{
			serve: func() error {
				close(serving)
				<-stoppedServe
				return http.ErrServerClosed
			},
			shutdownHTTP: func(context.Context) error {
				record("http_shutdown")
				close(stoppedServe)
				return nil
			},
			forceCloseHTTP: func() error {
				record("http_force_close")
				return nil
			},
			startScheduler: func(context.Context) error {
				<-releaseSched
				record("scheduler_started")
				return nil
			},
			startLoops: func(context.Context) {
				record("loops_started")
			},
			stopScheduler: func() { record("scheduler_stop") },
			closeAPI:      func() { record("api_close") },
			closeStore:    func() error { record("store_close"); return nil },
			closeLock:     func() error { record("lock_close"); return nil },
		})
	}()

	select {
	case <-serving:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP server did not start while scheduler was blocked")
	}

	// Verify HTTP responds while startScheduler is still blocked.
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET while scheduler blocked: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	close(releaseSched)
	// Wait until loops start, then trigger shutdown.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runLifecycle returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runLifecycle did not stop")
	}

	want := []string{
		"scheduler_started",
		"loops_started",
		"http_shutdown",
		"scheduler_stop",
		"api_close",
		"store_close",
		"lock_close",
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("lifecycle events = %v, want %v", events, want)
	}
}

func TestRunLifecycleWaitsForInFlightSchedulerStartOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	schedEntered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runLifecycle(ctx, lifecycleHooks{
			serve: func() error {
				<-ctx.Done()
				return http.ErrServerClosed
			},
			shutdownHTTP: func(context.Context) error {
				record("http_shutdown")
				return nil
			},
			startScheduler: func(schedCtx context.Context) error {
				close(schedEntered)
				<-schedCtx.Done()
				record("scheduler_exited")
				return nil
			},
			startLoops:    func(context.Context) { record("loops_started") },
			stopScheduler: func() { record("scheduler_stop") },
			closeAPI:      func() { record("api_close") },
			closeStore:    func() error { record("store_close"); return nil },
			closeLock:     func() error { record("lock_close"); return nil },
		})
	}()

	<-schedEntered
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runLifecycle did not exit")
	}

	want := []string{
		"http_shutdown",
		"scheduler_exited",
		"scheduler_stop",
		"api_close",
		"store_close",
		"lock_close",
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
}

func TestRunLifecycleCleansUpOnSchedulerErrorAndShutdownTimeout(t *testing.T) {
	var events []string
	boom := errors.New("boom")
	forceClosed := make(chan struct{})

	err := runLifecycle(context.Background(), lifecycleHooks{
		serve: func() error {
			<-forceClosed
			return http.ErrServerClosed
		},
		shutdownHTTP: func(context.Context) error {
			events = append(events, "http_shutdown_err")
			return context.DeadlineExceeded
		},
		forceCloseHTTP: func() error {
			events = append(events, "http_force_close")
			close(forceClosed)
			return nil
		},
		startScheduler: func(context.Context) error { return boom },
		startLoops:     func(context.Context) { events = append(events, "loops_started") },
		stopScheduler:  func() { events = append(events, "scheduler_stop") },
		closeAPI:       func() { events = append(events, "api_close") },
		closeStore:     func() error { events = append(events, "store_close"); return nil },
		closeLock:      func() error { events = append(events, "lock_close"); return nil },
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	want := []string{
		"http_shutdown_err",
		"http_force_close",
		"scheduler_stop",
		"api_close",
		"store_close",
		"lock_close",
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("cleanup events = %v, want %v", events, want)
	}
}
