package guangyapan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func writeTestJSON(t *testing.T, w http.ResponseWriter, status int, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("encode response: %v", err)
	}
}

func decodeTestBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Errorf("decode request body: %v", err)
	}
	return body
}

func newTestClient(t *testing.T, srv *httptest.Server, opts Options) *Client {
	t.Helper()
	if opts.AccessToken == "" && opts.RefreshToken == "" {
		opts.AccessToken = "access-1"
	}
	if opts.DeviceID == "" {
		opts.DeviceID = strings.Repeat("d", 32)
	}
	opts.APIBaseURL = srv.URL + "/api"
	opts.AccountBaseURL = srv.URL + "/account"
	opts.HTTPClient = srv.Client()
	opts.RateLimitQPS = 10000
	client, err := NewClient(opts)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func testFile(id, parentID, name string, size int64, resType int) map[string]any {
	return map[string]any{
		"fileId":   id,
		"parentId": parentID,
		"fileName": name,
		"fileSize": size,
		"resType":  resType,
		"ctime":    1700000000,
		"utime":    1700000100,
	}
}

func TestListPaginationAndDedup(t *testing.T) {
	var mu sync.Mutex
	listCalls := 0
	firstPage := make([]map[string]any, 0, 100)
	for i := 0; i < 100; i++ {
		firstPage = append(firstPage, testFile(fmt.Sprintf("f%d", i), "root", fmt.Sprintf("file-%03d.txt", i), int64(i), 1))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/nd.bizuserres.s/v1/file/get_file_list" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer access-1" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Did"); got != strings.Repeat("d", 32) {
			t.Errorf("Did = %q", got)
		}
		body := decodeTestBody(t, r)
		page, _ := body["page"].(float64)
		mu.Lock()
		listCalls++
		mu.Unlock()
		switch int(page) {
		case 0:
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"total": 101, "list": firstPage},
			})
		case 1:
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"total": 101,
					"list": []map[string]any{
						firstPage[0],
						testFile("f100", "root", "file-100.txt", 100, 1),
					},
				},
			})
		default:
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"total": 101, "list": []any{}},
			})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{RootFolderID: "root"})
	entries, err := client.List(context.Background(), "/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 101 {
		t.Fatalf("entries = %d, want 101", len(entries))
	}
	mu.Lock()
	calls := listCalls
	mu.Unlock()
	if calls != 2 {
		t.Fatalf("list calls = %d, want 2", calls)
	}
	if entries[100].RelPath != "file-100.txt" || entries[100].RemoteID != "f100" {
		t.Fatalf("unexpected last entry: %+v", entries[100])
	}
	if entries[0].ModTime.IsZero() || entries[0].ModTime.Unix() != 1700000100 {
		t.Fatalf("unexpected mod time: %v", entries[0].ModTime)
	}
}

func TestListBusinessError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(t, w, http.StatusOK, map[string]any{
			"code": 500,
			"msg":  "internal failure",
			"data": nil,
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{RootFolderID: "root"})
	_, err := client.List(context.Background(), "/")
	if err == nil {
		t.Fatal("expected list error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", err, err)
	}
	if apiErr.Code != 500 || apiErr.Operation != "list files" {
		t.Fatalf("unexpected APIError: %+v", apiErr)
	}
}

