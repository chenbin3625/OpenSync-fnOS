package wopan

import (
	"context"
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

var wopanTimeZone = time.FixedZone("UTC+8", 8*60*60)

type listedFile struct {
	ID         string `json:"id"`
	FID        string `json:"fid"`
	Name       string `json:"name"`
	Type       int    `json:"type"`
	Size       int64  `json:"size"`
	CreateTime string `json:"createTime"`
}

type item struct {
	provider.RemoteEntry
	fid string
}

func cleanPath(raw string) (string, error) {
	if !provider.ValidTaskRoot(raw) {
		return "", fmt.Errorf("无效的沃盘路径 %q", raw)
	}
	return strings.Trim(raw, "/"), nil
}

func (c *Client) fileParams() map[string]any {
	params := map[string]any{"spaceType": c.spaceType, "clientId": clientID}
	if c.familyID != "" {
		params["familyId"] = c.familyID
	}
	return params
}

func (c *Client) listPage(ctx context.Context, id string, page int) ([]listedFile, error) {
	params := c.fileParams()
	params["parentDirectoryId"] = id
	params["pageNum"] = page
	params["pageSize"] = pageSize
	params["sortRule"] = 0
	var data struct {
		Files json.RawMessage `json:"files"`
	}
	if err := c.home(ctx, "QueryAllFiles", params, &data, true); err != nil {
		return nil, err
	}
	if len(data.Files) == 0 {
		return nil, errors.New("沃盘目录响应缺少 files 字段")
	}
	var files []listedFile
	if err := json.Unmarshal(data.Files, &files); err != nil {
		return nil, fmt.Errorf("解析沃盘目录列表: %w", err)
	}
	return files, nil
}

func itemFromListedFile(id, rel string, file listedFile) (item, error) {
	if file.ID == "" || !provider.ValidRelativePath(file.Name) || strings.Contains(file.Name, "/") || file.Size < 0 {
		return item{}, fmt.Errorf("沃盘目录 %q 返回了无效条目 %q", rel, file.Name)
	}
	entry := provider.RemoteEntry{
		RemoteID: file.ID, ParentID: id, Name: file.Name, RelPath: path.Join(rel, file.Name),
		IsDir: file.Type == 0, Size: file.Size,
	}
	if file.CreateTime != "" {
		var err error
		entry.ModTime, err = time.ParseInLocation("20060102150405", file.CreateTime, wopanTimeZone)
		if err != nil {
			return item{}, fmt.Errorf("解析沃盘条目 %q 的时间: %w", entry.RelPath, err)
		}
	}
	return item{RemoteEntry: entry, fid: file.FID}, nil
}

func (c *Client) listByID(ctx context.Context, id, rel string) ([]item, error) {
	gen := c.currentCacheGen()
	var entries []item
	seenIDs := make(map[string]bool)
	seenNames := make(map[string]bool)
	for page := 0; ; page++ {
		files, err := c.listPage(ctx, id, page)
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			it, err := itemFromListedFile(id, rel, file)
			if err != nil {
				return nil, err
			}
			if seenIDs[it.RemoteID] || seenNames[it.Name] {
				return nil, fmt.Errorf("%w: 沃盘目录 %q 返回重复条目 %q", provider.ErrRemoteChanged, rel, it.Name)
			}
			seenIDs[it.RemoteID], seenNames[it.Name] = true, true
			entries = append(entries, it)
		}
		if len(files) < pageSize {
			c.cacheDirItemsIfUnchanged(gen, id, entries)
			return entries, nil
		}
	}
}

func (c *Client) findChild(ctx context.Context, parentID, parentPath, name string) (item, error) {
	if cached, ok := c.cachedDirItems(parentID, provider.FreshMetadataRequired(ctx)); ok {
		for _, entry := range cached {
			if entry.Name == name {
				return entry, nil
			}
		}
		return item{}, fmt.Errorf("%w: %s", provider.ErrNotFound, path.Join(parentPath, name))
	}
	gen := c.currentCacheGen()
	var entries []item
	seenIDs := make(map[string]bool)
	seenNames := make(map[string]bool)
	for page := 0; ; page++ {
		files, err := c.listPage(ctx, parentID, page)
		if err != nil {
			return item{}, err
		}
		for _, file := range files {
			it, err := itemFromListedFile(parentID, parentPath, file)
			if err != nil {
				return item{}, err
			}
			if seenIDs[it.RemoteID] || seenNames[it.Name] {
				return item{}, fmt.Errorf("%w: 沃盘目录 %q 返回重复条目 %q", provider.ErrRemoteChanged, parentPath, it.Name)
			}
			seenIDs[it.RemoteID], seenNames[it.Name] = true, true
			if it.Name == name {
				return it, nil
			}
			entries = append(entries, it)
		}
		if len(files) < pageSize {
			c.cacheDirItemsIfUnchanged(gen, parentID, entries)
			return item{}, fmt.Errorf("%w: %s", provider.ErrNotFound, path.Join(parentPath, name))
		}
	}
}

