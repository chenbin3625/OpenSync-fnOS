package engine

import (
	"context"
	"fmt"
	"io"
	"path"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// countingTreeBackend is an in-memory provider used to measure remote List cost.
// Directory mtimes are explicit so tests can model a backend whose directory
// change token is subtree-coherent (the capability contract).
type countingTreeBackend struct {
	mu        sync.Mutex
	nodes     map[string]*countTreeNode
	children  map[string][]string
	caps      provider.Capabilities
	listCalls atomic.Int32
	dirLists  sync.Map // dir -> *atomic.Int32

	listDelay      time.Duration
	inFlight       atomic.Int32
	maxInFlight    atomic.Int32
	rateLimitAbove int
	rateLimited    atomic.Bool
	pacer          *provider.AdaptivePacer
}

type countTreeNode struct {
	rel   string
	isDir bool
	size  int64
	mtime time.Time
	etag  string
}

func newCountingTreeBackend(caps provider.Capabilities) *countingTreeBackend {
	return &countingTreeBackend{
		nodes:    make(map[string]*countTreeNode),
		children: make(map[string][]string),
		caps:     caps,
	}
}

func (b *countingTreeBackend) Capabilities() provider.Capabilities { return b.caps }

func (b *countingTreeBackend) Pacer() *provider.AdaptivePacer { return b.pacer }

func (b *countingTreeBackend) addDir(rel string, mtime time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.addDirLocked(rel, mtime)
}

func (b *countingTreeBackend) addDirLocked(rel string, mtime time.Time) {
	if _, ok := b.nodes[rel]; ok {
		return
	}
	parent := ParentPath(rel)
	b.nodes[rel] = &countTreeNode{rel: rel, isDir: true, mtime: mtime, etag: `"d-` + rel + `"`}
	b.children[parent] = append(b.children[parent], rel)
}

func (b *countingTreeBackend) addFile(rel string, size int64, mtime time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, anc := range AncestorDirs(rel) {
		b.addDirLocked(anc, mtime)
	}
	parent := ParentPath(rel)
	b.nodes[rel] = &countTreeNode{rel: rel, size: size, mtime: mtime, etag: `"f-` + rel + `"`}
	b.children[parent] = append(b.children[parent], rel)
}

// touchDir changes a directory's token, modelling a subtree mutation.
func (b *countingTreeBackend) touchDir(rel string, mtime time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n, ok := b.nodes[rel]; ok {
		n.mtime = mtime
		n.etag = fmt.Sprintf(`"%s-%d"`, rel, mtime.UnixNano())
	}
}

func (b *countingTreeBackend) ListCalls() int { return int(b.listCalls.Load()) }

func (b *countingTreeBackend) ResetListCalls() { b.listCalls.Store(0) }

func (b *countingTreeBackend) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	b.listCalls.Add(1)
	dir := NormalizeRelPath(remotePath)
	if v, ok := b.dirLists.LoadOrStore(dir, &atomic.Int32{}); ok {
		v.(*atomic.Int32).Add(1)
	} else {
		v.(*atomic.Int32).Add(1)
	}

	if b.listDelay > 0 {
		inFlight := b.inFlight.Add(1)
		for {
			max := b.maxInFlight.Load()
			if inFlight <= max || b.maxInFlight.CompareAndSwap(max, inFlight) {
				break
			}
		}
		defer b.inFlight.Add(-1)
		if b.rateLimitAbove > 0 && int(inFlight) > b.rateLimitAbove {
			b.rateLimited.Store(true)
			return nil, provider.ErrRateLimited
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(b.listDelay):
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	relPaths := append([]string(nil), b.children[dir]...)
	out := make([]provider.RemoteEntry, 0, len(relPaths))
	for _, rel := range relPaths {
		n := b.nodes[rel]
		if n == nil {
			continue
		}
		out = append(out, provider.RemoteEntry{
			RemoteID: "id-" + rel,
			Name:     path.Base(rel),
			RelPath:  rel,
			IsDir:    n.isDir,
			Size:     n.size,
			ModTime:  n.mtime,
			ETag:     n.etag,
		})
	}
	return out, nil
}

func (b *countingTreeBackend) Stat(context.Context, string) (provider.RemoteEntry, error) {
	return provider.RemoteEntry{}, provider.ErrUnsupported
}

func (b *countingTreeBackend) Put(context.Context, string, io.Reader, int64, time.Time) (provider.RemoteEntry, error) {
	return provider.RemoteEntry{}, provider.ErrUnsupported
}

func (b *countingTreeBackend) Open(context.Context, string, int64) (io.ReadCloser, error) {
	return nil, provider.ErrUnsupported
}

func (b *countingTreeBackend) Mkdir(context.Context, string) (provider.RemoteEntry, error) {
	return provider.RemoteEntry{}, provider.ErrUnsupported
}

func (b *countingTreeBackend) Delete(context.Context, string) error { return provider.ErrUnsupported }
func (b *countingTreeBackend) Move(context.Context, string, string) error {
	return provider.ErrUnsupported
}

func (b *countingTreeBackend) DeltaList(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

func (b *countingTreeBackend) TestConnection(context.Context) error { return nil }
func (b *countingTreeBackend) Close() error                         { return nil }

func seedListingCostTree(tb testing.TB, backend *countingTreeBackend, dirs, filesPerDir int) time.Time {
	tb.Helper()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for i := 0; i < dirs; i++ {
		dir := fmt.Sprintf("d%04d", i)
		backend.addDir(dir, base)
		for j := 0; j < filesPerDir; j++ {
			backend.addFile(fmt.Sprintf("%s/f%02d.txt", dir, j), int64(j+1), base)
		}
	}
	return base
}

// webDAVCapsWithReliableDirToken models a WebDAV server/gateway that updates
// collection metadata for any subtree mutation. The scanner only honours the
// directory cache when a provider declares that guarantee.
func webDAVCapsWithReliableDirToken() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverWebDAV)
	caps.DirChangeToken = provider.DirChangeTokenModTime
	return caps
}

// Acceptance 1: with a subtree-coherent directory token, the second scan of an
// unchanged WebDAV-shaped tree (10k files / 2000 dirs) performs >80% fewer List
// calls because unchanged subtrees are served from the cached tree.
func TestScanRemoteFullBFSCachesUnchangedDirectories(t *testing.T) {
	ctx := context.Background()
	backend := newCountingTreeBackend(webDAVCapsWithReliableDirToken())
	seedListingCostTree(t, backend, 2000, 5)

	snap1, _, err := ScanRemote(ctx, backend, nil, nil, "", false)
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}
	const wantEntries = 2000 + 2000*5
	if len(snap1) != wantEntries {
		t.Fatalf("first scan entries = %d, want %d", len(snap1), wantEntries)
	}
	firstCalls := backend.ListCalls()
	if firstCalls != 2001 {
		t.Fatalf("first scan List calls = %d, want 2001", firstCalls)
	}

	backend.ResetListCalls()
	snap2, _, err := ScanRemote(ctx, backend, nil, snap1, "", false)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	secondCalls := backend.ListCalls()
	reduction := 1 - float64(secondCalls)/float64(firstCalls)
	if reduction < 0.80 {
		t.Fatalf("second scan List calls = %d (%.2f%% reduction), want >80%% reduction", secondCalls, reduction*100)
	}
	if secondCalls != 1 {
		t.Fatalf("second scan List calls = %d, want 1 (root only)", secondCalls)
	}
	if len(snap2) != len(snap1) {
		t.Fatalf("second scan entries = %d, want %d", len(snap2), len(snap1))
	}
	for _, rel := range []string{"d0000", "d1999", "d1000/f03.txt"} {
		if snap2[rel] != snap1[rel] {
			t.Fatalf("cached entry %q changed: got %+v, want %+v", rel, snap2[rel], snap1[rel])
		}
	}
}

