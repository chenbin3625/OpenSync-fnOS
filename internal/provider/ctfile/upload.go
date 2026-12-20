package ctfile

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"strconv"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func (c *Client) Put(ctx context.Context, remote string, reader io.Reader, size int64, _ time.Time) (provider.RemoteEntry, error) {
	rel, err := remotePath(remote)
	if err != nil || rel == "" || reader == nil {
		return provider.RemoteEntry{}, errors.New("城通网盘上传需要有效的文件路径和内容")
	}
	source, size, digest, verifyDigest, progress, cleanup, err := prepareUpload(ctx, reader, size)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	defer cleanup()

	parent, err := c.Mkdir(ctx, path.Dir("/"+rel))
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	entries, err := c.list(ctx, parent.RemoteID, parent.RelPath, false)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	name := path.Base(rel)
	original := child(entries, name)
	if original.IsDir {
		return provider.RemoteEntry{}, fmt.Errorf("城通网盘路径 %q 已被目录占用", rel)
	}
	staging := ".opensync-up-" + rand.Text()
	if ext := path.Ext(name); len(ext) <= 24 {
		staging += ext
	}
	ticket, err := c.post(ctx, "/"+c.namespace+"/file/upload", map[string]any{
		"folder_id": parent.RemoteID,
		"name":      staging,
		"size":      size,
		"checksum":  fmt.Sprintf("%s-%d", digest, size),
	})
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	exists := scalar(ticket.Exists)
	reused, _ := strconv.ParseInt(exists, 10, 64)
	rapid := reused > 0 || exists == "true"
	var (
		staged         provider.RemoteEntry
		waitedEntries  []provider.RemoteEntry
	)
	if !rapid {
		uploadErr := c.uploadMultipart(ctx, ticket.UploadURL, staging, source, size, digest, verifyDigest, progress)
		if uploadErr != nil {
			uploadErr = fmt.Errorf("上传城通网盘临时文件 %q: %w", path.Join(parent.RelPath, staging), uploadErr)
			if errors.Is(uploadErr, provider.ErrRateLimited) || errors.Is(uploadErr, provider.ErrAuthExpired) {
				// A 429 or expired session rejects the request before the body is accepted;
				// do not make confirmation requests wait behind the same cooldown.
				return provider.RemoteEntry{}, uploadErr
			}
			staged, waitedEntries, err = c.waitForUpload(ctx, parent, staging)
			if err != nil {
				return provider.RemoteEntry{}, c.cleanupFailedUpload(ctx, parent, staging, uploadErr)
			}
		} else if staged, waitedEntries, err = c.waitForUpload(ctx, parent, staging); err != nil {
			return provider.RemoteEntry{}, c.cleanupFailedUpload(ctx, parent, staging, err)
		}
	} else if staged, waitedEntries, err = c.waitForUpload(ctx, parent, staging); err != nil {
		return provider.RemoteEntry{}, c.cleanupFailedUpload(ctx, parent, staging, err)
	}
	if staged.IsDir || staged.Size != size || (staged.Hash != "" && staged.Hash != digest) {
		err = fmt.Errorf("城通网盘临时文件 %q 的大小或摘要校验失败", staged.RelPath)
	} else {
		var published provider.RemoteEntry
		published, err = c.publishUpload(ctx, parent, original, staged, name, waitedEntries)
		if err == nil {
			if rapid && progress != nil {
				progress.ReportProgress(size)
			}
			published.HashAlgo, published.Hash = provider.HashMD5, digest
			return published, nil
		}
	}
	if !staged.IsDir && !errors.Is(err, provider.ErrRecoveryRequired) {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
		defer cancel()
		if cleanupErr := c.fileAction(cleanupCtx, "delete", staged.RemoteID, ""); cleanupErr != nil && !errors.Is(cleanupErr, provider.ErrNotFound) {
			err = fmt.Errorf("%w: 无法确认城通网盘临时文件 %q 已清理: %w", provider.ErrRecoveryRequired, staged.RelPath, errors.Join(err, cleanupErr))
		}
		c.cache.invalidateDir(parent.RemoteID, parent.RelPath)
	}
	return provider.RemoteEntry{}, err
}

