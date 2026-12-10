package cloud189

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Capabilities implements provider.Backend.
func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverCloud189)
	if c.rateLimitQPS > 0 {
		caps.DefaultQPS = c.rateLimitQPS
	}
	return caps
}

// List implements provider.Backend by enumerating all direct children under remotePath.
func (c *Client) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	if err := c.ensureReady(ctx); err != nil {
		return nil, mapError(err)
	}

	clean := cleanRelPath(remotePath)
	folderID := c.rootFolderID
	if clean != "" {
		entry, err := c.statPath(ctx, clean, provider.FreshMetadataRequired(ctx))
		if err != nil {
			return nil, mapError(err)
		}
		if !entry.IsDir {
			return nil, fmt.Errorf("cloud189: %q is not a directory", clean)
		}
		folderID = entry.RemoteID
	}

	entries, err := c.listFolder(ctx, folderID, clean, provider.FreshMetadataRequired(ctx))
	if err != nil {
		return nil, mapError(err)
	}
	return entries, nil
}

// Stat implements provider.Backend by resolving metadata for remotePath using the directory cache.
func (c *Client) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	if err := c.ensureReady(ctx); err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}

	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{
			RemoteID: c.rootFolderID,
			Name:     "",
			RelPath:  "",
			IsDir:    true,
		}, nil
	}

	entry, err := c.statPath(ctx, clean, provider.FreshMetadataRequired(ctx))
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	return entry, nil
}

// Mkdir implements provider.Backend by recursively creating remotePath and returning the leaf folder.
func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	if err := c.ensureReady(ctx); err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}

	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{
			RemoteID: c.rootFolderID,
			Name:     "",
			RelPath:  "",
			IsDir:    true,
		}, nil
	}

	c.mkdirMu.Lock()
	defer c.mkdirMu.Unlock()

	segments := strings.Split(clean, "/")
	curID := c.rootFolderID
	curRel := ""
	var leafEntry provider.RemoteEntry

	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return provider.RemoteEntry{}, fmt.Errorf("cloud189: invalid directory segment %q in path %q", seg, remotePath)
		}
		nextRel := joinRelPath(curRel, seg)

		existing, err := c.findChild(ctx, curID, curRel, seg, false)
		if err == nil {
			if !existing.IsDir {
				return provider.RemoteEntry{}, fmt.Errorf("cloud189: cannot mkdir %q: %q is an existing file", clean, nextRel)
			}
			curID = existing.RemoteID
			curRel = nextRel
			leafEntry = existing
			continue
		}
		if !errors.Is(err, provider.ErrNotFound) {
			return provider.RemoteEntry{}, mapError(err)
		}

		created, err := c.createFolderAPI(ctx, curID, seg, nextRel)
		if err != nil {
			if isAlreadyExistsError(err) {
				// Concurrent creation: refresh parent listing and re-check.
				c.cache.invalidateSubtree(curID, nextRel)
				existing, findErr := c.findChild(ctx, curID, curRel, seg, true)
				if findErr == nil && existing.IsDir {
					curID = existing.RemoteID
					curRel = nextRel
					leafEntry = existing
					continue
				}
			}
			return provider.RemoteEntry{}, mapError(err)
		}

		c.cache.invalidateSubtree(curID, nextRel)
		c.cache.setPathID(nextRel, created.RemoteID)
		curID = created.RemoteID
		curRel = nextRel
		leafEntry = created
	}

	return leafEntry, nil
}

