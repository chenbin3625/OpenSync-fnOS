package aliyundrive

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	emptyFileSHA1 = "da39a3ee5e6b4b0d3255bfef95601890afd80709"
	partMaxRetry  = 3
)

type uploadResumeState struct {
	DriveID      string `json:"drive_id"`
	ParentFileID string `json:"parent_file_id"`
	FileName     string `json:"file_name"`
	OverwriteKey string `json:"overwrite_key,omitempty"`
	Size         int64  `json:"size"`
	ModTimeNs    int64  `json:"mod_time_ns"`
	PreHash      string `json:"pre_hash"`
	TailHash     string `json:"tail_hash"`
	FileID       string `json:"file_id"`
	UploadID     string `json:"upload_id"`
	PartSize     int64  `json:"part_size"`
	TotalParts   int    `json:"total_parts"`
	DoneParts    []int  `json:"done_parts"`
	Completed    bool   `json:"completed,omitempty"`
	FullSHA1     string `json:"full_sha1,omitempty"`
}

// Put implements provider.Backend by uploading r to remotePath via AliyunDrive OpenAPI:
//   - supports 0-byte files
//   - supports RapidUpload (pre_hash -> PreHashMatched -> full SHA1 + proof_code)
//   - leverages provider.UploadSource for unthrottled hashing and progress reporting
//   - supports concurrent multipart PUT with auto-scaled part size (<= 10000 parts)
//   - supports InternalUpload host rewriting and /openFile/getUploadUrl presigned URL renewal
//   - supports multipart resume via provider.UploadResumePathFromContext(ctx)
func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{}, errors.New("aliyundrive put requires a non-empty remote path")
	}
	if r == nil {
		return provider.RemoteEntry{}, errors.New("aliyundrive put reader must not be nil")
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

	driveID, err := c.ensureDriveID(ctx)
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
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

	existing, err := c.statChildFresh(ctx, parentID, fileName)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return provider.RemoteEntry{}, mapError(err)
	}
	overwrite := err == nil
	resumePath := provider.UploadResumePathFromContext(ctx)
	uploadName := fileName
	overwriteKey := ""
	var (
		preHash     string
		tailHash    string
		hashesReady bool
	)
	defer c.cache.invalidateDir(parentID, parentRel)

	if overwrite {
		if existing.IsDir || existing.FileID == "" {
			return provider.RemoteEntry{}, fmt.Errorf("aliyundrive cannot overwrite %q with a file", fileName)
		}
		overwriteKey = fmt.Sprintf("%q:%q:%d:%d:%s", clean, existing.FileID, existing.Size, existing.ModTime.UnixNano(), existing.SHA1)
		uploadName = ".opensync.tmp.upload." + randomHex(16)
		if resumePath != "" {
			var hashErr error
			preHash, tailHash, hashErr = computeResumePreTailHashes(ctx, ra, actualSize, true, true)
			if hashErr != nil {
				return provider.RemoteEntry{}, mapError(hashErr)
			}
			hashesReady = true
			var saved uploadResumeState
			if loadResumeJSON(resumePath, &saved) &&
				saved.DriveID == driveID &&
				saved.ParentFileID == parentID &&
				saved.OverwriteKey == overwriteKey &&
				saved.Size == actualSize &&
				saved.ModTimeNs == modTime.UnixNano() &&
				saved.PreHash == preHash &&
				saved.TailHash == tailHash &&
				strings.HasPrefix(saved.FileName, ".opensync.tmp.upload.") {
				if saved.Completed && saved.FileID != "" {
					staged, stErr := c.statChildFresh(ctx, parentID, saved.FileName)
					if stErr == nil && !staged.IsDir && staged.FileID == saved.FileID && staged.Size == actualSize {
						if reportProg != nil && actualSize > 0 {
							reportProg(actualSize)
						}
						stagedEntry := staged.toRemoteEntry(clean)
						if stagedEntry.Hash == "" && saved.FullSHA1 != "" {
							stagedEntry.HashAlgo = provider.HashSHA1
							stagedEntry.Hash = saved.FullSHA1
						}
						return c.publishOverwrite(ctx, driveID, parentID, clean, existing, stagedEntry, resumePath)
					}
					if stErr != nil && !errors.Is(stErr, provider.ErrNotFound) {
						return provider.RemoteEntry{}, mapError(stErr)
					}
					removeResumeJSON(resumePath)
				} else if !saved.Completed && saved.FileID != "" && saved.UploadID != "" {
					uploadName = saved.FileName
				}
			}
		}
	}

	entry, err := c.uploadFile(ctx, driveID, parentID, clean, uploadName, overwrite, overwriteKey, ra, actualSize, modTime, throttleBytes, reportProg, preHash, tailHash, hashesReady)
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	if !overwrite {
		return entry, nil
	}
	if !strings.HasPrefix(entry.Name, ".opensync.tmp.upload.") {
		return provider.RemoteEntry{}, fmt.Errorf("%w: unexpected upload name %q", provider.ErrRecoveryRequired, entry.Name)
	}
	return c.publishOverwrite(ctx, driveID, parentID, clean, existing, entry, resumePath)
}

