package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func specIgnores(t *testing.T, spec engine.TaskSpec, rel string) bool {
	t.Helper()
	return engine.NewIgnoreMatcher(spec.IgnoreRules).Match(rel, false)
}

func TestTaskCategoryFilterAPI(t *testing.T) {
	srv, _, st, cipher, rootDir := newPhase3TestHarness(t)
	ctx := context.Background()
	h := srv.Handler()

	taskDir := filepath.Join(rootDir, "cat-task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRemote(ctx, cipher, store.Remote{
		ID: "rem-cat", Name: "Cat Remote", Driver: "webdav",
		Config: map[string]string{"url": "http://127.0.0.1:9999"},
	}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(fmt.Sprintf(
		`{"remote_id":"rem-cat","local_path":%q,"remote_path":"/cat","mode":"upload_only","excluded_categories":["music"]}`, taskDir))))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_EXCLUDED_CATEGORIES") {
		t.Fatalf("unknown category on create: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(fmt.Sprintf(
		`{"remote_id":"rem-cat","local_path":%q,"remote_path":"/cat","mode":"upload_only","ignore_rules":["*.log","!keep.mp4"],"excluded_categories":["video"]}`, taskDir))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(created.Data.ExcludedCategories, []string{"video"}) {
		t.Fatalf("created categories = %v", created.Data.ExcludedCategories)
	}
	if !slices.Equal(created.Data.IgnoreRules, []string{"*.log", "!keep.mp4"}) {
		t.Fatalf("user ignore rules must stay untouched, got %v", created.Data.IgnoreRules)
	}

	adapter := NewStoreEngineAdapter(st, cipher, nil)
	spec, err := adapter.GetTaskSpec(ctx, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]bool{
		"a.mp4": true, "dir/B.MKV": true, "x.log": true, "keep.mp4": false, "a.ts": false, "a.txt": false,
	} {
		if got := specIgnores(t, spec, rel); got != want {
			t.Errorf("ignore(%q) = %v, want %v (rules %v)", rel, got, want, spec.IgnoreRules)
		}
	}

	// A custom extension added to the category in global settings takes effect
	// and resets the task's cached scan state.
	if err := st.UpdateTaskCursor(ctx, created.Data.ID, "cursor-before"); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(
		`{"log_retention_max_entries":100000,"version_retention_days":30,"version_max_per_path":15,"sync_folders_per_remote":1,"category_extensions":{"video":[".TS","mp4"]}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings: %d %s", rec.Code, rec.Body.String())
	}
	settings, err := st.GetSettings(ctx)
	if err != nil || !slices.Equal(settings.CategoryExtensions["video"], []string{"ts"}) {
		t.Fatalf("saved category extensions = %v err=%v", settings.CategoryExtensions, err)
	}
	rt, err := st.GetTaskRuntime(ctx, created.Data.ID)
	if err != nil || rt.RemoteCursor != "" {
		t.Fatalf("task scan state not reset after extension change: cursor=%q err=%v", rt.RemoteCursor, err)
	}
	spec, err = adapter.GetTaskSpec(ctx, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !specIgnores(t, spec, "Record.TS") {
		t.Fatalf("custom extension not applied: %v", spec.IgnoreRules)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(
		`{"log_retention_max_entries":100000,"version_retention_days":30,"version_max_per_path":15,"sync_folders_per_remote":1,"category_extensions":{"video":["a/b"]}}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_CATEGORY_EXTENSIONS") {
		t.Fatalf("invalid extension accepted: %d %s", rec.Code, rec.Body.String())
	}

	// Clearing the category via PUT /tasks removes the generated rules.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+created.Data.ID, strings.NewReader(`{"excluded_categories":[]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("update task: %d %s", rec.Code, rec.Body.String())
	}
	spec, err = adapter.GetTaskSpec(ctx, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	if specIgnores(t, spec, "a.mp4") || !specIgnores(t, spec, "x.log") {
		t.Fatalf("rules after clearing categories = %v", spec.IgnoreRules)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/file-categories", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list categories: %d %s", rec.Code, rec.Body.String())
	}
	var cats struct {
		Data []struct {
			ID                string   `json:"id"`
			DefaultExtensions []string `json:"default_extensions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cats); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range cats.Data {
		ids = append(ids, c.ID)
	}
	if !slices.Equal(ids, []string{"image", "video", "audio", "document", "archive", "online_doc"}) {
		t.Fatalf("category ids = %v", ids)
	}
}
