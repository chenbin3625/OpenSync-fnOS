package pan123

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Item 6 (pan123): BatchMoveIfUnchanged must reject non-batchable moves
// (same-dir rename, cross-dir move+rename) with ErrUnsupported and zero move API calls.
func TestBatchMoveIfUnchangedRejectsNonBatchableMoves(t *testing.T) {
	ctx := context.Background()
	mock := newMockOpenAPIServer()
	defer mock.close()

	client, err := NewClient(Options{OpenAPIBaseURL: mock.url(), AccessToken: "fixture", TPSLimit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if _, err := client.Mkdir(ctx, "src"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Mkdir(ctx, "dst"); err != nil {
		t.Fatal(err)
	}
	srcDir, err := client.StatEntry(ctx, "src")
	if err != nil {
		t.Fatal(err)
	}
	dstDir, err := client.StatEntry(ctx, "dst")
	if err != nil {
		t.Fatal(err)
	}

	mock.mu.Lock()
	a := mock.upsertFileLocked(srcDir.FID, "a.txt", []byte("aaa"))
	b := mock.upsertFileLocked(srcDir.FID, "b.txt", []byte("bbb"))
	cFile := mock.upsertFileLocked(srcDir.FID, "c.txt", []byte("ccc"))
	mock.mu.Unlock()
	client.cache.invalidateSubtree(srcDir.FID, "src")

	entries, err := client.List(ctx, "src")
	if err != nil || len(entries) != 3 {
		t.Fatalf("List src: %+v err=%v", entries, err)
	}
	byName := make(map[string]provider.RemoteEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}

	mock.mu.Lock()
	mock.moveCalls = 0
	mock.mu.Unlock()

	onlyNonBatchable := client.BatchMoveIfUnchanged(ctx, []provider.BatchMoveRequest{
		{Src: "src/a.txt", Dst: "src/a_renamed.txt", Expected: byName["a.txt"]},
		{Src: "src/b.txt", Dst: "dst/b_renamed.txt", Expected: byName["b.txt"]},
	})
	for i, res := range onlyNonBatchable {
		if !errors.Is(res.Err, provider.ErrUnsupported) {
			t.Fatalf("non-batchable item %d err = %v, want ErrUnsupported", i, res.Err)
		}
	}
	mock.mu.Lock()
	moveCalls := mock.moveCalls
	mock.mu.Unlock()
	if moveCalls != 0 {
		t.Fatalf("expected 0 move calls for non-batchable batch, got %d", moveCalls)
	}

	mixed := client.BatchMoveIfUnchanged(ctx, []provider.BatchMoveRequest{
		{Src: "src/a.txt", Dst: "src/a_renamed.txt", Expected: byName["a.txt"]},
		{Src: "src/b.txt", Dst: "dst/b_renamed.txt", Expected: byName["b.txt"]},
		{Src: "src/c.txt", Dst: "dst/c.txt", Expected: byName["c.txt"]},
	})
	if !errors.Is(mixed[0].Err, provider.ErrUnsupported) || !errors.Is(mixed[1].Err, provider.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for non-batchable items, got [0]=%v [1]=%v", mixed[0].Err, mixed[1].Err)
	}
	if mixed[2].Err != nil || mixed[2].Entry.ParentID != strconv.FormatInt(dstDir.FID, 10) {
		t.Fatalf("expected batchable item to succeed, got %+v", mixed[2])
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.moveCalls != 1 {
		t.Fatalf("expected 1 move call for the single batchable item, got %d", mock.moveCalls)
	}
	if mock.nodes[a.FID].ParentFID != srcDir.FID || mock.nodes[a.FID].Name != "a.txt" {
		t.Fatalf("non-batchable a.txt was mutated: %+v", mock.nodes[a.FID])
	}
	if mock.nodes[b.FID].ParentFID != srcDir.FID || mock.nodes[b.FID].Name != "b.txt" {
		t.Fatalf("non-batchable b.txt was mutated: %+v", mock.nodes[b.FID])
	}
	if mock.nodes[cFile.FID].ParentFID != dstDir.FID || mock.nodes[cFile.FID].Name != "c.txt" {
		t.Fatalf("batchable c.txt was not moved: %+v", mock.nodes[cFile.FID])
	}
}

// Item 7: pan123 Client.MoveIfUnchanged implements provider.VersionedMover,
// verifies source version and destination absence freshly, and refuses overwrite.
func TestMoveIfUnchanged(t *testing.T) {
	ctx := context.Background()
	mock := newMockOpenAPIServer()
	defer mock.close()

	client, err := NewClient(Options{OpenAPIBaseURL: mock.url(), AccessToken: "fixture", TPSLimit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var _ provider.VersionedMover = client

	if _, err := client.Mkdir(ctx, "src"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Mkdir(ctx, "dst"); err != nil {
		t.Fatal(err)
	}
	srcDir, err := client.StatEntry(ctx, "src")
	if err != nil {
		t.Fatal(err)
	}
	dstDir, err := client.StatEntry(ctx, "dst")
	if err != nil {
		t.Fatal(err)
	}

	mock.mu.Lock()
	srcNode := mock.upsertFileLocked(srcDir.FID, "doc.txt", []byte("doc-v1"))
	existingDst := mock.upsertFileLocked(dstDir.FID, "taken.txt", []byte("existing-dst"))
	mock.mu.Unlock()
	client.cache.invalidateAll()

	observed, err := client.Stat(ctx, "src/doc.txt")
	if err != nil {
		t.Fatalf("Stat src/doc.txt: %v", err)
	}

	mock.mu.Lock()
	mock.moveCalls = 0
	mock.trashCalls = 0
	mock.mu.Unlock()

	// 1. Stale source version rejected with ErrRemoteChanged.
	stale := observed
	stale.Size++
	if err := client.MoveIfUnchanged(ctx, "src/doc.txt", "dst/free.txt", stale); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("stale MoveIfUnchanged = %v, want ErrRemoteChanged", err)
	}

	// 2. Existing destination rejected with ErrRemoteChanged (never overwritten).
	if err := client.MoveIfUnchanged(ctx, "src/doc.txt", "dst/taken.txt", observed); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("existing dst MoveIfUnchanged = %v, want ErrRemoteChanged", err)
	}
	mock.mu.Lock()
	if mock.moveCalls != 0 || mock.trashCalls != 0 {
		t.Fatalf("rejected MoveIfUnchanged made mutations: move=%d trash=%d", mock.moveCalls, mock.trashCalls)
	}
	if mock.nodes[existingDst.FID] == nil || mock.nodes[srcNode.FID].ParentFID != srcDir.FID {
		t.Fatal("rejected MoveIfUnchanged altered server state")
	}
	mock.mu.Unlock()

	// 3. Concurrent destination creation between pre-check and MoveWithOverwrite
	// maps os.ErrExist -> provider.ErrRemoteChanged.
	var raceInjected atomic.Bool
	baseRT := mock.srv.Client().Transport
	raceClient, err := NewClient(Options{
		OpenAPIBaseURL: mock.url(),
		AccessToken:    "fixture",
		TPSLimit:       1000,
		HTTPClient: &http.Client{
			Transport: testRoundTripper(func(r *http.Request) (*http.Response, error) {
				// First list of dstDir sees empty (StatEntry(dst) returns not found);
				// right before MoveWithOverwrite lists dstDir again, inject dst/race.txt!
				if r.URL.Path == "/api/v2/file/list" && r.URL.Query().Get("parentFileId") == strconv.FormatInt(dstDir.FID, 10) {
					resp, err := baseRT.RoundTrip(r)
					if err == nil && raceInjected.CompareAndSwap(false, true) {
						mock.mu.Lock()
						mock.upsertFileLocked(dstDir.FID, "race.txt", []byte("concurrent-dst"))
						mock.mu.Unlock()
					}
					return resp, err
				}
				return baseRT.RoundTrip(r)
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer raceClient.Close()

	if err := raceClient.MoveIfUnchanged(ctx, "src/doc.txt", "dst/race.txt", observed); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("concurrent dst MoveIfUnchanged = %v, want ErrRemoteChanged", err)
	}

	// 4. Matching source + absent destination succeeds.
	if err := client.MoveIfUnchanged(ctx, "src/doc.txt", "dst/final.txt", observed); err != nil {
		t.Fatalf("valid MoveIfUnchanged failed: %v", err)
	}
	moved, err := client.Stat(provider.WithFreshMetadata(ctx), "dst/final.txt")
	if err != nil || moved.RemoteID != strconv.FormatInt(srcNode.FID, 10) || moved.ParentID != strconv.FormatInt(dstDir.FID, 10) {
		t.Fatalf("Stat after MoveIfUnchanged = %+v err=%v", moved, err)
	}

	// 5. Empty expected (no version info) still checks destination absence and moves cleanly.
	if err := client.MoveIfUnchanged(ctx, "dst/final.txt", "src/returned.txt", provider.RemoteEntry{}); err != nil {
		t.Fatalf("MoveIfUnchanged with empty expected failed: %v", err)
	}
	returned, err := client.Stat(provider.WithFreshMetadata(ctx), "src/returned.txt")
	if err != nil || returned.RemoteID != strconv.FormatInt(srcNode.FID, 10) {
		t.Fatalf("Stat after empty-expected MoveIfUnchanged = %+v err=%v", returned, err)
	}
}
