package provider

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	oneDriveGraphGlobalBase          = "https://graph.microsoft.com/v1.0"
	oneDriveGraphCNBase              = "https://microsoftgraph.chinacloudapi.cn/v1.0"
	maxDeltaPages                    = 10000
	oneDriveRootFallbackCursorPrefix = "root-fallback:"
)

// OneDriveDeltaConfig configures a Microsoft Graph Delta API client.
type OneDriveDeltaConfig struct {
	BaseURL               string // Optional override (defaults to Graph v1.0 for Region)
	Region                string // "global" | "cn"
	DriveID               string // Optional drive ID; when empty, queries /me/drive/...
	RemoteRoot            string // Optional task root prefix (e.g. "/Photos"); scopes delta & strips prefix
	HTTPClient            *http.Client
	AccessToken           string
	TokenFunc             func(ctx context.Context) (string, error)
	ForceRefreshTokenFunc func(ctx context.Context, failedToken string) (string, error)
	Pacer                 *AdaptivePacer
}

// OneDriveDeltaClient fetches incremental OneDrive changes via Microsoft Graph Delta API.
type OneDriveDeltaClient struct {
	baseURL               string
	baseOrigin            *url.URL
	region                string
	driveID               string
	remoteRoot            string
	rootParts             []string
	httpClient            *http.Client
	accessToken           string
	tokenFunc             func(ctx context.Context) (string, error)
	forceRefreshTokenFunc func(ctx context.Context, failedToken string) (string, error)
}

var (
	_ DeltaProvider          = (*OneDriveDeltaClient)(nil)
	_ DeltaCursorInitializer = (*OneDriveDeltaClient)(nil)
)

