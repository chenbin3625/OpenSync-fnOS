package quark

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type ossErrorXML struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

type ossPartError struct {
	PartNumber int
	StatusCode int
	Code       string
	Body       string
}

func (e *ossPartError) Error() string {
	return fmt.Sprintf("OSS part #%d PUT failed (HTTP %d, code=%s): %s", e.PartNumber, e.StatusCode, e.Code, e.Body)
}

type ossCommitError struct {
	StatusCode int
	Code       string
	Body       string
}

func (e *ossCommitError) Error() string {
	if e.StatusCode < 200 || e.StatusCode >= 300 {
		return fmt.Sprintf("OSS CompleteMultipartUpload failed (HTTP %d, code=%s): %s", e.StatusCode, e.Code, e.Body)
	}
	return fmt.Sprintf("OSS CompleteMultipartUpload returned error (code=%s): %s", e.Code, e.Body)
}

func parseOSSErrorCode(body []byte) string {
	var parsed ossErrorXML
	if err := xml.Unmarshal(body, &parsed); err == nil {
		return strings.TrimSpace(parsed.Code)
	}
	return ""
}

// isOSSSessionInvalidError reports whether err indicates a poisoned, expired,
// or out-of-sync sequential multipart upload session on Alibaba Cloud OSS that
// cannot be resumed with the same uploadId and must be restarted via upload/pre.
func isOSSSessionInvalidError(err error) bool {
	if errors.Is(err, provider.ErrNotFound) {
		return true
	}
	var pe *ossPartError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "PartNotSequential", "PartAlreadyExist", "NoSuchUpload", "InvalidPart", "InvalidPartOrder":
			return true
		}
		if pe.StatusCode == http.StatusNotFound || pe.StatusCode == http.StatusConflict {
			return true
		}
	}
	var ce *ossCommitError
	if errors.As(err, &ce) {
		switch ce.Code {
		case "PartNotSequential", "PartAlreadyExist", "NoSuchUpload", "InvalidPart", "InvalidPartOrder":
			return true
		}
		if ce.StatusCode == http.StatusNotFound || ce.StatusCode == http.StatusConflict {
			return true
		}
	}
	return false
}

type uploadResumeState struct {
	ParentFID  string         `json:"parent_fid"`
	FileName   string         `json:"file_name"`
	Size       int64          `json:"size"`
	MD5        string         `json:"md5"`
	SHA1       string         `json:"sha1"`
	TaskID     string         `json:"task_id"`
	FID        string         `json:"fid,omitempty"`
	UploadID   string         `json:"upload_id"`
	ObjKey     string         `json:"obj_key"`
	UploadURL  string         `json:"upload_url"`
	Bucket     string         `json:"bucket"`
	AuthInfo   string         `json:"auth_info"`
	FormatType string         `json:"format_type"`
	Callback   upCallback     `json:"callback"`
	PartSize   int64          `json:"part_size"`
	Parts      []UploadedPart `json:"parts"`
}

func buildUploadResumeState(
	parentFID, fileName string,
	size int64,
	md5Hex, sha1Hex string,
	sess uploadSessionParams,
	parts []UploadedPart,
) uploadResumeState {
	copied := make([]UploadedPart, len(parts))
	copy(copied, parts)
	return uploadResumeState{
		ParentFID:  parentFID,
		FileName:   fileName,
		Size:       size,
		MD5:        strings.ToLower(md5Hex),
		SHA1:       strings.ToLower(sha1Hex),
		TaskID:     sess.TaskID,
		FID:        sess.FID,
		UploadID:   sess.UploadID,
		ObjKey:     sess.ObjKey,
		UploadURL:  sess.UploadURL,
		Bucket:     sess.Bucket,
		AuthInfo:   sess.AuthInfo,
		FormatType: sess.FormatType,
		Callback:   sess.Callback,
		PartSize:   sess.PartSize,
		Parts:      copied,
	}
}

// contiguousETagPrefix returns the maximal contiguous 1..N prefix of uploaded
// parts with non-empty ETags, required by Alibaba Cloud OSS sequential uploads.
func contiguousETagPrefix(parts []UploadedPart) []UploadedPart {
	if len(parts) == 0 {
		return nil
	}
	byNum := make(map[int]string, len(parts))
	for _, p := range parts {
		etag := strings.TrimSpace(p.ETag)
		if p.PartNumber <= 0 || etag == "" {
			continue
		}
		byNum[p.PartNumber] = etag
	}
	var prefix []UploadedPart
	for n := 1; ; n++ {
		etag, ok := byNum[n]
		if !ok {
			break
		}
		prefix = append(prefix, UploadedPart{
			PartNumber: n,
			ETag:       etag,
		})
	}
	return prefix
}

func saveUploadResumeState(statePath string, state uploadResumeState) error {
	statePath = strings.TrimSpace(statePath)
	if statePath == "" {
		return nil
	}
	dir := filepath.Dir(statePath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".quark-upload-resume-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, statePath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func loadUploadResumeState(statePath string) (uploadResumeState, bool) {
	statePath = strings.TrimSpace(statePath)
	if statePath == "" {
		return uploadResumeState{}, false
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		return uploadResumeState{}, false
	}
	var st uploadResumeState
	if err := json.Unmarshal(data, &st); err != nil {
		return uploadResumeState{}, false
	}
	return st, true
}

func removeUploadResumeState(statePath string) {
	statePath = strings.TrimSpace(statePath)
	if statePath == "" {
		return
	}
	_ = os.Remove(statePath)
}

// ComputeMD5AndSHA1 reads r once and returns lowercase hex MD5, SHA1, and total bytes read.
func ComputeMD5AndSHA1(r io.Reader) (md5Hex string, sha1Hex string, size int64, err error) {
	return computeMD5AndSHA1Context(context.Background(), r)
}

func computeMD5AndSHA1Context(ctx context.Context, r io.Reader) (md5Hex string, sha1Hex string, size int64, err error) {
	md5h := md5.New()
	sha1h := sha1.New()
	buf := make([]byte, 256<<10)
	mw := io.MultiWriter(md5h, sha1h)
	for {
		if err := ctx.Err(); err != nil {
			return "", "", size, err
		}
		n, readErr := r.Read(buf)
		if n > 0 {
			if _, wErr := mw.Write(buf[:n]); wErr != nil {
				return "", "", size, wErr
			}
			size += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", "", size, readErr
		}
	}
	return hex.EncodeToString(md5h.Sum(nil)), hex.EncodeToString(sha1h.Sum(nil)), size, nil
}

func detectMimeType(fileName string) string {
	ext := strings.ToLower(path.Ext(fileName))
	if ext != "" {
		if mt := mime.TypeByExtension(ext); mt != "" {
			if idx := strings.IndexByte(mt, ';'); idx >= 0 {
				mt = mt[:idx]
			}
			mt = strings.TrimSpace(mt)
			if mt != "" {
				return mt
			}
		}
	}
	return "application/octet-stream"
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

const quarkNameConflictCode = "23008"

func isQuarkNameConflict(err error) bool {
	return err != nil && strings.Contains(err.Error(), quarkNameConflictCode)
}

// Put implements provider.Backend by uploading r to remotePath via Quark/UC's rapid/multipart
// protocol with atomic overwrite replacement when a file already exists at remotePath.
func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	norm := normalizePath(remotePath)
	if norm == "" {
		return provider.RemoteEntry{}, errors.New("quark put requires a non-empty file path")
	}
	parentPath, fileName := splitParentBase(norm)
	if !isSafeEntryName(fileName) {
		return provider.RemoteEntry{}, fmt.Errorf("invalid quark file name %q", fileName)
	}
	parentFID, err := c.ResolvePath(ctx, parentPath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}

	var oldFID string
	if existing, statErr := c.statInDir(ctx, parentFID, parentPath, fileName); statErr == nil {
		if existing.IsDir() {
			return provider.RemoteEntry{}, fmt.Errorf("target path %q is a directory", norm)
		}
		oldFID = existing.FID
	} else if !errors.Is(statErr, provider.ErrNotFound) {
		return provider.RemoteEntry{}, statErr
	}

	uploadName := fileName
	usingTempName := oldFID != "" || (provider.DirectorySnapshotEnabled(ctx) && c.profile.Name == ProviderQuark && c.rootFID == RootFID && !c.pathLookupUnavailable.Load())
	resumePath := provider.UploadResumePathFromContext(ctx)
	if usingTempName {
		if resumePath != "" {
			if saved, ok := loadUploadResumeState(resumePath); ok &&
				saved.ParentFID == parentFID &&
				strings.HasPrefix(saved.FileName, ".opensync-up-") &&
				strings.HasSuffix(saved.FileName, "-"+fileName) &&
				strings.TrimSpace(saved.TaskID) != "" &&
				strings.TrimSpace(saved.UploadID) != "" {
				uploadName = saved.FileName
			}
		}
		if uploadName == fileName {
			uploadName = ".opensync-up-" + randomHex(6) + "-" + fileName
		}
	}

	res, err := c.Upload(ctx, parentFID, uploadName, r, size, modTime)
	if err != nil {
		return provider.RemoteEntry{}, err
	}

	finalFID, err := c.finalizeOverwriteSwap(ctx, parentFID, norm, fileName, uploadName, oldFID, res.FID, usingTempName)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	res.FID = finalFID

	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}
	entrySize := res.Size
	if entrySize < 0 {
		entrySize = size
	}
	hashAlgo := provider.HashNone
	if res.MD5 != "" {
		hashAlgo = provider.HashMD5
	}
	entry := provider.RemoteEntry{
		RemoteID: res.FID,
		ParentID: parentFID,
		Name:     fileName,
		RelPath:  norm,
		IsDir:    false,
		Size:     entrySize,
		ModTime:  modTime.UTC(),
		HashAlgo: hashAlgo,
		Hash:     res.MD5,
	}
	if provider.FreshMetadataRequired(ctx) || finalFID == "" {
		if current, lookupErr := c.lookupPath(ctx, norm); !errors.Is(lookupErr, provider.ErrUnsupported) {
			if lookupErr != nil {
				c.dirCache.invalidate(parentFID)
				return provider.RemoteEntry{}, lookupErr
			}
			if current.FID != finalFID || current.PdirFID != parentFID {
				c.dirCache.invalidate(parentFID)
				return provider.RemoteEntry{}, fmt.Errorf("%w: uploaded path %q changed", provider.ErrRemoteChanged, norm)
			}
			c.dirCache.upsert(parentFID, current)
			entry = itemToRemoteEntry(current, parentFID, norm)
		}
	}
	return entry, nil
}

