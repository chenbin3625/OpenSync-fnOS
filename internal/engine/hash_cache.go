package engine

import (
	"context"
	"encoding/hex"
	"hash"
	"os"
	"sync"
	"sync/atomic"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// defaultLocalHashCacheEntries bounds the shared local hash cache (~150 B per entry).
const defaultLocalHashCacheEntries = 50000

// localHashKey identifies one version of a local file's content for one hash
// algorithm. On Linux, ctime also invalidates a cached hash when a writer
// restores the original mtime after replacing the content.
type localHashKey struct {
	dev, ino uint64
	size     int64
	mtimeNs  int64
	ctimeNs  int64
	algo     provider.HashAlgo
}

func localHashKeyFromInfo(fi os.FileInfo, algo provider.HashAlgo) (localHashKey, bool) {
	if fi == nil || !fi.Mode().IsRegular() || !isSupportedHashAlgo(algo) {
		return localHashKey{}, false
	}
	dev, ino := extractDevIno(fi)
	if ino == 0 {
		// Without a stable inode the tuple could alias unrelated files.
		return localHashKey{}, false
	}
	return localHashKey{
		dev: dev, ino: ino, size: fi.Size(), mtimeNs: fi.ModTime().UnixNano(),
		ctimeNs: localChangeTimeNs(fi), algo: algo,
	}, true
}

type localHashFlight struct {
	done chan struct{}
	sum  string
	ok   bool
	// upload marks a hash computed by an upload stream. Its pace follows the network,
	// so scan-time callers hash on their own instead of waiting for it.
	upload bool
}

// LocalHashCache shares local content hashes between tasks that sync the same
// local tree to different remotes, so each file version is read and hashed once per
// algorithm no matter how many upload_only targets it has. Concurrent requests for the
// same key wait on a single in-flight computation.
type LocalHashCache struct {
	mu           sync.Mutex
	max          int
	entries      map[localHashKey]string
	order        []localHashKey // FIFO eviction ring
	next         int
	inflight     map[localHashKey]*localHashFlight
	scanInflight map[localHashKey]*localHashFlight // deduplicates scan-time callers while an upload flight is running

	passes atomic.Int64 // local file content reads performed for hashing
}

// NewLocalHashCache creates a cache holding at most maxEntries hashes (<=0 uses the default).
func NewLocalHashCache(maxEntries int) *LocalHashCache {
	if maxEntries <= 0 {
		maxEntries = defaultLocalHashCacheEntries
	}
	return &LocalHashCache{
		max:          maxEntries,
		entries:      make(map[localHashKey]string),
		inflight:     make(map[localHashKey]*localHashFlight),
		scanInflight: make(map[localHashKey]*localHashFlight),
	}
}

// Passes returns how many times file content was read to compute hashes through the
// cache. An upload stream that computes several algorithms counts once.
func (c *LocalHashCache) Passes() int64 {
	if c == nil {
		return 0
	}
	return c.passes.Load()
}

func (c *LocalHashCache) lookup(key localHashKey) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sum, ok := c.entries[key]
	return sum, ok
}

func (c *LocalHashCache) store(key localHashKey, sum string) {
	if c == nil || sum == "" {
		return
	}
	c.mu.Lock()
	c.storeLocked(key, sum)
	c.mu.Unlock()
}

func (c *LocalHashCache) storeLocked(key localHashKey, sum string) {
	if _, exists := c.entries[key]; exists {
		c.entries[key] = sum
		return
	}
	if len(c.order) < c.max {
		c.order = append(c.order, key)
	} else {
		delete(c.entries, c.order[c.next])
		c.order[c.next] = key
		c.next = (c.next + 1) % c.max
	}
	c.entries[key] = sum
}

// claim registers the caller as the one computing key. It returns the cached sum when
// already known, or claimed=false when another caller is computing it right now.
func (c *LocalHashCache) claim(key localHashKey, upload bool) (cached string, hit bool, flight *localHashFlight, claimed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if sum, ok := c.entries[key]; ok {
		return sum, true, nil, false
	}
	if f, busy := c.inflight[key]; busy {
		return "", false, f, false
	}
	f := &localHashFlight{done: make(chan struct{}), upload: upload}
	c.inflight[key] = f
	return "", false, f, true
}

type claimedHash struct {
	key    localHashKey
	flight *localHashFlight
}

// claimSiblings claims the sibling algorithms (other than primary) whose hash for fi is
// neither cached nor being computed, so the caller computes them in the same read.
func (c *LocalHashCache) claimSiblings(fi os.FileInfo, primary provider.HashAlgo, algos []provider.HashAlgo) []claimedHash {
	var out []claimedHash
	for _, algo := range algos {
		if algo == primary || newContentHasher(algo) == nil {
			continue
		}
		key, ok := localHashKeyFromInfo(fi, algo)
		if !ok {
			continue
		}
		if _, hit, flight, claimed := c.claim(key, false); !hit && claimed {
			out = append(out, claimedHash{key: key, flight: flight})
		}
	}
	return out
}