// NewOneDriveDeltaClient creates a Microsoft Graph Delta API client.
func NewOneDriveDeltaClient(cfg OneDriveDeltaConfig) *OneDriveDeltaClient {
	region := OneDriveRegionGlobal
	if norm, err := NormalizeOneDriveRegion(cfg.Region); err == nil {
		region = norm
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		if region == OneDriveRegionCN {
			baseURL = oneDriveGraphCNBase
		} else {
			baseURL = oneDriveGraphGlobalBase
		}
	}
	baseOrigin, _ := url.Parse(baseURL)
	driveID := strings.TrimSpace(cfg.DriveID)
	remoteRoot := normalizeRemotePath(cfg.RemoteRoot)
	var rootParts []string
	if remoteRoot != "" {
		rootParts = strings.Split(remoteRoot, "/")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	if cfg.Pacer != nil {
		copyClient := *client
		base := copyClient.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		copyClient.Transport = pacedRcloneTransport{base: base, driver: DriverOneDrive, pacer: cfg.Pacer}
		client = &copyClient
	}
	return &OneDriveDeltaClient{
		baseURL:               baseURL,
		baseOrigin:            baseOrigin,
		region:                region,
		driveID:               driveID,
		remoteRoot:            remoteRoot,
		rootParts:             rootParts,
		httpClient:            client,
		accessToken:           strings.TrimSpace(cfg.AccessToken),
		tokenFunc:             cfg.TokenFunc,
		forceRefreshTokenFunc: cfg.ForceRefreshTokenFunc,
	}
}

// Close releases idle HTTP connections held by the delta client.
func (c *OneDriveDeltaClient) Close() error {
	if c != nil && c.httpClient != nil && c.httpClient != http.DefaultClient {
		c.httpClient.CloseIdleConnections()
	}
	return nil
}

type graphDeltaResponse struct {
	Value     []graphDriveItem `json:"value"`
	NextLink  string           `json:"@odata.nextLink"`
	DeltaLink string           `json:"@odata.deltaLink"`
	Error     *graphErrorBody  `json:"error,omitempty"`
}

type graphErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type graphDriveItem struct {
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	Size                 int64  `json:"size"`
	ETag                 string `json:"eTag"`
	CTag                 string `json:"cTag"`
	LastModifiedDateTime string `json:"lastModifiedDateTime"`
	FileSystemInfo       *struct {
		LastModifiedDateTime string `json:"lastModifiedDateTime"`
	} `json:"fileSystemInfo"`
	Root    *struct{} `json:"root,omitempty"`
	Deleted *struct {
		State string `json:"state"`
	} `json:"deleted,omitempty"`
	Folder *struct {
		ChildCount int `json:"childCount"`
	} `json:"folder,omitempty"`
	File *struct {
		MimeType string `json:"mimeType"`
		Hashes   struct {
			QuickXorHash string `json:"quickXorHash"`
			SHA1Hash     string `json:"sha1Hash"`
		} `json:"hashes"`
	} `json:"file,omitempty"`
	ParentReference struct {
		DriveID string `json:"driveId"`
		ID      string `json:"id"`
		Path    string `json:"path"`
	} `json:"parentReference"`
}

type deltaHTTPError struct {
	status int
	body   []byte
	err    error
}

func (e *deltaHTTPError) Error() string { return e.err.Error() }
func (e *deltaHTTPError) Unwrap() error { return e.err }

func (c *OneDriveDeltaClient) getToken(ctx context.Context) (string, error) {
	if c.tokenFunc != nil {
		tok, err := c.tokenFunc(ctx)
		if err != nil {
			return "", err
		}
		tok = strings.TrimSpace(tok)
		if tok != "" {
			return tok, nil
		}
	}
	if c.accessToken != "" {
		return c.accessToken, nil
	}
	return "", fmt.Errorf("%w: missing OneDrive access token", ErrAuthExpired)
}

func (c *OneDriveDeltaClient) forceRefreshToken(ctx context.Context, failedToken string) (string, error) {
	if c.forceRefreshTokenFunc != nil {
		tok, err := c.forceRefreshTokenFunc(ctx, failedToken)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(tok), nil
	}
	if c.tokenFunc != nil {
		tok, err := c.tokenFunc(ctx)
		if err != nil {
			return "", err
		}
		tok = strings.TrimSpace(tok)
		if tok != "" && tok != failedToken {
			return tok, nil
		}
	}
	return "", nil
}

func (c *OneDriveDeltaClient) drivePrefix() string {
	if c.driveID != "" {
		return c.baseURL + "/drives/" + url.PathEscape(c.driveID)
	}
	return c.baseURL + "/me/drive"
}

func (c *OneDriveDeltaClient) rootDeltaEndpoint() string {
	return c.drivePrefix() + "/root/delta"
}

func (c *OneDriveDeltaClient) scopedDeltaEndpoint() string {
	if c.remoteRoot == "" {
		return c.rootDeltaEndpoint()
	}
	return c.drivePrefix() + "/root:/" + encodeOneDriveGraphPath(c.remoteRoot) + ":/delta"
}

func (c *OneDriveDeltaClient) itemDeltaEndpoint(itemID string) string {
	return c.drivePrefix() + "/items/" + url.PathEscape(itemID) + "/delta"
}

func (c *OneDriveDeltaClient) deltaEndpoint() string {
	return c.scopedDeltaEndpoint()
}

// encodeOneDriveGraphPath strictly percent-encodes each path segment using only
// RFC 3986 unreserved characters ([A-Za-z0-9-._~]), preserving '/' separators.
// This ensures characters like '#', '%', '?', '+', '\'', '&', '(', ')', ':' and
// non-ASCII UTF-8 bytes are safely encoded in Microsoft Graph root:/{path}:/ URLs.
func encodeOneDriveGraphPath(remoteRoot string) string {
	const hexDigits = "0123456789ABCDEF"
	parts := strings.Split(remoteRoot, "/")
	for i, part := range parts {
		var b strings.Builder
		b.Grow(len(part) * 3)
		for j := 0; j < len(part); j++ {
			ch := part[j]
			if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') ||
				(ch >= '0' && ch <= '9') || ch == '-' || ch == '.' || ch == '_' || ch == '~' {
				b.WriteByte(ch)
			} else {
				b.WriteByte('%')
				b.WriteByte(hexDigits[ch>>4])
				b.WriteByte(hexDigits[ch&0x0F])
			}
		}
		parts[i] = b.String()
	}
	return strings.Join(parts, "/")
}

func asciiFold(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func hasDeltaSuffix(rest string) bool {
	return rest == "" || rest[0] == '(' || rest[0] == '/'
}

func isDriveRootDeltaURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	folded := asciiFold(u.Path)
	if strings.Contains(folded, "/root:/") {
		return false
	}
	for _, marker := range []string{
		"/root/delta",
		"/root/microsoft.graph.delta",
		"/items/root/delta",
		"/items/root/microsoft.graph.delta",
		"/items('root')/delta",
		"/items('root')/microsoft.graph.delta",
	} {
		idx := 0
		for {
			pos := strings.Index(folded[idx:], marker)
			if pos < 0 {
				break
			}
			end := idx + pos + len(marker)
			if hasDeltaSuffix(folded[end:]) {
				return true
			}
			idx = end
		}
	}
	return false
}

func extractCursorRootPath(rawURL string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", false
	}
	orig := u.Path
	folded := asciiFold(orig)
	const rootPrefix = "/root:/"
	idx := strings.Index(folded, rootPrefix)
	if idx < 0 {
		return "", false
	}
	restStart := idx + len(rootPrefix)
	restFolded := folded[restStart:]
	best := -1
	for _, suffix := range []string{":/microsoft.graph.delta", ":/delta"} {
		searchEnd := len(restFolded)
		for {
			pos := strings.LastIndex(restFolded[:searchEnd], suffix)
			if pos < 0 {
				break
			}
			end := pos + len(suffix)
			if hasDeltaSuffix(restFolded[end:]) {
				if pos > best {
					best = pos
				}
				break
			}
			searchEnd = pos
		}
	}
	if best < 0 {
		return "", false
	}
	return normalizeRemotePath(orig[restStart : restStart+best]), true
}

