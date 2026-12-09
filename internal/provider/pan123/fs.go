package pan123

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
)

// About queries account storage capacity.
func (c *Client) About(ctx context.Context) (Quota, error) {
	q, _, err := c.backend.About(ctx)
	return q, err
}

// AccountInfo returns user identity and quota.
func (c *Client) AccountInfo(ctx context.Context) (AccountInfo, Quota, error) {
	q, info, err := c.backend.About(ctx)
	return info, q, err
}

// VerifyAccount verifies credentials and root folder accessibility, returning
// account info, quota, and provider-mapped errors on auth/rate-limit failure.
func (c *Client) VerifyAccount(ctx context.Context) (AccountInfo, Quota, error) {
	q, info, err := c.backend.About(ctx)
	if err != nil {
		return AccountInfo{}, Quota{}, mapError(err)
	}
	if _, err := c.ListDirByFID(ctx, c.rootFID); err != nil {
		return AccountInfo{}, Quota{}, mapError(err)
	}
	return info, q, nil
}

// ListDirByFID fetches all immediate children of parentFID with TTL caching
// and in-flight deduplication.
func (c *Client) ListDirByFID(ctx context.Context, parentFID int64) ([]Entry, error) {
	return c.listDirByFIDWithPath(ctx, parentFID, "\x00")
}

