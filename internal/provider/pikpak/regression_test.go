package pikpak

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// peekJSON decodes the request body and puts it back for the real handler.
func peekJSON(t *testing.T, r *http.Request, out any) {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	_ = json.Unmarshal(raw, out)
}

func (f *fakePikPak) setHook(hook func(w http.ResponseWriter, r *http.Request) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hook = hook
}

// failRenameTo rejects PATCH renames to name, except for the IDs in allow.
func failRenameTo(t *testing.T, name string, allow ...string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPatch || !strings.HasPrefix(r.URL.Path, "/drive/v1/files/") {
			return false
		}
		var body struct {
			Name string `json:"name"`
		}
		peekJSON(t, r, &body)
		id := strings.TrimPrefix(r.URL.Path, "/drive/v1/files/")
		for _, allowed := range allow {
			if id == allowed {
				return false
			}
		}
		if body.Name != name {
			return false
		}
		writeAPIError(w, http.StatusBadRequest, 3, "rename_rejected")
		return true
	}
}

func (f *fakePikPak) nodeByName(parentID, name string) *fakeNode {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, node := range f.nodes {
		if node.ParentID == parentID && node.Name == name {
			return node
		}
	}
	return nil
}

// assertNoReservedNames fails when a backup or staging entry was left behind.
func (f *fakePikPak) assertNoReservedNames(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, node := range f.nodes {
		if strings.HasPrefix(node.Name, ".opensync.tmp.") {
			t.Fatalf("leftover reserved entry %q (%s)", node.Name, node.ID)
		}
	}
}

func assertEntry(t *testing.T, client *Client, rel, wantID string) {
	t.Helper()
	entry, err := client.Stat(context.Background(), rel)
	if err != nil {
		t.Fatalf("stat %q: %v", rel, err)
	}
	if entry.RemoteID != wantID {
		t.Fatalf("%q id = %s, want %s", rel, entry.RemoteID, wantID)
	}
}

func TestPikPakOverwriteUploadKeepsOldFileWhenPublishFails(t *testing.T) {
	fake := newFakePikPak(t)
	docs := fake.addNode("root", "docs", kindFolder, nil)
	old := fake.addNode(docs.ID, "a.txt", kindFile, []byte("old-content"))
	client := newTestClient(t, fake, provider.PikPakOptions{SinglePutCutoff: 1024})
	fake.setHook(failRenameTo(t, "a.txt", old.ID))

	content := []byte("new")
	_, err := client.Put(context.Background(), "docs/a.txt", bytes.NewReader(content), int64(len(content)), time.Time{})
	if err == nil {
		t.Fatal("Put succeeded although publishing the upload was rejected")
	}
	if errors.Is(err, provider.ErrRecoveryRequired) {
		t.Fatalf("rollback should have succeeded: %v", err)
	}
	assertEntry(t, client, "docs/a.txt", old.ID)
	if node := fake.nodeByName(docs.ID, "a.txt"); node == nil || string(node.Content) != "old-content" {
		t.Fatalf("old file content lost: %+v", node)
	}
	fake.assertNoReservedNames(t)

	fake.setHook(nil)
	entry, err := client.Put(context.Background(), "docs/a.txt", bytes.NewReader(content), int64(len(content)), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if entry.RemoteID == old.ID || entry.Size != int64(len(content)) {
		t.Fatalf("overwrite entry = %+v", entry)
	}
	fake.mu.Lock()
	_, oldAlive := fake.nodes[old.ID]
	fake.mu.Unlock()
	if oldAlive {
		t.Fatal("old file was not trashed after a verified overwrite")
	}
	fake.assertNoReservedNames(t)
}

func TestPikPakMoveOverwriteKeepsDestinationWhenMoveFails(t *testing.T) {
	setup := func(t *testing.T) (*fakePikPak, *Client, *fakeNode, *fakeNode, *fakeNode, *fakeNode) {
		fake := newFakePikPak(t)
		a := fake.addNode("root", "a", kindFolder, nil)
		b := fake.addNode("root", "b", kindFolder, nil)
		src := fake.addNode(a.ID, "x.txt", kindFile, []byte("source"))
		dst := fake.addNode(b.ID, "y.txt", kindFile, []byte("destination"))
		return fake, newTestClient(t, fake, provider.PikPakOptions{}), a, b, src, dst
	}

	t.Run("batch move rejected", func(t *testing.T) {
		fake, client, _, _, src, dst := setup(t)
		fake.setHook(func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/drive/v1/files:batchMove" {
				return false
			}
			writeAPIError(w, http.StatusBadRequest, 3, "move_rejected")
			return true
		})
		if err := client.Move(context.Background(), "a/x.txt", "b/y.txt"); err == nil {
			t.Fatal("Move succeeded although batchMove was rejected")
		} else if errors.Is(err, provider.ErrRecoveryRequired) {
			t.Fatalf("rollback should have succeeded: %v", err)
		}
		assertEntry(t, client, "b/y.txt", dst.ID)
		assertEntry(t, client, "a/x.txt", src.ID)
		fake.assertNoReservedNames(t)
	})

	t.Run("publish rename rejected", func(t *testing.T) {
		fake, client, _, _, src, dst := setup(t)
		fake.setHook(failRenameTo(t, "y.txt", dst.ID))
		if err := client.Move(context.Background(), "a/x.txt", "b/y.txt"); err == nil {
			t.Fatal("Move succeeded although the final rename was rejected")
		} else if errors.Is(err, provider.ErrRecoveryRequired) {
			t.Fatalf("rollback should have succeeded: %v", err)
		}
		assertEntry(t, client, "b/y.txt", dst.ID)
		assertEntry(t, client, "a/x.txt", src.ID)
		fake.assertNoReservedNames(t)
	})

	t.Run("overwrite succeeds", func(t *testing.T) {
		fake, client, _, _, src, dst := setup(t)
		if err := client.Move(context.Background(), "a/x.txt", "b/y.txt"); err != nil {
			t.Fatal(err)
		}
		assertEntry(t, client, "b/y.txt", src.ID)
		if _, err := client.Stat(context.Background(), "a/x.txt"); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("source still exists: %v", err)
		}
		fake.mu.Lock()
		_, dstAlive := fake.nodes[dst.ID]
		fake.mu.Unlock()
		if dstAlive {
			t.Fatal("replaced destination was not trashed")
		}
		fake.assertNoReservedNames(t)
	})
}

