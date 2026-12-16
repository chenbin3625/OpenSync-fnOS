package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

// TestCompressOverwriteKeepsRemoteWhenMetadataRejected overwrites a file on a
// compressed WebDAV task while the server rejects metadata (.json) uploads but
// still allows deletes. The previous compressed copy must survive every retry.
func TestCompressOverwriteKeepsRemoteWhenMetadataRejected(t *testing.T) {
	for _, tc := range []struct {
		name    string
		oldSize int
		newSize int
	}{
		{"same size", 8192, 8192},
		{"different size", 8192, 9000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, db, cipher, root := newPhase3TestHarness(t)
			dav := newMiniWebDAV()
			var rejectMeta atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, ".json") && rejectMeta.Load() {
					http.Error(w, "cannot store metadata", http.StatusForbidden)
					return
				}
				if r.Method == "MOVE" {
					serveMiniWebDAVMove(dav, w, r)
					return
				}
				dav.ServeHTTP(w, r)
			}))
			defer server.Close()

			factory := provider.NewFactory(provider.GlobalConfigStorage(), nil, nil)
			adapter := NewStoreEngineAdapter(db, cipher, factory)
			sched := engine.NewScheduler(adapter, adapter, srv.WSHub(), engine.WithTickInterval(time.Hour))
			srv.SetRuntime(factory, sched)
			ctx := t.Context()
			if err := db.CreateRemote(ctx, cipher, store.Remote{ID: "r", Name: "dav", Driver: "webdav", Config: map[string]string{"url": server.URL, "vendor": "standard"}}); err != nil {
				t.Fatal(err)
			}
			if err := db.CreateTask(ctx, store.SyncTask{ID: "t", RemoteID: "r", LocalPath: root, RemotePath: "/sync", Mode: "upload_only", ConflictPolicy: "local_wins", Enabled: true, CompressionEnabled: true, CompressionMode: "gzip"}); err != nil {
				t.Fatal(err)
			}
			if err := sched.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer sched.Stop()

			modTime := time.Now().Add(-time.Hour).Truncate(time.Second)
			upload := func(v byte, size int) store.SyncRun {
				t.Helper()
				writeLocalTestFile(t, root, "file.txt", bytes.Repeat([]byte{v}, size))
				modTime = modTime.Add(10 * time.Second)
				if err := os.Chtimes(filepath.Join(root, "file.txt"), modTime, modTime); err != nil {
					t.Fatal(err)
				}
				if err := sched.RunNow(ctx, "t", engine.TriggerManual); err != nil {
					t.Fatal(err)
				}
				if err := sched.WaitTaskIdle(ctx, "t"); err != nil {
					t.Fatal(err)
				}
				runs, err := db.ListSyncRuns(ctx, "t", 1)
				if err != nil || len(runs) != 1 {
					t.Fatalf("list runs: %v %v", runs, err)
				}
				return runs[0]
			}
			snapshot := func() map[string]string {
				dav.mu.RLock()
				defer dav.mu.RUnlock()
				out := make(map[string]string, len(dav.files))
				for p, f := range dav.files {
					out[p] = string(f.data)
				}
				return out
			}
			names := func(m map[string]string) []string {
				out := make([]string, 0, len(m))
				for p := range m {
					out = append(out, p)
				}
				sort.Strings(out)
				return out
			}

			if run := upload('a', tc.oldSize); run.UploadedCnt != 1 {
				t.Fatalf("initial upload: %+v", run)
			}
			before := snapshot()
			if len(before) != 2 {
				t.Fatalf("expected data and metadata objects, got %v", names(before))
			}

			rejectMeta.Store(true)
			if run := upload('b', tc.newSize); run.UploadedCnt != 0 {
				t.Fatalf("overwrite should fail while metadata is rejected: %+v", run)
			}
			after := snapshot()
			if len(after) != len(before) {
				t.Fatalf("remote objects changed from %v to %v", names(before), names(after))
			}
			for p, data := range before {
				if after[p] != data {
					t.Fatalf("previous object %s was removed or changed; remaining %v", p, names(after))
				}
			}

			rejectMeta.Store(false)
			if run := upload('c', tc.newSize); run.UploadedCnt != 1 {
				t.Fatalf("overwrite after recovery: %+v", run)
			}
			if final := snapshot(); len(final) != 2 {
				t.Fatalf("expected only the new data and metadata objects, got %v", names(final))
			}
		})
	}
}

// serveMiniWebDAVMove implements RFC 4918 MOVE for files on top of miniWebDAV.
func serveMiniWebDAVMove(d *miniWebDAV, w http.ResponseWriter, r *http.Request) {
	dst, err := url.Parse(r.Header.Get("Destination"))
	if err != nil {
		http.Error(w, "bad destination", http.StatusBadRequest)
		return
	}
	src, target := path.Clean("/"+r.URL.Path), path.Clean("/"+dst.Path)
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[src]
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, existed := d.files[target]
	if existed && r.Header.Get("Overwrite") == "F" {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	delete(d.files, src)
	d.files[target] = f
	if existed {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusCreated)
}
