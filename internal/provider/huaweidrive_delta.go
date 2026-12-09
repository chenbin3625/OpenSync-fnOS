package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"strings"
)

type huaweiDriveCursor struct {
	RootID string `json:"root"`
	Value  string `json:"cursor"`
}

type huaweiDriveChange struct {
	ID         string           `json:"fileId"`
	Deleted    *bool            `json:"deleted"`
	ChangeType string           `json:"changeType"`
	File       *huaweiDriveFile `json:"file"`
}

func (b *huaweiDriveBackend) DeltaList(ctx context.Context, cursor string) ([]DeltaChange, string, bool, error) {
	scope, err := b.resolve(ctx, "", false)
	if cursor != "" && (errors.Is(err, ErrNotFound) || (err == nil && !scope.isDir())) {
		return nil, "", true, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	if !scope.isDir() {
		return nil, "", false, ErrNotFound
	}
	query := huaweiFields()
	if cursor == "" {
		var response struct {
			Start string `json:"startCursor"`
		}
		err := b.jsonRequest(ctx, http.MethodGet, b.endpoints.api+"/changes/getStartCursor?"+query.Encode(), nil, &response)
		if err != nil {
			return nil, "", false, err
		}
		if strings.TrimSpace(response.Start) == "" {
			return nil, "", false, errors.New("华为云空间未返回初始变更游标")
		}
		encoded, err := json.Marshal(huaweiDriveCursor{RootID: scope.ID, Value: response.Start})
		return nil, string(encoded), false, err
	}
	var saved huaweiDriveCursor
	if json.Unmarshal([]byte(cursor), &saved) != nil || saved.RootID != scope.ID || strings.TrimSpace(saved.Value) == "" {
		return nil, "", true, nil
	}
	query.Set("pageSize", "100")
	query.Set("includeDeleted", "true")
	next := saved.Value
	seen := map[string]bool{next: true}
	var rawChanges []huaweiDriveChange
	latest := make(map[string]int)
	for {
		var page struct {
			Changes []huaweiDriveChange `json:"changes"`
			Next    string              `json:"nextCursor"`
			Start   string              `json:"newStartCursor"`
		}
		query.Set("cursor", next)
		err := b.jsonRequest(ctx, http.MethodGet, b.endpoints.api+"/changes?"+query.Encode(), nil, &page)
		if err != nil {
			var responseErr *huaweiDriveError
			if errors.As(err, &responseErr) && (responseErr.status == http.StatusGone ||
				(responseErr.status == http.StatusBadRequest && strings.Contains(strings.ToLower(responseErr.Error()), "cursor"))) {
				return nil, "", true, nil
			}
			return nil, "", false, err
		}
		if page.Changes == nil {
			return nil, "", false, errors.New("华为云空间变更响应缺少 changes 数组")
		}
		for _, change := range page.Changes {
			if !validHuaweiID(change.ID) || change.Deleted == nil || (change.File != nil && change.File.ID != change.ID) {
				return nil, "", true, nil
			}
			latest[change.ID] = len(rawChanges)
			rawChanges = append(rawChanges, change)
		}
		if page.Next == "" {
			if strings.TrimSpace(page.Start) == "" || (seen[page.Start] && (page.Start != next || len(page.Changes) > 0)) {
				return nil, "", false, errors.New("华为云空间未返回有效的下一轮变更游标")
			}
			saved.Value = page.Start
			break
		}
		if seen[page.Next] {
			return nil, "", false, errors.New("华为云空间返回了重复的变更分页游标")
		}
		next = page.Next
		seen[next] = true
	}

	parents := make(map[string]huaweiDriveFile)
	changes := make([]DeltaChange, 0, len(latest))
	for i, change := range rawChanges {
		if latest[change.ID] != i {
			continue
		}
		if change.ID == scope.ID {
			return nil, "", true, nil
		}
		file := change.File
		if *change.Deleted || change.ChangeType == "trashDone" || (file != nil && file.Recycled) {
			changes = append(changes, DeltaChange{RemoteID: change.ID, Deleted: true})
			continue
		}
		if file == nil || file.MimeType == "" || !ValidRelativePath(file.Name) || strings.Contains(file.Name, "/") ||
			len(file.Parents) != 1 || !validHuaweiID(file.Parents[0]) {
			return nil, "", true, nil
		}
		parentID := file.Parents[0]
		parentPath, inScope, err := b.deltaParentPath(ctx, parentID, scope.ID, parents)
		if errors.Is(err, ErrNotFound) {
			return nil, "", true, nil
		}
		if err != nil {
			return nil, "", false, err
		}
		if !inScope {
			// A move out of the task root may only appear as an update in the account feed.
			changes = append(changes, DeltaChange{RemoteID: change.ID, Deleted: true})
			continue
		}
		if file.isDir() {
			// A move or restore can introduce a subtree without events for its children.
			return nil, "", true, nil
		}
		e, err := file.entry(path.Join(parentPath, file.Name), parentID)
		if err != nil {
			return nil, "", false, err
		}
		changes = append(changes, DeltaChange{
			RemoteID: e.RemoteID, ParentID: e.ParentID, Name: e.Name, RelPath: e.RelPath, EntryType: "file",
			Size: e.Size, ModTime: e.ModTime, ETag: e.ETag, HashAlgo: e.HashAlgo, Hash: e.Hash,
		})
	}
	encoded, err := json.Marshal(saved)
	return changes, string(encoded), false, err
}

func (b *huaweiDriveBackend) deltaParentPath(ctx context.Context, parentID, rootID string, parents map[string]huaweiDriveFile) (string, bool, error) {
	var rel string
	seen := make(map[string]bool)
	for parentID != rootID {
		if parentID == huaweiDriveRoot {
			return "", false, nil
		}
		if seen[parentID] {
			return "", false, errors.New("华为云空间变更记录的父目录构成循环")
		}
		seen[parentID] = true
		parent, ok := parents[parentID]
		if !ok {
			var err error
			parent, err = b.getFile(ctx, parentID)
			if err != nil {
				return "", false, err
			}
			parents[parentID] = parent
		}
		if parent.Recycled {
			return "", false, nil
		}
		if !parent.isDir() || !ValidRelativePath(parent.Name) || strings.Contains(parent.Name, "/") ||
			len(parent.Parents) != 1 || !validHuaweiID(parent.Parents[0]) {
			return "", false, ErrNotFound
		}
		rel = path.Join(parent.Name, rel)
		parentID = parent.Parents[0]
	}
	return rel, true, nil
}