func computeResumePreTailHashes(ctx context.Context, ra io.ReaderAt, size int64, needPre, needTail bool) (string, string, error) {
	var (
		preHash  string
		tailHash string
		err      error
	)
	if size > 0 && needPre {
		preHash, err = hashRangeSHA1(ctx, ra, 0, min(int64(1024), size))
		if err != nil {
			return "", "", fmt.Errorf("compute pre_hash: %w", err)
		}
		if needTail && size > 1024 {
			tailHash, err = hashRangeSHA1(ctx, ra, size-1024, 1024)
			if err != nil {
				return "", "", fmt.Errorf("compute tail_hash: %w", err)
			}
		}
	}
	return preHash, tailHash, nil
}

func (c *Client) uploadFile(
	ctx context.Context,
	driveID, parentID, cleanRel, fileName string,
	overwrite bool,
	overwriteKey string,
	ra io.ReaderAt,
	size int64,
	modTime time.Time,
	throttleBytes func(context.Context, int) error,
	reportProg func(doneBytes int64),
	preHash string,
	tailHash string,
	hashesReady bool,
) (provider.RemoteEntry, error) {
	resumePath := provider.UploadResumePathFromContext(ctx)

	if !hashesReady {
		var err error
		preHash, tailHash, err = computeResumePreTailHashes(ctx, ra, size, c.rapidUpload || resumePath != "", resumePath != "")
		if err != nil {
			return provider.RemoteEntry{}, err
		}
	}

	finishResume := func(completedFileID, completedSHA1 string) {
		if resumePath == "" {
			return
		}
		if overwrite {
			saveResumeJSON(resumePath, uploadResumeState{
				DriveID:      driveID,
				ParentFileID: parentID,
				FileName:     fileName,
				OverwriteKey: overwriteKey,
				Size:         size,
				ModTimeNs:    modTime.UnixNano(),
				PreHash:      preHash,
				TailHash:     tailHash,
				FileID:       completedFileID,
				Completed:    true,
				FullSHA1:     completedSHA1,
			})
			return
		}
		removeResumeJSON(resumePath)
	}

	// Attempt to resume a previously persisted multipart upload session.
	var (
		resumed    bool
		fileID     string
		uploadID   string
		partSize   int64
		totalParts int
		doneSet    = make(map[int]bool)
		partURLs   = make(map[int]partInfo)
		urlFetched time.Time
		fullSHA1   string
	)
	if resumePath != "" && size > 0 {
		var saved uploadResumeState
		if loadResumeJSON(resumePath, &saved) &&
			!saved.Completed &&
			saved.DriveID == driveID &&
			saved.ParentFileID == parentID &&
			saved.FileName == fileName &&
			saved.OverwriteKey == overwriteKey &&
			saved.Size == size &&
			saved.ModTimeNs == modTime.UnixNano() &&
			saved.PreHash == preHash &&
			saved.TailHash == tailHash &&
			saved.FileID != "" &&
			saved.UploadID != "" &&
			saved.PartSize > 0 &&
			saved.TotalParts > 0 {
			for _, pno := range saved.DoneParts {
				if pno >= 1 && pno <= saved.TotalParts {
					doneSet[pno] = true
				}
			}
			pendingNums := pendingPartNumbers(saved.TotalParts, doneSet)
			if len(pendingNums) == 0 {
				fileID = saved.FileID
				uploadID = saved.UploadID
				partSize = saved.PartSize
				totalParts = saved.TotalParts
				resumed = true
			} else {
				refreshedParts, gErr := c.getUploadURLs(ctx, driveID, saved.FileID, saved.UploadID, pendingNums)
				if gErr == nil {
					for _, p := range refreshedParts {
						partURLs[p.PartNumber] = p
					}
					fileID = saved.FileID
					uploadID = saved.UploadID
					partSize = saved.PartSize
					totalParts = saved.TotalParts
					urlFetched = time.Now()
					resumed = true
				} else {
					var apiErr *APIError
					if errors.As(gErr, &apiErr) && apiErr.isExpiredUploadSession() {
						removeResumeJSON(resumePath)
						doneSet = make(map[int]bool)
						if overwrite {
							fileName = ".opensync.tmp.upload." + randomHex(16)
						}
					} else {
						return provider.RemoteEntry{}, gErr
					}
				}
			}
		}
	}

	if !resumed {
		partSize = calcPartSize(size, c.uploadPartSize)
		if size > 0 {
			totalParts = int((size + partSize - 1) / partSize)
		} else {
			totalParts = 0
		}

		createResp, computedSHA1, err := c.createFileWithRapid(ctx, driveID, parentID, fileName, ra, size, modTime, totalParts, preHash)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		fullSHA1 = computedSHA1
		fileID = strings.TrimSpace(createResp.FileID)
		uploadID = strings.TrimSpace(createResp.UploadID)

		if createResp.RapidUpload {
			finishResume(fileID, fullSHA1)
			if reportProg != nil && size > 0 {
				reportProg(size)
			}
			hashAlgo := provider.HashNone
			if fullSHA1 != "" {
				hashAlgo = provider.HashSHA1
			}
			return provider.RemoteEntry{
				RemoteID: fileID,
				ParentID: parentID,
				Name:     fileName,
				RelPath:  cleanRel,
				IsDir:    false,
				Size:     size,
				ModTime:  modTime,
				HashAlgo: hashAlgo,
				Hash:     fullSHA1,
			}, nil
		}

		// 0-byte file handling.
		if size == 0 {
			if uploadID == "" {
				finishResume(fileID, emptyFileSHA1)
				return provider.RemoteEntry{
					RemoteID: fileID,
					ParentID: parentID,
					Name:     fileName,
					RelPath:  cleanRel,
					IsDir:    false,
					Size:     0,
					ModTime:  modTime,
					HashAlgo: provider.HashSHA1,
					Hash:     emptyFileSHA1,
				}, nil
			}
			completed, err := c.completeUpload(ctx, driveID, fileID, uploadID)
			if err != nil {
				return provider.RemoteEntry{}, err
			}
			entry := completed.toEntry(parentID)
			if entry.FileID == "" {
				entry.FileID = fileID
			}
			if entry.Name == "" {
				entry.Name = fileName
			}
			if entry.SHA1 == "" {
				entry.SHA1 = emptyFileSHA1
			}
			if entry.ModTime.IsZero() {
				entry.ModTime = modTime
			}
			finishResume(entry.FileID, entry.SHA1)
			return entry.toRemoteEntry(cleanRel), nil
		}

		for _, p := range createResp.PartInfoList {
			partURLs[p.PartNumber] = p
		}
		urlFetched = time.Now()
	}

	// Upload pending parts concurrently (or sequentially if concurrency == 1).
	pending := pendingPartNumbers(totalParts, doneSet)
	if len(pending) > 0 {
		var initialDoneBytes int64
		for pno := 1; pno <= totalParts; pno++ {
			if doneSet[pno] {
				offset := int64(pno-1) * partSize
				initialDoneBytes += min(partSize, max(size-offset, 0))
			}
		}

		var uploadedBytes atomic.Int64
		uploadedBytes.Store(initialDoneBytes)
		addProgress := func(delta int64) {
			if delta == 0 || reportProg == nil {
				return
			}
			cur := uploadedBytes.Add(delta)
			if cur < 0 {
				cur = 0
				uploadedBytes.Store(0)
			}
			reportProg(min(cur, size))
		}
		if reportProg != nil && initialDoneBytes > 0 {
			reportProg(initialDoneBytes)
		}

		var (
			stateMu   sync.Mutex
			persistMu sync.Mutex
			urlMu     sync.Mutex
			errMu     sync.Mutex
			firstErr  error
		)

		persistState := func() {
			if resumePath == "" {
				return
			}
			persistMu.Lock()
			defer persistMu.Unlock()

			stateMu.Lock()
			doneList := make([]int, 0, len(doneSet))
			for pno := range doneSet {
				doneList = append(doneList, pno)
			}
			stateMu.Unlock()
			sort.Ints(doneList)

			saveResumeJSON(resumePath, uploadResumeState{
				DriveID:      driveID,
				ParentFileID: parentID,
				FileName:     fileName,
				OverwriteKey: overwriteKey,
				Size:         size,
				ModTimeNs:    modTime.UnixNano(),
				PreHash:      preHash,
				TailHash:     tailHash,
				FileID:       fileID,
				UploadID:     uploadID,
				PartSize:     partSize,
				TotalParts:   totalParts,
				DoneParts:    doneList,
			})
		}
		persistState()

		uploadCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		getPartInfo := func(partNo int, forceRefresh bool, staleURL string) (partInfo, error) {
			urlMu.Lock()
			defer urlMu.Unlock()

			needRefresh := forceRefresh
			if !needRefresh {
				if p, ok := partURLs[partNo]; !ok || p.UploadURL == "" {
					needRefresh = true
				} else if c.uploadURLExpiry > 0 && time.Since(urlFetched) >= c.uploadURLExpiry {
					needRefresh = true
				}
			} else if staleURL != "" {
				// Another worker may have already refreshed the presigned URLs.
				if cur, ok := partURLs[partNo]; ok && cur.UploadURL != "" && cur.UploadURL != staleURL {
					return cur, nil
				}
			}

			if needRefresh {
				stateMu.Lock()
				rem := pendingPartNumbers(totalParts, doneSet)
				stateMu.Unlock()
				if len(rem) == 0 {
					rem = []int{partNo}
				}
				refreshed, err := c.getUploadURLs(uploadCtx, driveID, fileID, uploadID, rem)
				if err != nil {
					return partInfo{}, err
				}
				for _, p := range refreshed {
					partURLs[p.PartNumber] = p
				}
				urlFetched = time.Now()
			}

			p, ok := partURLs[partNo]
			if !ok || strings.TrimSpace(p.UploadURL) == "" {
				return partInfo{}, fmt.Errorf("aliyundrive missing upload_url for part %d", partNo)
			}
			return p, nil
		}

		conc := c.uploadConcurrency
		if c.pacer != nil {
			conc = c.pacer.EffectiveConcurrency(conc)
		}
		if conc > len(pending) {
			conc = len(pending)
		}
		if conc < 1 {
			conc = 1
		}

		sem := make(chan struct{}, conc)
		var wg sync.WaitGroup

	scheduleParts:
		for _, partNo := range pending {
			select {
			case sem <- struct{}{}:
			case <-uploadCtx.Done():
				break scheduleParts
			}
			if uploadCtx.Err() != nil {
				<-sem
				break
			}
			if c.pacer != nil {
				if slotErr := c.pacer.AcquireTransferSlot(uploadCtx); slotErr != nil {
					<-sem
					break scheduleParts
				}
			}
			wg.Add(1)
			go func(pno int) {
				defer wg.Done()
				defer func() {
					if c.pacer != nil {
						c.pacer.ReleaseTransferSlot()
					}
					<-sem
				}()

				offset := int64(pno-1) * partSize
				length := min(partSize, max(size-offset, 0))
				if err := c.uploadPartWithRetry(uploadCtx, pno, ra, offset, length, getPartInfo, throttleBytes, addProgress); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("aliyundrive upload part %d failed: %w", pno, err)
					}
					errMu.Unlock()
					cancel()
					return
				}

				stateMu.Lock()
				doneSet[pno] = true
				stateMu.Unlock()
				persistState()
			}(partNo)
		}
		wg.Wait()

		if firstErr != nil {
			var apiErr *APIError
			if errors.As(firstErr, &apiErr) && apiErr.isExpiredUploadSession() {
				removeResumeJSON(resumePath)
			}
			return provider.RemoteEntry{}, firstErr
		}
		if ctx.Err() != nil {
			return provider.RemoteEntry{}, ctx.Err()
		}
	}

	completed, err := c.completeUpload(ctx, driveID, fileID, uploadID)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.isExpiredUploadSession() {
			removeResumeJSON(resumePath)
		}
		return provider.RemoteEntry{}, err
	}

	if reportProg != nil {
		reportProg(size)
	}

	entry := completed.toEntry(parentID)
	if entry.FileID == "" {
		entry.FileID = fileID
	}
	if entry.Name == "" {
		entry.Name = fileName
	}
	if entry.Size == 0 && size > 0 {
		entry.Size = size
	}
	if entry.SHA1 == "" && fullSHA1 != "" {
		entry.SHA1 = fullSHA1
	}
	if entry.ModTime.IsZero() {
		entry.ModTime = modTime
	}
	finishResume(entry.FileID, entry.SHA1)
	return entry.toRemoteEntry(cleanRel), nil
}

