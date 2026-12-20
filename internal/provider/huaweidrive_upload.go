package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	huaweiMultipartCutoff = 20 << 20
	huaweiMaxUploadSize   = 50 << 30
	huaweiMinSlice        = 256 << 10
	huaweiMaxSlice        = 64 << 20
	huaweiContentType     = "application/octet-stream"
)

type huaweiUploadTarget struct {
	ParentID string `json:"parent"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	FileID   string `json:"file_id,omitempty"`
}

type huaweiUploadSession struct {
	Target    huaweiUploadTarget `json:"target"`
	AccountID string             `json:"account"`
	Revision  int64              `json:"revision"`
	SHA256    string             `json:"sha256"`
	URL       string             `json:"url"`
	SliceSize int64              `json:"slice_size"`
}

func (b *huaweiDriveBackend) Put(ctx context.Context, remotePath string, r io.Reader, size int64, _ time.Time) (RemoteEntry, error) {
	rel, err := huaweiPath(remotePath)
	if err != nil {
		return RemoteEntry{}, err
	}
	if rel == "" || size < 0 || size > huaweiMaxUploadSize {
		return RemoteEntry{}, fmt.Errorf("%w: 华为云空间上传路径或文件大小无效", ErrUnsupported)
	}
	parentPath, name := splitRemoteParentBase(rel)
	if err := huaweiNameAvailable(name); err != nil {
		return RemoteEntry{}, err
	}
	parent, err := b.resolve(ctx, parentPath, true)
	if err != nil {
		return RemoteEntry{}, err
	}
	if !parent.isDir() {
		return RemoteEntry{}, fmt.Errorf("%w: %q 不是目录", ErrRemoteChanged, parentPath)
	}
	current, err := b.findChild(ctx, parent.ID, name)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return RemoteEntry{}, err
	}
	if current.isDir() {
		return RemoteEntry{}, fmt.Errorf("%w: %q 已存在同名目录", ErrRemoteChanged, rel)
	}
	target := huaweiUploadTarget{ParentID: parent.ID, Name: name, Size: size, FileID: current.ID}
	if size < huaweiMultipartCutoff {
		return b.putMultipart(ctx, rel, target, current.ETag, r)
	}
	return b.putResumable(ctx, rel, target, current, r)
}

func (t huaweiUploadTarget) metadata() huaweiWriteMetadata {
	mimeType := mime.TypeByExtension(filepath.Ext(t.Name))
	if mimeType == "" {
		mimeType = huaweiContentType
	}
	meta := huaweiWriteMetadata{Name: t.Name, MimeType: mimeType}
	if t.FileID == "" {
		meta.AutoRename = huaweiRejectDuplicate
		if t.ParentID != huaweiDriveRoot {
			meta.Parents = []string{t.ParentID}
		}
	}
	return meta
}

func (t huaweiUploadTarget) endpoint(base, kind string) (string, string) {
	query := huaweiFields()
	query.Set("uploadType", kind)
	if t.FileID != "" {
		return http.MethodPatch, huaweiFileURL(base, t.FileID, query)
	}
	return http.MethodPost, huaweiFileURL(base, "", query)
}

func (b *huaweiDriveBackend) putMultipart(ctx context.Context, rel string, target huaweiUploadTarget, etag string, r io.Reader) (RemoteEntry, error) {
	if target.Size == 0 && target.FileID == "" {
		// Files:create can create an empty file without a media part or multipart buffer.
		const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		var file huaweiDriveFile
		err := b.jsonRequest(ctx, http.MethodPost, huaweiFileURL(b.endpoints.api, "", huaweiFields()), target.metadata(), &file)
		if err != nil {
			return RemoteEntry{}, err
		}
		return b.finishUpload(ctx, rel, target, file, emptySHA256)
	}
	rawBuf, releaseBuf, err := AcquireTransferBuffer(ctx, int(target.Size)+4096)
	if err != nil {
		return RemoteEntry{}, fmt.Errorf("申请华为云空间上传内存: %w", err)
	}
	defer releaseBuf()
	payload := bytes.NewBuffer(rawBuf[:0])
	writer := multipart.NewWriter(payload)
	meta, err := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {huaweiJSONType}})
	if err != nil {
		return RemoteEntry{}, err
	}
	if err := json.NewEncoder(meta).Encode(target.metadata()); err != nil {
		return RemoteEntry{}, err
	}
	content, err := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {huaweiContentType}})
	if err != nil {
		return RemoteEntry{}, err
	}
	digest := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(content, digest), r, target.Size); err != nil {
		return RemoteEntry{}, fmt.Errorf("读取上传文件 %q: %w", rel, err)
	}
	if err := writer.Close(); err != nil {
		return RemoteEntry{}, err
	}
	checksum := hex.EncodeToString(digest.Sum(nil))
	method, endpoint := target.endpoint(b.endpoints.upload, "multipart")
	headers := make(http.Header)
	headers.Set("Content-Type", "multipart/related; boundary="+writer.Boundary())
	if etag != "" {
		headers.Set("If-Match", etag)
	}
	resp, err := b.request(ctx, method, endpoint, headers, payload.Bytes())
	if err != nil {
		return RemoteEntry{}, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return RemoteEntry{}, huaweiResponseError(resp)
	}
	var file huaweiDriveFile
	if err := json.NewDecoder(resp.Body).Decode(&file); err != nil {
		return RemoteEntry{}, fmt.Errorf("%w: 华为云空间未确认上传 %q: %v", ErrRecoveryRequired, rel, err)
	}
	return b.finishUpload(ctx, rel, target, file, checksum)
}

func (b *huaweiDriveBackend) finishUpload(ctx context.Context, rel string, target huaweiUploadTarget, file huaweiDriveFile, checksum string) (RemoteEntry, error) {
	if validHuaweiID(file.ID) && (file.Name == "" || file.MimeType == "" || (file.Size == nil && target.Size != 0) ||
		(file.SHA256 == "" && file.ContentHash == "" && target.Size != 0) || (len(file.Parents) == 0 && target.ParentID != huaweiDriveRoot)) {
		full, err := b.getFile(ctx, file.ID)
		if err != nil {
			return RemoteEntry{}, err
		}
		file = full
	}
	if !validHuaweiID(file.ID) || file.Name != target.Name || file.MimeType == "" || file.isDir() || file.Recycled ||
		(target.FileID != "" && file.ID != target.FileID) || len(file.Parents) > 1 ||
		(target.ParentID != huaweiDriveRoot && (len(file.Parents) != 1 || file.Parents[0] != target.ParentID)) {
		return RemoteEntry{}, fmt.Errorf("%w: 华为云空间未确认目标文件 %q", ErrRecoveryRequired, rel)
	}
	entry, err := file.entry(rel, target.ParentID)
	if err != nil {
		return RemoteEntry{}, err
	}
	if entry.Size != target.Size || (entry.Hash != "" && entry.Hash != checksum) {
		return RemoteEntry{}, fmt.Errorf("%w: 华为云空间返回的 %q 大小或 SHA-256 与源文件不符", ErrRecoveryRequired, rel)
	}
	return entry, nil
}

func (b *huaweiDriveBackend) putResumable(ctx context.Context, rel string, target huaweiUploadTarget, current huaweiDriveFile, r io.Reader) (RemoteEntry, error) {
	reader, checksum, unthrottled, cleanup, err := huaweiSeekableUpload(ctx, r, target.Size)
	if err != nil {
		return RemoteEntry{}, err
	}
	defer cleanup()
	statePath := UploadResumePathFromContext(ctx)
	session := huaweiUploadSession{Target: target, AccountID: b.accountID, Revision: b.revision, SHA256: checksum}
	var offset int64
	if statePath != "" {
		data, err := os.ReadFile(statePath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return RemoteEntry{}, err
		}
		var saved huaweiUploadSession
		if json.Unmarshal(data, &saved) == nil && saved.AccountID == session.AccountID && saved.Revision == session.Revision && saved.SHA256 == checksum &&
			saved.Target.Name == target.Name && saved.Target.ParentID == target.ParentID && saved.Target.Size == target.Size {
			if saved.Target.FileID != target.FileID {
				if saved.Target.FileID == "" && current.ID != "" {
					entry, err := current.entry(rel, target.ParentID)
					if err == nil && entry.Size == target.Size && entry.Hash == checksum {
						_ = os.Remove(statePath)
						return entry, nil
					}
				}
				return RemoteEntry{}, fmt.Errorf("%w: 华为云空间续传目标 %q 已变化", ErrRemoteChanged, rel)
			}
			session = saved
			var completed *huaweiDriveFile
			offset, completed, err = b.uploadPart(ctx, &session, statePath, "", nil)
			if err != nil {
				if !huaweiSessionExpired(err) {
					return RemoteEntry{}, err
				}
				session.URL = ""
			} else if completed != nil {
				entry, err := b.finishUpload(ctx, rel, target, *completed, checksum)
				if err == nil {
					_ = os.Remove(statePath)
				}
				return entry, err
			}
		}
	}
	if session.URL == "" {
		if err := b.startUpload(ctx, &session, statePath, current.ETag); err != nil {
			return RemoteEntry{}, err
		}
		offset = 0
	}
	uploadSrc, isUploadSrc := r.(UploadSource)
	if isUploadSrc && offset > 0 {
		if _, isSpool := r.(*cryptSpoolReader); !isSpool {
			uploadSrc.ReportProgress(offset)
		}
	}

	var buffer []byte
	var releaseBuffer func()
	defer func() {
		if releaseBuffer != nil {
			releaseBuffer()
		}
	}()
	var readOffset int64
	highWater, stalled := offset, 0
	for stalled < 3 {
		var file *huaweiDriveFile
		var next int64
		var err error
		if offset == target.Size {
			next, file, err = b.uploadPart(ctx, &session, statePath, "", nil)
		} else {
			length := min(session.SliceSize, target.Size-offset)
			if int64(cap(buffer)) < length {
				if releaseBuffer != nil {
					releaseBuffer()
					buffer, releaseBuffer = nil, nil
				}
				newBuf, release, acquireErr := AcquireTransferBuffer(ctx, int(length))
				if acquireErr != nil {
					return RemoteEntry{}, fmt.Errorf("申请华为云空间上传内存: %w", acquireErr)
				}
				buffer, releaseBuffer = newBuf, release
			}
			part := buffer[:length]
			if readOffset != offset {
				if _, err := reader.Seek(offset, io.SeekStart); err != nil {
					return RemoteEntry{}, err
				}
			}
			if _, err := io.ReadFull(reader, part); err != nil {
				return RemoteEntry{}, fmt.Errorf("读取华为云空间上传分片: %w", err)
			}
			if unthrottled && isUploadSrc {
				if err := uploadSrc.ThrottleBytes(ctx, len(part)); err != nil {
					return RemoteEntry{}, err
				}
				uploadSrc.ReportProgress(int64(len(part)))
			}
			readOffset = offset + length
			rangeHeader := fmt.Sprintf("bytes %d-%d/%d", offset, readOffset-1, target.Size)
			next, file, err = b.uploadPart(ctx, &session, statePath, rangeHeader, part)
			if err != nil && ctx.Err() == nil && !huaweiSessionExpired(err) &&
				!errors.Is(err, ErrAuthExpired) && !errors.Is(err, ErrRateLimited) && !errors.Is(err, ErrRemoteChanged) {
				// The write may have arrived. Ask the same session before resending any bytes.
				confirmed, completed, probeErr := b.uploadPart(ctx, &session, statePath, "", nil)
				if probeErr == nil {
					next, file, err = confirmed, completed, nil
				}
			}
		}
		if err != nil {
			return RemoteEntry{}, err
		}
		if file != nil {
			entry, err := b.finishUpload(ctx, rel, target, *file, checksum)
			if err == nil && statePath != "" {
				_ = os.Remove(statePath)
			}
			return entry, err
		}
		offset = next
		if next > highWater {
			highWater, stalled = next, 0
		} else {
			stalled++
			if err := sleepPacer(ctx, time.Duration(stalled)*250*time.Millisecond); err != nil {
				return RemoteEntry{}, err
			}
		}
	}
	return RemoteEntry{}, fmt.Errorf("华为云空间未确认 %q 的后续分片或上传完成", rel)
}

func huaweiSeekableUpload(ctx context.Context, r io.Reader, size int64) (io.ReadSeeker, string, bool, func(), error) {
	reader, seekable := r.(io.ReadSeeker)
	digest := sha256.New()
	source, _ := r.(io.ReaderAt)
	unthrottled := false
	if original, ok := r.(UploadSource); ok && original.UnthrottledReaderAt() != nil {
		source = original.UnthrottledReaderAt()
	}
	if source != nil {
		hashInput := io.NewSectionReader(source, 0, size)
		if _, err := io.CopyN(digest, &huaweiContextReader{ctx: ctx, r: hashInput}, size); err != nil {
			return nil, "", false, nil, err
		}
		if !seekable {
			reader = io.NewSectionReader(source, 0, size)
			unthrottled = true
		}
		return reader, hex.EncodeToString(digest.Sum(nil)), unthrottled, func() {}, nil
	}
	if seekable {
		if _, err := io.CopyN(digest, &huaweiContextReader{ctx: ctx, r: r}, size); err != nil {
			return nil, "", false, nil, err
		}
		if _, err := reader.Seek(0, io.SeekStart); err != nil {
			return nil, "", false, nil, err
		}
		return reader, hex.EncodeToString(digest.Sum(nil)), false, func() {}, nil
	}
	// rclone crypt provides a forward-only ciphertext reader.
	tmp, err := os.CreateTemp("", "opensync-huaweidrive-upload-*")
	if err != nil {
		return nil, "", false, nil, err
	}
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}
	if _, err := io.CopyN(io.MultiWriter(tmp, digest), &huaweiContextReader{ctx: ctx, r: r}, size); err != nil {
		cleanup()
		return nil, "", false, nil, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, "", false, nil, err
	}
	return tmp, hex.EncodeToString(digest.Sum(nil)), false, cleanup, nil
}

type huaweiContextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *huaweiContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func (b *huaweiDriveBackend) startUpload(ctx context.Context, session *huaweiUploadSession, statePath, etag string) error {
	method, endpoint := session.Target.endpoint(b.endpoints.upload, "resume")
	metadata := session.Target.metadata()
	headers := make(http.Header)
	headers.Set("Content-Type", huaweiJSONType)
	headers.Set("X-Upload-Content-Type", metadata.MimeType)
	headers.Set("X-Upload-Content-Length", strconv.FormatInt(session.Target.Size, 10))
	if etag != "" {
		headers.Set("If-Match", etag)
	}
	body, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	resp, err := b.request(ctx, method, endpoint, headers, body)
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return huaweiResponseError(resp)
	}
	var init struct {
		SliceSize int64 `json:"sliceSize"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&init); err != nil {
		return fmt.Errorf("读取华为云空间上传会话: %w", err)
	}
	session.URL, err = huaweiSessionURL(endpoint, resp.Header.Get("Location"))
	if err != nil {
		return err
	}
	if init.SliceSize < huaweiMinSlice || init.SliceSize > huaweiMaxSlice {
		return errors.New("华为云空间上传会话返回无效的 sliceSize")
	}
	session.SliceSize = init.SliceSize
	return saveHuaweiUpload(statePath, session)
}

