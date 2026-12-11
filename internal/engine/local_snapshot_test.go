package engine

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type persistentSnapshotStore struct {
	*mockStateStore
	mu      sync.Mutex
	records map[string]LocalSnapshotRecord
}

type metaOnlySnapshotStore struct {
	*persistentSnapshotStore
	createdAt int64
	loadCalls int
}

func (s *metaOnlySnapshotStore) LoadLocalSnapshotMeta(context.Context, string) (int64, bool, error) {
	return s.createdAt, true, nil
}

func (s *metaOnlySnapshotStore) LoadLocalSnapshot(context.Context, string) (LocalSnapshotRecord, bool, error) {
	s.loadCalls++
	return LocalSnapshotRecord{}, false, nil
}

func newPersistentSnapshotStore() *persistentSnapshotStore {
	return &persistentSnapshotStore{
		mockStateStore: newMockStateStore(),
		records:        make(map[string]LocalSnapshotRecord),
	}
}

func (s *persistentSnapshotStore) SaveLocalSnapshot(_ context.Context, record LocalSnapshotRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record.Entries = append([]LocalEntry(nil), record.Entries...)
	record.ReportJSON = append([]byte(nil), record.ReportJSON...)
	s.records[record.Key] = record
	return nil
}

func (s *persistentSnapshotStore) LoadLocalSnapshot(_ context.Context, key string) (LocalSnapshotRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[key]
	if !ok {
		return LocalSnapshotRecord{}, false, nil
	}
	record.Entries = append([]LocalEntry(nil), record.Entries...)
	record.ReportJSON = append([]byte(nil), record.ReportJSON...)
	return record, true, nil
}

func (s *persistentSnapshotStore) LoadLocalSnapshotMeta(_ context.Context, key string) (int64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[key]
	if !ok {
		return 0, false, nil
	}
	return record.CreatedAt, true, nil
}

func (s *persistentSnapshotStore) PruneLocalSnapshots(context.Context, int64, int) error {
	return nil
}

