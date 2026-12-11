package engine

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// routingOpener opens a different mock backend per remote ID so one scheduler can
// drive several clouds.
type routingOpener map[string]*mockBackend

func (o routingOpener) OpenBackend(ctx context.Context, remoteID, remotePath string) (provider.Backend, bool, error) {
	b, ok := o[remoteID]
	if !ok {
		return nil, false, fmt.Errorf("unknown remote %q", remoteID)
	}
	return b.OpenBackend(ctx, remoteID, remotePath)
}

func oneToManyTask(id, remoteID, localRoot string, algo provider.HashAlgo) TaskSpec {
	return TaskSpec{
		ID:                  id,
		RemoteID:            remoteID,
		LocalPath:           localRoot,
		RemotePath:          "/backup",
		Mode:                ModeUploadOnly,
		ConflictPolicy:      ConflictLocalWins,
		DeletePolicy:        DeletePropagate,
		Concurrency:         2,
		MassDeleteThreshold: 0.5,
		Enabled:             true,
		PreferredHash:       algo,
	}
}

// One local folder backed up to two clouds: a new local file reaches both remotes
// and its content is hashed once, even though the clouds prefer different hashes.
func TestOneLocalFolderToManyRemotesSharesHashing(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	md5Cloud := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	qxCloud := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashQuickXor, DefaultConcurrency: 2})
	store.addTask(oneToManyTask("task-md5", "rem-md5", localRoot, provider.HashMD5))
	store.addTask(oneToManyTask("task-qx", "rem-qx", localRoot, provider.HashQuickXor))

	sched := NewScheduler(store, routingOpener{"rem-md5": md5Cloud, "rem-qx": qxCloud}, &mockEventSink{})
	defer sched.Stop()
	if err := sched.ReloadTasks(context.Background()); err != nil {
		t.Fatalf("ReloadTasks: %v", err)
	}

	assertBothUploaded := func(rel, content string) {
		t.Helper()
		for name, cloud := range map[string]*mockBackend{"md5": md5Cloud, "quickxor": qxCloud} {
			got, ok := cloud.readFile(rel)
			if !ok || string(got) != content {
				t.Fatalf("%s cloud %s = %q (ok=%v), want %q", name, rel, got, ok, content)
			}
		}
	}
	syncBoth := func() {
		t.Helper()
		for _, id := range []string{"task-md5", "task-qx"} {
			runAndWait(t, sched, id)
			if run := store.lastRun(); run.Status != RunStatusSuccess {
				t.Fatalf("%s run = %+v, want success", id, run)
			}
		}
	}

	writeLocalFile(t, localRoot, "docs/a.txt", "first-file")
	syncBoth()
	assertBothUploaded("docs/a.txt", "first-file")
	if got := sched.LocalHashPasses(); got != 1 {
		t.Fatalf("hash passes after first file = %d, want 1", got)
	}

	before := sched.LocalHashPasses()
	writeLocalFile(t, localRoot, "photos/b.bin", "second-file-content")
	syncBoth()
	assertBothUploaded("photos/b.bin", "second-file-content")
	if got := sched.LocalHashPasses() - before; got != 1 {
		t.Fatalf("hash passes for new local file = %d, want 1", got)
	}

	// Each target's baseline carries the hash its own cloud uses.
	wantMD5 := md5.Sum([]byte("second-file-content"))
	qx := newQuickXorHash()
	_, _ = qx.Write([]byte("second-file-content"))
	for taskID, want := range map[string]struct{ algo, hash string }{
		"task-md5": {string(provider.HashMD5), hex.EncodeToString(wantMD5[:])},
		"task-qx":  {string(provider.HashQuickXor), hex.EncodeToString(qx.Sum(nil))},
	} {
		base, _ := store.LoadBaseline(context.Background(), taskID)
		got := base["photos/b.bin"]
		if got.LocalHashAlgo != want.algo || got.LocalHash != want.hash {
			t.Fatalf("%s baseline hash = %s:%s, want %s:%s", taskID, got.LocalHashAlgo, got.LocalHash, want.algo, want.hash)
		}
	}

	// A second pass over unchanged files does no hashing and no uploads.
	before = sched.LocalHashPasses()
	syncBoth()
	if got := sched.LocalHashPasses() - before; got != 0 {
		t.Fatalf("idempotent runs hashed %d times, want 0", got)
	}
}