// publishOverwrite keeps the original reachable until all parts are committed.
// Only clean up an unpublished upload if its temporary name still maps to our ID.
func (c *Client) publishOverwrite(ctx context.Context, driveID, parentID, rel string, old fileEntry, staged provider.RemoteEntry, resumePath string) (provider.RemoteEntry, error) {
	if staged.RemoteID == "" || staged.RemoteID == old.FileID {
		return provider.RemoteEntry{}, provider.ErrRemoteChanged
	}
	published := false
	defer func() {
		if !published {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			if tmp, err := c.statChildFresh(cleanup, parentID, staged.Name); err == nil && tmp.FileID == staged.RemoteID {
				if trashErr := c.trashFileByID(cleanup, staged.RemoteID); trashErr == nil {
					removeResumeJSON(resumePath)
				}
			}
		}
	}()
	current, err := c.statChildFresh(ctx, parentID, old.Name)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return provider.RemoteEntry{}, mapError(err)
	}
	if !provider.MatchesRemoteVersion(old.toRemoteEntry(rel), current.toRemoteEntry(rel)) {
		return provider.RemoteEntry{}, provider.ErrRemoteChanged
	}
	backup := ".opensync.tmp.swap.aliyundrive." + randomHex(16)
	if err := c.renameFileByID(ctx, driveID, old.FileID, backup); err != nil {
		// A failed response is ambiguous. Restore only if our first rename took effect.
		restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		saved, inspectErr := c.statChildFresh(restore, parentID, backup)
		if inspectErr == nil && saved.FileID == old.FileID {
			if rollback := c.renameFileByID(restore, driveID, old.FileID, old.Name); rollback != nil {
				return provider.RemoteEntry{}, fmt.Errorf("%w: restore %q to %q: %v", provider.ErrRecoveryRequired, backup, rel, rollback)
			}
		} else if inspectErr != nil && !errors.Is(inspectErr, provider.ErrNotFound) {
			return provider.RemoteEntry{}, fmt.Errorf("%w: verify backup %q for %q: %v", provider.ErrRecoveryRequired, backup, rel, inspectErr)
		}
		return provider.RemoteEntry{}, mapError(err)
	}
	verifyBackupCtx, verifyBackupCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer verifyBackupCancel()
	savedBackup, verifyErr := c.statChildFresh(verifyBackupCtx, parentID, backup)
	if verifyErr != nil || savedBackup.FileID != old.FileID {
		return provider.RemoteEntry{}, fmt.Errorf("%w: verify backup %q for %q failed: %v", provider.ErrRecoveryRequired, backup, rel, verifyErr)
	}

	err = c.renameFileByID(ctx, driveID, staged.RemoteID, old.Name)
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err != nil {
		// The server may have committed the rename before the response was lost.
		dest, checkErr := c.statChildFresh(finish, parentID, old.Name)
		if checkErr != nil && !errors.Is(checkErr, provider.ErrNotFound) {
			return provider.RemoteEntry{}, fmt.Errorf("%w: verify publish %q after rename error %v: %v", provider.ErrRecoveryRequired, rel, err, checkErr)
		}
		if errors.Is(checkErr, provider.ErrNotFound) || dest.FileID != staged.RemoteID {
			saved, backupErr := c.statChildFresh(finish, parentID, backup)
			if backupErr != nil || saved.FileID != old.FileID {
				return provider.RemoteEntry{}, fmt.Errorf("%w: publish %q failed (%v) and backup %q no longer matches %q: %v",
					provider.ErrRecoveryRequired, rel, err, backup, old.FileID, backupErr)
			}
			if rollback := c.renameFileByID(finish, driveID, old.FileID, old.Name); rollback != nil {
				return provider.RemoteEntry{}, fmt.Errorf("%w: publish %q: %v, restore %q: %v", provider.ErrRecoveryRequired, rel, err, backup, rollback)
			}
			return provider.RemoteEntry{}, mapError(err)
		}
	}
	published = true
	entries, err := c.listDirByIDRaw(finish, parentID)
	if err != nil {
		return provider.RemoteEntry{}, fmt.Errorf("%w: cannot verify %q, original retained as %q: %v", provider.ErrRecoveryRequired, rel, backup, err)
	}
	var (
		dest      fileEntry
		foundDest bool
		foundBack bool
	)
	for _, e := range entries {
		if e.Name == old.Name && e.FileID == staged.RemoteID {
			dest = e
			foundDest = true
		}
		if e.Name == backup && e.FileID == old.FileID {
			foundBack = true
		}
	}
	if !foundDest {
		return provider.RemoteEntry{}, fmt.Errorf("%w: cannot verify %q, original retained as %q", provider.ErrRecoveryRequired, rel, backup)
	}
	if !foundBack {
		return provider.RemoteEntry{}, fmt.Errorf("%w: backup %q for %q no longer matches %q", provider.ErrRecoveryRequired, backup, rel, old.FileID)
	}
	if err := c.trashFileByID(finish, old.FileID); err != nil {
		return provider.RemoteEntry{}, fmt.Errorf("%w: remove backup %q: %v", provider.ErrRecoveryRequired, backup, err)
	}
	removeResumeJSON(resumePath)
	return dest.toRemoteEntry(rel), nil
}

