package pan115

import (
	"bytes"
	"context"
	"crypto/rand"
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

// Client implements provider.Backend for 115 Open and Cookie connections.
type Client struct {
	rootFolderID string
	pageSize     int
	userAgent    string

	apiBaseURL      string
	passportBaseURL string
	cookieBaseURL   string
	cookie          string

	uploadConcurrency  int
	rateLimitQPS       float64
	pacer              *provider.AdaptivePacer
	partSize           int64 // optional override (defaults via calcPartSize)
	multipartThreshold int64 // optional override (defaults to 20 MiB)

	httpClient   *http.Client
	streamClient *http.Client
	oss          *ossClient

	tokenMu        sync.RWMutex
	accessToken    string
	refreshToken   string
	tokenExpiresAt time.Time
	refreshMu      sync.Mutex
	onTokenUpdate  func(accessToken, refreshToken string, expiresAt time.Time)

	cache   *dirCache
	mkdirMu sync.Mutex

	cookieUploadMu      sync.Mutex
	cachedCookieAccount *cookieUploadAccount
	cookieAccountExp    time.Time

	ossCredsMu     sync.Mutex
	cachedOSSCreds ossCredentials
	ossCredsExp    time.Time
}

// NewClient constructs a 115 client from provider.Pan115Options.
func NewClient(opts provider.Pan115Options) (*Client, error) {
	loginMode := strings.ToLower(strings.TrimSpace(opts.LoginMode))
	cookie, err := validateCredentials(loginMode, opts.Cookie, opts.AccessToken, opts.RefreshToken)
	if err != nil {
		return nil, err
	}

	rootID, err := parseRootFolderID(opts.RootFolderID)
	if err != nil {
		return nil, err
	}

	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	} else if pageSize > MaxPageSize {
		pageSize = MaxPageSize
	}

	conc := opts.UploadConcurrency
	if conc <= 0 {
		conc = DefaultUploadConcurrency
	} else if conc > MaxUploadConcurrency {
		conc = MaxUploadConcurrency
	}

	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = DefaultUserAgent
		if cookie != "" {
			ua = "Mozilla/5.0 115Browser/" + cookieAppVersion
		}
	}

	qps := opts.RateLimitQPS
	if qps <= 0 {
		qps = DefaultRateLimitQPS
	}
	pacer := opts.Pacer
	if pacer == nil {
		pacer = provider.NewAdaptivePacer(qps, 0)
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
		if err != nil {
			return nil, fmt.Errorf("pan115 configure http client: %w", err)
		}
	}

	var streamClient *http.Client
	if opts.HTTPClient != nil {
		cloned := *opts.HTTPClient
		cloned.Timeout = 0
		streamClient = &cloned
	} else {
		streamClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 0)
		if err != nil {
			return nil, fmt.Errorf("pan115 configure stream http client: %w", err)
		}
	}

	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = DefaultAPIBaseURL
	}
	passportBase := strings.TrimRight(strings.TrimSpace(opts.PassportBaseURL), "/")
	if passportBase == "" {
		passportBase = DefaultPassportBaseURL
	}
	uploadBase := strings.TrimRight(strings.TrimSpace(opts.UploadBaseURL), "/")
	cookieBase := strings.TrimRight(strings.TrimSpace(opts.CookieBaseURL), "/")
	accessToken := strings.TrimSpace(opts.AccessToken)
	refreshToken := strings.TrimSpace(opts.RefreshToken)
	if cookie != "" {
		accessToken, refreshToken = "", ""
		if cookieBase == "" {
			uploadBase = ""
		}
		// Account cookies are attached to fixed 115 API endpoints. Do not replay
		// these requests on redirects, including redirects to another 115 host.
		cloned := *httpClient
		cloned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		httpClient = &cloned
		originalRedirect := streamClient.CheckRedirect
		streamClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != via[0].URL.Scheme || !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				req.Header.Del("Cookie")
			}
			if originalRedirect != nil {
				return originalRedirect(req, via)
			}
			if len(via) >= 10 {
				return errors.New("pan115 download: too many redirects")
			}
			return nil
		}
	}

	c := &Client{
		rootFolderID:      rootID,
		pageSize:          pageSize,
		userAgent:         ua,
		apiBaseURL:        apiBase,
		passportBaseURL:   passportBase,
		cookieBaseURL:     cookieBase,
		cookie:            cookie,
		uploadConcurrency: conc,
		rateLimitQPS:      qps,
		pacer:             pacer,
		httpClient:        httpClient,
		streamClient:      streamClient,
		oss:               newOSSClient(streamClient, uploadBase, ua, pacer),
		accessToken:       accessToken,
		refreshToken:      refreshToken,
		tokenExpiresAt:    opts.TokenExpiresAt.UTC(),
		onTokenUpdate:     opts.OnTokenUpdate,
		cache:             newDirCache(rootID, DefaultCacheTTL),
	}
	return c, nil
}

// Capabilities implements provider.Backend.
func (c *Client) Capabilities() provider.Capabilities {
	caps := provider.DefaultCapabilities(provider.DriverPan115)
	if c.rateLimitQPS > 0 {
		caps.DefaultQPS = c.rateLimitQPS
	}
	if c.uploadConcurrency > 0 {
		caps.DefaultConcurrency = c.uploadConcurrency
	}
	return caps
}

