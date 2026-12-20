package wopan

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func parentPath(rel string) string {
	if index := strings.LastIndexByte(rel, '/'); index >= 0 {
		return rel[:index]
	}
	return ""
}

func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	c.session.MutationMu.Lock()
	defer c.session.MutationMu.Unlock()
	dir, err := c.mkdir(ctx, rel)
	return dir.RemoteEntry, err
}

func (c *Client) mkdir(ctx context.Context, rel string) (item, error) {
	parent := item{RemoteEntry: provider.RemoteEntry{RemoteID: c.rootID, IsDir: true}}
	if rel == "" {
		return parent, nil
	}
	for name := range strings.SplitSeq(rel, "/") {
		child, err := c.findChild(ctx, parent.RemoteID, parent.RelPath, name)
		if errors.Is(err, provider.ErrNotFound) {
			child, err = c.createDirectory(ctx, parent, name)
		}
		if err != nil {
			return item{}, err
		}
		if !child.IsDir {
			return item{}, fmt.Errorf("%w: 沃盘路径 %q 已有同名文件", provider.ErrRemoteChanged, child.RelPath)
		}
		parent = child
	}
	return parent, nil
}

func (c *Client) createDirectory(ctx context.Context, parent item, name string) (item, error) {
	familyID, err := c.mkdirFamilyID(ctx)
	if err != nil {
		return item{}, err
	}
	params := c.fileParams()
	params["familyId"] = familyID
	params["parentDirectoryId"] = parent.RemoteID
	params["directoryName"] = name
	var data struct {
		ID string `json:"id"`
	}
	createErr := c.home(ctx, "CreateDirectory", params, &data, false)
	c.invalidateDirCache(parent.RemoteID)
	if createErr == nil && data.ID != "" {
		return item{RemoteEntry: provider.RemoteEntry{
			RemoteID: data.ID, ParentID: parent.RemoteID, Name: name, RelPath: path.Join(parent.RelPath, name), IsDir: true,
		}}, nil
	}
	if errors.Is(createErr, provider.ErrAuthExpired) || errors.Is(createErr, provider.ErrRateLimited) {
		return item{}, createErr
	}
	checkCtx, cancel := context.WithTimeout(provider.WithFreshMetadata(context.WithoutCancel(ctx)), 10*time.Second)
	defer cancel()
	child, err := c.findChild(checkCtx, parent.RemoteID, parent.RelPath, name)
	if err == nil {
		return child, nil
	}
	if createErr != nil {
		return item{}, createErr
	}
	return item{}, fmt.Errorf("确认沃盘目录 %q: %w", path.Join(parent.RelPath, name), err)
}

func (c *Client) mkdirFamilyID(ctx context.Context) (string, error) {
	if c.familyID != "" {
		return c.familyID, nil
	}
	c.metadataMu.Lock()
	defer c.metadataMu.Unlock()
	if c.defaultFamilyID == "" {
		var data struct {
			ID int64 `json:"defaultHomeId"`
		}
		if err := c.home(ctx, "FamilyUserCurrentEncode", map[string]any{"clientId": clientID}, &data, true); err != nil {
			return "", err
		}
		c.defaultFamilyID = strconv.FormatInt(data.ID, 10)
	}
	return c.defaultFamilyID, nil
}

type fileType struct {
	Type string `json:"type"`
}

func (c *Client) classifyFile(ctx context.Context, name string) string {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
	if ext == "" {
		return "5"
	}
	c.metadataMu.Lock()
	defer c.metadataMu.Unlock()
	if c.fileTypes == nil {
		var data struct {
			FileTypes map[string]fileType `json:"fileTypes"`
		}
		if err := c.home(ctx, "ClassifyRule", map[string]any{}, &data, true); err == nil {
			c.fileTypes = data.FileTypes
			if c.fileTypes == nil {
				c.fileTypes = map[string]fileType{}
			}
		}
	}
	if kind := c.fileTypes[ext].Type; kind != "" {
		return kind
	}
	return "5"
}

func (c *Client) Delete(ctx context.Context, remotePath string) error {
	return c.delete(ctx, remotePath, nil)
}

func (c *Client) DeleteIfUnchanged(ctx context.Context, remotePath string, expected provider.RemoteEntry) error {
	return c.delete(ctx, remotePath, &expected)
}

