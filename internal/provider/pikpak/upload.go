package pikpak

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const maxUploadRateLimitWaits = 3

func (c *Client) uploadSinglePut(
	ctx context.Context,
	upload *ossUpload,
	data *uploadReader,
	size int64,
) error {
	var lastErr error
	transientAttempts, rateLimitWaits := 0, 0
	for {
		if err := c.pacer.Wait(ctx); err != nil {
			return err
		}
		if data.source != nil && size > 0 {
			if err := data.source.ThrottleBytes(ctx, int(size)); err != nil {
				return err
			}
		}
		bodyReader := io.NewSectionReader(data.at, 0, size)
		resp, err := upload.do(ctx, http.MethodPut, upload.objectURL(), "application/octet-stream", bodyReader, size)
		if err != nil {
			lastErr = err
			if transientAttempts < 2 && ctx.Err() == nil {
				transientAttempts++
				if sleepErr := sleepContext(ctx, provider.JitterDuration(time.Duration(transientAttempts)*400*time.Millisecond)); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return err
		}
		body, readErr := readOSSResponse(resp)
		if readErr != nil {
			return readErr
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			if retryAfter <= 0 {
				retryAfter = 5 * time.Second
			}
			c.pacer.OnRateLimit(retryAfter)
			lastErr = &provider.RateLimitError{RetryAfter: retryAfter, Message: "PikPak 单次上传被限频"}
			if rateLimitWaits >= maxUploadRateLimitWaits {
				return lastErr
			}
			rateLimitWaits++
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = ossHTTPError("PikPak 单次上传失败", resp.StatusCode, body)
			if resp.StatusCode >= 500 && transientAttempts < 2 && ctx.Err() == nil {
				transientAttempts++
				if sleepErr := sleepContext(ctx, provider.JitterDuration(time.Duration(transientAttempts)*400*time.Millisecond)); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return lastErr
		}
		if data.source != nil {
			data.source.ReportProgress(size)
		}
		c.pacer.OnSuccess()
		return nil
	}
}

func (c *Client) uploadPartWithRetry(
	ctx context.Context,
	upload *ossUpload,
	uploadID string,
	partNumber int,
	data *uploadReader,
	offset, length int64,
) (string, error) {
	var lastErr error
	transientAttempts, rateLimitWaits := 0, 0
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := c.pacer.Wait(ctx); err != nil {
			return "", err
		}
		if data.source != nil {
			if err := data.source.ThrottleBytes(ctx, int(length)); err != nil {
				return "", err
			}
		}
		section := io.NewSectionReader(data.at, offset, length)
		etag, err := upload.uploadPart(ctx, uploadID, partNumber, section, length)
		if err == nil {
			if data.source != nil {
				data.source.ReportProgress(length)
			}
			return etag, nil
		}
		lastErr = err
		if errors.Is(err, provider.ErrRateLimited) {
			if rateLimitWaits >= maxUploadRateLimitWaits {
				break
			}
			rateLimitWaits++
			continue
		}
		if transientAttempts < 2 && ctx.Err() == nil {
			transientAttempts++
			if sleepErr := sleepContext(ctx, provider.JitterDuration(time.Duration(transientAttempts)*500*time.Millisecond)); sleepErr != nil {
				return "", sleepErr
			}
			continue
		}
		break
	}
	return "", fmt.Errorf("PikPak OSS 分片 %d 上传失败: %w", partNumber, lastErr)
}

func (c *Client) uploadMultipart(
	ctx context.Context,
	upload *ossUpload,
	uploadID string,
	data *uploadReader,
	size int64,
	state *uploadResumeState,
	statePath string,
) error {
	partSize, err := c.multipartPartSize(size, state.PartSize)
	if err != nil {
		return err
	}
	state.PartSize = partSize
	totalParts := int((size + partSize - 1) / partSize)
	completed := make(map[int]string, len(state.Parts))
	for _, part := range state.Parts {
		if part.PartNumber < 1 || part.PartNumber > totalParts || strings.TrimSpace(part.ETag) == "" {
			return fmt.Errorf("%w: PikPak 断点状态包含无效分片 %d", provider.ErrRecoveryRequired, part.PartNumber)
		}
		completed[part.PartNumber] = part.ETag
	}
	if len(completed) == totalParts {
		return upload.complete(ctx, uploadID, completedParts(completed))
	}

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
		stateMu  sync.Mutex
	)
	setErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		errMu.Unlock()
	}

	workers := min(c.uploadConcurrency, max(totalParts-len(completed), 1))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for partNumber := range jobs {
				if workerCtx.Err() != nil {
					return
				}
				offset := int64(partNumber-1) * partSize
				length := min(partSize, size-offset)
				etag, err := c.uploadPartWithRetry(workerCtx, upload, uploadID, partNumber, data, offset, length)
				if err != nil {
					setErr(err)
					return
				}
				stateMu.Lock()
				state.Parts = append(state.Parts, completedPart{PartNumber: partNumber, ETag: etag})
				saveErr := saveUploadState(statePath, state)
				stateMu.Unlock()
				if saveErr != nil {
					setErr(fmt.Errorf("%w: 保存 PikPak 断点状态: %v", provider.ErrRecoveryRequired, saveErr))
					return
				}
			}
		}()
	}

	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		defer close(jobs)
		for partNumber := 1; partNumber <= totalParts; partNumber++ {
			if _, ok := completed[partNumber]; ok {
				continue
			}
			select {
			case jobs <- partNumber:
			case <-workerCtx.Done():
				return
			}
		}
	}()
	<-producerDone
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stateMu.Lock()
	parts := completedPartsFromState(state.Parts)
	stateMu.Unlock()
	if len(parts) != totalParts {
		return fmt.Errorf("%w: PikPak 分片上传未完成 (%d/%d)", provider.ErrRecoveryRequired, len(parts), totalParts)
	}
	return upload.complete(ctx, uploadID, parts)
}

