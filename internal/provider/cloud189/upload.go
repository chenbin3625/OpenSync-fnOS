package cloud189

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type partHashInfo struct {
	PartNumber int
	Offset     int64
	Length     int64
	MD5Hex     string // uppercase hex
	PartInfo   string // "<partNumber>-<base64(md5Bytes)>"
}

type uploadHashSummary struct {
	FileMD5Upper  string
	SliceMD5Upper string
	SliceSize     int64
	Parts         []partHashInfo
}

// Put implements provider.Backend supporting 0-byte uploads, rapid upload (MD5 + slice MD5),
// concurrent multipart upload, UploadSource unthrottled hashing, and same-name overwrite.
func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{}, errors.New("cloud189: put requires a non-empty remote path")
	}
	if r == nil {
		return provider.RemoteEntry{}, errors.New("cloud189: put reader must not be nil")
	}
	if err := c.ensureReady(ctx); err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}

	parentRel, fileName := splitParentBase(clean)
	parentID := c.rootFolderID
	if parentRel != "" {
		parentEntry, err := c.Mkdir(ctx, parentRel)
		if err != nil {
			return provider.RemoteEntry{}, mapError(err)
		}
		parentID = parentEntry.RemoteID
	}

	if existing, statErr := c.findChild(ctx, parentID, parentRel, fileName, false); statErr == nil {
		if existing.IsDir {
			return provider.RemoteEntry{}, fmt.Errorf("cloud189: cannot overwrite directory %q with a file", clean)
		}
	} else if !errors.Is(statErr, provider.ErrNotFound) {
		return provider.RemoteEntry{}, mapError(statErr)
	}

	var (
		ra            io.ReaderAt
		actualSize    int64
		cleanup       func()
		err           error
		throttleBytes func(context.Context, int) error
		prog          *uploadProgress
	)

	// Fast path: use provider.UploadSource to hash at disk speed without consuming network throttle tokens.
	if upSrc, ok := r.(provider.UploadSource); ok && size >= 0 {
		if rawRA := upSrc.UnthrottledReaderAt(); rawRA != nil {
			ra = rawRA
			actualSize = size
			throttleBytes = upSrc.ThrottleBytes
			if fn := upSrc.ReportProgress; fn != nil {
				prog = &uploadProgress{reportProg: fn}
			}
		}
	}
	if ra == nil {
		ra, actualSize, cleanup, err = prepareUploadSource(ctx, r, size)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			return provider.RemoteEntry{}, mapError(err)
		}
	}

	sliceSize := c.effectiveSliceSize(actualSize)
	summary, err := computeUploadHashes(ctx, ra, actualSize, sliceSize)
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}

	isFamily := c.isFamily()
	uploadPrefix := c.uploadBaseURL + "/person"
	if isFamily {
		uploadPrefix = c.uploadBaseURL + "/family"
	}

	// Use eager rapid-upload check when rapidUpload is enabled or for 0-byte files.
	useLazyCheck := !c.rapidUpload && actualSize > 0

	initParams := params{
		"parentFolderId": parentID,
		"fileName":       url.QueryEscape(fileName),
		"fileSize":       strconv.FormatInt(actualSize, 10),
		"sliceSize":      strconv.FormatInt(summary.SliceSize, 10),
	}
	if isFamily {
		initParams.Set("familyId", c.getFamilyIDValue())
	}
	if useLazyCheck {
		initParams.Set("lazyCheck", "1")
	} else {
		initParams.Set("fileMd5", summary.FileMD5Upper)
		initParams.Set("sliceMd5", summary.SliceMD5Upper)
	}

	var initResp initMultiUploadResp
	if err := c.doSignedRequest(ctx, http.MethodGet, uploadPrefix+"/initMultiUpload", nil, nil, initParams, &initResp, isFamily); err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	uploadFileID := initResp.Data.UploadFileID
	if uploadFileID == "" {
		return provider.RemoteEntry{}, errors.New("cloud189: initMultiUpload returned empty uploadFileId")
	}

	// Upload parts unless cloud confirmed rapid-upload hit (fileDataExists == 1).
	if initResp.Data.FileDataExists != 1 {
		if err := c.uploadParts(ctx, isFamily, uploadFileID, ra, summary.Parts, throttleBytes, prog); err != nil {
			return provider.RemoteEntry{}, mapError(err)
		}
	} else if prog != nil && actualSize > 0 {
		prog.add(actualSize)
	}

	commitParams := params{
		"uploadFileId": uploadFileID,
		"isLog":        "0",
		"opertype":     "3", // overwrite existing file with the same name
	}
	if useLazyCheck {
		commitParams.Set("fileMd5", summary.FileMD5Upper)
		commitParams.Set("sliceMd5", summary.SliceMD5Upper)
		commitParams.Set("lazyCheck", "1")
	}

	var commitResp commitMultiUploadFileResp
	if err := c.doSignedRequest(ctx, http.MethodGet, uploadPrefix+"/commitMultiUploadFile", nil, nil, commitParams, &commitResp, isFamily); err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}

	c.cache.invalidateSubtree(parentID, clean)

	resMod := commitResp.File.CreateDate.Time()
	if resMod.IsZero() {
		resMod = modTime.UTC()
	}
	resName := commitResp.File.FileName
	if resName == "" {
		resName = fileName
	}
	resSize := commitResp.File.FileSize
	if resSize == 0 && actualSize > 0 {
		resSize = actualSize
	}
	resMD5 := normalizeMD5Lower(commitResp.File.FileMd5)
	if resMD5 == "" {
		resMD5 = strings.ToLower(summary.FileMD5Upper)
	}

	return provider.RemoteEntry{
		RemoteID: string(commitResp.File.UserFileID),
		ParentID: parentID,
		Name:     resName,
		RelPath:  clean,
		IsDir:    false,
		Size:     resSize,
		ModTime:  resMod,
		HashAlgo: provider.HashMD5,
		Hash:     resMD5,
	}, nil
}

