package cloud139

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	emptyFileSHA256   = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	sha256MidstateLen = 4 + 8*4 + 8
	partUploadRetries = 3
)

var errUploadPartURLExpired = errors.New("cloud139: upload part url expired")

type uploadResumeState struct {
	ParentFileID  string `json:"parent_file_id"`
	RequestedName string `json:"requested_name"`
	UploadName    string `json:"upload_name"`
	Size          int64  `json:"size"`
	ModTimeNs     int64  `json:"mod_time_ns"`
	ContentHash   string `json:"content_hash"`
	PartSize      int64  `json:"part_size"`
	TotalParts    int    `json:"total_parts"`
	Parallel      bool   `json:"parallel"`
	FileID        string `json:"file_id"`
	UploadID      string `json:"upload_id"`
	DoneParts     []int  `json:"done_parts"`
}

// Put implements provider.Backend for China Mobile Cloud Drive (new personal cloud):
//   - supports 0-byte files and rapid/instant upload via full SHA-256
//   - leverages provider.UploadSource for unthrottled disk-speed hashing & throttled network PUTs
//   - supports official parallel multipart upload (parallelUpload=true with SHA-256 midstate registers)
//     and automatically falls back to sequential multipart upload if rejected
//   - supports cross-restart multipart resume via provider.UploadResumePathFromContext(ctx)
//   - renews expired EOS pre-signed part URLs via /file/getUploadUrl mid-transfer
//   - performs atomic temp-file swap on overwrite so existing cloud files are never lost if upload fails
func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{}, errors.New("cloud139: put requires a non-empty remote path")
	}
	if r == nil {
		return provider.RemoteEntry{}, errors.New("cloud139: put reader must not be nil")
	}
	fileName := path.Base(clean)
	if err := validateEntryName(fileName); err != nil {
		return provider.RemoteEntry{}, err
	}
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	} else {
		modTime = modTime.UTC()
	}

	var (
		ra            io.ReaderAt
		actualSize    int64
		cleanup       func()
		err           error
		throttleBytes func(context.Context, int) error
		reportProg    func(doneBytes int64)
	)
	if upSrc, ok := r.(provider.UploadSource); ok && size >= 0 {
		if rawRA := upSrc.UnthrottledReaderAt(); rawRA != nil {
			ra = rawRA
			actualSize = size
			throttleBytes = upSrc.ThrottleBytes
			var lastReported atomic.Int64
			reportProg = func(doneBytes int64) {
				for {
					prev := lastReported.Load()
					if doneBytes <= prev {
						return
					}
					if lastReported.CompareAndSwap(prev, doneBytes) {
						upSrc.ReportProgress(doneBytes - prev)
						return
					}
				}
			}
		}
	}
	if ra == nil {
		ra, actualSize, cleanup, err = prepareUploadSource(ctx, r, size)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			return provider.RemoteEntry{}, mapError(err)
		}
	}

	parentRel := parentRelPath(clean)
	parentID := c.rootFolderID
	if parentRel != "" {
		parentEntry, err := c.mkdirAll(ctx, parentRel)
		if err != nil {
			return provider.RemoteEntry{}, mapError(err)
		}
		parentID = parentEntry.FileID
	}

	entry, err := c.uploadFile(ctx, parentID, parentRel, clean, fileName, ra, actualSize, modTime, throttleBytes, reportProg)
	if err != nil {
		// uploadFile can mutate the parent (staging file, swap, publish) before
		// failing, so drop any cached listing on error.
		c.cache.invalidateDir(parentID, parentRel)
		return provider.RemoteEntry{}, mapError(err)
	}
	if provider.DirectorySnapshotEnabled(ctx) {
		// Keep the run-scoped snapshot accurate without forcing the next file
		// in this directory to re-enumerate every sibling.
		c.cache.upsertChild(parentID, parentRel, fileEntry{
			FileID:       entry.RemoteID,
			ParentFileID: parentID,
			Name:         fileName,
			Size:         actualSize,
			ModTime:      modTime,
			HashAlgo:     provider.HashSHA256,
			Hash:         entry.Hash,
		})
	} else {
		c.cache.invalidateDir(parentID, parentRel)
	}
	return entry, nil
}

