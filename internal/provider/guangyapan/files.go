package guangyapan

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	listPageSize = 100
	maxListPages = 10000
)

func cleanPath(raw string) (string, error) {
	if strings.ContainsAny(raw, "\\\x00") {
		return "", fmt.Errorf("无效的光鸭云盘路径: %q", raw)
	}
	clean := strings.Trim(raw, "/")
	if clean == "" {
		return "", nil
	}
	if !provider.ValidRelativePath(clean) {
		return "", fmt.Errorf("无效的光鸭云盘路径: %q", raw)
	}
	return clean, nil
}

func normalizeRootPath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	return cleanPath(raw)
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

func validObjectName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, "/\\\x00")
}

func (c *Client) getRootFolderID() string {
	c.rootMu.Lock()
	defer c.rootMu.Unlock()
	return strings.TrimSpace(c.rootFolderID)
}

func (c *Client) rootEntryLocked() provider.RemoteEntry {
	return provider.RemoteEntry{
		RemoteID: c.rootFolderID,
		Name:     "",
		RelPath:  "",
		IsDir:    true,
	}
}

func (c *Client) ensureRoot(ctx context.Context) (provider.RemoteEntry, error) {
	c.rootMu.Lock()
	defer c.rootMu.Unlock()
	if c.rootFolderID != "" || c.rootPath == "" {
		return c.rootEntryLocked(), nil
	}
	resolved, err := c.resolveConfiguredRoot(ctx)
	c.invalidateCache("")
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if !resolved.IsDir {
		return provider.RemoteEntry{}, fmt.Errorf("%w: 光鸭云盘 RootPath %q 不是目录", provider.ErrNotFound, c.rootPath)
	}
	c.rootFolderID = resolved.RemoteID
	return c.rootEntryLocked(), nil
}

func (c *Client) resolveConfiguredRoot(ctx context.Context) (provider.RemoteEntry, error) {
	parent := provider.RemoteEntry{RemoteID: "", IsDir: true}
	parentPath := ""
	for _, name := range strings.Split(c.rootPath, "/") {
		child, ok, err := c.findChild(ctx, parent.RemoteID, parentPath, name, true)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		if !ok {
			return provider.RemoteEntry{}, fmt.Errorf("%w: 光鸭云盘 RootPath %q 中的目录 %q 不存在", provider.ErrNotFound, c.rootPath, name)
		}
		if !child.IsDir {
			return provider.RemoteEntry{}, fmt.Errorf("%w: 光鸭云盘 RootPath %q 中的 %q 不是目录", provider.ErrNotFound, c.rootPath, name)
		}
		parent = child
		parentPath = joinRelPath(parentPath, name)
	}
	return parent, nil
}

func (c *Client) entryFromItem(parentPath string, item fileItem) (provider.RemoteEntry, bool) {
	if strings.TrimSpace(item.FileID) == "" || !validObjectName(item.FileName) {
		return provider.RemoteEntry{}, false
	}
	rel := joinRelPath(parentPath, item.FileName)
	if rel != "" && !provider.ValidRelativePath(rel) {
		return provider.RemoteEntry{}, false
	}
	modTime := unixOrZero(item.UTime)
	if modTime.IsZero() {
		modTime = unixOrZero(item.CTime)
	}
	return provider.RemoteEntry{
		RemoteID: item.FileID,
		ParentID: item.ParentID,
		Name:     item.FileName,
		RelPath:  rel,
		IsDir:    item.ResType == 2,
		Size:     item.FileSize,
		ModTime:  modTime,
	}, true
}

