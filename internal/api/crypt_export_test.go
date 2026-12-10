package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/walk"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const testExportAdminPassword = "fnos-admin-pass"

type cryptExportFixtureTask struct {
	id, remotePath, compressionMode string
	files                           map[string][]byte
}

type cryptExportResponse struct {
	Data provider.CryptExport `json:"data"`
	Err  *struct {
		Code string `json:"code"`
	} `json:"error"`
}

// setupCryptExportFixture uploads data through OpenSync's own crypt (+compress)
// stack into a WebDAV server and returns the server, its ciphertext store and
// the task fixtures.
func setupCryptExportFixture(t *testing.T) (*Server, *miniWebDAV, string, []cryptExportFixtureTask) {
	t.Helper()
	ctx := t.Context()
	srv, localRoot := setupTestServer(t, true)
	srv.verifyAdminPassword = func(_ context.Context, _, password string) error {
		if password != testExportAdminPassword {
			return errAdminPasswordInvalid
		}
		return nil
	}

	dav := newMiniWebDAV()
	davSrv := httptest.NewServer(dav)
	t.Cleanup(davSrv.Close)

	remoteID := "rem-export-" + strings.ReplaceAll(strings.ToLower(t.Name()), "/", "-")
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID:           remoteID,
		Name:         "加密 WebDAV",
		Driver:       "webdav",
		CryptEnabled: true,
		Config: map[string]string{
			"url": davSrv.URL, "vendor": "other", "user": testWebDAVUser, "pass": testWebDAVPass,
		},
		CryptConfig: map[string]string{
			"filename_encryption":       "standard",
			"directory_name_encryption": "true",
			"password":                  testCryptVaultPass,
			"password2":                 testCryptVaultSalt,
		},
	}); err != nil {
		t.Fatal(err)
	}

	tasks := []cryptExportFixtureTask{
		{id: "task-docs", remotePath: "/vault/docs", files: map[string][]byte{
			"report.txt":     []byte("季度报告 plaintext marker DOCS-ALPHA\n"),
			"深层/目录/中文文件名.md": buildDeterministicBytes(70*1024+11, "DOCS-MULTI-BLOCK-"),
			"empty.bin":      {},
		}},
		{id: "task-gzip", remotePath: "/vault/gzip", compressionMode: "gzip", files: map[string][]byte{
			"logs/app.log": bytes.Repeat([]byte("GZIP-COMPRESSIBLE-LINE\n"), 4096),
		}},
		{id: "task-zstd", remotePath: "/vault/zstd", compressionMode: "zstd", files: map[string][]byte{
			"photos/raw.dat": buildDeterministicBytes(130*1024+7, "ZSTD-PHOTO-"),
		}},
	}

	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, provider.NewFactory(provider.GlobalConfigStorage(), nil, nil))
	for _, task := range tasks {
		localPath := filepath.Join(localRoot, task.id)
		if err := os.MkdirAll(localPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := srv.store.CreateTask(ctx, store.SyncTask{
			ID: task.id, RemoteID: remoteID, LocalPath: localPath, RemotePath: task.remotePath,
			Mode: "upload_only", CompressionEnabled: task.compressionMode != "", CompressionMode: task.compressionMode,
		}); err != nil {
			t.Fatal(err)
		}
		backend, _, err := adapter.OpenTaskBackend(ctx, remoteID, task.remotePath, task.compressionMode != "", task.compressionMode, 0)
		if err != nil {
			t.Fatalf("open task backend %s: %v", task.id, err)
		}
		for rel, data := range task.files {
			if _, err := backend.Put(ctx, rel, bytes.NewReader(data), int64(len(data)), time.Unix(1_700_000_000, 0)); err != nil {
				t.Fatalf("put %s/%s: %v", task.id, rel, err)
			}
		}
		_ = backend.Close()
	}
	dav.mu.RLock()
	for p, f := range dav.files {
		for _, name := range []string{"report.txt", "中文文件名", "app.log", "raw.dat", "logs", "photos"} {
			if strings.Contains(p, name) {
				t.Fatalf("ciphertext path %q leaks plaintext name %q", p, name)
			}
		}
		for _, marker := range []string{"DOCS-ALPHA", "GZIP-COMPRESSIBLE-LINE", "ZSTD-PHOTO-"} {
			if bytes.Contains(f.data, []byte(marker)) {
				t.Fatalf("ciphertext %q leaks plaintext marker %q", p, marker)
			}
		}
	}
	dav.mu.RUnlock()
	return srv, dav, remoteID, tasks
}