func TestStatCacheFreshAndNotFound(t *testing.T) {
	var mu sync.Mutex
	listCalls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeTestBody(t, r)
		parentID, _ := body["parentId"].(string)
		mu.Lock()
		listCalls[parentID]++
		mu.Unlock()
		switch parentID {
		case "root":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"total": 1,
					"list":  []map[string]any{testFile("d1", "root", "docs", 0, 2)},
				},
			})
		case "d1":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"total": 1,
					"list":  []map[string]any{testFile("f1", "d1", "a.txt", 12, 1)},
				},
			})
		default:
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"total": 0, "list": []any{}},
			})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{RootFolderID: "root"})
	entry, err := client.Stat(context.Background(), "/docs/a.txt")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if entry.RemoteID != "f1" || entry.ParentID != "d1" || entry.RelPath != "docs/a.txt" || entry.Size != 12 {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	mu.Lock()
	rootCalls, docCalls := listCalls["root"], listCalls["d1"]
	mu.Unlock()
	if rootCalls != 1 || docCalls != 1 {
		t.Fatalf("initial list calls root=%d docs=%d", rootCalls, docCalls)
	}

	if _, err := client.Stat(context.Background(), "docs/a.txt"); err != nil {
		t.Fatalf("cached Stat: %v", err)
	}
	mu.Lock()
	rootCalls, docCalls = listCalls["root"], listCalls["d1"]
	mu.Unlock()
	if rootCalls != 1 || docCalls != 1 {
		t.Fatalf("cached Stat triggered lists root=%d docs=%d", rootCalls, docCalls)
	}

	if _, err := client.Stat(provider.WithFreshMetadata(context.Background()), "docs/a.txt"); err != nil {
		t.Fatalf("fresh Stat: %v", err)
	}
	mu.Lock()
	rootCalls, docCalls = listCalls["root"], listCalls["d1"]
	mu.Unlock()
	if rootCalls != 2 || docCalls != 2 {
		t.Fatalf("fresh Stat list calls root=%d docs=%d", rootCalls, docCalls)
	}

	if _, err := client.Stat(context.Background(), "docs/missing.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("missing Stat error = %v", err)
	}
	if root, err := client.Stat(context.Background(), "/"); err != nil || root.RemoteID != "root" || !root.IsDir {
		t.Fatalf("root Stat = %+v, %v", root, err)
	}
}

func TestMkdirRecursiveAndIdempotent(t *testing.T) {
	var mu sync.Mutex
	children := map[string]map[string]string{}
	createCalls := 0
	nextID := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			body := decodeTestBody(t, r)
			parentID, _ := body["parentId"].(string)
			page, _ := body["page"].(float64)
			mu.Lock()
			items := make([]map[string]any, 0, len(children[parentID]))
			if page == 0 {
				for name, id := range children[parentID] {
					items = append(items, testFile(id, parentID, name, 0, 2))
				}
			}
			mu.Unlock()
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"total": len(items), "list": items},
			})
		case "/api/nd.bizuserres.s/v1/file/create_dir":
			body := decodeTestBody(t, r)
			parentID, _ := body["parentId"].(string)
			name, _ := body["dirName"].(string)
			mu.Lock()
			createCalls++
			nextID++
			id := fmt.Sprintf("dir-%d", nextID)
			if children[parentID] == nil {
				children[parentID] = map[string]string{}
			}
			children[parentID][name] = id
			mu.Unlock()
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"fileId": id},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{RootFolderID: "root"})
	entry, err := client.Mkdir(context.Background(), "a/b/c")
	if err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if entry.RelPath != "a/b/c" || !entry.IsDir || entry.Name != "c" {
		t.Fatalf("unexpected Mkdir entry: %+v", entry)
	}
	mu.Lock()
	calls := createCalls
	mu.Unlock()
	if calls != 3 {
		t.Fatalf("create calls = %d, want 3", calls)
	}
	if _, err := client.Mkdir(context.Background(), "a/b/c"); err != nil {
		t.Fatalf("idempotent Mkdir: %v", err)
	}
	mu.Lock()
	calls = createCalls
	mu.Unlock()
	if calls != 3 {
		t.Fatalf("idempotent Mkdir created more directories: %d", calls)
	}
}

func TestDeleteWaitsTask(t *testing.T) {
	var deleteCalls, taskCalls int
	var deletedIDs []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"total": 1,
					"list":  []map[string]any{testFile("f1", "root", "old.txt", 5, 1)},
				},
			})
		case "/api/nd.bizuserres.s/v1/file/delete_file":
			body := decodeTestBody(t, r)
			deleteCalls++
			deletedIDs, _ = body["fileIds"].([]any)
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"taskId": "task-delete"},
			})
		case "/api/nd.bizuserres.s/v1/get_task_status":
			taskCalls++
			status := 1
			if taskCalls >= 2 {
				status = 2
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"status": status},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{RootFolderID: "root"})
	if err := client.Delete(context.Background(), "old.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if deleteCalls != 1 || taskCalls != 2 {
		t.Fatalf("delete calls=%d task calls=%d", deleteCalls, taskCalls)
	}
	if len(deletedIDs) != 1 || deletedIDs[0] != "f1" {
		t.Fatalf("deleted ids = %#v", deletedIDs)
	}
	if err := client.Delete(context.Background(), "/"); err == nil {
		t.Fatal("expected root delete error")
	}
}

