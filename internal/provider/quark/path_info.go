package quark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"path"
	"strings"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
)

func (c *Client) lookupPath(ctx context.Context, remotePath string) (FileItem, error) {
	if !provider.DirectorySnapshotEnabled(ctx) {
		item, err := c.lookupDirectoryPath(ctx, remotePath)
		if errors.Is(err, provider.ErrNotFound) {
			return FileItem{}, provider.ErrUnsupported
		}
		return item, err
	}
	if c.profile.Name != ProviderQuark || c.rootFID != RootFID || c.pathLookupUnavailable.Load() {
		return FileItem{}, provider.ErrUnsupported
	}
	norm := normalizePath(remotePath)
	parent, name := splitParentBase(norm)
	parentFID := c.rootFID
	if parent != "" {
		parentItem, err := c.lookupDirectoryPath(ctx, parent)
		if err != nil {
			return FileItem{}, err
		}
		parentFID = parentItem.FID
	}
	item, found, loaded := c.dirCache.getChild(parentFID, name, true)
	if !loaded {
		if _, err := c.ListDir(provider.WithoutFreshMetadata(ctx), parentFID); err != nil {
			return FileItem{}, err
		}
		item, found, loaded = c.dirCache.getChild(parentFID, name, true)
		if !loaded {
			return FileItem{}, provider.ErrUnsupported
		}
	}
	if !found {
		return FileItem{}, fmt.Errorf("%w: %s", provider.ErrNotFound, norm)
	}
	if item.IsDir() {
		return c.lookupDirectoryPath(ctx, norm)
	}
	current, err := c.lookupFileFID(ctx, item.FID)
	if err == nil && (current.PdirFID != parentFID || current.FileName != name) {
		if refreshed, refreshErr := c.refreshChild(ctx, parentFID, norm, name); refreshErr == nil && refreshed.FID != item.FID {
			item = refreshed
			current, err = c.lookupFileFID(ctx, item.FID)
		}
	}
	if err != nil || current.PdirFID != parentFID || current.FileName != name {
		c.dirCache.invalidate(parentFID)
		c.fidCache.DeletePrefix(norm)
		if err != nil && !errors.Is(err, provider.ErrNotFound) {
			return FileItem{}, err
		}
		return FileItem{}, fmt.Errorf("%w: %s", provider.ErrRemoteChanged, norm)
	}
	if current.MD5 == "" && item.MD5 != "" && current.Size == item.Size &&
		current.UpdatedAt == item.UpdatedAt && current.LUpdatedAt == item.LUpdatedAt {
		current.MD5 = item.MD5
	}
	if current.MD5 == "" && item.MD5 != "" {
		link, err := c.fetchDownloadURL(ctx, item.FID)
		if err != nil {
			return FileItem{}, err
		}
		if link.FID != current.FID || link.FileName != current.FileName || link.Size != current.Size || link.MD5 == "" {
			return FileItem{}, fmt.Errorf("quark file hash response does not match %q", norm)
		}
		current.MD5 = link.MD5
	}
	c.dirCache.upsert(parentFID, current)
	c.fidCache.Put(norm, current.FID)
	return current, nil
}

func (c *Client) refreshChild(ctx context.Context, parentFID, norm, name string) (FileItem, error) {
	c.dirCache.invalidate(parentFID)
	c.fidCache.DeletePrefix(norm)
	if _, err := c.ListDir(provider.WithoutFreshMetadata(ctx), parentFID); err != nil {
		return FileItem{}, err
	}
	item, found, loaded := c.dirCache.getChild(parentFID, name, true)
	if !loaded || !found {
		return FileItem{}, fmt.Errorf("%w: %s", provider.ErrRemoteChanged, name)
	}
	return item, nil
}

func (c *Client) lookupFileFID(ctx context.Context, fid string) (FileItem, error) {
	envelope, err := c.doJSON(ctx, http.MethodGet, "/1/clouddrive/file/info", map[string][]string{"fid": {fid}}, nil)
	if err != nil {
		return FileItem{}, err
	}
	var item struct {
		FileItem
		EntrySize *int64 `json:"size"`
	}
	if err := json.Unmarshal(envelope.Data, &item); err != nil {
		return FileItem{}, fmt.Errorf("decode quark file details: %w", err)
	}
	item.FileName = html.UnescapeString(item.FileName)
	if item.FID != fid || item.PdirFID == "" || !isSafeEntryName(item.FileName) ||
		item.EntrySize == nil || *item.EntrySize < 0 || (item.File == nil && !item.Dir) ||
		(!item.IsDir() && item.ModTime().IsZero()) {
		return FileItem{}, errors.New("invalid quark file details")
	}
	item.Size = *item.EntrySize
	return item.FileItem, nil
}