func (c *Client) cleanupFailedUpload(ctx context.Context, parent provider.RemoteEntry, name string, cause error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	entries, err := c.listRaw(cleanupCtx, parent.RemoteID, parent.RelPath, false)
	if err != nil {
		return fmt.Errorf("%w: 无法确认城通网盘临时文件 %q 的状态: %w", provider.ErrRecoveryRequired, path.Join(parent.RelPath, name), errors.Join(cause, err))
	}
	staged := child(entries, name)
	if staged.RemoteID == "" {
		return cause
	}
	if err := c.fileAction(cleanupCtx, "delete", staged.RemoteID, ""); err != nil && !errors.Is(err, provider.ErrNotFound) {
		return fmt.Errorf("%w: 城通网盘临时文件 %q 保留在远端: %w", provider.ErrRecoveryRequired, staged.RelPath, errors.Join(cause, err))
	}
	c.cache.invalidateDir(parent.RemoteID, parent.RelPath)
	return cause
}

func (c *Client) waitForUpload(ctx context.Context, parent provider.RemoteEntry, name string) (provider.RemoteEntry, []provider.RemoteEntry, error) {
	for attempt := range 3 {
		if attempt != 0 {
			timer := time.NewTimer(time.Duration(attempt) * 250 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return provider.RemoteEntry{}, nil, ctx.Err()
			case <-timer.C:
			}
		}
		entries, err := c.listRaw(ctx, parent.RemoteID, parent.RelPath, false)
		if err != nil {
			return provider.RemoteEntry{}, nil, fmt.Errorf("确认城通网盘临时文件 %q: %w", path.Join(parent.RelPath, name), err)
		}
		if entry := child(entries, name); entry.RemoteID != "" {
			return entry, entries, nil
		}
	}
	return provider.RemoteEntry{}, nil, fmt.Errorf("%w: 城通网盘未列出已上传的临时文件 %q", provider.ErrRecoveryRequired, path.Join(parent.RelPath, name))
}

func (c *Client) publishUpload(ctx context.Context, parent, original, staged provider.RemoteEntry, name string, entries []provider.RemoteEntry) (provider.RemoteEntry, error) {
	unlock := c.lockParents(parent.RelPath)
	defer unlock()
	defer c.cache.invalidateDir(parent.RemoteID, parent.RelPath)

	currentParent, err := c.resolveDir(ctx, parent.RelPath, false)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if currentParent.RemoteID != parent.RemoteID {
		return provider.RemoteEntry{}, fmt.Errorf("%w: 目标目录 %q 已变化", provider.ErrRemoteChanged, parent.RelPath)
	}
	if len(entries) == 0 {
		entries, err = c.listRaw(ctx, parent.RemoteID, parent.RelPath, false)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
	}
	current := child(entries, name)
	if current.RemoteID != original.RemoteID || !provider.MatchesRemoteVersion(original, current) ||
		!provider.MatchesRemoteVersion(staged, child(entries, staged.Name)) {
		return provider.RemoteEntry{}, fmt.Errorf("%w: %q", provider.ErrRemoteChanged, path.Join(parent.RelPath, name))
	}
	backup := original
	if original.RemoteID != "" {
		backup.Name = ".opensync.tmp.swap.ctfile." + rand.Text() + path.Ext(staged.Name)
		backup.RelPath = path.Join(parent.RelPath, backup.Name)
		if err := c.relocate(ctx, original, parent.RemoteID, parent.RelPath, backup.Name); err != nil {
			return provider.RemoteEntry{}, err
		}
	}
	if err := c.relocate(ctx, staged, parent.RemoteID, parent.RelPath, name); err != nil {
		if backup.RemoteID != "" && !errors.Is(err, provider.ErrRecoveryRequired) {
			restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
			defer cancel()
			if restoreErr := c.relocate(restoreCtx, backup, parent.RemoteID, parent.RelPath, name); restoreErr != nil {
				return provider.RemoteEntry{}, fmt.Errorf("%w: 原文件保留在 %q: %w", provider.ErrRecoveryRequired, backup.RelPath, errors.Join(err, restoreErr))
			}
		}
		if errors.Is(err, provider.ErrRecoveryRequired) && backup.RemoteID != "" {
			return provider.RemoteEntry{}, fmt.Errorf("原文件保留在 %q: %w", backup.RelPath, err)
		}
		return provider.RemoteEntry{}, err
	}

	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	entries, err = c.listRaw(checkCtx, parent.RemoteID, parent.RelPath, false)
	published := child(entries, name)
	if err != nil || published.RemoteID != staged.RemoteID || published.Size != staged.Size ||
		(backup.RemoteID != "" && child(entries, backup.Name).RemoteID != backup.RemoteID) {
		return provider.RemoteEntry{}, fmt.Errorf("%w: 无法确认城通网盘文件 %q 发布完成（原文件备份 %q）: %v",
			provider.ErrRecoveryRequired, path.Join(parent.RelPath, name), backup.RelPath, err)
	}
	if backup.RemoteID != "" {
		if err := c.fileAction(checkCtx, "delete", backup.RemoteID, ""); err != nil && !errors.Is(err, provider.ErrNotFound) {
			return provider.RemoteEntry{}, fmt.Errorf("%w: 无法确认原文件备份 %q 已移入回收站: %w", provider.ErrRecoveryRequired, backup.RelPath, err)
		}
	}
	return published, nil
}

