package aliyundrive

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// List implements provider.Backend by enumerating direct children under remotePath.
func (c *Client) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	entries, err := c.listDir(ctx, clean)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]provider.RemoteEntry, 0, len(entries))
	for _, e := range entries {
		childRel := e.Name
		if clean != "" {
			childRel = clean + "/" + e.Name
		}
		out = append(out, e.toRemoteEntry(childRel))
	}
	return out, nil
}

// Stat implements provider.Backend by returning metadata for remotePath.
func (c *Client) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{
			RemoteID: c.rootFolderID,
			Name:     "",
			RelPath:  "",
			IsDir:    true,
		}, nil
	}
	entry, err := c.statEntry(ctx, clean)
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	return entry.toRemoteEntry(clean), nil
}

// Mkdir implements provider.Backend by recursively and idempotently creating remotePath.
func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{
			RemoteID: c.rootFolderID,
			Name:     "",
			RelPath:  "",
			IsDir:    true,
		}, nil
	}
	entry, err := c.mkdirAll(ctx, clean)
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	return entry.toRemoteEntry(clean), nil
}

// Open implements provider.Backend by opening remotePath for streaming starting at offset.
func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	if offset < 0 {
		return nil, fmt.Errorf("aliyundrive invalid open offset: %d", offset)
	}
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return nil, errors.New("aliyundrive open requires a non-empty file path")
	}

	entry, err := c.statEntry(ctx, clean)
	if err != nil {
		return nil, mapError(err)
	}
	if entry.IsDir {
		return nil, fmt.Errorf("aliyundrive cannot open directory %q", clean)
	}
	if entry.Size == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	if offset >= entry.Size {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}

	driveID, err := c.ensureDriveID(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	for attempt := 0; attempt < 2; attempt++ {
		dlURL, err := c.getDownloadURL(ctx, driveID, entry)
		if err != nil {
			return nil, mapError(err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", c.userAgent)
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}

		if err := c.waitPacer(ctx); err != nil {
			return nil, err
		}
		resp, err := c.streamClient.Do(req)
		if err != nil {
			return nil, err
		}

		if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusGone) && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			continue
		}

		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			if offset >= entry.Size {
				return io.NopCloser(bytes.NewReader(nil)), nil
			}
			return nil, fmt.Errorf("aliyundrive download range %d not satisfiable for %q (size=%d)", offset, clean, entry.Size)
		}

		if isRateLimitStatus(resp.StatusCode) {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			return nil, c.recordRateLimit(&provider.RateLimitError{
				RetryAfter: retryAfter,
				Message:    fmt.Sprintf("aliyundrive download rate limited (http %d): %s", resp.StatusCode, scrubSecrets(strings.TrimSpace(string(snippet)))),
			})
		}

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("aliyundrive download %q failed (http %d): %s", clean, resp.StatusCode, scrubSecrets(strings.TrimSpace(string(snippet))))
		}

		if offset > 0 && resp.StatusCode == http.StatusOK {
			if _, copyErr := io.CopyN(io.Discard, resp.Body, offset); copyErr != nil {
				_ = resp.Body.Close()
				if errors.Is(copyErr, io.EOF) {
					return io.NopCloser(bytes.NewReader(nil)), nil
				}
				return nil, fmt.Errorf("aliyundrive skip %d bytes on 200 OK download: %w", offset, copyErr)
			}
		}

		c.recordSuccess()
		return resp.Body, nil
	}

	return nil, fmt.Errorf("aliyundrive download %q failed after refreshing download url", clean)
}

// Delete implements provider.Backend using the configured RemoveWay ("trash" or "delete").
func (c *Client) Delete(ctx context.Context, remotePath string) error {
	return c.deletePath(ctx, remotePath, nil)
}

// DeleteIfUnchanged implements provider.versionedDeleter for safe conditional deletion.
func (c *Client) DeleteIfUnchanged(ctx context.Context, remotePath string, expected provider.RemoteEntry) error {
	return c.deletePath(ctx, remotePath, &expected)
}

