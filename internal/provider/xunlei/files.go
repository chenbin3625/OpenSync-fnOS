package xunlei

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const listFilter = `{"phase":{"eq":"PHASE_TYPE_COMPLETE"},"trashed":{"eq":false}}`

// ErrRootNotFound indicates that the configured root is not an available folder.
var ErrRootNotFound = fmt.Errorf("%w: 迅雷云盘根目录不存在或不是可用目录", provider.ErrNotFound)

func cleanPath(raw string) (string, error) {
	clean := strings.Trim(raw, "/")
	if clean == "" || clean == "." {
		return "", nil
	}
	if !provider.ValidRelativePath(clean) {
		return "", fmt.Errorf("无效的迅雷云盘路径: %q", raw)
	}
	return clean, nil
}

func splitParentBase(clean string) (parent, base string) {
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

func (c *Client) rootEntry() provider.RemoteEntry {
	return provider.RemoteEntry{
		RemoteID: c.rootFolderID,
		Name:     "",
		RelPath:  "",
		IsDir:    true,
	}
}

func (c *Client) entryFromItem(parentPath string, item fileItem) (provider.RemoteEntry, bool) {
	if item.ID == "" || item.Name == "" {
		return provider.RemoteEntry{}, false
	}
	if item.Trashed {
		return provider.RemoteEntry{}, false
	}
	if item.Kind != kindFile && item.Kind != kindFolder {
		return provider.RemoteEntry{}, false
	}
	rel := joinRelPath(parentPath, item.Name)
	if rel != "" && !provider.ValidRelativePath(rel) {
		return provider.RemoteEntry{}, false
	}
	modTime := item.ModifiedTime.Time
	if modTime.IsZero() {
		modTime = item.CreatedTime.Time
	}
	return provider.RemoteEntry{
		RemoteID: item.ID,
		ParentID: item.ParentID,
		Name:     item.Name,
		RelPath:  rel,
		IsDir:    item.isDir(),
		Size:     item.Size.Int64(),
		ModTime:  modTime.UTC(),
	}, true
}

func (c *Client) listFolder(ctx context.Context, parentID, parentPath string) ([]provider.RemoteEntry, error) {
	// Capture the mutation generation before paginating: a concurrent mutation
	// bumps it, and this listing must then not write back entries it observed earlier.
	gen := c.currentCacheGen()
	entries := make([]provider.RemoteEntry, 0, 64)
	seenTokens := make(map[string]struct{})
	pageToken := ""
	for {
		query := url.Values{
			"space":      {c.space},
			"__type":     {"drive"},
			"refresh":    {"true"},
			"__sync":     {"true"},
			"parent_id":  {parentID},
			"page_token": {pageToken},
			"with_audit": {"true"},
			"limit":      {"100"},
			"filters":    {listFilter},
		}
		if c.space != "" {
			for _, with := range []string{
				"withCategoryDiskMountPath",
				"withCategoryDriveCachePath",
				"withCategoryHistoryDownloadPath",
				"withReadOnlyFS",
			} {
				query.Add("with", with)
			}
		}
		var page fileListResponse
		if err := c.do(ctx, http.MethodGet, c.apiBaseURL+"/files", query, nil, &page, true); err != nil {
			return nil, mapBackendError(err)
		}
		for _, item := range page.Files {
			entry, ok := c.entryFromItem(parentPath, item)
			if !ok {
				continue
			}
			entries = append(entries, entry)
		}
		if page.NextPageToken == "" {
			break
		}
		if _, exists := seenTokens[page.NextPageToken]; exists {
			return nil, fmt.Errorf("%w: 迅雷云盘分页 token 重复", provider.ErrRecoveryRequired)
		}
		seenTokens[page.NextPageToken] = struct{}{}
		pageToken = page.NextPageToken
	}
	c.cacheDirIfUnchanged(gen, parentPath, entries)
	return entries, nil
}

func (c *Client) resolvePath(ctx context.Context, raw string, fresh bool) (provider.RemoteEntry, error) {
	clean, err := cleanPath(raw)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if clean == "" {
		return c.rootEntry(), nil
	}
	if entry, ok := c.cachedEntry(clean, fresh); ok {
		return entry, nil
	}
	parentPath, base := splitParentBase(clean)
	parentEntry, err := c.resolvePath(ctx, parentPath, fresh)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if !parentEntry.IsDir {
		return provider.RemoteEntry{}, fmt.Errorf("%w: %s", provider.ErrNotFound, clean)
	}
	entries, err := c.listFolder(ctx, parentEntry.RemoteID, parentPath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	for _, entry := range entries {
		if entry.Name == base {
			return entry, nil
		}
	}
	return provider.RemoteEntry{}, fmt.Errorf("%w: %s", provider.ErrNotFound, clean)
}

// List implements provider.Backend.
func (c *Client) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	clean, err := cleanPath(remotePath)
	if err != nil {
		return nil, err
	}
	entry, err := c.resolvePath(ctx, clean, provider.FreshMetadataRequired(ctx))
	if err != nil {
		return nil, err
	}
	if !entry.IsDir {
		return nil, fmt.Errorf("%w: %s 不是目录", provider.ErrNotFound, clean)
	}
	return c.listFolder(ctx, entry.RemoteID, clean)
}

// Stat implements provider.Backend.
func (c *Client) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	return c.resolvePath(ctx, remotePath, provider.FreshMetadataRequired(ctx))
}

