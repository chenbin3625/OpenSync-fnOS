package wps

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type uploadCreateResponse struct {
	apiResult
	Method  string `json:"method"`
	URL     string `json:"url"`
	Store   string `json:"store"`
	Request struct {
		Headers  map[string]string `json:"headers"`
		FormData map[string]string `json:"formData"`
	} `json:"request"`
	Response struct {
		ExpectCode []int  `json:"expect_code"`
		ArgsETag   string `json:"args_etag"`
		ArgsKey    string `json:"args_key"`
	} `json:"response"`
}

type downloadURLResponse struct {
	apiResult
	URL         string `json:"url"`
	DownloadURL string `json:"download_url"`
}

type uploadResult struct {
	ETag      string
	Key       string
	Store     string
	SHA1      string
	CommitKey string
}

func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, _ time.Time) (provider.RemoteEntry, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if rel == "" || r == nil || size < 0 {
		return provider.RemoteEntry{}, fmt.Errorf("%w: WPS 上传需要文件路径、读取器和已知大小", provider.ErrUnsupported)
	}
	parentPath := path.Dir(rel)
	if parentPath == "." {
		parentPath = ""
	}
	parentNode, err := c.mkdirNode(ctx, parentPath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if !parentNode.IsDir || parentNode.kind == "root" {
		return provider.RemoteEntry{}, fmt.Errorf("%w: WPS 上传目标必须是账号空间内的目录", provider.ErrUnsupported)
	}
	requestedName := path.Base(rel)
	uploadName := safeName(requestedName)
	existing, findErr := c.destinationChild(ctx, parentNode, requestedName)
	if findErr == nil && existing.IsDir {
		return provider.RemoteEntry{}, fmt.Errorf("%w: WPS 路径 %q 已有同名目录", provider.ErrRemoteChanged, rel)
	}
	if findErr != nil && !errors.Is(findErr, provider.ErrNotFound) {
		return provider.RemoteEntry{}, findErr
	}

	sha1Hex, sha256Hex, body, cleanup, err := prepareUploadBody(r, size)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	defer cleanup()

	parentID := parentNode.fileID
	if parentNode.kind == "group" {
		parentID = 0
	}
	createBody := map[string]string{
		"group_id":  strconv.FormatInt(parentNode.groupID, 10),
		"name":      uploadName,
		"parent_id": strconv.FormatInt(parentID, 10),
		"sha1":      sha1Hex,
		"sha256":    sha256Hex,
		"size":      strconv.FormatInt(size, 10),
	}
	var ticket uploadCreateResponse
	if err := c.doJSON(ctx, http.MethodPut, c.driveURL("/api/v5/files/upload/create_update"), createBody, &ticket); err != nil {
		return provider.RemoteEntry{}, err
	}
	if strings.TrimSpace(ticket.URL) == "" {
		return provider.RemoteEntry{}, errors.New("WPS 上传接口未返回上传地址")
	}
	result, err := c.uploadData(ctx, ticket, uploadName, body, size, sha1Hex)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	entry, err := c.commitUpload(ctx, parentNode, uploadName, size, sha1Hex, result)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	return entry, nil
}

func prepareUploadBody(r io.Reader, size int64) (string, string, io.Reader, func(), error) {
	sha1Hasher := sha1.New()
	sha256Hasher := sha256.New()
	if size == 0 {
		return hex.EncodeToString(sha1Hasher.Sum(nil)), hex.EncodeToString(sha256Hasher.Sum(nil)), strings.NewReader(""), func() {}, nil
	}
	if source, ok := r.(provider.UploadSource); ok {
		if raw := source.UnthrottledReaderAt(); raw != nil {
			start := int64(0)
			if seeker, okS := r.(io.Seeker); okS {
				if pos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
					start = pos
				}
			}
			n, err := io.CopyN(io.MultiWriter(sha1Hasher, sha256Hasher), io.NewSectionReader(raw, start, size), size)
			if err != nil {
				return "", "", nil, func() {}, fmt.Errorf("读取 WPS 本地文件以计算哈希: %w", err)
			}
			if n != size {
				return "", "", nil, func() {}, errors.New("WPS 上传数据长度与声明大小不一致")
			}
			return hex.EncodeToString(sha1Hasher.Sum(nil)), hex.EncodeToString(sha256Hasher.Sum(nil)), r, func() {}, nil
		}
	}
	if ra, ok := r.(io.ReaderAt); ok {
		start := int64(0)
		if seeker, okS := r.(io.Seeker); okS {
			if pos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
				start = pos
			}
		}
		section := io.NewSectionReader(ra, start, size)
		n, err := io.CopyN(io.MultiWriter(sha1Hasher, sha256Hasher), section, size)
		if err != nil {
			return "", "", nil, func() {}, fmt.Errorf("读取 WPS 本地文件以计算哈希: %w", err)
		}
		if n != size {
			return "", "", nil, func() {}, errors.New("WPS 上传数据长度与声明大小不一致")
		}
		return hex.EncodeToString(sha1Hasher.Sum(nil)), hex.EncodeToString(sha256Hasher.Sum(nil)), io.NewSectionReader(ra, start, size), func() {}, nil
	}
	if rs, ok := r.(io.ReadSeeker); ok {
		if start, err := rs.Seek(0, io.SeekCurrent); err == nil {
			n, copyErr := io.CopyN(io.MultiWriter(sha1Hasher, sha256Hasher), rs, size)
			if copyErr != nil {
				return "", "", nil, func() {}, fmt.Errorf("读取 WPS 本地文件以计算哈希: %w", copyErr)
			}
			if n != size {
				return "", "", nil, func() {}, errors.New("WPS 上传数据长度与声明大小不一致")
			}
			if _, seekErr := rs.Seek(start, io.SeekStart); seekErr != nil {
				return "", "", nil, func() {}, fmt.Errorf("重置 WPS 上传读取器: %w", seekErr)
			}
			return hex.EncodeToString(sha1Hasher.Sum(nil)), hex.EncodeToString(sha256Hasher.Sum(nil)), rs, func() {}, nil
		}
	}
	tmp, err := os.CreateTemp("", "opensync-wps-upload-*")
	if err != nil {
		return "", "", nil, func() {}, fmt.Errorf("创建 WPS 上传临时文件: %w", err)
	}
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return "", "", nil, func() {}, fmt.Errorf("设置 WPS 上传临时文件权限: %w", err)
	}
	n, err := io.CopyN(io.MultiWriter(tmp, sha1Hasher, sha256Hasher), r, size)
	if err != nil {
		cleanup()
		return "", "", nil, func() {}, fmt.Errorf("缓存 WPS 上传数据: %w", err)
	}
	if n != size {
		cleanup()
		return "", "", nil, func() {}, errors.New("WPS 上传数据长度与声明大小不一致")
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return "", "", nil, func() {}, fmt.Errorf("重置 WPS 上传临时文件: %w", err)
	}
	return hex.EncodeToString(sha1Hasher.Sum(nil)), hex.EncodeToString(sha256Hasher.Sum(nil)), tmp, cleanup, nil
}