func extractCursorItemID(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	orig := u.Path
	folded := asciiFold(orig)
	const marker = "/items/"
	const odataPrefix = "/items('"
	for _, prefix := range []string{marker, odataPrefix} {
		idx := 0
		for {
			pos := strings.Index(folded[idx:], prefix)
			if pos < 0 {
				break
			}
			idStart := idx + pos + len(prefix)
			var idEnd, afterID int
			if prefix == odataPrefix {
				closeIdx := strings.Index(folded[idStart:], "')")
				if closeIdx < 0 {
					break
				}
				idEnd = idStart + closeIdx
				afterID = idEnd + 2
			} else {
				slashIdx := strings.IndexByte(folded[idStart:], '/')
				if slashIdx < 0 {
					break
				}
				idEnd = idStart + slashIdx
				afterID = idEnd
			}
			restFolded := folded[afterID:]
			for _, suffix := range []string{"/delta", "/microsoft.graph.delta"} {
				if strings.HasPrefix(restFolded, suffix) && hasDeltaSuffix(restFolded[len(suffix):]) {
					id := orig[idStart:idEnd]
					if id != "" && !strings.EqualFold(id, "root") {
						return id
					}
					return ""
				}
			}
			idx = idStart
		}
	}
	return ""
}

func isItemScopedDeltaURL(rawURL string) bool {
	return extractCursorItemID(rawURL) != ""
}

func (c *OneDriveDeltaClient) validateGraphURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("invalid OneDrive delta URL")
	}
	if c.baseOrigin == nil || !strings.EqualFold(u.Host, c.baseOrigin.Host) || !strings.EqualFold(u.Scheme, c.baseOrigin.Scheme) {
		return "", fmt.Errorf("OneDrive delta URL host is outside configured Graph endpoint")
	}
	return u.String(), nil
}

