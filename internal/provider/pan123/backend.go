package pan123

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Compile-time checks that *Client implements provider.Backend, provider.PacerProvider,
// and provider.VersionedMover.
var (
	_ provider.Backend        = (*Client)(nil)
	_ provider.PacerProvider  = (*Client)(nil)
	_ provider.VersionedMover = (*Client)(nil)
)

func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, provider.ErrNotFound) ||
		errors.Is(err, provider.ErrAuthExpired) ||
		errors.Is(err, provider.ErrRateLimited) ||
		errors.Is(err, provider.ErrCursorExpired) ||
		errors.Is(err, provider.ErrUnsupported) ||
		errors.Is(err, provider.ErrRemoteChanged) ||
		errors.Is(err, provider.ErrRecoveryRequired) {
		return err
	}
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %w", provider.ErrNotFound, err)
	}
	if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrAuthChallenge) {
		return fmt.Errorf("%w: %w", provider.ErrAuthExpired, err)
	}
	if errors.Is(err, ErrRateLimited) {
		var retryAfter time.Duration
		var apiErr *openAPIError
		if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
			retryAfter = apiErr.RetryAfter
		}
		var webErr *webAPIError
		if errors.As(err, &webErr) && webErr.RetryAfter > 0 {
			retryAfter = webErr.RetryAfter
		}
		return &provider.RateLimitError{RetryAfter: retryAfter, Message: err.Error()}
	}
	var apiErr *openAPIError
	if errors.As(err, &apiErr) {
		if apiErr.isUnauthorized() {
			return fmt.Errorf("%w: %w", provider.ErrAuthExpired, err)
		}
		if apiErr.isRateLimited() {
			return &provider.RateLimitError{RetryAfter: apiErr.RetryAfter, Message: err.Error()}
		}
	}
	var webErr *webAPIError
	if errors.As(err, &webErr) {
		if webErr.HTTPStatus == http.StatusUnauthorized || webErr.Code == 401 {
			return fmt.Errorf("%w: %w", provider.ErrAuthExpired, err)
		}
		if webErr.HTTPStatus == http.StatusTooManyRequests || webErr.Code == 429 {
			return &provider.RateLimitError{RetryAfter: webErr.RetryAfter, Message: err.Error()}
		}
	}
	return err
}

func entryToRemoteEntry(e Entry, relPath string) provider.RemoteEntry {
	hashAlgo := provider.HashNone
	hashVal := ""
	if !e.IsDir && e.MD5 != "" {
		hashAlgo = provider.HashMD5
		hashVal = e.MD5
	}
	return provider.RemoteEntry{
		RemoteID: strconv.FormatInt(e.FID, 10),
		ParentID: strconv.FormatInt(e.ParentFID, 10),
		Name:     e.Name,
		RelPath:  relPath,
		IsDir:    e.IsDir,
		Size:     e.Size,
		ModTime:  e.ModTime,
		HashAlgo: hashAlgo,
		Hash:     hashVal,
	}
}

// Capabilities implements provider.Backend.
func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverPan123)
	if c.tpsLimit > 0 {
		caps.DefaultQPS = c.tpsLimit
	}
	return caps
}

// List implements provider.Backend by enumerating direct children under remotePath.
func (c *Client) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	entries, err := c.ListDir(ctx, clean)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]provider.RemoteEntry, 0, len(entries))
	for _, e := range entries {
		childRel := e.Name
		if clean != "" {
			childRel = clean + "/" + e.Name
		}
		out = append(out, entryToRemoteEntry(e, childRel))
	}
	return out, nil
}

// Stat implements provider.Backend by returning metadata for remotePath.
func (c *Client) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{
			RemoteID: strconv.FormatInt(c.rootFID, 10),
			Name:     "",
			RelPath:  "",
			IsDir:    true,
		}, nil
	}
	e, err := c.StatEntry(ctx, clean)
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	return entryToRemoteEntry(e, clean), nil
}

