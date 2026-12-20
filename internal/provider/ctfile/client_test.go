package ctfile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const testSession = "mock-ctfile-session"

func controlRequest(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var req map[string]any
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.Method != http.MethodPost || req["session"] != testSession {
		t.Errorf("unexpected OpenAPI request %s %s: %v (%v)", r.Method, r.URL.Path, req, err)
	}
	return req
}

func newTestClient(t *testing.T, handler http.HandlerFunc, options provider.CtFileOptions) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	options.Session, options.APIBaseURL = testSession, server.URL+"/v1"
	options.HTTPClient = server.Client()
	if options.RateLimitQPS <= 0 {
		options.RateLimitQPS = 1000
	}
	c, err := NewClient(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestListPrivateRootAndDownloadRange(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/download" {
			if r.Method != http.MethodGet || r.Header.Get("Range") != "bytes=2-" || r.URL.Query().Get("key") != "signed" || r.Header.Get("Authorization") != "" {
				t.Errorf("unexpected download request %s %s %v", r.Method, r.URL, r.Header)
			}
			w.Header().Set("Content-Range", "bytes 2-4/5")
			w.WriteHeader(http.StatusPartialContent)
			fmt.Fprint(w, "llo")
			return
		}
		req := controlRequest(t, r)
		if strings.HasSuffix(r.URL.Path, "/list") && req["folder_id"] != "d88" {
			t.Errorf("wrong private root: %v", req)
		}
		switch r.URL.Path {
		case "/v1/user/info/profile":
			fmt.Fprint(w, `{"code":"200","userid":123}`)
		case "/v1/private/folder/list":
			fmt.Fprint(w, `{"code":200,"results":[{"key":"d9","name":"资料"}]}`)
		case "/v1/private/file/list":
			switch req["start"] {
			case float64(0):
				fmt.Fprint(w, `{"code":200,"num":2,"results":[{"key":"d9","name":"资料"},{"key":"f12","name":"报告.txt","size":"5","date":"2026-01-01 08:00:00","checksum":"5d41402abc4b2a76b9719d911017c592-5"}]}`)
			case float64(2):
				fmt.Fprint(w, `{"code":200,"num":1,"results":[{"key":64,"name":"next","size":1,"date":1767225600}]}`)
			case float64(3):
				fmt.Fprint(w, `{"code":200,"num":0,"results":[]}`)
			default:
				t.Errorf("unexpected offset: %v", req)
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/v1/private/file/fetch_url":
			switch req["file_id"] {
			case "12":
				fmt.Fprint(w, `{"code":400,"message":"需要带前缀的文件 ID"}`)
			case "f12":
				fmt.Fprintf(w, `{"code":200,"download_url":%q}`, "http://"+r.Host+"/download?key=signed")
			default:
				t.Errorf("unexpected file id: %v", req)
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}, provider.CtFileOptions{CloudType: "private", RootFolderID: "88"})
	ctx := context.Background()
	if err := c.TestConnection(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := c.List(ctx, "/")
	if err != nil || len(entries) != 3 {
		t.Fatalf("list: %+v, %v", entries, err)
	}
	file := entries[1]
	if file.RemoteID != "f12" || file.ParentID != "d88" || file.RelPath != "报告.txt" || file.Size != 5 ||
		file.HashAlgo != provider.HashMD5 || file.Hash != "5d41402abc4b2a76b9719d911017c592" ||
		!file.ModTime.Equal(time.Unix(1767225600, 0)) || !entries[2].ModTime.Equal(file.ModTime) {
		t.Fatalf("unexpected metadata %+v / %+v", file, entries[2])
	}
	if _, err := c.Stat(ctx, "missing"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("missing file: %v", err)
	}
	read, err := c.Open(ctx, "报告.txt", 2)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	data, err := io.ReadAll(read)
	if err != nil || string(data) != "llo" {
		t.Fatalf("read: %q %v", data, err)
	}
}

func TestRejectIncompleteDirectoryListing(t *testing.T) {
	var offsets []any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		req := controlRequest(t, r)
		switch r.URL.Path {
		case "/v1/public/folder/list":
			fmt.Fprint(w, `{"code":200,"results":[]}`)
		case "/v1/public/file/list":
			offsets = append(offsets, req["start"])
			fmt.Fprint(w, `{"code":200,"results":[{"key":"f1","name":"x","size":0}]}`)
		}
	}, provider.CtFileOptions{})
	if entries, err := c.List(context.Background(), ""); err == nil || entries != nil {
		t.Fatalf("partial listing accepted: %+v %v", entries, err)
	}
	if !reflect.DeepEqual(offsets, []any{float64(0), float64(1)}) {
		t.Fatalf("wrong offsets: %v", offsets)
	}
}

