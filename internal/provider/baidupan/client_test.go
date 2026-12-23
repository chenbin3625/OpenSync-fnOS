package baidupan

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	stdpath "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type fakeUploadSource struct {
	data             []byte
	readCalls        atomic.Int32
	throttledBytes   atomic.Int64
	reportedProgress atomic.Int64
	mu               sync.Mutex
	recordedAlgo     provider.HashAlgo
	recordedSum      string
}

func (f *fakeUploadSource) RecordContentHash(algo provider.HashAlgo, sum string) {
	f.mu.Lock()
	f.recordedAlgo = algo
	f.recordedSum = sum
	f.mu.Unlock()
}

func (f *fakeUploadSource) recordedHash() (provider.HashAlgo, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recordedAlgo, f.recordedSum
}

func (f *fakeUploadSource) Read(p []byte) (int, error) {
	f.readCalls.Add(1)
	return 0, errors.New("throttled Read should not be called when UnthrottledReaderAt is available")
}

func (f *fakeUploadSource) UnthrottledReaderAt() io.ReaderAt {
	return bytes.NewReader(f.data)
}

func (f *fakeUploadSource) ThrottleBytes(ctx context.Context, n int) error {
	f.throttledBytes.Add(int64(n))
	return ctx.Err()
}

func (f *fakeUploadSource) ReportProgress(delta int64) {
	f.reportedProgress.Add(delta)
}

func md5Hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

func TestNewClientValidationAndBasics(t *testing.T) {
	t.Parallel()

	if _, err := NewClient(provider.BaiduPanOptions{}); err == nil {
		t.Fatal("expected error when both access_token and refresh_token are empty")
	}
	if _, err := NewClient(provider.BaiduPanOptions{RefreshToken: "rt-only"}); err == nil {
		t.Fatal("expected error when access_token is empty and no refresh credentials provided")
	}
	if _, err := NewClient(provider.BaiduPanOptions{AccessToken: "tok", RootPath: "/../escape"}); err == nil {
		t.Fatal("expected error for traversal root_path")
	}
	if _, err := NewClient(provider.BaiduPanOptions{AccessToken: "tok", DownloadAPI: "invalid"}); err == nil {
		t.Fatal("expected error for unsupported download_api")
	}

	pacer := provider.NewAdaptivePacer(5.0, 2)
	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken: "tok",
		Pacer:       pacer,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer c.Close()

	if got, want := c.Capabilities(), provider.DefaultCapabilities(provider.DriverBaiduPan); got != want {
		t.Fatalf("Capabilities() = %+v, want %+v", got, want)
	}
	if c.Pacer() != pacer {
		t.Fatal("Pacer() did not return configured pacer")
	}

	changes, cursor, reset, err := c.DeltaList(context.Background(), "")
	if !errors.Is(err, provider.ErrUnsupported) || changes != nil || cursor != "" || reset {
		t.Fatalf("DeltaList = (%v, %q, %v, %v), want ErrUnsupported", changes, cursor, reset, err)
	}
}

func TestSliceSizeCalculation(t *testing.T) {
	t.Parallel()

	c, err := NewClient(provider.BaiduPanOptions{AccessToken: "tok"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	// Normal user (vipType=0): 4 MiB
	c.setVIPType(0)
	if got := c.computeSliceSize(10 << 20); got != DefaultSliceSize {
		t.Fatalf("vip=0 sliceSize = %d, want %d", got, DefaultSliceSize)
	}
	// Normal VIP (vipType=1): 16 MiB
	c.setVIPType(1)
	if got := c.computeSliceSize(50 << 20); got != VIPSliceSize {
		t.Fatalf("vip=1 sliceSize = %d, want %d", got, VIPSliceSize)
	}
	// SVIP (vipType=2): 32 MiB
	c.setVIPType(2)
	if got := c.computeSliceSize(100 << 20); got != SVIPSliceSize {
		t.Fatalf("vip=2 sliceSize = %d, want %d", got, SVIPSliceSize)
	}

	// Huge file exceeding 1024 * 4 MiB (4 GiB) automatically scales up so slices <= 1024.
	c.setVIPType(0)
	hugeSize := int64(5) << 30 // 5 GiB
	gotHuge := c.computeSliceSize(hugeSize)
	if (hugeSize+gotHuge-1)/gotHuge > MaxSliceCount {
		t.Fatalf("huge file slice count exceeds %d: sliceSize=%d", MaxSliceCount, gotHuge)
	}
	if gotHuge < 5<<20 {
		t.Fatalf("expected bumped sliceSize >= 5 MiB, got %d", gotHuge)
	}

	// CustomUploadPartSize honored (and still enforces <= 1024 parts).
	cCustom, err := NewClient(provider.BaiduPanOptions{
		AccessToken:          "tok",
		CustomUploadPartSize: 8192,
	})
	if err != nil {
		t.Fatalf("NewClient custom: %v", err)
	}
	defer cCustom.Close()
	if got := cCustom.computeSliceSize(20000); got != 8192 {
		t.Fatalf("custom sliceSize = %d, want 8192", got)
	}
	if got := cCustom.computeSliceSize(8192 * 2000); (8192*2000+got-1)/got > MaxSliceCount {
		t.Fatalf("custom huge file exceeded max slice count: sliceSize=%d", got)
	}
}

func TestOAuthRefreshSelfBuiltAndConcurrentCoalescing(t *testing.T) {
	t.Parallel()

	var oauthCalls atomic.Int32
	var currentValidToken atomic.Value
	currentValidToken.Store("fresh-token-1")

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/2.0/token" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("grant_type") != "refresh_token" ||
			q.Get("client_id") != "app-key" ||
			q.Get("client_secret") != "app-secret" ||
			q.Get("refresh_token") != "rt-old" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"bad params"}`))
			return
		}
		n := oauthCalls.Add(1)
		time.Sleep(30 * time.Millisecond) // widen window to test concurrent coalescing
		tok := fmt.Sprintf("fresh-token-%d", n)
		currentValidToken.Store(tok)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  tok,
			"refresh_token": fmt.Sprintf("rt-new-%d", n),
			"expires_in":    2592000,
		})
	}))
	defer oauthSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("access_token")
		if tok != currentValidToken.Load().(string) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":  -6,
				"errmsg": "invalid access token",
			})
			return
		}
		if r.URL.Path == "/rest/2.0/xpan/nas" && r.URL.Query().Get("method") == "uinfo" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":        0,
				"uk":           123456,
				"baidu_name":   "alice",
				"netdisk_name": "alice_pan",
				"vip_type":     2,
			})
			return
		}
		if r.URL.Path == "/rest/2.0/xpan/file" && r.URL.Query().Get("method") == "list" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno": 0,
				"list":  []any{},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer apiSrv.Close()

	var (
		cbMu      sync.Mutex
		cbAccess  string
		cbRefresh string
		cbExp     time.Time
		cbCount   int
	)

	c, err := NewClient(provider.BaiduPanOptions{
		ClientID:     "app-key",
		ClientSecret: "app-secret",
		AccessToken:  "stale-token",
		RefreshToken: "rt-old",
		APIBaseURL:   apiSrv.URL,
		OAuthBaseURL: oauthSrv.URL,
		OnTokenUpdate: func(accessTok, refreshTok string, exp time.Time) {
			cbMu.Lock()
			cbAccess = accessTok
			cbRefresh = refreshTok
			cbExp = exp
			cbCount++
			cbMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	// Fire 10 concurrent Verify calls with a stale token; they must coalesce into ONE OAuth refresh.
	const workers = 10
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := c.Verify(context.Background())
			if err != nil {
				errs <- err
				return
			}
			if res.UK != 123456 || res.VIPType != 2 || res.AccessToken != "fresh-token-1" {
				errs <- fmt.Errorf("unexpected verify result: %+v", res)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Verify failed: %v", err)
	}

	if got := oauthCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 coalesced OAuth refresh call, got %d", got)
	}

	cbMu.Lock()
	defer cbMu.Unlock()
	if cbCount != 1 || cbAccess != "fresh-token-1" || cbRefresh != "rt-new-1" || cbExp.IsZero() {
		t.Fatalf("unexpected OnTokenUpdate state: count=%d access=%q refresh=%q exp=%v", cbCount, cbAccess, cbRefresh, cbExp)
	}
}

func TestOAuthRefreshOnlineURL(t *testing.T) {
	t.Parallel()

	var onlineCalls atomic.Int32
	onlineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		onlineCalls.Add(1)
		if r.URL.Query().Get("refresh_ui") != "online-rt-1" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"text":"bad refresh token"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "online-access-2",
			"refresh_token": "online-rt-2",
		})
	}))
	defer onlineSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("access_token") != "online-access-2" {
			// Test errno=111 token expiration trigger too.
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 111, "errmsg": "Access token expired"})
			return
		}
		if r.URL.Path == "/rest/2.0/xpan/nas" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":      0,
				"uk":         999,
				"baidu_name": "bob",
				"vip_type":   1,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": []any{}})
	}))
	defer apiSrv.Close()

	var updatedAccess, updatedRefresh string
	c, err := NewClient(provider.BaiduPanOptions{
		RefreshToken:  "online-rt-1",
		OAuthTokenURL: onlineSrv.URL + "/renew",
		APIBaseURL:    apiSrv.URL,
		OnTokenUpdate: func(a, r string, _ time.Time) {
			updatedAccess = a
			updatedRefresh = r
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	res, err := c.Verify(context.Background())
	if err != nil {
		t.Fatalf("Verify with online refresh failed: %v", err)
	}
	if res.UK != 999 || res.VIPType != 1 || res.AccessToken != "online-access-2" || res.RefreshToken != "online-rt-2" {
		t.Fatalf("unexpected VerifyResult: %+v", res)
	}
	if onlineCalls.Load() != 1 || updatedAccess != "online-access-2" || updatedRefresh != "online-rt-2" {
		t.Fatalf("online refresh callback mismatch: calls=%d access=%q refresh=%q", onlineCalls.Load(), updatedAccess, updatedRefresh)
	}
}

func TestSharedSessionCoalescesRefreshAcrossClients(t *testing.T) {
	t.Parallel()

	var onlineCalls atomic.Int32
	var refreshUsed atomic.Bool
	onlineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		onlineCalls.Add(1)
		if r.URL.Query().Get("refresh_ui") != "shared-rt-old" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"text":"bad refresh token"}`))
			return
		}
		if !refreshUsed.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"expired_token","error_description":"refresh token has been used"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "shared-access-new",
			"refresh_token": "shared-rt-new",
		})
	}))
	defer onlineSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("access_token") != "shared-access-new" {
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 111, "errmsg": "Access token expired"})
			return
		}
		if r.URL.Path == "/rest/2.0/xpan/nas" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":      0,
				"uk":         321,
				"baidu_name": "shared",
				"vip_type":   1,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": []any{}})
	}))
	defer apiSrv.Close()

	session := provider.NewBaiduPanSession(provider.OAuthToken{
		AccessToken:  "shared-access-old",
		RefreshToken: "shared-rt-old",
	}, nil)
	newClient := func() *Client {
		c, err := NewClient(provider.BaiduPanOptions{
			OAuthTokenURL: onlineSrv.URL + "/renew",
			APIBaseURL:    apiSrv.URL,
			Session:       session,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		return c
	}
	first, second := newClient(), newClient()
	defer first.Close()
	defer second.Close()

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, client := range []*Client{first, second} {
		wg.Add(1)
		go func(c *Client) {
			defer wg.Done()
			res, err := c.Verify(context.Background())
			if err != nil {
				errs <- err
				return
			}
			if res.UK != 321 || res.AccessToken != "shared-access-new" || res.RefreshToken != "shared-rt-new" {
				errs <- fmt.Errorf("unexpected verify result: %+v", res)
			}
		}(client)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("shared-session Verify failed: %v", err)
	}
	if got := onlineCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 refresh across clients, got %d", got)
	}
}

