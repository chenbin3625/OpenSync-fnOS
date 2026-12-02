package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fn-cloudsync/fn-cloudsync/internal/engine"
	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
	"github.com/fn-cloudsync/fn-cloudsync/internal/store"
)

type conflictTestOpener func(context.Context) (provider.Backend, bool, error)

func (open conflictTestOpener) OpenBackend(ctx context.Context, _, _ string) (provider.Backend, bool, error) {
	return open(ctx)
}

type conflictFileBackend struct {
	provider.Backend
	deleteFile func(context.Context) error
	onMkdir    func()
}

func (b conflictFileBackend) Delete(ctx context.Context, _ string) error { return b.deleteFile(ctx) }

func (conflictFileBackend) Stat(context.Context, string) (provider.RemoteEntry, error) {
	return provider.RemoteEntry{RemoteID: "copy", Size: 4}, nil
}

func (b conflictFileBackend) Mkdir(context.Context, string) (provider.RemoteEntry, error) {
	if b.onMkdir != nil {
		b.onMkdir()
	}
	return provider.RemoteEntry{}, nil
}

func (conflictFileBackend) Close() error { return nil }

func setupConflictExclusionTask(t *testing.T, ctx context.Context, status string) (*Server, string) {
	t.Helper()
	srv, localPath := setupTestServer(t, true)
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: "remote", Name: "Test", Driver: "quark"}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateTask(ctx, store.SyncTask{ID: "task", RemoteID: "remote", LocalPath: localPath,
		Mode: string(engine.ModeBidirectional), Enabled: true, Status: status}); err != nil {
		t.Fatal(err)
	}
	return srv, localPath
}

func TestConflictRequestCancellationDoesNotPauseTask(t *testing.T) {
	srv, localPath := setupTestServer(t, true)
	ctx, stopTest := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopTest()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: "remote", Name: "Test", Driver: "webdav"}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateTask(ctx, store.SyncTask{ID: "task", RemoteID: "remote", LocalPath: localPath,
		Mode: string(engine.ModeBidirectional), Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.InsertConflict(ctx, store.ConflictRecord{ID: "record", TaskID: "task", RelPath: "test.txt", Status: "open"}); err != nil {
		t.Fatal(err)
	}

	started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)
	sched := engine.NewScheduler(adapter, conflictTestOpener(func(runCtx context.Context) (provider.Backend, bool, error) {
		close(started)
		<-runCtx.Done()
		close(cancelled)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, false, runCtx.Err()
	}), nil)
	srv.SetRuntime(nil, sched)
	t.Cleanup(sched.Stop)
	if err := sched.RunNow(ctx, "task", engine.TriggerManual); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("sync did not reach the backend")
	}

	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	done := make(chan int, 1)
	handler := srv.Handler()
	go func() {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequestWithContext(requestCtx, http.MethodPost,
			"/api/v1/conflicts/record/resolve", strings.NewReader(`{"action":"delete_copy"}`)))
		done <- response.Code
	}()
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("conflict request did not cancel in-flight sync")
	}
	cancelRequest()
	select {
	case status := <-done:
		if status != http.StatusConflict {
			t.Errorf("cancelled resolution status = %d, want 409", status)
		}
	case <-ctx.Done():
		t.Fatal("cancelled conflict request stayed blocked")
	}
	close(release)
	if err := sched.WaitTaskIdle(ctx, "task"); err != nil {
		t.Fatal(err)
	}
	if task, err := srv.store.GetTask(ctx, "task"); err != nil || task.Status != engine.StatusIdle {
		t.Errorf("task status after cancellation = %q, want %q, err = %v", task.Status, engine.StatusIdle, err)
	}
	if record, err := srv.store.GetConflict(ctx, "record"); err != nil || record.Status != "open" {
		t.Errorf("conflict status after cancellation = %q, want open, err = %v", record.Status, err)
	}
}