func (c *Client) deletePath(ctx context.Context, remotePath string, expected *provider.RemoteEntry) error {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return errors.New("aliyundrive cannot delete remote root directory")
	}
	freshCtx := provider.WithFreshMetadata(ctx)
	entry, err := c.statEntry(freshCtx, clean)
	if err != nil {
		return mapError(err)
	}
	if expected != nil {
		if !provider.MatchesRemoteVersion(*expected, entry.toRemoteEntry(clean)) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, clean)
		}
		if entry.IsDir {
			children, err := c.listDirByIDRaw(freshCtx, entry.FileID)
			if err != nil {
				return mapError(err)
			}
			if len(children) != 0 {
				return fmt.Errorf("%w: directory %q is no longer empty", provider.ErrRemoteChanged, clean)
			}
		}
	}

	if err := c.deleteFileByID(ctx, entry.FileID); err != nil {
		return mapError(err)
	}
	c.cache.invalidateSubtree(entry.ParentFileID, clean)
	return nil
}

// Move implements provider.Backend:
//   - same directory rename -> /adrive/v1.0/openFile/update
//   - cross directory move  -> /adrive/v1.0/openFile/move
//   - cross directory + rename -> move + update combo
func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	srcClean := cleanRelPath(srcPath)
	dstClean := cleanRelPath(dstPath)
	if srcClean == "" || dstClean == "" {
		return errors.New("aliyundrive move requires non-empty source and destination paths")
	}
	if srcClean == dstClean {
		return nil
	}
	if strings.HasPrefix(dstClean, srcClean+"/") || strings.HasPrefix(srcClean, dstClean+"/") {
		return fmt.Errorf("aliyundrive invalid move %q -> %q", srcClean, dstClean)
	}

	dstName := path.Base(dstClean)
	if err := validateEntryName(dstName); err != nil {
		return err
	}

	freshCtx := provider.WithFreshMetadata(ctx)
	srcEntry, err := c.statEntry(freshCtx, srcClean)
	if err != nil {
		return mapError(err)
	}

	srcParentRel := parentRelPath(srcClean)
	dstParentRel := parentRelPath(dstClean)

	dstParentID := srcEntry.ParentFileID
	if dstParentRel != srcParentRel {
		if dstParentRel == "" {
			dstParentID = c.rootFolderID
		} else {
			dstParentEntry, err := c.mkdirAll(ctx, dstParentRel)
			if err != nil {
				return mapError(err)
			}
			dstParentID = dstParentEntry.FileID
		}
	}

	defer func() {
		c.cache.invalidateSubtree(srcEntry.ParentFileID, srcClean)
		c.cache.invalidateSubtree(dstParentID, dstClean)
		if srcParentRel != "" {
			c.cache.invalidateDir(srcEntry.ParentFileID, srcParentRel)
		} else {
			c.cache.invalidateDir(c.rootFolderID, "")
		}
		if dstParentRel != "" {
			c.cache.invalidateDir(dstParentID, dstParentRel)
		} else {
			c.cache.invalidateDir(c.rootFolderID, "")
		}
	}()

	driveID, err := c.ensureDriveID(ctx)
	if err != nil {
		return mapError(err)
	}

	// Case 1: Same directory rename -> /adrive/v1.0/openFile/update.
	if srcEntry.ParentFileID == dstParentID {
		if existing, statErr := c.statChildFresh(ctx, dstParentID, dstName); statErr == nil && existing.FileID != "" && existing.FileID != srcEntry.FileID {
			if existing.IsDir {
				return fmt.Errorf("aliyundrive cannot overwrite directory %q with %q", dstClean, srcClean)
			}
			if err := c.trashFileByID(ctx, existing.FileID); err != nil {
				return mapError(err)
			}
		} else if statErr != nil && !errors.Is(statErr, provider.ErrNotFound) {
			return mapError(statErr)
		}
		if err := c.renameFileByID(ctx, driveID, srcEntry.FileID, dstName); err != nil {
			return mapError(err)
		}
		return nil
	}

	// Case 2: Cross-directory move, same name -> /adrive/v1.0/openFile/move.
	if srcEntry.Name == dstName {
		if err := c.moveFileWithOverwrite(ctx, driveID, srcEntry.FileID, dstParentID, dstName); err != nil {
			return mapError(err)
		}
		return nil
	}

	// Case 3: Cross-directory move + rename.
	// Remove any existing destination entry first so rename won't collide.
	if existing, statErr := c.statChildFresh(ctx, dstParentID, dstName); statErr == nil && existing.FileID != "" && existing.FileID != srcEntry.FileID {
		if existing.IsDir {
			return fmt.Errorf("aliyundrive cannot overwrite directory %q with %q", dstClean, srcClean)
		}
		if err := c.trashFileByID(ctx, existing.FileID); err != nil {
			return mapError(err)
		}
	} else if statErr != nil && !errors.Is(statErr, provider.ErrNotFound) {
		return mapError(statErr)
	}

	// Check whether an unrelated entry with srcEntry.Name already exists in dstParentID.
	_, collisionErr := c.statChildFresh(ctx, dstParentID, srcEntry.Name)
	hasSrcNameCollision := collisionErr == nil
	if collisionErr != nil && !errors.Is(collisionErr, provider.ErrNotFound) {
		return mapError(collisionErr)
	}

	if !hasSrcNameCollision {
		// Move to destination parent first, then rename to dstName.
		if err := c.moveFileByID(ctx, driveID, srcEntry.FileID, dstParentID, false); err != nil {
			return mapError(err)
		}
		if err := c.renameFileByID(ctx, driveID, srcEntry.FileID, dstName); err != nil {
			return mapError(err)
		}
		return nil
	}

	// Avoid colliding with an unrelated dstParent/srcName entry by renaming before moving.
	tempName := dstName
	if _, srcDstCollErr := c.statChildFresh(ctx, srcEntry.ParentFileID, dstName); srcDstCollErr == nil {
		tempName = ".opensync.tmp." + randomHex(8) + "." + dstName
	}
	if err := c.renameFileByID(ctx, driveID, srcEntry.FileID, tempName); err != nil {
		return mapError(err)
	}
	if err := c.moveFileByID(ctx, driveID, srcEntry.FileID, dstParentID, false); err != nil {
		// Best-effort rollback of the pre-rename.
		_ = c.renameFileByID(context.WithoutCancel(ctx), driveID, srcEntry.FileID, srcEntry.Name)
		return mapError(err)
	}
	if tempName != dstName {
		if err := c.renameFileByID(ctx, driveID, srcEntry.FileID, dstName); err != nil {
			return mapError(err)
		}
	}
	return nil
}

