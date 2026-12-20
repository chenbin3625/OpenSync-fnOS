package pikpak

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

var (
	_ provider.Backend         = (*Client)(nil)
	_ provider.DirectoryCopier = (*Client)(nil)
	_ provider.VersionedMover  = (*Client)(nil)
)

// Reserved names (.opensync.tmp.*) are skipped by the sync scanners, so a
// leftover backup or staging entry is never mistaken for user data.
const (
	swapBackupPrefix  = ".opensync.tmp.swap.pikpak."
	moveStagingPrefix = ".opensync.tmp.move.pikpak."
)

func cleanPath(raw string) (string, error) {
	if !provider.ValidTaskRoot(raw) {
		return "", fmt.Errorf("无效的 PikPak 路径 %q", raw)
	}
	return strings.Trim(raw, "/"), nil
}

func apiParentID(id string) string {
	if id == "root" {
		return ""
	}
	return id
}

func (c *Client) rootEntry() provider.RemoteEntry {
	id := c.rootID
	if id == "" {
		id = "root"
	}
	return provider.RemoteEntry{RemoteID: id, IsDir: true}
}

func parentPath(rel string) string {
	if index := strings.LastIndexByte(rel, '/'); index >= 0 {
		return rel[:index]
	}
	return ""
}

func normalizeParentID(parentID, fallback string) string {
	if strings.TrimSpace(parentID) != "" {
		return parentID
	}
	if fallback != "" {
		return fallback
	}
	return "root"
}

func (c *Client) entryFromFile(file *File, parentRel, parentID string) (provider.RemoteEntry, error) {
	if file == nil {
		return provider.RemoteEntry{}, errors.New("PikPak 返回了空文件条目")
	}
	name := file.Name
	if name == "" || !provider.ValidRelativePath(name) || strings.Contains(name, "/") {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 返回了无效名称 %q", provider.ErrRemoteChanged, name)
	}
	isDir := file.Kind == kindFolder
	if !isDir && file.Kind != kindFile {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 条目 %q 类型未知 %q", provider.ErrRemoteChanged, name, file.Kind)
	}
	size := int64(file.Size)
	if size < 0 {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 条目 %q 大小为负数", provider.ErrRemoteChanged, name)
	}
	if !isDir && file.Phase != "" && file.Phase != phaseComplete {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 条目 %q 尚未完成上传", provider.ErrRecoveryRequired, name)
	}
	modTime := file.ModifiedTime.Time()
	if modTime.IsZero() {
		modTime = file.CreatedTime.Time()
	}
	hash := strings.ToLower(strings.TrimSpace(file.Md5Checksum))
	hashAlgo := provider.HashNone
	if isDir || hash == "" {
		hash = ""
	} else {
		hashAlgo = provider.HashMD5
	}
	entry := provider.RemoteEntry{
		RemoteID: file.ID,
		ParentID: normalizeParentID(file.ParentID, normalizeParentID(parentID, c.rootEntry().RemoteID)),
		Name:     name,
		RelPath:  path.Join(parentRel, name),
		IsDir:    isDir,
		Size:     size,
		ModTime:  modTime,
		HashAlgo: hashAlgo,
		Hash:     hash,
		MimeType: file.MimeType,
	}
	return entry, nil
}

func (c *Client) listPage(ctx context.Context, parentID, kind, pageToken string) ([]*File, string, error) {
	query := url.Values{}
	query.Set("limit", strconv.Itoa(listLimit))
	query.Set("thumbnail_size", "SIZE_MEDIUM")
	query.Set("with_audit", "true")
	if parent := apiParentID(parentID); parent != "" {
		query.Set("parent_id", parent)
	}
	filters := map[string]any{
		"phase":   map[string]string{"eq": phaseComplete},
		"trashed": map[string]bool{"eq": false},
	}
	if kind != "" {
		filters["kind"] = map[string]string{"eq": kind}
	}
	filterJSON, err := json.Marshal(filters)
	if err != nil {
		return nil, "", err
	}
	query.Set("filters", string(filterJSON))
	if pageToken != "" {
		query.Set("page_token", pageToken)
	}
	var page FileList
	if err := c.doAPI(ctx, "列出目录", http.MethodGet, "/drive/v1/files", query, nil, &page, true); err != nil {
		return nil, "", err
	}
	return page.Files, page.NextPageToken, nil
}

