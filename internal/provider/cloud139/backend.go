package cloud139

import (
	"bytes"
	"context"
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
		return nil, fmt.Errorf("cloud139: invalid open offset: %d", offset)
	}
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return nil, errors.New("cloud139: open requires a non-empty file path")
	}

	entry, err := c.statEntry(ctx, clean)
	if err != nil {
		return nil, mapError(err)
	}
	if entry.IsDir {
		return nil, fmt.Errorf("cloud139: cannot open directory %q", clean)
	}
	if entry.Size == 0 || offset >= entry.Size {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}

	for attempt := 0; attempt < 2; attempt++ {
		dlURL, err := c.getDownloadURL(ctx, entry.FileID)
		if err != nil {
			return nil, mapError(err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", c.userAgent)
		req.Header.Set("Referer", c.webOrigin+"/")
		req.Header.Set("Origin", c.webOrigin)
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

		if isStaleSignedURLStatus(resp.StatusCode) && attempt == 0 {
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
			return nil, fmt.Errorf("cloud139: download range %d not satisfiable for %q (size=%d)", offset, clean, entry.Size)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			return nil, c.rateLimitError(retryAfter, fmt.Sprintf("cloud139 download rate limited (http 429): %s", c.scrubSecrets(strings.TrimSpace(string(snippet)))))
		}

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("cloud139: download %q failed (http %d): %s", clean, resp.StatusCode, c.scrubSecrets(strings.TrimSpace(string(snippet))))
		}
		if c.pacer != nil {
			c.pacer.OnSuccess()
		}

		if offset > 0 && resp.StatusCode == http.StatusOK {
			if _, copyErr := io.CopyN(io.Discard, resp.Body, offset); copyErr != nil {
				_ = resp.Body.Close()
				if errors.Is(copyErr, io.EOF) {
					return io.NopCloser(bytes.NewReader(nil)), nil
				}
				return nil, fmt.Errorf("cloud139: skip %d bytes on 200 OK download: %w", offset, copyErr)
			}
		}

		return resp.Body, nil
	}

	return nil, fmt.Errorf("cloud139: download %q failed after refreshing signed url", clean)
}

func isStaleSignedURLStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
		http.StatusNotFound, http.StatusConflict, http.StatusGone:
		return true
	default:
		return false
	}
}

// Delete implements provider.Backend using the configured RemoveWay ("trash" or "delete").
func (c *Client) Delete(ctx context.Context, remotePath string) error {
	return c.deletePath(ctx, remotePath, nil)
}

// DeleteIfUnchanged implements conditional deletion verified against a fresh snapshot.
func (c *Client) DeleteIfUnchanged(ctx context.Context, remotePath string, expected provider.RemoteEntry) error {
	return c.deletePath(ctx, remotePath, &expected)
}

func (c *Client) deletePath(ctx context.Context, remotePath string, expected *provider.RemoteEntry) error {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return errors.New("cloud139: cannot delete remote root directory")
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

	if err := c.deleteFilesByID(ctx, []string{entry.FileID}); err != nil {
		return mapError(err)
	}
	c.cache.invalidateSubtree(entry.ParentFileID, clean)
	return nil
}