func decodeFileBody(raw []byte) (fileItem, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fileItem{}, nil
	}
	var direct fileItem
	if err := json.Unmarshal(trimmed, &direct); err == nil &&
		(direct.ID != "" || direct.Kind == kindFile || direct.Kind == kindFolder) {
		return direct, nil
	}
	var wrapped struct {
		File *fileItem `json:"file"`
	}
	if err := json.Unmarshal(trimmed, &wrapped); err != nil {
		return fileItem{}, err
	}
	if wrapped.File == nil {
		return fileItem{}, errors.New("迅雷云盘响应缺少文件信息")
	}
	return *wrapped.File, nil
}

func (c *Client) getFile(ctx context.Context, id string) (fileItem, error) {
	if strings.TrimSpace(id) == "" {
		return fileItem{}, fmt.Errorf("%w: 迅雷云盘文件 ID 为空", provider.ErrNotFound)
	}
	var raw json.RawMessage
	query := url.Values{"space": {c.space}}
	if err := c.do(ctx, http.MethodGet, c.apiBaseURL+"/files/"+url.PathEscape(id), query, nil, &raw, true); err != nil {
		return fileItem{}, mapBackendError(err)
	}
	return decodeFileBody(raw)
}

// Mkdir implements provider.Backend, creating missing parent directories.
// Existing directories are reused, so concurrent or repeated calls are idempotent.
func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	clean, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if clean == "" {
		return c.rootEntry(), nil
	}
	c.mkdirMu.Lock()
	defer c.mkdirMu.Unlock()

	fresh := provider.FreshMetadataRequired(ctx)
	parent := c.rootEntry()
	parentPath := ""
	for _, name := range strings.Split(clean, "/") {
		if !provider.ValidRelativePath(name) {
			return provider.RemoteEntry{}, fmt.Errorf("无效的迅雷云盘目录名: %q", name)
		}
		child, ok, err := c.findChild(ctx, parent, parentPath, name, fresh)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		if !ok {
			child, err = c.createFolder(ctx, parent, parentPath, name)
			if err != nil {
				return provider.RemoteEntry{}, err
			}
		}
		if !child.IsDir {
			return provider.RemoteEntry{}, fmt.Errorf("%w: 迅雷云盘路径 %q 中的 %q 不是目录", provider.ErrNotFound, clean, name)
		}
		parent = child
		parentPath = child.RelPath
	}
	return parent, nil
}

