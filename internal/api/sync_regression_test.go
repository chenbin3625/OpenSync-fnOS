package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

type syncFixture struct {
	backupTestInstance
	sched *engine.Scheduler
	dav   *miniWebDAV
	id    string
}

func newSyncFixture(t *testing.T, mode string, crypt bool) syncFixture {
	t.Helper()
	ctx := t.Context()
	share := t.TempDir()
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", share)
	b := newBackupTestInstance(t, share)
	dav := newMiniWebDAV()
	server := httptest.NewServer(dav)
	t.Cleanup(server.Close)
	factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, nil)
	adapter := NewStoreEngineAdapter(b.srv.store, b.srv.cipher, factory)
	sched := engine.NewScheduler(adapter, adapter, b.srv.WSHub(), engine.WithTickInterval(time.Hour))
	b.srv.SetRuntime(factory, sched)
	if err := sched.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sched.Stop)
	remote := store.Remote{ID: "dav", Name: "WebDAV", Driver: "webdav", Config: map[string]string{"url": server.URL, "vendor": "standard"}}
	task := map[string]any{"mode": mode, "local_path": share, "remote_path": "/sync", "remote_id": remote.ID, "watch_enabled": false, "conflict_policy": "skip", "excluded_categories": []string{"video"}}
	if crypt {
		remote.CryptEnabled = true
		remote.CryptConfig = map[string]string{"filename_encryption": "standard", "directory_name_encryption": "true", "password": testCryptVaultPass, "password2": testCryptVaultSalt}
		task["max_file_size_bytes"] = 1024
	}
	if err := b.srv.store.CreateRemote(ctx, b.srv.cipher, remote); err != nil {
		t.Fatal(err)
	}
	rec := b.do(t, "POST", "/api/v1/tasks", task)
	var created struct {
		Data store.SyncTask `json:"data"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil {
		t.Fatalf("create task: %d %s", rec.Code, rec.Body.String())
	}
	return syncFixture{b, sched, dav, created.Data.ID}
}

func (f syncFixture) put(name, contents string) {
	f.dav.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("PUT", "/sync/"+name, strings.NewReader(contents)))
}

func (f syncFixture) sync(t *testing.T) store.SyncRun {
	t.Helper()
	return triggerAndWaitSyncRun(t, t.Context(), f.handler, f.sched, f.id)
}

func (f syncFixture) checkBlocked(t *testing.T, status string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	rec := f.do(t, "POST", "/api/v1/tasks/"+f.id+"/run", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if err := f.sched.WaitTaskIdle(ctx, f.id); err != nil {
		t.Fatal(err)
	}
	rt, err := f.srv.store.GetTaskRuntime(ctx, f.id)
	if err != nil || rt.Task.Status != status || (status == engine.StatusCircuitOpen && !rt.Task.MirrorPending) {
		t.Fatalf("expected %s, got %+v, %v", status, rt.Task, err)
	}
}

func TestDownloadOnlyNeverRecoversRemoteSwaps(t *testing.T) {
	f := newSyncFixture(t, "download_only", false)
	f.put("original", "original")
	f.sync(t)
	const tmp = ".opensync.tmp.swap.quark.other"
	f.put(tmp, "other")
	f.checkBlocked(t, engine.StatusError)
	f.dav.mu.RLock()
	defer f.dav.mu.RUnlock()
	if string(f.dav.files["/sync/"+tmp].data) != "other" {
		t.Fatal("remote swap changed")
	}
}

func TestMirrorReconfirmsAfterRemoteChange(t *testing.T) {
	f := newSyncFixture(t, "mirror_download", false)
	f.put("original", "original")
	f.sync(t)
	other := newMiniWebDAV()
	other.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("PUT", "/sync/original", strings.NewReader("unrelated data")))
	server := httptest.NewServer(other)
	defer server.Close()
	rec := f.do(t, "PUT", "/api/v1/remotes/dav", map[string]any{"config": map[string]string{"url": server.URL}})
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	f.checkBlocked(t, engine.StatusCircuitOpen)
	if got := readLocalTestFile(t, f.share, "original"); string(got) != "original" {
		t.Fatal("overwrote local file without approval")
	}
}

func TestMirrorReconfirmsAfterCategoryChange(t *testing.T) {
	f := newSyncFixture(t, "mirror_download", false)
	settings := func(ext map[string][]string) {
		r := f.do(t, "PUT", "/api/v1/system/settings", map[string]any{"log_retention_max_entries": 100000, "sync_folders_per_remote": 1, "category_extensions": ext})
		if r.Code != http.StatusOK {
			t.Fatal(r.Code, r.Body.String())
		}
	}
	settings(map[string][]string{"video": {"ts"}})
	f.put("original", "original")
	writeLocalTestFile(t, f.share, "video.ts", []byte("keep-me"))
	f.sync(t)
	settings(map[string][]string{})
	f.checkBlocked(t, engine.StatusCircuitOpen)
	if string(readLocalTestFile(t, f.share, "video.ts")) != "keep-me" {
		t.Fatal("removed file without approval")
	}
}

func TestEncryptedSizeFilterUsesPlaintextOnRescan(t *testing.T) {
	f := newSyncFixture(t, "bidirectional", true)
	for _, size := range []int{1000, 900} {
		writeLocalTestFile(t, f.share, "note.txt", bytes.Repeat([]byte("x"), size))
		if run := f.sync(t); run.UploadedCnt != 1 {
			t.Fatalf("size %d: %+v", size, run)
		}
	}
}

func TestCompressedSizeFilterUsesPlaintextOnRescan(t *testing.T) {
	f := newSyncFixture(t, "bidirectional", false)
	rec := f.do(t, "PUT", "/api/v1/tasks/"+f.id, map[string]any{"compression_enabled": true, "compression_mode": "gzip", "min_file_size_bytes": 1024})
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	for _, size := range []int{8192, 4096} {
		writeLocalTestFile(t, f.share, "compressible.txt", bytes.Repeat([]byte("x"), size))
		if run := f.sync(t); run.UploadedCnt != 1 {
			t.Fatalf("size %d: %+v", size, run)
		}
	}
}

func TestDraftRemovalRefusesAttachedTask(t *testing.T) {
	f := newSyncFixture(t, "bidirectional", false)
	rec := f.do(t, "DELETE", "/api/v1/remotes/dav", nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "REMOTE_IN_USE") {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if _, err := f.srv.store.GetTaskRuntime(t.Context(), f.id); err != nil {
		t.Fatal(err)
	}
}

func TestSkippedConflictKeepRemoteVerifiesBothVersions(t *testing.T) {
	for _, changed := range []string{"local", "remote", "neither"} {
		t.Run(changed, func(t *testing.T) {
			f := newSyncFixture(t, "bidirectional", false)
			writeLocalTestFile(t, f.share, "note.txt", []byte("original"))
			f.sync(t)
			writeLocalTestFile(t, f.share, "note.txt", []byte("local edit"))
			f.put("note.txt", "cloud edit, different size")
			if run := f.sync(t); run.ConflictCnt != 1 {
				t.Fatal(run)
			}
			conflicts, err := f.srv.store.ListConflicts(t.Context(), "open", f.id, 10)
			if err != nil || len(conflicts) != 1 || conflicts[0].ConflictCopyPath != "" {
				t.Fatal(conflicts, err)
			}
			want := "local edit"
			switch changed {
			case "local":
				want = "newer local edit"
				writeLocalTestFile(t, f.share, "note.txt", []byte(want))
			case "remote":
				f.put("note.txt", "more recent cloud edit")
			}
			id := conflicts[0].ID
			rec := f.do(t, "POST", "/api/v1/conflicts/"+id+"/resolve", map[string]string{"action": "keep_remote"})
			if changed == "neither" {
				want = "cloud edit, different size"
				if rec.Code != http.StatusOK {
					t.Fatal(rec.Code, rec.Body.String())
				}
				if run := f.sync(t); run.ConflictCnt+run.UploadedCnt+run.DownloadedCnt+run.DeletedCnt != 0 {
					t.Fatal(run)
				}
			} else {
				if rec.Code != http.StatusConflict {
					t.Fatal(rec.Code, rec.Body.String())
				}
				if c, err := f.srv.store.GetConflict(t.Context(), id); err != nil || c.Status != "open" {
					t.Fatal(c, err)
				}
			}
			if got := string(readLocalTestFile(t, f.share, "note.txt")); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestExportRejectsBackupTooLargeToImport(t *testing.T) {
	b := newBackupTestInstance(t, t.TempDir())
	err := b.srv.store.CreateRemote(context.Background(), b.srv.cipher, store.Remote{ID: "r1", Driver: "webdav", Name: "test", Config: map[string]string{"url": "https://example.invalid"}})
	if err != nil {
		t.Fatal(err)
	}
	err = b.srv.store.CreateTask(context.Background(), store.SyncTask{ID: "t1", RemoteID: "r1", Mode: "bidirectional", LocalPath: b.share, RemotePath: "/", IgnoreRules: []string{strings.Repeat("x", 12<<20)}})
	if err != nil {
		t.Fatal(err)
	}
	r := b.do(t, "POST", "/api/v1/system/config/export", map[string]any{"passphrase": testBackupPassphrase, "admin_password": testBackupAdminPassword})
	if r.Code != http.StatusRequestEntityTooLarge || !strings.Contains(r.Body.String(), "CONFIG_BACKUP_TOO_LARGE") {
		t.Fatalf("export returned HTTP %d with %d bytes", r.Code, r.Body.Len())
	}
}

func TestSkippedConflictKeepLocalRejectsFileReplacedByDir(t *testing.T) {
	f := newSyncFixture(t, "bidirectional", false)
	writeLocalTestFile(t, f.share, "note.txt", []byte("original"))
	f.sync(t)
	writeLocalTestFile(t, f.share, "note.txt", []byte("local edit"))
	f.put("note.txt", "cloud edit, different size")
	if run := f.sync(t); run.ConflictCnt != 1 {
		t.Fatal(run)
	}
	conflicts, err := f.srv.store.ListConflicts(t.Context(), "open", f.id, 10)
	if err != nil || len(conflicts) != 1 || conflicts[0].ConflictCopyPath != "" {
		t.Fatal(conflicts, err)
	}
	// Replace local file with a directory after the conflict was recorded.
	target := filepath.Join(f.share, "note.txt")
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := f.do(t, "POST", "/api/v1/conflicts/"+conflicts[0].ID+"/resolve", map[string]string{"action": "keep_local"})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "CONFLICT_FILES_CHANGED") {
		t.Fatalf("keep_local after file->dir replacement = %d %s, want 409 CONFLICT_FILES_CHANGED", rec.Code, rec.Body.String())
	}
}

// Editing ignore rules through the API resets the cached trees; the following
// watch run must rescan both sides instead of deleting the files it skipped.
func TestIgnoreRuleEditDoesNotDeleteUnscannedFiles(t *testing.T) {
	f := newSyncFixture(t, "bidirectional", false)
	update := func(body map[string]any) {
		t.Helper()
		rec := f.do(t, "PUT", "/api/v1/tasks/"+f.id, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("update task = %d %s", rec.Code, rec.Body.String())
		}
	}
	writeLocalTestFile(t, f.share, "keep.txt", []byte("important"))
	writeLocalTestFile(t, f.share, "docs/old.txt", []byte("old"))
	update(map[string]any{"watch_enabled": true, "delete_policy": "propagate"})
	if seed := f.sync(t); seed.UploadedCnt != 2 {
		t.Fatalf("seed run = %+v, want 2 uploads", seed)
	}

	update(map[string]any{"ignore_rules": []string{"*.bak"}})
	writeLocalTestFile(t, f.share, "docs/new.txt", []byte("new"))

	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := f.srv.store.ListSyncRuns(t.Context(), f.id, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, run := range runs {
			if run.TriggerType != engine.TriggerWatch || run.Status == "running" {
				continue
			}
			f.dav.mu.RLock()
			_, remote := f.dav.files["/sync/keep.txt"]
			f.dav.mu.RUnlock()
			_, localErr := os.Stat(filepath.Join(f.share, "keep.txt"))
			if localErr != nil || !remote || run.DeletedCnt != 0 {
				t.Fatalf("watch run %s deleted=%d uploaded=%d: remote keep.txt=%v local err=%v",
					run.Status, run.DeletedCnt, run.UploadedCnt, remote, localErr)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no watch run finished after the ignore rule edit")
}