// Open implements provider.Backend by opening a streaming download for remotePath starting at offset.
func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	if offset < 0 {
		return nil, fmt.Errorf("cloud189: invalid open offset %d", offset)
	}
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return nil, errors.New("cloud189: open requires a non-empty file path")
	}
	if err := c.ensureReady(ctx); err != nil {
		return nil, mapError(err)
	}

	entry, err := c.statPath(ctx, clean, false)
	if err != nil {
		return nil, mapError(err)
	}
	if entry.IsDir {
		return nil, fmt.Errorf("cloud189: cannot open directory %q", clean)
	}

	dlURL, err := c.getDownloadURL(ctx, entry.RemoteID)
	if err != nil {
		return nil, mapError(err)
	}

	if err := c.pacer.Wait(ctx); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.userAgent)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}

	resp, err := c.streamClient.Do(req)
	if err != nil {
		return nil, err
	}

	switch resp.StatusCode {
	case http.StatusPartialContent:
		c.pacer.OnSuccess()
		return resp.Body, nil
	case http.StatusOK:
		c.pacer.OnSuccess()
		if offset > 0 {
			if _, skipErr := io.CopyN(io.Discard, resp.Body, offset); skipErr != nil {
				_ = resp.Body.Close()
				if errors.Is(skipErr, io.EOF) {
					return io.NopCloser(bytes.NewReader(nil)), nil
				}
				return nil, fmt.Errorf("cloud189: skip %d bytes on 200 OK download: %w", offset, skipErr)
			}
		}
		return resp.Body, nil
	case http.StatusRequestedRangeNotSatisfiable:
		_ = resp.Body.Close()
		if offset >= entry.Size {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		return nil, fmt.Errorf("cloud189: range not satisfiable for %q at offset %d", clean, offset)
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		apiErr := parseAPIError(resp.StatusCode, resp.Header, body)
		if apiErr == nil {
			return nil, fmt.Errorf("cloud189: download of %q failed with HTTP %d", clean, resp.StatusCode)
		}
		if isRateLimitError(apiErr) {
			c.pacer.OnRateLimit(apiErr.RetryAfter)
			return nil, &provider.RateLimitError{
				RetryAfter: apiErr.RetryAfter,
				Message:    apiErr.Error(),
			}
		}
		return nil, mapError(apiErr)
	}
}

// Delete implements provider.Backend by deleting remotePath via createBatchTask(DELETE).
func (c *Client) Delete(ctx context.Context, remotePath string) error {
	return c.deletePath(ctx, remotePath, nil)
}

// DeleteIfUnchanged deletes remotePath only if its current remote metadata matches expected.
func (c *Client) DeleteIfUnchanged(ctx context.Context, remotePath string, expected provider.RemoteEntry) error {
	return c.deletePath(ctx, remotePath, &expected)
}

func (c *Client) deletePath(ctx context.Context, remotePath string, expected *provider.RemoteEntry) error {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return errors.New("cloud189: cannot delete remote root directory")
	}
	if err := c.ensureReady(ctx); err != nil {
		return mapError(err)
	}

	entry, err := c.statPath(ctx, clean, true)
	if err != nil {
		return mapError(err)
	}
	if expected != nil {
		if !provider.MatchesRemoteVersion(*expected, entry) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, clean)
		}
		if entry.IsDir {
			children, err := c.listFolder(ctx, entry.RemoteID, clean, true)
			if err != nil {
				return mapError(err)
			}
			if len(children) != 0 {
				return fmt.Errorf("%w: directory %q is no longer empty", provider.ErrRemoteChanged, clean)
			}
		}
	}

	task := batchTaskInfo{
		FileID:   entry.RemoteID,
		FileName: entry.Name,
		IsFolder: boolToInt(entry.IsDir),
	}
	familyID := ""
	if c.isFamily() {
		familyID = c.getFamilyIDValue()
	}

	resp, err := c.createBatchTask(ctx, "DELETE", familyID, "", nil, task)
	if err != nil {
		return mapError(err)
	}
	if resp.TaskID != "" {
		if err := c.waitBatchTask(ctx, "DELETE", resp.TaskID, "", task, false); err != nil {
			return mapError(err)
		}
	}

	c.cache.invalidateSubtree(entry.ParentID, clean)
	return nil
}