func (c *Client) createFileWithRapid(
	ctx context.Context,
	driveID, parentID, fileName string,
	ra io.ReaderAt,
	size int64,
	modTime time.Time,
	totalParts int,
	preHash string,
) (*createFileResp, string, error) {
	const isoMillis = "2006-01-02T15:04:05.000Z"
	makeBaseBody := func() map[string]any {
		body := map[string]any{
			"drive_id":          driveID,
			"parent_file_id":    parentID,
			"name":              fileName,
			"type":              "file",
			"check_name_mode":   "refuse",
			"size":              size,
			"part_info_list":    makePartInfoList(totalParts),
			"local_modified_at": modTime.UTC().Format(isoMillis),
		}
		return body
	}

	// Step 1: call /openFile/create (with pre_hash when RapidUpload is enabled and size > 0).
	body := makeBaseBody()
	useRapid := c.rapidUpload && size > 0 && preHash != ""
	if useRapid {
		body["pre_hash"] = preHash
	}

	var resp createFileResp
	err := c.doCreateFile(ctx, body, &resp)
	if err == nil {
		return &resp, "", nil
	}

	var apiErr *APIError
	if !useRapid || !errors.As(err, &apiErr) || apiErr.Code != "PreHashMatched" {
		return nil, "", err
	}

	// Step 2: PreHashMatched -> compute full SHA1 and proof_code, retry create for rapid upload.
	fullSHA1, hashErr := hashFullSHA1(ctx, ra, size)
	if hashErr != nil {
		return nil, "", fmt.Errorf("compute full sha1: %w", hashErr)
	}

	for proofAttempt := 0; proofAttempt < 2; proofAttempt++ {
		tok, tokErr := c.getAccessToken(ctx, false, "")
		if tokErr != nil {
			return nil, "", tokErr
		}
		proofCode, proofErr := calcProofCode(tok, ra, size)
		if proofErr != nil {
			return nil, "", fmt.Errorf("compute proof_code: %w", proofErr)
		}

		rapidBody := makeBaseBody()
		rapidBody["content_hash_name"] = "sha1"
		rapidBody["content_hash"] = strings.ToUpper(fullSHA1)
		rapidBody["proof_version"] = "v1"
		rapidBody["proof_code"] = proofCode

		var rapidResp createFileResp
		rapidErr := c.doCreateFile(ctx, rapidBody, &rapidResp)
		if rapidErr == nil {
			return &rapidResp, fullSHA1, nil
		}
		// If doAPI auto-refreshed the access token during the call, proof_code may have been
		// computed against the previous token; recompute once with the new token.
		if proofAttempt == 0 && c.currentAccessToken() != tok {
			continue
		}
		return nil, "", rapidErr
	}
	return nil, "", errors.New("aliyundrive rapid upload proof verification failed")
}