// Move implements provider.Backend:
//   - same directory rename -> /file/update
//   - cross directory move  -> /file/batchMove
//   - cross directory + rename -> safe move + rename with collision avoidance and rollback
func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	srcClean := cleanRelPath(srcPath)
	dstClean := cleanRelPath(dstPath)
	if srcClean == "" || dstClean == "" {
		return errors.New("cloud139: move requires non-empty source and destination paths")
	}
	if srcClean == dstClean {
		return nil
	}
	if strings.HasPrefix(dstClean, srcClean+"/") || strings.HasPrefix(srcClean, dstClean+"/") {
		return fmt.Errorf("cloud139: invalid move %q -> %q", srcClean, dstClean)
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
			dstParentEntry, err := c.mkdirAll(freshCtx, dstParentRel)
			if err != nil {
				return mapError(err)
			}
			dstParentID = dstParentEntry.FileID
		}
	}

	defer func() {
		c.cache.invalidateSubtree(srcEntry.ParentFileID, srcClean)
		c.cache.invalidateSubtree(dstParentID, dstClean)
		c.cache.invalidateDir(srcEntry.ParentFileID, srcParentRel)
		c.cache.invalidateDir(dstParentID, dstParentRel)
	}()

	// Check if a destination entry already exists and prepare atomic swap if needed.
	var existingDst *fileEntry
	if existing, statErr := c.statChildFresh(ctx, dstParentID, dstName); statErr == nil && existing.FileID != "" && existing.FileID != srcEntry.FileID {
		if existing.IsDir {
			return fmt.Errorf("cloud139: cannot overwrite directory %q with %q", dstClean, srcClean)
		}
		existingDst = &existing
	} else if statErr != nil && !errors.Is(statErr, provider.ErrNotFound) {
		return mapError(statErr)
	}

	// Move aside any existing destination file using a temporary backup name so we
	// can roll back if the move/rename fails.
	var backupName string
	if existingDst != nil {
		backupName = swapBackupPrefix + randomHex(6) + "." + dstName
		if err := c.renameFileByID(ctx, existingDst.FileID, backupName); err != nil {
			return mapError(err)
		}
	}
	restoreBackup := func() {
		if existingDst != nil && backupName != "" {
			_ = c.renameFileByID(context.WithoutCancel(ctx), existingDst.FileID, dstName)
		}
	}

	// Case 1: Same-directory rename.
	if srcEntry.ParentFileID == dstParentID {
		if err := c.renameFileByID(ctx, srcEntry.FileID, dstName); err != nil {
			restoreBackup()
			return mapError(err)
		}
		if existingDst != nil {
			_ = c.deleteFilesByID(context.WithoutCancel(ctx), []string{existingDst.FileID})
		}
		return nil
	}

	// Case 2: Cross-directory move, same name.
	if srcEntry.Name == dstName {
		if err := c.moveFilesByID(ctx, []string{srcEntry.FileID}, dstParentID); err != nil {
			restoreBackup()
			return mapError(err)
		}
		if existingDst != nil {
			_ = c.deleteFilesByID(context.WithoutCancel(ctx), []string{existingDst.FileID})
		}
		return nil
	}

	// Case 3: Cross-directory move + rename.
	_, collisionErr := c.statChildFresh(ctx, dstParentID, srcEntry.Name)
	hasSrcNameCollision := collisionErr == nil
	if collisionErr != nil && !errors.Is(collisionErr, provider.ErrNotFound) {
		restoreBackup()
		return mapError(collisionErr)
	}

	if !hasSrcNameCollision {
		if err := c.moveFilesByID(ctx, []string{srcEntry.FileID}, dstParentID); err != nil {
			restoreBackup()
			return mapError(err)
		}
		if err := c.renameFileByID(ctx, srcEntry.FileID, dstName); err != nil {
			// Best-effort rollback back to source parent and restore destination backup.
			_ = c.moveFilesByID(context.WithoutCancel(ctx), []string{srcEntry.FileID}, srcEntry.ParentFileID)
			restoreBackup()
			return mapError(err)
		}
		if existingDst != nil {
			_ = c.deleteFilesByID(context.WithoutCancel(ctx), []string{existingDst.FileID})
		}
		return nil
	}

	// Avoid colliding with an unrelated dstParent/srcEntry.Name by renaming before moving.
	tempName := dstName
	if _, srcCollErr := c.statChildFresh(ctx, srcEntry.ParentFileID, dstName); srcCollErr == nil {
		tempName = ".opensync.tmp." + randomHex(6) + "." + dstName
	}
	if err := c.renameFileByID(ctx, srcEntry.FileID, tempName); err != nil {
		restoreBackup()
		return mapError(err)
	}
	if err := c.moveFilesByID(ctx, []string{srcEntry.FileID}, dstParentID); err != nil {
		_ = c.renameFileByID(context.WithoutCancel(ctx), srcEntry.FileID, srcEntry.Name)
		restoreBackup()
		return mapError(err)
	}
	if tempName != dstName {
		if err := c.renameFileByID(ctx, srcEntry.FileID, dstName); err != nil {
			_ = c.moveFilesByID(context.WithoutCancel(ctx), []string{srcEntry.FileID}, srcEntry.ParentFileID)
			_ = c.renameFileByID(context.WithoutCancel(ctx), srcEntry.FileID, srcEntry.Name)
			restoreBackup()
			return mapError(err)
		}
	}
	if existingDst != nil {
		_ = c.deleteFilesByID(context.WithoutCancel(ctx), []string{existingDst.FileID})
	}
	return nil
}

// --- Low-level 139 Cloud directory & file operations ---