func (c *Client) finalizeOverwriteSwap(
	ctx context.Context,
	parentFID, cleanTarget, targetName, uploadName, oldFID, newFID string,
	usingTempName bool,
) (string, error) {
	c.fidCache.DeletePrefix(cleanTarget)
	if !usingTempName {
		if newFID != "" {
			c.fidCache.Put(cleanTarget, newFID)
		}
		return newFID, nil
	}

	// Locate newly uploaded temp file if upload/finish or update/hash omitted its FID.
	if newFID == "" {
		c.dirCache.invalidate(parentFID)
		items, err := c.ListDir(ctx, parentFID)
		if err != nil {
			return "", err
		}
		for _, item := range items {
			if item.FileName == uploadName {
				newFID = item.FID
				break
			}
		}
	}
	if newFID == "" {
		return "", fmt.Errorf("failed to locate uploaded temp file %q for overwrite swap", uploadName)
	}
	backupName := ""
	if oldFID != "" && oldFID != newFID {
		backupName = ".opensync.tmp.swap.quark." + randomHex(16)
		if err := c.Rename(ctx, oldFID, backupName); err != nil {
			recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if info, infoErr := c.lookupFileFID(recoveryCtx, oldFID); infoErr != nil || info.FileName != backupName {
				c.dirCache.invalidate(parentFID)
				return "", fmt.Errorf("%w: stage original %q as %q: %v", provider.ErrRecoveryRequired, targetName, backupName, err)
			}
		}
	}
	if publishErr := c.Rename(ctx, newFID, targetName); publishErr != nil {
		recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		published := false
		if info, infoErr := c.lookupFileFID(recoveryCtx, newFID); infoErr == nil && info.FileName == targetName && info.PdirFID == parentFID {
			published = true
		}
		if !published {
			c.dirCache.invalidate(parentFID)
			if backupName != "" {
				if restoreErr := c.Rename(recoveryCtx, oldFID, targetName); restoreErr != nil {
					return "", fmt.Errorf("%w: publication of %q failed; original retained at %q: %v", provider.ErrRecoveryRequired, targetName, backupName, errors.Join(publishErr, restoreErr))
				}
			}
			_ = c.DeleteFIDs(recoveryCtx, []string{newFID})
			if isQuarkNameConflict(publishErr) {
				return "", fmt.Errorf("%w: %q already exists in the remote directory", provider.ErrRemoteChanged, targetName)
			}
			return "", fmt.Errorf("publish uploaded file %q: %w", targetName, publishErr)
		}
	}
	c.dirCache.rename(newFID, targetName)
	c.fidCache.DeletePrefix(cleanTarget)
	c.fidCache.Put(cleanTarget, newFID)
	if backupName != "" {
		// The replacement is already published; finish removing the staged original even
		// when the run was cancelled, otherwise the swap file blocks every later scan.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := c.DeleteFIDs(cleanupCtx, []string{oldFID}); err != nil {
			c.dirCache.invalidate(parentFID)
			// The replacement is live, so retrying this upload would only stage another
			// backup. Let the next remote scan recover the leftover swap instead.
			return "", fmt.Errorf("%w: replacement %q published; original retained at %q: %w", provider.ErrRecoveryRequired, targetName, backupName, err)
		}
		c.dirCache.remove([]string{oldFID})
	}
	return newFID, nil
}

type uploadSessionParams struct {
	TaskID     string
	FID        string
	UploadID   string
	ObjKey     string
	UploadURL  string
	Bucket     string
	AuthInfo   string
	FormatType string
	Callback   upCallback
	PartSize   int64
}

