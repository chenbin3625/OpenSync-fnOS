//go:build e2e_bench

package perfbench

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/api"
	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const (
	benchRemoteID   = "perf-remote"
	benchTaskID     = "perf-task"
	benchRemotePath = "/sync"
)

// benchEnv is one isolated end-to-end stack: a real SQLite store, the real
// provider factory, the real scheduler/executor, and an in-process disk-backed
// WebDAV server standing in for a cloud account.
type benchEnv struct {
	root      string
	localRoot string
	dataDir   string
	dbPath    string
	davRoot   string

	davURL  string
	dav     *webDAVServer
	httpSrv *httptest.Server

	cipher  *config.Cipher
	factory *provider.Factory
	store   *store.Store
	adapter *api.StoreEngineAdapter
	sched   *engine.Scheduler

	ctx     context.Context
	cancel  context.CancelFunc
	timeout time.Duration
}

func newBenchEnv(parent context.Context, root string, timeout time.Duration) (*benchEnv, error) {
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	e := &benchEnv{
		root:      root,
		localRoot: filepath.Join(root, "local"),
		dataDir:   filepath.Join(root, "data"),
		davRoot:   filepath.Join(root, "remote"),
		timeout:   timeout,
	}
	e.dbPath = filepath.Join(e.dataDir, "state.db")

	for _, dir := range []string{e.localRoot, e.dataDir, e.davRoot} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", dir, err)
		}
	}

	dav, err := newWebDAVServer(e.davRoot, "/dav")
	if err != nil {
		return nil, err
	}
	e.dav = dav
	mux := http.NewServeMux()
	mux.Handle("/dav/", dav)
	mux.Handle("/dav", dav)
	e.httpSrv = httptest.NewServer(mux)
	e.davURL = e.httpSrv.URL + "/dav"

	cipher, err := config.LoadOrCreateCipher(filepath.Join(e.dataDir, "master.key"))
	if err != nil {
		e.httpSrv.Close()
		return nil, fmt.Errorf("load cipher: %w", err)
	}
	e.cipher = cipher

	e.ctx, e.cancel = context.WithCancel(parent)

	st, err := store.Open(e.ctx, e.dbPath)
	if err != nil {
		e.close()
		return nil, fmt.Errorf("open store: %w", err)
	}
	e.store = st

	e.factory = provider.NewFactory(provider.GlobalConfigStorage(), nil, nil)
	if err := e.store.CreateRemote(e.ctx, e.cipher, store.Remote{
		ID:                 benchRemoteID,
		Name:               "Perf WebDAV",
		Driver:             "webdav",
		Config:             map[string]string{"url": e.davURL, "vendor": "other"},
		ProxyURL:           "direct",
		PollingIntervalSec: 86400,
	}); err != nil {
		e.close()
		return nil, fmt.Errorf("create remote: %w", err)
	}
	if err := e.store.CreateTask(e.ctx, store.SyncTask{
		ID:                  benchTaskID,
		RemoteID:            benchRemoteID,
		LocalPath:           e.localRoot,
		RemotePath:          benchRemotePath,
		Mode:                "bidirectional",
		Priority:            "medium",
		ConflictPolicy:      "keep_both_rename_local",
		DeletePolicy:        "propagate",
		ScanIntervalSec:     86400,
		DeltaIntervalSec:    0,
		Concurrency:         4,
		MassDeleteThreshold: 1.0,
		Enabled:             true,
	}); err != nil {
		e.close()
		return nil, fmt.Errorf("create task: %w", err)
	}

	if err := e.startScheduler(); err != nil {
		e.close()
		return nil, err
	}
	return e, nil
}

func (e *benchEnv) startScheduler() error {
	e.adapter = api.NewStoreEngineAdapter(e.store, e.cipher, e.factory)
	e.sched = engine.NewScheduler(
		e.adapter,
		e.adapter,
		nil,
		engine.WithTickInterval(time.Hour),
		engine.WithProgressInterval(time.Hour),
	)
	if err := e.sched.Start(e.ctx); err != nil {
		e.sched = nil
		return fmt.Errorf("start scheduler: %w", err)
	}
	return nil
}