func (c *Client) delete(ctx context.Context, remotePath string, expected *provider.RemoteEntry) error {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return err
	}
	if rel == "" {
		return fmt.Errorf("%w: 无法删除沃盘连接根目录", provider.ErrUnsupported)
	}
	c.session.MutationMu.Lock()
	defer c.session.MutationMu.Unlock()
	freshCtx := provider.WithFreshMetadata(ctx)
	entry, err := c.resolve(freshCtx, rel)
	if err != nil {
		return err
	}
	if expected != nil {
		if !provider.MatchesRemoteVersion(*expected, entry.RemoteEntry) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, rel)
		}
		if entry.IsDir {
			children, err := c.listPage(freshCtx, entry.RemoteID, 0)
			if err != nil {
				return err
			}
			if len(children) != 0 {
				return fmt.Errorf("%w: 沃盘目录 %q 非空", provider.ErrRemoteChanged, rel)
			}
		}
	}
	return c.deleteItem(ctx, entry)
}

func (entry item) idLists() (dirs, files []string) {
	if entry.IsDir {
		return []string{entry.RemoteID}, []string{}
	}
	return []string{}, []string{entry.RemoteID}
}

func (c *Client) deleteItem(ctx context.Context, entry item) error {
	dirs, files := entry.idLists()
	params := c.fileParams()
	params["vipLevel"], params["dirList"], params["fileList"] = "0", dirs, files
	err := c.home(ctx, "DeleteFile", params, nil, false)
	if entry.IsDir {
		c.invalidateDirCache(entry.ParentID, entry.RemoteID)
	} else {
		c.invalidateDirCache(entry.ParentID)
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, provider.ErrAuthExpired) || errors.Is(err, provider.ErrRateLimited) {
		return err
	}
	checkCtx, cancel := context.WithTimeout(provider.WithFreshMetadata(context.WithoutCancel(ctx)), 10*time.Second)
	defer cancel()
	entries, listErr := c.listByID(checkCtx, entry.ParentID, parentPath(entry.RelPath))
	if listErr != nil {
		return fmt.Errorf("%w: 无法确认沃盘已删除 %q: %v", provider.ErrRecoveryRequired, entry.RelPath, errors.Join(err, listErr))
	}
	for _, found := range entries {
		if found.RemoteID == entry.RemoteID {
			return err
		}
	}
	return nil
}

func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	src, err := cleanPath(srcPath)
	if err != nil {
		return err
	}
	dst, err := cleanPath(dstPath)
	if err != nil {
		return err
	}
	if src == "" || dst == "" || strings.HasPrefix(dst, src+"/") {
		return fmt.Errorf("%w: 沃盘不能将 %q 移至 %q", provider.ErrUnsupported, srcPath, dstPath)
	}
	c.session.MutationMu.Lock()
	defer c.session.MutationMu.Unlock()
	freshCtx := provider.WithFreshMetadata(ctx)
	entry, err := c.resolve(freshCtx, src)
	if err != nil || src == dst {
		return err
	}
	dest, err := c.mkdir(freshCtx, parentPath(dst))
	if err != nil {
		return err
	}
	name := path.Base(dst)
	old, err := c.findChild(freshCtx, dest.RemoteID, dest.RelPath, name)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return err
	}
	if old.RemoteID != "" && (old.IsDir || entry.IsDir) {
		return fmt.Errorf("%w: 沃盘目标 %q 已存在", provider.ErrRemoteChanged, dst)
	}
	if entry.ParentID == dest.RemoteID {
		return c.publish(ctx, entry, old, name)
	}
	if entry.Name == name && old.RemoteID == "" {
		return c.moveItem(ctx, entry, dest)
	}

	// Carry a unique name across directories so an unrelated file with either
	// the source or destination name cannot be overwritten during the move.
	temp := temporaryName(recoveryPrefix, entry.Name)
	if err := c.renameItem(ctx, entry, temp); err != nil {
		return err
	}
	originalDir := item{RemoteEntry: provider.RemoteEntry{RemoteID: entry.ParentID, RelPath: parentPath(src), IsDir: true}}
	moving := entry
	moving.Name, moving.RelPath = temp, path.Join(originalDir.RelPath, temp)
	err = c.moveItem(ctx, moving, dest)
	moved := err == nil
	if moved {
		moving.ParentID, moving.RelPath = dest.RemoteID, path.Join(dest.RelPath, temp)
		err = c.publish(ctx, moving, old, name)
	}
	if err == nil || errors.Is(err, provider.ErrRecoveryRequired) {
		return err
	}
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if moved {
		if moveErr := c.moveItem(rollbackCtx, moving, originalDir); moveErr != nil {
			return fmt.Errorf("%w: 沃盘移动 %q 可在临时项 %q 恢复: %v", provider.ErrRecoveryRequired, src, temp, errors.Join(err, moveErr))
		}
		moving.ParentID, moving.RelPath = originalDir.RemoteID, path.Join(originalDir.RelPath, temp)
	}
	if restoreErr := c.renameItem(rollbackCtx, moving, entry.Name); restoreErr != nil {
		return fmt.Errorf("%w: 恢复沃盘源路径 %q，临时项为 %q: %v", provider.ErrRecoveryRequired, src, moving.RelPath, errors.Join(err, restoreErr))
	}
	return err
}

