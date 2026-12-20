package baidupan

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	stdpath "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type uploadResumeState struct {
	Path          string   `json:"path"`
	Size          int64    `json:"size"`
	ContentMD5    string   `json:"content_md5"`
	SliceSize     int64    `json:"slice_size"`
	BlockList     []string `json:"block_list"`
	UploadID      string   `json:"upload_id"`
	UploadURL     string   `json:"upload_url,omitempty"`
	Completed     []int    `json:"completed"`
	UpdatedAtUnix int64    `json:"updated_at"`
}

// computeSliceSize determines the upload slice size based on CustomUploadPartSize
// or user VIP level (0: 4MB, 1: 16MB, 2: 32MB), ensuring the total slice count
// never exceeds MaxSliceCount (1024).
func (c *Client) computeSliceSize(fileSize int64) int64 {
	var sliceSize int64
	if c.customUploadPartSize > 0 {
		sliceSize = c.customUploadPartSize
	} else {
		switch c.getVIPType() {
		case 1:
			sliceSize = VIPSliceSize
		case 2:
			sliceSize = SVIPSliceSize
		default:
			sliceSize = DefaultSliceSize
		}
	}

	if fileSize > 0 && sliceSize > 0 && fileSize > sliceSize*MaxSliceCount {
		minSlice := (fileSize + MaxSliceCount - 1) / MaxSliceCount
		if c.customUploadPartSize <= 0 {
			// Align to 1 MiB boundaries for auto-calculated slice sizes.
			const step int64 = 1 << 20
			minSlice = ((minSlice + step - 1) / step) * step
		}
		if minSlice > sliceSize {
			sliceSize = minSlice
		}
	}
	if sliceSize <= 0 {
		sliceSize = DefaultSliceSize
	}
	return sliceSize
}

type uploadHashes struct {
	contentMD5 string
	sliceMD5   string
	blockList  []string
	partCount  int
}

func computeUploadHashes(ctx context.Context, ra io.ReaderAt, fileSize, sliceSize int64) (uploadHashes, error) {
	partCount := int((fileSize + sliceSize - 1) / sliceSize)
	blockList := make([]string, 0, partCount)

	fileHash := md5.New()
	prefixHash := md5.New()
	partHash := md5.New()

	buf := make([]byte, 256<<10)
	var globalOff int64
	var prefixRemaining int64 = SliceMD5Size

	for partIdx := 0; partIdx < partCount; partIdx++ {
		partHash.Reset()
		partEnd := min(int64(partIdx+1)*sliceSize, fileSize)
		for globalOff < partEnd {
			if err := ctx.Err(); err != nil {
				return uploadHashes{}, err
			}
			toRead := min(int64(len(buf)), partEnd-globalOff)
			n, err := ra.ReadAt(buf[:toRead], globalOff)
			if n > 0 {
				chunk := buf[:n]
				_, _ = fileHash.Write(chunk)
				_, _ = partHash.Write(chunk)
				if prefixRemaining > 0 {
					pw := min(int64(n), prefixRemaining)
					_, _ = prefixHash.Write(chunk[:pw])
					prefixRemaining -= pw
				}
				globalOff += int64(n)
			}
			if err != nil {
				if errors.Is(err, io.EOF) && globalOff == fileSize {
					break
				}
				return uploadHashes{}, err
			}
		}
		blockList = append(blockList, hex.EncodeToString(partHash.Sum(nil)))
	}

	return uploadHashes{
		contentMD5: hex.EncodeToString(fileHash.Sum(nil)),
		sliceMD5:   hex.EncodeToString(prefixHash.Sum(nil)),
		blockList:  blockList,
		partCount:  partCount,
	}, nil
}

