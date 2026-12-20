package cloud139

import (
	"path"
	"strings"
	"sync"
	"time"
)

const (
	maxCacheDirs    = 1024
	maxCachePathIDs = 8192
)

type pathIDEntry struct {
	id       string
	expireAt time.Time
}

type dirListing struct {
	entries  []fileEntry
	byName   map[string]fileEntry
	expireAt time.Time
}

type dirFlight struct {
	done    chan struct{}
	entries []fileEntry
	err     error
}

// dirCache caches parentFileID -> directory entries and cleanRelPath -> dirFileID
// with bounded size, TTL expiration, and in-flight request coalescing.
type dirCache struct {
	mu       sync.RWMutex
	rootID   string
	ttl      time.Duration
	dirs     map[string]*dirListing
	pathID   map[string]pathIDEntry
	inFlight map[string]*dirFlight
}

func newDirCache(rootID string, ttl time.Duration) *dirCache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &dirCache{
		rootID:   rootID,
		ttl:      ttl,
		dirs:     make(map[string]*dirListing),
		pathID:   make(map[string]pathIDEntry),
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
	if clean == "" {
		return ""
	}
	p := path.Dir(clean)
	if p == "." || p == "/" {
		return ""
	}
	return p
}

func (dc *dirCache) evictDirsLocked(now time.Time) {
	if len(dc.dirs) < maxCacheDirs {
		return
	}
	for k, v := range dc.dirs {
		if now.After(v.expireAt) {
			delete(dc.dirs, k)
		}
	}
	if len(dc.dirs) < maxCacheDirs {
		return
	}
	var oldestKey string
	var oldestExp time.Time
	first := true
	for k, v := range dc.dirs {
		if first || v.expireAt.Before(oldestExp) {
			oldestKey = k
			oldestExp = v.expireAt
			first = false
		}
	}
	if !first {
		delete(dc.dirs, oldestKey)
	}
}

func (dc *dirCache) evictPathIDsLocked(now time.Time) {
	if len(dc.pathID) < maxCachePathIDs {
		return
	}
	for k, v := range dc.pathID {
		if now.After(v.expireAt) {
			delete(dc.pathID, k)
		}
	}
	if len(dc.pathID) < maxCachePathIDs {
		return
	}
	var oldestKey string
	var oldestExp time.Time
	first := true
	for k, v := range dc.pathID {
		if first || v.expireAt.Before(oldestExp) {
			oldestKey = k
			oldestExp = v.expireAt
			first = false
		}
	}
	if !first {
		delete(dc.pathID, oldestKey)
	}
}

func (dc *dirCache) setPathIDLocked(clean, id string, expireAt time.Time) {
	if clean == "" || id == "" {
		return
	}
	if _, exists := dc.pathID[clean]; !exists {
		dc.evictPathIDsLocked(expireAt.Add(-dc.ttl))
	}
	dc.pathID[clean] = pathIDEntry{id: id, expireAt: expireAt}
}

func (dc *dirCache) getDir(parentID string, snapshot bool) ([]fileEntry, bool) {
	dc.mu.RLock()
	defer dc.mu.RUnlock()
	listing, ok := dc.dirs[parentID]
	if !ok || (!snapshot && time.Now().After(listing.expireAt)) {
		return nil, false
	}
	out := make([]fileEntry, len(listing.entries))
	copy(out, listing.entries)
	return out, true
}

func (dc *dirCache) getChild(parentID, name string, snapshot bool) (fileEntry, bool, bool) {
	dc.mu.RLock()
	listing, ok := dc.dirs[parentID]
	if !ok || (!snapshot && time.Now().After(listing.expireAt)) {
		dc.mu.RUnlock()
		return fileEntry{}, false, false
	}
	e, found := listing.byName[name]
	dc.mu.RUnlock()
	return e, found, true
}

