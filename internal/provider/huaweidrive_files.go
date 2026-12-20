package provider

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
)

type huaweiDriveFile struct {
	ID          string       `json:"id"`
	Name        string       `json:"fileName"`
	MimeType    string       `json:"mimeType"`
	Parents     []string     `json:"parentFolder"`
	Size        *json.Number `json:"size"`
	SHA256      string       `json:"sha256"`
	ContentHash string       `json:"contentHash"`
	ETag        string       `json:"etag"`
	Version     json.Number  `json:"version,omitempty"`
	EditedTime  time.Time    `json:"editedTime"`
	CreatedTime time.Time    `json:"createdTime"`
	Recycled    bool         `json:"recycled"`
}

func (f huaweiDriveFile) isDir() bool { return f.MimeType == huaweiDriveFolder }

func validHuaweiID(id string) bool {
	return ValidRelativePath(id) && !strings.ContainsAny(id, "/'\r\n") && strings.TrimSpace(id) == id
}

func (f huaweiDriveFile) entry(rel, parentID string) (RemoteEntry, error) {
	e := RemoteEntry{
		RemoteID: f.ID, ParentID: parentID, Name: f.Name, RelPath: rel,
		IsDir: f.isDir(), ModTime: f.EditedTime, MimeType: f.MimeType, ETag: f.ETag,
	}
	if e.ModTime.IsZero() {
		e.ModTime = f.CreatedTime
	}
	if version, err := f.Version.Int64(); err == nil && version > 0 {
		e.ETag = "huawei-version:" + strconv.FormatInt(version, 10)
	}
	if e.IsDir {
		return e, nil
	}
	if f.Size != nil {
		var err error
		e.Size, err = f.Size.Int64()
		if err != nil || e.Size < 0 {
			return RemoteEntry{}, fmt.Errorf("华为云空间文件 %q 的大小无效", rel)
		}
	}
	for _, candidate := range []string{f.SHA256, f.ContentHash} {
		if len(candidate) == 64 {
			if _, err := hex.DecodeString(candidate); err == nil {
				e.HashAlgo, e.Hash = HashSHA256, strings.ToLower(candidate)
				break
			}
		}
	}
	return e, nil
}

func huaweiFileURL(base, id string, query url.Values) string {
	endpoint := base + "/files"
	if id != "" {
		endpoint += "/" + url.PathEscape(id)
	}
	return endpoint + "?" + query.Encode()
}

func (b *huaweiDriveBackend) getFile(ctx context.Context, id string) (huaweiDriveFile, error) {
	var file huaweiDriveFile
	if err := b.jsonRequest(ctx, http.MethodGet, huaweiFileURL(b.endpoints.api, id, huaweiFields()), nil, &file); err != nil {
		return file, err
	}
	if !validHuaweiID(file.ID) || (id != huaweiDriveRoot && file.ID != id) {
		return file, errors.New("华为云空间文件响应的 ID 与请求不一致")
	}
	return file, nil
}

// The official list API uses cursor/nextCursor. Older deployments may return a page token.
func (b *huaweiDriveBackend) listChildren(ctx context.Context, parentID, name string) ([]huaweiDriveFile, error) {
	if !validHuaweiID(parentID) {
		return nil, errors.New("华为云空间父目录 ID 无效")
	}
	query := huaweiFields()
	query.Set("pageSize", "100")
	filter := "'" + parentID + "' in parentFolder and recycled = false"
	if name != "" && !strings.ContainsAny(name, "'\r\n") {
		filter += " and fileName = '" + name + "'"
	}
	query.Set("queryParam", filter)
	seenCursors := make(map[string]bool)
	idsByName := make(map[string]string)
	var files []huaweiDriveFile
	for {
		var page struct {
			Files     []huaweiDriveFile `json:"files"`
			Cursor    string            `json:"nextCursor"`
			PageToken string            `json:"nextPageToken"`
		}
		if err := b.jsonRequest(ctx, http.MethodGet, huaweiFileURL(b.endpoints.api, "", query), nil, &page); err != nil {
			return nil, err
		}
		if page.Files == nil {
			return nil, errors.New("华为云空间目录响应缺少 files 数组")
		}
		for _, file := range page.Files {
			if file.Recycled || (name != "" && file.Name != name) {
				continue
			}
			if !validHuaweiID(file.ID) || !ValidRelativePath(file.Name) || strings.Contains(file.Name, "/") || file.MimeType == "" {
				return nil, fmt.Errorf("华为云空间目录 %q 返回无效文件记录 %q", parentID, file.Name)
			}
			if len(file.Parents) > 1 || (len(file.Parents) == 1 && (!validHuaweiID(file.Parents[0]) ||
				(parentID != huaweiDriveRoot && file.Parents[0] != parentID))) {
				return nil, fmt.Errorf("华为云空间文件 %q 的父目录与目录列表不一致", file.Name)
			}
			if prev, ok := idsByName[file.Name]; ok {
				if prev != file.ID {
					return nil, fmt.Errorf("%w: 华为云空间目录包含多个同名项目 %q", ErrRemoteChanged, file.Name)
				}
				continue
			}
			idsByName[file.Name] = file.ID
			file.Parents = []string{parentID}
			files = append(files, file)
		}
		key, next := "cursor", page.Cursor
		if next == "" {
			key, next = "pageToken", page.PageToken
		}
		if next == "" {
			return files, nil
		}
		if seenCursors[next] {
			return nil, errors.New("华为云空间目录返回了重复的分页游标")
		}
		seenCursors[next] = true
		query.Del("cursor")
		query.Del("pageToken")
		query.Set(key, next)
	}
}

