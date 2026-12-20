package guangyapan

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/oklog/ulid/v2"
)

const (
	minUploadPartSize        = int64(1 << 20)
	maxUploadParts           = int64(10000)
	defaultUploadConcurrency = 3
	maxUploadConcurrency     = 8
	uploadTaskTimeout        = 10 * time.Minute
	uploadHiddenPrefix       = ".opensync-old-"
	maxUploadTempNameLen     = 240
)

var uploadTaskPollInterval = time.Second

// ossUploader uploads an object to the temporary OSS location returned by the
// GuangYaPan upload-token API. Tests inject a fake implementation.
type ossUploader interface {
	Upload(
		ctx context.Context,
		creds ossCredentials,
		objectPath string,
		r io.ReaderAt,
		size, partSize int64,
		concurrency int,
		beforePart func(context.Context, int) error,
		progress func(int64),
	) error
}

type ossCredentials struct {
	BucketName      string
	Endpoint        string
	ObjectPath      string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

type uploadTokenData struct {
	TaskID          string `json:"taskId"`
	FileID          string `json:"fileId"`
	ObjectPath      string `json:"objectPath"`
	BucketName      string `json:"bucketName"`
	EndPoint        string `json:"endPoint"`
	FullEndPoint    string `json:"fullEndPoint"`
	AccessKeyID     string `json:"accessKeyID"`
	SecretAccessKey string `json:"secretAccessKey"`
	SessionToken    string `json:"sessionToken"`
	Creds           struct {
		AccessKeyID     string `json:"accessKeyID"`
		SecretAccessKey string `json:"secretAccessKey"`
		SessionToken    string `json:"sessionToken"`
	} `json:"creds"`
}

type uploadTaskInfoData struct {
	FileID string `json:"fileId"`
}

type uploadPayload struct {
	reader         io.ReaderAt
	size           int64
	throttleBytes  func(context.Context, int) error
	reportProgress func(int64)
	cleanup        func()
}

// Put implements provider.Backend for GuangYaPan uploads. Existing files are
// staged under a hidden name so a failed upload can be rolled back atomically.
func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, _ time.Time) (entry provider.RemoteEntry, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		return provider.RemoteEntry{}, errors.New("光鸭云盘上传 reader 不能为空")
	}
	clean, err := cleanPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if clean == "" {
		return provider.RemoteEntry{}, errors.New("光鸭云盘上传需要非空目标路径")
	}
	parentPath, fileName := splitParentBase(clean)
	if !validObjectName(fileName) {
		return provider.RemoteEntry{}, fmt.Errorf("无效的光鸭云盘文件名: %q", fileName)
	}

	parent, err := c.makeDirPath(ctx, parentPath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if !parent.IsDir {
		return provider.RemoteEntry{}, fmt.Errorf("%w: 上传目标父路径不是目录", provider.ErrNotFound)
	}

	existing, found, err := c.findChild(ctx, parent.RemoteID, parentPath, fileName, provider.FreshMetadataRequired(ctx))
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if found && existing.IsDir {
		return provider.RemoteEntry{}, fmt.Errorf("光鸭云盘不允许用文件覆盖同名目录 %q", clean)
	}

	var backup *provider.RemoteEntry
	if found {
		tempName := hiddenUploadTempName()
		if err := c.renameObject(ctx, existing, tempName); err != nil {
			return provider.RemoteEntry{}, fmt.Errorf("暂存光鸭云盘同名文件 %q 失败: %w", clean, err)
		}
		staged := existing
		staged.Name = tempName
		staged.RelPath = joinRelPath(parentPath, tempName)
		backup = &staged
	}

	published := false
	if backup != nil {
		defer func() {
			if published {
				return
			}
			restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if restoreErr := c.restoreUploadBackup(restoreCtx, *backup, parent.RemoteID, parentPath, fileName); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("恢复光鸭云盘旧文件 %q 失败: %w", clean, restoreErr))
			}
		}()
	}

	payload, err := prepareUploadPayload(ctx, r, size)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if payload.cleanup != nil {
		defer payload.cleanup()
	}

	md5sum, err := computeUploadMD5(ctx, payload.reader, payload.size)
	if err != nil {
		return provider.RemoteEntry{}, err
	}

	token, instant, err := c.requestUploadToken(ctx, parent.RemoteID, fileName, payload.size, md5sum)
	if err != nil {
		return provider.RemoteEntry{}, err
	}

	if !instant {
		creds, err := uploadCredentialsFromToken(token)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		uploader := c.getUploader()
		var progressMu sync.Mutex
		progress := func(n int64) {
			if n <= 0 || payload.reportProgress == nil {
				return
			}
			progressMu.Lock()
			defer progressMu.Unlock()
			payload.reportProgress(n)
		}
		beforePart := func(partCtx context.Context, n int) error {
			if payload.throttleBytes == nil {
				return nil
			}
			return payload.throttleBytes(partCtx, n)
		}
		partSize := resolveUploadPartSize(c.uploadPartSize, payload.size)
		concurrency := effectiveUploadConcurrency(c.uploadConcurrency)
		if err := uploader.Upload(
			ctx,
			creds,
			creds.ObjectPath,
			payload.reader,
			payload.size,
			partSize,
			concurrency,
			beforePart,
			progress,
		); err != nil {
			return provider.RemoteEntry{}, fmt.Errorf("上传光鸭云盘文件 %q 失败: %w", clean, err)
		}
	}

	fileID, err := c.resolveUploadFileID(ctx, token)
	if err != nil {
		return provider.RemoteEntry{}, err
	}

	entry = provider.RemoteEntry{
		RemoteID: fileID,
		ParentID: parent.RemoteID,
		Name:     fileName,
		RelPath:  clean,
		IsDir:    false,
		Size:     payload.size,
	}
	published = true

	if backup != nil {
		if err := c.deleteObject(ctx, *backup); err != nil {
			c.invalidateChildren(parentPath)
			return entry, fmt.Errorf("光鸭云盘新文件已上传，但删除旧文件 %q 失败: %w", clean, err)
		}
	}
	c.invalidateChildren(parentPath)
	// GuangYaPan assigns its own remote mtime (utime) and cannot apply the
	// local one. Prefer the authoritative metadata returned by a fresh listing;
	// never report the local mtime as the remote version, otherwise hashless
	// change detection treats every uploaded file as remotely modified and
	// blocks bidirectional deletions.
	if confirmed, found, findErr := c.findChild(ctx, parent.RemoteID, parentPath, fileName, true); findErr == nil && found {
		confirmed.Name = fileName
		confirmed.RelPath = clean
		confirmed.ParentID = parent.RemoteID
		c.cacheEntry(clean, confirmed)
		return confirmed, nil
	}
	return entry, nil
}

