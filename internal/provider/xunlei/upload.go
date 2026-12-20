package xunlei

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	providers3 "github.com/chenbin3625/OpenSync-fnOS/internal/provider/s3"
)

// ComputeGCID calculates Xunlei's block-wise SHA-1 content hash for r.
func ComputeGCID(r io.ReaderAt, size int64) (string, error) {
	if size < 0 {
		return "", errors.New("迅雷云盘 GCID 计算需要已知文件大小")
	}
	blockSize := int64(0x40000)
	for size > blockSize*0x200 && blockSize < 0x200000 {
		blockSize <<= 1
	}
	outer := sha1.New()
	inner := sha1.New()
	buf := make([]byte, 32<<10)
	sumBuf := make([]byte, 0, sha1.Size)
	for offset := int64(0); offset < size; {
		n := min(blockSize, size-offset)
		inner.Reset()
		copied, err := io.CopyBuffer(inner, io.NewSectionReader(r, offset, n), buf)
		if err != nil || copied != n {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return "", fmt.Errorf("计算迅雷云盘 GCID: %w", err)
		}
		if _, err := outer.Write(inner.Sum(sumBuf[:0])); err != nil {
			return "", fmt.Errorf("计算迅雷云盘 GCID: %w", err)
		}
		offset += n
	}
	return hex.EncodeToString(outer.Sum(nil)), nil
}

func uploadReader(r io.Reader, size int64) (io.Reader, io.ReaderAt, int64, func(), error) {
	if size < 0 {
		seeker, ok := r.(io.Seeker)
		if !ok {
			return nil, nil, 0, nil, errors.New("迅雷云盘上传需要已知文件大小")
		}
		start, err := seeker.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, nil, 0, nil, err
		}
		end, err := seeker.Seek(0, io.SeekEnd)
		if err != nil {
			return nil, nil, 0, nil, err
		}
		if _, err := seeker.Seek(start, io.SeekStart); err != nil {
			return nil, nil, 0, nil, err
		}
		size = max(end-start, 0)
	}

	if source, ok := r.(provider.UploadSource); ok {
		if ra := source.UnthrottledReaderAt(); ra != nil {
			start := int64(0)
			if seeker, okS := r.(io.Seeker); okS {
				if pos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
					start = pos
				}
			}
			if start > 0 {
				return r, io.NewSectionReader(ra, start, size), size, func() {}, nil
			}
			return r, ra, size, func() {}, nil
		}
	}
	if ra, ok := r.(io.ReaderAt); ok {
		start := int64(0)
		if seeker, okS := r.(io.Seeker); okS {
			if pos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
				start = pos
			}
		}
		if start > 0 {
			section := io.NewSectionReader(ra, start, size)
			return section, section, size, func() {}, nil
		}
		return r, ra, size, func() {}, nil
	}

	tmp, err := os.CreateTemp("", "opensync-xunlei-upload-*")
	if err != nil {
		return nil, nil, 0, nil, fmt.Errorf("创建迅雷云盘上传临时文件: %w", err)
	}
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return nil, nil, 0, nil, err
	}
	n, err := io.Copy(tmp, io.LimitReader(r, size+1))
	if err != nil {
		cleanup()
		return nil, nil, 0, nil, fmt.Errorf("缓冲迅雷云盘上传数据: %w", err)
	}
	if n != size {
		cleanup()
		return nil, nil, 0, nil, fmt.Errorf("迅雷云盘上传数据大小不一致: 实际 %d，期望 %d", n, size)
	}
	// The spool is read sequentially as the upload body, so rewind it after buffering.
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, nil, 0, nil, fmt.Errorf("重置迅雷云盘上传临时文件: %w", err)
	}
	return tmp, tmp, size, cleanup, nil
}

func normalizeUploadEndpoint(raw, bucket string) (string, bool, error) {
	raw = strings.TrimSpace(raw)
	bucket = strings.TrimSpace(bucket)
	if raw == "" || bucket == "" {
		return "", false, errors.New("迅雷云盘上传响应缺少 endpoint 或 bucket")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", false, fmt.Errorf("迅雷云盘上传 endpoint 无效: %q", raw)
	}
	host := u.Host
	if strings.HasPrefix(strings.ToLower(host), strings.ToLower(bucket)+".") {
		u.Host = host[len(bucket)+1:]
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), isLocalHost(u.Hostname()), nil
}