func (c *Client) uploadFile(
	ctx context.Context,
	parentID, parentRel, cleanRel, fileName string,
	ra io.ReaderAt,
	size int64,
	modTime time.Time,
	throttleBytes func(context.Context, int) error,
	reportProg func(doneBytes int64),
) (provider.RemoteEntry, error) {
	resumePath := provider.UploadResumePathFromContext(ctx)

	// Inspect fresh directory listing so we know whether an existing file needs atomic swap
	// and never overwrite a directory.
	var existingFile *fileEntry
	if existing, statErr := c.lookupChildForUpload(ctx, parentID, fileName); statErr == nil && existing.FileID != "" {
		if existing.IsDir {
			return provider.RemoteEntry{}, fmt.Errorf("cloud139: cannot overwrite directory %q with file", cleanRel)
		}
		existingFile = &existing
	} else if statErr != nil && !errors.Is(statErr, provider.ErrNotFound) {
		return provider.RemoteEntry{}, statErr
	}

	partSize := c.resolvePartSize(size)
	wantParallel := c.uploadConcurrency > 1 && size > partSize && partSize%64 == 0

	// Peek saved resume state before hashing so a resumed upload with a different
	// Parallel mode does not hash the entire file twice.
	var (
		saved      uploadResumeState
		hasSaved   bool
		hashMode   = wantParallel
	)
	if resumePath != "" && size > 0 {
		if loadResumeJSON(resumePath, &saved) &&
			saved.ParentFileID == parentID &&
			saved.RequestedName == fileName &&
			saved.Size == size &&
			saved.ModTimeNs == modTime.UnixNano() &&
			saved.PartSize == partSize &&
			saved.FileID != "" &&
			saved.UploadID != "" &&
			saved.UploadName != "" {
			hasSaved = true
			hashMode = saved.Parallel
		}
	}

	// Single pass over the source computes whole-file SHA-256 and, when parallel
	// upload is active, captures the 8 SHA-256 midstate registers at each part offset.
	contentHash, parts, err := planUploadParts(ctx, ra, size, partSize, hashMode)
	if err != nil {
		return provider.RemoteEntry{}, fmt.Errorf("cloud139: hash upload source: %w", err)
	}

	// Attempt to restore a persisted multipart resume state if matching.
	var (
		published bool
		doneSet   = make(map[int]bool)
		partURLs  = make(map[int]string)
	)
	session := uploadResumeState{
		ParentFileID:  parentID,
		RequestedName: fileName,
		UploadName:    fileName,
		Size:          size,
		ModTimeNs:     modTime.UnixNano(),
		ContentHash:   contentHash,
		PartSize:      partSize,
		TotalParts:    len(parts),
		Parallel:      wantParallel,
	}
	if hasSaved &&
		strings.EqualFold(saved.ContentHash, contentHash) &&
		saved.TotalParts == len(parts) {
		for _, pno := range saved.DoneParts {
			if pno >= 1 && pno <= len(parts) {
				doneSet[pno] = true
			}
		}
		var resumeErr error
		if len(doneSet) == len(parts) {
			resumeErr = c.completeUpload(ctx, saved)
			published = resumeErr == nil
		} else {
			pending := pendingParts(parts, doneSet)
			batch := pending[:min(len(pending), MaxPartsPerRequest)]
			resumeErr = c.refreshUploadURLs(ctx, saved.FileID, saved.UploadID, batch, partURLs)
		}
		if resumeErr == nil {
			session = saved
		} else {
			var apiErr *APIError
			if !errors.As(resumeErr, &apiErr) || !apiErr.isUploadSessionExpired() {
				return provider.RemoteEntry{}, resumeErr
			}
			removeResumeJSON(resumePath)
			clear(doneSet)
		}
	}

	if session.FileID == "" && hashMode != wantParallel {
		_, parts, err = planUploadParts(ctx, ra, size, partSize, wantParallel)
		if err != nil {
			return provider.RemoteEntry{}, fmt.Errorf("cloud139: hash upload source: %w", err)
		}
	}

	if session.FileID == "" {
		// Never delete an existing file before uploading! If a file with fileName already exists,
		// upload to a staging name and atomically swap once the upload succeeds.
		if existingFile != nil {
			session.UploadName = ".opensync.tmp." + randomHex(6) + "." + fileName
		}

		created, usedParallel, err := c.createUploadSession(ctx, parentID, session.UploadName, contentHash, size, parts, wantParallel)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		session.Parallel = usedParallel
		if usedParallel != wantParallel {
			// Strip midstate H registers for sequential /file/getUploadUrl calls.
			for i := range parts {
				parts[i].ParallelHashCtx = &parallelHashCtx{PartOffset: parts[i].offset}
			}
		}

		session.FileID = created.FileID.String()
		session.UploadID = strings.TrimSpace(created.UploadID)
		if actual := strings.TrimSpace(created.FileName); actual != "" {
			session.UploadName = actual
		}

		published = created.Exist || created.RapidUpload || created.InstantUpload
		if !published && session.UploadID == "" && session.FileID != "" {
			// Some instant and empty-file creates return only the published file ID.
			published, err = c.uploadIsPublished(ctx, session)
			if err != nil {
				return provider.RemoteEntry{}, err
			}
		}
		if !published {
			if session.FileID == "" || session.UploadID == "" {
				return provider.RemoteEntry{}, errors.New("cloud139: /file/create 未返回有效的 fileId 或 uploadId")
			}
			mergePartURLs(partURLs, created.PartInfos)
			if size > 0 {
				saveResumeState(resumePath, session)
			}
		}
	}

	if !published {
		if size > 0 {
			if err := c.uploadPendingParts(ctx, ra, parts, doneSet, partURLs, resumePath, session, throttleBytes, reportProg); err != nil {
				return provider.RemoteEntry{}, err
			}
		}
		if err := c.completeUpload(ctx, session); err != nil {
			return provider.RemoteEntry{}, err
		}
	}
	removeResumeJSON(resumePath)

	if session.UploadName != fileName {
		if err := c.finalizeOverwriteSwap(ctx, parentID, fileName, session.UploadName, session.FileID, existingFile); err != nil {
			return provider.RemoteEntry{}, err
		}
	}
	if reportProg != nil && size > 0 {
		reportProg(size)
	}

	return provider.RemoteEntry{
		RemoteID: session.FileID,
		ParentID: parentID,
		Name:     fileName,
		RelPath:  cleanRel,
		IsDir:    false,
		Size:     size,
		ModTime:  modTime,
		HashAlgo: provider.HashSHA256,
		Hash:     contentHash,
	}, nil
}