func (c *Client) restoreUploadBackup(ctx context.Context, backup provider.RemoteEntry, parentID, parentPath, originalName string) error {
	renameErr := c.renameObject(ctx, backup, originalName)
	if renameErr == nil {
		return nil
	}

	current, found, findErr := c.findChild(ctx, parentID, parentPath, originalName, true)
	if findErr != nil {
		return errors.Join(renameErr, findErr)
	}
	if !found {
		hidden, hiddenFound, hiddenErr := c.findChild(ctx, parentID, parentPath, backup.Name, true)
		if hiddenErr != nil {
			return errors.Join(renameErr, hiddenErr)
		}
		if hiddenFound && hidden.RemoteID == backup.RemoteID {
			if retryErr := c.renameObject(ctx, backup, originalName); retryErr != nil {
				return errors.Join(renameErr, retryErr)
			}
			return nil
		}
		return renameErr
	}
	if current.RemoteID == backup.RemoteID {
		return nil
	}
	if current.IsDir {
		return errors.Join(renameErr, fmt.Errorf("原名 %q 已被目录占用", originalName))
	}
	if deleteErr := c.deleteObject(ctx, current); deleteErr != nil {
		return errors.Join(renameErr, deleteErr)
	}
	return c.renameObject(ctx, backup, originalName)
}

