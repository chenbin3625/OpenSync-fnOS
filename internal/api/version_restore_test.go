package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

type versionMemoryBackend struct {
	mu      sync.Mutex
	files   map[string][]byte
	modTime map[string]time.Time
	nextID  int
}

func newVersionMemoryBackend() *versionMemoryBackend {
	return &versionMemoryBackend{files: make(map[string][]byte), modTime: make(map[string]time.Time)}
}

func (b *versionMemoryBackend) Capabilities() provider.Capabilities {
	return provider.Capabilities{PreferredHash: provider.HashSHA256}
}

func (b *versionMemoryBackend) seed(rel string, content string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextID++
	b.files[rel] = []byte(content)
	b.modTime[rel] = time.Now().UTC().Truncate(time.Second).Add(time.Duration(b.nextID) * time.Second)
}

func (b *versionMemoryBackend) content(rel string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.files[rel])
}

func (b *versionMemoryBackend) List(context.Context, string) ([]provider.RemoteEntry, error) {
	return nil, nil
}

func (b *versionMemoryBackend) Stat(_ context.Context, remotePath string) (provider.RemoteEntry, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.files[remotePath]
	if !ok {
		return provider.RemoteEntry{}, provider.ErrNotFound
	}
	sum := sha256.Sum256(data)
	return provider.RemoteEntry{
		RelPath: remotePath, RemoteID: "id-" + remotePath, Size: int64(len(data)),
		ModTime: b.modTime[remotePath], HashAlgo: provider.HashSHA256, Hash: hex.EncodeToString(sum[:]),
		ETag: fmtETag(data),
	}, nil
}

func fmtETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

func (b *versionMemoryBackend) Put(_ context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if size >= 0 && int64(len(data)) != size {
		return provider.RemoteEntry{}, io.ErrShortWrite
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.files[remotePath] = append([]byte(nil), data...)
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}
	b.modTime[remotePath] = modTime
	sum := sha256.Sum256(data)
	return provider.RemoteEntry{
		RelPath: remotePath, RemoteID: "id-" + remotePath, Size: int64(len(data)),
		ModTime: modTime, HashAlgo: provider.HashSHA256, Hash: hex.EncodeToString(sum[:]), ETag: fmtETag(data),
	}, nil
}

func (b *versionMemoryBackend) Open(_ context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.files[remotePath]
	if !ok {
		return nil, provider.ErrNotFound
	}
	if offset < 0 || offset > int64(len(data)) {
		return nil, io.ErrUnexpectedEOF
	}
	return io.NopCloser(bytes.NewReader(data[offset:])), nil
}

func (b *versionMemoryBackend) Mkdir(_ context.Context, remotePath string) (provider.RemoteEntry, error) {
	return provider.RemoteEntry{RelPath: remotePath, IsDir: true}, nil
}

func (b *versionMemoryBackend) Delete(_ context.Context, remotePath string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.files[remotePath]; !ok {
		return provider.ErrNotFound
	}
	delete(b.files, remotePath)
	delete(b.modTime, remotePath)
	return nil
}

func (b *versionMemoryBackend) Move(_ context.Context, srcPath, dstPath string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.files[srcPath]
	if !ok {
		return provider.ErrNotFound
	}
	b.files[dstPath] = data
	b.modTime[dstPath] = b.modTime[srcPath]
	delete(b.files, srcPath)
	delete(b.modTime, srcPath)
	return nil
}