func (c *Client) putFile(
	ctx context.Context,
	relPath, absPath string,
	r io.Reader,
	size int64,
	modTime time.Time,
) (provider.RemoteEntry, error) {
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	} else {
		modTime = modTime.UTC()
	}

	var (
		ra            io.ReaderAt
		actualSize    int64
		cleanup       func()
		err           error
		throttleBytes func(context.Context, int) error
		reportDelta   func(int64)
	)

	if upSrc, ok := r.(provider.UploadSource); ok && size >= 0 {
		if rawRA := upSrc.UnthrottledReaderAt(); rawRA != nil {
			ra = rawRA
			actualSize = size
			throttleBytes = upSrc.ThrottleBytes
			reportDelta = upSrc.ReportProgress
		}
	}
	if ra == nil {
		ra, actualSize, cleanup, err = prepareUploadSource(ctx, r, size)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			return provider.RemoteEntry{}, err
		}
	}
	if actualSize == 0 {
		return provider.RemoteEntry{}, fmt.Errorf("%w: baidupan does not support zero-byte files", provider.ErrUnsupported)
	}

	sliceSize := c.computeSliceSize(actualSize)
	hashes, err := computeUploadHashes(ctx, ra, actualSize, sliceSize)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if rec, ok := r.(provider.ContentHashRecorder); ok && hashes.contentMD5 != "" {
		rec.RecordContentHash(provider.HashMD5, hashes.contentMD5)
	}

	blockListBytes, err := json.Marshal(hashes.blockList)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	blockListJSON := string(blockListBytes)

	resumePath := provider.UploadResumePathFromContext(ctx)
	fileName := stdpath.Base(absPath)

	var (
		uploadID     string
		uploadURL    string
		completedSet = make(map[int]struct{})
		pendingParts []int
		resumed      bool
	)

	// Attempt to resume from persisted state if available and matching.
	if resumePath != "" {
		var saved uploadResumeState
		if loadResumeJSON(resumePath, &saved) &&
			saved.Path == absPath &&
			saved.Size == actualSize &&
			saved.ContentMD5 == hashes.contentMD5 &&
			saved.SliceSize == sliceSize &&
			saved.UploadID != "" &&
			len(saved.BlockList) == len(hashes.blockList) {
			uploadID = saved.UploadID
			uploadURL = saved.UploadURL
			for _, seq := range saved.Completed {
				if seq >= 0 && seq < hashes.partCount {
					completedSet[seq] = struct{}{}
				}
			}
			for i := 0; i < hashes.partCount; i++ {
				if _, done := completedSet[i]; !done {
					pendingParts = append(pendingParts, i)
				}
			}
			resumed = true
		}
	}

	var (
		uploadedCounter atomic.Int64
		lastReported    atomic.Int64
	)
	reportProgress := func(delta int64) {
		if delta == 0 {
			return
		}
		cur := uploadedCounter.Add(delta)
		if cur < 0 {
			uploadedCounter.Store(0)
			return
		}
		if reportDelta == nil {
			return
		}
		for {
			prev := lastReported.Load()
			if cur <= prev {
				return
			}
			if lastReported.CompareAndSwap(prev, cur) {
				reportDelta(cur - prev)
				return
			}
		}
	}

	if resumed && len(completedSet) > 0 && actualSize > 0 {
		var alreadyBytes int64
		for seq := range completedSet {
			alreadyBytes += partByteLength(seq, sliceSize, actualSize)
		}
		reportProgress(alreadyBytes)
	}

	var (
		stateMu   sync.Mutex
		persistMu sync.Mutex
	)

	persistResume := func() {
		if resumePath == "" || uploadID == "" {
			return
		}
		persistMu.Lock()
		defer persistMu.Unlock()

		stateMu.Lock()
		completed := make([]int, 0, len(completedSet))
		for seq := range completedSet {
			completed = append(completed, seq)
		}
		curUploadID := uploadID
		curUploadURL := uploadURL
		stateMu.Unlock()
		sort.Ints(completed)
		state := uploadResumeState{
			Path:          absPath,
			Size:          actualSize,
			ContentMD5:    hashes.contentMD5,
			SliceSize:     sliceSize,
			BlockList:     hashes.blockList,
			UploadID:      curUploadID,
			UploadURL:     curUploadURL,
			Completed:     completed,
			UpdatedAtUnix: time.Now().Unix(),
		}
		saveResumeJSON(resumePath, state)
	}

	invalidateOnExit := false
	defer func() {
		if invalidateOnExit {
			c.cache.invalidatePathWithAncestors(absPath, c.rootPath)
		}
	}()

	runPrecreate := func(includeRapidHashes bool) (*precreateResp, error) {
		form := map[string]string{
			"path":        absPath,
			"size":        strconv.FormatInt(actualSize, 10),
			"isdir":       "0",
			"autoinit":    "1",
			"rtype":       "3",
			"block_list":  blockListJSON,
			"local_mtime": strconv.FormatInt(modTime.Unix(), 10),
			"local_ctime": strconv.FormatInt(modTime.Unix(), 10),
		}
		if includeRapidHashes {
			form["content-md5"] = hashes.contentMD5
			form["slice-md5"] = hashes.sliceMD5
		}
		var resp precreateResp
		if _, err := c.doXpanPostForm(ctx, "/rest/2.0/xpan/file", map[string]string{
			"method": "precreate",
		}, form, &resp); err != nil {
			return nil, err
		}
		return &resp, nil
	}

	rapidEntry := func(f baiduFile) provider.RemoteEntry {
		if actualSize > 0 {
			if rem := actualSize - uploadedCounter.Load(); rem > 0 {
				reportProgress(rem)
			}
		}
		removeResumeJSON(resumePath)

		entry := fileToRemoteEntry(f, relPath)
		if entry.Name == "" {
			entry.Name = fileName
		}
		entry.RelPath = relPath
		entry.IsDir = false
		entry.Size = actualSize
		if entry.Hash == "" {
			if hashes.partCount <= 1 {
				entry.HashAlgo = provider.HashMD5
				entry.Hash = hashes.contentMD5
			} else if st, stErr := c.statAbs(provider.WithFreshMetadata(ctx), absPath); stErr == nil && (f.FsID <= 0 || st.FsID == f.FsID) {
				stEntry := fileToRemoteEntry(st, relPath)
				if stEntry.Hash != "" {
					entry.HashAlgo = stEntry.HashAlgo
					entry.Hash = stEntry.Hash
				}
				if entry.ModTime.IsZero() && !stEntry.ModTime.IsZero() {
					entry.ModTime = stEntry.ModTime
				}
				if entry.RemoteID == "" && stEntry.RemoteID != "" {
					entry.RemoteID = stEntry.RemoteID
				}
			}
		}
		return entry
	}

	if !resumed {
		// Precreate with rtype=3 can commit rapid uploads immediately even if
		// the response is lost; invalidate target and auto-created ancestors once on exit.
		invalidateOnExit = true
		preResp, err := runPrecreate(true)
		if err != nil {
			return provider.RemoteEntry{}, err
		}
		if preResp.ReturnType == 2 {
			return rapidEntry(preResp.Info), nil
		}
		uploadID = preResp.UploadID
		pendingParts = resolvePendingParts(preResp.BlockList, hashes.partCount)
		pendingMap := make(map[int]struct{}, len(pendingParts))
		for _, seq := range pendingParts {
			pendingMap[seq] = struct{}{}
		}
		for i := 0; i < hashes.partCount; i++ {
			if _, stillPending := pendingMap[i]; !stillPending {
				completedSet[i] = struct{}{}
			}
		}
		persistResume()
	}

	// Stage 2: upload pending slices (retrying from scratch once if uploadid expired).
	for uploadAttempt := 0; uploadAttempt < 2; uploadAttempt++ {
		if len(pendingParts) == 0 {
			break
		}

		if uploadURL == "" {
			uploadURL = c.resolveUploadURL(ctx, absPath, uploadID)
			persistResume()
		}

		err := c.uploadSlicesConcurrently(
			ctx,
			uploadURL,
			absPath,
			fileName,
			uploadID,
			ra,
			actualSize,
			sliceSize,
			pendingParts,
			throttleBytes,
			reportProgress,
			func(partSeq int) {
				stateMu.Lock()
				completedSet[partSeq] = struct{}{}
				stateMu.Unlock()
				persistResume()
			},
		)
		if err == nil {
			break
		}

		if errors.Is(err, errUploadIDExpired) && uploadAttempt == 0 {
			removeResumeJSON(resumePath)
			invalidateOnExit = true
			preResp, preErr := runPrecreate(false)
			if preErr != nil {
				return provider.RemoteEntry{}, preErr
			}
			if preResp.ReturnType == 2 {
				return rapidEntry(preResp.Info), nil
			}
			stateMu.Lock()
			uploadID = preResp.UploadID
			uploadURL = ""
			completedSet = make(map[int]struct{})
			stateMu.Unlock()
			pendingParts = resolvePendingParts(preResp.BlockList, hashes.partCount)
			persistResume()
			continue
		}
		return provider.RemoteEntry{}, err
	}

	// Stage 3: merge / create final file.
	invalidateOnExit = true
	createForm := map[string]string{
		"path":        absPath,
		"size":        strconv.FormatInt(actualSize, 10),
		"isdir":       "0",
		"rtype":       "3",
		"uploadid":    uploadID,
		"block_list":  blockListJSON,
		"local_mtime": strconv.FormatInt(modTime.Unix(), 10),
		"local_ctime": strconv.FormatInt(modTime.Unix(), 10),
	}
	var cResp createResp
	if _, err := c.doXpanPostForm(ctx, "/rest/2.0/xpan/file", map[string]string{
		"method": "create",
	}, createForm, &cResp); err != nil {
		return provider.RemoteEntry{}, err
	}

	removeResumeJSON(resumePath)

	remoteID := ""
	if cResp.FsID > 0 {
		remoteID = strconv.FormatInt(cResp.FsID, 10)
	}
	var remoteModTime time.Time
	switch {
	case cResp.Mtime > 0:
		remoteModTime = time.Unix(cResp.Mtime, 0).UTC()
	case cResp.Ctime > 0:
		remoteModTime = time.Unix(cResp.Ctime, 0).UTC()
	}
	md5Val := normalizeMD5(cResp.MD5)
	if md5Val == "" {
		if hashes.partCount <= 1 {
			md5Val = hashes.contentMD5
		} else if st, stErr := c.statAbs(provider.WithFreshMetadata(ctx), absPath); stErr == nil && (cResp.FsID <= 0 || st.FsID == cResp.FsID) {
			md5Val = normalizeMD5(st.MD5)
			if remoteModTime.IsZero() {
				remoteModTime = fileModTime(st)
			}
			if remoteID == "" && st.FsID > 0 {
				remoteID = strconv.FormatInt(st.FsID, 10)
			}
		}
	}
	hashAlgo := provider.HashNone
	if md5Val != "" {
		hashAlgo = provider.HashMD5
	}

	return provider.RemoteEntry{
		RemoteID: remoteID,
		Name:     fileName,
		RelPath:  relPath,
		IsDir:    false,
		Size:     actualSize,
		ModTime:  remoteModTime,
		HashAlgo: hashAlgo,
		Hash:     md5Val,
	}, nil
}

