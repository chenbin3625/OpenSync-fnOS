package pan123

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
)

func TestEndpointLimiterProtectsWriteEndpointsUnderDefaultGlobalQPS(t *testing.T) {
	el := newEndpointLimiter(3.0, openAPIDefaultQPS, 4.0)
	if got := el.effectiveEndpointRate("/upload/v2/file/create"); got != 2.0 {
		t.Fatalf("write endpoint rate under default 3.0 global QPS = %v, want 2.0", got)
	}
	if got := el.effectiveEndpointRate("/api/v2/file/list"); got != 3.0 {
		t.Fatalf("list endpoint rate under default 3.0 global QPS = %v, want 3.0", got)
	}

	// Lower user QPS scales proportionally down.
	elSlow := newEndpointLimiter(1.5, openAPIDefaultQPS, 4.0)
	if got := elSlow.effectiveEndpointRate("/upload/v2/file/create"); got != 1.0 {
		t.Fatalf("write endpoint rate under 1.5 global QPS = %v, want 1.0", got)
	}

	// High test override scales proportionally up.
	elFast := newEndpointLimiter(100, openAPIDefaultQPS, 4.0)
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
	if err == nil {
		t.Fatalf("expected error on 429")
	}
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

func TestFreshStatEntryOnlyListsLeafParent(t *testing.T) {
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
	// Because ancestors "", "a", "a/b" are cached, fresh stat of leaf only lists "a/b/c"
	// (plus at most one fallback check if missing, Wait: missing leaf shouldn't trigger ancestor fallback?
	// Check: resolve(false) lists "a/b/c" = 1 call; since leaf is missing it does 1 root fallback only if needed).
	// Now seed a file in a/b/c and confirm fresh stat of an EXISTING nested file uses ONLY 1 ListDir!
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
	if got := listCalls.Load() - before; got != 1 {
		t.Fatalf("fresh Stat of 4-level nested file made %d ListDir calls, want 1 (leaf parent only)", got)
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