// Upload executes Quark/UC's upload protocol:
//  1. POST /1/clouddrive/file/upload/pre
//  2. POST /1/clouddrive/file/update/hash (rapid upload / 秒传 check; skipped for >32 MiB non-seekable streams)
//  3. Sequential OSS multipart upload: POST /1/clouddrive/file/upload/auth + PUT chunk to OSS ->
//     POST /1/clouddrive/file/upload/auth (POST CompleteMultipartUpload) + POST XML to OSS ->
//     POST /1/clouddrive/file/upload/finish
//
// Zero-spill behavior:
//   - io.ReadSeeker inputs compute MD5+SHA1 in one pass and rewind with zero temp files.
//   - Non-seekable streams with known declaredSize > 32 MiB stream directly into partSize OSS
//     chunks without full buffering or temp files.
//   - Non-seekable streams with known declaredSize <= 32 MiB buffer in memory for rapid upload.
//   - Unknown-size (declaredSize < 0) non-seekable streams spool to a private temp file cleaned up via defer.
func (c *Client) Upload(ctx context.Context, parentFID, fileName string, r io.Reader, declaredSize int64, modTime time.Time) (result *UploadResult, uploadErr error) {
	if strings.TrimSpace(parentFID) == "" {
		parentFID = c.rootFID
	}
	if strings.TrimSpace(fileName) == "" {
		return nil, errors.New("quark upload requires a non-empty file name")
	}
	if r == nil {
		return nil, errors.New("quark upload reader must not be nil")
	}
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}
	defer func() {
		if uploadErr != nil || result == nil || result.FID == "" {
			c.dirCache.invalidate(parentFID)
			return
		}
		file := true
		c.dirCache.upsert(parentFID, FileItem{
			FID: result.FID, PdirFID: parentFID, FileName: fileName, File: &file,
			Size: result.Size, MD5: result.MD5, SHA1: result.SHA1,
		})
	}()

	rapidLimit := c.streamRapidLimit
	if rapidLimit <= 0 {
		rapidLimit = defaultStreamInMemoryRapidLimit
	}

	// Fast path 1: seekable reader -> single-pass MD5+SHA1 + rewind, zero temp files.
	// When r implements provider.UploadSource, hash directly from the unthrottled
	// ReaderAt at full disk speed so local rapid-upload hashing never consumes
	// network bandwidth tokens or skews transfer progress.
	if rs, ok := r.(io.ReadSeeker); ok {
		if startPos, seekErr := rs.Seek(0, io.SeekCurrent); seekErr == nil {
			var (
				md5Hex, sha1Hex string
				actualSize      int64
				err             error
				upSrc           provider.UploadSource
			)
			if src, okSrc := r.(provider.UploadSource); okSrc && declaredSize >= 0 {
				if ra := src.UnthrottledReaderAt(); ra != nil {
					upSrc = src
					md5Hex, sha1Hex, actualSize, err = computeMD5AndSHA1Context(ctx, io.NewSectionReader(ra, startPos, declaredSize))
				}
			}
			if upSrc == nil {
				md5Hex, sha1Hex, actualSize, err = computeMD5AndSHA1Context(ctx, rs)
				if err == nil {
					if _, seekBackErr := rs.Seek(startPos, io.SeekStart); seekBackErr != nil {
						return nil, fmt.Errorf("rewind seekable upload reader: %w", seekBackErr)
					}
				}
			}
			if err != nil {
				return nil, fmt.Errorf("compute quark upload hashes: %w", err)
			}
			if declaredSize >= 0 && actualSize != declaredSize {
				return nil, fmt.Errorf("quark upload source size changed: expected %d, read %d", declaredSize, actualSize)
			}
			res, err := c.uploadReplayable(ctx, parentFID, fileName, md5Hex, sha1Hex, actualSize, modTime, rs, startPos)
			if err == nil && res != nil && res.RapidUpload && upSrc != nil && actualSize > 0 {
				upSrc.ReportProgress(actualSize)
			}
			return res, err
		}
	}

	// Fast path 2: non-seekable stream with known large size (> 32 MiB) -> direct chunk streaming,
	// zero full buffering and zero temp files (skips rapid-upload check).
	if declaredSize > rapidLimit {
		res, err := c.uploadStreamingLarge(ctx, parentFID, fileName, r, declaredSize, modTime)
		return res, err
	}

	// Path 3: non-seekable stream with known size <= rapidLimit (4 MiB default) -> buffer via transfer budget for rapid upload.
	if declaredSize >= 0 {
		buf, release, err := provider.AcquireTransferBuffer(ctx, int(declaredSize))
		if err != nil {
			return nil, fmt.Errorf("申请夸克上传内存: %w", err)
		}
		defer release()
		data := buf[:declaredSize]
		n, err := io.ReadFull(r, data)
		if err != nil && !(declaredSize == 0 && errors.Is(err, io.EOF)) {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, fmt.Errorf("quark upload stream length mismatch: declared %d, read %d", declaredSize, n)
			}
			return nil, fmt.Errorf("buffer quark upload stream: %w", err)
		}
		var extra [1]byte
		if en, eErr := io.ReadFull(r, extra[:]); en > 0 {
			return nil, fmt.Errorf("quark upload stream length mismatch: declared %d, read more", declaredSize)
		} else if eErr != io.EOF {
			return nil, fmt.Errorf("buffer quark upload stream: %w", eErr)
		}
		mSum := md5.Sum(data)
		sSum := sha1.Sum(data)
		md5Hex := hex.EncodeToString(mSum[:])
		sha1Hex := hex.EncodeToString(sSum[:])
		res, err := c.uploadReplayable(ctx, parentFID, fileName, md5Hex, sha1Hex, declaredSize, modTime, bytes.NewReader(data), 0)
		return res, err
	}

	// Path 4: unknown-size (declaredSize < 0) non-seekable stream -> spool to temp file with defer cleanup.
	tmp, err := os.CreateTemp("", "opensync-quark-upload-*")
	if err != nil {
		return nil, fmt.Errorf("create quark upload temp spool: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	md5h := md5.New()
	sha1h := sha1.New()
	actualSize, copyErr := io.Copy(io.MultiWriter(md5h, sha1h, tmp), r)
	if copyErr != nil {
		return nil, fmt.Errorf("spool unknown-size quark upload: %w", copyErr)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind spooled quark upload: %w", err)
	}
	md5Hex := hex.EncodeToString(md5h.Sum(nil))
	sha1Hex := hex.EncodeToString(sha1h.Sum(nil))
	res, err := c.uploadReplayable(ctx, parentFID, fileName, md5Hex, sha1Hex, actualSize, modTime, tmp, 0)
	return res, err
}

func (c *Client) upPre(ctx context.Context, parentFID, fileName, mimeType string, size int64, modTime time.Time) (uploadSessionParams, bool, error) {
	nowMs := modTime.UTC().UnixMilli()
	if nowMs <= 0 {
		nowMs = time.Now().UTC().UnixMilli()
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	prePayload := map[string]any{
		"ccp_hash_update": true,
		"dir_name":        "",
		"file_name":       fileName,
		"format_type":     mimeType,
		"l_created_at":    nowMs,
		"l_updated_at":    nowMs,
		"pdir_fid":        parentFID,
		"size":            size,
	}
	preEnv, err := c.doJSON(ctx, http.MethodPost, "/1/clouddrive/file/upload/pre", nil, prePayload)
	if err != nil {
		return uploadSessionParams{}, false, fmt.Errorf("quark upload/pre: %w", err)
	}

	var preData struct {
		TaskID     string     `json:"task_id"`
		Finish     bool       `json:"finish"`
		FID        string     `json:"fid"`
		UploadID   string     `json:"upload_id"`
		ObjKey     string     `json:"obj_key"`
		UploadURL  string     `json:"upload_url"`
		Bucket     string     `json:"bucket"`
		AuthInfo   string     `json:"auth_info"`
		FormatType string     `json:"format_type"`
		Callback   upCallback `json:"callback"`
	}
	if len(preEnv.Data) > 0 {
		if err := json.Unmarshal(preEnv.Data, &preData); err != nil {
			return uploadSessionParams{}, false, fmt.Errorf("decode quark upload/pre data: %w", err)
		}
	}
	var preMeta struct {
		PartSize int64 `json:"part_size"`
	}
	if len(preEnv.Metadata) > 0 {
		_ = json.Unmarshal(preEnv.Metadata, &preMeta)
	}

	partSize := preMeta.PartSize
	if partSize <= 0 {
		partSize = DefaultPartSize
	}
	if c.partSizeOverride > 0 && (preMeta.PartSize <= 0 || c.partSizeOverride < partSize) {
		partSize = c.partSizeOverride
	}

	fmtType := strings.TrimSpace(preData.FormatType)
	if fmtType == "" {
		fmtType = mimeType
	}

	sess := uploadSessionParams{
		TaskID:     preData.TaskID,
		FID:        preData.FID,
		UploadID:   preData.UploadID,
		ObjKey:     preData.ObjKey,
		UploadURL:  preData.UploadURL,
		Bucket:     preData.Bucket,
		AuthInfo:   preData.AuthInfo,
		FormatType: fmtType,
		Callback:   preData.Callback,
		PartSize:   partSize,
	}
	return sess, preData.Finish, nil
}

func (c *Client) upHash(ctx context.Context, taskID, md5Hex, sha1Hex string) (finish bool, fid string, err error) {
	hashPayload := map[string]any{
		"md5":     strings.ToLower(md5Hex),
		"sha1":    strings.ToLower(sha1Hex),
		"task_id": taskID,
	}
	hashEnv, err := c.doJSON(ctx, http.MethodPost, "/1/clouddrive/file/update/hash", nil, hashPayload)
	if err != nil {
		return false, "", fmt.Errorf("quark file/update/hash: %w", err)
	}
	var hashData struct {
		Finish bool   `json:"finish"`
		FID    string `json:"fid"`
	}
	if len(hashEnv.Data) > 0 {
		if err := json.Unmarshal(hashEnv.Data, &hashData); err != nil {
			return false, "", fmt.Errorf("decode quark file/update/hash data: %w", err)
		}
	}
	return hashData.Finish, hashData.FID, nil
}

func (c *Client) upAuth(ctx context.Context, taskID, authInfo, authMeta string) (authKey string, uploadURLOverride string, err error) {
	authPayload := map[string]any{
		"auth_info": authInfo,
		"auth_meta": authMeta,
		"task_id":   taskID,
	}
	authEnv, err := c.doJSON(ctx, http.MethodPost, "/1/clouddrive/file/upload/auth", nil, authPayload)
	if err != nil {
		return "", "", fmt.Errorf("quark upload/auth: %w", err)
	}
	var authData struct {
		AuthKey   string `json:"auth_key"`
		UploadURL string `json:"upload_url"`
	}
	if len(authEnv.Data) > 0 {
		if err := json.Unmarshal(authEnv.Data, &authData); err != nil {
			return "", "", fmt.Errorf("decode quark upload/auth: %w", err)
		}
	}
	if strings.TrimSpace(authData.AuthKey) == "" {
		return "", "", errors.New("quark upload/auth returned empty auth_key")
	}
	return authData.AuthKey, strings.TrimSpace(authData.UploadURL), nil
}

func (c *Client) upFinish(ctx context.Context, objKey, taskID string) (string, error) {
	finishPayload := map[string]any{
		"obj_key": objKey,
		"task_id": taskID,
	}
	finishEnv, err := c.doJSON(ctx, http.MethodPost, "/1/clouddrive/file/upload/finish", nil, finishPayload)
	if err != nil {
		return "", fmt.Errorf("quark upload/finish: %w", err)
	}
	var finishData struct {
		FID string `json:"fid"`
	}
	if len(finishEnv.Data) > 0 {
		_ = json.Unmarshal(finishEnv.Data, &finishData)
	}
	return finishData.FID, nil
}

func (c *Client) uploadReplayable(
	ctx context.Context,
	parentFID, fileName, md5Hex, sha1Hex string,
	actualSize int64,
	modTime time.Time,
	replay io.ReadSeeker,
	startPos int64,
) (*UploadResult, error) {
	mimeType := detectMimeType(fileName)
	resumePath := provider.UploadResumePathFromContext(ctx)

	// Allow at most 1 automatic fresh-session restart if Alibaba Cloud OSS rejects
	// a session as out-of-sync / expired (PartNotSequential, PartAlreadyExist, NoSuchUpload, etc.).
	for sessionAttempt := 0; sessionAttempt < 2; sessionAttempt++ {
		var (
			sess      uploadSessionParams
			doneParts []UploadedPart
			resumed   bool
		)

		if sessionAttempt == 0 && resumePath != "" {
			if saved, ok := loadUploadResumeState(resumePath); ok &&
				saved.ParentFID == parentFID &&
				saved.FileName == fileName &&
				saved.Size == actualSize &&
				strings.EqualFold(saved.MD5, md5Hex) &&
				(saved.SHA1 == "" || strings.EqualFold(saved.SHA1, sha1Hex)) &&
				strings.TrimSpace(saved.TaskID) != "" &&
				strings.TrimSpace(saved.UploadID) != "" &&
				strings.TrimSpace(saved.ObjKey) != "" &&
				strings.TrimSpace(saved.UploadURL) != "" &&
				saved.PartSize > 0 {
				prefix := contiguousETagPrefix(saved.Parts)
				validParts := true
				if actualSize == 0 {
					validParts = len(prefix) <= 1
				} else {
					totalParts := int((actualSize + saved.PartSize - 1) / saved.PartSize)
					validParts = len(prefix) <= totalParts
				}
				if validParts {
					sess = uploadSessionParams{
						TaskID:     saved.TaskID,
						FID:        saved.FID,
						UploadID:   saved.UploadID,
						ObjKey:     saved.ObjKey,
						UploadURL:  saved.UploadURL,
						Bucket:     saved.Bucket,
						AuthInfo:   saved.AuthInfo,
						FormatType: saved.FormatType,
						Callback:   saved.Callback,
						PartSize:   saved.PartSize,
					}
					doneParts = prefix
					resumed = true
				} else {
					removeUploadResumeState(resumePath)
				}
			}
		}

		if !resumed {
			if sessionAttempt > 0 {
				if _, err := replay.Seek(startPos, io.SeekStart); err != nil {
					return nil, fmt.Errorf("rewind upload reader for session retry: %w", err)
				}
			}

			// Step 1: upload/pre
			var preFinished bool
			var err error
			sess, preFinished, err = c.upPre(ctx, parentFID, fileName, mimeType, actualSize, modTime)
			if err != nil {
				return nil, err
			}
			if preFinished {
				removeUploadResumeState(resumePath)
				return &UploadResult{
					FID:         sess.FID,
					TaskID:      sess.TaskID,
					MD5:         md5Hex,
					SHA1:        sha1Hex,
					Size:        actualSize,
					RapidUpload: true,
				}, nil
			}

			// Step 2: file/update/hash (rapid upload / 秒传 check)
			hashFinished, hashFID, err := c.upHash(ctx, sess.TaskID, md5Hex, sha1Hex)
			if err != nil {
				return nil, err
			}
			if hashFinished {
				removeUploadResumeState(resumePath)
				fid := hashFID
				if fid == "" {
					fid = sess.FID
				}
				return &UploadResult{
					FID:         fid,
					TaskID:      sess.TaskID,
					MD5:         md5Hex,
					SHA1:        sha1Hex,
					Size:        actualSize,
					RapidUpload: true,
				}, nil
			}

			if resumePath != "" {
				_ = saveUploadResumeState(resumePath, buildUploadResumeState(parentFID, fileName, actualSize, md5Hex, sha1Hex, sess, nil))
			}
		}

		// Step 3: Sequential OSS multipart upload + CompleteMultipartUpload commit + upload/finish.
		var skipBytes int64
		if actualSize > 0 && len(doneParts) > 0 {
			skipBytes = int64(len(doneParts)) * sess.PartSize
			if skipBytes > actualSize {
				skipBytes = actualSize
			}
			if _, err := replay.Seek(startPos+skipBytes, io.SeekStart); err != nil {
				return nil, fmt.Errorf("seek upload reader to resume offset %d: %w", skipBytes, err)
			}
		}

		var onPartDone func([]UploadedPart)
		if resumePath != "" {
			onPartDone = func(parts []UploadedPart) {
				_ = saveUploadResumeState(resumePath, buildUploadResumeState(parentFID, fileName, actualSize, md5Hex, sha1Hex, sess, parts))
			}
		}

		var (
			parts      []UploadedPart
			sessionErr error
		)
		if skipBytes == 0 && !(actualSize == 0 && len(doneParts) > 0) {
			replayHash := sha1.New()
			parts, sessionErr = c.uploadPartsFromReader(ctx, sess, io.TeeReader(replay, replayHash), actualSize, doneParts, onPartDone)
			if sessionErr == nil && hex.EncodeToString(replayHash.Sum(nil)) != sha1Hex {
				return nil, errors.New("quark upload source changed after hashing")
			}
		} else {
			parts, sessionErr = c.uploadPartsFromReader(ctx, sess, replay, actualSize, doneParts, onPartDone)
		}

		if sessionErr == nil {
			sessionErr = c.upCommit(ctx, sess, parts)
		}
		if sessionErr != nil {
			if isOSSSessionInvalidError(sessionErr) {
				removeUploadResumeState(resumePath)
				if sessionAttempt == 0 && ctx.Err() == nil {
					continue
				}
			}
			return nil, sessionErr
		}

		finishFID, err := c.upFinish(ctx, sess.ObjKey, sess.TaskID)
		if err != nil {
			if resumed && isOSSSessionInvalidError(err) && sessionAttempt == 0 && ctx.Err() == nil {
				removeUploadResumeState(resumePath)
				continue
			}
			return nil, err
		}
		removeUploadResumeState(resumePath)
		if finishFID == "" {
			finishFID = sess.FID
		}
		return &UploadResult{
			FID:         finishFID,
			TaskID:      sess.TaskID,
			MD5:         md5Hex,
			SHA1:        sha1Hex,
			Size:        actualSize,
			RapidUpload: false,
			Parts:       parts,
		}, nil
	}
	return nil, errors.New("quark upload failed after session retry")
}

func (c *Client) uploadStreamingLarge(
	ctx context.Context,
	parentFID, fileName string,
	r io.Reader,
	declaredSize int64,
	modTime time.Time,
) (*UploadResult, error) {
	mimeType := detectMimeType(fileName)
	sess, preFinished, err := c.upPre(ctx, parentFID, fileName, mimeType, declaredSize, modTime)
	if err != nil {
		return nil, err
	}
	if preFinished {
		return &UploadResult{
			FID:         sess.FID,
			TaskID:      sess.TaskID,
			Size:        declaredSize,
			RapidUpload: true,
		}, nil
	}

	bufSize := sess.PartSize
	if declaredSize < bufSize {
		bufSize = declaredSize
	}
	buf, release, err := provider.AcquireTransferBuffer(ctx, int(bufSize))
	if err != nil {
		return nil, fmt.Errorf("申请夸克上传内存: %w", err)
	}
	defer release()
	hMD5 := md5.New()
	hSHA1 := sha1.New()

	parts := make([]UploadedPart, 0, int((declaredSize+sess.PartSize-1)/sess.PartSize))
	remaining := declaredSize
	partNum := 1

	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.MaybeKeepalive(ctx)
		want := sess.PartSize
		if want > remaining {
			want = remaining
		}
		n, readErr := io.ReadFull(r, buf[:want])
		if readErr != nil {
			return nil, fmt.Errorf("read streaming upload part %d: %w", partNum, readErr)
		}
		chunk := buf[:n]
		_, _ = hMD5.Write(chunk)
		_, _ = hSHA1.Write(chunk)

		etag, upErr := c.uploadOSSPart(ctx, sess, partNum, chunk)
		if upErr != nil {
			return nil, upErr
		}
		parts = append(parts, UploadedPart{
			PartNumber: partNum,
			ETag:       etag,
		})
		remaining -= int64(n)
		partNum++
	}
	var extra [1]byte
	if n, readErr := io.ReadFull(r, extra[:]); n > 0 {
		return nil, errors.New("quark streaming upload source exceeds declared size")
	} else if readErr != io.EOF {
		return nil, fmt.Errorf("verify streaming upload length: %w", readErr)
	}

	if err := c.upCommit(ctx, sess, parts); err != nil {
		return nil, err
	}
	finishFID, err := c.upFinish(ctx, sess.ObjKey, sess.TaskID)
	if err != nil {
		return nil, err
	}
	if finishFID == "" {
		finishFID = sess.FID
	}
	return &UploadResult{
		FID:         finishFID,
		TaskID:      sess.TaskID,
		MD5:         hex.EncodeToString(hMD5.Sum(nil)),
		SHA1:        hex.EncodeToString(hSHA1.Sum(nil)),
		Size:        declaredSize,
		RapidUpload: false,
		Parts:       parts,
	}, nil
}

func (c *Client) uploadPartsFromReader(
	ctx context.Context,
	sess uploadSessionParams,
	r io.Reader,
	totalSize int64,
	doneParts []UploadedPart,
	onPartDone func([]UploadedPart),
) ([]UploadedPart, error) {
	// OSS CompleteMultipartUpload requires at least 1 part even for 0-byte files when rapid upload misses.
	if totalSize == 0 {
		if len(doneParts) > 0 {
			out := make([]UploadedPart, len(doneParts))
			copy(out, doneParts)
			return out, nil
		}
		c.MaybeKeepalive(ctx)
		etag, err := c.uploadOSSPart(ctx, sess, 1, nil)
		if err != nil {
			return nil, err
		}
		parts := []UploadedPart{{PartNumber: 1, ETag: etag}}
		if onPartDone != nil {
			onPartDone(parts)
		}
		return parts, nil
	}

	totalParts := int((totalSize + sess.PartSize - 1) / sess.PartSize)
	parts := make([]UploadedPart, 0, totalParts)
	parts = append(parts, doneParts...)

	uploadedBytes := int64(len(doneParts)) * sess.PartSize
	if uploadedBytes >= totalSize {
		return parts, nil
	}

	remaining := totalSize - uploadedBytes
	partNum := len(doneParts) + 1
	bufSize := min(sess.PartSize, remaining)
	buf, release, err := provider.AcquireTransferBuffer(ctx, int(bufSize))
	if err != nil {
		return nil, fmt.Errorf("申请夸克上传内存: %w", err)
	}
	defer release()

	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.MaybeKeepalive(ctx)

		toRead := min(sess.PartSize, remaining)
		chunk := buf[:toRead]
		if _, readErr := io.ReadFull(r, chunk); readErr != nil {
			return nil, fmt.Errorf("read upload part %d: %w", partNum, readErr)
		}

		etag, err := c.uploadOSSPart(ctx, sess, partNum, chunk)
		if err != nil {
			return nil, err
		}
		parts = append(parts, UploadedPart{
			PartNumber: partNum,
			ETag:       etag,
		})
		if onPartDone != nil {
			onPartDone(parts)
		}
		remaining -= int64(len(chunk))
		partNum++
	}
	return parts, nil
}

