package ctfile

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type listItem struct {
	Key      json.RawMessage `json:"key"`
	Name     string          `json:"name"`
	Size     json.Number     `json:"size"`
	Date     json.RawMessage `json:"date"`
	MD5      string          `json:"md5"`
	Checksum string          `json:"checksum"`
}

func scalar(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var value string
		_ = json.Unmarshal(raw, &value)
		return value
	}
	return string(raw)
}

var serverTimeZone = time.FixedZone("CST", 8*60*60)

func (item listItem) entry(parentID, dir string, folderList bool) (provider.RemoteEntry, error) {
	key := scalar(item.Key)
	isDir := strings.HasPrefix(key, "d") || folderList
	prefix := byte('f')
	if isDir {
		prefix = 'd'
	}
	id := normalizeID(key, prefix)
	if id == "" || !provider.ValidRelativePath(item.Name) || strings.Contains(item.Name, "/") {
		return provider.RemoteEntry{}, errors.New("城通网盘目录列表包含无效的条目 ID 或名称")
	}
	entry := provider.RemoteEntry{
		RemoteID: id, ParentID: parentID, Name: item.Name, RelPath: path.Join(dir, item.Name), IsDir: isDir,
	}
	date := scalar(item.Date)
	if unix, err := strconv.ParseInt(date, 10, 64); err == nil && unix > 0 {
		entry.ModTime = time.Unix(unix, 0).UTC()
	} else if ts, err := time.Parse(time.RFC3339, date); err == nil {
		entry.ModTime = ts.UTC()
	} else if ts, err := time.ParseInLocation("2006-01-02 15:04:05", date, serverTimeZone); err == nil {
		entry.ModTime = ts.UTC()
	}
	if !isDir {
		size, err := item.Size.Int64()
		if err != nil || size < 0 {
			return provider.RemoteEntry{}, fmt.Errorf("城通网盘文件 %q 缺少有效的大小", item.Name)
		}
		entry.Size = size
		digest := item.MD5
		if digest == "" {
			digest, _, _ = strings.Cut(item.Checksum, "-")
		}
		if len(digest) == 32 {
			if _, err := hex.DecodeString(digest); err == nil {
				entry.HashAlgo, entry.Hash = provider.HashMD5, strings.ToLower(digest)
			}
		}
	}
	return entry, nil
}

func (c *Client) list(ctx context.Context, folderID, dir string, dirsOnly bool) ([]provider.RemoteEntry, error) {
	if !provider.FreshMetadataRequired(ctx) {
		if cached, ok := c.cache.getDir(folderID, dirsOnly); ok {
			return cached, nil
		}
	}
	entries, err := c.listRaw(ctx, folderID, dir, dirsOnly)
	if err != nil {
		return nil, err
	}
	if !provider.FreshMetadataRequired(ctx) {
		c.cache.setDir(folderID, dir, dirsOnly, entries)
	}
	return entries, nil
}