func (c *Client) doCreateFile(ctx context.Context, body map[string]any, out *createFileResp) error {
	err := c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/openFile/create", body, out)
	var apiErr *APIError
	if (err == nil && out.Exist && !out.RapidUpload) || (errors.As(err, &apiErr) && apiErr.isAlreadyExistsError()) {
		return provider.ErrRemoteChanged
	}
	return err
}

func (c *Client) getUploadURLs(ctx context.Context, driveID, fileID, uploadID string, partNumbers []int) ([]partInfo, error) {
	parts := make([]map[string]any, len(partNumbers))
	for i, pno := range partNumbers {
		parts[i] = map[string]any{"part_number": pno}
	}
	var resp getUploadURLResp
	if err := c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/openFile/getUploadUrl", map[string]any{
		"drive_id":       driveID,
		"file_id":        fileID,
		"upload_id":      uploadID,
		"part_info_list": parts,
	}, &resp); err != nil {
		return nil, err
	}
	return resp.PartInfoList, nil
}

func (c *Client) completeUpload(ctx context.Context, driveID, fileID, uploadID string) (*fileItem, error) {
	var item fileItem
	if err := c.doAPI(ctx, http.MethodPost, "/adrive/v1.0/openFile/complete", map[string]any{
		"drive_id":  driveID,
		"file_id":   fileID,
		"upload_id": uploadID,
	}, &item); err != nil {
		return nil, err
	}
	return &item, nil
}

