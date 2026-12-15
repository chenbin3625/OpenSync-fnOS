package cloud189

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

var _ provider.VersionedMover = (*Client)(nil)

// childrenByName snapshots the direct children of parentID.
func (m *mock189Server) childrenByName(parentID string) map[string]mockNode {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]mockNode)
	for _, n := range m.nodes {
		if n.ParentID == parentID {
			out[n.Name] = *n
		}
	}
	return out
}

func assertNoStagingLeftovers(t *testing.T, m *mock189Server) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.nodes {
		if strings.HasPrefix(n.Name, ".opensync.tmp.") {
			t.Fatalf("leftover staging/backup entry %q (id=%s, parent=%s)", n.Name, n.ID, n.ParentID)
		}
	}
}

func TestMoveCrossDirRenameKeepsUnrelatedSourceNameInTarget(t *testing.T) {
	m := newMock189Server(t)
	srcDir := m.addFolder(DefaultPersonalRootID, "src")
	dstDir := m.addFolder(DefaultPersonalRootID, "dst")
	srcID := m.addFile(srcDir, "a.txt", []byte("moving"), "")
	unrelatedID := m.addFile(dstDir, "a.txt", []byte("unrelated"), "")
	replacedID := m.addFile(dstDir, "b.txt", []byte("old-b"), "")
	c := newTestClient(t, m)

	if err := c.Move(context.Background(), "src/a.txt", "dst/b.txt"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if got := m.batchManageCalls.Load(); got != 0 {
		t.Fatalf("Move resolved a batch conflict %d times; it must never overwrite", got)
	}

	dst := m.childrenByName(dstDir)
	if n, ok := dst["a.txt"]; !ok || n.ID != unrelatedID || string(n.Data) != "unrelated" {
		t.Fatalf("unrelated dst/a.txt was clobbered: %+v (exists=%v)", n, ok)
	}
	if n, ok := dst["b.txt"]; !ok || n.ID != srcID || string(n.Data) != "moving" {
		t.Fatalf("dst/b.txt is not the moved source: %+v (exists=%v)", n, ok)
	}
	m.mu.Lock()
	_, replacedStillThere := m.nodes[replacedID]
	m.mu.Unlock()
	if replacedStillThere {
		t.Fatal("replaced destination backup was not removed")
	}
	if _, ok := m.childrenByName(srcDir)["a.txt"]; ok {
		t.Fatal("source still present after move")
	}
	assertNoStagingLeftovers(t, m)
}

func TestMoveSameDirOverwriteRestoresDestinationOnFailure(t *testing.T) {
	m := newMock189Server(t)
	dir := m.addFolder(DefaultPersonalRootID, "dir")
	srcID := m.addFile(dir, "a.txt", []byte("new"), "")
	dstID := m.addFile(dir, "b.txt", []byte("keep-me"), "")
	c := newTestClient(t, m)

	// Fail renaming the source into place once the old destination is gone.
	m.mu.Lock()
	m.renameHook = func(id, newName string) bool {
		return id == srcID && newName == "b.txt" && m.childByNameLocked(dir, "b.txt", id) == nil
	}
	m.mu.Unlock()

	err := c.Move(context.Background(), "dir/a.txt", "dir/b.txt")
	if err == nil {
		t.Fatal("Move succeeded despite injected rename failure")
	}
	if errors.Is(err, provider.ErrRecoveryRequired) {
		t.Fatalf("rollback should have succeeded, got %v", err)
	}
	got := m.childrenByName(dir)
	if n, ok := got["b.txt"]; !ok || n.ID != dstID || string(n.Data) != "keep-me" {
		t.Fatalf("destination was not preserved: %+v (exists=%v)", n, ok)
	}
	if n, ok := got["a.txt"]; !ok || n.ID != srcID {
		t.Fatalf("source was not preserved: %+v (exists=%v)", n, ok)
	}
	assertNoStagingLeftovers(t, m)

	// When the rollback also fails, the caller must be told to recover.
	m.mu.Lock()
	m.renameHook = func(id, newName string) bool {
		return newName == "b.txt" && m.childByNameLocked(dir, "b.txt", id) == nil
	}
	m.mu.Unlock()
	if err := c.Move(context.Background(), "dir/a.txt", "dir/b.txt"); !errors.Is(err, provider.ErrRecoveryRequired) {
		t.Fatalf("expected ErrRecoveryRequired when rollback fails, got %v", err)
	}
	m.mu.Lock()
	_, dstExists := m.nodes[dstID]
	m.mu.Unlock()
	if !dstExists {
		t.Fatal("destination was deleted although the replacement never took its name")
	}
}

func TestMoveIfUnchangedVerifiesSourceAndRefusesOverwrite(t *testing.T) {
	m := newMock189Server(t)
	srcDir := m.addFolder(DefaultPersonalRootID, "src")
	dstDir := m.addFolder(DefaultPersonalRootID, "dst")
	m.addFile(srcDir, "a.txt", []byte("v1"), "")
	takenID := m.addFile(dstDir, "taken.txt", []byte("taken"), "")
	c := newTestClient(t, m)
	ctx := context.Background()

	expected, err := c.Stat(ctx, "src/a.txt")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}

	// Existing destination: refuse, leave both untouched.
	if err := c.MoveIfUnchanged(ctx, "src/a.txt", "dst/taken.txt", expected); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("overwrite: got %v, want ErrRemoteChanged", err)
	}
	if n, ok := m.childrenByName(dstDir)["taken.txt"]; !ok || n.ID != takenID {
		t.Fatal("MoveIfUnchanged modified an existing destination")
	}

	// Source replaced after observation (cache still holds the old version).
	m.mu.Lock()
	for _, n := range m.nodes {
		if n.ParentID == srcDir && n.Name == "a.txt" {
			n.Data = []byte("v2-longer")
		}
	}
	m.mu.Unlock()
	if err := c.MoveIfUnchanged(ctx, "src/a.txt", "dst/b.txt", expected); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("changed source: got %v, want ErrRemoteChanged", err)
	}
	if _, ok := m.childrenByName(dstDir)["b.txt"]; ok {
		t.Fatal("MoveIfUnchanged moved a changed source")
	}

	// Unchanged source moves and renames.
	current, err := c.Stat(provider.WithFreshMetadata(ctx), "src/a.txt")
	if err != nil {
		t.Fatalf("fresh Stat: %v", err)
	}
	if err := c.MoveIfUnchanged(ctx, "src/a.txt", "dst/b.txt", current); err != nil {
		t.Fatalf("MoveIfUnchanged: %v", err)
	}
	if n, ok := m.childrenByName(dstDir)["b.txt"]; !ok || n.ID != current.RemoteID {
		t.Fatal("unchanged source was not moved to dst/b.txt")
	}

	// Missing source reports a changed remote.
	if err := c.MoveIfUnchanged(ctx, "src/a.txt", "dst/c.txt", current); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("missing source: got %v, want ErrRemoteChanged", err)
	}
	assertNoStagingLeftovers(t, m)
}

