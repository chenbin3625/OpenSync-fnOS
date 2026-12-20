package wps

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type fileInfo struct {
	GroupID  int64  `json:"groupid"`
	ParentID int64  `json:"parentid"`
	Name     string `json:"fname"`
	Size     int64  `json:"fsize"`
	Type     string `json:"ftype"`
	Ctime    int64  `json:"ctime"`
	Mtime    int64  `json:"mtime"`
	ID       int64  `json:"id"`
	Deleted  bool   `json:"deleted"`
	Perms    struct {
		Download int `json:"download"`
	} `json:"file_perms_acl"`
}

type filesResponse struct {
	apiResult
	Files      []fileInfo `json:"files"`
	NextOffset int        `json:"next_offset"`
}

type node struct {
	provider.RemoteEntry
	groupID     int64
	fileID      int64
	kind        string // root | group | folder | file
	canDownload bool
}

func cleanPath(raw string) (string, error) {
	if !provider.ValidTaskRoot(raw) {
		return "", fmt.Errorf("无效的 WPS 路径 %q", raw)
	}
	return strings.Trim(raw, "/"), nil
}

func entryModTime(seconds int64) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0)
}

func groupRemoteID(id int64) string {
	return "group:" + strconv.FormatInt(id, 10)
}

// isEscapedName reports whether name is the remote form of a hidden name:
// one or more leading underscores immediately followed by a dot.
func isEscapedName(name string) bool {
	i := 0
	for i < len(name) && name[i] == '_' {
		i++
	}
	return i > 0 && i < len(name) && name[i] == '.'
}

// safeName maps a local display name to the raw name stored on WPS, which
// rejects names starting with ".". Escape names that WPS would reject or that
// already look escaped by prefixing one more "_", keeping the mapping
// reversible: ".config" -> "_.config", "_.config" -> "__.config".
func safeName(name string) string {
	if strings.HasPrefix(name, ".") && name != "." && name != ".." {
		return "_" + name
	}
	if isEscapedName(name) {
		return "_" + name
	}
	return name
}

func displayName(name string) string {
	if len(name) > 2 && isEscapedName(name) {
		return name[1:]
	}
	return name
}

func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverWPS)
	caps.DefaultQPS = c.qps
	return caps
}

func (c *Client) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return nil, err
	}
	if rel == "" {
		groups, err := c.listGroups(ctx)
		if err != nil {
			return nil, err
		}
		sort.SliceStable(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
		entries := make([]provider.RemoteEntry, 0, len(groups))
		for _, group := range groups {
			entries = append(entries, provider.RemoteEntry{
				RemoteID: groupRemoteID(group.ID),
				Name:     group.Name,
				RelPath:  group.Name,
				IsDir:    true,
			})
		}
		return entries, nil
	}
	dir, err := c.resolve(ctx, rel)
	if err != nil {
		return nil, err
	}
	if !dir.IsDir {
		return nil, fmt.Errorf("%w: WPS 路径 %q 不是目录", provider.ErrNotFound, rel)
	}
	return c.listFiles(ctx, dir)
}

func (c *Client) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if rel == "" {
		return provider.RemoteEntry{IsDir: true, RelPath: ""}, nil
	}
	item, err := c.resolve(ctx, rel)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	return item.RemoteEntry, nil
}

func (c *Client) resolve(ctx context.Context, rel string) (node, error) {
	if rel == "" {
		return node{RemoteEntry: provider.RemoteEntry{IsDir: true, RelPath: ""}, kind: "root"}, nil
	}
	parts := strings.Split(rel, "/")
	groups, err := c.listGroups(ctx)
	if err != nil {
		return node{}, err
	}
	var current node
	foundGroup := false
	for _, group := range groups {
		if group.Name == parts[0] {
			current = node{
				RemoteEntry: provider.RemoteEntry{
					RemoteID: groupRemoteID(group.ID),
					Name:     group.Name,
					RelPath:  group.Name,
					IsDir:    true,
				},
				groupID:     group.ID,
				kind:        "group",
				canDownload: true,
			}
			foundGroup = true
			break
		}
	}
	if !foundGroup {
		return node{}, fmt.Errorf("%w: WPS 空间 %q", provider.ErrNotFound, parts[0])
	}
	for idx := 1; idx < len(parts); idx++ {
		if !current.IsDir {
			return node{}, fmt.Errorf("%w: WPS 路径 %q 不是目录", provider.ErrNotFound, current.RelPath)
		}
		parentID := current.fileID
		if current.kind == "group" {
			parentID = 0
		}
		item, err := c.findChild(ctx, current.groupID, parentID, current.RelPath, parts[idx])
		if err != nil {
			return node{}, err
		}
		current = item
	}
	return current, nil
}