func (b *huaweiDriveBackend) findChild(ctx context.Context, parentID, name string) (huaweiDriveFile, error) {
	files, err := b.listChildren(ctx, parentID, name)
	if err != nil {
		return huaweiDriveFile{}, err
	}
	if len(files) == 0 {
		return huaweiDriveFile{}, fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	return files[0], nil
}

func (b *huaweiDriveBackend) getCachedDir(full string) (huaweiDriveFile, bool) {
	b.dirCacheMu.RLock()
	entry, ok := b.dirCache[full]
	b.dirCacheMu.RUnlock()
	if !ok || time.Now().After(entry.expiresAt) {
		return huaweiDriveFile{}, false
	}
	return entry.file, true
}

func (b *huaweiDriveBackend) putCachedDir(full string, file huaweiDriveFile) {
	if !file.isDir() || file.Recycled || !validHuaweiID(file.ID) {
		return
	}
	now := time.Now()
	b.dirCacheMu.Lock()
	if b.dirCache == nil {
		b.dirCache = make(map[string]huaweiDirCacheEntry)
	} else if len(b.dirCache) >= huaweiDirCacheCap {
		for k, v := range b.dirCache {
			if now.After(v.expiresAt) {
				delete(b.dirCache, k)
			}
		}
		if len(b.dirCache) >= huaweiDirCacheCap {
			b.dirCache = make(map[string]huaweiDirCacheEntry)
		}
	}
	b.dirCache[full] = huaweiDirCacheEntry{file: file, expiresAt: now.Add(huaweiDirCacheTTL)}
	b.dirCacheMu.Unlock()
}

func (b *huaweiDriveBackend) invalidateDirCache(full string) {
	if full == "" {
		b.dirCacheMu.Lock()
		b.dirCache = nil
		b.dirCacheMu.Unlock()
		return
	}
	prefix := full + "/"
	b.dirCacheMu.Lock()
	if b.dirCache != nil {
		delete(b.dirCache, full)
		for k := range b.dirCache {
			if strings.HasPrefix(k, prefix) {
				delete(b.dirCache, k)
			}
		}
	}
	b.dirCacheMu.Unlock()
}

func (b *huaweiDriveBackend) hasChildren(ctx context.Context, parentID string) (bool, error) {
	if !validHuaweiID(parentID) {
		return false, errors.New("华为云空间父目录 ID 无效")
	}
	query := huaweiFields()
	query.Set("pageSize", "1")
	query.Set("queryParam", "'"+parentID+"' in parentFolder and recycled = false")
	var response struct {
		Files []json.RawMessage `json:"files"`
	}
	if err := b.jsonRequest(ctx, http.MethodGet, huaweiFileURL(b.endpoints.api, "", query), nil, &response); err != nil {
		return false, err
	}
	if response.Files == nil {
		return false, errors.New("华为云空间目录响应缺少 files 数组")
	}
	return len(response.Files) > 0, nil
}

func (b *huaweiDriveBackend) resolve(ctx context.Context, rel string, createDirs bool) (huaweiDriveFile, error) {
	fresh := FreshMetadataRequired(ctx)
	full := path.Join(b.rootPath, rel)
	if !fresh {
		if cached, ok := b.getCachedDir(full); ok {
			return cached, nil
		}
	}
	current := huaweiDriveFile{ID: b.rootID, MimeType: huaweiDriveFolder}
	if b.rootID != huaweiDriveRoot {
		loadedRoot := false
		if !fresh {
			if cached, ok := b.getCachedDir(""); ok {
				current = cached
				loadedRoot = true
			}
		}
		if !loadedRoot {
			var err error
			current, err = b.getFile(ctx, b.rootID)
			if err != nil {
				return huaweiDriveFile{}, err
			}
			if !current.isDir() || current.Recycled {
				return huaweiDriveFile{}, fmt.Errorf("%w: 华为云空间配置的根目录不可用", ErrNotFound)
			}
			b.putCachedDir("", current)
		}
	}
	if full == "" {
		return current, nil
	}
	curPath := ""
	usedCache := false
	for name := range strings.SplitSeq(full, "/") {
		nextPath := name
		if curPath != "" {
			nextPath = curPath + "/" + name
		}
		if !fresh {
			if cached, ok := b.getCachedDir(nextPath); ok {
				current = cached
				curPath = nextPath
				usedCache = true
				continue
			}
		}
		if !current.isDir() {
			return huaweiDriveFile{}, fmt.Errorf("%w: %q 不是目录", ErrRemoteChanged, current.Name)
		}
		child, err := b.findChild(ctx, current.ID, name)
		if errors.Is(err, ErrNotFound) && createDirs {
			child, err = b.createDir(ctx, current.ID, name)
		}
		if err != nil {
			if usedCache && (errors.Is(err, ErrNotFound) || errors.Is(err, ErrRemoteChanged)) {
				b.invalidateDirCache(curPath)
				return b.resolve(WithFreshMetadata(ctx), rel, createDirs)
			}
			return huaweiDriveFile{}, err
		}
		if child.isDir() {
			b.putCachedDir(nextPath, child)
		}
		current = child
		curPath = nextPath
		usedCache = false
	}
	return current, nil
}

func huaweiPath(input string) (string, error) {
	if !ValidTaskRoot(input) {
		return "", fmt.Errorf("华为云空间路径无效 %q", input)
	}
	return normalizeRemotePath(input), nil
}

func (b *huaweiDriveBackend) List(ctx context.Context, remotePath string) ([]RemoteEntry, error) {
	rel, err := huaweiPath(remotePath)
	if err != nil {
		return nil, err
	}
	dir, err := b.resolve(ctx, rel, false)
	if err != nil {
		return nil, err
	}
	if !dir.isDir() {
		return nil, fmt.Errorf("%w: %q 不是目录", ErrNotFound, rel)
	}
	files, err := b.listChildren(ctx, dir.ID, "")
	if err != nil {
		return nil, err
	}
	entries := make([]RemoteEntry, 0, len(files))
	for _, file := range files {
		entry, err := file.entry(path.Join(rel, file.Name), dir.ID)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (b *huaweiDriveBackend) Stat(ctx context.Context, remotePath string) (RemoteEntry, error) {
	rel, err := huaweiPath(remotePath)
	if err != nil {
		return RemoteEntry{}, err
	}
	file, err := b.resolve(ctx, rel, false)
	if err != nil {
		return RemoteEntry{}, err
	}
	return file.entry(rel, strings.Join(file.Parents, ""))
}

func (b *huaweiDriveBackend) TestConnection(ctx context.Context) error {
	dir, err := b.resolve(ctx, "", false)
	if err != nil {
		return err
	}
	if !dir.isDir() {
		return ErrNotFound
	}
	query := huaweiFields()
	query.Set("pageSize", "1")
	query.Set("queryParam", "'"+dir.ID+"' in parentFolder and recycled = false")
	var response struct {
		Files []json.RawMessage `json:"files"`
	}
	if err := b.jsonRequest(ctx, http.MethodGet, huaweiFileURL(b.endpoints.api, "", query), nil, &response); err != nil {
		return err
	}
	if response.Files == nil {
		return errors.New("华为云空间目录响应缺少 files 数组")
	}
	return nil
}

const huaweiRejectDuplicate = 3

type huaweiWriteMetadata struct {
	Name       string   `json:"fileName,omitempty"`
	MimeType   string   `json:"mimeType,omitempty"`
	Parents    []string `json:"parentFolder,omitempty"`
	Recycled   bool     `json:"recycled,omitempty"`
	AutoRename int      `json:"autoRename,omitempty"`
}

func huaweiNameAvailable(name string) error {
	if strings.TrimSpace(name) == "" || len(name) > 250 || strings.ContainsAny(name, `<>|:"*?`) {
		return fmt.Errorf("%w: 华为云空间不支持名称 %q", ErrUnsupported, name)
	}
	return nil
}

func (b *huaweiDriveBackend) createDir(ctx context.Context, parentID, name string) (huaweiDriveFile, error) {
	if err := huaweiNameAvailable(name); err != nil {
		return huaweiDriveFile{}, err
	}
	metadata := huaweiWriteMetadata{Name: name, MimeType: huaweiDriveFolder, AutoRename: huaweiRejectDuplicate}
	if parentID != huaweiDriveRoot {
		metadata.Parents = []string{parentID}
	}
	var file huaweiDriveFile
	err := b.jsonRequest(ctx, http.MethodPost, huaweiFileURL(b.endpoints.api, "", huaweiFields()), metadata, &file)
	if err == nil && validHuaweiID(file.ID) && file.Name == name && file.isDir() && !file.Recycled &&
		((parentID == huaweiDriveRoot && len(file.Parents) <= 1) || (len(file.Parents) == 1 && file.Parents[0] == parentID)) {
		file.Parents = []string{parentID}
		return file, nil
	}
	// A concurrent mkdir or a lost response may already have created the directory.
	if current, lookupErr := b.findChild(ctx, parentID, name); lookupErr == nil && current.isDir() {
		return current, nil
	}
	if err != nil {
		return huaweiDriveFile{}, err
	}
	return huaweiDriveFile{}, fmt.Errorf("%w: 华为云空间未确认目录 %q", ErrRecoveryRequired, name)
}

func (b *huaweiDriveBackend) Mkdir(ctx context.Context, remotePath string) (RemoteEntry, error) {
	rel, err := huaweiPath(remotePath)
	if err != nil {
		return RemoteEntry{}, err
	}
	dir, err := b.resolve(ctx, rel, true)
	if err != nil {
		return RemoteEntry{}, err
	}
	if !dir.isDir() {
		return RemoteEntry{}, fmt.Errorf("%w: %q 已存在同名文件", ErrRemoteChanged, rel)
	}
	return dir.entry(rel, strings.Join(dir.Parents, ""))
}

func (b *huaweiDriveBackend) Delete(ctx context.Context, remotePath string) error {
	return b.delete(ctx, remotePath, nil)
}

func (b *huaweiDriveBackend) DeleteIfUnchanged(ctx context.Context, remotePath string, expected RemoteEntry) error {
	return b.delete(ctx, remotePath, &expected)
}

var errHuaweiConditionalDirectory = fmt.Errorf("%w: 华为云空间无法在移入回收站时原子检查目录是否为空", ErrUnsupported)

type huaweiDriveRcloneBackend struct{ *RcloneBackend }

func (b *huaweiDriveRcloneBackend) DeleteIfUnchanged(ctx context.Context, remotePath string, expected RemoteEntry) error {
	rel, err := huaweiPath(remotePath)
	if err != nil {
		return err
	}
	if rel == "" || expected.IsDir {
		return errHuaweiConditionalDirectory
	}
	if b.compressionEnabled {
		return fmt.Errorf("%w: 华为云空间无法原子删除压缩文件及其元数据", ErrUnsupported)
	}
	if expected.RemoteID == "" || (expected.ETag == "" && expected.Hash == "" && expected.ModTime.IsZero()) {
		return fmt.Errorf("%w: 华为云空间文件 %q 缺少条件删除所需的版本凭据", ErrUnsupported, rel)
	}
	rctx := b.withConfig(ctx)
	obj, err := b.rfs.NewObject(rctx, rel)
	if errors.Is(err, fs.ErrorIsDir) {
		return fmt.Errorf("%w: %q", ErrRemoteChanged, rel)
	}
	if err != nil {
		return ClassifyError(err)
	}
	if !MatchesRemoteVersion(expected, b.objectToRemoteEntry(rctx, obj)) {
		return fmt.Errorf("%w: %q", ErrRemoteChanged, rel)
	}
	raw, ok := unwrapObject(obj).(*providerObject)
	if !ok {
		return fmt.Errorf("%w: 华为云空间无法读取 %q 的原始文件版本", ErrUnsupported, rel)
	}
	native, ok := raw.fs.backend.(*huaweiDriveBackend)
	if !ok {
		return fmt.Errorf("%w: 华为云空间无法读取 %q 的原始文件版本", ErrUnsupported, rel)
	}
	return native.deleteByID(ctx, raw.fs.fullPath(raw.remote), raw.entry)
}

func (b *huaweiDriveBackend) deleteByID(ctx context.Context, remotePath string, expected RemoteEntry) error {
	rel, err := huaweiPath(remotePath)
	if err != nil {
		return err
	}
	if rel == "" {
		return fmt.Errorf("%w: 华为云空间同步根目录不能删除", ErrUnsupported)
	}
	if !validHuaweiID(expected.RemoteID) {
		return fmt.Errorf("%w: 华为云空间文件 %q 缺少条件删除所需的 ID", ErrUnsupported, rel)
	}
	file, err := b.getFile(ctx, expected.RemoteID)
	if err != nil {
		return err
	}
	if file.Recycled {
		return fmt.Errorf("%w: %q", ErrNotFound, rel)
	}
	return b.deleteFile(ctx, rel, file, &expected)
}

func (b *huaweiDriveBackend) delete(ctx context.Context, remotePath string, expected *RemoteEntry) error {
	rel, err := huaweiPath(remotePath)
	if err != nil {
		return err
	}
	if rel == "" {
		return fmt.Errorf("%w: 华为云空间同步根目录不能删除", ErrUnsupported)
	}
	file, err := b.resolve(ctx, rel, false)
	if err != nil {
		return err
	}
	return b.deleteFile(ctx, rel, file, expected)
}

func (b *huaweiDriveBackend) deleteFile(ctx context.Context, rel string, file huaweiDriveFile, expected *RemoteEntry) error {
	var headers http.Header
	if expected != nil {
		entry, err := file.entry(rel, strings.Join(file.Parents, ""))
		if err != nil {
			return err
		}
		// Snapshots saved before Files:update used version can still carry the HTTP ETag.
		if expected.ETag != "" && expected.ETag == file.ETag {
			entry.ETag = file.ETag
		}
		if !MatchesRemoteVersion(*expected, entry) {
			return fmt.Errorf("%w: %q", ErrRemoteChanged, rel)
		}
		if file.isDir() {
			return errHuaweiConditionalDirectory
		}
		version, err := file.Version.Int64()
		if err != nil || version <= 0 || expected.RemoteID == "" ||
			(expected.ETag == "" && expected.Hash == "" && expected.ModTime.IsZero()) {
			return fmt.Errorf("%w: 华为云空间文件 %q 缺少条件删除所需的版本凭据", ErrUnsupported, rel)
		}
		headers = make(http.Header)
		headers.Set("baseVersion", strconv.FormatInt(version, 10))
		headers.Set("mergeStrategy", "save-if-unchanged")
	}
	if file.isDir() {
		nonEmpty, err := b.hasChildren(ctx, file.ID)
		if err != nil {
			return err
		}
		if nonEmpty {
			return fmt.Errorf("%w: 华为云空间目录 %q 非空", ErrRemoteChanged, rel)
		}
	}
	var result huaweiDriveFile
	err := b.jsonRequestWithHeaders(ctx, http.MethodPatch, huaweiFileURL(b.endpoints.api, file.ID, huaweiFields()), headers, huaweiWriteMetadata{Recycled: true}, &result)
	if err == nil && (result.ID != file.ID || !result.Recycled) {
		return fmt.Errorf("%w: 华为云空间未确认 %q 已进入回收站", ErrRecoveryRequired, rel)
	}
	if err == nil && file.isDir() {
		b.invalidateDirCache(path.Join(b.rootPath, rel))
	}
	return err
}

func (b *huaweiDriveBackend) Move(ctx context.Context, srcPath, dstPath string) error {
	src, err := huaweiPath(srcPath)
	if err != nil {
		return err
	}
	dst, err := huaweiPath(dstPath)
	if err != nil {
		return err
	}
	if src == "" || dst == "" || strings.HasPrefix(dst, src+"/") {
		return fmt.Errorf("%w: 华为云空间移动路径 %q → %q 无效", ErrUnsupported, src, dst)
	}
	source, err := b.resolve(ctx, src, false)
	if err != nil || src == dst {
		return err
	}
	parentPath, name := splitRemoteParentBase(dst)
	if err := huaweiNameAvailable(name); err != nil {
		return err
	}
	parent, err := b.resolve(ctx, parentPath, true)
	if err != nil {
		return err
	}
	if !parent.isDir() {
		return fmt.Errorf("%w: %q 不是目录", ErrRemoteChanged, parentPath)
	}
	if _, err := b.findChild(ctx, parent.ID, name); !errors.Is(err, ErrNotFound) {
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: 华为云空间目标 %q 已存在", ErrRemoteChanged, dst)
	}
	query := huaweiFields()
	if oldParent := source.Parents[0]; oldParent != parent.ID {
		query.Set("addParentFolder", parent.ID)
		query.Set("removeParentFolder", oldParent)
	}
	var result huaweiDriveFile
	err = b.jsonRequest(ctx, http.MethodPatch, huaweiFileURL(b.endpoints.api, source.ID, query), huaweiWriteMetadata{Name: name}, &result)
	if err == nil && result.ID == source.ID && result.Name == name && !result.Recycled &&
		len(result.Parents) == 1 && result.Parents[0] == parent.ID {
		if source.isDir() {
			b.invalidateDirCache(path.Join(b.rootPath, src))
			b.putCachedDir(path.Join(b.rootPath, dst), result)
		}
		return nil
	}
	if ctx.Err() == nil && !errors.Is(err, ErrAuthExpired) && !errors.Is(err, ErrRateLimited) {
		// Confirm the same file ID in case the update succeeded but the response was lost.
		if current, lookupErr := b.findChild(ctx, parent.ID, name); lookupErr == nil && current.ID == source.ID {
			if source.isDir() {
				b.invalidateDirCache(path.Join(b.rootPath, src))
				b.putCachedDir(path.Join(b.rootPath, dst), current)
			}
			return nil
		}
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: 华为云空间未确认移动到 %q", ErrRecoveryRequired, dst)
}

func (b *huaweiDriveBackend) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	rel, err := huaweiPath(remotePath)
	if err != nil {
		return nil, err
	}
	file, err := b.resolve(ctx, rel, false)
	if err != nil {
		return nil, err
	}
	entry, err := file.entry(rel, "")
	if err != nil {
		return nil, err
	}
	if entry.IsDir || offset < 0 || offset > entry.Size {
		return nil, fmt.Errorf("%w: 华为云空间下载位置无效", ErrUnsupported)
	}
	// A list response can omit size. Confirm a zero-length download with the media endpoint.
	if offset > 0 && offset == entry.Size {
		return http.NoBody, nil
	}
	headers := make(http.Header)
	headers.Set("Accept-Encoding", "identity")
	if file.ETag != "" {
		headers.Set("If-Match", file.ETag)
	}
	if offset > 0 {
		headers.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	query := url.Values{"form": {"content"}}
	resp, err := b.request(ctx, http.MethodGet, huaweiFileURL(b.endpoints.api, entry.RemoteID, query), headers, nil)
	if err != nil {
		return nil, err
	}
	if offset > 0 && (resp.StatusCode == http.StatusRequestedRangeNotSatisfiable || resp.StatusCode == http.StatusOK ||
		(resp.StatusCode == http.StatusPartialContent && !validHuaweiDownloadRange(resp.Header.Get("Content-Range"), offset, entry.Size))) {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: 华为云空间未返回有效的下载范围", ErrUnsupported)
	}
	if (offset == 0 && resp.StatusCode != http.StatusOK) || (offset > 0 && resp.StatusCode != http.StatusPartialContent) {
		defer resp.Body.Close()
		return nil, huaweiResponseError(resp)
	}
	if resp.ContentLength >= 0 && resp.ContentLength != entry.Size-offset {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: 华为云空间下载长度与文件大小不一致", ErrRemoteChanged)
	}
	return resp.Body, nil
}

func validHuaweiDownloadRange(raw string, offset, size int64) bool {
	startEnd, total, ok := strings.Cut(strings.TrimPrefix(raw, "bytes "), "/")
	start, end, found := strings.Cut(startEnd, "-")
	return strings.HasPrefix(raw, "bytes ") && ok && found && start == strconv.FormatInt(offset, 10) &&
		end == strconv.FormatInt(size-1, 10) && total == strconv.FormatInt(size, 10)
}