func (c *Client) listAll(ctx context.Context, parentID, kind string) ([]*File, error) {
	var files []*File
	pageToken := ""
	seen := map[string]bool{}
	for page := 0; ; page++ {
		items, next, err := c.listPage(ctx, parentID, kind, pageToken)
		if err != nil {
			return nil, err
		}
		files = append(files, items...)
		if next == "" {
			return files, nil
		}
		if seen[next] {
			return nil, fmt.Errorf("%w: PikPak 分页令牌重复 %q", provider.ErrRemoteChanged, next)
		}
		seen[next] = true
		pageToken = next
		if page >= 10000 {
			return nil, fmt.Errorf("%w: PikPak 目录分页过多", provider.ErrRemoteChanged)
		}
	}
}

func (c *Client) listDir(ctx context.Context, parentID, parentRel, kind string) ([]provider.RemoteEntry, error) {
	fresh := provider.FreshMetadataRequired(ctx)
	if !fresh {
		if cached, ok := c.getCachedDir(parentID, kind); ok {
			return cached, nil
		}
	}
	gen := c.dirCacheSnapshotGen()
	files, err := c.listAll(ctx, parentID, kind)
	if err != nil {
		return nil, err
	}
	entries := make([]provider.RemoteEntry, 0, len(files))
	seenNames := make(map[string]bool, len(files))
	seenIDs := make(map[string]bool, len(files))
	for _, file := range files {
		entry, err := c.entryFromFile(file, parentRel, parentID)
		if err != nil {
			return nil, err
		}
		if seenNames[entry.Name] || (entry.RemoteID != "" && seenIDs[entry.RemoteID]) {
			return nil, fmt.Errorf("%w: PikPak 目录 %q 返回重复条目 %q", provider.ErrRemoteChanged, parentRel, entry.Name)
		}
		seenNames[entry.Name] = true
		if entry.RemoteID != "" {
			seenIDs[entry.RemoteID] = true
		}
		entries = append(entries, entry)
	}
	if kind == "" && !fresh {
		c.setCachedDir(parentID, gen, entries)
	}
	return entries, nil
}

func (c *Client) resolve(ctx context.Context, rel string) (provider.RemoteEntry, error) {
	entry := c.rootEntry()
	if rel == "" {
		return entry, nil
	}
	segments := strings.Split(rel, "/")
	for index, name := range segments {
		if !entry.IsDir {
			return provider.RemoteEntry{}, fmt.Errorf("%w: %s 不是目录", provider.ErrNotFound, entry.RelPath)
		}
		kind := ""
		if index < len(segments)-1 {
			kind = kindFolder
		}
		children, err := c.listDir(ctx, entry.RemoteID, entry.RelPath, kind)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		found := false
		for _, child := range children {
			if child.Name == name {
				entry = child
				found = true
				break
			}
		}
		if !found {
			return provider.RemoteEntry{}, fmt.Errorf("%w: %s", provider.ErrNotFound, path.Join(entry.RelPath, name))
		}
	}
	return entry, nil
}

func (c *Client) findChild(ctx context.Context, parentID, parentRel, name string) (provider.RemoteEntry, error) {
	children, err := c.listDir(ctx, parentID, parentRel, "")
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	for _, child := range children {
		if child.Name == name {
			return child, nil
		}
	}
	return provider.RemoteEntry{}, fmt.Errorf("%w: %s", provider.ErrNotFound, path.Join(parentRel, name))
}

// List lists direct children of a remote directory.
func (c *Client) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return nil, err
	}
	dir, err := c.resolve(ctx, rel)
	if err != nil {
		return nil, err
	}
	if !dir.IsDir {
		return nil, fmt.Errorf("%w: %s 不是目录", provider.ErrNotFound, rel)
	}
	return c.listDir(ctx, dir.RemoteID, dir.RelPath, "")
}

// Stat returns metadata for a path.
func (c *Client) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	return c.resolve(ctx, rel)
}

func (c *Client) getFile(ctx context.Context, fileID string) (*File, error) {
	query := url.Values{"thumbnail_size": {"SIZE_LARGE"}}
	var file File
	if err := c.doAPI(ctx, "读取文件", http.MethodGet, "/drive/v1/files/"+url.PathEscape(fileID), query, nil, &file, true); err != nil {
		return nil, err
	}
	if file.ID == "" {
		return nil, fmt.Errorf("%w: PikPak 文件 %s 缺少 ID", provider.ErrRemoteChanged, fileID)
	}
	return &file, nil
}