// --- Low-level AliyunDrive OpenAPI directory & file operations ---

func (c *Client) listDirByIDRaw(ctx context.Context, parentID string) ([]fileEntry, error) {
	driveID, err := c.ensureDriveID(ctx)
	if err != nil {
		return nil, err
	}

	var (
		all         []fileEntry
		marker      string
		seenMarkers = make(map[string]struct{})
		seenIDs     = make(map[string]struct{})
	)

	for page := 0; page < 20000; page++ {
		payload := map[string]any{
			"drive_id":        driveID,
			"parent_file_id":  parentID,
			"limit":           DefaultListLimit,
			"order_by":        "name",
			"order_direction": "ASC",
		}
		if marker != "" {
			payload["marker"] = marker
		}

		var resp listFilesResp
		if err := c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/openFile/list", payload, &resp); err != nil {
			return nil, err
		}

		for _, item := range resp.Items {
			entry := item.toEntry(parentID)
			if entry.FileID == "" || entry.Name == "" {
				continue
			}
			if _, dup := seenIDs[entry.FileID]; dup {
				continue
			}
			seenIDs[entry.FileID] = struct{}{}
			all = append(all, entry)
		}

		next := strings.TrimSpace(resp.NextMarker)
		if next == "" {
			return all, nil
		}
		if _, seen := seenMarkers[next]; seen {
			return nil, fmt.Errorf("aliyundrive list pagination loop detected at marker %q", next)
		}
		seenMarkers[next] = struct{}{}
		marker = next
	}
	return nil, errors.New("aliyundrive directory listing exceeded maximum page count")
}

