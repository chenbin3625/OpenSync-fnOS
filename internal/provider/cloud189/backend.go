package cloud189

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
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

const (
	swapBackupPrefix    = ".opensync.tmp.swap.cloud189."
	moveStagingPrefix   = ".opensync.tmp."
	moveRollbackTimeout = 90 * time.Second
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

		existing, err := c.findChild(ctx, curID, curRel, seg, provider.FreshMetadataRequired(ctx))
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

	for attempt := 0; attempt < 2; attempt++ {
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
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			if offset >= entry.Size {
				return io.NopCloser(bytes.NewReader(nil)), nil
			}
			return nil, fmt.Errorf("cloud189: range not satisfiable for %q at offset %d", clean, offset)
		default:
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			apiErr := parseAPIError(resp.StatusCode, resp.Header, body)
			if apiErr == nil {
				return nil, fmt.Errorf("cloud189: download of %q failed with HTTP %d", clean, resp.StatusCode)
			}
			if isRateLimitError(apiErr) {
				return nil, c.pacer.RecordRateLimit(&provider.RateLimitError{
					RetryAfter: apiErr.RetryAfter,
					Message:    apiErr.Error(),
				})
			}
			if attempt == 0 && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusGone) {
				continue
			}
			return nil, mapError(apiErr)
		}
	}
	return nil, fmt.Errorf("cloud189: download of %q failed after retry", clean)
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

	if err := c.deleteEntry(ctx, entry); err != nil {
		return mapError(err)
	}

	c.cache.invalidateSubtree(entry.ParentID, clean)
	return nil
}

// Move implements provider.Backend by renaming in-place, moving across directories,
// or moving and renaming when both parent directory and filename change.
//
// An existing destination file is never deleted before the replacement is in
// place: it is renamed to a unique backup, restored if a later step fails, and
// removed only after the source holds the destination name. Batch MOVE tasks
// never resolve conflicts by overwriting (DealWay=3), so an unrelated
// dstParent/srcName entry cannot be destroyed.
func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	return c.movePath(ctx, srcPath, dstPath, true, nil)
}

// MoveIfUnchanged implements provider.VersionedMover by verifying the source
// version and destination absence with fresh metadata and refusing to
// overwrite any existing destination.
func (c *Client) MoveIfUnchanged(ctx context.Context, srcPath, dstPath string, expected provider.RemoteEntry) error {
	return c.movePath(ctx, srcPath, dstPath, false, &expected)
}

func hasVersionExpectation(expected provider.RemoteEntry) bool {
	return expected.IsDir ||
		expected.ETag != "" ||
		expected.Size != 0 ||
		expected.RemoteID != "" ||
		expected.ParentID != "" ||
		expected.Hash != "" ||
		!expected.ModTime.IsZero()
}