func (c *Client) requestUploadToken(ctx context.Context, parentID, name string, size int64, md5sum string) (uploadTokenData, bool, error) {
	env, err := c.postAPI(ctx, "/nd.bizuserres.s/v1/get_res_center_token", map[string]any{
		"capacity": 2,
		"name":     name,
		"parentId": parentID,
		"res": map[string]any{
			"fileSize": size,
			"md5":      md5sum,
		},
	})
	if err != nil {
		return uploadTokenData{}, false, err
	}
	if env == nil {
		return uploadTokenData{}, false, &APIError{
			HTTPStatus: http.StatusBadGateway,
			Msg:        "响应为空",
			Operation:  "get upload token",
		}
	}
	instant := env.Code == 156 || (env.Code == 0 && isUploadAlreadyDoneMsg(env.Msg))
	if !instant && env.Code != 0 {
		apiErr := &APIError{
			HTTPStatus: http.StatusOK,
			Code:       env.Code,
			Msg:        truncateString(env.Msg),
			Operation:  "get upload token",
		}
		if apiErr.kind() == apiErrorRateLimit && c != nil && c.pacer != nil {
			return uploadTokenData{}, false, c.pacer.RecordRateLimit(apiErr)
		}
		return uploadTokenData{}, false, apiErr
	}

	var data uploadTokenData
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			return uploadTokenData{}, false, fmt.Errorf("解析光鸭云盘上传凭证失败: %w", err)
		}
	}
	normalizeUploadTokenData(&data)
	if data.TaskID == "" && data.FileID == "" {
		return uploadTokenData{}, false, errors.New("光鸭云盘上传凭证缺少任务 ID")
	}
	return data, instant, nil
}

func normalizeUploadTokenData(data *uploadTokenData) {
	if data.AccessKeyID == "" {
		data.AccessKeyID = data.Creds.AccessKeyID
	}
	if data.SecretAccessKey == "" {
		data.SecretAccessKey = data.Creds.SecretAccessKey
	}
	if data.SessionToken == "" {
		data.SessionToken = data.Creds.SessionToken
	}
	data.TaskID = strings.TrimSpace(data.TaskID)
	data.FileID = strings.TrimSpace(data.FileID)
	data.ObjectPath = strings.TrimSpace(data.ObjectPath)
	data.BucketName = strings.TrimSpace(data.BucketName)
	data.EndPoint = strings.TrimSpace(data.EndPoint)
	data.FullEndPoint = strings.TrimSpace(data.FullEndPoint)
	data.AccessKeyID = strings.TrimSpace(data.AccessKeyID)
	data.SecretAccessKey = strings.TrimSpace(data.SecretAccessKey)
	data.SessionToken = strings.TrimSpace(data.SessionToken)
}

func uploadCredentialsFromToken(data uploadTokenData) (ossCredentials, error) {
	if data.ObjectPath == "" || data.BucketName == "" {
		return ossCredentials{}, errors.New("光鸭云盘上传凭证缺少 objectPath 或 bucket")
	}
	if data.AccessKeyID == "" || data.SecretAccessKey == "" {
		return ossCredentials{}, errors.New("光鸭云盘上传凭证缺少 STS 凭据")
	}
	endpoint, err := normalizeUploadEndpoint(data.EndPoint, data.FullEndPoint, data.BucketName)
	if err != nil {
		return ossCredentials{}, err
	}
	return ossCredentials{
		BucketName:      data.BucketName,
		Endpoint:        endpoint,
		ObjectPath:      data.ObjectPath,
		AccessKeyID:     data.AccessKeyID,
		SecretAccessKey: data.SecretAccessKey,
		SessionToken:    data.SessionToken,
	}, nil
}