func (c *Client) listFolder(ctx context.Context, parentID, parentPath string) ([]provider.RemoteEntry, error) {
	gen := c.invalidateChildren(parentPath)
	entries := make([]provider.RemoteEntry, 0, listPageSize)
	seenIDs := make(map[string]struct{})
	seenNames := make(map[string]struct{})
	total := 0
	for page := 0; page < maxListPages; page++ {
		env, err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/get_file_list", map[string]any{
			"parentId": parentID,
			"page":     page,
			"pageSize": listPageSize,
			"orderBy":  3,
			"sortType": 1,
		})
		if err != nil {
			return nil, err
		}
		if err := c.checkOK(env, "list files"); err != nil {
			return nil, err
		}
		var data fileListData
		if len(env.Data) > 0 && string(env.Data) != "null" {
			if err := json.Unmarshal(env.Data, &data); err != nil {
				return nil, fmt.Errorf("解析光鸭云盘目录列表失败: %w", err)
			}
		}
		added := 0
		for _, item := range data.List {
			entry, ok := c.entryFromItem(parentPath, item)
			if !ok {
				continue
			}
			if entry.ParentID == "" {
				entry.ParentID = parentID
			}
			if entry.RemoteID != "" {
				if _, exists := seenIDs[entry.RemoteID]; exists {
					continue
				}
			}
			nameKey := entry.Name
			if _, exists := seenNames[nameKey]; exists {
				continue
			}
			if entry.RemoteID != "" {
				seenIDs[entry.RemoteID] = struct{}{}
			}
			seenNames[nameKey] = struct{}{}
			entries = append(entries, entry)
			added++
		}
		total = max(total, data.Total)
		if total > 0 && len(entries) >= total || total == 0 && len(data.List) < listPageSize {
			c.cacheEntriesIfUnchanged(parentPath, gen, entries)
			return entries, nil
		}
		if added == 0 {
			return nil, fmt.Errorf("光鸭云盘目录 %q 分页无进展，已读取 %d 项，预期 %d 项", parentPath, len(entries), total)
		}
	}
	return nil, fmt.Errorf("光鸭云盘目录 %q 超出分页限制", parentPath)
}

// verifyFolder checks that parentID is listable without walking the whole tree.
func (c *Client) verifyFolder(ctx context.Context, parentID string) error {
	env, err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/get_file_list", map[string]any{
		"parentId": parentID,
		"page":     0,
		"pageSize": 1,
		"orderBy":  3,
		"sortType": 1,
	})
	if err != nil {
		return err
	}
	return c.checkOK(env, "verify root folder")
}

func (c *Client) findChild(ctx context.Context, parentID, parentPath, name string, fresh bool) (provider.RemoteEntry, bool, error) {
	if !validObjectName(name) {
		return provider.RemoteEntry{}, false, fmt.Errorf("无效的光鸭云盘名称: %q", name)
	}
	if !fresh {
		if entry, complete, hit := c.cachedChild(parentPath, name); hit {
			if entry.RemoteID != "" {
				return entry, true, nil
			}
			if complete {
				return provider.RemoteEntry{}, false, nil
			}
		}
	}
	entries, err := c.listFolder(ctx, parentID, parentPath)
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

func (c *Client) resolvePath(ctx context.Context, remotePath string, fresh bool) (provider.RemoteEntry, error) {
	clean, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if clean == "" {
		return c.ensureRoot(ctx)
	}
	if entry, ok := c.cachedEntry(clean, fresh); ok {
		return entry, nil
	}
	parentPath, base := splitParentBase(clean)
	parent, err := c.resolvePath(ctx, parentPath, fresh)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if !parent.IsDir {
		return provider.RemoteEntry{}, fmt.Errorf("%w: %s", provider.ErrNotFound, clean)
	}
	entry, ok, err := c.findChild(ctx, parent.RemoteID, parentPath, base, fresh)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if !ok {
		return provider.RemoteEntry{}, fmt.Errorf("%w: %s", provider.ErrNotFound, clean)
	}
	return entry, nil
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

func (c *Client) downloadURL(ctx context.Context, fileID string) (string, error) {
	env, err := c.postAPI(ctx, "/nd.bizuserres.s/v1/get_res_download_url", map[string]any{
		"fileId": fileID,
	})
	if err != nil {
		return "", err
	}
	if err := c.checkOK(env, "get download url"); err != nil {
		return "", err
	}
	var data downloadData
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			return "", fmt.Errorf("解析光鸭云盘下载地址失败: %w", err)
		}
	}
	url := strings.TrimSpace(data.SignedURL)
	if url == "" {
		url = strings.TrimSpace(data.SignedURLLower)
	}
	if url == "" {
		url = strings.TrimSpace(data.DownloadURL)
	}
	if url == "" {
		return "", fmt.Errorf("%w: 光鸭云盘未返回下载链接", provider.ErrUnsupported)
	}
	return url, nil
}