// finalizeOverwriteSwap atomically replaces any existing target file with the newly uploaded
// staging file: rename old -> backup, rename new -> target, delete backup (rolling back on error).
func (c *Client) finalizeOverwriteSwap(
	ctx context.Context,
	parentID, targetName, stagingName, newFileID string,
	existing *fileEntry,
) error {
	if existing == nil || existing.FileID == "" {
		// Refresh in case another writer created targetName while we were uploading.
		if found, err := c.statChildFresh(ctx, parentID, targetName); err == nil && found.FileID != "" && found.FileID != newFileID {
			if found.IsDir {
				_ = c.deleteFilesByID(context.WithoutCancel(ctx), []string{newFileID})
				return fmt.Errorf("cloud139: cannot replace directory %q with uploaded file", targetName)
			}
			existing = &found
		}
	}

	if newFileID == "" {
		if staged, err := c.statChildFresh(ctx, parentID, stagingName); err == nil {
			newFileID = staged.FileID
		} else {
			return fmt.Errorf("cloud139: locate uploaded staging file %q: %w", stagingName, err)
		}
	}

	var backupName string
	if existing != nil && existing.FileID != "" && existing.FileID != newFileID {
		backupName = swapBackupPrefix + randomHex(6) + "." + targetName
		if err := c.renameFileByID(ctx, existing.FileID, backupName); err != nil {
			// Leave the original file untouched and clean up the staging file.
			_ = c.deleteFilesByID(context.WithoutCancel(ctx), []string{newFileID})
			return err
		}
	}

	if err := c.renameFileByID(ctx, newFileID, targetName); err != nil {
		if existing != nil && backupName != "" {
			_ = c.renameFileByID(context.WithoutCancel(ctx), existing.FileID, targetName)
		}
		_ = c.deleteFilesByID(context.WithoutCancel(ctx), []string{newFileID})
		return err
	}

	if existing != nil && existing.FileID != "" && existing.FileID != newFileID {
		_ = c.deleteFilesByID(context.WithoutCancel(ctx), []string{existing.FileID})
	}
	return nil
}

