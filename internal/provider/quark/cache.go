package quark

import (
	"container/list"
	"strings"
	"sync"
	"time"
)

// PathFIDCache is a thread-safe LRU cache mapping normalized relative paths to Quark/UC FIDs.
type PathFIDCache struct {
	mu       sync.Mutex
	rootFID  string
	capacity int
	ll       *list.List
	items    map[string]*list.Element
}

type cacheEntry struct {
	key string
	fid string
}

// NewPathFIDCache creates a bounded LRU cache for path -> fid mappings rooted at RootFID ("0").
func NewPathFIDCache(capacity int) *PathFIDCache {
	return newPathFIDCacheWithRoot(capacity, RootFID)
}

func newPathFIDCacheWithRoot(capacity int, rootFID string) *PathFIDCache {
	if capacity <= 0 {
		capacity = defaultCacheCapacity
	}
	rootFID = strings.TrimSpace(rootFID)
	if rootFID == "" {
		rootFID = RootFID
	}
	return &PathFIDCache{
		rootFID:  rootFID,
		capacity: capacity,
		ll:       list.New(),
		items:    make(map[string]*list.Element, min(capacity, 256)),
	}
}

// Get looks up a normalized path in the LRU cache.
func (c *PathFIDCache) Get(relPath string) (string, bool) {
	norm := normalizePath(relPath)
	if norm == "" {
		if c.rootFID != "" {
			return c.rootFID, true
		}
		return RootFID, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[norm]
	if !ok {
		return "", false
	}
	c.ll.MoveToFront(el)
	return el.Value.(*cacheEntry).fid, true
}

// Put inserts or refreshes a path -> fid mapping, evicting the least recently used entry if full.
func (c *PathFIDCache) Put(relPath, fid string) {
	norm := normalizePath(relPath)
	if norm == "" || fid == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[norm]; ok {
		el.Value.(*cacheEntry).fid = fid
		c.ll.MoveToFront(el)
		return
	}
	el := c.ll.PushFront(&cacheEntry{key: norm, fid: fid})
	c.items[norm] = el
	if c.ll.Len() > c.capacity {
		tail := c.ll.Back()
		if tail != nil {
			c.ll.Remove(tail)
			delete(c.items, tail.Value.(*cacheEntry).key)
		}
	}
}

// Delete removes a single path from the cache.
func (c *PathFIDCache) Delete(relPath string) {
	norm := normalizePath(relPath)
	if norm == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[norm]; ok {
		c.ll.Remove(el)
		delete(c.items, norm)
	}
}

// DeletePrefix removes the path and all cached descendants under it.
func (c *PathFIDCache) DeletePrefix(relPath string) {
	norm := normalizePath(relPath)
	c.mu.Lock()
	defer c.mu.Unlock()
	if norm == "" {
		c.ll.Init()
		clear(c.items)
		return
	}
	prefix := norm + "/"
	for k, el := range c.items {
		if k == norm || strings.HasPrefix(k, prefix) {
			c.ll.Remove(el)
			delete(c.items, k)
		}
	}
}

func (c *PathFIDCache) DeleteFID(fid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var prefixes []string
	for name, element := range c.items {
		if element.Value.(*cacheEntry).fid == fid {
			prefixes = append(prefixes, name)
		}
	}
	for name, element := range c.items {
		for _, prefix := range prefixes {
			if name == prefix || strings.HasPrefix(name, prefix+"/") {
				c.ll.Remove(element)
				delete(c.items, name)
				break
			}
		}
	}
}

// Warm pre-populates the cache from known path -> fid mappings (e.g. from tree_remote).
func (c *PathFIDCache) Warm(mappings map[string]string) {
	for p, fid := range mappings {
		c.Put(p, fid)
	}
}

// Len returns the current number of cached entries.
func (c *PathFIDCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// --- Short-term directory listing TTL cache with singleflight deduplication ---

type dirListing struct {
	items    []FileItem
	byName   map[string]FileItem
	expireAt time.Time
}

type dirFlight struct {
	done  chan struct{}
	items []FileItem
	err   error
}

type dirFlightKey struct {
	fid        string
	fresh      bool
	generation uint64
}

type dirListCache struct {
	mu         sync.RWMutex
	ttl        time.Duration
	dirs       map[string]*dirListing
	inFlight   map[dirFlightKey]*dirFlight
	generation uint64
}

func newDirListCache(ttl time.Duration) *dirListCache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &dirListCache{
		ttl:      ttl,
		dirs:     make(map[string]*dirListing),
		inFlight: make(map[dirFlightKey]*dirFlight),
	}
}

func (dc *dirListCache) get(pdirFID string, snapshot bool) ([]FileItem, bool) {
	dc.mu.RLock()
	defer dc.mu.RUnlock()
	listing, ok := dc.dirs[pdirFID]
	if !ok || (!snapshot && time.Now().After(listing.expireAt)) {
		return nil, false
	}
	out := make([]FileItem, len(listing.items))
	copy(out, listing.items)
	return out, true
}

func (dc *dirListCache) upsert(parentFID string, item FileItem) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	dc.generation++
	listing, exists := dc.dirs[parentFID]
	if !exists {
		return
	}
	for index, previous := range listing.items {
		if previous.FID == item.FID || previous.FileName == item.FileName {
			delete(listing.byName, previous.FileName)
			listing.items[index] = item
			listing.byName[item.FileName] = item
			return
		}
	}
	listing.items = append(listing.items, item)
	listing.byName[item.FileName] = item
}