// Put implements provider.Backend with a zero-spill fast path for io.ReaderAt
// and io.ReadSeeker inputs, <= 4 MiB in-memory buffering for small streams, and
// a private temporary file only for larger genuinely non-seekable streams.
func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{}, errors.New("pan123 put requires a non-empty remote path")
	}
	if r == nil {
		return provider.RemoteEntry{}, errors.New("pan123 put reader must not be nil")
	}
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}

	var (
		osFile        *os.File
		ra            io.ReaderAt
		actualSize    int64
		cleanup       func()
		err           error
		throttleBytes func(context.Context, int) error
		onProgress    func(doneBytes int64, speed float64, rapid bool)
	)
	if upSrc, ok := r.(provider.UploadSource); ok && size >= 0 {
		if rawRA := upSrc.UnthrottledReaderAt(); rawRA != nil {
			ra = rawRA
			actualSize = size
			osFile, _ = rawRA.(*os.File)
			throttleBytes = upSrc.ThrottleBytes
			var lastReported atomic.Int64
			onProgress = func(doneBytes int64, _ float64, _ bool) {
				for {
					prev := lastReported.Load()
					if doneBytes <= prev {
						return
					}
					if lastReported.CompareAndSwap(prev, doneBytes) {
						upSrc.ReportProgress(doneBytes - prev)
						return
					}
				}
			}
		}
	}
	if ra == nil {
		osFile, ra, actualSize, cleanup, err = prepareUploadSource(ctx, r, size)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			return provider.RemoteEntry{}, mapError(err)
		}
	}

	resumePath := provider.UploadResumePathFromContext(ctx)
	res, err := c.UploadFile(ctx, clean, UploadFileOptions{
		File:            osFile,
		ReaderAt:        ra,
		Size:            actualSize,
		ModTime:         modTime.UTC(),
		Concurrency:     c.uploadConcurrency,
		ResumeStatePath: resumePath,
		Overwrite:       true,
		ThrottleBytes:   throttleBytes,
		OnProgress:      onProgress,
	})
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}

	hashAlgo := provider.HashNone
	if res.MD5 != "" {
		hashAlgo = provider.HashMD5
	}
	return provider.RemoteEntry{
		RemoteID: strconv.FormatInt(res.FID, 10),
		ParentID: strconv.FormatInt(res.ParentFID, 10),
		Name:     path.Base(clean),
		RelPath:  clean,
		IsDir:    false,
		Size:     res.Size,
		ModTime:  modTime.UTC(),
		HashAlgo: hashAlgo,
		Hash:     res.MD5,
	}, nil
}

// Open implements provider.Backend by streaming remotePath starting at byte offset.
func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	if offset < 0 {
		return nil, fmt.Errorf("invalid open offset: %d", offset)
	}
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return nil, errors.New("pan123 open requires a non-empty file path")
	}

	rangeHeader := ""
	if offset > 0 {
		rangeHeader = fmt.Sprintf("bytes=%d-", offset)
	}
	rc, _, status, err := c.DownloadStream(ctx, clean, rangeHeader, "")
	if err != nil {
		return nil, mapError(err)
	}
	if offset > 0 && status == http.StatusOK {
		if _, copyErr := io.CopyN(io.Discard, rc, offset); copyErr != nil {
			_ = rc.Close()
			if errors.Is(copyErr, io.EOF) {
				return io.NopCloser(bytes.NewReader(nil)), nil
			}
			return nil, fmt.Errorf("skip %d bytes on 200 OK download: %w", offset, copyErr)
		}
	}
	return rc, nil
}

// Mkdir implements provider.Backend by ensuring remotePath and its parents exist.
func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{
			RemoteID: strconv.FormatInt(c.rootFID, 10),
			Name:     "",
			RelPath:  "",
			IsDir:    true,
		}, nil
	}
	fid, err := c.MkdirAll(ctx, clean)
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	parentRel := parentRelPath(clean)
	parentFID, ok := c.cache.getPathFID(parentRel)
	if !ok && parentRel == "" {
		parentFID = c.rootFID
	}
	return provider.RemoteEntry{
		RemoteID: strconv.FormatInt(fid, 10),
		ParentID: strconv.FormatInt(parentFID, 10),
		Name:     path.Base(clean),
		RelPath:  clean,
		IsDir:    true,
		ModTime:  time.Now().UTC(),
	}, nil
}

// Delete implements provider.Backend by trashing remotePath and returning
// provider.ErrNotFound when the entry does not exist.
func (c *Client) Delete(ctx context.Context, remotePath string) error {
	return c.deletePath(ctx, remotePath, nil)
}

func (c *Client) DeleteIfUnchanged(ctx context.Context, remotePath string, expected provider.RemoteEntry) error {
	return c.deletePath(ctx, remotePath, &expected)
}