func (c *Client) listRaw(ctx context.Context, folderID, dir string, dirsOnly bool) ([]provider.RemoteEntry, error) {
	entries := make([]provider.RemoteEntry, 0)
	byID := make(map[string]provider.RemoteEntry)
	byName := make(map[string]string)
	fileListIDs := make(map[string]struct{})
	appendPage := func(raw json.RawMessage, folders bool) (int, error) {
		var items []listItem
		if err := json.Unmarshal(raw, &items); err != nil {
			return 0, fmt.Errorf("城通网盘目录 %q 缺少有效的列表: %w", dir, err)
		}
		for _, item := range items {
			entry, err := item.entry(folderID, dir, folders)
			if err != nil {
				return 0, err
			}
			if !folders {
				if _, ok := fileListIDs[entry.RemoteID]; ok {
					return 0, fmt.Errorf("城通网盘目录 %q 的分页重复返回条目 %q", dir, entry.RemoteID)
				}
				fileListIDs[entry.RemoteID] = struct{}{}
			}
			if previous, ok := byID[entry.RemoteID]; ok {
				// file/list can repeat directories already returned by folder/list.
				if entry.IsDir && previous.Name == entry.Name {
					continue
				}
				return 0, fmt.Errorf("城通网盘目录 %q 的列表包含冲突的条目 ID %q", dir, entry.RemoteID)
			}
			if _, ok := byName[entry.Name]; ok {
				return 0, fmt.Errorf("城通网盘目录 %q 包含同名条目 %q", dir, entry.Name)
			}
			byID[entry.RemoteID], byName[entry.Name] = entry, entry.RemoteID
			entries = append(entries, entry)
		}
		return len(items), nil
	}
	response, err := c.post(ctx, "/"+c.namespace+"/folder/list", map[string]any{"folder_id": folderID, "orderby": "az"})
	if err != nil {
		return nil, err
	}
	if _, err := appendPage(response.Results, true); err != nil {
		return nil, err
	}
	if dirsOnly {
		return entries, nil
	}
	start := 0
	for range 10000 {
		response, err := c.post(ctx, "/"+c.namespace+"/file/list", map[string]any{
			"folder_id": folderID, "orderby": "az", "start": start,
		})
		if err != nil {
			return nil, err
		}
		count, err := appendPage(response.Results, false)
		if err != nil {
			return nil, err
		}
		if count == 0 {
			return entries, nil
		}
		start += count
	}
	return nil, fmt.Errorf("城通网盘目录 %q 的分页未正常结束", dir)
}

func remotePath(raw string) (string, error) {
	if !provider.ValidTaskRoot(raw) {
		return "", fmt.Errorf("无效的城通网盘路径 %q", raw)
	}
	return strings.Trim(raw, "/"), nil
}

func child(entries []provider.RemoteEntry, name string) provider.RemoteEntry {
	for _, entry := range entries {
		if entry.Name == name {
			return entry
		}
	}
	return provider.RemoteEntry{}
}

func parentAncestors(dir string) []string {
	clean := strings.Trim(path.Clean("/"+dir), "/")
	if clean == "" || clean == "." {
		return nil
	}
	parts := strings.Split(clean, "/")
	out := make([]string, 0, len(parts))
	out = append(out, "")
	cur := ""
	for i := 0; i < len(parts)-1; i++ {
		if cur == "" {
			cur = parts[i]
		} else {
			cur += "/" + parts[i]
		}
		out = append(out, cur)
	}
	return out
}

func (c *Client) resolveDir(ctx context.Context, dir string, create bool) (provider.RemoteEntry, error) {
	if create && dir != "" {
		unlock := c.lockParents(parentAncestors(dir)...)
		defer unlock()
	}
	return c.resolveDirLocked(ctx, dir, create)
}

func (c *Client) resolveDirLocked(ctx context.Context, dir string, create bool) (provider.RemoteEntry, error) {
	parent := provider.RemoteEntry{RemoteID: c.rootID, Name: "/", IsDir: true}
	if dir == "" {
		return parent, nil
	}
	fresh := provider.FreshMetadataRequired(ctx)
	if !fresh {
		if cached, ok := c.cache.getPath(dir); ok {
			return cached, nil
		}
	}
	for name := range strings.SplitSeq(dir, "/") {
		nextRel := path.Join(parent.RelPath, name)
		if !fresh {
			if cached, ok := c.cache.getPath(nextRel); ok {
				parent = cached
				continue
			}
		}
		var (
			entry provider.RemoteEntry
			err   error
		)
		if create {
			entries, listErr := c.list(ctx, parent.RemoteID, parent.RelPath, true)
			if listErr != nil {
				return provider.RemoteEntry{}, listErr
			}
			entry = child(entries, name)
			if entry.RemoteID == "" {
				// Check for a file at this path before creating a folder of the same name.
				entries, listErr = c.listRaw(ctx, parent.RemoteID, parent.RelPath, false)
				if listErr != nil {
					return provider.RemoteEntry{}, listErr
				}
				entry = child(entries, name)
				if entry.RemoteID == "" {
					entry, err = c.createDir(ctx, parent, name)
					if err == nil {
						c.cache.invalidateDir(parent.RemoteID, parent.RelPath)
						c.cache.setPath(nextRel, entry)
					}
				}
			}
		} else {
			entries, listErr := c.list(ctx, parent.RemoteID, parent.RelPath, true)
			if listErr != nil {
				return provider.RemoteEntry{}, listErr
			}
			entry = child(entries, name)
			if entry.RemoteID == "" {
				return provider.RemoteEntry{}, fmt.Errorf("%w: %q", provider.ErrNotFound, dir)
			}
		}
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		if !entry.IsDir {
			return provider.RemoteEntry{}, fmt.Errorf("城通网盘路径 %q 已被文件占用", entry.RelPath)
		}
		parent = entry
	}
	return parent, nil
}

