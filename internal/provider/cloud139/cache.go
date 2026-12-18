package cloud139

import (
	"path"
	"strings"
	"sync"
	"time"
)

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

// dirCache caches parentFileID -> directory entries and cleanRelPath -> fileID
// with a bounded TTL and in-flight request coalescing.
type dirCache struct {
	mu       sync.RWMutex
	rootID   string
	ttl      time.Duration
	dirs     map[string]*dirListing
	pathID   map[string]string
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
		pathID:   map[string]string{"": rootID},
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
	dc.pathID[childRel] = entry.FileID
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
	copied := make([]fileEntry, len(entries))
	copy(copied, entries)
	byName := make(map[string]fileEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	listing := &dirListing{
		entries:  copied,
		byName:   byName,
		expireAt: time.Now().Add(dc.ttl),
	}

	dc.dirs[parentID] = listing
	if dirRel != "\x00" {
		cleanDir := cleanRelPath(dirRel)
		dc.pathID[cleanDir] = parentID
		for _, e := range entries {
			childRel := e.Name
			if cleanDir != "" {
				childRel = cleanDir + "/" + e.Name
			}
			dc.pathID[childRel] = e.FileID
		}
	}
}

func (dc *dirCache) getPathID(rel string) (string, bool) {
	clean := cleanRelPath(rel)
	if clean == "" {
		return dc.rootID, true
	}
	dc.mu.RLock()
	id, ok := dc.pathID[clean]
	dc.mu.RUnlock()
	return id, ok
}

func (dc *dirCache) setPathID(rel, id string) {
	clean := cleanRelPath(rel)
	if clean == "" || id == "" {
		return
	}
	dc.mu.Lock()
	dc.pathID[clean] = id
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateDir(parentID, dirRel string) {
	cleanDir := cleanRelPath(dirRel)
	dc.mu.Lock()
	delete(dc.dirs, parentID)
	delete(dc.inFlight, parentID)
	if cleanDir == "" {
		dc.pathID = map[string]string{"": dc.rootID}
	} else {
		prefix := cleanDir + "/"
		for p, id := range dc.pathID {
			if strings.HasPrefix(p, prefix) {
				delete(dc.pathID, p)
				delete(dc.dirs, id)
				delete(dc.inFlight, id)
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
		dc.pathID = map[string]string{"": dc.rootID}
		dc.mu.Unlock()
		return
	}
	prefix := cleanTarget + "/"
	for p, id := range dc.pathID {
		if p == cleanTarget || strings.HasPrefix(p, prefix) {
			delete(dc.pathID, p)
			delete(dc.dirs, id)
			delete(dc.inFlight, id)
		}
	}
	dc.mu.Unlock()
}
