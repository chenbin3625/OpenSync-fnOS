package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type captureCall struct {
	side   string
	rel    string
	action string
	runID  string
}

type fakeVersionManager struct {
	mu    sync.Mutex
	calls []captureCall
	err   error
}

func (m *fakeVersionManager) CaptureLocal(_ context.Context, task TaskSpec, _ *os.Root, relPath, sourceAction, runID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, captureCall{side: "local", rel: relPath, action: sourceAction, runID: runID})
	return m.err
}

func (m *fakeVersionManager) CaptureRemote(_ context.Context, task TaskSpec, _ provider.Backend, relPath, sourceAction, runID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, captureCall{side: "remote", rel: relPath, action: sourceAction, runID: runID})
	return m.err
}

func (m *fakeVersionManager) snapshot() []captureCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]captureCall(nil), m.calls...)
}

func runVersionCaptureAction(t *testing.T, manager *fakeVersionManager, task TaskSpec, backend provider.Backend, action Action) error {
	t.Helper()
	exec := NewExecutor(newMockStateStore(), nil, nil, nil, nil, nil, ExecutorConfig{VersionManager: manager})
	exec.retryBaseBackoff = time.Millisecond
	run := &RunRecord{ID: "run", TaskID: task.ID}
	diff := DiffResult{Actions: []Action{action}}
	_, err := exec.Execute(context.Background(), task, run, backend, diff, nil, nil, nil)
	return err
}

func TestExecutorCapturesLocalBeforeDownloadOverwrite(t *testing.T) {
	root := t.TempDir()
	const name = "report.txt"
	writeLocalFile(t, root, name, "old local")
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile(name, []byte("new remote"), time.Now())
	manager := &fakeVersionManager{}
	task := TaskSpec{ID: "task", LocalPath: root}
	err := runVersionCaptureAction(t, manager, task, backend, Action{
		Phase: PhaseTransfer, Type: ActionDownload, RelPath: name, EntryType: EntryFile,
	})
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	calls := manager.snapshot()
	if len(calls) != 1 || calls[0].side != "local" || calls[0].action != string(ActionDownload) || calls[0].rel != name {
		t.Fatalf("unexpected capture calls: %+v", calls)
	}
	if got, _ := os.ReadFile(filepath.Join(root, name)); string(got) != "new remote" {
		t.Fatalf("download content = %q", got)
	}
}

func TestExecutorCapturesLocalBeforeDeleteAndTrash(t *testing.T) {
	for _, actionType := range []ActionType{ActionDeleteLocal, ActionTrashLocal} {
		t.Run(string(actionType), func(t *testing.T) {
			root := t.TempDir()
			const name = "old.txt"
			writeLocalFile(t, root, name, "old bytes")
			manager := &fakeVersionManager{}
			task := TaskSpec{ID: "task", LocalPath: root, DeletePolicy: DeleteTrashLocal}
			err := runVersionCaptureAction(t, manager, task, newMockBackend(provider.Capabilities{}), Action{
				Phase: PhaseDeleteFile, Type: actionType, RelPath: name, EntryType: EntryFile,
			})
			if err != nil {
				t.Fatalf("%s: %v", actionType, err)
			}
			calls := manager.snapshot()
			if len(calls) != 1 || calls[0].side != "local" || calls[0].action != string(actionType) {
				t.Fatalf("unexpected capture calls: %+v", calls)
			}
			if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
				t.Fatalf("source still exists after %s: %v", actionType, err)
			}
		})
	}
}

func TestExecutorCapturesRemoteBeforeUploadOverwrite(t *testing.T) {
	root := t.TempDir()
	const name = "report.txt"
	writeLocalFile(t, root, name, "new local")
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile(name, []byte("old remote"), time.Now())
	manager := &fakeVersionManager{}
	task := TaskSpec{ID: "task", LocalPath: root, Mode: ModeUploadOnly, ConflictPolicy: ConflictLocalWins}
	err := runVersionCaptureAction(t, manager, task, backend, Action{
		Phase: PhaseTransfer, Type: ActionUpload, RelPath: name, EntryType: EntryFile,
	})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	calls := manager.snapshot()
	if len(calls) != 1 || calls[0].side != "remote" || calls[0].action != string(ActionUpload) {
		t.Fatalf("unexpected capture calls: %+v", calls)
	}
	if got, _ := backend.readFile(name); string(got) != "new local" {
		t.Fatalf("upload content = %q", got)
	}
}

func TestExecutorCapturesRemoteBeforeDelete(t *testing.T) {
	root := t.TempDir()
	const name = "remote.txt"
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile(name, []byte("remote bytes"), time.Now())
	manager := &fakeVersionManager{}
	task := TaskSpec{ID: "task", LocalPath: root}
	err := runVersionCaptureAction(t, manager, task, backend, Action{
		Phase: PhaseDeleteFile, Type: ActionDeleteRemote, RelPath: name, EntryType: EntryFile,
	})
	if err != nil {
		t.Fatalf("delete remote: %v", err)
	}
	calls := manager.snapshot()
	if len(calls) != 1 || calls[0].side != "remote" || calls[0].action != string(ActionDeleteRemote) {
		t.Fatalf("unexpected capture calls: %+v", calls)
	}
	if _, err := backend.Stat(context.Background(), name); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("remote still exists: %v", err)
	}
}

func TestExecutorFailsClosedWhenVersionCaptureFails(t *testing.T) {
	root := t.TempDir()
	const name = "report.txt"
	writeLocalFile(t, root, name, "old local")
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile(name, []byte("new remote"), time.Now())
	manager := &fakeVersionManager{err: errors.New("archive unavailable")}
	task := TaskSpec{ID: "task", LocalPath: root}
	err := runVersionCaptureAction(t, manager, task, backend, Action{
		Phase: PhaseTransfer, Type: ActionDownload, RelPath: name, EntryType: EntryFile,
	})
	if err == nil || !strings.Contains(err.Error(), "archive unavailable") {
		t.Fatalf("download error = %v, want capture failure", err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, name)); string(got) != "old local" {
		t.Fatalf("old local file was overwritten: %q", got)
	}
}
