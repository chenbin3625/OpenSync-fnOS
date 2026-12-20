package wopan

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const uploadPartSize = 8 << 20

func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, _ time.Time) (provider.RemoteEntry, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if rel == "" || size < 0 {
		return provider.RemoteEntry{}, fmt.Errorf("%w: 沃盘上传需要文件路径和已知大小", provider.ErrUnsupported)
	}
	parent, err := c.Mkdir(ctx, parentPath(rel))
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	name := path.Base(rel)
	c.session.MutationMu.RLock()
	original, err := c.findChild(ctx, parent.RemoteID, parent.RelPath, name)
	c.session.MutationMu.RUnlock()
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return provider.RemoteEntry{}, err
	}
	if original.IsDir {
		return provider.RemoteEntry{}, fmt.Errorf("%w: 沃盘路径 %q 已有同名目录", provider.ErrRemoteChanged, rel)
	}
	uploadName := temporaryName(".opensync.tmp.wopan.upload.", name)
	finalPartSent, uploadErr := c.upload(ctx, parent.RemoteID, uploadName, r, size)
	if !finalPartSent {
		return provider.RemoteEntry{}, uploadErr
	}

	c.session.MutationMu.Lock()
	defer c.session.MutationMu.Unlock()
	checkCtx, cancel := context.WithTimeout(provider.WithFreshMetadata(context.WithoutCancel(ctx)), 15*time.Second)
	defer cancel()
	c.invalidateDirCache(parent.RemoteID)
	staged, err := c.waitForUpload(checkCtx, parent.RemoteID, parent.RelPath, uploadName, size)
	if err != nil {
		if uploadErr != nil && errors.Is(err, provider.ErrNotFound) {
			return provider.RemoteEntry{}, uploadErr
		}
		return provider.RemoteEntry{}, fmt.Errorf("%w: 无法确认沃盘临时文件 %q 完成上传: %v", provider.ErrRecoveryRequired, path.Join(parent.RelPath, uploadName), errors.Join(uploadErr, err))
	}
	if err := ctx.Err(); err != nil {
		return provider.RemoteEntry{}, c.discardUpload(checkCtx, staged, err)
	}
	// The file and its parent may have changed while the data was in flight.
	freshCtx := provider.WithFreshMetadata(ctx)
	currentParent, err := c.resolve(freshCtx, parent.RelPath)
	if err != nil || currentParent.RemoteID != parent.RemoteID {
		if err == nil || errors.Is(err, provider.ErrNotFound) {
			err = fmt.Errorf("%w: 沃盘上传目录 %q 已变化", provider.ErrRemoteChanged, parent.RelPath)
		}
		return provider.RemoteEntry{}, c.discardUpload(checkCtx, staged, err)
	}
	current, err := c.findChild(freshCtx, parent.RemoteID, parent.RelPath, name)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return provider.RemoteEntry{}, c.discardUpload(checkCtx, staged, err)
	}
	if current.RemoteID != original.RemoteID || (current.RemoteID != "" && !provider.MatchesRemoteVersion(original.RemoteEntry, current.RemoteEntry)) {
		return provider.RemoteEntry{}, c.discardUpload(checkCtx, staged, fmt.Errorf("%w: 沃盘文件 %q 已变化", provider.ErrRemoteChanged, rel))
	}
	if err := c.publish(ctx, staged, current, name); err != nil {
		if !errors.Is(err, provider.ErrRecoveryRequired) {
			err = c.discardUpload(checkCtx, staged, err)
		}
		return provider.RemoteEntry{}, err
	}
	staged.Name, staged.RelPath = name, rel
	return staged.RemoteEntry, nil
}

func (c *Client) discardUpload(ctx context.Context, staged item, cause error) error {
	if err := c.deleteItem(ctx, staged); err != nil {
		return fmt.Errorf("%w: 沃盘临时文件保留在 %q: %v", provider.ErrRecoveryRequired, staged.RelPath, errors.Join(cause, err))
	}
	return cause
}

