package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

type conflictModeTestBackend struct {
	provider.Backend
	caps         provider.Capabilities
	remoteFiles  map[string]provider.RemoteEntry
	remoteData   map[string][]byte
	putCount     atomic.Int32
	deleteCount  atomic.Int32
	mkdirCount   atomic.Int32
	putReturnSz0 bool
}

func (b *conflictModeTestBackend) Capabilities() provider.Capabilities {
	return b.caps
}

func (b *conflictModeTestBackend) Stat(_ context.Context, rel string) (provider.RemoteEntry, error) {
	e, ok := b.remoteFiles[rel]
	if !ok {
		return provider.RemoteEntry{}, provider.ErrNotFound
	}
	return e, nil
}

func (b *conflictModeTestBackend) Open(_ context.Context, rel string, _ int64) (io.ReadCloser, error) {
	data, ok := b.remoteData[rel]
	if !ok {
		return nil, provider.ErrNotFound
	}
	return io.NopCloser(strings.NewReader(string(data))), nil
}

func (b *conflictModeTestBackend) Put(_ context.Context, rel string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	b.putCount.Add(1)
	data, err := io.ReadAll(r)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	entrySize := int64(len(data))
	if b.putReturnSz0 {
		entrySize = 0
	}
	entry := provider.RemoteEntry{
		RelPath:  rel,
		RemoteID: "rid-" + rel,
		Size:     entrySize,
		ModTime:  modTime,
		ETag:     "etag-uploaded",
	}
	if b.remoteFiles == nil {
		b.remoteFiles = make(map[string]provider.RemoteEntry)
	}
	if b.remoteData == nil {
		b.remoteData = make(map[string][]byte)
	}
	b.remoteFiles[rel] = entry
	b.remoteData[rel] = data
	return entry, nil
}

func (b *conflictModeTestBackend) Delete(_ context.Context, rel string) error {
	b.deleteCount.Add(1)
	delete(b.remoteFiles, rel)
	delete(b.remoteData, rel)
	return nil
}

func (b *conflictModeTestBackend) Mkdir(_ context.Context, rel string) (provider.RemoteEntry, error) {
	b.mkdirCount.Add(1)
	return provider.RemoteEntry{RelPath: rel, IsDir: true}, nil
}

func (b *conflictModeTestBackend) Close() error { return nil }

func setupConflictModeTest(t *testing.T, mode string, compressionEnabled bool, backend *conflictModeTestBackend) (*Server, string, string) {
	t.Helper()
	ctx := t.Context()
	srv, localPath := setupTestServer(t, true)
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "rem-mode", Name: "ModeTest", Driver: "quark",
	}); err != nil {
		t.Fatal(err)
	}
	task := store.SyncTask{
		ID:                 "task-mode",
		RemoteID:           "rem-mode",
		LocalPath:          localPath,
		RemotePath:         "/",
		Mode:               mode,
		CompressionEnabled: compressionEnabled,
		Enabled:            true,
		Status:             engine.StatusIdle,
	}
	if compressionEnabled {
		task.CompressionMode = "gzip"
		task.CompressionLevel = 3
	}
	if err := srv.store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.UpdateTaskCursor(ctx, task.ID, "keep-cursor"); err != nil {
		t.Fatal(err)
	}

	factory := provider.NewFactory(nil, nil, nil)
	factory.SetQuarkOpener(func(context.Context, provider.QuarkOptions) (provider.Backend, error) {
		return backend, nil
	})
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, factory)
	sched := engine.NewScheduler(adapter, conflictTestOpener(func(context.Context) (provider.Backend, bool, error) {
		return backend, false, nil
	}), nil)
	t.Cleanup(sched.Stop)
	srv.SetRuntime(factory, sched)
	return srv, localPath, task.ID
}