func isOneDriveAuthError(statusCode int, body []byte) bool {
	if statusCode == http.StatusUnauthorized {
		return true
	}
	var errResp graphDeltaResponse
	if json.Unmarshal(body, &errResp) == nil && errResp.Error != nil {
		codeLower := strings.ToLower(strings.TrimSpace(errResp.Error.Code))
		if codeLower == "invalidauthenticationtoken" || codeLower == "unauthenticated" {
			return true
		}
	}
	return false
}

func classifyOneDriveGraphError(resp *http.Response, body []byte, op string) error {
	var errResp graphDeltaResponse
	if json.Unmarshal(body, &errResp) == nil && errResp.Error != nil {
		codeLower := strings.ToLower(strings.TrimSpace(errResp.Error.Code))
		if codeLower == "invalidauthenticationtoken" || codeLower == "unauthenticated" {
			return fmt.Errorf("%w: %s (%s): %s", ErrAuthExpired, op, errResp.Error.Code, errResp.Error.Message)
		}
	}
	return parseHTTPStatusError(resp, body, op)
}

func isScopedDeltaUnsupported(statusCode int, body []byte) bool {
	switch statusCode {
	case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusNotImplemented:
	default:
		return false
	}
	var errResp graphDeltaResponse
	if json.Unmarshal(body, &errResp) == nil && errResp.Error != nil {
		codeLower := strings.ToLower(strings.TrimSpace(errResp.Error.Code))
		switch codeLower {
		case "", "notsupported", "invalidrequest", "badrequest", "generalexception":
			return true
		default:
			return false
		}
	}
	return true
}

func isUnsupportedDeltaErr(err error) bool {
	var httpErr *deltaHTTPError
	return errors.As(err, &httpErr) && isScopedDeltaUnsupported(httpErr.status, httpErr.body)
}

func (c *OneDriveDeltaClient) doGraphGET(ctx context.Context, reqURL string) (*http.Response, []byte, error) {
	token, err := c.getToken(ctx)
	if err != nil {
		return nil, nil, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("build onedrive delta request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, nil, fmt.Errorf("execute onedrive delta request: %w", err)
		}
		limit := int64(1 << 20)
		if resp.StatusCode == http.StatusOK {
			limit = 16 << 20
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, limit))
		drainAndClose(resp.Body)
		if readErr != nil {
			return nil, nil, fmt.Errorf("read onedrive delta response: %w", readErr)
		}

		if attempt == 0 && isOneDriveAuthError(resp.StatusCode, body) {
			newToken, refreshErr := c.forceRefreshToken(ctx, token)
			if refreshErr != nil {
				return nil, nil, refreshErr
			}
			if newToken != "" && newToken != token {
				slog.Info("onedrive delta token rejected; refreshed token and retrying request")
				token = newToken
				continue
			}
		}
		return resp, body, nil
	}
	return nil, nil, fmt.Errorf("%w: onedrive delta authentication retry exhausted", ErrAuthExpired)
}

func (c *OneDriveDeltaClient) resolveScopedRootID(ctx context.Context) (string, error) {
	primaryURL := c.drivePrefix() + "/root:/" + encodeOneDriveGraphPath(c.remoteRoot) + "?$select=id,folder"
	resp, body, err := c.doGraphGET(ctx, primaryURL)
	if err != nil {
		return "", err
	}
	if c.region == OneDriveRegionCN && isScopedDeltaUnsupported(resp.StatusCode, body) {
		vnetURL := c.drivePrefix() + "/root/children('@a1')?$select=id,folder&@a1=" + url.QueryEscape("'"+strings.ReplaceAll(c.remoteRoot, "'", "''")+"'")
		resp, body, err = c.doGraphGET(ctx, vnetURL)
		if err != nil {
			return "", err
		}
	}
	if resp.StatusCode != http.StatusOK {
		return "", &deltaHTTPError{
			status: resp.StatusCode,
			body:   body,
			err:    classifyOneDriveGraphError(resp, body, "onedrive resolve root"),
		}
	}
	var item graphDriveItem
	if err := json.Unmarshal(body, &item); err != nil {
		return "", fmt.Errorf("decode onedrive resolve root response: %w", err)
	}
	if item.ID == "" {
		return "", fmt.Errorf("onedrive remote root %q response missing id", c.remoteRoot)
	}
	if item.Folder == nil {
		return "", fmt.Errorf("onedrive remote root %q is not a folder", c.remoteRoot)
	}
	return item.ID, nil
}

