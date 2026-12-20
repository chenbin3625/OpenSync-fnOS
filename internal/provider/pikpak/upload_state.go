package pikpak

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	uploadStateVersion = 1
	minUploadPartSize  = 256 << 10
	maxUploadPartSize  = 5 << 30
	maxSinglePutMemory = 64 << 20
)

type uploadReader struct {
	at     io.ReaderAt
	source provider.UploadSource
	close  func() error
}

func (u *uploadReader) Close() error {
	if u != nil && u.close != nil {
		return u.close()
	}
	return nil
}

func (c *Client) prepareUploadReader(ctx context.Context, r io.Reader, size int64, resumePath string) (*uploadReader, error) {
	if size < 0 {
		return nil, fmt.Errorf("%w: PikPak 上传需要已知文件大小", provider.ErrUnsupported)
	}
	if source, ok := r.(provider.UploadSource); ok {
		if at := source.UnthrottledReaderAt(); at != nil {
			return &uploadReader{at: at, source: source}, nil
		}
	}
	if at, ok := r.(io.ReaderAt); ok {
		return &uploadReader{at: at}, nil
	}
	dir := os.TempDir()
	if resumePath != "" {
		dir = filepath.Dir(resumePath)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("创建 PikPak 上传临时目录: %w", err)
		}
	}
	file, err := os.CreateTemp(dir, ".opensync-pikpak-src-*")
	if err != nil {
		return nil, fmt.Errorf("创建 PikPak 上传临时文件: %w", err)
	}
	cleanup := func() error {
		name := file.Name()
		closeErr := file.Close()
		removeErr := os.Remove(name)
		if closeErr != nil {
			return closeErr
		}
		if removeErr != nil && !os.IsNotExist(removeErr) {
			return removeErr
		}
		return nil
	}
	ctxReader := &contextReader{ctx: ctx, r: r}
	if size > 0 {
		if _, err := io.CopyN(file, ctxReader, size); err != nil {
			_ = cleanup()
			return nil, fmt.Errorf("缓存 PikPak 上传数据: %w", err)
		}
	}
	var extra [1]byte
	if n, err := io.ReadFull(ctxReader, extra[:]); n != 0 {
		_ = cleanup()
		return nil, errors.New("PikPak 上传数据超过声明的文件大小")
	} else if err != nil && !errors.Is(err, io.EOF) {
		_ = cleanup()
		return nil, fmt.Errorf("检查 PikPak 上传数据末尾: %w", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = cleanup()
		return nil, err
	}
	return &uploadReader{at: file, close: cleanup}, nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func calcGCID(ctx context.Context, at io.ReaderAt, size int64) (string, error) {
	blockSize := int64(0x40000)
	for size/blockSize > 0x200 && blockSize < 0x200000 {
		blockSize <<= 1
	}
	reader := io.NewSectionReader(at, 0, size)
	totalHash := sha1.New()
	blockHash := sha1.New()
	remaining := size
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		length := min(blockSize, remaining)
		blockHash.Reset()
		if _, err := io.CopyN(blockHash, reader, length); err != nil {
			return "", fmt.Errorf("计算 PikPak GCID: %w", err)
		}
		_, _ = totalHash.Write(blockHash.Sum(nil))
		remaining -= length
	}
	return hex.EncodeToString(totalHash.Sum(nil)), nil
}

func randomHex(n int) string {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		sum := sha1.Sum([]byte(time.Now().UTC().Format(time.RFC3339Nano)))
		return hex.EncodeToString(sum[:n])
	}
	return hex.EncodeToString(raw)
}

type uploadResumeState struct {
	Version    int             `json:"version"`
	RemotePath string          `json:"remote_path"`
	Size       int64           `json:"size"`
	TempName   string          `json:"temp_name"`
	ParentPath string          `json:"parent_path"`
	FileID     string          `json:"file_id"`
	UploadID   string          `json:"upload_id"`
	PartSize   int64           `json:"part_size"`
	GCID       string          `json:"gcid"`
	Params     ResumableParams `json:"params"`
	Parts      []completedPart `json:"parts"`
	TaskID     string          `json:"task_id,omitempty"`
}

func loadUploadState(statePath string) (*uploadResumeState, error) {
	statePath = strings.TrimSpace(statePath)
	if statePath == "" {
		return nil, nil
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var state uploadResumeState
	if err := json.Unmarshal(data, &state); err != nil {
		_ = os.Remove(statePath)
		return nil, nil
	}
	if state.Version != uploadStateVersion || state.RemotePath == "" || state.TempName == "" ||
		state.FileID == "" || state.UploadID == "" || state.PartSize <= 0 || state.GCID == "" {
		_ = os.Remove(statePath)
		return nil, nil
	}
	return &state, nil
}

func saveUploadState(statePath string, state *uploadResumeState) error {
	statePath = strings.TrimSpace(statePath)
	if statePath == "" || state == nil {
		return nil
	}
	dir := filepath.Dir(statePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".pikpak-upload-state-*.tmp")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		_ = os.Remove(tempPath)
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(tempPath)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, statePath); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return nil
}