func TestMoveInvalidatesCacheWhenBatchTaskFails(t *testing.T) {
	m := newMock189Server(t)
	srcDir := m.addFolder(DefaultPersonalRootID, "src")
	dstDir := m.addFolder(DefaultPersonalRootID, "dst")
	srcID := m.addFile(srcDir, "a.txt", []byte("data"), "")
	c := newTestClient(t, m)
	ctx := context.Background()

	if _, err := c.List(ctx, "src"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(ctx, "dst"); err != nil {
		t.Fatal(err)
	}

	// The MOVE is applied but reported as failed, and moving it back is rejected.
	m.mu.Lock()
	m.moveOutcomes = []string{"applied-failed", "rejected"}
	m.mu.Unlock()
	if err := c.Move(ctx, "src/a.txt", "dst/a.txt"); !errors.Is(err, provider.ErrRecoveryRequired) {
		t.Fatalf("expected ErrRecoveryRequired, got %v", err)
	}
	if n, ok := m.childrenByName(dstDir)["a.txt"]; !ok || n.ID != srcID {
		t.Fatal("test setup: file should be stranded in dst")
	}

	// Cached (non-fresh) lookups must reflect the server, not pre-move listings.
	if _, err := c.Stat(ctx, "src/a.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("stale cache: src/a.txt Stat = %v, want ErrNotFound", err)
	}
	if st, err := c.Stat(ctx, "dst/a.txt"); err != nil || st.RemoteID != srcID {
		t.Fatalf("stale cache: dst/a.txt Stat = %+v, %v", st, err)
	}
}

func TestFreshListingDoesNotPopulateCache(t *testing.T) {
	m := newMock189Server(t)
	c := newTestClient(t, m)
	ctx := context.Background()

	if _, err := c.List(provider.WithFreshMetadata(ctx), ""); err != nil {
		t.Fatal(err)
	}
	// A concurrent mutation lands after the fresh listing was fetched.
	newID := m.addFile(DefaultPersonalRootID, "late.txt", []byte("x"), "")

	st, err := c.Stat(ctx, "late.txt")
	if err != nil || st.RemoteID != newID {
		t.Fatalf("fresh listing was cached and hid a newer entry: %+v, %v", st, err)
	}
}

func TestFreshMkdirAndMoveIgnoreStaleCachedParent(t *testing.T) {
	m := newMock189Server(t)
	srcDir := m.addFolder(DefaultPersonalRootID, "src")
	oldDst := m.addFolder(DefaultPersonalRootID, "dst")
	srcID := m.addFile(srcDir, "a.txt", []byte("data"), "")
	oldDocs := m.addFolder(DefaultPersonalRootID, "docs")
	c := newTestClient(t, m)
	ctx := context.Background()

	if _, err := c.List(ctx, ""); err != nil { // cache root with docs and dst
		t.Fatal(err)
	}
	m.mu.Lock()
	m.nodes[oldDocs].Name = "docs-archive"
	m.nodes[oldDst].Name = "dst-archive"
	m.mu.Unlock()

	entry, err := c.Mkdir(provider.WithFreshMetadata(ctx), "docs")
	if err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if entry.RemoteID == oldDocs {
		t.Fatal("fresh Mkdir returned the renamed directory from cache")
	}

	if err := c.Move(ctx, "src/a.txt", "dst/a.txt"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	m.mu.Lock()
	parent := m.nodes[srcID].ParentID
	m.mu.Unlock()
	if parent == oldDst {
		t.Fatal("Move used a stale cached destination parent")
	}
	if n, ok := m.childrenByName(DefaultPersonalRootID)["dst"]; !ok || n.ID != parent {
		t.Fatalf("moved file is not under the current dst folder (parent=%s)", parent)
	}
}