func (c *OneDriveDeltaClient) paginateDelta(
	ctx context.Context,
	startURL string,
	stage string,
	incremental bool,
	collectChanges bool,
	initialScopedRootID string,
) ([]DeltaChange, string, bool, error) {
	reqURL := startURL
	scopedRootID := initialScopedRootID
	var (
		changes    []DeltaChange
		totalItems int
		totalBytes int64
	)
	startedAt := time.Now()
	scope := c.remoteRoot
	if scope == "" {
		scope = "/"
	}

	for page := 0; page < maxDeltaPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, "", false, err
		}
		resp, body, err := c.doGraphGET(ctx, reqURL)
		if err != nil {
			return nil, "", false, err
		}

		if resp.StatusCode == http.StatusGone {
			return nil, "", true, nil
		}
		if resp.StatusCode == http.StatusNotFound && incremental {
			return nil, "", true, nil
		}
		if resp.StatusCode != http.StatusOK {
			var errResp graphDeltaResponse
			_ = json.Unmarshal(body, &errResp)
			if errResp.Error != nil && strings.EqualFold(strings.TrimSpace(errResp.Error.Code), "resyncrequired") {
				return nil, "", true, nil
			}
			return nil, "", false, &deltaHTTPError{
				status: resp.StatusCode,
				body:   body,
				err:    classifyOneDriveGraphError(resp, body, "onedrive delta"),
			}
		}

		var payload graphDeltaResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, "", false, fmt.Errorf("decode onedrive delta response: %w", err)
		}

		totalItems += len(payload.Value)
		totalBytes += int64(len(body))
		if collectChanges {
			for _, item := range payload.Value {
				var (
					ch      DeltaChange
					include bool
					reset   bool
				)
				ch, include, reset, scopedRootID = c.mapItem(item, incremental, scopedRootID)
				if reset {
					return nil, "", true, nil
				}
				if include {
					changes = append(changes, ch)
				}
			}
		}

		pages := page + 1
		ReportScanProgress(ctx, ScanProgress{
			Stage:  stage,
			Pages:  pages,
			Items:  totalItems,
			Detail: c.remoteRoot,
		})
		if pages%5 == 0 || (payload.NextLink == "" && page > 0) {
			slog.Info("onedrive delta progress",
				"scope", scope,
				"stage", stage,
				"pages", pages,
				"items", totalItems,
				"bytes", totalBytes,
				"elapsed_ms", time.Since(startedAt).Milliseconds(),
			)
		}

		if payload.NextLink != "" {
			validated, validationErr := c.validateGraphURL(payload.NextLink)
			if validationErr != nil {
				return nil, "", false, validationErr
			}
			reqURL = validated
			continue
		}
		return changes, payload.DeltaLink, false, nil
	}

	return nil, "", false, errors.New("onedrive delta pagination exceeded safety limit")
}

