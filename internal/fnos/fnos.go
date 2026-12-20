package fnos

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	stdpath "path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	displayPathCacheTTL         = 60 * time.Second
	displayPathNegativeCacheTTL = 10 * time.Second
	displayPathQueryTimeout     = 1500 * time.Millisecond
	displayPathCacheMaxEntries  = 512
)

var (
	ErrPathNotAuthorized = errors.New("path is outside authorized fnOS folders")
	ErrPathNotDir        = errors.New("path is not a directory")
)

// EnvSnapshot captures fnOS runtime environment details for Phase 0 verification.
type EnvSnapshot struct {
	AppName             string      `json:"app_name"`
	AppDest             string      `json:"app_dest"`
	PkgVar              string      `json:"pkg_var"`
	PkgEtc              string      `json:"pkg_etc"`
	RunUsername         string      `json:"run_username"`
	ProcessUID          int         `json:"process_uid"`
	ProcessGID          int         `json:"process_gid"`
	AccessiblePathsRaw  string      `json:"accessible_paths_raw"`
	AuthorizedRoots     []string    `json:"authorized_roots"`
	OpenAPISocketExists bool        `json:"open_api_socket_exists"`
	Inotify             InotifyInfo `json:"inotify"`
}

// FolderEntry describes a browsable directory.
type FolderEntry struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	DisplayPath string `json:"display_path,omitempty"`
	IsRoot      bool   `json:"is_root"`
	Readable    bool   `json:"readable"`
}

// FolderProbeResult reports live read/write/ACL checks on an authorized folder.
type FolderProbeResult struct {
	Path          string `json:"path"`
	Authorized    bool   `json:"authorized"`
	Exists        bool   `json:"exists"`
	Readable      bool   `json:"readable"`
	Writable      bool   `json:"writable"`
	EntryCount    int    `json:"entry_count"`
	DirMode       string `json:"dir_mode"`
	ProbeFileMode string `json:"probe_file_mode,omitempty"`
	Error         string `json:"error,omitempty"`
	CheckedAt     int64  `json:"checked_at"`
}

type displayPathCacheEntry struct {
	key         string
	displayPath string
	expiresAt   time.Time
	elem        *list.Element
}

// Manager handles fnOS authorized folder discovery and path sandboxing.
type Manager struct {
	devMode    bool
	devFolders []string

	displayPathMu             sync.Mutex
	displayPathCache          map[string]displayPathCacheEntry
	displayPathOrder          list.List
	displayPathEarliestExpiry time.Time
}

// NewManager creates a fnOS folder & environment adapter.
func NewManager(devMode bool, devFolders []string) *Manager {
	cleaned := make([]string, 0, len(devFolders))
	for _, f := range devFolders {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if abs, err := filepath.Abs(f); err == nil {
			cleaned = append(cleaned, filepath.Clean(abs))
		}
	}
	return &Manager{
		devMode:          devMode,
		devFolders:       cleaned,
		displayPathCache: make(map[string]displayPathCacheEntry),
	}
}

// Snapshot collects current fnOS runtime environment variables and kernel limits.
func (m *Manager) Snapshot() EnvSnapshot {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	roots := m.DynamicAuthorizedRoots(ctx)
	return EnvSnapshot{
		AppName:             os.Getenv("TRIM_APPNAME"),
		AppDest:             os.Getenv("TRIM_APPDEST"),
		PkgVar:              os.Getenv("TRIM_PKGVAR"),
		PkgEtc:              os.Getenv("TRIM_PKGETC"),
		RunUsername:         firstNonEmpty(os.Getenv("TRIM_RUN_USERNAME"), os.Getenv("TRIM_USERNAME"), os.Getenv("USER")),
		ProcessUID:          os.Getuid(),
		ProcessGID:          os.Getgid(),
		AccessiblePathsRaw:  os.Getenv("TRIM_DATA_ACCESSIBLE_PATHS"),
		AuthorizedRoots:     roots,
		OpenAPISocketExists: checkOpenAPISocket(),
		Inotify:             ReadInotifyInfo(),
	}
}