func removeUploadState(statePath string) {
	if strings.TrimSpace(statePath) != "" {
		_ = os.Remove(statePath)
	}
}

func (c *Client) createUploadTicket(ctx context.Context, parentID, name string, size int64, gcid string) (*NewFile, error) {
	payload := map[string]any{
		"kind":        kindFile,
		"name":        name,
		"parent_id":   apiParentID(parentID),
		"size":        size,
		"hash":        strings.ToUpper(gcid),
		"upload_type": "UPLOAD_TYPE_RESUMABLE",
		"folder_type": "NORMAL",
		"resumable":   map[string]string{"provider": "PROVIDER_ALIYUN"},
	}
	var created NewFile
	if err := c.doAPI(ctx, "创建上传任务", http.MethodPost, "/drive/v1/files", nil, payload, &created, false); err != nil {
		return nil, err
	}
	if created.File == nil || strings.TrimSpace(created.File.ID) == "" {
		return nil, fmt.Errorf("%w: PikPak 创建上传任务未返回文件 ID", provider.ErrRecoveryRequired)
	}
	if created.File.Name == "" {
		created.File.Name = name
	}
	if created.File.Kind == "" {
		created.File.Kind = kindFile
	}
	if created.File.ParentID == "" {
		created.File.ParentID = parentID
	}
	if created.File.Size == 0 && size > 0 {
		created.File.Size = Int64(size)
	}
	if created.File.Phase == "" && created.Resumable == nil {
		created.File.Phase = phaseComplete
	}
	return &created, nil
}

func (c *Client) deletePendingFile(ctx context.Context, fileID string) error {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return nil
	}
	return c.batchAction(ctx, "清理未完成上传", "batchDelete", []string{fileID}, "")
}

func (c *Client) waitUploadedEntry(ctx context.Context, parentID, parentRel, fileID, name string, size int64) (provider.RemoteEntry, error) {
	for attempt := 0; attempt < 5; attempt++ {
		if strings.TrimSpace(fileID) != "" {
			file, err := c.getFile(ctx, fileID)
			if err == nil && (file.Phase == "" || file.Phase == phaseComplete) {
				entry, entryErr := c.entryFromFile(file, parentRel, parentID)
				if entryErr == nil {
					if entry.IsDir || entry.Size != size {
						return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 上传结果 %q 大小或类型不一致", provider.ErrRecoveryRequired, entry.RelPath)
					}
					return entry, nil
				}
			} else if err != nil && !errors.Is(err, provider.ErrNotFound) {
				return provider.RemoteEntry{}, err
			}
		}
		entry, err := c.findChild(provider.WithFreshMetadata(ctx), parentID, parentRel, name)
		if err == nil {
			if entry.IsDir || entry.Size != size {
				return provider.RemoteEntry{}, fmt.Errorf("%w: PikPak 上传结果 %q 大小或类型不一致", provider.ErrRecoveryRequired, entry.RelPath)
			}
			return entry, nil
		}
		if !errors.Is(err, provider.ErrNotFound) {
			return provider.RemoteEntry{}, err
		}
		if attempt < 4 {
			if sleepErr := sleepContext(ctx, time.Duration(attempt+1)*400*time.Millisecond); sleepErr != nil {
				return provider.RemoteEntry{}, sleepErr
			}
		}
	}
	return provider.RemoteEntry{}, fmt.Errorf("%w: 无法确认 PikPak 上传文件 %q", provider.ErrRecoveryRequired, parentRel+"/"+name)
}

func (c *Client) multipartPartSize(size int64, override int64) (int64, error) {
	partSize := override
	if partSize <= 0 {
		partSize = c.partSize
	}
	if partSize <= 0 {
		partSize = defaultPartSize
	}
	if minimum := (size + maxParts - 1) / maxParts; minimum > partSize {
		partSize = ((minimum + minUploadPartSize - 1) / minUploadPartSize) * minUploadPartSize
	}
	if partSize < 1 {
		return 0, errors.New("PikPak 分片大小无效")
	}
	if partSize > maxUploadPartSize {
		return 0, errors.New("PikPak 分片大小超过 5 GiB")
	}
	if (size+partSize-1)/partSize > maxParts {
		return 0, errors.New("PikPak 分片数量超过 10000")
	}
	return partSize, nil
}

func completedParts(parts map[int]string) []completedPart {
	out := make([]completedPart, 0, len(parts))
	for number, etag := range parts {
		out = append(out, completedPart{PartNumber: number, ETag: etag})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PartNumber < out[j].PartNumber })
	return out
}

func completedPartsFromState(parts []completedPart) []completedPart {
	byNumber := make(map[int]string, len(parts))
	for _, part := range parts {
		if part.PartNumber > 0 && strings.TrimSpace(part.ETag) != "" {
			byNumber[part.PartNumber] = part.ETag
		}
	}
	return completedParts(byNumber)
}