func (c *Client) listDirByIDWithPath(ctx context.Context, parentID, dirRel string) ([]fileEntry, error) {
	if provider.FreshMetadataRequired(ctx) {
		return c.listDirByIDRaw(ctx, parentID)
	}
	if cached, ok := c.cache.getDir(parentID); ok {
		return cached, nil
	}

	c.cache.mu.Lock()
	if flight, exists := c.cache.inFlight[parentID]; exists {
		c.cache.mu.Unlock()
		select {
		case <-flight.done:
			if flight.err != nil {
				return nil, flight.err
			}
			out := make([]fileEntry, len(flight.entries))
			copy(out, flight.entries)
			return out, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	flight := &dirFlight{done: make(chan struct{})}
	c.cache.inFlight[parentID] = flight
	c.cache.mu.Unlock()

	go func() {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		entries, err := c.listDirByIDRaw(fetchCtx, parentID)
		c.cache.mu.Lock()
		if c.cache.inFlight[parentID] == flight {
			delete(c.cache.inFlight, parentID)
			if err == nil {
				c.cache.setDirLocked(parentID, dirRel, entries)
			}
		}
		c.cache.mu.Unlock()
		flight.entries = entries
		flight.err = err
		close(flight.done)
	}()

	select {
	case <-flight.done:
		if flight.err != nil {
			return nil, flight.err
		}
		out := make([]fileEntry, len(flight.entries))
		copy(out, flight.entries)
		return out, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Client) statChildFresh(ctx context.Context, parentID, name string) (fileEntry, error) {
	entries, err := c.listDirByIDRaw(ctx, parentID)
	if err != nil {
		return fileEntry{}, err
	}
	for _, e := range entries {
		if e.Name == name {
			return e, nil
		}
	}
	return fileEntry{}, provider.ErrNotFound
}

func (c *Client) statEntry(ctx context.Context, relPath string) (fileEntry, error) {
	return c.statEntryWithAncestors(ctx, relPath, false)
}

func (c *Client) resolveBatchParent(ctx context.Context, rel string) (string, error) {
	entry, err := c.statEntryWithAncestors(ctx, rel, true)
	if err != nil {
		return "", mapError(err)
	}
	if !entry.IsDir {
		return "", provider.ErrNotFound
	}
	return entry.FileID, nil
}

func (c *Client) statEntryWithAncestors(ctx context.Context, relPath string, freshAncestors bool) (fileEntry, error) {
	clean := cleanRelPath(relPath)
	if clean == "" {
		return fileEntry{
			FileID: c.rootFolderID,
			Name:   "",
			IsDir:  true,
		}, nil
	}

	fresh := provider.FreshMetadataRequired(ctx)
	parts := strings.Split(clean, "/")

	resolve := func(freshAll bool) (fileEntry, error) {
		curID := c.rootFolderID
		curRel := ""
		for i, seg := range parts {
			isLeaf := i == len(parts)-1
			forceFreshStep := freshAll || (fresh && isLeaf)
			if !forceFreshStep {
				if child, found, ok := c.cache.getChild(curID, seg); ok {
					if !found {
						return fileEntry{}, provider.ErrNotFound
					}
					if isLeaf {
						return child, nil
					}
					if !child.IsDir {
						return fileEntry{}, provider.ErrNotFound
					}
					curID = child.FileID
					if curRel == "" {
						curRel = seg
					} else {
						curRel += "/" + seg
					}
					continue
				}
			}

			var (
				entries []fileEntry
				err     error
			)
			if forceFreshStep {
				entries, err = c.listDirByIDRaw(ctx, curID)
			} else {
				stepCtx := ctx
				if fresh {
					stepCtx = provider.WithoutFreshMetadata(ctx)
				}
				entries, err = c.listDirByIDWithPath(stepCtx, curID, curRel)
			}
			if err != nil {
				return fileEntry{}, err
			}

			var matched *fileEntry
			for idx := range entries {
				if entries[idx].Name == seg {
					matched = &entries[idx]
					break
				}
			}
			if matched == nil {
				return fileEntry{}, provider.ErrNotFound
			}
			if isLeaf {
				return *matched, nil
			}
			if !matched.IsDir {
				return fileEntry{}, provider.ErrNotFound
			}
			curID = matched.FileID
			if curRel == "" {
				curRel = seg
			} else {
				curRel += "/" + seg
			}
		}
		return fileEntry{}, provider.ErrNotFound
	}

	entry, err := resolve(freshAncestors)
	if err != nil && !freshAncestors && fresh && len(parts) > 1 && errors.Is(err, provider.ErrNotFound) {
		return resolve(true)
	}
	return entry, err
}

func (c *Client) listDir(ctx context.Context, relPath string) ([]fileEntry, error) {
	clean := cleanRelPath(relPath)
	if clean == "" {
		return c.listDirByIDWithPath(ctx, c.rootFolderID, "")
	}
	if !provider.FreshMetadataRequired(ctx) {
		if id, ok := c.cache.getPathID(clean); ok {
			if entries, hit := c.cache.getDir(id); hit {
				return entries, nil
			}
		}
	}
	st, err := c.statEntry(ctx, clean)
	if err != nil {
		return nil, err
	}
	if !st.IsDir {
		return nil, fmt.Errorf("aliyundrive path %q is not a directory", clean)
	}
	return c.listDirByIDWithPath(ctx, st.FileID, clean)
}

func (c *Client) mkdirAll(ctx context.Context, relPath string) (fileEntry, error) {
	clean := cleanRelPath(relPath)
	if clean == "" {
		return fileEntry{FileID: c.rootFolderID, IsDir: true}, nil
	}
	if st, err := c.statEntry(ctx, clean); err == nil {
		if !st.IsDir {
			return fileEntry{}, fmt.Errorf("aliyundrive path %q already exists as a file", clean)
		}
		return st, nil
	} else if !errors.Is(err, provider.ErrNotFound) {
		return fileEntry{}, err
	}

	c.mkdirMu.Lock()
	defer c.mkdirMu.Unlock()

	driveID, err := c.ensureDriveID(ctx)
	if err != nil {
		return fileEntry{}, err
	}

	parts := strings.Split(clean, "/")
	curID := c.rootFolderID
	curRel := ""
	var lastEntry fileEntry

	for _, seg := range parts {
		if err := validateEntryName(seg); err != nil {
			return fileEntry{}, err
		}
		nextRel := seg
		if curRel != "" {
			nextRel = curRel + "/" + seg
		}

		entries, err := c.listDirByIDWithPath(ctx, curID, curRel)
		if err != nil {
			return fileEntry{}, err
		}
		var existing *fileEntry
		for i := range entries {
			if entries[i].Name == seg {
				existing = &entries[i]
				break
			}
		}
		if existing != nil {
			if !existing.IsDir {
				return fileEntry{}, fmt.Errorf("aliyundrive path %q already exists as a file", nextRel)
			}
			curID = existing.FileID
			curRel = nextRel
			lastEntry = *existing
			continue
		}

		var resp createFileResp
		createErr := c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/openFile/create", map[string]any{
			"drive_id":        driveID,
			"parent_file_id":  curID,
			"name":            seg,
			"type":            "folder",
			"check_name_mode": "refuse",
		}, &resp)
		c.cache.invalidateDir(curID, curRel)

		if createErr != nil {
			var apiErr *APIError
			if errors.As(createErr, &apiErr) && apiErr.isAlreadyExistsError() {
				// Concurrent creator created it; re-list to locate the folder.
				found, findErr := c.statChildFresh(ctx, curID, seg)
				if findErr == nil && found.IsDir {
					c.cache.setPathID(nextRel, found.FileID)
					curID = found.FileID
					curRel = nextRel
					lastEntry = found
					continue
				}
			}
			return fileEntry{}, createErr
		}

		newID := strings.TrimSpace(resp.FileID)
		if newID == "" {
			found, findErr := c.statChildFresh(ctx, curID, seg)
			if findErr != nil || !found.IsDir {
				return fileEntry{}, fmt.Errorf("aliyundrive mkdir %q returned empty file_id", nextRel)
			}
			newID = found.FileID
		}

		created := fileEntry{
			FileID:       newID,
			ParentFileID: curID,
			Name:         seg,
			IsDir:        true,
			ModTime:      time.Now().UTC(),
		}
		c.cache.setPathID(nextRel, newID)
		curID = newID
		curRel = nextRel
		lastEntry = created
	}

	return lastEntry, nil
}

func (c *Client) getDownloadURL(ctx context.Context, driveID string, entry fileEntry) (string, error) {
	var resp getDownloadURLResp
	if err := c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/openFile/getDownloadUrl", map[string]any{
		"drive_id":   driveID,
		"file_id":    entry.FileID,
		"expire_sec": DefaultDownloadExpireSec,
	}, &resp); err != nil {
		return "", err
	}
	dlURL := strings.TrimSpace(resp.URL)
	if dlURL == "" {
		return "", fmt.Errorf("aliyundrive getDownloadUrl returned empty url for file_id %q", entry.FileID)
	}
	return dlURL, nil
}

