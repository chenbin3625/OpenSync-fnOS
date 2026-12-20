package wps

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func (c *Client) destinationNode(ctx context.Context, rel string) (node, error) {
	parentPath := path.Dir(rel)
	if parentPath == "." {
		parentPath = ""
	}
	parent, err := c.resolve(ctx, parentPath)
	if err != nil {
		return node{}, err
	}
	if !parent.IsDir || parent.kind == "root" {
		return node{}, fmt.Errorf("%w: WPS 目标必须是账号空间内的目录", provider.ErrUnsupported)
	}
	return parent, nil
}

func (c *Client) destinationChild(ctx context.Context, parent node, name string) (node, error) {
	parentID := parent.fileID
	if parent.kind == "group" {
		parentID = 0
	}
	return c.findChild(ctx, parent.groupID, parentID, parent.RelPath, name)
}

func tempMoveName(origName string) (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "opensync_tmp_move_" + hex.EncodeToString(raw[:]) + path.Ext(origName), nil
}

func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	srcRel, err := cleanPath(srcPath)
	if err != nil {
		return err
	}
	dstRel, err := cleanPath(dstPath)
	if err != nil {
		return err
	}
	if srcRel == "" || dstRel == "" {
		return fmt.Errorf("%w: WPS 不支持移动账号空间根", provider.ErrUnsupported)
	}
	if srcRel == dstRel {
		return nil
	}
	if strings.HasPrefix(dstRel, srcRel+"/") {
		return fmt.Errorf("%w: WPS 不能将目录 %q 移入其自身子目录 %q", provider.ErrUnsupported, srcRel, dstRel)
	}
	freshCtx := provider.WithFreshMetadata(ctx)
	src, err := c.resolve(freshCtx, srcRel)
	if err != nil {
		return err
	}
	if src.kind == "group" || src.kind == "root" {
		return fmt.Errorf("%w: WPS 不支持移动账号空间", provider.ErrUnsupported)
	}
	parent, err := c.destinationNode(freshCtx, dstRel)
	if err != nil {
		return err
	}
	targetName := path.Base(dstRel)
	actualName := safeName(targetName)
	existing, findErr := c.destinationChild(freshCtx, parent, targetName)
	if findErr == nil {
		if existing.RemoteID == src.RemoteID {
			return nil
		}
		return fmt.Errorf("%w: WPS 目标 %q 已存在", provider.ErrRemoteChanged, dstRel)
	}
	if !errors.Is(findErr, provider.ErrNotFound) {
		return findErr
	}

	srcParentIDStr := src.RemoteEntry.ParentID
	if srcParentIDStr == "" {
		srcParentIDStr = "0"
	}
	srcParentID, _ := strconv.ParseInt(srcParentIDStr, 10, 64)
	targetParentID := parent.fileID
	if parent.kind == "group" {
		targetParentID = 0
	}
	sameParent := src.groupID == parent.groupID && srcParentID == targetParentID
	invalidate := func() {
		if src.IsDir {
			c.invalidateGroupDirs(src.groupID)
			if parent.groupID != src.groupID {
				c.invalidateGroupDirs(parent.groupID)
			}
			return
		}
		c.invalidateDirCache(src.groupID, srcParentID)
		if !sameParent {
			c.invalidateDirCache(parent.groupID, targetParentID)
		}
	}
	defer invalidate()

	if sameParent {
		if src.Name != targetName {
			if err := c.rename(ctx, src.groupID, src.fileID, actualName); err != nil {
				return err
			}
		}
	} else {
		movingSrc := src
		stagedName := ""
		if src.Name != targetName {
			if _, collideErr := c.destinationChild(freshCtx, parent, src.Name); collideErr == nil {
				stagedName, err = tempMoveName(src.Name)
				if err != nil {
					return err
				}
				if err := c.rename(ctx, src.groupID, src.fileID, stagedName); err != nil {
					return err
				}
				movingSrc.Name = stagedName
			} else if !errors.Is(collideErr, provider.ErrNotFound) {
				return collideErr
			}
		}
		if err := c.moveFile(ctx, movingSrc, parent); err != nil {
			if stagedName != "" && !errors.Is(err, provider.ErrRecoveryRequired) {
				rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancel()
				if rbErr := c.rename(rollbackCtx, src.groupID, src.fileID, safeName(src.Name)); rbErr != nil {
					return fmt.Errorf("%w: 移动失败且恢复源文件名失败: %v", provider.ErrRecoveryRequired, errors.Join(err, rbErr))
				}
			}
			return err
		}
		if src.Name != targetName {
			if err := c.rename(ctx, parent.groupID, src.fileID, actualName); err != nil {
				if !errors.Is(err, provider.ErrRecoveryRequired) {
					rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
					defer cancel()
					origParent := node{
						RemoteEntry: provider.RemoteEntry{RelPath: path.Dir(srcRel)},
						groupID:     src.groupID,
						fileID:      srcParentID,
					}
					if origParent.RelPath == "." {
						origParent.RelPath = ""
					}
					if srcParentID == 0 {
						origParent.kind = "group"
					}
					movedBack := movingSrc
					movedBack.groupID = parent.groupID
					if rbMoveErr := c.moveFile(rollbackCtx, movedBack, origParent); rbMoveErr != nil {
						return fmt.Errorf("%w: 跨目录重命名失败且回滚移动失败: %v", provider.ErrRecoveryRequired, errors.Join(err, rbMoveErr))
					}
					if stagedName != "" {
						if rbRenameErr := c.rename(rollbackCtx, src.groupID, src.fileID, safeName(src.Name)); rbRenameErr != nil {
							return fmt.Errorf("%w: 跨目录重命名失败且恢复源文件名失败: %v", provider.ErrRecoveryRequired, errors.Join(err, rbRenameErr))
						}
					}
				}
				return err
			}
		}
	}
	for attempt := 0; attempt < 10; attempt++ {
		if child, statErr := c.destinationChild(freshCtx, parent, targetName); statErr == nil {
			if child.RemoteID == src.RemoteID {
				return nil
			}
		} else if !errors.Is(statErr, provider.ErrNotFound) {
			return statErr
		}
		if err := sleepContext(ctx, recoveryRetryDelay); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: WPS 移动任务 %q -> %q 已提交但目标尚未出现", provider.ErrRecoveryRequired, srcRel, dstRel)
}

