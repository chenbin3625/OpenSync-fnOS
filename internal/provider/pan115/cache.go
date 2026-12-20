package pan115

import (
	"container/list"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	defaultDirCacheMax  = 1024
	defaultPathCacheMax = 8192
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

// dirCache caches parentFID -> children and cleanRelPath -> FID within a client
// session to eliminate redundant listing calls during directory walks.
type dirCache struct {
	mu       sync.RWMutex
	rootFID  string
	ttl      time.Duration
	maxDirs  int
	maxPaths int
	dirs     map[string]*dirListing
	dirOrder *list.List
	pathFID  map[string]string
	inFlight map[string]*dirFlight
}

func newDirCache(rootFID string, ttl time.Duration) *dirCache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &dirCache{
		rootFID:  rootFID,
		ttl:      ttl,
		maxDirs:  defaultDirCacheMax,
		maxPaths: defaultPathCacheMax,
		dirs:     make(map[string]*dirListing),
		dirOrder: list.New(),
		pathFID:  map[string]string{"": rootFID},
		inFlight: make(map[string]*dirFlight),
	}
}

func cleanRelPath(rel string) string {
	rel = strings.Trim(path.Clean("/"+rel), "/")
	if rel == "." {
		return ""
	}
	return rel
}

func parentRelPath(clean string) string {
	idx := strings.LastIndexByte(clean, '/')
	if idx < 0 {
		return ""
	}
	return clean[:idx]
}

func (dc *dirCache) removeDirLocked(parentFID string) {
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
		fid := el.Value.(string)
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
		dc.removeDirLocked(tail.Value.(string))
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
	dc.pathFID = map[string]string{"": dc.rootFID}
}

func (dc *dirCache) getDir(parentFID string) ([]Entry, bool) {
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

func (dc *dirCache) getChild(parentFID, name string) (Entry, bool, bool) {
	dc.mu.RLock()
	listing, ok := dc.dirs[parentFID]
	if !ok || time.Now().After(listing.expireAt) {
		dc.mu.RUnlock()
		return Entry{}, false, false
	}
	e, found := listing.byName[name]
	dc.mu.RUnlock()
	return e, found, true
}

func (dc *dirCache) setDirLocked(parentFID, dirRel string, entries []Entry) {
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
	dc.dirs[parentFID] = listing

	if dirRel != "\x00" {
		cleanDir := cleanRelPath(dirRel)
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

func (dc *dirCache) getPathFID(rel string) (string, bool) {
	clean := cleanRelPath(rel)
	if clean == "" {
		return dc.rootFID, true
	}
	dc.mu.RLock()
	fid, ok := dc.pathFID[clean]
	dc.mu.RUnlock()
	return fid, ok
}

func (dc *dirCache) setPathFID(rel, fid string) {
	clean := cleanRelPath(rel)
	if clean == "" || fid == "" {
		return
	}
	dc.mu.Lock()
	dc.pathFID[clean] = fid
	dc.capPathFIDLocked()
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateDir(parentFID, relPrefix string) {
	cleanPrefix := cleanRelPath(relPrefix)
	dc.mu.Lock()
	dc.removeDirLocked(parentFID)
	delete(dc.inFlight, parentFID)
	if cleanPrefix == "" {
		dc.pathFID = map[string]string{"": dc.rootFID}
	} else {
		prefixSlash := cleanPrefix + "/"
		for p, fid := range dc.pathFID {
			if strings.HasPrefix(p, prefixSlash) {
				delete(dc.pathFID, p)
				dc.removeDirLocked(fid)
				delete(dc.inFlight, fid)
			}
		}
	}
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateSubtree(parentFID, targetRel string) {
	dc.invalidateSubtrees(parentFID, []string{targetRel})
}

func (dc *dirCache) invalidateSubtrees(parentFID string, targets []string) {
	dc.mu.Lock()
	dc.removeDirLocked(parentFID)
	delete(dc.inFlight, parentFID)
	for _, targetRel := range targets {
		cleanTarget := cleanRelPath(targetRel)
		if cleanTarget == "" {
			clear(dc.dirs)
			dc.dirOrder.Init()
			clear(dc.inFlight)
			dc.pathFID = map[string]string{"": dc.rootFID}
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
