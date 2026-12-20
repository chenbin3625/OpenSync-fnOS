package fnos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultOpenAPISocketPath = "/var/run/trim_open_gateway_apiscope.socket"
	openAPIDispatchPath      = "/api/v1/trimapp"
	defaultOpenAPIAppName    = "opensync"
	TrashDirName             = ".opensync_trash"
	TrashStampLayout         = "20060102-150405"
	maxOpenAPIResponseBytes  = 4 << 20
	maxCachedOpenAPIClients  = 16
)

var (
	openAPIReqSeq    atomic.Uint64
	openAPIClientsMu sync.Mutex
	openAPIClients   = make(map[string]*http.Client)
)

func openAPIClientForSocket(socketPath string) *http.Client {
	openAPIClientsMu.Lock()
	defer openAPIClientsMu.Unlock()
	if client, ok := openAPIClients[socketPath]; ok {
		return client
	}
	if len(openAPIClients) >= maxCachedOpenAPIClients {
		for k, old := range openAPIClients {
			if tr, ok := old.Transport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
			delete(openAPIClients, k)
			break
		}
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	transport := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(dctx, "unix", socketPath)
		},
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     60 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   5 * time.Second,
	}
	openAPIClients[socketPath] = client
	return client
}

func resolveOpenAPIAppName() string {
	if name := strings.TrimSpace(os.Getenv("TRIM_APPNAME")); name != "" {
		return name
	}
	return defaultOpenAPIAppName
}

func nextOpenAPIReqID() string {
	return fmt.Sprintf("opensync-%d-%d", time.Now().UnixNano(), openAPIReqSeq.Add(1))
}

func callTrimAppOpenAPI(ctx context.Context, socketPath, token, reqName string, params map[string]any) (any, error) {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" {
		return nil, errors.New("open api socket path is empty")
	}
	reqName = strings.TrimSpace(reqName)
	if reqName == "" {
		return nil, errors.New("open api req name is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	reqBody := make(map[string]any, len(params)+3)
	for k, v := range params {
		reqBody[k] = v
	}
	reqBody["req"] = reqName
	reqBody["reqId"] = nextOpenAPIReqID()
	reqBody["appName"] = resolveOpenAPIAppName()

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("encode open api %s request: %w", reqName, err)
	}

	client := openAPIClientForSocket(socketPath)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost"+openAPIDispatchPath, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build open api %s request: %w", reqName, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(token); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call open api %s: %w", reqName, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOpenAPIResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read open api %s response: %w", reqName, err)
	}
	if len(body) > maxOpenAPIResponseBytes {
		return nil, fmt.Errorf("open api %s response exceeds %d bytes", reqName, maxOpenAPIResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 256 {
			msg = msg[:256]
		}
		return nil, fmt.Errorf("open api %s HTTP %d: %s", reqName, resp.StatusCode, msg)
	}

	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("decode open api %s response: %w", reqName, err)
	}
	if err := checkTrimAppErrorEnvelope(reqName, decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

func checkTrimAppErrorEnvelope(reqName string, decoded any) error {
	obj, ok := decoded.(map[string]any)
	if !ok {
		return nil
	}
	rawCode, hasCode := obj["code"]
	if !hasCode || rawCode == nil {
		return nil
	}
	var code int64
	switch v := rawCode.(type) {
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return nil
		}
		code = n
	case float64:
		code = int64(v)
	default:
		return nil
	}
	if code == 0 {
		return nil
	}
	var msg string
	if s, ok := obj["msg"].(string); ok {
		msg = strings.TrimSpace(s)
	}
	if msg == "" {
		if s, ok := obj["message"].(string); ok {
			msg = strings.TrimSpace(s)
		}
	}
	if msg == "" {
		msg = "unknown error"
	}
	return fmt.Errorf("open api %s error %d: %s", reqName, code, msg)
}