func (c *LocalHashCache) finish(key localHashKey, f *localHashFlight, sum string, ok bool) {
	c.mu.Lock()
	if ok && sum != "" {
		c.storeLocked(key, sum)
	}
	if c.inflight[key] == f {
		delete(c.inflight, key)
	}
	c.mu.Unlock()
	f.sum, f.ok = sum, ok && sum != ""
	close(f.done)
}

// compute returns the hash for key, running fn at most once across concurrent callers.
// Scan-time callers do not wait behind a network-paced upload flight, and concurrent
// scan-time callers arriving during an upload flight are deduplicated via scanInflight.
// fn reports ok=false when the file changed while hashing; such results are not cached.
func (c *LocalHashCache) compute(ctx context.Context, key localHashKey, fn func() (string, bool, error)) (string, bool, error) {
	for {
		cached, hit, flight, claimed := c.claim(key, false)
		if hit {
			return cached, true, nil
		}
		if claimed {
			c.passes.Add(1)
			sum, ok, err := fn()
			c.finish(key, flight, sum, ok && err == nil)
			return sum, ok, err
		}
		if flight.upload {
			c.mu.Lock()
			if sum, ok := c.entries[key]; ok {
				c.mu.Unlock()
				return sum, true, nil
			}
			if sf, busy := c.scanInflight[key]; busy {
				c.mu.Unlock()
				select {
				case <-ctx.Done():
					return "", false, ctx.Err()
				case <-sf.done:
				}
				if sf.ok {
					return sf.sum, true, nil
				}
				continue
			}
			sf := &localHashFlight{done: make(chan struct{})}
			c.scanInflight[key] = sf
			c.mu.Unlock()

			c.passes.Add(1)
			sum, ok, err := fn()
			good := ok && err == nil && sum != ""
			c.mu.Lock()
			if good {
				c.storeLocked(key, sum)
			}
			if c.scanInflight[key] == sf {
				delete(c.scanInflight, key)
			}
			c.mu.Unlock()
			sf.sum, sf.ok = sum, good
			close(sf.done)
			return sum, ok, err
		}
		select {
		case <-ctx.Done():
			return "", false, ctx.Err()
		case <-flight.done:
		}
		if flight.ok {
			return flight.sum, true, nil
		}
		// The other computation failed (file changed, permission, cancel); try ourselves.
	}
}

type localHashCacheCtxKey struct{}

type siblingHashAlgosCtxKey struct{}

// withSiblingHashAlgos records the hash algorithms preferred by other upload_only
// targets of the same local tree, so an upload stream can compute them in one read.
func withSiblingHashAlgos(ctx context.Context, algos []provider.HashAlgo) context.Context {
	if len(algos) == 0 {
		return ctx
	}
	return context.WithValue(ctx, siblingHashAlgosCtxKey{}, algos)
}

func siblingHashAlgosFrom(ctx context.Context) []provider.HashAlgo {
	if ctx == nil {
		return nil
	}
	algos, _ := ctx.Value(siblingHashAlgosCtxKey{}).([]provider.HashAlgo)
	return algos
}

// withLocalHashCache attaches the shared cache to a sync run so scanning, cross-side
// verification, and uploads reuse hashes computed by sibling tasks.
func withLocalHashCache(ctx context.Context, cache *LocalHashCache) context.Context {
	if cache == nil {
		return ctx
	}
	return context.WithValue(ctx, localHashCacheCtxKey{}, cache)
}

func localHashCacheFrom(ctx context.Context) *LocalHashCache {
	if ctx == nil {
		return nil
	}
	cache, _ := ctx.Value(localHashCacheCtxKey{}).(*LocalHashCache)
	return cache
}

// multiHasher feeds one byte stream into several hashers so a single upload read can
// produce the hashes every sibling target needs.
type multiHasher struct {
	hs []hash.Hash
}

func (m *multiHasher) Write(p []byte) (int, error) {
	for _, h := range m.hs {
		_, _ = h.Write(p)
	}
	return len(p), nil
}

func (m *multiHasher) Sum(b []byte) []byte {
	for _, h := range m.hs {
		b = h.Sum(b)
	}
	return b
}

func (m *multiHasher) Reset() {
	for _, h := range m.hs {
		h.Reset()
	}
}

func (m *multiHasher) Size() int {
	n := 0
	for _, h := range m.hs {
		n += h.Size()
	}
	return n
}

func (m *multiHasher) BlockSize() int {
	if len(m.hs) == 0 {
		return 1
	}
	return m.hs[0].BlockSize()
}

// split cuts a concatenated Sum back into per-hasher hex digests.
func (m *multiHasher) split(sum []byte) []string {
	if len(sum) != m.Size() {
		return nil
	}
	out := make([]string, len(m.hs))
	off := 0
	for i, h := range m.hs {
		out[i] = hex.EncodeToString(sum[off : off+h.Size()])
		off += h.Size()
	}
	return out
}