func (c *Client) listDirPage(ctx context.Context, parentID, cursor string, pageSize int) (listData, error) {
	payload := map[string]any{
		"imageThumbnailStyleList": []string{"Small", "Large"},
		"orderBy":                 "updated_at",
		"orderDirection":          "DESC",
		"pageInfo": map[string]any{
			"pageCursor": cursor,
			"pageSize":   pageSize,
		},
		"parentFileId": parentID,
	}
	var data listData
	err := c.personalPost(ctx, pathFileList, payload, &data)
	return data, err
}

func (c *Client) listDirByIDRaw(ctx context.Context, parentID string) ([]fileEntry, error) {
	if strings.TrimSpace(parentID) == "" {
		parentID = c.rootFolderID
	}

	var (
		all         []fileEntry
		cursor      string
		seenCursors = make(map[string]struct{})
		seenIDs     = make(map[string]struct{})
	)

	for page := 0; page < 20000; page++ {
		data, err := c.listDirPage(ctx, parentID, cursor, DefaultListPageSize)
		if err != nil {
			return nil, err
		}

		for _, raw := range data.Items {
			entry := raw.toEntry(parentID)
			if entry.FileID == "" || entry.Name == "" {
				continue
			}
			if _, dup := seenIDs[entry.FileID]; dup {
				continue
			}
			seenIDs[entry.FileID] = struct{}{}
			all = append(all, entry)
		}

		next := strings.TrimSpace(data.NextPageCursor)
		if next == "" {
			return all, nil
		}
		if _, seen := seenCursors[next]; seen {
			return nil, fmt.Errorf("cloud139: list pagination loop detected at cursor %q", next)
		}
		seenCursors[next] = struct{}{}
		cursor = next
	}
	return nil, errors.New("cloud139: directory listing exceeded maximum page count")
}