func (c *Client) deletePath(ctx context.Context, remotePath string, expected *provider.RemoteEntry) error {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return errors.New("cannot delete remote root directory")
	}
	ctx = provider.WithFreshMetadata(ctx)
	entry, err := c.StatEntry(ctx, clean)
	if err != nil {
		return mapError(err)
	}
	if expected != nil {
		if !provider.MatchesRemoteVersion(*expected, entryToRemoteEntry(entry, clean)) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, clean)
		}
		if entry.IsDir {
			children, err := c.ListDirByFID(ctx, entry.FID)
			if err != nil {
				return mapError(err)
			}
			if len(children) != 0 {
				return fmt.Errorf("%w: directory %q is no longer empty", provider.ErrRemoteChanged, clean)
			}
		}
	}
	if err := c.backend.Delete(ctx, entry); err != nil {
		return mapError(err)
	}
	c.cache.invalidateSubtree(entry.ParentFID, clean)
	c.invalidateDownloadCache(entry.FID)
	return nil
}

// Move implements provider.Backend by server-side moving/renaming srcPath to dstPath.
func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	return mapError(c.MoveWithOverwrite(ctx, srcPath, dstPath, true))
}

func hasVersionExpectation(expected provider.RemoteEntry) bool {
	return expected.IsDir ||
		expected.ETag != "" ||
		expected.Size != 0 ||
		expected.RemoteID != "" ||
		expected.ParentID != "" ||
		expected.Hash != "" ||
		!expected.ModTime.IsZero()
}

// MoveIfUnchanged implements provider.VersionedMover by verifying the source
// entry version and destination absence freshly before moving without
// overwriting an existing destination.
func (c *Client) MoveIfUnchanged(ctx context.Context, srcPath, dstPath string, expected provider.RemoteEntry) error {
	srcClean := cleanRelPath(srcPath)
	dstClean := cleanRelPath(dstPath)
	if srcClean == "" || dstClean == "" {
		return mapError(os.ErrPermission)
	}
	freshCtx := provider.WithFreshMetadata(ctx)

	srcEntry, err := c.StatEntry(freshCtx, srcClean)
	if err != nil {
		if hasVersionExpectation(expected) && errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, srcClean)
		}
		return mapError(err)
	}
	if hasVersionExpectation(expected) {
		if !provider.MatchesRemoteVersion(expected, entryToRemoteEntry(srcEntry, srcClean)) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, srcClean)
		}
	}
	if srcClean == dstClean {
		return nil
	}

	if existingDst, statErr := c.StatEntry(freshCtx, dstClean); statErr == nil {
		if existingDst.FID == srcEntry.FID {
			return nil
		}
		return fmt.Errorf("%w: destination %q already exists", provider.ErrRemoteChanged, dstClean)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return mapError(statErr)
	}

	if err := c.MoveWithOverwrite(freshCtx, srcPath, dstPath, false); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: destination %q already exists", provider.ErrRemoteChanged, dstClean)
		}
		return mapError(err)
	}
	return nil
}