// Open implements provider.Backend and supports byte offsets via HTTP Range.
func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	if offset < 0 {
		return nil, fmt.Errorf("无效的光鸭云盘下载偏移: %d", offset)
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
		link, err := c.downloadURL(ctx, entry.RemoteID)
		if err != nil {
			return nil, err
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
	if err := c.waitPacer(ctx); err != nil {
		return nil, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, false, fmt.Errorf("光鸭云盘下载链接无效: %w", err)
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "*/*")
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("光鸭云盘下载请求失败: %w", unwrapURLError(err))
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		c.pacerSuccess()
		return resp.Body, false, nil
	case http.StatusOK:
		if offset > 0 {
			if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
				_ = resp.Body.Close()
				if errors.Is(err, io.EOF) {
					c.pacerSuccess()
					return io.NopCloser(strings.NewReader("")), false, nil
				}
				return nil, false, fmt.Errorf("光鸭云盘跳过下载偏移失败: %w", err)
			}
		}
		c.pacerSuccess()
		return resp.Body, false, nil
	case http.StatusRequestedRangeNotSatisfiable:
		_ = resp.Body.Close()
		c.pacerSuccess()
		return io.NopCloser(strings.NewReader("")), false, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		return nil, true, &APIError{
			HTTPStatus: resp.StatusCode,
			Msg:        "下载链接已过期",
			Operation:  "GET download",
		}
	case http.StatusTooManyRequests:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		apiErr := newHTTPAPIError(resp.StatusCode, resp.Header, body, "GET download")
		if apiErr.Msg == "" {
			apiErr.Msg = "下载请求被限频"
		}
		c.pacerRateLimit(apiErr.RetryAfter)
		return nil, false, apiErr
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		return nil, false, newHTTPAPIError(resp.StatusCode, resp.Header, body, "GET download")
	}
}

func (c *Client) makeDirPath(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	clean, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	fresh := provider.FreshMetadataRequired(ctx)
	parent, err := c.ensureRoot(ctx)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if clean == "" {
		return parent, nil
	}
	parentPath := ""
	for _, name := range strings.Split(clean, "/") {
		if !validObjectName(name) {
			return provider.RemoteEntry{}, fmt.Errorf("无效的光鸭云盘目录名: %q", name)
		}
		child, ok, err := c.findChild(ctx, parent.RemoteID, parentPath, name, fresh)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		if ok {
			if !child.IsDir {
				return provider.RemoteEntry{}, fmt.Errorf("%w: 光鸭云盘路径 %q 中的 %q 不是目录", provider.ErrNotFound, clean, name)
			}
			parent = child
			parentPath = joinRelPath(parentPath, name)
			continue
		}
		env, createErr := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/create_dir", map[string]any{
			"parentId": parent.RemoteID,
			"dirName":  name,
		})
		if createErr != nil {
			if !isAlreadyExistsError(createErr) {
				return provider.RemoteEntry{}, createErr
			}
		} else if createErr = c.checkOK(env, "create directory"); createErr != nil && !isAlreadyExistsError(createErr) {
			return provider.RemoteEntry{}, createErr
		}
		var data createDirData
		if env != nil && len(env.Data) > 0 && string(env.Data) != "null" {
			_ = json.Unmarshal(env.Data, &data)
		}
		created := provider.RemoteEntry{
			RemoteID: data.FileID,
			ParentID: parent.RemoteID,
			Name:     name,
			RelPath:  joinRelPath(parentPath, name),
			IsDir:    true,
			ModTime:  time.Now().UTC(),
		}
		if created.RemoteID == "" {
			found, exists, findErr := c.findChild(ctx, parent.RemoteID, parentPath, name, true)
			if findErr != nil {
				return provider.RemoteEntry{}, findErr
			}
			if !exists {
				return provider.RemoteEntry{}, fmt.Errorf("光鸭云盘创建目录 %q 后未找到结果", created.RelPath)
			}
			created = found
		}
		if !created.IsDir {
			return provider.RemoteEntry{}, fmt.Errorf("%w: 光鸭云盘路径 %q 已存在同名文件", provider.ErrNotFound, created.RelPath)
		}
		c.cacheEntry(created.RelPath, created)
		parent = created
		parentPath = created.RelPath
	}
	return parent, nil
}

// Mkdir implements provider.Backend, recursively creating missing directories.
func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	return c.makeDirPath(ctx, remotePath)
}