func TestControlErrorsAndSessionRedirect(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       error
	}{
		{"expired", `{"code":401,"message":"` + testSession + `"}`, 200, provider.ErrAuthExpired},
		{"expired forbidden", `{"code":403,"message":"Session invalid"}`, 200, provider.ErrAuthExpired},
		{"expired bad request", `{"code":400,"message":"登录已过期"}`, 200, provider.ErrAuthExpired},
		{"rate limit", `{"code":429}`, 200, provider.ErrRateLimited},
		{"redirect", "", 307, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/user/info/profile" {
					t.Errorf("unexpected request to %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				controlRequest(t, r)
				w.Header().Set("Location", "/redirected")
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}, provider.CtFileOptions{})
			err := c.TestConnection(context.Background())
			if err == nil || strings.Contains(err.Error(), testSession) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("wrong error: %v", err)
			}
			if tc.want == provider.ErrRateLimited {
				var limited *provider.RateLimitError
				if !errors.As(err, &limited) || limited.RetryAfter != 5*time.Second {
					t.Fatalf("Retry-After was not parsed: %v", err)
				}
			}
		})
	}
}

func TestDefaultPacerAndCapabilities(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":200}`)
	}))
	defer server.Close()

	for _, tc := range []struct{ qps, want float64 }{
		{qps: 0, want: provider.DefaultCapabilities(provider.DriverCtFile).DefaultQPS},
		{qps: 1.25, want: 1.25},
	} {
		client, err := NewClient(provider.CtFileOptions{
			Session: testSession, APIBaseURL: server.URL + "/v1", HTTPClient: server.Client(), RateLimitQPS: tc.qps,
		})
		if err != nil {
			t.Fatal(err)
		}
		if client.Pacer() == nil || client.Pacer().BaseQPS() != tc.want {
			t.Fatalf("configured %v: default client pacer QPS = %v, want %v", tc.qps, client.Pacer(), tc.want)
		}
		if got := client.Capabilities().DefaultQPS; got != tc.want {
			t.Fatalf("configured %v: capability QPS = %v, want %v", tc.qps, got, tc.want)
		}
		_ = client.Close()
	}

	shared := provider.NewAdaptivePacer(2.5, 4)
	client, err := NewClient(provider.CtFileOptions{
		Session: testSession, APIBaseURL: server.URL + "/v1", HTTPClient: server.Client(), Pacer: shared,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if client.Pacer() != shared || client.Capabilities().DefaultQPS != 2.5 {
		t.Fatalf("shared pacer was replaced or capability QPS is stale: %v %+v", client.Pacer(), client.Capabilities())
	}
}

func TestCtFileCacheDrainAndPrepareUploadFastPath(t *testing.T) {
	var folderLists, fileLists int
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/public/folder/list":
			folderLists++
			// Trailing whitespace verifies decodeResponse drains resp.Body for keep-alive.
			fmt.Fprint(w, `{"code":200,"results":[{"key":"d9","name":"docs"}]}   `+"\n")
		case "/v1/public/file/list":
			fileLists++
			req := controlRequest(t, r)
			if req["start"] == float64(0) && req["folder_id"] == "d9" {
				fmt.Fprint(w, `{"code":200,"results":[{"key":"f1","name":"a.txt","size":1}]}`+"\n")
				return
			}
			fmt.Fprint(w, `{"code":200,"results":[]}`+"\n")
		case "/v1/user/info/profile":
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"code":429}`+strings.Repeat(" ", 1024))
		default:
			http.NotFound(w, r)
		}
	}, provider.CtFileOptions{})
	if c.ownsHTTP {
		t.Fatal("ownsHTTP should be false when custom HTTPClient is provided")
	}

	ctx := context.Background()
	if _, err := c.List(ctx, "docs"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(ctx, "docs"); err != nil {
		t.Fatal(err)
	}
	if folderLists != 2 || fileLists != 2 {
		t.Fatalf("expected cached second List(docs), got folderLists=%d fileLists=%d", folderLists, fileLists)
	}

	// FreshMetadataRequired must bypass cache.
	if _, err := c.List(provider.WithFreshMetadata(ctx), "docs"); err != nil {
		t.Fatal(err)
	}
	if folderLists != 4 {
		t.Fatalf("fresh List(docs) did not bypass cache: folderLists=%d, want 4", folderLists)
	}

	// 429 feeds RecordRateLimit once without double counting.
	err := c.TestConnection(ctx)
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	c.Pacer().RecordRateLimit(err)
	if n := c.Pacer().ConsecutiveRateLimits(); n != 1 {
		t.Fatalf("ConsecutiveRateLimits = %d, want 1", n)
	}

	// Non-seekable stream <= 4 MiB buffers in memory and skips second MD5 verification.
	src, size, digest, verify, _, cleanup, err := prepareUpload(ctx, io.NopCloser(strings.NewReader("hello")), -1)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if verify {
		t.Fatal("expected verifyDigest=false for private in-memory buffer")
	}
	if size != 5 || digest == "" {
		t.Fatalf("unexpected prepareUpload result: size=%d digest=%q", size, digest)
	}
	data, _ := io.ReadAll(src)
	if string(data) != "hello" {
		t.Fatalf("buffered data = %q, want hello", data)
	}
}