func downloadLinkFromFile(file *File) string {
	if file == nil {
		return ""
	}
	if file.Links != nil && file.Links.ApplicationOctetStream != nil &&
		strings.TrimSpace(file.Links.ApplicationOctetStream.URL) != "" {
		return strings.TrimSpace(file.Links.ApplicationOctetStream.URL)
	}
	if link := strings.TrimSpace(file.WebContentLink); link != "" {
		return link
	}
	for _, media := range file.Medias {
		if media != nil && media.Link != nil && strings.TrimSpace(media.Link.URL) != "" {
			return strings.TrimSpace(media.Link.URL)
		}
	}
	return ""
}

func validateDownloadURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("PikPak 下载链接不是 HTTP(S)")
	}
	if parsed.Host == "" || parsed.User != nil {
		return "", errors.New("PikPak 下载链接缺少有效主机")
	}
	return parsed.String(), nil
}

// Open opens a file at the requested byte offset.
func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return nil, err
	}
	entry, err := c.resolve(ctx, rel)
	if err != nil {
		return nil, err
	}
	if entry.IsDir {
		return nil, fmt.Errorf("PikPak 路径 %q 是目录", rel)
	}
	if entry.RemoteID == "" {
		return nil, fmt.Errorf("PikPak 文件 %q 缺少 ID", rel)
	}
	offset = max(offset, 0)
	if offset > 0 && offset >= entry.Size {
		return io.NopCloser(strings.NewReader("")), nil
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		file, err := c.getFile(ctx, entry.RemoteID)
		if err != nil {
			return nil, err
		}
		link := downloadLinkFromFile(file)
		if link == "" {
			return nil, fmt.Errorf("PikPak 文件 %q 没有可用下载链接", rel)
		}
		link, err = validateDownloadURL(link)
		if err != nil {
			return nil, fmt.Errorf("PikPak 文件 %q 下载链接无效: %w", rel, err)
		}
		body, err := c.openDownloadURL(ctx, link, offset, entry.Size)
		if err == nil {
			return body, nil
		}
		lastErr = err
		if !isExpiredLinkError(err) || attempt == 1 {
			break
		}
	}
	return nil, lastErr
}

type linkExpiredError struct{ err error }

func (e *linkExpiredError) Error() string { return e.err.Error() }
func (e *linkExpiredError) Unwrap() error { return e.err }

func isExpiredLinkError(err error) bool {
	var target *linkExpiredError
	return errors.As(err, &target)
}

func (c *Client) openDownloadURL(ctx context.Context, link string, offset, size int64) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Referer", "https://mypikpak.com/")
	req.Header.Set("Accept-Encoding", "identity")
	if offset > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
	}
	resp, err := c.downloadHTTP.Do(req)
	if err != nil {
		return nil, unwrapURLError(err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		if offset > 0 {
			drainAndClose(resp.Body)
			return nil, fmt.Errorf("%w: PikPak 下载服务忽略了 Range，需要从 0 重新下载", provider.ErrUnsupported)
		}
		return resp.Body, nil
	case http.StatusPartialContent:
		start, err := contentRangeStart(resp.Header.Get("Content-Range"))
		if err != nil || start != offset {
			drainAndClose(resp.Body)
			return nil, fmt.Errorf("%w: PikPak 返回了错误的 Content-Range", provider.ErrRemoteChanged)
		}
		return resp.Body, nil
	case http.StatusRequestedRangeNotSatisfiable:
		drainAndClose(resp.Body)
		if offset == size {
			return io.NopCloser(strings.NewReader("")), nil
		}
		return nil, fmt.Errorf("%w: PikPak 下载范围无效", provider.ErrRemoteChanged)
	case http.StatusUnauthorized, http.StatusForbidden:
		drainAndClose(resp.Body)
		return nil, &linkExpiredError{err: fmt.Errorf("PikPak 下载链接已过期 (HTTP %d)", resp.StatusCode)}
	case http.StatusTooManyRequests:
		drainAndClose(resp.Body)
		retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		if retryAfter <= 0 {
			retryAfter = 5 * time.Second
		}
		c.pacer.OnRateLimit(retryAfter)
		return nil, &provider.RateLimitError{RetryAfter: retryAfter, Message: "PikPak 下载被限频"}
	case http.StatusNotFound:
		drainAndClose(resp.Body)
		return nil, fmt.Errorf("%w: PikPak 下载文件不存在", provider.ErrNotFound)
	default:
		drainAndClose(resp.Body)
		return nil, fmt.Errorf("PikPak 下载失败: HTTP %d", resp.StatusCode)
	}
}

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 4096))
	_ = body.Close()
}

