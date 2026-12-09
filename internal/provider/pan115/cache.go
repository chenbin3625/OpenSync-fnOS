package pan115

import (
	"path"
	"strings"
	"sync"
	"time"
)

type dirListing struct {
	entries  []Entry
	byName   map[string]Entry
	expireAt time.Time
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
	dirs     map[string]*dirListing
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
		dirs:     make(map[string]*dirListing),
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
	copied := make([]Entry, len(entries))
	copy(copied, entries)
	byName := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	listing := &dirListing{
		entries:  copied,
		byName:   byName,
		expireAt: time.Now().Add(dc.ttl),
	}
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
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateDir(parentFID, relPrefix string) {
	cleanPrefix := cleanRelPath(relPrefix)
	dc.mu.Lock()
	delete(dc.dirs, parentFID)
	delete(dc.inFlight, parentFID)
	if cleanPrefix == "" {
		dc.pathFID = map[string]string{"": dc.rootFID}
	} else {
		prefixSlash := cleanPrefix + "/"
		for p, fid := range dc.pathFID {
			if strings.HasPrefix(p, prefixSlash) {
				delete(dc.pathFID, p)
				delete(dc.dirs, fid)
				delete(dc.inFlight, fid)
			}
		}
	}
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateSubtree(parentFID, targetRel string) {
	cleanTarget := cleanRelPath(targetRel)
	dc.mu.Lock()
	delete(dc.dirs, parentFID)
	delete(dc.inFlight, parentFID)
	if cleanTarget == "" {
		dc.dirs = make(map[string]*dirListing)
		clear(dc.inFlight)
		dc.pathFID = map[string]string{"": dc.rootFID}
		dc.mu.Unlock()
		return
	}
	prefixSlash := cleanTarget + "/"
	for p, fid := range dc.pathFID {
		if p == cleanTarget || strings.HasPrefix(p, prefixSlash) {
			delete(dc.pathFID, p)
			delete(dc.dirs, fid)
			delete(dc.inFlight, fid)
		}
	}
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateAll() {
	dc.mu.Lock()
	dc.dirs = make(map[string]*dirListing)
	clear(dc.inFlight)
	dc.pathFID = map[string]string{"": dc.rootFID}
	dc.mu.Unlock()
}