const maxMemorySpoolBytes int64 = 4 << 20

func prepareUpload(ctx context.Context, input io.Reader, size int64) (io.Reader, int64, string, bool, provider.UploadSource, func(), error) {
	cleanup := func() {}
	progress, _ := input.(provider.UploadSource)
	replay, _ := input.(io.ReadSeeker)
	verifyDigest := false
	if progress != nil {
		if at := progress.UnthrottledReaderAt(); at != nil && size >= 0 && size < math.MaxInt64 {
			replay = io.NewSectionReader(at, 0, size+1)
			verifyDigest = true
		} else {
			progress = nil
		}
	}
	hash := md5.New()
	var (
		start int64
		src   io.Reader = input
		sink  io.Writer = hash
	)
	if replay != nil {
		var err error
		start, err = replay.Seek(0, io.SeekCurrent)
		if err == nil {
			src = replay
			verifyDigest = true
		} else {
			replay = nil
			verifyDigest = false
		}
	}
	if replay == nil {
		limited := &transferReader{ctx: ctx, reader: input}
		var readSrc io.Reader = limited
		if size >= 0 && size < math.MaxInt64 {
			readSrc = io.LimitReader(readSrc, size+1)
		}
		if size <= maxMemorySpoolBytes {
			var mem bytes.Buffer
			if size > 0 {
				mem.Grow(int(size))
			}
			n, err := io.CopyN(io.MultiWriter(&mem, hash), readSrc, maxMemorySpoolBytes+1)
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, 0, "", false, nil, nil, err
			}
			if n <= maxMemorySpoolBytes {
				if size >= 0 && size != n {
					return nil, 0, "", false, nil, nil, fmt.Errorf("城通网盘上传源大小变化（预期 %d 字节，读到 %d 字节）", size, n)
				}
				return bytes.NewReader(mem.Bytes()), n, hex.EncodeToString(hash.Sum(nil)), false, nil, cleanup, nil
			}
			// Exceeded in-memory threshold: spill buffered prefix and remainder to a private temp file.
			file, err := os.CreateTemp("", "opensync-ctfile-upload-*")
			if err != nil {
				return nil, 0, "", false, nil, nil, err
			}
			cleanup = func() {
				_ = file.Close()
				_ = os.Remove(file.Name())
			}
			if _, err := file.Write(mem.Bytes()); err != nil {
				cleanup()
				return nil, 0, "", false, nil, nil, err
			}
			rest, err := io.Copy(io.MultiWriter(file, hash), readSrc)
			written := n + rest
			if err == nil && size >= 0 && size != written {
				err = fmt.Errorf("城通网盘上传源大小变化（预期 %d 字节，读到 %d 字节）", size, written)
			}
			if err == nil {
				_, err = file.Seek(0, io.SeekStart)
			}
			if err != nil {
				cleanup()
				return nil, 0, "", false, nil, nil, err
			}
			return file, written, hex.EncodeToString(hash.Sum(nil)), false, nil, cleanup, nil
		}
		file, err := os.CreateTemp("", "opensync-ctfile-upload-*")
		if err != nil {
			return nil, 0, "", false, nil, nil, err
		}
		cleanup = func() {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}
		replay, sink = file, io.MultiWriter(file, hash)
	}
	if size >= 0 && size < math.MaxInt64 {
		src = io.LimitReader(src, size+1)
	}
	written, err := io.Copy(sink, &transferReader{ctx: ctx, reader: src})
	if err == nil && size >= 0 && size != written {
		err = fmt.Errorf("城通网盘上传源大小变化（预期 %d 字节，读到 %d 字节）", size, written)
	}
	if err == nil {
		_, err = replay.Seek(start, io.SeekStart)
	}
	if err != nil {
		cleanup()
		return nil, 0, "", false, nil, nil, err
	}
	return replay, written, hex.EncodeToString(hash.Sum(nil)), verifyDigest, progress, cleanup, nil
}