// Pacer implements provider.PacerProvider.
func (c *Client) Pacer() *provider.AdaptivePacer {
	return c.pacer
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

// Verify checks the selected credential and root folder, then returns account
// details and the active tokens for Open connections.
func (c *Client) Verify(ctx context.Context) (*VerifyResult, error) {
	if c.cookie != "" {
		res, err := c.verifyCookie(ctx)
		return res, mapError(err)
	}
	if _, err := c.ensureAccessToken(ctx); err != nil {
		return nil, mapError(err)
	}

	var info userInfoData
	if err := c.doAPIForm(ctx, http.MethodGet, pathUserInfo, nil, nil, &info); err != nil {
		return nil, mapError(err)
	}

	// Verify root folder accessibility with a lightweight 1-item page request.
	if _, err := c.apiGetFilesPage(ctx, c.rootFolderID, 1, 0); err != nil {
		return nil, mapError(err)
	}

	accessTok, refreshTok, exp := c.currentTokens()
	return &VerifyResult{
		UserID:         int64(info.UserID),
		UserName:       info.UserName,
		TotalSpace:     parseJSONNumberInt64(info.RtSpaceInfo.AllTotal.Size),
		UsedSpace:      parseJSONNumberInt64(info.RtSpaceInfo.AllUse.Size),
		RemainSpace:    parseJSONNumberInt64(info.RtSpaceInfo.AllRemain.Size),
		VIPLevel:       info.VipInfo.LevelName,
		VIPExpire:      int64(info.VipInfo.Expire),
		AccessToken:    accessTok,
		RefreshToken:   refreshTok,
		TokenExpiresAt: exp,
	}, nil
}

// TestConnection implements provider.Backend.
func (c *Client) TestConnection(ctx context.Context) error {
	_, err := c.Verify(ctx)
	return err
}

// List implements provider.Backend by returning direct children under remotePath.
func (c *Client) List(ctx context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	var (
		entries []Entry
		err     error
	)
	if clean == "" {
		entries, err = c.listDir(ctx, c.rootFolderID, "")
	} else {
		dirFID, ok := c.cache.getPathFID(clean)
		if ok && !provider.FreshMetadataRequired(ctx) {
			if cached, hit := c.cache.getDir(dirFID); hit {
				entries = cached
			}
		}
		if entries == nil {
			st, statErr := c.statEntry(ctx, clean)
			if statErr != nil {
				return nil, mapError(statErr)
			}
			if !st.IsDir {
				return nil, fmt.Errorf("pan115 list %q: path is not a directory", clean)
			}
			entries, err = c.listDir(ctx, st.FID, clean)
		}
	}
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

// Stat implements provider.Backend by resolving remotePath to its metadata.
func (c *Client) Stat(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{
			RemoteID: c.rootFolderID,
			Name:     "",
			RelPath:  "",
			IsDir:    true,
		}, nil
	}
	e, err := c.statEntry(ctx, clean)
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	return entryToRemoteEntry(e, clean), nil
}

// Open implements provider.Backend by resolving the 115 direct download URL
// with the client's User-Agent and streaming from byte offset.
func (c *Client) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	if offset < 0 {
		return nil, fmt.Errorf("pan115 open: invalid negative offset %d", offset)
	}
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return nil, errors.New("pan115 open requires a non-empty file path")
	}

	entry, err := c.statEntry(ctx, clean)
	if err != nil {
		return nil, mapError(err)
	}
	if entry.IsDir {
		return nil, fmt.Errorf("pan115 open %q: path is a directory", clean)
	}
	if entry.Size == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	if entry.PickCode == "" {
		return nil, fmt.Errorf("pan115 open %q: missing pick_code", clean)
	}

	for attempt := 0; attempt < 2; attempt++ {
		var req *http.Request
		if c.cookie != "" {
			req, err = c.cookieDownloadRequest(ctx, entry.FID, entry.PickCode)
		} else {
			var dlURL string
			dlURL, err = c.apiDownURL(ctx, entry.FID, entry.PickCode)
			if err == nil {
				req, err = http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
			}
		}
		if err != nil {
			return nil, mapError(err)
		}
		// 115 binds download URLs to the User-Agent used to request them.
		req.Header.Set("User-Agent", c.userAgent)
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}

		if err := c.waitPacer(ctx); err != nil {
			return nil, err
		}
		resp, err := c.streamClient.Do(req)
		if err != nil {
			if c.cookie != "" {
				var urlErr *url.Error
				if errors.As(err, &urlErr) {
					return nil, fmt.Errorf("pan115 download: %w", urlErr.Err)
				}
			}
			return nil, err
		}

		if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusGone) && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			c.onRateLimit(retryAfter)
			return nil, &provider.RateLimitError{RetryAfter: retryAfter, Message: "115 download rate limited"}
		}
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if offset == entry.Size || rangeMatchesEOF(resp.Header.Get("Content-Range"), offset) {
				c.onSuccess()
				return io.NopCloser(bytes.NewReader(nil)), nil
			}
			return nil, fmt.Errorf("pan115 download %q returned HTTP %d", clean, resp.StatusCode)
		}
		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
			c.onSuccess()
		}

		if resp.StatusCode == http.StatusNotFound {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: download URL returned 404 for %q", provider.ErrNotFound, clean)
		}

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			if c.cookie != "" {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				return nil, fmt.Errorf("pan115 download %q returned HTTP %d", clean, resp.StatusCode)
			}
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("pan115 download %q returned HTTP %d: %s", clean, resp.StatusCode, truncateSnippet(snippet, 512))
		}

		if offset > 0 && resp.StatusCode == http.StatusOK {
			if _, copyErr := io.CopyN(io.Discard, resp.Body, offset); copyErr != nil {
				_ = resp.Body.Close()
				if errors.Is(copyErr, io.EOF) {
					return io.NopCloser(bytes.NewReader(nil)), nil
				}
				return nil, fmt.Errorf("pan115 open %q: skip %d bytes on 200 OK: %w", clean, offset, copyErr)
			}
		}

		return resp.Body, nil
	}

	return nil, fmt.Errorf("pan115 open %q: download failed after retry", clean)
}