func (c *Client) movePath(ctx context.Context, srcPath, dstPath string, overwrite bool, expected *provider.RemoteEntry) error {
	srcClean := cleanRelPath(srcPath)
	dstClean := cleanRelPath(dstPath)
	if srcClean == "" || dstClean == "" {
		return errors.New("cloud189: move requires non-empty source and destination paths")
	}
	if srcClean == dstClean && expected == nil {
		return nil
	}
	if strings.HasPrefix(dstClean, srcClean+"/") || strings.HasPrefix(srcClean, dstClean+"/") {
		return fmt.Errorf("cloud189: invalid move %q -> %q: source and destination overlap", srcClean, dstClean)
	}
	if err := c.ensureReady(ctx); err != nil {
		return mapError(err)
	}

	checkVersion := expected != nil && hasVersionExpectation(*expected)
	srcEntry, err := c.statPath(ctx, srcClean, true)
	if err != nil {
		err = mapError(err)
		if checkVersion && errors.Is(err, provider.ErrNotFound) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, srcClean)
		}
		return err
	}
	if checkVersion && !provider.MatchesRemoteVersion(*expected, srcEntry) {
		return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, srcClean)
	}
	if srcClean == dstClean {
		return nil
	}

	srcParentRel, srcName := splitParentBase(srcClean)
	dstParentRel, dstName := splitParentBase(dstClean)

	var existingDst *provider.RemoteEntry
	if existing, statErr := c.statPath(ctx, dstClean, true); statErr == nil {
		if existing.RemoteID == srcEntry.RemoteID {
			return nil
		}
		if !overwrite {
			return fmt.Errorf("%w: destination %q already exists", provider.ErrRemoteChanged, dstClean)
		}
		if existing.IsDir {
			return fmt.Errorf("cloud189: cannot overwrite directory %q with %q", dstClean, srcClean)
		}
		existingDst = &existing
	} else if statErr = mapError(statErr); !errors.Is(statErr, provider.ErrNotFound) {
		return statErr
	}

	srcParentID := srcEntry.ParentID
	dstParentID := srcParentID
	dstParentName := ""
	if srcParentRel != dstParentRel {
		dstParentID = c.rootFolderID
		if dstParentRel != "" {
			dstParentEntry, err := c.Mkdir(provider.WithFreshMetadata(ctx), dstParentRel)
			if err != nil {
				return mapError(err)
			}
			dstParentID = dstParentEntry.RemoteID
			dstParentName = dstParentEntry.Name
		}
	}

	// Any request from here on may mutate the remote tree. Invalidate even when
	// a batch task fails, times out or is only partially applied.
	defer func() {
		c.cache.invalidateSubtree(srcParentID, srcClean)
		c.cache.invalidateSubtree(dstParentID, dstClean)
	}()

	mapMoveErr := func(err error) error {
		if !overwrite && (isAlreadyExistsError(err) || errors.Is(err, ErrBatchConflict)) {
			return fmt.Errorf("%w: destination %q already exists", provider.ErrRemoteChanged, dstClean)
		}
		return mapError(err)
	}
	var undos []func(context.Context) error
	rollback := func(cause error) error {
		if len(undos) == 0 {
			return mapMoveErr(cause)
		}
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveRollbackTimeout)
		defer cancel()
		var rbErrs []error
		for i := len(undos) - 1; i >= 0; i-- {
			if rbErr := undos[i](rbCtx); rbErr != nil {
				rbErrs = append(rbErrs, rbErr)
			}
		}
		if len(rbErrs) > 0 {
			return fmt.Errorf("%w: cloud189 move %q -> %q rollback failed: %w",
				provider.ErrRecoveryRequired, srcClean, dstClean, errors.Join(append([]error{cause}, rbErrs...)...))
		}
		return mapMoveErr(cause)
	}
	renameWithUndo := func(entry provider.RemoteEntry, from, to string) error {
		if err := c.renameEntry(ctx, entry, to); err != nil {
			return err
		}
		undos = append(undos, func(rbCtx context.Context) error {
			return c.renameEntry(rbCtx, entry, from)
		})
		return nil
	}
	backupName := ""
	backupDestination := func() error {
		if existingDst == nil {
			return nil
		}
		backupName = swapBackupPrefix + randomHex(6) + "." + dstName
		return renameWithUndo(*existingDst, dstName, backupName)
	}
	// verifyPlaced confirms, from a fresh listing, that the destination name
	// now holds the source object. The backup is only deleted after this, so a
	// task the server reported as done but did not apply cannot lose the old file.
	verifyPlaced := func() error {
		if existingDst == nil || backupName == "" {
			return nil
		}
		entries, err := c.fetchAllFolderEntries(ctx, dstParentID, dstParentRel)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Name == dstName {
				if e.RemoteID == srcEntry.RemoteID {
					return nil
				}
				break
			}
		}
		return fmt.Errorf("cloud189: move %q -> %q reported success but %q does not hold the source %s",
			srcClean, dstClean, dstClean, srcEntry.RemoteID)
	}
	deleteBackup := func() {
		if existingDst == nil || backupName == "" {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveRollbackTimeout)
		defer cancel()
		backup := *existingDst
		backup.Name = backupName
		_ = c.deleteEntry(cleanupCtx, backup)
	}

	// Same directory: rename in-place.
	if srcParentRel == dstParentRel {
		if existingDst == nil {
			err := c.renameEntry(ctx, srcEntry, dstName)
			if err == nil {
				return nil
			}
			if !overwrite || !isAlreadyExistsError(err) {
				return mapMoveErr(err)
			}
			// The destination appeared after the fresh check; swap it out safely.
			existing, statErr := c.statPath(ctx, dstClean, true)
			if statErr != nil {
				return mapError(err)
			}
			if existing.IsDir {
				return fmt.Errorf("cloud189: cannot overwrite directory %q with %q", dstClean, srcClean)
			}
			existingDst = &existing
		}
		if err := backupDestination(); err != nil {
			return rollback(err)
		}
		if err := c.renameEntry(ctx, srcEntry, dstName); err != nil {
			return rollback(err)
		}
		if err := verifyPlaced(); err != nil {
			return rollback(err)
		}
		deleteBackup()
		return nil
	}

	// Cross directory. When the name also changes, travel under a unique
	// staging name so the MOVE never collides with dstParent/srcName.
	moveName := srcName
	if srcName != dstName {
		moveName = moveStagingPrefix + randomHex(8)
		if err := renameWithUndo(srcEntry, srcName, moveName); err != nil {
			return rollback(err)
		}
	} else if err := backupDestination(); err != nil {
		return rollback(err)
	}

	_, srcParentName := splitParentBase(srcParentRel)
	moveBack := func(rbCtx context.Context) error {
		// A task reported as done may not have been applied; only move the
		// source back when it actually sits in the destination parent.
		where, err := c.locateEntry(rbCtx, srcEntry.RemoteID, srcParentID, dstParentID)
		if err != nil {
			return err
		}
		switch where {
		case srcParentID:
			return nil
		case dstParentID:
			return c.moveEntry(rbCtx, srcEntry, moveName, srcParentID, srcParentName)
		default:
			return fmt.Errorf("cloud189: source %s not found in either parent during rollback", srcEntry.RemoteID)
		}
	}
	if err := c.moveEntry(ctx, srcEntry, moveName, dstParentID, dstParentName); err != nil {
		// The task may have been applied despite the error, so find the source
		// before deciding what to undo.
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveRollbackTimeout)
		where, probeErr := c.locateEntry(probeCtx, srcEntry.RemoteID, srcParentID, dstParentID)
		cancel()
		if probeErr != nil {
			return fmt.Errorf("%w: cloud189 move %q -> %q failed and the source location is unknown: %w",
				provider.ErrRecoveryRequired, srcClean, dstClean, errors.Join(err, probeErr))
		}
		switch where {
		case dstParentID:
			undos = append(undos, moveBack)
		case "":
			return fmt.Errorf("%w: cloud189 move %q -> %q failed and source %s was not found in either parent: %w",
				provider.ErrRecoveryRequired, srcClean, dstClean, srcEntry.RemoteID, err)
		}
		return rollback(err)
	}
	undos = append(undos, moveBack)

	if moveName != dstName {
		if err := backupDestination(); err != nil {
			return rollback(err)
		}
		movedEntry := srcEntry
		movedEntry.ParentID = dstParentID
		if err := c.renameEntry(ctx, movedEntry, dstName); err != nil {
			return rollback(err)
		}
	}
	if err := verifyPlaced(); err != nil {
		return rollback(err)
	}
	deleteBackup()
	return nil
}

