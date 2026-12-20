package pan115

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	gib = int64(1 << 30)
	tib = int64(1 << 40)
)

// calcPartSize chooses an Aliyun OSS multipart chunk size that stays within
// OSS's 10,000-part limit across files up to multi-terabyte sizes.
func (c *Client) calcPartSize(fileSize int64) int64 {
	if c.partSize > 0 {
		return c.partSize
	}
	partSize := defaultPartSize
	if fileSize > partSize {
		switch {
		case fileSize > 1*tib:
			partSize = 5 * gib
		case fileSize > 768*gib:
			partSize = 109951163 // ~104.86 MiB
		case fileSize > 512*gib:
			partSize = 82463373 // ~78.64 MiB
		case fileSize > 384*gib:
			partSize = 54975582 // ~52.43 MiB
		case fileSize > 256*gib:
			partSize = 41231687 // ~39.32 MiB
		case fileSize > 128*gib:
			partSize = 27487791 // ~26.21 MiB
		}
	}
	return partSize
}

func (c *Client) effectiveMultipartThreshold() int64 {
	if c.multipartThreshold > 0 {
		return c.multipartThreshold
	}
	return defaultMultipartThresh
}

// Put implements provider.Backend using the full 115 Open upload flow:
// rapid upload, secondary range verification, single-PUT OSS upload, and
// multipart OSS upload with STS auto-refresh and 115 callback headers.
func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{}, errors.New("pan115 put requires a non-empty remote path")
	}
	if r == nil {
		return provider.RemoteEntry{}, errors.New("pan115 put reader must not be nil")
	}
	fileName := path.Base(clean)
	if err := validateEntryName(fileName); err != nil {
		return provider.RemoteEntry{}, err
	}
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}

	var (
		ra             io.ReaderAt
		actualSize     int64
		cleanup        func()
		err            error
		throttleBytes  func(context.Context, int) error
		reportProgress func(int64)
	)
	if upSrc, ok := r.(provider.UploadSource); ok && size >= 0 {
		if rawRA := upSrc.UnthrottledReaderAt(); rawRA != nil {
			ra = rawRA
			actualSize = size
			throttleBytes = upSrc.ThrottleBytes
			reportProgress = upSrc.ReportProgress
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

	// Ensure parent directory exists.
	parentRel := parentRelPath(clean)
	parentID := c.rootFolderID
	if parentRel != "" {
		parentID, err = c.mkdirAll(ctx, parentRel)
		if err != nil {
			return provider.RemoteEntry{}, mapError(err)
		}
	}

	// Check whether an entry with the same name already exists in parentID.
	// Reuse cached directory listings when fresh metadata isn't required.
	// Never delete an existing file before hashing/init/STS/OSS upload completes;
	// instead upload to a unique staging name and swap atomically after upload.
	var (
		existing Entry
		found    bool
	)
	if !provider.FreshMetadataRequired(ctx) {
		if cached, hit, ok := c.cache.getChild(parentID, fileName); ok {
			existing, found = cached, hit
		} else {
			entries, listErr := c.listDir(ctx, parentID, parentRel)
			if listErr != nil {
				return provider.RemoteEntry{}, mapError(listErr)
			}
			for _, e := range entries {
				if e.Name == fileName {
					existing, found = e, true
					break
				}
			}
		}
	} else {
		existing, found, err = c.findChildFresh(ctx, parentID, fileName)
		if err != nil {
			return provider.RemoteEntry{}, mapError(err)
		}
	}
	var existingFile *Entry
	uploadName := fileName
	if found {
		if existing.IsDir {
			return provider.RemoteEntry{}, fmt.Errorf("pan115 put %q: cannot overwrite existing directory", clean)
		}
		existingCopy := existing
		existingFile = &existingCopy
		uploadName = ".opensync.tmp." + randomHex(6) + "." + fileName
	}

	var cookieAccount *cookieUploadAccount
	if c.cookie != "" {
		cookieAccount, err = c.cookieUploadInfo(ctx, actualSize)
		if err != nil {
			return provider.RemoteEntry{}, mapError(err)
		}
	}

	// Compute full SHA1 and pre-128KiB SHA1 directly from the unthrottled ReaderAt.
	fullSHA1Lower, preSHA1Lower, err := computeUploadSHA1s(ctx, ra, actualSize)
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	fullSHA1Upper := strings.ToUpper(fullSHA1Lower)
	preSHA1Upper := strings.ToUpper(preSHA1Lower)

	// Step 1: Initialize the upload using the selected 115 protocol.
	initResp, err := c.apiUploadInit(ctx, cookieAccount, parentID, uploadName, actualSize, fullSHA1Upper, preSHA1Upper, "", "")
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}

	// Step 2: Handle secondary verification (status 6, 7, 8).
	for round := 0; round < 3 && (initResp.Status == 6 || initResp.Status == 7 || initResp.Status == 8); round++ {
		start, end, parseErr := parseSignCheckRange(initResp.SignCheck, actualSize)
		if parseErr != nil {
			return provider.RemoteEntry{}, parseErr
		}
		signValLower, hashErr := computeRangeSHA1(ctx, ra, start, end-start+1)
		if hashErr != nil {
			return provider.RemoteEntry{}, mapError(hashErr)
		}
		initResp, err = c.apiUploadInit(ctx, cookieAccount, parentID, uploadName, actualSize, fullSHA1Upper, preSHA1Upper, initResp.SignKey, strings.ToUpper(signValLower))
		if err != nil {
			return provider.RemoteEntry{}, mapError(err)
		}
	}

	// Rapid upload succeeded.
	if initResp.Status == 2 {
		fileID := string(initResp.FileID)
		if cookieAccount != nil && initResp.PickCode != "" {
			var files []struct {
				FID flexString `json:"fid"`
			}
			query := url.Values{"pick_code": {initResp.PickCode}}
			if _, err := c.cookieJSON(ctx, http.MethodGet, cookieWebAPI+"/files/get_info", query, nil, true, &files); err == nil && len(files) > 0 {
				fileID = string(files[0].FID)
			}
		}
		if uploadName != fileName {
			fileID, err = c.finalizeOverwriteSwap(ctx, parentID, fileName, uploadName, fileID, existingFile)
			if err != nil {
				c.cache.invalidateDir(parentID, parentRel)
				return provider.RemoteEntry{}, mapError(err)
			}
		}
		if reportProgress != nil && actualSize > 0 {
			reportProgress(actualSize)
		}
		c.cache.invalidateDir(parentID, parentRel)
		return provider.RemoteEntry{
			RemoteID: fileID,
			ParentID: parentID,
			Name:     fileName,
			RelPath:  clean,
			IsDir:    false,
			Size:     actualSize,
			ModTime:  modTime.UTC(),
			HashAlgo: provider.HashSHA1,
			Hash:     fullSHA1Lower,
		}, nil
	}

	if initResp.Status != 1 {
		return provider.RemoteEntry{}, fmt.Errorf("pan115 upload init returned unexpected status %d", initResp.Status)
	}

	// Step 3: Acquire the OSS STS token.
	sts, err := c.fetchOSSCredentials(ctx)
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	holder := newSTSHolder(sts, func(rCtx context.Context) (ossCredentials, error) {
		c.invalidateOSSCredentials()
		return c.fetchOSSCredentials(rCtx)
	})
	cbHeaders := encodeOSSCallback(initResp.Callback.Value)

	// Step 4: Upload to Aliyun OSS (single PUT for small files, multipart for large files).
	var callbackBody []byte
	if actualSize <= c.effectiveMultipartThreshold() {
		callbackBody, err = c.uploadSingleOSS(ctx, holder, initResp.Bucket, initResp.Object, ra, actualSize, cbHeaders, throttleBytes, reportProgress)
	} else {
		callbackBody, err = c.uploadMultipartOSS(ctx, holder, initResp.Bucket, initResp.Object, ra, actualSize, cbHeaders, throttleBytes, reportProgress)
	}
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}

	fileID, err := parseOSSCallbackFileID(callbackBody, string(initResp.FileID), cbHeaders.Callback != "")
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}

	if uploadName != fileName {
		fileID, err = c.finalizeOverwriteSwap(ctx, parentID, fileName, uploadName, fileID, existingFile)
		if err != nil {
			c.cache.invalidateDir(parentID, parentRel)
			return provider.RemoteEntry{}, mapError(err)
		}
	}

	c.cache.invalidateDir(parentID, parentRel)
	return provider.RemoteEntry{
		RemoteID: fileID,
		ParentID: parentID,
		Name:     fileName,
		RelPath:  clean,
		IsDir:    false,
		Size:     actualSize,
		ModTime:  modTime.UTC(),
		HashAlgo: provider.HashSHA1,
		Hash:     fullSHA1Lower,
	}, nil
}