func TestSkipRefreshDoesNotConsumeToken(t *testing.T) {
	t.Parallel()

	var onlineCalls atomic.Int32
	onlineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		onlineCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "unexpected-access",
			"refresh_token": "unexpected-refresh",
		})
	}))
	defer onlineSrv.Close()

	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken:    "expired-access",
		TokenExpiresAt: time.Now().Add(-time.Hour),
		RefreshToken:   "probe-rt",
		OAuthTokenURL:  onlineSrv.URL + "/renew",
		SkipRefresh:    true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	if _, err := c.Verify(context.Background()); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired from read-only probe, got %v", err)
	}
	if got := onlineCalls.Load(); got != 0 {
		t.Fatalf("read-only probe refreshed the token %d times", got)
	}
}

func TestBaiduRefreshErrorAddsSecurityHint(t *testing.T) {
	err := baiduRefreshError("baidupan online token refresh failed", "Please try again later")
	if !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", err)
	}
	if !strings.Contains(err.Error(), "安全策略") {
		t.Fatalf("expected a security-policy hint, got %v", err)
	}
}

func TestVerifyRootNotFoundAndListPaginationStatCache(t *testing.T) {
	t.Parallel()

	var listCalls atomic.Int32
	totalFiles := 1005

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/2.0/xpan/nas" && r.URL.Query().Get("method") == "uinfo" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":      0,
				"uk":         77,
				"baidu_name": "tester",
				"vip_type":   0,
			})
			return
		}
		if r.URL.Path == "/rest/2.0/xpan/file" && r.URL.Query().Get("method") == "list" {
			listCalls.Add(1)
			dir := r.URL.Query().Get("dir")
			if dir == "/missing-root" || dir == "/OpenSync/no-such-dir" {
				_ = json.NewEncoder(w).Encode(map[string]any{"errno": -9, "errmsg": "dir not found"})
				return
			}
			if dir == "/OpenSync" {
				start, _ := strconv.Atoi(r.URL.Query().Get("start"))
				limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
				items := make([]map[string]any, 0)
				end := start + limit
				if end > totalFiles {
					end = totalFiles
				}
				for i := start; i < end; i++ {
					if i == 0 {
						items = append(items, map[string]any{
							"fs_id":           10000,
							"path":            "/OpenSync/subdir",
							"server_filename": "subdir",
							"isdir":           1,
							"size":            4096,
							"server_mtime":    1700000000,
							"md5":             "should-be-ignored-for-dir",
						})
					} else {
						items = append(items, map[string]any{
							"fs_id":           10000 + i,
							"path":            fmt.Sprintf("/OpenSync/file-%04d.txt", i),
							"server_filename": fmt.Sprintf("file-%04d.txt", i),
							"isdir":           0,
							"size":            int64(i * 10),
							"server_mtime":    1700000000 + int64(i),
							"md5":             strings.ToUpper(md5Hex([]byte(fmt.Sprintf("item-%d", i)))),
						})
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": items})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": -9})
			return
		}
		http.NotFound(w, r)
	}))
	defer apiSrv.Close()

	// 1. Missing root_path fails Verify with ErrNotFound.
	cMissing, err := NewClient(provider.BaiduPanOptions{
		AccessToken: "tok",
		RootPath:    "/missing-root",
		APIBaseURL:  apiSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer cMissing.Close()
	if _, err := cMissing.Verify(context.Background()); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing root_path, got %v", err)
	}

	// 2. Paginated List + Stat cache + FreshMetadata bypass.
	listCalls.Store(0)
	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken: "tok",
		RootPath:    "/OpenSync",
		APIBaseURL:  apiSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	if err := c.TestConnection(context.Background()); err != nil {
		t.Fatalf("TestConnection failed: %v", err)
	}
	listCalls.Store(0)

	entries, err := c.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(entries) != totalFiles {
		t.Fatalf("List len = %d, want %d", len(entries), totalFiles)
	}
	if got := listCalls.Load(); got != 2 {
		t.Fatalf("expected 2 paginated list API calls (1000 + 5), got %d", got)
	}

	// Verify dir entry has no hash and size=0.
	dirEntry := entries[0]
	if !dirEntry.IsDir || dirEntry.Name != "subdir" || dirEntry.RelPath != "subdir" || dirEntry.Hash != "" || dirEntry.HashAlgo != provider.HashNone || dirEntry.Size != 0 {
		t.Fatalf("unexpected dir entry: %+v", dirEntry)
	}
	// Verify file entry has lowercase md5, fs_id string, modtime.
	fileEntry := entries[1]
	wantMD5 := md5Hex([]byte("item-1"))
	if fileEntry.IsDir || fileEntry.RemoteID != "10001" || fileEntry.Name != "file-0001.txt" || fileEntry.RelPath != "file-0001.txt" ||
		fileEntry.HashAlgo != provider.HashMD5 || fileEntry.Hash != wantMD5 || fileEntry.Size != 10 ||
		fileEntry.ModTime.Unix() != 1700000001 {
		t.Fatalf("unexpected file entry: %+v", fileEntry)
	}

	// Stat should hit the cache (0 additional list calls).
	st, err := c.Stat(context.Background(), "file-0005.txt")
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if st.RemoteID != "10005" || st.RelPath != "file-0005.txt" {
		t.Fatalf("unexpected Stat entry: %+v", st)
	}
	if got := listCalls.Load(); got != 2 {
		t.Fatalf("expected cached Stat to make 0 list calls, total=%d", got)
	}

	// Non-existent entry returns ErrNotFound from cached listing.
	if _, err := c.Stat(context.Background(), "does-not-exist.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing file, got %v", err)
	}

	// FreshMetadata bypasses cache.
	if _, err := c.Stat(provider.WithFreshMetadata(context.Background()), "file-0005.txt"); err != nil {
		t.Fatalf("fresh Stat failed: %v", err)
	}
	if got := listCalls.Load(); got != 4 {
		t.Fatalf("expected fresh Stat to trigger 2 paginated list calls, total=%d", got)
	}

	// Listing non-existent subdir returns ErrNotFound.
	if _, err := c.List(context.Background(), "no-such-dir"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing subdir, got %v", err)
	}
}

