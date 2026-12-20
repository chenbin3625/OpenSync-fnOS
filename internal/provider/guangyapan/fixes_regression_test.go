package guangyapan

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestCheckOKAndUploadTokenRejectNonZeroCodeWithEmptyMsg(t *testing.T) {
	pacer := provider.NewAdaptivePacer(10, 0)
	c := &Client{pacer: pacer}

	if err := c.checkOK(&apiEnvelope{Code: 500, Msg: ""}, "list"); err == nil {
		t.Fatal("checkOK must reject non-zero code with empty msg")
	}
	if err := c.checkOK(&apiEnvelope{Code: 7, Msg: "success"}, "list"); err == nil {
		t.Fatal("checkOK must reject non-zero code even with msg=success")
	}
	rlErr := c.checkOK(&apiEnvelope{Code: 429, Msg: ""}, "list")
	if !errors.Is(rlErr, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", rlErr)
	}
	if pacer.ConsecutiveRateLimits() != 1 {
		t.Fatalf("expected pacer.RecordRateLimit to count 1 hit, got %d", pacer.ConsecutiveRateLimits())
	}
	// Recording again via RecordRateLimit must not double-count.
	pacer.RecordRateLimit(rlErr)
	if pacer.ConsecutiveRateLimits() != 1 {
		t.Fatalf("expected no double-count on RecordRateLimit, got %d", pacer.ConsecutiveRateLimits())
	}

	// Bare "登录" substring must not classify as ErrAuthExpired.
	loginHintErr := &APIError{HTTPStatus: http.StatusOK, Code: 500, Msg: "该操作需要绑定登录设备"}
	if errors.Is(loginHintErr, provider.ErrAuthExpired) {
		t.Fatalf("bare 登录 substring must not classify as ErrAuthExpired: %v", loginHintErr)
	}

	// requestUploadToken must reject non-zero code with empty msg.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(t, w, http.StatusOK, map[string]any{
			"code": 123,
			"msg":  "",
			"data": map[string]any{"taskId": "should-fail"},
		})
	}))
	defer srv.Close()
	client, err := NewClient(Options{
		AccessToken: "tok",
		APIBaseURL:  srv.URL,
		RateLimitQPS: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.requestUploadToken(context.Background(), "root", "a.txt", 3, "abc"); err == nil {
		t.Fatal("requestUploadToken must reject non-zero code with empty msg")
	}
}

func TestRootFolderIDAndAuthRefreshConcurrency(t *testing.T) {
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth/token":
			refreshCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"access_token":  "fresh-tok",
				"refresh_token": "fresh-ref",
				"expires_in":    3600,
			})
		case "/nd.bizuserres.s/v1/file/get_file_list":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"data": map[string]any{
					"total": 1,
					"list": []map[string]any{
						{"fileId": "root-id", "parentId": "", "fileName": "sync", "resType": 2},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Options{
		AccessToken:    "old-tok",
		RefreshToken:   "ref-tok",
		TokenExpiresAt: time.Now().Add(-time.Minute),
		RootPath:       "sync",
		APIBaseURL:     srv.URL,
		AccountBaseURL: srv.URL,
		RateLimitQPS:   1000,
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = client.ensureRoot(context.Background())
		}()
		go func() {
			defer wg.Done()
			_ = client.CheckRoot(context.Background())
		}()
	}
	wg.Wait()
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1", got)
	}
	if client.getRootFolderID() != "root-id" {
		t.Fatalf("rootFolderID = %q, want root-id", client.getRootFolderID())
	}
}

func TestDeviceAuthSessionPollDoesNotHoldLockAcrossHTTP(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		writeTestJSON(t, w, http.StatusOK, map[string]any{"error": "slow_down"})
	}))
	defer srv.Close()

	sess := &DeviceAuthSession{
		clientID:       "cid",
		accountBaseURL: srv.URL,
		userAgent:      "ua",
		httpClient:     srv.Client(),
		deviceCode:     "dc",
		interval:       5 * time.Second,
		expiresAt:      time.Now().Add(time.Minute),
	}
	done := make(chan error, 1)
	go func() {
		_, err := sess.Poll(context.Background())
		done <- err
	}()
	<-entered
	// Must not deadlock while Poll is blocked in HTTP.
	if got := sess.Interval(); got != 5*time.Second {
		t.Fatalf("Interval = %v, want 5s", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got := sess.Interval(); got != 10*time.Second {
		t.Fatalf("Interval after slow_down = %v, want 10s", got)
	}
}

func TestGuangYaPanPerDirCacheIsBoundedAndIsolated(t *testing.T) {
	api := newUploadTestAPI(t)
	api.tokenResponse = map[string]any{
		"code": 156,
		"msg":  "秒传成功",
		"data": map[string]any{"taskId": "t1"},
	}
	api.waitResponses = []any{uploadTaskResult("f1")}
	client := newUploadClient(t, api, Options{})
	client.maxDirs = 3
	for i := 0; i < 6; i++ {
		dir := "d" + strconv.Itoa(i)
		gen := client.invalidateChildren(dir)
		client.cacheEntriesIfUnchanged(dir, gen, []provider.RemoteEntry{
			{RemoteID: "id-" + dir, Name: "a.txt", RelPath: dir + "/a.txt"},
		})
	}
	if len(client.dirCache) != 3 {
		t.Fatalf("dirCache len = %d, want 3", len(client.dirCache))
	}
	// Invalidating unrelated directory d5 must not disturb cached d4.
	client.invalidateChildren("d5")
	if _, ok := client.cachedEntry("d4/a.txt", false); !ok {
		t.Fatal("invalidating d5 evicted unrelated directory d4")
	}
	// Pre-listing root once allows Put to avoid listing twice before and after.
	gen := client.invalidateChildren("")
	client.cacheEntriesIfUnchanged("", gen, nil)
	if _, err := client.Put(context.Background(), "/new.txt", bytes.NewReader([]byte("ok")), 2, time.Now()); err != nil {
		t.Fatalf("Put: %v", err)
	}
	_, _, _, _, _, listCalls := api.snapshot()
	if listCalls != 1 {
		t.Fatalf("expected only 1 post-upload list call when parent already cached, got %d", listCalls)
	}
}