const pan115SwapBackupPrefix = ".opensync.tmp.swap.pan115."

// finalizeOverwriteSwap atomically replaces an existing target file with the
// newly uploaded staging file: rename existing -> backup, rename staging ->
// targetName, delete backup. If renaming staging -> targetName fails, roll back
// backup -> targetName and delete the staging file.
func (c *Client) finalizeOverwriteSwap(
	ctx context.Context,
	parentID, targetName, stagingName, newFileID string,
	existing *Entry,
) (string, error) {
	if newFileID == "" {
		staged, found, err := c.findChildFresh(ctx, parentID, stagingName)
		if err != nil {
			return "", fmt.Errorf("pan115: locate uploaded staging file %q: %w", stagingName, err)
		}
		if !found || staged.FID == "" {
			return "", fmt.Errorf("pan115: uploaded staging file %q not found", stagingName)
		}
		newFileID = staged.FID
	}

	if existing == nil || existing.FID == "" {
		if foundEntry, found, err := c.findChildFresh(ctx, parentID, targetName); err == nil && found && foundEntry.FID != "" && foundEntry.FID != newFileID {
			if foundEntry.IsDir {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				_ = c.apiDeleteFiles(cleanupCtx, newFileID, parentID)
				cancel()
				return "", fmt.Errorf("pan115: cannot replace directory %q with uploaded file", targetName)
			}
			existing = &foundEntry
		}
	}

	var backupName string
	if existing != nil && existing.FID != "" && existing.FID != newFileID {
		backupName = pan115SwapBackupPrefix + randomHex(6) + "." + targetName
		if err := c.apiUpdateFile(ctx, existing.FID, backupName); err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			_ = c.apiDeleteFiles(cleanupCtx, newFileID, parentID)
			cancel()
			return "", err
		}
	}

	if err := c.apiUpdateFile(ctx, newFileID, targetName); err != nil {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		var rbErr error
		if existing != nil && backupName != "" {
			rbErr = c.apiUpdateFile(rbCtx, existing.FID, targetName)
		}
		_ = c.apiDeleteFiles(rbCtx, newFileID, parentID)
		if rbErr != nil {
			return "", fmt.Errorf("%w: pan115 overwrite swap failed for %q and rollback of backup %q failed: %w",
				provider.ErrRecoveryRequired, targetName, backupName, errors.Join(err, rbErr))
		}
		return "", err
	}

	if existing != nil && existing.FID != "" && existing.FID != newFileID {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		_ = c.apiDeleteFiles(cleanupCtx, existing.FID, parentID)
		cancel()
	}
	return newFileID, nil
}