func (c *Client) renameObject(ctx context.Context, entry provider.RemoteEntry, newName string) error {
	if strings.TrimSpace(entry.RemoteID) == "" {
		return fmt.Errorf("%w: 光鸭云盘文件 ID 为空", provider.ErrNotFound)
	}
	if !validObjectName(newName) {
		return fmt.Errorf("无效的光鸭云盘名称: %q", newName)
	}
	env, err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/rename", map[string]any{
		"fileId":  entry.RemoteID,
		"newName": newName,
	})
	if err != nil {
		return err
	}
	if err := c.checkOK(env, "rename"); err != nil {
		return err
	}
	oldPath := entry.RelPath
	parentPath, _ := splitParentBase(oldPath)
	updated := entry
	updated.Name = newName
	updated.RelPath = joinRelPath(parentPath, newName)
	c.invalidateChildren(parentPath)
	c.invalidateCache(oldPath)
	c.cacheEntry(updated.RelPath, updated)
	return nil
}

func (c *Client) deleteObject(ctx context.Context, entry provider.RemoteEntry) error {
	if strings.TrimSpace(entry.RemoteID) == "" {
		return fmt.Errorf("%w: 光鸭云盘文件 ID 为空", provider.ErrNotFound)
	}
	parentPath, _ := splitParentBase(entry.RelPath)
	defer func() {
		c.invalidateCache(entry.RelPath)
		c.invalidateChildren(parentPath)
	}()
	env, err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/delete_file", map[string]any{
		"fileIds": []string{entry.RemoteID},
	})
	if err != nil {
		return err
	}
	if err := c.checkOK(env, "delete"); err != nil {
		return err
	}
	taskID := envelopeTaskID(env)
	if err := c.waitTask(ctx, taskID); err != nil {
		return err
	}
	return nil
}

func envelopeTaskID(env *apiEnvelope) string {
	if env == nil || len(env.Data) == 0 || string(env.Data) == "null" {
		return ""
	}
	var data taskData
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return ""
	}
	return strings.TrimSpace(data.TaskID)
}

func (c *Client) waitTask(ctx context.Context, taskID string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx := ctx
	cancel := func() {}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		waitCtx, cancel = context.WithTimeout(ctx, defaultTaskTimeout)
	}
	defer cancel()

	interval := 300 * time.Millisecond
	for {
		if err := waitCtx.Err(); err != nil {
			return err
		}
		env, err := c.postAPI(waitCtx, "/nd.bizuserres.s/v1/get_task_status", map[string]any{"taskId": taskID})
		if err != nil {
			return err
		}
		if err := c.checkOK(env, "get task status"); err != nil {
			return err
		}
		var data taskStatusData
		if len(env.Data) > 0 && string(env.Data) != "null" {
			if err := json.Unmarshal(env.Data, &data); err != nil {
				return fmt.Errorf("解析光鸭云盘任务状态失败: %w", err)
			}
		}
		switch data.Status {
		case 2:
			return nil
		case -1, 3:
			return fmt.Errorf("光鸭云盘任务 %s 失败，status=%d", taskID, data.Status)
		}
		timer := time.NewTimer(interval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return waitCtx.Err()
		case <-timer.C:
		}
		if interval < 2*time.Second {
			interval += 200 * time.Millisecond
			if interval > 2*time.Second {
				interval = 2 * time.Second
			}
		}
	}
}

// Delete implements provider.Backend.
func (c *Client) Delete(ctx context.Context, remotePath string) error {
	clean, err := cleanPath(remotePath)
	if err != nil {
		return err
	}
	if clean == "" {
		return errors.New("光鸭云盘不允许删除根目录")
	}
	entry, err := c.resolvePath(ctx, clean, true)
	if err != nil {
		return err
	}
	return c.deleteObject(ctx, entry)
}

// DeleteIfUnchanged verifies the live entry against expected, checks directory
// emptiness when deleting a directory, and removes the verified object by ID.
func (c *Client) DeleteIfUnchanged(ctx context.Context, remotePath string, expected provider.RemoteEntry) error {
	clean, err := cleanPath(remotePath)
	if err != nil {
		return err
	}
	if clean == "" {
		return errors.New("光鸭云盘不允许删除根目录")
	}
	entry, err := c.resolvePath(ctx, clean, true)
	if err != nil {
		return err
	}
	if !provider.MatchesRemoteVersion(expected, entry) {
		return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, clean)
	}
	if entry.IsDir {
		children, err := c.listFolder(ctx, entry.RemoteID, clean)
		if err != nil {
			return err
		}
		if len(children) != 0 {
			return fmt.Errorf("%w: directory %q is no longer empty", provider.ErrRemoteChanged, clean)
		}
	}
	return c.deleteObject(ctx, entry)
}