func TestMkdirRecursiveAndIdempotent(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		dirs        = map[string]int64{"/": 1}
		createdSeq  []string
		nextFsID    int64 = 100
		simulateDup       = false
	)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Query().Get("method") {
		case "list":
			dir := r.URL.Query().Get("dir")
			if _, ok := dirs[dir]; !ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"errno": -9})
				return
			}
			var items []map[string]any
			for p, id := range dirs {
				if p == "/" {
					continue
				}
				if stdpath.Dir(p) == dir {
					items = append(items, map[string]any{
						"fs_id":           id,
						"path":            p,
						"server_filename": stdpath.Base(p),
						"isdir":           1,
						"server_mtime":    1700000100,
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": items})
		case "create":
			_ = r.ParseForm()
			p := r.FormValue("path")
			if r.FormValue("isdir") != "1" || r.FormValue("rtype") != "0" {
				t.Errorf("unexpected mkdir form: isdir=%q rtype=%q", r.FormValue("isdir"), r.FormValue("rtype"))
			}
			if simulateDup && p == "/race-dir" {
				dirs[p] = 777
				_ = json.NewEncoder(w).Encode(map[string]any{"errno": -8, "errmsg": "already exists"})
				return
			}
			nextFsID++
			dirs[p] = nextFsID
			createdSeq = append(createdSeq, p)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno": 0,
				"fs_id": nextFsID,
				"path":  p,
				"isdir": 1,
				"mtime": 1700000200,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken: "tok",
		APIBaseURL:  apiSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	entry, err := c.Mkdir(context.Background(), "a/b/c")
	if err != nil {
		t.Fatalf("Mkdir recursive failed: %v", err)
	}
	if !entry.IsDir || entry.RelPath != "a/b/c" || entry.Name != "c" || entry.RemoteID == "" {
		t.Fatalf("unexpected Mkdir entry: %+v", entry)
	}

	mu.Lock()
	gotSeq := append([]string(nil), createdSeq...)
	mu.Unlock()
	if strings.Join(gotSeq, ",") != "/a,/a/b,/a/b/c" {
		t.Fatalf("unexpected creation order: %v", gotSeq)
	}

	// Idempotent second call creates nothing new.
	entry2, err := c.Mkdir(context.Background(), "a/b/c")
	if err != nil {
		t.Fatalf("idempotent Mkdir failed: %v", err)
	}
	if entry2.RemoteID != entry.RemoteID {
		t.Fatalf("expected same RemoteID %q, got %q", entry.RemoteID, entry2.RemoteID)
	}
	mu.Lock()
	if len(createdSeq) != 3 {
		mu.Unlock()
		t.Fatalf("expected no additional create calls, got %v", createdSeq)
	}
	simulateDup = true
	mu.Unlock()

	// Concurrent creation returning errno=-8 is handled idempotently.
	raceEntry, err := c.Mkdir(context.Background(), "race-dir")
	if err != nil {
		t.Fatalf("Mkdir race errno=-8 failed: %v", err)
	}
	if !raceEntry.IsDir || raceEntry.RemoteID != "777" {
		t.Fatalf("unexpected race-dir entry: %+v", raceEntry)
	}
}

func TestPutRapidUploadAndUploadSource(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("rapid-baidu-content-"), 20000) // ~400KB (> 256KB)
	wantContentMD5 := md5Hex(payload)
	wantSliceMD5 := md5Hex(payload[:SliceMD5Size])

	var superfileCalled atomic.Bool
	var createCalled atomic.Bool

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("method") {
		case "precreate":
			_ = r.ParseForm()
			if r.FormValue("path") != "/docs/rapid.bin" {
				t.Errorf("precreate path = %q", r.FormValue("path"))
			}
			if r.FormValue("rtype") != "3" || r.FormValue("autoinit") != "1" || r.FormValue("isdir") != "0" {
				t.Errorf("unexpected precreate params: %v", r.Form)
			}
			if r.FormValue("content-md5") != wantContentMD5 {
				t.Errorf("content-md5 = %q, want %q", r.FormValue("content-md5"), wantContentMD5)
			}
			if r.FormValue("slice-md5") != wantSliceMD5 {
				t.Errorf("slice-md5 = %q, want %q", r.FormValue("slice-md5"), wantSliceMD5)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":       0,
				"return_type": 2,
				"info": map[string]any{
					"fs_id":           88888,
					"path":            "/docs/rapid.bin",
					"server_filename": "rapid.bin",
					"size":            len(payload),
					"md5":             wantContentMD5,
				},
			})
		case "create":
			createCalled.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0})
		default:
			superfileCalled.Store(true)
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken: "tok",
		APIBaseURL:  apiSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	upSrc := &fakeUploadSource{data: payload}
	modTime := time.Unix(1710000000, 0).UTC()
	entry, err := c.Put(context.Background(), "docs/rapid.bin", upSrc, int64(len(payload)), modTime)
	if err != nil {
		t.Fatalf("Put rapid failed: %v", err)
	}

	if superfileCalled.Load() || createCalled.Load() {
		t.Fatal("rapid upload must not call superfile2 or create")
	}
	if upSrc.readCalls.Load() != 0 {
		t.Fatal("UploadSource throttled Read should not have been used")
	}
	if upSrc.throttledBytes.Load() != 0 {
		t.Fatalf("rapid upload should not consume bandwidth throttle tokens, got %d", upSrc.throttledBytes.Load())
	}
	if upSrc.reportedProgress.Load() != int64(len(payload)) {
		t.Fatalf("reported progress = %d, want %d", upSrc.reportedProgress.Load(), len(payload))
	}
	if entry.RemoteID != "88888" || entry.Hash != wantContentMD5 || entry.HashAlgo != provider.HashMD5 || entry.Size != int64(len(payload)) {
		t.Fatalf("unexpected rapid entry: %+v", entry)
	}
	if gotAlgo, gotSum := upSrc.recordedHash(); gotAlgo != provider.HashMD5 || gotSum != wantContentMD5 {
		t.Fatalf("recorded hash = (%v, %q), want (%v, %q)", gotAlgo, gotSum, provider.HashMD5, wantContentMD5)
	}
}

