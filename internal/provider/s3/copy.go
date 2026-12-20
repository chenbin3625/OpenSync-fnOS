// Copyright 2026 opensync Contributors
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// copyObjectWithVersion keeps every multipart request pinned to the source
// version observed by the caller.
func (c *Client) copyObjectWithVersion(ctx context.Context, srcKey, dstKey string, size int64, sourceETag string) error {
	if strings.TrimSpace(sourceETag) == "" {
		return fmt.Errorf("%w: S3 source ETag is unavailable for conditional copy", provider.ErrUnsupported)
	}
	if size > c.singleCopyLimit {
		return c.copyObjectMultipart(ctx, srcKey, dstKey, size, sourceETag)
	}
	if err := c.copyObjectSingle(ctx, srcKey, dstKey, sourceETag); err != nil {
		if !isCopyObjectTooLargeError(err) {
			return err
		}
		return c.copyObjectMultipart(ctx, srcKey, dstKey, size, sourceETag)
	}
	return nil
}

func (c *Client) copyObjectMultipart(ctx context.Context, srcKey, dstKey string, size int64, sourceETag string) error {
	if size <= 0 {
		return c.copyObjectSingle(ctx, srcKey, dstKey, sourceETag)
	}
	partSize := c.choosePartSize(size)
	numParts := int((size + partSize - 1) / partSize)
	if numParts <= 0 || numParts > MaxMultipartParts {
		return fmt.Errorf("s3: multipart copy requires %d parts, maximum is %d", numParts, MaxMultipartParts)
	}

	uploadID, err := c.createMultipartUpload(ctx, dstKey)
	if err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			c.abortMultipartUpload(ctx, dstKey, uploadID)
		}
	}()

	parts := make(map[int]string, numParts)
	copyCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	partCh := make(chan int, numParts)
	for partNumber := 1; partNumber <= numParts; partNumber++ {
		partCh <- partNumber
	}
	close(partCh)

	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	setErr := func(copyErr error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = copyErr
		}
		mu.Unlock()
		cancel()
	}

	workers := min(c.uploadConcurrency, numParts)
	if c.pacer != nil {
		workers = c.pacer.EffectiveConcurrency(workers)
	}
	if workers < 1 {
		workers = 1
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for partNumber := range partCh {
				if copyCtx.Err() != nil {
					return
				}
				offset := int64(partNumber-1) * partSize
				length := partByteLen(size, partSize, partNumber)
				etag, copyErr := c.uploadPartCopy(copyCtx, srcKey, dstKey, uploadID, partNumber, offset, length, sourceETag)
				if copyErr != nil {
					setErr(copyErr)
					return
				}
				mu.Lock()
				parts[partNumber] = etag
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if _, err := c.completeMultipartUploadIfAbsent(ctx, dstKey, uploadID, parts); err != nil {
		return err
	}
	completed = true
	return nil
}

func (c *Client) uploadPartCopy(
	ctx context.Context,
	srcKey string,
	dstKey string,
	uploadID string,
	partNumber int,
	offset int64,
	length int64,
	sourceETag string,
) (string, error) {
	if length <= 0 {
		return "", fmt.Errorf("s3: UploadPartCopy part %d has invalid length %d", partNumber, length)
	}
	q := url.Values{
		"partNumber": {strconv.Itoa(partNumber)},
		"uploadId":   {uploadID},
	}
	headers := map[string]string{
		"X-Amz-Copy-Source":          encodeCopySource(c.bucket, srcKey),
		"X-Amz-Copy-Source-Range":    fmt.Sprintf("bytes=%d-%d", offset, offset+length-1),
		"X-Amz-Copy-Source-If-Match": conditionalETag(sourceETag),
	}
	resp, err := c.doRequest(ctx, http.MethodPut, dstKey, q, nil, headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, readErr := readResponseBody(resp, 256<<10)
	if readErr != nil {
		return "", fmt.Errorf("s3: read UploadPartCopy response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", c.uploadPartCopyError(resp, body)
	}

	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	if len(strings.TrimSpace(string(body))) > 0 {
		var envelope struct {
			XMLName xml.Name
			ETag    string `xml:"ETag"`
		}
		if err := xml.Unmarshal(body, &envelope); err != nil {
			return "", fmt.Errorf("s3: decode UploadPartCopy XML: %w", err)
		}
		if strings.EqualFold(envelope.XMLName.Local, "Error") {
			return "", c.uploadPartCopyError(resp, body)
		}
		if strings.EqualFold(envelope.XMLName.Local, "CopyPartResult") {
			if resultETag := strings.TrimSpace(envelope.ETag); resultETag != "" {
				etag = resultETag
			}
		}
	}
	if etag == "" {
		return "", fmt.Errorf("s3: UploadPartCopy part %d response missing ETag", partNumber)
	}
	return etag, nil
}

func (c *Client) uploadPartCopyError(resp *http.Response, body []byte) error {
	err := c.parseErrorResponse("UploadPartCopy", resp, body)
	if isUploadPartCopyUnsupported(err) {
		return fmt.Errorf("%w: %w", provider.ErrUnsupported, err)
	}
	return err
}

func isCopyObjectTooLargeError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode == http.StatusRequestEntityTooLarge {
		return true
	}
	switch apiErr.Code {
	case "EntityTooLarge", "EntityTooLargeException", "ObjectTooLarge":
		return true
	}
	message := strings.ToLower(apiErr.Message)
	return strings.Contains(message, "5 gb") ||
		strings.Contains(message, "5gb") ||
		strings.Contains(message, "5 gib") ||
		strings.Contains(message, "5gib") ||
		strings.Contains(message, "larger than the maximum allowable size") ||
		strings.Contains(message, "exceeds the maximum allowed size")
}

func isUploadPartCopyUnsupported(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode == http.StatusMethodNotAllowed || apiErr.StatusCode == http.StatusNotImplemented {
		return true
	}
	switch apiErr.Code {
	case "NotImplemented", "MethodNotAllowed", "UnsupportedOperation", "InvalidAction":
		return true
	}
	message := strings.ToLower(apiErr.Message)
	return strings.Contains(message, "not implemented") ||
		strings.Contains(message, "not supported") ||
		strings.Contains(message, "unsupported")
}
