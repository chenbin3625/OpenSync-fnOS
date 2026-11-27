package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/crypt"
	_ "github.com/rclone/rclone/backend/webdav"
	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/object"

	"github.com/fn-cloudsync/fn-cloudsync/internal/config"
	"github.com/fn-cloudsync/fn-cloudsync/internal/engine"
	"github.com/fn-cloudsync/fn-cloudsync/internal/fnos"
	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
	"github.com/fn-cloudsync/fn-cloudsync/internal/store"
)

const (
	testCryptVaultPass = "my-nas-vault-pass"
	testCryptVaultSalt = "my-nas-vault-salt"
	testWebDAVUser     = "demo"
	testWebDAVPass     = "secret123"
)

func TestBidirectionalSyncWithRealRcloneCryptAndWebDAV(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Spin up miniWebDAV + real local NAS temp dir + real SQLite WAL store + full runtime stack.
	dav := newMiniWebDAV()
	davSrv := httptest.NewServer(dav)
	defer davSrv.Close()

	workDir := t.TempDir()
	localSyncDir := filepath.Join(workDir, "nas-share")
	if err := os.MkdirAll(localSyncDir, 0o755); err != nil {
		t.Fatalf("mkdir localSyncDir: %v", err)
	}
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", localSyncDir)

	cipher, err := config.LoadOrCreateCipher(filepath.Join(workDir, "master.key"))
	if err != nil {
		t.Fatalf("LoadOrCreateCipher: %v", err)
	}
	st, err := store.Open(ctx, filepath.Join(workDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	provider.RegisterQuarkOpener(NewQuarkOpener())
	factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, func(remoteID string, revision int64, expected, changes map[string]string) error {
		return st.UpdateRemoteConfig(context.Background(), cipher, remoteID, revision, expected, changes)
	})

	srv := NewServer(true, "/app/fn-cloudsync", st, cipher, fnos.NewManager(true, []string{localSyncDir}))
	defer srv.Close()

	adapter := NewStoreEngineAdapter(st, cipher, factory)
	sched := engine.NewScheduler(adapter, adapter, srv.WSHub(), engine.WithTickInterval(time.Hour))
	srv.SetRuntime(factory, sched)

	if err := sched.Start(ctx); err != nil {
		t.Fatalf("scheduler.Start: %v", err)
	}
	defer sched.Stop()

	handler := srv.Handler()

	// 2. Create WebDAV remote with real rclone crypt enabled (filename_encryption=standard + password + password2).
	createRemBody, err := json.Marshal(map[string]any{
		"name":          "Encrypted WebDAV Vault",
		"driver":        "webdav",
		"crypt_enabled": true,
		"config": map[string]string{
			"url":    davSrv.URL,
			"vendor": "standard",
			"user":   testWebDAVUser,
			"pass":   testWebDAVPass,
		},
		"crypt_config": map[string]string{
			"filename_encryption":       "standard",
			"directory_name_encryption": "true",
			"password":                  testCryptVaultPass,
			"password2":                 testCryptVaultSalt,
		},
	})
	if err != nil {
		t.Fatalf("marshal remote payload: %v", err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", bytes.NewReader(createRemBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/remotes failed: %d %s", rec.Code, rec.Body.String())
	}
	var remResp struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &remResp); err != nil {
		t.Fatalf("decode create remote response: %v", err)
	}
	remoteID := remResp.Data.ID
	if !remResp.Data.CryptEnabled || remResp.Data.CryptConfig["password"] != "********" || remResp.Data.CryptConfig["password2"] != "********" {
		t.Fatalf("expected crypt_enabled=true and masked crypt passwords, got %+v", remResp.Data)
	}

	// 3. Create bidirectional sync task pointing localSyncDir <-> /sync.
	createTaskBody, err := json.Marshal(map[string]any{
		"name":            "Encrypted Bidi NAS Sync",
		"remote_id":       remoteID,
		"local_path":      localSyncDir,
		"remote_path":     "/sync",
		"mode":            "bidirectional",
		"conflict_policy": "keep_both_rename_local",
		"delete_policy":   "propagate",
		"watch_enabled":   false,
	})
	if err != nil {
		t.Fatalf("marshal task payload: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", bytes.NewReader(createTaskBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/tasks failed: %d %s", rec.Code, rec.Body.String())
	}
	var taskResp struct {
		Data store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &taskResp); err != nil {
		t.Fatalf("decode create task response: %v", err)
	}
	taskID := taskResp.Data.ID

	// --- Lifecycle Step 1: Upload initial local files & verify wire ciphertext ---
	reportV1 := []byte("Q4 Quarterly Report - Initial NAS Draft (plaintext secret marker: RPT-V1-ALPHA)\n")
	// Make vacation.jpg > 64 KiB so rclone crypt spans multiple 64 KiB NaCl secretbox blocks.
	vacationPhoto := buildDeterministicBytes(72*1024+317, "VACATION-JPEG-PLAINTEXT-MARKER-")

	writeLocalTestFile(t, localSyncDir, "docs/report.txt", reportV1)
	writeLocalTestFile(t, localSyncDir, "photos/vacation.jpg", vacationPhoto)

	run1 := triggerAndWaitSyncRun(t, ctx, handler, sched, taskID)
	if run1.UploadedCnt != 2 || run1.DownloadedCnt != 0 || run1.DeletedCnt != 0 || run1.ConflictCnt != 0 {
		t.Fatalf("Step 1 unexpected run counters: %+v", run1)
	}

	assertWireZeroPlaintext(t, dav, 2,
		[]string{"docs", "photos", "report.txt", "vacation.jpg"},
		[][]byte{reportV1, []byte("RPT-V1-ALPHA"), []byte("VACATION-JPEG-PLAINTEXT-MARKER-")},
	)

	// --- Lifecycle Step 2: Immediate follow-up sync MUST be strictly idempotent ---
	run2 := triggerAndWaitSyncRun(t, ctx, handler, sched, taskID)
	if run2.UploadedCnt != 0 || run2.DownloadedCnt != 0 || run2.MovedCnt != 0 || run2.DeletedCnt != 0 || run2.ConflictCnt != 0 {
		t.Fatalf("Step 2 idempotency violated: expected all zero counters, got %+v", run2)
	}

	// --- Lifecycle Step 3: Independent remote device modifies docs/report.txt & adds notes/remote.md ---
	remoteDeviceFS := openStandaloneRcloneCryptFS(
		t, ctx, "peer-device-crypt",
		davSrv.URL, testWebDAVUser, testWebDAVPass, "/sync",
		testCryptVaultPass, testCryptVaultSalt,
	)

	reportV2Remote := []byte("Q4 Quarterly Report - Updated from Laptop Peer via Standalone rclone crypt (marker: RPT-V2-REMOTE-EDIT-EXTRA-BYTES)\n")
	remoteNote := []byte("# Remote Device Notes\nCreated directly through independent rclone/backend/crypt client!\n")

	putStandaloneCryptFile(t, ctx, remoteDeviceFS, "docs/report.txt", reportV2Remote)
	putStandaloneCryptFile(t, ctx, remoteDeviceFS, "notes/remote.md", remoteNote)

	run3 := triggerAndWaitSyncRun(t, ctx, handler, sched, taskID)
	if run3.DownloadedCnt != 2 || run3.UploadedCnt != 0 || run3.DeletedCnt != 0 || run3.ConflictCnt != 0 {
		t.Fatalf("Step 3 unexpected run counters: %+v", run3)
	}

	gotReportAfterPull := readLocalTestFile(t, localSyncDir, "docs/report.txt")
	if !bytes.Equal(gotReportAfterPull, reportV2Remote) {
		t.Fatalf("Step 3 local docs/report.txt mismatch:\ngot:  %q\nwant: %q", gotReportAfterPull, reportV2Remote)
	}
	gotRemoteNote := readLocalTestFile(t, localSyncDir, "notes/remote.md")
	if !bytes.Equal(gotRemoteNote, remoteNote) {
		t.Fatalf("Step 3 local notes/remote.md mismatch:\ngot:  %q\nwant: %q", gotRemoteNote, remoteNote)
	}

	// --- Lifecycle Step 4: Concurrent modify-modify conflict on docs/report.txt ---
	reportV3Local := []byte("Q4 Report - LOCAL NAS CONCURRENT EDIT (must survive in conflict copy, marker: RPT-V3-LOCAL)\n")
	reportV3Remote := []byte("Q4 Report - REMOTE LAPTOP CONCURRENT EDIT WITH DISTINCT LENGTH (authoritative at docs/report.txt, marker: RPT-V3-REMOTE-LONGER-PAYLOAD)\n")

	// Edit local docs/report.txt AND edit remote docs/report.txt concurrently before syncing.
	writeLocalTestFile(t, localSyncDir, "docs/report.txt", reportV3Local)
	putStandaloneCryptFile(t, ctx, remoteDeviceFS, "docs/report.txt", reportV3Remote)

	run4 := triggerAndWaitSyncRun(t, ctx, handler, sched, taskID)
	if run4.ConflictCnt != 1 || run4.UploadedCnt != 1 || run4.DownloadedCnt != 1 || run4.DeletedCnt != 0 {
		t.Fatalf("Step 4 unexpected conflict run counters: %+v", run4)
	}

	// 4a. Local docs/report.txt MUST hold remote content.
	gotReportAfterConflict := readLocalTestFile(t, localSyncDir, "docs/report.txt")
	if !bytes.Equal(gotReportAfterConflict, reportV3Remote) {
		t.Fatalf("Step 4 local docs/report.txt should have remote content:\ngot:  %q\nwant: %q", gotReportAfterConflict, reportV3Remote)
	}

	// 4b. A docs/report.conflict-*.txt copy MUST exist locally with exact local content.
	localFiles := snapshotLocalTree(t, localSyncDir)
	var conflictCopyPath string
	for rel := range localFiles {
		if strings.HasPrefix(rel, "docs/report.conflict-") && strings.HasSuffix(rel, ".txt") {
			conflictCopyPath = rel
			break
		}
	}
	if conflictCopyPath == "" {
		t.Fatalf("Step 4 expected docs/report.conflict-*.txt locally, got files: %v", sortedBytesMapKeys(localFiles))
	}
	if !bytes.Equal(localFiles[conflictCopyPath], reportV3Local) {
		t.Fatalf("Step 4 local conflict copy %q content mismatch:\ngot:  %q\nwant: %q", conflictCopyPath, localFiles[conflictCopyPath], reportV3Local)
	}

	// 4c. Conflict copy MUST also exist on encrypted remote with exact local content (zero silent data loss).
	remoteConflictBytes := readStandaloneCryptFile(t, ctx, remoteDeviceFS, conflictCopyPath)
	if !bytes.Equal(remoteConflictBytes, reportV3Local) {
		t.Fatalf("Step 4 remote conflict copy %q content mismatch:\ngot:  %q\nwant: %q", conflictCopyPath, remoteConflictBytes, reportV3Local)
	}

	// 4d. GET /api/v1/conflicts MUST contain the modify_modify conflict record.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/conflicts?task_id="+taskID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/conflicts failed: %d %s", rec.Code, rec.Body.String())
	}
	var conflictsResp struct {
		Data []store.ConflictRecord `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &conflictsResp); err != nil {
		t.Fatalf("decode conflicts response: %v", err)
	}
	if len(conflictsResp.Data) != 1 {
		t.Fatalf("Step 4 expected 1 conflict record from GET /api/v1/conflicts, got %d: %+v", len(conflictsResp.Data), conflictsResp.Data)
	}
	cRec := conflictsResp.Data[0]
	if cRec.RelPath != "docs/report.txt" ||
		cRec.ConflictType != string(engine.ConflictTypeModifyModify) ||
		cRec.ResolutionApplied != string(engine.ConflictKeepBothRenameLocal) ||
		cRec.ConflictCopyPath != conflictCopyPath ||
		cRec.Status != "open" {
		t.Fatalf("Step 4 unexpected conflict record: %+v (expected copy=%q)", cRec, conflictCopyPath)
	}

	// 4e. Follow-up sync MUST emit 0 actions (strictly idempotent after conflict resolution).
	run5 := triggerAndWaitSyncRun(t, ctx, handler, sched, taskID)
	if run5.UploadedCnt != 0 || run5.DownloadedCnt != 0 || run5.MovedCnt != 0 || run5.DeletedCnt != 0 || run5.ConflictCnt != 0 {
		t.Fatalf("Step 4e post-conflict idempotency violated: %+v", run5)
	}

	// --- Lifecycle Step 5: Zero vendor lock-in verification via fresh standalone rclone/backend/crypt ---
	assertWireZeroPlaintext(t, dav, 4,
		[]string{"docs", "photos", "notes", "report.txt", "vacation.jpg", "remote.md", "conflict"},
		[][]byte{reportV3Local, reportV3Remote, remoteNote, []byte("RPT-V3-LOCAL"), []byte("RPT-V3-REMOTE"), []byte("VACATION-JPEG-PLAINTEXT-MARKER-")},
	)

	verifyFS := openStandaloneRcloneCryptFS(
		t, ctx, "fresh-official-rclone-verify",
		davSrv.URL, testWebDAVUser, testWebDAVPass, "/sync",
		testCryptVaultPass, testCryptVaultSalt,
	)

	decryptedRemoteFiles := walkStandaloneCryptFS(t, ctx, verifyFS)
	finalLocalFiles := snapshotLocalTree(t, localSyncDir)

	expectedPaths := []string{
		conflictCopyPath,
		"docs/report.txt",
		"notes/remote.md",
		"photos/vacation.jpg",
	}
	sort.Strings(expectedPaths)

	gotLocalPaths := sortedBytesMapKeys(finalLocalFiles)
	gotRemotePaths := sortedBytesMapKeys(decryptedRemoteFiles)
	if strings.Join(gotLocalPaths, "|") != strings.Join(expectedPaths, "|") {
		t.Fatalf("Step 5 local file set mismatch:\ngot:  %v\nwant: %v", gotLocalPaths, expectedPaths)
	}
	if strings.Join(gotRemotePaths, "|") != strings.Join(expectedPaths, "|") {
		t.Fatalf("Step 5 standalone rclone crypt file set mismatch:\ngot:  %v\nwant: %v", gotRemotePaths, expectedPaths)
	}

	for _, rel := range expectedPaths {
		if !bytes.Equal(finalLocalFiles[rel], decryptedRemoteFiles[rel]) {
			t.Fatalf("Step 5 zero-vendor-lock-in byte mismatch for %q: localLen=%d remoteLen=%d",
				rel, len(finalLocalFiles[rel]), len(decryptedRemoteFiles[rel]))
		}
	}

	t.Logf(
		"Real rclone crypt + WebDAV bidirectional E2E PASSED: 4 converged files (%q conflict copy preserved), 0 wire plaintext leaks, 100%% standalone rclone decryption match",
		conflictCopyPath,
	)
}

func triggerAndWaitSyncRun(
	t *testing.T,
	ctx context.Context,
	handler http.Handler,
	sched *engine.Scheduler,
	taskID string,
) store.SyncRun {
	t.Helper()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+taskID+"/run", nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v1/tasks/%s/run failed: %d %s", taskID, rec.Code, rec.Body.String())
	}

	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := sched.WaitTaskIdle(waitCtx, taskID); err != nil {
		t.Fatalf("WaitTaskIdle(%s): %v", taskID, err)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+taskID+"/runs?limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/tasks/%s/runs failed: %d %s", taskID, rec.Code, rec.Body.String())
	}
	var runsResp struct {
		Data []store.SyncRun `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &runsResp); err != nil {
		t.Fatalf("decode task runs response: %v", err)
	}
	if len(runsResp.Data) == 0 {
		t.Fatalf("expected at least 1 sync run for task %s", taskID)
	}
	run := runsResp.Data[0]
	if run.Status != "success" || run.FailedCnt != 0 {
		t.Fatalf("sync run did not succeed cleanly: %+v", run)
	}
	return run
}

func openStandaloneRcloneCryptFS(
	t *testing.T,
	ctx context.Context,
	name string,
	davURL, user, pass, remoteSubPath string,
	cryptPass, cryptSalt string,
) rclonefs.Fs {
	t.Helper()

	obscuredDavPass, err := obscure.Obscure(pass)
	if err != nil {
		t.Fatalf("obscure webdav pass: %v", err)
	}
	obscuredCryptPass, err := obscure.Obscure(cryptPass)
	if err != nil {
		t.Fatalf("obscure crypt pass: %v", err)
	}
	obscuredCryptSalt, err := obscure.Obscure(cryptSalt)
	if err != nil {
		t.Fatalf("obscure crypt salt: %v", err)
	}

	// Build an inline standalone rclone webdav connection string completely independent
	// of fn-cloudsync's SQLiteConfigStorage or provider.Factory.
	remoteSpec := fmt.Sprintf(":webdav,url='%s',vendor='other',user='%s',pass='%s':%s",
		davURL, user, obscuredDavPass, strings.TrimPrefix(remoteSubPath, "/"))

	rfs, err := crypt.NewFs(ctx, name, "", configmap.Simple{
		"remote":                    remoteSpec,
		"filename_encryption":       "standard",
		"directory_name_encryption": "true",
		"filename_encoding":         "base32",
		"suffix":                    ".bin",
		"password":                  obscuredCryptPass,
		"password2":                 obscuredCryptSalt,
	})
	if err != nil {
		t.Fatalf("standalone rclone crypt.NewFs(%s): %v", name, err)
	}
	return rfs
}

func putStandaloneCryptFile(t *testing.T, ctx context.Context, rfs rclonefs.Fs, relPath string, data []byte) {
	t.Helper()
	if dir := path.Dir(relPath); dir != "." && dir != "/" {
		if err := rfs.Mkdir(ctx, dir); err != nil {
			t.Fatalf("standalone crypt Mkdir(%q): %v", dir, err)
		}
	}
	info := object.NewStaticObjectInfo(relPath, time.Now().UTC(), int64(len(data)), true, nil, rfs)
	if _, err := rfs.Put(ctx, bytes.NewReader(data), info); err != nil {
		t.Fatalf("standalone crypt Put(%q): %v", relPath, err)
	}
}

func readStandaloneCryptFile(t *testing.T, ctx context.Context, rfs rclonefs.Fs, relPath string) []byte {
	t.Helper()
	obj, err := rfs.NewObject(ctx, relPath)
	if err != nil {
		t.Fatalf("standalone crypt NewObject(%q): %v", relPath, err)
	}
	rc, err := obj.Open(ctx)
	if err != nil {
		t.Fatalf("standalone crypt Open(%q): %v", relPath, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("standalone crypt ReadAll(%q): %v", relPath, err)
	}
	return data
}

func walkStandaloneCryptFS(t *testing.T, ctx context.Context, rfs rclonefs.Fs) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte)
	queue := []string{""}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		entries, err := rfs.List(ctx, dir)
		if err != nil {
			t.Fatalf("standalone crypt List(%q): %v", dir, err)
		}
		for _, de := range entries {
			switch v := de.(type) {
			case rclonefs.Directory:
				queue = append(queue, v.Remote())
			case rclonefs.Object:
				rc, err := v.Open(ctx)
				if err != nil {
					t.Fatalf("standalone crypt Open(%q): %v", v.Remote(), err)
				}
				data, rerr := io.ReadAll(rc)
				_ = rc.Close()
				if rerr != nil {
					t.Fatalf("standalone crypt ReadAll(%q): %v", v.Remote(), rerr)
				}
				out[v.Remote()] = data
			}
		}
	}
	return out
}