func (c *Client) apiUploadInit(ctx context.Context, account *cookieUploadAccount, parentID, fileName string, fileSize int64, fullSHA1Upper, preSHA1Upper, signKey, signVal string) (*uploadInitData, error) {
	if account != nil {
		return c.cookieUploadInit(ctx, account, parentID, fileName, fileSize, fullSHA1Upper, signKey, signVal)
	}
	form := url.Values{
		"file_name": {fileName},
		"file_size": {strconv.FormatInt(fileSize, 10)},
		"target":    {"U_1_" + parentID},
		"fileid":    {fullSHA1Upper},
		"preid":     {preSHA1Upper},
	}
	if signKey != "" {
		form.Set("sign_key", signKey)
	}
	if signVal != "" {
		form.Set("sign_val", signVal)
	}
	var out uploadInitData
	if err := c.doAPIForm(ctx, http.MethodPost, pathUploadInit, nil, form, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

const defaultOSSCredsCacheTTL = 5 * time.Minute

func parseOSSExpiration(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Now().Add(defaultOSSCredsCacheTTL)
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Add(-time.Minute)
		}
	}
	return time.Now().Add(defaultOSSCredsCacheTTL)
}

func (c *Client) invalidateOSSCredentials() {
	c.ossCredsMu.Lock()
	c.cachedOSSCreds = ossCredentials{}
	c.ossCredsExp = time.Time{}
	c.ossCredsMu.Unlock()
}

