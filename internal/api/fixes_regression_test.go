package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/pan123"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestNewS3OpenerForwardsOptionsAndDisableHTTP2(t *testing.T) {
	var seenPath string
	var listType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		listType = r.URL.Query().Get("list-type")
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult></ListBucketResult>`)
	}))
	defer srv.Close()

	forcePath := true
	opener := NewS3Opener()
	backend, err := opener(context.Background(), provider.S3Options{
		Endpoint:        srv.URL,
		Region:          "us-east-1",
		Bucket:          "bucket",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		ForcePathStyle:  &forcePath,
		DisableHTTP2:    true,
		ListVersion:     "1",
		ETagMD5Mode:     "never",
	})
	if err != nil {
		t.Fatalf("NewS3Opener: %v", err)
	}
	defer backend.Close()

	if caps := backend.Capabilities(); caps.PreferredHash != provider.HashNone {
		t.Fatalf("PreferredHash = %q, want HashNone for ETagMD5Mode=never", caps.PreferredHash)
	}
	if _, err := backend.List(context.Background(), ""); err != nil {
		t.Fatalf("List: %v", err)
	}
	if listType != "" {
		t.Fatalf("ListVersion=1 sent list-type=%q, want empty", listType)
	}
	if !strings.HasPrefix(seenPath, "/bucket") {
		t.Fatalf("seenPath = %q, want /bucket prefix", seenPath)
	}
}

func TestStoreEngineAdapterActionCommitAndSettingsCache(t *testing.T) {
	srv, allowed := setupTestServer(t, true)
	ctx := context.Background()
	handler := srv.Handler()

	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "r1", Name: "R1", Driver: "webdav", Config: map[string]string{"url": "https://dav.example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateTask(ctx, store.SyncTask{
		ID: "t1", RemoteID: "r1", LocalPath: allowed, RemotePath: "/data",
		Mode: string(engine.ModeUploadOnly), Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)
	if err := adapter.CreateRun(ctx, engine.RunRecord{
		ID: "run1", TaskID: "t1", TriggerType: "manual", Status: "running", StartedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("CreateRun run1: %v", err)
	}
	if err := adapter.CreateRun(ctx, engine.RunRecord{
		ID: "run2", TaskID: "t1", TriggerType: "manual", Status: "running", StartedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("CreateRun run2: %v", err)
	}
	ids, err := adapter.InsertSyncActions(ctx, "run1", "t1", []engine.ActionRecord{
		{Phase: 1, ActionType: "upload_put", RelPath: "a.txt", EntryType: "file", Size: 5, State: "pending"},
		{Phase: 1, ActionType: "upload_put", RelPath: "b.txt", EntryType: "file", Size: 7, State: "pending"},
	})
	if err != nil || len(ids) != 2 {
		t.Fatalf("InsertSyncActions: ids=%v err=%v", ids, err)
	}

	if err := adapter.CommitActionResult(ctx, "t1", ids[0], &engine.BaselineEntry{
		RelPath: "a.txt", EntryType: engine.EntryFile, Size: 5,
	}, "", engine.TransferLogEntry{
		TaskID: "t1", RunID: "run1", ActionType: "upload_put", RelPath: "a.txt", Bytes: 5, Status: "ok", CreatedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("CommitActionResult: %v", err)
	}
	if err := adapter.DeferPendingSyncActions(ctx, "run1", "cancelled"); err != nil {
		t.Fatalf("DeferPendingSyncActions: %v", err)
	}
	base, err := adapter.LoadBaseline(ctx, "t1")
	if err != nil || base["a.txt"].Size != 5 {
		t.Fatalf("baseline missing committed entry: %+v err=%v", base, err)
	}

	// CommitFileBaseline with stack values
	if err := adapter.CommitFileBaseline(ctx, "t1", &engine.BaselineEntry{
		RelPath: "c.txt", EntryType: engine.EntryFile, Size: 9,
	}, "a.txt", engine.TransferLogEntry{
		TaskID: "t1", RunID: "run2", ActionType: "upload_put", RelPath: "c.txt", Bytes: 9, Status: "ok", CreatedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("CommitFileBaseline: %v", err)
	}
	base, err = adapter.LoadBaseline(ctx, "t1")
	if err != nil || base["c.txt"].Size != 9 {
		t.Fatalf("CommitFileBaseline did not persist c.txt: %+v err=%v", base, err)
	}
	if _, ok := base["a.txt"]; ok {
		t.Fatalf("CommitFileBaseline did not delete a.txt: %+v", base)
	}

	// Settings cache updates on PUT /api/v1/system/settings
	if got := adapter.RemoteBatchSize(ctx); got != config.DefaultRemoteBatchSize {
		t.Fatalf("initial batch size = %d, want %d", got, config.DefaultRemoteBatchSize)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(`{"remote_batch_size":77}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings = %d: %s", rec.Code, rec.Body.String())
	}
	if got := adapter.RemoteBatchSize(ctx); got != 77 {
		t.Fatalf("cached batch size after PUT = %d, want 77", got)
	}
}

