package quark

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestListDirRetriesUnstablePagination(t *testing.T) {
	for _, test := range []struct {
		name      string
		unstable  int32
		repeated  bool
		wantCalls int32
		wantError bool
	}{
		{name: "changed total recovers", unstable: 1, wantCalls: 4},
		{name: "repeated fid recovers", unstable: 1, repeated: true, wantCalls: 4},
		{name: "changed total stays unstable", unstable: 3, wantCalls: 6, wantError: true},
		{name: "repeated fid stays unstable", unstable: 3, repeated: true, wantCalls: 6, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls, attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				page, _ := strconv.Atoi(r.URL.Query().Get("_page"))
				if page == 1 {
					attempts.Add(1)
					_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"fid":"one","file_name":"one.txt"}]},"metadata":{"_total":2}}`)
					return
				}
				if attempts.Load() <= test.unstable {
					if test.repeated {
						_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"fid":"one","file_name":"one.txt"}]},"metadata":{"_total":2}}`)
					} else {
						_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"fid":"two","file_name":"two.txt"}]},"metadata":{"_total":3}}`)
					}
					return
				}
				_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"fid":"two","file_name":"two.txt"}]},"metadata":{"_total":2}}`)
			}))
			defer server.Close()
			client, err := NewClient(Config{BaseURL: server.URL, HTTPClient: server.Client(), PageSize: 1, RateLimitQPS: 10000, RateLimitBurst: 100})
			if err != nil {
				t.Fatal(err)
			}
			items, err := client.ListDir(t.Context(), RootFID)
			if (err != nil) != test.wantError || (!test.wantError && len(items) != 2) || (test.wantError && len(items) != 0) {
				t.Fatalf("listing = %+v, %v", items, err)
			}
			if calls.Load() != test.wantCalls {
				t.Fatalf("requests = %d, want %d", calls.Load(), test.wantCalls)
			}
		})
	}
}

type listingWaitContext struct {
	context.Context
	waiting *sync.WaitGroup
	once    sync.Once
}

func (ctx *listingWaitContext) Done() <-chan struct{} {
	ctx.once.Do(ctx.waiting.Done)
	return ctx.Context.Done()
}

func TestFreshListDirSharesOnlyInFlightRequests(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"list":[]},"metadata":{"_total":0}}`)
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, HTTPClient: server.Client(), RateLimitQPS: 10000, RateLimitBurst: 100})
	if err != nil {
		t.Fatal(err)
	}
	ctx := provider.WithFreshMetadata(t.Context())
	results := make(chan error, 5)
	go func() {
		_, err := client.ListDir(ctx, RootFID)
		results <- err
	}()
	<-started
	var waiting sync.WaitGroup
	waiting.Add(4)
	for range 4 {
		go func() {
			_, err := client.ListDir(&listingWaitContext{Context: ctx, waiting: &waiting}, RootFID)
			results <- err
		}()
	}
	waiting.Wait()
	close(release)
	for range 5 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent fresh listings made %d requests, want 1", got)
	}
	if _, err := client.ListDir(ctx, RootFID); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("subsequent fresh listing used cached results: requests=%d", got)
	}
}

func TestListDirDoesNotCacheResponseInvalidatedDuringRequest(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			_, _ = io.WriteString(w, `{"code":0,"data":{"list":[]},"metadata":{"_total":0}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"fid":"new","file_name":"new.txt"}]},"metadata":{"_total":1}}`)
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := client.ListDir(t.Context(), RootFID)
		result <- err
	}()
	<-started
	client.dirCache.invalidate(RootFID)
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	items, err := client.ListDir(t.Context(), RootFID)
	if err != nil || len(items) != 1 || items[0].FID != "new" {
		t.Fatalf("listing after invalidation = %+v, %v", items, err)
	}
}

func TestFreshListDirRetriesCanceledLeaderForActiveFollower(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"list":[]},"metadata":{"_total":0}}`)
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	leaderContext, cancel := context.WithCancel(provider.WithFreshMetadata(t.Context()))
	defer cancel()
	leader := make(chan error, 1)
	go func() {
		_, err := client.ListDir(leaderContext, RootFID)
		leader <- err
	}()
	<-started
	var waiting sync.WaitGroup
	waiting.Add(1)
	follower := make(chan error, 1)
	go func() {
		_, err := client.ListDir(&listingWaitContext{Context: provider.WithFreshMetadata(t.Context()), waiting: &waiting}, RootFID)
		follower <- err
	}()
	waiting.Wait()
	cancel()
	if err := <-leader; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v", err)
	}
	if err := <-follower; err != nil {
		t.Fatalf("active follower inherited leader cancellation: %v", err)
	}
}

func TestListDirStartsNewRequestAfterInvalidation(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"list":[]},"metadata":{"_total":0}}`)
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan error, 1)
	go func() {
		_, err := client.ListDir(t.Context(), RootFID)
		first <- err
	}()
	<-started
	client.dirCache.invalidateAll()
	_, err = client.ListDir(t.Context(), RootFID)
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("listing joined invalidated request: requests=%d", calls.Load())
	}
}
