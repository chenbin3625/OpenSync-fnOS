package pan115

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestPan115SingleflightWaiterRetriesAfterLeaderCanceled(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			close(entered)
			<-release
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"state": true, "code": 0, "count": 1,
			"data": []map[string]any{{"fid": "f1", "pid": "0", "fc": "1", "fn": "ok.txt", "fs": 3}},
		})
	}))
	defer srv.Close()

	c, err := NewClient(provider.Pan115Options{
		AccessToken:  "tok",
		APIBaseURL:   srv.URL,
		RateLimitQPS: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := c.listDir(leaderCtx, "0", "")
		leaderDone <- err
	}()
	<-entered

	waiterDone := make(chan []Entry, 1)
	waiterErr := make(chan error, 1)
	go func() {
		entries, err := c.listDir(context.Background(), "0", "")
		waiterDone <- entries
		waiterErr <- err
	}()
	time.Sleep(30 * time.Millisecond)
	cancelLeader()
	close(release)

	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader err = %v, want context.Canceled", err)
	}
	if err := <-waiterErr; err != nil {
		t.Fatalf("waiter should retry and succeed, got %v", err)
	}
	entries := <-waiterDone
	if len(entries) != 1 || entries[0].Name != "ok.txt" {
		t.Fatalf("unexpected waiter entries: %+v", entries)
	}
}

func TestPan115CacheSubtreeBoundsAnd416EOF(t *testing.T) {
	dc := newDirCache("0", time.Minute)
	dc.maxDirs = 3
	for i := 0; i < 6; i++ {
		id := strconv.Itoa(i + 1)
		dc.mu.Lock()
		dc.setDirLocked(id, "d"+id, []Entry{{FID: "c" + id, ParentFID: id, Name: "f.txt"}})
		dc.mu.Unlock()
	}
	if len(dc.dirs) != 3 {
		t.Fatalf("dc.dirs len = %d, want 3", len(dc.dirs))
	}

	// Sibling subtree must survive invalidateSubtree on target path.
	dc.mu.Lock()
	dc.setDirLocked("10", "parent", []Entry{
		{FID: "11", ParentFID: "10", Name: "a", IsDir: true},
		{FID: "12", ParentFID: "10", Name: "b", IsDir: true},
	})
	dc.setDirLocked("11", "parent/a", []Entry{{FID: "13", ParentFID: "11", Name: "one"}})
	dc.setDirLocked("12", "parent/b", []Entry{{FID: "14", ParentFID: "12", Name: "two"}})
	dc.mu.Unlock()
	dc.invalidateSubtree("10", "parent/a")
	if _, ok := dc.getDir("12"); !ok {
		t.Fatal("invalidating parent/a wiped sibling directory parent/b")
	}
	if _, ok := dc.getDir("11"); ok {
		t.Fatal("invalidating parent/a did not remove parent/a")
	}

	// HTTP 416 at exact EOF returns empty reader cleanly.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pathFilesList:
			writeJSON(w, http.StatusOK, map[string]any{
				"state": true, "code": 0, "count": 1,
				"data": []map[string]any{{"fid": "f1", "pid": "0", "fc": "1", "fn": "eof.bin", "fs": 10, "pc": "pc1"}},
			})
		case pathFileDownURL:
			writeJSON(w, http.StatusOK, map[string]any{
				"state": true, "code": 0,
				"data": map[string]any{"f1": map[string]any{"url": map[string]any{"url": "http://" + r.Host + "/dl"}}},
			})
		case "/dl":
			w.Header().Set("Content-Range", "bytes */10")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		}
	}))
	defer srv.Close()

	c, err := NewClient(provider.Pan115Options{AccessToken: "tok", APIBaseURL: srv.URL, RateLimitQPS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	rc, err := c.Open(context.Background(), "eof.bin", 10)
	if err != nil {
		t.Fatalf("Open at exact EOF: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || len(data) != 0 {
		t.Fatalf("expected empty body at EOF, got %q err=%v", data, err)
	}
}

func TestPan115OSSCredsAndCookieUploadAccountCached(t *testing.T) {
	var tokenCalls, uploadInfoCalls atomic.Int32
	exp := time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/uploadinfo":
			uploadInfoCalls.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{
				"state": true, "user_id": 123, "userkey": "uk", "size_limit": 1000, "upload_allowed": true,
			})
		case "/3.0/gettoken.php":
			tokenCalls.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{
				"StatusCode": 200, "AccessKeyId": "ak", "AccessKeySecret": "sk", "SecurityToken": "st", "Expiration": exp,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(provider.Pan115Options{
		LoginMode:     provider.Pan115LoginCookie,
		Cookie:        "UID=1_A1_1; CID=c1; SEID=s1",
		CookieBaseURL: srv.URL,
		RateLimitQPS:  1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := c.cookieUploadInfo(context.Background(), 10); err != nil {
			t.Fatal(err)
		}
		if _, err := c.fetchOSSCredentials(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if uploadInfoCalls.Load() != 1 || tokenCalls.Load() != 1 {
		t.Fatalf("expected cached upload info & STS creds (1,1), got (%d,%d)", uploadInfoCalls.Load(), tokenCalls.Load())
	}
	// Ensure buffer helper doesn't leave unused import warning.
	_ = bytes.NewReader(nil)
}
