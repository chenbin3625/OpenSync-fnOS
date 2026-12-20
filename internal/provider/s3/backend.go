// Copyright 2026 opensync Contributors
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

var (
	_ provider.Backend        = (*Client)(nil)
	_ provider.VersionedMover = (*Client)(nil)
)

// Capabilities implements provider.Backend.
func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverS3)
	caps.DefaultConcurrency = c.uploadConcurrency
	if c.etagMD5Mode == etagMD5Never ||
		(c.etagMD5Mode == etagMD5Auto && isUnstableMD5SSE(c.serverSideEncryption)) {
		caps.PreferredHash = provider.HashNone
	} else {
		caps.PreferredHash = provider.HashMD5
	}
	if c.rateLimitQPS > 0 {
		caps.DefaultQPS = c.rateLimitQPS
	}
	return caps
}

// List implements provider.Backend by enumerating direct children under remotePath
// using ListObjectsV2 with delimiter="/".
func (c *Client) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	clean := cleanRemotePath(remotePath)
	prefix := ""
	if clean != "" {
		prefix = clean + "/"
	}

	var (
		entries    []provider.RemoteEntry
		seenDirs   = make(map[string]struct{})
		seenTokens = make(map[string]struct{})
		token      string
	)

	for {
		page, err := c.listPage(ctx, prefix, "/", token, defaultListMaxKeys)
		if err != nil {
			return nil, err
		}

		for _, cp := range page.CommonPrefixes {
			dirPath := strings.TrimSuffix(strings.TrimPrefix(cp.Prefix, "/"), "/")
			if dirPath != "" && !provider.ValidRelativePath(dirPath) {
				return nil, fmt.Errorf("s3: invalid common prefix %q", cp.Prefix)
			}
			if dirPath == "" || dirPath == clean {
				continue
			}
			if _, exists := seenDirs[dirPath]; exists {
				continue
			}
			seenDirs[dirPath] = struct{}{}
			entries = append(entries, provider.RemoteEntry{
				Name:    path.Base(dirPath),
				RelPath: dirPath,
				IsDir:   true,
			})
		}

		for _, obj := range page.Contents {
			objKey := obj.Key
			// Skip empty keys and the exact directory placeholder marker itself (e.g. "dir/").
			if objKey == "" || objKey == prefix {
				continue
			}
			if strings.HasSuffix(objKey, "/") {
				dirPath := strings.TrimSuffix(objKey, "/")
				if !provider.ValidRelativePath(dirPath) {
					return nil, fmt.Errorf("s3: invalid directory key %q", obj.Key)
				}
				if dirPath == "" || dirPath == clean {
					continue
				}
				if _, exists := seenDirs[dirPath]; exists {
					continue
				}
				seenDirs[dirPath] = struct{}{}
				entries = append(entries, provider.RemoteEntry{
					Name:    path.Base(dirPath),
					RelPath: dirPath,
					IsDir:   true,
					ModTime: parseS3Time(obj.LastModified),
				})
				continue
			}
			if !provider.ValidRelativePath(objKey) {
				return nil, fmt.Errorf("s3: invalid object key %q", obj.Key)
			}

			etag, hashAlgo, hashVal := c.parseObjectETag(obj.ETag, obj.ServerSideEncryption)
			entries = append(entries, provider.RemoteEntry{
				Name:     path.Base(objKey),
				RelPath:  objKey,
				IsDir:    false,
				Size:     obj.Size,
				ModTime:  parseS3Time(obj.LastModified),
				HashAlgo: hashAlgo,
				Hash:     hashVal,
				ETag:     etag,
			})
		}

		if !page.IsTruncated {
			break
		}
		if page.NextToken == "" {
			return nil, errors.New("s3: ListObjects truncated response missing next token")
		}
		if _, exists := seenTokens[page.NextToken]; exists {
			return nil, errors.New("s3: ListObjects returned a repeated next token")
		}
		seenTokens[page.NextToken] = struct{}{}
		token = page.NextToken
	}

	return entries, nil
}