// When a timestamp-only touch forces lazy re-hashing during scans, sibling targets
// on the same remote hash type reuse the first scan's result.
func TestOneToManyLazyRehashSharedAcrossTargets(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	cloudA := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	cloudB := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	store.addTask(oneToManyTask("task-a", "rem-a", localRoot, provider.HashMD5))
	store.addTask(oneToManyTask("task-b", "rem-b", localRoot, provider.HashMD5))
	sched := NewScheduler(store, routingOpener{"rem-a": cloudA, "rem-b": cloudB}, &mockEventSink{})
	defer sched.Stop()

	abs := writeLocalFile(t, localRoot, "big.dat", "payload-that-only-gets-touched")
	runAndWait(t, sched, "task-a")
	runAndWait(t, sched, "task-b")
	if got := sched.LocalHashPasses(); got != 1 {
		t.Fatalf("initial hash passes = %d, want 1", got)
	}

	touched := time.Now().Add(time.Hour)
	if err := os.Chtimes(abs, touched, touched); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	putsA, putsB := cloudA.putCount.Load(), cloudB.putCount.Load()
	before := sched.LocalHashPasses()
	runAndWait(t, sched, "task-a")
	runAndWait(t, sched, "task-b")
	if got := sched.LocalHashPasses() - before; got != 1 {
		t.Fatalf("lazy re-hash passes after touch = %d, want 1", got)
	}
	if cloudA.putCount.Load() != putsA || cloudB.putCount.Load() != putsB {
		t.Fatalf("mtime-only touch must not re-upload (puts A %d->%d, B %d->%d)", putsA, cloudA.putCount.Load(), putsB, cloudB.putCount.Load())
	}
	if _, err := os.Stat(filepath.Join(localRoot, TrashDir)); !os.IsNotExist(err) {
		t.Fatalf("upload_only targets must not create a local trash dir, stat err = %v", err)
	}
}

func TestLocalHashCacheSingleFlight(t *testing.T) {
	cache := NewLocalHashCache(2)
	key := localHashKey{dev: 1, ino: 2, size: 3, mtimeNs: 4, algo: provider.HashMD5}
	release := make(chan struct{})
	calls := 0
	done := make(chan string, 2)
	for range 2 {
		go func() {
			sum, _, _ := cache.compute(context.Background(), key, func() (string, bool, error) {
				calls++
				<-release
				return "abc", true, nil
			})
			done <- sum
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	for range 2 {
		if got := <-done; got != "abc" {
			t.Fatalf("sum = %q, want abc", got)
		}
	}
	if calls != 1 || cache.Passes() != 1 {
		t.Fatalf("calls = %d, passes = %d, want 1/1", calls, cache.Passes())
	}

	// Changed-while-hashing results are not cached; eviction keeps the bound.
	other := key
	other.ino = 9
	if _, ok, _ := cache.compute(context.Background(), other, func() (string, bool, error) { return "", false, nil }); ok {
		t.Fatal("unstable hash reported ok")
	}
	if _, hit := cache.lookup(other); hit {
		t.Fatal("unstable hash was cached")
	}
	for i := range 5 {
		k := key
		k.ino = uint64(100 + i)
		cache.mu.Lock()
		cache.storeLocked(k, "x")
		cache.mu.Unlock()
	}
	if n := len(cache.entries); n != 2 {
		t.Fatalf("cache size = %d, want bound 2", n)
	}
}