func mustLocalMetaJSON(t *testing.T, root, rel string) string {
	t.Helper()
	fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	meta := engine.EntrySnapshot{
		Present:   true,
		EntryType: engine.EntryFile,
		Size:      fi.Size(),
		ModTimeNs: fi.ModTime().UnixNano(),
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func mustRemoteMetaJSON(t *testing.T, entry provider.RemoteEntry) string {
	t.Helper()
	meta := engine.EntrySnapshot{
		Present:   true,
		EntryType: engine.EntryFile,
		Size:      entry.Size,
		ModTimeNs: entry.ModTime.UnixNano(),
		RemoteID:  entry.RemoteID,
		ETag:      entry.ETag,
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestConflictResolutionEnforcesDownloadModes(t *testing.T) {
	for _, mode := range []string{string(engine.ModeDownloadOnly), string(engine.ModeMirrorDownload)} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			remoteTime := time.Unix(1700000100, 0).UTC()
			backend := &conflictModeTestBackend{
				remoteFiles: map[string]provider.RemoteEntry{
					"note.txt": {RelPath: "note.txt", RemoteID: "rid-main", Size: 11, ModTime: remoteTime, ETag: "etag-main"},
					"copy.txt": {RelPath: "copy.txt", RemoteID: "rid-copy", Size: 10, ModTime: remoteTime, ETag: "etag-copy"},
				},
				remoteData: map[string][]byte{
					"note.txt": []byte("remote-body"),
					"copy.txt": []byte("local-copy"),
				},
			}
			srv, localPath, taskID := setupConflictModeTest(t, mode, false, backend)
			writeLocalTestFile(t, localPath, "note.txt", []byte("local-body"))
			writeLocalTestFile(t, localPath, "copy.txt", []byte("local-copy"))
			writeLocalTestFile(t, localPath, "localonly.copy.txt", []byte("local-only"))

			localMeta := mustLocalMetaJSON(t, localPath, "note.txt")
			remoteMeta := mustRemoteMetaJSON(t, backend.remoteFiles["note.txt"])

			// 1. Skipped conflict: keep_local MUST be rejected (would mutate remote).
			if err := srv.store.InsertConflict(ctx, store.ConflictRecord{
				ID: "c-skip-keep-local", TaskID: taskID, RelPath: "note.txt",
				ConflictType: "modify_modify", ResolutionApplied: "skipped",
				LocalMetaJSON: localMeta, RemoteMetaJSON: remoteMeta, Status: "open",
			}); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
				"/api/v1/conflicts/c-skip-keep-local/resolve", strings.NewReader(`{"action":"keep_local"}`)))
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "CONFLICT_MODE_FORBIDDEN") {
				t.Fatalf("download mode keep_local = %d %s, want 409 CONFLICT_MODE_FORBIDDEN", rec.Code, rec.Body.String())
			}
			if backend.putCount.Load() != 0 || backend.deleteCount.Load() != 0 {
				t.Fatalf("remote was mutated: puts=%d deletes=%d", backend.putCount.Load(), backend.deleteCount.Load())
			}
			if rt, err := srv.store.GetTaskRuntime(ctx, taskID); err != nil || rt.RemoteCursor != "keep-cursor" {
				t.Fatalf("rejected conflict cleared cursor: %+v err=%v", rt, err)
			}

			// 2. Copy conflict where remote copy exists: delete_copy and keep_remote MUST be rejected.
			copyInfo, err := os.Lstat(filepath.Join(localPath, "copy.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if err := srv.store.InsertConflict(ctx, store.ConflictRecord{
				ID: "c-copy-remote", TaskID: taskID, RunID: "run-copy", RelPath: "note.txt",
				ConflictCopyPath: "copy.txt", ConflictType: "modify_modify",
				ResolutionApplied: "keep_both_rename_local", Status: "open",
			}); err != nil {
				t.Fatal(err)
			}
			if err := srv.store.CommitFileBaselineAndLog(ctx, taskID, &store.TreeBaselineRow{
				RelPath: "copy.txt", EntryType: "file", Size: copyInfo.Size(),
				LocalModTimeNs: copyInfo.ModTime().UnixNano(),
				RemoteID:       "rid-copy", RemoteSize: 10, RemoteModTimeNs: remoteTime.UnixNano(), RemoteETag: "etag-copy",
			}, "", store.TransferLog{RunID: "run-copy", ActionType: "upload", RelPath: "copy.txt", TargetPath: "note.txt"}); err != nil {
				t.Fatal(err)
			}
			for _, action := range []string{"delete_copy", "keep_remote", "keep_local"} {
				rec = httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
					"/api/v1/conflicts/c-copy-remote/resolve", strings.NewReader(`{"action":"`+action+`"}`)))
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "CONFLICT_MODE_FORBIDDEN") {
					t.Fatalf("download mode %s with remote copy = %d %s, want 409 CONFLICT_MODE_FORBIDDEN", action, rec.Code, rec.Body.String())
				}
			}
			if backend.deleteCount.Load() != 0 || backend.putCount.Load() != 0 {
				t.Fatalf("remote mutated on forbidden actions: puts=%d deletes=%d", backend.putCount.Load(), backend.deleteCount.Load())
			}
			if _, err := os.Stat(filepath.Join(localPath, "copy.txt")); err != nil {
				t.Fatalf("local copy should remain intact: %v", err)
			}

			// 3. Copy conflict where remote copy does NOT exist: delete_copy removes local copy without touching remote.
			loInfo, err := os.Lstat(filepath.Join(localPath, "localonly.copy.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if err := srv.store.InsertConflict(ctx, store.ConflictRecord{
				ID: "c-copy-localonly", TaskID: taskID, RunID: "run-lo", RelPath: "note.txt",
				ConflictCopyPath: "localonly.copy.txt", ConflictType: "modify_modify",
				ResolutionApplied: "keep_both_rename_local", Status: "open",
			}); err != nil {
				t.Fatal(err)
			}
			if err := srv.store.CommitFileBaselineAndLog(ctx, taskID, &store.TreeBaselineRow{
				RelPath: "localonly.copy.txt", EntryType: "file", Size: loInfo.Size(),
				LocalModTimeNs: loInfo.ModTime().UnixNano(),
			}, "", store.TransferLog{RunID: "run-lo", ActionType: "upload", RelPath: "localonly.copy.txt", TargetPath: "note.txt"}); err != nil {
				t.Fatal(err)
			}
			rec = httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
				"/api/v1/conflicts/c-copy-localonly/resolve", strings.NewReader(`{"action":"delete_copy"}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("download mode delete_copy without remote copy = %d %s, want 200", rec.Code, rec.Body.String())
			}
			if backend.deleteCount.Load() != 0 {
				t.Fatalf("remote delete called when remote copy absent: %d", backend.deleteCount.Load())
			}
			if _, err := os.Stat(filepath.Join(localPath, "localonly.copy.txt")); !os.IsNotExist(err) {
				t.Fatalf("expected localonly.copy.txt removed, stat err=%v", err)
			}

			// 4. Skipped conflict: keep_remote downloads locally without mutating remote.
			rec = httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
				"/api/v1/conflicts/c-skip-keep-local/resolve", strings.NewReader(`{"action":"keep_remote"}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("download mode keep_remote on skipped conflict = %d %s, want 200", rec.Code, rec.Body.String())
			}
			if backend.putCount.Load() != 0 || backend.deleteCount.Load() != 0 {
				t.Fatalf("remote mutated during keep_remote: puts=%d deletes=%d", backend.putCount.Load(), backend.deleteCount.Load())
			}
			if got := string(readLocalTestFile(t, localPath, "note.txt")); got != "remote-body" {
				t.Fatalf("local note.txt after keep_remote = %q, want remote-body", got)
			}
		})
	}
}