func TestPutUnreliableMultipartMD5AndServerModTime(t *testing.T) {
	t.Parallel()

	const (
		partSize    int64 = 4096
		serverMtime int64 = 1720000123
		localMtime  int64 = 1710000000
	)
	payload := bytes.Repeat([]byte("baidupan-multipart-pseudo-md5-"), 200) // 6000 bytes (2 parts)
	realMD5 := md5Hex(payload)
	pseudoMD5 := md5Hex([]byte("baidu-slice-pseudo-md5"))

	t.Run("multipart create returns pseudo md5 and server mtime", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("method") {
			case "precreate":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errno":       0,
					"return_type": 1,
					"uploadid":    "u-pseudo",
					"block_list":  []int{0, 1},
				})
			case "upload":
				_ = json.NewEncoder(w).Encode(map[string]any{"md5": "slice-ok"})
			case "create":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errno": 0,
					"fs_id": 600001,
					"size":  len(payload),
					"md5":   pseudoMD5,
					"mtime": serverMtime,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c, err := NewClient(provider.BaiduPanOptions{
			AccessToken:          "tok",
			APIBaseURL:           srv.URL,
			UploadBaseURL:        srv.URL,
			CustomUploadPartSize: partSize,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer c.Close()

		src := &fakeUploadSource{data: payload}
		entry, err := c.Put(context.Background(), "large.bin", src, int64(len(payload)), time.Unix(localMtime, 0).UTC())
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		if entry.HashAlgo != provider.HashMD5 || entry.Hash != pseudoMD5 {
			t.Fatalf("returned hash = (%v, %q), want (%v, %q)", entry.HashAlgo, entry.Hash, provider.HashMD5, pseudoMD5)
		}
		if entry.ModTime.Unix() != serverMtime {
			t.Fatalf("returned modTime = %v, want unix %d (not local %d)", entry.ModTime, serverMtime, localMtime)
		}
		if gotAlgo, gotSum := src.recordedHash(); gotAlgo != provider.HashMD5 || gotSum != realMD5 {
			t.Fatalf("recorded content hash = (%v, %q), want (%v, %q)", gotAlgo, gotSum, provider.HashMD5, realMD5)
		}
	})

	t.Run("rapid upload preserves server mtime and records content md5", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("method") != "precreate" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":       0,
				"return_type": 2,
				"info": map[string]any{
					"fs_id":           600002,
					"path":            "/rapid.bin",
					"server_filename": "rapid.bin",
					"size":            len(payload),
					"md5":             pseudoMD5,
					"server_mtime":    serverMtime,
				},
			})
		}))
		defer srv.Close()

		c, err := NewClient(provider.BaiduPanOptions{
			AccessToken:          "tok",
			APIBaseURL:           srv.URL,
			CustomUploadPartSize: partSize,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer c.Close()

		src := &fakeUploadSource{data: payload}
		entry, err := c.Put(context.Background(), "rapid.bin", src, int64(len(payload)), time.Unix(localMtime, 0).UTC())
		if err != nil {
			t.Fatalf("Put rapid: %v", err)
		}
		if entry.HashAlgo != provider.HashMD5 || entry.Hash != pseudoMD5 {
			t.Fatalf("returned rapid hash = (%v, %q), want (%v, %q)", entry.HashAlgo, entry.Hash, provider.HashMD5, pseudoMD5)
		}
		if entry.ModTime.Unix() != serverMtime {
			t.Fatalf("returned rapid modTime = %v, want unix %d", entry.ModTime, serverMtime)
		}
		if gotAlgo, gotSum := src.recordedHash(); gotAlgo != provider.HashMD5 || gotSum != realMD5 {
			t.Fatalf("recorded rapid hash = (%v, %q), want (%v, %q)", gotAlgo, gotSum, provider.HashMD5, realMD5)
		}
	})

	t.Run("multipart create omitting md5 fetches metadata via stat instead of fabricating", func(t *testing.T) {
		t.Parallel()
		var listCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("method") {
			case "precreate":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errno":       0,
					"return_type": 1,
					"uploadid":    "u-nomd5",
					"block_list":  []int{0, 1},
				})
			case "upload":
				_ = json.NewEncoder(w).Encode(map[string]any{"md5": "slice-ok"})
			case "create":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errno": 0,
					"fs_id": 600003,
					"size":  len(payload),
				})
			case "list":
				listCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errno": 0,
					"list": []map[string]any{
						{
							"fs_id":           600003,
							"path":            "/nomd5.bin",
							"server_filename": "nomd5.bin",
							"size":            len(payload),
							"isdir":           0,
							"md5":             pseudoMD5,
							"server_mtime":    serverMtime,
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c, err := NewClient(provider.BaiduPanOptions{
			AccessToken:          "tok",
			APIBaseURL:           srv.URL,
			UploadBaseURL:        srv.URL,
			CustomUploadPartSize: partSize,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer c.Close()

		src := &fakeUploadSource{data: payload}
		entry, err := c.Put(context.Background(), "nomd5.bin", src, int64(len(payload)), time.Unix(localMtime, 0).UTC())
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		if listCalls.Load() != 1 {
			t.Fatalf("listCalls = %d, want 1", listCalls.Load())
		}
		if entry.HashAlgo != provider.HashMD5 || entry.Hash != pseudoMD5 {
			t.Fatalf("returned hash = (%v, %q), want (%v, %q)", entry.HashAlgo, entry.Hash, provider.HashMD5, pseudoMD5)
		}
		if entry.ModTime.Unix() != serverMtime {
			t.Fatalf("returned modTime = %v, want unix %d", entry.ModTime, serverMtime)
		}
		if gotAlgo, gotSum := src.recordedHash(); gotAlgo != provider.HashMD5 || gotSum != realMD5 {
			t.Fatalf("recorded hash = (%v, %q), want (%v, %q)", gotAlgo, gotSum, provider.HashMD5, realMD5)
		}
	})
}

func TestPutMultipartLocateUploadResumeAndOverwrite(t *testing.T) {
	t.Parallel()

	// 3 parts: 4096 + 4096 + 1808 = 10000 bytes.
	const partSize int64 = 4096
	payload := make([]byte, 10000)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}

	var (
		mu             sync.Mutex
		uploadedParts  = make(map[int][]byte)
		failPart1Once  = true
		precreateCalls int
		locateCalls    int
		createCalls    int
		finalFiles     = make(map[string][]byte)
	)

	// Separate dynamic upload node returned by locateupload.
	dynamicNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/2.0/pcs/superfile2" || r.URL.Query().Get("method") != "upload" {
			http.NotFound(w, r)
			return
		}
		partSeq, _ := strconv.Atoi(r.URL.Query().Get("partseq"))
		mr, err := r.MultipartReader()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		part, err := mr.NextPart()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(part)

		mu.Lock()
		if partSeq == 1 && failPart1Once {
			failPart1Once = false
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error_code":500,"error_msg":"transient node error"}`))
			return
		}
		uploadedParts[partSeq] = data
		mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{"md5": md5Hex(data)})
	}))
	defer dynamicNode.Close()

	// Locate upload server (d.pcs.baidu.com equivalent).
	uploadBaseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/2.0/pcs/file" && r.URL.Query().Get("method") == "locateupload" {
			mu.Lock()
			locateCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error_code": 0,
				"servers": []map[string]string{
					{"server": dynamicNode.URL},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer uploadBaseSrv.Close()

	// Main xpan API server.
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("method") {
		case "precreate":
			_ = r.ParseForm()
			mu.Lock()
			precreateCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":       0,
				"return_type": 1,
				"path":        r.FormValue("path"),
				"uploadid":    "up-session-123",
				"block_list":  []int{0, 1, 2},
			})
		case "create":
			_ = r.ParseForm()
			if r.FormValue("rtype") != "3" || r.FormValue("uploadid") != "up-session-123" {
				t.Errorf("unexpected create form: %v", r.Form)
			}
			mu.Lock()
			createCalls++
			var assembled []byte
			for i := 0; i < 3; i++ {
				assembled = append(assembled, uploadedParts[i]...)
			}
			finalFiles[r.FormValue("path")] = assembled
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno": 0,
				"fs_id": 555001,
				"path":  r.FormValue("path"),
				"size":  len(assembled),
				"md5":   md5Hex(assembled),
				"mtime": 1710000123,
			})
		case "list":
			mu.Lock()
			var list []map[string]any
			for p, data := range finalFiles {
				list = append(list, map[string]any{
					"fs_id":           555001,
					"path":            p,
					"server_filename": stdpath.Base(p),
					"size":            len(data),
					"isdir":           0,
					"md5":             md5Hex(data),
					"server_mtime":    1710000123,
				})
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": list})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken:          "tok",
		APIBaseURL:           apiSrv.URL,
		UploadBaseURL:        uploadBaseSrv.URL,
		UseDynamicUploadAPI:  true,
		CustomUploadPartSize: partSize,
		UploadConcurrency:    1, // deterministic part 0 -> part 1 failure
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	// Seed directory cache first so we can verify Put invalidates it.
	if _, err := c.List(context.Background(), ""); err != nil {
		t.Fatalf("initial List failed: %v", err)
	}

	resumeFile := filepath.Join(t.TempDir(), "upload-resume.json")
	ctx := provider.WithUploadResumePath(context.Background(), resumeFile)

	// Attempt 1: part 0 succeeds, part 1 fails -> resume file persisted!
	_, err = c.Put(ctx, "big.bin", bytes.NewReader(payload), int64(len(payload)), time.Unix(1710000123, 0))
	if err == nil {
		t.Fatal("expected first Put attempt to fail on slice 1")
	}

	rawState, readErr := os.ReadFile(resumeFile)
	if readErr != nil {
		t.Fatalf("expected resume state file to exist: %v", readErr)
	}
	var saved uploadResumeState
	if err := json.Unmarshal(rawState, &saved); err != nil {
		t.Fatalf("parse resume state: %v", err)
	}
	if saved.UploadID != "up-session-123" || saved.UploadURL != dynamicNode.URL || len(saved.Completed) != 1 || saved.Completed[0] != 0 {
		t.Fatalf("unexpected saved resume state: %+v", saved)
	}

	// Attempt 2: resumes without calling precreate or locateupload again, uploads only parts 1 and 2.
	upSrc := &fakeUploadSource{data: payload}
	entry, err := c.Put(ctx, "big.bin", upSrc, int64(len(payload)), time.Unix(1710000123, 0))
	if err != nil {
		t.Fatalf("resumed Put failed: %v", err)
	}
	if entry.RemoteID != "555001" || entry.Hash != md5Hex(payload) || entry.Size != int64(len(payload)) {
		t.Fatalf("unexpected final entry: %+v", entry)
	}

	// Resume state file must be cleaned up after create succeeds.
	if _, err := os.Stat(resumeFile); !os.IsNotExist(err) {
		t.Fatalf("expected resume file to be removed, stat err=%v", err)
	}

	mu.Lock()
	gotPrecreate := precreateCalls
	gotLocate := locateCalls
	gotCreate := createCalls
	gotAssembled := append([]byte(nil), finalFiles["/big.bin"]...)
	mu.Unlock()

	if gotPrecreate != 1 {
		t.Fatalf("expected precreate called once across resume, got %d", gotPrecreate)
	}
	if gotLocate != 1 {
		t.Fatalf("expected locateupload called once across resume, got %d", gotLocate)
	}
	if gotCreate != 1 {
		t.Fatalf("expected create called once, got %d", gotCreate)
	}
	if !bytes.Equal(gotAssembled, payload) {
		t.Fatal("assembled file bytes do not match original payload")
	}
	// Only remaining 2 parts (4096 + 1808 = 5904 bytes) should be throttled during resumed upload.
	if upSrc.throttledBytes.Load() != 4096+1808 {
		t.Fatalf("resumed throttled bytes = %d, want %d", upSrc.throttledBytes.Load(), 4096+1808)
	}
	if upSrc.reportedProgress.Load() != int64(len(payload)) {
		t.Fatalf("total reported progress = %d, want %d", upSrc.reportedProgress.Load(), len(payload))
	}

	// Verify cache was invalidated so Stat sees the newly uploaded file.
	st, err := c.Stat(context.Background(), "big.bin")
	if err != nil || st.RemoteID != "555001" {
		t.Fatalf("Stat after Put failed: entry=%+v err=%v", st, err)
	}
}