func normalizeUploadEndpoint(endpoint, fullEndpoint, bucket string) (string, error) {
	bucket = strings.TrimSpace(bucket)
	if bucket == "" {
		return "", errors.New("光鸭云盘上传凭证缺少 bucket")
	}
	candidates := []string{strings.TrimSpace(fullEndpoint), strings.TrimSpace(endpoint)}
	var lastErr error
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			lastErr = fmt.Errorf("光鸭云盘上传 endpoint 无效: %q", raw)
			continue
		}
		host := u.Host
		prefix := bucket + "."
		if len(host) >= len(prefix) && strings.EqualFold(host[:len(prefix)], prefix) {
			host = host[len(prefix):]
		}
		if host == "" {
			lastErr = fmt.Errorf("光鸭云盘上传 endpoint 无效: %q", raw)
			continue
		}
		u.Host = host
		u.Path = strings.TrimRight(u.Path, "/")
		u.RawQuery = ""
		u.Fragment = ""
		return strings.TrimRight(u.String(), "/"), nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", errors.New("光鸭云盘上传凭证缺少 endpoint")
}

func isUploadAlreadyDoneMsg(msg string) bool {
	msg = strings.ToLower(strings.TrimSpace(msg))
	if msg == "" {
		return false
	}
	return strings.Contains(msg, "上传已完成") ||
		strings.Contains(msg, "秒传成功") ||
		strings.Contains(msg, "upload completed") ||
		strings.Contains(msg, "already uploaded")
}

func (c *Client) resolveUploadFileID(ctx context.Context, token uploadTokenData) (string, error) {
	if token.TaskID != "" {
		return c.waitUploadTaskInfo(ctx, token.TaskID)
	}
	if token.FileID != "" {
		return token.FileID, nil
	}
	return "", errors.New("光鸭云盘上传任务 ID 为空")
}

func (c *Client) waitUploadTaskInfo(ctx context.Context, taskID string) (string, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return "", errors.New("光鸭云盘上传任务 ID 为空")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx, cancel := context.WithTimeout(ctx, uploadTaskTimeout)
	defer cancel()

	for {
		if err := waitCtx.Err(); err != nil {
			return "", err
		}
		env, err := c.postAPI(waitCtx, "/nd.bizuserres.s/v1/file/get_info_by_task_id", map[string]any{
			"taskId": taskID,
		})
		if err != nil {
			return "", err
		}
		var data uploadTaskInfoData
		if env != nil && len(env.Data) > 0 && string(env.Data) != "null" {
			if err := json.Unmarshal(env.Data, &data); err != nil {
				return "", fmt.Errorf("解析光鸭云盘上传任务结果失败: %w", err)
			}
		}
		if strings.TrimSpace(data.FileID) != "" {
			return strings.TrimSpace(data.FileID), nil
		}

		code := 0
		msg := ""
		if env != nil {
			code = env.Code
			msg = strings.TrimSpace(env.Msg)
		}
		switch code {
		case 145, 146, 147, 155, 163, 0:
		default:
			return "", &APIError{
				HTTPStatus: http.StatusOK,
				Code:       code,
				Msg:        msg,
				Operation:  "get upload task info",
			}
		}

		timer := time.NewTimer(uploadTaskPollInterval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return "", waitCtx.Err()
		case <-timer.C:
		}
	}
}

func prepareUploadPayload(ctx context.Context, r io.Reader, size int64) (*uploadPayload, error) {
	if source, ok := r.(provider.UploadSource); ok && source != nil {
		if ra := source.UnthrottledReaderAt(); ra != nil {
			if resolved, actualSize, ok := resolveUploadReader(ra, size); ok {
				return &uploadPayload{
					reader:         resolved,
					size:           actualSize,
					throttleBytes:  source.ThrottleBytes,
					reportProgress: source.ReportProgress,
				}, nil
			}
			if seeker, ok := r.(io.Seeker); ok {
				if reader, actualSize, ok := resolveSeekableUploadReader(ra, seeker); ok {
					return &uploadPayload{
						reader:         reader,
						size:           actualSize,
						throttleBytes:  source.ThrottleBytes,
						reportProgress: source.ReportProgress,
					}, nil
				}
			}
		}
	}
	if ra, ok := r.(io.ReaderAt); ok {
		if resolved, actualSize, ok := resolveUploadReader(ra, size); ok {
			return &uploadPayload{reader: resolved, size: actualSize}, nil
		}
		if seeker, ok := r.(io.Seeker); ok {
			if reader, actualSize, ok := resolveSeekableUploadReader(ra, seeker); ok {
				return &uploadPayload{reader: reader, size: actualSize}, nil
			}
		}
	}
	return spoolUploadPayload(ctx, r, size)
}