// InitDeltaCursor obtains a starting deltaLink positioned at the current state
// using ?token=latest so full BFS callers do not enumerate the drive twice.
func (c *OneDriveDeltaClient) InitDeltaCursor(ctx context.Context) (string, error) {
	ReportScanProgress(ctx, ScanProgress{Stage: "delta_init", Detail: c.remoteRoot})

	if c.remoteRoot == "" {
		_, deltaLink, reset, err := c.paginateDelta(ctx, c.rootDeltaEndpoint()+"?token=latest", "delta_init", false, false, "")
		if isUnsupportedDeltaErr(err) {
			_, deltaLink, reset, err = c.paginateDelta(ctx, c.rootDeltaEndpoint(), "delta_init", false, false, "")
		}
		if err != nil {
			return "", err
		}
		if reset {
			return "", nil
		}
		return deltaLink, nil
	}

	_, deltaLink, reset, err := c.paginateDelta(ctx, c.scopedDeltaEndpoint()+"?token=latest", "delta_init", false, false, "")
	if isUnsupportedDeltaErr(err) {
		folderID, resolveErr := c.resolveScopedRootID(ctx)
		if resolveErr != nil && !isUnsupportedDeltaErr(resolveErr) {
			return "", resolveErr
		}
		if folderID != "" {
			_, deltaLink, reset, err = c.paginateDelta(ctx, c.itemDeltaEndpoint(folderID)+"?token=latest", "delta_init", false, false, folderID)
		}
		if isUnsupportedDeltaErr(err) {
			_, deltaLink, reset, err = c.paginateDelta(ctx, c.scopedDeltaEndpoint(), "delta_init", false, false, folderID)
		}
		if isUnsupportedDeltaErr(err) && folderID != "" {
			_, deltaLink, reset, err = c.paginateDelta(ctx, c.itemDeltaEndpoint(folderID), "delta_init", false, false, folderID)
		}
		if isUnsupportedDeltaErr(err) {
			slog.Warn("onedrive server rejected folder-scoped delta; falling back to drive-root delta", "remote_root", c.remoteRoot)
			_, deltaLink, reset, err = c.paginateDelta(ctx, c.rootDeltaEndpoint()+"?token=latest", "delta_init", false, false, folderID)
			if isUnsupportedDeltaErr(err) {
				_, deltaLink, reset, err = c.paginateDelta(ctx, c.rootDeltaEndpoint(), "delta_init", false, false, folderID)
			}
			if err == nil && !reset && deltaLink != "" {
				deltaLink = oneDriveRootFallbackCursorPrefix + deltaLink
			}
		}
	}
	if err != nil {
		return "", err
	}
	if reset {
		return "", nil
	}
	return deltaLink, nil
}