func (c *Client) uploadOSSPart(ctx context.Context, sess uploadSessionParams, partNumber int, chunk []byte) (string, error) {
	mimeType := strings.TrimSpace(sess.FormatType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if attempt > 0 {
			delay := time.Duration(attempt*2) * time.Second
			if c.backoff.Initial > 0 && c.backoff.Initial < delay {
				delay = c.backoff.NextDelay(attempt-1, 0)
			}
			if err := SleepBackoff(ctx, provider.JitterDuration(delay)); err != nil {
				return "", err
			}
		}

		gmtDate := time.Now().UTC().Format(http.TimeFormat)
		authMeta := buildPartAuthMeta(mimeType, gmtDate, sess.Bucket, sess.ObjKey, partNumber, sess.UploadID)
		authKey, urlOverride, err := c.upAuth(ctx, sess.TaskID, sess.AuthInfo, authMeta)
		if err != nil {
			lastErr = err
			if errors.Is(err, provider.ErrAuthExpired) || errors.Is(err, provider.ErrNotFound) {
				return "", err
			}
			continue
		}

		targetBaseURL := sess.UploadURL
		if urlOverride != "" {
			targetBaseURL = urlOverride
		}
		partURL, err := buildOSSURL(targetBaseURL, sess.Bucket, sess.ObjKey, url.Values{
			"partNumber": {strconv.Itoa(partNumber)},
			"uploadId":   {sess.UploadID},
		})
		if err != nil {
			return "", fmt.Errorf("build OSS part URL: %w", err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPut, partURL, bytes.NewReader(chunk))
		if err != nil {
			return "", err
		}
		req.ContentLength = int64(len(chunk))
		req.Header.Set("Authorization", authKey)
		req.Header.Set("Content-Type", mimeType)
		req.Header.Set("X-Oss-Date", gmtDate)
		req.Header.Set("X-Oss-User-Agent", ossUserAgent)
		req.Header.Set("Referer", c.profile.Referer)
		req.Header.Set("Origin", c.profile.Origin)

		if err := c.waitRateLimit(ctx); err != nil {
			return "", err
		}
		resp, err := c.streamClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			lastErr = err
			continue
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		_ = resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			rlErr := &provider.RateLimitError{
				RetryAfter: retryAfter,
				Message:    fmt.Sprintf("OSS part #%d PUT rate limited", partNumber),
			}
			retry, err := c.handleRateLimit(ctx, attempt, 3, retryAfter, rlErr)
			if retry {
				lastErr = rlErr
				continue
			}
			return "", err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			pe := &ossPartError{
				PartNumber: partNumber,
				StatusCode: resp.StatusCode,
				Code:       parseOSSErrorCode(respBody),
				Body:       truncateSnippet(string(respBody)),
			}
			lastErr = pe
			if resp.StatusCode == http.StatusForbidden || resp.StatusCode >= 500 {
				continue
			}
			return "", pe
		}

		if c.pacer != nil {
			c.pacer.OnSuccess()
		}
		etag := strings.TrimSpace(resp.Header.Get("ETag"))
		if etag == "" {
			etag = fmt.Sprintf(`"%x"`, md5.Sum(chunk))
		}
		return etag, nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("OSS part #%d PUT failed", partNumber)
}

func (c *Client) upCommit(ctx context.Context, sess uploadSessionParams, parts []UploadedPart) error {
	sorted := make([]UploadedPart, len(parts))
	copy(sorted, parts)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].PartNumber < sorted[j].PartNumber
	})

	type xmlPart struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}
	type completeMultipartUpload struct {
		XMLName xml.Name  `xml:"CompleteMultipartUpload"`
		Parts   []xmlPart `xml:"Part"`
	}
	doc := completeMultipartUpload{Parts: make([]xmlPart, 0, len(sorted))}
	for _, p := range sorted {
		doc.Parts = append(doc.Parts, xmlPart{PartNumber: p.PartNumber, ETag: p.ETag})
	}
	xmlBody, err := xml.Marshal(doc)
	if err != nil {
		return err
	}
	fullXML := append([]byte(xml.Header), xmlBody...)
	sum := md5.Sum(fullXML)
	contentMD5 := base64.StdEncoding.EncodeToString(sum[:])

	callbackB64 := ""
	if sess.Callback.CallbackURL != "" || sess.Callback.CallbackBody != "" {
		cbBytes, err := json.Marshal(sess.Callback)
		if err != nil {
			return err
		}
		callbackB64 = base64.StdEncoding.EncodeToString(cbBytes)
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		gmtDate := time.Now().UTC().Format(http.TimeFormat)
		authMeta := buildCommitAuthMeta(contentMD5, gmtDate, callbackB64, sess.Bucket, sess.ObjKey, sess.UploadID)
		authKey, urlOverride, err := c.upAuth(ctx, sess.TaskID, sess.AuthInfo, authMeta)
		if err != nil {
			return err
		}

		targetBaseURL := sess.UploadURL
		if urlOverride != "" {
			targetBaseURL = urlOverride
		}
		commitURL, err := buildOSSURL(targetBaseURL, sess.Bucket, sess.ObjKey, url.Values{
			"uploadId": {sess.UploadID},
		})
		if err != nil {
			return fmt.Errorf("build OSS commit URL: %w", err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, commitURL, bytes.NewReader(fullXML))
		if err != nil {
			return err
		}
		req.ContentLength = int64(len(fullXML))
		req.Header.Set("Authorization", authKey)
		req.Header.Set("Content-MD5", contentMD5)
		req.Header.Set("Content-Type", "application/xml")
		req.Header.Set("X-Oss-Date", gmtDate)
		req.Header.Set("X-Oss-User-Agent", ossUserAgent)
		if callbackB64 != "" {
			req.Header.Set("X-Oss-Callback", callbackB64)
		}
		req.Header.Set("Referer", c.profile.Referer)
		req.Header.Set("Origin", c.profile.Origin)

		if err := c.waitRateLimit(ctx); err != nil {
			return err
		}
		resp, err := c.streamClient.Do(req)
		if err != nil {
			return fmt.Errorf("OSS CompleteMultipartUpload request failed: %w", err)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			rlErr := &provider.RateLimitError{
				RetryAfter: retryAfter,
				Message:    "OSS CompleteMultipartUpload rate limited",
			}
			retry, err := c.handleRateLimit(ctx, attempt, 3, retryAfter, rlErr)
			if retry {
				lastErr = rlErr
				continue
			}
			return err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return &ossCommitError{
				StatusCode: resp.StatusCode,
				Code:       parseOSSErrorCode(body),
				Body:       truncateSnippet(string(body)),
			}
		}
		if bytes.Contains(body, []byte("<Error>")) {
			return &ossCommitError{
				StatusCode: resp.StatusCode,
				Code:       parseOSSErrorCode(body),
				Body:       truncateSnippet(string(body)),
			}
		}
		if c.pacer != nil {
			c.pacer.OnSuccess()
		}
		return nil
	}
	return lastErr
}