func (c *Client) effectiveSliceSize(size int64) int64 {
	if c.sliceSizeOverride > 0 {
		return c.sliceSizeOverride
	}
	return calcSliceSize(size)
}

func computeUploadHashes(ctx context.Context, ra io.ReaderAt, size, sliceSize int64) (*uploadHashSummary, error) {
	if size == 0 {
		emptySum := md5.Sum(nil)
		emptyHex := strings.ToUpper(hex.EncodeToString(emptySum[:]))
		emptyB64 := base64.StdEncoding.EncodeToString(emptySum[:])
		return &uploadHashSummary{
			FileMD5Upper:  emptyHex,
			SliceMD5Upper: emptyHex,
			SliceSize:     sliceSize,
			Parts: []partHashInfo{{
				PartNumber: 1,
				Offset:     0,
				Length:     0,
				MD5Hex:     emptyHex,
				PartInfo:   "1-" + emptyB64,
			}},
		}, nil
	}

	count := int((size + sliceSize - 1) / sliceSize)
	parts := make([]partHashInfo, 0, count)
	sliceMD5Hexs := make([]string, 0, count)
	fileHash := md5.New()
	sliceHash := md5.New()
	buf := make([]byte, 256<<10)

	for i := 1; i <= count; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		offset := int64(i-1) * sliceSize
		partLen := sliceSize
		if offset+partLen > size {
			partLen = size - offset
		}

		sliceHash.Reset()
		var readTotal int64
		for readTotal < partLen {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			chunk := int64(len(buf))
			if partLen-readTotal < chunk {
				chunk = partLen - readTotal
			}
			n, err := ra.ReadAt(buf[:chunk], offset+readTotal)
			if n > 0 {
				_, _ = fileHash.Write(buf[:n])
				_, _ = sliceHash.Write(buf[:n])
				readTotal += int64(n)
			}
			if err != nil {
				if errors.Is(err, io.EOF) && readTotal == partLen {
					break
				}
				return nil, fmt.Errorf("cloud189: hash part %d at offset %d: %w", i, offset+readTotal, err)
			}
		}

		partSum := sliceHash.Sum(nil)
		partHex := strings.ToUpper(hex.EncodeToString(partSum))
		partB64 := base64.StdEncoding.EncodeToString(partSum)
		sliceMD5Hexs = append(sliceMD5Hexs, partHex)
		parts = append(parts, partHashInfo{
			PartNumber: i,
			Offset:     offset,
			Length:     partLen,
			MD5Hex:     partHex,
			PartInfo:   fmt.Sprintf("%d-%s", i, partB64),
		})
	}

	fileMD5Upper := strings.ToUpper(hex.EncodeToString(fileHash.Sum(nil)))
	sliceMD5Upper := fileMD5Upper
	if size > sliceSize {
		sliceMD5Upper = md5HexUpper([]byte(strings.Join(sliceMD5Hexs, "\n")))
	}

	return &uploadHashSummary{
		FileMD5Upper:  fileMD5Upper,
		SliceMD5Upper: sliceMD5Upper,
		SliceSize:     sliceSize,
		Parts:         parts,
	}, nil
}