// DeltaList queries Microsoft Graph scoped delta (or a stored deltaLink cursor) and
// paginates through all @odata.nextLink pages until @odata.deltaLink is returned.
// Returns resetRequired=true on HTTP 410 Gone, Graph resyncRequired, incremental 404,
// or legacy/mismatched cursor scopes; ErrAuthExpired on unrecoverable 401; and
// ErrRateLimited on 429.
func (c *OneDriveDeltaClient) DeltaList(ctx context.Context, cursor string) ([]DeltaChange, string, bool, error) {
	ReportScanProgress(ctx, ScanProgress{Stage: "delta_sync", Detail: c.remoteRoot})

	trimmed := strings.TrimSpace(cursor)
	if trimmed == "" {
		if c.remoteRoot == "" {
			return c.paginateDelta(ctx, c.rootDeltaEndpoint(), "delta_sync", false, true, "")
		}
		changes, deltaLink, reset, err := c.paginateDelta(ctx, c.scopedDeltaEndpoint(), "delta_sync", false, true, "")
		if isUnsupportedDeltaErr(err) {
			folderID, resolveErr := c.resolveScopedRootID(ctx)
			if resolveErr != nil && !isUnsupportedDeltaErr(resolveErr) {
				return nil, "", false, resolveErr
			}
			if folderID != "" {
				changes, deltaLink, reset, err = c.paginateDelta(ctx, c.itemDeltaEndpoint(folderID), "delta_sync", false, true, folderID)
			}
			if isUnsupportedDeltaErr(err) {
				slog.Warn("onedrive server rejected folder-scoped delta; falling back to drive-root delta", "remote_root", c.remoteRoot)
				changes, deltaLink, reset, err = c.paginateDelta(ctx, c.rootDeltaEndpoint(), "delta_sync", false, true, folderID)
				if err == nil && !reset && deltaLink != "" {
					deltaLink = oneDriveRootFallbackCursorPrefix + deltaLink
				}
			}
		}
		return changes, deltaLink, reset, err
	}

	rootFallback := strings.HasPrefix(trimmed, oneDriveRootFallbackCursorPrefix)
	if rootFallback {
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, oneDriveRootFallbackCursorPrefix))
		if trimmed == "" {
			return nil, "", true, nil
		}
	}

	var (
		reqURL       string
		scopedRootID string
	)
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		validated, validationErr := c.validateGraphURL(trimmed)
		if validationErr != nil {
			return nil, "", false, validationErr
		}
		if c.remoteRoot != "" {
			if !rootFallback && isDriveRootDeltaURL(validated) {
				slog.Info("migrating legacy whole-drive onedrive delta cursor to folder-scoped delta", "remote_root", c.remoteRoot)
				return nil, "", true, nil
			}
			if cursorPath, hasPath := extractCursorRootPath(validated); hasPath && !strings.EqualFold(cursorPath, c.remoteRoot) {
				slog.Info("resetting onedrive delta cursor due to remote root scope change", "remote_root", c.remoteRoot, "cursor_root", cursorPath)
				return nil, "", true, nil
			}
		} else {
			if cursorPath, hasPath := extractCursorRootPath(validated); (hasPath && cursorPath != "") || isItemScopedDeltaURL(validated) {
				slog.Info("resetting scoped onedrive delta cursor for drive-root task")
				return nil, "", true, nil
			}
		}
		scopedRootID = extractCursorItemID(validated)
		reqURL = validated
	} else {
		reqURL = c.scopedDeltaEndpoint() + "?token=" + url.QueryEscape(trimmed)
	}

	changes, deltaLink, reset, err := c.paginateDelta(ctx, reqURL, "delta_sync", true, true, scopedRootID)
	if err != nil || reset {
		return changes, deltaLink, reset, err
	}
	if rootFallback && c.remoteRoot != "" && deltaLink != "" {
		deltaLink = oneDriveRootFallbackCursorPrefix + deltaLink
	}
	return changes, deltaLink, false, nil
}