func assertWireZeroPlaintext(
	t *testing.T,
	dav *miniWebDAV,
	expectedFileCount int,
	forbiddenPathSubstrings []string,
	forbiddenPayloadSubstrings [][]byte,
) {
	t.Helper()

	dav.mu.RLock()
	filePaths := make([]string, 0, len(dav.files))
	fileData := make(map[string][]byte, len(dav.files))
	for fp, f := range dav.files {
		filePaths = append(filePaths, fp)
		fileData[fp] = append([]byte(nil), f.data...)
	}
	dirPaths := make([]string, 0, len(dav.dirs))
	for dp := range dav.dirs {
		dirPaths = append(dirPaths, dp)
	}
	dav.mu.RUnlock()

	if len(filePaths) != expectedFileCount {
		t.Fatalf("expected %d encrypted wire files on miniWebDAV, got %d: %v", expectedFileCount, len(filePaths), filePaths)
	}

	// Check every directory path under /sync/ for leaked plaintext dir names.
	for _, dp := range dirPaths {
		if dp == "/" || dp == "/sync" {
			continue
		}
		lower := strings.ToLower(dp)
		for _, needle := range forbiddenPathSubstrings {
			if strings.Contains(lower, strings.ToLower(needle)) {
				t.Fatalf("plaintext directory name %q leaked on WebDAV wire path %q", needle, dp)
			}
		}
	}

	// Check every file path and raw payload on the wire.
	for _, fp := range filePaths {
		if !strings.HasPrefix(fp, "/sync/") {
			t.Fatalf("expected encrypted file under /sync/, got %q", fp)
		}
		lower := strings.ToLower(fp)
		for _, needle := range forbiddenPathSubstrings {
			if strings.Contains(lower, strings.ToLower(needle)) {
				t.Fatalf("plaintext filename/segment %q leaked on WebDAV wire path %q", needle, fp)
			}
		}
		raw := fileData[fp]
		if !bytes.HasPrefix(raw, []byte("RCLONE\x00\x00")) {
			t.Fatalf("wire file %q missing standard rclone crypt magic header (got prefix %x)", fp, raw[:min(8, len(raw))])
		}
		for _, secret := range forbiddenPayloadSubstrings {
			if len(secret) > 0 && bytes.Contains(raw, secret) {
				t.Fatalf("plaintext payload bytes leaked on WebDAV wire file %q", fp)
			}
		}
	}
}

func writeLocalTestFile(t *testing.T, rootDir, relPath string, data []byte) {
	t.Helper()
	abs := filepath.Join(rootDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", abs, err)
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", abs, err)
	}
}

func readLocalTestFile(t *testing.T, rootDir, relPath string) []byte {
	t.Helper()
	abs := filepath.Join(rootDir, filepath.FromSlash(relPath))
	data, err := os.ReadFile(abs)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", abs, err)
	}
	return data
}

func snapshotLocalTree(t *testing.T, rootDir string) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte)
	err := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(rootDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[rel] = data
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%q): %v", rootDir, err)
	}
	return out
}

func buildDeterministicBytes(n int, marker string) []byte {
	buf := make([]byte, n)
	copy(buf, marker)
	for i := len(marker); i < n; i++ {
		buf[i] = byte((i*31 + 17) & 0xff)
	}
	return buf
}

func sortedBytesMapKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