func (c *Client) publishUpload(
	ctx context.Context,
	parent provider.RemoteEntry,
	uploaded provider.RemoteEntry,
	finalName string,
) (provider.RemoteEntry, error) {
	unlock := c.lockParents(parent.RelPath)
	defer unlock()
	freshCtx := provider.WithFreshMetadata(ctx)
	currentParent, err := c.resolve(freshCtx, parent.RelPath)
	if err != nil || currentParent.RemoteID != parent.RemoteID {
		if err == nil {
			err = fmt.Errorf("%w: PikPak 上传目录 %q 已变化", provider.ErrRemoteChanged, parent.RelPath)
		}
		return provider.RemoteEntry{}, err
	}
	conflict, err := c.findChild(freshCtx, parent.RemoteID, parent.RelPath, finalName)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return provider.RemoteEntry{}, err
	}
	if conflict.RemoteID != "" {
		if conflict.RemoteID == uploaded.RemoteID {
			return conflict, nil
		}
		if conflict.IsDir {
			return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 目标 %q 已存在同名目录", provider.ErrRemoteChanged, conflict.RelPath)
		}
		final, err := c.replaceInDir(freshCtx, parent, conflict, uploaded, finalName)
		if err != nil {
			return provider.RemoteEntry{}, fmt.Errorf("PikPak 覆盖 %q: %w", path.Join(parent.RelPath, finalName), err)
		}
		return final, nil
	}
	if err := c.renameChecked(freshCtx, parent, uploaded.RemoteID, finalName); err != nil {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 已上传临时文件但无法重命名为 %q: %v", provider.ErrRecoveryRequired, finalName, err)
	}
	final, err := c.findChild(freshCtx, parent.RemoteID, parent.RelPath, finalName)
	if err != nil {
		return provider.RemoteEntry{}, fmt.Errorf("%w: 无法确认 PikPak 上传目标 %q: %v", provider.ErrRecoveryRequired, finalName, err)
	}
	if final.RemoteID != uploaded.RemoteID || final.IsDir || final.Size != uploaded.Size {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 上传目标 %q 元数据不一致", provider.ErrRecoveryRequired, final.RelPath)
	}
	return final, nil
}