const uploadURLBatchSize = 100

func (c *Client) uploadParts(
	ctx context.Context,
	isFamily bool,
	uploadFileID string,
	ra io.ReaderAt,
	parts []partHashInfo,
	throttleBytes func(context.Context, int) error,
	prog *uploadProgress,
) error {
	if err := c.pacer.AcquireTransferSlot(ctx); err != nil {
		return err
	}
	defer c.pacer.ReleaseTransferSlot()

	workers := c.pacer.EffectiveConcurrency(c.uploadConcurrency)
	if workers < 1 {
		workers = 1
	}
	if workers > len(parts) {
		workers = len(parts)
	}

	uploadCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Pre-fetch upload URLs in batches of up to 100 parts to reduce API round trips.
	urlMap := make(map[int]uploadURLInfo, len(parts))
	for start := 0; start < len(parts); start += uploadURLBatchSize {
		end := start + uploadURLBatchSize
		if end > len(parts) {
			end = len(parts)
		}
		batchInfos := make([]string, 0, end-start)
		for _, p := range parts[start:end] {
			batchInfos = append(batchInfos, p.PartInfo)
		}
		urls, err := c.getMultiUploadURLsWithRetry(uploadCtx, isFamily, uploadFileID, batchInfos)
		if err != nil {
			return err
		}
		for _, u := range urls {
			urlMap[u.PartNumber] = u
		}
	}

	partCh := make(chan partHashInfo, len(parts))
	for _, p := range parts {
		partCh <- p
	}
	close(partCh)

	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for part := range partCh {
				if uploadCtx.Err() != nil {
					return
				}
				initialURL, ok := urlMap[part.PartNumber]
				if !ok {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("cloud189: getMultiUploadUrls missing URL for part %d", part.PartNumber)
						cancel()
					})
					return
				}
				if err := c.uploadSinglePartWithRetry(uploadCtx, isFamily, uploadFileID, ra, part, initialURL, throttleBytes, prog); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
			}
		}()
	}

	wg.Wait()
	return firstErr
}