func TestConflictResolutionEnforcesUploadModes(t *testing.T) {
	for _, mode := range []string{string(engine.ModeUploadOnly), string(engine.ModeMirrorUpload)} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			remoteTime := time.Unix(1700000100, 0).UTC()
			backend := &conflictModeTestBackend{
				remoteFiles: map[string]provider.RemoteEntry{
					"note.txt": {RelPath: "note.txt", RemoteID: "rid-main", Size: 11, ModTime: remoteTime, ETag: "etag-main"},
					"copy.txt": {RelPath: "copy.txt", RemoteID: "rid-copy", Size: 10, ModTime: remoteTime, ETag: "etag-copy"},
				},
				remoteData: map[string][]byte{
					"note.txt": []byte("remote-body"),
					"copy.txt": []byte("local-copy"),
				},
			}
			srv, localPath, taskID := setupConflictModeTest(t, mode, false, backend)
			writeLocalTestFile(t, localPath, "note.txt", []byte("local-body"))
			writeLocalTestFile(t, localPath, "copy.txt", []byte("local-copy"))

			localMeta := mustLocalMetaJSON(t, localPath, "note.txt")
			remoteMeta := mustRemoteMetaJSON(t, backend.remoteFiles["note.txt"])

			// 1. Copy conflict: delete_copy, keep_remote, and keep_local MUST all be rejected (would mutate local).
			if err := srv.store.InsertConflict(ctx, store.ConflictRecord{
				ID: "c-copy", TaskID: taskID, RelPath: "note.txt", ConflictCopyPath: "copy.txt",
				ConflictType: "modify_modify", ResolutionApplied: "keep_both_rename_local", Status: "open",
			}); err != nil {
				t.Fatal(err)
			}
			for _, action := range []string{"delete_copy", "keep_remote", "keep_local"} {
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
					"/api/v1/conflicts/c-copy/resolve", strings.NewReader(`{"action":"`+action+`"}`)))
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "CONFLICT_MODE_FORBIDDEN") {
					t.Fatalf("upload mode %s on copy conflict = %d %s, want 409 CONFLICT_MODE_FORBIDDEN", action, rec.Code, rec.Body.String())
				}
			}
			// acknowledge is allowed.
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
				"/api/v1/conflicts/c-copy/resolve", strings.NewReader(`{"action":"acknowledge"}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("upload mode acknowledge = %d %s, want 200", rec.Code, rec.Body.String())
			}

			// 2. Skipped conflict: keep_remote MUST be rejected; keep_local uploads remote-only and succeeds.
			if err := srv.store.InsertConflict(ctx, store.ConflictRecord{
				ID: "c-skip", TaskID: taskID, RelPath: "note.txt",
				ConflictType: "modify_modify", ResolutionApplied: "skipped",
				LocalMetaJSON: localMeta, RemoteMetaJSON: remoteMeta, Status: "open",
			}); err != nil {
				t.Fatal(err)
			}
			rec = httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
				"/api/v1/conflicts/c-skip/resolve", strings.NewReader(`{"action":"keep_remote"}`)))
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "CONFLICT_MODE_FORBIDDEN") {
				t.Fatalf("upload mode keep_remote on skipped conflict = %d %s, want 409 CONFLICT_MODE_FORBIDDEN", rec.Code, rec.Body.String())
			}
			if got := string(readLocalTestFile(t, localPath, "note.txt")); got != "local-body" {
				t.Fatalf("local note.txt mutated: %q", got)
			}

			rec = httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
				"/api/v1/conflicts/c-skip/resolve", strings.NewReader(`{"action":"keep_local"}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("upload mode keep_local on skipped conflict = %d %s, want 200", rec.Code, rec.Body.String())
			}
			if backend.putCount.Load() != 1 {
				t.Fatalf("expected 1 remote put, got %d", backend.putCount.Load())
			}
			if got := string(readLocalTestFile(t, localPath, "note.txt")); got != "local-body" {
				t.Fatalf("local note.txt changed after keep_local: %q", got)
			}
		})
	}
}