// Move implements provider.Backend, supporting cross-directory moves and renames.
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
		return errors.New("光鸭云盘移动需要非空源路径和目标路径")
	}
	if src == dst {
		return nil
	}
	if strings.HasPrefix(dst, src+"/") {
		return fmt.Errorf("光鸭云盘不允许将目录 %q 移动到其子路径 %q", src, dst)
	}
	srcEntry, err := c.resolvePath(ctx, src, true)
	if err != nil {
		return err
	}
	srcParent, srcBase := splitParentBase(src)
	dstParent, dstBase := splitParentBase(dst)
	if !validObjectName(dstBase) {
		return fmt.Errorf("无效的光鸭云盘目标名称: %q", dstBase)
	}
	dstParentEntry, err := c.resolvePath(ctx, dstParent, true)
	if err != nil {
		return err
	}
	if !dstParentEntry.IsDir {
		return fmt.Errorf("%w: 移动目标父路径不是目录", provider.ErrNotFound)
	}

	defer func() {
		c.invalidateCache(src)
		c.invalidateCache(dst)
		c.invalidateChildren(srcParent)
		c.invalidateChildren(dstParent)
	}()

	updated := srcEntry
	if srcParent != dstParent {
		env, err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/move_file", map[string]any{
			"fileIds":  []string{srcEntry.RemoteID},
			"parentId": dstParentEntry.RemoteID,
		})
		if err != nil {
			return err
		}
		if err := c.checkOK(env, "move"); err != nil {
			return err
		}
		if err := c.waitTask(ctx, envelopeTaskID(env)); err != nil {
			return err
		}
		updated.ParentID = dstParentEntry.RemoteID
		updated.RelPath = joinRelPath(dstParent, srcBase)
	}
	if srcBase != dstBase {
		if err := c.renameObject(ctx, updated, dstBase); err != nil {
			return err
		}
	}
	return nil
}

// Copy implements provider.DirectoryCopier.
func (c *Client) Copy(ctx context.Context, srcPath, dstDir string) error {
	src, err := cleanPath(srcPath)
	if err != nil {
		return err
	}
	dst, err := cleanPath(dstDir)
	if err != nil {
		return err
	}
	if src == "" {
		return errors.New("光鸭云盘复制需要非空源路径")
	}
	srcEntry, err := c.resolvePath(ctx, src, provider.FreshMetadataRequired(ctx))
	if err != nil {
		return err
	}
	dstEntry, err := c.resolvePath(ctx, dst, provider.FreshMetadataRequired(ctx))
	if err != nil {
		return err
	}
	if !dstEntry.IsDir {
		return fmt.Errorf("%w: 复制目标不是目录", provider.ErrNotFound)
	}
	env, err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/copy_file", map[string]any{
		"fileIds":  []string{srcEntry.RemoteID},
		"parentId": dstEntry.RemoteID,
	})
	if err != nil {
		return err
	}
	if err := c.checkOK(env, "copy"); err != nil {
		return err
	}
	if err := c.waitTask(ctx, envelopeTaskID(env)); err != nil {
		return err
	}
	c.invalidateChildren(dst)
	return nil
}

// DeltaList is unsupported by GuangYaPan; callers should use List.
func (c *Client) DeltaList(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

func (c *Client) cacheNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) effectiveCacheTTL() time.Duration {
	if c.cacheTTL > 0 {
		return c.cacheTTL
	}
	return defaultCacheTTL
}

func (c *Client) ensureCacheLocked() {
	if c.dirCache == nil {
		c.dirCache = make(map[string]*cachedDir)
	}
	if c.dirOrder == nil {
		c.dirOrder = list.New()
	}
	if c.dirGens == nil {
		c.dirGens = make(map[string]uint64)
	}
}

func (c *Client) effectiveMaxDirs() int {
	if c.maxDirs > 0 {
		return c.maxDirs
	}
	return defaultDirCacheCapacity
}

func (c *Client) removeDirLocked(parent string) {
	if d, ok := c.dirCache[parent]; ok {
		if d.orderEl != nil {
			c.dirOrder.Remove(d.orderEl)
			d.orderEl = nil
		}
		delete(c.dirCache, parent)
	}
}