func (c *Client) listDirByIDWithPath(ctx context.Context, parentID, dirRel string) ([]fileEntry, error) {
	fresh := provider.FreshMetadataRequired(ctx)
	snapshot := provider.DirectorySnapshotEnabled(ctx)
	if fresh && !snapshot {
		return c.listDirByIDRaw(ctx, parentID)
	}
	if cached, ok := c.cache.getDir(parentID, snapshot); ok {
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

// lookupChildForUpload resolves a direct child by name. Inside a sync run
// (DirectorySnapshotEnabled), it reuses the run-scoped directory snapshot that
// is kept up to date by this client's mutations; otherwise it forces a fresh
// listing. This avoids re-enumerating large photo directories for every file.
func (c *Client) lookupChildForUpload(ctx context.Context, parentID, name string) (fileEntry, error) {
	if !provider.DirectorySnapshotEnabled(ctx) {
		return c.statChildFresh(ctx, parentID, name)
	}
	entries, err := c.listDirByIDWithPath(ctx, parentID, "\x00")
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
	clean := cleanRelPath(relPath)
	if clean == "" {
		return fileEntry{
			FileID: c.rootFolderID,
			Name:   "",
			IsDir:  true,
		}, nil
	}

	fresh := provider.FreshMetadataRequired(ctx)
	snapshot := provider.DirectorySnapshotEnabled(ctx)
	parts := strings.Split(clean, "/")
	curID, curRel := c.rootFolderID, ""
	for i, seg := range parts {
		var child fileEntry
		var found, cached bool
		if !fresh || snapshot {
			child, found, cached = c.cache.getChild(curID, seg, snapshot)
		}
		if !cached {
			entries, err := c.listDirByIDWithPath(ctx, curID, curRel)
			if err != nil {
				return fileEntry{}, err
			}
			for _, entry := range entries {
				if entry.Name == seg {
					child, found = entry, true
					break
				}
			}
		}
		if !found {
			return fileEntry{}, provider.ErrNotFound
		}
		if i == len(parts)-1 {
			return child, nil
		}
		if !child.IsDir {
			return fileEntry{}, provider.ErrNotFound
		}
		curID, curRel = child.FileID, path.Join(curRel, seg)
	}
	return fileEntry{}, provider.ErrNotFound
}

func (c *Client) listDir(ctx context.Context, relPath string) ([]fileEntry, error) {
	clean := cleanRelPath(relPath)
	if clean == "" {
		return c.listDirByIDWithPath(ctx, c.rootFolderID, "")
	}
	snapshot := provider.DirectorySnapshotEnabled(ctx)
	if !provider.FreshMetadataRequired(ctx) || snapshot {
		if id, ok := c.cache.getPathID(clean, snapshot); ok {
			if entries, hit := c.cache.getDir(id, snapshot); hit {
				return entries, nil
			}
		}
	}
	st, err := c.statEntry(ctx, clean)
	if err != nil {
		return nil, err
	}
	if !st.IsDir {
		return nil, fmt.Errorf("cloud139: path %q is not a directory", clean)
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
			return fileEntry{}, fmt.Errorf("cloud139: path %q already exists as a file", clean)
		}
		return st, nil
	} else if !errors.Is(err, provider.ErrNotFound) {
		return fileEntry{}, err
	}

	c.mkdirMu.Lock()
	defer c.mkdirMu.Unlock()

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

		// Always check a fresh listing when creating directories to avoid
		// 139's force_rename creating duplicate folders like "dir (1)".
		// Inside a sync run, a fresh request resolves through the run-scoped
		// snapshot cache so repeated creates reuse one directory listing.
		entries, err := c.listDirByIDWithPath(provider.WithFreshMetadata(ctx), curID, curRel)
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
				return fileEntry{}, fmt.Errorf("cloud139: path %q already exists as a file", nextRel)
			}
			curID = existing.FileID
			curRel = nextRel
			lastEntry = *existing
			c.cache.setPathID(nextRel, existing.FileID)
			continue
		}

		var created createFolderData
		err = c.personalPost(ctx, pathCreate, map[string]any{
			"parentFileId":   curID,
			"name":           seg,
			"description":    "",
			"type":           "folder",
			"fileRenameMode": "force_rename",
		}, &created)
		if err != nil {
			// Check if another client created the same directory concurrently.
			if refreshed, rErr := c.statChildFresh(ctx, curID, seg); rErr == nil && refreshed.IsDir {
				curID = refreshed.FileID
				curRel = nextRel
				lastEntry = refreshed
				c.cache.setPathID(nextRel, refreshed.FileID)
				continue
			}
			return fileEntry{}, err
		}

		createdID := created.FileID.String()
		createdName := firstNonEmpty(created.FileName, created.Name, seg)

		// If the server auto-renamed due to a concurrent creation, prefer the real seg folder
		// and clean up the duplicate renamed folder.
		if createdName != seg {
			if realDir, rErr := c.statChildFresh(ctx, curID, seg); rErr == nil && realDir.IsDir {
				if createdID != "" && createdID != realDir.FileID {
					_ = c.deleteFilesByID(context.WithoutCancel(ctx), []string{createdID})
				}
				c.cache.invalidateDir(curID, curRel)
				curID = realDir.FileID
				curRel = nextRel
				lastEntry = realDir
				c.cache.setPathID(nextRel, realDir.FileID)
				continue
			}
		}

		if createdID == "" {
			if refreshed, rErr := c.statChildFresh(ctx, curID, seg); rErr == nil && refreshed.IsDir {
				createdID = refreshed.FileID
			} else {
				return fileEntry{}, fmt.Errorf("cloud139: mkdir %q did not return fileId", nextRel)
			}
		}

		lastEntry = fileEntry{
			FileID:       createdID,
			ParentFileID: curID,
			Name:         seg,
			IsDir:        true,
		}
		if provider.DirectorySnapshotEnabled(ctx) {
			c.cache.upsertChild(curID, curRel, lastEntry)
		} else {
			c.cache.invalidateDir(curID, curRel)
		}
		curID = createdID
		curRel = nextRel
		c.cache.setPathID(nextRel, createdID)
	}
	return lastEntry, nil
}

func (c *Client) getDownloadURL(ctx context.Context, fileID string) (string, error) {
	var data downloadData
	if err := c.personalPost(ctx, pathDownload, map[string]any{
		"fileId": fileID,
	}, &data); err != nil {
		return "", err
	}
	dlURL := firstNonEmpty(data.CDNURL, data.URL)
	if dlURL == "" {
		return "", errors.New("cloud139: 接口未返回下载链接")
	}
	return dlURL, nil
}

func (c *Client) renameFileByID(ctx context.Context, fileID, newName string) error {
	return c.personalPost(ctx, pathRename, map[string]any{
		"fileId":      fileID,
		"name":        newName,
		"description": "",
	}, nil)
}

func (c *Client) moveFilesByID(ctx context.Context, fileIDs []string, targetParentID string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	return c.personalPost(ctx, pathMove, map[string]any{
		"fileIds":        fileIDs,
		"toParentFileId": targetParentID,
	}, nil)
}

func (c *Client) deleteFilesByID(ctx context.Context, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	endpoint := pathTrash
	if c.removeWay == RemoveWayDelete {
		endpoint = pathPermanentDelete
	}
	return c.personalPost(ctx, endpoint, map[string]any{
		"fileIds": fileIDs,
	}, nil)
}