func (c *OneDriveDeltaClient) mapItem(item graphDriveItem, incremental bool, scopedRootID string) (DeltaChange, bool, bool, string) {
	// Skip the drive root object itself.
	if item.Root != nil || item.ID == "" {
		return DeltaChange{}, false, item.Root == nil || item.Deleted != nil, scopedRootID
	}

	deleted := item.Deleted != nil
	relPath := parseOneDriveRelPath(item.ParentReference.Path, item.Name)
	driveID := item.ParentReference.DriveID
	if driveID == "" {
		driveID = c.driveID
	}
	id := oneDriveSnapshotID(driveID, item.ID)

	if len(c.rootParts) > 0 {
		if relPath != "" {
			parts := strings.Split(relPath, "/")
			minLen := min(len(parts), len(c.rootParts))
			prefixMatch := true
			for i := 0; i < minLen; i++ {
				if !strings.EqualFold(parts[i], c.rootParts[i]) {
					prefixMatch = false
					break
				}
			}
			if !prefixMatch {
				if scopedRootID != "" && item.ID == scopedRootID {
					// The scoped root itself was moved or renamed outside RemoteRoot.
					return DeltaChange{}, false, incremental, scopedRootID
				}
				// A known ID might have moved out of the task. Unknown IDs are ignored
				// by the merger because the event carries no in-scope path.
				return DeltaChange{RemoteID: id, Deleted: true}, incremental, false, scopedRootID
			}
			if len(parts) < len(c.rootParts) {
				// Strict ancestor folder echo; reset only if deleted or replaced by a file.
				return DeltaChange{}, false, incremental && (deleted || item.Folder == nil), scopedRootID
			}
			if len(parts) == len(c.rootParts) {
				scopedRootID = item.ID
				return DeltaChange{}, false, incremental && (deleted || item.Folder == nil), scopedRootID
			}
			relPath = strings.Join(parts[len(c.rootParts):], "/")
		} else {
			if scopedRootID != "" && item.ID == scopedRootID {
				return DeltaChange{}, false, incremental && (deleted || item.Folder == nil), scopedRootID
			}
			if incremental && deleted && item.ParentReference.ID == "" {
				// Graph can return only the ID of the deleted task root. A snapshot
				// without that root's ID cannot distinguish it from an unrelated item.
				return DeltaChange{}, false, true, scopedRootID
			}
			if scopedRootID != "" && item.ParentReference.ID == scopedRootID && item.Name != "" {
				relPath = item.Name
			}
		}
	}
	if relPath == "" && !deleted && (item.Name == "" || item.ParentReference.ID == "") {
		return DeltaChange{}, false, incremental, scopedRootID
	}

	entryType := "file"
	if item.Folder != nil {
		entryType = "dir"
	}

	var modTime time.Time
	modified := item.LastModifiedDateTime
	if item.FileSystemInfo != nil && item.FileSystemInfo.LastModifiedDateTime != "" {
		modified = item.FileSystemInfo.LastModifiedDateTime
	}
	if modified != "" {
		if t, err := time.Parse(time.RFC3339Nano, modified); err == nil {
			modTime = t.UTC()
		}
	}

	hashAlgo := HashNone
	hashVal := ""
	if item.File != nil {
		if qx := strings.TrimSpace(item.File.Hashes.QuickXorHash); qx != "" {
			hashAlgo = HashQuickXor
			hashVal = normalizeQuickXorHash(qx)
		} else if sha1 := strings.TrimSpace(item.File.Hashes.SHA1Hash); sha1 != "" {
			hashAlgo = HashSHA1
			hashVal = strings.ToLower(sha1)
		}
	}

	etag := item.ETag
	if etag == "" {
		etag = item.CTag
	}

	return DeltaChange{
		RemoteID:  id,
		ParentID:  oneDriveSnapshotID(driveID, item.ParentReference.ID),
		Name:      item.Name,
		RelPath:   relPath,
		EntryType: entryType,
		Deleted:   deleted,
		Size:      item.Size,
		ModTime:   modTime,
		HashAlgo:  hashAlgo,
		Hash:      hashVal,
		ETag:      etag,
	}, true, false, scopedRootID
}

func oneDriveSnapshotID(driveID, itemID string) string {
	if driveID == "" || itemID == "" || strings.Contains(itemID, "#") {
		return itemID
	}
	return driveID + "#" + itemID
}

// parseOneDriveRelPath turns Microsoft Graph's parentReference.path (e.g. "/drive/root:/Photos/2026"
// or "/drives/abc/root:") plus item.Name into a normalized POSIX relative path.
func parseOneDriveRelPath(parentRefPath, name string) string {
	idx := strings.Index(strings.ToLower(parentRefPath), "root:")
	if idx < 0 || name == "" {
		return ""
	}
	raw := parentRefPath[idx+len("root:"):]
	if unescaped, err := url.PathUnescape(raw); err == nil {
		raw = unescaped
	}
	parentRel := strings.TrimPrefix(raw, "/")
	if parentRel == "" {
		return name
	}
	return parentRel + "/" + name
}

// normalizeQuickXorHash decodes standard 20-byte base64 Graph quickXorHash values to
// lowercase hex (matching rclone's QuickXorHash representation), falling back to the raw value.
func normalizeQuickXorHash(raw string) string {
	if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil && len(decoded) == 20 {
		return hex.EncodeToString(decoded)
	}
	return raw
}