func (c *Client) findChild(ctx context.Context, groupID, parentID int64, parentPath, name string) (node, error) {
	files, err := c.listFilesByID(ctx, groupID, parentID, parentPath)
	if err != nil {
		return node{}, err
	}
	for _, file := range files {
		if file.Name == name {
			return file, nil
		}
	}
	return node{}, fmt.Errorf("%w: %s", provider.ErrNotFound, path.Join(parentPath, name))
}

func (c *Client) listFiles(ctx context.Context, dir node) ([]provider.RemoteEntry, error) {
	parentID := dir.fileID
	if dir.kind == "group" {
		parentID = 0
	}
	nodes, err := c.listFilesByID(ctx, dir.groupID, parentID, dir.RelPath)
	if err != nil {
		return nil, err
	}
	entries := make([]provider.RemoteEntry, 0, len(nodes))
	for _, item := range nodes {
		entries = append(entries, item.RemoteEntry)
	}
	return entries, nil
}

func (c *Client) listFilesByID(ctx context.Context, groupID, parentID int64, parentPath string) ([]node, error) {
	if cached, ok := c.cachedDirNodes(groupID, parentID, provider.FreshMetadataRequired(ctx)); ok {
		return cached, nil
	}
	gen := c.currentCacheGen()
	var out []node
	offset := 0
	seenIDs := make(map[int64]bool)
	seenNames := make(map[string]bool)
	for page := 0; page < maxListPages; page++ {
		endpoint := fmt.Sprintf("%s/api/v5/groups/%d/files?parentid=%d&offset=%d&count=%d",
			c.driveURLPrefix(), groupID, parentID, offset, listPageSize)
		var response filesResponse
		if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &response); err != nil {
			return nil, err
		}
		for _, file := range response.Files {
			if file.ID <= 0 || file.Deleted {
				continue
			}
			display := displayName(file.Name)
			if !provider.ValidRelativePath(display) || strings.Contains(display, "/") {
				return nil, fmt.Errorf("%w: WPS 目录 %q 返回了无效条目 %q", provider.ErrRemoteChanged, parentPath, file.Name)
			}
			if file.Size < 0 {
				return nil, fmt.Errorf("%w: WPS 条目 %q 的大小无效", provider.ErrRemoteChanged, file.Name)
			}
			if seenIDs[file.ID] || seenNames[display] {
				return nil, fmt.Errorf("%w: WPS 目录 %q 返回了重复条目 %q", provider.ErrRemoteChanged, parentPath, file.Name)
			}
			seenIDs[file.ID] = true
			seenNames[display] = true
			isDir := strings.EqualFold(file.Type, "folder")
			itemGroupID := groupID
			if file.GroupID > 0 {
				itemGroupID = file.GroupID
			}
			itemParentID := parentID
			if file.ParentID > 0 {
				itemParentID = file.ParentID
			}
			kind := "file"
			if isDir {
				kind = "folder"
			}
			out = append(out, node{
				RemoteEntry: provider.RemoteEntry{
					RemoteID: strconv.FormatInt(file.ID, 10),
					ParentID: strconv.FormatInt(itemParentID, 10),
					Name:     display,
					RelPath:  path.Join(parentPath, display),
					IsDir:    isDir,
					Size:     file.Size,
					ModTime:  entryModTime(file.Mtime),
				},
				groupID:     itemGroupID,
				fileID:      file.ID,
				kind:        kind,
				canDownload: !isDir && (file.Perms.Download != 0 || c.isPersonal()),
			})
		}
		next := response.NextOffset
		if next < 0 {
			c.cacheDirNodesIfUnchanged(gen, groupID, parentID, out)
			return out, nil
		}
		if next == 0 && len(response.Files) > 0 {
			return nil, fmt.Errorf("%w: WPS 目录 %q 分页游标未前进", provider.ErrRemoteChanged, parentPath)
		}
		if next == 0 {
			c.cacheDirNodesIfUnchanged(gen, groupID, parentID, out)
			return out, nil
		}
		if next < offset || next == offset {
			return nil, fmt.Errorf("%w: WPS 目录 %q 分页游标异常", provider.ErrRemoteChanged, parentPath)
		}
		offset = next
	}
	return nil, fmt.Errorf("%w: WPS 目录 %q 分页超过上限", provider.ErrRecoveryRequired, parentPath)
}

// driveURLPrefix exists to keep group-scoped file URLs readable while still
// honoring the personal/business drive prefix.
func (c *Client) driveURLPrefix() string {
	return strings.TrimSuffix(c.driveURL(""), "/")
}

