package wps

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"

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
	src, err := c.resolve(ctx, srcRel)
	if err != nil {
		return err
	}
	if src.kind == "group" || src.kind == "root" {
		return fmt.Errorf("%w: WPS 不支持移动账号空间", provider.ErrUnsupported)
	}
	parent, err := c.destinationNode(ctx, dstRel)
	if err != nil {
		return err
	}
	targetName := path.Base(dstRel)
	actualName := safeName(targetName)
	existing, findErr := c.destinationChild(ctx, parent, targetName)
	if findErr == nil {
		if existing.RemoteID == src.RemoteID {
			return nil
		}
		return fmt.Errorf("%w: WPS 目标 %q 已存在", provider.ErrRemoteChanged, dstRel)
	}
	if !errors.Is(findErr, provider.ErrNotFound) {
		return findErr
	}

	srcParentID := src.RemoteEntry.ParentID
	if srcParentID == "" {
		srcParentID = "0"
	}
	targetParentID := parent.fileID
	if parent.kind == "group" {
		targetParentID = 0
	}
	sameParent := src.groupID == parent.groupID &&
		srcParentID == fmt.Sprintf("%d", targetParentID)

	if sameParent {
		if src.Name != targetName {
			if err := c.rename(ctx, src.groupID, src.fileID, actualName); err != nil {
				return err
			}
		}
	} else {
		if err := c.moveFile(ctx, src, parent); err != nil {
			return err
		}
		if src.Name != targetName {
			if err := c.rename(ctx, parent.groupID, src.fileID, actualName); err != nil {
				return err
			}
		}
	}
	for attempt := 0; attempt < 10; attempt++ {
		if child, statErr := c.destinationChild(ctx, parent, targetName); statErr == nil {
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
	for attempt := 0; attempt < 10; attempt++ {
		err := c.doJSON(ctx, http.MethodPost, endpoint, body, nil)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errTaskDuplicated) {
			return err
		}
		if child, statErr := c.destinationChild(ctx, parent, src.Name); statErr == nil {
			if child.RemoteID == src.RemoteID {
				return nil
			}
		}
		if err := sleepContext(ctx, recoveryRetryDelay); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: WPS 移动任务持续重复", provider.ErrRecoveryRequired)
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
	src, err := c.resolve(ctx, srcRel)
	if err != nil {
		return err
	}
	if src.kind == "group" || src.kind == "root" {
		return fmt.Errorf("%w: WPS 不支持复制账号空间", provider.ErrUnsupported)
	}
	parent, err := c.resolve(ctx, dstRel)
	if err != nil {
		return err
	}
	if !parent.IsDir || parent.kind == "root" {
		return fmt.Errorf("%w: WPS 复制目标必须是账号空间内的目录", provider.ErrUnsupported)
	}
	if _, statErr := c.destinationChild(ctx, parent, src.Name); statErr == nil {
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
	for attempt := 0; attempt < 10; attempt++ {
		err = c.doJSON(ctx, http.MethodPost, endpoint, body, nil)
		if err == nil {
			break
		}
		if !errors.Is(err, errTaskDuplicated) {
			return err
		}
		if _, statErr := c.destinationChild(ctx, parent, src.Name); statErr == nil {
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
		if _, statErr := c.destinationChild(ctx, parent, src.Name); statErr == nil {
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
