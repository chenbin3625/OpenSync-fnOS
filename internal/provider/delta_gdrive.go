package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultGDriveAPIBase = "https://www.googleapis.com/drive/v3"
	gdriveChangeFields   = "nextPageToken,newStartPageToken,changes(fileId,removed,file(id,name,mimeType,parents,md5Checksum,size,modifiedTime,trashed))"
)

// GDriveDeltaConfig configures a Google Drive API v3 Changes client.
type GDriveDeltaConfig struct {
	BaseURL     string // Optional override (defaults to https://www.googleapis.com/drive/v3)
	TeamDriveID string // Optional Shared Drive ID
	HTTPClient  *http.Client
	AccessToken string
	TokenFunc   func(ctx context.Context) (string, error)
	Pacer       *AdaptivePacer
}

// GDriveDeltaClient fetches incremental Google Drive changes via Drive API v3 Changes endpoints.
type GDriveDeltaClient struct {
	baseURL     string
	teamDriveID string
	httpClient  *http.Client
	accessToken string
	tokenFunc   func(ctx context.Context) (string, error)
	pacer       *AdaptivePacer
}

var _ DeltaProvider = (*GDriveDeltaClient)(nil)

// NewGDriveDeltaClient creates a Google Drive API v3 Changes client.
func NewGDriveDeltaClient(cfg GDriveDeltaConfig) *GDriveDeltaClient {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultGDriveAPIBase
	}
	client := cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	return &GDriveDeltaClient{
		baseURL:     baseURL,
		teamDriveID: strings.TrimSpace(cfg.TeamDriveID),
		httpClient:  client,
		accessToken: strings.TrimSpace(cfg.AccessToken),
		tokenFunc:   cfg.TokenFunc,
		pacer:       cfg.Pacer,
	}
}

type gdriveStartPageTokenResp struct {
	StartPageToken string `json:"startPageToken"`
}

type gdriveChangesResp struct {
	NextPageToken     string         `json:"nextPageToken"`
	NewStartPageToken string         `json:"newStartPageToken"`
	Changes           []gdriveChange `json:"changes"`
}

type gdriveChange struct {
	FileID  string      `json:"fileId"`
	Removed bool        `json:"removed"`
	File    *gdriveFile `json:"file"`
}

type gdriveFile struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	MimeType     string          `json:"mimeType"`
	Parents      []string        `json:"parents"`
	MD5Checksum  string          `json:"md5Checksum"`
	Size         json.RawMessage `json:"size"`
	ModifiedTime string          `json:"modifiedTime"`
	Trashed      bool            `json:"trashed"`
}

func (c *GDriveDeltaClient) getToken(ctx context.Context) (string, error) {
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
	return "", fmt.Errorf("%w: missing Google Drive access token", ErrAuthExpired)
}

// DeltaList bootstraps a startPageToken when cursor is empty, or paginates through
// Drive API v3 /changes until newStartPageToken is received.
// Google Workspace virtual documents are skipped via IsGoogleVirtualDoc; removed or
// trashed items are emitted with Deleted=true; HTTP 401 returns ErrAuthExpired.
func (c *GDriveDeltaClient) DeltaList(ctx context.Context, cursor string) ([]DeltaChange, string, bool, error) {
	token, err := c.getToken(ctx)
	if err != nil {
		return nil, "", false, err
	}

	pageToken := strings.TrimSpace(cursor)
	if pageToken == "" {
		startTok, err := c.fetchStartPageToken(ctx, token)
		if err != nil {
			return nil, "", false, err
		}
		return nil, startTok, false, nil
	}

	var changes []DeltaChange
	for page := 0; page < maxDeltaPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, "", false, err
		}

		q := url.Values{}
		q.Set("pageToken", pageToken)
		q.Set("supportsAllDrives", "true")
		q.Set("includeItemsFromAllDrives", "true")
		q.Set("includeRemoved", "true")
		q.Set("pageSize", "1000")
		q.Set("fields", gdriveChangeFields)
		if c.teamDriveID != "" {
			q.Set("driveId", c.teamDriveID)
		}

		endpoint := c.baseURL + "/changes?" + q.Encode()
		body, status, resp, err := c.doGET(ctx, endpoint, token)
		if err != nil {
			return nil, "", false, err
		}
		if status == http.StatusGone {
			return nil, "", true, nil
		}
		if status != http.StatusOK {
			return nil, "", false, parseHTTPStatusError(resp, body, "gdrive changes")
		}

		var payload gdriveChangesResp
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, "", false, fmt.Errorf("decode gdrive changes response: %w", err)
		}

		for _, item := range payload.Changes {
			ch, include := mapGDriveChange(item)
			if include {
				changes = append(changes, ch)
			}
		}

		if payload.NextPageToken != "" {
			pageToken = payload.NextPageToken
			continue
		}
		nextCursor := payload.NewStartPageToken
		if nextCursor == "" {
			nextCursor = pageToken
		}
		return changes, nextCursor, false, nil
	}

	return nil, "", false, errors.New("gdrive changes pagination exceeded safety limit")
}