func (c *Client) uploadPartWithRetry(
	ctx context.Context,
	partNo int,
	ra io.ReaderAt,
	offset, length int64,
	getPartInfo func(partNo int, forceRefresh bool, staleURL string) (partInfo, error),
	throttleBytes func(context.Context, int) error,
	addProgress func(delta int64),
) error {
	var (
		refreshedURL bool
		lastErr      error
	)
	pi, err := getPartInfo(partNo, false, "")
	if err != nil {
		return err
	}

	for attempt := 0; attempt < partMaxRetry; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		statusCode, putErr := c.uploadSinglePart(ctx, pi, ra, offset, length, throttleBytes, addProgress)
		if putErr == nil {
			return nil
		}
		lastErr = putErr

		// Presigned OSS upload URL expired -> renew via /adrive/v1.0/openFile/getUploadUrl once and retry.
		if (statusCode == http.StatusForbidden || statusCode == http.StatusUnauthorized) && !refreshedURL {
			refreshedURL = true
			newPI, refreshErr := getPartInfo(partNo, true, pi.UploadURL)
			if refreshErr != nil {
				return refreshErr
			}
			pi = newPI
			continue
		}

		// Rate limited on OSS upload endpoint.
		var rateLimitErr *provider.RateLimitError
		if errors.As(putErr, &rateLimitErr) || isRateLimitStatus(statusCode) {
			if rateLimitErr == nil {
				rateLimitErr = &provider.RateLimitError{Message: putErr.Error()}
			}
			return c.recordRateLimit(rateLimitErr)
		}

		// Retry on transient 5xx or network error.
		retryable := statusCode == 0 || statusCode == http.StatusRequestTimeout || (statusCode >= 500 && statusCode <= 511)
		if !retryable || attempt == partMaxRetry-1 {
			return lastErr
		}
		delay := provider.JitterDuration(time.Duration(250<<attempt) * time.Millisecond)
		if err := sleepContext(ctx, delay); err != nil {
			return err
		}
	}
	return lastErr
}

