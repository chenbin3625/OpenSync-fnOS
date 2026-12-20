package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// Bump when local scan semantics or DefaultIgnoreRules change so older
	// snapshots cannot be reused with different filtering behavior.
	localSnapshotScannerVersion uint32 = 2

	defaultLocalSnapshotTTL          = 30 * time.Minute
	defaultLocalSnapshotMaxSnapshots = 4
	defaultLocalSnapshotMaxEntries   = 200_000
	defaultLocalSnapshotMaxBytes     = 128 << 20

	localSnapshotReuseReason          = "复用同目录任务的扫描快照"
	persistedLocalSnapshotReuseReason = "复用持久化扫描快照，启动后将全量校验"
	persistedLocalSnapshotCheckReason = "持久化扫描快照需要启动后全量校验"
)

// localSnapshotEntryOverheadBytes is a conservative per-entry estimate for the
// LocalEntry struct and map bucket overhead. String payloads are added separately.
const localSnapshotEntryOverheadBytes int64 = 192

// localSnapshotKey identifies an immutable scan of one local tree with one set
// of scan-affecting inputs. Baseline-dependent hashes and task-specific
// prechecks are applied after the snapshot is cloned, never stored here.
type localSnapshotKey struct {
	scannerVersion uint32
	canonicalRoot  string
	rootDev        uint64
	rootIno        uint64
	rulesHash      string
	sizeFilter     FileSizeFilter
	normalizeNFC   bool
}

type localSnapshot struct {
	entries           map[string]LocalEntry
	report            LocalScanReport
	rootSeq           uint64
	createdAt         time.Time
	sizeBytes         int64
	needsVerification bool
}

type localSnapshotFlight struct {
	done     chan struct{}
	snapshot *localSnapshot
	err      error
}

type localSnapshotLoadFlight struct {
	done chan struct{}
	snap *localSnapshot
	ok   bool
	err  error
}

type localSnapshotPersistJob struct {
	record  LocalSnapshotRecord
	rootSeq uint64
	valid   func(uint64) bool
}

type localSnapshotPersistState struct {
	running          bool
	lastPersistedSeq uint64
	pending          *localSnapshotPersistJob
}

// localSnapshotCache shares completed raw local scans between tasks that target
// the same directory with identical scan inputs. Snapshots are immutable and
// always returned as clones.
type localSnapshotCache struct {
	mu           sync.Mutex
	snapshots    map[localSnapshotKey]*localSnapshot
	order        []localSnapshotKey
	inflight     map[localSnapshotKey]*localSnapshotFlight
	loadInflight map[localSnapshotKey]*localSnapshotLoadFlight
	persistState map[localSnapshotKey]*localSnapshotPersistState

	totalEntries int
	totalBytes   int64

	ttl          time.Duration
	maxSnapshots int
	maxEntries   int
	maxBytes     int64
	now          func() time.Time
	persist      LocalSnapshotStore
	persistWG    sync.WaitGroup
}

func newLocalSnapshotCache() *localSnapshotCache {
	return &localSnapshotCache{
		snapshots:    make(map[localSnapshotKey]*localSnapshot),
		inflight:     make(map[localSnapshotKey]*localSnapshotFlight),
		loadInflight: make(map[localSnapshotKey]*localSnapshotLoadFlight),
		persistState: make(map[localSnapshotKey]*localSnapshotPersistState),
		ttl:          defaultLocalSnapshotTTL,
		maxSnapshots: defaultLocalSnapshotMaxSnapshots,
		maxEntries:   defaultLocalSnapshotMaxEntries,
		maxBytes:     defaultLocalSnapshotMaxBytes,
		now:          time.Now,
	}
}

func localSnapshotRulesHash(rules []string) string {
	h := sha256.New()
	var size [8]byte
	for _, rule := range rules {
		binary.LittleEndian.PutUint64(size[:], uint64(len(rule)))
		_, _ = h.Write(size[:])
		_, _ = h.Write([]byte(rule))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (k localSnapshotKey) storeKey() string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d\x00%s\x00%d\x00%d\x00%s\x00%d\x00%d\x00%t",
		k.scannerVersion, k.canonicalRoot, k.rootDev, k.rootIno,
		k.rulesHash, k.sizeFilter.MinBytes, k.sizeFilter.MaxBytes, k.normalizeNFC,
	)
	return hex.EncodeToString(h.Sum(nil))
}