func (c *Client) createDir(ctx context.Context, parent provider.RemoteEntry, name string) (provider.RemoteEntry, error) {
	result, err := c.post(ctx, "/"+c.namespace+"/folder/create", map[string]any{
		"folder_id": parent.RemoteID, "name": name, "is_hidden": false,
	})
	id := normalizeID(scalar(result.FolderID), 'd')
	var apiErr *apiError
	if err != nil && !(errors.As(err, &apiErr) && apiErr.code == 403 && id != "" && id != "d0") {
		return provider.RemoteEntry{}, err
	}
	if id == "" || id == "d0" {
		return provider.RemoteEntry{}, errors.New("城通网盘创建目录后未返回有效的 ID")
	}
	return provider.RemoteEntry{
		RemoteID: id, ParentID: parent.RemoteID, RelPath: path.Join(parent.RelPath, name), Name: name, IsDir: true,
	}, nil
}

func (c *Client) List(ctx context.Context, remote string) ([]provider.RemoteEntry, error) {
	dir, err := remotePath(remote)
	if err != nil {
		return nil, err
	}
	parent, err := c.resolveDir(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	return c.list(ctx, parent.RemoteID, dir, false)
}

func (c *Client) Stat(ctx context.Context, remote string) (provider.RemoteEntry, error) {
	rel, err := remotePath(remote)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if rel == "" {
		return c.resolveDir(ctx, "", false)
	}
	entries, err := c.List(ctx, path.Dir("/"+rel))
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	entry := child(entries, path.Base(rel))
	if entry.RemoteID == "" {
		return provider.RemoteEntry{}, fmt.Errorf("%w: %q", provider.ErrNotFound, rel)
	}
	return entry, nil
}

func (c *Client) Mkdir(ctx context.Context, remote string) (provider.RemoteEntry, error) {
	rel, err := remotePath(remote)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	return c.resolveDir(ctx, rel, true)
}

func (c *Client) DownloadURL(ctx context.Context, remote string) (string, error) {
	entry, err := c.Stat(ctx, remote)
	if err != nil {
		return "", err
	}
	if entry.IsDir {
		return "", fmt.Errorf("%w: %q 是目录", provider.ErrUnsupported, remote)
	}
	result, err := c.postWithID(ctx, "/"+c.namespace+"/file/fetch_url", "file_id", entry.RemoteID, map[string]any{})
	if err != nil {
		return "", err
	}
	u, err := parseHTTPURL(result.DownloadURL)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func (c *Client) Open(ctx context.Context, remote string, offset int64) (io.ReadCloser, error) {
	if offset < 0 {
		return nil, errors.New("下载偏移不能为负数")
	}
	link, err := c.DownloadURL(ctx, remote)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, errors.New("无法构造城通网盘下载请求")
	}
	req.Header.Set("User-Agent", userAgent)
	if offset != 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	if err := c.pacer.Wait(ctx); err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("城通网盘下载失败: %w", transportError(err))
	}
	if offset == 0 && resp.StatusCode == http.StatusOK || offset != 0 && resp.StatusCode == http.StatusPartialContent &&
		strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", offset)) {
		c.pacer.OnSuccess()
		return resp.Body, nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return nil, c.rateLimit(resp)
	case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
		return nil, fmt.Errorf("%w: 城通网盘下载节点未返回所需的 Range", provider.ErrUnsupported)
	default:
		return nil, fmt.Errorf("城通网盘下载失败 (HTTP %d)", resp.StatusCode)
	}
}
