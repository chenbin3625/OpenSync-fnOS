package xunlei

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestDoHandlesAuthRefreshAndCaptchaIndependently(t *testing.T) {
	cases := []struct {
		name         string
		firstStatus  int
		firstBody    string
		secondStatus int
		secondBody   string
		wantOK       bool
	}{
		{
			name:         "401 then captcha then 200",
			firstStatus:  http.StatusUnauthorized,
			firstBody:    `{"error":"invalid_token","error_code":4122}`,
			secondStatus: http.StatusOK,
			secondBody:   `{"error":"captcha_required","error_code":9}`,
			wantOK:       true,
		},
		{
			name:         "captcha then 401 then 200",
			firstStatus:  http.StatusOK,
			firstBody:    `{"error":"captcha_required","error_code":9}`,
			secondStatus: http.StatusUnauthorized,
			secondBody:   `{"error":"invalid_token","error_code":4122}`,
			wantOK:       true,
		},
		{
			name:         "two consecutive 401s fail cleanly",
			firstStatus:  http.StatusUnauthorized,
			firstBody:    `{"error":"invalid_token","error_code":4122}`,
			secondStatus: http.StatusUnauthorized,
			secondBody:   `{"error":"invalid_token","error_code":4122}`,
			wantOK:       false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var apiCalls atomic.Int32
			var tokenCalls atomic.Int32
			var captchaCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/auth/token":
					n := tokenCalls.Add(1)
					writeJSON(t, w, http.StatusOK, map[string]any{"access_token": fmt.Sprintf("tok-%d", n), "expires_in": 3600})
				case "/v1/shield/captcha/init":
					n := captchaCalls.Add(1)
					writeJSON(t, w, http.StatusOK, map[string]any{"captcha_token": fmt.Sprintf("cap-%d", n), "expires_in": 300})
				case "/drive/v1/test":
					n := apiCalls.Add(1)
					switch n {
					case 1:
						w.WriteHeader(tc.firstStatus)
						_, _ = w.Write([]byte(tc.firstBody))
					case 2:
						w.WriteHeader(tc.secondStatus)
						_, _ = w.Write([]byte(tc.secondBody))
					default:
						writeJSON(t, w, http.StatusOK, map[string]any{"ok": true})
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			c := newTestClient(t, srv, Options{AccessToken: "initial", RefreshToken: "refresh"})
			var out map[string]any
			err := c.do(context.Background(), http.MethodGet, c.apiBaseURL+"/test", nil, nil, &out, true)
			if tc.wantOK {
				if err != nil {
					t.Fatalf("do returned unexpected err: %v", err)
				}
				if tokenCalls.Load() != 1 || captchaCalls.Load() != 1 || apiCalls.Load() != 3 {
					t.Fatalf("calls api=%d token=%d captcha=%d, want 3/1/1", apiCalls.Load(), tokenCalls.Load(), captchaCalls.Load())
				}
			} else {
				if err == nil {
					t.Fatal("expected error for repeated 401")
				}
				if tokenCalls.Load() != 1 || apiCalls.Load() != 2 {
					t.Fatalf("calls api=%d token=%d, want 2/1", apiCalls.Load(), tokenCalls.Load())
				}
			}
		})
	}
}

func TestDirCacheBoundsAndConcurrentListDoesNotThrashGen(t *testing.T) {
	now := time.Unix(1700000000, 0)
	c := &Client{cacheTTL: 30 * time.Second, cacheMaxDirs: 2, now: func() time.Time { return now }}
	c.cacheDirIfUnchanged(c.currentCacheGen(), "d1", []provider.RemoteEntry{{Name: "a", RelPath: "d1/a"}})
	now = now.Add(time.Second)
	c.cacheDirIfUnchanged(c.currentCacheGen(), "d2", []provider.RemoteEntry{{Name: "b", RelPath: "d2/b"}})
	now = now.Add(time.Second)
	c.cacheDirIfUnchanged(c.currentCacheGen(), "d3", []provider.RemoteEntry{{Name: "c", RelPath: "d3/c"}})
	if _, ok := c.cachedEntry("d1/a", false); ok {
		t.Fatal("oldest directory d1 should have been evicted")
	}
	if _, ok := c.cachedEntry("d3/c", false); !ok {
		t.Fatal("newest directory d3 missing from cache")
	}

	// Verify concurrent listFolder calls do not bump cacheGen or cancel each other's caching.
	mock, srv := newXLMock(t)
	d1 := mock.add("", "d1", kindFolder, 0)
	d2 := mock.add("", "d2", kindFolder, 0)
	mock.add(d1, "f1.txt", kindFile, 1)
	mock.add(d2, "f2.txt", kindFile, 1)
	client := newTestClient(t, srv, Options{})
	genBefore := client.currentCacheGen()

	var wg sync.WaitGroup
	for _, pair := range []struct{ id, path string }{{d1, "d1"}, {d2, "d2"}} {
		wg.Go(func() {
			if _, err := client.listFolder(context.Background(), pair.id, pair.path); err != nil {
				t.Errorf("listFolder %s: %v", pair.path, err)
			}
		})
	}
	wg.Wait()
	if got := client.currentCacheGen(); got != genBefore {
		t.Fatalf("listFolder bumped cacheGen from %d to %d", genBefore, got)
	}
	if _, ok := client.cachedEntry("d1/f1.txt", false); !ok {
		t.Fatal("d1/f1.txt was not cached after concurrent listFolder")
	}
	if _, ok := client.cachedEntry("d2/f2.txt", false); !ok {
		t.Fatal("d2/f2.txt was not cached after concurrent listFolder")
	}
}