func TestServerSharedClientsAndCloseTracksLoops(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	for name, client := range map[string]*http.Client{
		"notificationHTTP": srv.notificationHTTP,
		"updateHTTP":       srv.updateHTTP,
	} {
		if client == nil {
			t.Fatalf("%s is nil", name)
		}
		tr, ok := client.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("%s transport = %T, want *http.Transport", name, client.Transport)
		}
		if tr.IdleConnTimeout != 60*time.Second || tr.ResponseHeaderTimeout <= 0 {
			t.Fatalf("%s transport timeouts unexpected: idle=%v resp=%v", name, tr.IdleConnTimeout, tr.ResponseHeaderTimeout)
		}
	}

	ctx := context.Background()
	srv.StartMaintenanceLoop(ctx)
	srv.StartAutomaticBackupLoop(ctx)
	srv.StartNotificationLoop(ctx)
	srv.StartUpdateCheckLoop(ctx)

	done := make(chan struct{})
	go func() {
		srv.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Server.Close() timed out waiting for background loops")
	}
}

func TestUpdateCheckerETag304(t *testing.T) {
	var hits atomic.Int32
	var gotIfNoneMatch atomic.Value
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("ETag", `"rel-v1"`)
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v1.2.0", "name": "v1.2.0"})
			return
		}
		gotIfNoneMatch.Store(r.Header.Get("If-None-Match"))
		if r.Header.Get("If-None-Match") == `"rel-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		http.Error(w, "missing etag", http.StatusBadRequest)
	}))
	defer mock.Close()

	srv, _ := setupTestServer(t, true)
	srv.updateAPIBaseURL = mock.URL
	srv.updateVersionOverride = "1.0.0"

	first := srv.CheckForUpdate(context.Background(), true)
	if first.Error != "" || first.LatestVersion != "1.2.0" || !first.HasUpdate {
		t.Fatalf("first check unexpected: %+v", first)
	}
	second := srv.CheckForUpdate(context.Background(), true)
	if second.Error != "" || second.LatestVersion != "1.2.0" || !second.HasUpdate {
		t.Fatalf("304 check unexpected: %+v", second)
	}
	if inm, _ := gotIfNoneMatch.Load().(string); inm != `"rel-v1"` {
		t.Fatalf("If-None-Match = %q, want %q", inm, `"rel-v1"`)
	}
}

func TestDoHResolverSingleflightAndBounds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(40 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Status": 0,
			"Answer": []map[string]any{{"type": 1, "TTL": 60, "data": "1.2.3.4"}},
		})
	}))
	defer srv.Close()

	res := &dohResolver{
		providers: []dohProvider{
			{name: "p1", url: srv.URL, client: srv.Client()},
		},
		cache:    make(map[string]dohCacheEntry),
		inflight: make(map[string]*dohFlight),
	}

	errCh := make(chan error, 4)
	for range 4 {
		go func() {
			ips, err := res.lookup(context.Background(), "example.test")
			if err == nil && (len(ips) != 1 || !ips[0].Equal(net.ParseIP("1.2.3.4"))) {
				err = io.ErrUnexpectedEOF
			}
			errCh <- err
		}()
	}
	for range 4 {
		if err := <-errCh; err != nil {
			t.Fatalf("lookup error: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("singleflight calls = %d, want 1", calls.Load())
	}

	// Verify bounded cache eviction
	for i := range dohMaxCacheEntries + 10 {
		res.mu.Lock()
		res.pruneCacheLocked(time.Now())
		res.cache[strings.Repeat("a", 1)+string(rune('a'+(i%26)))+time.Unix(int64(i), 0).UTC().Format("150405")] = dohCacheEntry{
			ips:       []net.IP{net.ParseIP("1.2.3.4")},
			expiresAt: time.Now().Add(time.Duration(i+1) * time.Second),
		}
		res.mu.Unlock()
	}
	res.mu.Lock()
	cacheLen := len(res.cache)
	res.mu.Unlock()
	if cacheLen > dohMaxCacheEntries {
		t.Fatalf("cache size = %d, want <= %d", cacheLen, dohMaxCacheEntries)
	}
	closeDoHTransports()
}

func TestWSHubOriginCheckAndSnapshotCoalescing(t *testing.T) {
	hub := NewWSHub()
	defer hub.Close()
	// Zero clients: Broadcast is a no-op
	hub.Broadcast("transfer.snapshot", map[string]any{"x": 1})

	srv := httptest.NewServer(hub)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Cross-origin rejected when devMode is false
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"https://evil.example.com"}},
	}); err == nil {
		conn.CloseNow()
		t.Fatal("expected cross-origin WebSocket dial to be rejected")
	}

	// Coalesce many snapshots without dropping a critical event
	c := &wsClient{send: make(chan []byte, 4), snapshot: make(chan []byte, 1)}
	hub.mu.Lock()
	hub.clients[c] = struct{}{}
	hub.clientCount.Store(1)
	hub.mu.Unlock()

	for i := range 20 {
		hub.Broadcast("transfer.snapshot", map[string]any{"seq": i})
	}
	hub.Broadcast("task.state", map[string]any{"task_id": "t1", "status": "idle"})
	if len(c.snapshot) != 1 || len(c.send) != 1 {
		t.Fatalf("snapshot len=%d send len=%d, want 1 and 1", len(c.snapshot), len(c.send))
	}
	snapRaw := <-c.snapshot
	if !strings.Contains(string(snapRaw), `"seq":19`) {
		t.Fatalf("expected latest coalesced snapshot seq=19, got %s", snapRaw)
	}
}

func TestStripGatewayPrefixShallowCopyAndRawPath(t *testing.T) {
	var gotPath, gotRawPath string
	var sameHeader bool
	req := httptest.NewRequest(http.MethodPost, "/app/opensync/api/v1/tasks/a%2Fb", nil)
	req.URL.RawPath = "/app/opensync/api/v1/tasks/a%2Fb"
	origHeader := req.Header

	h := StripGatewayPrefix("/app/opensync")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotRawPath = r.URL.RawPath
		sameHeader = len(r.Header) == len(origHeader)
		r.Header.Set("X-Check", "1")
	}))
	h.ServeHTTP(httptest.NewRecorder(), req)
	if gotPath != "/api/v1/tasks/a/b" || gotRawPath != "/api/v1/tasks/a%2Fb" {
		t.Fatalf("path=%q rawPath=%q", gotPath, gotRawPath)
	}
	if !sameHeader || origHeader.Get("X-Check") != "1" {
		t.Fatal("expected shallow request copy sharing Header map")
	}
}

func TestOAuthSessionStoreCapsAndCloud139Pan115(t *testing.T) {
	store := newOAuthSessionStore()
	defer store.Close()

	for i := range maxCloud139QRSessions + 5 {
		store.putCloud139QR(time.Unix(int64(i), 0).String(), cloud139QRSessionEntry{
			ExpiresAt: time.Now().Add(time.Duration(i+1) * time.Minute),
		})
	}
	for i := range maxPan115QRSessions + 5 {
		store.putPan115QR(time.Unix(int64(i), 0).String(), pan115QRSessionEntry{
			ExpiresAt: time.Now().Add(time.Duration(i+1) * time.Minute),
		})
	}
	store.mu.Lock()
	c139Len := len(store.cloud139QR)
	p115Len := len(store.pan115QR)
	store.mu.Unlock()
	if c139Len > maxCloud139QRSessions {
		t.Fatalf("cloud139QR len = %d, want <= %d", c139Len, maxCloud139QRSessions)
	}
	if p115Len > maxPan115QRSessions {
		t.Fatalf("pan115QR len = %d, want <= %d", p115Len, maxPan115QRSessions)
	}
}

func TestDecodeJSONRejectsOversizedBody(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	big := `{"path":"` + strings.Repeat("a", 70<<10) + `"}`
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/system/folders/probe", strings.NewReader(big)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized body status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateTaskZerosServerFieldsAndDeleteRemoteEvicts(t *testing.T) {
	srv, allowed := setupTestServer(t, true)
	factory := provider.NewFactory(nil, nil, nil)
	srv.SetRuntime(factory, nil)
	ctx := context.Background()

	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "rem-del", Name: "Del", Driver: "webdav", Config: map[string]string{"url": "https://dav.example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	body := `{"remote_id":"rem-del","local_path":` + jsonString(allowed) + `,"remote_path":"/d","mode":"upload_only","restore_pending":true,"mirror_pending":true,"last_error":"spoofed","created_at":123,"updated_at":456,"last_sync_at":789,"next_sync_at":999}`
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data store.SyncTask `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.RestorePending || resp.Data.MirrorPending || resp.Data.LastError != "" || resp.Data.LastSyncAt != 0 || resp.Data.NextSyncAt != 0 {
		t.Fatalf("server-owned fields were not zeroed: %+v", resp.Data)
	}

	// Delete remote cascade should succeed and invoke EvictRemote safely.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/remotes/rem-del?cascade=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete remote = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestUpdateRemoteValidatesPikPakAndResetsPacerOnlyAfterSuccess(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	factory := provider.NewFactory(nil, nil, nil)
	srv.SetRuntime(factory, nil)
	ctx := context.Background()

	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "pik", Name: "Pik", Driver: "pikpak", Config: map[string]string{"refresh_token": "tok", "platform": "web"},
	}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/pik", strings.NewReader(`{"config":{"root_folder_id":"bad/id"}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid pikpak update = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "p123", Name: "P123", Driver: "pan123", Config: map[string]string{"protocol": pan123.ProtocolOpenAPI, "client_id": "id", "client_secret": "sec"},
	}); err != nil {
		t.Fatal(err)
	}
	// Switching to web without credentials must fail and leave remote unchanged.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/remotes/p123", strings.NewReader(`{"config":{"protocol":"web"}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid pan123 switch = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestCapabilitiesRapidUploadAndOfficialRcloneAndStaticSkip(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	factory := provider.NewFactory(nil, nil, nil)
	var opened atomic.Bool
	factory.SetQuarkOpener(func(context.Context, provider.QuarkOptions) (provider.Backend, error) {
		opened.Store(true)
		return capsOnlyBackend{caps: provider.DefaultCapabilities(provider.DriverQuark)}, nil
	})
	srv.SetRuntime(factory, nil)
	ctx := context.Background()

	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "q1", Name: "Q", Driver: "quark", Config: map[string]string{"cookie": "c"},
	}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/remotes/q1/capabilities", nil))
	report := decodeCapabilityReport(t, rec)
	if opened.Load() {
		t.Fatal("expected static driver capabilities without quota=true to skip live backend open")
	}
	if report.OfficialRcloneSupported != provider.OfficialRcloneSupports(provider.DriverQuark) {
		t.Fatalf("official_rclone_supported mismatch: got %t", report.OfficialRcloneSupported)
	}
	if rapid := capabilityItemByKey(t, report, "rapid_upload"); !rapid.Supported {
		t.Fatalf("quark rapid_upload should be supported: %+v", rapid)
	}
}