func (dc *dirListCache) rename(fid, name string) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	dc.generation++
	for parentFID, listing := range dc.dirs {
		for index, item := range listing.items {
			if item.FID != fid {
				continue
			}
			if other, exists := listing.byName[name]; exists && other.FID != fid {
				delete(dc.dirs, parentFID)
				break
			}
			delete(listing.byName, item.FileName)
			item.FileName = name
			listing.items[index] = item
			listing.byName[name] = item
		}
	}
}

func (dc *dirListCache) remove(fids []string) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	dc.generation++
	removed := make(map[string]bool, len(fids))
	for _, fid := range fids {
		removed[fid] = true
	}
	for _, listing := range dc.dirs {
		kept := listing.items[:0]
		for _, item := range listing.items {
			if removed[item.FID] {
				delete(listing.byName, item.FileName)
			} else {
				kept = append(kept, item)
			}
		}
		listing.items = kept
	}
	for fid := range removed {
		delete(dc.dirs, fid)
	}
}

func (dc *dirListCache) move(fids []string, parentFID string) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	dc.generation++
	moved := make(map[string]FileItem, len(fids))
	for _, fid := range fids {
		moved[fid] = FileItem{}
	}
	for _, listing := range dc.dirs {
		kept := listing.items[:0]
		for _, item := range listing.items {
			if _, exists := moved[item.FID]; exists {
				moved[item.FID] = item
				delete(listing.byName, item.FileName)
			} else {
				kept = append(kept, item)
			}
		}
		listing.items = kept
	}
	if destination, exists := dc.dirs[parentFID]; exists {
		for _, item := range moved {
			if item.FID == "" {
				delete(dc.dirs, parentFID)
				return
			}
			if _, collision := destination.byName[item.FileName]; collision {
				delete(dc.dirs, parentFID)
				return
			}
			item.PdirFID = parentFID
			destination.items = append(destination.items, item)
			destination.byName[item.FileName] = item
		}
	}
}

func (dc *dirListCache) getChild(pdirFID, name string, snapshot bool) (FileItem, bool, bool) {
	dc.mu.RLock()
	listing, ok := dc.dirs[pdirFID]
	if !ok || (!snapshot && time.Now().After(listing.expireAt)) {
		dc.mu.RUnlock()
		return FileItem{}, false, false
	}
	item, found := listing.byName[name]
	dc.mu.RUnlock()
	return item, found, true
}

func (dc *dirListCache) set(pdirFID string, items []FileItem, generation uint64) {
	copied := make([]FileItem, len(items))
	copy(copied, items)
	byName := make(map[string]FileItem, len(items))
	for _, it := range items {
		byName[it.FileName] = it
	}
	listing := &dirListing{
		items:    copied,
		byName:   byName,
		expireAt: time.Now().Add(dc.ttl),
	}
	dc.mu.Lock()
	if dc.generation == generation {
		dc.dirs[pdirFID] = listing
	}
	dc.mu.Unlock()
}

func (dc *dirListCache) invalidate(pdirFID string) {
	if pdirFID == "" {
		return
	}
	dc.mu.Lock()
	dc.generation++
	delete(dc.dirs, pdirFID)
	dc.mu.Unlock()
}

func (dc *dirListCache) invalidateAll() {
	dc.mu.Lock()
	dc.generation++
	clear(dc.dirs)
	dc.mu.Unlock()
}
