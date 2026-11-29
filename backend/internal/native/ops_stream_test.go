package native

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestDeleteFilesBatchLocalRootAndProtection(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", root)
	t.Setenv("TRIM_PKGTMP", "")

	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"a.txt", "b.txt", "keep.txt", "sub/c.txt"} {
		if err := os.WriteFile(filepath.Join(root, rel), []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	roots := AuthorizedRoots()
	if len(roots) != 1 {
		t.Fatalf("expected 1 authorized root, got %d", len(roots))
	}
	rootVirtual := "/" + Local + "/" + roots[0].ID

	cfg := Config{}
	errs, err := cfg.DeleteFilesBatch(context.Background(), rootVirtual, []string{
		"a.txt",
		"b.txt",
		"sub/c.txt",
		"missing.txt",
		"a.txt",          // duplicate should be deduplicated
		"../outside.txt", // traversal should be ignored
	}, SessionOptions{})
	if err != nil {
		t.Fatalf("DeleteFilesBatch error = %v", err)
	}
	if len(errs) != 0 {
		t.Fatalf("unexpected per-file errors: %+v", errs)
	}

	for _, deleted := range []string{"a.txt", "b.txt", "sub/c.txt"} {
		if _, statErr := os.Stat(filepath.Join(root, deleted)); !os.IsNotExist(statErr) {
			t.Fatalf("expected %s to be deleted, statErr=%v", deleted, statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(root, "keep.txt")); statErr != nil {
		t.Fatalf("expected keep.txt to remain untouched, statErr=%v", statErr)
	}
}

func TestListTreeLocalStreamingAndEntries(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", root)
	t.Setenv("TRIM_PKGTMP", "")

	if err := os.MkdirAll(filepath.Join(root, "dir1", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "root.txt"), []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dir1", "nested", "deep.txt"), []byte("123456"), 0o644); err != nil {
		t.Fatal(err)
	}

	roots := AuthorizedRoots()
	if len(roots) != 1 {
		t.Fatalf("expected 1 authorized root, got %d", len(roots))
	}
	rootVirtual := "/" + Local + "/" + roots[0].ID

	cfg := Config{}
	entries, exists, err := cfg.ListTree(context.Background(), rootVirtual, TreeOptions{})
	if err != nil || !exists {
		t.Fatalf("ListTree() exists=%v err=%v", exists, err)
	}
	found := map[string]TreeEntry{}
	for _, e := range entries {
		found[e.RelPath] = e
	}
	if e, ok := found["root.txt"]; !ok || e.IsDir || e.Size != 4 {
		t.Fatalf("unexpected root.txt entry: %+v (ok=%v)", e, ok)
	}
	if e, ok := found["dir1/nested/deep.txt"]; !ok || e.IsDir || e.Size != 6 {
		t.Fatalf("unexpected deep.txt entry: %+v (ok=%v)", e, ok)
	}
	if e, ok := found["dir1"]; !ok || !e.IsDir {
		t.Fatalf("unexpected dir1 entry: %+v (ok=%v)", e, ok)
	}
}

func TestListTreeLocalSkipDirSkipsDescentAndPreservesDirEntry(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", root)
	t.Setenv("TRIM_PKGTMP", "")

	for _, dir := range []string{"keep", "private", filepath.Join("nested", "private_sub")} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		"root.txt",
		filepath.Join("keep", "ok.txt"),
		filepath.Join("private", "secret.txt"),
		filepath.Join("nested", "keep.txt"),
		filepath.Join("nested", "private_sub", "secret2.txt"),
	} {
		if err := os.WriteFile(filepath.Join(root, rel), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	privateDir := filepath.Join(root, "private")
	nestedPrivateDir := filepath.Join(root, "nested", "private_sub")
	if os.Geteuid() != 0 {
		if err := os.Chmod(privateDir, 0o000); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(nestedPrivateDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(privateDir, 0o755)
			_ = os.Chmod(nestedPrivateDir, 0o755)
		})
	}

	roots := AuthorizedRoots()
	if len(roots) != 1 {
		t.Fatalf("expected 1 authorized root, got %d", len(roots))
	}
	rootVirtual := "/" + Local + "/" + roots[0].ID

	cfg := Config{}
	if os.Geteuid() != 0 {
		if _, _, err := cfg.ListTree(context.Background(), rootVirtual, TreeOptions{}); err == nil {
			t.Fatal("expected permission error without SkipDir on unreadable subdirectory")
		}
	}

	entries, exists, err := cfg.ListTree(context.Background(), rootVirtual, TreeOptions{
		SkipDir: func(relPath string) bool {
			return relPath == "private" || relPath == "nested/private_sub"
		},
	})
	if err != nil || !exists {
		t.Fatalf("ListTree with SkipDir failed: exists=%v err=%v", exists, err)
	}

	found := make(map[string]TreeEntry, len(entries))
	for _, e := range entries {
		found[e.RelPath] = e
	}
	for _, wantFile := range []string{"root.txt", "keep/ok.txt", "nested/keep.txt"} {
		if e, ok := found[wantFile]; !ok || e.IsDir {
			t.Fatalf("expected file %q in entries, got %+v (ok=%v)", wantFile, e, ok)
		}
	}
	for _, wantDir := range []string{"keep", "nested", "private", "nested/private_sub"} {
		if e, ok := found[wantDir]; !ok || !e.IsDir {
			t.Fatalf("expected dir marker %q in entries, got %+v (ok=%v)", wantDir, e, ok)
		}
	}
	for _, forbidden := range []string{"private/secret.txt", "nested/private_sub/secret2.txt"} {
		if _, ok := found[forbidden]; ok {
			t.Fatalf("did not expect ListTree to descend into skipped dir and emit %q", forbidden)
		}
	}
}