func (c *Client) deleteFileByID(ctx context.Context, fileID string) error {
	driveID, err := c.ensureDriveID(ctx)
	if err != nil {
		return err
	}
	endpoint := "/adrive/v1.0/openFile/recyclebin/trash"
	if c.removeWay == "delete" {
		endpoint = "/adrive/v1.0/openFile/delete"
	}
	return c.doAPI(ctx, http.MethodPost, endpoint, map[string]any{
		"drive_id": driveID,
		"file_id":  fileID,
	}, nil)
}

// trashFileByID moves an entry to the recycle bin. Internal overwrite paths use
// this even when RemoveWay=delete so a failed replacement never permanently
// destroys the only copy of the previous version.
func (c *Client) trashFileByID(ctx context.Context, fileID string) error {
	driveID, err := c.ensureDriveID(ctx)
	if err != nil {
		return err
	}
	return c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/openFile/recyclebin/trash", map[string]any{
		"drive_id": driveID,
		"file_id":  fileID,
	}, nil)
}

func (c *Client) renameFileByID(ctx context.Context, driveID, fileID, newName string) error {
	var updated fileItem
	return c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/openFile/update", map[string]any{
		"drive_id":        driveID,
		"file_id":         fileID,
		"name":            newName,
		"check_name_mode": "refuse",
	}, &updated)
}