func (c *Client) createUploadSession(
	ctx context.Context,
	parentID, fileName, contentHash string,
	size int64,
	parts []uploadPartSpec,
	parallel bool,
) (uploadCreateData, bool, error) {
	mimeType := mime.TypeByExtension(strings.ToLower(filepath.Ext(fileName)))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	buildReq := func(useParallel bool) map[string]any {
		initial := make([]uploadPartSpec, 0, min(len(parts), MaxPartsPerRequest))
		for i := 0; i < len(parts) && i < MaxPartsPerRequest; i++ {
			p := parts[i]
			if !useParallel {
				p.ParallelHashCtx = &parallelHashCtx{PartOffset: p.offset}
			}
			initial = append(initial, p)
		}
		return map[string]any{
			"contentHash":          contentHash,
			"contentHashAlgorithm": "SHA256",
			"contentType":          mimeType,
			"fileRenameMode":       "auto_rename",
			"name":                 fileName,
			"parallelUpload":       useParallel,
			"parentFileId":         parentID,
			"partInfos":            initial,
			"size":                 size,
			"type":                 "file",
		}
	}

	var created uploadCreateData
	err := c.personalPost(ctx, pathCreate, buildReq(parallel), &created)
	if err != nil && parallel && !isAuthFailure(err) && !errors.Is(err, provider.ErrRateLimited) && ctx.Err() == nil {
		// Fall back seamlessly to sequential upload if the regional endpoint rejects parallelUpload=true.
		var seqCreated uploadCreateData
		if seqErr := c.personalPost(ctx, pathCreate, buildReq(false), &seqCreated); seqErr == nil {
			return seqCreated, false, nil
		}
	}
	return created, parallel, err
}