// restart tears the runtime down and brings it back up against the same data
// directory, mirroring an application process restart.
func (e *benchEnv) restart(ctx context.Context) (int64, error) {
	if e.sched != nil {
		e.sched.Stop()
		e.sched = nil
	}
	if e.store != nil {
		if err := e.store.Close(); err != nil {
			return 0, fmt.Errorf("close store for restart: %w", err)
		}
		e.store = nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	st, err := store.Open(ctx, e.dbPath)
	if err != nil {
		return 0, fmt.Errorf("reopen store: %w", err)
	}
	e.store = st
	recovered, err := st.RecoverInterruptedRuns(ctx)
	if err != nil {
		return 0, fmt.Errorf("recover interrupted runs: %w", err)
	}
	e.factory = provider.NewFactory(provider.GlobalConfigStorage(), nil, nil)
	if err := e.startScheduler(); err != nil {
		return recovered, err
	}
	return recovered, nil
}

func (e *benchEnv) close() {
	if e.sched != nil {
		e.sched.Stop()
		e.sched = nil
	}
	if e.store != nil {
		_ = e.store.Close()
		e.store = nil
	}
	if e.httpSrv != nil {
		e.httpSrv.Close()
		e.httpSrv = nil
	}
	if e.cancel != nil {
		e.cancel()
		e.cancel = nil
	}
}

// runOnce triggers a manual sync and waits for the scheduler to finish it.
func (e *benchEnv) runOnce(ctx context.Context) (store.SyncRun, error) {
	runCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	if err := e.sched.RunNow(runCtx, benchTaskID, engine.TriggerManual); err != nil {
		return store.SyncRun{}, fmt.Errorf("trigger sync: %w", err)
	}
	if err := e.sched.WaitTaskIdle(runCtx, benchTaskID); err != nil {
		return store.SyncRun{}, fmt.Errorf("wait for sync: %w", err)
	}
	runs, err := e.store.ListSyncRuns(ctx, benchTaskID, 1)
	if err != nil {
		return store.SyncRun{}, fmt.Errorf("list sync runs: %w", err)
	}
	if len(runs) == 0 {
		return store.SyncRun{}, fmt.Errorf("no sync run recorded")
	}
	run := runs[0]
	if run.Status != engine.RunStatusSuccess {
		return run, fmt.Errorf("sync run status=%s failed_cnt=%d error=%q",
			run.Status, run.FailedCnt, run.ErrorSummary)
	}
	return run, nil
}

func (e *benchEnv) dbBytes() int64 {
	var total int64
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(e.dbPath + suffix)
		if err == nil {
			total += info.Size()
		}
	}
	return total
}

// localPath resolves a corpus-relative path inside the local sync root.
func (e *benchEnv) localPath(rel string) string {
	return filepath.Join(e.localRoot, filepath.FromSlash(rel))
}

// remoteDiskPath resolves a path below the remote sync root on the simulated
// server's disk. Used only for post-run assertions.
func (e *benchEnv) remoteDiskPath(rel string) string {
	return filepath.Join(e.davRoot, "sync", filepath.FromSlash(rel))
}

func (e *benchEnv) remoteFileSize(rel string) (int64, error) {
	info, err := os.Stat(e.remoteDiskPath(rel))
	if err != nil {
		return 0, err
	}
	if info.IsDir() {
		return 0, fmt.Errorf("%s is a directory", rel)
	}
	return info.Size(), nil
}

func (e *benchEnv) remoteDirExists(rel string) bool {
	info, err := os.Stat(e.remoteDiskPath(rel))
	return err == nil && info.IsDir()
}

// putRemote simulates a peer device writing through the cloud API during
// setup; it bypasses the engine on purpose.
func (e *benchEnv) putRemote(ctx context.Context, rel string, data []byte) error {
	u := e.httpSrv.URL + "/dav/sync/" + strings.TrimPrefix(rel, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	resp, err := e.httpSrv.Client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("remote PUT %s: status %d", rel, resp.StatusCode)
	}
	return nil
}