// Put uploads a file using PikPak rapid upload when possible, then Aliyun OSS
// multipart upload with cross-restart resume state when a resume path is supplied.
func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, _ time.Time) (provider.RemoteEntry, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if rel == "" || size < 0 {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 上传需要文件路径和已知大小", provider.ErrUnsupported)
	}
	parentRel := parentPath(rel)
	parent, err := c.Mkdir(ctx, parentRel)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	name := path.Base(rel)
	existing, err := c.findChild(ctx, parent.RemoteID, parent.RelPath, name)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return provider.RemoteEntry{}, err
	}
	if existing.IsDir {
		return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 路径 %q 已有同名目录", provider.ErrRemoteChanged, rel)
	}

	statePath := strings.TrimSpace(provider.UploadResumePathFromContext(ctx))
	state, _ := loadUploadState(statePath)
	if state != nil && (state.RemotePath != rel || state.Size != size || state.ParentPath != parentRel) {
		removeUploadState(statePath)
		state = nil
	}
	tempName := ""
	taskID := ""
	if state != nil {
		tempName = state.TempName
		taskID = state.TaskID
	}
	if tempName == "" {
		tempName = "opensync-upload-" + randomHex(8) + ".tmp"
	}
	var (
		uploaded  provider.RemoteEntry
		resumable = state != nil
	)

	data, err := c.prepareUploadReader(ctx, r, size, statePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	defer data.Close()
	gcid, err := calcGCID(ctx, data.at, size)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if state != nil && state.GCID != gcid {
		if cleanupErr := c.discardResumeState(ctx, state, statePath); cleanupErr != nil {
			return provider.RemoteEntry{}, cleanupErr
		}
		state, resumable, taskID = nil, false, ""
	}

	if state != nil {
		file, getErr := c.getFile(ctx, state.FileID)
		switch {
		case errors.Is(getErr, provider.ErrNotFound):
			removeUploadState(statePath)
			state, resumable = nil, false
		case getErr != nil:
			return provider.RemoteEntry{}, getErr
		case file.Phase == phaseComplete:
			entry, entryErr := c.entryFromFile(file, parentRel, parent.RemoteID)
			if entryErr != nil {
				return provider.RemoteEntry{}, entryErr
			}
			uploaded = entry
		case file.Phase == phaseError:
			if abortErr := c.abortUpload(ctx, state); abortErr != nil {
				return provider.RemoteEntry{}, fmt.Errorf("%w: 取消失败 PikPak OSS 上传: %v", provider.ErrRecoveryRequired, abortErr)
			}
			if cleanupErr := c.deletePendingFile(ctx, state.FileID); cleanupErr != nil {
				return provider.RemoteEntry{}, fmt.Errorf("%w: 清理失败 PikPak 上传任务: %v", provider.ErrRecoveryRequired, cleanupErr)
			}
			removeUploadState(statePath)
			state, resumable, taskID = nil, false, ""
		default:
			expiration := state.Params.Expiration.Time()
			if !expiration.IsZero() && time.Now().Add(30*time.Second).After(expiration) {
				if abortErr := c.abortUpload(ctx, state); abortErr != nil {
					return provider.RemoteEntry{}, fmt.Errorf("%w: 取消过期 PikPak OSS 上传: %v", provider.ErrRecoveryRequired, abortErr)
				}
				if cleanupErr := c.deletePendingFile(ctx, state.FileID); cleanupErr != nil {
					return provider.RemoteEntry{}, fmt.Errorf("%w: 清理过期 PikPak 上传任务: %v", provider.ErrRecoveryRequired, cleanupErr)
				}
				removeUploadState(statePath)
				state, resumable, taskID = nil, false, ""
			}
		}
	}

	useSinglePut := size == 0 || (statePath == "" && size <= c.singlePutCutoff && size <= maxSinglePutMemory)
	if uploaded.RemoteID == "" && !resumable {
		ticket, err := c.createUploadTicket(ctx, parent.RemoteID, tempName, size, gcid)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		if ticket.Task != nil {
			taskID = ticket.Task.ID
		}
		if ticket.File.Phase == phaseComplete || ticket.Resumable == nil || ticket.Resumable.Params == nil {
			entry, entryErr := c.entryFromFile(ticket.File, parentRel, parent.RemoteID)
			if entryErr != nil {
				return provider.RemoteEntry{}, entryErr
			}
			uploaded = entry
		} else {
			ossUpload, err := newOSSUpload(c, ticket.Resumable.Params)
			if err != nil {
				_ = c.deletePendingFile(context.WithoutCancel(ctx), ticket.File.ID)
				return provider.RemoteEntry{}, err
			}
			if useSinglePut {
				state = &uploadResumeState{
					Version:    uploadStateVersion,
					RemotePath: rel,
					Size:       size,
					TempName:   tempName,
					ParentPath: parentRel,
					FileID:     ticket.File.ID,
					GCID:       gcid,
					Params:     *ticket.Resumable.Params,
					TaskID:     taskID,
					Parts:      []completedPart{},
				}
				resumable = true
			} else {
				uploadID, err := ossUpload.initiate(ctx)
				if err != nil {
					_ = c.deletePendingFile(context.WithoutCancel(ctx), ticket.File.ID)
					return provider.RemoteEntry{}, err
				}
				partSize, err := c.multipartPartSize(size, 0)
				if err != nil {
					_ = ossUpload.abort(context.WithoutCancel(ctx), uploadID)
					_ = c.deletePendingFile(context.WithoutCancel(ctx), ticket.File.ID)
					return provider.RemoteEntry{}, err
				}
				state = &uploadResumeState{
					Version:    uploadStateVersion,
					RemotePath: rel,
					Size:       size,
					TempName:   tempName,
					ParentPath: parentRel,
					FileID:     ticket.File.ID,
					UploadID:   uploadID,
					PartSize:   partSize,
					GCID:       gcid,
					Params:     *ticket.Resumable.Params,
					TaskID:     taskID,
					Parts:      []completedPart{},
				}
				if statePath != "" {
					if err := saveUploadState(statePath, state); err != nil {
						_ = ossUpload.abort(context.WithoutCancel(ctx), uploadID)
						_ = c.deletePendingFile(context.WithoutCancel(ctx), ticket.File.ID)
						return provider.RemoteEntry{}, fmt.Errorf("保存 PikPak 断点状态: %w", err)
					}
				}
				resumable = true
			}
		}
	}

	if uploaded.RemoteID == "" {
		ossUpload, err := newOSSUpload(c, &state.Params)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		var uploadErr error
		if useSinglePut || state.UploadID == "" {
			uploadErr = c.uploadSinglePut(ctx, ossUpload, data, size)
		} else {
			uploadErr = c.uploadMultipart(ctx, ossUpload, state.UploadID, data, size, state, statePath)
		}
		if uploadErr != nil {
			if errors.Is(uploadErr, errOSSUploadGone) {
				cleanupErr := c.deletePendingFile(context.WithoutCancel(ctx), state.FileID)
				if cleanupErr == nil {
					removeUploadState(statePath)
				}
				return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak OSS 上传会话已失效: %v", provider.ErrRecoveryRequired, uploadErr)
			}
			if statePath == "" || isPermanentUploadError(uploadErr) {
				cleanupErr := c.deletePendingFile(context.WithoutCancel(ctx), state.FileID)
				if cleanupErr == nil {
					removeUploadState(statePath)
				} else {
					return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 上传失败且未能清理临时文件: %v", provider.ErrRecoveryRequired, errors.Join(uploadErr, cleanupErr))
				}
			}
			return provider.RemoteEntry{}, uploadErr
		}
		if taskID != "" {
			if err := c.waitTask(ctx, taskID); err != nil {
				if cleanupErr := c.deletePendingFile(context.WithoutCancel(ctx), state.FileID); cleanupErr == nil {
					removeUploadState(statePath)
				}
				return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 上传任务失败: %v", provider.ErrRecoveryRequired, err)
			}
			taskID = ""
		}
		uploaded, err = c.waitUploadedEntry(ctx, parent.RemoteID, parent.RelPath, state.FileID, tempName, size)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
	}

	if taskID != "" {
		if err := c.waitTask(ctx, taskID); err != nil {
			return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 上传任务失败: %v", provider.ErrRecoveryRequired, err)
		}
	}
	if uploaded.Size != size || uploaded.RemoteID == "" {
		fileID := uploaded.RemoteID
		if fileID == "" && state != nil {
			fileID = state.FileID
		}
		refreshed, err := c.waitUploadedEntry(ctx, parent.RemoteID, parent.RelPath, fileID, tempName, size)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		uploaded = refreshed
	}
	final, err := c.publishUpload(ctx, parent, uploaded, name)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	removeUploadState(statePath)
	return final, nil
}

func (c *Client) abortUpload(ctx context.Context, state *uploadResumeState) error {
	if state == nil || strings.TrimSpace(state.UploadID) == "" {
		return nil
	}
	upload, err := newOSSUpload(c, &state.Params)
	if err != nil {
		return err
	}
	return upload.abort(ctx, state.UploadID)
}

func (c *Client) discardResumeState(ctx context.Context, state *uploadResumeState, statePath string) error {
	if state == nil {
		return nil
	}
	if abortErr := c.abortUpload(ctx, state); abortErr != nil {
		return fmt.Errorf("%w: 取消 PikPak 旧 OSS 上传: %v", provider.ErrRecoveryRequired, abortErr)
	}
	if err := c.deletePendingFile(ctx, state.FileID); err != nil {
		return fmt.Errorf("%w: 清理 PikPak 旧上传任务: %v", provider.ErrRecoveryRequired, err)
	}
	removeUploadState(statePath)
	return nil
}

func isPermanentUploadError(err error) bool {
	return errors.Is(err, provider.ErrRemoteChanged) ||
		errors.Is(err, provider.ErrUnsupported) ||
		errors.Is(err, provider.ErrNotFound)
}