func TestPutConcurrentOverwriteAndNonSeekableStream(t *testing.T) {
	t.Parallel()

	const partSize int64 = 2048
	payloadV1 := bytes.Repeat([]byte("v1-data-"), 1024)       // 8192 bytes (4 parts)
	payloadV2 := bytes.Repeat([]byte("v2-new-content-"), 700) // 10500 bytes (6 parts)

	var (
		mu     sync.Mutex
		parts  = make(map[string]map[int][]byte)
		stored = make(map[string][]byte)
		rtypes []string
		uidSeq int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("method") {
		case "precreate":
			_ = r.ParseForm()
			var bl []string
			_ = json.Unmarshal([]byte(r.FormValue("block_list")), &bl)
			seq := make([]int, len(bl))
			for i := range bl {
				seq[i] = i
			}
			mu.Lock()
			uidSeq++
			uid := fmt.Sprintf("conc-up-%d", uidSeq)
			parts[uid] = make(map[int][]byte)
			rtypes = append(rtypes, r.FormValue("rtype"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":       0,
				"return_type": 1,
				"uploadid":    uid,
				"block_list":  seq,
			})
		case "upload":
			uid := r.URL.Query().Get("uploadid")
			pseq, _ := strconv.Atoi(r.URL.Query().Get("partseq"))
			mr, err := r.MultipartReader()
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			part, err := mr.NextPart()
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(part)
			mu.Lock()
			parts[uid][pseq] = data
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"md5": md5Hex(data)})
		case "create":
			_ = r.ParseForm()
			uid := r.FormValue("uploadid")
			p := r.FormValue("path")
			mu.Lock()
			rtypes = append(rtypes, r.FormValue("rtype"))
			pm := parts[uid]
			var assembled []byte
			for i := 0; i < len(pm); i++ {
				assembled = append(assembled, pm[i]...)
			}
			stored[p] = assembled
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno": 0,
				"fs_id": 700 + uidSeq,
				"path":  p,
				"size":  len(assembled),
				"md5":   md5Hex(assembled),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken:          "tok",
		APIBaseURL:           srv.URL,
		UploadBaseURL:        srv.URL,
		CustomUploadPartSize: partSize,
		UploadConcurrency:    4,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	ctx := provider.WithUploadResumePath(context.Background(), filepath.Join(t.TempDir(), "conc-resume.json"))

	// Upload V1 via non-seekable reader (io.NopCloser).
	e1, err := c.Put(ctx, "sync/doc.bin", io.NopCloser(bytes.NewReader(payloadV1)), int64(len(payloadV1)), time.Now())
	if err != nil {
		t.Fatalf("Put V1 failed: %v", err)
	}
	if e1.Hash != md5Hex(payloadV1) || e1.Size != int64(len(payloadV1)) {
		t.Fatalf("unexpected V1 entry: %+v", e1)
	}

	// Overwrite with V2 via non-seekable reader with unknown size (-1).
	e2, err := c.Put(ctx, "sync/doc.bin", io.NopCloser(bytes.NewReader(payloadV2)), -1, time.Now())
	if err != nil {
		t.Fatalf("Put V2 overwrite failed: %v", err)
	}
	if e2.Hash != md5Hex(payloadV2) || e2.Size != int64(len(payloadV2)) {
		t.Fatalf("unexpected V2 entry: %+v", e2)
	}

	mu.Lock()
	defer mu.Unlock()
	if !bytes.Equal(stored["/sync/doc.bin"], payloadV2) {
		t.Fatal("overwritten file content mismatch")
	}
	for _, rt := range rtypes {
		if rt != "3" {
			t.Fatalf("expected all precreate/create rtype=3 for overwrite, got %v", rtypes)
		}
	}
}