func TestMoveSelfDescendantAndCollisionAndRollbackFailure(t *testing.T) {
	mock, srv := newXLMock(t)
	docs := mock.add("", "docs", kindFolder, 0)
	archive := mock.add("", "archive", kindFolder, 0)
	mock.add(docs, "a.txt", kindFile, 1)
	mock.add(archive, "taken.txt", kindFile, 1)

	client := newTestClient(t, srv, Options{})
	ctx := context.Background()

	if err := client.Move(ctx, "docs", "docs/sub"); err == nil {
		t.Fatal("expected self-descendant move error")
	}
	if err := client.Move(ctx, "docs/a.txt", "archive/taken.txt"); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("target collision err = %v, want ErrRemoteChanged", err)
	}

	// Simulate rollback failure after rename failure.
	var moveCalls atomic.Int32
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/files":
			switch r.URL.Query().Get("parent_id") {
			case "":
				writeJSON(t, w, http.StatusOK, map[string]any{"files": []map[string]any{
					{"kind": kindFolder, "id": "d1", "parent_id": "", "name": "docs"},
					{"kind": kindFolder, "id": "d2", "parent_id": "", "name": "archive"},
				}})
			case "d1":
				writeJSON(t, w, http.StatusOK, map[string]any{"files": []map[string]any{
					{"kind": kindFile, "id": "f1", "parent_id": "d1", "name": "a.txt"},
				}})
			default:
				writeJSON(t, w, http.StatusOK, map[string]any{"files": []any{}})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files:batchMove":
			if moveCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusOK)
				return
			}
			writeJSON(t, w, http.StatusInternalServerError, map[string]any{"error": "rollback boom"})
		case r.Method == http.MethodPatch && r.URL.Path == "/drive/v1/files/f1":
			writeJSON(t, w, http.StatusInternalServerError, map[string]any{"error": "rename boom"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer failSrv.Close()

	failClient := newTestClient(t, failSrv, Options{})
	if err := failClient.Move(ctx, "docs/a.txt", "archive/b.txt"); !errors.Is(err, provider.ErrRecoveryRequired) {
		t.Fatalf("rollback failure err = %v, want ErrRecoveryRequired", err)
	}
}

func TestOpenRejectsMismatchedContentRangeStart(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/files":
			writeJSON(t, w, http.StatusOK, map[string]any{"files": []map[string]any{
				{"kind": kindFile, "id": "f1", "parent_id": "", "name": "a.bin", "size": "100"},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/files/f1":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"kind": kindFile, "id": "f1", "name": "a.bin",
				"web_content_link": "http://" + r.Host + "/dl",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/dl":
			w.Header().Set("Content-Range", "bytes 0-99/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("wrong-start"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, Options{})
	if _, err := c.Open(context.Background(), "a.bin", 10); err == nil || !strings.Contains(err.Error(), "bytes 0-99/100") {
		t.Fatalf("Open mismatched Content-Range err = %v", err)
	}
}

func TestComputeGCIDMultiBlockMatchesNaive(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), (0x40000*2+1234)/16)
	got, err := ComputeGCID(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	outer := sha1.New()
	const block = 0x40000
	for off := 0; off < len(data); off += block {
		end := min(off+block, len(data))
		sum := sha1.Sum(data[off:end])
		_, _ = outer.Write(sum[:])
	}
	want := hex.EncodeToString(outer.Sum(nil))
	if got != want {
		t.Fatalf("ComputeGCID = %s, want %s", got, want)
	}
}