func localSnapshotKeyForTask(spec TaskSpec, rootPath string, rootDev, rootIno uint64, sizeFilter FileSizeFilter) localSnapshotKey {
	canonicalRoot := resolveCanonicalPath(rootPath)
	if canonicalRoot == "" {
		canonicalRoot = filepath.Clean(rootPath)
	}
	rules := append(DefaultIgnoreRules(), spec.IgnoreRules...)
	return localSnapshotKey{
		scannerVersion: localSnapshotScannerVersion,
		canonicalRoot:  canonicalRoot,
		rootDev:        rootDev,
		rootIno:        rootIno,
		rulesHash:      localSnapshotRulesHash(rules),
		sizeFilter:     sizeFilter,
		normalizeNFC:   spec.NormalizeNFC,
	}
}

type localScanReportPersisted struct {
	PermissionDeniedCount int                    `json:"permission_denied_count,omitempty"`
	PermissionDeniedPaths []string               `json:"permission_denied_paths,omitempty"`
	Denied                []permissionDeniedPath `json:"denied,omitempty"`
	Unsupported           []unsupportedPath      `json:"unsupported,omitempty"`
	DeniedOverflow        bool                   `json:"denied_overflow,omitempty"`
	UnsupportedOverflow   bool                   `json:"unsupported_overflow,omitempty"`
}

func (r LocalScanReport) marshalForSnapshot() ([]byte, error) {
	return json.Marshal(localScanReportPersisted{
		PermissionDeniedCount: r.PermissionDeniedCount,
		PermissionDeniedPaths: r.PermissionDeniedPaths,
		Denied:                r.denied,
		Unsupported:           r.unsupported,
		DeniedOverflow:        r.deniedOverflow,
		UnsupportedOverflow:   r.unsupportedOverflow,
	})
}

func localScanReportFromSnapshot(data []byte) (LocalScanReport, error) {
	if len(data) == 0 {
		return LocalScanReport{}, nil
	}
	var persisted localScanReportPersisted
	if err := json.Unmarshal(data, &persisted); err != nil {
		return LocalScanReport{}, err
	}
	report := LocalScanReport{
		PermissionDeniedCount: persisted.PermissionDeniedCount,
		PermissionDeniedPaths: persisted.PermissionDeniedPaths,
		denied:                persisted.Denied,
		unsupported:           persisted.Unsupported,
		deniedOverflow:        persisted.DeniedOverflow,
		unsupportedOverflow:   persisted.UnsupportedOverflow,
	}
	if len(report.denied) > 0 {
		report.seenDenied = make(map[string]struct{}, len(report.denied))
		for _, denied := range report.denied {
			report.seenDenied[denied.RelPath] = struct{}{}
		}
	}
	return report, nil
}

func snapshotPreservesPath(report LocalScanReport, relPath string) bool {
	for _, denied := range report.denied {
		if relPath == denied.RelPath || (denied.IsDir && strings.HasPrefix(relPath, denied.RelPath+"/")) {
			return true
		}
	}
	for _, unsupported := range report.unsupported {
		if relPath == unsupported.RelPath || strings.HasPrefix(relPath, unsupported.RelPath+"/") {
			return true
		}
	}
	return false
}