func (c *Client) waitForUpload(ctx context.Context, parentID, dir, name string, size int64) (item, error) {
	for attempt := 0; ; attempt++ {
		entry, err := c.findChild(ctx, parentID, dir, name)
		if err == nil && (entry.IsDir || entry.Size != size) {
			return item{}, fmt.Errorf("沃盘上传项 %q 大小或类型不符", entry.RelPath)
		}
		if !errors.Is(err, provider.ErrNotFound) || attempt == 2 {
			return entry, err
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 300 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return item{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *Client) uploadEndpoint(ctx context.Context) (string, error) {
	c.metadataMu.Lock()
	defer c.metadataMu.Unlock()
	if c.uploadURL != "" {
		return c.uploadURL + "/openapi/client/upload2C", nil
	}
	if c.cacheNow().Before(c.uploadFallbackUntil) {
		return defaultUploadURL + "/openapi/client/upload2C", nil
	}
	var data struct {
		URL string `json:"url"`
	}
	err := c.home(ctx, "GetZoneInfo", map[string]any{"appId": "10000001"}, &data, true)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if errors.Is(err, provider.ErrRateLimited) || errors.Is(err, provider.ErrAuthExpired) {
		return "", err
	}
	if err != nil || data.URL == "" {
		c.uploadFallbackUntil = c.cacheNow().Add(uploadFallbackTTL)
		return defaultUploadURL + "/openapi/client/upload2C", nil
	}
	u, err := transferURL(data.URL)
	if err != nil || u.Scheme != "https" || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("沃盘返回了无效的上传节点地址")
	}
	host := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(host, ".pan.wo.cn") && host != "du.smartont.net" {
		return "", errors.New("沃盘返回了无效的上传节点地址")
	}
	c.uploadURL = strings.TrimRight(u.String(), "/")
	return c.uploadURL + "/openapi/client/upload2C", nil
}

func (c *Client) upload(ctx context.Context, parentID, name string, r io.Reader, size int64) (finalPartSent bool, err error) {
	endpoint, err := c.uploadEndpoint(ctx)
	if err != nil {
		return false, err
	}
	batch := time.Now().In(wopanTimeZone).Format("20060102150405")
	var random [6]byte
	if _, err := rand.Read(random[:]); err != nil {
		return false, err
	}
	uniqueID := strconv.FormatInt(time.Now().UnixMilli(), 10) + "_" + hex.EncodeToString(random[:])
	fileInfo := map[string]any{
		"spaceType": c.spaceType, "directoryId": parentID, "batchNo": batch,
		"fileName": name, "fileSize": size, "fileType": c.classifyFile(ctx, name),
	}
	if c.familyID != "" {
		fileInfo["familyId"] = c.familyID
	}
	contentType := mime.TypeByExtension(path.Ext(name))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	// The web uploader uses 8 MiB chunks with forceChunkSize disabled.
	// A tail smaller than 8 MiB is merged into the final chunk.
	totalParts := max(size/uploadPartSize, 1)
	form := map[string]string{
		"uniqueId": uniqueID, "fileName": name, "psToken": "undefined", "fileSize": strconv.FormatInt(size, 10),
		"totalPart": strconv.FormatInt(totalParts, 10), "channel": "wocloud", "directoryId": parentID,
	}
	var source provider.UploadSource
	if uploadSource, ok := r.(provider.UploadSource); ok {
		if raw := uploadSource.UnthrottledReaderAt(); raw != nil {
			r, source = io.NewSectionReader(raw, 0, size), uploadSource
		}
	}
	buffer, release, err := provider.AcquireTransferBuffer(ctx, int(size-(totalParts-1)*uploadPartSize))
	if err != nil {
		return false, fmt.Errorf("申请沃盘上传内存: %w", err)
	}
	defer release()
	for index, remaining := int64(1), size; index <= totalParts; index++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		length := int64(uploadPartSize)
		if index == totalParts {
			length = remaining
		}
		part := buffer[:length]
		if _, err := io.ReadFull(r, part); err != nil {
			return false, fmt.Errorf("读取沃盘第 %d 片: %w", index, err)
		}
		form["partIndex"], form["partSize"] = strconv.FormatInt(index, 10), strconv.Itoa(len(part))
		if index == totalParts {
			var extra [1]byte
			if n, err := io.ReadFull(r, extra[:]); n != 0 || !errors.Is(err, io.EOF) {
				if n != 0 {
					return false, errors.New("沃盘上传数据超过声明的文件大小")
				}
				return false, err
			}
		}
		var rejectedToken string
		err := c.retry(ctx, true, func() error {
			token, err := c.session.AccessToken(ctx, rejectedToken, c.refresh)
			if err != nil {
				return err
			}
			send := func(token string) error {
				encoded, err := encryptParam(fileInfo, token[:provider.WopanMinAccessTokenLength])
				if err != nil {
					return err
				}
				form["accessToken"], form["fileInfo"] = token, encoded
				err = c.uploadPart(ctx, endpoint, name, contentType, form, part, source)
				// A rejected part did not publish the staged file. Keep checking if
				// an earlier attempt could have applied before losing its response.
				if index == totalParts && !errors.Is(err, provider.ErrRateLimited) && !errors.Is(err, provider.ErrAuthExpired) {
					finalPartSent = true
				}
				return err
			}
			if err := send(token); !errors.Is(err, provider.ErrAuthExpired) {
				return err
			}
			rejectedToken = token
			token, err = c.session.AccessToken(ctx, rejectedToken, c.refresh)
			if err != nil {
				return err
			}
			return send(token)
		})
		if err != nil {
			return finalPartSent, fmt.Errorf("沃盘上传第 %d/%d 片: %w", index, totalParts, err)
		}
		if source != nil {
			source.ReportProgress(int64(len(part)))
		}
		remaining -= int64(len(part))
	}
	return finalPartSent, nil
}

func (c *Client) uploadPart(ctx context.Context, endpoint, name, contentType string, fields map[string]string, data []byte, source provider.UploadSource) error {
	var envelope bytes.Buffer
	form := multipart.NewWriter(&envelope)
	for key, value := range fields {
		if err := form.WriteField(key, value); err != nil {
			return err
		}
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": name}))
	header.Set("Content-Type", contentType)
	if _, err := form.CreatePart(header); err != nil {
		return err
	}
	start := envelope.Len()
	if err := form.Close(); err != nil {
		return err
	}
	var part io.Reader = bytes.NewReader(data)
	if source != nil {
		part = &uploadPartReader{ctx: ctx, source: source, reader: part}
	}
	body := io.MultiReader(bytes.NewReader(envelope.Bytes()[:start]), part, bytes.NewReader(envelope.Bytes()[start:]))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return err
	}
	req.ContentLength = int64(envelope.Len() + len(data))
	c.setHeaders(req)
	req.Header.Set("Content-Type", form.FormDataContentType())
	var result struct {
		Code string `json:"code"`
	}
	retryHeader, err := c.doJSON(req, c.uploadClient, "upload2C", &result)
	if err != nil {
		return err
	}
	switch result.Code {
	case "0000":
		c.pacer.OnSuccess()
		return nil
	case "9999", "401", "invalid_token":
		return fmt.Errorf("%w: 沃盘上传令牌已失效", provider.ErrAuthExpired)
	case "429":
		return c.rateLimited("upload2C", retryHeader)
	default:
		return fmt.Errorf("沃盘 upload2C 失败 (代码 %q)", result.Code)
	}
}

type uploadPartReader struct {
	ctx    context.Context
	source provider.UploadSource
	reader io.Reader
}

func (r *uploadPartReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		if throttleErr := r.source.ThrottleBytes(r.ctx, n); throttleErr != nil {
			return 0, throttleErr
		}
	}
	return n, err
}