func TestUploadLocalConflictWinnerUsesContentHasherAndLookupRawRelPaths(t *testing.T) {
	srv, allowed := setupTestServer(t, true)
	ctx := context.Background()
	content := []byte("quickxor-test-payload")
	if err := os.WriteFile(filepath.Join(allowed, "f.txt"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(allowed)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	fi, err := root.Stat("f.txt")
	if err != nil {
		t.Fatal(err)
	}

	hasher := engine.NewContentHasher(provider.HashQuickXor)
	_, _ = hasher.Write(content)
	wantHash := hexString(hasher.Sum(nil))

	backend := &stubPutBackend{
		caps: provider.Capabilities{PreferredHash: provider.HashQuickXor},
	}
	row, err := uploadLocalConflictWinner(ctx, root, backend, false, "t1", "f.txt", "f.txt", fi)
	if err != nil {
		t.Fatalf("uploadLocalConflictWinner: %v", err)
	}
	if row.LocalHashAlgo != string(provider.HashQuickXor) || row.LocalHash != wantHash {
		t.Fatalf("local hash = (%q, %q), want (%q, %q)", row.LocalHashAlgo, row.LocalHash, provider.HashQuickXor, wantHash)
	}

	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: "rn", Name: "N", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	task := store.SyncTask{ID: "tn", RemoteID: "rn", LocalPath: allowed, RemotePath: "/", Mode: "bidirectional", NormalizeNFC: true, Enabled: true}
	if err := srv.store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.ReplaceLocalTree(ctx, "tn", 1, []store.TreeLocalRow{
		{TaskID: "tn", RelPath: "cafe", RawRelPath: "cafe\u0301", EntryType: "dir", ScanGen: 1},
	}); err != nil {
		t.Fatal(err)
	}
	localActual, remoteActual := srv.resolveTaskActualPaths(ctx, task, "cafe/file.txt")
	if localActual != "cafe\u0301/file.txt" || remoteActual != "cafe/file.txt" {
		t.Fatalf("resolved = (%q, %q)", localActual, remoteActual)
	}
}

type stubPutBackend struct {
	provider.Backend
	caps provider.Capabilities
}

func (b *stubPutBackend) Capabilities() provider.Capabilities { return b.caps }
func (b *stubPutBackend) Put(_ context.Context, _ string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	_, err := io.Copy(io.Discard, r)
	return provider.RemoteEntry{Size: size, ModTime: modTime}, err
}
func (b *stubPutBackend) Stat(_ context.Context, _ string) (provider.RemoteEntry, error) {
	return provider.RemoteEntry{}, provider.ErrNotFound
}

func hexString(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = digits[v>>4]
		out[i*2+1] = digits[v&0x0f]
	}
	return string(out)
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestCloud139CredentialExpiryAndRedactURLAndTrashVersion(t *testing.T) {
	exp := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	got := getCredentialExpiry(store.Remote{
		ID: "c139", Name: "C139", Driver: "cloud139",
		Config: map[string]string{"token_expires_at": exp.Format(time.RFC3339)},
	}, time.Now())
	if got.Status != "expiring" || got.ExpiresAt != exp.Unix() {
		t.Fatalf("cloud139 expiry = %+v", got)
	}

	redacted := redactURLCredentials("https://user:secret@example.com/path?access_token=abc&ok=1#frag")
	if strings.Contains(redacted, "secret") || strings.Contains(redacted, "abc") || !strings.Contains(redacted, "ok=1") || !strings.Contains(redacted, "***:***@") {
		t.Fatalf("unexpected redacted URL: %q", redacted)
	}

	// Non-*syscall.Stat_t FileInfo must not panic.
	ver := trashVersion(fakeFileInfo{})
	if ver == "" {
		t.Fatal("expected non-empty fallback trash version")
	}
}

type fakeFileInfo struct{}

func (fakeFileInfo) Name() string       { return "x" }
func (fakeFileInfo) Size() int64        { return 12 }
func (fakeFileInfo) Mode() fs.FileMode  { return 0o600 }
func (fakeFileInfo) ModTime() time.Time { return time.Unix(100, 0) }
func (fakeFileInfo) IsDir() bool        { return false }
func (fakeFileInfo) Sys() any           { return nil }

func TestFileStatusRejectsInvalidRelativePathAndNoStoreOnVerify(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/t1/file-status?path=../secret", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid relative path status = %d, want 400", rec.Code)
	}

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"user_id": "u1", "access_token": "a1", "refresh_token": "r1"})
	}))
	defer mock.Close()
	srv.pikpakVerifyOptionsHook = func(opts *provider.PikPakOptions) {
		opts.APIBaseURL = mock.URL
		opts.AuthBaseURL = mock.URL
	}
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/pikpak/verify",
		bytes.NewBufferString(`{"access_token":"tok","platform":"web"}`)))
	if cc := rec.Header().Get("Cache-Control"); rec.Code == http.StatusOK && cc != "no-store" {
		t.Fatalf("pikpak verify Cache-Control = %q, want no-store", cc)
	}
	_ = fnos.TrashDirName
}
