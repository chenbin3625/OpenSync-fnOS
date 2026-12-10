package pan123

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
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestEndpointLimiterProtectsWriteEndpointsUnderDefaultGlobalQPS(t *testing.T) {
	el := newEndpointLimiter(3.0, openAPIDefaultQPS, 4.0, nil)
	if got := el.effectiveEndpointRate("/upload/v2/file/create"); got != 2.0 {
		t.Fatalf("write endpoint rate under default 3.0 global QPS = %v, want 2.0", got)
	}
	if got := el.effectiveEndpointRate("/api/v2/file/list"); got != 3.0 {
		t.Fatalf("list endpoint rate under default 3.0 global QPS = %v, want 3.0", got)
	}

	// Lower user QPS scales proportionally down.
	elSlow := newEndpointLimiter(1.5, openAPIDefaultQPS, 4.0, nil)
	if got := elSlow.effectiveEndpointRate("/upload/v2/file/create"); got != 1.0 {
		t.Fatalf("write endpoint rate under 1.5 global QPS = %v, want 1.0", got)
	}

	// High test override scales proportionally up.
	elFast := newEndpointLimiter(100, openAPIDefaultQPS, 4.0, nil)
	if got := elFast.effectiveEndpointRate("/upload/v2/file/create"); got < 50 {
		t.Fatalf("write endpoint rate under 100 global QPS = %v, want >= 50", got)
	}
}

func TestOpenAPIPreservesRetryAfterAndNotifiesSharedPacer(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "12")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":429,"message":"too many requests"}`))
	}))
	defer srv.Close()

	pacer := provider.NewAdaptivePacer(100, 4)
	client, err := NewClient(Options{
		Protocol:       ProtocolOpenAPI,
		AccessToken:    "tok",
		OpenAPIBaseURL: srv.URL,
		TPSLimit:       100,
		Pacer:          pacer,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = client.List(ctx, "")
	assertPan123RateLimit(t, err, 12*time.Second)
	if calls.Load() != 1 {
		t.Fatalf("expected 1 call before sleeping on 12s Retry-After, got %d", calls.Load())
	}
	if pacer.ConsecutiveRateLimits() < 1 {
		t.Fatalf("expected shared pacer to record 429 event")
	}
	if rem := pacer.CooldownRemaining(); rem < 10*time.Second {
		t.Fatalf("expected shared pacer cooldown >= 10s from Retry-After: 12, got %v", rem)
	}
}

func assertPan123RateLimit(t *testing.T, err error, after time.Duration) {
	t.Helper()
	var limit *provider.RateLimitError
	if !errors.As(err, &limit) || limit.RetryAfter != after || errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("error = %v, want rate limit with Retry-After %v", err, after)
	}
}

func TestAuthRateLimitPreservesRetryAfter(t *testing.T) {
	for _, protocol := range []string{ProtocolOpenAPI, ProtocolWeb} {
		for _, refresh := range []bool{false, true} {
			for _, status := range []int{http.StatusOK, http.StatusTooManyRequests} {
				t.Run(fmt.Sprintf("%s/refresh=%v/HTTP%d", protocol, refresh, status), func(t *testing.T) {
					var authCalls, accountCalls atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						switch r.URL.Path {
						case "/api/v1/access_token", webSignInPath:
							authCalls.Add(1)
							w.Header().Set("Retry-After", "11")
							w.WriteHeader(status)
							if status == http.StatusOK {
								_, _ = io.WriteString(w, `{"code":429,"message":"暂时无法发送短信验证码"}`)
							} else {
								_, _ = io.WriteString(w, "rate limited")
							}
						case "/api/v1/user/info", webUserInfoPath:
							accountCalls.Add(1)
							w.WriteHeader(http.StatusUnauthorized)
							_, _ = io.WriteString(w, `{"code":401,"message":"expired"}`)
						default:
							t.Errorf("unexpected route %s", r.URL.Path)
							http.NotFound(w, r)
						}
					}))
					defer srv.Close()
					pacer := provider.NewAdaptivePacer(100, 0)
					opts := Options{
						Protocol: protocol, ClientID: "fixture", ClientSecret: "fixture", Username: "fixture", Password: "fixture",
						OpenAPIBaseURL: srv.URL, WebLoginURL: srv.URL, WebAPIURL: srv.URL, TPSLimit: 100, Pacer: pacer,
					}
					if refresh {
						opts.AccessToken = "expired-fixture"
					}
					client, err := NewClient(opts)
					if err != nil {
						t.Fatal(err)
					}
					defer client.Close()
					_, _, err = client.VerifyAccount(t.Context())
					assertPan123RateLimit(t, err, 11*time.Second)
					wantAccount := int32(0)
					if refresh {
						wantAccount = 1
					}
					if authCalls.Load() != 1 || accountCalls.Load() != wantAccount || pacer.ConsecutiveRateLimits() != 1 || pacer.CooldownRemaining() < 10*time.Second {
						t.Fatalf("unexpected auth/account calls or cooldown: auth=%d account=%d cooldown=%v", authCalls.Load(), accountCalls.Load(), pacer.CooldownRemaining())
					}
				})
			}
		}
	}
}