func TestOpen200OKFallbackAndAuthRefresh(t *testing.T) {
	t.Parallel()

	content := []byte("abcdefghijklmnopqrstuvwxyz")
	var refreshed atomic.Bool

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshed.Store(true)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "dl-fresh-tok",
			"refresh_token": "dl-rt-2",
			"expires_in":    3600,
		})
	}))
	defer oauthSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/rest/2.0/xpan/file" && r.URL.Query().Get("method") == "list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno": 0,
				"list": []map[string]any{
					{
						"fs_id":           9001,
						"path":            "/alpha.txt",
						"server_filename": "alpha.txt",
						"size":            len(content),
						"isdir":           0,
					},
				},
			})
		case r.URL.Path == "/rest/2.0/xpan/multimedia":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno": 0,
				"list": []map[string]any{
					{
						"fs_id": 9001,
						"dlink": fmt.Sprintf("http://%s/dlink-200", r.Host),
					},
				},
			})
		case r.URL.Path == "/dlink-200":
			if r.URL.Query().Get("access_token") != "dl-fresh-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			// Intentionally return 200 OK ignoring Range to verify client skips offset bytes.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(content)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	c, err := NewClient(provider.BaiduPanOptions{
		ClientID:     "cid",
		ClientSecret: "csec",
		AccessToken:  "dl-stale-tok",
		RefreshToken: "dl-rt-1",
		APIBaseURL:   apiSrv.URL,
		OAuthBaseURL: oauthSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	rc, err := c.Open(context.Background(), "alpha.txt", 5)
	if err != nil {
		t.Fatalf("Open with 401 refresh + 200 OK skip failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()

	if !refreshed.Load() {
		t.Fatal("expected OAuth refresh on 401 from dlink")
	}
	if string(got) != "fghijklmnopqrstuvwxyz" {
		t.Fatalf("got %q, want %q", string(got), "fghijklmnopqrstuvwxyz")
	}
}

func TestPutZeroByteFileAndUploadIDExpiredRecovery(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		precreateCount int
		sliceUploaded  int
		createCount    int
	)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("method") {
		case "precreate":
			_ = r.ParseForm()
			mu.Lock()
			precreateCount++
			n := precreateCount
			mu.Unlock()
			if r.FormValue("size") == "0" {
				// 0-byte file: return_type=1 with empty block_list -> direct create.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errno":       0,
					"return_type": 1,
					"path":        r.FormValue("path"),
					"uploadid":    "zero-up-id",
					"block_list":  []int{},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno":       0,
				"return_type": 1,
				"path":        r.FormValue("path"),
				"uploadid":    fmt.Sprintf("up-%d", n),
				"block_list":  []int{0},
			})
		case "upload":
			uid := r.URL.Query().Get("uploadid")
			if uid == "up-1" {
				// Simulate expired uploadid on first try for non-empty file!
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error_code": 31363,
					"error_msg":  "uploadid expired",
				})
				return
			}
			mu.Lock()
			sliceUploaded++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"md5": "ok"})
		case "create":
			_ = r.ParseForm()
			mu.Lock()
			createCount++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno": 0,
				"fs_id": 900 + createCount,
				"path":  r.FormValue("path"),
				"size":  0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken:   "tok",
		APIBaseURL:    apiSrv.URL,
		UploadBaseURL: apiSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	// 1. Baidu Netdisk does not allow empty files; the error must be explicit.
	if _, err := c.Put(context.Background(), "empty.txt", bytes.NewReader(nil), 0, time.Now()); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for 0-byte Put, got %v", err)
	}

	// 2. Non-empty upload whose first uploadid ("up-2") expires -> recovers with "up-3".
	data := []byte("hello world recovery")
	recEntry, err := c.Put(context.Background(), "recover.txt", bytes.NewReader(data), int64(len(data)), time.Now())
	if err != nil {
		t.Fatalf("uploadid recovery Put failed: %v", err)
	}
	if recEntry.Size != int64(len(data)) || recEntry.Hash != md5Hex(data) {
		t.Fatalf("unexpected recovered entry: %+v", recEntry)
	}
	mu.Lock()
	if precreateCount != 2 || sliceUploaded != 1 || createCount != 1 {
		mu.Unlock()
		t.Fatalf("unexpected call counts: precreate=%d slice=%d create=%d", precreateCount, sliceUploaded, createCount)
	}
	mu.Unlock()
}

