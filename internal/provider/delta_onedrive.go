package provider

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	oneDriveGraphGlobalBase = "https://graph.microsoft.com/v1.0"
	oneDriveGraphCNBase     = "https://microsoftgraph.chinacloudapi.cn/v1.0"
	maxDeltaPages           = 10000
)

// OneDriveDeltaConfig configures a Microsoft Graph Delta API client.
type OneDriveDeltaConfig struct {
	BaseURL     string // Optional override (defaults to Graph v1.0 for Region)
	Region      string // "global" | "cn"
	DriveID     string // Optional drive ID; when empty, queries /me/drive/root/delta
	RemoteRoot  string // Optional task root prefix (e.g. "/Photos"); filters & strips prefix
	HTTPClient  *http.Client
	AccessToken string
	TokenFunc   func(ctx context.Context) (string, error)
	Pacer       *AdaptivePacer
}

// OneDriveDeltaClient fetches incremental OneDrive changes via Microsoft Graph Delta API.
type OneDriveDeltaClient struct {
	baseURL     string
	driveID     string
	remoteRoot  string
	httpClient  *http.Client
	accessToken string
	tokenFunc   func(ctx context.Context) (string, error)
}

var _ DeltaProvider = (*OneDriveDeltaClient)(nil)

// NewOneDriveDeltaClient creates a Microsoft Graph Delta API client.
func NewOneDriveDeltaClient(cfg OneDriveDeltaConfig) *OneDriveDeltaClient {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		switch strings.ToLower(strings.TrimSpace(cfg.Region)) {
		case OneDriveRegionCN, "21vianet", "china":
			baseURL = oneDriveGraphCNBase
		default:
			baseURL = oneDriveGraphGlobalBase
		}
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
		baseURL:     baseURL,
		driveID:     strings.TrimSpace(cfg.DriveID),
		remoteRoot:  normalizeRemotePath(cfg.RemoteRoot),
		httpClient:  client,
		accessToken: strings.TrimSpace(cfg.AccessToken),
		tokenFunc:   cfg.TokenFunc,
	}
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

func (c *OneDriveDeltaClient) deltaEndpoint() string {
	if c.driveID != "" {
		return c.baseURL + "/drives/" + url.PathEscape(c.driveID) + "/root/delta"
	}
	return c.baseURL + "/me/drive/root/delta"
}

func (c *OneDriveDeltaClient) validateGraphURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("invalid OneDrive delta URL")
	}
	base, err := url.Parse(c.baseURL)
	if err != nil || !strings.EqualFold(u.Host, base.Host) || !strings.EqualFold(u.Scheme, base.Scheme) {
		return "", fmt.Errorf("OneDrive delta URL host is outside configured Graph endpoint")
	}
	return u.String(), nil
}

// DeltaList queries Microsoft Graph /root/delta (or a stored deltaLink cursor) and paginates
// through all @odata.nextLink pages until @odata.deltaLink is returned.
// Returns resetRequired=true on HTTP 410 Gone (or Graph resyncRequired), ErrAuthExpired on 401,
// and ErrRateLimited on 429.
func (c *OneDriveDeltaClient) DeltaList(ctx context.Context, cursor string) ([]DeltaChange, string, bool, error) {
	token, err := c.getToken(ctx)
	if err != nil {
		return nil, "", false, err
	}

	reqURL := strings.TrimSpace(cursor)
	switch {
	case reqURL == "":
		reqURL = c.deltaEndpoint()
	case strings.HasPrefix(reqURL, "http://") || strings.HasPrefix(reqURL, "https://"):
		validated, validationErr := c.validateGraphURL(reqURL)
		if validationErr != nil {
			return nil, "", false, validationErr
		}
		reqURL = validated
	default:
		reqURL = c.deltaEndpoint() + "?token=" + url.QueryEscape(reqURL)
	}

	var changes []DeltaChange
	for page := 0; page < maxDeltaPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, "", false, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, "", false, fmt.Errorf("build onedrive delta request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, "", false, fmt.Errorf("execute onedrive delta request: %w", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, "", false, fmt.Errorf("read onedrive delta response: %w", readErr)
		}

		if resp.StatusCode == http.StatusGone {
			return nil, "", true, nil
		}
		if resp.StatusCode != http.StatusOK {
			var errResp graphDeltaResponse
			_ = json.Unmarshal(body, &errResp)
			if errResp.Error != nil {
				codeLower := strings.ToLower(errResp.Error.Code)
				if codeLower == "resyncrequired" {
					return nil, "", true, nil
				}
				if codeLower == "invalidauthenticationtoken" || codeLower == "unauthenticated" {
					return nil, "", false, fmt.Errorf("%w: onedrive delta (%s): %s", ErrAuthExpired, errResp.Error.Code, errResp.Error.Message)
				}
			}
			return nil, "", false, parseHTTPStatusError(resp, body, "onedrive delta")
		}

		var payload graphDeltaResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, "", false, fmt.Errorf("decode onedrive delta response: %w", err)
		}

		for _, item := range payload.Value {
			ch, include, reset := c.mapItem(item, cursor != "")
			if reset {
				return nil, "", true, nil
			}
			if include {
				changes = append(changes, ch)
			}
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

func (c *OneDriveDeltaClient) mapItem(item graphDriveItem, incremental bool) (DeltaChange, bool, bool) {
	// Skip the drive root object itself.
	if item.Root != nil || item.ID == "" {
		return DeltaChange{}, false, item.Root == nil || item.Deleted != nil
	}

	deleted := item.Deleted != nil
	relPath := parseOneDriveRelPath(item.ParentReference.Path, item.Name)
	if incremental && c.remoteRoot != "" && deleted && relPath == "" && item.ParentReference.ID == "" {
		// Graph can return only the ID of the deleted task root. A snapshot
		// without that root's ID cannot distinguish it from an unrelated item.
		return DeltaChange{}, false, true
	}
	driveID := item.ParentReference.DriveID
	if driveID == "" {
		driveID = c.driveID
	}
	id := oneDriveSnapshotID(driveID, item.ID)

	if c.remoteRoot != "" && relPath != "" {
		rootParts := strings.Split(c.remoteRoot, "/")
		parts := strings.Split(relPath, "/")
		inScope := len(parts) >= len(rootParts)
		for i := 0; inScope && i < len(rootParts); i++ {
			inScope = strings.EqualFold(parts[i], rootParts[i])
		}
		if !inScope {
			// A known ID might have moved out of the task. Unknown IDs are ignored
			// by the merger because the event carries no in-scope path.
			return DeltaChange{RemoteID: id, Deleted: true}, incremental, false
		}
		if len(parts) == len(rootParts) {
			return DeltaChange{}, false, incremental && (deleted || item.Folder == nil)
		}
		relPath = strings.Join(parts[len(rootParts):], "/")
	}
	if relPath == "" && !deleted && (item.Name == "" || item.ParentReference.ID == "") {
		return DeltaChange{}, false, incremental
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
	}, true, false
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
