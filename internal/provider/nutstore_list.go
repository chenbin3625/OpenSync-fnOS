package provider

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	davapi "github.com/rclone/rclone/backend/webdav/api"
	"github.com/rclone/rclone/lib/rest"
)

const nutstorePropertiesXML = `<?xml version="1.0" encoding="utf-8"?>
<propfind xmlns="DAV:"><prop><resourcetype/><getcontentlength/><getlastmodified/><getetag/></prop></propfind>`

type nutstoreDAVResponse struct {
	Href      string `xml:"DAV: href"`
	Status    string `xml:"DAV: status"`
	PropStats []struct {
		Status string `xml:"DAV: status"`
		Props  struct {
			Collection *struct{}   `xml:"DAV: resourcetype>collection"`
			Size       *int64      `xml:"DAV: getcontentlength"`
			Modified   davapi.Time `xml:"DAV: getlastmodified"`
			ETag       string      `xml:"DAV: getetag"`
		} `xml:"DAV: prop"`
	} `xml:"DAV: propstat"`
}

func isDAVStatus2xx(status string) bool {
	i := 0
	for i < len(status) && (status[i] == ' ' || status[i] == '\t') {
		i++
	}
	for i < len(status) && status[i] != ' ' && status[i] != '\t' {
		i++
	}
	for i < len(status) && (status[i] == ' ' || status[i] == '\t') {
		i++
	}
	if i+3 > len(status) {
		return false
	}
	return status[i] == '2' &&
		status[i+1] >= '0' && status[i+1] <= '9' &&
		status[i+2] >= '0' && status[i+2] <= '9' &&
		(i+3 == len(status) || status[i+3] == ' ' || status[i+3] == '\t')
}

// WebDAV can report absent optional properties in a separate propstat.
func (item nutstoreDAVResponse) entry(rel string) (RemoteEntry, error) {
	entry := RemoteEntry{RelPath: rel}
	if rel != "" {
		entry.Name = path.Base(rel)
	}
	if item.Status != "" && !isDAVStatus2xx(item.Status) {
		return RemoteEntry{}, fmt.Errorf("nutstore PROPFIND %q returned %s", rel, item.Status)
	}
	var found, hasSize bool
	for _, prop := range item.PropStats {
		if prop.Status == "" || !isDAVStatus2xx(prop.Status) {
			continue
		}
		found = true
		entry.IsDir = entry.IsDir || prop.Props.Collection != nil
		if prop.Props.Size != nil {
			hasSize = true
			entry.Size = *prop.Props.Size
		}
		if modified := time.Time(prop.Props.Modified); !modified.IsZero() {
			entry.ModTime = modified
		}
		if prop.Props.ETag != "" {
			entry.ETag = strings.TrimSpace(prop.Props.ETag)
		}
	}
	if !found || (!entry.IsDir && (!hasSize || entry.Size < 0)) {
		return RemoteEntry{}, fmt.Errorf("incomplete Nutstore metadata for %q", rel)
	}
	if entry.IsDir {
		entry.Size = 0
	}
	return entry, nil
}