func TestUploadLocalConflictWinnerCompressionDoesNotCopyPlaintextSize(t *testing.T) {
	ctx := t.Context()
	localPath := t.TempDir()
	writeLocalTestFile(t, localPath, "note.txt", []byte("compressible plaintext payload"))
	root, err := os.OpenRoot(localPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	fi, err := root.Lstat("note.txt")
	if err != nil {
		t.Fatal(err)
	}

	backend := &conflictModeTestBackend{putReturnSz0: true}
	rowCompressed, err := uploadLocalConflictWinner(ctx, root, backend, true, "task-comp", "note.txt", "note.txt", fi)
	if err != nil {
		t.Fatalf("compressed uploadLocalConflictWinner: %v", err)
	}
	if rowCompressed.RemoteSize != 0 {
		t.Fatalf("compressed RemoteSize = %d, want 0 when backend reports 0", rowCompressed.RemoteSize)
	}
	if rowCompressed.Size != fi.Size() {
		t.Fatalf("compressed local Size = %d, want %d", rowCompressed.Size, fi.Size())
	}

	rowPlain, err := uploadLocalConflictWinner(ctx, root, backend, false, "task-plain", "note.txt", "note.txt", fi)
	if err != nil {
		t.Fatalf("plain uploadLocalConflictWinner: %v", err)
	}
	if rowPlain.RemoteSize != fi.Size() {
		t.Fatalf("plain RemoteSize = %d, want %d", rowPlain.RemoteSize, fi.Size())
	}
}
