package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"
)

const (
	huaweiDeltaPageSize = 100
	huaweiDeltaMaxPages = 256
)

type huaweiDriveCursor struct {
	AccountRootID string `json:"accountRoot"`
	RootID        string `json:"root"`
	Value         string `json:"cursor"`
}

type huaweiDriveChange struct {
	ID         string           `json:"fileId"`
	Deleted    *bool            `json:"deleted"`
	ChangeType string           `json:"changeType"`
	File       *huaweiDriveFile `json:"file"`
}

func (b *huaweiDriveBackend) DeltaList(ctx context.Context, cursor string) ([]DeltaChange, string, bool, error) {
	var saved huaweiDriveCursor
	if cursor != "" && (json.Unmarshal([]byte(cursor), &saved) != nil || !validHuaweiID(saved.RootID) ||
		!validHuaweiID(saved.AccountRootID) || strings.TrimSpace(saved.Value) == "") {
		return nil, "", true, nil
	}
	accountRoot, err := b.getFile(ctx, huaweiDriveRoot)
	if errors.Is(err, ErrNotFound) || (err == nil && (!accountRoot.isDir() || accountRoot.Recycled)) {
		return nil, "", true, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	freshCtx := WithFreshMetadata(ctx)
	scope, err := b.resolve(freshCtx, "", false)
	if errors.Is(err, ErrNotFound) || (err == nil && !scope.isDir()) {
		return nil, "", true, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	if scope.ID == huaweiDriveRoot {
		scope.ID = accountRoot.ID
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
			return nil, "", true, nil
		}
		encoded, err := json.Marshal(huaweiDriveCursor{AccountRootID: accountRoot.ID, RootID: scope.ID, Value: response.Start})
		return nil, string(encoded), false, err
	}
	if saved.RootID != scope.ID || saved.AccountRootID != accountRoot.ID {
		return nil, "", true, nil
	}
	query.Set("containers", "drive")
	query.Set("pageSize", strconv.Itoa(huaweiDeltaPageSize))
	query.Set("includeDeleted", "true")
	next := saved.Value
	seen := map[string]bool{next: true}
	var rawChanges []huaweiDriveChange
	latest := make(map[string]int)
	for pageNumber := 1; ; pageNumber++ {
		var page struct {
			Changes []huaweiDriveChange `json:"changes"`
			Next    string              `json:"nextCursor"`
			Start   string              `json:"newStartCursor"`
		}
		query.Set("cursor", next)
		err := b.jsonRequest(ctx, http.MethodGet, b.endpoints.api+"/changes?"+query.Encode(), nil, &page)
		if err != nil {
			var responseErr *huaweiDriveError
			if errors.As(err, &responseErr) {
				switch responseErr.status {
				case http.StatusBadRequest, http.StatusGone, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
					return nil, "", true, nil
				}
			}
			return nil, "", false, err
		}
		if page.Changes == nil || len(page.Changes) > huaweiDeltaPageSize {
			return nil, "", true, nil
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
				return nil, "", true, nil
			}
			saved.Value = page.Start
			break
		}
		if seen[page.Next] || strings.TrimSpace(page.Next) == "" || pageNumber == huaweiDeltaMaxPages {
			return nil, "", true, nil
		}
		next = page.Next
		seen[next] = true
	}

	parents := make(map[string]huaweiDriveFile)
	resolved := make(map[string]huaweiDeltaParent)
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
		parentPath, inScope, err := b.deltaParentPath(ctx, parentID, scope.ID, accountRoot.ID, parents, resolved)
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrCursorExpired) {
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
		// A directory change can introduce an entire subtree without child events.
		if file.isDir() || file.Size == nil {
			return nil, "", true, nil
		}
		if parentID == huaweiDriveRoot || parentID == accountRoot.ID {
			parentID = accountRoot.ID
			if b.rootID == huaweiDriveRoot && b.rootPath == "" {
				parentID = huaweiDriveRoot
			}
		}
		e, err := file.entry(path.Join(parentPath, file.Name), parentID)
		if err != nil {
			return nil, "", true, nil
		}
		changes = append(changes, DeltaChange{
			RemoteID: e.RemoteID, ParentID: e.ParentID, Name: e.Name, RelPath: e.RelPath, EntryType: "file",
			Size: e.Size, ModTime: e.ModTime, ETag: e.ETag, HashAlgo: e.HashAlgo, Hash: e.Hash,
		})
	}
	if b.rootPath != "" {
		// An ancestor may have moved while the account change feed was being read.
		current, err := b.resolve(freshCtx, "", false)
		if errors.Is(err, ErrNotFound) || (err == nil && (!current.isDir() || current.ID != scope.ID)) {
			return nil, "", true, nil
		}
		if err != nil {
			return nil, "", false, err
		}
	}
	encoded, err := json.Marshal(saved)
	return changes, string(encoded), false, err
}

type huaweiDeltaParent struct {
	rel     string
	inScope bool
}

func (b *huaweiDriveBackend) deltaParentPath(
	ctx context.Context,
	parentID, rootID, accountRootID string,
	parents map[string]huaweiDriveFile,
	resolved map[string]huaweiDeltaParent,
) (string, bool, error) {
	if parentID == huaweiDriveRoot {
		parentID = accountRootID
	}
	if cached, ok := resolved[parentID]; ok {
		return cached.rel, cached.inScope, nil
	}
	if parentID == rootID {
		return "", true, nil
	}
	if parentID == accountRootID {
		return "", false, nil
	}

	var chain []string
	var names []string
	seen := make(map[string]bool)
	cur := parentID
	var baseRel string
	var inScope bool
	for {
		if cur == huaweiDriveRoot {
			cur = accountRootID
		}
		if cached, ok := resolved[cur]; ok {
			baseRel = cached.rel
			inScope = cached.inScope
			break
		}
		if cur == rootID {
			inScope = true
			break
		}
		if cur == accountRootID {
			inScope = false
			break
		}
		if seen[cur] {
			return "", false, ErrCursorExpired
		}
		seen[cur] = true
		parent, ok := parents[cur]
		if !ok {
			var err error
			parent, err = b.getFile(ctx, cur)
			if err != nil {
				return "", false, err
			}
			parents[cur] = parent
		}
		if parent.Recycled {
			inScope = false
			break
		}
		if !parent.isDir() || !ValidRelativePath(parent.Name) || strings.Contains(parent.Name, "/") ||
			len(parent.Parents) != 1 || !validHuaweiID(parent.Parents[0]) {
			return "", false, ErrNotFound
		}
		chain = append(chain, cur)
		names = append(names, parent.Name)
		cur = parent.Parents[0]
	}
	rel := baseRel
	for i := len(chain) - 1; i >= 0; i-- {
		if inScope {
			rel = path.Join(rel, names[i])
			resolved[chain[i]] = huaweiDeltaParent{rel: rel, inScope: true}
		} else {
			resolved[chain[i]] = huaweiDeltaParent{inScope: false}
		}
	}
	if !inScope {
		return "", false, nil
	}
	return rel, true, nil
}