// AuthorizedRoots parses TRIM_DATA_ACCESSIBLE_PATHS (plus dev fallback when in --dev mode).
func (m *Manager) AuthorizedRoots() []string {
	raw := strings.TrimSpace(os.Getenv("TRIM_DATA_ACCESSIBLE_PATHS"))
	roots := parseAccessiblePaths(raw)

	if len(roots) == 0 && m.devMode {
		if len(m.devFolders) > 0 {
			roots = append(roots, m.devFolders...)
		} else if home, err := os.UserHomeDir(); err == nil {
			roots = append(roots, filepath.Clean(home))
		}
	}

	return normalizeAbsPaths(roots)
}

// parseAccessiblePaths defensively accepts colon-separated, newline-separated, comma-separated, or JSON array formats.
func parseAccessiblePaths(raw string) []string {
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(raw, "[") {
		var arr []string
		if err := json.Unmarshal([]byte(raw), &arr); err == nil {
			return arr
		}
	}
	var sep string
	switch {
	case strings.Contains(raw, "\n"):
		sep = "\n"
	case strings.Contains(raw, ":"):
		sep = ":"
	case strings.Contains(raw, ","):
		parts := strings.Split(raw, ",")
		out := make([]string, 0, len(parts))
		allAbs := true
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if !strings.HasPrefix(p, "/") {
				allAbs = false
				break
			}
			out = append(out, p)
		}
		if allAbs && len(out) > 1 {
			return out
		}
		return []string{raw}
	default:
		return []string{raw}
	}
	parts := strings.Split(raw, sep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ValidatePath verifies target is an existing directory inside an authorized root,
// resolving symlinks to prevent directory traversal escapes.
func (m *Manager) ValidatePath(target string) (string, error) {
	if strings.TrimSpace(target) == "" {
		return "", ErrPathNotAuthorized
	}
	cleanTarget := filepath.Clean(target)
	if !filepath.IsAbs(cleanTarget) {
		return "", ErrPathNotAuthorized
	}
	resolvedTarget, err := filepath.EvalSymlinks(cleanTarget)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", err)
	}
	fi, err := os.Stat(resolvedTarget)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", ErrPathNotDir
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, root := range m.DynamicAuthorizedRoots(ctx) {
		resolvedRoot, rerr := filepath.EvalSymlinks(root)
		if rerr != nil {
			resolvedRoot = filepath.Clean(root)
		}
		if isWithin(resolvedTarget, resolvedRoot) {
			return resolvedTarget, nil
		}
	}
	return "", ErrPathNotAuthorized
}

// ConvertDisplayPath maps a real filesystem path to its fnOS virtual display path via
// trim.file.convertPath when the Open API gateway socket is available, using a concurrency-safe
// 60-second TTL cache (and short negative cache on errors). Returns "" if unavailable or failed.
func (m *Manager) ConvertDisplayPath(ctx context.Context, realPath string) string {
	cleanPath := strings.TrimSpace(realPath)
	if cleanPath == "" {
		return ""
	}
	cleanPath = filepath.Clean(cleanPath)

	sock := ResolveOpenAPISocket()
	if sock == "" {
		return ""
	}

	if dp, ok := m.lookupDisplayPathCache(sock, cleanPath); ok {
		return dp
	}

	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	qctx, cancel := context.WithTimeout(baseCtx, displayPathQueryTimeout)
	dp, err := ConvertPath(qctx, sock, openAPIToken(), cleanPath)
	cancel()

	ttl := displayPathCacheTTL
	if err != nil || strings.TrimSpace(dp) == "" {
		if baseCtx.Err() != nil {
			return ""
		}
		dp = ""
		ttl = displayPathNegativeCacheTTL
	}
	m.storeDisplayPathCache(sock, cleanPath, dp, ttl)
	return dp
}