func (c *Client) uploadPendingParts(
	ctx context.Context,
	ra io.ReaderAt,
	parts []uploadPartSpec,
	doneSet map[int]bool,
	partURLs map[int]string,
	resumePath string,
	resumeTemplate uploadResumeState,
	throttleBytes func(context.Context, int) error,
	reportProg func(doneBytes int64),
) error {
	pending := pendingParts(parts, doneSet)
	if len(pending) == 0 {
		return nil
	}

	if c.pacer != nil {
		if err := c.pacer.AcquireTransferSlot(ctx); err != nil {
			return err
		}
		defer c.pacer.ReleaseTransferSlot()
	}

	var uploadedBytes atomic.Int64
	var highWater atomic.Int64
	emitProgress := func(total int64) {
		if reportProg == nil {
			return
		}
		for {
			prev := highWater.Load()
			if total <= prev {
				return
			}
			if highWater.CompareAndSwap(prev, total) {
				reportProg(total)
				return
			}
		}
	}
	for _, p := range parts {
		if doneSet[p.PartNumber] {
			uploadedBytes.Add(p.PartSize)
		}
	}
	if uploadedBytes.Load() > 0 {
		emitProgress(uploadedBytes.Load())
	}

	var (
		mu             sync.Mutex
		persistMu      sync.Mutex
		refreshURLsFor = func(batch []uploadPartSpec) error {
			mu.Lock()
			defer mu.Unlock()
			missing := make([]uploadPartSpec, 0, len(batch))
			for _, p := range batch {
				if strings.TrimSpace(partURLs[p.PartNumber]) == "" {
					missing = append(missing, p)
				}
			}
			if len(missing) == 0 {
				return nil
			}
			return c.refreshUploadURLs(ctx, resumeTemplate.FileID, resumeTemplate.UploadID, missing, partURLs)
		}
		forceRefreshURL = func(uploadCtx context.Context, part uploadPartSpec) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			delete(partURLs, part.PartNumber)
			if err := c.refreshUploadURLs(uploadCtx, resumeTemplate.FileID, resumeTemplate.UploadID, []uploadPartSpec{part}, partURLs); err != nil {
				return "", err
			}
			u := strings.TrimSpace(partURLs[part.PartNumber])
			if u == "" {
				return "", fmt.Errorf("cloud139: 刷新分片 %d 上传地址失败", part.PartNumber)
			}
			return u, nil
		}
		markPartDone = func(part uploadPartSpec) {
			if resumePath == "" {
				mu.Lock()
				doneSet[part.PartNumber] = true
				mu.Unlock()
				return
			}
			persistMu.Lock()
			defer persistMu.Unlock()

			mu.Lock()
			doneSet[part.PartNumber] = true
			state := resumeTemplate
			state.DoneParts = sortedDoneParts(doneSet)
			mu.Unlock()
			saveResumeState(resumePath, state)
		}
		uploadOne = func(uploadCtx context.Context, part uploadPartSpec) error {
			mu.Lock()
			u := strings.TrimSpace(partURLs[part.PartNumber])
			mu.Unlock()
			if u == "" {
				var err error
				u, err = forceRefreshURL(uploadCtx, part)
				if err != nil {
					return err
				}
			}

			var partReported int64
			partProgress := func(delta int64) {
				if delta == 0 {
					return
				}
				if delta < 0 {
					rewind := min(-delta, partReported)
					if rewind > 0 {
						partReported -= rewind
						if cur := uploadedBytes.Add(-rewind); cur < 0 {
							uploadedBytes.Store(0)
						}
					}
					return
				}
				partReported += delta
				emitProgress(uploadedBytes.Add(delta))
			}

			err := c.putUploadPart(uploadCtx, ra, part, u, throttleBytes, partProgress)
			if errors.Is(err, errUploadPartURLExpired) && uploadCtx.Err() == nil {
				// Rewind any partial progress reported on the rejected attempt.
				if partReported > 0 {
					uploadedBytes.Add(-partReported)
					partReported = 0
				}
				freshURL, rErr := forceRefreshURL(uploadCtx, part)
				if rErr != nil {
					return rErr
				}
				err = c.putUploadPart(uploadCtx, ra, part, freshURL, throttleBytes, partProgress)
			}
			if err != nil {
				if partReported > 0 {
					uploadedBytes.Add(-partReported)
				}
				return err
			}
			if rem := part.PartSize - partReported; rem > 0 {
				emitProgress(uploadedBytes.Add(rem))
			}
			markPartDone(part)
			return nil
		}
	)

	workers := 1
	if resumeTemplate.Parallel && c.uploadConcurrency > 1 {
		conc := c.uploadConcurrency
		if c.pacer != nil {
			conc = c.pacer.EffectiveConcurrency(conc)
		}
		workers = max(1, min(conc, len(pending)))
	}

	for start := 0; start < len(pending); start += MaxPartsPerRequest {
		batch := pending[start:min(start+MaxPartsPerRequest, len(pending))]
		if err := refreshURLsFor(batch); err != nil {
			return err
		}

		if workers <= 1 {
			for _, part := range batch {
				if err := uploadOne(ctx, part); err != nil {
					return err
				}
			}
			continue
		}

		batchCtx, cancelBatch := context.WithCancel(ctx)
		sem := make(chan struct{}, workers)
		var (
			wg       sync.WaitGroup
			errOnce  sync.Once
			firstErr error
		)
	scheduleParts:
		for _, part := range batch {
			select {
			case sem <- struct{}{}:
			case <-batchCtx.Done():
				break scheduleParts
			}
			if batchCtx.Err() != nil {
				<-sem
				break
			}
			part := part
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				if err := uploadOne(batchCtx, part); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancelBatch()
					})
				}
			}()
		}
		wg.Wait()
		cancelBatch()
		if firstErr != nil {
			return firstErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) putUploadPart(
	ctx context.Context,
	ra io.ReaderAt,
	part uploadPartSpec,
	uploadURL string,
	throttleBytes func(context.Context, int) error,
	onDelta func(int64),
) error {
	var lastErr error
	for attempt := 0; attempt < partUploadRetries; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}

		var attemptSent int64
		var body io.Reader = io.NewSectionReader(ra, part.offset, part.PartSize)
		if throttleBytes != nil || onDelta != nil {
			body = &throttledPartReader{
				ctx:      ctx,
				r:        body,
				throttle: throttleBytes,
				onRead: func(n int64) {
					attemptSent += n
					if onDelta != nil {
						onDelta(n)
					}
				},
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, body)
		if err != nil {
			return err
		}
		req.ContentLength = part.PartSize
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Origin", c.webOrigin)
		req.Header.Set("Referer", c.webOrigin+"/")

		if err := c.waitPacer(ctx); err != nil {
			return err
		}
		resp, err := c.streamClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if onDelta != nil && attemptSent > 0 {
				onDelta(-attemptSent)
			}
			// Never include the signed URL in error output.
			lastErr = fmt.Errorf("cloud139: upload part %d request failed", part.PartNumber)
			continue
		}

		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()

		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusNoContent {
			if c.pacer != nil {
				c.pacer.OnSuccess()
			}
			return nil
		}

		if onDelta != nil && attemptSent > 0 {
			onDelta(-attemptSent)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			return c.rateLimitError(retryAfter, fmt.Sprintf("cloud139: upload part %d rate limited (HTTP 429)", part.PartNumber))
		}

		if isUploadPartURLExpired(resp.StatusCode, data) {
			return errUploadPartURLExpired
		}

		lastErr = &APIError{
			HTTPStatus: resp.StatusCode,
			Message:    fmt.Sprintf("upload part %d failed: %s", part.PartNumber, c.scrubSecrets(truncateSnippet(data, 200))),
		}
		if resp.StatusCode < 500 {
			return lastErr
		}
	}
	return lastErr
}