// ResolveOpenAPISocket inspects known fnOS Open API socket environment variables and
// the default gateway socket path, returning the first existing socket path or "".
func ResolveOpenAPISocket() string {
	candidates := []string{
		strings.TrimSpace(os.Getenv("TRIM_API_SOCKET")),
		strings.TrimSpace(os.Getenv("FNNAS_GATEWAY_SOCKET")),
		defaultOpenAPISocketPath,
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

// QuerySharedAccessibleFolders calls fnOS Open API trim.file.getSharedAccessibleFolders
// via POST /api/v1/trimapp over the Unix domain socket and parses the response into
// clean, deduplicated absolute paths.
func QuerySharedAccessibleFolders(ctx context.Context, socketPath, token string) ([]string, error) {
	decoded, err := callTrimAppOpenAPI(ctx, socketPath, token, "trim.file.getSharedAccessibleFolders", nil)
	if err != nil {
		return nil, err
	}
	if decoded == nil {
		return []string{}, nil
	}
	return normalizeAbsPaths(extractFolderPaths(decoded)), nil
}

// ConvertPath calls fnOS Open API trim.file.convertPath via POST /api/v1/trimapp over
// the Unix domain socket to map a real filesystem path (e.g. /vol2/1000/docker) to a
// user-facing fnOS semantic display path (e.g. 存储空间 2/chenbin 的文件/docker).
func ConvertPath(ctx context.Context, socketPath, token, realPath string) (string, error) {
	realPath = strings.TrimSpace(realPath)
	if realPath == "" {
		return "", errors.New("real path is empty")
	}
	lang := strings.TrimSpace(os.Getenv("TRIM_SYS_LANGUAGE"))
	if lang == "" {
		lang = "zh-CN"
	}
	params := map[string]any{
		"data": map[string]any{
			"path":     []string{realPath},
			"language": lang,
		},
	}
	decoded, err := callTrimAppOpenAPI(ctx, socketPath, token, "trim.file.convertPath", params)
	if err != nil {
		return "", err
	}
	return parseConvertPathResponse(decoded)
}

func parseConvertPathResponse(decoded any) (string, error) {
	if decoded == nil {
		return "", errors.New("empty open api convertPath response")
	}
	raw := strings.TrimSpace(extractConvertedPath(decoded))
	if raw == "" {
		return "", errors.New("open api convertPath returned empty display path")
	}
	return path.Clean(raw), nil
}

func extractConvertedPath(v any) string {
	switch node := v.(type) {
	case string:
		return strings.TrimSpace(node)
	case []any:
		for _, item := range node {
			if p := extractConvertedPath(item); p != "" {
				return p
			}
		}
	case map[string]any:
		if dataVal, ok := node["data"]; ok && dataVal != nil {
			if p := extractConvertedPath(dataVal); p != "" {
				return p
			}
		}
		for _, key := range []string{"semanticPath", "semantic_path", "display_path", "displayPath", "virtual_path", "virtualPath", "paths", "items", "list", "path", "result"} {
			if raw, ok := node[key]; ok && raw != nil {
				if p := extractConvertedPath(raw); p != "" {
					return p
				}
			}
		}
	}
	return ""
}

func extractFolderPaths(v any) []string {
	switch node := v.(type) {
	case []any:
		return extractPathsFromArray(node)
	case map[string]any:
		// Prefer nested "data" wrapper first ({"data":{"folders":[...]}} or {"data":[...]}).
		if dataVal, ok := node["data"]; ok && dataVal != nil {
			if paths := extractFolderPaths(dataVal); paths != nil {
				return paths
			}
		}
		// Check direct array keys ({"folders":[...]}, {"paths":[...]}, {"list":[...]}, {"items":[...]}).
		for _, key := range []string{"folders", "paths", "list", "items"} {
			if arrVal, ok := node[key]; ok && arrVal != nil {
				if arr, ok := arrVal.([]any); ok {
					return extractPathsFromArray(arr)
				}
			}
		}
	}
	return nil
}

func extractPathsFromArray(arr []any) []string {
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		switch elem := item.(type) {
		case string:
			if p := strings.TrimSpace(elem); p != "" {
				out = append(out, p)
			}
		case map[string]any:
			for _, key := range []string{"path", "real_path", "folder", "dir", "mount_path"} {
				if raw, ok := elem[key]; ok {
					if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
						out = append(out, strings.TrimSpace(s))
						break
					}
				}
			}
		}
	}
	return out
}

func normalizeAbsPaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		clean := filepath.Clean(p)
		if !filepath.IsAbs(clean) {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	sort.Strings(out)
	return out
}

// DynamicAuthorizedRoots returns live shared folders discovered via fnOS Open API
// (/api/v1/trimapp -> trim.file.getSharedAccessibleFolders) so folders added or
// removed in fnOS App Center take effect immediately without restarting OpenSync.
// When the Open API gateway socket is unavailable or returns an error, it falls back
// to static AuthorizedRoots (TRIM_DATA_ACCESSIBLE_PATHS / --dev folders).
func (m *Manager) DynamicAuthorizedRoots(ctx context.Context) []string {
	if sock := ResolveOpenAPISocket(); sock != "" {
		baseCtx := ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		qctx, cancel := context.WithTimeout(baseCtx, 3*time.Second)
		dynamic, err := QuerySharedAccessibleFolders(qctx, sock, openAPIToken())
		cancel()
		if err == nil {
			if m.devMode && len(dynamic) == 0 {
				return m.AuthorizedRoots()
			}
			return normalizeAbsPaths(dynamic)
		}
	}

	return m.AuthorizedRoots()
}

// CleanupTrashDirs inspects <root>/.opensync_trash/ subdirectories for each task root
// and safely removes expired YYYYMMDD-HHMMSS timestamped subdirectories older than retentionDays.
// It never follows symlinks or escapes <root>/.opensync_trash.
func CleanupTrashDirs(taskRoots []string, retentionDays int) (int, error) {
	if retentionDays < 1 {
		retentionDays = 14
	}
	cutoff := time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour)

	roots := normalizeAbsPaths(taskRoots)
	deleted := 0
	var firstErr error

	for _, root := range roots {
		local, err := os.OpenRoot(root)
		if err != nil {
			if !os.IsNotExist(err) && firstErr == nil {
				firstErr = fmt.Errorf("open task root %s: %w", root, err)
			}
			continue
		}
		n, err := cleanupTrashRoot(local, cutoff)
		_ = local.Close()
		deleted += n
		if firstErr == nil && err != nil {
			firstErr = fmt.Errorf("clean trash in %s: %w", root, err)
		}
	}

	return deleted, firstErr
}

func cleanupTrashRoot(local *os.Root, cutoff time.Time) (int, error) {
	info, err := local.Lstat(TrashDirName)
	if os.IsNotExist(err) || (err == nil && !info.IsDir()) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	trash, err := local.OpenRoot(TrashDirName)
	if err != nil {
		return 0, err
	}
	defer trash.Close()
	opened, err := trash.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return 0, fmt.Errorf("trash directory changed while opening")
	}
	entries, err := fs.ReadDir(trash.FS(), ".")
	if err != nil {
		return 0, err
	}
	var deleted int
	var firstErr error
	for _, entry := range entries {
		stamp, err := time.Parse(TrashStampLayout, entry.Name())
		if err != nil || !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || (!stamp.Before(cutoff) && !info.ModTime().Before(cutoff)) {
			continue
		}
		current, err := trash.Lstat(entry.Name())
		if err != nil || !current.IsDir() || !os.SameFile(info, current) {
			continue
		}
		if err := trash.RemoveAll(entry.Name()); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		deleted++
	}
	return deleted, firstErr
}
