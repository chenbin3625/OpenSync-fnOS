package cloud189

import (
	"path"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type dirListing struct {
	entries  []provider.RemoteEntry
	byName   map[string]provider.RemoteEntry
	expireAt time.Time
}

type dirFlight struct {
	done    chan struct{}
	entries []provider.RemoteEntry
	err     error
}

// dirCache caches folderID -> directory children and cleanRelPath -> remoteID
// with TTL expiration and single-flight deduplication.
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
	cleaned := strings.Trim(path.Clean("/"+rel), "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func splitParentBase(clean string) (parent, base string) {
	if clean == "" {
		return "", ""
	}
	idx := strings.LastIndexByte(clean, '/')
	if idx < 0 {
		return "", clean
	}
	return clean[:idx], clean[idx+1:]
}

func joinRelPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

func (dc *dirCache) getDir(folderID string) ([]provider.RemoteEntry, bool) {
	dc.mu.RLock()
	listing, ok := dc.dirs[folderID]
	dc.mu.RUnlock()
	if !ok || time.Now().After(listing.expireAt) {
		return nil, false
	}
	out := make([]provider.RemoteEntry, len(listing.entries))
	copy(out, listing.entries)
	return out, true
}

func (dc *dirCache) getChild(folderID, name string) (provider.RemoteEntry, bool, bool) {
	dc.mu.RLock()
	listing, ok := dc.dirs[folderID]
	if !ok || time.Now().After(listing.expireAt) {
		dc.mu.RUnlock()
		return provider.RemoteEntry{}, false, false
	}
	e, found := listing.byName[name]
	dc.mu.RUnlock()
	return e, found, true
}

func (dc *dirCache) setDirLocked(folderID, dirRel string, entries []provider.RemoteEntry) {
	copied := make([]provider.RemoteEntry, len(entries))
	copy(copied, entries)
	byName := make(map[string]provider.RemoteEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	dc.dirs[folderID] = &dirListing{
		entries:  copied,
		byName:   byName,
		expireAt: time.Now().Add(dc.ttl),
	}
	if dirRel != "\x00" {
		cleanDir := cleanRelPath(dirRel)
		dc.pathID[cleanDir] = folderID
		for _, e := range entries {
			if e.RemoteID != "" {
				dc.pathID[joinRelPath(cleanDir, e.Name)] = e.RemoteID
			}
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

func (dc *dirCache) invalidateSubtree(parentID, targetRel string) {
	cleanTarget := cleanRelPath(targetRel)
	dc.mu.Lock()
	delete(dc.dirs, parentID)
	delete(dc.inFlight, parentID)
	if cleanTarget == "" {
		dc.dirs = make(map[string]*dirListing)
		clear(dc.inFlight)
		dc.pathID = map[string]string{"": dc.rootID}
		dc.mu.Unlock()
		return
	}
	prefixSlash := cleanTarget + "/"
	for p, id := range dc.pathID {
		if p == cleanTarget || strings.HasPrefix(p, prefixSlash) {
			delete(dc.pathID, p)
			delete(dc.dirs, id)
			delete(dc.inFlight, id)
		}
	}
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateAll() {
	dc.mu.Lock()
	dc.dirs = make(map[string]*dirListing)
	clear(dc.inFlight)
	dc.pathID = map[string]string{"": dc.rootID}
	dc.mu.Unlock()
}