func (c *Client) moveFileByID(ctx context.Context, driveID, fileID, toParentID string, overwrite bool) error {
	var resp moveResp
	return c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/openFile/move", map[string]any{
		"drive_id":          driveID,
		"file_id":           fileID,
		"to_parent_file_id": toParentID,
		"check_name_mode":   "refuse",
		"overwrite":         overwrite,
	}, &resp)
}

func (c *Client) moveFileWithOverwrite(ctx context.Context, driveID, fileID, toParentID, dstName string) error {
	var resp moveResp
	err := c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/openFile/move", map[string]any{
		"drive_id":          driveID,
		"file_id":           fileID,
		"to_parent_file_id": toParentID,
		"check_name_mode":   "refuse",
		"overwrite":         true,
	}, &resp)
	if err == nil && !resp.Exist {
		return nil
	}
	var apiErr *APIError
	conflict := (err == nil && resp.Exist) || (errors.As(err, &apiErr) && apiErr.isAlreadyExistsError())
	if !conflict {
		return err
	}

	// Fallback if server rejected due to existing destination entry despite overwrite=true.
	existing, statErr := c.statChildFresh(ctx, toParentID, dstName)
	if statErr != nil {
		if err != nil {
			return err
		}
		return statErr
	}
	if existing.FileID == fileID {
		return nil
	}
	if existing.IsDir {
		return fmt.Errorf("aliyundrive cannot overwrite directory %q with file %q", dstName, fileID)
	}
	if delErr := c.trashFileByID(ctx, existing.FileID); delErr != nil {
		return delErr
	}
	return c.moveFileByID(ctx, driveID, fileID, toParentID, true)
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
