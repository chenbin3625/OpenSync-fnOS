package quark

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Quark's /file/delete and /file/move endpoints take a filelist array. Keep
// chunks bounded so one rejected item only invalidates a small submission.
const quarkBatchLimit = 100

var (
	_ provider.BatchDeleter = (*Client)(nil)
	_ provider.BatchMover   = (*Client)(nil)
)

// BatchDeleteLimit implements provider.BatchDeleter.
func (c *Client) BatchDeleteLimit() int { return quarkBatchLimit }

// BatchMoveLimit implements provider.BatchMover.
func (c *Client) BatchMoveLimit() int { return quarkBatchLimit }

// BatchDeleteIfUnchanged verifies each observed entry against a fresh parent
// listing, then deletes the survivors with chunked multi-FID requests.
func (c *Client) BatchDeleteIfUnchanged(ctx context.Context, reqs []provider.BatchDeleteRequest) []error {
	errs := make([]error, len(reqs))
	if len(reqs) == 0 {
		return errs
	}
	ctx = provider.WithFreshMetadata(ctx)

	groups := make(map[string][]int)
	parents := make(map[string]string)
	var order []string
	for i, req := range reqs {
		parentFID := strings.TrimSpace(req.Expected.ParentID)
		fid := strings.TrimSpace(req.Expected.RemoteID)
		if parentFID == "" || fid == "" {
			errs[i] = provider.ErrUnsupported
			continue
		}
		if err := provider.CheckBatchSourceParent(ctx, parents, normalizePath(req.Path), parentFID, c.ResolvePath); err != nil {
			errs[i] = err
			continue
		}
		if _, seen := groups[parentFID]; !seen {
			order = append(order, parentFID)
		}
		groups[parentFID] = append(groups[parentFID], i)
	}

	for _, parentFID := range order {
		indexes := groups[parentFID]
		items, err := c.ListDir(ctx, parentFID)
		if err != nil {
			mapped := err
			for _, idx := range indexes {
				errs[idx] = mapped
			}
			continue
		}
		byName := make(map[string]FileItem, len(items))
		for _, item := range items {
			if _, duplicate := byName[item.FileName]; duplicate {
				byName[item.FileName] = FileItem{}
				continue
			}
			byName[item.FileName] = item
		}
		var submit []string
		submitIdx := make(map[string]int)
		for _, idx := range indexes {
			req := reqs[idx]
			current, ok := byName[path.Base(normalizePath(req.Path))]
			if !ok {
				errs[idx] = provider.ErrNotFound
				continue
			}
			if !provider.MatchesRemoteVersion(req.Expected, itemToRemoteEntry(current, parentFID, req.Path)) {
				errs[idx] = fmt.Errorf("%w: %q", provider.ErrRemoteChanged, req.Path)
				continue
			}
			if current.IsDir() {
				children, listErr := c.ListDir(ctx, current.FID)
				if listErr != nil {
					errs[idx] = listErr
					continue
				}
				if len(children) != 0 {
					errs[idx] = fmt.Errorf("%w: directory %q is no longer empty", provider.ErrRemoteChanged, req.Path)
					continue
				}
			}
			submit = append(submit, current.FID)
			submitIdx[current.FID] = idx
		}
		for _, chunk := range chunkQuarkFIDs(submit) {
			if deleteErr := c.DeleteFIDs(ctx, chunk); deleteErr != nil {
				mapped := deleteErr
				for _, fid := range chunk {
					errs[submitIdx[fid]] = mapped
				}
			}
		}
	}
	return errs
}