func contentRangeStart(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "bytes ") {
		return 0, errors.New("missing bytes prefix")
	}
	value := strings.TrimPrefix(raw, "bytes ")
	rangePart, _, found := strings.Cut(value, "/")
	if !found {
		return 0, errors.New("missing total size")
	}
	startRaw, _, found := strings.Cut(rangePart, "-")
	if !found {
		return 0, errors.New("missing range end")
	}
	return strconv.ParseInt(strings.TrimSpace(startRaw), 10, 64)
}

// Mkdir creates a directory path idempotently.
func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	unlock := c.lockParents(parentPath(rel))
	defer unlock()
	return c.mkdir(ctx, rel)
}

func (c *Client) mkdir(ctx context.Context, rel string) (provider.RemoteEntry, error) {
	entry := c.rootEntry()
	if rel == "" {
		return entry, nil
	}
	for _, name := range strings.Split(rel, "/") {
		if !entry.IsDir {
			return provider.RemoteEntry{}, fmt.Errorf("%w: %s 不是目录", provider.ErrRemoteChanged, entry.RelPath)
		}
		child, err := c.findChild(ctx, entry.RemoteID, entry.RelPath, name)
		if errors.Is(err, provider.ErrNotFound) {
			child, err = c.createFolder(ctx, entry, name)
		}
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		if !child.IsDir {
			return provider.RemoteEntry{}, fmt.Errorf("%w: %s 已存在同名文件", provider.ErrRemoteChanged, child.RelPath)
		}
		entry = child
	}
	return entry, nil
}

func (c *Client) createFolder(ctx context.Context, parent provider.RemoteEntry, name string) (provider.RemoteEntry, error) {
	payload := map[string]any{
		"kind":      kindFolder,
		"name":      name,
		"parent_id": apiParentID(parent.RemoteID),
	}
	var created NewFile
	err := c.doAPI(ctx, "创建目录", http.MethodPost, "/drive/v1/files", nil, payload, &created, false)
	c.invalidateDirCache(parent.RemoteID)
	if err == nil && created.File != nil && created.File.ID != "" {
		if created.File.Name == "" {
			created.File.Name = name
		}
		if created.File.Kind == "" {
			created.File.Kind = kindFolder
		}
		if created.File.ParentID == "" {
			created.File.ParentID = parent.RemoteID
		}
		return c.entryFromFile(created.File, parent.RelPath, parent.RemoteID)
	}
	if errors.Is(err, provider.ErrAuthExpired) || errors.Is(err, provider.ErrRateLimited) {
		return provider.RemoteEntry{}, err
	}
	child, findErr := c.findChild(ctx, parent.RemoteID, parent.RelPath, name)
	if findErr == nil {
		return child, nil
	}
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	return provider.RemoteEntry{}, fmt.Errorf("确认 PikPak 目录 %q: %w", path.Join(parent.RelPath, name), findErr)
}

func (c *Client) batchAction(ctx context.Context, op, action string, ids []string, toParentID string) error {
	if len(ids) == 0 {
		return nil
	}
	payload := batchRequest{IDs: ids}
	if toParentID != "" || action == "batchMove" || action == "batchCopy" {
		payload.To = map[string]string{"parent_id": apiParentID(toParentID)}
	}
	var result batchResponse
	err := c.doAPI(ctx, op, http.MethodPost, "/drive/v1/files:"+action, nil, payload, &result, false)
	c.invalidateAllDirCache()
	if err != nil {
		return err
	}
	if result.TaskID != "" {
		if err := c.waitTask(ctx, result.TaskID); err != nil {
			return err
		}
		c.invalidateAllDirCache()
	}
	return nil
}