func (c *Client) refreshUploadURLs(ctx context.Context, fileID, uploadID string, parts []uploadPartSpec, dest map[int]string) error {
	var data uploadURLsData
	if err := c.personalPost(ctx, pathUploadURLs, map[string]any{
		"fileId":    fileID,
		"uploadId":  uploadID,
		"partInfos": parts,
		"commonAccountInfo": map[string]any{
			"account":     c.Account(),
			"accountType": 1,
		},
	}, &data); err != nil {
		return err
	}
	for _, p := range parts {
		delete(dest, p.PartNumber)
	}
	mergePartURLs(dest, data.PartInfos)
	for _, p := range parts {
		if strings.TrimSpace(dest[p.PartNumber]) == "" {
			return fmt.Errorf("cloud139: /file/getUploadUrl 未返回分片 %d 的上传地址", p.PartNumber)
		}
	}
	return nil
}

func (c *Client) uploadIsPublished(ctx context.Context, session uploadResumeState) (bool, error) {
	entry, err := c.statChildFresh(ctx, session.ParentFileID, session.UploadName)
	if errors.Is(err, provider.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, mapError(err)
	}
	return !entry.IsDir && entry.FileID == session.FileID && entry.Size == session.Size &&
		(session.Size == 0 || (entry.HashAlgo == provider.HashSHA256 && strings.EqualFold(entry.Hash, session.ContentHash))), nil
}

func (c *Client) completeUpload(ctx context.Context, session uploadResumeState) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * 500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		err := c.personalPost(ctx, pathUploadComplete, map[string]any{
			"contentHash":          session.ContentHash,
			"contentHashAlgorithm": "SHA256",
			"fileId":               session.FileID,
			"uploadId":             session.UploadID,
		}, nil)
		if err == nil {
			return nil
		}
		lastErr = err
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.isUploadSessionExpired() {
			// A successful completion consumes the session even if its response was lost.
			published, statErr := c.uploadIsPublished(ctx, session)
			if statErr != nil {
				return statErr
			}
			if published {
				return nil
			}
			return err
		}
		if errors.As(err, &apiErr) && apiErr.HTTPStatus > 0 && apiErr.HTTPStatus < 500 {
			return err
		}
		if isAuthFailure(err) || errors.Is(err, provider.ErrRateLimited) || ctx.Err() != nil {
			return err
		}
	}
	return lastErr
}

func (c *Client) resolvePartSize(size int64) int64 {
	if c.uploadPartSize > 0 {
		return c.uploadPartSize
	}
	if size > LargeFileThreshold {
		return LargePartSize
	}
	return DefaultPartSize
}

func sha256Midstate(h hash.Hash) ([]uint32, int64, error) {
	m, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return nil, 0, errors.New("sha256 hash state is not exportable")
	}
	state, err := m.MarshalBinary()
	if err != nil {
		return nil, 0, err
	}
	if len(state) < sha256MidstateLen {
		return nil, 0, fmt.Errorf("unexpected sha256 state length %d", len(state))
	}
	regs := make([]uint32, 8)
	for i := range regs {
		regs[i] = binary.BigEndian.Uint32(state[4+i*4:])
	}
	hashed := int64(binary.BigEndian.Uint64(state[len(state)-8:]))
	return regs, hashed, nil
}