func TestMoveAndCopyWaitTasks(t *testing.T) {
	var mu sync.Mutex
	var moveBody, copyBody map[string]any
	moveTasks, copyTasks := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			body := decodeTestBody(t, r)
			parentID, _ := body["parentId"].(string)
			switch parentID {
			case "root":
				writeTestJSON(t, w, http.StatusOK, map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{
						"total": 2,
						"list": []map[string]any{
							testFile("f1", "root", "src.txt", 8, 1),
							testFile("d1", "root", "dst", 0, 2),
						},
					},
				})
			default:
				writeTestJSON(t, w, http.StatusOK, map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{"total": 0, "list": []any{}},
				})
			}
		case "/api/nd.bizuserres.s/v1/file/move_file":
			mu.Lock()
			moveBody = decodeTestBody(t, r)
			mu.Unlock()
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"taskId": "move-task"},
			})
		case "/api/nd.bizuserres.s/v1/file/copy_file":
			mu.Lock()
			copyBody = decodeTestBody(t, r)
			mu.Unlock()
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"taskId": "copy-task"},
			})
		case "/api/nd.bizuserres.s/v1/file/rename":
			body := decodeTestBody(t, r)
			if body["fileId"] != "f1" || body["newName"] != "renamed.txt" {
				t.Errorf("unexpected rename body: %#v", body)
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		case "/api/nd.bizuserres.s/v1/get_task_status":
			body := decodeTestBody(t, r)
			switch body["taskId"] {
			case "move-task":
				moveTasks++
			case "copy-task":
				copyTasks++
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"status": 2},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{RootFolderID: "root"})
	if err := client.Move(context.Background(), "src.txt", "dst/renamed.txt"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if err := client.Copy(context.Background(), "src.txt", "dst"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if moveTasks != 1 || copyTasks != 1 {
		t.Fatalf("move tasks=%d copy tasks=%d", moveTasks, copyTasks)
	}
	mu.Lock()
	defer mu.Unlock()
	if ids, ok := moveBody["fileIds"].([]any); !ok || len(ids) != 1 || ids[0] != "f1" {
		t.Fatalf("move body = %#v", moveBody)
	}
	if moveBody["parentId"] != "d1" {
		t.Fatalf("move parent = %#v", moveBody["parentId"])
	}
	if ids, ok := copyBody["fileIds"].([]any); !ok || len(ids) != 1 || ids[0] != "f1" {
		t.Fatalf("copy body = %#v", copyBody)
	}
	if copyBody["parentId"] != "d1" {
		t.Fatalf("copy parent = %#v", copyBody["parentId"])
	}
}

func TestRenameObjectSameNameStillCallsAPI(t *testing.T) {
	renameCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/nd.bizuserres.s/v1/file/rename" {
			http.NotFound(w, r)
			return
		}
		body := decodeTestBody(t, r)
		renameCalls++
		if body["fileId"] != "f1" || body["newName"] != "original.txt" {
			t.Errorf("unexpected rename body: %#v", body)
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{RootFolderID: "root"})
	entry := provider.RemoteEntry{
		RemoteID: "f1",
		ParentID: "root",
		Name:     "original.txt",
		RelPath:  "original.txt",
	}
	if err := client.renameObject(context.Background(), entry, "original.txt"); err != nil {
		t.Fatalf("renameObject: %v", err)
	}
	if renameCalls != 1 {
		t.Fatalf("rename calls = %d, want 1", renameCalls)
	}
}