type guardedReader struct {
	mu     sync.Mutex
	r      io.Reader
	closed bool
}

func (g *guardedReader) Read(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.r == nil {
		return 0, io.ErrClosedPipe
	}
	return g.r.Read(p)
}

func (g *guardedReader) close() {
	g.mu.Lock()
	g.closed = true
	g.r = nil
	g.mu.Unlock()
}

func (c *Client) uploadData(ctx context.Context, ticket uploadCreateResponse, name string, body io.Reader, size int64, localSHA1 string) (uploadResult, error) {
	target, err := url.Parse(strings.TrimSpace(ticket.URL))
	if err != nil || target.Hostname() == "" || (target.Scheme != "https" && target.Scheme != "http") {
		return uploadResult{}, errors.New("WPS 上传地址无效")
	}
	if err := c.pacer.Wait(ctx); err != nil {
		return uploadResult{}, err
	}
	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()
	var guarded *guardedReader
	if size > 0 && body != nil {
		guarded = &guardedReader{r: body}
		// Put closes and deletes the spooled body after uploadData returns, while
		// net/http's writeLoop can briefly outlive an early non-2xx response.
		defer guarded.close()
	}
	method := strings.ToUpper(strings.TrimSpace(ticket.Method))
	if method == "" {
		method = http.MethodPut
	}
	var requestBody io.Reader
	contentType := ""
	contentLength := int64(-1)
	if method == http.MethodPost && len(ticket.Request.FormData) > 0 {
		var envelope bytes.Buffer
		writer := multipart.NewWriter(&envelope)
		for key, value := range ticket.Request.FormData {
			if err := writer.WriteField(key, value); err != nil {
				return uploadResult{}, fmt.Errorf("构造 WPS 上传表单: %w", err)
			}
		}
		if _, err := writer.CreateFormFile("file", name); err != nil {
			return uploadResult{}, fmt.Errorf("构造 WPS 上传表单: %w", err)
		}
		start := envelope.Len()
		if err := writer.Close(); err != nil {
			return uploadResult{}, fmt.Errorf("构造 WPS 上传表单: %w", err)
		}
		contentType = writer.FormDataContentType()
		if size == 0 {
			requestBody = bytes.NewReader(envelope.Bytes())
			contentLength = int64(envelope.Len())
		} else {
			requestBody = io.MultiReader(bytes.NewReader(envelope.Bytes()[:start]), guarded, bytes.NewReader(envelope.Bytes()[start:]))
			contentLength = int64(envelope.Len()) + size
		}
	} else {
		if size == 0 {
			requestBody = http.NoBody
		} else {
			requestBody = guarded
		}
		contentLength = size
	}
	req, err := http.NewRequestWithContext(reqCtx, method, target.String(), requestBody)
	if err != nil {
		return uploadResult{}, errors.New("WPS 上传请求构造失败")
	}
	for key, value := range ticket.Request.Headers {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "host", "cookie", "authorization", "content-length":
			continue
		}
		req.Header.Set(key, value)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	resp, err := c.dataClient.Do(req)
	if err != nil {
		return uploadResult{}, fmt.Errorf("WPS 上传数据: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return uploadResult{}, c.rateLimitError(resp, "WPS 对象存储限频")
	}
	if !uploadStatusOK(resp.StatusCode, ticket.Response.ExpectCode) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return uploadResult{}, fmt.Errorf("WPS 上传数据返回 HTTP %d", resp.StatusCode)
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if readErr != nil {
		return uploadResult{}, fmt.Errorf("读取 WPS 上传响应: %w", readErr)
	}

	etag := normalizeETag(respArg(ticket.Response.ArgsETag, resp, data))
	if etag == "" {
		etag = normalizeETag(resp.Header.Get("ETag"))
	}
	key := strings.TrimSpace(respArg(ticket.Response.ArgsKey, resp, data))
	if key == "" {
		key = strings.TrimSpace(resp.Header.Get("x-obs-save-key"))
	}
	serverSHA1 := ""
	var putResponse struct {
		NewFilename string `json:"newfilename"`
		SHA1        string `json:"sha1"`
		MD5         string `json:"md5"`
	}
	if err := json.Unmarshal(data, &putResponse); err == nil {
		serverSHA1 = firstNonEmpty(putResponse.NewFilename, putResponse.SHA1)
		if etag == "" {
			etag = normalizeETag(putResponse.MD5)
		}
	}
	if serverSHA1 == "" {
		if tag := extractXMLTag(string(data), "ETag"); tag != "" {
			serverSHA1 = tag
			if etag == "" {
				etag = tag
			}
		}
	}
	if serverSHA1 == "" && len(key) == 40 {
		serverSHA1 = key
	}
	if serverSHA1 == "" {
		serverSHA1 = localSHA1
	}
	if etag == "" {
		return uploadResult{}, fmt.Errorf("%w: WPS 上传完成但未返回 ETag", provider.ErrRecoveryRequired)
	}
	commitKey := ""
	if strings.TrimSpace(ticket.Response.ArgsKey) != "" {
		commitKey = key
		if commitKey == "" {
			commitKey = serverSHA1
		}
	}
	c.pacer.OnSuccess()
	return uploadResult{
		ETag:      etag,
		Key:       key,
		Store:     ticket.Store,
		SHA1:      serverSHA1,
		CommitKey: commitKey,
	}, nil
}

func uploadStatusOK(status int, expected []int) bool {
	if len(expected) == 0 {
		return status >= 200 && status < 300
	}
	for _, code := range expected {
		if status == code {
			return true
		}
	}
	return false
}

func (c *Client) commitUpload(ctx context.Context, parent node, name string, size int64, localSHA1 string, result uploadResult) (provider.RemoteEntry, error) {
	store := strings.TrimSpace(result.Store)
	if store == "" {
		store = "ks3"
	}
	parentID := parent.fileID
	if parent.kind == "group" {
		parentID = 0
	}
	sha1Value := result.SHA1
	if sha1Value == "" {
		sha1Value = localSHA1
	}
	body := map[string]any{
		"etag":     result.ETag,
		"groupid":  parent.groupID,
		"key":      result.Key,
		"name":     name,
		"parentid": parentID,
		"sha1":     sha1Value,
		"size":     size,
		"store":    store,
		"storekey": result.CommitKey,
	}
	if err := c.doJSON(ctx, http.MethodPost, c.driveURL("/api/v5/files/file"), body, nil); err != nil {
		c.invalidateDirCache(parent.groupID, parentID)
		if errors.Is(err, provider.ErrAuthExpired) || errors.Is(err, provider.ErrRateLimited) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return provider.RemoteEntry{}, err
		}
		return provider.RemoteEntry{}, fmt.Errorf("%w: WPS 上传数据已写入对象存储但提交失败: %v", provider.ErrRecoveryRequired, err)
	}
	c.invalidateDirCache(parent.groupID, parentID)
	freshCtx := provider.WithFreshMetadata(ctx)
	lookupName := displayName(name)
	for attempt := 0; attempt < 10; attempt++ {
		child, findErr := c.findChild(freshCtx, parent.groupID, parentID, parent.RelPath, lookupName)
		if findErr == nil {
			if child.IsDir || child.Size != size {
				return provider.RemoteEntry{}, fmt.Errorf("%w: WPS 提交后的条目 %q 大小或类型不符", provider.ErrRecoveryRequired, child.RelPath)
			}
			return child.RemoteEntry, nil
		}
		if !errors.Is(findErr, provider.ErrNotFound) {
			return provider.RemoteEntry{}, findErr
		}
		if err := sleepContext(ctx, recoveryRetryDelay); err != nil {
			return provider.RemoteEntry{}, err
		}
	}
	return provider.RemoteEntry{}, fmt.Errorf("%w: WPS 上传已提交但条目 %q 尚未出现", provider.ErrRecoveryRequired, path.Join(parent.RelPath, lookupName))
}