// GetDownloadURL resolves and short-term caches the direct download link for fid
// with singleflight in-flight deduplication.
func (c *Client) GetDownloadURL(ctx context.Context, fid string) (*DownloadLink, error) {
	fid = strings.TrimSpace(fid)
	if fid == "" {
		return nil, errors.New("quark download requires a non-empty fid")
	}

	c.dlCacheMu.Lock()
	if cached, ok := c.dlCache[fid]; ok && time.Now().Before(cached.expireAt) && cached.link.DownloadURL != "" {
		cp := cached.link
		c.dlCacheMu.Unlock()
		return &cp, nil
	}
	if fl, exists := c.dlInFlight[fid]; exists {
		c.dlCacheMu.Unlock()
		select {
		case <-fl.done:
			if fl.err != nil {
				return nil, fl.err
			}
			cp := *fl.link
			return &cp, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	fl := &dlFlight{done: make(chan struct{})}
	c.dlInFlight[fid] = fl
	c.dlCacheMu.Unlock()

	var (
		link *DownloadLink
		err  error
	)
	func() {
		defer func() {
			c.dlCacheMu.Lock()
			delete(c.dlInFlight, fid)
			if err == nil && link != nil && strings.TrimSpace(link.DownloadURL) != "" {
				now := time.Now()
				if _, exists := c.dlCache[fid]; !exists && len(c.dlCache) >= defaultDLCacheCapacity {
					for k, v := range c.dlCache {
						if !now.Before(v.expireAt) {
							delete(c.dlCache, k)
						}
					}
					for len(c.dlCache) >= defaultDLCacheCapacity {
						var oldestKey string
						var oldestExp time.Time
						for k, v := range c.dlCache {
							if oldestKey == "" || v.expireAt.Before(oldestExp) {
								oldestKey = k
								oldestExp = v.expireAt
							}
						}
						delete(c.dlCache, oldestKey)
					}
				}
				c.dlCache[fid] = cachedDownloadLink{
					link:     *link,
					expireAt: now.Add(c.dlTTL),
				}
			}
			c.dlCacheMu.Unlock()
			fl.link = link
			fl.err = err
			close(fl.done)
		}()
		link, err = c.fetchDownloadURL(ctx, fid)
	}()

	if err != nil {
		return nil, err
	}
	cp := *link
	return &cp, nil
}

func (c *Client) evictDownloadURL(fid string) {
	fid = strings.TrimSpace(fid)
	if fid == "" {
		return
	}
	c.dlCacheMu.Lock()
	delete(c.dlCache, fid)
	c.dlCacheMu.Unlock()
}

func (c *Client) fetchDownloadURL(ctx context.Context, fid string) (*DownloadLink, error) {
	payload := map[string]any{
		"fids": []string{fid},
	}
	env, err := c.doJSON(ctx, http.MethodPost, "/1/clouddrive/file/download", nil, payload)
	if err != nil {
		return nil, err
	}
	var links []DownloadLink
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &links); err != nil {
			return nil, fmt.Errorf("decode quark download link: %w", err)
		}
	}
	if len(links) == 0 || strings.TrimSpace(links[0].DownloadURL) == "" {
		return nil, fmt.Errorf("%w: no download URL returned for fid %s", provider.ErrNotFound, fid)
	}
	return &links[0], nil
}