func TestOpenOfficialRedirectRangeAndCrackMode(t *testing.T) {
	t.Parallel()

	content := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")

	// CDN server that verifies UA and Range survived 302 redirect!
	var (
		cdnMu    sync.Mutex
		cdnUAs   []string
		cdnRange []string
	)
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnMu.Lock()
		cdnUAs = append(cdnUAs, r.Header.Get("User-Agent"))
		cdnRange = append(cdnRange, r.Header.Get("Range"))
		cdnMu.Unlock()

		if r.Header.Get("User-Agent") != DefaultOfficialDownloadUA {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			startStr := strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-")
			start, _ := strconv.Atoi(startStr)
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(content[start:])
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
	}))
	defer cdnSrv.Close()

	// Main API server serving list, filemetas, dlink (302 -> CDN), and crack PCS download.
	var crackUA atomic.Value
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/rest/2.0/xpan/file" && r.URL.Query().Get("method") == "list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno": 0,
				"list": []map[string]any{
					{
						"fs_id":           424242,
						"path":            "/hello.txt",
						"server_filename": "hello.txt",
						"size":            len(content),
						"isdir":           0,
						"server_mtime":    1710000000,
					},
				},
			})
		case r.URL.Path == "/rest/2.0/xpan/multimedia" && r.URL.Query().Get("method") == "filemetas":
			if r.URL.Query().Get("fsids") != "[424242]" || r.URL.Query().Get("dlink") != "1" {
				t.Errorf("unexpected filemetas query: %v", r.URL.Query())
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errno": 0,
				"list": []map[string]any{
					{
						"fs_id": 424242,
						"size":  len(content),
						"md5":   strings.ToUpper(md5Hex(content)),
						"dlink": fmt.Sprintf("http://%s/file/dlink?fid=424242", r.Host),
					},
				},
			})
		case r.URL.Path == "/file/dlink":
			if r.URL.Query().Get("access_token") != "tok-official" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("User-Agent") != DefaultOfficialDownloadUA {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			http.Redirect(w, r, cdnSrv.URL+"/actual-file", http.StatusFound)
		case r.URL.Path == "/rest/2.0/pcs/file" && r.URL.Query().Get("method") == "download":
			crackUA.Store(r.Header.Get("User-Agent"))
			if r.URL.Query().Get("path") != "/hello.txt" || r.URL.Query().Get("access_token") != "tok-crack" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
				startStr := strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-")
				start, _ := strconv.Atoi(startStr)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(content[start:])
				return
			}
			_, _ = w.Write(content)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	// 1. Official mode: full download + offset download via 302 redirect.
	cOff, err := NewClient(provider.BaiduPanOptions{
		AccessToken: "tok-official",
		DownloadAPI: DownloadAPIOfficial,
		APIBaseURL:  apiSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient official: %v", err)
	}
	defer cOff.Close()

	rc, err := cOff.Open(context.Background(), "hello.txt", 0)
	if err != nil {
		t.Fatalf("Open official offset=0 failed: %v", err)
	}
	gotAll, _ := io.ReadAll(rc)
	_ = rc.Close()
	if dl, ok := rc.(*provider.BaiduPanDownload); !ok || dl.RemoteID != "424242" || dl.MD5 != md5Hex(content) {
		t.Fatalf("official download metadata = %+v", rc)
	}
	if !bytes.Equal(gotAll, content) {
		t.Fatalf("official full read = %q, want %q", gotAll, content)
	}

	rcOff, err := cOff.Open(context.Background(), "hello.txt", 10)
	if err != nil {
		t.Fatalf("Open official offset=10 failed: %v", err)
	}
	gotSlice, _ := io.ReadAll(rcOff)
	_ = rcOff.Close()
	if !bytes.Equal(gotSlice, content[10:]) {
		t.Fatalf("official offset=10 read = %q, want %q", gotSlice, content[10:])
	}

	cdnMu.Lock()
	if len(cdnUAs) != 2 || cdnUAs[0] != DefaultOfficialDownloadUA || cdnUAs[1] != DefaultOfficialDownloadUA {
		cdnMu.Unlock()
		t.Fatalf("CDN UA not preserved across 302 redirect: %v", cdnUAs)
	}
	if cdnRange[0] != "" || cdnRange[1] != "bytes=10-" {
		cdnMu.Unlock()
		t.Fatalf("CDN Range not preserved across 302 redirect: %v", cdnRange)
	}
	cdnMu.Unlock()

	// 2. Crack mode with CustomCrackUA and offset.
	cCrack, err := NewClient(provider.BaiduPanOptions{
		AccessToken:   "tok-crack",
		DownloadAPI:   DownloadAPICrack,
		CustomCrackUA: "netdisk;custom-test",
		APIBaseURL:    apiSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient crack: %v", err)
	}
	defer cCrack.Close()

	rcCrack, err := cCrack.Open(context.Background(), "hello.txt", 16)
	if err != nil {
		t.Fatalf("Open crack offset=16 failed: %v", err)
	}
	gotCrack, _ := io.ReadAll(rcCrack)
	_ = rcCrack.Close()
	if !bytes.Equal(gotCrack, content[16:]) {
		t.Fatalf("crack offset=16 read = %q, want %q", gotCrack, content[16:])
	}
	if crackUA.Load() != "netdisk;custom-test" {
		t.Fatalf("crack UA = %v, want netdisk;custom-test", crackUA.Load())
	}
}

func TestOpenOfficialRejectsMismatchedFileMetas(t *testing.T) {
	t.Parallel()

	content := []byte("0123456789")
	for _, tc := range []struct {
		name string
		fsID int64
		size int
	}{
		{"different file id", 999999, len(content)},
		{"different size", 424242, len(content) + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var downloads atomic.Int32
			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/rest/2.0/xpan/file" && r.URL.Query().Get("method") == "list":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"errno": 0,
						"list": []map[string]any{{
							"fs_id":           424242,
							"path":            "/hello.txt",
							"server_filename": "hello.txt",
							"size":            len(content),
							"isdir":           0,
							"server_mtime":    1710000000,
						}},
					})
				case r.URL.Path == "/rest/2.0/xpan/multimedia" && r.URL.Query().Get("method") == "filemetas":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"errno": 0,
						"list": []map[string]any{{
							"fs_id": tc.fsID,
							"size":  tc.size,
							"md5":   md5Hex(content),
							"dlink": fmt.Sprintf("http://%s/file/dlink", r.Host),
						}},
					})
				case r.URL.Path == "/file/dlink":
					downloads.Add(1)
					_, _ = w.Write(content)
				default:
					http.NotFound(w, r)
				}
			}))
			defer apiSrv.Close()

			c, err := NewClient(provider.BaiduPanOptions{
				AccessToken: "tok",
				DownloadAPI: DownloadAPIOfficial,
				APIBaseURL:  apiSrv.URL,
			})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			defer c.Close()

			rc, err := c.Open(context.Background(), "hello.txt", 0)
			if !errors.Is(err, provider.ErrRemoteChanged) {
				if rc != nil {
					_ = rc.Close()
				}
				t.Fatalf("Open error = %v, want ErrRemoteChanged", err)
			}
			if got := downloads.Load(); got != 0 {
				t.Fatalf("download requests = %d, want 0", got)
			}
		})
	}
}

func TestMoveRenameAndDelete(t *testing.T) {
	t.Parallel()

	type opRecord struct {
		opera    string
		async    string
		ondup    string
		filelist string
	}

	var (
		mu       sync.Mutex
		ops      []opRecord
		files    = map[string]bool{"/work/a.txt": true, "/work/sub/keep.txt": true}
		listHits int
	)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Query().Get("method") {
		case "list":
			listHits++
			dir := r.URL.Query().Get("dir")
			var items []map[string]any
			var paths []string
			for p := range files {
				paths = append(paths, p)
			}
			sort.Strings(paths)
			for i, p := range paths {
				if stdpath.Dir(p) == dir {
					items = append(items, map[string]any{
						"fs_id":           100 + i,
						"path":            p,
						"server_filename": stdpath.Base(p),
						"size":            12,
						"isdir":           0,
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": items})
		case "filemanager":
			_ = r.ParseForm()
			opera := r.URL.Query().Get("opera")
			rec := opRecord{
				opera:    opera,
				async:    r.FormValue("async"),
				ondup:    r.FormValue("ondup"),
				filelist: r.FormValue("filelist"),
			}
			ops = append(ops, rec)

			switch opera {
			case "rename":
				var req []map[string]string
				_ = json.Unmarshal([]byte(rec.filelist), &req)
				oldP := req[0]["path"]
				newP := stdpath.Join(stdpath.Dir(oldP), req[0]["newname"])
				delete(files, oldP)
				files[newP] = true
				_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "info": []any{}})
			case "move":
				var req []map[string]string
				_ = json.Unmarshal([]byte(rec.filelist), &req)
				oldP := req[0]["path"]
				newP := stdpath.Join(req[0]["dest"], req[0]["newname"])
				delete(files, oldP)
				files[newP] = true
				_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "info": []any{}})
			case "delete":
				var req []string
				_ = json.Unmarshal([]byte(rec.filelist), &req)
				if !files[req[0]] {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"errno": 12,
						"info": []map[string]any{
							{"errno": -9, "path": req[0]},
						},
					})
					return
				}
				delete(files, req[0])
				_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "info": []any{}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken: "tok",
		RootPath:    "/work",
		APIBaseURL:  apiSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	// Warm cache.
	if _, err := c.Stat(context.Background(), "a.txt"); err != nil {
		t.Fatalf("Stat a.txt: %v", err)
	}

	// 1. Same-directory rename -> opera=rename.
	if err := c.Move(context.Background(), "a.txt", "b.txt"); err != nil {
		t.Fatalf("Move rename failed: %v", err)
	}
	if _, err := c.Stat(context.Background(), "b.txt"); err != nil {
		t.Fatalf("Stat b.txt after rename failed: %v", err)
	}

	// 2. Cross-directory move + rename -> opera=move.
	if err := c.Move(context.Background(), "b.txt", "sub/c.txt"); err != nil {
		t.Fatalf("Move cross-dir failed: %v", err)
	}
	if _, err := c.Stat(context.Background(), "sub/c.txt"); err != nil {
		t.Fatalf("Stat sub/c.txt after move failed: %v", err)
	}

	// 3. Delete existing -> success; delete missing -> ErrNotFound (from errno=12 + info errno=-9).
	if err := c.Delete(context.Background(), "sub/c.txt"); err != nil {
		t.Fatalf("Delete sub/c.txt failed: %v", err)
	}
	if err := c.Delete(context.Background(), "sub/c.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting missing file, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(ops) != 4 {
		t.Fatalf("expected 4 filemanager ops, got %d: %+v", len(ops), ops)
	}
	if ops[0].opera != "rename" || !strings.Contains(ops[0].filelist, `"newname":"b.txt"`) {
		t.Fatalf("unexpected op[0] rename: %+v", ops[0])
	}
	if ops[1].opera != "move" || ops[1].ondup != "fail" || !strings.Contains(ops[1].filelist, `"dest":"/work/sub"`) || !strings.Contains(ops[1].filelist, `"newname":"c.txt"`) {
		t.Fatalf("unexpected op[1] move: %+v", ops[1])
	}
	if ops[2].opera != "delete" || ops[2].async != "0" || ops[2].filelist != `["/work/sub/c.txt"]` {
		t.Fatalf("unexpected op[2] delete: %+v", ops[2])
	}
}