func (c *Client) fetchOSSCredentials(ctx context.Context) (ossCredentials, error) {
	c.ossCredsMu.Lock()
	cached := c.cachedOSSCreds
	valid := cached.AccessKeyID != "" && time.Now().Before(c.ossCredsExp)
	c.ossCredsMu.Unlock()
	if valid {
		return cached, nil
	}

	var (
		creds ossCredentials
		exp   time.Time
		err   error
	)
	if c.cookie != "" {
		creds, exp, err = c.cookieOSSCredentials(ctx)
		if err != nil {
			return ossCredentials{}, err
		}
	} else {
		var tok uploadTokenData
		if err := c.doAPIForm(ctx, http.MethodGet, pathUploadGetToken, nil, nil, &tok); err != nil {
			return ossCredentials{}, err
		}
		if tok.AccessKeyID == "" || tok.AccessKeySecret == "" {
			return ossCredentials{}, errors.New("pan115 upload/get_token returned incomplete STS credentials")
		}
		creds = ossCredentials{
			Endpoint:        tok.Endpoint,
			AccessKeyID:     tok.AccessKeyID,
			AccessKeySecret: tok.AccessKeySecret,
			SecurityToken:   tok.SecurityToken,
		}
		exp = parseOSSExpiration(tok.Expiration)
	}
	c.ossCredsMu.Lock()
	c.cachedOSSCreds = creds
	c.ossCredsExp = exp
	c.ossCredsMu.Unlock()
	return creds, nil
}

// stsHolder coordinates STS credential refresh across concurrent part uploaders.
type stsHolder struct {
	mu      sync.Mutex
	creds   ossCredentials
	refresh func(context.Context) (ossCredentials, error)
}

func newSTSHolder(initial ossCredentials, refresh func(context.Context) (ossCredentials, error)) *stsHolder {
	return &stsHolder{
		creds:   initial,
		refresh: refresh,
	}
}

func (h *stsHolder) current() ossCredentials {
	h.mu.Lock()
	c := h.creds
	h.mu.Unlock()
	return c
}

func (h *stsHolder) refreshIfMatches(ctx context.Context, failedToken string) (ossCredentials, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.creds.SecurityToken != failedToken {
		return h.creds, nil
	}
	next, err := h.refresh(ctx)
	if err != nil {
		return ossCredentials{}, err
	}
	h.creds = next
	return next, nil
}

func (c *Client) uploadSingleOSS(
	ctx context.Context,
	holder *stsHolder,
	bucket, object string,
	ra io.ReaderAt,
	size int64,
	cb ossCallbackHeaders,
	throttleBytes func(context.Context, int) error,
	reportProgress func(int64),
) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		creds := holder.current()
		var body io.Reader
		var pr *pacedUploadReader
		if size > 0 {
			sr := io.NewSectionReader(ra, 0, size)
			if throttleBytes != nil || reportProgress != nil {
				pr = &pacedUploadReader{
					ctx:            ctx,
					r:              sr,
					throttleBytes:  throttleBytes,
					reportProgress: reportProgress,
				}
				body = pr
			} else {
				body = sr
			}
		}

		raw, err := c.oss.putObject(ctx, creds, bucket, object, body, size, cb)
		if err == nil {
			return raw, nil
		}
		lastErr = err
		if pr != nil {
			pr.rollback()
		}
		if isOSSSecurityTokenExpired(err) {
			if _, rErr := holder.refreshIfMatches(ctx, creds.SecurityToken); rErr != nil {
				return nil, rErr
			}
			continue
		}
		if !isRetryableOSSError(err) || attempt == 2 {
			return nil, err
		}
		if err := sleepContext(ctx, time.Duration(attempt+1)*500*time.Millisecond); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