// persistedLocalSnapshotUsable prevents a restart snapshot from turning a
// baseline path that is absent from the snapshot into a remote deletion. A
// baseline row newer than the snapshot must itself be visible in the raw scan
// or covered by a permission/unsupported placeholder.
func persistedLocalSnapshotUsable(
	snap *localSnapshot,
	baseline map[string]BaselineEntry,
	ignore *IgnoreMatcher,
	now time.Time,
	lastSyncAt int64,
) bool {
	if snap == nil || snap.createdAt.IsZero() {
		return false
	}
	if snap.report.deniedOverflow || snap.report.unsupportedOverflow {
		return false
	}
	if defaultLocalSnapshotTTL > 0 && now.Sub(snap.createdAt) > defaultLocalSnapshotTTL {
		return false
	}
	if len(baseline) > 0 && lastSyncAt <= 0 {
		return false
	}
	if lastSyncAt > 0 && snap.createdAt.Unix() < lastSyncAt {
		return false
	}
	snapshotUnix := snap.createdAt.Unix()
	var exactPreserved, prefixPreserved map[string]struct{}
	if len(snap.report.denied) > 0 || len(snap.report.unsupported) > 0 {
		exactPreserved = make(map[string]struct{}, len(snap.report.denied)+len(snap.report.unsupported))
		for _, denied := range snap.report.denied {
			exactPreserved[denied.RelPath] = struct{}{}
			if denied.IsDir {
				if prefixPreserved == nil {
					prefixPreserved = make(map[string]struct{})
				}
				prefixPreserved[denied.RelPath] = struct{}{}
			}
		}
		for _, unsupported := range snap.report.unsupported {
			exactPreserved[unsupported.RelPath] = struct{}{}
			if prefixPreserved == nil {
				prefixPreserved = make(map[string]struct{})
			}
			prefixPreserved[unsupported.RelPath] = struct{}{}
		}
	}
	for relPath, base := range baseline {
		if base.SyncedAt <= snapshotUnix {
			continue
		}
		if ignore != nil && ignore.Match(relPath, base.EntryType == EntryDir) {
			continue
		}
		if _, ok := snap.entries[relPath]; ok {
			continue
		}
		if _, ok := exactPreserved[relPath]; ok {
			continue
		}
		if len(prefixPreserved) > 0 && hasDirInSet(relPath, prefixPreserved) {
			continue
		}
		return false
	}
	return true
}

func localSnapshotSize(entries map[string]LocalEntry, report LocalScanReport) int64 {
	total := localSnapshotReportSize(report)
	for key, entry := range entries {
		total += localSnapshotEntryOverheadBytes +
			int64(len(key)+len(entry.RelPath)+len(entry.RawRelPath)+len(entry.HashAlgo)+len(entry.Hash))
	}
	return total
}

func localSnapshotReportSize(report LocalScanReport) int64 {
	total := int64(0)
	for _, relPath := range report.PermissionDeniedPaths {
		total += 32 + int64(len(relPath))
	}
	for _, denied := range report.denied {
		total += 64 + int64(len(denied.RawRelPath)+len(denied.RelPath))
	}
	for _, unsupported := range report.unsupported {
		total += 64 + int64(len(unsupported.RawRelPath)+len(unsupported.RelPath))
	}
	return total
}

func (c *localSnapshotCache) clock() time.Time {
	if c.now == nil {
		return time.Now()
	}
	return c.now()
}

func (c *localSnapshotCache) usable(snap *localSnapshot, rootSeq uint64, valid func(uint64) bool, allowUnverified bool) bool {
	if snap == nil || snap.rootSeq != rootSeq {
		return false
	}
	if snap.needsVerification && !allowUnverified {
		return false
	}
	if c.ttl > 0 && c.clock().Sub(snap.createdAt) > c.ttl {
		return false
	}
	return valid == nil || valid(rootSeq)
}

func (c *localSnapshotCache) taskAcceptsSnapshot(
	snap *localSnapshot,
	allowUnverified bool,
	verifyUnverified func(*localSnapshot) bool,
) bool {
	if !snap.needsVerification {
		return true
	}
	if !allowUnverified {
		return false
	}
	return verifyUnverified == nil || verifyUnverified(snap)
}

func (c *localSnapshotCache) snapshot(key localSnapshotKey) *localSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshots[key]
}

func (c *localSnapshotCache) removeIfSame(key localSnapshotKey, snap *localSnapshot) {
	c.mu.Lock()
	if c.snapshots[key] == snap {
		c.removeLocked(key)
	}
	c.mu.Unlock()
}

func (c *localSnapshotCache) touch(key localSnapshotKey) {
	c.mu.Lock()
	c.touchLocked(key)
	c.mu.Unlock()
}

func (c *localSnapshotCache) has(key localSnapshotKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshots[key] != nil
}

func (c *localSnapshotCache) removeKey(key localSnapshotKey) {
	c.mu.Lock()
	c.removeLocked(key)
	c.mu.Unlock()
}

func (c *localSnapshotCache) seed(key localSnapshotKey, snap *localSnapshot, rootSeq uint64) bool {
	if snap == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.snapshots[key] != nil {
		return false
	}
	snap.rootSeq = rootSeq
	snap.sizeBytes = localSnapshotSize(snap.entries, snap.report)
	c.storeLocked(key, snap)
	return true
}

