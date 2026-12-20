// Copyright 2026 opensync Contributors
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func (c *Client) createMultipartUpload(ctx context.Context, key string) (string, error) {
	headers := c.objectWriteHeaders("")
	resp, err := c.doRequest(ctx, http.MethodPost, key, url.Values{"uploads": {""}}, nil, headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, readErr := readResponseBody(resp, 256<<10)
	if readErr != nil {
		return "", fmt.Errorf("s3: read CreateMultipartUpload response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", c.parseErrorResponse("CreateMultipartUpload", resp, body)
	}
	var parsed initiateMultipartUploadResult
	if err := xml.Unmarshal(body, &parsed); err != nil || strings.TrimSpace(parsed.UploadID) == "" {
		return "", errors.New("s3: CreateMultipartUpload returned empty UploadId")
	}
	return strings.TrimSpace(parsed.UploadID), nil
}

func (c *Client) listParts(ctx context.Context, key, uploadID string) (map[int]string, bool, error) {
	parts := make(map[int]string)
	seenMarkers := make(map[string]struct{})
	marker := ""
	prevMarkerNum := 0
	prevMaxPart := 0
	for {
		q := url.Values{"uploadId": {uploadID}}
		if marker != "" {
			q.Set("part-number-marker", marker)
		}
		resp, err := c.doRequest(ctx, http.MethodGet, key, q, nil, nil)
		if err != nil {
			return nil, false, err
		}
		body, readErr := readResponseBody(resp, 4<<20)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, false, fmt.Errorf("s3: read ListParts response: %w", readErr)
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, false, nil
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			var xmlErr s3ErrorXML
			if xml.Unmarshal(body, &xmlErr) == nil && strings.TrimSpace(xmlErr.Code) == "NoSuchUpload" {
				return nil, false, nil
			}
			return nil, false, c.parseErrorResponse("ListParts", resp, body)
		}

		var parsed listPartsResult
		if err := xml.Unmarshal(body, &parsed); err != nil {
			return nil, false, fmt.Errorf("s3: decode ListParts XML: %w", err)
		}
		pageMaxPart := 0
		for _, p := range parsed.Parts {
			if p.PartNumber > 0 && strings.TrimSpace(p.ETag) != "" {
				parts[p.PartNumber] = strings.TrimSpace(p.ETag)
			}
			if p.PartNumber > pageMaxPart {
				pageMaxPart = p.PartNumber
			}
		}
		if !parsed.IsTruncated {
			break
		}
		nextMarker := strings.TrimSpace(parsed.NextPartNumberMarker)
		if nextMarker == "" {
			return nil, false, errors.New("s3: ListParts truncated response missing part marker")
		}
		if _, exists := seenMarkers[nextMarker]; exists {
			return nil, false, errors.New("s3: ListParts returned a repeated part marker")
		}
		if nextNum, err := strconv.Atoi(nextMarker); err == nil {
			if nextNum <= prevMarkerNum {
				return nil, false, errors.New("s3: ListParts part marker did not advance")
			}
			prevMarkerNum = nextNum
		}
		if pageMaxPart > 0 && pageMaxPart <= prevMaxPart {
			return nil, false, errors.New("s3: ListParts part numbers did not advance")
		}
		if pageMaxPart > prevMaxPart {
			prevMaxPart = pageMaxPart
		}
		seenMarkers[nextMarker] = struct{}{}
		marker = nextMarker
	}
	return parts, true, nil
}

func (c *Client) uploadPart(ctx context.Context, key, uploadID string, partNumber int, data []byte, payloadSHA256 string) (string, error) {
	q := url.Values{
		"partNumber": {strconv.Itoa(partNumber)},
		"uploadId":   {uploadID},
	}
	sum := md5.Sum(data)
	headers := map[string]string{
		"Content-MD5": base64.StdEncoding.EncodeToString(sum[:]),
	}
	resp, err := c.doRequestWithHash(ctx, http.MethodPut, key, q, data, payloadSHA256, headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := readResponseBody(resp, 256<<10)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", c.parseErrorResponse(fmt.Sprintf("UploadPart(%d)", partNumber), resp, body)
	}
	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	if etag == "" {
		return "", fmt.Errorf("s3: UploadPart %d response missing ETag header", partNumber)
	}
	return etag, nil
}

func (c *Client) completeMultipartUpload(ctx context.Context, key, uploadID string, parts map[int]string) (string, error) {
	return c.completeMultipartUploadWithHeaders(ctx, key, uploadID, parts, nil)
}

func (c *Client) completeMultipartUploadIfAbsent(ctx context.Context, key, uploadID string, parts map[int]string) (string, error) {
	return c.completeMultipartUploadWithHeaders(ctx, key, uploadID, parts, map[string]string{
		"If-None-Match": "*",
	})
}

func (c *Client) completeMultipartUploadWithHeaders(ctx context.Context, key, uploadID string, parts map[int]string, extraHeaders map[string]string) (string, error) {
	nums := make([]int, 0, len(parts))
	for n := range parts {
		nums = append(nums, n)
	}
	sort.Ints(nums)

	reqBody := completeMultipartUploadRequest{
		Parts: make([]completePartXML, 0, len(nums)),
	}
	for _, n := range nums {
		reqBody.Parts = append(reqBody.Parts, completePartXML{
			PartNumber: n,
			ETag:       parts[n],
		})
	}
	payload, err := xml.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("s3: marshal CompleteMultipartUpload XML: %w", err)
	}

	q := url.Values{"uploadId": {uploadID}}
	headers := map[string]string{"Content-Type": "application/xml"}
	maps.Copy(headers, extraHeaders)
	resp, err := c.doRequest(ctx, http.MethodPost, key, q, payload, headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, readErr := readResponseBody(resp, 512<<10)
	if readErr != nil {
		return "", fmt.Errorf("s3: read CompleteMultipartUpload response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", c.parseErrorResponse("CompleteMultipartUpload", resp, body)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return "", errors.New("s3: CompleteMultipartUpload returned an empty response")
	}

	var envelope struct {
		XMLName xml.Name
		ETag    string `xml:"ETag"`
	}
	if err := xml.Unmarshal(body, &envelope); err != nil {
		return "", fmt.Errorf("s3: decode CompleteMultipartUpload XML: %w", err)
	}
	if strings.EqualFold(envelope.XMLName.Local, "Error") {
		return "", c.parseErrorResponse("CompleteMultipartUpload", resp, body)
	}
	if !strings.EqualFold(envelope.XMLName.Local, "CompleteMultipartUploadResult") {
		return "", fmt.Errorf("s3: CompleteMultipartUpload returned unexpected XML root %q", envelope.XMLName.Local)
	}

	etag := strings.TrimSpace(envelope.ETag)
	if etag == "" {
		etag = strings.TrimSpace(resp.Header.Get("ETag"))
	}
	if etag == "" {
		return "", errors.New("s3: CompleteMultipartUpload result did not confirm the object")
	}
	return etag, nil
}

func (c *Client) abortMultipartUpload(ctx context.Context, key, uploadID string) {
	if uploadID == "" {
		return
	}
	abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	resp, err := c.doRequest(abortCtx, http.MethodDelete, key, url.Values{"uploadId": {uploadID}}, nil, nil)
	if err == nil && resp != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}
}

func (c *Client) choosePartSize(fileSize int64) int64 {
	partSize := c.chunkSize
	if fileSize > 0 {
		minForCount := (fileSize + MaxMultipartParts - 1) / MaxMultipartParts
		if minForCount > partSize {
			partSize = minForCount
		}
	}
	if partSize < c.minPartSize {
		partSize = c.minPartSize
	}
	return partSize
}

func partByteLen(fileSize, partSize int64, partNum int) int64 {
	offset := int64(partNum-1) * partSize
	rem := fileSize - offset
	if rem > partSize {
		return partSize
	}
	if rem < 0 {
		return 0
	}
	return rem
}

func computeHeadHash(ra io.ReaderAt, size int64) (string, error) {
	n := size
	if n > headHashBytes {
		n = headHashBytes
	}
	if n <= 0 {
		return emptyPayloadSHA256, nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(io.NewSectionReader(ra, 0, n), buf); err != nil {
		return "", fmt.Errorf("s3: compute head digest: %w", err)
	}
	return sha256Hex(buf), nil
}

func loadResumeRecord(statePath string) (*s3ResumeRecord, error) {
	data, err := os.ReadFile(statePath)
	if err != nil {
		return nil, err
	}
	var rec s3ResumeRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func saveResumeRecord(statePath string, rec s3ResumeRecord) error {
	dir := filepath.Dir(statePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("s3: create resume state dir: %w", err)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("s3: marshal resume state: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".s3-resume-*.tmp")
	if err != nil {
		return fmt.Errorf("s3: create temp resume state: %w", err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("s3: chmod temp resume state: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("s3: write temp resume state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("s3: close temp resume state: %w", err)
	}
	if err := os.Rename(tmpPath, statePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("s3: commit resume state: %w", err)
	}
	return nil
}

// uploadSeekableMultipart uploads a seekable/ReaderAt source via S3 multipart upload.
// When resumePath is non-empty, upload state is persisted atomically and existing
// parts are discovered via ListParts on retry so already-uploaded parts are skipped.
func (c *Client) uploadSeekableMultipart(
	ctx context.Context,
	key string,
	ra io.ReaderAt,
	fileSize int64,
	resumePath string,
) (string, error) {
	var (
		headHash      string
		uploadID      string
		partSize      int64
		existingParts map[int]string
		resume        s3ResumeRecord
	)

	if resumePath != "" {
		var err error
		headHash, err = computeHeadHash(ra, fileSize)
		if err != nil {
			return "", err
		}
		if rec, loadErr := loadResumeRecord(resumePath); loadErr == nil {
			validRec := rec.Bucket == c.bucket &&
				rec.Key == key &&
				rec.FileSize == fileSize &&
				rec.HeadHash == headHash &&
				rec.UploadID != "" &&
				rec.PartSize >= c.minPartSize &&
				int((fileSize+rec.PartSize-1)/rec.PartSize) <= MaxMultipartParts

			if validRec {
				serverParts, found, listErr := c.listParts(ctx, key, rec.UploadID)
				if listErr != nil {
					return "", listErr
				}
				if found {
					uploadID = rec.UploadID
					partSize = rec.PartSize
					existingParts = serverParts
					resume = *rec
				} else {
					// Stale upload (NoSuchUpload / 404): clean state and start fresh.
					_ = os.Remove(resumePath)
				}
			} else {
				// Input file or target changed: abort old upload session if same bucket/key and reset state.
				if rec.UploadID != "" && rec.Bucket == c.bucket && rec.Key == key {
					c.abortMultipartUpload(ctx, key, rec.UploadID)
				}
				_ = os.Remove(resumePath)
			}
		}
	}

	if uploadID == "" {
		partSize = c.choosePartSize(fileSize)
		id, err := c.createMultipartUpload(ctx, key)
		if err != nil {
			return "", err
		}
		uploadID = id
		existingParts = make(map[int]string)

		if resumePath != "" {
			resume = s3ResumeRecord{
				Bucket:    c.bucket,
				Key:       key,
				UploadID:  uploadID,
				PartSize:  partSize,
				FileSize:  fileSize,
				HeadHash:  headHash,
				UpdatedAt: c.now().UTC().Unix(),
			}
			if err := saveResumeRecord(resumePath, resume); err != nil {
				c.abortMultipartUpload(ctx, key, uploadID)
				return "", err
			}
		}
	}

	numParts := int((fileSize + partSize - 1) / partSize)
	partETags := make(map[int]string, numParts)
	missing := make([]int, 0, numParts)
	var (
		verifyDigest = sha256.New()
		verifyBuf    []byte
	)
	for pn := 1; pn <= numParts; pn++ {
		etag := existingParts[pn]
		if saved, ok := resume.Parts[pn]; ok && etag != "" && saved.ETag == etag {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			length := partByteLen(fileSize, partSize, pn)
			if verifyBuf == nil {
				verifyBuf = make([]byte, 32<<10)
			}
			verifyDigest.Reset()
			copied, err := io.CopyBuffer(verifyDigest, io.NewSectionReader(ra, int64(pn-1)*partSize, length), verifyBuf)
			if err != nil || copied != length {
				if err == nil {
					err = io.ErrUnexpectedEOF
				}
				return "", fmt.Errorf("s3: verify resumable part %d: %w", pn, err)
			}
			if hex.EncodeToString(verifyDigest.Sum(nil)) == saved.SHA256 {
				partETags[pn] = etag
				continue
			}
		}
		missing = append(missing, pn)
	}

	if len(missing) > 0 {
		if resumePath != "" && resume.Parts == nil {
			resume.Parts = make(map[int]s3ResumePart)
		}
		uploadCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		partCh := make(chan int, len(missing))
		for _, pn := range missing {
			partCh <- pn
		}
		close(partCh)

		var (
			mu          sync.Mutex
			saveMu      sync.Mutex
			resumeGen   uint64
			savedGen    uint64
			firstErr    error
			wg          sync.WaitGroup
		)
		setErr := func(err error) {
			mu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			mu.Unlock()
			cancel()
		}

		workers := min(c.uploadConcurrency, len(missing))
		if c.pacer != nil {
			workers = c.pacer.EffectiveConcurrency(workers)
		}
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for pn := range partCh {
					if uploadCtx.Err() != nil {
						return
					}
					offset := int64(pn-1) * partSize
					length := partByteLen(fileSize, partSize, pn)
					buf, release, err := provider.AcquireTransferBuffer(uploadCtx, int(length))
					if err != nil {
						setErr(fmt.Errorf("s3: reserve part %d buffer: %w", pn, err))
						return
					}
					if _, err := io.ReadFull(io.NewSectionReader(ra, offset, length), buf); err != nil {
						release()
						setErr(fmt.Errorf("s3: read part %d: %w", pn, err))
						return
					}
					var partSHA string
					if resumePath != "" {
						if len(buf) == 0 {
							partSHA = emptyPayloadSHA256
						} else {
							partSHA = sha256Hex(buf)
						}
					}
					etag, err := c.uploadPart(uploadCtx, key, uploadID, pn, buf, partSHA)
					release()
					if err != nil {
						setErr(err)
						return
					}
					var (
						snapshot    s3ResumeRecord
						snapshotGen uint64
					)
					mu.Lock()
					partETags[pn] = etag
					if resumePath != "" {
						resume.Parts[pn] = s3ResumePart{ETag: etag, SHA256: partSHA}
						resume.UpdatedAt = c.now().UTC().Unix()
						resumeGen++
						snapshotGen = resumeGen
						snapshot = resume
						snapshot.Parts = maps.Clone(resume.Parts)
					}
					mu.Unlock()
					if resumePath != "" {
						saveMu.Lock()
						if snapshotGen >= savedGen {
							savedGen = snapshotGen
							// If the checkpoint cannot be written, a retry will upload unverified parts again.
							_ = saveResumeRecord(resumePath, snapshot)
						}
						saveMu.Unlock()
					}
				}
			}()
		}
		wg.Wait()

		if firstErr != nil {
			if resumePath == "" {
				c.abortMultipartUpload(ctx, key, uploadID)
			}
			return "", firstErr
		}
		if ctx.Err() != nil {
			if resumePath == "" {
				c.abortMultipartUpload(ctx, key, uploadID)
			}
			return "", ctx.Err()
		}
	}

	if len(partETags) != numParts {
		return "", fmt.Errorf("s3: incomplete multipart parts (%d/%d)", len(partETags), numParts)
	}

	etag, err := c.completeMultipartUpload(ctx, key, uploadID, partETags)
	if err != nil {
		if resumePath == "" {
			c.abortMultipartUpload(ctx, key, uploadID)
		}
		return "", err
	}
	if resumePath != "" {
		_ = os.Remove(resumePath)
	}
	return etag, nil
}

// uploadStreaming uploads a non-seekable io.Reader without spilling the full
// stream to a temporary disk file. Streams <= partSize use single-shot PutObject;
// larger streams use bounded-memory concurrent multipart upload.
func (c *Client) uploadStreaming(ctx context.Context, key string, r io.Reader, declaredSize int64) (string, int64, error) {
	partSize := c.choosePartSize(declaredSize)

	chunk1, release1, eof1, err := readChunk(ctx, r, partSize)
	if err != nil {
		return "", 0, err
	}
	// Probe EOF without reserving another part while we hold the first.
	if !eof1 {
		var probe [1]byte
		n, _, err := fillChunk(ctx, r, probe[:])
		if err != nil {
			release1()
			return "", 0, err
		}
		if n == 0 {
			eof1 = true
		} else {
			r = io.MultiReader(bytes.NewReader(probe[:]), r)
		}
	}
	if eof1 {
		actual := int64(len(chunk1))
		if declaredSize >= 0 && actual != declaredSize {
			release1()
			return "", 0, fmt.Errorf("s3: stream size mismatch: declared %d, read %d", declaredSize, actual)
		}
		etag, putErr := c.putObject(ctx, key, chunk1, "")
		release1()
		return etag, actual, putErr
	}

	// Multiple parts: stream directly into multipart upload with bounded in-flight memory.
	uploadID, err := c.createMultipartUpload(ctx, key)
	if err != nil {
		release1()
		return "", 0, err
	}

	type partJob struct {
		partNum int
		data    []byte
		release func()
	}

	uploadCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan partJob)
	var (
		mu        sync.Mutex
		partETags = make(map[int]string)
		firstErr  error
		wg        sync.WaitGroup
	)
	setErr := func(e error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		mu.Unlock()
		cancel()
	}

	workers := c.uploadConcurrency
	if c.pacer != nil {
		workers = c.pacer.EffectiveConcurrency(workers)
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				if uploadCtx.Err() != nil {
					job.release()
					continue
				}
				etag, upErr := c.uploadPart(uploadCtx, key, uploadID, job.partNum, job.data, "")
				job.release()
				if upErr != nil {
					setErr(upErr)
					continue
				}
				mu.Lock()
				partETags[job.partNum] = etag
				mu.Unlock()
			}
		}()
	}

	sendJob := func(partNum int, data []byte, release func()) bool {
		select {
		case jobs <- partJob{partNum: partNum, data: data, release: release}:
			return true
		case <-uploadCtx.Done():
			return false
		}
	}

	totalRead := int64(len(chunk1))
	partNum := 1
	ok := sendJob(1, chunk1, release1)
	if !ok {
		release1()
	}

	var readErr error
	for ok {
		nextChunk, nextRelease, hitEOF, rErr := readChunk(uploadCtx, r, partSize)
		if rErr != nil {
			readErr = rErr
			cancel()
			break
		}
		if len(nextChunk) > 0 {
			partNum++
			if partNum > MaxMultipartParts {
				nextRelease()
				readErr = fmt.Errorf("s3: streaming upload exceeded maximum %d multipart parts", MaxMultipartParts)
				cancel()
				break
			}
			totalRead += int64(len(nextChunk))
			if !sendJob(partNum, nextChunk, nextRelease) {
				nextRelease()
				break
			}
		} else {
			nextRelease()
		}
		if hitEOF {
			break
		}
	}

	close(jobs)
	wg.Wait()

	if ctx.Err() != nil {
		c.abortMultipartUpload(ctx, key, uploadID)
		return "", 0, ctx.Err()
	}
	if firstErr != nil && !errors.Is(firstErr, context.Canceled) {
		c.abortMultipartUpload(ctx, key, uploadID)
		return "", 0, firstErr
	}
	if readErr != nil {
		c.abortMultipartUpload(ctx, key, uploadID)
		return "", 0, readErr
	}
	if firstErr != nil {
		c.abortMultipartUpload(ctx, key, uploadID)
		return "", 0, firstErr
	}
	if declaredSize >= 0 && totalRead != declaredSize {
		c.abortMultipartUpload(ctx, key, uploadID)
		return "", 0, fmt.Errorf("s3: stream size mismatch: declared %d, read %d", declaredSize, totalRead)
	}

	etag, err := c.completeMultipartUpload(ctx, key, uploadID, partETags)
	if err != nil {
		c.abortMultipartUpload(ctx, key, uploadID)
		return "", 0, err
	}
	return etag, totalRead, nil
}

func readChunk(ctx context.Context, r io.Reader, maxLen int64) ([]byte, func(), bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	buf, release, err := provider.AcquireTransferBuffer(ctx, int(maxLen))
	if err != nil {
		return nil, nil, false, fmt.Errorf("s3: reserve streaming part buffer: %w", err)
	}
	n, eof, err := fillChunk(ctx, r, buf)
	if err != nil {
		release()
		return nil, nil, false, err
	}
	return buf[:n], release, eof, nil
}

func fillChunk(ctx context.Context, r io.Reader, buf []byte) (int, bool, error) {
	total, zeroReads := 0, 0
	for total < len(buf) {
		if err := ctx.Err(); err != nil {
			return total, false, err
		}
		n, err := r.Read(buf[total:])
		total += n
		if errors.Is(err, io.EOF) {
			return total, true, nil
		}
		if err != nil {
			return total, false, err
		}
		if n == 0 {
			zeroReads++
			if zeroReads >= 100 {
				return total, false, io.ErrNoProgress
			}
			continue
		}
		zeroReads = 0
	}
	return total, false, nil
}

// --- Zero-spill seekable source adapters ---

// seekReaderAt adapts a concurrency-unsafe io.ReadSeeker into a mutex-protected
// io.ReaderAt anchored at startPos with optional byte cap limit.
type seekReaderAt struct {
	mu       sync.Mutex
	rs       io.ReadSeeker
	startPos int64
	limit    int64 // >= 0 enforces a byte cap relative to startPos; < 0 means unbounded
}

func (s *seekReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("s3: negative ReadAt offset")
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

func extractSeekableReaderAt(r io.Reader, declaredSize int64) (io.ReaderAt, int64, bool, error) {
	// 1. Direct io.ReaderAt fast path (*os.File, *bytes.Reader, *strings.Reader, *io.SectionReader).
	if ra, ok := r.(io.ReaderAt); ok {
		if seeker, okS := r.(io.Seeker); okS {
			if startPos, err := seeker.Seek(0, io.SeekCurrent); err == nil {
				if declaredSize >= 0 {
					if startPos == 0 {
						return ra, declaredSize, true, nil
					}
					return io.NewSectionReader(ra, startPos, declaredSize), declaredSize, true, nil
				}
				if endPos, err := seeker.Seek(0, io.SeekEnd); err == nil {
					if _, err := seeker.Seek(startPos, io.SeekStart); err != nil {
						return nil, 0, false, err
					}
					actualSize := max(endPos-startPos, 0)
					if startPos == 0 {
						return ra, actualSize, true, nil
					}
					return io.NewSectionReader(ra, startPos, actualSize), actualSize, true, nil
				}
			}
		} else if declaredSize >= 0 {
			return ra, declaredSize, true, nil
		}
	}

	// 2. io.ReadSeeker zero-spill fast path via mutex-protected seekReaderAt.
	if rs, ok := r.(io.ReadSeeker); ok {
		if startPos, err := rs.Seek(0, io.SeekCurrent); err == nil {
			actualSize := declaredSize
			canUse := actualSize >= 0
			if !canUse {
				if endPos, eErr := rs.Seek(0, io.SeekEnd); eErr == nil {
					if _, sErr := rs.Seek(startPos, io.SeekStart); sErr != nil {
						return nil, 0, false, sErr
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
				}, actualSize, true, nil
			}
		}
	}

	// 3. Non-seekable stream; caller uses zero-spill uploadStreaming.
	return nil, declaredSize, false, nil
}
