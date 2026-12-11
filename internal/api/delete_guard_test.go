package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestTaskDeleteGuardCountsAPI(t *testing.T) {
	srv, _, st, cipher, rootDir := newPhase3TestHarness(t)
	ctx := context.Background()
	h := srv.Handler()

	taskDir := filepath.Join(rootDir, "guard-task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRemote(ctx, cipher, store.Remote{
		ID: "rem-guard", Name: "Guard Remote", Driver: "webdav",
		Config: map[string]string{"url": "http://127.0.0.1:9999"},
	}); err != nil {
		t.Fatal(err)
	}

	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(fmt.Sprintf(
		`{"remote_id":"rem-guard","local_path":%q,"remote_path":"/guard","mode":"bidirectional"}`, taskDir))))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create task failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Data store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createResp); err != nil {
		t.Fatal(err)
	}
	id := createResp.Data.ID
	if createResp.Data.MassDeleteMinCount != 50 || createResp.Data.DirDeleteMinCount != 10 {
		t.Fatalf("defaults = %d/%d, want 50/10", createResp.Data.MassDeleteMinCount, createResp.Data.DirDeleteMinCount)
	}

	updRec := httptest.NewRecorder()
	h.ServeHTTP(updRec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+id,
		strings.NewReader(`{"mass_delete_min_count":20,"dir_delete_min_count":5}`)))
	if updRec.Code != http.StatusOK {
		t.Fatalf("update task failed: %d %s", updRec.Code, updRec.Body.String())
	}
	got, err := st.GetTask(ctx, id)
	if err != nil || got.MassDeleteMinCount != 20 || got.DirDeleteMinCount != 5 {
		t.Fatalf("stored = %d/%d err=%v, want 20/5", got.MassDeleteMinCount, got.DirDeleteMinCount, err)
	}
	spec, err := NewStoreEngineAdapter(st, cipher, nil).GetTaskSpec(ctx, id)
	if err != nil || spec.MassDeleteMinCount != 20 || spec.DirDeleteMinCount != 5 {
		t.Fatalf("TaskSpec = %d/%d err=%v, want 20/5", spec.MassDeleteMinCount, spec.DirDeleteMinCount, err)
	}

	// 0 restores the defaults; negative values are rejected.
	updRec = httptest.NewRecorder()
	h.ServeHTTP(updRec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+id,
		strings.NewReader(`{"mass_delete_min_count":0,"dir_delete_min_count":0}`)))
	if updRec.Code != http.StatusOK {
		t.Fatalf("reset update failed: %d %s", updRec.Code, updRec.Body.String())
	}
	if got, _ = st.GetTask(ctx, id); got.MassDeleteMinCount != 50 || got.DirDeleteMinCount != 10 {
		t.Fatalf("reset = %d/%d, want 50/10", got.MassDeleteMinCount, got.DirDeleteMinCount)
	}
	updRec = httptest.NewRecorder()
	h.ServeHTTP(updRec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+id,
		strings.NewReader(`{"mass_delete_min_count":-1}`)))
	if updRec.Code != http.StatusBadRequest {
		t.Fatalf("negative min count: got %d, want 400", updRec.Code)
	}
}