func (c *Client) waitTask(ctx context.Context, taskID string) error {
	deadline := time.Now().Add(taskTimeout)
	for {
		if err := sleepContext(ctx, taskPollInterval); err != nil {
			return err
		}
		var task Task
		if err := c.doAPI(ctx, "等待任务", http.MethodGet, "/drive/v1/tasks/"+url.PathEscape(taskID), nil, nil, &task, true); err != nil {
			return err
		}
		switch task.Phase {
		case phaseComplete:
			return nil
		case phaseError:
			return fmt.Errorf("PikPak 任务 %s 失败: %s", taskID, strings.TrimSpace(task.Message))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: PikPak 任务 %s 超时", provider.ErrRecoveryRequired, taskID)
		}
	}
}

// Delete moves a file or directory to the PikPak trash.
func (c *Client) Delete(ctx context.Context, remotePath string) error {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return err
	}
	if rel == "" {
		return fmt.Errorf("%w: 无法删除 PikPak 连接根目录", provider.ErrUnsupported)
	}
	unlock := c.lockParents(parentPath(rel))
	defer unlock()
	freshCtx := provider.WithFreshMetadata(ctx)
	entry, err := c.resolve(freshCtx, rel)
	if err != nil {
		return err
	}
	if err := c.batchAction(freshCtx, "删除", "batchTrash", []string{entry.RemoteID}, ""); err != nil {
		return err
	}
	if _, err := c.resolve(freshCtx, rel); err == nil {
		return fmt.Errorf("%w: PikPak 未确认删除 %q", provider.ErrRecoveryRequired, rel)
	} else if !errors.Is(err, provider.ErrNotFound) {
		return fmt.Errorf("%w: 无法确认 PikPak 已删除 %q: %v", provider.ErrRecoveryRequired, rel, err)
	}
	return nil
}

func (c *Client) renameFile(ctx context.Context, fileID, name string) error {
	payload := map[string]string{"name": name}
	var file File
	err := c.doAPI(ctx, "重命名", http.MethodPatch, "/drive/v1/files/"+url.PathEscape(fileID), nil, payload, &file, false)
	c.invalidateAllDirCache()
	if err != nil {
		return err
	}
	if file.ID == "" {
		return fmt.Errorf("%w: PikPak 重命名响应缺少 ID", provider.ErrRecoveryRequired)
	}
	return nil
}

func (c *Client) moveToParent(ctx context.Context, entry provider.RemoteEntry, destination provider.RemoteEntry) (provider.RemoteEntry, error) {
	if entry.ParentID == destination.RemoteID {
		return entry, nil
	}
	if err := c.batchAction(ctx, "移动", "batchMove", []string{entry.RemoteID}, destination.RemoteID); err != nil {
		return provider.RemoteEntry{}, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		children, err := c.listDir(ctx, destination.RemoteID, destination.RelPath, "")
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		for _, child := range children {
			if child.RemoteID == entry.RemoteID {
				return child, nil
			}
		}
		if attempt < 2 {
			if err := sleepContext(ctx, time.Duration(attempt+1)*300*time.Millisecond); err != nil {
				return provider.RemoteEntry{}, err
			}
		}
	}
	return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 移动后未在目标目录找到 %q", provider.ErrRecoveryRequired, entry.Name)
}

// cleanupContext keeps rollback and verification running after the caller's
// context is cancelled, since a half-finished swap must not be abandoned.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

func (c *Client) childByID(ctx context.Context, dir provider.RemoteEntry, id string) (provider.RemoteEntry, bool, error) {
	children, err := c.listDir(ctx, dir.RemoteID, dir.RelPath, "")
	if err != nil {
		return provider.RemoteEntry{}, false, err
	}
	for _, child := range children {
		if child.RemoteID == id {
			return child, true, nil
		}
	}
	return provider.RemoteEntry{}, false, nil
}

// renameChecked renames id inside dir. An error response may still have been
// committed, so a fresh listing decides whether the rename took effect.
func (c *Client) renameChecked(ctx context.Context, dir provider.RemoteEntry, id, name string) error {
	err := c.renameFile(ctx, id, name)
	if err == nil {
		return nil
	}
	verifyCtx, cancel := cleanupContext(ctx)
	defer cancel()
	if current, found, inspectErr := c.childByID(verifyCtx, dir, id); inspectErr == nil && found && current.Name == name {
		return nil
	}
	return err
}