func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	rel, err := cleanPath(remotePath)
	if err != nil {
		return nil, err
	}
	item, err := c.resolve(ctx, rel)
	if err != nil {
		return nil, err
	}
	if item.IsDir {
		return nil, fmt.Errorf("%w: WPS 路径 %q 是目录", provider.ErrNotFound, rel)
	}
	if !item.canDownload {
		return nil, fmt.Errorf("%w: WPS 企业空间未授予下载权限: %s", provider.ErrUnsupported, rel)
	}
	offset = max(offset, 0)
	if item.Size > 0 && offset >= item.Size {
		return io.NopCloser(strings.NewReader("")), nil
	}
	if offset > 0 && item.Size == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	endpoint := c.driveURL(fmt.Sprintf("/api/v5/groups/%d/files/%d/download?support_checksums=sha1",
		item.groupID, item.fileID))
	var response downloadURLResponse
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &response); err != nil {
		return nil, err
	}
	downloadURL := firstNonEmpty(strings.TrimSpace(response.URL), strings.TrimSpace(response.DownloadURL))
	if downloadURL == "" {
		return nil, errors.New("WPS 下载接口未返回下载地址")
	}
	target, err := url.Parse(downloadURL)
	if err != nil || target.Hostname() == "" || (target.Scheme != "https" && target.Scheme != "http") {
		return nil, errors.New("WPS 下载地址无效")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, errors.New("WPS 下载请求构造失败")
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Referer", c.origin()+"/")
	req.Header.Set("Accept-Encoding", "identity")
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	if err := c.pacer.Wait(ctx); err != nil {
		return nil, err
	}
	resp, err := c.dataClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("WPS 下载: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if offset > 0 {
			start, ok := contentRangeStart(resp.Header.Get("Content-Range"))
			if ok && start != offset {
				resp.Body.Close()
				return nil, fmt.Errorf("WPS 下载返回了错误的区间起点 %d", start)
			}
		}
	case http.StatusOK:
		if offset > 0 {
			skipped, skipErr := io.CopyN(io.Discard, resp.Body, offset)
			if skipErr != nil {
				resp.Body.Close()
				if skipped == 0 && item.Size > 0 && offset >= item.Size {
					return io.NopCloser(strings.NewReader("")), nil
				}
				return nil, fmt.Errorf("WPS 下载跳转偏移: %w", skipErr)
			}
		}
	case http.StatusRequestedRangeNotSatisfiable:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		resp.Body.Close()
		if item.Size > 0 && offset >= item.Size {
			return io.NopCloser(strings.NewReader("")), nil
		}
		return nil, fmt.Errorf("WPS 下载不支持请求的区间")
	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		resp.Body.Close()
		return nil, fmt.Errorf("%w: WPS 下载地址已失效: %s", provider.ErrNotFound, rel)
	case http.StatusTooManyRequests:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		err := c.rateLimitError(resp, "WPS 下载地址限频")
		resp.Body.Close()
		return nil, err
	default:
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
			resp.Body.Close()
			return nil, fmt.Errorf("WPS 下载返回 HTTP %d", resp.StatusCode)
		}
	}
	var reader io.Reader = resp.Body
	if item.Size > 0 && item.Size-offset >= 0 {
		reader = io.LimitReader(resp.Body, item.Size-offset)
	}
	c.pacer.OnSuccess()
	return &readCloser{Reader: reader, Closer: resp.Body}, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func normalizeETag(raw string) string {
	value := strings.TrimSpace(raw)
	if strings.HasPrefix(value, "W/") {
		value = strings.TrimSpace(strings.TrimPrefix(value, "W/"))
	}
	return strings.Trim(value, `"`)
}