// moveEntry moves entry into targetID with a batch MOVE task. A naming
// conflict is reported as ErrBatchConflict and never resolved by overwriting.
func (c *Client) moveEntry(ctx context.Context, entry provider.RemoteEntry, name, targetID, targetName string) error {
	task := batchTaskInfo{
		FileID:   entry.RemoteID,
		FileName: name,
		IsFolder: boolToInt(entry.IsDir),
	}
	familyID := ""
	if c.isFamily() {
		familyID = c.getFamilyIDValue()
	}
	other := map[string]string{}
	if targetName != "" {
		other["targetFileName"] = targetName
	}
	resp, err := c.createBatchTask(ctx, "MOVE", familyID, targetID, other, task)
	if err != nil {
		return err
	}
	if resp.TaskID != "" {
		return c.waitBatchTask(ctx, "MOVE", resp.TaskID)
	}
	return nil
}

// deleteEntry removes entry by ID with a batch DELETE task.
func (c *Client) deleteEntry(ctx context.Context, entry provider.RemoteEntry) error {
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
		return err
	}
	if resp.TaskID != "" {
		return c.waitBatchTask(ctx, "DELETE", resp.TaskID)
	}
	return nil
}

// locateEntry returns which of parentIDs currently contains remoteID, or ""
// when none does. Listings come straight from the server and are not cached.
func (c *Client) locateEntry(ctx context.Context, remoteID string, parentIDs ...string) (string, error) {
	for _, parentID := range parentIDs {
		entries, err := c.fetchAllFolderEntries(ctx, parentID, "")
		if err != nil {
			return "", err
		}
		for _, e := range entries {
			if e.RemoteID == remoteID {
				return parentID, nil
			}
		}
	}
	return "", nil
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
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

		// Detach the fetch context so one caller cancelling does not abort peers
		// waiting on the same single-flight listing.
		go func() {
			fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			entries, err := c.fetchAllFolderEntries(fetchCtx, folderID, dirRel)
			c.cache.mu.Lock()
			current := c.cache.inFlight[folderID] == flight
			if current {
				delete(c.cache.inFlight, folderID)
			}
			if err == nil && current {
				c.cache.setDirLocked(folderID, dirRel, entries)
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
			out := make([]provider.RemoteEntry, len(flight.entries))
			copy(out, flight.entries)
			return out, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	// Fresh listings are not written back: one fetched before a concurrent
	// mutation could otherwise overwrite that mutation's cache invalidation.
	return c.fetchAllFolderEntries(ctx, folderID, dirRel)
}

func (c *Client) fetchAllFolderEntries(ctx context.Context, folderID, dirRel string) ([]provider.RemoteEntry, error) {
	isFamily := c.isFamily()
	pageSize := c.pageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}

	const maxListPages = 10000
	entries := make([]provider.RemoteEntry, 0, 64)
	for pageNum := 1; ; pageNum++ {
		if pageNum > maxListPages {
			return nil, fmt.Errorf("cloud189: folder %s exceeded maximum page limit (%d)", folderID, maxListPages)
		}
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
	// A listing that cannot be told apart from an empty folder must fail:
	// callers delete "empty" directories based on it.
	if resp.FileListAO == nil {
		return nil, fmt.Errorf("cloud189: malformed listFiles response for folder %s page %d: missing fileListAO", folderID, pageNum)
	}
	if resp.FileListAO.Count < 0 {
		return nil, fmt.Errorf("cloud189: malformed listFiles response for folder %s page %d: negative count %d", folderID, pageNum, resp.FileListAO.Count)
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

func (c *Client) waitBatchTask(ctx context.Context, taskType, taskID string) error {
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
			if state.FailedCount > 0 || state.SkipCount > 0 {
				return fmt.Errorf("cloud189: batch %s task %s did not complete (succeeded=%d failed=%d skipped=%d subtasks=%d)",
					taskType, taskID, state.SuccessedCount, state.FailedCount, state.SkipCount, state.SubTaskCount)
			}
			// Every task submitted here carries exactly one item. When the server
			// reports counters, they must account for it as a success.
			if (state.SubTaskCount > 0 || state.SuccessedCount > 0) && state.SuccessedCount < max(state.SubTaskCount, 1) {
				return fmt.Errorf("cloud189: batch %s task %s finished without success (succeeded=%d subtasks=%d)",
					taskType, taskID, state.SuccessedCount, state.SubTaskCount)
			}
			return nil
		case 2:
			return fmt.Errorf("%w: task=%s type=%s", ErrBatchConflict, taskID, taskType)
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
