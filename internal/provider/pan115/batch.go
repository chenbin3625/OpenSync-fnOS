package pan115

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// 115's /open/ufile/delete and /open/ufile/move take a comma-separated
// file_ids list plus one parent/to_cid, so batches are grouped by parent.
const pan115BatchLimit = 100

var (
	_ provider.BatchDeleter = (*Client)(nil)
	_ provider.BatchMover   = (*Client)(nil)
)

// BatchDeleteLimit implements provider.BatchDeleter.
func (c *Client) BatchDeleteLimit() int { return pan115BatchLimit }

// BatchMoveLimit implements provider.BatchMover.
func (c *Client) BatchMoveLimit() int { return pan115BatchLimit }

type pan115DeleteItem struct {
	idx   int
	req   provider.BatchDeleteRequest
	entry Entry
}

// BatchDeleteIfUnchanged verifies each observed entry against a fresh parent
// listing, then deletes the survivors with chunked multi-ID requests.
func (c *Client) BatchDeleteIfUnchanged(ctx context.Context, reqs []provider.BatchDeleteRequest) []error {
	errs := make([]error, len(reqs))
	if len(reqs) == 0 {
		return errs
	}
	ctx = provider.WithFreshMetadata(ctx)

	groups := make(map[string][]pan115DeleteItem)
	parents := make(map[string]string)
	var order []string
	for i, req := range reqs {
		fid := strings.TrimSpace(req.Expected.RemoteID)
		parentFID := strings.TrimSpace(req.Expected.ParentID)
		if fid == "" || parentFID == "" {
			errs[i] = provider.ErrUnsupported
			continue
		}
		if err := provider.CheckBatchSourceParent(ctx, parents, cleanRelPath(req.Path), parentFID, c.resolveBatchParent); err != nil {
			errs[i] = err
			continue
		}
		if _, seen := groups[parentFID]; !seen {
			order = append(order, parentFID)
		}
		groups[parentFID] = append(groups[parentFID], pan115DeleteItem{idx: i, req: req})
	}

	for _, parentFID := range order {
		items := groups[parentFID]
		entries, err := c.listDirRaw(ctx, parentFID)
		if err != nil {
			mapped := mapError(err)
			for _, it := range items {
				errs[it.idx] = mapped
			}
			continue
		}
		byName := make(map[string]Entry, len(entries))
		for _, e := range entries {
			if _, duplicate := byName[e.Name]; duplicate {
				byName[e.Name] = Entry{}
				continue
			}
			byName[e.Name] = e
		}
		var submit []pan115DeleteItem
		for _, it := range items {
			current, ok := byName[path.Base(cleanRelPath(it.req.Path))]
			if !ok {
				errs[it.idx] = provider.ErrNotFound
				continue
			}
			if !provider.MatchesRemoteVersion(it.req.Expected, entryToRemoteEntry(current, it.req.Path)) {
				errs[it.idx] = fmt.Errorf("%w: %q", provider.ErrRemoteChanged, it.req.Path)
				continue
			}
			if current.IsDir {
				children, listErr := c.listDirRaw(ctx, current.FID)
				if listErr != nil {
					errs[it.idx] = mapError(listErr)
					continue
				}
				if len(children) != 0 {
					errs[it.idx] = fmt.Errorf("%w: directory %q is no longer empty", provider.ErrRemoteChanged, it.req.Path)
					continue
				}
			}
			it.entry = current
			submit = append(submit, it)
		}
		for _, chunk := range chunkPan115Deletes(submit) {
			ids := make([]string, 0, len(chunk))
			for _, it := range chunk {
				ids = append(ids, it.entry.FID)
			}
			if deleteErr := c.apiDeleteFiles(ctx, strings.Join(ids, ","), parentFID); deleteErr != nil {
				mapped := mapError(deleteErr)
				for _, it := range chunk {
					errs[it.idx] = mapped
				}
				continue
			}
			targets := make([]string, 0, len(chunk))
			for _, it := range chunk {
				targets = append(targets, cleanRelPath(it.req.Path))
			}
			c.cache.invalidateSubtrees(parentFID, targets)
		}
	}
	return errs
}

type pan115MoveItem struct {
	idx   int
	req   provider.BatchMoveRequest
	entry Entry
}