// defaultDownloadSegmentBytes caps each Range response. Quark's CDN throttles
// single responses spanning hundreds of MiB to roughly 100 KB/s, so larger files
// are fetched in bounded sequential segments.
const defaultDownloadSegmentBytes int64 = 50 << 20

// Download opens a streaming GET to the file's download URL with Cookie, Referer,
// an explicit Range request, and automatic 1-time cache eviction + retry on CDN
// HTTP 401/403/412. Files larger than one segment are read in bounded sequential
// ranges to avoid the CDN's large-response throttling.
func (c *Client) Download(ctx context.Context, fid string, offset int64) (io.ReadCloser, error) {
	if offset < 0 {
		return nil, fmt.Errorf("invalid download offset %d", offset)
	}

	link, err := c.GetDownloadURL(ctx, fid)
	if err != nil {
		return nil, err
	}
	segmentBytes := c.downloadSegmentBytes
	if segmentBytes <= 0 {
		segmentBytes = defaultDownloadSegmentBytes
	}
	if link.Size <= segmentBytes {
		body, _, err := c.openDownloadStream(ctx, fid, offset, -1)
		return body, err
	}

	reader := &segmentedDownloadReader{
		client:       c,
		ctx:          ctx,
		fid:          fid,
		offset:       offset,
		size:         link.Size,
		segmentBytes: segmentBytes,
	}
	if err := reader.openNext(); err != nil {
		if errors.Is(err, io.EOF) {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		return nil, err
	}
	return reader, nil
}

// openDownloadStream issues one download request. end < offset requests an open
// ended range; otherwise the request is bounded to [offset, end]. It returns the
// body plus the total object size when the server discloses it.
func (c *Client) openDownloadStream(ctx context.Context, fid string, offset, end int64) (io.ReadCloser, int64, error) {
	for attempt := 0; attempt < 2; attempt++ {
		link, err := c.GetDownloadURL(ctx, fid)
		if err != nil {
			return nil, -1, err
		}

		downloadURL, sameOrigin, validationErr := c.validateDownloadURL(link.DownloadURL)
		if validationErr != nil {
			return nil, -1, validationErr
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL.String(), nil)
		if err != nil {
			return nil, -1, fmt.Errorf("build quark download request: %w", err)
		}
		c.applyDownloadHeaders(req, downloadURL.Hostname(), sameOrigin)
		if end >= offset {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, end))
		} else {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		req.Header.Set("Accept-Encoding", "identity")

		if err := c.waitRateLimit(ctx); err != nil {
			return nil, -1, err
		}
		resp, err := c.streamClient.Do(req)
		if err != nil {
			return nil, -1, fmt.Errorf("execute quark download: %w", err)
		}
		c.cookies.UpdateFromResponse(resp)

		switch resp.StatusCode {
		case http.StatusOK:
			if c.pacer != nil {
				c.pacer.OnSuccess()
			}
			if offset > 0 {
				// Server ignored Range header; advance safely to the requested offset.
				if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
					_ = resp.Body.Close()
					return nil, -1, fmt.Errorf("advance stream to offset %d: %w", offset, err)
				}
			}
			// HTTP 200 carries the whole object from byte 0, even after the
			// offset bytes above were discarded, so ContentLength is already
			// the full object size rather than the remaining range length.
			total := int64(-1)
			if resp.ContentLength >= 0 {
				total = resp.ContentLength
			}
			return resp.Body, total, nil
		case http.StatusPartialContent:
			if c.pacer != nil {
				c.pacer.OnSuccess()
			}
			total := link.Size
			if start, _, parsed, ok := parseContentRange(resp.Header.Get("Content-Range")); ok {
				if start != offset {
					_ = resp.Body.Close()
					return nil, -1, fmt.Errorf("quark download returned range start %d, want %d", start, offset)
				}
				if parsed >= 0 {
					total = parsed
				}
			}
			return resp.Body, total, nil
		case http.StatusRequestedRangeNotSatisfiable:
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if offset == 0 && link.Size == 0 {
				return io.NopCloser(bytes.NewReader(nil)), 0, nil
			}
			if total, ok := parseUnsatisfiedRangeTotal(resp.Header.Get("Content-Range")); ok && offset == total {
				return io.NopCloser(bytes.NewReader(nil)), total, nil
			}
			if link.Size >= 0 && offset == link.Size {
				return io.NopCloser(bytes.NewReader(nil)), link.Size, nil
			}
			return nil, -1, fmt.Errorf("quark download failed with HTTP %d", resp.StatusCode)
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusPreconditionFailed:
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			c.evictDownloadURL(fid)
			if attempt == 0 {
				continue
			}
			// The download URL was obtained through an authenticated API
			// call, so a CDN 401/403/412 means the link itself was rejected
			// (expired signature, hotlink protection, IP mismatch, etc.),
			// not that the saved cookie expired. Returning ErrAuthExpired
			// here would mark the whole connection as expired and stop every
			// task until the user manually tests it again.
			return nil, -1, fmt.Errorf("quark download failed with HTTP %d after refreshing the link", resp.StatusCode)
		case http.StatusTooManyRequests:
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			if c.pacer != nil {
				c.pacer.OnRateLimit(retryAfter)
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return nil, -1, &provider.RateLimitError{
				RetryAfter: retryAfter,
				Message:    "download HTTP 429",
			}
		case http.StatusNotFound:
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			c.evictDownloadURL(fid)
			return nil, -1, fmt.Errorf("%w: download HTTP 404", provider.ErrNotFound)
		default:
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return nil, -1, fmt.Errorf("quark download failed with HTTP %d: %s", resp.StatusCode, truncateSnippet(string(body)))
		}
	}
	return nil, -1, errors.New("quark download failed after refreshing the link")
}

