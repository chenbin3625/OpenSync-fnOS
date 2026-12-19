package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/guangyapan"
)

type guangyapanTestOpener struct {
	client *guangyapan.Client
}

func (o guangyapanTestOpener) OpenBackend(context.Context, string, string) (provider.Backend, bool, error) {
	return o.client, false, nil
}

// guangyapanDeleteTestAPI emulates the GuangYaPan API closely enough to
// exercise upload followed by a bidirectional local deletion. Uploads are
// instant-upload tasks and the server assigns its own utime, which differs
// from the local file mtime.
type guangyapanDeleteTestAPI struct {
	t *testing.T

	mu           sync.Mutex
	baseURL      string
	entries      map[string]map[string]any
	pendingName  string
	pendingDir   string
	pendingSize  int64
	nextUploadID int
	deleteCalls  int
	downloads    int
}

func newGuangyaPanDeleteTestAPI(t *testing.T) (*guangyapanDeleteTestAPI, *httptest.Server) {
	t.Helper()
	api := &guangyapanDeleteTestAPI{
		t:            t,
		entries:      make(map[string]map[string]any),
		nextUploadID: 1,
	}
	srv := httptest.NewServer(http.HandlerFunc(api.handle))
	api.baseURL = srv.URL
	t.Cleanup(srv.Close)
	return api, srv
}

func (a *guangyapanDeleteTestAPI) writeJSON(w http.ResponseWriter, value any) {
	a.t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		a.t.Errorf("encode response: %v", err)
	}
}

func (a *guangyapanDeleteTestAPI) decodeBody(r *http.Request) map[string]any {
	a.t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		a.t.Errorf("decode request body: %v", err)
	}
	return body
}

func (a *guangyapanDeleteTestAPI) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/download/a.txt" {
		a.mu.Lock()
		a.downloads++
		a.mu.Unlock()
		_, _ = w.Write([]byte("hello guangyapan"))
		return
	}
	switch r.URL.Path {
	case "/api/nd.bizuserres.s/v1/file/get_file_list":
		body := a.decodeBody(r)
		parentID, _ := body["parentId"].(string)
		page, _ := body["page"].(float64)
		a.mu.Lock()
		items := make([]map[string]any, 0)
		if int(page) == 0 {
			for _, item := range a.entries {
				if item["parentId"] == parentID {
					items = append(items, item)
				}
			}
		}
		total := len(items)
		a.mu.Unlock()
		a.writeJSON(w, map[string]any{
			"code": 0,
			"msg":  "success",
			"data": map[string]any{"total": total, "list": items},
		})
	case "/api/nd.bizuserres.s/v1/get_res_center_token":
		body := a.decodeBody(r)
		name, _ := body["name"].(string)
		parentID, _ := body["parentId"].(string)
		var size int64
		if res, ok := body["res"].(map[string]any); ok {
			if n, ok := res["fileSize"].(float64); ok {
				size = int64(n)
			}
		}
		a.mu.Lock()
		a.pendingName = name
		a.pendingDir = parentID
		a.pendingSize = size
		a.mu.Unlock()
		a.writeJSON(w, map[string]any{
			"code": 156,
			"msg":  "秒传成功",
			"data": map[string]any{"taskId": "upload-task"},
		})
	case "/api/nd.bizuserres.s/v1/file/get_info_by_task_id":
		a.mu.Lock()
		id := fmt.Sprintf("gyp-file-%d", a.nextUploadID)
		a.nextUploadID++
		a.entries[id] = map[string]any{
			"fileId":   id,
			"parentId": a.pendingDir,
			"fileName": a.pendingName,
			"fileSize": a.pendingSize,
			"resType":  1,
			"ctime":    1700000000,
			"utime":    1700000100,
		}
		a.mu.Unlock()
		a.writeJSON(w, map[string]any{
			"code": 0,
			"msg":  "success",
			"data": map[string]any{"fileId": id},
		})
	case "/api/nd.bizuserres.s/v1/file/delete_file":
		body := a.decodeBody(r)
		rawIDs, _ := body["fileIds"].([]any)
		a.mu.Lock()
		a.deleteCalls++
		for _, raw := range rawIDs {
			id, _ := raw.(string)
			delete(a.entries, id)
		}
		a.mu.Unlock()
		a.writeJSON(w, map[string]any{
			"code": 0,
			"msg":  "success",
			"data": map[string]any{"taskId": "delete-task"},
		})
	case "/api/nd.bizuserres.s/v1/get_task_status":
		a.writeJSON(w, map[string]any{
			"code": 0,
			"msg":  "success",
			"data": map[string]any{"status": 2},
		})
	case "/api/nd.bizuserres.s/v1/get_res_download_url":
		a.writeJSON(w, map[string]any{
			"code": 0,
			"msg":  "success",
			"data": map[string]any{"signedURL": a.baseURL + "/download/a.txt"},
		})
	default:
		http.NotFound(w, r)
	}
}

func (a *guangyapanDeleteTestAPI) hasFile(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, item := range a.entries {
		if item["fileName"] == name {
			return true
		}
	}
	return false
}

func (a *guangyapanDeleteTestAPI) deleteCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.deleteCalls
}

func TestGuangYaPanBidirectionalLocalDeleteSyncsRemote(t *testing.T) {
	api, srv := newGuangyaPanDeleteTestAPI(t)
	client, err := guangyapan.NewClient(guangyapan.Options{
		AccessToken:  "access-token",
		RootFolderID: "root",
		APIBaseURL:   srv.URL + "/api",
		HTTPClient:   srv.Client(),
		RateLimitQPS: 1000,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	localRoot := t.TempDir()
	rel := "a.txt"
	abs := writeLocalFile(t, localRoot, rel, "hello guangyapan")
	// Ensure the local mtime is distinct from the server-assigned utime.
	oldTime, err := time.Parse(time.RFC3339, "2020-01-02T03:04:05Z")
	if err != nil {
		t.Fatalf("parse time: %v", err)
	}
	if err := os.Chtimes(abs, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	store := newMockStateStore()
	store.addTask(TaskSpec{
		ID:                  "task-gyp-delete",
		RemoteID:            "rem-gyp",
		LocalPath:           localRoot,
		RemotePath:          "/",
		Mode:                ModeBidirectional,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		Concurrency:         2,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(store, guangyapanTestOpener{client: client}, &mockEventSink{})
	defer sched.Stop()

	runAndWait(t, sched, "task-gyp-delete")
	run1 := store.lastRun()
	if run1.Status != RunStatusSuccess || run1.UploadedCnt != 1 {
		t.Fatalf("initial sync = %+v, want success with 1 upload", run1)
	}
	if !api.hasFile(rel) {
		t.Fatalf("expected %q on remote after upload", rel)
	}

	if err := os.Remove(filepath.Join(localRoot, rel)); err != nil {
		t.Fatalf("remove local file: %v", err)
	}

	runAndWait(t, sched, "task-gyp-delete")
	run2 := store.lastRun()
	if run2.Status != RunStatusSuccess || run2.DeletedCnt != 1 {
		t.Fatalf("delete sync = %+v (downloads=%d), want success with DeletedCnt=1", run2, api.downloads)
	}
	if api.hasFile(rel) {
		t.Fatalf("local deletion was not propagated to remote; delete_file calls=%d", api.deleteCount())
	}
	if _, err := os.Stat(filepath.Join(localRoot, rel)); !os.IsNotExist(err) {
		t.Fatalf("local file was unexpectedly recreated: err=%v", err)
	}
}