func (c *Client) lookupDirectoryPath(ctx context.Context, remotePath string) (FileItem, error) {
	if c.profile.Name != ProviderQuark || c.rootFID != RootFID || c.pathLookupUnavailable.Load() {
		return FileItem{}, provider.ErrUnsupported
	}
	norm := normalizePath(remotePath)
	parent, name := splitParentBase(norm)
	paths := []string{"/" + norm}
	if parent != "" {
		paths = append(paths, "/"+parent)
	}
	envelope, err := c.doJSON(ctx, http.MethodPost, "/1/clouddrive/file/info/path_list", nil, map[string]any{
		"file_path": paths, "namespace": "0",
	})
	if errors.Is(err, provider.ErrNotFound) {
		c.pathLookupUnavailable.Store(true)
		return FileItem{}, provider.ErrUnsupported
	}
	if err != nil {
		return FileItem{}, err
	}
	data := bytes.TrimSpace(envelope.Data)
	if len(data) == 0 || data[0] != '[' {
		return FileItem{}, errors.New("quark path lookup missing a valid result list")
	}
	var entries []struct {
		FileItem
		Path      string `json:"file_path"`
		EntrySize *int64 `json:"size"`
	}
	if err := json.Unmarshal(data, &entries); err != nil {
		return FileItem{}, fmt.Errorf("decode quark path lookup: %w", err)
	}
	byPath := make(map[string]FileItem, len(entries))
	for _, entry := range entries {
		requested := entry.Path == "/"+norm || (parent != "" && entry.Path == "/"+parent)
		entry.FileName = html.UnescapeString(entry.FileName)
		if !requested || strings.TrimSpace(entry.FID) == "" || strings.TrimSpace(entry.PdirFID) == "" ||
			!isSafeEntryName(entry.FileName) || entry.FileName != path.Base(entry.Path) ||
			entry.EntrySize == nil || *entry.EntrySize < 0 || (entry.File == nil && !entry.Dir) {
			return FileItem{}, fmt.Errorf("invalid quark path lookup entry for %q", norm)
		}
		if _, exists := byPath[entry.Path]; exists {
			return FileItem{}, fmt.Errorf("ambiguous quark path lookup for %q", entry.Path)
		}
		entry.Size = *entry.EntrySize
		if !entry.IsDir() {
			return FileItem{}, fmt.Errorf("quark directory path lookup returned a file for %q", norm)
		}
		entry.Size = 0
		byPath[entry.Path] = entry.FileItem
	}
	item, exists := byPath["/"+norm]
	parentFID := c.rootFID
	if parent != "" {
		parentItem, parentExists := byPath["/"+parent]
		if !parentExists {
			if exists {
				return FileItem{}, fmt.Errorf("quark path lookup missing parent for %q", norm)
			}
			return FileItem{}, fmt.Errorf("%w: %s", provider.ErrNotFound, norm)
		}
		if !parentItem.IsDir() {
			return FileItem{}, fmt.Errorf("quark path lookup parent is not a directory for %q", norm)
		}
		parentFID = parentItem.FID
		if previous, cached := c.fidCache.Get(parent); cached && previous != parentFID {
			c.fidCache.DeletePrefix(parent)
		}
		c.fidCache.Put(parent, parentFID)
	}
	if !exists {
		c.fidCache.DeletePrefix(norm)
		return FileItem{}, fmt.Errorf("%w: %s", provider.ErrNotFound, norm)
	}
	if item.PdirFID != parentFID || item.FileName != name {
		return FileItem{}, fmt.Errorf("quark path lookup returned a different parent or name for %q", norm)
	}
	if previous, cached := c.fidCache.Get(norm); cached && previous != item.FID {
		c.fidCache.DeletePrefix(norm)
	}
	c.fidCache.Put(norm, item.FID)
	return item, nil
}