func (c *Client) listDirByFIDWithPath(ctx context.Context, parentFID int64, dirRel string) ([]Entry, error) {
	if provider.FreshMetadataRequired(ctx) {
		return c.backend.ListDir(ctx, parentFID)
	}
	if cached, ok := c.cache.getDir(parentFID); ok {
		return cached, nil
	}

	c.cache.mu.Lock()
	if flight, exists := c.cache.inFlight[parentFID]; exists {
		c.cache.mu.Unlock()
		select {
		case <-flight.done:
			if flight.err != nil {
				return nil, flight.err
			}
			out := make([]Entry, len(flight.entries))
			copy(out, flight.entries)
			return out, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	flight := &dirFlight{done: make(chan struct{})}
	c.cache.inFlight[parentFID] = flight
	c.cache.mu.Unlock()

	entries, err := c.backend.ListDir(ctx, parentFID)

	c.cache.mu.Lock()
	if c.cache.inFlight[parentFID] == flight {
		delete(c.cache.inFlight, parentFID)
		if err == nil {
			c.cache.setDirLocked(parentFID, dirRel, entries)
		}
	} else if err == nil {
		err = fmt.Errorf("%w: 目录 %d 在读取期间发生变化", ErrInconsistentListing, parentFID)
	}
	flight.entries = entries
	flight.err = err
	close(flight.done)
	c.cache.mu.Unlock()

	if err != nil {
		return nil, err
	}
	out := make([]Entry, len(entries))
	copy(out, entries)
	return out, nil
}

// StatEntry resolves relPath (relative to RootFolderID) into a raw 123Pan Entry.
// Returns os.ErrNotExist when the path does not exist.
func (c *Client) StatEntry(ctx context.Context, relPath string) (Entry, error) {
	clean := cleanRelPath(relPath)
	if clean == "" {
		return Entry{
			FID:   c.rootFID,
			Name:  "",
			IsDir: true,
		}, nil
	}
	fresh := provider.FreshMetadataRequired(ctx)
	parts := strings.Split(clean, "/")

	// When FreshMetadataRequired is requested on a nested path, resolve ancestor
	// directory FIDs from cache and only bypass cache on the leaf's parent directory
	// (falling back to a full root walk if the cached ancestor is stale).
	resolve := func(freshAll bool) (Entry, error) {
		curFID := c.rootFID
		curRel := ""
		for i, seg := range parts {
			isLeaf := i == len(parts)-1
			forceFreshStep := freshAll || (fresh && isLeaf)
			if !forceFreshStep {
				if child, found, ok := c.cache.getChild(curFID, seg); ok {
					if !found {
						return Entry{}, os.ErrNotExist
					}
					if isLeaf {
						return child, nil
					}
					if !child.IsDir {
						return Entry{}, os.ErrNotExist
					}
					curFID = child.FID
					if curRel == "" {
						curRel = seg
					} else {
						curRel += "/" + seg
					}
					continue
				}
			}

			stepCtx := ctx
			if !forceFreshStep && fresh {
				// Avoid triggering FreshMetadataRequired for intermediate directory lookups
				// while preserving ctx cancellation and deadlines.
				stepCtx = provider.WithoutFreshMetadata(ctx)
			}
			var (
				entries []Entry
				err     error
			)
			if forceFreshStep {
				entries, err = c.backend.ListDir(ctx, curFID)
			} else {
				entries, err = c.listDirByFIDWithPath(stepCtx, curFID, curRel)
			}
			if err != nil {
				return Entry{}, err
			}
			var matched *Entry
			for idx := range entries {
				if entries[idx].Name == seg {
					matched = &entries[idx]
					break
				}
			}
			if matched == nil {
				return Entry{}, os.ErrNotExist
			}
			if isLeaf {
				return *matched, nil
			}
			if !matched.IsDir {
				return Entry{}, os.ErrNotExist
			}
			curFID = matched.FID
			if curRel == "" {
				curRel = seg
			} else {
				curRel += "/" + seg
			}
		}
		return Entry{}, os.ErrNotExist
	}

	entry, err := resolve(false)
	if err != nil && fresh && len(parts) > 1 && errors.Is(err, os.ErrNotExist) {
		// Cached ancestor may have moved/changed externally; verify from root once.
		return resolve(true)
	}
	return entry, err
}

// ListDir resolves relPath (must be a directory) and returns its children.
func (c *Client) ListDir(ctx context.Context, relPath string) ([]Entry, error) {
	clean := cleanRelPath(relPath)
	if clean == "" {
		return c.listDirByFIDWithPath(ctx, c.rootFID, "")
	}
	if fid, ok := c.cache.getPathFID(clean); ok {
		if entries, hit := c.cache.getDir(fid); hit {
			return entries, nil
		}
	}
	st, err := c.StatEntry(ctx, clean)
	if err != nil {
		return nil, err
	}
	if !st.IsDir {
		return nil, fmt.Errorf("%s 不是目录", clean)
	}
	return c.listDirByFIDWithPath(ctx, st.FID, clean)
}

// ListDirPage uses the OpenAPI cursor. The Web protocol retains its complete
// listing validation across pages.
func (c *Client) ListDirPage(ctx context.Context, relPath string, cursor int64) ([]Entry, int64, error) {
	backend, ok := c.backend.(*openAPIBackend)
	if !ok {
		return nil, 0, errors.New("当前 123 云盘协议不支持游标浏览")
	}
	dir, err := c.StatEntry(ctx, relPath)
	if err != nil {
		return nil, 0, err
	}
	if !dir.IsDir {
		return nil, 0, os.ErrNotExist
	}
	return backend.listDirPage(ctx, dir.FID, cursor)
}

// MkdirAll creates relPath and all missing parent directories, returning the
// final directory's FID.
func (c *Client) MkdirAll(ctx context.Context, relPath string) (int64, error) {
	clean := cleanRelPath(relPath)
	if clean == "" {
		return c.rootFID, nil
	}
	if st, err := c.StatEntry(ctx, clean); err == nil {
		if !st.IsDir {
			return 0, fmt.Errorf("%w: %s 已存在同名文件", os.ErrExist, clean)
		}
		return st.FID, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}

	c.mkdirMu.Lock()
	defer c.mkdirMu.Unlock()

	parts := strings.Split(clean, "/")
	curFID := c.rootFID
	curRel := ""
	for _, seg := range parts {
		if err := validateEntryName(seg); err != nil {
			return 0, err
		}
		nextRel := seg
		if curRel != "" {
			nextRel = curRel + "/" + seg
		}
		entries, err := c.listDirByFIDWithPath(ctx, curFID, curRel)
		if err != nil {
			return 0, err
		}
		var found *Entry
		for i := range entries {
			if entries[i].Name == seg {
				found = &entries[i]
				break
			}
		}
		if found != nil {
			if !found.IsDir {
				return 0, fmt.Errorf("%w: %s 已存在同名文件", os.ErrExist, nextRel)
			}
			curFID = found.FID
			curRel = nextRel
			continue
		}

		newFID, err := c.backend.Mkdir(ctx, curFID, seg)
		c.cache.invalidateDir(curFID, curRel)
		if err != nil {
			// Re-check in case another concurrent writer created the same dir.
			if retryEntries, listErr := c.listDirByFIDWithPath(ctx, curFID, curRel); listErr == nil {
				for i := range retryEntries {
					if retryEntries[i].Name == seg && retryEntries[i].IsDir {
						newFID = retryEntries[i].FID
						err = nil
						break
					}
				}
			}
			if err != nil {
				return 0, err
			}
		}
		if newFID <= 0 {
			// Verify and pick up the created directory ID from a fresh listing.
			retryEntries, listErr := c.listDirByFIDWithPath(ctx, curFID, curRel)
			if listErr != nil {
				return 0, listErr
			}
			for i := range retryEntries {
				if retryEntries[i].Name == seg && retryEntries[i].IsDir {
					newFID = retryEntries[i].FID
					break
				}
			}
			if newFID <= 0 {
				return 0, fmt.Errorf("创建目录 %q 成功但未在父目录中查到有效 ID", nextRel)
			}
		}
		c.cache.setPathFID(nextRel, newFID)
		curFID = newFID
		curRel = nextRel
	}
	return curFID, nil
}

// MoveWithOverwrite moves and/or renames srcRel to dstRel, optionally replacing
// an existing entry at dstRel when overwrite is true.
func (c *Client) MoveWithOverwrite(ctx context.Context, srcRel, dstRel string, overwrite bool) error {
	srcClean := cleanRelPath(srcRel)
	dstClean := cleanRelPath(dstRel)
	if srcClean == "" || dstClean == "" {
		return os.ErrPermission
	}
	if srcClean == dstClean {
		return nil
	}
	if !provider.ValidTaskRoot(srcRel) || !provider.ValidTaskRoot(dstRel) ||
		strings.HasPrefix(dstClean, srcClean+"/") || strings.HasPrefix(srcClean, dstClean+"/") {
		return fmt.Errorf("invalid 123 cloud move %q -> %q: %w", srcRel, dstRel, os.ErrInvalid)
	}

	srcEntry, err := c.StatEntry(ctx, srcClean)
	if err != nil {
		return err
	}

	srcParentRel := parentRelPath(srcClean)
	dstParentRel := parentRelPath(dstClean)
	dstName := path.Base(dstClean)
	if err := validateEntryName(dstName); err != nil {
		return err
	}

	var dstParentFID int64
	if dstParentRel == srcParentRel {
		dstParentFID = srcEntry.ParentFID
	} else {
		dstParentFID, err = c.MkdirAll(ctx, dstParentRel)
		if err != nil {
			return err
		}
	}

	actualSource, err := c.moveLocation(ctx, srcEntry.ParentFID, srcEntry.Name)
	if err != nil {
		return err
	}
	if actualSource.FID != srcEntry.FID {
		return fmt.Errorf("123 cloud source %q changed: %w", srcClean, os.ErrNotExist)
	}
	previous, err := c.moveLocation(ctx, dstParentFID, dstName)
	if err != nil {
		return err
	}
	if previous.FID == srcEntry.FID {
		return nil
	}
	if previous.FID != 0 && !overwrite {
		return os.ErrExist
	}
	defer func() {
		c.cache.invalidateSubtree(srcEntry.ParentFID, srcParentRel)
		c.cache.invalidateSubtree(dstParentFID, dstParentRel)
		c.invalidateDownloadCache(srcEntry.FID)
		if previous.FID != 0 {
			c.invalidateDownloadCache(previous.FID)
		}
	}()

	const swapPrefix = ".fncloudsync.tmp.swap.pan123."
	type change struct{ from, to Entry }
	var completed []change
	apply := func(entry *Entry, parent int64, name string) error {
		to := *entry
		to.ParentFID, to.Name = parent, name
		if err := c.changeMoveLocation(ctx, *entry, to); err != nil {
			return err
		}
		completed = append(completed, change{*entry, to})
		*entry = to
		return nil
	}
	backup := previous
	source := actualSource
	rollback := func(cause error) error {
		if errors.Is(cause, provider.ErrRecoveryRequired) {
			return fmt.Errorf("123 cloud move %q -> %q left staging entries %q and %q: %w", srcClean, dstClean, source.Name, backup.Name, cause)
		}
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		for i := len(completed) - 1; i >= 0; i-- {
			step := completed[i]
			if err := c.changeMoveLocation(checkCtx, step.to, step.from); err != nil {
				return fmt.Errorf("%w: could not restore 123 cloud entry %d to %q from %q: %w", provider.ErrRecoveryRequired, step.from.FID, step.from.Name, step.to.Name, errors.Join(cause, err))
			}
		}
		return cause
	}
	if srcEntry.ParentFID != dstParentFID {
		tempName := swapPrefix + rand.Text()
		if err := apply(&source, source.ParentFID, tempName); err != nil {
			return rollback(err)
		}
		if err := apply(&source, dstParentFID, tempName); err != nil {
			return rollback(err)
		}
	}
	if backup.FID != 0 {
		if err := apply(&backup, dstParentFID, swapPrefix+rand.Text()); err != nil {
			return rollback(err)
		}
	}
	if err := apply(&source, dstParentFID, dstName); err != nil {
		return rollback(err)
	}
	if backup.FID != 0 {
		// Keep the previous version until a fresh listing confirms publication by FID.
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		published, err := c.moveLocation(checkCtx, dstParentFID, dstName)
		if err != nil || published.FID != source.FID {
			return fmt.Errorf("%w: could not confirm 123 cloud publication at %q; previous version retained as %q (listing error: %v)", provider.ErrRecoveryRequired, dstClean, backup.Name, err)
		}
		backupLocation, err := c.moveLocation(checkCtx, dstParentFID, backup.Name)
		if err != nil || backupLocation.FID != backup.FID {
			return fmt.Errorf("%w: cannot confirm 123 cloud backup %q (listing error: %v)", provider.ErrRecoveryRequired, backup.Name, err)
		}
		if err := c.backend.Delete(checkCtx, backupLocation); err != nil {
			if remaining, probeErr := c.moveLocation(checkCtx, dstParentFID, backup.Name); probeErr != nil || remaining.FID == backup.FID {
				return fmt.Errorf("%w: 123 cloud move published at %q; backup %q cleanup unconfirmed: %w", provider.ErrRecoveryRequired, dstClean, backup.Name, errors.Join(err, probeErr))
			}
		}
	}
	return nil
}

func (c *Client) moveLocation(ctx context.Context, parent int64, name string) (Entry, error) {
	entries, err := c.backend.ListDir(ctx, parent)
	if err != nil {
		return Entry{}, err
	}
	for _, entry := range entries {
		if entry.Name == name {
			entry.ParentFID = parent
			return entry, nil
		}
	}
	return Entry{}, nil
}

func (c *Client) changeMoveLocation(ctx context.Context, from, to Entry) error {
	destination, err := c.moveLocation(ctx, to.ParentFID, to.Name)
	if err != nil {
		return err
	}
	if destination.FID == from.FID {
		return nil
	}
	if destination.FID != 0 {
		return fmt.Errorf("123 cloud destination %q occupied: %w", to.Name, os.ErrExist)
	}
	if from.ParentFID == to.ParentFID {
		err = c.backend.Rename(ctx, from, to.Name)
	} else {
		err = c.backend.Move(ctx, from, to.ParentFID)
	}
	if err == nil {
		return nil
	}
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	actual, probeErr := c.moveLocation(checkCtx, to.ParentFID, to.Name)
	if probeErr == nil && actual.FID == from.FID {
		return nil
	}
	if probeErr == nil {
		stillAtSource, sourceErr := c.moveLocation(checkCtx, from.ParentFID, from.Name)
		if sourceErr == nil && stillAtSource.FID == from.FID {
			return err
		}
		probeErr = sourceErr
	}
	return fmt.Errorf("%w: state of %q -> %q could not be verified: %w", provider.ErrRecoveryRequired, from.Name, to.Name, errors.Join(err, probeErr))
}

// DeleteIfExists moves the file or folder at relPath into the 123Pan recycle bin,
// succeeding silently if the entry does not exist.
func (c *Client) DeleteIfExists(ctx context.Context, relPath string) error {
	clean := cleanRelPath(relPath)
	if clean == "" {
		return os.ErrPermission
	}
	entry, err := c.StatEntry(ctx, clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := c.backend.Delete(ctx, entry); err != nil {
		return err
	}
	c.cache.invalidateSubtree(entry.ParentFID, clean)
	c.invalidateDownloadCache(entry.FID)
	return nil
}

// DownloadStream opens a file for reading with Range / If-Range passthrough
// and single-flight download URL caching.
func (c *Client) DownloadStream(ctx context.Context, relPath, rangeHeader, ifRange string) (io.ReadCloser, http.Header, int, error) {
	entry, err := c.StatEntry(ctx, relPath)
	if err != nil {
		return nil, nil, 0, err
	}
	if entry.IsDir {
		return nil, nil, http.StatusMethodNotAllowed, fmt.Errorf("%s 是目录", relPath)
	}
	if entry.Size == 0 {
		h := http.Header{
			"Content-Type":   {"application/octet-stream"},
			"Content-Length": {"0"},
			"Accept-Ranges":  {"bytes"},
		}
		if !entry.ModTime.IsZero() {
			h.Set("Last-Modified", entry.ModTime.UTC().Format(http.TimeFormat))
		}
		if entry.MD5 != "" {
			h.Set("ETag", `"`+entry.MD5+`"`)
		}
		return io.NopCloser(bytes.NewReader(nil)), h, http.StatusOK, nil
	}

	for attempt := 0; attempt < 2; attempt++ {
		forceRefresh := attempt > 0
		dlURL, dlHeaders, err := c.resolveDownloadURL(ctx, entry, forceRefresh)
		if err != nil {
			return nil, nil, 0, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
		if err != nil {
			return nil, nil, 0, err
		}
		req.Header.Set("User-Agent", c.userAgent)
		for k, vals := range dlHeaders {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		if strings.TrimSpace(rangeHeader) != "" {
			req.Header.Set("Range", rangeHeader)
		}
		if strings.TrimSpace(ifRange) != "" {
			req.Header.Set("If-Range", ifRange)
		}

		resp, err := c.streamClient.Do(req)
		if err != nil {
			return nil, nil, 0, err
		}
		if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusGone) && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			c.invalidateDownloadCache(entry.FID)
			continue
		}
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusTooManyRequests {
				return nil, nil, resp.StatusCode, ErrRateLimited
			}
			return nil, nil, resp.StatusCode, fmt.Errorf("123云盘下载返回 HTTP %d: %s", resp.StatusCode, scrubSecrets(strings.TrimSpace(string(snippet))))
		}

		outHeaders := make(http.Header)
		for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
			if v := resp.Header.Get(k); v != "" {
				outHeaders.Set(k, v)
			}
		}
		if outHeaders.Get("Content-Type") == "" {
			outHeaders.Set("Content-Type", "application/octet-stream")
		}
		if outHeaders.Get("Accept-Ranges") == "" {
			outHeaders.Set("Accept-Ranges", "bytes")
		}
		if outHeaders.Get("Content-Length") == "" && resp.StatusCode == http.StatusOK {
			outHeaders.Set("Content-Length", strconv.FormatInt(entry.Size, 10))
		}
		if outHeaders.Get("ETag") == "" && entry.MD5 != "" {
			outHeaders.Set("ETag", `"`+entry.MD5+`"`)
		}
		return resp.Body, outHeaders, resp.StatusCode, nil
	}
	return nil, nil, http.StatusBadGateway, errors.New("123云盘下载链接重试失败")
}

func (c *Client) resolveDownloadURL(ctx context.Context, entry Entry, forceRefresh bool) (string, http.Header, error) {
	if !forceRefresh {
		c.dlCacheMu.Lock()
		if cached, ok := c.dlCache[entry.FID]; ok && time.Now().Before(cached.ExpireAt) {
			c.dlCacheMu.Unlock()
			return cached.URL, cached.Headers.Clone(), nil
		}
		if flight, exists := c.dlInFlight[entry.FID]; exists {
			c.dlCacheMu.Unlock()
			select {
			case <-flight.done:
				return flight.url, flight.headers.Clone(), flight.err
			case <-ctx.Done():
				return "", nil, ctx.Err()
			}
		}
		flight := &dlFlight{done: make(chan struct{})}
		c.dlInFlight[entry.FID] = flight
		c.dlCacheMu.Unlock()

		dlURL, headers, ttl, err := c.backend.DownloadURL(ctx, entry)
		if ttl <= 0 {
			ttl = c.dlTTL
		}

		c.dlCacheMu.Lock()
		delete(c.dlInFlight, entry.FID)
		if err == nil && dlURL != "" {
			c.dlCache[entry.FID] = cachedDownload{
				URL:      dlURL,
				Headers:  headers.Clone(),
				ExpireAt: time.Now().Add(ttl),
			}
		}
		c.dlCacheMu.Unlock()

		flight.url = dlURL
		flight.headers = headers
		flight.err = err
		close(flight.done)
		return dlURL, headers.Clone(), err
	}

	dlURL, headers, ttl, err := c.backend.DownloadURL(ctx, entry)
	if err != nil {
		return nilURL(), nil, err
	}
	if ttl <= 0 {
		ttl = c.dlTTL
	}
	c.dlCacheMu.Lock()
	c.dlCache[entry.FID] = cachedDownload{
		URL:      dlURL,
		Headers:  headers.Clone(),
		ExpireAt: time.Now().Add(ttl),
	}
	c.dlCacheMu.Unlock()
	return dlURL, headers.Clone(), nil
}

func nilURL() string { return "" }

func (c *Client) invalidateDownloadCache(fid int64) {
	c.dlCacheMu.Lock()
	delete(c.dlCache, fid)
	c.dlCacheMu.Unlock()
}

// UploadFile uploads a random-access ReaderAt (or *os.File) to relPath using
// the active protocol's rapid-upload + high-throughput multipart pipeline.
func (c *Client) UploadFile(ctx context.Context, relPath string, opt UploadFileOptions) (*UploadResult, error) {
	src := opt.readerAt()
	if src == nil {
		return nil, errors.New("上传源文件为空")
	}
	if opt.Size < 0 {
		return nil, fmt.Errorf("无效的上传文件大小: %d", opt.Size)
	}
	opt.ReaderAt = src

	clean := cleanRelPath(relPath)
	if clean == "" {
		return nil, ErrInvalidName
	}
	parentRel := parentRelPath(clean)
	fileName := path.Base(clean)
	if err := validateEntryName(fileName); err != nil {
		return nil, err
	}

	parentFID, err := c.MkdirAll(ctx, parentRel)
	if err != nil {
		return nil, err
	}

	var existing *Entry
	if st, statErr := c.StatEntry(ctx, clean); statErr == nil {
		if st.IsDir {
			return nil, fmt.Errorf("%w: 目标路径 %q 已存在同名目录", os.ErrExist, clean)
		}
		if !opt.Overwrite {
			return nil, os.ErrExist
		}
		copied := st
		existing = &copied
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}

	if opt.Concurrency <= 0 {
		opt.Concurrency = c.uploadConcurrency
	}
	if opt.Concurrency > MaxUploadConcurrency {
		opt.Concurrency = MaxUploadConcurrency
	}

	res, err := c.backend.UploadFile(ctx, parentFID, fileName, opt, existing)
	if err != nil {
		return nil, err
	}
	if res != nil {
		res.ParentFID = parentFID
	}
	c.cache.invalidateDir(parentFID, parentRel)
	if existing != nil {
		c.invalidateDownloadCache(existing.FID)
	}
	return res, nil
}

// UploadStream uploads an io.Reader using the zero-spill upload path for
// io.ReaderAt / io.ReadSeeker inputs, memory buffering for <= 4 MiB streams,
// and a private temporary file only for larger non-seekable streams.
func (c *Client) UploadStream(ctx context.Context, relPath string, body io.Reader, size int64, modTime *time.Time) (*UploadResult, error) {
	if body == nil {
		return nil, errors.New("上传数据流为空")
	}
	osFile, ra, actualSize, cleanup, err := prepareUploadSource(ctx, body, size)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return nil, err
	}
	mt := time.Now().UTC()
	if modTime != nil && !modTime.IsZero() {
		mt = modTime.UTC()
	}
	return c.UploadFile(ctx, relPath, UploadFileOptions{
		File:        osFile,
		ReaderAt:    ra,
		Size:        actualSize,
		ModTime:     mt,
		Concurrency: c.uploadConcurrency,
		Overwrite:   true,
	})
}

func parentRelPath(clean string) string {
	dir := path.Dir(clean)
	if dir == "." || dir == "/" {
		return ""
	}
	return strings.Trim(dir, "/")
}