// Move implements provider.Backend by renaming in-place, moving across directories,
// or moving and renaming when both parent directory and filename change.
func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	srcClean := cleanRelPath(srcPath)
	dstClean := cleanRelPath(dstPath)
	if srcClean == "" || dstClean == "" {
		return errors.New("cloud189: move requires non-empty source and destination paths")
	}
	if srcClean == dstClean {
		return nil
	}
	if err := c.ensureReady(ctx); err != nil {
		return mapError(err)
	}

	srcEntry, err := c.statPath(ctx, srcClean, true)
	if err != nil {
		return mapError(err)
	}

	srcParentRel, srcName := splitParentBase(srcClean)
	dstParentRel, dstName := splitParentBase(dstClean)
	if existing, statErr := c.statPath(ctx, dstClean, true); statErr == nil {
		if existing.RemoteID == srcEntry.RemoteID {
			return nil
		}
		if existing.IsDir {
			return fmt.Errorf("cloud189: cannot overwrite directory %q with %q", dstClean, srcClean)
		}
	} else if !errors.Is(statErr, provider.ErrNotFound) {
		return mapError(statErr)
	}

	// Same directory: rename in-place.
	if srcParentRel == dstParentRel {
		if err := c.renameEntry(ctx, srcEntry, dstName); err != nil {
			if isAlreadyExistsError(err) && !srcEntry.IsDir {
				if existing, statErr := c.statPath(ctx, dstClean, true); statErr == nil && !existing.IsDir {
					if delErr := c.Delete(ctx, dstClean); delErr == nil {
						err = c.renameEntry(ctx, srcEntry, dstName)
					}
				}
			}
			if err != nil {
				return mapError(err)
			}
		}
		c.cache.invalidateSubtree(srcEntry.ParentID, srcClean)
		c.cache.invalidateSubtree(srcEntry.ParentID, dstClean)
		return nil
	}

	// Ensure destination parent directory exists.
	dstParentID := c.rootFolderID
	dstParentName := ""
	if dstParentRel != "" {
		dstParentEntry, err := c.Mkdir(ctx, dstParentRel)
		if err != nil {
			return mapError(err)
		}
		dstParentID = dstParentEntry.RemoteID
		dstParentName = dstParentEntry.Name
	}

	// Move to destination parent directory via batch MOVE task.
	task := batchTaskInfo{
		FileID:   srcEntry.RemoteID,
		FileName: srcEntry.Name,
		IsFolder: boolToInt(srcEntry.IsDir),
	}
	familyID := ""
	if c.isFamily() {
		familyID = c.getFamilyIDValue()
	}
	other := map[string]string{}
	if dstParentName != "" {
		other["targetFileName"] = dstParentName
	}

	moveResp, err := c.createBatchTask(ctx, "MOVE", familyID, dstParentID, other, task)
	if err != nil {
		return mapError(err)
	}
	if moveResp.TaskID != "" {
		if err := c.waitBatchTask(ctx, "MOVE", moveResp.TaskID, dstParentID, task, true); err != nil {
			return mapError(err)
		}
	}

	// If name also changed, rename after moving to the destination directory.
	if srcName != dstName {
		movedEntry := srcEntry
		movedEntry.ParentID = dstParentID
		if err := c.renameEntry(ctx, movedEntry, dstName); err != nil {
			c.cache.invalidateSubtree(srcEntry.ParentID, srcClean)
			c.cache.invalidateSubtree(dstParentID, dstParentRel)
			return mapError(err)
		}
	}

	c.cache.invalidateSubtree(srcEntry.ParentID, srcClean)
	c.cache.invalidateSubtree(dstParentID, dstClean)
	return nil
}