// findChild looks up name directly under parent, using the path cache unless
// fresh metadata is required.
func (c *Client) findChild(ctx context.Context, parent provider.RemoteEntry, parentPath, name string, fresh bool) (provider.RemoteEntry, bool, error) {
	rel := joinRelPath(parentPath, name)
	if entry, ok := c.cachedEntry(rel, fresh); ok {
		return entry, true, nil
	}
	entries, err := c.listFolder(ctx, parent.RemoteID, parentPath)
	if err != nil {
		return provider.RemoteEntry{}, false, err
	}
	for _, entry := range entries {
		if entry.Name == name {
			return entry, true, nil
		}
	}
	return provider.RemoteEntry{}, false, nil
}

func (c *Client) createFolder(ctx context.Context, parent provider.RemoteEntry, parentPath, name string) (provider.RemoteEntry, error) {
	var raw json.RawMessage
	payload := map[string]any{
		"kind":      kindFolder,
		"name":      name,
		"parent_id": parent.RemoteID,
		"space":     c.space,
	}
	createErr := c.do(ctx, http.MethodPost, c.apiBaseURL+"/files", nil, payload, &raw, true)
	c.invalidateChildren(parentPath)
	rel := joinRelPath(parentPath, name)
	if createErr != nil {
		// Another writer may have created the same folder; reuse it if so.
		existing, ok, err := c.findChild(ctx, parent, parentPath, name, true)
		if err == nil && ok {
			return existing, nil
		}
		return provider.RemoteEntry{}, mapBackendError(createErr)
	}
	item, _ := decodeFileBody(raw)
	if item.ID == "" {
		existing, ok, err := c.findChild(ctx, parent, parentPath, name, true)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		if !ok {
			return provider.RemoteEntry{}, fmt.Errorf("%w: 迅雷云盘创建目录 %q 后未找到结果", provider.ErrRecoveryRequired, rel)
		}
		return existing, nil
	}
	entry := provider.RemoteEntry{
		RemoteID: item.ID,
		ParentID: parent.RemoteID,
		Name:     name,
		RelPath:  rel,
		IsDir:    true,
		ModTime:  time.Now().UTC(),
	}
	c.cacheEntry(rel, entry)
	return entry, nil
}

// Delete implements provider.Backend by moving the entry to the Xunlei trash.
func (c *Client) Delete(ctx context.Context, remotePath string) error {
	clean, err := cleanPath(remotePath)
	if err != nil {
		return err
	}
	if clean == "" {
		return errors.New("迅雷云盘不允许删除根目录")
	}
	entry, err := c.resolvePath(ctx, clean, true)
	if err != nil {
		return err
	}
	query := url.Values{"space": {c.space}}
	err = c.do(ctx, http.MethodPatch, c.apiBaseURL+"/files/"+url.PathEscape(entry.RemoteID)+"/trash", query, map[string]any{}, nil, true)
	if err != nil {
		return mapBackendError(err)
	}
	parentPath, _ := splitParentBase(clean)
	c.invalidateCache(parentPath)
	return nil
}

func (c *Client) rename(ctx context.Context, id, name string) error {
	payload := map[string]any{"name": name, "space": c.space}
	if err := c.do(ctx, http.MethodPatch, c.apiBaseURL+"/files/"+url.PathEscape(id), nil, payload, nil, true); err != nil {
		return mapBackendError(err)
	}
	return nil
}

func (c *Client) batchMove(ctx context.Context, id, parentID string) error {
	payload := map[string]any{
		"to":    map[string]string{"parent_id": parentID},
		"ids":   []string{id},
		"space": c.space,
	}
	if err := c.do(ctx, http.MethodPost, c.apiBaseURL+"/files:batchMove", nil, payload, nil, true); err != nil {
		return mapBackendError(err)
	}
	return nil
}