func exportCrypt(t *testing.T, srv *Server, remoteID, password, mode string) (*httptest.ResponseRecorder, cryptExportResponse) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"admin_password": password, "mode": mode})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/"+remoteID+"/crypt-export", bytes.NewReader(body)))
	var resp cryptExportResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec, resp
}

func TestCryptExportRequiresAdminPassword(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	calls := 0
	srv.verifyAdminPassword = func(_ context.Context, _, password string) error {
		calls++
		if password != testExportAdminPassword {
			return errAdminPasswordInvalid
		}
		return nil
	}
	ctx := t.Context()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "enc", Name: "enc", Driver: "webdav", CryptEnabled: true,
		Config:      map[string]string{"url": "https://dav.example.com/", "user": "u", "pass": "p"},
		CryptConfig: map[string]string{"password": "vault", "filename_encryption": "standard", "directory_name_encryption": "true"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: "plain", Name: "plain", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}

	if rec, resp := exportCrypt(t, srv, "enc", "", ""); rec.Code != http.StatusBadRequest || resp.Err == nil || resp.Err.Code != "ADMIN_PASSWORD_REQUIRED" {
		t.Fatalf("missing password: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := exportCrypt(t, srv, "plain", testExportAdminPassword, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("plain remote export = %d %s", rec.Code, rec.Body.String())
	}
	for i := 0; i < adminPasswordMaxFailures; i++ {
		rec, resp := exportCrypt(t, srv, "enc", "wrong", "")
		if rec.Code != http.StatusForbidden || resp.Err == nil || resp.Err.Code != "ADMIN_PASSWORD_INVALID" {
			t.Fatalf("wrong password #%d: %d %s", i, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "password =") {
			t.Fatal("rejected export leaked crypt config")
		}
	}
	callsBeforeLock := calls
	if rec, _ := exportCrypt(t, srv, "enc", testExportAdminPassword, ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("locked export = %d %s", rec.Code, rec.Body.String())
	}
	if calls != callsBeforeLock {
		t.Fatal("locked guard still invoked the password verifier")
	}

	srv.adminPasswordGuard = adminPasswordGuard{}
	rec, resp := exportCrypt(t, srv, "enc", testExportAdminPassword, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("export = %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	if strings.Contains(resp.Data.Config, "vault") || !strings.Contains(resp.Data.Config, "type = crypt") {
		t.Fatalf("export config must contain an obscured crypt section:\n%s", resp.Data.Config)
	}
	// Cloud credentials are never part of the export.
	if regexpLine(resp.Data.Config, "pass = ") {
		t.Fatalf("export leaked the WebDAV password:\n%s", resp.Data.Config)
	}
}

func TestCryptExportGatewayUserIsVerified(t *testing.T) {
	srv, _ := setupTestServer(t, false)
	var gotUser string
	srv.verifyAdminPassword = func(_ context.Context, username, _ string) error {
		gotUser = username
		return nil
	}
	if err := srv.store.CreateRemote(t.Context(), srv.cipher, store.Remote{
		ID: "enc", Name: "enc", Driver: "sftp", CryptEnabled: true,
		Config:      map[string]string{"host": "10.0.0.2", "user": "alice"},
		CryptConfig: map[string]string{"password": "vault"},
	}); err != nil {
		t.Fatal(err)
	}
	body := `{"admin_password":"x"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/remotes/enc/crypt-export", strings.NewReader(body))
	req.Header.Set("X-Trim-Isadmin", "true")
	req.Header.Set("X-Trim-Username", "nasadmin")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotUser != "nasadmin" {
		t.Fatalf("export = %d user=%q body=%s", rec.Code, gotUser, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/remotes/enc/crypt-export", strings.NewReader(body))
	req.Header.Set("X-Trim-Isadmin", "true")
	req.Header.Set("X-Trim-Username", "bad user;rm")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid username export = %d %s", rec.Code, rec.Body.String())
	}
}

// TestCryptExportDecryptsWithUpstreamRclone opens the exported sections with
// the upstream rclone crypt/compress code (the same code as the official CLI)
// and checks every file decrypts to its original bytes.
func TestCryptExportDecryptsWithUpstreamRclone(t *testing.T) {
	srv, _, remoteID, tasks := setupCryptExportFixture(t)
	rec, resp := exportCrypt(t, srv, remoteID, testExportAdminPassword, provider.CryptExportModeRemote)
	if rec.Code != http.StatusOK {
		t.Fatalf("export = %d %s", rec.Code, rec.Body.String())
	}
	export := resp.Data
	if export.Mode != provider.CryptExportModeRemote || len(export.Entries) != len(tasks) {
		t.Fatalf("export = %+v", export)
	}

	sections := parseRcloneConf(t, export.Config)
	obscuredPass, _ := obscure.Obscure(testWebDAVPass)
	sections[export.BaseRemote]["pass"] = obscuredPass
	storage := provider.GlobalConfigStorage()
	for name, values := range sections {
		if err := storage.SetSection(name, values, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { storage.DeleteSection(name) })
	}

	for i, task := range tasks {
		entry := export.Entries[i]
		if entry.RemotePath != task.remotePath || entry.CompressionEnabled != (task.compressionMode != "") {
			t.Fatalf("entry %d = %+v, want task %s", i, entry, task.remotePath)
		}
		rfs, err := rclonefs.NewFs(t.Context(), entry.Remote+":")
		if err != nil {
			t.Fatalf("open %s: %v", entry.Remote, err)
		}
		got := readAllRcloneFiles(t, rfs)
		assertSameFiles(t, task.id, got, task.files)
	}
}

// TestCryptExportDecryptsWithOfficialRcloneLocalBackend writes the exported
// local-mode config to disk and runs the official rclone binary against a
// downloaded copy of the ciphertext. Set OPENSYNC_RCLONE_BIN (or put rclone on
// PATH) to run it.
func TestCryptExportDecryptsWithOfficialRcloneLocalBackend(t *testing.T) {
	bin := os.Getenv("OPENSYNC_RCLONE_BIN")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("rclone"); err != nil {
			t.Skip("official rclone binary not found; set OPENSYNC_RCLONE_BIN to run this test")
		}
	}
	srv, dav, remoteID, tasks := setupCryptExportFixture(t)
	rec, resp := exportCrypt(t, srv, remoteID, testExportAdminPassword, provider.CryptExportModeLocal)
	if rec.Code != http.StatusOK {
		t.Fatalf("export = %d %s", rec.Code, rec.Body.String())
	}
	export := resp.Data
	if export.Mode != provider.CryptExportModeLocal || !strings.Contains(export.Config, "type = local") {
		t.Fatalf("local export = %+v", export)
	}

	// Simulate downloading the encrypted cloud directory with a web client.
	work := t.TempDir()
	dav.mu.RLock()
	for p, f := range dav.files {
		dst := filepath.Join(work, provider.CryptExportLocalDir, filepath.FromSlash(strings.TrimPrefix(p, "/")))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, f.data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dav.mu.RUnlock()
	confPath := filepath.Join(work, "rclone.conf")
	if err := os.WriteFile(confPath, []byte(export.Config), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, append([]string{"--config", confPath}, args...)...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "RCLONE_CONFIG_PASS=")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("rclone %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	t.Logf("%s", strings.SplitN(run("version"), "\n", 2)[0])

	for i, task := range tasks {
		entry := export.Entries[i]
		listing := strings.Fields(run("lsf", "-R", "--files-only", entry.Remote+":"))
		want := make([]string, 0, len(task.files))
		for rel := range task.files {
			want = append(want, rel)
		}
		sort.Strings(listing)
		sort.Strings(want)
		if strings.Join(listing, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s listing = %q, want %q", task.id, listing, want)
		}

		outDir := filepath.Join(work, "decrypted", task.id)
		run("copy", entry.Remote+":", outDir)
		got := map[string][]byte{}
		err := filepath.WalkDir(outDir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(outDir, p)
			data, err := os.ReadFile(p)
			got[filepath.ToSlash(rel)] = data
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		assertSameFiles(t, task.id, got, task.files)
	}
}

func TestCryptExportFallsBackToLocalForUnsupportedDrivers(t *testing.T) {
	export, err := provider.BuildCryptExport(provider.CryptExportRequest{
		RemoteID: "01HXQUARK", RemoteName: "夸克\n[evil]", Driver: provider.DriverQuark,
		Config:      map[string]string{"cookie": "secret-cookie"},
		CryptConfig: map[string]string{"password": "vault", "filename_encryption": "obfuscate", "directory_name_encryption": "true"},
		Tasks:       []provider.CryptExportTask{{RemotePath: "/backup"}},
		Mode:        provider.CryptExportModeRemote,
	})
	if err != nil {
		t.Fatal(err)
	}
	sections := parseRcloneConf(t, export.Config)
	if export.Mode != provider.CryptExportModeLocal || sections[export.BaseRemote]["type"] != "local" {
		t.Fatalf("quark export = %+v", export)
	}
	if _, ok := sections["evil"]; ok || strings.Contains(export.Config, "secret-cookie") {
		t.Fatalf("export config was injected or leaked credentials:\n%s", export.Config)
	}
	crypt := sections[export.Entries[0].Remote]
	if crypt["remote"] != export.BaseRemote+":"+provider.CryptExportLocalDir+"/backup" || crypt["filename_encryption"] != "obfuscate" {
		t.Fatalf("crypt section = %+v", crypt)
	}
	if revealed, err := obscure.Reveal(crypt["password"]); err != nil || revealed != "vault" {
		t.Fatalf("password reveal = %q, %v", revealed, err)
	}
	if _, ok := crypt["password2"]; ok {
		t.Fatal("password2 must be omitted when no salt is configured")
	}
}

func TestCryptExportS3IncludesBucket(t *testing.T) {
	export, err := provider.BuildCryptExport(provider.CryptExportRequest{
		RemoteID: "s3", Driver: provider.DriverS3,
		Config:      map[string]string{"bucket": "nas-backup", "endpoint": "https://s3.example.com", "secret_access_key": "SECRET"},
		CryptConfig: map[string]string{"password": "vault"},
		Tasks:       []provider.CryptExportTask{{RemotePath: "photos"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sections := parseRcloneConf(t, export.Config)
	if got := sections[export.Entries[0].Remote]["remote"]; got != export.BaseRemote+":nas-backup/photos" {
		t.Fatalf("s3 crypt remote = %q", got)
	}
	if strings.Contains(export.Config, "SECRET") || sections[export.BaseRemote]["endpoint"] != "https://s3.example.com" {
		t.Fatalf("s3 base section:\n%s", export.Config)
	}
}

func parseRcloneConf(t *testing.T, conf string) map[string]map[string]string {
	t.Helper()
	sections := map[string]map[string]string{}
	var current map[string]string
	sc := bufio.NewScanner(strings.NewReader(conf))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			current = map[string]string{}
			sections[line[1:len(line)-1]] = current
		default:
			k, v, ok := strings.Cut(line, " = ")
			if !ok || current == nil {
				t.Fatalf("bad rclone.conf line %q", line)
			}
			current[k] = v
		}
	}
	return sections
}

func regexpLine(conf, prefix string) bool {
	for _, line := range strings.Split(conf, "\n") {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func readAllRcloneFiles(t *testing.T, rfs rclonefs.Fs) map[string][]byte {
	t.Helper()
	got := map[string][]byte{}
	err := walk.ListR(t.Context(), rfs, "", true, -1, walk.ListObjects, func(entries rclonefs.DirEntries) error {
		for _, e := range entries {
			obj, ok := e.(rclonefs.Object)
			if !ok {
				continue
			}
			rc, err := obj.Open(t.Context())
			if err != nil {
				return err
			}
			data, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				return err
			}
			got[path.Clean(obj.Remote())] = data
		}
		return nil
	})
	if err != nil && !errors.Is(err, rclonefs.ErrorDirNotFound) {
		t.Fatalf("list %s: %v", rfs, err)
	}
	return got
}

func assertSameFiles(t *testing.T, label string, got, want map[string][]byte) {
	t.Helper()
	if len(got) != len(want) {
		names := make([]string, 0, len(got))
		for k := range got {
			names = append(names, k)
		}
		t.Fatalf("%s: decrypted %d files %q, want %d", label, len(got), names, len(want))
	}
	for rel, data := range want {
		if !bytes.Equal(got[rel], data) {
			t.Fatalf("%s: %s content mismatch (got %d bytes, want %d)", label, rel, len(got[rel]), len(data))
		}
	}
}
