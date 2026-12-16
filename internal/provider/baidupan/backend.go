package baidupan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	stdpath "path"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Compile-time interface assertions.
var (
	_ provider.Backend       = (*Client)(nil)
	_ provider.PacerProvider = (*Client)(nil)
)

// Capabilities implements provider.Backend.
func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverBaiduPan)
	if c.rateLimitQPS > 0 {
		caps.DefaultQPS = c.rateLimitQPS
	}
	return caps
}

// List implements provider.Backend by enumerating direct children of remotePath.
func (c *Client) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	relDir, absDir, err := c.toAbsPath(remotePath)
	if err != nil {
		return nil, err
	}

	files, err := c.listDirAbs(ctx, absDir)
	if err != nil {
		return nil, err
	}

	entries := make([]provider.RemoteEntry, 0, len(files))
	for _, f := range files {
		name := fileDisplayName(f)
		if name == "" {
			continue
		}
		childRel := name
		if relDir != "" {
			childRel = relDir + "/" + name
		}
		entries = append(entries, fileToRemoteEntry(f, childRel))
	}
	return entries, nil
}

// Stat implements provider.Backend by resolving metadata for remotePath via its
// parent directory listing (using short-TTL caching unless fresh metadata is required).
func (c *Client) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	rel, abs, err := c.toAbsPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if rel == "" {
		return provider.RemoteEntry{
			Name:    "",
			RelPath: "",
			IsDir:   true,
		}, nil
	}

	f, err := c.statAbs(ctx, abs)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	return fileToRemoteEntry(f, rel), nil
}

// Mkdir implements provider.Backend by recursively ensuring remotePath and its
// parent directories exist, returning idempotently if already present.
func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	rel, _, err := c.toAbsPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if rel == "" {
		return provider.RemoteEntry{
			Name:    "",
			RelPath: "",
			IsDir:   true,
		}, nil
	}

	c.mkdirMu.Lock()
	defer c.mkdirMu.Unlock()

	segments := strings.Split(rel, "/")
	curRel := ""
	var lastEntry provider.RemoteEntry

	for _, seg := range segments {
		if curRel == "" {
			curRel = seg
		} else {
			curRel = curRel + "/" + seg
		}
		_, curAbs, err := c.toAbsPath(curRel)
		if err != nil {
			return provider.RemoteEntry{}, err
		}

		// Fast path: check if directory already exists.
		existing, statErr := c.statAbs(ctx, curAbs)
		if statErr == nil {
			if existing.IsDir != 1 {
				return provider.RemoteEntry{}, fmt.Errorf("baidupan: cannot create directory %q: path exists as a file", curRel)
			}
			lastEntry = fileToRemoteEntry(existing, curRel)
			continue
		}
		if !errors.Is(statErr, provider.ErrNotFound) {
			return provider.RemoteEntry{}, statErr
		}

		// Create directory via /rest/2.0/xpan/file?method=create (isdir=1, rtype=0).
		var cResp createResp
		_, createErr := c.doXpanPostForm(ctx, "/rest/2.0/xpan/file", map[string]string{
			"method": "create",
		}, map[string]string{
			"path":  curAbs,
			"size":  "0",
			"isdir": "1",
			"rtype": "0",
		}, &cResp)

		parentAbs, _ := splitAbsParentBase(curAbs)
		c.cache.invalidateDir(parentAbs)

		if createErr != nil {
			var ae *apiError
			if errors.As(createErr, &ae) && isAlreadyExistsErrno(ae.Errno, ae.ErrorCode) {
				freshFile, fErr := c.statAbs(provider.WithFreshMetadata(ctx), curAbs)
				if fErr != nil {
					return provider.RemoteEntry{}, fErr
				}
				if freshFile.IsDir != 1 {
					return provider.RemoteEntry{}, fmt.Errorf("baidupan: cannot create directory %q: path exists as a file", curRel)
				}
				lastEntry = fileToRemoteEntry(freshFile, curRel)
				continue
			}
			return provider.RemoteEntry{}, createErr
		}

		modTime := time.Now().UTC()
		if cResp.Mtime > 0 {
			modTime = time.Unix(cResp.Mtime, 0).UTC()
		} else if cResp.Ctime > 0 {
			modTime = time.Unix(cResp.Ctime, 0).UTC()
		}
		remoteID := ""
		if cResp.FsID > 0 {
			remoteID = strconv.FormatInt(cResp.FsID, 10)
		}
		lastEntry = provider.RemoteEntry{
			RemoteID: remoteID,
			Name:     seg,
			RelPath:  curRel,
			IsDir:    true,
			Size:     0,
			ModTime:  modTime,
			HashAlgo: provider.HashNone,
		}
	}

	return lastEntry, nil
}

