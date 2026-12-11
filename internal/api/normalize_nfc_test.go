package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestTaskNormalizeNFCAPIAndVersionRestore(t *testing.T) {
	srv, _, st, cipher, rootDir := newPhase3TestHarness(t)
	ctx := context.Background()
	h := srv.Handler()

	taskDir := filepath.Join(rootDir, "nfc-task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRemote(ctx, cipher, store.Remote{
		ID:     "rem-nfc-api",
		Name:   "NFC Remote",
		Driver: "webdav",
		Config: map[string]string{"url": "http://127.0.0.1:9999"},
	}); err != nil {
		t.Fatal(err)
	}

	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(fmt.Sprintf(
		`{"remote_id":"rem-nfc-api","local_path":%q,"remote_path":"/nfc","mode":"bidirectional","normalize_nfc":true}`, taskDir))))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create task failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Data store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createResp); err != nil {
		t.Fatal(err)
	}
	if !createResp.Data.NormalizeNFC {
		t.Fatalf("expected created task normalize_nfc=true")
	}

	// Verify StoreEngineAdapter propagates NormalizeNFC to engine.TaskSpec.
	adapter := NewStoreEngineAdapter(st, cipher, nil)
	spec, err := adapter.GetTaskSpec(ctx, createResp.Data.ID)
	if err != nil || !spec.NormalizeNFC {
		t.Fatalf("expected TaskSpec.NormalizeNFC=true, got %v err=%v", spec.NormalizeNFC, err)
	}

	// Verify PUT /api/v1/tasks/{id} toggles normalize_nfc.
	updRec := httptest.NewRecorder()
	h.ServeHTTP(updRec, httptest.NewRequest(http.MethodPut, "/api/v1/tasks/"+createResp.Data.ID, strings.NewReader(`{"normalize_nfc":false}`)))
	if updRec.Code != http.StatusOK {
		t.Fatalf("update task failed: %d %s", updRec.Code, updRec.Body.String())
	}
	gotTask, err := st.GetTask(ctx, createResp.Data.ID)
	if err != nil || gotTask.NormalizeNFC {
		t.Fatalf("expected normalize_nfc=false after update, got %v err=%v", gotTask.NormalizeNFC, err)
	}

	// Verify end-to-end version capture & restore with NFD raw_rel_path on remote.
	srvVer, backend, localPath := setupVersionRestoreServer(t)
	hVer := srvVer.Handler()
	if err := srvVer.store.CreateRemote(ctx, srvVer.cipher, store.Remote{
		ID: "remote-nfc-ver", Name: "QuarkNFC", Driver: "quark",
		Config: map[string]string{"cookie": "cookie=ok", "root_folder_id": "0"},
	}); err != nil {
		t.Fatal(err)
	}
	// Bidirectional tasks cannot share a local folder, so drop the fixture's default task.
	if err := srvVer.store.DeleteTask(ctx, "task"); err != nil {
		t.Fatal(err)
	}
	if err := srvVer.store.CreateTask(ctx, store.SyncTask{
		ID: "task-nfc-ver", RemoteID: "remote-nfc-ver", LocalPath: localPath, RemotePath: "",
		Mode: "bidirectional", NormalizeNFC: true, Enabled: true, Status: "idle",
	}); err != nil {
		t.Fatal(err)
	}

	logicalRel := "dir_\u00e9/caf\u00e9.txt"
	rawRemoteRel := "dir_e\u0301/cafe\u0301.txt"
	if err := srvVer.store.ReplaceRemoteTree(ctx, "task-nfc-ver", 1, []store.TreeRemoteRow{{
		RelPath:    logicalRel,
		RawRelPath: rawRemoteRel,
		EntryType:  "file",
	}}); err != nil {
		t.Fatal(err)
	}
	backend.seed(rawRemoteRel, "v1-old-remote-nfd")
	taskSpec := engine.TaskSpec{ID: "task-nfc-ver", LocalPath: localPath, NormalizeNFC: true}
	if err := srvVer.versions.CaptureRemotePath(ctx, taskSpec, backend, logicalRel, rawRemoteRel, "delete_remote", "run-1"); err != nil {
		t.Fatalf("CaptureRemotePath: %v", err)
	}
	backend.seed(rawRemoteRel, "v2-current-remote-nfd")

	page, err := srvVer.store.ListFileVersions(ctx, store.FileVersionFilter{TaskID: "task-nfc-ver", RelPath: logicalRel, Limit: 10})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("ListFileVersions = %+v, err=%v", page, err)
	}
	ver := page.Items[0]

	targetsRec := httptest.NewRecorder()
	hVer.ServeHTTP(targetsRec, httptest.NewRequest(http.MethodGet,
		"/api/v1/tasks/task-nfc-ver/versions/target?side=remote&rel_path="+url.QueryEscape(logicalRel), nil))
	if targetsRec.Code != http.StatusOK {
		t.Fatalf("GET targets failed: %d %s", targetsRec.Code, targetsRec.Body.String())
	}
	var targetsResp struct {
		Data versionTargetsResponse `json:"data"`
	}
	if err := json.Unmarshal(targetsRec.Body.Bytes(), &targetsResp); err != nil {
		t.Fatal(err)
	}
	if targetsResp.Data.Remote == nil || !targetsResp.Data.Remote.Present {
		t.Fatalf("expected remote target present via raw_rel_path, got %+v", targetsResp.Data.Remote)
	}

	restoreRec := httptest.NewRecorder()
	hVer.ServeHTTP(restoreRec, httptest.NewRequest(http.MethodPost, "/api/v1/versions/"+ver.ID+"/restore",
		strings.NewReader(`{"side":"remote","confirm_overwrite":true}`)))
	if restoreRec.Code != http.StatusOK {
		t.Fatalf("POST restore failed: %d %s", restoreRec.Code, restoreRec.Body.String())
	}
	if got := backend.content(rawRemoteRel); got != "v1-old-remote-nfd" {
		t.Fatalf("restored remote NFD content = %q, want v1-old-remote-nfd", got)
	}
	if _, err := backend.Stat(ctx, logicalRel); err != provider.ErrNotFound {
		t.Fatalf("did not expect duplicate remote NFC file %q, stat err=%v", logicalRel, err)
	}
}