func (c *GDriveDeltaClient) fetchStartPageToken(ctx context.Context, token string) (string, error) {
	q := url.Values{}
	q.Set("supportsAllDrives", "true")
	if c.teamDriveID != "" {
		q.Set("driveId", c.teamDriveID)
	}
	endpoint := c.baseURL + "/changes/startPageToken?" + q.Encode()
	body, status, resp, err := c.doGET(ctx, endpoint, token)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", parseHTTPStatusError(resp, body, "gdrive startPageToken")
	}
	var out gdriveStartPageTokenResp
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("decode gdrive startPageToken response: %w", err)
	}
	if out.StartPageToken == "" {
		return "", errors.New("gdrive startPageToken response missing startPageToken")
	}
	return out.StartPageToken, nil
}

func (c *GDriveDeltaClient) doGET(ctx context.Context, endpoint, token string) ([]byte, int, *http.Response, error) {
	if c.pacer != nil {
		if err := c.pacer.Wait(ctx); err != nil {
			return nil, 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("build gdrive request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("execute gdrive request: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, resp.StatusCode, resp, fmt.Errorf("read gdrive response: %w", readErr)
	}
	if c.pacer != nil {
		if resp.StatusCode == http.StatusTooManyRequests {
			c.pacer.OnRateLimit(parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now()))
		} else if resp.StatusCode >= 200 && resp.StatusCode < 400 || resp.StatusCode == http.StatusGone {
			c.pacer.OnSuccess()
		}
	}
	return body, resp.StatusCode, resp, nil
}

func mapGDriveChange(ch gdriveChange) (DeltaChange, bool) {
	if ch.File != nil && IsGoogleVirtualDoc(ch.File.MimeType) {
		return DeltaChange{}, false
	}

	remoteID := strings.TrimSpace(ch.FileID)
	if remoteID == "" && ch.File != nil {
		remoteID = strings.TrimSpace(ch.File.ID)
	}

	deleted := ch.Removed || (ch.File != nil && ch.File.Trashed)
	entryType := "file"
	var (
		parentID string
		name     string
		size     int64
		modTime  time.Time
		hashAlgo = HashNone
		hashVal  string
	)

	if ch.File != nil {
		if strings.EqualFold(strings.TrimSpace(ch.File.MimeType), googleAppsFolderMime) {
			entryType = "dir"
		}
		if len(ch.File.Parents) > 0 {
			parentID = strings.TrimSpace(ch.File.Parents[0])
		}
		name = ch.File.Name
		size = parseFlexibleInt64(ch.File.Size)
		if ch.File.ModifiedTime != "" {
			if t, err := time.Parse(time.RFC3339Nano, ch.File.ModifiedTime); err == nil {
				modTime = t.UTC()
			}
		}
		if md5Hex := strings.TrimSpace(ch.File.MD5Checksum); md5Hex != "" {
			hashAlgo = HashMD5
			hashVal = strings.ToLower(md5Hex)
		}
	}

	return DeltaChange{
		RemoteID:  remoteID,
		ParentID:  parentID,
		Name:      name,
		EntryType: entryType,
		Deleted:   deleted,
		Size:      size,
		ModTime:   modTime,
		HashAlgo:  hashAlgo,
		Hash:      hashVal,
	}, true
}

// parseFlexibleInt64 decodes Google Drive JSON int64 fields encoded either as strings ("123") or numbers (123).
func parseFlexibleInt64(raw json.RawMessage) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var strVal string
		if err := json.Unmarshal(raw, &strVal); err == nil {
			n, _ := strconv.ParseInt(strings.TrimSpace(strVal), 10, 64)
			return n
		}
		return 0
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}