func (c *localSnapshotCache) loadPersisted(ctx context.Context, key localSnapshotKey) (*localSnapshot, bool, error) {
	if c.persist == nil {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	c.mu.Lock()
	if flight := c.loadInflight[key]; flight != nil {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-flight.done:
		}
		if flight.err != nil || !flight.ok || flight.snap == nil {
			return nil, flight.ok, flight.err
		}
		return &localSnapshot{
			entries:           maps.Clone(flight.snap.entries),
			report:            flight.snap.report.clone(),
			createdAt:         flight.snap.createdAt,
			needsVerification: flight.snap.needsVerification,
		}, true, nil
	}
	flight := &localSnapshotLoadFlight{done: make(chan struct{})}
	if c.loadInflight == nil {
		c.loadInflight = make(map[localSnapshotKey]*localSnapshotLoadFlight)
	}
	c.loadInflight[key] = flight
	c.mu.Unlock()

	snap, ok, err := c.loadPersistedDirect(ctx, key)

	c.mu.Lock()
	flight.snap = snap
	flight.ok = ok
	flight.err = err
	if c.loadInflight[key] == flight {
		delete(c.loadInflight, key)
	}
	close(flight.done)
	c.mu.Unlock()
	return snap, ok, err
}

func (c *localSnapshotCache) loadPersistedDirect(ctx context.Context, key localSnapshotKey) (*localSnapshot, bool, error) {
	if meta, ok := c.persist.(LocalSnapshotMetaStore); ok {
		createdAt, found, err := meta.LoadLocalSnapshotMeta(ctx, key.storeKey())
		if err != nil || !found {
			return nil, found, err
		}
		if c.ttl > 0 && c.clock().Sub(time.Unix(createdAt, 0)) > c.ttl {
			return nil, false, nil
		}
	}
	record, ok, err := c.persist.LoadLocalSnapshot(ctx, key.storeKey())
	if err != nil || !ok {
		return nil, ok, err
	}
	report, err := localScanReportFromSnapshot(record.ReportJSON)
	if err != nil {
		return nil, false, fmt.Errorf("decode local snapshot report: %w", err)
	}
	entries := make(map[string]LocalEntry, len(record.Entries))
	for _, entry := range record.Entries {
		entries[entry.RelPath] = entry
	}
	return &localSnapshot{
		entries:           entries,
		report:            report,
		createdAt:         time.Unix(record.CreatedAt, 0),
		needsVerification: true,
	}, true, nil
}

func (c *localSnapshotCache) persistSnapshotByKey(ctx context.Context, key localSnapshotKey, createdAt time.Time, valid func(uint64) bool) {
	if c.persist == nil {
		return
	}
	c.mu.Lock()
	snap := c.snapshots[key]
	c.mu.Unlock()
	if snap == nil {
		return
	}
	if valid != nil && !valid(snap.rootSeq) {
		return
	}
	c.persistSnapshot(ctx, key, snap, createdAt, valid)
}

func (c *localSnapshotCache) persistSnapshot(ctx context.Context, key localSnapshotKey, snap *localSnapshot, createdAt time.Time, valid func(uint64) bool) {
	if c.persist == nil || snap == nil {
		return
	}
	reportJSON, err := snap.report.marshalForSnapshot()
	if err != nil {
		slog.Warn("could not encode local snapshot report", "error", err)
		return
	}
	entries := make([]LocalEntry, 0, len(snap.entries))
	for _, entry := range snap.entries {
		entries = append(entries, entry)
	}
	job := &localSnapshotPersistJob{
		record: LocalSnapshotRecord{
			Key:        key.storeKey(),
			CreatedAt:  createdAt.Unix(),
			Entries:    entries,
			ReportJSON: reportJSON,
		},
		rootSeq: snap.rootSeq,
		valid:   valid,
	}
	ttl := c.ttl
	maxSnapshots := c.maxSnapshots
	baseCtx := context.WithoutCancel(ctx)

	c.mu.Lock()
	if c.persistState == nil {
		c.persistState = make(map[localSnapshotKey]*localSnapshotPersistState)
	}
	st := c.persistState[key]
	if st == nil {
		st = &localSnapshotPersistState{}
		c.persistState[key] = st
	}
	if st.lastPersistedSeq >= job.rootSeq && st.lastPersistedSeq != 0 {
		c.mu.Unlock()
		return
	}
	if st.pending != nil && st.pending.rootSeq >= job.rootSeq && st.pending.rootSeq != 0 {
		c.mu.Unlock()
		return
	}
	st.pending = job
	if st.running {
		c.mu.Unlock()
		return
	}
	st.running = true
	c.persistWG.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.persistWG.Done()
		for {
			c.mu.Lock()
			cur := st.pending
			st.pending = nil
			if cur == nil {
				st.running = false
				c.mu.Unlock()
				return
			}
			c.mu.Unlock()

			if cur.valid != nil && !cur.valid(cur.rootSeq) {
				continue
			}
			persistCtx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
			if err := c.persist.SaveLocalSnapshot(persistCtx, cur.record); err != nil {
				slog.Warn("could not persist local snapshot", "error", err)
			} else {
				c.mu.Lock()
				if cur.rootSeq > st.lastPersistedSeq {
					st.lastPersistedSeq = cur.rootSeq
				}
				c.mu.Unlock()
			}
			before := int64(0)
			if ttl > 0 {
				before = c.clock().Add(-ttl).Unix()
			}
			if err := c.persist.PruneLocalSnapshots(persistCtx, before, maxSnapshots); err != nil {
				slog.Warn("could not prune local snapshots", "error", err)
			}
			cancel()
		}
	}()
}