func respArg(arg string, resp *http.Response, body []byte) string {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return ""
	}
	lower := strings.ToLower(arg)
	if strings.HasPrefix(lower, "header.") {
		name := strings.TrimSpace(arg[len("header."):])
		if name == "" {
			return ""
		}
		return strings.TrimSpace(resp.Header.Get(name))
	}
	if strings.HasPrefix(lower, "body.") {
		key := strings.TrimSpace(arg[len("body."):])
		if key == "" {
			return ""
		}
		var payload map[string]any
		if json.Unmarshal(body, &payload) != nil {
			return ""
		}
		if value, ok := payload[key].(string); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func extractXMLTag(value, tag string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	open := "<" + strings.ToLower(tag) + ">"
	closeTag := "</" + strings.ToLower(tag) + ">"
	start := strings.Index(lower, open)
	if start < 0 {
		return ""
	}
	start += len(open)
	end := strings.Index(lower[start:], closeTag)
	if end < 0 {
		return ""
	}
	result := strings.TrimSpace(trimmed[start : start+end])
	result = strings.ReplaceAll(result, "&quot;", "")
	return strings.Trim(result, `"'`)
}

func contentRangeStart(raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(strings.ToLower(raw), "bytes ") {
		return 0, false
	}
	rangePart, _, ok := strings.Cut(raw[len("bytes "):], "/")
	if !ok {
		return 0, false
	}
	startRaw, _, ok := strings.Cut(rangePart, "-")
	if !ok {
		return 0, false
	}
	start, err := strconv.ParseInt(strings.TrimSpace(startRaw), 10, 64)
	return start, err == nil
}

// Compile-time support for the optional directory copier interface.
var _ provider.DirectoryCopier = (*Client)(nil)