// uploadHashPlan describes which hashes an upload stream computes and which it reuses.
type uploadHashPlan struct {
	ctx     context.Context
	cache   *LocalHashCache
	primary provider.HashAlgo
	// primarySum is set when the primary hash was already known before reading.
	primarySum string
	// waitPrimary is another caller's in-flight computation of the primary hash.
	waitPrimary *localHashFlight
	algos       []provider.HashAlgo
	keys        []localHashKey
	flights     []*localHashFlight // non-nil when this upload claimed the key
	hasher      *multiHasher
	finished    bool
}

// planUploadHashes decides, for the file described by fi, which content hashes the
// upload stream should compute: the task's primary algorithm plus algorithms sibling
// targets on the same local tree use, skipping any already cached or being computed.
func planUploadHashes(ctx context.Context, fi os.FileInfo, primary provider.HashAlgo, shared []provider.HashAlgo) *uploadHashPlan {
	plan := &uploadHashPlan{ctx: ctx, cache: localHashCacheFrom(ctx), primary: primary}
	planAlgo := func(algo provider.HashAlgo, isPrimary bool) {
		if newContentHasher(algo) == nil {
			return
		}
		if plan.cache == nil {
			if isPrimary {
				plan.algos = append(plan.algos, algo)
				plan.keys = append(plan.keys, localHashKey{})
				plan.flights = append(plan.flights, nil)
			}
			return
		}
		key, ok := localHashKeyFromInfo(fi, algo)
		if !ok {
			if isPrimary {
				plan.algos = append(plan.algos, algo)
				plan.keys = append(plan.keys, localHashKey{})
				plan.flights = append(plan.flights, nil)
			}
			return
		}
		cached, hit, flight, claimed := plan.cache.claim(key, true)
		switch {
		case hit:
			if isPrimary {
				plan.primarySum = cached
			}
		case claimed:
			plan.algos = append(plan.algos, algo)
			plan.keys = append(plan.keys, key)
			plan.flights = append(plan.flights, flight)
		default:
			// A sibling is hashing this version right now; reuse its result after upload
			// instead of hashing the same bytes twice.
			if isPrimary {
				plan.waitPrimary = flight
			}
		}
	}
	if len(shared) == 0 {
		planAlgo(primary, true)
	} else {
		seen := make(map[provider.HashAlgo]bool, len(shared)+1)
		if newContentHasher(primary) != nil {
			seen[primary] = true
			planAlgo(primary, true)
		}
		for _, algo := range shared {
			if seen[algo] || newContentHasher(algo) == nil {
				continue
			}
			seen[algo] = true
			planAlgo(algo, false)
		}
	}
	if len(plan.algos) > 0 {
		hs := make([]hash.Hash, len(plan.algos))
		for i, algo := range plan.algos {
			hs[i] = newContentHasher(algo)
		}
		plan.hasher = &multiHasher{hs: hs}
	}
	return plan
}

// finish publishes computed sums (sum is the tee's concatenated digest, nil when the
// stream was invalidated or the upload failed) and returns the primary hex digest.
func (p *uploadHashPlan) finish(sum []byte) string {
	return p.finishWithPrimary(sum, "")
}

func (p *uploadHashPlan) finishWithPrimary(sum []byte, recordedPrimary string) string {
	if p == nil || p.finished {
		return ""
	}
	p.finished = true
	var parts []string
	if p.hasher != nil && len(sum) > 0 {
		parts = p.hasher.split(sum)
		if parts != nil && p.cache != nil {
			p.cache.passes.Add(1)
		}
	}
	primarySum := p.primarySum
	for i, algo := range p.algos {
		hexSum := ""
		if parts != nil {
			hexSum = parts[i]
		} else if algo == p.primary && recordedPrimary != "" {
			hexSum = recordedPrimary
		}
		if algo == p.primary && hexSum != "" {
			primarySum = hexSum
		}
		if p.flights[i] != nil {
			p.cache.finish(p.keys[i], p.flights[i], hexSum, hexSum != "")
		}
	}
	if primarySum == "" && recordedPrimary != "" {
		primarySum = recordedPrimary
	}
	if primarySum == "" && p.waitPrimary != nil && sum != nil {
		// A scan-time hash runs at disk speed, so wait for it; a sibling upload's hash
		// follows its network speed, so only take it if it already finished.
		if p.waitPrimary.upload {
			select {
			case <-p.waitPrimary.done:
				if p.waitPrimary.ok {
					primarySum = p.waitPrimary.sum
				}
			default:
			}
		} else {
			var cancelled <-chan struct{}
			if p.ctx != nil {
				cancelled = p.ctx.Done()
			}
			select {
			case <-p.waitPrimary.done:
				if p.waitPrimary.ok {
					primarySum = p.waitPrimary.sum
				}
			case <-cancelled:
			}
		}
	}
	return primarySum
}
