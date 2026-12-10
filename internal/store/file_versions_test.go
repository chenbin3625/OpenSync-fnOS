package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
)

func newVersionTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	cipher, err := config.LoadOrCreateCipher(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := Open(ctx, filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	seedRemoteAndTask(t, st, cipher, "remote-versions", "task-versions")
	return st, dir
}

func TestFileVersionCRUDAndPagination(t *testing.T) {
	ctx := context.Background()
	st, _ := newVersionTestStore(t)
	now := time.Now().Unix()

	for i := 0; i < 5; i++ {
		v := FileVersion{
			ID:           fmt.Sprintf("ver-%d", i),
			TaskID:       "task-versions",
			RelPath:      "docs/report.txt",
			Side:         FileVersionSideLocal,
			CapturedAt:   now + int64(i),
			Size:         int64(100 + i),
			Hash:         fmt.Sprintf("hash-%d", i),
			StorageKey:   fmt.Sprintf("task-versions/ver-%d.bin", i),
			SourceAction: "upload",
		}
		if err := st.InsertFileVersion(ctx, v); err != nil {
			t.Fatalf("InsertFileVersion(%d): %v", i, err)
		}
	}
	if err := st.InsertFileVersion(ctx, FileVersion{
		ID:         "ver-remote",
		TaskID:     "task-versions",
		RelPath:    "docs/other.txt",
		Side:       FileVersionSideRemote,
		CapturedAt: now,
		StorageKey: "task-versions/ver-remote.bin",
	}); err != nil {
		t.Fatalf("InsertFileVersion(remote): %v", err)
	}

	got, err := st.GetFileVersion(ctx, "ver-2")
	if err != nil {
		t.Fatalf("GetFileVersion: %v", err)
	}
	if got.Side != FileVersionSideLocal || got.HashAlgo != "sha256" || got.Status != "ready" {
		t.Fatalf("unexpected version defaults: %+v", got)
	}
	if _, err := st.GetFileVersion(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetFileVersion(missing) = %v, want ErrNotFound", err)
	}

	page, err := st.ListFileVersions(ctx, FileVersionFilter{
		RemoteID: "remote-versions",
		Side:     FileVersionSideLocal,
		Limit:    2,
	})
	if err != nil {
		t.Fatalf("ListFileVersions first page: %v", err)
	}
	if page.Total != 5 || len(page.Items) != 2 || !page.HasMore {
		t.Fatalf("unexpected first page: total=%d len=%d has_more=%v", page.Total, len(page.Items), page.HasMore)
	}
	if page.Items[0].ID != "ver-4" {
		t.Fatalf("expected newest version first, got %q", page.Items[0].ID)
	}

	page2, err := st.ListFileVersions(ctx, FileVersionFilter{
		TaskID: "task-versions",
		Side:   FileVersionSideLocal,
		Limit:  2,
		Offset: 4,
	})
	if err != nil {
		t.Fatalf("ListFileVersions last page: %v", err)
	}
	if len(page2.Items) != 1 || page2.Items[0].ID != "ver-0" || page2.HasMore {
		t.Fatalf("unexpected last page: %+v", page2)
	}

	search, err := st.ListFileVersions(ctx, FileVersionFilter{Query: "other"})
	if err != nil {
		t.Fatalf("ListFileVersions search: %v", err)
	}
	if search.Total != 1 || search.Items[0].ID != "ver-remote" {
		t.Fatalf("unexpected search result: %+v", search)
	}

	key, err := st.DeleteFileVersion(ctx, "ver-1")
	if err != nil || key != "task-versions/ver-1.bin" {
		t.Fatalf("DeleteFileVersion = %q, %v", key, err)
	}
	if _, err := st.DeleteFileVersion(ctx, "ver-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteFileVersion twice = %v, want ErrNotFound", err)
	}
}

func TestFileVersionRetentionPrune(t *testing.T) {
	ctx := context.Background()
	st, _ := newVersionTestStore(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	insert := func(id, side, rel string, ageDays int, seq int) {
		t.Helper()
		err := st.InsertFileVersion(ctx, FileVersion{
			ID:         id,
			TaskID:     "task-versions",
			RelPath:    rel,
			Side:       side,
			CapturedAt: now.Add(-time.Duration(ageDays)*24*time.Hour).Unix() + int64(seq),
			Size:       10,
			StorageKey: "task-versions/" + id + ".bin",
		})
		if err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}

	insert("expired", FileVersionSideLocal, "a.txt", 40, 0)
	for i := 0; i < 4; i++ {
		insert(fmt.Sprintf("keep-%d", i), FileVersionSideLocal, "b.txt", 0, i)
	}
	insert("remote-keep", FileVersionSideRemote, "b.txt", 0, 0)

	keys, err := st.PruneFileVersions(ctx, 30, 2, now)
	if err != nil {
		t.Fatalf("PruneFileVersions: %v", err)
	}
	if len(keys) != 3 {
		t.Fatalf("expected 3 pruned keys, got %v", keys)
	}
	wantPruned := map[string]bool{
		"task-versions/expired.bin": true,
		"task-versions/keep-0.bin":  true,
		"task-versions/keep-1.bin":  true,
	}
	for _, key := range keys {
		if !wantPruned[key] {
			t.Fatalf("unexpected pruned key %q", key)
		}
	}
	if _, err := st.GetFileVersion(ctx, "expired"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired row still exists: %v", err)
	}
	for _, id := range []string{"keep-2", "keep-3", "remote-keep"} {
		if _, err := st.GetFileVersion(ctx, id); err != nil {
			t.Fatalf("expected %s to remain: %v", id, err)
		}
	}
}
