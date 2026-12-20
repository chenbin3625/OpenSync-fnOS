package pan123

import (
	"container/list"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	defaultDirCacheMax     = 1024
	defaultPathCacheMax    = 8192
	defaultDLCacheCapacity = 2048
)

type dirListing struct {
	entries  []Entry
	byName   map[string]Entry
	expireAt time.Time
	orderEl  *list.Element
}

type dirFlight struct {
	done    chan struct{}
	entries []Entry
	err     error
}

// dirCache caches parentID -> directory children and cleanRelPath -> fileID
// within a client session to eliminate redundant listing calls during scans.
type dirCache struct {
	mu       sync.RWMutex
	rootFID  int64
	ttl      time.Duration
	maxDirs  int
	maxPaths int
	dirs     map[int64]*dirListing
	dirOrder *list.List
	pathFID  map[string]int64
	inFlight map[int64]*dirFlight
}

func newDirCache(rootFID int64, ttl time.Duration) *dirCache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &dirCache{
		rootFID:  rootFID,
		ttl:      ttl,
		maxDirs:  defaultDirCacheMax,
		maxPaths: defaultPathCacheMax,
		dirs:     make(map[int64]*dirListing),
		dirOrder: list.New(),
		pathFID:  map[string]int64{"": rootFID},
		inFlight: make(map[int64]*dirFlight),
	}
}

func cleanRelPath(rel string) string {
	rel = strings.Trim(path.Clean("/"+rel), "/")
	if rel == "." {
		return ""
	}
	return rel
}

func (dc *dirCache) removeDirLocked(parentFID int64) {
	if listing, ok := dc.dirs[parentFID]; ok {
		if listing.orderEl != nil {
			dc.dirOrder.Remove(listing.orderEl)
			listing.orderEl = nil
		}
		delete(dc.dirs, parentFID)
	}
}

func (dc *dirCache) evictDirsLocked(now time.Time) {
	limit := dc.maxDirs
	if limit <= 0 {
		limit = defaultDirCacheMax
	}
	if len(dc.dirs) < limit {
		return
	}
	for el := dc.dirOrder.Back(); el != nil && len(dc.dirs) >= limit; {
		prev := el.Prev()
		fid := el.Value.(int64)
		if listing, ok := dc.dirs[fid]; ok && now.After(listing.expireAt) {
			dc.removeDirLocked(fid)
		}
		el = prev
	}
	for len(dc.dirs) >= limit {
		tail := dc.dirOrder.Back()
		if tail == nil {
			break
		}
		dc.removeDirLocked(tail.Value.(int64))
	}
}

func (dc *dirCache) capPathFIDLocked() {
	limit := dc.maxPaths
	if limit <= 0 {
		limit = defaultPathCacheMax
	}
	if len(dc.pathFID) <= limit {
		return
	}
	dc.pathFID = map[string]int64{"": dc.rootFID}
}

func (dc *dirCache) getDir(parentFID int64) ([]Entry, bool) {
	dc.mu.RLock()
	listing, ok := dc.dirs[parentFID]
	dc.mu.RUnlock()
	if !ok || time.Now().After(listing.expireAt) {
		return nil, false
	}
	out := make([]Entry, len(listing.entries))
	copy(out, listing.entries)
	return out, true
}

func (dc *dirCache) getChild(parentFID int64, name string) (Entry, bool, bool) {
	dc.mu.RLock()
	listing, ok := dc.dirs[parentFID]
	dc.mu.RUnlock()
	if !ok || time.Now().After(listing.expireAt) {
		return Entry{}, false, false
	}
	e, found := listing.byName[name]
	return e, found, true
}

func (dc *dirCache) setDirLocked(parentFID int64, dirRel string, entries []Entry) {
	now := time.Now()
	copied := make([]Entry, len(entries))
	copy(copied, entries)
	byName := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	if _, exists := dc.dirs[parentFID]; exists {
		dc.removeDirLocked(parentFID)
	} else {
		dc.evictDirsLocked(now)
	}
	listing := &dirListing{
		entries:  copied,
		byName:   byName,
		expireAt: now.Add(dc.ttl),
	}
	listing.orderEl = dc.dirOrder.PushFront(parentFID)
	cleanDir := cleanRelPath(dirRel)

	dc.dirs[parentFID] = listing
	if dirRel != "\x00" {
		dc.pathFID[cleanDir] = parentFID
		for _, e := range entries {
			childRel := e.Name
			if cleanDir != "" {
				childRel = cleanDir + "/" + e.Name
			}
			dc.pathFID[childRel] = e.FID
		}
		dc.capPathFIDLocked()
	}
}

func (dc *dirCache) getPathFID(rel string) (int64, bool) {
	clean := cleanRelPath(rel)
	if clean == "" {
		return dc.rootFID, true
	}
	dc.mu.RLock()
	fid, ok := dc.pathFID[clean]
	dc.mu.RUnlock()
	return fid, ok
}

func (dc *dirCache) setPathFID(rel string, fid int64) {
	clean := cleanRelPath(rel)
	if clean == "" || fid <= 0 {
		return
	}
	dc.mu.Lock()
	dc.pathFID[clean] = fid
	dc.capPathFIDLocked()
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateDir(parentFID int64, relPrefix string) {
	cleanPrefix := cleanRelPath(relPrefix)
	dc.mu.Lock()
	dc.removeDirLocked(parentFID)
	delete(dc.inFlight, parentFID)
	if cleanPrefix == "" {
		dc.pathFID = map[string]int64{"": dc.rootFID}
	} else {
		prefixSlash := cleanPrefix + "/"
		for p, fid := range dc.pathFID {
			if p == cleanPrefix || strings.HasPrefix(p, prefixSlash) {
				delete(dc.pathFID, p)
				if p != cleanPrefix {
					dc.removeDirLocked(fid)
					delete(dc.inFlight, fid)
				}
			}
		}
	}
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateSubtree(parentFID int64, targetRel string) {
	dc.invalidateSubtrees(parentFID, []string{targetRel})
}

func (dc *dirCache) invalidateSubtrees(parentFID int64, targets []string) {
	dc.mu.Lock()
	dc.removeDirLocked(parentFID)
	delete(dc.inFlight, parentFID)
	for _, targetRel := range targets {
		cleanTarget := cleanRelPath(targetRel)
		if cleanTarget == "" {
			clear(dc.dirs)
			dc.dirOrder.Init()
			clear(dc.inFlight)
			dc.pathFID = map[string]int64{"": dc.rootFID}
			dc.mu.Unlock()
			return
		}
		prefixSlash := cleanTarget + "/"
		for p, fid := range dc.pathFID {
			if p == cleanTarget || strings.HasPrefix(p, prefixSlash) {
				delete(dc.pathFID, p)
				dc.removeDirLocked(fid)
				delete(dc.inFlight, fid)
			}
		}
	}
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateAll() {
	dc.mu.Lock()
	clear(dc.dirs)
	dc.dirOrder.Init()
	clear(dc.inFlight)
	dc.pathFID = map[string]int64{"": dc.rootFID}
	dc.mu.Unlock()
}