func (b *huaweiDriveBackend) uploadPart(ctx context.Context, session *huaweiUploadSession, statePath, contentRange string, part []byte) (int64, *huaweiDriveFile, error) {
	endpoint, err := huaweiSessionURL(b.endpoints.upload, session.URL)
	if err != nil || session.SliceSize < huaweiMinSlice || session.SliceSize > huaweiMaxSlice {
		return 0, nil, errors.New("华为云空间续传会话记录无效")
	}
	if contentRange == "" {
		contentRange = fmt.Sprintf("bytes */%d", session.Target.Size)
	}
	headers := make(http.Header)
	headers.Set("Content-Type", huaweiContentType)
	headers.Set("Content-Range", contentRange)
	resp, err := b.request(ctx, http.MethodPut, endpoint, headers, part)
	if err != nil {
		return 0, nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode != http.StatusPermanentRedirect && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		return 0, nil, huaweiResponseError(resp)
	}
	if location := resp.Header.Get("Location"); location != "" {
		updated, err := huaweiSessionURL(endpoint, location)
		if err != nil {
			return 0, nil, err
		}
		if updated != session.URL {
			session.URL = updated
			if err := saveHuaweiUpload(statePath, session); err != nil {
				return 0, nil, err
			}
		}
	}
	var result struct {
		huaweiDriveFile
		Ranges    []string `json:"rangeList"`
		SliceSize int64    `json:"sliceSize"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil &&
		!(errors.Is(err, io.EOF) && resp.StatusCode == http.StatusPermanentRedirect) {
		return 0, nil, fmt.Errorf("读取华为云空间分片响应: %w", err)
	}
	if resp.StatusCode != http.StatusPermanentRedirect && result.ID != "" {
		return session.Target.Size, &result.huaweiDriveFile, nil
	}
	if result.SliceSize != 0 && result.SliceSize != session.SliceSize {
		if result.SliceSize < huaweiMinSlice || result.SliceSize > huaweiMaxSlice {
			return 0, nil, errors.New("华为云空间更新了无效的 sliceSize")
		}
		session.SliceSize = result.SliceSize
		if err := saveHuaweiUpload(statePath, session); err != nil {
			return 0, nil, err
		}
	}
	if result.Ranges == nil {
		if raw := resp.Header.Get("Range"); strings.HasPrefix(raw, "bytes=") {
			result.Ranges = strings.Split(strings.TrimPrefix(raw, "bytes="), ",")
		} else if resp.StatusCode != http.StatusPermanentRedirect && result.Size != nil {
			if offset, err := result.Size.Int64(); err == nil && offset >= 0 && offset <= session.Target.Size {
				return offset, nil, nil
			}
		}
	}
	offset, err := huaweiConfirmedOffset(result.Ranges, session.Target.Size)
	return offset, nil, err
}

func huaweiConfirmedOffset(ranges []string, size int64) (int64, error) {
	if ranges == nil {
		return 0, errors.New("华为云空间分片响应缺少已接收范围")
	}
	var prefix, previous int64
	for _, item := range ranges {
		startText, endText, ok := strings.Cut(strings.TrimSpace(item), "-")
		start, startErr := strconv.ParseInt(startText, 10, 64)
		end, endErr := strconv.ParseInt(endText, 10, 64)
		if !ok || startErr != nil || endErr != nil || start < previous || end < start || end >= size {
			return 0, errors.New("华为云空间分片响应的已接收范围无效")
		}
		previous = end + 1
		if start == prefix {
			prefix = previous
		}
	}
	return prefix, nil
}

func huaweiSessionURL(base, location string) (string, error) {
	origin, _ := url.Parse(base)
	parsed, err := url.Parse(location)
	if err == nil && location != "" && origin != nil {
		target := origin.ResolveReference(parsed)
		if target.Scheme == origin.Scheme && target.Host == origin.Host && target.User == nil && target.Fragment == "" {
			return target.String(), nil
		}
	}
	return "", errors.New("华为云空间返回无效的上传会话地址")
}

func huaweiSessionExpired(err error) bool {
	var apiErr *huaweiDriveError
	return errors.As(err, &apiErr) && (apiErr.status == http.StatusNotFound || apiErr.status == http.StatusGone)
}

func saveHuaweiUpload(path string, session *huaweiUploadSession) error {
	if path == "" {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".huaweidrive-resume-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	writeErr := json.NewEncoder(tmp).Encode(session)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