func TestErrorClassificationAndPacerRateLimit(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		status     int
		retryAfter string
		body       string
		check      func(t *testing.T, err error, pacer *provider.AdaptivePacer)
	}{
		{
			name:   "errno -6 auth expired",
			status: http.StatusOK,
			body:   `{"errno":-6,"errmsg":"auth failed"}`,
			check: func(t *testing.T, err error, _ *provider.AdaptivePacer) {
				if !errors.Is(err, provider.ErrAuthExpired) {
					t.Fatalf("got %v, want ErrAuthExpired", err)
				}
			},
		},
		{
			name:   "errno 111 auth expired",
			status: http.StatusOK,
			body:   `{"errno":111,"errmsg":"access token expired"}`,
			check: func(t *testing.T, err error, _ *provider.AdaptivePacer) {
				if !errors.Is(err, provider.ErrAuthExpired) {
					t.Fatalf("got %v, want ErrAuthExpired", err)
				}
			},
		},
		{
			name:   "errno 31024 auth expired",
			status: http.StatusOK,
			body:   `{"errno":31024,"errmsg":"no permission"}`,
			check: func(t *testing.T, err error, _ *provider.AdaptivePacer) {
				if !errors.Is(err, provider.ErrAuthExpired) {
					t.Fatalf("got %v, want ErrAuthExpired", err)
				}
			},
		},
		{
			name:   "http 401 auth expired",
			status: http.StatusUnauthorized,
			body:   `unauthorized`,
			check: func(t *testing.T, err error, _ *provider.AdaptivePacer) {
				if !errors.Is(err, provider.ErrAuthExpired) {
					t.Fatalf("got %v, want ErrAuthExpired", err)
				}
			},
		},
		{
			name:       "errno 31034 rate limited",
			status:     http.StatusOK,
			retryAfter: "7",
			body:       `{"errno":31034,"errmsg":"hit frequency limit"}`,
			check: func(t *testing.T, err error, pacer *provider.AdaptivePacer) {
				var rl *provider.RateLimitError
				if !errors.As(err, &rl) || !errors.Is(err, provider.ErrRateLimited) {
					t.Fatalf("got %v, want RateLimitError", err)
				}
				if rl.RetryAfter != 7*time.Second {
					t.Fatalf("RetryAfter = %v, want 7s", rl.RetryAfter)
				}
				if pacer.ConsecutiveRateLimits() != 1 {
					t.Fatalf("pacer ConsecutiveRateLimits = %d, want 1", pacer.ConsecutiveRateLimits())
				}
			},
		},
		{
			name:   "errno 31360 rate limited",
			status: http.StatusOK,
			body:   `{"errno":31360,"errmsg":"rate limit"}`,
			check: func(t *testing.T, err error, pacer *provider.AdaptivePacer) {
				if !errors.Is(err, provider.ErrRateLimited) {
					t.Fatalf("got %v, want ErrRateLimited", err)
				}
				if pacer.ConsecutiveRateLimits() != 1 {
					t.Fatalf("pacer ConsecutiveRateLimits = %d, want 1", pacer.ConsecutiveRateLimits())
				}
			},
		},
		{
			name:       "http 429 rate limited",
			status:     http.StatusTooManyRequests,
			retryAfter: "3",
			body:       `too many requests`,
			check: func(t *testing.T, err error, pacer *provider.AdaptivePacer) {
				var rl *provider.RateLimitError
				if !errors.As(err, &rl) || rl.RetryAfter != 3*time.Second {
					t.Fatalf("got %v, want RateLimitError(3s)", err)
				}
				if pacer.ConsecutiveRateLimits() != 1 {
					t.Fatalf("pacer ConsecutiveRateLimits = %d, want 1", pacer.ConsecutiveRateLimits())
				}
			},
		},
		{
			name:   "errno -9 not found",
			status: http.StatusOK,
			body:   `{"errno":-9,"errmsg":"file not exist"}`,
			check: func(t *testing.T, err error, _ *provider.AdaptivePacer) {
				if !errors.Is(err, provider.ErrNotFound) {
					t.Fatalf("got %v, want ErrNotFound", err)
				}
			},
		},
		{
			name:   "errno 31066 not found",
			status: http.StatusOK,
			body:   `{"errno":31066,"errmsg":"file does not exist"}`,
			check: func(t *testing.T, err error, _ *provider.AdaptivePacer) {
				if !errors.Is(err, provider.ErrNotFound) {
					t.Fatalf("got %v, want ErrNotFound", err)
				}
			},
		},
		{
			name:   "http 404 not found",
			status: http.StatusNotFound,
			body:   `not found`,
			check: func(t *testing.T, err error, _ *provider.AdaptivePacer) {
				if !errors.Is(err, provider.ErrNotFound) {
					t.Fatalf("got %v, want ErrNotFound", err)
				}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			pacer := provider.NewAdaptivePacer(100, 0)
			c, err := NewClient(provider.BaiduPanOptions{
				AccessToken: "static-tok",
				APIBaseURL:  srv.URL,
				Pacer:       pacer,
			})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			defer c.Close()

			_, err = c.List(context.Background(), "")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			tc.check(t, err, pacer)
		})
	}
}

func TestListDirPageTimeoutResetsPerPage(t *testing.T) {
	t.Parallel()

	const pageSize = DefaultListLimit
	const total = pageSize + 5
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/2.0/xpan/file" || r.URL.Query().Get("method") != "list" {
			http.NotFound(w, r)
			return
		}
		// Each page takes longer than half the per-page timeout, so the whole
		// listing exceeds one timeout even though every page is within it.
		time.Sleep(70 * time.Millisecond)
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		end := start + limit
		if end > total {
			end = total
		}
		items := make([]map[string]any, 0, end-start)
		for i := start; i < end; i++ {
			items = append(items, map[string]any{
				"fs_id":           20000 + i,
				"path":            fmt.Sprintf("/big/dir-%05d", i),
				"server_filename": fmt.Sprintf("dir-%05d", i),
				"isdir":           1,
				"server_mtime":    1700000000,
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": items})
	}))
	defer srv.Close()

	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken: "tok",
		RootPath:    "/big",
		APIBaseURL:  srv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()
	c.listPageTimeout = 100 * time.Millisecond

	entries, err := c.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List failed across multiple pages: %v", err)
	}
	if len(entries) != total {
		t.Fatalf("List len = %d, want %d", len(entries), total)
	}
}

func TestListDirSinglePageTimeoutFails(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": []any{}})
	}))
	defer srv.Close()

	c, err := NewClient(provider.BaiduPanOptions{
		AccessToken: "tok",
		RootPath:    "/big",
		APIBaseURL:  srv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()
	c.listPageTimeout = 40 * time.Millisecond

	_, err = c.List(context.Background(), "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("List error = %v, want context.DeadlineExceeded", err)
	}
}
