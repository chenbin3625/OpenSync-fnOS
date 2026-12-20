package quark

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type delayRoundTripper struct {
	base  http.RoundTripper
	delay time.Duration
	match func(*http.Request) bool
}

func (d delayRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if d.match(req) {
		time.Sleep(d.delay)
	}
	return d.base.RoundTrip(req)
}

func TestQuarkStreamClientDisablesHTTPTimeout(t *testing.T) {
	mock := newTestQuarkServer(t)
	fid := mock.addFile(RootFID, "slow.bin", []byte("hello-stream-world"), 0)

	shortTimeoutHTTP := &http.Client{
		Timeout: 35 * time.Millisecond,
		Transport: delayRoundTripper{
			base:  http.DefaultTransport,
			delay: 100 * time.Millisecond,
			match: func(req *http.Request) bool {
				return strings.Contains(req.URL.Path, "/download/") || strings.Contains(req.URL.Path, "/oss/")
			},
		},
	}
	client, err := NewClient(Config{
		BaseURL:      mock.server.URL,
		Cookie:       "__puus=ok",
		HTTPClient:   shortTimeoutHTTP,
		RateLimitQPS: 1000,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if client.httpClient.Timeout != 35*time.Millisecond {
		t.Fatalf("api httpClient.Timeout mutated: %v", client.httpClient.Timeout)
	}
	if client.streamClient.Timeout != 0 {
		t.Fatalf("streamClient.Timeout = %v, want 0", client.streamClient.Timeout)
	}

	rc, err := client.Download(context.Background(), fid, 0)
	if err != nil {
		t.Fatalf("Download aborted despite streamClient Timeout=0: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(got) != "hello-stream-world" {
		t.Fatalf("Download body=%q err=%v", got, err)
	}

	payload := []byte("slow-oss-upload-payload")
	if _, err := client.Upload(context.Background(), RootFID, "up.bin", bytes.NewReader(payload), int64(len(payload)), time.Now()); err != nil {
		t.Fatalf("Upload aborted despite streamClient Timeout=0: %v", err)
	}
}

func TestQuarkBatchMoveValidationMkdirAndGrouping(t *testing.T) {
	ctx := provider.WithFreshMetadata(context.Background())
	mock := newTestQuarkServer(t)
	srcA := mock.addDir(RootFID, "srcA")
	srcB := mock.addDir(RootFID, "srcB")
	mock.addFile(srcA, "a.txt", []byte("a"), 0)
	mock.addFile(srcB, "b.txt", []byte("b"), 0)
	mock.addFile(srcA, "ren.txt", []byte("r"), 0)
	client := mock.newClient()

	entryA, err := client.Stat(ctx, "srcA/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	entryB, err := client.Stat(ctx, "srcB/b.txt")
	if err != nil {
		t.Fatal(err)
	}
	entryRen, err := client.Stat(ctx, "srcA/ren.txt")
	if err != nil {
		t.Fatal(err)
	}

	results := client.BatchMoveIfUnchanged(ctx, []provider.BatchMoveRequest{
		{Src: "srcA/ren.txt", Dst: "dstNew/renamed.txt", Expected: entryRen},
		{Src: "srcA/a.txt", Dst: "dstNew/a.txt", Expected: entryA},
		{Src: "srcB/b.txt", Dst: "dstNew/b.txt", Expected: entryB},
	})
	if !errors.Is(results[0].Err, provider.ErrUnsupported) {
		t.Fatalf("non-batchable move err = %v, want ErrUnsupported", results[0].Err)
	}
	if results[1].Err != nil || results[2].Err != nil {
		t.Fatalf("expected batchable moves to succeed, got %+v", results)
	}
	if results[1].Entry.ParentID == "" || results[1].Entry.ParentID != results[2].Entry.ParentID {
		t.Fatalf("expected both moves in same newly-created parent: %+v", results)
	}
	if got := mock.moveCalls.Load(); got != 1 {
		t.Fatalf("moveCalls = %d, want 1 grouped submission by dstParent", got)
	}
}

func TestQuarkVerifyRootFetchesSingleItemPage(t *testing.T) {
	var sortCalls atomic.Int32
	var seenSize atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/clouddrive/member":
			writeTestJSON(w, http.StatusOK, map[string]any{
				"status": 200, "code": 0, "data": map[string]any{"nickname": "tester"},
			})
		case "/1/clouddrive/file/sort":
			sortCalls.Add(1)
			seenSize.Store(r.URL.Query().Get("_size"))
			writeTestJSON(w, http.StatusOK, map[string]any{
				"status": 200, "code": 0,
				"data":     map[string]any{"list": []map[string]any{{"fid": "f1", "file_name": "one", "pdir_fid": "0", "file": true, "size": 1}}},
				"metadata": map[string]any{"_total": 500},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{BaseURL: srv.URL, Cookie: "__puus=ok", RateLimitQPS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.verifyRootFolder(context.Background()); err != nil {
		t.Fatalf("verifyRootFolder: %v", err)
	}
	if sortCalls.Load() != 1 || seenSize.Load() != "1" {
		t.Fatalf("verifyRootFolder calls=%d _size=%v, want 1 and \"1\"", sortCalls.Load(), seenSize.Load())
	}

	sortCalls.Store(0)
	seenSize.Store("")
	ucClient, err := NewClient(Config{Provider: ProviderUC, BaseURL: srv.URL, RootFolderID: "dir1", Cookie: "__puus=ok", RateLimitQPS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ucClient.VerifyAccount(context.Background()); err != nil {
		t.Fatalf("UC VerifyAccount: %v", err)
	}
	if sortCalls.Load() != 1 || seenSize.Load() != "1" {
		t.Fatalf("UC VerifyAccount calls=%d _size=%v, want 1 and \"1\"", sortCalls.Load(), seenSize.Load())
	}
}

func TestQuarkInline429ChecksComputedDelayAndTruncatesErrors(t *testing.T) {
	var attempts atomic.Int32
	longBody := strings.Repeat("X", 900)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1/clouddrive/member" {
			attempts.Add(1)
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(longBody))
	}))
	defer srv.Close()

	pacer := provider.NewAdaptivePacer(4.5, 0)
	c, err := NewClient(Config{
		BaseURL: srv.URL,
		Cookie:  "__puus=ok",
		Pacer:   pacer,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Capabilities().DefaultQPS; got != 4.5 {
		t.Fatalf("Capabilities().DefaultQPS = %v, want 4.5", got)
	}
	start := time.Now()
	_, err = c.fetchMember(context.Background())
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected immediate return without inline 30s sleep, attempts=%d", attempts.Load())
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("slept inline for %v", time.Since(start))
	}

	_, err = c.doJSON(context.Background(), http.MethodGet, "/1/clouddrive/boom", nil, nil)
	if err == nil || len(err.Error()) > 600 {
		t.Fatalf("expected truncated error snippet, got len=%d err=%v", len(err.Error()), err)
	}
}

func TestQuarkMoveRejectsSelfDescendantAndStagesCrossDirRename(t *testing.T) {
	ctx := context.Background()
	mock := newTestQuarkServer(t)
	dir := mock.addDir(RootFID, "folder")
	dst := mock.addDir(RootFID, "dst")
	f := mock.addFile(dir, "doc.txt", []byte("orig"), 0)
	mock.addFile(dst, "doc.txt", []byte("collide"), 0)
	client := mock.newClient()

	if err := client.Move(ctx, "folder", "folder/child"); err == nil {
		t.Fatal("expected error moving directory into its own descendant")
	}
	if err := client.Move(ctx, "folder/doc.txt", "dst/renamed.txt"); err != nil {
		t.Fatalf("staged cross-dir move+rename failed: %v", err)
	}
	mock.mu.Lock()
	node := mock.files[f]
	mock.mu.Unlock()
	if node.ParentFID != dst || node.Name != "renamed.txt" {
		t.Fatalf("unexpected node after move+rename: parent=%s name=%s", node.ParentFID, node.Name)
	}
}

func TestQuarkDownload416AtExactEOFAndDirCacheBounds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/clouddrive/file/download":
			writeTestJSON(w, http.StatusOK, map[string]any{
				"status": 200, "code": 0,
				"data": []map[string]any{{"fid": "f1", "file_name": "a.bin", "size": 10, "download_url": "http://" + r.Host + "/cdn/a.bin"}},
			})
		case "/cdn/a.bin":
			w.Header().Set("Content-Range", "bytes */10")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{BaseURL: srv.URL, Cookie: "__puus=ok", RateLimitQPS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	rc, total, err := c.openDownloadStream(context.Background(), "f1", 10, -1)
	if err != nil || total != 10 {
		t.Fatalf("416 at EOF: total=%d err=%v", total, err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || len(data) != 0 {
		t.Fatalf("416 at EOF body=%q err=%v", data, err)
	}

	// Dir cache eviction + fidParent index.
	dc := newDirListCache(time.Minute)
	dc.maxDirs = 3
	for i := 0; i < 6; i++ {
		dirID := "d" + strconv.Itoa(i)
		dc.set(dirID, []FileItem{{FID: "f" + strconv.Itoa(i), FileName: "n", PdirFID: dirID}}, dc.generation)
	}
	if len(dc.dirs) != 3 {
		t.Fatalf("dc.dirs len = %d, want 3", len(dc.dirs))
	}
	if len(dc.fidParent) != 3 {
		t.Fatalf("dc.fidParent len = %d, want 3", len(dc.fidParent))
	}

	// Context cancellation stops computeMD5AndSHA1Context.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := computeMD5AndSHA1Context(canceled, bytes.NewReader([]byte("abc"))); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