func (c *Client) getMultiUploadURLsWithRetry(ctx context.Context, isFamily bool, uploadFileID string, partInfos []string) ([]uploadURLInfo, error) {
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if attempt > 0 {
			backoff := provider.JitterDuration(time.Duration(attempt) * 500 * time.Millisecond)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		urls, err := c.getMultiUploadURLs(ctx, isFamily, uploadFileID, partInfos...)
		if err == nil {
			return urls, nil
		}
		lastErr = err
		if !isRetryableUploadErr(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

func (c *Client) uploadSinglePartWithRetry(
	ctx context.Context,
	isFamily bool,
	uploadFileID string,
	ra io.ReaderAt,
	part partHashInfo,
	initialURL uploadURLInfo,
	throttleBytes func(context.Context, int) error,
	prog *uploadProgress,
) error {
	const maxAttempts = 3
	var lastErr error
	curURL := initialURL

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt > 0 {
			backoff := provider.JitterDuration(time.Duration(attempt) * 500 * time.Millisecond)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			urls, err := c.getMultiUploadURLs(ctx, isFamily, uploadFileID, part.PartInfo)
			if err != nil {
				lastErr = err
				if !isRetryableUploadErr(err) {
					return err
				}
				continue
			}
			if len(urls) == 0 {
				return fmt.Errorf("cloud189: getMultiUploadUrls returned no URL for part %d", part.PartNumber)
			}
			curURL = urls[0]
		}

		err := c.putPartData(ctx, curURL.RequestURL, curURL.Headers, ra, part.Offset, part.Length, throttleBytes, prog)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isRetryableUploadErr(err) {
			return err
		}
	}
	return lastErr
}

func (c *Client) getMultiUploadURLs(ctx context.Context, isFamily bool, uploadFileID string, partInfos ...string) ([]uploadURLInfo, error) {
	uploadPrefix := c.uploadBaseURL + "/person"
	if isFamily {
		uploadPrefix = c.uploadBaseURL + "/family"
	}

	var resp uploadURLsResp
	err := c.doSignedRequest(ctx, http.MethodGet, uploadPrefix+"/getMultiUploadUrls", nil, nil, params{
		"uploadFileId": uploadFileID,
		"partInfo":     strings.Join(partInfos, ","),
	}, &resp, isFamily)
	if err != nil {
		return nil, err
	}

	if len(resp.Data) != len(partInfos) {
		return nil, fmt.Errorf("cloud189: getMultiUploadUrls count mismatch: got %d, want %d", len(resp.Data), len(partInfos))
	}

	out := make([]uploadURLInfo, 0, len(resp.Data))
	for k, u := range resp.Data {
		partNum, err := strconv.Atoi(strings.TrimPrefix(k, "partNumber_"))
		if err != nil {
			return nil, fmt.Errorf("cloud189: parse upload part key %q: %w", k, err)
		}
		out = append(out, uploadURLInfo{
			PartNumber: partNum,
			RequestURL: u.RequestURL,
			Headers:    parseHeaderKV(u.RequestHeader),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].PartNumber < out[j].PartNumber
	})
	return out, nil
}

func (c *Client) putPartData(
	ctx context.Context,
	targetURL string,
	headers map[string]string,
	ra io.ReaderAt,
	offset int64,
	length int64,
	throttleBytes func(context.Context, int) error,
	prog *uploadProgress,
) error {
	if err := c.pacer.Wait(ctx); err != nil {
		return err
	}

	var (
		body    io.Reader = http.NoBody
		tracked *throttledPartReader
	)
	if length > 0 {
		sr := io.NewSectionReader(ra, offset, length)
		tracked = &throttledPartReader{
			ctx:           ctx,
			r:             sr,
			throttleBytes: throttleBytes,
			prog:          prog,
		}
		body = tracked
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, targetURL, body)
	if err != nil {
		return err
	}
	req.ContentLength = length
	req.Header.Set("User-Agent", c.userAgent)
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.streamClient.Do(req)
	if err != nil {
		if tracked != nil {
			tracked.rollback()
		}
		return err
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if apiErr := parseAPIError(resp.StatusCode, resp.Header, respBody); apiErr != nil {
		if tracked != nil {
			tracked.rollback()
		}
		if isRateLimitError(apiErr) {
			return c.pacer.RecordRateLimit(&provider.RateLimitError{
				RetryAfter: apiErr.RetryAfter,
				Message:    apiErr.Error(),
			})
		}
		return mapError(apiErr)
	}
	c.pacer.OnSuccess()
	return nil
}

func isRetryableUploadErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, provider.ErrAuthExpired) ||
		errors.Is(err, provider.ErrRateLimited) {
		return false
	}
	var respErr *RespErr
	if errors.As(err, &respErr) {
		if respErr.HTTPStatus >= 400 && respErr.HTTPStatus < 500 && respErr.HTTPStatus != http.StatusRequestTimeout {
			return false
		}
	}
	return true
}

// uploadProgress tracks cumulative in-flight upload bytes and emits only
// strictly monotonic positive deltas on high-water progress so retries never
// cause progress callbacks to move backwards or double-count.
type uploadProgress struct {
	mu         sync.Mutex
	current    int64
	highWater  int64
	reportProg func(int64)
}

func (u *uploadProgress) add(n int64) {
	if u == nil || n == 0 || u.reportProg == nil {
		return
	}
	u.mu.Lock()
	u.current += n
	if u.current < 0 {
		u.current = 0
	}
	var delta int64
	if u.current > u.highWater {
		delta = u.current - u.highWater
		u.highWater = u.current
	}
	u.mu.Unlock()
	if delta > 0 {
		u.reportProg(delta)
	}
}

type throttledPartReader struct {
	ctx           context.Context
	r             io.Reader
	throttleBytes func(context.Context, int) error
	prog          *uploadProgress
	sent          atomic.Int64
}

func (p *throttledPartReader) Read(buf []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	if len(buf) > 64<<10 {
		buf = buf[:64<<10]
	}
	n, err := p.r.Read(buf)
	if n > 0 {
		if p.throttleBytes != nil {
			if tErr := p.throttleBytes(p.ctx, n); tErr != nil {
				return n, tErr
			}
		}
		p.sent.Add(int64(n))
		if p.prog != nil {
			p.prog.add(int64(n))
		}
	}
	return n, err
}

func (p *throttledPartReader) rollback() {
	if sent := p.sent.Swap(0); sent > 0 && p.prog != nil {
		p.prog.add(-sent)
	}
}

// --- Zero-spill upload source adapters ---

type seekReaderAt struct {
	mu       sync.Mutex
	rs       io.ReadSeeker
	startPos int64
	limit    int64
}

func (s *seekReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("cloud189: negative offset")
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

func prepareUploadSource(ctx context.Context, r io.Reader, declaredSize int64) (io.ReaderAt, int64, func(), error) {
	// 1. Direct io.ReaderAt fast path (e.g. *os.File, *bytes.Reader).
	if ra, ok := r.(io.ReaderAt); ok {
		if seeker, okS := r.(io.Seeker); okS {
			if startPos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
				if declaredSize >= 0 {
					if startPos == 0 {
						return ra, declaredSize, nil, nil
					}
					return io.NewSectionReader(ra, startPos, declaredSize), declaredSize, nil, nil
				}
				if endPos, err := seeker.Seek(0, io.SeekEnd); err == nil {
					if _, err := seeker.Seek(startPos, io.SeekStart); err != nil {
						return nil, 0, nil, err
					}
					actualSize := max(endPos-startPos, 0)
					if startPos == 0 {
						return ra, actualSize, nil, nil
					}
					return io.NewSectionReader(ra, startPos, actualSize), actualSize, nil, nil
				}
			}
		} else if declaredSize >= 0 {
			return ra, declaredSize, nil, nil
		}
	}

	// 2. io.ReadSeeker zero-spill fast path.
	if rs, ok := r.(io.ReadSeeker); ok {
		if startPos, err := rs.Seek(0, io.SeekCurrent); err == nil {
			actualSize := declaredSize
			canUse := actualSize >= 0
			if !canUse {
				if endPos, eErr := rs.Seek(0, io.SeekEnd); eErr == nil {
					if _, sErr := rs.Seek(startPos, io.SeekStart); sErr != nil {
						return nil, 0, nil, sErr
					}
					actualSize = max(endPos-startPos, 0)
					canUse = true
				}
			}
			if canUse {
				return &seekReaderAt{
					rs:       rs,
					startPos: startPos,
					limit:    actualSize,
				}, actualSize, nil, nil
			}
		}
	}

	// 3. Non-seekable stream: buffer up to 4 MiB in memory, or spool larger streams to a temp file.
	src := ctxReader{ctx: ctx, r: r}
	if declaredSize > maxMemorySpoolBytes {
		return spoolReaderToTempFile(src, nil, declaredSize)
	}

	var mem bytes.Buffer
	if declaredSize > 0 && declaredSize <= maxMemorySpoolBytes {
		mem.Grow(int(declaredSize))
	}
	n, err := io.CopyN(&mem, src, maxMemorySpoolBytes+1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, 0, nil, fmt.Errorf("cloud189: buffer upload stream: %w", err)
	}
	if n <= maxMemorySpoolBytes {
		if declaredSize >= 0 && n != declaredSize {
			return nil, 0, nil, fmt.Errorf("cloud189: upload size mismatch: declared %d, read %d", declaredSize, n)
		}
		return bytes.NewReader(mem.Bytes()), n, nil, nil
	}

	return spoolReaderToTempFile(src, mem.Bytes(), declaredSize)
}

func spoolReaderToTempFile(r io.Reader, prefix []byte, declaredSize int64) (io.ReaderAt, int64, func(), error) {
	tmp, err := os.CreateTemp("", "opensync-cloud189-upload-*")
	if err != nil {
		return nil, 0, nil, fmt.Errorf("cloud189: create upload temp file: %w", err)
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
			return nil, 0, nil, fmt.Errorf("cloud189: write upload temp file: %w", wErr)
		}
		total += int64(nw)
	}
	copied, cErr := io.Copy(tmp, r)
	if cErr != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("cloud189: spool upload stream: %w", cErr)
	}
	total += copied
	if declaredSize >= 0 && total != declaredSize {
		cleanup()
		return nil, 0, nil, fmt.Errorf("cloud189: upload size mismatch: declared %d, read %d", declaredSize, total)
	}
	return tmp, total, cleanup, nil
}