func (b *nutstoreBackend) propfind(ctx context.Context, target *url.URL, depth string) ([]nutstoreDAVResponse, *http.Response, error) {
	headers := http.Header{"Depth": {depth}, "Content-Type": {"application/xml; charset=utf-8"}}
	resp, err := b.request(ctx, "PROPFIND", target, headers, nil, 0)
	if err != nil {
		return nil, nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode != http.StatusMultiStatus {
		return nil, nil, fmt.Errorf("nutstore PROPFIND expected HTTP 207, received %d", resp.StatusCode)
	}
	var result struct {
		XMLName   xml.Name              `xml:"DAV: multistatus"`
		Responses []nutstoreDAVResponse `xml:"DAV: response"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, nil, fmt.Errorf("decode Nutstore PROPFIND: %w", err)
	}
	return result.Responses, resp, nil
}

func (b *nutstoreBackend) responsePath(base *url.URL, href string) (string, error) {
	href = strings.TrimSpace(href)
	u, err := base.Parse(href)
	if err != nil || href == "" || u.User != nil || u.Scheme != b.endpoint.Scheme || !rest.SameHost(u, b.endpoint) ||
		u.Fragment != "" || u.RawQuery != "" || u.ForceQuery ||
		containsEncodedSlash(u.EscapedPath()) {
		return "", fmt.Errorf("invalid Nutstore PROPFIND href")
	}
	full := strings.TrimSuffix(u.Path, "/")
	if full == strings.TrimSuffix(b.endpoint.Path, "/") {
		return "", nil
	}
	rel, ok := strings.CutPrefix(full, b.endpoint.Path)
	if !ok || !ValidRelativePath(rel) {
		return "", fmt.Errorf("invalid Nutstore PROPFIND path %q", full)
	}
	return rel, nil
}

func (b *nutstoreBackend) Stat(ctx context.Context, rel string) (RemoteEntry, error) {
	return b.stat(ctx, rel, rel == "")
}

func (b *nutstoreBackend) stat(ctx context.Context, rel string, dir bool) (RemoteEntry, error) {
	if rel != "" && !ValidRelativePath(rel) {
		return RemoteEntry{}, fmt.Errorf("invalid Nutstore path %q", rel)
	}
	items, resp, err := b.propfind(ctx, b.target(rel, dir), "0")
	if err != nil {
		return RemoteEntry{}, err
	}
	if len(items) == 1 {
		item := items[0]
		actual, err := b.responsePath(resp.Request.URL, item.Href)
		if err == nil && actual == rel {
			return item.entry(rel)
		}
	}
	return RemoteEntry{}, fmt.Errorf("unexpected Nutstore PROPFIND metadata for %q", rel)
}

func (b *nutstoreBackend) List(ctx context.Context, dir string) ([]RemoteEntry, error) {
	if !ValidTaskRoot(dir) {
		return nil, fmt.Errorf("invalid Nutstore directory path %q", dir)
	}
	dir = strings.TrimSuffix(strings.TrimPrefix(dir, "/"), "/")
	target := b.target(dir, true)
	seenPages := make(map[string]bool)
	seenEntries := make(map[string]bool)
	var entries []RemoteEntry
	for page := target; page != nil; {
		if seenPages[page.String()] {
			return nil, fmt.Errorf("Nutstore pagination loop for %q", dir)
		}
		seenPages[page.String()] = true
		items, resp, err := b.propfind(ctx, page, "1")
		if err != nil {
			if page != target && errors.Is(err, ErrNotFound) {
				// A missing continuation cannot prove that the directory was removed.
				return nil, fmt.Errorf("Nutstore pagination continuation for %q returned HTTP 404", dir)
			}
			return nil, err
		}
		if entries == nil && len(items) > 1 {
			entries = make([]RemoteEntry, 0, len(items)-1)
		}
		foundDir := false
		for _, item := range items {
			rel, err := b.responsePath(target, item.Href)
			if err != nil {
				return nil, err
			}
			entry, err := item.entry(rel)
			if err != nil {
				return nil, err
			}
			if rel == dir && entry.IsDir {
				foundDir = true
				continue
			}
			if parent, _ := splitRemoteParentBase(rel); rel == "" || parent != dir || seenEntries[rel] {
				return nil, fmt.Errorf("unexpected or repeated Nutstore entry %q under %q", rel, dir)
			}
			seenEntries[rel] = true
			entries = append(entries, entry)
		}
		if page == target && !foundDir {
			return nil, fmt.Errorf("Nutstore PROPFIND response omitted directory %q", dir)
		}
		page, err = nutstoreNextPage(resp, target)
		if err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// Match each link and its parameters, retaining commas inside URI references or quoted values.
var nutstoreLinkValue = regexp.MustCompile(`(?:^|,)\s*<([^<>]*)>\s*((?:[^",]|"(?:\\.|[^"\\])*")*)`)

func nutstoreNextPage(resp *http.Response, directory *url.URL) (*url.URL, error) {
	var next *url.URL
	for _, header := range resp.Header.Values("Link") {
		header = strings.TrimSpace(header)
		parsed := 0
		for _, link := range nutstoreLinkValue.FindAllStringSubmatch(header, -1) {
			parsed += len(link[0])
			_, params, err := mime.ParseMediaType("link" + link[2])
			if err != nil {
				return nil, fmt.Errorf("invalid Nutstore pagination Link parameters")
			}
			if !slices.Contains(strings.Fields(strings.ToLower(params["rel"])), "next") {
				continue
			}
			u, err := resp.Request.URL.Parse(link[1])
			if err != nil || next != nil || u.User != nil || u.Scheme != directory.Scheme || !rest.SameHost(u, directory) ||
				u.Fragment != "" || containsEncodedSlash(u.EscapedPath()) ||
				strings.TrimSuffix(u.Path, "/") != strings.TrimSuffix(directory.Path, "/") {
				return nil, fmt.Errorf("Nutstore pagination Link does not uniquely address the listed directory")
			}
			next = u
		}
		if parsed != len(header) {
			return nil, fmt.Errorf("invalid Nutstore pagination Link")
		}
	}
	return next, nil
}