func (c *Client) renameItem(ctx context.Context, entry item, name string) error {
	params := c.fileParams()
	kind, fileType := 0, "0"
	if !entry.IsDir {
		kind, fileType = 1, c.classifyFile(ctx, name)
	}
	params["type"], params["fileType"], params["id"], params["name"] = kind, fileType, entry.RemoteID, name
	err := c.home(ctx, "RenameFileOrDirectory", params, nil, false)
	c.invalidateDirCache(entry.ParentID)
	return c.checkPlacement(ctx, err, entry, entry.ParentID, parentPath(entry.RelPath), name)
}

func (c *Client) moveItem(ctx context.Context, entry, dest item) error {
	dirs, files := entry.idLists()
	params := map[string]any{
		"targetDirId": dest.RemoteID, "sourceType": c.spaceType, "targetType": c.spaceType,
		"dirList": dirs, "fileList": files, "secret": false, "clientId": clientID,
	}
	if c.familyID != "" {
		params["fromFamilyId"], params["familyId"] = c.familyID, c.familyID
	}
	err := c.home(ctx, "MoveFile", params, nil, false)
	c.invalidateDirCache(entry.ParentID, dest.RemoteID)
	return c.checkPlacement(ctx, err, entry, dest.RemoteID, dest.RelPath, entry.Name)
}

// A failed request can have been applied. Check IDs before retrying or rolling back.
func (c *Client) checkPlacement(ctx context.Context, opErr error, entry item, destID, destPath, name string) error {
	if opErr == nil || errors.Is(opErr, provider.ErrAuthExpired) || errors.Is(opErr, provider.ErrRateLimited) {
		return opErr
	}
	checkCtx, cancel := context.WithTimeout(provider.WithFreshMetadata(context.WithoutCancel(ctx)), 10*time.Second)
	defer cancel()
	found, err := c.findChild(checkCtx, destID, destPath, name)
	if err == nil && found.RemoteID == entry.RemoteID {
		return nil
	}
	if err == nil || errors.Is(err, provider.ErrNotFound) {
		prior, priorErr := c.findChild(checkCtx, entry.ParentID, parentPath(entry.RelPath), entry.Name)
		if priorErr == nil && prior.RemoteID == entry.RemoteID {
			return opErr
		}
	}
	return fmt.Errorf("%w: 无法确认沃盘条目 %q 是否已移至 %q: %v", provider.ErrRecoveryRequired, entry.RelPath, path.Join(destPath, name), opErr)
}

const recoveryPrefix = ".opensync.tmp.wopan.recovery."

func temporaryName(prefix, name string) string {
	return prefix + ulid.Make().String() + path.Ext(name)
}

// publish renames a staged entry into place, restoring any prior file if the
// rename failed and the original placement can be confirmed.
func (c *Client) publish(ctx context.Context, entry, old item, name string) error {
	dir := parentPath(entry.RelPath)
	if old.RemoteID != "" {
		backup := temporaryName(recoveryPrefix, old.Name)
		if err := c.renameItem(ctx, old, backup); err != nil {
			return err
		}
		old.Name, old.RelPath = backup, path.Join(dir, backup)
	}
	publishErr := c.renameItem(ctx, entry, name)
	cleanupCtx, cancel := context.WithTimeout(provider.WithFreshMetadata(context.WithoutCancel(ctx)), 15*time.Second)
	defer cancel()
	if publishErr != nil {
		if old.RemoteID == "" {
			return publishErr
		}
		if errors.Is(publishErr, provider.ErrRecoveryRequired) {
			return fmt.Errorf("%w，沃盘原文件保留在 %q", publishErr, old.RelPath)
		}
		if err := c.renameItem(cleanupCtx, old, name); err != nil {
			return fmt.Errorf("%w: 沃盘原文件保留在 %q: %v", provider.ErrRecoveryRequired, old.RelPath, errors.Join(publishErr, err))
		}
		return publishErr
	}
	current, err := c.findChild(cleanupCtx, entry.ParentID, dir, name)
	if err != nil || current.RemoteID != entry.RemoteID || current.Size != entry.Size {
		placementErr := fmt.Errorf("%w: 无法确认沃盘条目 %q 已发布至 %q", provider.ErrRecoveryRequired, entry.RelPath, path.Join(dir, name))
		if old.RemoteID != "" {
			return fmt.Errorf("%w，原文件保留在 %q", placementErr, old.RelPath)
		}
		return placementErr
	}
	if old.RemoteID == "" {
		return nil
	}
	if err := c.deleteItem(cleanupCtx, old); err != nil {
		return fmt.Errorf("%w: 沃盘新文件已发布，原文件保留在 %q: %v", provider.ErrRecoveryRequired, old.RelPath, err)
	}
	return nil
}