// Put implements provider.Backend using Baidu Netdisk's 3-stage upload protocol
// (precreate with rapid-upload check -> superfile2 slice upload -> create).
func (c *Client) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (provider.RemoteEntry, error) {
	rel, abs, err := c.toAbsPath(remotePath)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	if rel == "" {
		return provider.RemoteEntry{}, errors.New("baidupan: put requires a non-empty remote path")
	}
	if r == nil {
		return provider.RemoteEntry{}, errors.New("baidupan: put reader must not be nil")
	}
	return c.putFile(ctx, rel, abs, r, size, modTime)
}

// Open implements provider.Backend by streaming remotePath starting at byte offset.
// Supports both "official" (filemetas dlink + pan.baidu.com UA) and "crack"
// (pcs/file?method=download + CustomCrackUA) download modes.
func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	if offset < 0 {
		return nil, fmt.Errorf("baidupan: invalid open offset %d", offset)
	}
	rel, abs, err := c.toAbsPath(remotePath)
	if err != nil {
		return nil, err
	}
	if rel == "" {
		return nil, errors.New("baidupan: open requires a non-empty file path")
	}

	if c.downloadAPI == DownloadAPICrack {
		return c.openCrack(ctx, abs, offset)
	}
	return c.openOfficial(ctx, abs, offset)
}

func (c *Client) openOfficial(ctx context.Context, absPath string, offset int64) (io.ReadCloser, error) {
	f, err := c.statAbs(ctx, absPath)
	if err != nil {
		return nil, err
	}
	if f.IsDir == 1 {
		return nil, fmt.Errorf("baidupan: cannot open directory %q", absPath)
	}
	if f.FsID <= 0 {
		return nil, fmt.Errorf("%w: missing fs_id for %q", provider.ErrNotFound, absPath)
	}

	var metaResp fileMetasResp
	_, err = c.doXpanGet(ctx, "/rest/2.0/xpan/multimedia", map[string]string{
		"method": "filemetas",
		"fsids":  fmt.Sprintf("[%d]", f.FsID),
		"dlink":  "1",
	}, &metaResp)
	if err != nil {
		return nil, err
	}
	if len(metaResp.List) == 0 || strings.TrimSpace(metaResp.List[0].Dlink) == "" {
		return nil, fmt.Errorf("%w: empty dlink for %q", provider.ErrNotFound, absPath)
	}

	meta := metaResp.List[0]
	// The download link must describe the exact file we stat'ed. Returning a
	// bare reader on mismatch would hide the identity check from callers that
	// accept unreliable MD5 metadata based on file ID and size.
	if meta.FsID != f.FsID || (meta.Size != 0 && meta.Size != f.Size) {
		return nil, fmt.Errorf("%w: filemetas metadata does not match %q", provider.ErrRemoteChanged, absPath)
	}
	rc, err := c.downloadWithAuthRetry(ctx, strings.TrimSpace(meta.Dlink), DefaultOfficialDownloadUA, offset, true)
	if err != nil {
		return nil, err
	}
	if sum := normalizeMD5(meta.MD5); sum != "" {
		return &provider.BaiduPanDownload{ReadCloser: rc, RemoteID: strconv.FormatInt(meta.FsID, 10), MD5: sum}, nil
	}
	return rc, nil
}