func TestMaterializeLocalSnapshotMatchesDirectScan(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	writeLocalFile(t, rootDir, "same.txt", "same")
	writeLocalFile(t, rootDir, "drift.txt", "AAAA")
	writeLocalFile(t, rootDir, "sub/inside.txt", "in")
	writeLocalFile(t, rootDir, "large.bin", "0123456789")
	writeLocalFile(t, rootDir, "ignored.tmp", "ignored")
	if err := os.Symlink("same.txt", filepath.Join(rootDir, "link.txt")); err != nil {
		t.Fatal(err)
	}

	ignore := NewIgnoreMatcher([]string{"*.tmp"})
	sizeFilter := FileSizeFilter{MaxBytes: 4}
	root, err := openLocalRoot(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	initial, _, err := scanLocalRootWithNFC(ctx, root, ignore, nil, provider.HashNone, sizeFilter, false)
	if err != nil {
		t.Fatal(err)
	}
	baseline := make(map[string]BaselineEntry, len(initial))
	for rel, entry := range initial {
		baseline[rel] = BaselineEntry{
			RelPath:        rel,
			EntryType:      entry.EntryType,
			Size:           entry.Size,
			LocalModTimeNs: entry.ModTimeNs,
			LocalDev:       entry.Dev,
			LocalIno:       entry.Ino,
		}
		if entry.EntryType == EntryFile {
			data, readErr := os.ReadFile(filepath.Join(rootDir, filepath.FromSlash(rel)))
			if readErr != nil {
				t.Fatal(readErr)
			}
			sum := md5.Sum(data)
			baseline[rel] = func(base BaselineEntry) BaselineEntry {
				base.LocalHashAlgo = string(provider.HashMD5)
				base.LocalHash = hex.EncodeToString(sum[:])
				return base
			}(baseline[rel])
		}
	}
	baseline["link.txt"] = BaselineEntry{
		RelPath:        "link.txt",
		EntryType:      EntryFile,
		Size:           4,
		LocalModTimeNs: baseline["same.txt"].LocalModTimeNs,
		LocalDev:       baseline["same.txt"].LocalDev,
		LocalIno:       baseline["same.txt"].LocalIno,
		LocalHashAlgo:  string(provider.HashMD5),
		LocalHash:      "deadbeef",
	}

	writeLocalFile(t, rootDir, "drift.txt", "BBBB")
	writeLocalFile(t, rootDir, "new.txt", "new")
	drifted := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(filepath.Join(rootDir, "drift.txt"), drifted, drifted); err != nil {
		t.Fatal(err)
	}

	direct, directReport, err := scanLocalRootWithNFC(ctx, root, ignore, baseline, provider.HashMD5, sizeFilter, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, rawReport, err := scanLocalRootWithNFC(ctx, root, ignore, nil, provider.HashNone, sizeFilter, false)
	if err != nil {
		t.Fatal(err)
	}
	materialized, materializedReport, err := materializeLocalSnapshot(
		ctx, root, raw, rawReport, baseline, nil, provider.HashMD5, "",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(materialized, direct) {
		t.Fatalf("materialized snapshot differs from direct scan:\nmaterialized=%+v\ndirect=%+v", materialized, direct)
	}
	if !reflect.DeepEqual(materializedReport, directReport) {
		t.Fatalf("materialized report differs from direct scan: materialized=%+v direct=%+v", materializedReport, directReport)
	}
}

func TestMaterializeLocalSnapshotExpandsDeniedBaselineSubtree(t *testing.T) {
	raw := map[string]LocalEntry{
		"blocked_dir": {RelPath: "blocked_dir", EntryType: EntryDir, Skipped: true},
	}
	rawReport := LocalScanReport{
		PermissionDeniedCount: 1,
		PermissionDeniedPaths: []string{"blocked_dir"},
		denied: []permissionDeniedPath{{
			RawRelPath: "blocked_dir",
			RelPath:    "blocked_dir",
			IsDir:      true,
		}},
	}
	baseline := map[string]BaselineEntry{
		"blocked_dir": {
			RelPath: "blocked_dir", EntryType: EntryDir,
		},
		"blocked_dir/nested.txt": {
			RelPath: "blocked_dir/nested.txt", EntryType: EntryFile, Size: 5,
			LocalModTimeNs: 123, LocalHashAlgo: string(provider.HashMD5), LocalHash: "deadbeef",
		},
	}

	entries, report, err := materializeLocalSnapshot(
		context.Background(), nil, raw, rawReport, baseline, nil, provider.HashMD5, "snap-1",
	)
	if err != nil {
		t.Fatal(err)
	}
	if report.PermissionDeniedCount != 1 {
		t.Fatalf("permission count = %d, want 1", report.PermissionDeniedCount)
	}
	nested, ok := entries["blocked_dir/nested.txt"]
	if !ok || !nested.Skipped || nested.Size != 5 || nested.Hash != "deadbeef" || nested.SnapshotID != "snap-1" {
		t.Fatalf("denied baseline descendant not preserved: %+v (ok=%v)", nested, ok)
	}
}

func TestLocalSnapshotCacheReusesCompletedScan(t *testing.T) {
	cache := newLocalSnapshotCache()
	key := localSnapshotKey{scannerVersion: 1, canonicalRoot: "/data", rootDev: 1, rootIno: 2}
	rootSeq := uint64(7)
	valid := func(seq uint64) bool { return seq == rootSeq }
	scans := 0
	scan := func() (map[string]LocalEntry, LocalScanReport, error) {
		scans++
		return map[string]LocalEntry{
			"docs/a.txt": {RelPath: "docs/a.txt", EntryType: EntryFile, Size: 3},
		}, LocalScanReport{}, nil
	}

	first, _, reused, err := cache.acquire(context.Background(), key, rootSeq, valid, scan)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if reused || scans != 1 {
		t.Fatalf("first acquire reused=%v scans=%d, want false/1", reused, scans)
	}
	first["mutated.txt"] = LocalEntry{RelPath: "mutated.txt", EntryType: EntryFile}

	second, _, reused, err := cache.acquire(context.Background(), key, rootSeq, valid, scan)
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	if !reused || scans != 1 {
		t.Fatalf("second acquire reused=%v scans=%d, want true/1", reused, scans)
	}
	if _, ok := second["mutated.txt"]; ok {
		t.Fatal("returned entries mutate the cached snapshot")
	}

	rootSeq = 8
	_, _, reused, err = cache.acquire(context.Background(), key, 7, valid, scan)
	if err != nil {
		t.Fatalf("invalidated acquire: %v", err)
	}
	if reused || scans != 2 {
		t.Fatalf("invalidated acquire reused=%v scans=%d, want false/2", reused, scans)
	}
}

func TestLocalSnapshotCacheSingleFlight(t *testing.T) {
	cache := newLocalSnapshotCache()
	key := localSnapshotKey{scannerVersion: 1, canonicalRoot: "/data", rootDev: 1, rootIno: 2}
	started := make(chan struct{})
	release := make(chan struct{})
	scans := 0
	var once sync.Once
	scan := func() (map[string]LocalEntry, LocalScanReport, error) {
		once.Do(func() { close(started) })
		scans++
		<-release
		return map[string]LocalEntry{
			"a.txt": {RelPath: "a.txt", EntryType: EntryFile, Size: 1},
		}, LocalScanReport{}, nil
	}
	valid := func(uint64) bool { return true }

	type result struct {
		reused bool
		err    error
	}
	results := make(chan result, 2)
	acquire := func() {
		_, _, reused, err := cache.acquire(context.Background(), key, 3, valid, scan)
		results <- result{reused: reused, err: err}
	}
	go acquire()
	<-started
	go acquire()
	time.Sleep(20 * time.Millisecond)
	close(release)

	first := <-results
	second := <-results
	if first.err != nil || second.err != nil {
		t.Fatalf("acquire errors: %v / %v", first.err, second.err)
	}
	if scans != 1 {
		t.Fatalf("scan calls = %d, want 1", scans)
	}
	if first.reused == second.reused {
		t.Fatalf("expected one scanner and one cache hit, got %v/%v", first.reused, second.reused)
	}
}

func TestLocalSnapshotCacheExpiresAndPreservesPermissionReport(t *testing.T) {
	now := time.Now()
	cache := newLocalSnapshotCache()
	cache.now = func() time.Time { return now }
	cache.ttl = time.Minute
	key := localSnapshotKey{scannerVersion: 1, canonicalRoot: "/data", rootDev: 1, rootIno: 2}
	valid := func(uint64) bool { return true }

	scans := 0
	scan := func() (map[string]LocalEntry, LocalScanReport, error) {
		scans++
		return map[string]LocalEntry{
			"a.txt": {RelPath: "a.txt", EntryType: EntryFile, Size: 1},
		}, LocalScanReport{}, nil
	}
	if _, _, reused, err := cache.acquire(context.Background(), key, 4, valid, scan); err != nil || reused {
		t.Fatalf("initial acquire reused=%v err=%v", reused, err)
	}
	now = now.Add(2 * time.Minute)
	if _, _, reused, err := cache.acquire(context.Background(), key, 4, valid, scan); err != nil || reused || scans != 2 {
		t.Fatalf("expired acquire reused=%v scans=%d err=%v, want false/2", reused, scans, err)
	}

	deniedKey := key
	deniedKey.canonicalRoot = "/denied"
	deniedScans := 0
	deniedScan := func() (map[string]LocalEntry, LocalScanReport, error) {
		deniedScans++
		return map[string]LocalEntry{
			"a.txt": {RelPath: "a.txt", EntryType: EntryFile, Size: 1},
		}, LocalScanReport{PermissionDeniedCount: 1, PermissionDeniedPaths: []string{"blocked"}}, nil
	}
	if _, _, reused, err := cache.acquire(context.Background(), deniedKey, 4, valid, deniedScan); err != nil || reused {
		t.Fatalf("permission-denied acquire reused=%v err=%v", reused, err)
	}
	_, report, reused, err := cache.acquire(context.Background(), deniedKey, 4, valid, deniedScan)
	if err != nil || !reused || deniedScans != 1 || report.PermissionDeniedCount != 1 {
		t.Fatalf("permission report cache hit reused=%v scans=%d report=%+v err=%v", reused, deniedScans, report, err)
	}
	report.PermissionDeniedPaths[0] = "mutated"
	_, report, reused, err = cache.acquire(context.Background(), deniedKey, 4, valid, deniedScan)
	if err != nil || !reused || report.PermissionDeniedPaths[0] != "blocked" {
		t.Fatalf("cached permission report was mutated: reused=%v report=%+v err=%v", reused, report, err)
	}
}

func TestLocalSnapshotCacheEvictsOldSnapshots(t *testing.T) {
	cache := newLocalSnapshotCache()
	cache.maxSnapshots = 1
	valid := func(uint64) bool { return true }
	scans := 0
	scan := func() (map[string]LocalEntry, LocalScanReport, error) {
		scans++
		return map[string]LocalEntry{
			"a.txt": {RelPath: "a.txt", EntryType: EntryFile, Size: 1},
		}, LocalScanReport{}, nil
	}
	keyA := localSnapshotKey{scannerVersion: 1, canonicalRoot: "/a", rootDev: 1, rootIno: 2}
	keyB := localSnapshotKey{scannerVersion: 1, canonicalRoot: "/b", rootDev: 1, rootIno: 3}

	if _, _, reused, err := cache.acquire(context.Background(), keyA, 1, valid, scan); err != nil || reused {
		t.Fatalf("keyA initial acquire reused=%v err=%v", reused, err)
	}
	if _, _, reused, err := cache.acquire(context.Background(), keyB, 1, valid, scan); err != nil || reused {
		t.Fatalf("keyB initial acquire reused=%v err=%v", reused, err)
	}
	if _, _, reused, err := cache.acquire(context.Background(), keyA, 1, valid, scan); err != nil || reused || scans != 3 {
		t.Fatalf("evicted keyA acquire reused=%v scans=%d err=%v, want false/3", reused, scans, err)
	}
}

func TestLocalSnapshotCacheRemoveIfSameKeepsReplacement(t *testing.T) {
	cache := newLocalSnapshotCache()
	key := localSnapshotKey{scannerVersion: 1, canonicalRoot: "/data"}
	oldSnap := &localSnapshot{entries: map[string]LocalEntry{"old.txt": {RelPath: "old.txt"}}, createdAt: time.Now()}
	newSnap := &localSnapshot{entries: map[string]LocalEntry{"new.txt": {RelPath: "new.txt"}}, createdAt: time.Now()}

	cache.mu.Lock()
	cache.storeLocked(key, oldSnap)
	cache.mu.Unlock()
	cache.mu.Lock()
	cache.storeLocked(key, newSnap)
	cache.mu.Unlock()

	cache.removeIfSame(key, oldSnap)
	if got := cache.snapshot(key); got != newSnap {
		t.Fatalf("removeIfSame deleted a replacement snapshot: got %p want %p", got, newSnap)
	}
}

func TestLocalSnapshotCacheRejectsExpiredPersistedMetaBeforeLoad(t *testing.T) {
	cache := newLocalSnapshotCache()
	store := &metaOnlySnapshotStore{
		persistentSnapshotStore: newPersistentSnapshotStore(),
		createdAt:               time.Now().Add(-2 * time.Minute).Unix(),
	}
	cache.persist = store
	cache.ttl = time.Minute

	key := localSnapshotKey{scannerVersion: 1, canonicalRoot: "/data"}
	if _, ok, err := cache.loadPersisted(context.Background(), key); err != nil || ok {
		t.Fatalf("loadPersisted = ok=%v err=%v, want false/nil", ok, err)
	}
	if store.loadCalls != 0 {
		t.Fatalf("expired snapshot loaded %d entry sets; want 0", store.loadCalls)
	}
}

func TestLocalSnapshotCachePersistsAndLoads(t *testing.T) {
	store := newPersistentSnapshotStore()
	key := localSnapshotKey{
		scannerVersion: localSnapshotScannerVersion,
		canonicalRoot:  "/data",
		rootDev:        1,
		rootIno:        2,
		rulesHash:      localSnapshotRulesHash([]string{"*.tmp"}),
		sizeFilter:     FileSizeFilter{MaxBytes: 10},
	}
	cache := newLocalSnapshotCache()
	cache.persist = store
	valid := func(uint64) bool { return true }
	scan := func() (map[string]LocalEntry, LocalScanReport, error) {
		return map[string]LocalEntry{
				"a.txt": {RelPath: "a.txt", EntryType: EntryFile, Size: 3},
			}, LocalScanReport{
				PermissionDeniedCount: 1,
				PermissionDeniedPaths: []string{"blocked"},
				denied: []permissionDeniedPath{{
					RawRelPath: "blocked", RelPath: "blocked", IsDir: true,
				}},
			}, nil
	}
	if _, _, reused, err := cache.acquire(context.Background(), key, 1, valid, scan); err != nil || reused {
		t.Fatalf("initial acquire reused=%v err=%v", reused, err)
	}
	cache.persistSnapshotByKey(context.Background(), key, time.Now(), nil)
	cache.Close()

	restarted := newLocalSnapshotCache()
	restarted.persist = store
	loaded, ok, err := restarted.loadPersisted(context.Background(), key)
	if err != nil || !ok {
		t.Fatalf("loadPersisted: ok=%v err=%v", ok, err)
	}
	entry, ok := loaded.entries["a.txt"]
	if !ok || entry.Size != 3 {
		t.Fatalf("loaded entry = %+v (ok=%v)", entry, ok)
	}
	if loaded.report.PermissionDeniedCount != 1 || len(loaded.report.denied) != 1 {
		t.Fatalf("loaded report = %+v", loaded.report)
	}
}

func TestPersistedLocalSnapshotUsableBaselineGate(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	snap := &localSnapshot{
		entries: map[string]LocalEntry{
			"present.txt": {RelPath: "present.txt", EntryType: EntryFile},
			"ignored.tmp": {RelPath: "ignored.tmp", EntryType: EntryFile},
		},
		report: LocalScanReport{
			denied: []permissionDeniedPath{{
				RelPath: "blocked", IsDir: true,
			}},
			unsupported: []unsupportedPath{{
				RelPath: "link.txt",
			}},
		},
		createdAt: now,
	}
	ignore := NewIgnoreMatcher([]string{"*.tmp"})

	safe := map[string]BaselineEntry{
		"present.txt": {RelPath: "present.txt", EntryType: EntryFile, SyncedAt: now.Unix() + 1},
		"blocked/x":   {RelPath: "blocked/x", EntryType: EntryFile, SyncedAt: now.Unix() + 1},
		"link.txt":    {RelPath: "link.txt", EntryType: EntryFile, SyncedAt: now.Unix() + 1},
		"ignored.tmp": {RelPath: "ignored.tmp", EntryType: EntryFile, SyncedAt: now.Unix() + 1},
		"old.txt":     {RelPath: "old.txt", EntryType: EntryFile, SyncedAt: now.Unix() - 1},
	}
	if !persistedLocalSnapshotUsable(snap, safe, ignore, now, now.Unix()) {
		t.Fatal("safe baseline was rejected")
	}

	unsafe := map[string]BaselineEntry{
		"missing.txt": {RelPath: "missing.txt", EntryType: EntryFile, SyncedAt: now.Unix() + 1},
	}
	if persistedLocalSnapshotUsable(snap, unsafe, ignore, now, now.Unix()) {
		t.Fatal("baseline entry newer than the snapshot and absent from it must be rejected")
	}
	if persistedLocalSnapshotUsable(snap, safe, ignore, now.Add(defaultLocalSnapshotTTL+time.Second), now.Unix()) {
		t.Fatal("expired persisted snapshot must be rejected")
	}
	if persistedLocalSnapshotUsable(snap, safe, ignore, now, now.Add(time.Minute).Unix()) {
		t.Fatal("snapshot older than the last successful sync must be rejected")
	}
}

func TestPersistedLocalSnapshotRejectsOverflowReport(t *testing.T) {
	now := time.Now()
	report := LocalScanReport{}
	for i := 0; i <= maxPersistedPermissionDeniedPaths; i++ {
		report.recordPermissionDenied("", fmt.Sprintf("blocked/%d", i), false)
	}
	snap := &localSnapshot{
		entries:   map[string]LocalEntry{},
		report:    report,
		createdAt: now,
	}
	if persistedLocalSnapshotUsable(snap, nil, nil, now, 0) {
		t.Fatal("persisted snapshot with an overflowing denied-path report must be rejected")
	}
}

func TestSharedPersistedSnapshotVerifiesEachTask(t *testing.T) {
	cache := newLocalSnapshotCache()
	key := localSnapshotKey{scannerVersion: localSnapshotScannerVersion, canonicalRoot: "/shared"}
	rootSeq := uint64(7)
	snapshot := &localSnapshot{
		entries: map[string]LocalEntry{
			"anchor.txt": {RelPath: "anchor.txt", EntryType: EntryFile},
		},
		createdAt:         time.Now(),
		needsVerification: true,
	}
	if !cache.seed(key, snapshot, rootSeq) {
		t.Fatal("seed persisted snapshot")
	}
	valid := func(seq uint64) bool { return seq == rootSeq }

	firstEntries, _, reused, unverified, err := cache.acquireWithPolicy(
		t.Context(), key, rootSeq, valid, true,
		func(*localSnapshot) bool { return true },
		func() (map[string]LocalEntry, LocalScanReport, error) {
			t.Fatal("first task unexpectedly rescanned")
			return nil, LocalScanReport{}, nil
		},
	)
	if err != nil || !reused || !unverified || firstEntries["anchor.txt"].RelPath != "anchor.txt" {
		t.Fatalf("first task acquisition: entries=%v reused=%v unverified=%v err=%v", firstEntries, reused, unverified, err)
	}

	scans := 0
	secondEntries, _, reused, unverified, err := cache.acquireWithPolicy(
		t.Context(), key, rootSeq, valid, true,
		func(*localSnapshot) bool { return false },
		func() (map[string]LocalEntry, LocalScanReport, error) {
			scans++
			return map[string]LocalEntry{
				"anchor.txt": {RelPath: "anchor.txt", EntryType: EntryFile},
				"new.txt":    {RelPath: "new.txt", EntryType: EntryFile},
			}, LocalScanReport{}, nil
		},
	)
	if err != nil || reused || unverified || scans != 1 {
		t.Fatalf("second task acquisition: reused=%v unverified=%v scans=%d err=%v", reused, unverified, scans, err)
	}
	if _, ok := secondEntries["new.txt"]; !ok {
		t.Fatalf("second task did not receive a fresh scan: %v", secondEntries)
	}
}

func TestOverflowRawScanIsNotPublished(t *testing.T) {
	cache := newLocalSnapshotCache()
	snapshot := cache.publishableSnapshot(
		map[string]LocalEntry{"anchor.txt": {RelPath: "anchor.txt", EntryType: EntryFile}},
		LocalScanReport{deniedOverflow: true},
		1,
		func(seq uint64) bool { return seq == 1 },
	)
	if snapshot != nil {
		t.Fatal("raw scan with overflowing denied paths was published")
	}
}

func TestWatcherRootSequenceAdvancesOnEventAndReRegistration(t *testing.T) {
	root := t.TempDir()
	w, err := NewLocalWatcher(nil, nil, WatcherConfig{DebounceWindow: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	w.Start(context.Background())
	defer w.Close()
	if err := w.AddTask("task", root, nil); err != nil {
		t.Fatal(err)
	}
	seq1, ok := w.RootSequence(root)
	if !ok {
		t.Fatal("root sequence missing after AddTask")
	}
	if !w.RootQuietSinceWatch(root) {
		t.Fatal("root should be quiet immediately after the first watch registration")
	}
	if err := w.AddTask("task-2", root, nil); err != nil {
		t.Fatal(err)
	}
	seq2, ok := w.RootSequence(root)
	if !ok || seq2 != seq1 {
		t.Fatalf("adding a sibling watch changed the root sequence: %d -> %d", seq1, seq2)
	}
	if !w.RootQuietSinceWatch(root) {
		t.Fatal("adding a sibling watch must not make the root non-quiet")
	}
	w.RemoveTask("task-2")
	seq3, ok := w.RootSequence(root)
	if !ok || seq3 != seq1 {
		t.Fatalf("removing a sibling watch changed the root sequence: %d -> %d", seq1, seq3)
	}

	writeLocalFile(t, root, "new.txt", "payload")
	deadline := time.Now().Add(3 * time.Second)
	for {
		seq, ok := w.RootSequence(root)
		if !ok {
			t.Fatal("root sequence disappeared")
		}
		if seq != seq3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("root sequence did not advance after a filesystem event")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if w.RootQuietSinceWatch(root) {
		t.Fatal("filesystem event must make the root non-quiet")
	}

	w.RemoveTask("task")
	seq4, ok := w.RootSequence(root)
	if !ok || seq4 == seq3 {
		t.Fatalf("root sequence after last RemoveTask = %d (ok=%v), want change from %d", seq4, ok, seq3)
	}
	if err := w.AddTask("task", root, nil); err != nil {
		t.Fatal(err)
	}
	seq5, ok := w.RootSequence(root)
	if !ok || seq5 == seq4 {
		t.Fatalf("root sequence after re-registration = %d (ok=%v), want change from %d", seq5, ok, seq4)
	}
	if w.RootQuietSinceWatch(root) {
		t.Fatal("re-registered watch must not be considered quiet from process start")
	}
}

func snapshotTestTask(id, remoteID, localRoot string) TaskSpec {
	spec := oneToManyTask(id, remoteID, localRoot, provider.HashMD5)
	spec.WatchEnabled = true
	spec.ScanIntervalSec = 3600
	spec.DeltaIntervalSec = 3600
	return spec
}

func snapshotTestTaskMode(id, remoteID, localRoot string, mode SyncMode) TaskSpec {
	spec := snapshotTestTask(id, remoteID, localRoot)
	spec.Mode = mode
	if mode == ModeDownloadOnly {
		spec.DeletePolicy = DeleteIgnore
	}
	return spec
}

func runScheduledAndWait(t *testing.T, sched *Scheduler, taskID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sched.runNow(ctx, taskID, TriggerSchedule, "", false); err != nil {
		t.Fatalf("runNow(%s): %v", taskID, err)
	}
	if err := sched.WaitTaskIdle(ctx, taskID); err != nil {
		t.Fatalf("WaitTaskIdle(%s): %v", taskID, err)
	}
}

func isLocalTreeReuseReason(reason string) bool {
	return reason == localSnapshotReuseReason || strings.Contains(reason, "复用目录树缓存")
}

func TestInitialLocalScanSnapshotSharedAcrossUploadTargets(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "docs/a.txt", "shared-payload")
	store := newMockStateStore()
	cloudA := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	cloudB := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	store.addTask(snapshotTestTask("task-a", "rem-a", localRoot))

	sched := NewScheduler(store, routingOpener{"rem-a": cloudA, "rem-b": cloudB}, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	runScheduledAndWait(t, sched, "task-a")
	if got := store.lastRun().LocalScanReason; got == localSnapshotReuseReason {
		t.Fatalf("first task reused a snapshot: %q", got)
	}

	// A task added later must reuse the completed scan without invalidating the
	// root sequence just because another watch was registered on the same tree.
	store.addTask(snapshotTestTask("task-b", "rem-b", localRoot))
	if err := sched.ReloadTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	runScheduledAndWait(t, sched, "task-b")
	runB := store.lastRun()
	if runB.LocalScanReason != localSnapshotReuseReason {
		t.Fatalf("second task scan reason = %q, want %q", runB.LocalScanReason, localSnapshotReuseReason)
	}
	if _, ok := cloudA.readFile("docs/a.txt"); !ok {
		t.Fatal("first target did not upload docs/a.txt")
	}
	if _, ok := cloudB.readFile("docs/a.txt"); !ok {
		t.Fatal("second target did not upload docs/a.txt")
	}
}

func TestManualSyncForcesFullLocalScan(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "docs/a.txt", "payload")
	store := newMockStateStore()
	cloud := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	store.addTask(snapshotTestTask("task-a", "rem-a", localRoot))

	sched := NewScheduler(store, routingOpener{"rem-a": cloud}, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	runScheduledAndWait(t, sched, "task-a")
	runAndWait(t, sched, "task-a")
	if got := store.lastRun().LocalScanReason; got != "手动同步执行完整本地扫描" {
		t.Fatalf("manual sync scan reason = %q", got)
	}
}

func TestFullLocalScanStampsSnapshotID(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "docs/a.txt", "payload")
	store := newMockStateStore()
	cloud := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	spec := snapshotTestTask("task-a", "rem-a", localRoot)
	spec.WatchEnabled = false
	store.addTask(spec)

	sched := NewScheduler(store, routingOpener{"rem-a": cloud}, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	runAndWait(t, sched, "task-a")
	tree, err := store.LoadLocalTree(context.Background(), "task-a")
	if err != nil {
		t.Fatal(err)
	}
	if tree["docs/a.txt"].SnapshotID == "" {
		t.Fatal("full local scan did not stamp snapshot_id")
	}
}

func TestExistingBaselineSnapshotSharedAcrossUploadTargets(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "docs/a.txt", "shared-payload")
	store := newMockStateStore()
	cloudA := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	cloudB := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	store.addTask(snapshotTestTask("task-a", "rem-a", localRoot))
	store.addTask(snapshotTestTask("task-b", "rem-b", localRoot))

	sched := NewScheduler(store, routingOpener{"rem-a": cloudA, "rem-b": cloudB}, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	runScheduledAndWait(t, sched, "task-a")
	runScheduledAndWait(t, sched, "task-b")
	putsB := cloudB.putCount.Load()
	runScheduledAndWait(t, sched, "task-a")
	runScheduledAndWait(t, sched, "task-b")

	run := store.lastRun()
	if run.Status != RunStatusSuccess {
		t.Fatalf("existing-baseline run status = %q (err=%q)", run.Status, run.ErrorSummary)
	}
	if !isLocalTreeReuseReason(run.LocalScanReason) {
		t.Fatalf("existing-baseline scan reason = %q, want a local tree reuse reason", run.LocalScanReason)
	}
	if _, ok := cloudB.readFile("docs/a.txt"); !ok {
		t.Fatal("second target lost docs/a.txt")
	}
	if got := cloudB.putCount.Load(); got != putsB {
		t.Fatalf("existing-baseline reuse re-uploaded files: puts %d -> %d", putsB, got)
	}
	tree, err := store.LoadLocalTree(context.Background(), "task-b")
	if err != nil {
		t.Fatal(err)
	}
	if tree["docs/a.txt"].SnapshotID == "" {
		t.Fatal("materialized tree_local row is missing snapshot_id provenance")
	}
}

func TestLocalScanSnapshotSharedAcrossNonUploadModes(t *testing.T) {
	for _, mode := range []SyncMode{ModeBidirectional, ModeDownloadOnly} {
		t.Run(string(mode), func(t *testing.T) {
			localRoot := t.TempDir()
			writeLocalFile(t, localRoot, "docs/a.txt", "payload")
			store := newMockStateStore()
			cloudA := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
			cloudB := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
			store.addTask(snapshotTestTaskMode("task-a", "rem-a", localRoot, mode))
			store.addTask(snapshotTestTaskMode("task-b", "rem-b", localRoot, mode))

			sched := NewScheduler(store, routingOpener{"rem-a": cloudA, "rem-b": cloudB}, nil,
				WithTickInterval(time.Hour),
				WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
			)
			if err := sched.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer sched.Stop()

			runScheduledAndWait(t, sched, "task-a")
			runScheduledAndWait(t, sched, "task-b")
			if got := store.lastRun().LocalScanReason; got != localSnapshotReuseReason {
				t.Fatalf("%s second task scan reason = %q, want %q", mode, got, localSnapshotReuseReason)
			}
			runScheduledAndWait(t, sched, "task-a")
			runScheduledAndWait(t, sched, "task-b")
			if got := store.lastRun().LocalScanReason; !isLocalTreeReuseReason(got) {
				t.Fatalf("%s existing-baseline scan reason = %q, want a local tree reuse reason", mode, got)
			}
		})
	}
}

func TestPersistedSnapshotReuseAcrossSchedulerRestart(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "docs/a.txt", "payload")
	store := newPersistentSnapshotStore()
	cloud := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	store.addTask(snapshotTestTask("task-a", "rem-a", localRoot))
	opener := routingOpener{"rem-a": cloud}
	newScheduler := func() *Scheduler {
		return NewScheduler(store, opener, nil,
			WithTickInterval(time.Hour),
			WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
		)
	}

	first := newScheduler()
	if err := first.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	runScheduledAndWait(t, first, "task-a")
	first.Stop()

	second := newScheduler()
	if err := second.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer second.Stop()
	runScheduledAndWait(t, second, "task-a")
	if got := store.lastRun().LocalScanReason; got != persistedLocalSnapshotReuseReason {
		t.Fatalf("restart scan reason = %q, want %q", got, persistedLocalSnapshotReuseReason)
	}
	second.mu.Lock()
	pending := second.tasks["task-a"].verificationPending
	second.mu.Unlock()
	if !pending {
		t.Fatal("persisted snapshot reuse did not schedule a verification full scan")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := second.RunNow(ctx, "task-a", TriggerSchedule); err != nil {
		t.Fatal(err)
	}
	if err := second.WaitTaskIdle(ctx, "task-a"); err != nil {
		t.Fatal(err)
	}
	if got := store.lastRun().LocalScanReason; got != persistedLocalSnapshotCheckReason {
		t.Fatalf("verification scan reason = %q, want %q", got, persistedLocalSnapshotCheckReason)
	}
}

func TestPersistedSnapshotVerificationIsNotBypassedBySharedTask(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "anchor.txt", "anchor")
	writeLocalFile(t, localRoot, "z.txt", "must-stay")
	store := newPersistentSnapshotStore()
	cloudA := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	cloudB := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	cloudA.seedFile("anchor.txt", []byte("anchor"), time.Now())
	cloudB.seedFile("anchor.txt", []byte("anchor"), time.Now())
	cloudB.seedFile("z.txt", []byte("must-stay"), time.Now())
	taskA := snapshotTestTask("task-a", "rem-a", localRoot)
	taskB := snapshotTestTask("task-b", "rem-b", localRoot)
	store.addTask(taskA)
	store.addTask(taskB)

	now := time.Now().Truncate(time.Second)
	store.taskLastSync[taskA.ID] = now.Add(-20 * time.Minute).Unix()
	store.taskLastSync[taskB.ID] = now.Add(-time.Minute).Unix()
	store.baselines[taskA.ID] = map[string]BaselineEntry{
		"anchor.txt": {
			RelPath: "anchor.txt", EntryType: EntryFile, Size: int64(len("anchor")),
			SyncedAt: now.Add(-20 * time.Minute).Unix(),
		},
	}
	store.baselines[taskB.ID] = map[string]BaselineEntry{
		"anchor.txt": {
			RelPath: "anchor.txt", EntryType: EntryFile, Size: int64(len("anchor")),
			SyncedAt: now.Add(-20 * time.Minute).Unix(),
		},
		"z.txt": {
			RelPath: "z.txt", EntryType: EntryFile, Size: int64(len("must-stay")),
			SyncedAt: now.Add(-time.Minute).Unix(),
		},
	}

	info, err := os.Stat(localRoot)
	if err != nil {
		t.Fatal(err)
	}
	dev, ino := extractDevIno(info)
	key := localSnapshotKeyForTask(taskA, localRoot, dev, ino, FileSizeFilter{})
	if err := store.SaveLocalSnapshot(t.Context(), LocalSnapshotRecord{
		Key:       key.storeKey(),
		CreatedAt: now.Add(-5 * time.Minute).Unix(),
		Entries: []LocalEntry{{
			RelPath: "anchor.txt", EntryType: EntryFile, Size: int64(len("anchor")),
		}},
	}); err != nil {
		t.Fatal(err)
	}

	sched := NewScheduler(store, routingOpener{"rem-a": cloudA, "rem-b": cloudB}, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := sched.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	runScheduledAndWait(t, sched, taskA.ID)
	if got := store.lastRun().LocalScanReason; got != persistedLocalSnapshotReuseReason {
		t.Fatalf("first task scan reason = %q, want persisted reuse", got)
	}
	runScheduledAndWait(t, sched, taskB.ID)
	if got := store.lastRun().LocalScanReason; got == persistedLocalSnapshotReuseReason {
		t.Fatalf("second task bypassed its own persisted snapshot gate: %q", got)
	}
	if _, ok := cloudB.readFile("z.txt"); !ok {
		t.Fatal("second task deleted a remote file synchronized after the shared snapshot")
	}
}

func TestSharedScanOverflowFallsBackToBaselineScan(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "z.txt", "must-stay")
	store := newMockStateStore()
	cloud := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	cloud.seedFile("z.txt", []byte("must-stay"), time.Now())
	task := snapshotTestTask("task-overflow", "rem-overflow", localRoot)
	store.addTask(task)
	store.baselines[task.ID] = map[string]BaselineEntry{
		"z.txt": {
			RelPath: "z.txt", EntryType: EntryFile, Size: int64(len("must-stay")),
			SyncedAt: time.Now().Unix(),
		},
	}

	sched := NewScheduler(store, routingOpener{"rem-overflow": cloud}, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := sched.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	info, err := os.Stat(localRoot)
	if err != nil {
		t.Fatal(err)
	}
	dev, ino := extractDevIno(info)
	rootSeq, ok := sched.watcher.RootSequence(localRoot)
	if !ok {
		t.Fatal("root sequence missing")
	}
	key := localSnapshotKeyForTask(task, localRoot, dev, ino, FileSizeFilter{})
	if !sched.localSnapshots.seed(key, &localSnapshot{
		entries: map[string]LocalEntry{
			"anchor.txt": {RelPath: "anchor.txt", EntryType: EntryFile},
		},
		report:    LocalScanReport{deniedOverflow: true},
		createdAt: time.Now(),
	}, rootSeq) {
		t.Fatal("seed overflowing shared scan")
	}

	runScheduledAndWait(t, sched, task.ID)
	if _, ok := cloud.readFile("z.txt"); !ok {
		t.Fatal("overflowing shared scan caused the remote file to be deleted")
	}
	if got := store.lastRun().LocalScanReason; !strings.Contains(got, "任务级完整扫描") {
		t.Fatalf("scan reason = %q, want task-level baseline scan", got)
	}
}

func TestPersistedSnapshotNotReusedByNonUploadModesAfterRestart(t *testing.T) {
	for _, mode := range []SyncMode{ModeBidirectional, ModeDownloadOnly} {
		t.Run(string(mode), func(t *testing.T) {
			localRoot := t.TempDir()
			writeLocalFile(t, localRoot, "docs/a.txt", "payload")
			store := newPersistentSnapshotStore()
			cloud := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
			store.addTask(snapshotTestTaskMode("task-a", "rem-a", localRoot, mode))
			opener := routingOpener{"rem-a": cloud}
			newScheduler := func() *Scheduler {
				return NewScheduler(store, opener, nil,
					WithTickInterval(time.Hour),
					WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
				)
			}

			first := newScheduler()
			if err := first.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			runScheduledAndWait(t, first, "task-a")
			if got := store.lastRun().Status; got != RunStatusSuccess {
				t.Fatalf("first %s run status = %q (err=%q)", mode, got, store.lastRun().ErrorSummary)
			}
			first.Stop()

			second := newScheduler()
			if err := second.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer second.Stop()
			runScheduledAndWait(t, second, "task-a")
			if got := store.lastRun().LocalScanReason; got == persistedLocalSnapshotReuseReason {
				t.Fatalf("%s reused a persisted snapshot after restart", mode)
			}
			second.mu.Lock()
			pending := second.tasks["task-a"].verificationPending
			second.mu.Unlock()
			if pending {
				t.Fatalf("%s scheduled verification after a fresh scan", mode)
			}
		})
	}
}

func TestPersistedSnapshotCannotHideNewLocalFileOnRestart(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "existing.txt", "existing")
	store := newPersistentSnapshotStore()
	cloud := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	cloud.seedFile("new.txt", []byte("remote"), time.Now())
	spec := snapshotTestTaskMode("task-a", "rem-a", localRoot, ModeBidirectional)
	store.addTask(spec)

	info, err := os.Stat(localRoot)
	if err != nil {
		t.Fatal(err)
	}
	dev, ino := extractDevIno(info)
	key := localSnapshotKeyForTask(spec, localRoot, dev, ino, FileSizeFilter{})
	if err := store.SaveLocalSnapshot(context.Background(), LocalSnapshotRecord{
		Key:       key.storeKey(),
		CreatedAt: time.Now().Unix(),
		Entries: []LocalEntry{{
			RelPath: "existing.txt", EntryType: EntryFile, Size: int64(len("existing")),
		}},
	}); err != nil {
		t.Fatal(err)
	}

	writeLocalFile(t, localRoot, "new.txt", "local")
	sched := NewScheduler(store, routingOpener{"rem-a": cloud}, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	runScheduledAndWait(t, sched, "task-a")
	if got := store.lastRun().LocalScanReason; got == persistedLocalSnapshotReuseReason {
		t.Fatalf("polluted persisted snapshot was reused: %q", got)
	}
	content, err := os.ReadFile(filepath.Join(localRoot, "new.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "local" {
		t.Fatalf("new local file was overwritten by stale remote-only diff: %q", content)
	}
}

func TestRemoteIgnoredPathStaysIgnoredAfterScan(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	cloud := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	cloud.seedFile("secret/a.txt", []byte("remote-secret"), time.Now())
	spec := snapshotTestTaskMode("task-a", "rem-a", localRoot, ModeBidirectional)
	spec.IgnoreRules = []string{"secret/"}
	store.addTask(spec)

	sched := NewScheduler(store, routingOpener{"rem-a": cloud}, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	runScheduledAndWait(t, sched, "task-a")
	if _, err := os.Stat(filepath.Join(localRoot, "secret", "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("ignored remote path was materialized locally: %v", err)
	}
}

func TestPersistedSnapshotRejectedAfterLaterSuccessfulSync(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "docs/a.txt", "payload")
	store := newPersistentSnapshotStore()
	cloud := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	store.addTask(snapshotTestTask("task-a", "rem-a", localRoot))
	opener := routingOpener{"rem-a": cloud}

	first := NewScheduler(store, opener, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := first.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	runScheduledAndWait(t, first, "task-a")
	first.Stop()

	store.mu.Lock()
	store.taskLastSync["task-a"] = time.Now().Add(time.Hour).Unix()
	store.mu.Unlock()

	second := NewScheduler(store, opener, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := second.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer second.Stop()
	runScheduledAndWait(t, second, "task-a")
	if got := store.lastRun().LocalScanReason; got == persistedLocalSnapshotReuseReason {
		t.Fatalf("snapshot older than the last successful sync was reused: %q", got)
	}
}

func TestInitialLocalScanSnapshotInvalidatedByLocalChange(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "docs/a.txt", "first")
	store := newMockStateStore()
	cloudA := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	cloudB := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	store.addTask(snapshotTestTask("task-a", "rem-a", localRoot))
	store.addTask(snapshotTestTask("task-b", "rem-b", localRoot))

	sched := NewScheduler(store, routingOpener{"rem-a": cloudA, "rem-b": cloudB}, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()

	runScheduledAndWait(t, sched, "task-a")
	seq, ok := sched.watcher.RootSequence(localRoot)
	if !ok {
		t.Fatal("root sequence missing")
	}
	writeLocalFile(t, localRoot, "docs/b.txt", "second")
	deadline := time.Now().Add(3 * time.Second)
	for {
		current, ok := sched.watcher.RootSequence(localRoot)
		if !ok {
			t.Fatal("root sequence disappeared")
		}
		if current != seq {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("local change did not advance the root sequence")
		}
		time.Sleep(10 * time.Millisecond)
	}

	runScheduledAndWait(t, sched, "task-b")
	runB := store.lastRun()
	if strings.Contains(runB.LocalScanReason, "复用同目录任务") {
		t.Fatalf("second task reused a stale snapshot: %q", runB.LocalScanReason)
	}
	if _, ok := cloudB.readFile("docs/b.txt"); !ok {
		t.Fatal("second target did not scan and upload docs/b.txt")
	}
}

func TestInitialLocalScanSnapshotNotSharedWithDifferentRules(t *testing.T) {
	localRoot := t.TempDir()
	writeLocalFile(t, localRoot, "docs/a.txt", "keep")
	writeLocalFile(t, localRoot, "docs/b.tmp", "ignore")
	store := newMockStateStore()
	cloudA := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	cloudB := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})
	store.addTask(snapshotTestTask("task-a", "rem-a", localRoot))

	sched := NewScheduler(store, routingOpener{"rem-a": cloudA, "rem-b": cloudB}, nil,
		WithTickInterval(time.Hour),
		WithWatcherConfig(WatcherConfig{DebounceWindow: time.Hour}),
	)
	if err := sched.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer sched.Stop()
	runScheduledAndWait(t, sched, "task-a")

	taskB := snapshotTestTask("task-b", "rem-b", localRoot)
	taskB.IgnoreRules = []string{"*.tmp"}
	store.addTask(taskB)
	if err := sched.ReloadTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	runScheduledAndWait(t, sched, "task-b")
	if got := store.lastRun().LocalScanReason; got == localSnapshotReuseReason {
		t.Fatalf("task with different rules reused the snapshot: %q", got)
	}
	if _, ok := cloudB.readFile("docs/a.txt"); !ok {
		t.Fatal("second target did not upload docs/a.txt")
	}
	if _, ok := cloudB.readFile("docs/b.tmp"); ok {
		t.Fatal("second target uploaded a file excluded by its own rules")
	}
}

func TestLocalSnapshotRulesHashOrderSensitive(t *testing.T) {
	if got, want := localSnapshotRulesHash(nil), localSnapshotRulesHash([]string{}); got != want {
		t.Fatalf("nil and empty rule hashes differ: %s / %s", got, want)
	}
	if localSnapshotRulesHash([]string{"a", "b"}) == localSnapshotRulesHash([]string{"b", "a"}) {
		t.Fatal("rule order must affect the snapshot key")
	}
}

func TestLocalSnapshotKeyIncludesDefaultIgnoreRules(t *testing.T) {
	spec := snapshotTestTask("task", "remote", t.TempDir())
	key := localSnapshotKeyForTask(spec, spec.LocalPath, 1, 2, FileSizeFilter{})
	want := localSnapshotRulesHash(append(DefaultIgnoreRules(), spec.IgnoreRules...))
	if key.rulesHash != want {
		t.Fatalf("rules hash = %s, want %s", key.rulesHash, want)
	}
}

func TestLocalPersistedEqualIgnoresSnapshotID(t *testing.T) {
	a := LocalEntry{RelPath: "a.txt", EntryType: EntryFile, Size: 1, ModTimeNs: 2, SnapshotID: "scan-a"}
	b := a
	b.SnapshotID = "scan-b"
	if !localPersistedEqual(a, b) {
		t.Fatal("snapshot provenance changed persisted equality")
	}
}
