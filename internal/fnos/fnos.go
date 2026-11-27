package fnos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	displayPath string
	expiresAt   time.Time
}

// Manager handles fnOS authorized folder discovery and path sandboxing.
type Manager struct {
	devMode    bool
	devFolders []string

	displayPathMu    sync.Mutex
	displayPathCache map[string]displayPathCacheEntry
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

	seen := make(map[string]struct{}, len(roots))
	dedup := make([]string, 0, len(roots))
	for _, r := range roots {
		clean := filepath.Clean(r)
		if !filepath.IsAbs(clean) {
			continue
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		dedup = append(dedup, clean)
	}
	sort.Strings(dedup)
	return dedup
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
		sep = ","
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
	token := firstNonEmpty(os.Getenv("TRIM_API_TOKEN"), os.Getenv("FNNAS_API_TOKEN"))
	dp, err := ConvertPath(qctx, sock, token, cleanPath)
	cancel()

	ttl := displayPathCacheTTL
	if err != nil || strings.TrimSpace(dp) == "" {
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
	if !ok || !now.Before(entry.expiresAt) {
		return "", false
	}
	return entry.displayPath, true
}

func (m *Manager) storeDisplayPathCache(sock, cleanPath, displayPath string, ttl time.Duration) {
	key := sock + "\x00" + cleanPath
	now := time.Now()
	m.displayPathMu.Lock()
	defer m.displayPathMu.Unlock()
	if m.displayPathCache == nil {
		m.displayPathCache = make(map[string]displayPathCacheEntry)
	}
	if len(m.displayPathCache) >= displayPathCacheMaxEntries {
		for k, v := range m.displayPathCache {
			if !now.Before(v.expiresAt) {
				delete(m.displayPathCache, k)
			}
		}
	}
	m.displayPathCache[key] = displayPathCacheEntry{
		displayPath: displayPath,
		expiresAt:   now.Add(ttl),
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

// ListFolders returns authorized roots if path is empty, or child directories of path.
func (m *Manager) ListFolders(path string) ([]FolderEntry, error) {
	if strings.TrimSpace(path) == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		roots := m.DynamicAuthorizedRoots(ctx)
		dpCtx, dpCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer dpCancel()
		entries := make([]FolderEntry, 0, len(roots))
		for _, root := range roots {
			_, err := os.ReadDir(root)
			entries = append(entries, FolderEntry{
				Name:        filepath.Base(root),
				Path:        root,
				DisplayPath: m.ConvertDisplayPath(dpCtx, root),
				IsRoot:      true,
				Readable:    err == nil,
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
		_, rerr := os.ReadDir(child)
		childDisplay := joinDisplayPath(parentDisplay, name)
		if childDisplay != "" && sock != "" {
			m.storeDisplayPathCache(sock, child, childDisplay, displayPathCacheTTL)
		}
		out = append(out, FolderEntry{
			Name:        name,
			Path:        child,
			DisplayPath: childDisplay,
			IsRoot:      false,
			Readable:    rerr == nil,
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

	tmp, err := os.CreateTemp(valid, ".fn-cloudsync-probe-*")
	if err != nil {
		res.Error = fmt.Sprintf("write probe failed: %v", err)
		return res
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if _, werr := tmp.WriteString("fn-cloudsync write probe\n"); werr != nil {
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
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func checkOpenAPISocket() bool {
	return ResolveOpenAPISocket() != "" || os.Getenv("TRIM_API_TOKEN") != ""
}