func TestPikPakCrossDirRenameIgnoresUnrelatedSameName(t *testing.T) {
	fake := newFakePikPak(t)
	a := fake.addNode("root", "a", kindFolder, nil)
	b := fake.addNode("root", "b", kindFolder, nil)
	src := fake.addNode(a.ID, "foo.txt", kindFile, []byte("source"))
	unrelated := fake.addNode(b.ID, "foo.txt", kindFile, []byte("unrelated"))
	client := newTestClient(t, fake, provider.PikPakOptions{})
	// Like the real service, refuse to move an entry onto an existing name.
	fake.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/drive/v1/files:batchMove" {
			return false
		}
		var body struct {
			IDs []string `json:"ids"`
			To  struct {
				ParentID string `json:"parent_id"`
			} `json:"to"`
		}
		peekJSON(t, r, &body)
		fake.mu.Lock()
		defer fake.mu.Unlock()
		for _, id := range body.IDs {
			moving := fake.nodes[id]
			for _, node := range fake.nodes {
				if moving != nil && node.ParentID == body.To.ParentID && node.Name == moving.Name {
					writeAPIError(w, http.StatusBadRequest, 3, "file_duplicated_name")
					return true
				}
			}
		}
		return false
	})

	if err := client.Move(context.Background(), "a/foo.txt", "b/bar.txt"); err != nil {
		t.Fatal(err)
	}
	assertEntry(t, client, "b/bar.txt", src.ID)
	assertEntry(t, client, "b/foo.txt", unrelated.ID)
	if node := fake.nodeByName(b.ID, "foo.txt"); node == nil || string(node.Content) != "unrelated" {
		t.Fatalf("unrelated file changed: %+v", node)
	}
	if _, err := client.Stat(context.Background(), "a/foo.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("source still exists: %v", err)
	}
	fake.assertNoReservedNames(t)
}

func TestPikPakMoveIfUnchanged(t *testing.T) {
	fake := newFakePikPak(t)
	a := fake.addNode("root", "a", kindFolder, nil)
	b := fake.addNode("root", "b", kindFolder, nil)
	src := fake.addNode(a.ID, "x.txt", kindFile, []byte("source"))
	taken := fake.addNode(b.ID, "taken.txt", kindFile, []byte("taken"))
	client := newTestClient(t, fake, provider.PikPakOptions{})
	ctx := context.Background()

	expected, err := client.Stat(ctx, "a/x.txt")
	if err != nil {
		t.Fatal(err)
	}

	stale := expected
	stale.Size++
	if err := client.MoveIfUnchanged(ctx, "a/x.txt", "b/free.txt", stale); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("stale source: err = %v, want ErrRemoteChanged", err)
	}
	replaced := expected
	replaced.RemoteID = "node-other"
	if err := client.MoveIfUnchanged(ctx, "a/x.txt", "b/free.txt", replaced); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("replaced source: err = %v, want ErrRemoteChanged", err)
	}
	if err := client.MoveIfUnchanged(ctx, "a/missing.txt", "b/free.txt", expected); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("missing source: err = %v, want ErrRemoteChanged", err)
	}
	if err := client.MoveIfUnchanged(ctx, "a/x.txt", "b/taken.txt", expected); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("existing destination: err = %v, want ErrRemoteChanged", err)
	}
	assertEntry(t, client, "a/x.txt", src.ID)
	assertEntry(t, client, "b/taken.txt", taken.ID)

	if err := client.MoveIfUnchanged(ctx, "a/x.txt", "b/free.txt", expected); err != nil {
		t.Fatal(err)
	}
	assertEntry(t, client, "b/free.txt", src.ID)
	assertEntry(t, client, "b/taken.txt", taken.ID)

	// The generic helper must dispatch to the versioned implementation.
	if _, ok := any(client).(provider.VersionedMover); !ok {
		t.Fatal("Client does not implement provider.VersionedMover")
	}
	fake.assertNoReservedNames(t)
}