// A provider that does not declare a reliable directory token must keep the
// original behaviour: every directory is listed on every scan.
func TestScanRemoteFullBFSWithoutDirTokenAlwaysLists(t *testing.T) {
	ctx := context.Background()
	caps := provider.DefaultCapabilities(provider.DriverWebDAV)
	caps.DirChangeToken = provider.DirChangeTokenNone
	backend := newCountingTreeBackend(caps)
	seedListingCostTree(t, backend, 200, 2)

	snap1, _, err := ScanRemote(ctx, backend, nil, nil, "", false)
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}
	backend.ResetListCalls()
	if _, _, err := ScanRemote(ctx, backend, nil, snap1, "", false); err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if got := backend.ListCalls(); got != 201 {
		t.Fatalf("second scan List calls = %d, want 201 (no directory cache)", got)
	}
}

// A changed directory token invalidates only that directory's cache; the rest
// of the tree stays cached.
func TestScanRemoteFullBFSCacheInvalidatesChangedDirectory(t *testing.T) {
	ctx := context.Background()
	backend := newCountingTreeBackend(webDAVCapsWithReliableDirToken())
	seedListingCostTree(t, backend, 100, 2)

	snap1, _, err := ScanRemote(ctx, backend, nil, nil, "", false)
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}

	changedAt := time.Now().UTC()
	backend.addFile("d0007/new.txt", 9, changedAt)
	backend.touchDir("d0007", changedAt)

	backend.ResetListCalls()
	snap2, _, err := ScanRemote(ctx, backend, nil, snap1, "", false)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if got := backend.ListCalls(); got != 2 {
		t.Fatalf("second scan List calls = %d, want 2 (root + changed dir)", got)
	}
	if _, ok := snap2["d0007/new.txt"]; !ok {
		t.Fatalf("changed directory was not rescanned; new file missing")
	}
}