func (c *Client) resolve(ctx context.Context, rel string) (item, error) {
	entry := item{RemoteEntry: provider.RemoteEntry{RemoteID: c.rootID, IsDir: true}}
	if rel == "" {
		return entry, nil
	}
	for name := range strings.SplitSeq(rel, "/") {
		if !entry.IsDir {
			return item{}, fmt.Errorf("%w: %s 不是目录", provider.ErrNotFound, entry.RelPath)
		}
		var err error
		entry, err = c.findChild(ctx, entry.RemoteID, entry.RelPath, name)
		if err != nil {
			return item{}, err
		}
	}
	return entry, nil
}

func (c *Client) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return nil, err
	}
	c.session.MutationMu.RLock()
	defer c.session.MutationMu.RUnlock()
	dir, err := c.resolve(ctx, rel)
	if err != nil {
		return nil, err
	}
	if !dir.IsDir {
		return nil, fmt.Errorf("%w: %s 不是目录", provider.ErrNotFound, rel)
	}
	entries, err := c.listByID(ctx, dir.RemoteID, rel)
	if err != nil {
		return nil, err
	}
	out := make([]provider.RemoteEntry, 0, len(entries))
	for _, entry := range entries {
		if provider.DirectorySnapshotEnabled(ctx) && strings.HasPrefix(entry.Name, recoveryPrefix) {
			return nil, fmt.Errorf("%w: 请先核对沃盘临时项 %q", provider.ErrRecoveryRequired, entry.RelPath)
		}
		out = append(out, entry.RemoteEntry)
	}
	return out, nil
}

func (c *Client) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	c.session.MutationMu.RLock()
	defer c.session.MutationMu.RUnlock()
	entry, err := c.resolve(ctx, rel)
	return entry.RemoteEntry, err
}

func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return nil, err
	}
	c.session.MutationMu.RLock()
	entry, err := c.resolve(ctx, rel)
	c.session.MutationMu.RUnlock()
	if err != nil {
		return nil, err
	}
	if entry.IsDir {
		return nil, fmt.Errorf("沃盘路径 %q 是目录", rel)
	}
	if entry.fid == "" {
		return nil, fmt.Errorf("沃盘文件 %q 缺少下载 ID", rel)
	}
	offset = max(offset, 0)
	if offset > 0 && offset >= entry.Size {
		return io.NopCloser(strings.NewReader("")), nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		var links struct {
			List []struct {
				FID string `json:"fid"`
				URL string `json:"downloadUrl"`
			} `json:"list"`
		}
		params := map[string]any{"type": "1", "fidList": []string{entry.fid}, "clientId": clientID}
		if err := c.home(ctx, "GetDownloadUrlV2", params, &links, true); err != nil {
			return nil, err
		}
		var link string
		for _, candidate := range links.List {
			if candidate.FID == entry.fid || (len(links.List) == 1 && candidate.FID == "") {
				link = candidate.URL
				break
			}
		}
		u, err := transferURL(link)
		if err != nil {
			return nil, fmt.Errorf("沃盘文件 %q 缺少有效的下载链接", rel)
		}
		body, err := c.openDownload(ctx, u.String(), offset)
		if attempt == 0 && (statusCode(err) == http.StatusForbidden || errors.Is(err, provider.ErrNotFound)) {
			continue // Obtain a fresh signed link before retrying an expired one.
		}
		return body, err
	}
	return nil, errors.New("沃盘下载链接已过期")
}

func (c *Client) openDownload(ctx context.Context, link string, offset int64) (io.ReadCloser, error) {
	var response *http.Response
	err := c.retry(ctx, true, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
		if err != nil {
			return err
		}
		c.setHeaders(req)
		req.Header.Set("Accept-Encoding", "identity")
		if offset > 0 {
			req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
		}
		response, err = c.do(req, c.download, "下载")
		if err != nil {
			return err
		}
		if response.StatusCode == http.StatusOK || response.StatusCode == http.StatusPartialContent {
			return nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxErrorBodyBytes))
		response.Body.Close()
		// A CDN rejection concerns the signed link and does not expire the account.
		if response.StatusCode == http.StatusUnauthorized {
			return responseError("下载", http.StatusForbidden)
		}
		return responseError("下载", response.StatusCode)
	})
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusPartialContent {
		var start, end int64
		if _, err := fmt.Sscanf(response.Header.Get("Content-Range"), "bytes %d-%d/", &start, &end); err != nil || start != offset || end < start {
			response.Body.Close()
			return nil, fmt.Errorf("沃盘下载返回的区间与请求偏移 %d 不一致", offset)
		}
	} else if offset > 0 {
		if _, err := io.CopyN(io.Discard, response.Body, offset); err != nil {
			response.Body.Close()
			return nil, fmt.Errorf("沃盘下载跳过 %d 字节: %w", offset, err)
		}
	}
	c.pacer.OnSuccess()
	return response.Body, nil
}