// BatchMoveIfUnchanged verifies source versions and absent destinations from
// fresh listings, then moves each chunk sharing a destination directory with
// one multi-ID request.
func (c *Client) BatchMoveIfUnchanged(ctx context.Context, reqs []provider.BatchMoveRequest) []provider.BatchMoveResult {
	out := make([]provider.BatchMoveResult, len(reqs))
	if len(reqs) == 0 {
		return out
	}
	ctx = provider.WithFreshMetadata(ctx)

	dstFIDs := make(map[string]string)
	srcFIDs := make(map[string]string)
	items := make([]pan115MoveItem, 0, len(reqs))
	for i, req := range reqs {
		cleanSrc := cleanRelPath(req.Src)
		cleanDst := cleanRelPath(req.Dst)
		if !provider.IsBatchableMove(cleanSrc, cleanDst) {
			out[i].Err = provider.ErrUnsupported
			continue
		}
		srcParent := strings.TrimSpace(req.Expected.ParentID)
		if strings.TrimSpace(req.Expected.RemoteID) == "" || srcParent == "" {
			out[i].Err = provider.ErrUnsupported
			continue
		}
		if err := provider.CheckBatchSourceParent(ctx, srcFIDs, cleanSrc, srcParent, c.resolveBatchParent); err != nil {
			out[i].Err = err
			continue
		}
		dstParentRel := parentRelPath(cleanDst)
		if _, cached := dstFIDs[dstParentRel]; !cached {
			fid, err := c.mkdirAll(ctx, dstParentRel)
			if err != nil {
				out[i].Err = mapError(err)
				continue
			}
			dstFIDs[dstParentRel] = fid
		}
		items = append(items, pan115MoveItem{idx: i, req: req})
	}

	// Verify every distinct source parent once.
	srcByParent := make(map[string][]int)
	for j, it := range items {
		parentFID := strings.TrimSpace(it.req.Expected.ParentID)
		srcByParent[parentFID] = append(srcByParent[parentFID], j)
	}
	verified := make([]bool, len(items))
	for parentFID, indexes := range srcByParent {
		entries, err := c.listDirRaw(ctx, parentFID)
		if err != nil {
			mapped := mapError(err)
			for _, j := range indexes {
				out[items[j].idx].Err = mapped
			}
			continue
		}
		byName := make(map[string]Entry, len(entries))
		for _, e := range entries {
			if _, duplicate := byName[e.Name]; duplicate {
				byName[e.Name] = Entry{}
				continue
			}
			byName[e.Name] = e
		}
		for _, j := range indexes {
			it := items[j]
			current, ok := byName[path.Base(cleanRelPath(it.req.Src))]
			if !ok {
				out[it.idx].Err = provider.ErrNotFound
				continue
			}
			if !provider.MatchesRemoteVersion(it.req.Expected, entryToRemoteEntry(current, it.req.Src)) {
				out[it.idx].Err = fmt.Errorf("%w: %q", provider.ErrRemoteChanged, it.req.Src)
				continue
			}
			items[j].entry = current
			verified[j] = true
		}
	}

	// Submit the verified moves grouped by destination directory.
	dstGroups := make(map[string][]int)
	var dstOrder []string
	for j, it := range items {
		if !verified[j] {
			continue
		}
		dstParentRel := parentRelPath(cleanRelPath(it.req.Dst))
		dstParentFID := dstFIDs[dstParentRel]
		if _, seen := dstGroups[dstParentFID]; !seen {
			dstOrder = append(dstOrder, dstParentFID)
		}
		dstGroups[dstParentFID] = append(dstGroups[dstParentFID], j)
	}
	for _, dstParentFID := range dstOrder {
		indexes := dstGroups[dstParentFID]
		dstEntries, err := c.listDirRaw(ctx, dstParentFID)
		if err != nil {
			mapped := mapError(err)
			for _, j := range indexes {
				out[items[j].idx].Err = mapped
			}
			continue
		}
		occupied := make(map[string]struct{}, len(dstEntries))
		for _, e := range dstEntries {
			occupied[e.Name] = struct{}{}
		}
		var submit []int
		for _, j := range indexes {
			it := items[j]
			name := path.Base(cleanRelPath(it.req.Dst))
			if _, clash := occupied[name]; clash {
				out[it.idx].Err = fmt.Errorf("%w: destination %q is no longer free", provider.ErrRemoteChanged, it.req.Dst)
				continue
			}
			submit = append(submit, j)
			occupied[name] = struct{}{}
		}
		for _, chunk := range chunkPan115Moves(submit) {
			ids := make([]string, 0, len(chunk))
			for _, j := range chunk {
				ids = append(ids, items[j].entry.FID)
			}
			if moveErr := c.apiMoveFiles(ctx, strings.Join(ids, ","), dstParentFID); moveErr != nil {
				mapped := mapError(moveErr)
				for _, j := range chunk {
					out[items[j].idx].Err = mapped
				}
				continue
			}
			srcTargetsByParent := make(map[string][]string)
			dstTargets := make([]string, 0, len(chunk))
			for _, j := range chunk {
				it := items[j]
				entry := it.req.Expected
				entry.ParentID = dstParentFID
				entry.Name = path.Base(cleanRelPath(it.req.Dst))
				entry.RelPath = it.req.Dst
				out[it.idx].Entry = entry
				srcParent := strings.TrimSpace(it.req.Expected.ParentID)
				srcTargetsByParent[srcParent] = append(srcTargetsByParent[srcParent], cleanRelPath(it.req.Src))
				dstTargets = append(dstTargets, cleanRelPath(it.req.Dst))
			}
			for srcParent, targets := range srcTargetsByParent {
				c.cache.invalidateSubtrees(srcParent, targets)
			}
			c.cache.invalidateSubtrees(dstParentFID, dstTargets)
		}
	}
	return out
}

func chunkPan115Deletes(items []pan115DeleteItem) [][]pan115DeleteItem {
	var out [][]pan115DeleteItem
	for len(items) > 0 {
		n := min(pan115BatchLimit, len(items))
		out = append(out, items[:n])
		items = items[n:]
	}
	return out
}

func chunkPan115Moves(items []int) [][]int {
	var out [][]int
	for len(items) > 0 {
		n := min(pan115BatchLimit, len(items))
		out = append(out, items[:n])
		items = items[n:]
	}
	return out
}
