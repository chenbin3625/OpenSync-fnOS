package pan123

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func writePan123TestJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestPan123SingleflightWaiterRetriesAfterLeaderCanceled(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/file/list":
			if calls.Add(1) == 1 {
				close(entered)
				<-release
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			writePan123TestJSON(w, http.StatusOK, map[string]any{
				"code": 0,
				"data": map[string]any{
					"lastFileId": -1,
					"fileList":   []map[string]any{{"fileId": 10, "filename": "ok.txt", "type": 0, "size": 3}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(Options{
		Protocol:       ProtocolOpenAPI,
		AccessToken:    "tok",
		OpenAPIBaseURL: srv.URL,
		TPSLimit:       1000,
	})
	if err != nil {
		t.Fatal(err)
	}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := c.ListDirByFID(leaderCtx, 0)
		leaderDone <- err
	}()
	<-entered

	waiterDone := make(chan []Entry, 1)
	waiterErr := make(chan error, 1)
	go func() {
		entries, err := c.ListDirByFID(context.Background(), 0)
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
	if entries := <-waiterDone; len(entries) != 1 || entries[0].Name != "ok.txt" {
		t.Fatalf("unexpected waiter entries: %+v", entries)
	}
}

func TestPan123VerifyAccountUsesLimit1AndBatchMoveGroupsByDstParent(t *testing.T) {
	var seenLimit atomic.Value
	var moveCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/user/info":
			writePan123TestJSON(w, http.StatusOK, map[string]any{"code": 0, "data": map[string]any{"uid": 1, "nickname": "u"}})
		case "/api/v2/file/list":
			seenLimit.Store(r.URL.Query().Get("limit"))
			parent := r.URL.Query().Get("parentFileId")
			var list []map[string]any
			switch parent {
			case "0":
				list = []map[string]any{
					{"fileId": 1, "filename": "srcA", "type": 1},
					{"fileId": 2, "filename": "srcB", "type": 1},
					{"fileId": 3, "filename": "dst", "type": 1},
				}
			case "1":
				list = []map[string]any{{"fileId": 11, "filename": "a.txt", "type": 0, "size": 1, "parentFileId": 1}}
			case "2":
				list = []map[string]any{{"fileId": 22, "filename": "b.txt", "type": 0, "size": 1, "parentFileId": 2}}
			default:
				list = []map[string]any{}
			}
			writePan123TestJSON(w, http.StatusOK, map[string]any{
				"code": 0, "data": map[string]any{"lastFileId": -1, "fileList": list},
			})
		case "/api/v1/file/move":
			moveCalls.Add(1)
			writePan123TestJSON(w, http.StatusOK, map[string]any{"code": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(Options{
		Protocol:       ProtocolOpenAPI,
		AccessToken:    "tok",
		OpenAPIBaseURL: srv.URL,
		TPSLimit:       1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.VerifyAccount(context.Background()); err != nil {
		t.Fatalf("VerifyAccount: %v", err)
	}
	if got := seenLimit.Load(); got != "1" {
		t.Fatalf("VerifyAccount list limit = %v, want \"1\"", got)
	}

	ctx := provider.WithFreshMetadata(context.Background())
	entryA, err := c.Stat(ctx, "srcA/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	entryB, err := c.Stat(ctx, "srcB/b.txt")
	if err != nil {
		t.Fatal(err)
	}
	res := c.BatchMoveIfUnchanged(ctx, []provider.BatchMoveRequest{
		{Src: "srcA/a.txt", Dst: "dst/a.txt", Expected: entryA},
		{Src: "srcB/b.txt", Dst: "dst/b.txt", Expected: entryB},
	})
	if res[0].Err != nil || res[1].Err != nil {
		t.Fatalf("unexpected batch move errors: %+v", res)
	}
	if got := moveCalls.Load(); got != 1 {
		t.Fatalf("moveCalls = %d, want 1 grouped submission by dstParent", got)
	}

	// Cache bounding and sibling preservation.
	dc := newDirCache(0, time.Minute)
	dc.maxDirs = 3
	for i := int64(1); i <= 6; i++ {
		dc.mu.Lock()
		dc.setDirLocked(i, "d"+strconv.FormatInt(i, 10), []Entry{{FID: i + 100, ParentFID: i, Name: "f"}})
		dc.mu.Unlock()
	}
	if len(dc.dirs) != 3 {
		t.Fatalf("dc.dirs len = %d, want 3", len(dc.dirs))
	}
	dc.mu.Lock()
	dc.setDirLocked(10, "p", []Entry{{FID: 11, ParentFID: 10, Name: "a", IsDir: true}, {FID: 12, ParentFID: 10, Name: "b", IsDir: true}})
	dc.setDirLocked(11, "p/a", []Entry{{FID: 13, ParentFID: 11, Name: "one"}})
	dc.setDirLocked(12, "p/b", []Entry{{FID: 14, ParentFID: 12, Name: "two"}})
	dc.mu.Unlock()
	dc.invalidateSubtree(10, "p/a")
	if _, ok := dc.getDir(12); !ok {
		t.Fatal("invalidating p/a wiped sibling directory p/b")
	}
}