func (c *Client) uploadMultipartOSS(
	ctx context.Context,
	holder *stsHolder,
	bucket, object string,
	ra io.ReaderAt,
	size int64,
	cb ossCallbackHeaders,
	throttleBytes func(context.Context, int) error,
	reportProgress func(int64),
) ([]byte, error) {
	// 115 verifies the whole-file SHA1 while parts are appended, so multipart
	// uploads must use OSS sequential mode and be sent in part order.
	sequential := true

	var uploadID string
	for attempt := 0; attempt < 2; attempt++ {
		creds := holder.current()
		id, err := c.oss.initiateMultipartUpload(ctx, creds, bucket, object, sequential)
		if err == nil {
			uploadID = id
			break
		}
		if isOSSSecurityTokenExpired(err) && attempt == 0 {
			if _, rErr := holder.refreshIfMatches(ctx, creds.SecurityToken); rErr != nil {
				return nil, rErr
			}
			continue
		}
		return nil, err
	}

	abortUpload := func() {
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = c.oss.abortMultipartUpload(abortCtx, holder.current(), bucket, object, uploadID)
	}

	partSize := c.calcPartSize(size)
	partCount := int((size + partSize - 1) / partSize)
	if partCount < 1 {
		partCount = 1
	}
	completedParts := make([]ossCompletePart, partCount)

	uploadOnePart := func(partCtx context.Context, partIdx int) error {
		partNumber := partIdx + 1
		offset := int64(partIdx) * partSize
		length := partSize
		if offset+length > size {
			length = size - offset
		}

		var lastErr error
		for attempt := 0; attempt < 3; attempt++ {
			if partCtx.Err() != nil {
				return partCtx.Err()
			}
			creds := holder.current()
			sr := io.NewSectionReader(ra, offset, length)
			var body io.Reader = sr
			var pr *pacedUploadReader
			if throttleBytes != nil || reportProgress != nil {
				pr = &pacedUploadReader{
					ctx:            partCtx,
					r:              sr,
					throttleBytes:  throttleBytes,
					reportProgress: reportProgress,
				}
				body = pr
			}
			etag, err := c.oss.uploadPart(partCtx, creds, bucket, object, uploadID, partNumber, body, length)
			if err == nil {
				completedParts[partIdx] = ossCompletePart{
					PartNumber: partNumber,
					ETag:       etag,
				}
				return nil
			}
			lastErr = err
			if pr != nil {
				pr.rollback()
			}
			if isOSSSecurityTokenExpired(err) {
				if _, rErr := holder.refreshIfMatches(partCtx, creds.SecurityToken); rErr != nil {
					return rErr
				}
				continue
			}
			if !isRetryableOSSError(err) || attempt == 2 {
				return err
			}
			if err := sleepContext(partCtx, time.Duration(attempt+1)*500*time.Millisecond); err != nil {
				return err
			}
		}
		return lastErr
	}

	for i := 0; i < partCount; i++ {
		if err := uploadOnePart(ctx, i); err != nil {
			abortUpload()
			return nil, err
		}
	}

	// Complete multipart upload with 115 callback headers.
	var callbackBody []byte
	for attempt := 0; attempt < 2; attempt++ {
		creds := holder.current()
		raw, err := c.oss.completeMultipartUpload(ctx, creds, bucket, object, uploadID, completedParts, cb)
		if err == nil {
			callbackBody = raw
			break
		}
		if isOSSSecurityTokenExpired(err) && attempt == 0 {
			if _, rErr := holder.refreshIfMatches(ctx, creds.SecurityToken); rErr != nil {
				abortUpload()
				return nil, rErr
			}
			continue
		}
		abortUpload()
		return nil, err
	}

	return callbackBody, nil
}

func isRetryableOSSError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var ossErr *ossServiceError
	if errors.As(err, &ossErr) {
		return ossErr.HTTPStatus >= 500 || ossErr.HTTPStatus == http.StatusTooManyRequests
	}
	return true
}

func parseOSSCallbackFileID(body []byte, fallbackID string, callbackRequired bool) (string, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		if callbackRequired {
			return "", errors.New("pan115 OSS callback returned an empty or non-JSON response")
		}
		return fallbackID, nil
	}
	var cb ossCallbackResp
	if err := json.Unmarshal(trimmed, &cb); err != nil {
		if callbackRequired {
			return "", fmt.Errorf("pan115 decode OSS callback: %w", err)
		}
		return fallbackID, nil
	}
	if !bool(cb.State) && (cb.Code != 0 || cb.Message != "") {
		return "", &apiError{Code: cb.Code, Message: firstNonEmpty(cb.Message, "115 OSS callback failed")}
	}
	if id := strings.TrimSpace(string(cb.Data.FileID)); id != "" {
		return id, nil
	}
	if callbackRequired {
		return "", errors.New("pan115 OSS callback response is missing file_id")
	}
	return fallbackID, nil
}

// --- SHA1 hashing helpers ---

