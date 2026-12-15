package engine

import (
	"context"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func moveRemoteNode(t *testing.T, b *mockBackend, from, to string) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	src := NormalizeRelPath(from)
	dst := NormalizeRelPath(to)
	n, ok := b.nodes[src]
	if !ok {
		t.Fatalf("remote node %q not seeded", src)
	}
	delete(b.nodes, src)
	n.relPath = dst
	b.nodes[dst] = n
}

func remoteNodeID(t *testing.T, b *mockBackend, relPath string) string {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	n, ok := b.nodes[NormalizeRelPath(relPath)]
	if !ok {
		t.Fatalf("remote node %q not seeded", relPath)
	}
	return n.remoteID
}

func TestScanRemoteDeletesSwapAfterPublishedOverwrite(t *testing.T) {
	ctx := context.Background()
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile("dir/IMG_0001.jpg", []byte("old-version"), time.Now().UTC())
	oldID := remoteNodeID(t, backend, "dir/IMG_0001.jpg")
	swap := "dir/" + swapTempPrefix + "quark.deadbeef"
	moveRemoteNode(t, backend, "dir/IMG_0001.jpg", swap)
	backend.seedFile("dir/IMG_0001.jpg", []byte("new-version"), time.Now().UTC())

	baseline := map[string]BaselineEntry{
		"dir/IMG_0001.jpg": {
			RelPath:   "dir/IMG_0001.jpg",
			EntryType: EntryFile,
			RemoteID:  oldID,
		},
	}
	snap, _, _, err := scanRemote(ctx, backend, nil, nil, "", false, baseline, FileSizeFilter{})
	if err != nil {
		t.Fatalf("scanRemote with published swap: %v", err)
	}
	if _, ok := snap[swap]; ok {
		t.Fatalf("swap entry leaked into snapshot: %+v", snap)
	}
	if got := snap["dir/IMG_0001.jpg"]; got.RemoteID == oldID || got.Size != int64(len("new-version")) {
		t.Fatalf("replacement metadata not kept: %+v", got)
	}
	if _, ok := backend.readFile(swap); ok {
		t.Fatal("swap file was not deleted from the remote")
	}
}

func TestScanRemoteRestoresSwapWhenPublicationMissing(t *testing.T) {
	ctx := context.Background()
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile("dir/IMG_0002.jpg", []byte("original"), time.Now().UTC())
	oldID := remoteNodeID(t, backend, "dir/IMG_0002.jpg")
	swap := "dir/" + swapTempPrefix + "quark.cafebabe"
	moveRemoteNode(t, backend, "dir/IMG_0002.jpg", swap)

	baseline := map[string]BaselineEntry{
		"dir/IMG_0002.jpg": {
			RelPath:   "dir/IMG_0002.jpg",
			EntryType: EntryFile,
			RemoteID:  oldID,
		},
	}
	snap, _, _, err := scanRemote(ctx, backend, nil, nil, "", false, baseline, FileSizeFilter{})
	if err != nil {
		t.Fatalf("scanRemote with interrupted publication: %v", err)
	}
	got, ok := snap["dir/IMG_0002.jpg"]
	if !ok || got.RemoteID != oldID {
		t.Fatalf("swap was not restored to the target path: %+v", snap)
	}
	if data, ok := backend.readFile("dir/IMG_0002.jpg"); !ok || string(data) != "original" {
		t.Fatalf("restored content mismatch: %q, %v", data, ok)
	}
	if _, ok := backend.readFile(swap); ok {
		t.Fatal("swap file still exists after restore")
	}
}

func TestScanRemoteDeletesUnmatchedSwapWithCompleteBaseline(t *testing.T) {
	ctx := context.Background()
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile("dir/IMG_0003.jpg", []byte("current"), time.Now().UTC())
	targetID := remoteNodeID(t, backend, "dir/IMG_0003.jpg")
	swap := "dir/" + swapTempPrefix + "quark.abandoned"
	backend.seedFile(swap, []byte("stale-backup"), time.Now().UTC())

	baseline := map[string]BaselineEntry{
		"dir/IMG_0003.jpg": {
			RelPath:   "dir/IMG_0003.jpg",
			EntryType: EntryFile,
			RemoteID:  targetID,
		},
	}
	snap, _, _, err := scanRemote(ctx, backend, nil, nil, "", false, baseline, FileSizeFilter{})
	if err != nil {
		t.Fatalf("scanRemote with unmatched swap: %v", err)
	}
	if _, ok := snap[swap]; ok {
		t.Fatalf("swap entry leaked into snapshot: %+v", snap)
	}
	if _, ok := backend.readFile(swap); ok {
		t.Fatal("unmatched swap was not deleted")
	}
}