// Stat implements provider.Backend. It checks HeadObject on the exact key first;
// on 404 it probes ListObjectsV2(prefix=key+"/", max-keys=1) to recognize virtual
// directories before returning provider.ErrNotFound.
func (c *Client) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	clean := cleanRemotePath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{
			Name:    "",
			RelPath: "",
			IsDir:   true,
		}, nil
	}

	entry, err := c.headObject(ctx, clean)
	if err == nil {
		return entry, nil
	}
	if !errors.Is(err, provider.ErrNotFound) {
		return provider.RemoteEntry{}, err
	}

	// Probe whether any object exists beneath key+"/" (virtual directory or marker).
	dirPrefix := clean + "/"
	page, listErr := c.listPage(ctx, dirPrefix, "", "", 1)
	if listErr != nil {
		return provider.RemoteEntry{}, listErr
	}
	if len(page.Contents) > 0 || len(page.CommonPrefixes) > 0 {
		var modTime time.Time
		if len(page.Contents) > 0 && page.Contents[0].Key == dirPrefix {
			modTime = parseS3Time(page.Contents[0].LastModified)
		}
		return provider.RemoteEntry{
			Name:    path.Base(clean),
			RelPath: clean,
			IsDir:   true,
			ModTime: modTime,
		}, nil
	}
	return provider.RemoteEntry{}, fmt.Errorf("%w: %s", provider.ErrNotFound, clean)
}

// Put implements provider.Backend using single-shot PutObject for files <= chunkSize
// and zero-spill concurrent multipart upload (with optional cross-restart ListParts
// resume via provider.UploadResumePathFromContext) for larger files.
func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	clean := cleanRemotePath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{}, errors.New("s3: put requires a non-empty remote path")
	}
	if r == nil {
		return provider.RemoteEntry{}, errors.New("s3: put reader must not be nil")
	}
	if modTime.IsZero() {
		modTime = c.now().UTC()
	}

	ra, actualSize, seekable, err := extractSeekableReaderAt(r, size)
	if err != nil {
		return provider.RemoteEntry{}, err
	}

	var rawETag string
	if seekable {
		if actualSize <= c.chunkSize {
			buf, release, bufErr := provider.AcquireTransferBuffer(ctx, int(actualSize))
			if bufErr != nil {
				return provider.RemoteEntry{}, fmt.Errorf("s3: reserve upload buffer: %w", bufErr)
			}
			if actualSize > 0 {
				if _, readErr := io.ReadFull(io.NewSectionReader(ra, 0, actualSize), buf); readErr != nil {
					release()
					return provider.RemoteEntry{}, fmt.Errorf("s3: read upload body: %w", readErr)
				}
			}
			rawETag, err = c.putObject(ctx, clean, buf, "")
			release()
		} else {
			resumePath := provider.UploadResumePathFromContext(ctx)
			rawETag, err = c.uploadSeekableMultipart(ctx, clean, ra, actualSize, resumePath)
		}
	} else {
		rawETag, actualSize, err = c.uploadStreaming(ctx, clean, r, size)
	}
	if err != nil {
		return provider.RemoteEntry{}, err
	}

	etag, hashAlgo, hashVal := parseETagWithMode(rawETag, c.etagMD5Mode, c.serverSideEncryption)
	return provider.RemoteEntry{
		Name:     path.Base(clean),
		RelPath:  clean,
		IsDir:    false,
		Size:     actualSize,
		ModTime:  modTime.UTC(),
		HashAlgo: hashAlgo,
		Hash:     hashVal,
		ETag:     etag,
	}, nil
}

// Open implements provider.Backend by streaming remotePath starting at byte offset.
func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	if offset < 0 {
		return nil, fmt.Errorf("s3: invalid open offset: %d", offset)
	}
	clean := cleanRemotePath(remotePath)
	if clean == "" {
		return nil, errors.New("s3: open requires a non-empty file path")
	}
	return c.getObject(ctx, clean, offset)
}

// Mkdir implements provider.Backend. When DirectoryMarkers is enabled it writes
// a 0-byte "key/" placeholder object; otherwise it succeeds as a virtual directory.
func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	clean := cleanRemotePath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{
			Name:    "",
			RelPath: "",
			IsDir:   true,
		}, nil
	}
	if c.directoryMarkers {
		if _, err := c.putObject(ctx, clean+"/", nil, "application/x-directory"); err != nil {
			return provider.RemoteEntry{}, err
		}
	}
	return provider.RemoteEntry{
		Name:    path.Base(clean),
		RelPath: clean,
		IsDir:   true,
		ModTime: c.now().UTC(),
	}, nil
}

