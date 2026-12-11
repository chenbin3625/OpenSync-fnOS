package aliyundrive

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// AliyunDrive's OpenAPI v3 batch endpoint accepts up to 100 sub-requests.
const (
	aliyunDriveBatchLimit  = 100
	aliyunDriveBatchPath   = "/adrive/v3/batch"
	aliyunDriveBatchResKey = "file"
)

var (
	_ provider.BatchDeleter = (*Client)(nil)
	_ provider.BatchMover   = (*Client)(nil)
)

// BatchDeleteLimit implements provider.BatchDeleter.
func (c *Client) BatchDeleteLimit() int { return aliyunDriveBatchLimit }

// BatchMoveLimit implements provider.BatchMover.
func (c *Client) BatchMoveLimit() int { return aliyunDriveBatchLimit }

type aliyunBatchSubRequest struct {
	ID      string            `json:"id"`
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Body    any               `json:"body"`
}

type aliyunBatchResponse struct {
	ID     string          `json:"id"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

type aliyunBatchEnvelope struct {
	Responses []aliyunBatchResponse `json:"responses"`
}

type aliyunDeleteItem struct {
	idx   int
	req   provider.BatchDeleteRequest
	entry fileEntry
}

// BatchDeleteIfUnchanged verifies each observed entry against a fresh parent
// listing, then deletes the survivors with chunked /adrive/v3/batch requests.
func (c *Client) BatchDeleteIfUnchanged(ctx context.Context, reqs []provider.BatchDeleteRequest) []error {
	errs := make([]error, len(reqs))
	if len(reqs) == 0 {
		return errs
	}
	ctx = provider.WithFreshMetadata(ctx)

	driveID, err := c.ensureDriveID(ctx)
	if err != nil {
		for i := range errs {
			errs[i] = mapError(err)
		}
		return errs
	}
	endpoint := "/file/recyclebin/trash"
	if c.removeWay == "delete" {
		endpoint = "/file/delete"
	}

	groups := make(map[string][]aliyunDeleteItem)
	parents := make(map[string]string)
	var order []string
	for i, req := range reqs {
		fid := strings.TrimSpace(req.Expected.RemoteID)
		parentID := strings.TrimSpace(req.Expected.ParentID)
		if fid == "" || parentID == "" {
			errs[i] = provider.ErrUnsupported
			continue
		}
		if err := provider.CheckBatchSourceParent(ctx, parents, cleanRelPath(req.Path), parentID, c.resolveBatchParent); err != nil {
			errs[i] = err
			continue
		}
		if _, seen := groups[parentID]; !seen {
			order = append(order, parentID)
		}
		groups[parentID] = append(groups[parentID], aliyunDeleteItem{idx: i, req: req})
	}

	for _, parentID := range order {
		items := groups[parentID]
		entries, listErr := c.listDirByIDRaw(ctx, parentID)
		if listErr != nil {
			mapped := mapError(listErr)
			for _, it := range items {
				errs[it.idx] = mapped
			}
			continue
		}
		byName := make(map[string]fileEntry, len(entries))
		for _, e := range entries {
			if _, duplicate := byName[e.Name]; duplicate {
				byName[e.Name] = fileEntry{}
				continue
			}
			byName[e.Name] = e
		}
		var submit []aliyunDeleteItem
		for _, it := range items {
			current, ok := byName[path.Base(cleanRelPath(it.req.Path))]
			if !ok {
				errs[it.idx] = provider.ErrNotFound
				continue
			}
			if !provider.MatchesRemoteVersion(it.req.Expected, current.toRemoteEntry(it.req.Path)) {
				errs[it.idx] = fmt.Errorf("%w: %q", provider.ErrRemoteChanged, it.req.Path)
				continue
			}
			if current.IsDir {
				children, childErr := c.listDirByIDRaw(ctx, current.FileID)
				if childErr != nil {
					errs[it.idx] = mapError(childErr)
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
		for _, chunk := range chunkAliyunDeletes(submit) {
			subReqs := make([]aliyunBatchSubRequest, 0, len(chunk))
			for n, it := range chunk {
				subReqs = append(subReqs, aliyunBatchSubRequest{
					ID:      fmt.Sprintf("del-%d", n),
					Method:  http.MethodPost,
					URL:     endpoint,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body: map[string]any{
						"drive_id": driveID,
						"file_id":  it.entry.FileID,
					},
				})
			}
			results, batchErr := c.runBatch(ctx, subReqs)
			if batchErr != nil {
				mapped := mapError(batchErr)
				for _, it := range chunk {
					errs[it.idx] = mapped
				}
				continue
			}
			for n, it := range chunk {
				if subErr := results[n]; subErr != nil {
					errs[it.idx] = mapError(subErr)
					continue
				}
				c.cache.invalidateSubtree(parentID, parentRelPath(it.req.Path))
			}
		}
	}
	return errs
}

type aliyunMoveItem struct {
	idx    int
	req    provider.BatchMoveRequest
	entry  fileEntry
	dstFID string
	dstRel string
}

// BatchMoveIfUnchanged verifies source versions and absent destinations from
// fresh listings, then moves each chunk sharing a destination folder with one
// batch request.
func (c *Client) BatchMoveIfUnchanged(ctx context.Context, reqs []provider.BatchMoveRequest) []provider.BatchMoveResult {
	out := make([]provider.BatchMoveResult, len(reqs))
	if len(reqs) == 0 {
		return out
	}
	ctx = provider.WithFreshMetadata(ctx)

	driveID, err := c.ensureDriveID(ctx)
	if err != nil {
		for i := range out {
			out[i].Err = mapError(err)
		}
		return out
	}

	dstFIDs := make(map[string]string)
	srcFIDs := make(map[string]string)
	items := make([]aliyunMoveItem, 0, len(reqs))
	for i, req := range reqs {
		srcParent := strings.TrimSpace(req.Expected.ParentID)
		if strings.TrimSpace(req.Expected.RemoteID) == "" || srcParent == "" {
			out[i].Err = provider.ErrUnsupported
			continue
		}
		if err := provider.CheckBatchSourceParent(ctx, srcFIDs, cleanRelPath(req.Src), srcParent, c.resolveBatchParent); err != nil {
			out[i].Err = err
			continue
		}
		dstParentRel := parentRelPath(cleanRelPath(req.Dst))
		dstFID, cached := dstFIDs[dstParentRel]
		if !cached {
			parentEntry, mkErr := c.mkdirAll(ctx, dstParentRel)
			if mkErr != nil {
				out[i].Err = mapError(mkErr)
				continue
			}
			dstFID = parentEntry.FileID
			dstFIDs[dstParentRel] = dstFID
		}
		items = append(items, aliyunMoveItem{idx: i, req: req, dstFID: dstFID, dstRel: dstParentRel})
	}

	// Verify every distinct source parent once.
	srcByParent := make(map[string][]int)
	for j, it := range items {
		parentID := strings.TrimSpace(it.req.Expected.ParentID)
		srcByParent[parentID] = append(srcByParent[parentID], j)
	}
	verified := make([]bool, len(items))
	for parentID, indexes := range srcByParent {
		entries, listErr := c.listDirByIDRaw(ctx, parentID)
		if listErr != nil {
			mapped := mapError(listErr)
			for _, j := range indexes {
				out[items[j].idx].Err = mapped
			}
			continue
		}
		byName := make(map[string]fileEntry, len(entries))
		for _, e := range entries {
			if _, duplicate := byName[e.Name]; duplicate {
				byName[e.Name] = fileEntry{}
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
			if !provider.MatchesRemoteVersion(it.req.Expected, current.toRemoteEntry(it.req.Src)) {
				out[it.idx].Err = fmt.Errorf("%w: %q", provider.ErrRemoteChanged, it.req.Src)
				continue
			}
			items[j].entry = current
			verified[j] = true
		}
	}

	dstGroups := make(map[string][]int)
	var dstOrder []string
	for j, it := range items {
		if !verified[j] {
			continue
		}
		if _, seen := dstGroups[it.dstFID]; !seen {
			dstOrder = append(dstOrder, it.dstFID)
		}
		dstGroups[it.dstFID] = append(dstGroups[it.dstFID], j)
	}
	for _, dstFID := range dstOrder {
		indexes := dstGroups[dstFID]
		dstEntries, listErr := c.listDirByIDRaw(ctx, dstFID)
		if listErr != nil {
			mapped := mapError(listErr)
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
		for _, chunk := range chunkAliyunMoves(submit) {
			subReqs := make([]aliyunBatchSubRequest, 0, len(chunk))
			for n, j := range chunk {
				subReqs = append(subReqs, aliyunBatchSubRequest{
					ID:      fmt.Sprintf("mov-%d", n),
					Method:  http.MethodPost,
					URL:     "/file/move",
					Headers: map[string]string{"Content-Type": "application/json"},
					Body: map[string]any{
						"drive_id":          driveID,
						"file_id":           items[j].entry.FileID,
						"to_parent_file_id": dstFID,
						"check_name_mode":   "refuse",
						"overwrite":         false,
					},
				})
			}
			results, batchErr := c.runBatch(ctx, subReqs)
			if batchErr != nil {
				mapped := mapError(batchErr)
				for _, j := range chunk {
					out[items[j].idx].Err = mapped
				}
				continue
			}
			for n, j := range chunk {
				it := items[j]
				if subErr := results[n]; subErr != nil {
					out[it.idx].Err = mapError(subErr)
					continue
				}
				entry := it.req.Expected
				entry.ParentID = dstFID
				entry.Name = path.Base(cleanRelPath(it.req.Dst))
				entry.RelPath = it.req.Dst
				out[it.idx].Entry = entry
				c.cache.invalidateSubtree(strings.TrimSpace(it.req.Expected.ParentID), parentRelPath(it.req.Src))
				c.cache.invalidateSubtree(dstFID, it.dstRel)
			}
		}
	}
	return out
}

// runBatch submits sub-requests to /adrive/v3/batch and returns one error per
// request in order. A transport-level failure is returned for the whole call.
func (c *Client) runBatch(ctx context.Context, subReqs []aliyunBatchSubRequest) ([]error, error) {
	if len(subReqs) == 0 {
		return nil, nil
	}
	var resp aliyunBatchEnvelope
	if err := c.doAPI(ctx, http.MethodPost, aliyunDriveBatchPath, map[string]any{
		"requests": subReqs,
		"resource": aliyunDriveBatchResKey,
	}, &resp); err != nil {
		return nil, err
	}
	errs := make([]error, len(subReqs))
	for i := range errs {
		errs[i] = fmt.Errorf("aliyundrive batch response missing sub-request %d", i)
	}
	index := make(map[string]int, len(subReqs))
	for i, sub := range subReqs {
		index[sub.ID] = i
	}
	for _, sub := range resp.Responses {
		i, ok := index[sub.ID]
		if !ok {
			continue
		}
		if sub.Status >= 200 && sub.Status < 300 {
			errs[i] = nil
			continue
		}
		code, message := parseBatchErrorBody(sub.Body)
		errs[i] = &APIError{
			HTTPStatus: sub.Status,
			Code:       code,
			Message:    message,
			Endpoint:   aliyunDriveBatchPath,
		}
	}
	return errs, nil
}

// parseBatchErrorBody accepts both the documented string-encoded body and an
// object body, returning the provider error code and message.
func parseBatchErrorBody(raw json.RawMessage) (string, string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", ""
	}
	if strings.HasPrefix(trimmed, `"`) {
		var decoded string
		if err := json.Unmarshal(raw, &decoded); err == nil {
			trimmed = decoded
		}
	}
	var payload apiErrResp
	if err := json.Unmarshal([]byte(trimmed), &payload); err == nil {
		code := strings.TrimSpace(payload.Code)
		message := strings.TrimSpace(payload.Message)
		if code == "" {
			code = strings.TrimSpace(payload.Error)
		}
		if message == "" {
			message = strings.TrimSpace(payload.ErrorDescription)
		}
		if code != "" || message != "" {
			return code, message
		}
	}
	return "", trimmed
}

func chunkAliyunDeletes(items []aliyunDeleteItem) [][]aliyunDeleteItem {
	var out [][]aliyunDeleteItem
	for len(items) > 0 {
		n := min(aliyunDriveBatchLimit, len(items))
		out = append(out, items[:n])
		items = items[n:]
	}
	return out
}

func chunkAliyunMoves(items []int) [][]int {
	var out [][]int
	for len(items) > 0 {
		n := min(aliyunDriveBatchLimit, len(items))
		out = append(out, items[:n])
		items = items[n:]
	}
	return out
}