func TestOpenRangeRetryFallbackAndUnsatisfiable(t *testing.T) {
	t.Run("retry after expired link and 206", func(t *testing.T) {
		var downloadCalls, cdnCalls int
		var gotRange string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/nd.bizuserres.s/v1/file/get_file_list":
				writeTestJSON(t, w, http.StatusOK, map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{
						"total": 1,
						"list":  []map[string]any{testFile("f1", "root", "video.bin", 11, 1)},
					},
				})
			case "/api/nd.bizuserres.s/v1/get_res_download_url":
				downloadCalls++
				writeTestJSON(t, w, http.StatusOK, map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{"signedURL": "http://" + r.Host + "/cdn/file"},
				})
			case "/cdn/file":
				cdnCalls++
				gotRange = r.Header.Get("Range")
				if cdnCalls == 1 {
					http.Error(w, "expired", http.StatusForbidden)
					return
				}
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte("world"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv, Options{RootFolderID: "root"})
		reader, err := client.Open(context.Background(), "video.bin", 6)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		data, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil || string(data) != "world" {
			t.Fatalf("Open data=%q err=%v", data, err)
		}
		if downloadCalls != 2 || cdnCalls != 2 {
			t.Fatalf("download calls=%d cdn calls=%d", downloadCalls, cdnCalls)
		}
		if gotRange != "bytes=6-" {
			t.Fatalf("Range = %q", gotRange)
		}
	})

	t.Run("200 fallback skips offset", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/nd.bizuserres.s/v1/file/get_file_list":
				writeTestJSON(t, w, http.StatusOK, map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{
						"total": 1,
						"list":  []map[string]any{testFile("f1", "root", "video.bin", 11, 1)},
					},
				})
			case "/api/nd.bizuserres.s/v1/get_res_download_url":
				writeTestJSON(t, w, http.StatusOK, map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{"downloadUrl": "http://" + r.Host + "/cdn/file"},
				})
			case "/cdn/file":
				if r.Header.Get("Range") != "bytes=6-" {
					t.Errorf("Range = %q", r.Header.Get("Range"))
				}
				_, _ = w.Write([]byte("hello world"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv, Options{RootFolderID: "root"})
		reader, err := client.Open(context.Background(), "video.bin", 6)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		data, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil || string(data) != "world" {
			t.Fatalf("Open data=%q err=%v", data, err)
		}
	})

	t.Run("416 returns empty reader", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/nd.bizuserres.s/v1/file/get_file_list":
				writeTestJSON(t, w, http.StatusOK, map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{
						"total": 1,
						"list":  []map[string]any{testFile("f1", "root", "video.bin", 5, 1)},
					},
				})
			case "/api/nd.bizuserres.s/v1/get_res_download_url":
				writeTestJSON(t, w, http.StatusOK, map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{"signedURL": "http://" + r.Host + "/cdn/file"},
				})
			case "/cdn/file":
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv, Options{RootFolderID: "root"})
		reader, err := client.Open(context.Background(), "video.bin", 99)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		data, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil || len(data) != 0 {
			t.Fatalf("Open data=%q err=%v", data, err)
		}
	})

	t.Run("429 triggers shared pacer cooldown", func(t *testing.T) {
		pacer := provider.NewAdaptivePacer(100, 2)
		var cdnCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/nd.bizuserres.s/v1/file/get_file_list":
				writeTestJSON(t, w, http.StatusOK, map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{
						"total": 1,
						"list":  []map[string]any{testFile("f1", "root", "video.bin", 11, 1)},
					},
				})
			case "/api/nd.bizuserres.s/v1/get_res_download_url":
				writeTestJSON(t, w, http.StatusOK, map[string]any{
					"code": 0,
					"msg":  "success",
					"data": map[string]any{"signedURL": "http://" + r.Host + "/cdn/file"},
				})
			case "/cdn/file":
				cdnCalls++
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv, Options{RootFolderID: "root", Pacer: pacer})
		if _, err := client.Open(context.Background(), "video.bin", 0); !errors.Is(err, provider.ErrRateLimited) {
			t.Fatalf("Open error = %v, want ErrRateLimited", err)
		}
		if pacer.CooldownRemaining() <= 0 {
			t.Fatal("presigned download 429 must enter shared pacer cooldown")
		}
		if cdnCalls != 1 {
			t.Fatalf("cdn calls = %d, want 1", cdnCalls)
		}
	})
}