func (c *Client) evictDirsLocked(now time.Time) {
	limit := c.effectiveMaxDirs()
	if len(c.dirCache) < limit {
		return
	}
	for el := c.dirOrder.Back(); el != nil && len(c.dirCache) >= limit; {
		prev := el.Prev()
		key := el.Value.(string)
		if d, ok := c.dirCache[key]; ok && !d.expireAt.IsZero() && !now.Before(d.expireAt) {
			c.removeDirLocked(key)
		}
		el = prev
	}
	for len(c.dirCache) >= limit {
		tail := c.dirOrder.Back()
		if tail == nil {
			break
		}
		c.removeDirLocked(tail.Value.(string))
	}
}

func (c *Client) invalidateCache(prefix string) {
	prefix = strings.TrimRight(prefix, "/")
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.ensureCacheLocked()
	if prefix == "" {
		clear(c.dirCache)
		c.dirOrder.Init()
		for k := range c.dirGens {
			c.dirGens[k]++
		}
		return
	}
	parent, base := splitParentBase(prefix)
	if d, ok := c.dirCache[parent]; ok {
		delete(d.byName, base)
	}
	c.dirGens[parent]++
	descPrefix := prefix + "/"
	for key := range c.dirCache {
		if key == prefix || strings.HasPrefix(key, descPrefix) {
			c.removeDirLocked(key)
			c.dirGens[key]++
		}
	}
}

func (c *Client) invalidateChildren(parent string) uint64 {
	parent = strings.TrimRight(parent, "/")
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.ensureCacheLocked()
	c.dirGens[parent]++
	gen := c.dirGens[parent]
	c.removeDirLocked(parent)
	return gen
}

func (c *Client) cacheEntriesIfUnchanged(parent string, gen uint64, entries []provider.RemoteEntry) {
	parent = strings.TrimRight(parent, "/")
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.ensureCacheLocked()
	if c.dirGens[parent] != gen {
		return
	}
	now := c.cacheNow()
	if _, exists := c.dirCache[parent]; exists {
		c.removeDirLocked(parent)
	} else {
		c.evictDirsLocked(now)
	}
	byName := make(map[string]provider.RemoteEntry, len(entries))
	for _, entry := range entries {
		if entry.Name == "" {
			continue
		}
		byName[entry.Name] = entry
	}
	d := &cachedDir{
		byName:   byName,
		complete: true,
		expireAt: now.Add(c.effectiveCacheTTL()),
		gen:      gen,
	}
	d.orderEl = c.dirOrder.PushFront(parent)
	c.dirCache[parent] = d
}

func (c *Client) cacheEntry(path string, entry provider.RemoteEntry) {
	path = strings.TrimRight(path, "/")
	if path == "" {
		return
	}
	parent, base := splitParentBase(path)
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.ensureCacheLocked()
	now := c.cacheNow()
	d, ok := c.dirCache[parent]
	if !ok {
		c.evictDirsLocked(now)
		d = &cachedDir{
			byName:   make(map[string]provider.RemoteEntry),
			complete: false,
			expireAt: now.Add(c.effectiveCacheTTL()),
			gen:      c.dirGens[parent],
		}
		d.orderEl = c.dirOrder.PushFront(parent)
		c.dirCache[parent] = d
	} else if d.orderEl != nil {
		c.dirOrder.MoveToFront(d.orderEl)
	}
	d.byName[base] = entry
	if !d.complete {
		d.expireAt = now.Add(c.effectiveCacheTTL())
	}
}

func (c *Client) cachedChild(parent, name string) (provider.RemoteEntry, bool, bool) {
	parent = strings.TrimRight(parent, "/")
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.dirCache == nil {
		return provider.RemoteEntry{}, false, false
	}
	d, ok := c.dirCache[parent]
	if !ok {
		return provider.RemoteEntry{}, false, false
	}
	if !d.expireAt.IsZero() && !c.cacheNow().Before(d.expireAt) {
		c.removeDirLocked(parent)
		return provider.RemoteEntry{}, false, false
	}
	entry, found := d.byName[name]
	if found {
		return entry, d.complete, true
	}
	if d.complete {
		return provider.RemoteEntry{}, true, true
	}
	return provider.RemoteEntry{}, false, false
}

func (c *Client) cachedEntry(path string, fresh bool) (provider.RemoteEntry, bool) {
	if fresh || path == "" {
		return provider.RemoteEntry{}, false
	}
	parent, base := splitParentBase(strings.TrimRight(path, "/"))
	entry, _, hit := c.cachedChild(parent, base)
	if !hit || entry.RemoteID == "" {
		return provider.RemoteEntry{}, false
	}
	return entry, true
}