// Delete implements provider.Backend by deleting the exact object key and, if it
// is a directory or missing, removing any objects beneath key+"/" cleanly.
func (c *Client) Delete(ctx context.Context, remotePath string) error {
	clean := cleanRemotePath(remotePath)
	if clean == "" {
		return errors.New("s3: cannot delete bucket root")
	}

	if _, err := c.headObject(ctx, clean); err == nil {
		if err := c.deleteObject(ctx, clean); err != nil && !errors.Is(err, provider.ErrNotFound) {
			return err
		}
		return nil
	} else if !errors.Is(err, provider.ErrNotFound) {
		return err
	}

	keys, err := c.listAllKeys(ctx, clean+"/")
	if err != nil {
		if errors.Is(err, provider.ErrNotFound) {
			return nil
		}
		return err
	}
	const maxDeleteBatch = 1000
	for i := 0; i < len(keys); i += maxDeleteBatch {
		end := min(i+maxDeleteBatch, len(keys))
		batch := keys[i:end]
		if len(batch) == 1 {
			if delErr := c.deleteObject(ctx, batch[0]); delErr != nil && !errors.Is(delErr, provider.ErrNotFound) {
				return delErr
			}
			continue
		}
		if delErr := c.deleteObjects(ctx, batch); delErr != nil {
			var apiErr *APIError
			if errors.As(delErr, &apiErr) &&
				(apiErr.StatusCode == http.StatusMethodNotAllowed || apiErr.StatusCode == http.StatusNotImplemented) {
				for _, k := range keys[i:] {
					if singleErr := c.deleteObject(ctx, k); singleErr != nil && !errors.Is(singleErr, provider.ErrNotFound) {
						return singleErr
					}
				}
				return nil
			}
			return delErr
		}
	}
	return nil
}

// DeleteIfUnchanged removes the observed key or the directory marker. Deleting
// the marker alone protects children created after the emptiness check.
func (c *Client) DeleteIfUnchanged(ctx context.Context, remotePath string, expected provider.RemoteEntry) error {
	clean := cleanRemotePath(remotePath)
	if clean == "" {
		return errors.New("s3: cannot delete bucket root")
	}
	current, err := c.Stat(ctx, clean)
	if err != nil {
		return err
	}
	if !provider.MatchesRemoteVersion(expected, current) {
		return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, clean)
	}
	if !current.IsDir {
		if current.ETag == "" {
			return fmt.Errorf("%w: S3 source ETag is unavailable for %s", provider.ErrUnsupported, clean)
		}
		return classifyS3MoveError(c.deleteObjectIfMatch(ctx, clean, current.ETag))
	}
	children, err := c.List(ctx, clean)
	if err != nil {
		return err
	}
	if len(children) != 0 {
		return fmt.Errorf("%w: directory %q is no longer empty", provider.ErrRemoteChanged, clean)
	}
	return c.deleteObject(ctx, clean+"/")
}

// Move implements provider.Backend via CopyObject + DeleteObject for files, or by
// copying all objects under srcPath+"/" to dstPath+"/" and deleting the originals.
func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	return c.move(ctx, srcPath, dstPath, nil)
}

// MoveIfUnchanged pins every copy and the final source delete to the observed
// source version.
func (c *Client) MoveIfUnchanged(ctx context.Context, srcPath, dstPath string, expected provider.RemoteEntry) error {
	return c.move(ctx, srcPath, dstPath, &expected)
}

