package baidupan

import (
	"strings"
	"sync"
	"time"
)

type dirListing struct {
	entries  []baiduFile
	byName   map[string]baiduFile
	expireAt time.Time
}

type dirFlight struct {
	done    chan struct{}
	entries []baiduFile
	err     error
}

// dirCache provides short-TTL directory caching with singleflight deduplication
// keyed by normalized absolute Baidu Netdisk directory path.
type dirCache struct {
	mu       sync.RWMutex
	ttl      time.Duration
	dirs     map[string]*dirListing
	inFlight map[string]*dirFlight
}

func newDirCache(ttl time.Duration) *dirCache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &dirCache{
		ttl:      ttl,
		dirs:     make(map[string]*dirListing),
		inFlight: make(map[string]*dirFlight),
	}
}

func (dc *dirCache) getDir(absDir string) ([]baiduFile, bool) {
	dc.mu.RLock()
	listing, ok := dc.dirs[absDir]
	dc.mu.RUnlock()
	if !ok || time.Now().After(listing.expireAt) {
		return nil, false
	}
	out := make([]baiduFile, len(listing.entries))
	copy(out, listing.entries)
	return out, true
}

func (dc *dirCache) getChild(absDir, name string) (baiduFile, bool, bool) {
	dc.mu.RLock()
	listing, ok := dc.dirs[absDir]
	if !ok || time.Now().After(listing.expireAt) {
		dc.mu.RUnlock()
		return baiduFile{}, false, false
	}
	f, found := listing.byName[name]
	dc.mu.RUnlock()
	return f, found, true
}

func (dc *dirCache) setDirLocked(absDir string, entries []baiduFile) {
	copied := make([]baiduFile, len(entries))
	copy(copied, entries)
	byName := make(map[string]baiduFile, len(entries))
	for _, f := range entries {
		name := fileDisplayName(f)
		if name != "" {
			byName[name] = f
		}
	}
	listing := &dirListing{
		entries:  copied,
		byName:   byName,
		expireAt: time.Now().Add(dc.ttl),
	}
	dc.dirs[absDir] = listing
}

func (dc *dirCache) invalidateDir(absDir string) {
	dc.mu.Lock()
	delete(dc.dirs, absDir)
	delete(dc.inFlight, absDir)
	dc.mu.Unlock()
}

// invalidateSubtree invalidates absPath, its parent directory, and any cached
// descendant directories under absPath.
func (dc *dirCache) invalidateSubtree(absPath string) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	dc.invalidateSubtreeLocked(absPath)
}

func (dc *dirCache) invalidateSubtreeLocked(absPath string) {
	if absPath == "" || absPath == "/" {
		clear(dc.dirs)
		clear(dc.inFlight)
		return
	}

	parent, _ := splitAbsParentBase(absPath)
	delete(dc.dirs, parent)
	delete(dc.inFlight, parent)
	delete(dc.dirs, absPath)
	delete(dc.inFlight, absPath)

	prefix := absPath + "/"
	for k := range dc.dirs {
		if strings.HasPrefix(k, prefix) {
			delete(dc.dirs, k)
		}
	}
	for k := range dc.inFlight {
		if strings.HasPrefix(k, prefix) {
			delete(dc.inFlight, k)
		}
	}
}

// invalidatePathWithAncestors invalidates absPath, its subtree, and every ancestor
// directory up to rootPath so auto-created intermediate folders become visible.
func (dc *dirCache) invalidatePathWithAncestors(absPath, rootPath string) {
	dc.mu.Lock()
	defer dc.mu.Unlock()

	dc.invalidateSubtreeLocked(absPath)
	if rootPath == "" {
		rootPath = "/"
	}
	cur, _ := splitAbsParentBase(absPath)
	for cur != "" {
		delete(dc.dirs, cur)
		delete(dc.inFlight, cur)
		if cur == rootPath || cur == "/" {
			break
		}
		next, _ := splitAbsParentBase(cur)
		if next == cur {
			break
		}
		cur = next
	}
}

func (dc *dirCache) invalidateAll() {
	dc.mu.Lock()
	clear(dc.dirs)
	clear(dc.inFlight)
	dc.mu.Unlock()
}