func TestTokenRefreshOnForbiddenPersistsCredentials(t *testing.T) {
	var mu sync.Mutex
	var listCalls, refreshCalls int
	var persisted map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			mu.Lock()
			listCalls++
			call := listCalls
			mu.Unlock()
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if call == 1 {
				if token != "old-access" {
					t.Errorf("first token = %q", token)
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"token expired"}`))
				return
			}
			if token != "new-access" {
				t.Errorf("retry token = %q", token)
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"total": 0, "list": []any{}},
			})
		case "/account/v1/auth/token":
			body := decodeTestBody(t, r)
			if body["grant_type"] != "refresh_token" || body["refresh_token"] != "old-refresh" {
				t.Errorf("unexpected refresh body: %#v", body)
			}
			mu.Lock()
			refreshCalls++
			mu.Unlock()
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"access_token":  "new-access",
				"refresh_token": "new-refresh",
				"token_type":    "Bearer",
				"expires_in":    3600,
				"sub":           "user-sub",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		RootFolderID: "root",
		OnCredentialUpdate: func(changes map[string]string) error {
			mu.Lock()
			defer mu.Unlock()
			persisted = changes
			return nil
		},
	})
	if _, err := client.List(context.Background(), "/"); err != nil {
		t.Fatalf("List: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if refreshCalls != 1 || listCalls != 2 {
		t.Fatalf("refresh calls=%d list calls=%d", refreshCalls, listCalls)
	}
	if persisted["access_token"] != "new-access" || persisted["refresh_token"] != "new-refresh" || persisted["sub"] != "user-sub" {
		t.Fatalf("persisted credentials = %#v", persisted)
	}
	if _, err := time.Parse(time.RFC3339, persisted["token_expires_at"]); err != nil {
		t.Fatalf("token_expires_at = %q: %v", persisted["token_expires_at"], err)
	}
}

func TestTokenRefreshPersistFailureRollsBack(t *testing.T) {
	var mu sync.Mutex
	var refreshCalls, listCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			mu.Lock()
			listCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"token expired"}`))
		case "/account/v1/auth/token":
			mu.Lock()
			refreshCalls++
			mu.Unlock()
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"access_token":  "new-access",
				"refresh_token": "new-refresh",
				"token_type":    "Bearer",
				"expires_in":    3600,
				"sub":           "new-sub",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	originalExpiry := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	client := newTestClient(t, srv, Options{
		AccessToken:    "old-access",
		RefreshToken:   "old-refresh",
		TokenExpiresAt: originalExpiry,
		RootFolderID:   "root",
		OnCredentialUpdate: func(map[string]string) error {
			return errors.New("sqlite write failed")
		},
	})
	if _, err := client.List(context.Background(), "/"); err == nil || !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("List error = %v, want ErrAuthExpired", err)
	}

	client.authMu.Lock()
	accessToken := client.auth.accessToken
	refreshToken := client.auth.refreshToken
	sub := client.auth.sub
	expiresAt := client.auth.expiresAt
	client.authMu.Unlock()
	if accessToken != "old-access" || refreshToken != "old-refresh" || sub != "" || !expiresAt.Equal(originalExpiry) {
		t.Fatalf("auth state changed after persistence failure: token=%q refresh=%q sub=%q expiry=%v",
			accessToken, refreshToken, sub, expiresAt)
	}

	mu.Lock()
	defer mu.Unlock()
	if refreshCalls != 1 || listCalls != 1 {
		t.Fatalf("refresh calls=%d list calls=%d, want 1/1", refreshCalls, listCalls)
	}
}