func (c *Client) openCrack(ctx context.Context, absPath string, offset int64) (io.ReadCloser, error) {
	u, err := url.Parse(c.pcsDownloadBaseURL + "/rest/2.0/pcs/file")
	if err != nil {
		return nil, fmt.Errorf("baidupan: invalid pcs download url: %w", err)
	}
	q := u.Query()
	q.Set("method", "download")
	q.Set("path", absPath)
	u.RawQuery = q.Encode()

	return c.downloadWithAuthRetry(ctx, u.String(), c.customCrackUA, offset, true)
}

func (c *Client) downloadWithAuthRetry(
	ctx context.Context,
	rawURL string,
	downloadUA string,
	offset int64,
	appendAccessToken bool,
) (io.ReadCloser, error) {
	dlClient := *c.streamClient
	dlClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirectHops {
			return fmt.Errorf("baidupan: stopped after %d redirects", maxRedirectHops)
		}
		if downloadUA != "" {
			req.Header.Set("User-Agent", downloadUA)
		}
		if len(via) > 0 {
			if rng := via[0].Header.Get("Range"); rng != "" {
				req.Header.Set("Range", rng)
			}
		}
		return nil
	}

	for attempt := 0; attempt < 2; attempt++ {
		if err := c.waitPacer(ctx); err != nil {
			return nil, err
		}

		tok, err := c.getAccessToken(ctx)
		if err != nil {
			return nil, err
		}

		targetURL := rawURL
		if appendAccessToken {
			u, uErr := url.Parse(rawURL)
			if uErr != nil {
				return nil, fmt.Errorf("baidupan: invalid download url: %w", uErr)
			}
			q := u.Query()
			q.Set("access_token", tok)
			u.RawQuery = q.Encode()
			targetURL = u.String()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		if downloadUA != "" {
			req.Header.Set("User-Agent", downloadUA)
		}
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}

		resp, err := dlClient.Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
			c.onPacerSuccess()
			if offset > 0 && resp.StatusCode == http.StatusOK {
				if _, copyErr := io.CopyN(io.Discard, resp.Body, offset); copyErr != nil {
					_ = resp.Body.Close()
					if errors.Is(copyErr, io.EOF) {
						return io.NopCloser(bytes.NewReader(nil)), nil
					}
					return nil, fmt.Errorf("baidupan: skip %d bytes on 200 OK download: %w", offset, copyErr)
				}
			}
			return resp.Body, nil
		}

		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()

		var env baiduErrorEnvelope
		_ = json.Unmarshal(body, &env)
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		msg := env.Errmsg
		if msg == "" {
			msg = env.ErrorMsg
		}
		if msg == "" && len(body) > 0 && len(body) <= 256 {
			msg = strings.TrimSpace(string(body))
		}

		if isAuthErrno(resp.StatusCode, env.Errno, env.ErrorCode) {
			if attempt == 0 && c.canRefresh() {
				if _, rerr := c.refreshAccessToken(ctx, tok); rerr != nil {
					return nil, rerr
				}
				continue
			}
			return nil, mapAPIError(&apiError{
				HTTPStatus: resp.StatusCode,
				Errno:      env.Errno,
				ErrorCode:  env.ErrorCode,
				Message:    msg,
			})
		}

		if isRateLimitErrno(resp.StatusCode, env.Errno, env.ErrorCode) {
			c.onPacerRateLimit(retryAfter)
			return nil, mapAPIError(&apiError{
				HTTPStatus: resp.StatusCode,
				Errno:      env.Errno,
				ErrorCode:  env.ErrorCode,
				Message:    msg,
				RetryAfter: retryAfter,
			})
		}

		return nil, mapAPIError(&apiError{
			HTTPStatus: resp.StatusCode,
			Errno:      env.Errno,
			ErrorCode:  env.ErrorCode,
			Message:    msg,
		})
	}

	return nil, fmt.Errorf("%w: download auth retry exhausted", provider.ErrAuthExpired)
}