// planUploadParts scans ra once to compute the full SHA-256 digest and build
// upload part descriptors. When parallel is true, it exports the 8 SHA-256
// state registers at each part boundary (partSize must be a multiple of 64).
func planUploadParts(ctx context.Context, ra io.ReaderAt, size, partSize int64, parallel bool) (string, []uploadPartSpec, error) {
	if size == 0 {
		return emptyFileSHA256, []uploadPartSpec{{
			PartNumber:      1,
			PartSize:        0,
			ParallelHashCtx: &parallelHashCtx{PartOffset: 0},
			offset:          0,
		}}, nil
	}
	if parallel && partSize%64 != 0 {
		return "", nil, fmt.Errorf("parallel upload part size %d is not a multiple of 64", partSize)
	}

	h := sha256.New()
	buf := make([]byte, 256*1024)
	partCount := int((size + partSize - 1) / partSize)
	parts := make([]uploadPartSpec, 0, partCount)

	for idx := 0; idx < partCount; idx++ {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		offset := int64(idx) * partSize
		length := min(partSize, size-offset)
		spec := uploadPartSpec{
			PartNumber: idx + 1,
			PartSize:   length,
			offset:     offset,
		}
		if parallel {
			if idx > 0 {
				regs, hashed, err := sha256Midstate(h)
				if err != nil {
					return "", nil, err
				}
				if hashed != offset {
					return "", nil, fmt.Errorf("sha256 midstate offset mismatch: got %d want %d", hashed, offset)
				}
				spec.ParallelHashCtx = &parallelHashCtx{H: regs, PartOffset: offset}
			}
		} else {
			spec.ParallelHashCtx = &parallelHashCtx{PartOffset: offset}
		}
		parts = append(parts, spec)

		sr := io.NewSectionReader(ra, offset, length)
		for {
			if err := ctx.Err(); err != nil {
				return "", nil, err
			}
			n, rerr := sr.Read(buf)
			if n > 0 {
				_, _ = h.Write(buf[:n])
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				return "", nil, rerr
			}
		}
	}

	return hex.EncodeToString(h.Sum(nil)), parts, nil
}

func mergePartURLs(dest map[int]string, items []uploadPartURL) {
	for _, item := range items {
		if item.PartNumber > 0 && strings.TrimSpace(item.UploadURL) != "" {
			dest[item.PartNumber] = strings.TrimSpace(item.UploadURL)
		}
	}
}

func pendingParts(parts []uploadPartSpec, done map[int]bool) []uploadPartSpec {
	out := make([]uploadPartSpec, 0, len(parts))
	for _, p := range parts {
		if !done[p.PartNumber] {
			out = append(out, p)
		}
	}
	return out
}

func sortedDoneParts(done map[int]bool) []int {
	out := make([]int, 0, len(done))
	for pno, ok := range done {
		if ok {
			out = append(out, pno)
		}
	}
	sort.Ints(out)
	return out
}

func isUploadPartURLExpired(status int, body []byte) bool {
	if status == http.StatusUnauthorized || status == http.StatusGone {
		return true
	}
	if status != http.StatusForbidden && status != http.StatusBadRequest {
		return false
	}
	var eosErr struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(body, &eosErr) == nil {
		switch strings.ToLower(strings.TrimSpace(eosErr.Code)) {
		case "expiredtoken", "requestexpired":
			return true
		case "accessdenied":
			if strings.Contains(strings.ToLower(eosErr.Message), "expired") {
				return true
			}
		}
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "request has expired") ||
		strings.Contains(lower, "signature expired") ||
		strings.Contains(lower, "expiredtoken") ||
		strings.Contains(lower, "requestexpired")
}

type throttledPartReader struct {
	ctx      context.Context
	r        io.Reader
	throttle func(context.Context, int) error
	onRead   func(int64)
}

func (tr *throttledPartReader) Read(p []byte) (int, error) {
	if err := tr.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := tr.r.Read(p)
	if n > 0 {
		if tr.throttle != nil {
			if tErr := tr.throttle(tr.ctx, n); tErr != nil {
				return 0, tErr
			}
		}
		if tr.onRead != nil {
			tr.onRead(int64(n))
		}
	}
	return n, err
}

const maxMemorySpoolBytes int64 = 4 << 20

type seekReaderAt struct {
	mu       sync.Mutex
	rs       io.ReadSeeker
	startPos int64
	limit    int64
}