// BatchMoveIfUnchanged validates source versions and absent destinations from
// fresh listings, then moves each chunk of entries sharing a destination
// directory with one multi-FID request.
func (c *Client) BatchMoveIfUnchanged(ctx context.Context, reqs []provider.BatchMoveRequest) []provider.BatchMoveResult {
	out := make([]provider.BatchMoveResult, len(reqs))
	if len(reqs) == 0 {
		return out
	}
	ctx = provider.WithFreshMetadata(ctx)

	type groupKey struct{ srcParent, dstParent string }
	groups := make(map[groupKey][]int)
	var order []groupKey
	dstFIDs := make(map[string]string)
	srcFIDs := make(map[string]string)

	for i, req := range reqs {
		src := normalizePath(req.Src)
		dst := normalizePath(req.Dst)
		if strings.TrimSpace(req.Expected.RemoteID) == "" || src == "" || dst == "" {
			out[i].Err = provider.ErrUnsupported
			continue
		}
		dstParent, _ := splitParentBase(dst)
		srcParentFID := strings.TrimSpace(req.Expected.ParentID)
		if srcParentFID == "" {
			out[i].Err = provider.ErrUnsupported
			continue
		}
		if err := provider.CheckBatchSourceParent(ctx, srcFIDs, src, srcParentFID, c.ResolvePath); err != nil {
			out[i].Err = err
			continue
		}
		dstParentFID, cached := dstFIDs[dstParent]
		if !cached {
			fid, err := c.ResolvePath(ctx, dstParent)
			if err != nil {
				out[i].Err = err
				continue
			}
			dstParentFID = fid
			dstFIDs[dstParent] = fid
		}
		k := groupKey{srcParent: srcParentFID, dstParent: dstParentFID}
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], i)
	}

	for _, k := range order {
		indexes := groups[k]
		srcItems, err := c.ListDir(ctx, k.srcParent)
		if err != nil {
			mapped := err
			for _, idx := range indexes {
				out[idx].Err = mapped
			}
			continue
		}
		srcByName := make(map[string]FileItem, len(srcItems))
		for _, item := range srcItems {
			if _, duplicate := srcByName[item.FileName]; duplicate {
				srcByName[item.FileName] = FileItem{}
				continue
			}
			srcByName[item.FileName] = item
		}
		var dstNames map[string]struct{}
		if k.dstParent == k.srcParent {
			dstNames = quarkNameSet(srcItems)
		} else {
			dstItems, listErr := c.ListDir(ctx, k.dstParent)
			if listErr != nil {
				mapped := listErr
				for _, idx := range indexes {
					out[idx].Err = mapped
				}
				continue
			}
			dstNames = quarkNameSet(dstItems)
		}

		var submit []string
		submitIdx := make(map[string]int)
		for _, idx := range indexes {
			req := reqs[idx]
			current, ok := srcByName[path.Base(normalizePath(req.Src))]
			if !ok {
				out[idx].Err = provider.ErrNotFound
				continue
			}
			if !provider.MatchesRemoteVersion(req.Expected, itemToRemoteEntry(current, k.srcParent, req.Src)) {
				out[idx].Err = fmt.Errorf("%w: %q", provider.ErrRemoteChanged, req.Src)
				continue
			}
			name := path.Base(normalizePath(req.Dst))
			if _, occupied := dstNames[name]; occupied {
				out[idx].Err = fmt.Errorf("%w: destination %q is no longer free", provider.ErrRemoteChanged, req.Dst)
				continue
			}
			submit = append(submit, current.FID)
			submitIdx[current.FID] = idx
			dstNames[name] = struct{}{}
		}
		for _, chunk := range chunkQuarkFIDs(submit) {
			if moveErr := c.MoveFIDs(ctx, chunk, k.dstParent); moveErr != nil {
				mapped := moveErr
				for _, fid := range chunk {
					out[submitIdx[fid]].Err = mapped
				}
				continue
			}
			for _, fid := range chunk {
				idx := submitIdx[fid]
				entry := reqs[idx].Expected
				entry.ParentID = k.dstParent
				entry.Name = path.Base(normalizePath(reqs[idx].Dst))
				entry.RelPath = reqs[idx].Dst
				out[idx].Entry = entry
				c.fidCache.DeletePrefix(reqs[idx].Src)
				c.fidCache.DeletePrefix(reqs[idx].Dst)
			}
		}
	}
	return out
}

func chunkQuarkFIDs(fids []string) [][]string {
	var out [][]string
	for len(fids) > 0 {
		n := min(quarkBatchLimit, len(fids))
		out = append(out, fids[:n])
		fids = fids[n:]
	}
	return out
}

func quarkNameSet(items []FileItem) map[string]struct{} {
	out := make(map[string]struct{}, len(items))
	for _, item := range items {
		out[item.FileName] = struct{}{}
	}
	return out
}