func seedConcurrencyTree(backend *countingTreeBackend, dirs int) {
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for i := 0; i < dirs; i++ {
		dir := fmt.Sprintf("c%03d", i)
		backend.addDir(dir, base)
		backend.addFile(dir+"/file.txt", 1, base)
	}
}

// Acceptance 2: bounded concurrent listing makes a full BFS faster than a
// serial scan while staying within the concurrency budget, so the fake backend
// never observes a request burst that would trip HTTP 429.
func TestScanRemoteFullBFSConcurrentListing(t *testing.T) {
	ctx := context.Background()
	const dirs = 40
	const delay = 10 * time.Millisecond

	serialCaps := provider.Capabilities{DefaultConcurrency: 1}
	serial := newCountingTreeBackend(serialCaps)
	serial.listDelay = delay
	seedConcurrencyTree(serial, dirs)
	start := time.Now()
	if _, _, err := ScanRemote(ctx, serial, nil, nil, "", false); err != nil {
		t.Fatalf("serial scan: %v", err)
	}
	serialElapsed := time.Since(start)

	parallelCaps := provider.Capabilities{DefaultConcurrency: 4}
	parallel := newCountingTreeBackend(parallelCaps)
	parallel.listDelay = delay
	parallel.rateLimitAbove = 4
	seedConcurrencyTree(parallel, dirs)
	start = time.Now()
	if _, _, err := ScanRemote(ctx, parallel, nil, nil, "", false); err != nil {
		t.Fatalf("concurrent scan: %v", err)
	}
	parallelElapsed := time.Since(start)

	if parallel.rateLimited.Load() {
		t.Fatalf("concurrent scan exceeded the bounded listing concurrency and tripped a 429")
	}
	if got := parallel.maxInFlight.Load(); got < 2 || got > 4 {
		t.Fatalf("max in-flight List calls = %d, want 2..4", got)
	}
	if parallelElapsed*2 >= serialElapsed {
		t.Fatalf("concurrent scan took %v, serial took %v; want at least 2x speedup", parallelElapsed, serialElapsed)
	}
}

// The shared AdaptivePacer caps listing concurrency: after a 429, workers drop
// to one until the remote recovers.
func TestScanRemoteFullBFSHonorsPacerBackoff(t *testing.T) {
	ctx := context.Background()
	backend := newCountingTreeBackend(provider.Capabilities{DefaultConcurrency: 4})
	backend.pacer = provider.NewAdaptivePacer(1000, 0)
	backend.pacer.OnRateLimit(0)
	backend.listDelay = time.Millisecond
	backend.rateLimitAbove = 1
	seedConcurrencyTree(backend, 20)

	if _, _, err := ScanRemote(ctx, backend, nil, nil, "", false); err != nil {
		t.Fatalf("scan with backed-off pacer: %v", err)
	}
	if backend.rateLimited.Load() {
		t.Fatalf("listing concurrency was not reduced to one after a 429")
	}
	if got := backend.maxInFlight.Load(); got != 1 {
		t.Fatalf("max in-flight List calls = %d, want 1 after pacer backoff", got)
	}
}

// A forced full verification scan bypasses the directory cache so it can detect
// mutations that directory tokens do not reflect.
func TestScanRemoteFullBFSVerificationBypassesDirCache(t *testing.T) {
	ctx := context.Background()
	backend := newCountingTreeBackend(webDAVCapsWithReliableDirToken())
	seedListingCostTree(t, backend, 100, 2)

	snap1, _, _, err := scanRemoteWithNFC(ctx, backend, nil, nil, "", false, nil, FileSizeFilter{}, false, true)
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}
	backend.ResetListCalls()
	snap2, _, _, err := scanRemoteWithNFC(ctx, backend, nil, snap1, "", false, nil, FileSizeFilter{}, false, false)
	if err != nil {
		t.Fatalf("verification scan: %v", err)
	}
	if got := backend.ListCalls(); got != 101 {
		t.Fatalf("verification scan List calls = %d, want 101 (cache bypassed)", got)
	}
	if len(snap2) != len(snap1) {
		t.Fatalf("verification scan entries = %d, want %d", len(snap2), len(snap1))
	}
}