func (s *seekReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("cloud139: negative offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	target := p
	capped := false
	if s.limit >= 0 {
		if off >= s.limit {
			return 0, io.EOF
		}
		rem := s.limit - off
		if int64(len(target)) > rem {
			target = p[:rem]
			capped = true
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.rs.Seek(s.startPos+off, io.SeekStart); err != nil {
		return 0, err
	}
	var total int
	for total < len(target) {
		n, err := s.rs.Read(target[total:])
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrUnexpectedEOF
		}
	}
	if capped {
		return total, io.EOF
	}
	return total, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func prepareUploadSource(ctx context.Context, r io.Reader, size int64) (io.ReaderAt, int64, func(), error) {
	if ra, ok := r.(io.ReaderAt); ok {
		if seeker, okS := r.(io.Seeker); okS {
			if startPos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
				if size >= 0 {
					if startPos == 0 {
						return ra, size, nil, nil
					}
					return io.NewSectionReader(ra, startPos, size), size, nil, nil
				}
				if endPos, eErr := seeker.Seek(0, io.SeekEnd); eErr == nil {
					if _, sErr := seeker.Seek(startPos, io.SeekStart); sErr != nil {
						return nil, 0, nil, sErr
					}
					actualSize := max(endPos-startPos, 0)
					if startPos == 0 {
						return ra, actualSize, nil, nil
					}
					return io.NewSectionReader(ra, startPos, actualSize), actualSize, nil, nil
				}
			}
		} else if size >= 0 {
			return ra, size, nil, nil
		}
	}

	if rs, ok := r.(io.ReadSeeker); ok {
		if startPos, err := rs.Seek(0, io.SeekCurrent); err == nil {
			actualSize := size
			canUse := actualSize >= 0
			if !canUse {
				if endPos, eErr := rs.Seek(0, io.SeekEnd); eErr == nil {
					if _, sErr := rs.Seek(startPos, io.SeekStart); sErr != nil {
						return nil, 0, nil, sErr
					}
					actualSize = max(endPos-startPos, 0)
					canUse = true
				}
			}
			if canUse {
				return &seekReaderAt{
					rs:       rs,
					startPos: startPos,
					limit:    actualSize,
				}, actualSize, nil, nil
			}
		}
	}

	src := ctxReader{ctx: ctx, r: r}
	if size <= maxMemorySpoolBytes {
		var mem bytes.Buffer
		if size > 0 {
			mem.Grow(int(size))
		}
		n, err := io.CopyN(&mem, src, maxMemorySpoolBytes+1)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, nil, err
		}
		if n <= maxMemorySpoolBytes {
			return bytes.NewReader(mem.Bytes()), n, nil, nil
		}
		return spoolReaderToTempFile(src, mem.Bytes())
	}

	return spoolReaderToTempFile(src, nil)
}

func spoolReaderToTempFile(r io.Reader, prefix []byte) (io.ReaderAt, int64, func(), error) {
	tmp, err := os.CreateTemp("", "opensync-cloud139-*")
	if err != nil {
		return nil, 0, nil, fmt.Errorf("create upload spool file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	var written int64
	if len(prefix) > 0 {
		nw, wErr := tmp.Write(prefix)
		written += int64(nw)
		if wErr != nil {
			cleanup()
			return nil, 0, nil, wErr
		}
	}
	copied, cErr := io.Copy(tmp, r)
	written += copied
	if cErr != nil {
		cleanup()
		return nil, 0, nil, cErr
	}
	return tmp, written, cleanup, nil
}

func loadResumeJSON(resumePath string, out *uploadResumeState) bool {
	if strings.TrimSpace(resumePath) == "" {
		return false
	}
	raw, err := os.ReadFile(resumePath)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

func saveResumeState(resumePath string, state uploadResumeState) {
	if strings.TrimSpace(resumePath) == "" {
		return
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return
	}
	dir := filepath.Dir(resumePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(resumePath)+".*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	_, wErr := tmp.Write(raw)
	cErr := tmp.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, resumePath); err != nil {
		_ = os.Remove(tmpName)
	}
}

func removeResumeJSON(resumePath string) {
	if strings.TrimSpace(resumePath) == "" {
		return
	}
	_ = os.Remove(resumePath)
}
