package ctfile

import (
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	defaultCacheTTL = 15 * time.Second
	maxCacheDirs    = 512
	maxCachePathIDs = 4096
)

type cachedDir struct {
	entries  []provider.RemoteEntry
	dirsOnly bool
	expireAt time.Time
}

type cachedPath struct {
	entry    provider.RemoteEntry
	expireAt time.Time
}

type dirCache struct {
	mu      sync.RWMutex
	ttl     time.Duration
	dirs    map[string]cachedDir
	pathIDs map[string]cachedPath
}

func newDirCache(ttl time.Duration) *dirCache {
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	return &dirCache{
		ttl:     ttl,
		dirs:    make(map[string]cachedDir),
		pathIDs: make(map[string]cachedPath),
	}
}

func (dc *dirCache) getDir(folderID string, dirsOnly bool) ([]provider.RemoteEntry, bool) {
	now := time.Now()
	dc.mu.RLock()
	item, ok := dc.dirs[folderID]
	dc.mu.RUnlock()
	if !ok || now.After(item.expireAt) {
		return nil, false
	}
	if !dirsOnly && item.dirsOnly {
		return nil, false
	}
	out := make([]provider.RemoteEntry, len(item.entries))
	copy(out, item.entries)
	return out, true
}

func (dc *dirCache) setDir(folderID, dirRel string, dirsOnly bool, entries []provider.RemoteEntry) {
	now := time.Now()
	exp := now.Add(dc.ttl)
	copied := make([]provider.RemoteEntry, len(entries))
	copy(copied, entries)

	dc.mu.Lock()
	if _, exists := dc.dirs[folderID]; !exists && len(dc.dirs) >= maxCacheDirs {
		dc.evictDirsLocked(now)
	}
	// Preserve a full listing if a dirsOnly request finishes while it is still valid.
	if existing, ok := dc.dirs[folderID]; ok && !existing.dirsOnly && dirsOnly && now.Before(existing.expireAt) {
		dc.mu.Unlock()
		return
	}
	dc.dirs[folderID] = cachedDir{entries: copied, dirsOnly: dirsOnly, expireAt: exp}
	cleanDir := strings.Trim(path.Clean("/"+dirRel), "/")
	if cleanDir == "." {
		cleanDir = ""
	}
	for _, e := range entries {
		if !e.IsDir || e.RemoteID == "" {
			continue
		}
		rel := e.Name
		if cleanDir != "" {
			rel = cleanDir + "/" + e.Name
		}
		dc.setPathLocked(rel, e, now, exp)
	}
	dc.mu.Unlock()
}

func (dc *dirCache) getPath(rel string) (provider.RemoteEntry, bool) {
	clean := strings.Trim(path.Clean("/"+rel), "/")
	if clean == "." || clean == "" {
		return provider.RemoteEntry{}, false
	}
	now := time.Now()
	dc.mu.RLock()
	item, ok := dc.pathIDs[clean]
	dc.mu.RUnlock()
	if !ok || now.After(item.expireAt) {
		return provider.RemoteEntry{}, false
	}
	return item.entry, true
}

func (dc *dirCache) setPath(rel string, entry provider.RemoteEntry) {
	clean := strings.Trim(path.Clean("/"+rel), "/")
	if clean == "." || clean == "" || entry.RemoteID == "" || !entry.IsDir {
		return
	}
	now := time.Now()
	dc.mu.Lock()
	dc.setPathLocked(clean, entry, now, now.Add(dc.ttl))
	dc.mu.Unlock()
}

func (dc *dirCache) setPathLocked(clean string, entry provider.RemoteEntry, now, exp time.Time) {
	if _, exists := dc.pathIDs[clean]; !exists && len(dc.pathIDs) >= maxCachePathIDs {
		for k, v := range dc.pathIDs {
			if now.After(v.expireAt) {
				delete(dc.pathIDs, k)
			}
		}
		if len(dc.pathIDs) >= maxCachePathIDs {
			var oldestKey string
			var oldestExp time.Time
			first := true
			for k, v := range dc.pathIDs {
				if first || v.expireAt.Before(oldestExp) {
					oldestKey, oldestExp, first = k, v.expireAt, false
				}
			}
			if !first {
				delete(dc.pathIDs, oldestKey)
			}
		}
	}
	dc.pathIDs[clean] = cachedPath{entry: entry, expireAt: exp}
}

func (dc *dirCache) evictDirsLocked(now time.Time) {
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
			oldestKey, oldestExp, first = k, v.expireAt, false
		}
	}
	if !first {
		delete(dc.dirs, oldestKey)
	}
}

func (dc *dirCache) invalidateDir(folderID, dirRel string) {
	dc.mu.Lock()
	if folderID != "" {
		delete(dc.dirs, folderID)
	}
	clean := strings.Trim(path.Clean("/"+dirRel), "/")
	if clean == "." {
		clean = ""
	}
	if clean != "" {
		prefix := clean + "/"
		for k, v := range dc.pathIDs {
			if strings.HasPrefix(k, prefix) {
				delete(dc.dirs, v.entry.RemoteID)
				delete(dc.pathIDs, k)
			}
		}
	}
	dc.mu.Unlock()
}

func (dc *dirCache) invalidateSubtree(parentID, targetRel string) {
	clean := strings.Trim(path.Clean("/"+targetRel), "/")
	if clean == "." {
		clean = ""
	}
	dc.mu.Lock()
	if parentID != "" {
		delete(dc.dirs, parentID)
	}
	if clean == "" {
		clear(dc.dirs)
		clear(dc.pathIDs)
		dc.mu.Unlock()
		return
	}
	prefix := clean + "/"
	for k, v := range dc.pathIDs {
		if k == clean || strings.HasPrefix(k, prefix) {
			delete(dc.dirs, v.entry.RemoteID)
			delete(dc.pathIDs, k)
		}
	}
	dc.mu.Unlock()
}

type refMutex struct {
	mu   sync.Mutex
	refs int
}

// lockParents acquires per-parent mutexes in sorted order to avoid deadlocks
// while allowing mutations in disjoint directories to execute concurrently.
func (c *Client) lockParents(keys ...string) func() {
	if len(keys) == 0 {
		return func() {}
	}
	norm := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		clean := strings.Trim(path.Clean("/"+k), "/")
		if clean == "." {
			clean = ""
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		norm = append(norm, clean)
	}
	sort.Strings(norm)

	locks := make([]*refMutex, len(norm))
	c.parentLocksMu.Lock()
	for i, k := range norm {
		entry := c.parentLocks[k]
		if entry == nil {
			entry = &refMutex{}
			c.parentLocks[k] = entry
		}
		entry.refs++
		locks[i] = entry
	}
	c.parentLocksMu.Unlock()

	for _, entry := range locks {
		entry.mu.Lock()
	}

	return func() {
		for i := len(locks) - 1; i >= 0; i-- {
			locks[i].mu.Unlock()
		}
		c.parentLocksMu.Lock()
		for i, k := range norm {
			entry := locks[i]
			entry.refs--
			if entry.refs == 0 && c.parentLocks[k] == entry {
				delete(c.parentLocks, k)
			}
		}
		c.parentLocksMu.Unlock()
	}
}