func (c *Client) uploadSinglePart(
	ctx context.Context,
	pi partInfo,
	ra io.ReaderAt,
	offset, length int64,
	throttleBytes func(context.Context, int) error,
	addProgress func(delta int64),
) (int, error) {
	uploadURL := rewriteUploadURL(pi.UploadURL, c.internalUpload)
	pr := &pacedUploadReader{
		ctx:           ctx,
		r:             io.NewSectionReader(ra, offset, length),
		throttleBytes: throttleBytes,
		addProgress:   addProgress,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, pr)
	if err != nil {
		return 0, err
	}
	req.ContentLength = length
	req.Header.Set("User-Agent", c.userAgent)
	if strings.TrimSpace(pi.ContentType) != "" {
		req.Header.Set("Content-Type", pi.ContentType)
	}

	if err := c.waitPacer(ctx); err != nil {
		pr.rollback()
		return 0, err
	}
	resp, err := c.streamClient.Do(req)
	if err != nil {
		pr.rollback()
		return 0, err
	}
	defer resp.Body.Close()

	// HTTP 200 OK or 409 Conflict (PartAlreadyExist on Aliyun OSS) both mean the part is stored.
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusConflict {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		if resp.StatusCode == http.StatusConflict {
			// Ensure progress reflects the full part length if OSS short-circuited with 409.
			if remaining := length - pr.sent.Load(); remaining > 0 && addProgress != nil {
				addProgress(remaining)
			}
		}
		c.recordSuccess()
		return resp.StatusCode, nil
	}

	pr.rollback()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if isRateLimitStatus(resp.StatusCode) {
		return resp.StatusCode, &provider.RateLimitError{
			RetryAfter: provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			Message:    fmt.Sprintf("upload part %d rate limited (http %d): %s", pi.PartNumber, resp.StatusCode, scrubSecrets(strings.TrimSpace(string(snippet)))),
		}
	}
	return resp.StatusCode, fmt.Errorf("upload part %d returned http %d: %s", pi.PartNumber, resp.StatusCode, scrubSecrets(strings.TrimSpace(string(snippet))))
}

// --- Pure helpers: part sizing, proof_code, SHA1, URL rewrite, resume JSON, source spooling ---

func calcPartSize(fileSize, basePartSize int64) int64 {
	if basePartSize <= 0 {
		basePartSize = DefaultPartSize
	}
	if fileSize <= 0 {
		return basePartSize
	}
	partSize := basePartSize
	if (fileSize+partSize-1)/partSize > MaxUploadParts {
		partSize = (fileSize + MaxUploadParts - 1) / MaxUploadParts
		const align = 1 << 20
		if partSize > align {
			partSize = ((partSize + align - 1) / align) * align
		}
		if partSize > MaxPartSize {
			partSize = MaxPartSize
		}
	}
	return partSize
}

func makePartInfoList(count int) []map[string]any {
	parts := make([]map[string]any, count)
	for i := 0; i < count; i++ {
		parts[i] = map[string]any{"part_number": i + 1}
	}
	return parts
}

func pendingPartNumbers(totalParts int, doneSet map[int]bool) []int {
	pending := make([]int, 0, totalParts)
	for pno := 1; pno <= totalParts; pno++ {
		if !doneSet[pno] {
			pending = append(pending, pno)
		}
	}
	return pending
}

func rewriteUploadURL(raw string, internal bool) string {
	if !internal {
		return raw
	}
	return strings.ReplaceAll(raw, internalUploadPublicHost, internalUploadInternalHost)
}

type proofRange struct {
	Start int64
	End   int64
}

func calcProofRange(accessToken string, size int64) (proofRange, error) {
	if size <= 0 {
		return proofRange{}, nil
	}
	sum := md5.Sum([]byte(accessToken))
	hexPrefix := hex.EncodeToString(sum[:])[:16]
	num, err := strconv.ParseUint(hexPrefix, 16, 64)
	if err != nil {
		return proofRange{}, err
	}
	start := int64(num % uint64(size))
	end := start + 8
	if end > size {
		end = size
	}
	return proofRange{Start: start, End: end}, nil
}

func calcProofCode(accessToken string, ra io.ReaderAt, size int64) (string, error) {
	if size <= 0 {
		return "", nil
	}
	pr, err := calcProofRange(accessToken, size)
	if err != nil {
		return "", err
	}
	length := pr.End - pr.Start
	buf := make([]byte, length)
	n, err := readAtExact(ra, buf, pr.Start)
	if err != nil {
		return "", fmt.Errorf("read proof range [%d,%d) got %d bytes: %w", pr.Start, pr.End, n, err)
	}
	return base64.StdEncoding.EncodeToString(buf), nil
}

func readAtExact(ra io.ReaderAt, buf []byte, off int64) (int, error) {
	var total int
	for total < len(buf) {
		n, err := ra.ReadAt(buf[total:], off+int64(total))
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) && total == len(buf) {
				return total, nil
			}
			return total, err
		}
		if n == 0 {
			return total, io.ErrUnexpectedEOF
		}
	}
	return total, nil
}