// Move implements provider.Backend, supporting rename, cross-directory move, or both.
func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	src, err := cleanPath(srcPath)
	if err != nil {
		return err
	}
	dst, err := cleanPath(dstPath)
	if err != nil {
		return err
	}
	if src == "" || dst == "" {
		return errors.New("迅雷云盘移动需要非空源路径和目标路径")
	}
	if src == dst {
		return nil
	}
	if strings.HasPrefix(dst, src+"/") {
		return fmt.Errorf("迅雷云盘不能将目录 %q 移动到其自身子目录 %q 下", src, dst)
	}
	srcEntry, err := c.resolvePath(ctx, src, true)
	if err != nil {
		return err
	}
	if _, err := c.resolvePath(ctx, dst, true); err == nil {
		return fmt.Errorf("%w: 目标路径 %q 已存在", provider.ErrRemoteChanged, dst)
	} else if !errors.Is(err, provider.ErrNotFound) {
		return err
	}
	srcParent, srcBase := splitParentBase(src)
	dstParent, dstBase := splitParentBase(dst)
	if !provider.ValidRelativePath(dstBase) {
		return fmt.Errorf("无效的迅雷云盘目标名称: %q", dstBase)
	}
	origParentID := srcEntry.ParentID
	if srcParent != dstParent && srcBase != dstBase && origParentID == "" {
		if srcParent == "" {
			origParentID = c.rootFolderID
		} else {
			origParent, err := c.resolvePath(ctx, srcParent, true)
			if err != nil {
				return err
			}
			origParentID = origParent.RemoteID
		}
	}
	// Once a mutation may have been sent, stale paths must be cleared even if a
	// later step (for example the rename after a cross-directory move) fails.
	defer func() {
		c.invalidateCache(srcParent)
		if dstParent != srcParent {
			c.invalidateCache(dstParent)
		}
	}()
	moved := false
	if srcParent != dstParent {
		if dstParent == "" {
			if err := c.batchMove(ctx, srcEntry.RemoteID, c.rootFolderID); err != nil {
				return err
			}
		} else {
			parentEntry, err := c.resolvePath(ctx, dstParent, true)
			if err != nil {
				return err
			}
			if !parentEntry.IsDir {
				return fmt.Errorf("%w: 目标父路径不是目录", provider.ErrNotFound)
			}
			if err := c.batchMove(ctx, srcEntry.RemoteID, parentEntry.RemoteID); err != nil {
				return err
			}
		}
		moved = true
	}
	if srcBase != dstBase {
		if err := c.rename(ctx, srcEntry.RemoteID, dstBase); err != nil {
			if moved {
				rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancel()
				if rbErr := c.batchMove(rollbackCtx, srcEntry.RemoteID, origParentID); rbErr != nil {
					return fmt.Errorf("%w: 迅雷云盘跨目录移动后重命名失败且回滚失败: %v", provider.ErrRecoveryRequired, errors.Join(err, rbErr))
				}
			}
			return err
		}
	}
	return nil
}

// Copy implements provider.DirectoryCopier via the server-side batch copy API.
func (c *Client) Copy(ctx context.Context, srcPath, dstDir string) error {
	src, err := cleanPath(srcPath)
	if err != nil {
		return err
	}
	dst, err := cleanPath(dstDir)
	if err != nil {
		return err
	}
	srcEntry, err := c.resolvePath(ctx, src, true)
	if err != nil {
		return err
	}
	dstEntry, err := c.resolvePath(ctx, dst, true)
	if err != nil {
		return err
	}
	if !dstEntry.IsDir {
		return fmt.Errorf("%w: 复制目标不是目录", provider.ErrNotFound)
	}
	payload := map[string]any{
		"to":    map[string]string{"parent_id": dstEntry.RemoteID},
		"ids":   []string{srcEntry.RemoteID},
		"space": c.space,
	}
	if err := c.do(ctx, http.MethodPost, c.apiBaseURL+"/files:batchCopy", nil, payload, nil, true); err != nil {
		return mapBackendError(err)
	}
	c.invalidateCache(dst)
	return nil
}