func computeUploadSHA1s(ctx context.Context, ra io.ReaderAt, size int64) (fullLower, preLower string, err error) {
	fullH := sha1.New()
	preH := sha1.New()
	if size == 0 {
		empty := hex.EncodeToString(fullH.Sum(nil))
		return empty, empty, nil
	}

	preLimit := min(size, preHashSize)
	buf := make([]byte, 256<<10)
	var offset int64
	for offset < size {
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		toRead := min(int64(len(buf)), size-offset)
		n, readErr := ra.ReadAt(buf[:toRead], offset)
		if n > 0 {
			chunk := buf[:n]
			_, _ = fullH.Write(chunk)
			if offset < preLimit {
				preNeed := min(int64(n), preLimit-offset)
				_, _ = preH.Write(chunk[:preNeed])
			}
			offset += int64(n)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && offset == size {
				break
			}
			return "", "", readErr
		}
	}
	return hex.EncodeToString(fullH.Sum(nil)), hex.EncodeToString(preH.Sum(nil)), nil
}

func computeRangeSHA1(ctx context.Context, ra io.ReaderAt, offset, length int64) (string, error) {
	h := sha1.New()
	if length <= 0 {
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	buf := make([]byte, min(length, 256<<10))
	var done int64
	for done < length {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		toRead := min(int64(len(buf)), length-done)
		n, readErr := ra.ReadAt(buf[:toRead], offset+done)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			done += int64(n)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && done == length {
				break
			}
			return "", readErr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func parseSignCheckRange(signCheck string, fileSize int64) (start, end int64, err error) {
	parts := strings.Split(strings.TrimSpace(signCheck), "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("pan115 invalid sign_check range %q", signCheck)
	}
	start, err = strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("pan115 invalid sign_check start %q: %w", signCheck, err)
	}
	end, err = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("pan115 invalid sign_check end %q: %w", signCheck, err)
	}
	if start < 0 || end < start || end >= fileSize {
		return 0, 0, fmt.Errorf("pan115 sign_check range %d-%d out of bounds for size %d", start, end, fileSize)
	}
	return start, end, nil
}

// --- Zero-spill upload source & pacing helpers ---

type pacedUploadReader struct {
	ctx            context.Context
	r              io.Reader
	throttleBytes  func(context.Context, int) error
	reportProgress func(int64)
	sent           atomic.Int64
}

func (p *pacedUploadReader) Read(buf []byte) (int, error) {
	if p.ctx.Err() != nil {
		return 0, p.ctx.Err()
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

func (p *pacedUploadReader) rollback() {
	if sent := p.sent.Swap(0); sent > 0 && p.reportProgress != nil {
		p.reportProgress(-sent)
	}
}

type seekReaderAt struct {
	mu       sync.Mutex
	rs       io.ReadSeeker
	startPos int64
	limit    int64
}

func (s *seekReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("pan115: negative offset")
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
	// 1. Direct io.ReaderAt fast path.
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

	// 3. Non-seekable stream: <= 4 MiB in memory, larger spooled to temp file.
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
		return nil, 0, nil, fmt.Errorf("pan115 buffer upload stream: %w", err)
	}
	if n <= maxMemorySpoolBytes {
		if declaredSize >= 0 && n != declaredSize {
			return nil, 0, nil, fmt.Errorf("pan115 upload stream size mismatch: declared %d, read %d", declaredSize, n)
		}
		return bytes.NewReader(mem.Bytes()), n, nil, nil
	}

	return spoolReaderToTempFile(src, mem.Bytes(), declaredSize)
}

func spoolReaderToTempFile(r io.Reader, prefix []byte, declaredSize int64) (io.ReaderAt, int64, func(), error) {
	tmp, err := os.CreateTemp("", "opensync-pan115-upload-*")
	if err != nil {
		return nil, 0, nil, fmt.Errorf("pan115 create temp upload file: %w", err)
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
			return nil, 0, nil, fmt.Errorf("pan115 write temp upload file: %w", wErr)
		}
		total += int64(nw)
	}
	copied, cErr := io.Copy(tmp, r)
	if cErr != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("pan115 spool upload stream: %w", cErr)
	}
	total += copied
	if declaredSize >= 0 && total != declaredSize {
		cleanup()
		return nil, 0, nil, fmt.Errorf("pan115 upload stream size mismatch: declared %d, read %d", declaredSize, total)
	}
	return tmp, total, cleanup, nil
}