type transferReader struct {
	ctx      context.Context
	reader   io.Reader
	progress provider.UploadSource
}

func (r *transferReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.reader.Read(p)
	if n > 0 && r.progress != nil {
		if throttleErr := r.progress.ThrottleBytes(r.ctx, n); throttleErr != nil {
			return 0, throttleErr
		}
		r.progress.ReportProgress(int64(n))
	}
	return n, err
}

// The upload transport can return an early response while it is still reading the body.
// Close stops and joins any such read before the caller checks the digest or releases the source.
type multipartBody struct {
	mu     sync.Mutex
	reader io.Reader
	cancel context.CancelFunc
}

func (b *multipartBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reader == nil {
		return 0, io.ErrClosedPipe
	}
	return b.reader.Read(p)
}

func (b *multipartBody) Close() error {
	b.cancel()
	b.mu.Lock()
	b.reader = nil
	b.mu.Unlock()
	return nil
}

func (c *Client) uploadMultipart(ctx context.Context, link, name string, source io.Reader, size int64, digest string, verifyDigest bool, progress provider.UploadSource) error {
	endpoint, err := parseHTTPURL(link)
	if err != nil {
		return err
	}
	var framing bytes.Buffer
	writer := multipart.NewWriter(&framing)
	if err := writer.WriteField("name", name); err != nil {
		return err
	}
	if err := writer.WriteField("filesize", strconv.FormatInt(size, 10)); err != nil {
		return err
	}
	if _, err := writer.CreateFormFile("file", name); err != nil {
		return err
	}
	headerLength := framing.Len()
	if err := writer.Close(); err != nil {
		return err
	}
	if size > math.MaxInt64-int64(framing.Len()) {
		return errors.New("城通网盘上传文件过大")
	}
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	content := io.Reader(&transferReader{ctx: readCtx, reader: io.LimitReader(source, size), progress: progress})
	var checksum interface {
		io.Writer
		Sum([]byte) []byte
	}
	if verifyDigest {
		h := md5.New()
		checksum = h
		content = io.TeeReader(content, h)
	}
	body := &multipartBody{
		reader: io.MultiReader(bytes.NewReader(framing.Bytes()[:headerLength]), content, bytes.NewReader(framing.Bytes()[headerLength:])),
		cancel: cancel,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), body)
	if err != nil {
		return errors.New("无法构造城通网盘上传请求")
	}
	req.ContentLength = int64(framing.Len()) + size
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("User-Agent", userAgent)
	if err := c.pacer.Wait(ctx); err != nil {
		return err
	}
	resp, err := c.postClient.Do(req)
	_ = body.Close()
	if err != nil {
		return transportError(err)
	}
	defer resp.Body.Close()
	if _, err := c.decodeResponse(resp, "上传", false); err != nil {
		return err
	}
	if verifyDigest && hex.EncodeToString(checksum.Sum(nil)) != digest {
		return errors.New("城通网盘上传期间本地内容已改变")
	}
	return nil
}