// segmentedDownloadReader presents a sequence of bounded Range responses as one
// continuous io.ReadCloser.
type segmentedDownloadReader struct {
	client        *Client
	ctx           context.Context
	fid           string
	offset        int64
	size          int64
	segmentBytes  int64
	body          io.ReadCloser
	emptySegments int
	closed        bool
}

func (r *segmentedDownloadReader) openNext() error {
	if r.size >= 0 && r.offset >= r.size {
		return io.EOF
	}
	end := int64(-1)
	if r.size >= 0 {
		end = r.offset + r.segmentBytes - 1
		if end >= r.size {
			end = r.size - 1
		}
	}
	body, total, err := r.client.openDownloadStream(r.ctx, r.fid, r.offset, end)
	if err != nil {
		return err
	}
	if total >= 0 {
		r.size = total
	}
	r.body = body
	return nil
}

func (r *segmentedDownloadReader) Read(p []byte) (int, error) {
	if r.closed {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if r.body == nil {
			if err := r.openNext(); err != nil {
				return 0, err
			}
		}
		start := r.offset
		n, err := r.body.Read(p)
		if n > 0 {
			r.offset += int64(n)
			r.emptySegments = 0
		}
		switch {
		case err == nil:
			return n, nil
		case errors.Is(err, io.EOF):
			_ = r.body.Close()
			r.body = nil
			if n > 0 {
				return n, nil
			}
			if r.offset == start {
				r.emptySegments++
				if r.emptySegments >= 3 {
					return 0, io.ErrUnexpectedEOF
				}
			}
			// Fetch the next segment, or surface io.EOF from openNext.
			continue
		default:
			_ = r.body.Close()
			r.body = nil
			return n, err
		}
	}
}