// Put implements provider.Backend using Xunlei's resumable S3/OSS upload session.
func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	clean, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if clean == "" {
		return provider.RemoteEntry{}, errors.New("迅雷云盘上传需要非空目标路径")
	}
	if r == nil {
		return provider.RemoteEntry{}, errors.New("迅雷云盘上传 reader 不能为空")
	}
	parentPath, base := splitParentBase(clean)
	if !provider.ValidRelativePath(base) {
		return provider.RemoteEntry{}, fmt.Errorf("无效的迅雷云盘文件名: %q", base)
	}
	parent := c.rootEntry()
	if parentPath != "" {
		parent, err = c.Mkdir(ctx, parentPath)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
	}
	if !parent.IsDir {
		return provider.RemoteEntry{}, fmt.Errorf("%w: 上传目标父路径不是目录", provider.ErrNotFound)
	}

	body, ra, actualSize, cleanup, err := uploadReader(r, size)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	defer cleanup()
	if actualSize < 0 {
		return provider.RemoteEntry{}, errors.New("迅雷云盘上传文件大小无效")
	}
	gcid, err := ComputeGCID(ra, actualSize)
	if err != nil {
		return provider.RemoteEntry{}, err
	}

	// The create request may already have produced a remote entry, so clear the
	// parent listing on every exit from here on; success paths re-cache below.
	invalidated := false
	defer func() {
		if !invalidated {
			c.invalidateCache(parentPath)
		}
	}()
	var response uploadTaskResponse
	payload := map[string]any{
		"kind":        kindFile,
		"parent_id":   parent.RemoteID,
		"name":        base,
		"size":        actualSize,
		"hash":        gcid,
		"upload_type": uploadTypeResumable,
		"space":       c.space,
	}
	if err := c.do(ctx, http.MethodPost, c.apiBaseURL+"/files", nil, payload, &response, true); err != nil {
		return provider.RemoteEntry{}, mapBackendError(err)
	}

	if response.UploadType != uploadTypeResumable {
		if response.File == nil {
			return provider.RemoteEntry{}, fmt.Errorf("%w: 迅雷云盘上传响应不支持 upload_type=%q", provider.ErrUnsupported, response.UploadType)
		}
		entry := provider.RemoteEntry{
			RemoteID: "",
			ParentID: parent.RemoteID,
			Name:     base,
			RelPath:  clean,
			IsDir:    false,
			Size:     actualSize,
			ModTime:  modTime.UTC(),
		}
		if mapped, ok := c.entryFromItem(parentPath, *response.File); ok {
			entry = mapped
			entry.RelPath = clean
			entry.Size = actualSize
		} else if response.File.ID != "" {
			entry.RemoteID = response.File.ID
			if response.File.ParentID != "" {
				entry.ParentID = response.File.ParentID
			}
		}
		if entry.ModTime.IsZero() {
			entry.ModTime = modTime.UTC()
		}
		c.invalidateCache(parentPath)
		invalidated = true
		if entry.RemoteID != "" {
			c.cacheEntry(clean, entry)
		}
		return entry, nil
	}

	if response.File == nil || strings.TrimSpace(response.File.ID) == "" {
		return provider.RemoteEntry{}, fmt.Errorf("%w: 迅雷云盘直传响应缺少待确认的文件 ID", provider.ErrRecoveryRequired)
	}
	params := response.Resumable.Params
	endpoint, forcePathStyle, err := normalizeUploadEndpoint(params.Endpoint, params.Bucket)
	if err != nil {
		return provider.RemoteEntry{}, fmt.Errorf("%w: %v", provider.ErrRecoveryRequired, err)
	}
	if strings.TrimSpace(params.Key) == "" || strings.TrimSpace(params.AccessKeyID) == "" || params.AccessKeySecret == "" {
		return provider.RemoteEntry{}, fmt.Errorf("%w: 迅雷云盘上传凭据不完整", provider.ErrRecoveryRequired)
	}
	uploader, err := providers3.NewClient(providers3.Options{
		Provider:          "xunlei",
		Endpoint:          endpoint,
		Region:            "xunlei",
		Bucket:            params.Bucket,
		AccessKeyID:       params.AccessKeyID,
		SecretAccessKey:   params.AccessKeySecret,
		SessionToken:      params.SecurityToken,
		ForcePathStyle:    &forcePathStyle,
		ChunkSize:         c.uploadChunkSize,
		MinPartSize:       c.uploadMinPartSize,
		UploadConcurrency: c.uploadConcurrency,
		HTTPClient:        c.httpClient,
		Pacer:             c.pacer,
	})
	if err != nil {
		return provider.RemoteEntry{}, fmt.Errorf("%w: %v", provider.ErrRecoveryRequired, err)
	}
	if _, err := uploader.Put(ctx, params.Key, body, actualSize, modTime); err != nil {
		return provider.RemoteEntry{}, mapUploadError(err)
	}

	entry, err := c.confirmUpload(ctx, response.File.ID, parentPath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	c.invalidateCache(parentPath)
	invalidated = true
	entry.RelPath = clean
	entry.Size = actualSize
	if entry.ModTime.IsZero() {
		entry.ModTime = modTime.UTC()
	}
	c.cacheEntry(clean, entry)
	return entry, nil
}

func (c *Client) confirmUpload(ctx context.Context, fileID, parentPath string) (provider.RemoteEntry, error) {
	const attempts = 10
	for attempt := range attempts {
		item, err := c.getFile(ctx, fileID)
		if err != nil {
			return provider.RemoteEntry{}, fmt.Errorf("确认迅雷云盘上传结果: %w", err)
		}
		if item.Phase == "" || item.Phase == "PHASE_TYPE_COMPLETE" {
			entry, ok := c.entryFromItem(parentPath, item)
			if !ok || entry.RemoteID != fileID || entry.IsDir {
				return provider.RemoteEntry{}, fmt.Errorf("%w: 迅雷云盘未返回有效的已上传文件", provider.ErrRecoveryRequired)
			}
			return entry, nil
		}
		phase := strings.ToUpper(item.Phase)
		if strings.Contains(phase, "ERROR") || strings.Contains(phase, "FAIL") {
			return provider.RemoteEntry{}, fmt.Errorf("%w: 迅雷云盘上传处理失败 (%s)", provider.ErrRecoveryRequired, item.Phase)
		}
		if attempt == attempts-1 {
			break
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return provider.RemoteEntry{}, ctx.Err()
		case <-timer.C:
		}
	}
	return provider.RemoteEntry{}, fmt.Errorf("%w: 迅雷云盘上传后未能确认文件处理完成", provider.ErrRecoveryRequired)
}

func mapUploadError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *providers3.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("%w: 迅雷云盘直传凭据已过期: %v", provider.ErrRecoveryRequired, err)
		case http.StatusNotFound:
			return fmt.Errorf("%w: 迅雷云盘直传会话不存在: %v", provider.ErrRecoveryRequired, err)
		case http.StatusTooManyRequests:
			return &provider.RateLimitError{Message: err.Error()}
		}
	}
	return err
}