func (c *Client) move(ctx context.Context, srcPath, dstPath string, expected *provider.RemoteEntry) error {
	srcClean := cleanRemotePath(srcPath)
	dstClean := cleanRemotePath(dstPath)
	if srcClean == "" || dstClean == "" {
		return errors.New("s3: move requires non-empty source and destination paths")
	}
	if srcClean == dstClean {
		return nil
	}
	if strings.HasPrefix(dstClean, srcClean+"/") {
		return fmt.Errorf("s3: cannot move directory %q into its own descendant %q", srcClean, dstClean)
	}

	// Single file move fast path.
	if entry, err := c.headObject(ctx, srcClean); err == nil {
		if expected != nil && !provider.MatchesRemoteVersion(*expected, entry) {
			return fmt.Errorf("%w: %s", provider.ErrRemoteChanged, srcClean)
		}
		if err := c.requireObjectAbsent(ctx, dstClean); err != nil {
			return err
		}
		page, listErr := c.listPage(ctx, dstClean+"/", "", "", 1)
		if listErr != nil {
			return listErr
		}
		if len(page.Contents) > 0 || len(page.CommonPrefixes) > 0 {
			return fmt.Errorf("%w: destination %s is not empty", provider.ErrRemoteChanged, dstClean)
		}
		if copyErr := c.copyObjectWithVersion(ctx, srcClean, dstClean, entry.Size, entry.ETag); copyErr != nil {
			return classifyS3MoveError(copyErr)
		}
		if delErr := c.deleteObjectIfMatch(ctx, srcClean, entry.ETag); delErr != nil {
			return fmt.Errorf("%w: conditional delete source %s failed after copy: %v",
				provider.ErrRecoveryRequired, srcClean, classifyS3MoveError(delErr))
		}
		return nil
	} else if !errors.Is(err, provider.ErrNotFound) && !errors.Is(err, provider.ErrUnsupported) {
		return err
	}

	if expected != nil && !expected.IsDir {
		return fmt.Errorf("%w: source file %s disappeared", provider.ErrRemoteChanged, srcClean)
	}

	// Directory prefix move.
	srcPrefix := srcClean + "/"
	objects, err := c.listAllObjects(ctx, srcPrefix)
	if err != nil {
		return err
	}
	if len(objects) == 0 {
		return fmt.Errorf("%w: %s", provider.ErrNotFound, srcClean)
	}
	for _, object := range objects {
		if object.ETag == "" {
			return fmt.Errorf("%w: S3 source ETag is unavailable for %s", provider.ErrUnsupported, object.RelPath)
		}
	}
	destinationPrefix := dstClean + "/"
	destPage, err := c.listPage(ctx, destinationPrefix, "", "", 1)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return err
	}
	if destPage != nil && (len(destPage.Contents) > 0 || len(destPage.CommonPrefixes) > 0) {
		return fmt.Errorf("%w: destination %s is not empty", provider.ErrRemoteChanged, dstClean)
	}
	if err := c.requireObjectAbsent(ctx, dstClean); err != nil {
		return err
	}

	// Copy all objects first so partial failure leaves source intact.
	for _, object := range objects {
		srcKey := object.RelPath
		suffix := strings.TrimPrefix(srcKey, srcPrefix)
		dstKey := dstClean + "/" + suffix
		if copyErr := c.copyObjectWithVersion(ctx, srcKey, dstKey, object.Size, object.ETag); copyErr != nil {
			return classifyS3MoveError(copyErr)
		}
	}
	for _, object := range objects {
		if delErr := c.deleteObjectIfMatch(ctx, object.RelPath, object.ETag); delErr != nil {
			return fmt.Errorf("%w: conditional delete source %s failed after copy: %v",
				provider.ErrRecoveryRequired, object.RelPath, classifyS3MoveError(delErr))
		}
	}
	remPage, err := c.listPage(ctx, srcPrefix, "", "", 1)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return err
	}
	if remPage != nil && (len(remPage.Contents) > 0 || len(remPage.CommonPrefixes) > 0) {
		return fmt.Errorf("%w: source directory %s changed while moving", provider.ErrRecoveryRequired, srcClean)
	}
	return nil
}

func (c *Client) requireObjectAbsent(ctx context.Context, key string) error {
	_, err := c.headObject(ctx, key)
	if err == nil {
		return fmt.Errorf("%w: destination %s already exists", provider.ErrRemoteChanged, key)
	}
	if errors.Is(err, provider.ErrNotFound) {
		return nil
	}
	return err
}

func classifyS3MoveError(err error) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	switch apiErr.StatusCode {
	case http.StatusPreconditionFailed, http.StatusConflict:
		return fmt.Errorf("%w: %v", provider.ErrRemoteChanged, err)
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return fmt.Errorf("%w: %v", provider.ErrUnsupported, err)
	}
	switch apiErr.Code {
	case "PreconditionFailed", "ConditionalRequestConflict":
		return fmt.Errorf("%w: %v", provider.ErrRemoteChanged, err)
	case "NotImplemented", "NotSupported", "UnsupportedOperation", "InvalidArgument":
		return fmt.Errorf("%w: %v", provider.ErrUnsupported, err)
	}
	return err
}

// DeltaList implements provider.Backend (S3 does not expose a native delta cursor).
func (c *Client) DeltaList(ctx context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

// TestConnection implements provider.Backend using HeadBucket with a ListObjectsV2
// max-keys=1 fallback when HeadBucket returns HTTP 405 Method Not Allowed.
func (c *Client) TestConnection(ctx context.Context) error {
	status, err := c.headBucket(ctx)
	if err == nil {
		return nil
	}
	if status == http.StatusMethodNotAllowed {
		_, listErr := c.listPage(ctx, "", "/", "", 1)
		return listErr
	}
	return err
}

// Close implements provider.Backend by releasing idle HTTP connections owned by this client.
func (c *Client) Close() error {
	if c.ownsHTTP && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	return nil
}