func TestTokenRefreshClearsStaleExpiry(t *testing.T) {
	var mu sync.Mutex
	var persisted map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			if got := r.Header.Get("Authorization"); got != "Bearer new-access" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"token expired"}`))
				return
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"total": 0, "list": []any{}},
			})
		case "/account/v1/auth/token":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"access_token": "new-access",
				"token_type":   "Bearer",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{
		AccessToken:    "old-access",
		RefreshToken:   "old-refresh",
		TokenExpiresAt: time.Now().Add(time.Hour),
		RootFolderID:   "root",
		OnCredentialUpdate: func(changes map[string]string) error {
			mu.Lock()
			persisted = changes
			mu.Unlock()
			return nil
		},
	})
	if _, err := client.List(context.Background(), "/"); err != nil {
		t.Fatalf("List: %v", err)
	}
	client.authMu.Lock()
	expiresAt := client.auth.expiresAt
	client.authMu.Unlock()
	if !expiresAt.IsZero() {
		t.Fatalf("expiresAt = %v, want zero after response without expires_in", expiresAt)
	}
	mu.Lock()
	defer mu.Unlock()
	if value, ok := persisted["token_expires_at"]; !ok || value != "" {
		t.Fatalf("persisted token_expires_at = %q (present=%t), want explicit clear", value, ok)
	}
}

func TestConcurrentRefreshSingleFlight(t *testing.T) {
	var mu sync.Mutex
	var refreshCalls, listCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/account/v1/auth/token":
			mu.Lock()
			refreshCalls++
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"access_token":  "shared-new-access",
				"refresh_token": "shared-new-refresh",
				"token_type":    "Bearer",
				"expires_in":    3600,
				"sub":           "shared-sub",
			})
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			if got := r.Header.Get("Authorization"); got != "Bearer shared-new-access" {
				t.Errorf("Authorization = %q", got)
			}
			mu.Lock()
			listCalls++
			mu.Unlock()
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"total": 0, "list": []any{}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{
		AccessToken:    "expired-access",
		RefreshToken:   "expired-refresh",
		TokenExpiresAt: time.Now().Add(-time.Hour),
		RootFolderID:   "root",
	})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.List(context.Background(), "/")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent List: %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if refreshCalls != 1 {
		t.Fatalf("refresh calls = %d, want 1", refreshCalls)
	}
	if listCalls != 8 {
		t.Fatalf("list calls = %d, want 8", listCalls)
	}
}

func TestRootPathResolution(t *testing.T) {
	var mu sync.Mutex
	var parentIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/nd.bizuserres.s/v1/file/get_file_list" {
			http.NotFound(w, r)
			return
		}
		body := decodeTestBody(t, r)
		parentID, _ := body["parentId"].(string)
		mu.Lock()
		parentIDs = append(parentIDs, parentID)
		mu.Unlock()
		var list []map[string]any
		switch parentID {
		case "":
			list = []map[string]any{testFile("dA", "", "A", 0, 2)}
		case "dA":
			list = []map[string]any{testFile("dB", "dA", "B", 0, 2)}
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{
			"code": 0,
			"msg":  "success",
			"data": map[string]any{"total": len(list), "list": list},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{RootPath: "/A/B"})
	entries, err := client.List(context.Background(), "/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %+v", entries)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(parentIDs) != 3 || parentIDs[0] != "" || parentIDs[1] != "dA" || parentIDs[2] != "dB" {
		t.Fatalf("parent ids = %#v", parentIDs)
	}
}

func TestCheckRootVerifiesEffectiveRoot(t *testing.T) {
	var mu sync.Mutex
	var parentIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/nd.bizuserres.s/v1/file/get_file_list" {
			http.NotFound(w, r)
			return
		}
		body := decodeTestBody(t, r)
		parentID, _ := body["parentId"].(string)
		mu.Lock()
		parentIDs = append(parentIDs, parentID)
		mu.Unlock()
		if parentID == "missing" {
			writeTestJSON(t, w, http.StatusOK, map[string]any{"code": 1, "msg": "文件不存在"})
			return
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{
			"code": 0,
			"msg":  "success",
			"data": map[string]any{"total": 0, "list": []any{}},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{RootFolderID: "folder-id", RootPath: "/A/B"})
	if err := client.CheckRoot(context.Background()); err != nil {
		t.Fatalf("CheckRoot with RootFolderID: %v", err)
	}
	mu.Lock()
	if len(parentIDs) != 1 || parentIDs[0] != "folder-id" {
		t.Fatalf("CheckRoot should verify effective root_folder_id, parent ids = %#v", parentIDs)
	}
	parentIDs = nil
	mu.Unlock()

	missing := newTestClient(t, srv, Options{RootFolderID: "missing"})
	if err := missing.CheckRoot(context.Background()); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("CheckRoot missing folder error = %v, want ErrNotFound", err)
	}

	rootPath := newTestClient(t, srv, Options{RootPath: "/A/B"})
	if err := rootPath.CheckRoot(context.Background()); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("CheckRoot missing root_path error = %v, want ErrNotFound", err)
	}
}

func TestAccountInfoAndQuota(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/account/v1/user/me":
			if got := r.Header.Get("Authorization"); got != "Bearer access-1" {
				t.Errorf("Authorization = %q", got)
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"sub":      "user-sub",
				"name":     "Alice",
				"nickname": "alice",
			})
		case "/api/nd.bizassets.s/v1/get_assets":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"totalSpaceSize": 1000, "usedSpaceSize": 400},
			})
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"total": 0, "list": []any{}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{RootFolderID: "root"})
	info, err := client.AccountInfo(context.Background())
	if err != nil {
		t.Fatalf("AccountInfo: %v", err)
	}
	if info.Sub != "user-sub" || info.Name != "Alice" || info.Nickname != "alice" ||
		info.UsedBytes != 400 || info.TotalBytes != 1000 {
		t.Fatalf("unexpected account info: %+v", info)
	}
	if err := client.TestConnection(context.Background()); err != nil {
		t.Fatalf("TestConnection: %v", err)
	}
}

func TestDeviceAuthStates(t *testing.T) {
	tests := []struct {
		name       string
		oauthError string
		status     int
		token      map[string]any
		wantState  DeviceAuthState
		wantSlow   time.Duration
	}{
		{
			name:       "waiting",
			oauthError: "authorization_pending",
			status:     http.StatusBadRequest,
			wantState:  DeviceAuthWaiting,
		},
		{
			name:       "slow_down",
			oauthError: "slow_down",
			status:     http.StatusBadRequest,
			wantState:  DeviceAuthSlowDown,
			wantSlow:   10 * time.Second,
		},
		{
			name:       "expired",
			oauthError: "expired_token",
			status:     http.StatusBadRequest,
			wantState:  DeviceAuthExpired,
		},
		{
			name:       "denied",
			oauthError: "access_denied",
			status:     http.StatusBadRequest,
			wantState:  DeviceAuthDenied,
		},
		{
			name:   "confirmed",
			status: http.StatusOK,
			token: map[string]any{
				"access_token":  "device-access",
				"refresh_token": "device-refresh",
				"sub":           "device-sub",
				"expires_in":    7200,
				"token_type":    "Bearer",
			},
			wantState: DeviceAuthConfirmed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/auth/device/code":
					body := decodeTestBody(t, r)
					if body["client_id"] != DefaultClientID {
						t.Errorf("client_id = %#v", body["client_id"])
					}
					writeTestJSON(t, w, http.StatusOK, map[string]any{
						"device_code":               "device-code",
						"user_code":                 "ABCD-EFGH",
						"verification_uri":          "https://example.test/device",
						"verification_uri_complete": "https://example.test/device?code=ABCD-EFGH",
						"expires_in":                600,
						"interval":                  5,
					})
				case "/v1/auth/token":
					body := decodeTestBody(t, r)
					if body["grant_type"] != "urn:ietf:params:oauth:grant-type:device_code" || body["device_code"] != "device-code" {
						t.Errorf("unexpected poll body: %#v", body)
					}
					if tt.token != nil {
						writeTestJSON(t, w, tt.status, tt.token)
						return
					}
					writeTestJSON(t, w, tt.status, map[string]any{
						"error":             tt.oauthError,
						"error_description": tt.oauthError,
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			session, err := StartDeviceAuth(context.Background(), DeviceAuthConfig{
				AccountBaseURL: srv.URL,
				HTTPClient:     srv.Client(),
			})
			if err != nil {
				t.Fatalf("StartDeviceAuth: %v", err)
			}
			if got := session.QRCodeURL(); got != "https://example.test/device?code=ABCD-EFGH" {
				t.Fatalf("QRCodeURL = %q", got)
			}
			if got := session.ExpiresIn(); got <= 0 || got > 600 {
				t.Fatalf("ExpiresIn = %d", got)
			}
			if got := session.Interval(); got != 5*time.Second {
				t.Fatalf("Interval = %v", got)
			}
			result, err := session.Poll(context.Background())
			if err != nil {
				t.Fatalf("Poll: %v", err)
			}
			if result.State != tt.wantState {
				t.Fatalf("state = %q, want %q", result.State, tt.wantState)
			}
			if tt.wantSlow > 0 && session.Interval() != tt.wantSlow {
				t.Fatalf("slow_down interval = %v, want %v", session.Interval(), tt.wantSlow)
			}
			if tt.wantState == DeviceAuthConfirmed {
				if result.AccessToken != "device-access" || result.RefreshToken != "device-refresh" ||
					result.Sub != "device-sub" || result.ExpiresIn != 7200 {
					t.Fatalf("unexpected confirmed result: %+v", result)
				}
				if err := session.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				if _, err := session.Poll(context.Background()); err == nil {
					t.Fatal("expected Poll after Close to fail")
				}
			}
		})
	}
}

func TestValidateConfigAndErrorMapping(t *testing.T) {
	if err := ValidateConfig(nil); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("nil config error = %v", err)
	}
	if err := ValidateConfig(map[string]string{"access_token": "********"}); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("placeholder error = %v", err)
	}
	if err := ValidateConfig(map[string]string{"refresh_token": "refresh"}); err != nil {
		t.Fatalf("refresh-only config error = %v", err)
	}
	if err := ValidateConfig(map[string]string{
		"access_token":     "access",
		"token_expires_at": "not-a-time",
	}); err == nil {
		t.Fatal("expected invalid expiry error")
	}
	if err := ValidateConfig(map[string]string{
		"access_token": "access",
		"root_path":    `bad\path`,
	}); err == nil {
		t.Fatal("expected invalid root path error")
	}

	client := &Client{}
	if err := client.checkOK(&apiEnvelope{Code: 1, Msg: "文件不存在"}, "stat"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("not found mapping = %v", err)
	}
	if err := client.checkOK(&apiEnvelope{Code: 429, Msg: "too many requests"}, "list"); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("rate limit mapping = %v", err)
	} else {
		var rateErr *provider.RateLimitError
		if !errors.As(err, &rateErr) {
			t.Fatalf("expected RateLimitError, got %T", err)
		}
	}
	if err := client.checkOK(&apiEnvelope{Code: 1, Msg: "unsupported operation"}, "copy"); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("unsupported mapping = %v", err)
	}
	if err := client.checkOK(&apiEnvelope{Code: 156, Msg: "上传已完成"}, "upload"); err == nil {
		t.Fatal("code 156 must not be treated as generic success")
	}
	if err := client.checkOK(&apiEnvelope{Code: 7, Msg: "success"}, "list"); err == nil {
		t.Fatal("non-zero code must fail even when msg is success")
	}
	if err := client.checkOK(&apiEnvelope{Code: 7, Msg: ""}, "list"); err == nil {
		t.Fatal("non-zero code must fail even when msg is empty")
	}
	if err := client.checkOK(&apiEnvelope{Code: 0, Msg: "anything"}, "list"); err != nil {
		t.Fatalf("code 0 should pass: %v", err)
	}
}

func TestTaskWaitHonorsContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/nd.bizuserres.s/v1/file/delete_file":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"taskId": "slow-task"},
			})
		case "/api/nd.bizuserres.s/v1/file/get_file_list":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"total": 1,
					"list":  []map[string]any{testFile("f1", "root", "slow.txt", 1, 1)},
				},
			})
		case "/api/nd.bizuserres.s/v1/get_task_status":
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"status": 1},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{RootFolderID: "root"})
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	err := client.Delete(ctx, "slow.txt")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Delete error = %v, want deadline exceeded", err)
	}
}

func TestDeltaListCapabilitiesAndPacer(t *testing.T) {
	client, err := NewClient(Options{AccessToken: "access"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()
	if _, _, _, err := client.DeltaList(context.Background(), ""); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("DeltaList error = %v", err)
	}
	caps := client.Capabilities()
	if !caps.HasFileID || !caps.SupportsServerMove || caps.SupportsDelta ||
		caps.DefaultConcurrency != 3 || caps.DefaultQPS != 2 {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	if client.Pacer() == nil {
		t.Fatal("Pacer() is nil")
	}
}