// DeltaList implements provider.Backend (123Pan does not expose a native delta cursor).
func (c *Client) DeltaList(ctx context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

// TestConnection implements provider.Backend by verifying account info and root listing.
func (c *Client) TestConnection(ctx context.Context) error {
	_, _, err := c.VerifyAccount(ctx)
	return err
}

// --- Zero-spill upload source adapters ---

// seekReaderAt adapts a concurrency-unsafe io.ReadSeeker into a mutex-protected
// io.ReaderAt anchored at startPos with optional upper bound limit.
type seekReaderAt struct {
	mu       sync.Mutex
	rs       io.ReadSeeker
	startPos int64
	limit    int64 // >= 0 enforces a byte cap relative to startPos; < 0 means unbounded
}

func (s *seekReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("pan123: negative offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	target := p
	capped := false
	if s.limit >= 0 {
		if off >= s.limit {
			return 0, io.EOF
		}
		rem := s.limit - off
		if int64(len(target)) > rem {
			target = p[:rem]
			capped = true
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.rs.Seek(s.startPos+off, io.SeekStart); err != nil {
		return 0, err
	}
	var total int
	for total < len(target) {
		n, err := s.rs.Read(target[total:])
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrUnexpectedEOF
		}
	}
	if capped {
		return total, io.EOF
	}
	return total, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func prepareUploadSource(ctx context.Context, r io.Reader, declaredSize int64) (*os.File, io.ReaderAt, int64, func(), error) {
	// 1. Direct io.ReaderAt fast path (e.g. *os.File, *bytes.Reader) — zero temp files, lock-free concurrency.
	if ra, ok := r.(io.ReaderAt); ok {
		osFile, _ := r.(*os.File)
		if seeker, okS := r.(io.Seeker); okS {
			if startPos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
				if declaredSize >= 0 {
					if startPos == 0 {
						return osFile, ra, declaredSize, nil, nil
					}
					return nil, io.NewSectionReader(ra, startPos, declaredSize), declaredSize, nil, nil
				}
				if endPos, err := seeker.Seek(0, io.SeekEnd); err == nil {
					if _, err := seeker.Seek(startPos, io.SeekStart); err != nil {
						return nil, nil, 0, nil, err
					}
					actualSize := max(endPos-startPos, 0)
					if startPos == 0 {
						return osFile, ra, actualSize, nil, nil
					}
					return nil, io.NewSectionReader(ra, startPos, actualSize), actualSize, nil, nil
				}
			}
		} else if declaredSize >= 0 {
			return osFile, ra, declaredSize, nil, nil
		}
	}

	// 2. io.ReadSeeker zero-spill fast path — mutex-protected seekReaderAt, zero /tmp disk spill.
	if rs, ok := r.(io.ReadSeeker); ok {
		if startPos, err := rs.Seek(0, io.SeekCurrent); err == nil {
			actualSize := declaredSize
			canUse := actualSize >= 0
			if !canUse {
				if endPos, eErr := rs.Seek(0, io.SeekEnd); eErr == nil {
					if _, sErr := rs.Seek(startPos, io.SeekStart); sErr != nil {
						return nil, nil, 0, nil, sErr
					}
					actualSize = max(endPos-startPos, 0)
					canUse = true
				}
			}
			if canUse {
				return nil, &seekReaderAt{
					rs:       rs,
					startPos: startPos,
					limit:    actualSize,
				}, actualSize, nil, nil
			}
		}
	}

	// 3. Genuinely non-seekable io.Reader (e.g. rclone crypt ciphertext stream).
	src := ctxReader{ctx: ctx, r: r}

	// If known to exceed the 4 MiB in-memory threshold, stream straight to a private temp file.
	if declaredSize > maxMemorySpoolBytes {
		return spoolReaderToTempFile(src, nil, declaredSize)
	}

	var mem bytes.Buffer
	if declaredSize > 0 && declaredSize <= maxMemorySpoolBytes {
		mem.Grow(int(declaredSize))
	}
	n, err := io.CopyN(&mem, src, maxMemorySpoolBytes+1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, 0, nil, fmt.Errorf("缓冲上传流失败: %w", err)
	}
	if n <= maxMemorySpoolBytes {
		if declaredSize >= 0 && n != declaredSize {
			return nil, nil, 0, nil, fmt.Errorf("上传流大小不匹配：声明 %d 字节，实际读取 %d 字节", declaredSize, n)
		}
		return nil, bytes.NewReader(mem.Bytes()), n, nil, nil
	}

	// Stream exceeded 4 MiB with unknown declaredSize: spill buffered prefix + remainder to temp file.
	return spoolReaderToTempFile(src, mem.Bytes(), declaredSize)
}

func spoolReaderToTempFile(r io.Reader, prefix []byte, declaredSize int64) (*os.File, io.ReaderAt, int64, func(), error) {
	tmp, err := os.CreateTemp("", "opensync-pan123-upload-*")
	if err != nil {
		return nil, nil, 0, nil, fmt.Errorf("创建临时上传缓存失败: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	var total int64
	if len(prefix) > 0 {
		nw, wErr := tmp.Write(prefix)
		if wErr != nil {
			cleanup()
			return nil, nil, 0, nil, fmt.Errorf("写入临时上传缓存失败: %w", wErr)
		}
		total += int64(nw)
	}
	copied, cErr := io.Copy(tmp, r)
	if cErr != nil {
		cleanup()
		return nil, nil, 0, nil, fmt.Errorf("缓冲上传流失败: %w", cErr)
	}
	total += copied
	if declaredSize >= 0 && total != declaredSize {
		cleanup()
		return nil, nil, 0, nil, fmt.Errorf("上传流大小不匹配：声明 %d 字节，实际读取 %d 字节", declaredSize, total)
	}
	return tmp, tmp, total, cleanup, nil
}