func TestConflictFileOperationBlocksTaskAndRemoteMutations(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	srv, _ := setupConflictExclusionTask(t, ctx, engine.StatusIdle)
	for _, record := range []store.ConflictRecord{
		{ID: "blocked", TaskID: "task", RunID: "batch", RelPath: "note.txt", ConflictCopyPath: "copy.txt", ResolutionApplied: "keep_both_rename_local", Status: "open"},
		{ID: "other", TaskID: "task", RelPath: "other.txt", Status: "open"},
	} {
		if err := srv.store.InsertConflict(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	if err := srv.store.CommitFileBaselineAndLog(ctx, "task",
		&store.TreeBaselineRow{RelPath: "copy.txt", EntryType: "file", RemoteID: "copy", RemoteSize: 4}, "",
		store.TransferLog{RunID: "batch", ActionType: "upload", RelPath: "copy.txt", TargetPath: "note.txt"}); err != nil {
		t.Fatal(err)
	}
	started, finish := make(chan struct{}), make(chan struct{})
	factory := provider.NewFactory(nil, nil, nil)
	factory.SetQuarkOpener(func(context.Context, provider.QuarkOptions) (provider.Backend, error) {
		return conflictFileBackend{deleteFile: func(opCtx context.Context) error {
			close(started)
			select {
			case <-finish:
				return nil
			case <-opCtx.Done():
				return opCtx.Err()
			}
		}}, nil
	})
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, factory)
	sched := engine.NewScheduler(adapter, conflictTestOpener(func(context.Context) (provider.Backend, bool, error) {
		return nil, false, errors.New("unexpected sync")
	}), nil)
	t.Cleanup(sched.Stop)
	srv.SetRuntime(factory, sched)
	handler := srv.Handler()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body)))
		return res
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- request(http.MethodPost, "/api/v1/conflicts/blocked/resolve", `{"action":"delete_copy"}`)
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first conflict did not reach the backend")
	}
	for _, operation := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/conflicts/other/resolve", `{"action":"delete_copy"}`},
		{http.MethodPost, "/api/v1/tasks/task/run", ""},
		{http.MethodPost, "/api/v1/tasks/task/resume", ""},
		{http.MethodPost, "/api/v1/tasks/task/rescan", ""},
		{http.MethodPut, "/api/v1/tasks/task", `{"scan_interval_sec":120}`},
		{http.MethodPut, "/api/v1/remotes/remote", `{"name":"Edited"}`},
		{http.MethodDelete, "/api/v1/tasks/task", ""},
		{http.MethodDelete, "/api/v1/remotes/remote?cascade=true", ""},
	} {
		if res := request(operation.method, operation.path, operation.body); res.Code != http.StatusConflict {
			t.Errorf("%s %s = %d, want conflict: %s", operation.method, operation.path, res.Code, res.Body.String())
		}
	}
	if task, err := srv.store.GetTask(ctx, "task"); err != nil || task.Status != engine.StatusIdle {
		t.Errorf("task while resolving = %q, want idle; err = %v", task.Status, err)
	}
	close(finish)
	select {
	case res := <-done:
		if res.Code != http.StatusOK {
			t.Fatalf("first resolution = %d: %s", res.Code, res.Body.String())
		}
	case <-ctx.Done():
		t.Fatal("first resolution did not finish")
	}
	if res := request(http.MethodPost, "/api/v1/conflicts/other/resolve", `{"action":"delete_copy"}`); res.Code != http.StatusOK {
		t.Fatalf("next conflict after release = %d: %s", res.Code, res.Body.String())
	}
}

func TestDirectoryConflictFollowUpRespectsTaskState(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		disconnect   bool
	}{
		{name: "idle", status: engine.StatusIdle},
		{name: "disconnect after mkdir", status: engine.StatusIdle, disconnect: true},
		{name: "paused", status: engine.StatusPaused},
		{name: "circuit open", status: engine.StatusCircuitOpen},
		{name: "auth expired", status: engine.StatusAuthExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			requestCtx, disconnect := context.WithCancel(ctx)
			defer disconnect()
			srv, localPath := setupConflictExclusionTask(t, ctx, tc.status)
			if err := os.Mkdir(filepath.Join(localPath, "folder"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := srv.store.InsertConflict(ctx, store.ConflictRecord{ID: "directory", TaskID: "task", RelPath: "folder", Status: "open"}); err != nil {
				t.Fatal(err)
			}
			factory := provider.NewFactory(nil, nil, nil)
			factory.SetQuarkOpener(func(context.Context, provider.QuarkOptions) (provider.Backend, error) {
				backend := conflictFileBackend{}
				if tc.disconnect {
					backend.onMkdir = disconnect
				}
				return backend, nil
			})
			adapter := NewStoreEngineAdapter(srv.store, srv.cipher, factory)
			observed := make(chan string, 1)
			sched := engine.NewScheduler(adapter, conflictTestOpener(func(runCtx context.Context) (provider.Backend, bool, error) {
				record, err := srv.store.GetConflict(runCtx, "directory")
				if err != nil {
					return nil, false, err
				}
				observed <- record.Status
				return nil, false, errors.New("end test after observing the follow-up run")
			}), nil)
			t.Cleanup(sched.Stop)
			srv.SetRuntime(factory, sched)
			res := httptest.NewRecorder()
			srv.Handler().ServeHTTP(res, httptest.NewRequestWithContext(requestCtx, http.MethodPost,
				"/api/v1/conflicts/directory/resolve", strings.NewReader(`{"action":"keep_local"}`)))
			if res.Code != http.StatusOK {
				t.Fatalf("resolve directory = %d: %s", res.Code, res.Body.String())
			}
			if err := sched.WaitTaskIdle(ctx, "task"); err != nil {
				t.Fatal(err)
			}
			if tc.status == engine.StatusIdle {
				select {
				case seen := <-observed:
					if seen != "resolved" {
						t.Errorf("follow-up observed conflict status %q before resolution committed", seen)
					}
				default:
					t.Error("follow-up scan was not started")
				}
			} else {
				if len(observed) > 0 {
					t.Error("follow-up scan bypassed a task control state")
				}
				if task, err := srv.store.GetTask(ctx, "task"); err != nil || task.Status != tc.status {
					t.Errorf("task status = %q, want %q, err = %v", task.Status, tc.status, err)
				}
			}
		})
	}
}