func TestScanRemoteQuarantinesUnmatchedSwapWithIncompleteBaseline(t *testing.T) {
	ctx := context.Background()
	backend := newMockBackend(provider.Capabilities{})
	swap := "dir/" + swapTempPrefix + "quark.ambiguous"
	backend.seedFile(swap, []byte("unknown-backup"), time.Now().UTC())

	baseline := map[string]BaselineEntry{
		"dir/IMG_0004.jpg": {
			RelPath:   "dir/IMG_0004.jpg",
			EntryType: EntryFile,
			RemoteID:  "missing-fid",
		},
	}
	_, _, _, issues, err := scanRemoteWithNFCAndIssues(ctx, backend, nil, nil, "", false, baseline, FileSizeFilter{}, false, false, true)
	if err != nil {
		t.Fatalf("ambiguous swap must be quarantined, got error: %v", err)
	}
	if len(issues) != 1 || issues[0].Kind != PathIssueUnresolvedSwap || issues[0].RelPath != "dir" {
		t.Fatalf("expected an unresolved-swap issue for dir, got %+v", issues)
	}
	if len(issues[0].AffectedPaths) != 1 || issues[0].AffectedPaths[0] != swap {
		t.Fatalf("expected swap path in issue, got %+v", issues[0].AffectedPaths)
	}
	if _, ok := backend.readFile(swap); !ok {
		t.Fatal("ambiguous swap must not be deleted")
	}
}

func TestScanRemotePartialDirsKeepsRestoredSwapTarget(t *testing.T) {
	ctx := context.Background()
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile("dir/IMG_0005.jpg", []byte("original"), time.Now().UTC())
	oldID := remoteNodeID(t, backend, "dir/IMG_0005.jpg")
	swap := "dir/" + swapTempPrefix + "quark.partial"
	moveRemoteNode(t, backend, "dir/IMG_0005.jpg", swap)

	existing := map[string]RemoteEntry{
		"dir": {RelPath: "dir", EntryType: EntryDir},
		"dir/IMG_0005.jpg": {
			RelPath:   "dir/IMG_0005.jpg",
			EntryType: EntryFile,
			RemoteID:  oldID,
			Size:      int64(len("original")),
		},
	}
	baseline := map[string]BaselineEntry{
		"dir/IMG_0005.jpg": {
			RelPath:   "dir/IMG_0005.jpg",
			EntryType: EntryFile,
			RemoteID:  oldID,
		},
	}
	snap, err := scanRemotePartialDirs(ctx, backend, provider.Capabilities{}, nil, existing, []string{"dir"}, baseline, FileSizeFilter{})
	if err != nil {
		t.Fatalf("scanRemotePartialDirs with interrupted publication: %v", err)
	}
	got, ok := snap["dir/IMG_0005.jpg"]
	if !ok || got.RemoteID != oldID {
		t.Fatalf("restored target was pruned from the partial snapshot: %+v", snap)
	}
	if _, ok := backend.readFile(swap); ok {
		t.Fatal("swap file still exists after partial scan restore")
	}
}

func TestPartialScanDownloadOnlyNeverRecoversSwaps(t *testing.T) {
	ctx := context.Background()
	backend := newMockBackend(provider.Capabilities{})
	backend.seedFile("dir/IMG_0005.jpg", []byte("original"), time.Now().UTC())
	oldID := remoteNodeID(t, backend, "dir/IMG_0005.jpg")
	swap := "dir/" + swapTempPrefix + "quark.partial"
	backend.seedFile(swap, []byte("other"), time.Now().UTC())

	existing := map[string]RemoteEntry{
		"dir":              {RelPath: "dir", EntryType: EntryDir},
		"dir/IMG_0005.jpg": {RelPath: "dir/IMG_0005.jpg", EntryType: EntryFile, RemoteID: oldID, Size: int64(len("original"))},
	}
	baseline := map[string]BaselineEntry{
		"dir/IMG_0005.jpg": {RelPath: "dir/IMG_0005.jpg", EntryType: EntryFile, RemoteID: oldID},
	}
	_, _, err := scanRemotePartialDirsWithIssues(ctx, backend, provider.Capabilities{}, nil, existing, []string{"dir"}, baseline, FileSizeFilter{}, false, false)
	if err == nil {
		t.Fatal("expected error when recoverSwaps=false encounters remote swap")
	}
	if got, ok := backend.readFile(swap); !ok || string(got) != "other" {
		t.Fatalf("download_only partial scan mutated remote swap: ok=%v got=%q", ok, string(got))
	}
}