func (b *versionMemoryBackend) DeltaList(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

func (b *versionMemoryBackend) TestConnection(context.Context) error { return nil }
func (b *versionMemoryBackend) Close() error                         { return nil }

func setupVersionRestoreServer(t *testing.T) (*Server, *versionMemoryBackend, string) {
	t.Helper()
	srv, localPath := setupTestServer(t, true)
	ctx := context.Background()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: "remote", Name: "Version Remote", Driver: "quark"}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateTask(ctx, store.SyncTask{
		ID: "task", RemoteID: "remote", LocalPath: localPath, RemotePath: "",
		Mode: string(engine.ModeBidirectional), Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	backend := newVersionMemoryBackend()
	factory := provider.NewFactory(nil, nil, nil)
	factory.SetQuarkOpener(func(context.Context, provider.QuarkOptions) (provider.Backend, error) {
		return backend, nil
	})
	srv.SetRuntime(factory, nil)
	return srv, backend, localPath
}

func captureLocalVersionFixture(t *testing.T, srv *Server, localPath string) store.FileVersion {
	t.Helper()
	const rel = "report.txt"
	if err := os.WriteFile(filepath.Join(localPath, rel), []byte("archived local"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(localPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	task := engine.TaskSpec{ID: "task", LocalPath: localPath}
	if err := srv.versions.CaptureLocal(context.Background(), task, root, rel, "upload", "run-1"); err != nil {
		t.Fatalf("CaptureLocal: %v", err)
	}
	page, err := srv.store.ListFileVersions(context.Background(), store.FileVersionFilter{TaskID: "task", Limit: 10})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("ListFileVersions = %+v, %v", page, err)
	}
	return page.Items[0]
}

func decodeErrorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return body.Error.Code
}

func TestVersionManagerCapturesLocalAndRemoteArchives(t *testing.T) {
	srv, backend, localPath := setupVersionRestoreServer(t)
	ctx := context.Background()
	localVersion := captureLocalVersionFixture(t, srv, localPath)
	archive, err := srv.versions.OpenArchive(localVersion.StorageKey)
	if err != nil {
		t.Fatalf("OpenArchive(local): %v", err)
	}
	data, err := io.ReadAll(archive)
	_ = archive.Close()
	if err != nil || string(data) != "archived local" {
		t.Fatalf("local archive = %q, %v", data, err)
	}

	backend.seed("remote.txt", "archived remote")
	if err := srv.versions.CaptureRemote(ctx, engine.TaskSpec{ID: "task", RemotePath: "/Sync"}, backend, "remote.txt", "upload", "run-2"); err != nil {
		t.Fatalf("CaptureRemote: %v", err)
	}
	page, err := srv.store.ListFileVersions(ctx, store.FileVersionFilter{TaskID: "task", Side: store.FileVersionSideRemote})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("remote versions = %+v, %v", page, err)
	}
	archive, err = srv.versions.OpenArchive(page.Items[0].StorageKey)
	if err != nil {
		t.Fatalf("OpenArchive(remote): %v", err)
	}
	data, err = io.ReadAll(archive)
	_ = archive.Close()
	if err != nil || string(data) != "archived remote" {
		t.Fatalf("remote archive = %q, %v", data, err)
	}
}

func TestRestoreLocalVersionWithConfirmationAndDrift(t *testing.T) {
	srv, backend, localPath := setupVersionRestoreServer(t)
	version := captureLocalVersionFixture(t, srv, localPath)
	const rel = "report.txt"
	backend.seed(rel, "remote current")
	target := filepath.Join(localPath, rel)
	if err := os.WriteFile(target, []byte("current local"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(localPath)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := localVersionTarget(root, rel)
	_ = root.Close()
	if err != nil {
		t.Fatal(err)
	}
	handler := srv.Handler()
	body := func(confirm bool, exp versionTarget) string {
		raw, _ := json.Marshal(map[string]any{
			"side": "local", "confirm_overwrite": confirm, "expected_local": exp,
		})
		return string(raw)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/versions/"+version.ID+"/restore", strings.NewReader(body(false, expected))))
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "VERSION_OVERWRITE_CONFIRMATION_REQUIRED" {
		t.Fatalf("unconfirmed restore = %d %s", rec.Code, rec.Body.String())
	}
	if got, _ := os.ReadFile(target); string(got) != "current local" {
		t.Fatalf("unconfirmed restore changed file: %q", got)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/versions/"+version.ID+"/restore", strings.NewReader(body(true, expected))))
	if rec.Code != http.StatusOK {
		t.Fatalf("confirmed restore = %d %s", rec.Code, rec.Body.String())
	}
	if got, _ := os.ReadFile(target); string(got) != "archived local" {
		t.Fatalf("restored file = %q", got)
	}
	baseline, err := srv.store.LoadBaseline(context.Background(), "task")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := baseline[rel]; !ok {
		t.Fatalf("baseline missing restored path: %+v", baseline)
	}

	if err := os.WriteFile(target, []byte("drifted"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/versions/"+version.ID+"/restore", strings.NewReader(body(true, expected))))
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "VERSION_TARGET_CHANGED" {
		t.Fatalf("drifted restore = %d %s", rec.Code, rec.Body.String())
	}
}

func TestRestoreRemoteVersion(t *testing.T) {
	srv, backend, _ := setupVersionRestoreServer(t)
	ctx := context.Background()
	backend.seed("remote.txt", "archived remote")
	if err := srv.versions.CaptureRemote(ctx, engine.TaskSpec{ID: "task"}, backend, "remote.txt", "upload", "run-1"); err != nil {
		t.Fatal(err)
	}
	page, err := srv.store.ListFileVersions(ctx, store.FileVersionFilter{TaskID: "task", Side: store.FileVersionSideRemote})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("versions = %+v, %v", page, err)
	}
	version := page.Items[0]
	backend.seed("remote.txt", "current remote")
	expected, err := remoteVersionTarget(ctx, backend, "remote.txt")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"side": "remote", "confirm_overwrite": true, "expected_remote": expected,
	})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/versions/"+version.ID+"/restore", bytes.NewReader(raw)))
	if rec.Code != http.StatusOK {
		t.Fatalf("restore remote = %d %s", rec.Code, rec.Body.String())
	}
	if got := backend.content("remote.txt"); got != "archived remote" {
		t.Fatalf("remote content = %q", got)
	}
}

func TestRestoreRejectsCorruptedArchive(t *testing.T) {
	srv, _, localPath := setupVersionRestoreServer(t)
	version := captureLocalVersionFixture(t, srv, localPath)
	const rel = "report.txt"
	root, err := os.OpenRoot(localPath)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := localVersionTarget(root, rel)
	_ = root.Close()
	if err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(srv.versions.Root(), filepath.FromSlash(version.StorageKey))
	if err := os.WriteFile(archivePath, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"side": "local", "confirm_overwrite": true, "expected_local": expected,
	})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/versions/"+version.ID+"/restore", bytes.NewReader(raw)))
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "VERSION_ARCHIVE_CORRUPTED" {
		t.Fatalf("corrupt restore = %d %s", rec.Code, rec.Body.String())
	}
}

func TestRestoreBlocksWhenTaskOperationLocked(t *testing.T) {
	srv, _, localPath := setupVersionRestoreServer(t)
	version := captureLocalVersionFixture(t, srv, localPath)
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)
	sched := engine.NewScheduler(adapter, adapter, nil)
	t.Cleanup(sched.Stop)
	srv.SetRuntime(srv.factory, sched)
	opCtx, release, err := sched.AcquireTaskForConflict(context.Background(), "task", time.Second)
	if err != nil {
		t.Fatalf("AcquireTaskForConflict: %v", err)
	}
	if opCtx.Err() != nil {
		t.Fatal("operation context unexpectedly canceled")
	}
	defer release(false)
	raw, _ := json.Marshal(map[string]any{"side": "local", "confirm_overwrite": true})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/versions/"+version.ID+"/restore", bytes.NewReader(raw)))
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "TASK_OPERATION_BUSY" {
		t.Fatalf("locked restore = %d %s", rec.Code, rec.Body.String())
	}
}

func TestVersionAPIAValidation(t *testing.T) {
	srv, _, localPath := setupVersionRestoreServer(t)
	handler := srv.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/versions?side=bad", nil))
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "INVALID_VERSION_SIDE" {
		t.Fatalf("invalid side = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/versions/missing/restore", strings.NewReader(`{"side":"local"}`)))
	if rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "VERSION_NOT_FOUND" {
		t.Fatalf("missing version = %d %s", rec.Code, rec.Body.String())
	}

	version := captureLocalVersionFixture(t, srv, localPath)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/versions/"+version.ID+"/restore", strings.NewReader(`{"side":"nope"}`)))
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "INVALID_VERSION_SIDE" {
		t.Fatalf("invalid restore side = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/task/versions/target?rel_path=../escape", nil))
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "INVALID_VERSION_PATH" {
		t.Fatalf("invalid path = %d %s", rec.Code, rec.Body.String())
	}
}

func TestRestoreLocalVersionRejectsMissingArchiveRow(t *testing.T) {
	srv, _, localPath := setupVersionRestoreServer(t)
	version := captureLocalVersionFixture(t, srv, localPath)
	key, err := srv.store.DeleteFileVersion(context.Background(), version.ID)
	if err != nil {
		t.Fatal(err)
	}
	if key == "" {
		t.Fatal("expected storage key")
	}
	raw, _ := json.Marshal(map[string]any{"side": "local", "confirm_overwrite": true})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/versions/"+version.ID+"/restore", bytes.NewReader(raw)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("deleted row restore = %d %s", rec.Code, rec.Body.String())
	}
}