func TestPan123DownloadRateLimit(t *testing.T) {
	for _, tc := range []struct{ protocol, limitedPath string }{
		{ProtocolOpenAPI, "/cdn"}, {ProtocolWeb, "/redirect"}, {ProtocolWeb, "/cdn"},
	} {
		t.Run(tc.protocol+tc.limitedPath, func(t *testing.T) {
			var limitedCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.limitedPath {
					limitedCalls.Add(1)
					w.Header().Set("Retry-After", "9")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				baseURL := "http://" + r.Host
				switch r.URL.Path {
				case "/api/v2/file/list":
					_, _ = io.WriteString(w, `{"code":0,"data":{"lastFileId":-1,"fileList":[{"fileId":1,"filename":"one.txt","size":4}]}}`)
				case webFileListPath:
					_, _ = io.WriteString(w, `{"code":0,"data":{"Next":"-1","Total":1,"InfoList":[{"FileId":1,"FileName":"one.txt","Size":4}]}}`)
				case "/api/v1/file/download_info":
					_, _ = fmt.Fprintf(w, `{"code":0,"data":{"downloadUrl":%q}}`, baseURL+"/cdn")
				case webDownloadInfoPath:
					_, _ = fmt.Fprintf(w, `{"code":0,"data":{"DownloadUrl":%q}}`, baseURL+"/redirect")
				case "/redirect":
					http.Redirect(w, r, "/cdn", http.StatusFound)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			pacer := provider.NewAdaptivePacer(100, 0)
			client, err := NewClient(Options{
				Protocol: tc.protocol, AccessToken: "fixture", OpenAPIBaseURL: srv.URL, WebAPIURL: srv.URL,
				TPSLimit: 100, Pacer: pacer,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			_, err = client.Open(t.Context(), "one.txt", 2)
			assertPan123RateLimit(t, err, 9*time.Second)
			if pacer.CooldownRemaining() < 8*time.Second || limitedCalls.Load() != 1 {
				t.Fatalf("cooldown=%v, CDN calls=%d", pacer.CooldownRemaining(), limitedCalls.Load())
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
			defer cancel()
			if _, err := client.Open(ctx, "one.txt", 2); !errors.Is(err, context.DeadlineExceeded) || limitedCalls.Load() != 1 {
				t.Fatalf("open during cooldown: %v, CDN calls=%d", err, limitedCalls.Load())
			}
		})
	}
}

func TestWebPresignedUploadStopsOnExpiredSessionAndFinalForbidden(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprint(expired), func(t *testing.T) {
			var authCalls, putCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case webFileListPath:
					_, _ = io.WriteString(w, `{"code":0,"data":{"Next":"-1","Total":0,"InfoList":[]}}`)
				case webUploadRequestPath:
					_, _ = io.WriteString(w, `{"code":0,"data":{"FileId":42,"Bucket":"b","Key":"k","StorageNode":"n","UploadId":"u","SliceSize":"4"}}`)
				case webSingleAuthPath:
					revision := authCalls.Add(1)
					_, _ = fmt.Fprintf(w, `{"code":0,"data":{"presignedUrls":{"1":"http://%s/part?revision=%d"}}}`, r.Host, revision)
				case "/part":
					putCalls.Add(1)
					if expired {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `<Error><Code>NoSuchUpload</Code></Error>`)
					} else {
						w.WriteHeader(http.StatusForbidden)
					}
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			client, err := NewClient(Options{Protocol: ProtocolWeb, AccessToken: "fixture", WebAPIURL: srv.URL, TPSLimit: 100})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			statePath := filepath.Join(t.TempDir(), "resume.json")
			ctx := provider.WithUploadResumePath(t.Context(), statePath)
			_, err = client.Put(ctx, "one.txt", bytes.NewReader([]byte("data")), 4, time.Now())
			if err == nil || isExpiredUploadSession(err) != expired {
				t.Fatalf("upload error = %v, expired=%v", err, expired)
			}
			wantCalls := int32(webMaxRetries)
			if expired {
				wantCalls = 1
			}
			if putCalls.Load() != wantCalls || authCalls.Load() != wantCalls {
				t.Fatalf("PUT calls=%d presign calls=%d want both %d", putCalls.Load(), authCalls.Load(), wantCalls)
			}
			_, statErr := os.Stat(statePath)
			if expired && !errors.Is(statErr, os.ErrNotExist) || !expired && statErr != nil {
				t.Fatalf("resume file after failure: %v, expired=%v", statErr, expired)
			}
		})
	}
}

func TestPan123MultipartResumesAfter429(t *testing.T) {
	for _, protocol := range []string{ProtocolOpenAPI, ProtocolWeb} {
		t.Run(protocol, func(t *testing.T) {
			const sliceSize = 1 << 20
			payload := bytes.Repeat([]byte("a"), sliceSize+17)
			var creates, completes atomic.Int32
			var parts [3]atomic.Int32
			var limitSecond atomic.Bool
			limitSecond.Store(true)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/file/list":
					_, _ = io.WriteString(w, `{"code":0,"data":{"lastFileId":-1,"fileList":[]}}`)
				case webFileListPath:
					_, _ = io.WriteString(w, `{"code":0,"data":{"Next":"-1","Total":0,"InfoList":[]}}`)
				case "/upload/v2/file/create":
					creates.Add(1)
					_, _ = fmt.Fprintf(w, `{"code":0,"data":{"preuploadID":"pre","sliceSize":%d,"servers":["http://%s"]}}`, sliceSize, r.Host)
				case webUploadRequestPath:
					creates.Add(1)
					_, _ = fmt.Fprintf(w, `{"code":0,"data":{"FileId":42,"Bucket":"b","Key":"k","StorageNode":"n","UploadId":"u","SliceSize":"%d"}}`, sliceSize)
				case webListUploadParts:
					_, _ = io.WriteString(w, `{"code":0,"data":{"Parts":[]}}`)
				case webPresignedParts:
					_, _ = fmt.Fprintf(w, `{"code":0,"data":{"presignedUrls":{"1":"http://%[1]s/part?no=1","2":"http://%[1]s/part?no=2"}}}`, r.Host)
				case openAPIUploadSlicePath, "/part":
					part := r.URL.Query().Get("no")
					if r.URL.Path == openAPIUploadSlicePath {
						if err := r.ParseMultipartForm(2 << 20); err != nil {
							t.Error(err)
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						part = r.FormValue("sliceNo")
					} else {
						_, _ = io.Copy(io.Discard, r.Body)
					}
					no, _ := strconv.Atoi(part)
					if no != 1 && no != 2 {
						t.Errorf("unexpected part %q", part)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					parts[no].Add(1)
					if no == 2 && limitSecond.Load() {
						w.Header().Set("Retry-After", "6")
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					_, _ = io.WriteString(w, `{"code":0}`)
				case "/upload/v2/file/upload_complete":
					completes.Add(1)
					_, _ = io.WriteString(w, `{"code":0,"data":{"completed":true,"fileID":42}}`)
				case webUploadCompleteV2:
					completes.Add(1)
					_, _ = io.WriteString(w, `{"code":0,"data":{"file_info":{"FileId":42}}}`)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			statePath := filepath.Join(t.TempDir(), "resume.json")
			ctx := provider.WithUploadResumePath(t.Context(), statePath)
			opts := Options{
				Protocol: protocol, AccessToken: "fixture", OpenAPIBaseURL: srv.URL, WebAPIURL: srv.URL,
				TPSLimit: 100, UploadConcurrency: 1, Pacer: provider.NewAdaptivePacer(100, 4),
			}
			client, err := NewClient(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			limitedCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err = client.Put(limitedCtx, "large.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
			assertPan123RateLimit(t, err, 6*time.Second)
			if opts.Pacer.CooldownRemaining() < 5*time.Second || completes.Load() != 0 {
				t.Fatalf("cooldown=%v, complete calls=%d", opts.Pacer.CooldownRemaining(), completes.Load())
			}
			if _, err := os.Stat(statePath); err != nil {
				t.Fatalf("resume state after rate limit: %v", err)
			}

			// Reopen the client to exercise the persisted checkpoint after a restart.
			limitSecond.Store(false)
			opts.Pacer = provider.NewAdaptivePacer(100, 4)
			resumed, err := NewClient(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			entry, err := resumed.Put(ctx, "large.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
			if err != nil || entry.RemoteID != "42" || entry.Size != int64(len(payload)) {
				t.Fatalf("resumed upload: %+v, %v", entry, err)
			}
			if creates.Load() != 1 || parts[1].Load() != 1 || parts[2].Load() != 2 || completes.Load() != 1 {
				t.Fatalf("create=%d first part=%d second part=%d complete=%d", creates.Load(), parts[1].Load(), parts[2].Load(), completes.Load())
			}
			if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("resume state after completion: %v", err)
			}
		})
	}
}

func TestFreshStatEntryListsEveryAncestor(t *testing.T) {
	var listCalls atomic.Int32
	mock := newMockOpenAPIServer()
	defer mock.close()

	// Wrap mock server to count /api/v2/file/list requests.
	countingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/file/list" {
			listCalls.Add(1)
		}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, mock.url()+r.URL.RequestURI(), r.Body)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer countingSrv.Close()

	client, err := NewClient(Options{
		Protocol:       ProtocolOpenAPI,
		AccessToken:    "tok",
		OpenAPIBaseURL: countingSrv.URL,
		TPSLimit:       100,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx := context.Background()
	if _, err := client.MkdirAll(ctx, "a/b/c"); err != nil {
		t.Fatal(err)
	}
	// Warm directory cache along a/b/c.
	for _, p := range []string{"", "a", "a/b", "a/b/c"} {
		if _, err := client.List(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	before := listCalls.Load()
	_, err = client.Stat(provider.WithFreshMetadata(ctx), "a/b/c/newfile.txt")
	if !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if got := listCalls.Load() - before; got != 4 {
		t.Fatalf("fresh Stat of a missing nested file made %d ListDir calls, want 4", got)
	}
	if _, err := client.Put(ctx, "a/b/c/existing.txt", bytes.NewReader([]byte("hello")), 5, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"", "a", "a/b", "a/b/c"} {
		if _, err := client.List(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	before = listCalls.Load()
	st, err := client.Stat(provider.WithFreshMetadata(ctx), "a/b/c/existing.txt")
	if err != nil {
		t.Fatalf("fresh Stat existing: %v", err)
	}
	if st.Name != "existing.txt" {
		t.Fatalf("unexpected stat: %+v", st)
	}
	if got := listCalls.Load() - before; got != 4 {
		t.Fatalf("fresh Stat of an existing nested file made %d ListDir calls, want 4", got)
	}
}

type fakeUploadSource struct {
	data          []byte
	ra            *bytes.Reader
	throttleBytes atomic.Int64
	progressBytes atomic.Int64
	readViaStream atomic.Int64
}

func (f *fakeUploadSource) Read(p []byte) (int, error) {
	n, err := f.ra.Read(p)
	f.readViaStream.Add(int64(n))
	return n, err
}

func (f *fakeUploadSource) UnthrottledReaderAt() io.ReaderAt {
	return bytes.NewReader(f.data)
}

func (f *fakeUploadSource) ThrottleBytes(_ context.Context, n int) error {
	f.throttleBytes.Add(int64(n))
	return nil
}

func (f *fakeUploadSource) ReportProgress(delta int64) {
	f.progressBytes.Add(delta)
}

func TestUploadSourceDecouplesHashFromThrottleOnRapidUpload(t *testing.T) {
	payload := bytes.Repeat([]byte("rapid-upload-test-data!"), 60*1024) // > 1 MiB so multipart/create rapid path runs
	sum := md5.Sum(payload)
	wantMD5 := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/file/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"lastFileId": -1, "fileList": []any{}},
			})
		case "/upload/v2/file/create":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["etag"] != wantMD5 {
				t.Errorf("etag = %v, want %s", body["etag"], wantMD5)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"fileID": 999, "reuse": true},
			})
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Options{
		Protocol:       ProtocolOpenAPI,
		AccessToken:    "tok",
		OpenAPIBaseURL: srv.URL,
		TPSLimit:       100,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	src := &fakeUploadSource{data: payload, ra: bytes.NewReader(payload)}
	entry, err := client.Put(context.Background(), "big.bin", src, int64(len(payload)), time.Now())
	if err != nil {
		t.Fatalf("Put rapid upload failed: %v", err)
	}
	if entry.RemoteID != "999" || entry.Hash != wantMD5 {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	// Rapid upload must NOT consume network bandwidth tokens for local MD5 hashing!
	if got := src.throttleBytes.Load(); got != 0 {
		t.Fatalf("rapid upload consumed %d network throttle bytes during local hashing, want 0", got)
	}
	if got := src.progressBytes.Load(); got != int64(len(payload)) {
		t.Fatalf("rapid upload reported %d progress bytes, want %d", got, len(payload))
	}
}