func (c *Client) rename(ctx context.Context, groupID, fileID int64, name string) error {
	endpoint := c.driveURL(fmt.Sprintf("/api/v3/groups/%d/files/%d", groupID, fileID))
	return c.doJSON(ctx, http.MethodPut, endpoint, map[string]string{"fname": name}, nil)
}

func (c *Client) moveFile(ctx context.Context, src, parent node) error {
	targetParentID := parent.fileID
	if parent.kind == "group" {
		targetParentID = 0
	}
	body := map[string]any{
		"fileids":         []int64{src.fileID},
		"target_groupid":  parent.groupID,
		"target_parentid": targetParentID,
	}
	endpoint := c.driveURL(fmt.Sprintf("/api/v3/groups/%d/files/batch/move", src.groupID))
	freshCtx := provider.WithFreshMetadata(ctx)
	submitted := false
	for attempt := 0; attempt < 10; attempt++ {
		err := c.doJSON(ctx, http.MethodPost, endpoint, body, nil)
		if err == nil {
			submitted = true
			break
		}
		if !errors.Is(err, errTaskDuplicated) {
			return err
		}
		if child, statErr := c.destinationChild(freshCtx, parent, src.Name); statErr == nil {
			if child.RemoteID == src.RemoteID {
				return nil
			}
		}
		if err := sleepContext(ctx, recoveryRetryDelay); err != nil {
			return err
		}
	}
	if !submitted {
		return fmt.Errorf("%w: WPS 移动任务持续重复", provider.ErrRecoveryRequired)
	}
	for attempt := 0; attempt < 10; attempt++ {
		if child, statErr := c.destinationChild(freshCtx, parent, src.Name); statErr == nil {
			if child.RemoteID == src.RemoteID {
				return nil
			}
		} else if !errors.Is(statErr, provider.ErrNotFound) {
			return statErr
		}
		if err := sleepContext(ctx, recoveryRetryDelay); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: WPS 移动任务已提交但 %q 尚未出现在目标目录", provider.ErrRecoveryRequired, src.Name)
}

func (c *Client) Copy(ctx context.Context, srcPath, dstDir string) error {
	srcRel, err := cleanPath(srcPath)
	if err != nil {
		return err
	}
	dstRel, err := cleanPath(dstDir)
	if err != nil {
		return err
	}
	if srcRel == "" {
		return fmt.Errorf("%w: WPS 不支持复制账号空间根", provider.ErrUnsupported)
	}
	freshCtx := provider.WithFreshMetadata(ctx)
	src, err := c.resolve(freshCtx, srcRel)
	if err != nil {
		return err
	}
	if src.kind == "group" || src.kind == "root" {
		return fmt.Errorf("%w: WPS 不支持复制账号空间", provider.ErrUnsupported)
	}
	parent, err := c.resolve(freshCtx, dstRel)
	if err != nil {
		return err
	}
	if !parent.IsDir || parent.kind == "root" {
		return fmt.Errorf("%w: WPS 复制目标必须是账号空间内的目录", provider.ErrUnsupported)
	}
	if _, statErr := c.destinationChild(freshCtx, parent, src.Name); statErr == nil {
		return fmt.Errorf("%w: WPS 目标目录 %q 已存在同名项目 %q", provider.ErrRemoteChanged, dstRel, src.Name)
	} else if !errors.Is(statErr, provider.ErrNotFound) {
		return statErr
	}
	targetParentID := parent.fileID
	if parent.kind == "group" {
		targetParentID = 0
	}
	body := map[string]any{
		"fileids":               []int64{src.fileID},
		"groupid":               src.groupID,
		"target_groupid":        parent.groupID,
		"target_parentid":       targetParentID,
		"duplicated_name_model": 1,
	}
	endpoint := c.driveURL(fmt.Sprintf("/api/v3/groups/%d/files/batch/copy", src.groupID))
	defer c.invalidateDirCache(parent.groupID, targetParentID)
	for attempt := 0; attempt < 10; attempt++ {
		err = c.doJSON(ctx, http.MethodPost, endpoint, body, nil)
		if err == nil {
			break
		}
		if !errors.Is(err, errTaskDuplicated) {
			return err
		}
		if _, statErr := c.destinationChild(freshCtx, parent, src.Name); statErr == nil {
			return nil
		}
		if err := sleepContext(ctx, recoveryRetryDelay); err != nil {
			return err
		}
	}
	if err != nil {
		return fmt.Errorf("%w: WPS 复制任务持续重复", provider.ErrRecoveryRequired)
	}
	for attempt := 0; attempt < 10; attempt++ {
		if _, statErr := c.destinationChild(freshCtx, parent, src.Name); statErr == nil {
			return nil
		} else if !errors.Is(statErr, provider.ErrNotFound) {
			return statErr
		}
		if err := sleepContext(ctx, recoveryRetryDelay); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: WPS 复制任务 %q -> %q 已提交但目标尚未出现", provider.ErrRecoveryRequired, srcRel, dstRel)
}