func resolvePendingParts(serverList *[]int, partCount int) []int {
	if serverList == nil {
		out := make([]int, partCount)
		for i := 0; i < partCount; i++ {
			out[i] = i
		}
		return out
	}
	out := make([]int, 0, len(*serverList))
	seen := make(map[int]struct{}, len(*serverList))
	for _, seq := range *serverList {
		if seq < 0 || seq >= partCount {
			continue
		}
		if _, dup := seen[seq]; dup {
			continue
		}
		seen[seq] = struct{}{}
		out = append(out, seq)
	}
	return out
}

func partByteLength(partSeq int, sliceSize, totalSize int64) int64 {
	offset := int64(partSeq) * sliceSize
	if offset >= totalSize {
		return 0
	}
	return min(sliceSize, totalSize-offset)
}

func (c *Client) resolveUploadURL(ctx context.Context, absPath, uploadID string) string {
	if !c.useDynamicUploadAPI || uploadID == "" {
		return c.uploadBaseURL
	}

	endpoint := c.uploadBaseURL + "/rest/2.0/pcs/file"
	var resp locateUploadResp
	_, err := c.doAPIRequest(ctx, http.MethodGet, endpoint, map[string]string{
		"method":         "locateupload",
		"appid":          "250528",
		"path":           absPath,
		"uploadid":       uploadID,
		"upload_version": "2.0",
	}, nil, &resp)
	if err != nil {
		return c.uploadBaseURL
	}

	var chosen string
	if len(resp.Servers) > 0 && strings.TrimSpace(resp.Servers[0].Server) != "" {
		chosen = strings.TrimSpace(resp.Servers[0].Server)
	} else if len(resp.BakServers) > 0 && strings.TrimSpace(resp.BakServers[0].Server) != "" {
		chosen = strings.TrimSpace(resp.BakServers[0].Server)
	} else if strings.TrimSpace(resp.Host) != "" {
		chosen = strings.TrimSpace(resp.Host)
	}
	if chosen == "" {
		return c.uploadBaseURL
	}
	if !strings.HasPrefix(chosen, "http://") && !strings.HasPrefix(chosen, "https://") {
		chosen = "https://" + chosen
	}
	return strings.TrimRight(chosen, "/")
}