func (m *Manager) lookupDisplayPathCache(sock, cleanPath string) (string, bool) {
	key := sock + "\x00" + cleanPath
	now := time.Now()
	m.displayPathMu.Lock()
	defer m.displayPathMu.Unlock()
	if m.displayPathCache == nil {
		return "", false
	}
	entry, ok := m.displayPathCache[key]
	if !ok {
		return "", false
	}
	if !now.Before(entry.expiresAt) {
		delete(m.displayPathCache, key)
		if entry.elem != nil {
			m.displayPathOrder.Remove(entry.elem)
		}
		return "", false
	}
	return entry.displayPath, true
}

func (m *Manager) storeDisplayPathCache(sock, cleanPath, displayPath string, ttl time.Duration) {
	key := sock + "\x00" + cleanPath
	now := time.Now()
	m.displayPathMu.Lock()
	defer m.displayPathMu.Unlock()
	if ttl <= 0 {
		if entry, ok := m.displayPathCache[key]; ok {
			delete(m.displayPathCache, key)
			if entry.elem != nil {
				m.displayPathOrder.Remove(entry.elem)
			}
		}
		return
	}
	if m.displayPathCache == nil {
		m.displayPathCache = make(map[string]displayPathCacheEntry)
	}
	exp := now.Add(ttl)
	if entry, ok := m.displayPathCache[key]; ok {
		entry.displayPath = displayPath
		entry.expiresAt = exp
		if entry.elem != nil {
			m.displayPathOrder.MoveToBack(entry.elem)
		} else {
			entry.elem = m.displayPathOrder.PushBack(key)
		}
		m.displayPathCache[key] = entry
		if m.displayPathEarliestExpiry.IsZero() || exp.Before(m.displayPathEarliestExpiry) {
			m.displayPathEarliestExpiry = exp
		}
		return
	}
	if len(m.displayPathCache) >= displayPathCacheMaxEntries {
		if m.displayPathEarliestExpiry.IsZero() || !now.Before(m.displayPathEarliestExpiry) {
			var earliest time.Time
			for k, v := range m.displayPathCache {
				if !now.Before(v.expiresAt) {
					delete(m.displayPathCache, k)
					if v.elem != nil {
						m.displayPathOrder.Remove(v.elem)
					}
					continue
				}
				if earliest.IsZero() || v.expiresAt.Before(earliest) {
					earliest = v.expiresAt
				}
			}
			m.displayPathEarliestExpiry = earliest
		}
		for len(m.displayPathCache) >= displayPathCacheMaxEntries {
			front := m.displayPathOrder.Front()
			if front == nil {
				break
			}
			evictKey := front.Value.(string)
			m.displayPathOrder.Remove(front)
			delete(m.displayPathCache, evictKey)
		}
	}
	elem := m.displayPathOrder.PushBack(key)
	m.displayPathCache[key] = displayPathCacheEntry{
		key:         key,
		displayPath: displayPath,
		expiresAt:   exp,
		elem:        elem,
	}
	if m.displayPathEarliestExpiry.IsZero() || exp.Before(m.displayPathEarliestExpiry) {
		m.displayPathEarliestExpiry = exp
	}
}

func (m *Manager) resolveParentDisplayPath(ctx context.Context, sock, inputPath, resolvedPath string) string {
	cleanResolved := filepath.Clean(resolvedPath)
	cleanInput := filepath.Clean(strings.TrimSpace(inputPath))

	if dp, ok := m.lookupDisplayPathCache(sock, cleanResolved); ok {
		if dp != "" || cleanInput == cleanResolved {
			return dp
		}
	}
	if cleanInput != "" && cleanInput != cleanResolved {
		if dp, ok := m.lookupDisplayPathCache(sock, cleanInput); ok && dp != "" {
			m.storeDisplayPathCache(sock, cleanResolved, dp, displayPathCacheTTL)
			return dp
		}
	}
	if dp := m.ConvertDisplayPath(ctx, cleanResolved); dp != "" {
		return dp
	}
	if cleanInput != "" && cleanInput != cleanResolved {
		if dp := m.ConvertDisplayPath(ctx, cleanInput); dp != "" {
			m.storeDisplayPathCache(sock, cleanResolved, dp, displayPathCacheTTL)
			return dp
		}
	}
	return ""
}