// restoreName makes sure id is named name inside dir again.
func (c *Client) restoreName(ctx context.Context, dir provider.RemoteEntry, id, name string) error {
	current, found, err := c.childByID(ctx, dir, id)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: PikPak 目录 %q 中找不到条目 %s", provider.ErrNotFound, dir.RelPath, id)
	}
	if current.Name == name {
		return nil
	}
	return c.renameFile(ctx, id, name)
}

// replaceInDir publishes replacement as name inside dir without losing the
// conflicting entry: conflict -> backup, replacement -> name, verify, then
// trash the backup. Any failure before verification restores the backup.
func (c *Client) replaceInDir(
	ctx context.Context,
	dir provider.RemoteEntry,
	conflict provider.RemoteEntry,
	replacement provider.RemoteEntry,
	name string,
) (provider.RemoteEntry, error) {
	target := path.Join(dir.RelPath, name)
	backup := swapBackupPrefix + randomHex(8)
	if err := c.renameChecked(ctx, dir, conflict.RemoteID, backup); err != nil {
		rollbackCtx, cancel := cleanupContext(ctx)
		defer cancel()
		if rbErr := c.restoreName(rollbackCtx, dir, conflict.RemoteID, name); rbErr != nil {
			return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 备份 %q 失败 (%v)，且无法确认原条目已恢复: %v",
				provider.ErrRecoveryRequired, target, err, rbErr)
		}
		return provider.RemoteEntry{}, err
	}

	finishCtx, cancel := cleanupContext(ctx)
	defer cancel()
	if err := c.renameChecked(ctx, dir, replacement.RemoteID, name); err != nil {
		if rbErr := c.restoreName(finishCtx, dir, conflict.RemoteID, name); rbErr != nil {
			return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 发布 %q 失败 (%v)，且无法把备份 %q 恢复: %v",
				provider.ErrRecoveryRequired, target, err, backup, rbErr)
		}
		return provider.RemoteEntry{}, err
	}

	children, err := c.listDir(finishCtx, dir.RemoteID, dir.RelPath, "")
	if err != nil {
		return provider.RemoteEntry{}, fmt.Errorf("%w: 无法确认 PikPak 已发布 %q，原条目保留为 %q: %v",
			provider.ErrRecoveryRequired, target, backup, err)
	}
	var (
		final       provider.RemoteEntry
		foundFinal  bool
		foundBackup bool
	)
	for _, child := range children {
		if child.Name == name && child.RemoteID == replacement.RemoteID {
			final, foundFinal = child, true
		}
		if child.Name == backup && child.RemoteID == conflict.RemoteID {
			foundBackup = true
		}
	}
	if !foundFinal || final.IsDir != replacement.IsDir || (!final.IsDir && final.Size != replacement.Size) {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 发布 %q 后元数据不一致，原条目保留为 %q",
			provider.ErrRecoveryRequired, target, backup)
	}
	if !foundBackup {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 覆盖 %q 时备份 %q 已变化", provider.ErrRecoveryRequired, target, backup)
	}
	if err := c.batchAction(finishCtx, "清理覆盖备份", "batchTrash", []string{conflict.RemoteID}, ""); err != nil {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 已发布 %q 但清理备份 %q 失败: %v",
			provider.ErrRecoveryRequired, target, backup, err)
	}
	return final, nil
}