func (c *Client) uploadSlicesConcurrently(
	ctx context.Context,
	uploadURL string,
	absPath string,
	fileName string,
	uploadID string,
	ra io.ReaderAt,
	totalSize int64,
	sliceSize int64,
	pendingParts []int,
	throttleBytes func(context.Context, int) error,
	reportProgress func(int64),
	onPartComplete func(int),
) error {
	if c.pacer != nil {
		if err := c.pacer.AcquireTransferSlot(ctx); err != nil {
			return err
		}
		defer c.pacer.ReleaseTransferSlot()
	}

	workers := c.uploadConcurrency
	if c.pacer != nil {
		workers = c.pacer.EffectiveConcurrency(workers)
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(pendingParts) {
		workers = len(pendingParts)
	}

	upCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan int, len(pendingParts))
	for _, seq := range pendingParts {
		jobs <- seq
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	setErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		errMu.Unlock()
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for partSeq := range jobs {
				if upCtx.Err() != nil {
					return
				}
				partOff := int64(partSeq) * sliceSize
				partLen := partByteLength(partSeq, sliceSize, totalSize)
				if err := c.uploadSingleSlice(
					upCtx,
					uploadURL,
					absPath,
					fileName,
					uploadID,
					partSeq,
					ra,
					partOff,
					partLen,
					throttleBytes,
					reportProgress,
				); err != nil {
					setErr(err)
					return
				}
				if onPartComplete != nil {
					onPartComplete(partSeq)
				}
			}
		}()
	}

	wg.Wait()
	return firstErr
}