func joinDisplayPath(parentDisplay, name string) string {
	parentDisplay = strings.TrimSpace(parentDisplay)
	if parentDisplay == "" {
		return ""
	}
	return stdpath.Join(parentDisplay, name)
}

// isDirReadable checks directory readability in O(1) without enumerating all entries.
func isDirReadable(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	return err == nil || errors.Is(err, io.EOF)
}

// ListFolders returns authorized roots if path is empty, or child directories of path.
func (m *Manager) ListFolders(path string) ([]FolderEntry, error) {
	if strings.TrimSpace(path) == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		roots := m.DynamicAuthorizedRoots(ctx)
		entries := make([]FolderEntry, 0, len(roots))
		for _, root := range roots {
			dpCtx, dpCancel := context.WithTimeout(context.Background(), displayPathQueryTimeout)
			dp := m.ConvertDisplayPath(dpCtx, root)
			dpCancel()
			entries = append(entries, FolderEntry{
				Name:        filepath.Base(root),
				Path:        root,
				DisplayPath: dp,
				IsRoot:      true,
				Readable:    isDirReadable(root),
			})
		}
		return entries, nil
	}

	valid, err := m.ValidatePath(path)
	if err != nil {
		return nil, err
	}
	dirEntries, err := os.ReadDir(valid)
	if err != nil {
		return nil, err
	}
	sock := ResolveOpenAPISocket()
	var parentDisplay string
	if sock != "" {
		dpCtx, dpCancel := context.WithTimeout(context.Background(), displayPathQueryTimeout)
		parentDisplay = m.resolveParentDisplayPath(dpCtx, sock, path, valid)
		dpCancel()
	}
	out := make([]FolderEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		if !de.IsDir() {
			continue
		}
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		child := filepath.Join(valid, name)
		childDisplay := joinDisplayPath(parentDisplay, name)
		if childDisplay != "" && sock != "" {
			m.storeDisplayPathCache(sock, child, childDisplay, displayPathCacheTTL)
		}
		out = append(out, FolderEntry{
			Name:        name,
			Path:        child,
			DisplayPath: childDisplay,
			IsRoot:      false,
			Readable:    isDirReadable(child),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ProbeFolder verifies actual read & write permissions on an authorized directory
// by reading entries and creating/removing a hidden probe file.
func (m *Manager) ProbeFolder(target string) FolderProbeResult {
	res := FolderProbeResult{
		Path:      target,
		CheckedAt: time.Now().Unix(),
	}

	valid, err := m.ValidatePath(target)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Path = valid
	res.Authorized = true

	fi, err := os.Stat(valid)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Exists = true
	res.DirMode = fi.Mode().String()

	entries, err := os.ReadDir(valid)
	if err != nil {
		res.Error = fmt.Sprintf("read dir failed: %v", err)
		return res
	}
	res.Readable = true
	res.EntryCount = len(entries)

	tmp, err := os.CreateTemp(valid, ".opensync-probe-*")
	if err != nil {
		res.Error = fmt.Sprintf("write probe failed: %v", err)
		return res
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if _, werr := tmp.WriteString("opensync write probe\n"); werr != nil {
		_ = tmp.Close()
		res.Error = fmt.Sprintf("write payload failed: %v", werr)
		return res
	}
	if pfi, serr := tmp.Stat(); serr == nil {
		res.ProbeFileMode = pfi.Mode().String()
	}
	if cerr := tmp.Close(); cerr != nil {
		res.Error = fmt.Sprintf("close probe failed: %v", cerr)
		return res
	}
	if rerr := os.Remove(tmpPath); rerr != nil {
		res.Error = fmt.Sprintf("cleanup probe failed: %v", rerr)
		return res
	}
	res.Writable = true
	return res
}

func isWithin(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func openAPIToken() string {
	return firstNonEmpty(os.Getenv("TRIM_API_TOKEN"), os.Getenv("FNNAS_API_TOKEN"))
}

func checkOpenAPISocket() bool {
	return ResolveOpenAPISocket() != ""
}