// moveIntoDir moves entry from sourceDir into destination. With stage set the
// entry first takes a unique staging name, so it cannot collide with an
// unrelated entry that shares its current name in destination. A failed move
// puts the entry back under its original name in sourceDir.
func (c *Client) moveIntoDir(
	ctx context.Context,
	entry provider.RemoteEntry,
	sourceDir provider.RemoteEntry,
	destination provider.RemoteEntry,
	stage bool,
) (provider.RemoteEntry, error) {
	moving := entry
	if stage {
		staging := moveStagingPrefix + randomHex(8)
		if err := c.renameChecked(ctx, sourceDir, entry.RemoteID, staging); err != nil {
			rollbackCtx, cancel := cleanupContext(ctx)
			defer cancel()
			if rbErr := c.restoreName(rollbackCtx, sourceDir, entry.RemoteID, entry.Name); rbErr != nil {
				return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 暂存 %q 失败 (%v)，且无法恢复原名: %v",
					provider.ErrRecoveryRequired, entry.RelPath, err, rbErr)
			}
			return provider.RemoteEntry{}, err
		}
		moving.Name = staging
	}
	moved, err := c.moveToParent(ctx, moving, destination)
	if err == nil {
		return moved, nil
	}
	rollbackCtx, cancel := cleanupContext(ctx)
	defer cancel()
	// The move response is ambiguous: bring the entry back from wherever it is.
	if placed, found, inspectErr := c.childByID(rollbackCtx, destination, entry.RemoteID); inspectErr == nil && found {
		if undoErr := c.undoMove(rollbackCtx, placed, sourceDir, entry.Name); undoErr != nil {
			return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 移动 %q 失败 (%v)，且无法移回原位置: %v",
				provider.ErrRecoveryRequired, entry.RelPath, err, undoErr)
		}
		return provider.RemoteEntry{}, err
	}
	if rbErr := c.restoreName(rollbackCtx, sourceDir, entry.RemoteID, entry.Name); rbErr != nil {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 移动 %q 失败 (%v)，且无法恢复原名: %v",
			provider.ErrRecoveryRequired, entry.RelPath, err, rbErr)
	}
	return provider.RemoteEntry{}, err
}

// undoMove returns placed to dir under name.
func (c *Client) undoMove(ctx context.Context, placed provider.RemoteEntry, dir provider.RemoteEntry, name string) error {
	if _, err := c.moveToParent(ctx, placed, dir); err != nil {
		return err
	}
	return c.restoreName(ctx, dir, placed.RemoteID, name)
}

// Move renames or moves an entry within the same PikPak connection. An
// existing destination file is replaced only after the source is in place.
func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	return c.move(ctx, srcPath, dstPath, nil)
}

// MoveIfUnchanged implements provider.VersionedMover: the source must still
// match expected and the destination must be absent; nothing is overwritten.
func (c *Client) MoveIfUnchanged(ctx context.Context, srcPath, dstPath string, expected provider.RemoteEntry) error {
	return c.move(provider.WithFreshMetadata(ctx), srcPath, dstPath, &expected)
}

func hasVersionExpectation(expected provider.RemoteEntry) bool {
	return expected.IsDir ||
		expected.ETag != "" ||
		expected.Size != 0 ||
		expected.RemoteID != "" ||
		expected.ParentID != "" ||
		expected.Hash != "" ||
		!expected.ModTime.IsZero()
}