func (c *Client) uploadSingleSlice(
	ctx context.Context,
	uploadURL string,
	absPath string,
	fileName string,
	uploadID string,
	partSeq int,
	ra io.ReaderAt,
	partOff int64,
	partLen int64,
	throttleBytes func(context.Context, int) error,
	reportProgress func(int64),
) error {
	const maxTransientAttempts = 3
	authRefreshed := false
	transientRetries := 0

	for {
		if err := c.waitPacer(ctx); err != nil {
			return err
		}
		tok, err := c.getAccessToken(ctx)
		if err != nil {
			return err
		}

		// Build multipart envelope around the section reader without buffering slice data in memory.
		var envBuf bytes.Buffer
		mw := multipart.NewWriter(&envBuf)
		if _, err := mw.CreateFormFile("file", fileName); err != nil {
			return err
		}
		headLen := envBuf.Len()
		if err := mw.Close(); err != nil {
			return err
		}
		rawEnv := envBuf.Bytes()
		headReader := bytes.NewReader(rawEnv[:headLen])
		tailReader := bytes.NewReader(rawEnv[headLen:])

		var (
			partReader io.Reader = io.NewSectionReader(ra, partOff, partLen)
			paced      *pacedSliceReader
		)
		if throttleBytes != nil || reportProgress != nil {
			paced = &pacedSliceReader{
				ctx:            ctx,
				r:              partReader,
				throttleBytes:  throttleBytes,
				reportProgress: reportProgress,
			}
			partReader = paced
		}

		u, err := url.Parse(uploadURL + "/rest/2.0/pcs/superfile2")
		if err != nil {
			return fmt.Errorf("baidupan: invalid upload url: %w", err)
		}
		q := u.Query()
		q.Set("method", "upload")
		q.Set("access_token", tok)
		q.Set("type", "tmpfile")
		q.Set("path", absPath)
		q.Set("uploadid", uploadID)
		q.Set("partseq", strconv.Itoa(partSeq))
		u.RawQuery = q.Encode()

		bodyStream := io.MultiReader(headReader, partReader, tailReader)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bodyStream)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("User-Agent", c.userAgent)
		req.ContentLength = int64(len(rawEnv)) + partLen

		resp, err := c.streamClient.Do(req)
		if err != nil {
			if paced != nil {
				paced.rollback()
			}
			if ctx.Err() == nil && transientRetries < maxTransientAttempts-1 {
				delay := provider.JitterDuration(time.Duration(250<<transientRetries) * time.Millisecond)
				transientRetries++
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
					continue
				}
			}
			return wrapHTTPClientError(err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			if paced != nil {
				paced.rollback()
			}
			if ctx.Err() == nil && transientRetries < maxTransientAttempts-1 {
				delay := provider.JitterDuration(time.Duration(250<<transientRetries) * time.Millisecond)
				transientRetries++
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
					continue
				}
			}
			return readErr
		}

		var parsed uploadSliceResp
		_ = json.Unmarshal(body, &parsed)
		retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		msg := parsed.ErrorMsg
		if msg == "" {
			msg = parsed.Errmsg
		}

		if isUploadIDExpiredResponse(parsed.Errno, parsed.ErrorCode, string(body)) {
			if paced != nil {
				paced.rollback()
			}
			return fmt.Errorf("%w: %s", errUploadIDExpired, scrubSecrets(string(body)))
		}

		if isAuthErrno(resp.StatusCode, parsed.Errno, parsed.ErrorCode) {
			if paced != nil {
				paced.rollback()
			}
			if !authRefreshed && c.canRefresh() {
				authRefreshed = true
				if _, rerr := c.refreshAccessToken(ctx, tok); rerr != nil {
					return rerr
				}
				continue
			}
			return mapAPIError(&apiError{
				HTTPStatus: resp.StatusCode,
				Errno:      parsed.Errno,
				ErrorCode:  parsed.ErrorCode,
				Message:    msg,
			})
		}

		if isRateLimitErrno(resp.StatusCode, parsed.Errno, parsed.ErrorCode) {
			if paced != nil {
				paced.rollback()
			}
			return c.recordRateLimit(mapAPIError(&apiError{
				HTTPStatus: resp.StatusCode,
				Errno:      parsed.Errno,
				ErrorCode:  parsed.ErrorCode,
				Message:    msg,
				RetryAfter: retryAfter,
			}))
		}

		if parsed.Errno != 0 || parsed.ErrorCode != 0 || resp.StatusCode >= 400 {
			if paced != nil {
				paced.rollback()
			}
			if (resp.StatusCode == http.StatusRequestTimeout || (resp.StatusCode >= 500 && resp.StatusCode <= 511)) &&
				parsed.Errno == 0 && parsed.ErrorCode == 0 &&
				ctx.Err() == nil && transientRetries < maxTransientAttempts-1 {
				delay := provider.JitterDuration(time.Duration(250<<transientRetries) * time.Millisecond)
				transientRetries++
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
					continue
				}
			}
			if msg == "" && len(body) > 0 && len(body) <= 256 {
				msg = strings.TrimSpace(string(body))
			}
			return mapAPIError(&apiError{
				HTTPStatus: resp.StatusCode,
				Errno:      parsed.Errno,
				ErrorCode:  parsed.ErrorCode,
				Message:    msg,
			})
		}

		c.onPacerSuccess()
		return nil
	}
}