// Mkdir implements provider.Backend by recursively and idempotently creating
// remotePath and any missing parent directories.
func (c *Client) Mkdir(ctx context.Context, remotePath string) (provider.RemoteEntry, error) {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return provider.RemoteEntry{
			RemoteID: c.rootFolderID,
			Name:     "",
			RelPath:  "",
			IsDir:    true,
		}, nil
	}

	fid, err := c.mkdirAll(ctx, clean)
	if err != nil {
		return provider.RemoteEntry{}, mapError(err)
	}
	parentRel := parentRelPath(clean)
	parentFID, ok := c.cache.getPathFID(parentRel)
	if !ok && parentRel == "" {
		parentFID = c.rootFolderID
	}
	return provider.RemoteEntry{
		RemoteID: fid,
		ParentID: parentFID,
		Name:     path.Base(clean),
		RelPath:  clean,
		IsDir:    true,
		ModTime:  time.Now().UTC(),
	}, nil
}

// Delete implements provider.Backend by deleting remotePath via /open/ufile/delete.
func (c *Client) Delete(ctx context.Context, remotePath string) error {
	return c.deletePath(ctx, remotePath, nil)
}

// DeleteIfUnchanged verifies the remote entry still matches expected before deleting.
func (c *Client) DeleteIfUnchanged(ctx context.Context, remotePath string, expected provider.RemoteEntry) error {
	return c.deletePath(ctx, remotePath, &expected)
}

func (c *Client) deletePath(ctx context.Context, remotePath string, expected *provider.RemoteEntry) error {
	clean := cleanRelPath(remotePath)
	if clean == "" {
		return errors.New("pan115 delete: cannot delete root directory")
	}

	freshCtx := provider.WithFreshMetadata(ctx)
	entry, err := c.statEntry(freshCtx, clean)
	if err != nil {
		return mapError(err)
	}

	if expected != nil {
		if !provider.MatchesRemoteVersion(*expected, entryToRemoteEntry(entry, clean)) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, clean)
		}
		if entry.IsDir {
			children, err := c.listDirRaw(freshCtx, entry.FID)
			if err != nil {
				return mapError(err)
			}
			if len(children) != 0 {
				return fmt.Errorf("%w: directory %q is no longer empty", provider.ErrRemoteChanged, clean)
			}
		}
	}

	if err := c.apiDeleteFiles(ctx, entry.FID, entry.ParentFID); err != nil {
		return mapError(err)
	}
	c.cache.invalidateSubtree(entry.ParentFID, clean)
	return nil
}

// Move implements provider.Backend:
//   - Same-directory rename uses /open/ufile/update
//   - Cross-directory move (same name) uses /open/ufile/move
//   - Cross-directory move + rename stages via a unique temp name before move+rename
//
// Overwrites never delete an existing destination before the move/rename
// succeeds; instead the destination is renamed to a unique backup and rolled
// back if any subsequent step fails.
func (c *Client) Move(ctx context.Context, srcPath, dstPath string) error {
	return c.movePath(ctx, srcPath, dstPath, true, nil)
}

