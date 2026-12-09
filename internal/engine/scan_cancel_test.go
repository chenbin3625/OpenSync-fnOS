package engine

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type listHookBackend struct {
	*mockBackend
	listFn func(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error)
}

func (b *listHookBackend) OpenBackend(_ context.Context, _, _ string) (provider.Backend, bool, error) {
	return b, false, nil
}

func (b *listHookBackend) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	if b.listFn != nil {
		return b.listFn(ctx, remotePath)
	}
	return b.mockBackend.List(ctx, remotePath)
}

func TestSchedulerScanLocalErrorCancelsRemoteScan(t *testing.T) {
	localRoot := t.TempDir()
	// An unresolved swap file is a fatal local scan error that must abort the
	// local scan immediately and cancel the concurrent remote scan.
	writeLocalFile(t, localRoot, swapTempPrefix+"interrupted", "swap-content")

	store := newMockStateStore()
	var listCalled, remoteCanceled atomic.Bool
	backend := &listHookBackend{
		mockBackend: newMockBackend(provider.Capabilities{
			DefaultConcurrency: 1,
		}),
		listFn: func(ctx context.Context, _ string) ([]provider.RemoteEntry, error) {
			listCalled.Store(true)
			select {
			case <-ctx.Done():
				remoteCanceled.Store(true)
				return nil, ctx.Err()
			case <-time.After(5 * time.Second):
				return nil, errors.New("remote scan was not canceled promptly")
			}
		},
	}

	store.addTask(TaskSpec{
		ID:                  "task-scan-cancel",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/docker",
		Mode:                ModeUploadOnly,
		ConflictPolicy:      ConflictLocalWins,
		DeletePolicy:        DeletePropagate,
		Concurrency:         1,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()

	start := time.Now()
	runAndWait(t, sched, "task-scan-cancel")
	elapsed := time.Since(start)

	// Either cancelScan fired before scanRemote even invoked List (aborted on
	// ctx.Err() at scanRemote entry), or List saw ctx.Done() promptly.
	if listCalled.Load() && !remoteCanceled.Load() {
		t.Fatalf("expected remote scan context to be canceled when local scan failed")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected fast cancellation on local scan error, took %v", elapsed)
	}
	run := store.lastRun()
	if run.Status != RunStatusFailed {
		t.Fatalf("run status = %q, want failed", run.Status)
	}
	if !strings.Contains(run.ErrorSummary, "local scan:") {
		t.Fatalf("expected local scan error summary, got %q", run.ErrorSummary)
	}
}

func TestSchedulerScanRemoteErrorReportedNotLocalCanceled(t *testing.T) {
	localRoot := t.TempDir()
	// Create a few files so local scan is non-trivial.
	writeLocalFile(t, localRoot, "a.txt", "hello")

	store := newMockStateStore()
	backend := &listHookBackend{
		mockBackend: newMockBackend(provider.Capabilities{
			DefaultConcurrency: 1,
		}),
		listFn: func(_ context.Context, _ string) ([]provider.RemoteEntry, error) {
			return nil, errors.New("connection reset by peer")
		},
	}

	store.addTask(TaskSpec{
		ID:                  "task-remote-err",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/docker",
		Mode:                ModeUploadOnly,
		ConflictPolicy:      ConflictLocalWins,
		DeletePolicy:        DeletePropagate,
		Concurrency:         1,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
	})

	sched := NewScheduler(store, backend, nil)
	defer sched.Stop()

	runAndWait(t, sched, "task-remote-err")

	run := store.lastRun()
	if run.Status != RunStatusFailed {
		t.Fatalf("run status = %q, want failed", run.Status)
	}
	if !strings.Contains(run.ErrorSummary, "connection reset by peer") {
		t.Fatalf("expected remote error summary, got %q", run.ErrorSummary)
	}
}