type pacedSliceReader struct {
	ctx            context.Context
	r              io.Reader
	throttleBytes  func(context.Context, int) error
	reportProgress func(int64)
	sent           atomic.Int64
}

func (p *pacedSliceReader) Read(buf []byte) (int, error) {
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
		if p.reportProgress != nil {
			p.reportProgress(int64(n))
		}
	}
	return n, err
}

func (p *pacedSliceReader) rollback() {
	if sent := p.sent.Swap(0); sent > 0 && p.reportProgress != nil {
		p.reportProgress(-sent)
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
		return 0, errors.New("baidupan: negative ReadAt offset")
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
	// 1. Direct io.ReaderAt fast path (e.g. *os.File, *bytes.Reader, *strings.Reader).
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

	// 3. Non-seekable stream: buffer up to 4 MiB in memory, otherwise spool to temp file.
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
		return nil, 0, nil, fmt.Errorf("baidupan: buffer upload stream: %w", err)
	}
	if n <= maxMemorySpoolBytes {
		if declaredSize >= 0 && n != declaredSize {
			return nil, 0, nil, fmt.Errorf("baidupan: upload size mismatch: declared=%d read=%d", declaredSize, n)
		}
		return bytes.NewReader(mem.Bytes()), n, nil, nil
	}

	return spoolReaderToTempFile(src, mem.Bytes(), declaredSize)
}