// MoveIfUnchanged implements provider.VersionedMover by verifying the source
// version and destination absence freshly and refusing to overwrite any
// existing destination.
func (c *Client) MoveIfUnchanged(ctx context.Context, srcPath, dstPath string, expected provider.RemoteEntry) error {
	return c.movePath(ctx, srcPath, dstPath, false, &expected)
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

func (c *Client) movePath(ctx context.Context, srcPath, dstPath string, overwrite bool, expected *provider.RemoteEntry) error {
	srcClean := cleanRelPath(srcPath)
	dstClean := cleanRelPath(dstPath)
	if srcClean == "" || dstClean == "" {
		return errors.New("pan115 move requires non-empty source and destination paths")
	}
	if strings.HasPrefix(dstClean, srcClean+"/") || strings.HasPrefix(srcClean, dstClean+"/") {
		return fmt.Errorf("pan115 invalid move %q -> %q: source and destination overlap", srcClean, dstClean)
	}

	freshCtx := provider.WithFreshMetadata(ctx)
	srcEntry, err := c.statEntry(freshCtx, srcClean)
	if err != nil {
		if expected != nil && hasVersionExpectation(*expected) && errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, srcClean)
		}
		return mapError(err)
	}
	if expected != nil && hasVersionExpectation(*expected) {
		if !provider.MatchesRemoteVersion(*expected, entryToRemoteEntry(srcEntry, srcClean)) {
			return fmt.Errorf("%w: %q", provider.ErrRemoteChanged, srcClean)
		}
	}
	if srcClean == dstClean {
		return nil
	}

	if !overwrite {
		if existingDst, statErr := c.statEntry(freshCtx, dstClean); statErr == nil {
			if existingDst.FID == srcEntry.FID {
				return nil
			}
			return fmt.Errorf("%w: destination %q already exists", provider.ErrRemoteChanged, dstClean)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return mapError(statErr)
		}
	}

	srcParentRel := parentRelPath(srcClean)
	dstParentRel := parentRelPath(dstClean)
	dstName := path.Base(dstClean)
	if err := validateEntryName(dstName); err != nil {
		return err
	}

	dstParentFID := srcEntry.ParentFID
	if dstParentRel != srcParentRel {
		dstParentFID, err = c.mkdirAll(freshCtx, dstParentRel)
		if err != nil {
			return mapError(err)
		}
	}

	defer func() {
		c.cache.invalidateSubtree(srcEntry.ParentFID, srcClean)
		c.cache.invalidateSubtree(dstParentFID, dstClean)
	}()

	// Check destination directory freshly for existing entry at dstName.
	dstEntries, err := c.listDirRaw(freshCtx, dstParentFID)
	if err != nil {
		return mapError(err)
	}
	var dstExisting *Entry
	for i := range dstEntries {
		if dstEntries[i].Name == dstName {
			e := dstEntries[i]
			dstExisting = &e
			break
		}
	}

	if dstExisting != nil {
		if dstExisting.FID == srcEntry.FID {
			return nil
		}
		if !overwrite {
			return fmt.Errorf("%w: destination %q already exists", provider.ErrRemoteChanged, dstClean)
		}
		if dstExisting.IsDir {
			return fmt.Errorf("pan115 cannot overwrite directory %q with %q", dstClean, srcClean)
		}
	}

	type moveUndo func(context.Context) error
	var undos []moveUndo
	rollback := func(cause error) error {
		if len(undos) == 0 {
			return cause
		}
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		var rbErrs []error
		for i := len(undos) - 1; i >= 0; i-- {
			if rbErr := undos[i](rbCtx); rbErr != nil {
				rbErrs = append(rbErrs, rbErr)
			}
		}
		if len(rbErrs) > 0 {
			return fmt.Errorf("%w: pan115 move %q -> %q rollback failed: %w",
				provider.ErrRecoveryRequired, srcClean, dstClean, errors.Join(append([]error{cause}, rbErrs...)...))
		}
		return cause
	}
	mapMoveErr := func(err error) error {
		if !overwrite && isAlreadyExistsError(err) {
			return fmt.Errorf("%w: destination %q already exists", provider.ErrRemoteChanged, dstClean)
		}
		return mapError(err)
	}

	backupDestination := func() error {
		if dstExisting == nil {
			return nil
		}
		backupName := pan115SwapBackupPrefix + randomHex(6) + "." + dstName
		if err := c.apiUpdateFile(ctx, dstExisting.FID, backupName); err != nil {
			return err
		}
		backupFID := dstExisting.FID
		undos = append(undos, func(rbCtx context.Context) error {
			return c.apiUpdateFile(rbCtx, backupFID, dstName)
		})
		return nil
	}

	sameParent := srcEntry.ParentFID == dstParentFID
	sameName := srcEntry.Name == dstName

	switch {
	case sameParent && !sameName:
		if err := backupDestination(); err != nil {
			return mapError(rollback(err))
		}
		if err := c.apiUpdateFile(ctx, srcEntry.FID, dstName); err != nil {
			rbErr := rollback(err)
			if errors.Is(rbErr, provider.ErrRecoveryRequired) {
				return rbErr
			}
			return mapMoveErr(rbErr)
		}
	case !sameParent && sameName:
		if err := backupDestination(); err != nil {
			return mapError(rollback(err))
		}
		if err := c.apiMoveFiles(ctx, srcEntry.FID, dstParentFID); err != nil {
			rbErr := rollback(err)
			if errors.Is(rbErr, provider.ErrRecoveryRequired) {
				return rbErr
			}
			return mapMoveErr(rbErr)
		}
	case !sameParent && !sameName:
		// Stage with a unique temporary name before moving across directories so
		// an unrelated dstParent/srcName entry can never be clobbered, and every
		// intermediate step rolls back cleanly on failure.
		tmpName := ".opensync.tmp." + randomHex(8)
		if err := c.apiUpdateFile(ctx, srcEntry.FID, tmpName); err != nil {
			return mapError(rollback(err))
		}
		undos = append(undos, func(rbCtx context.Context) error {
			return c.apiUpdateFile(rbCtx, srcEntry.FID, srcEntry.Name)
		})
		if err := c.apiMoveFiles(ctx, srcEntry.FID, dstParentFID); err != nil {
			return mapError(rollback(err))
		}
		undos = append(undos, func(rbCtx context.Context) error {
			return c.apiMoveFiles(rbCtx, srcEntry.FID, srcEntry.ParentFID)
		})
		if err := backupDestination(); err != nil {
			return mapError(rollback(err))
		}
		if err := c.apiUpdateFile(ctx, srcEntry.FID, dstName); err != nil {
			rbErr := rollback(err)
			if errors.Is(rbErr, provider.ErrRecoveryRequired) {
				return rbErr
			}
			return mapMoveErr(rbErr)
		}
	}

	if dstExisting != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		_ = c.apiDeleteFiles(cleanupCtx, dstExisting.FID, dstParentFID)
		cancel()
	}

	return nil
}