// DeltaList implements provider.Backend. 189PC does not support incremental delta cursors.
func (c *Client) DeltaList(ctx context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

// --- Internal directory listing & path resolution helpers ---

func (c *Client) statPath(ctx context.Context, clean string, freshLeaf bool) (provider.RemoteEntry, error) {
	if clean == "" {
		return provider.RemoteEntry{
			RemoteID: c.rootFolderID,
			IsDir:    true,
		}, nil
	}

	segments := strings.Split(clean, "/")
	curID := c.rootFolderID
	curRel := ""

	// Walk intermediate directories. Fresh metadata must resolve every ancestor
	// from the server: a cached parent ID can point at a directory that was
	// renamed or replaced, making conditional operations target the old object.
	for i := 0; i < len(segments)-1; i++ {
		seg := segments[i]
		nextRel := joinRelPath(curRel, seg)
		if !freshLeaf {
			if cachedID, ok := c.cache.getPathID(nextRel); ok && cachedID != "" {
				curID = cachedID
				curRel = nextRel
				continue
			}
		}
		child, err := c.findChild(ctx, curID, curRel, seg, freshLeaf)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		if !child.IsDir {
			return provider.RemoteEntry{}, provider.ErrNotFound
		}
		curID = child.RemoteID
		curRel = nextRel
	}

	leafName := segments[len(segments)-1]
	entry, err := c.findChild(ctx, curID, curRel, leafName, freshLeaf)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	entry.RelPath = clean
	return entry, nil
}

func (c *Client) findChild(ctx context.Context, parentID, parentRel, name string, fresh bool) (provider.RemoteEntry, error) {
	if !fresh {
		if entry, found, cached := c.cache.getChild(parentID, name); cached {
			if found {
				return entry, nil
			}
			return provider.RemoteEntry{}, provider.ErrNotFound
		}
	}

	entries, err := c.listFolder(ctx, parentID, parentRel, fresh)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	for _, e := range entries {
		if e.Name == name {
			return e, nil
		}
	}
	return provider.RemoteEntry{}, provider.ErrNotFound
}

func (c *Client) listFolder(ctx context.Context, folderID, dirRel string, fresh bool) ([]provider.RemoteEntry, error) {
	if !fresh {
		if entries, ok := c.cache.getDir(folderID); ok {
			return entries, nil
		}
	}

	// Single-flight deduplication per folderID (bypassed when fresh metadata is explicitly requested).
	if !fresh {
		c.cache.mu.Lock()
		if listing, ok := c.cache.dirs[folderID]; ok && !time.Now().After(listing.expireAt) {
			out := make([]provider.RemoteEntry, len(listing.entries))
			copy(out, listing.entries)
			c.cache.mu.Unlock()
			return out, nil
		}
		if flight, ok := c.cache.inFlight[folderID]; ok {
			c.cache.mu.Unlock()
			select {
			case <-flight.done:
				if flight.err != nil {
					return nil, flight.err
				}
				out := make([]provider.RemoteEntry, len(flight.entries))
				copy(out, flight.entries)
				return out, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		flight := &dirFlight{done: make(chan struct{})}
		c.cache.inFlight[folderID] = flight
		c.cache.mu.Unlock()

		entries, err := c.fetchAllFolderEntries(ctx, folderID, dirRel)
		flight.entries = entries
		flight.err = err
		close(flight.done)

		c.cache.mu.Lock()
		current := c.cache.inFlight[folderID] == flight
		if current {
			delete(c.cache.inFlight, folderID)
		}
		if err == nil && current {
			c.cache.setDirLocked(folderID, dirRel, entries)
		}
		c.cache.mu.Unlock()
		return entries, err
	}

	entries, err := c.fetchAllFolderEntries(ctx, folderID, dirRel)
	if err != nil {
		return nil, err
	}
	c.cache.mu.Lock()
	c.cache.setDirLocked(folderID, dirRel, entries)
	c.cache.mu.Unlock()
	return entries, nil
}

func (c *Client) fetchAllFolderEntries(ctx context.Context, folderID, dirRel string) ([]provider.RemoteEntry, error) {
	isFamily := c.isFamily()
	pageSize := c.pageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}

	entries := make([]provider.RemoteEntry, 0, 64)
	for pageNum := 1; ; pageNum++ {
		resp, err := c.getFilesWithPage(ctx, folderID, isFamily, pageNum, pageSize)
		if err != nil {
			return nil, err
		}
		if resp.FileListAO.Count == 0 {
			break
		}

		folders := resp.FileListAO.FolderList
		files := resp.FileListAO.FileList
		pageCount := len(folders) + len(files)
		if pageCount == 0 {
			break
		}

		for _, f := range folders {
			mod := f.LastOpTime.Time()
			if mod.IsZero() {
				mod = f.CreateDate.Time()
			}
			pid := string(f.ParentID)
			if pid == "" {
				pid = folderID
			}
			entries = append(entries, provider.RemoteEntry{
				RemoteID: string(f.ID),
				ParentID: pid,
				Name:     f.Name,
				RelPath:  joinRelPath(dirRel, f.Name),
				IsDir:    true,
				Size:     0,
				ModTime:  mod,
			})
		}

		for _, f := range files {
			mod := f.LastOpTime.Time()
			if mod.IsZero() {
				mod = f.CreateDate.Time()
			}
			pid := string(f.ParentID)
			if pid == "" {
				pid = folderID
			}
			entries = append(entries, provider.RemoteEntry{
				RemoteID: string(f.ID),
				ParentID: pid,
				Name:     f.Name,
				RelPath:  joinRelPath(dirRel, f.Name),
				IsDir:    false,
				Size:     f.Size,
				ModTime:  mod,
				HashAlgo: provider.HashMD5,
				Hash:     strings.ToLower(strings.TrimSpace(f.Md5)),
			})
		}

		if pageCount < pageSize {
			break
		}
	}
	return entries, nil
}

func (c *Client) getFilesWithPage(ctx context.Context, folderID string, isFamily bool, pageNum, pageSize int) (*listFilesResp, error) {
	endpoint := c.apiBaseURL
	if isFamily {
		endpoint += "/family/file"
	}
	endpoint += "/listFiles.action"

	q := map[string]string{
		"folderId":   folderID,
		"fileType":   "0",
		"mediaAttr":  "0",
		"iconOption": "5",
		"pageNum":    strconv.Itoa(pageNum),
		"pageSize":   strconv.Itoa(pageSize),
		"descending": "false",
	}
	if isFamily {
		q["familyId"] = c.getFamilyIDValue()
		q["orderBy"] = "1"
	} else {
		q["recursive"] = "0"
		q["orderBy"] = "filename"
	}

	var resp listFilesResp
	if err := c.doSignedRequest(ctx, http.MethodGet, endpoint, q, nil, nil, &resp, isFamily); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) createFolderAPI(ctx context.Context, parentID, folderName, relPath string) (provider.RemoteEntry, error) {
	isFamily := c.isFamily()
	endpoint := c.apiBaseURL
	if isFamily {
		endpoint += "/family/file"
	}
	endpoint += "/createFolder.action"

	q := map[string]string{
		"folderName":   folderName,
		"relativePath": "",
	}
	if isFamily {
		q["familyId"] = c.getFamilyIDValue()
		q["parentId"] = parentID
	} else {
		q["parentFolderId"] = parentID
	}

	var folder cloud189Folder
	if err := c.doSignedRequest(ctx, http.MethodPost, endpoint, q, nil, nil, &folder, isFamily); err != nil {
		return provider.RemoteEntry{}, err
	}

	mod := folder.LastOpTime.Time()
	if mod.IsZero() {
		mod = folder.CreateDate.Time()
	}
	if mod.IsZero() {
		mod = time.Now().UTC()
	}
	name := folder.Name
	if name == "" {
		name = folderName
	}
	return provider.RemoteEntry{
		RemoteID: string(folder.ID),
		ParentID: parentID,
		Name:     name,
		RelPath:  relPath,
		IsDir:    true,
		ModTime:  mod,
	}, nil
}

func (c *Client) getDownloadURL(ctx context.Context, fileID string) (string, error) {
	isFamily := c.isFamily()
	endpoint := c.apiBaseURL
	if isFamily {
		endpoint += "/family/file"
	}
	endpoint += "/getFileDownloadUrl.action"

	q := map[string]string{
		"fileId": fileID,
	}
	if isFamily {
		q["familyId"] = c.getFamilyIDValue()
	} else {
		q["dt"] = "3"
		q["flag"] = "1"
	}

	var dl downloadURLResp
	if err := c.doSignedRequest(ctx, http.MethodGet, endpoint, q, nil, nil, &dl, isFamily); err != nil {
		return "", err
	}
	if strings.TrimSpace(dl.URL) == "" {
		return "", fmt.Errorf("cloud189: empty fileDownloadUrl for fileId=%s", fileID)
	}

	rawURL := strings.ReplaceAll(strings.TrimSpace(dl.URL), "&amp;", "&")
	// Upgrade http -> https for real Tianyi Cloud CDN links while preserving http:// for local test servers.
	if strings.HasPrefix(rawURL, "http://") {
		if u, err := url.Parse(rawURL); err == nil {
			host := strings.ToLower(u.Hostname())
			if host != "127.0.0.1" && host != "localhost" && host != "::1" {
				rawURL = "https://" + strings.TrimPrefix(rawURL, "http://")
			}
		}
	}
	return rawURL, nil
}

func (c *Client) renameEntry(ctx context.Context, entry provider.RemoteEntry, newName string) error {
	isFamily := c.isFamily()
	endpoint := c.apiBaseURL
	method := http.MethodPost
	q := make(map[string]string, 4)

	if isFamily {
		endpoint += "/family/file"
		method = http.MethodGet
		q["familyId"] = c.getFamilyIDValue()
	}

	if entry.IsDir {
		endpoint += "/renameFolder.action"
		q["folderId"] = entry.RemoteID
		q["destFolderName"] = newName
	} else {
		endpoint += "/renameFile.action"
		q["fileId"] = entry.RemoteID
		q["destFileName"] = newName
	}

	var resp renameResp
	return c.doSignedRequest(ctx, method, endpoint, q, nil, nil, &resp, isFamily)
}

func (c *Client) createBatchTask(
	ctx context.Context,
	taskType string,
	familyID string,
	targetFolderID string,
	other map[string]string,
	tasks ...batchTaskInfo,
) (*createBatchTaskResp, error) {
	taskInfosJSON, err := json.Marshal(tasks)
	if err != nil {
		return nil, err
	}

	form := map[string]string{
		"type":      taskType,
		"taskInfos": string(taskInfosJSON),
	}
	if targetFolderID != "" {
		form["targetFolderId"] = targetFolderID
	}
	if familyID != "" {
		form["familyId"] = familyID
	}
	for k, v := range other {
		form[k] = v
	}

	var resp createBatchTaskResp
	if err := c.doSignedRequest(ctx, http.MethodPost, c.apiBaseURL+"/batch/createBatchTask.action", nil, form, nil, &resp, familyID != ""); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) checkBatchTask(ctx context.Context, taskType, taskID string) (*batchTaskStateResp, error) {
	form := map[string]string{
		"type":   taskType,
		"taskId": taskID,
	}
	var resp batchTaskStateResp
	if err := c.doSignedRequest(ctx, http.MethodPost, c.apiBaseURL+"/batch/checkBatchTask.action", nil, form, nil, &resp, false); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) manageBatchTask(ctx context.Context, taskType, taskID, targetFolderID string, tasks ...batchTaskInfo) error {
	taskInfosJSON, err := json.Marshal(tasks)
	if err != nil {
		return err
	}
	form := map[string]string{
		"type":           taskType,
		"taskId":         taskID,
		"targetFolderId": targetFolderID,
		"taskInfos":      string(taskInfosJSON),
	}
	return c.doSignedRequest(ctx, http.MethodPost, c.apiBaseURL+"/batch/manageBatchTask.action", nil, form, nil, nil, false)
}

func (c *Client) waitBatchTask(ctx context.Context, taskType, taskID, targetFolderID string, task batchTaskInfo, overwriteConflict bool) error {
	pollInterval := c.batchPollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultBatchPollInterval
	}

	const maxPolls = 300
	for i := 0; i < maxPolls; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		state, err := c.checkBatchTask(ctx, taskType, taskID)
		if err != nil {
			return err
		}
		switch state.TaskStatus {
		case 4:
			if state.FailedCount > 0 {
				return fmt.Errorf("cloud189: batch %s task %s partially failed (succeeded=%d failed=%d)", taskType, taskID, state.SuccessedCount, state.FailedCount)
			}
			return nil
		case 2:
			if overwriteConflict && targetFolderID != "" {
				resolved := task
				resolved.DealWay = 3 // overwrite conflicting target
				if err := c.manageBatchTask(ctx, taskType, taskID, targetFolderID, resolved); err != nil {
					return err
				}
			} else {
				return fmt.Errorf("%w: task=%s type=%s", ErrBatchConflict, taskID, taskType)
			}
		}

		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Errorf("cloud189: batch %s task %s timed out", taskType, taskID)
}
