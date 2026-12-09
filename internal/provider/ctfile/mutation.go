package ctfile

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func (c *Client) fileAction(ctx context.Context, action, id, folderID string) error {
	args := map[string]any{"ids": id}
	if folderID != "" {
		args["folder_id"] = folderID
	}
	_, err := c.post(ctx, "/"+c.namespace+"/file/"+action, args)
	return err
}

func (c *Client) Delete(ctx context.Context, remote string) error {
	c.mutationMu.Lock()
	defer c.mutationMu.Unlock()
	entry, err := c.Stat(ctx, remote)
	if errors.Is(err, provider.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if entry.RelPath == "" {
		return fmt.Errorf("%w: 不能删除城通网盘连接根目录", fs.ErrInvalid)
	}
	err = c.fileAction(ctx, "delete", entry.RemoteID, "")
	if errors.Is(err, provider.ErrNotFound) {
		return nil
	}
	return err
}

func (c *Client) DeleteIfUnchanged(ctx context.Context, remote string, expected provider.RemoteEntry) error {
	c.mutationMu.Lock()
	defer c.mutationMu.Unlock()
	entry, err := c.Stat(ctx, remote)
	if err != nil {
		return err
	}
	if entry.RelPath == "" || !provider.MatchesRemoteVersion(expected, entry) {
		return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, remote)
	}
	if entry.IsDir {
		children, err := c.list(ctx, entry.RemoteID, entry.RelPath, false)
		if err != nil {
			return err
		}
		if len(children) != 0 {
			return fmt.Errorf("%w: 目录 %q 非空", provider.ErrRemoteChanged, remote)
		}
	}
	return c.fileAction(ctx, "delete", entry.RemoteID, "")
}

func (c *Client) Copy(ctx context.Context, srcPath, dstDir string) error {
	dir, err := remotePath(dstDir)
	if err != nil {
		return err
	}
	c.mutationMu.Lock()
	defer c.mutationMu.Unlock()
	entry, err := c.Stat(ctx, srcPath)
	if err != nil {
		return err
	}
	if entry.RelPath == "" || dir == entry.RelPath || strings.HasPrefix(dir, entry.RelPath+"/") {
		return fmt.Errorf("%w: 城通网盘复制的源或目标目录无效", fs.ErrInvalid)
	}
	parent, err := c.resolveDir(ctx, dir, false)
	if err != nil {
		return err
	}
	entries, err := c.list(ctx, parent.RemoteID, dir, false)
	if err != nil {
		return err
	}
	if child(entries, entry.Name).RemoteID != "" {
		return fmt.Errorf("%w: %q", fs.ErrExist, path.Join(dir, entry.Name))
	}
	return c.fileAction(ctx, "copy", entry.RemoteID, parent.RemoteID)
}

func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	src, err := remotePath(srcPath)
	if err != nil {
		return err
	}
	dst, err := remotePath(dstPath)
	if err != nil {
		return err
	}
	if src == "" || dst == "" || strings.HasPrefix(dst, src+"/") {
		return fmt.Errorf("%w: 城通网盘移动的源或目标路径无效", fs.ErrInvalid)
	}
	if src == dst {
		return nil
	}
	c.mutationMu.Lock()
	defer c.mutationMu.Unlock()
	entry, err := c.Stat(ctx, src)
	if err != nil {
		return err
	}
	dstDir := strings.TrimPrefix(path.Dir("/"+dst), "/")
	parent, err := c.resolveDir(ctx, dstDir, true)
	if err != nil {
		return err
	}
	entries, err := c.list(ctx, parent.RemoteID, dstDir, false)
	if err != nil {
		return err
	}
	name := path.Base(dst)
	if child(entries, name).RemoteID != "" {
		return fmt.Errorf("%w: %q", fs.ErrExist, dst)
	}
	if parent.RemoteID == entry.ParentID || name == entry.Name {
		return c.relocate(ctx, entry, parent.RemoteID, dstDir, name)
	}

	// Stage under a unique name so intermediate placements cannot displace another file.
	srcDir := strings.TrimPrefix(path.Dir("/"+src), "/")
	tempName := ".opensync.tmp.swap.ctfile." + rand.Text()
	if err := c.relocate(ctx, entry, entry.ParentID, srcDir, tempName); err != nil {
		return err
	}
	staged := entry
	staged.Name, staged.RelPath = tempName, path.Join(srcDir, tempName)
	moveErr := c.relocate(ctx, staged, parent.RemoteID, dstDir, tempName)
	if moveErr == nil {
		staged.ParentID, staged.RelPath = parent.RemoteID, path.Join(dstDir, tempName)
		moveErr = c.relocate(ctx, staged, parent.RemoteID, dstDir, name)
		if moveErr == nil {
			return nil
		}
	}
	if errors.Is(moveErr, provider.ErrRecoveryRequired) {
		return moveErr
	}
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	if staged.ParentID != entry.ParentID {
		if err := c.relocate(checkCtx, staged, entry.ParentID, srcDir, tempName); err != nil {
			return fmt.Errorf("%w: 城通网盘条目 %s 保留在 %q: %w", provider.ErrRecoveryRequired, entry.RemoteID, staged.RelPath, errors.Join(moveErr, err))
		}
		staged.ParentID, staged.RelPath = entry.ParentID, path.Join(srcDir, tempName)
	}
	if err := c.relocate(checkCtx, staged, entry.ParentID, srcDir, entry.Name); err != nil {
		return fmt.Errorf("%w: 城通网盘条目 %s 保留在 %q: %w", provider.ErrRecoveryRequired, entry.RemoteID, staged.RelPath, errors.Join(moveErr, err))
	}
	return moveErr
}

// relocate changes the parent or name of a known ID, reconciling an ambiguous response by listing either location.
func (c *Client) relocate(ctx context.Context, entry provider.RemoteEntry, parentID, dir, name string) error {
	var err error
	if parentID != entry.ParentID {
		err = c.fileAction(ctx, "move", entry.RemoteID, parentID)
	} else if name != entry.Name {
		if entry.IsDir {
			_, err = c.postWithID(ctx, "/"+c.namespace+"/folder/modify_meta", "folder_id", entry.RemoteID,
				map[string]any{"name": name, "is_rename": true})
		} else {
			_, err = c.postWithID(ctx, "/"+c.namespace+"/file/modify_meta", "file_id", entry.RemoteID, map[string]any{"name": name})
		}
	}
	if err == nil || errors.Is(err, provider.ErrRateLimited) {
		return err
	}
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.code < 500 {
		return err
	}
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	entries, dstErr := c.list(checkCtx, parentID, dir, false)
	if dstErr == nil && child(entries, name).RemoteID == entry.RemoteID {
		return nil
	}
	if parentID == entry.ParentID && dstErr == nil && child(entries, entry.Name).RemoteID == entry.RemoteID {
		return err
	}
	if parentID != entry.ParentID && dstErr == nil {
		from, srcErr := c.list(checkCtx, entry.ParentID, path.Dir(entry.RelPath), false)
		if srcErr == nil && child(from, entry.Name).RemoteID == entry.RemoteID {
			return err
		}
		dstErr = srcErr
	}
	return fmt.Errorf("%w: 无法确认条目 %s 从 %q 到 %q 的位置: %w",
		provider.ErrRecoveryRequired, entry.RemoteID, entry.RelPath, path.Join(dir, name), errors.Join(err, dstErr))
}