// Close waits for background persistence writes to finish.
func (c *localSnapshotCache) Close() {
	if c == nil {
		return
	}
	c.persistWG.Wait()
}

func (c *localSnapshotCache) removeLocked(key localSnapshotKey) {
	snap := c.snapshots[key]
	if snap == nil {
		return
	}
	delete(c.snapshots, key)
	c.totalEntries -= len(snap.entries)
	c.totalBytes -= snap.sizeBytes
	for i, existing := range c.order {
		if existing == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}

func (c *localSnapshotCache) touchLocked(key localSnapshotKey) {
	snap := c.snapshots[key]
	if snap == nil {
		return
	}
	for i, existing := range c.order {
		if existing != key {
			continue
		}
		copy(c.order[i:], c.order[i+1:])
		c.order[len(c.order)-1] = key
		return
	}
	c.order = append(c.order, key)
}

func (c *localSnapshotCache) storeLocked(key localSnapshotKey, snap *localSnapshot) {
	c.removeLocked(key)
	c.snapshots[key] = snap
	c.order = append(c.order, key)
	c.totalEntries += len(snap.entries)
	c.totalBytes += snap.sizeBytes
	c.pruneLocked()
}

func (c *localSnapshotCache) pruneLocked() {
	now := c.clock()
	if c.ttl > 0 {
		for key, snap := range c.snapshots {
			if now.Sub(snap.createdAt) > c.ttl {
				c.removeLocked(key)
			}
		}
	}
	for len(c.snapshots) > 0 && len(c.order) > 0 &&
		((c.maxSnapshots > 0 && len(c.snapshots) > c.maxSnapshots) ||
			(c.maxEntries > 0 && c.totalEntries > c.maxEntries) ||
			(c.maxBytes > 0 && c.totalBytes > c.maxBytes)) {
		c.removeLocked(c.order[0])
	}
}

func (c *localSnapshotCache) publishableSnapshot(
	entries map[string]LocalEntry,
	report LocalScanReport,
	rootSeq uint64,
	valid func(uint64) bool,
) *localSnapshot {
	if valid != nil && !valid(rootSeq) {
		return nil
	}
	if report.deniedOverflow || report.unsupportedOverflow {
		return nil
	}
	if c.maxEntries > 0 && len(entries) > c.maxEntries {
		return nil
	}
	sizeBytes := localSnapshotSize(entries, report)
	if c.maxBytes > 0 && sizeBytes > c.maxBytes {
		return nil
	}
	snap := &localSnapshot{
		entries:   maps.Clone(entries),
		report:    report.clone(),
		rootSeq:   rootSeq,
		createdAt: c.clock(),
		sizeBytes: sizeBytes,
	}
	if valid != nil && !valid(rootSeq) {
		return nil
	}
	return snap
}

func (c *localSnapshotCache) scanAndPublish(
	key localSnapshotKey,
	rootSeq uint64,
	valid func(uint64) bool,
	scan func() (map[string]LocalEntry, LocalScanReport, error),
) (map[string]LocalEntry, LocalScanReport, bool, error) {
	entries, report, err := scan()
	if err != nil {
		return entries, report, false, err
	}
	if snap := c.publishableSnapshot(entries, report, rootSeq, valid); snap != nil {
		c.mu.Lock()
		c.storeLocked(key, snap)
		c.mu.Unlock()
	}
	return entries, report, false, nil
}

// acquire returns a private clone of a completed scan when one is still valid.
// The first caller performs the scan and receives its original map; the cache
// keeps a separate clone so later task views cannot mutate the shared snapshot.
func (c *localSnapshotCache) acquire(
	ctx context.Context,
	key localSnapshotKey,
	rootSeq uint64,
	valid func(uint64) bool,
	scan func() (map[string]LocalEntry, LocalScanReport, error),
) (map[string]LocalEntry, LocalScanReport, bool, error) {
	entries, report, reused, _, err := c.acquireWithPolicy(ctx, key, rootSeq, valid, true, nil, scan)
	return entries, report, reused, err
}

// acquireWithPolicy is acquire with control over whether a snapshot restored
// from a previous process may be used. Restored snapshots are safe only for
// upload-only tasks because stale entries cannot make the engine overwrite a
// local file; bidirectional and download tasks must rescan the live tree.
func (c *localSnapshotCache) acquireWithPolicy(
	ctx context.Context,
	key localSnapshotKey,
	rootSeq uint64,
	valid func(uint64) bool,
	allowUnverified bool,
	verifyUnverified func(*localSnapshot) bool,
	scan func() (map[string]LocalEntry, LocalScanReport, error),
) (map[string]LocalEntry, LocalScanReport, bool, bool, error) {
	if c == nil {
		entries, report, err := scan()
		return entries, report, false, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, LocalScanReport{}, false, false, err
	}

	trySnapshot := func(snap *localSnapshot) (entries map[string]LocalEntry, report LocalScanReport, reused, globalValid bool) {
		if !c.usable(snap, rootSeq, valid, true) {
			return nil, LocalScanReport{}, false, false
		}
		if !c.taskAcceptsSnapshot(snap, allowUnverified, verifyUnverified) {
			// Globally valid snapshot rejected only by this task's policy: do NOT evict it.
			return nil, LocalScanReport{}, false, true
		}
		cloned := maps.Clone(snap.entries)
		if !c.usable(snap, rootSeq, valid, allowUnverified) {
			return nil, LocalScanReport{}, false, false
		}
		c.touch(key)
		return cloned, snap.report.clone(), true, true
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, LocalScanReport{}, false, false, err
		}

		c.mu.Lock()
		if snap := c.snapshots[key]; snap != nil {
			c.mu.Unlock()
			entries, report, reused, globalValid := trySnapshot(snap)
			if reused {
				return entries, report, true, snap.needsVerification, nil
			}
			if globalValid {
				// Rejected by task-specific policy only; scan independently without evicting shared snapshot.
				entries, report, reused, err := c.scanAndPublish(key, rootSeq, valid, scan)
				return entries, report, reused, false, err
			}
			c.removeIfSame(key, snap)
			continue
		}
		if flight := c.inflight[key]; flight != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, LocalScanReport{}, false, false, ctx.Err()
			case <-flight.done:
			}
			if flight.err == nil && flight.snapshot != nil {
				entries, report, reused, globalValid := trySnapshot(flight.snapshot)
				if reused {
					return entries, report, true, flight.snapshot.needsVerification, nil
				}
				if globalValid {
					entries, report, reused, err := c.scanAndPublish(key, rootSeq, valid, scan)
					return entries, report, reused, false, err
				}
			}
			// Loop back so only one waiter claims the retry flight instead of thundering-herding.
			continue
		}

		flight := &localSnapshotFlight{done: make(chan struct{})}
		c.inflight[key] = flight
		c.mu.Unlock()

		entries, report, err := scan()
		var snap *localSnapshot
		if err == nil {
			snap = c.publishableSnapshot(entries, report, rootSeq, valid)
		}

		c.mu.Lock()
		flight.snapshot = snap
		flight.err = err
		delete(c.inflight, key)
		if snap != nil {
			c.storeLocked(key, snap)
		}
		close(flight.done)
		c.mu.Unlock()
		return entries, report, false, false, err
	}
}
