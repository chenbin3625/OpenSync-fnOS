package quark

import (
	"context"
	"errors"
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

	type validatedMove struct {
		idx int
		fid string
	}
	dstGroups := make(map[string][]validatedMove)
	var dstOrder []string
	dstFIDs := make(map[string]string)
	srcFIDs := make(map[string]string)
	srcListings := make(map[string]map[string]FileItem)
	srcListErr := make(map[string]error)
	dstNamesByFID := make(map[string]map[string]struct{})
	dstListErr := make(map[string]error)

	loadSrcByName := func(parentFID string) (map[string]FileItem, error) {
		if err, failed := srcListErr[parentFID]; failed {
			return nil, err
		}
		if byName, ok := srcListings[parentFID]; ok {
			return byName, nil
		}
		items, err := c.ListDir(ctx, parentFID)
		if err != nil {
			srcListErr[parentFID] = err
			return nil, err
		}
		byName := make(map[string]FileItem, len(items))
		for _, item := range items {
			if _, duplicate := byName[item.FileName]; duplicate {
				byName[item.FileName] = FileItem{}
				continue
			}
			byName[item.FileName] = item
		}
		srcListings[parentFID] = byName
		return byName, nil
	}

	loadDstNames := func(dstParentFID string) (map[string]struct{}, error) {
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
		items, err := c.ListDir(ctx, dstParentFID)
		if err != nil {
			dstListErr[dstParentFID] = err
			return nil, err
		}
		names := quarkNameSet(items)
		dstNamesByFID[dstParentFID] = names
		return names, nil
	}

	for i, req := range reqs {
		src := normalizePath(req.Src)
		dst := normalizePath(req.Dst)
		if !provider.IsBatchableMove(src, dst) {
			out[i].Err = provider.ErrUnsupported
			continue
		}
		srcParentFID := strings.TrimSpace(req.Expected.ParentID)
		if strings.TrimSpace(req.Expected.RemoteID) == "" || srcParentFID == "" {
			out[i].Err = provider.ErrUnsupported
			continue
		}
		if err := provider.CheckBatchSourceParent(ctx, srcFIDs, src, srcParentFID, c.ResolvePath); err != nil {
			out[i].Err = err
			continue
		}
		dstParent, dstName := splitParentBase(dst)
		dstParentFID, cached := dstFIDs[dstParent]
		if !cached {
			fid, err := c.ResolvePath(ctx, dstParent)
			if errors.Is(err, provider.ErrNotFound) {
				created, mkErr := c.Mkdir(ctx, dstParent)
				if mkErr != nil {
					out[i].Err = mkErr
					continue
				}
				fid = created.RemoteID
				err = nil
			}
			if err != nil {
				out[i].Err = err
				continue
			}
			dstParentFID = fid
			dstFIDs[dstParent] = fid
		}

		srcByName, err := loadSrcByName(srcParentFID)
		if err != nil {
			out[i].Err = err
			continue
		}
		current, ok := srcByName[path.Base(src)]
		if !ok {
			out[i].Err = provider.ErrNotFound
			continue
		}
		if !provider.MatchesRemoteVersion(req.Expected, itemToRemoteEntry(current, srcParentFID, req.Src)) {
			out[i].Err = fmt.Errorf("%w: %q", provider.ErrRemoteChanged, req.Src)
			continue
		}
		dstNames, err := loadDstNames(dstParentFID)
		if err != nil {
			out[i].Err = err
			continue
		}
		if _, occupied := dstNames[dstName]; occupied {
			out[i].Err = fmt.Errorf("%w: destination %q is no longer free", provider.ErrRemoteChanged, req.Dst)
			continue
		}
		dstNames[dstName] = struct{}{}
		if _, seen := dstGroups[dstParentFID]; !seen {
			dstOrder = append(dstOrder, dstParentFID)
		}
		dstGroups[dstParentFID] = append(dstGroups[dstParentFID], validatedMove{idx: i, fid: current.FID})
	}

	for _, dstParentFID := range dstOrder {
		items := dstGroups[dstParentFID]
		fids := make([]string, len(items))
		submitIdx := make(map[string]int, len(items))
		for i, it := range items {
			fids[i] = it.fid
			submitIdx[it.fid] = it.idx
		}
		for _, chunk := range chunkQuarkFIDs(fids) {
			if moveErr := c.MoveFIDs(ctx, chunk, dstParentFID); moveErr != nil {
				for _, fid := range chunk {
					out[submitIdx[fid]].Err = moveErr
				}
				continue
			}
			for _, fid := range chunk {
				idx := submitIdx[fid]
				entry := reqs[idx].Expected
				entry.ParentID = dstParentFID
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