// Delete implements provider.Backend via /rest/2.0/xpan/file?method=filemanager&opera=delete.
func (c *Client) Delete(ctx context.Context, remotePath string) error {
	rel, abs, err := c.toAbsPath(remotePath)
	if err != nil {
		return err
	}
	if rel == "" {
		return errors.New("baidupan: cannot delete root path")
	}

	filelistBytes, err := json.Marshal([]string{abs})
	if err != nil {
		return err
	}

	// Invalidate even if the HTTP response is lost/times out after server commit.
	defer c.cache.invalidateSubtree(abs)

	var resp fileManagerResp
	_, err = c.doXpanPostForm(ctx, "/rest/2.0/xpan/file", map[string]string{
		"method": "filemanager",
		"opera":  "delete",
	}, map[string]string{
		"async":    "0",
		"filelist": string(filelistBytes),
	}, &resp)
	if err != nil {
		return c.classifyFileManagerError(err)
	}
	if itemErr := checkFileManagerInfo(resp); itemErr != nil {
		return itemErr
	}

	return nil
}

// Move implements provider.Backend. Same-directory moves invoke opera=rename;
// cross-directory moves (including simultaneous renames) invoke opera=move.
func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	srcRel, srcAbs, err := c.toAbsPath(srcPath)
	if err != nil {
		return err
	}
	dstRel, dstAbs, err := c.toAbsPath(dstPath)
	if err != nil {
		return err
	}
	if srcRel == "" || dstRel == "" {
		return errors.New("baidupan: move requires non-empty source and destination paths")
	}
	if srcAbs == dstAbs {
		return nil
	}
	if strings.HasPrefix(dstRel, srcRel+"/") || strings.HasPrefix(srcRel, dstRel+"/") {
		return fmt.Errorf("baidupan invalid move %q -> %q: source and destination overlap", srcRel, dstRel)
	}

	srcParent, _ := splitAbsParentBase(srcAbs)
	dstParent, dstBase := splitAbsParentBase(dstAbs)

	var (
		opera   string
		payload any
	)
	if srcParent == dstParent {
		opera = "rename"
		payload = []map[string]string{
			{
				"path":    srcAbs,
				"newname": dstBase,
			},
		}
	} else {
		opera = "move"
		payload = []map[string]string{
			{
				"path":    srcAbs,
				"dest":    dstParent,
				"newname": dstBase,
				"ondup":   "fail",
			},
		}
	}

	filelistBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	form := map[string]string{
		"async":    "0",
		"filelist": string(filelistBytes),
		"ondup":    "fail",
	}

	// Invalidate both paths even if the response is lost after server commit.
	defer func() {
		c.cache.invalidateSubtree(srcAbs)
		c.cache.invalidateSubtree(dstAbs)
	}()

	var resp fileManagerResp
	_, err = c.doXpanPostForm(ctx, "/rest/2.0/xpan/file", map[string]string{
		"method": "filemanager",
		"opera":  opera,
	}, form, &resp)
	if err != nil {
		return c.classifyFileManagerError(err)
	}
	if itemErr := checkFileManagerInfo(resp); itemErr != nil {
		return itemErr
	}

	return nil
}

func checkFileManagerInfo(resp fileManagerResp) error {
	for _, item := range resp.Info {
		if item.Errno != 0 {
			return mapAPIError(&apiError{
				Errno:   item.Errno,
				Message: fmt.Sprintf("filemanager failed for %s", stdpath.Base(item.Path)),
			})
		}
	}
	return nil
}

func (c *Client) classifyFileManagerError(err error) error {
	var ae *apiError
	if errors.As(err, &ae) && len(ae.RawBody) > 0 {
		var resp fileManagerResp
		if json.Unmarshal(ae.RawBody, &resp) == nil {
			if itemErr := checkFileManagerInfo(resp); itemErr != nil {
				return itemErr
			}
		}
	}
	return err
}

// DeltaList implements provider.Backend. Baidu Netdisk does not support a delta cursor.
func (c *Client) DeltaList(ctx context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

// TestConnection implements provider.Backend by verifying account credentials and root_path.
func (c *Client) TestConnection(ctx context.Context) error {
	_, err := c.Verify(ctx)
	return err
}

// Close implements provider.Backend by releasing idle HTTP connections.
func (c *Client) Close() error {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	if c.streamClient != nil {
		c.streamClient.CloseIdleConnections()
	}
	return nil
}