// Mkdir creates every missing folder along remotePath. The first segment must
// be an existing account space (group); existing folders are reused, so the
// call is idempotent, and a file occupying any segment is reported as a conflict.
func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	dir, err := c.mkdirNode(ctx, remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	return dir.RemoteEntry, nil
}

func (c *Client) mkdirNode(ctx context.Context, remotePath string) (node, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return node{}, err
	}
	if rel == "" {
		return node{}, fmt.Errorf("%w: 不能创建 WPS 根目录", provider.ErrUnsupported)
	}
	c.mkdirMu.Lock()
	defer c.mkdirMu.Unlock()

	parts := strings.Split(rel, "/")
	current, err := c.resolve(ctx, parts[0])
	if err != nil {
		if errors.Is(err, provider.ErrNotFound) {
			return node{}, fmt.Errorf("%w: WPS 顶层是账号空间，不能自动创建 %q", provider.ErrUnsupported, parts[0])
		}
		return node{}, err
	}
	for _, segment := range parts[1:] {
		next, err := c.ensureFolder(ctx, current, segment)
		if err != nil {
			return node{}, err
		}
		current = next
	}
	return current, nil
}

// ensureFolder returns the folder named segment under parent, creating it when missing.
func (c *Client) ensureFolder(ctx context.Context, parent node, segment string) (node, error) {
	parentID := parent.fileID
	if parent.kind == "group" {
		parentID = 0
	}
	childPath := path.Join(parent.RelPath, segment)
	existing, findErr := c.findChild(ctx, parent.groupID, parentID, parent.RelPath, segment)
	if findErr == nil {
		if !existing.IsDir {
			return node{}, fmt.Errorf("%w: WPS 路径 %q 已存在同名文件", provider.ErrRemoteChanged, childPath)
		}
		return existing, nil
	}
	if !errors.Is(findErr, provider.ErrNotFound) {
		return node{}, findErr
	}
	name := safeName(segment)
	body := map[string]any{
		"groupid":  parent.groupID,
		"name":     name,
		"parentid": parentID,
	}
	createErr := c.doJSON(ctx, http.MethodPost, c.driveURL("/api/v5/files/folder"), body, nil)
	c.invalidateDirCache(parent.groupID, parentID)
	freshCtx := provider.WithFreshMetadata(ctx)
	for attempt := 0; attempt < 6; attempt++ {
		child, err := c.findChild(freshCtx, parent.groupID, parentID, parent.RelPath, segment)
		if err == nil {
			if !child.IsDir {
				return node{}, fmt.Errorf("%w: WPS 路径 %q 已存在同名文件", provider.ErrRemoteChanged, childPath)
			}
			return child, nil
		}
		if !errors.Is(err, provider.ErrNotFound) {
			return node{}, err
		}
		if createErr != nil {
			// The folder was neither created nor created concurrently by someone else.
			return node{}, createErr
		}
		if err := sleepContext(ctx, recoveryRetryDelay); err != nil {
			return node{}, err
		}
	}
	return node{}, fmt.Errorf("%w: WPS 目录 %q 已提交但尚未出现在列表中", provider.ErrRecoveryRequired, childPath)
}

func (c *Client) Delete(ctx context.Context, remotePath string) error {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return err
	}
	if rel == "" {
		return fmt.Errorf("%w: 不能删除 WPS 账号空间根", provider.ErrUnsupported)
	}
	item, err := c.resolve(provider.WithFreshMetadata(ctx), rel)
	if err != nil {
		return err
	}
	if item.kind == "group" || item.kind == "root" {
		return fmt.Errorf("%w: 不能删除 WPS 账号空间", provider.ErrUnsupported)
	}
	parentID, _ := strconv.ParseInt(item.ParentID, 10, 64)
	body := map[string]any{"fileids": []int64{item.fileID}}
	endpoint := c.driveURL(fmt.Sprintf("/api/v3/groups/%d/files/batch/delete", item.groupID))
	freshCtx := provider.WithFreshMetadata(ctx)
	for attempt := 0; attempt < 10; attempt++ {
		err = c.doJSON(ctx, http.MethodPost, endpoint, body, nil)
		if item.IsDir {
			c.invalidateGroupDirs(item.groupID)
		} else {
			c.invalidateDirCache(item.groupID, parentID)
		}
		if err == nil {
			return nil
		}
		if !errors.Is(err, errTaskDuplicated) {
			return err
		}
		if _, statErr := c.Stat(freshCtx, rel); errors.Is(statErr, provider.ErrNotFound) {
			return nil
		}
		if err := sleepContext(ctx, recoveryRetryDelay); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: WPS 删除任务 %q 持续重复", provider.ErrRecoveryRequired, rel)
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
