package pan123

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Pan123 batch endpoints accept a file ID list in one request; keep chunks well
// below the server's payload limit so a single bad item cannot poison a huge
// submission.
const pan123BatchLimit = 100

var (
	_ provider.BatchDeleter = (*Client)(nil)
	_ provider.BatchMover   = (*Client)(nil)
)

// BatchDeleteLimit implements provider.BatchDeleter.
func (c *Client) BatchDeleteLimit() int { return pan123BatchLimit }

// BatchMoveLimit implements provider.BatchMover.
func (c *Client) BatchMoveLimit() int { return pan123BatchLimit }

type pan123BatchItem struct {
	idx   int
	req   provider.BatchDeleteRequest
	entry Entry
}

// BatchDeleteIfUnchanged verifies each observed entry against a fresh parent
// listing, then trashes the survivors through chunked multi-ID requests.
func (c *Client) BatchDeleteIfUnchanged(ctx context.Context, reqs []provider.BatchDeleteRequest) []error {
	errs := make([]error, len(reqs))
	if len(reqs) == 0 {
		return errs
	}
	ctx = provider.WithFreshMetadata(ctx)

	groups := make(map[int64][]pan123BatchItem)
	parents := make(map[string]string)
	var order []int64
	for i, req := range reqs {
		if _, ok := parseBatchFID(req.Expected.RemoteID); !ok {
			errs[i] = provider.ErrUnsupported
			continue
		}
		parentFID, parseErr := strconv.ParseInt(strings.TrimSpace(req.Expected.ParentID), 10, 64)
		if parseErr != nil || parentFID < 0 {
			errs[i] = provider.ErrUnsupported
			continue
		}
		if err := provider.CheckBatchSourceParent(ctx, parents, cleanRelPath(req.Path), strconv.FormatInt(parentFID, 10), c.resolveBatchParent); err != nil {
			errs[i] = err
			continue
		}
		if _, seen := groups[parentFID]; !seen {
			order = append(order, parentFID)
		}
		groups[parentFID] = append(groups[parentFID], pan123BatchItem{idx: i, req: req})
	}

	for _, parentFID := range order {
		items := groups[parentFID]
		entries, err := c.backend.ListDir(ctx, parentFID)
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
		var submit []pan123BatchItem
		for _, it := range items {
			current, ok := byName[path.Base(cleanRelPath(it.req.Path))]
			if !ok {
				// Already gone; the executor treats ErrNotFound as success.
				errs[it.idx] = provider.ErrNotFound
				continue
			}
			if !provider.MatchesRemoteVersion(it.req.Expected, entryToRemoteEntry(current, it.req.Path)) {
				errs[it.idx] = fmt.Errorf("%w: %q", provider.ErrRemoteChanged, it.req.Path)
				continue
			}
			if current.IsDir {
				children, listErr := c.backend.ListDir(ctx, current.FID)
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
		for _, chunk := range chunkBatchItems(submit) {
			batchEntries := make([]Entry, 0, len(chunk))
			for _, it := range chunk {
				batchEntries = append(batchEntries, it.entry)
			}
			if deleteErr := c.backend.DeleteMany(ctx, batchEntries); deleteErr != nil {
				mapped := mapError(deleteErr)
				for _, it := range chunk {
					errs[it.idx] = mapped
				}
				continue
			}
			targets := make([]string, 0, len(chunk))
			for _, it := range chunk {
				targets = append(targets, cleanRelPath(it.req.Path))
				c.invalidateDownloadCache(it.entry.FID)
			}
			c.cache.invalidateSubtrees(parentFID, targets)
		}
	}
	return errs
}

type pan123MoveItem struct {
	idx int
	req provider.BatchMoveRequest
	src Entry
}

// BatchMoveIfUnchanged validates source versions and absent destinations from
// fresh listings, then moves each chunk of entries sharing a destination
// directory with one multi-ID request.
func (c *Client) BatchMoveIfUnchanged(ctx context.Context, reqs []provider.BatchMoveRequest) []provider.BatchMoveResult {
	out := make([]provider.BatchMoveResult, len(reqs))
	if len(reqs) == 0 {
		return out
	}
	ctx = provider.WithFreshMetadata(ctx)

	dstGroups := make(map[int64][]pan123MoveItem)
	var dstOrder []int64
	dstFIDs := make(map[string]int64)
	srcFIDs := make(map[string]string)
	srcListings := make(map[int64]map[string]Entry)
	srcListErr := make(map[int64]error)
	dstNamesByFID := make(map[int64]map[string]struct{})
	dstListErr := make(map[int64]error)

	loadSrcByName := func(parentFID int64) (map[string]Entry, error) {
		if err, failed := srcListErr[parentFID]; failed {
			return nil, err
		}
		if byName, ok := srcListings[parentFID]; ok {
			return byName, nil
		}
		entries, err := c.backend.ListDir(ctx, parentFID)
		if err != nil {
			mapped := mapError(err)
			srcListErr[parentFID] = mapped
			return nil, mapped
		}
		byName := make(map[string]Entry, len(entries))
		for _, e := range entries {
			if _, duplicate := byName[e.Name]; duplicate {
				byName[e.Name] = Entry{}
				continue
			}
			byName[e.Name] = e
		}
		srcListings[parentFID] = byName
		return byName, nil
	}

	loadDstNames := func(dstParentFID int64) (map[string]struct{}, error) {
		if err, failed := dstListErr[dstParentFID]; failed {
			return nil, err
		}
		if names, ok := dstNamesByFID[dstParentFID]; ok {
			return names, nil
		}
		if byName, ok := srcListings[dstParentFID]; ok {
			names := make(map[string]struct{}, len(byName))
			for name := range byName {
				names[name] = struct{}{}
			}
			dstNamesByFID[dstParentFID] = names
			return names, nil
		}
		entries, err := c.backend.ListDir(ctx, dstParentFID)
		if err != nil {
			mapped := mapError(err)
			dstListErr[dstParentFID] = mapped
			return nil, mapped
		}
		names := entryNameSet(entries)
		dstNamesByFID[dstParentFID] = names
		return names, nil
	}

	for i, req := range reqs {
		cleanSrc := cleanRelPath(req.Src)
		cleanDst := cleanRelPath(req.Dst)
		if !provider.IsBatchableMove(cleanSrc, cleanDst) {
			out[i].Err = provider.ErrUnsupported
			continue
		}
		if _, ok := parseBatchFID(req.Expected.RemoteID); !ok {
			out[i].Err = provider.ErrUnsupported
			continue
		}
		srcParentFID, parseErr := strconv.ParseInt(strings.TrimSpace(req.Expected.ParentID), 10, 64)
		if parseErr != nil || srcParentFID < 0 {
			out[i].Err = provider.ErrUnsupported
			continue
		}
		if err := provider.CheckBatchSourceParent(ctx, srcFIDs, cleanSrc, strconv.FormatInt(srcParentFID, 10), c.resolveBatchParent); err != nil {
			out[i].Err = err
			continue
		}
		dstParentRel := parentRelPath(cleanDst)
		dstParentFID, cached := dstFIDs[dstParentRel]
		if !cached {
			fid, err := c.MkdirAll(ctx, dstParentRel)
			if err != nil {
				out[i].Err = mapError(err)
				continue
			}
			dstParentFID = fid
			dstFIDs[dstParentRel] = fid
		}
		srcByName, err := loadSrcByName(srcParentFID)
		if err != nil {
			out[i].Err = err
			continue
		}
		current, ok := srcByName[path.Base(cleanSrc)]
		if !ok {
			out[i].Err = provider.ErrNotFound
			continue
		}
		if !provider.MatchesRemoteVersion(req.Expected, entryToRemoteEntry(current, req.Src)) {
			out[i].Err = fmt.Errorf("%w: %q", provider.ErrRemoteChanged, req.Src)
			continue
		}
		dstNames, err := loadDstNames(dstParentFID)
		if err != nil {
			out[i].Err = err
			continue
		}
		name := path.Base(cleanDst)
		if _, occupied := dstNames[name]; occupied {
			out[i].Err = fmt.Errorf("%w: destination %q is no longer free", provider.ErrRemoteChanged, req.Dst)
			continue
		}
		dstNames[name] = struct{}{}
		if _, seen := dstGroups[dstParentFID]; !seen {
			dstOrder = append(dstOrder, dstParentFID)
		}
		dstGroups[dstParentFID] = append(dstGroups[dstParentFID], pan123MoveItem{idx: i, req: req, src: current})
	}

	for _, dstParentFID := range dstOrder {
		items := dstGroups[dstParentFID]
		for _, chunk := range chunkBatchMoves(items) {
			batchEntries := make([]Entry, 0, len(chunk))
			for _, it := range chunk {
				batchEntries = append(batchEntries, it.src)
			}
			if moveErr := c.backend.MoveMany(ctx, batchEntries, dstParentFID); moveErr != nil {
				mapped := mapError(moveErr)
				for _, it := range chunk {
					out[it.idx].Err = mapped
				}
				continue
			}
			srcTargetsByParent := make(map[int64][]string)
			dstTargets := make([]string, 0, len(chunk))
			for _, it := range chunk {
				entry := it.req.Expected
				entry.ParentID = strconv.FormatInt(dstParentFID, 10)
				entry.Name = path.Base(cleanRelPath(it.req.Dst))
				entry.RelPath = it.req.Dst
				out[it.idx].Entry = entry
				srcParentFID, _ := strconv.ParseInt(strings.TrimSpace(it.req.Expected.ParentID), 10, 64)
				srcTargetsByParent[srcParentFID] = append(srcTargetsByParent[srcParentFID], cleanRelPath(it.req.Src))
				dstTargets = append(dstTargets, cleanRelPath(it.req.Dst))
				c.invalidateDownloadCache(it.src.FID)
			}
			for srcParentFID, targets := range srcTargetsByParent {
				c.cache.invalidateSubtrees(srcParentFID, targets)
			}
			c.cache.invalidateSubtrees(dstParentFID, dstTargets)
		}
	}
	return out
}

func (c *Client) resolveBatchParent(ctx context.Context, rel string) (string, error) {
	entry, err := c.StatEntry(ctx, rel)
	if err != nil {
		return "", mapError(err)
	}
	if !entry.IsDir {
		return "", provider.ErrNotFound
	}
	return strconv.FormatInt(entry.FID, 10), nil
}

func parseBatchFID(raw string) (int64, bool) {
	fid, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return fid, err == nil && fid > 0
}

func entryNameSet(entries []Entry) map[string]struct{} {
	out := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		out[e.Name] = struct{}{}
	}
	return out
}

func chunkBatchItems(items []pan123BatchItem) [][]pan123BatchItem {
	var out [][]pan123BatchItem
	for len(items) > 0 {
		n := min(pan123BatchLimit, len(items))
		out = append(out, items[:n])
		items = items[n:]
	}
	return out
}

func chunkBatchMoves(items []pan123MoveItem) [][]pan123MoveItem {
	var out [][]pan123MoveItem
	for len(items) > 0 {
		n := min(pan123BatchLimit, len(items))
		out = append(out, items[:n])
		items = items[n:]
	}
	return out
}