func spoolReaderToTempFile(r io.Reader, prefix []byte, declaredSize int64) (io.ReaderAt, int64, func(), error) {
	tmp, err := os.CreateTemp("", "opensync-baidupan-upload-*")
	if err != nil {
		return nil, 0, nil, fmt.Errorf("baidupan: create temp upload file: %w", err)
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
			return nil, 0, nil, fmt.Errorf("baidupan: write temp upload file: %w", wErr)
		}
		total += int64(nw)
	}
	copied, cErr := io.Copy(tmp, r)
	if cErr != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("baidupan: spool upload stream: %w", cErr)
	}
	total += copied
	if declaredSize >= 0 && total != declaredSize {
		cleanup()
		return nil, 0, nil, fmt.Errorf("baidupan: upload size mismatch: declared=%d read=%d", declaredSize, total)
	}
	return tmp, total, cleanup, nil
}

// --- Atomic resume state persistence ---

func loadResumeJSON(filePath string, out any) bool {
	if strings.TrimSpace(filePath) == "" {
		return false
	}
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

func saveResumeJSON(filePath string, val any) {
	if strings.TrimSpace(filePath) == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0o700); err != nil {
		return
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(filePath), "."+filepath.Base(filePath)+".*")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(raw)
	closeErr := tmp.Close()
	if writeErr == nil && closeErr == nil {
		_ = os.Rename(tmp.Name(), filePath)
	}
}

func removeResumeJSON(filePath string) {
	if strings.TrimSpace(filePath) != "" {
		_ = os.Remove(filePath)
	}
}