// DeltaList implements provider.Backend (115 Open does not support native delta cursors).
func (c *Client) DeltaList(ctx context.Context, cursor string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

// --- Internal directory traversal & caching ---

func (c *Client) listDir(ctx context.Context, parentFID, dirRel string) ([]Entry, error) {
	if provider.FreshMetadataRequired(ctx) {
		// Never write back to cache on fresh reads so an in-flight read cannot
		// repopulate stale entries after a concurrent mutation invalidates dirCache.
		return c.listDirRaw(ctx, parentFID)
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cached, ok := c.cache.getDir(parentFID); ok {
			return cached, nil
		}

		c.cache.mu.Lock()
		if flight, exists := c.cache.inFlight[parentFID]; exists {
			c.cache.mu.Unlock()
			select {
			case <-flight.done:
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded) {
					continue
				}
				if flight.err != nil {
					return nil, flight.err
				}
				out := make([]Entry, len(flight.entries))
				copy(out, flight.entries)
				return out, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		flight := &dirFlight{done: make(chan struct{})}
		c.cache.inFlight[parentFID] = flight
		c.cache.mu.Unlock()

		entries, err := c.listDirRaw(ctx, parentFID)

		c.cache.mu.Lock()
		if c.cache.inFlight[parentFID] == flight {
			delete(c.cache.inFlight, parentFID)
			if err == nil {
				c.cache.setDirLocked(parentFID, dirRel, entries)
			}
		} else if err == nil {
			err = fmt.Errorf("%w: cid %s", ErrInconsistentListing, parentFID)
		}
		flight.entries = entries
		flight.err = err
		close(flight.done)
		c.cache.mu.Unlock()

		if err != nil {
			return nil, err
		}
		out := make([]Entry, len(entries))
		copy(out, entries)
		return out, nil
	}
}

func (c *Client) listDirRaw(ctx context.Context, parentFID string) ([]Entry, error) {
	limit := int64(c.pageSize)
	var (
		offset      int64
		lockedTotal int64 = -1
		all         []Entry
		seenIDs     = make(map[string]struct{})
	)
	for {
		page, err := c.apiGetFilesPage(ctx, parentFID, limit, offset)
		if err != nil {
			return nil, err
		}
		totalCount := int64(page.Count)
		if totalCount < 0 {
			return nil, fmt.Errorf("%w: cid %s negative count %d", ErrInconsistentListing, parentFID, totalCount)
		}
		if lockedTotal < 0 {
			lockedTotal = totalCount
		} else if totalCount != lockedTotal {
			return nil, fmt.Errorf("%w: cid %s count changed from %d to %d during pagination", ErrInconsistentListing, parentFID, lockedTotal, totalCount)
		}
		if len(page.Data) == 0 {
			if lockedTotal > 0 && int64(len(seenIDs)) < lockedTotal {
				return nil, fmt.Errorf("%w: cid %s premature empty page at offset %d (%d/%d entries)", ErrInconsistentListing, parentFID, offset, len(seenIDs), lockedTotal)
			}
			break
		}
		for _, item := range page.Data {
			entry := fileItemToEntry(item, parentFID)
			if entry.FID == "" {
				return nil, fmt.Errorf("%w: cid %s entry %q missing file_id", ErrInconsistentListing, parentFID, entry.Name)
			}
			if _, dup := seenIDs[entry.FID]; dup {
				return nil, fmt.Errorf("%w: cid %s duplicate file_id %s during pagination", ErrInconsistentListing, parentFID, entry.FID)
			}
			seenIDs[entry.FID] = struct{}{}
			all = append(all, entry)
		}
		if lockedTotal > 0 {
			if int64(len(seenIDs)) > lockedTotal {
				return nil, fmt.Errorf("%w: cid %s received %d entries exceeding count %d", ErrInconsistentListing, parentFID, len(seenIDs), lockedTotal)
			}
			if int64(len(seenIDs)) == lockedTotal {
				break
			}
		} else if int64(len(page.Data)) < limit {
			break
		}
		offset += int64(len(page.Data))
	}
	return all, nil
}

func (c *Client) findChildFresh(ctx context.Context, parentFID, name string) (Entry, bool, error) {
	entries, err := c.listDirRaw(ctx, parentFID)
	if err != nil {
		return Entry{}, false, err
	}
	for _, e := range entries {
		if e.Name == name {
			return e, true, nil
		}
	}
	return Entry{}, false, nil
}

func (c *Client) statEntry(ctx context.Context, relPath string) (Entry, error) {
	return c.statEntryWithAncestors(ctx, relPath, false)
}

func (c *Client) resolveBatchParent(ctx context.Context, rel string) (string, error) {
	entry, err := c.statEntryWithAncestors(ctx, rel, true)
	if err != nil {
		return "", mapError(err)
	}
	if !entry.IsDir {
		return "", provider.ErrNotFound
	}
	return entry.FID, nil
}

func (c *Client) statEntryWithAncestors(ctx context.Context, relPath string, freshAncestors bool) (Entry, error) {
	clean := cleanRelPath(relPath)
	if clean == "" {
		return Entry{
			FID:   c.rootFolderID,
			Name:  "",
			IsDir: true,
		}, nil
	}
	fresh := provider.FreshMetadataRequired(ctx)
	parts := strings.Split(clean, "/")

	resolve := func(freshAll bool) (Entry, error) {
		curFID := c.rootFolderID
		curRel := ""
		for i, seg := range parts {
			isLeaf := i == len(parts)-1
			forceFreshStep := freshAll || fresh
			if !forceFreshStep {
				if child, found, ok := c.cache.getChild(curFID, seg); ok {
					if !found {
						return Entry{}, os.ErrNotExist
					}
					if isLeaf {
						return child, nil
					}
					if !child.IsDir {
						return Entry{}, os.ErrNotExist
					}
					curFID = child.FID
					if curRel == "" {
						curRel = seg
					} else {
						curRel += "/" + seg
					}
					continue
				}
			}

			var (
				entries []Entry
				err     error
			)
			if forceFreshStep {
				entries, err = c.listDirRaw(ctx, curFID)
			} else {
				entries, err = c.listDir(ctx, curFID, curRel)
			}
			if err != nil {
				return Entry{}, err
			}

			var matched *Entry
			for idx := range entries {
				if entries[idx].Name == seg {
					matched = &entries[idx]
					break
				}
			}
			if matched == nil {
				return Entry{}, os.ErrNotExist
			}
			if isLeaf {
				return *matched, nil
			}
			if !matched.IsDir {
				return Entry{}, os.ErrNotExist
			}
			curFID = matched.FID
			if curRel == "" {
				curRel = seg
			} else {
				curRel += "/" + seg
			}
		}
		return Entry{}, os.ErrNotExist
	}

	return resolve(freshAncestors || fresh)
}

func (c *Client) mkdirAll(ctx context.Context, relPath string) (string, error) {
	clean := cleanRelPath(relPath)
	if clean == "" {
		return c.rootFolderID, nil
	}
	if st, err := c.statEntry(ctx, clean); err == nil {
		if !st.IsDir {
			return "", fmt.Errorf("%w: %q already exists as a file", os.ErrExist, clean)
		}
		return st.FID, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	c.mkdirMu.Lock()
	defer c.mkdirMu.Unlock()

	parts := strings.Split(clean, "/")
	curFID := c.rootFolderID
	curRel := ""
	for _, seg := range parts {
		if err := validateEntryName(seg); err != nil {
			return "", err
		}
		nextRel := seg
		if curRel != "" {
			nextRel = curRel + "/" + seg
		}

		// Check current children (use cache if available).
		entries, err := c.listDir(ctx, curFID, curRel)
		if err != nil {
			return "", err
		}
		var found *Entry
		for idx := range entries {
			if entries[idx].Name == seg {
				found = &entries[idx]
				break
			}
		}
		if found != nil {
			if !found.IsDir {
				return "", fmt.Errorf("%w: %q already exists as a file", os.ErrExist, nextRel)
			}
			curFID = found.FID
			curRel = nextRel
			c.cache.setPathFID(nextRel, curFID)
			continue
		}

		newFID, err := c.apiMkdir(ctx, curFID, seg)
		if err != nil {
			if isAlreadyExistsError(err) {
				c.cache.invalidateDir(curFID, curRel)
				freshEntries, listErr := c.listDirRaw(ctx, curFID)
				if listErr == nil {
					for idx := range freshEntries {
						if freshEntries[idx].Name == seg {
							if !freshEntries[idx].IsDir {
								return "", fmt.Errorf("%w: %q already exists as a file", os.ErrExist, nextRel)
							}
							newFID = freshEntries[idx].FID
							err = nil
							break
						}
					}
				}
			}
			if err != nil {
				return "", err
			}
		}

		c.cache.invalidateDir(curFID, curRel)
		c.cache.setPathFID(nextRel, newFID)
		curFID = newFID
		curRel = nextRel
	}
	return curFID, nil
}

// --- 115 storage API calls ---

func (c *Client) apiGetFilesPage(ctx context.Context, cid string, limit, offset int64) (*filesListResp, error) {
	if c.cookie != "" {
		return c.cookieFilesPage(ctx, cid, limit, offset)
	}
	query := url.Values{
		"cid":      {cid},
		"limit":    {strconv.FormatInt(limit, 10)},
		"offset":   {strconv.FormatInt(offset, 10)},
		"show_dir": {"1"},
		"asc":      {"1"},
		"o":        {"file_name"},
	}
	var resp filesListResp
	if err := c.doAPIRaw(ctx, http.MethodGet, pathFilesList, query, nil, &resp, ""); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) apiMkdir(ctx context.Context, parentID, dirName string) (string, error) {
	if c.cookie != "" {
		form := url.Values{"pid": {parentID}, "cname": {dirName}}
		var out struct {
			CategoryID flexString `json:"cid"`
			FileID     flexString `json:"file_id"`
		}
		if _, err := c.cookieJSON(ctx, http.MethodPost, cookieWebAPI+"/files/add", nil, form, false, &out); err != nil {
			return "", err
		}
		id := firstNonEmpty(string(out.CategoryID), string(out.FileID))
		if id == "" {
			return "", errors.New("pan115 files/add returned an empty directory ID")
		}
		return id, nil
	}
	form := url.Values{
		"pid":       {parentID},
		"file_name": {dirName},
	}
	var out mkdirData
	if err := c.doAPIForm(ctx, http.MethodPost, pathFolderAdd, nil, form, &out); err != nil {
		return "", err
	}
	fid := strings.TrimSpace(string(out.FileID))
	if fid == "" {
		return "", errors.New("pan115 folder/add returned empty file_id")
	}
	return fid, nil
}

func (c *Client) apiDeleteFiles(ctx context.Context, fileIDs, parentID string) error {
	if c.cookie != "" {
		form := url.Values{}
		for i, id := range strings.Split(fileIDs, ",") {
			form.Set("fid["+strconv.Itoa(i)+"]", id)
		}
		_, err := c.cookieJSON(ctx, http.MethodPost, cookieWebAPI+"/rb/delete", nil, form, false, nil)
		return err
	}
	form := url.Values{
		"file_ids":  {fileIDs},
		"parent_id": {parentID},
	}
	return c.doAPIForm(ctx, http.MethodPost, pathFileDelete, nil, form, nil)
}

func (c *Client) apiUpdateFile(ctx context.Context, fileID, newName string) error {
	if c.cookie != "" {
		form := url.Values{"fid": {fileID}, "file_name": {newName}, "files_new_name[" + fileID + "]": {newName}}
		_, err := c.cookieJSON(ctx, http.MethodPost, cookieWebAPI+"/files/batch_rename", nil, form, false, nil)
		return err
	}
	form := url.Values{
		"file_id":   {fileID},
		"file_name": {newName},
	}
	return c.doAPIForm(ctx, http.MethodPost, pathFileUpdate, nil, form, nil)
}

func (c *Client) apiMoveFiles(ctx context.Context, fileIDs, toCID string) error {
	if c.cookie != "" {
		form := url.Values{"pid": {toCID}}
		for i, id := range strings.Split(fileIDs, ",") {
			form.Set("fid["+strconv.Itoa(i)+"]", id)
		}
		_, err := c.cookieJSON(ctx, http.MethodPost, cookieWebAPI+"/files/move", nil, form, false, nil)
		return err
	}
	form := url.Values{
		"file_ids": {fileIDs},
		"to_cid":   {toCID},
	}
	return c.doAPIForm(ctx, http.MethodPost, pathFileMove, nil, form, nil)
}

func (c *Client) apiDownURL(ctx context.Context, fileID, pickCode string) (string, error) {
	form := url.Values{
		"pick_code": {pickCode},
	}
	var rawData json.RawMessage
	if err := c.doAPIFormWithUA(ctx, http.MethodPost, pathFileDownURL, nil, form, &rawData, c.userAgent); err != nil {
		return "", err
	}
	return decodeDownloadURL(rawData, fileID)
}

func decodeDownloadURL(rawData []byte, fileID string) (string, error) {
	trimmed := bytes.TrimSpace(rawData)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("[]")) {
		return "", fmt.Errorf("%w: empty downurl response for file %s", provider.ErrNotFound, fileID)
	}
	var items map[string]downURLItem
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return "", fmt.Errorf("pan115 decode downurl response: %w", err)
	}
	if item, ok := items[fileID]; ok && strings.TrimSpace(item.URL.URL) != "" {
		return strings.TrimSpace(item.URL.URL), nil
	}
	return "", fmt.Errorf("%w: no download URL returned for file %s", provider.ErrNotFound, fileID)
}

// --- Core authenticated HTTP request engine ---

func (c *Client) doAPIForm(ctx context.Context, method, apiPath string, query, form url.Values, out any) error {
	return c.doAPIFormWithUA(ctx, method, apiPath, query, form, out, c.userAgent)
}

func (c *Client) doAPIFormWithUA(ctx context.Context, method, apiPath string, query, form url.Values, out any, ua string) error {
	return c.doAPIRequest(ctx, method, apiPath, query, form, out, true, ua)
}

func (c *Client) doAPIRaw(ctx context.Context, method, apiPath string, query, form url.Values, out any, ua string) error {
	return c.doAPIRequest(ctx, method, apiPath, query, form, out, false, ua)
}

func (c *Client) doAPIRequest(
	ctx context.Context,
	method, apiPath string,
	query, form url.Values,
	out any,
	extractData bool,
	ua string,
) error {
	if ua == "" {
		ua = c.userAgent
	}

	endpoint := c.apiBaseURL + apiPath
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	for attempt := 0; attempt < 2; attempt++ {
		token, err := c.ensureAccessToken(ctx)
		if err != nil {
			return err
		}

		if err := c.waitPacer(ctx); err != nil {
			return err
		}

		var bodyReader io.Reader
		if form != nil {
			bodyReader = strings.NewReader(form.Encode())
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", ua)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return readErr
		}

		retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		if resp.StatusCode == http.StatusTooManyRequests {
			c.onRateLimit(retryAfter)
			return &apiError{HTTPStatus: resp.StatusCode, Message: "HTTP 429 Too Many Requests", RetryAfter: retryAfter}
		}

		// Parse JSON envelope even on 4xx/5xx because 115 sometimes puts structured error codes in body.
		var env openAPIResp
		parsedJSON := json.Unmarshal(raw, &env) == nil

		if resp.StatusCode == http.StatusUnauthorized || (parsedJSON && !bool(env.State) && (env.Code == 99 || is401Code(env.Code))) {
			aErr := &apiError{
				HTTPStatus: resp.StatusCode,
				Code:       env.Code,
				Message:    firstNonEmpty(env.Message, truncateSnippet(raw, 512)),
			}
			if attempt == 0 {
				if _, rErr := c.refreshAccessToken(ctx, token); rErr != nil {
					return rErr
				}
				continue
			}
			return fmt.Errorf("%w: %w", provider.ErrAuthExpired, aErr)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			aErr := &apiError{
				HTTPStatus: resp.StatusCode,
				Code:       env.Code,
				Message:    firstNonEmpty(env.Message, truncateSnippet(raw, 512)),
				RetryAfter: retryAfter,
			}
			if aErr.isRateLimited() {
				c.onRateLimit(retryAfter)
			}
			return aErr
		}

		if !parsedJSON {
			return fmt.Errorf("pan115 decode response from %s: invalid JSON: %s", apiPath, truncateSnippet(raw, 256))
		}

		if !bool(env.State) {
			aErr := &apiError{
				HTTPStatus: resp.StatusCode,
				Code:       env.Code,
				Message:    env.Message,
				RetryAfter: retryAfter,
			}
			if aErr.isRateLimited() {
				c.onRateLimit(retryAfter)
			}
			return aErr
		}

		c.onSuccess()

		if out != nil {
			if extractData {
				if len(env.Data) > 0 && !bytes.Equal(bytes.TrimSpace(env.Data), []byte("null")) {
					if err := json.Unmarshal(env.Data, out); err != nil {
						return fmt.Errorf("pan115 decode data from %s: %w", apiPath, err)
					}
				}
			} else {
				if err := json.Unmarshal(raw, out); err != nil {
					return fmt.Errorf("pan115 decode raw response from %s: %w", apiPath, err)
				}
			}
		}
		return nil
	}

	return fmt.Errorf("%w: exhausted auth retry on %s", provider.ErrAuthExpired, apiPath)
}

// --- Pacing, mapping & utility helpers ---

func (c *Client) waitPacer(ctx context.Context) error {
	if c.pacer != nil {
		return c.pacer.Wait(ctx)
	}
	return ctx.Err()
}

func (c *Client) onRateLimit(retryAfter time.Duration) {
	if c.pacer != nil {
		c.pacer.OnRateLimit(retryAfter)
	}
}

func (c *Client) onSuccess() {
	if c.pacer != nil {
		c.pacer.OnSuccess()
	}
}

func fileItemToEntry(item fileItem, fallbackParentID string) Entry {
	isDir := strings.TrimSpace(string(item.Fc)) == "0"
	pid := strings.TrimSpace(string(item.Pid))
	if pid == "" {
		pid = fallbackParentID
	}
	var modTime time.Time
	ts := int64(item.Upt)
	if ts <= 0 {
		ts = int64(item.Uet)
	}
	if ts <= 0 {
		ts = int64(item.UpPt)
	}
	if ts > 0 {
		modTime = time.Unix(ts, 0).UTC()
	}
	var size int64
	var sha1Hex string
	if !isDir {
		size = int64(item.FS)
		sha1Hex = normalizeSHA1(item.Sha1)
	}
	return Entry{
		FID:       strings.TrimSpace(string(item.Fid)),
		ParentFID: pid,
		Name:      item.Fn,
		IsDir:     isDir,
		Size:      size,
		ModTime:   modTime,
		SHA1:      sha1Hex,
		PickCode:  strings.TrimSpace(item.Pc),
	}
}

func entryToRemoteEntry(e Entry, relPath string) provider.RemoteEntry {
	hashAlgo := provider.HashNone
	hashVal := ""
	if !e.IsDir && e.SHA1 != "" {
		hashAlgo = provider.HashSHA1
		hashVal = e.SHA1
	}
	return provider.RemoteEntry{
		RemoteID: e.FID,
		ParentID: e.ParentFID,
		Name:     e.Name,
		RelPath:  relPath,
		IsDir:    e.IsDir,
		Size:     e.Size,
		ModTime:  e.ModTime,
		HashAlgo: hashAlgo,
		Hash:     hashVal,
	}
}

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
	var aErr *apiError
	if errors.As(err, &aErr) {
		if aErr.isAuthError() {
			return fmt.Errorf("%w: %w", provider.ErrAuthExpired, aErr)
		}
		if aErr.isRateLimited() {
			return &provider.RateLimitError{RetryAfter: aErr.RetryAfter, Message: aErr.Error()}
		}
		if aErr.isNotFound() {
			return fmt.Errorf("%w: %w", provider.ErrNotFound, aErr)
		}
	}
	var ossErr *ossServiceError
	if errors.As(err, &ossErr) {
		if ossErr.HTTPStatus == http.StatusTooManyRequests {
			return &provider.RateLimitError{RetryAfter: ossErr.RetryAfter, Message: ossErr.Error()}
		}
		if ossErr.HTTPStatus == http.StatusNotFound {
			return fmt.Errorf("%w: %w", provider.ErrNotFound, ossErr)
		}
	}
	return err
}

func isAlreadyExistsError(err error) bool {
	var aErr *apiError
	if !errors.As(err, &aErr) {
		return false
	}
	if aErr.Code == 20004 {
		return true
	}
	lower := strings.ToLower(aErr.Message)
	return strings.Contains(lower, "already exist") ||
		strings.Contains(aErr.Message, "已存在") ||
		strings.Contains(aErr.Message, "同名")
}

func rangeMatchesEOF(raw string, offset int64) bool {
	raw = strings.TrimSpace(raw)
	const prefix = "bytes */"
	if len(raw) < len(prefix) || !strings.EqualFold(raw[:len(prefix)], prefix) {
		return false
	}
	total, err := strconv.ParseInt(strings.TrimSpace(raw[len(prefix):]), 10, 64)
	return err == nil && total >= 0 && offset == total
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func truncateSnippet(b []byte, maxLen int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}