func resolveUploadReader(ra io.ReaderAt, size int64) (io.ReaderAt, int64, bool) {
	if size >= 0 {
		return ra, size, true
	}
	if sizer, ok := ra.(interface{ Size() int64 }); ok {
		if actual := sizer.Size(); actual >= 0 {
			return ra, actual, true
		}
	}
	if seeker, ok := ra.(io.Seeker); ok {
		return resolveSeekableUploadReader(ra, seeker)
	}
	return nil, 0, false
}

func resolveSeekableUploadReader(ra io.ReaderAt, seeker io.Seeker) (io.ReaderAt, int64, bool) {
	start, err := seeker.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, 0, false
	}
	end, err := seeker.Seek(0, io.SeekEnd)
	if err != nil {
		_, _ = seeker.Seek(start, io.SeekStart)
		return nil, 0, false
	}
	if _, err := seeker.Seek(start, io.SeekStart); err != nil || end < start {
		return nil, 0, false
	}
	actual := end - start
	if start == 0 {
		return ra, actual, true
	}
	return io.NewSectionReader(ra, start, actual), actual, true
}

func spoolUploadPayload(ctx context.Context, r io.Reader, expected int64) (*uploadPayload, error) {
	tmp, err := os.CreateTemp("", "opensync-guangyapan-upload-*")
	if err != nil {
		return nil, fmt.Errorf("创建光鸭云盘上传临时文件失败: %w", err)
	}
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return nil, fmt.Errorf("设置光鸭云盘上传临时文件权限失败: %w", err)
	}

	var source io.Reader = &uploadContextReader{ctx: ctx, r: r}
	if expected >= 0 {
		source = io.LimitReader(source, expected+1)
	}
	n, err := io.Copy(tmp, source)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("缓冲光鸭云盘上传数据失败: %w", err)
	}
	if expected >= 0 && n != expected {
		cleanup()
		return nil, fmt.Errorf("光鸭云盘上传数据大小不一致: 实际 %d，期望 %d", n, expected)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, fmt.Errorf("重置光鸭云盘上传临时文件失败: %w", err)
	}
	return &uploadPayload{reader: tmp, size: n, cleanup: cleanup}, nil
}

func computeUploadMD5(ctx context.Context, ra io.ReaderAt, size int64) (string, error) {
	if size < 0 {
		return "", errors.New("光鸭云盘上传需要已知文件大小")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	digest := md5.New()
	reader := &uploadContextReader{ctx: ctx, r: io.NewSectionReader(ra, 0, size)}
	n, err := io.Copy(digest, reader)
	if err != nil {
		return "", fmt.Errorf("计算光鸭云盘上传 MD5 失败: %w", err)
	}
	if n != size {
		return "", fmt.Errorf("光鸭云盘上传数据大小不一致: 读取 %d，期望 %d", n, size)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

type uploadContextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *uploadContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func hiddenUploadTempName() string {
	name := uploadHiddenPrefix + ulid.Make().String()
	if len(name) > maxUploadTempNameLen {
		name = name[:maxUploadTempNameLen]
	}
	return name
}

func resolveUploadPartSize(configured, size int64) int64 {
	partSize := configured
	if partSize < minUploadPartSize {
		partSize = minUploadPartSize
	}
	if size > 0 {
		needed := size / maxUploadParts
		if size%maxUploadParts != 0 {
			needed++
		}
		if needed > partSize {
			partSize = needed
		}
	}
	return partSize
}

func effectiveUploadConcurrency(configured int) int {
	if configured <= 0 {
		return defaultUploadConcurrency
	}
	if configured > maxUploadConcurrency {
		return maxUploadConcurrency
	}
	return configured
}

func uploadPartInt(n int64) int {
	maxInt := int64(^uint(0) >> 1)
	if n > maxInt {
		return int(maxInt)
	}
	return int(n)
}