// upsertChild incrementally updates a cached parent listing after a successful
// mutation by this client, preserving the directory snapshot instead of
// forcing the next operation to re-enumerate the whole directory.
func (dc *dirCache) upsertChild(parentID, dirRel string, entry fileEntry) {
	if entry.Name == "" || entry.FileID == "" {
		return
	}
	cleanDir := cleanRelPath(dirRel)
	childRel := entry.Name
	if cleanDir != "" {
		childRel = cleanDir + "/" + entry.Name
	}
	dc.mu.Lock()
	defer dc.mu.Unlock()
	if entry.IsDir {
		dc.setPathIDLocked(childRel, entry.FileID, time.Now().Add(dc.ttl))
	}
	listing, ok := dc.dirs[parentID]
	if !ok {
		return
	}
	entries := make([]fileEntry, 0, len(listing.entries)+1)
	replaced := false
	for _, e := range listing.entries {
		if e.Name == entry.Name {
			if !replaced {
				entries = append(entries, entry)
				replaced = true
			}
			continue
		}
		entries = append(entries, e)
	}
	if !replaced {
		entries = append(entries, entry)
	}
	listing.entries = entries
	listing.byName[entry.Name] = entry
}

func (dc *dirCache) setDirLocked(parentID, dirRel string, entries []fileEntry) {
	now := time.Now()
	exp := now.Add(dc.ttl)
	copied := make([]fileEntry, len(entries))
	copy(copied, entries)
	byName := make(map[string]fileEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	listing := &dirListing{
		entries:  copied,
		byName:   byName,
		expireAt: exp,
	}

	if _, exists := dc.dirs[parentID]; !exists {
		dc.evictDirsLocked(now)
	}
	dc.dirs[parentID] = listing
	if dirRel != "\x00" {
		cleanDir := cleanRelPath(dirRel)
		if cleanDir != "" {
			dc.setPathIDLocked(cleanDir, parentID, exp)
		}
		for _, e := range entries {
			if !e.IsDir || e.FileID == "" {
				continue
			}
			childRel := e.Name
			if cleanDir != "" {
				childRel = cleanDir + "/" + e.Name
			}
			dc.setPathIDLocked(childRel, e.FileID, exp)
		}
	}
}

func (dc *dirCache) getPathID(rel string, snapshot bool) (string, bool) {
	clean := cleanRelPath(rel)
	if clean == "" {
		return dc.rootID, true
	}
	dc.mu.RLock()
	entry, ok := dc.pathID[clean]
	dc.mu.RUnlock()
	if !ok || (!snapshot && time.Now().After(entry.expireAt)) {
		return "", false
	}
	return entry.id, true
}

func (dc *dirCache) setPathID(rel, id string) {
	clean := cleanRelPath(rel)
	if clean == "" || id == "" {
		return
	}
	dc.mu.Lock()
	dc.setPathIDLocked(clean, id, time.Now().Add(dc.ttl))
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateDir(parentID, dirRel string) {
	cleanDir := cleanRelPath(dirRel)
	dc.mu.Lock()
	delete(dc.dirs, parentID)
	delete(dc.inFlight, parentID)
	if cleanDir != "" {
		prefix := cleanDir + "/"
		for p, entry := range dc.pathID {
			if strings.HasPrefix(p, prefix) {
				delete(dc.pathID, p)
				delete(dc.dirs, entry.id)
				delete(dc.inFlight, entry.id)
			}
		}
	}
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateSubtree(parentID, targetRel string) {
	cleanTarget := cleanRelPath(targetRel)
	dc.mu.Lock()
	if parentID != "" {
		delete(dc.dirs, parentID)
		delete(dc.inFlight, parentID)
	}
	if cleanTarget == "" {
		dc.dirs = make(map[string]*dirListing)
		clear(dc.inFlight)
		dc.pathID = make(map[string]pathIDEntry)
		dc.mu.Unlock()
		return
	}
	prefix := cleanTarget + "/"
	for p, entry := range dc.pathID {
		if p == cleanTarget || strings.HasPrefix(p, prefix) {
			delete(dc.pathID, p)
			delete(dc.dirs, entry.id)
			delete(dc.inFlight, entry.id)
		}
	}
	dc.mu.Unlock()
}