func (r *segmentedDownloadReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if r.body != nil {
		err := r.body.Close()
		r.body = nil
		return err
	}
	return nil
}

// parseContentRange parses "bytes start-end/total". total is -1 when the server
// reports "*".
func parseContentRange(raw string) (start, end, total int64, ok bool) {
	raw = strings.TrimSpace(raw)
	const prefix = "bytes "
	if len(raw) < len(prefix) || !strings.EqualFold(raw[:len(prefix)], prefix) {
		return 0, -1, -1, false
	}
	spec := strings.TrimSpace(raw[len(prefix):])
	slash := strings.LastIndexByte(spec, '/')
	if slash < 0 {
		return 0, -1, -1, false
	}
	rangePart := strings.TrimSpace(spec[:slash])
	dash := strings.IndexByte(rangePart, '-')
	if dash <= 0 {
		return 0, -1, -1, false
	}
	start, err := strconv.ParseInt(strings.TrimSpace(rangePart[:dash]), 10, 64)
	if err != nil || start < 0 {
		return 0, -1, -1, false
	}
	end = -1
	if tail := strings.TrimSpace(rangePart[dash+1:]); tail != "" {
		if v, err := strconv.ParseInt(tail, 10, 64); err == nil && v >= start {
			end = v
		}
	}
	total = -1
	if tail := strings.TrimSpace(spec[slash+1:]); tail != "*" {
		if v, err := strconv.ParseInt(tail, 10, 64); err == nil && v >= 0 {
			total = v
		}
	}
	return start, end, total, true
}

func parseUnsatisfiedRangeTotal(raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	const prefix = "bytes */"
	if len(raw) < len(prefix) || !strings.EqualFold(raw[:len(prefix)], prefix) {
		return -1, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw[len(prefix):]), 10, 64)
	if err != nil || v < 0 {
		return -1, false
	}
	return v, true
}

func (c *Client) applyDownloadHeaders(req *http.Request, host string, sameOrigin bool) {
	req.Header.Set("Referer", c.profile.Referer)
	req.Header.Set("Origin", c.profile.Origin)
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "*/*")
	if sameOrigin || c.downloadHostMayReceiveCookies(host) {
		if cookie := c.cookies.Header(); cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
	}
}

// Open implements provider.Backend by resolving remotePath to its FID and streaming from offset.
func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	norm := normalizePath(remotePath)
	if norm == "" {
		return nil, errors.New("quark open requires a file path")
	}
	fid, err := c.ResolvePath(ctx, norm)
	if err != nil {
		return nil, err
	}
	return c.Download(ctx, fid, offset)
}

func buildOSSCanonicalResource(bucket, objKey string) string {
	key := strings.TrimPrefix(objKey, "/")
	if bucket != "" {
		return "/" + strings.Trim(bucket, "/") + "/" + key
	}
	return "/" + key
}

func buildPartAuthMeta(mimeType, timeStr, bucket, objKey string, partNumber int, uploadID string) string {
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	resource := buildOSSCanonicalResource(bucket, objKey)
	return fmt.Sprintf(
		"PUT\n\n%s\n%s\nx-oss-date:%s\nx-oss-user-agent:%s\n%s?partNumber=%d&uploadId=%s",
		mimeType,
		timeStr,
		timeStr,
		ossUserAgent,
		resource,
		partNumber,
		uploadID,
	)
}

func buildCommitAuthMeta(contentMD5, timeStr, callbackB64, bucket, objKey, uploadID string) string {
	resource := buildOSSCanonicalResource(bucket, objKey)
	if callbackB64 != "" {
		return fmt.Sprintf(
			"POST\n%s\napplication/xml\n%s\nx-oss-callback:%s\nx-oss-date:%s\nx-oss-user-agent:%s\n%s?uploadId=%s",
			contentMD5,
			timeStr,
			callbackB64,
			timeStr,
			ossUserAgent,
			resource,
			uploadID,
		)
	}
	return fmt.Sprintf(
		"POST\n%s\napplication/xml\n%s\nx-oss-date:%s\nx-oss-user-agent:%s\n%s?uploadId=%s",
		contentMD5,
		timeStr,
		timeStr,
		ossUserAgent,
		resource,
		uploadID,
	)
}

func escapeOSSObjectKey(key string) string {
	key = strings.TrimPrefix(key, "/")
	if key == "" {
		return ""
	}
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

// buildOSSURL constructs the Alibaba Cloud OSS upload/commit URL.
// Real OSS hosts use virtual-hosted style (`https://<bucket>.<host>/<escapedKey>`).
// Localhost/IP mock endpoints preserve any explicit base path (e.g. `/oss/<escapedKey>`)
// or use path-style (`http://127.0.0.1:<port>/<bucket>/<escapedKey>`).
func buildOSSURL(uploadURL, bucket, objKey string, query url.Values) (string, error) {
	raw := strings.TrimSpace(uploadURL)
	if raw == "" {
		return "", errors.New("empty OSS upload_url")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}

	cleanKey := strings.TrimPrefix(objKey, "/")
	escapedKey := escapeOSSObjectKey(cleanKey)
	host := u.Hostname()
	isLocalOrIP := host == "localhost" || net.ParseIP(host) != nil

	if isLocalOrIP {
		basePath := strings.TrimRight(u.Path, "/")
		rawBasePath := strings.TrimRight(u.EscapedPath(), "/")
		switch {
		case basePath != "":
			if cleanKey != "" {
				u.Path = basePath + "/" + cleanKey
				u.RawPath = rawBasePath + "/" + escapedKey
			}
		case bucket != "":
			if cleanKey != "" {
				u.Path = "/" + bucket + "/" + cleanKey
				u.RawPath = "/" + url.PathEscape(bucket) + "/" + escapedKey
			} else {
				u.Path = "/" + bucket
				u.RawPath = "/" + url.PathEscape(bucket)
			}
		default:
			u.Path = "/" + cleanKey
			u.RawPath = "/" + escapedKey
		}
	} else {
		if bucket != "" && !strings.HasPrefix(host, bucket+".") {
			u.Host = bucket + "." + u.Host
		}
		u.Path = "/" + cleanKey
		u.RawPath = "/" + escapedKey
	}

	if len(query) > 0 {
		q := u.Query()
		for k, vals := range query {
			q[k] = vals
		}
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}