func hashRangeSHA1(ctx context.Context, ra io.ReaderAt, offset, length int64) (string, error) {
	h := sha1.New()
	if length <= 0 {
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	buf := make([]byte, min(length, 256<<10))
	var done int64
	for done < length {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		toRead := min(int64(len(buf)), length-done)
		n, err := ra.ReadAt(buf[:toRead], offset+done)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			done += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) && done == length {
				break
			}
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashFullSHA1(ctx context.Context, ra io.ReaderAt, size int64) (string, error) {
	return hashRangeSHA1(ctx, ra, 0, size)
}

type pacedUploadReader struct {
	ctx           context.Context
	r             io.Reader
	throttleBytes func(context.Context, int) error
	addProgress   func(delta int64)
	sent          atomic.Int64
}

func (p *pacedUploadReader) Read(buf []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	if len(buf) > 64<<10 {
		buf = buf[:64<<10]
	}
	n, err := p.r.Read(buf)
	if n > 0 {
		if p.throttleBytes != nil {
			if tErr := p.throttleBytes(p.ctx, n); tErr != nil {
				return n, tErr
			}
		}
		p.sent.Add(int64(n))
		if p.addProgress != nil {
			p.addProgress(int64(n))
		}
	}
	return n, err
}

func (p *pacedUploadReader) rollback() {
	if sent := p.sent.Swap(0); sent > 0 && p.addProgress != nil {
		p.addProgress(-sent)
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func loadResumeJSON(filePath string, out any) bool {
	if strings.TrimSpace(filePath) == "" {
		return false
	}
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

func saveResumeJSON(filePath string, val any) {
	if strings.TrimSpace(filePath) == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0o700); err != nil {
		return
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(filePath), "."+filepath.Base(filePath)+".*")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, wErr := tmp.Write(raw)
	cErr := tmp.Close()
	if wErr == nil && cErr == nil {
		_ = os.Rename(tmp.Name(), filePath)
	}
}

func removeResumeJSON(filePath string) {
	if strings.TrimSpace(filePath) != "" {
		_ = os.Remove(filePath)
	}
}

// --- Zero-spill upload source adapters ---

type seekReaderAt struct {
	mu       sync.Mutex
	rs       io.ReadSeeker
	startPos int64
	limit    int64
}

func (s *seekReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("aliyundrive: negative offset")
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

func prepareUploadSource(ctx context.Context, r io.Reader, declaredSize int64) (io.ReaderAt, int64, func(), error) {
	// 1. Direct io.ReaderAt fast path (*os.File, *bytes.Reader, etc.).
	if ra, ok := r.(io.ReaderAt); ok {
		if seeker, okS := r.(io.Seeker); okS {
			if startPos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
				if declaredSize >= 0 {
					if startPos == 0 {
						return ra, declaredSize, nil, nil
					}
					return io.NewSectionReader(ra, startPos, declaredSize), declaredSize, nil, nil
				}
				if endPos, err := seeker.Seek(0, io.SeekEnd); err == nil {
					if _, err := seeker.Seek(startPos, io.SeekStart); err != nil {
						return nil, 0, nil, err
					}
					actualSize := max(endPos-startPos, 0)
					if startPos == 0 {
						return ra, actualSize, nil, nil
					}
					return io.NewSectionReader(ra, startPos, actualSize), actualSize, nil, nil
				}
			}
		} else if declaredSize >= 0 {
			return ra, declaredSize, nil, nil
		}
	}

	// 2. io.ReadSeeker zero-spill adapter.
	if rs, ok := r.(io.ReadSeeker); ok {
		if startPos, err := rs.Seek(0, io.SeekCurrent); err == nil {
			actualSize := declaredSize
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

	// 3. Non-seekable stream: buffer small streams in memory, spool larger streams to temp file.
	src := ctxReader{ctx: ctx, r: r}
	if declaredSize > maxMemorySpoolBytes {
		return spoolReaderToTempFile(src, nil, declaredSize)
	}

	var mem bytes.Buffer
	if declaredSize > 0 && declaredSize <= maxMemorySpoolBytes {
		mem.Grow(int(declaredSize))
	}
	n, err := io.CopyN(&mem, src, maxMemorySpoolBytes+1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, 0, nil, fmt.Errorf("buffer upload stream: %w", err)
	}
	if n <= maxMemorySpoolBytes {
		if declaredSize >= 0 && n != declaredSize {
			return nil, 0, nil, fmt.Errorf("upload stream size mismatch: declared %d, read %d", declaredSize, n)
		}
		return bytes.NewReader(mem.Bytes()), n, nil, nil
	}

	return spoolReaderToTempFile(src, mem.Bytes(), declaredSize)
}

func spoolReaderToTempFile(r io.Reader, prefix []byte, declaredSize int64) (io.ReaderAt, int64, func(), error) {
	tmp, err := os.CreateTemp("", "opensync-aliyundrive-upload-*")
	if err != nil {
		return nil, 0, nil, fmt.Errorf("create upload temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	var total int64
	if len(prefix) > 0 {
		nw, wErr := tmp.Write(prefix)
		if wErr != nil {
			cleanup()
			return nil, 0, nil, fmt.Errorf("write upload temp file: %w", wErr)
		}
		total += int64(nw)
	}
	copied, cErr := io.Copy(tmp, r)
	if cErr != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("spool upload stream: %w", cErr)
	}
	total += copied
	if declaredSize >= 0 && total != declaredSize {
		cleanup()
		return nil, 0, nil, fmt.Errorf("upload stream size mismatch: declared %d, read %d", declaredSize, total)
	}
	return tmp, total, cleanup, nil
}