func (c *Client) move(ctx context.Context, srcPath, dstPath string, expected *provider.RemoteEntry) error {
	src, err := cleanPath(srcPath)
	if err != nil {
		return err
	}
	dst, err := cleanPath(dstPath)
	if err != nil {
		return err
	}
	if src == "" || dst == "" {
		return fmt.Errorf("%w: PikPak 不能移动连接根目录", provider.ErrUnsupported)
	}
	if src == dst && expected == nil {
		return nil
	}
	if strings.HasPrefix(dst, src+"/") {
		return fmt.Errorf("%w: 不能将 PikPak 目录移动到自身子目录", provider.ErrUnsupported)
	}
	unlock := c.lockParents(parentPath(src), parentPath(dst))
	defer unlock()
	ctx = provider.WithFreshMetadata(ctx)
	entry, err := c.resolve(ctx, src)
	if expected != nil && hasVersionExpectation(*expected) {
		if errors.Is(err, provider.ErrNotFound) || (err == nil && !provider.MatchesRemoteVersion(*expected, entry)) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, src)
		}
	}
	if err != nil {
		return err
	}
	if src == dst {
		return nil
	}
	if expected != nil {
		current, statErr := c.resolve(ctx, dst)
		if statErr == nil {
			if current.RemoteID == entry.RemoteID {
				return nil
			}
			return fmt.Errorf("%w: PikPak 目标 %q 已存在", provider.ErrRemoteChanged, dst)
		}
		if !errors.Is(statErr, provider.ErrNotFound) {
			return statErr
		}
	}
	destination, err := c.mkdir(ctx, parentPath(dst))
	if err != nil {
		return err
	}
	targetName := path.Base(dst)
	conflict, err := c.findChild(ctx, destination.RemoteID, destination.RelPath, targetName)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return err
	}
	if conflict.RemoteID != "" {
		if conflict.RemoteID == entry.RemoteID {
			return nil
		}
		if expected != nil || conflict.IsDir || entry.IsDir {
			return fmt.Errorf("%w: PikPak 目标 %q 已存在", provider.ErrRemoteChanged, dst)
		}
	}

	sourceDir := provider.RemoteEntry{RemoteID: entry.ParentID, RelPath: parentPath(src), IsDir: true}
	sameDir := entry.ParentID == destination.RemoteID
	placed := entry
	if !sameDir {
		stage := entry.Name != targetName || conflict.RemoteID != ""
		placed, err = c.moveIntoDir(ctx, entry, sourceDir, destination, stage)
		if err != nil {
			return err
		}
	}
	// Once the entry sits in destination, a failed publication sends it back.
	rollback := func(cause error) error {
		if sameDir || errors.Is(cause, provider.ErrRecoveryRequired) {
			return cause
		}
		rollbackCtx, cancel := cleanupContext(ctx)
		defer cancel()
		if undoErr := c.undoMove(rollbackCtx, placed, sourceDir, entry.Name); undoErr != nil {
			return fmt.Errorf("%w: PikPak 移动 %q 到 %q 失败 (%v)，且无法移回原位置: %v",
				provider.ErrRecoveryRequired, src, dst, cause, undoErr)
		}
		return cause
	}
	if conflict.RemoteID != "" {
		if _, err := c.replaceInDir(ctx, destination, conflict, placed, targetName); err != nil {
			return rollback(err)
		}
	} else if placed.Name != targetName {
		if err := c.renameChecked(ctx, destination, placed.RemoteID, targetName); err != nil {
			return rollback(err)
		}
	}
	movedFinal, err := c.resolve(ctx, dst)
	if err != nil {
		return fmt.Errorf("%w: 无法确认 PikPak 已移动 %q 到 %q: %v", provider.ErrRecoveryRequired, src, dst, err)
	}
	if movedFinal.RemoteID != entry.RemoteID {
		return fmt.Errorf("%w: PikPak 目标 %q 不是被移动的条目", provider.ErrRecoveryRequired, dst)
	}
	return nil
}

// Copy copies a file or directory into dstDir using the PikPak server-side copy API.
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
		return fmt.Errorf("%w: 无法复制 PikPak 连接根目录", provider.ErrUnsupported)
	}
	unlock := c.lockParents(dst)
	defer unlock()
	ctx = provider.WithFreshMetadata(ctx)
	entry, err := c.resolve(ctx, src)
	if err != nil {
		return err
	}
	destination, err := c.resolve(ctx, dst)
	if err != nil {
		return err
	}
	if !destination.IsDir {
		return fmt.Errorf("%w: PikPak 复制目标 %q 不是目录", provider.ErrNotFound, dst)
	}
	if _, err := c.findChild(ctx, destination.RemoteID, destination.RelPath, entry.Name); err == nil {
		return fmt.Errorf("%w: PikPak 复制目标 %q 已存在", provider.ErrRemoteChanged, path.Join(dst, entry.Name))
	} else if !errors.Is(err, provider.ErrNotFound) {
		return err
	}
	if err := c.batchAction(ctx, "复制", "batchCopy", []string{entry.RemoteID}, destination.RemoteID); err != nil {
		return err
	}
	var copied provider.RemoteEntry
	for attempt := 0; attempt < 3; attempt++ {
		copied, err = c.findChild(ctx, destination.RemoteID, destination.RelPath, entry.Name)
		if err == nil {
			break
		}
		if !errors.Is(err, provider.ErrNotFound) || attempt == 2 {
			return fmt.Errorf("%w: 无法确认 PikPak 复制结果 %q: %v", provider.ErrRecoveryRequired, path.Join(dst, entry.Name), err)
		}
		if sleepErr := sleepContext(ctx, time.Duration(attempt+1)*300*time.Millisecond); sleepErr != nil {
			return sleepErr
		}
	}
	if !entry.IsDir && (copied.IsDir || copied.Size != entry.Size) {
		return fmt.Errorf("%w: PikPak 复制结果 %q 元数据不一致", provider.ErrRecoveryRequired, copied.RelPath)
	}
	return nil
}

// DeltaList is unsupported by PikPak; callers should use paginated List.
func (c *Client) DeltaList(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}
