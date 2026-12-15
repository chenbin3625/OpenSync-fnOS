package guangyapan

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestIncompleteListingFailsWithoutCachingPartialResults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{
			"total": 2, "list": []any{testFile("1", "root", "first", 5, 1)},
		}})
	}))
	defer srv.Close()
	c := newTestClient(t, srv, Options{RootFolderID: "root"})
	if _, err := c.List(t.Context(), "/"); err == nil {
		t.Fatal("duplicate pages falsely reported a complete directory")
	}
	if _, ok := c.cachedEntry("first", false); ok {
		t.Fatal("partial listing was cached")
	}
}

func TestOverlappingPagesCountUniqueEntries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeTestBody(t, r)
		page := int(body["page"].(float64))
		start := page * 100
		if page > 0 {
			start--
		}
		items := []map[string]any{}
		for i := start; i < start+100 && i < 200; i++ {
			items = append(items, testFile(fmt.Sprint(i+1), "root", fmt.Sprintf("file%03d", i), int64(i), 1))
		}
		writeTestJSON(t, w, 200, map[string]any{"code": 0, "msg": "success", "data": map[string]any{"total": 200, "list": items}})
	}))
	defer srv.Close()
	c := newTestClient(t, srv, Options{RootFolderID: "root"})
	entries, e := c.List(context.Background(), "/")
	if e == nil && len(entries) != 200 {
		t.Errorf("list returned success with %d of 200 items", len(entries))
	} else if e != nil {
		t.Fatal(e)
	}
}

func testDir(id, parentID, name string, _ int) map[string]any {
	return testFile(id, parentID, name, 0, 2)
}

func TestFreshStatAndDeleteRefreshRenamedAncestor(t *testing.T) {
	var mu sync.Mutex
	renamed := false
	var deletedIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeTestBody(t, r)
		mu.Lock()
		isRenamed := renamed
		mu.Unlock()
		switch r.URL.Path {
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			parentID, _ := body["parentId"].(string)
			switch parentID {
			case "root":
				if !isRenamed {
					writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{
						"total": 1, "list": []any{testDir("dir-1", "root", "dir", 1)},
					}})
				} else {
					writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{
						"total": 2, "list": []any{
							testDir("dir-1", "root", "dir-old", 2),
							testDir("dir-2", "root", "dir", 2),
						},
					}})
				}
			case "dir-1":
				writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{
					"total": 1, "list": []any{testFile("f-1", "dir-1", "a.txt", 5, 1)},
				}})
			case "dir-2":
				writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{
					"total": 0, "list": []any{},
				}})
			}
		case "/api/nd.bizuserres.s/v1/file/delete_file":
			ids, _ := body["fileIds"].([]any)
			mu.Lock()
			for _, id := range ids {
				if s, ok := id.(string); ok {
					deletedIDs = append(deletedIDs, s)
				}
			}
			mu.Unlock()
			writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, Options{RootFolderID: "root"})
	obs, err := c.Stat(context.Background(), "dir/a.txt")
	if err != nil || obs.RemoteID != "f-1" {
		t.Fatalf("initial Stat = %+v, %v", obs, err)
	}
	mu.Lock()
	renamed = true
	mu.Unlock()

	err = provider.DeleteIfUnchanged(context.Background(), c, "dir/a.txt", obs)
	if !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("DeleteIfUnchanged after ancestor rename = %v, want ErrNotFound", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deletedIDs) != 0 {
		t.Fatalf("deleted moved ancestor's file: %v", deletedIDs)
	}
}

func TestListFolderGenerationSkipsStaleRepopulation(t *testing.T) {
	start, release := make(chan struct{}), make(chan struct{})
	var listCalls atomic.Int32
	var deleted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			if listCalls.Add(1) == 1 {
				close(start)
				<-release
				writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{
					"total": 1, "list": []any{testFile("f-old", "root", "old.txt", 5, 1)},
				}})
				return
			}
			if deleted.Load() {
				writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{"total": 0, "list": []any{}}})
				return
			}
			writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{
				"total": 1, "list": []any{testFile("f-old", "root", "old.txt", 5, 1)},
			}})
		case "/api/nd.bizuserres.s/v1/file/delete_file":
			deleted.Store(true)
			writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, Options{RootFolderID: "root"})
	done := make(chan error, 1)
	go func() {
		_, err := c.List(context.Background(), "/")
		done <- err
	}()
	<-start
	if err := c.Delete(context.Background(), "old.txt"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := c.Stat(context.Background(), "old.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("stale List repopulated deleted file: %v", err)
	}
}

func TestMovePartialFailureInvalidatesCacheAndRejectsDescendant(t *testing.T) {
	var moveCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeTestBody(t, r)
		switch r.URL.Path {
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			switch body["parentId"] {
			case "root":
				writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{
					"total": 2, "list": []any{testDir("dir-a", "root", "a", 1), testDir("dir-b", "root", "b", 1)},
				}})
			case "dir-a":
				writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{
					"total": 1, "list": []any{testFile("f-1", "dir-a", "f.txt", 4, 1)},
				}})
			case "dir-b":
				writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{"total": 0, "list": []any{}}})
			}
		case "/api/nd.bizuserres.s/v1/file/move_file":
			moveCalls.Add(1)
			writeTestJSON(t, w, 200, map[string]any{"code": 0, "data": map[string]any{}})
		case "/api/nd.bizuserres.s/v1/file/rename":
			writeTestJSON(t, w, 500, map[string]any{"code": 500, "msg": "rename failed"})
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, Options{RootFolderID: "root"})
	if err := c.Move(context.Background(), "a", "a/sub"); err == nil || moveCalls.Load() != 0 {
		t.Fatalf("descendant move should fail before API calls: err=%v calls=%d", err, moveCalls.Load())
	}
	if _, err := c.Stat(context.Background(), "a/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err := c.Move(context.Background(), "a/f.txt", "b/g.txt"); err == nil {
		t.Fatal("expected rename error")
	}
	if _, ok := c.cachedEntry("a/f.txt", false); ok {
		t.Fatal("partial move failure left stale source in pathCache")
	}
}