// Open implements provider.Backend and supports byte offsets via HTTP Range.
func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	if offset < 0 {
		return nil, fmt.Errorf("无效的迅雷云盘下载偏移: %d", offset)
	}
	entry, err := c.resolvePath(ctx, remotePath, provider.FreshMetadataRequired(ctx))
	if err != nil {
		return nil, err
	}
	if entry.IsDir {
		return nil, fmt.Errorf("%w: %s 不是文件", provider.ErrNotFound, remotePath)
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		item, err := c.getFile(ctx, entry.RemoteID)
		if err != nil {
			return nil, err
		}
		link := strings.TrimSpace(item.WebContentLink)
		if link == "" {
			for _, media := range item.Medias {
				if candidate := strings.TrimSpace(media.Link.URL); candidate != "" {
					link = candidate
					break
				}
			}
		}
		if link == "" {
			return nil, fmt.Errorf("%w: 迅雷云盘未返回下载链接", provider.ErrUnsupported)
		}
		reader, retry, err := c.openDownload(ctx, link, offset)
		if err == nil {
			return reader, nil
		}
		lastErr = err
		if !retry || attempt == 1 {
			break
		}
	}
	return nil, lastErr
}

func (c *Client) openDownload(ctx context.Context, link string, offset int64) (io.ReadCloser, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, false, fmt.Errorf("迅雷云盘下载链接无效: %w", err)
	}
	req.Header.Set("User-Agent", c.downloadUserAgent)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := c.doPacedWithClient(req, c.httpClient)
	if err != nil {
		return nil, false, fmt.Errorf("迅雷云盘下载请求失败: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if offset > 0 {
			if rawRange := strings.TrimSpace(resp.Header.Get("Content-Range")); rawRange != "" {
				start, ok := parseContentRangeStart(rawRange)
				if !ok || start != offset {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
					_ = resp.Body.Close()
					return nil, false, fmt.Errorf("迅雷云盘下载返回了错误的区间 %q（期望起点 %d）", rawRange, offset)
				}
			}
		}
		c.pacer.OnSuccess()
		return resp.Body, false, nil
	case http.StatusOK:
		c.pacer.OnSuccess()
		if offset > 0 {
			if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
				_ = resp.Body.Close()
				if errors.Is(err, io.EOF) {
					return io.NopCloser(strings.NewReader("")), false, nil
				}
				return nil, false, fmt.Errorf("迅雷云盘跳过下载偏移失败: %w", err)
			}
		}
		return resp.Body, false, nil
	case http.StatusRequestedRangeNotSatisfiable:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		return io.NopCloser(strings.NewReader("")), false, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		return nil, true, fmt.Errorf("%w: 迅雷云盘下载链接已过期", provider.ErrAuthExpired)
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		return nil, false, mapBackendError(&APIError{
			StatusCode: resp.StatusCode,
			Message:    http.StatusText(resp.StatusCode),
			Operation:  "GET download",
		})
	}
}

func parseContentRangeStart(raw string) (int64, bool) {
	if !strings.HasPrefix(strings.ToLower(raw), "bytes ") {
		return 0, false
	}
	rangePart, _, ok := strings.Cut(raw[len("bytes "):], "/")
	if !ok {
		return 0, false
	}
	startRaw, _, ok := strings.Cut(rangePart, "-")
	if !ok {
		return 0, false
	}
	start, err := strconv.ParseInt(strings.TrimSpace(startRaw), 10, 64)
	return start, err == nil
}

// DeltaList is unsupported by Xunlei Pan; callers should use paginated List.
func (c *Client) DeltaList(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

// TestConnection verifies the current access token and any configured root folder.
func (c *Client) TestConnection(ctx context.Context) error {
	err := c.do(ctx, http.MethodGet, c.authBaseURL+"/user/me", nil, nil, nil, true)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		err = c.do(ctx, http.MethodGet, c.apiBaseURL+"/about", nil, nil, nil, true)
	}
	if err != nil || c.rootFolderID == "" {
		return mapBackendError(err)
	}
	item, err := c.getFile(ctx, c.rootFolderID)
	if errors.Is(err, provider.ErrNotFound) {
		return ErrRootNotFound
	}
	if err != nil {
		return fmt.Errorf("检查迅雷云盘根目录: %w", err)
	}
	if item.ID != c.rootFolderID || !item.isDir() || item.Trashed {
		return ErrRootNotFound
	}
	return nil
}
