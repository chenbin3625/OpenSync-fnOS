package provider

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
)

// BatchDeleteRequest asks a backend to delete Path only while it still matches
// Expected (the version captured by the caller's listing). Directories are only
// removed when empty, mirroring DeleteIfUnchanged.
type BatchDeleteRequest struct {
	Path     string
	Expected RemoteEntry
}

// BatchMoveRequest asks a backend to move Src to Dst only while Src still
// matches Expected and Dst is absent, mirroring CheckRemoteVersion on both ends.
type BatchMoveRequest struct {
	Src      string
	Dst      string
	Expected RemoteEntry
}

// BatchMoveResult reports one BatchMoveRequest. Entry holds the destination
// metadata observed after the move and is only meaningful when Err is nil.
type BatchMoveResult struct {
	Entry RemoteEntry
	Err   error
}

// BatchDeleter is an optional Backend capability for submitting many
// version-checked deletions with fewer API requests.
//
// BatchDeleteLimit reports the largest number of requests one server call
// accepts; values <= 1 mean the capability is unavailable (for example on a
// wrapper whose inner backend lacks it). BatchDeleteIfUnchanged returns one
// error per request in order. ErrNotFound means the entry was already absent.
type BatchDeleter interface {
	BatchDeleteLimit() int
	BatchDeleteIfUnchanged(ctx context.Context, reqs []BatchDeleteRequest) []error
}

// BatchMover is an optional Backend capability for submitting many
// version-checked moves with fewer API requests.
//
// BatchMoveLimit follows the BatchDeleteLimit contract. Implementations only
// have to support moves that keep the base name and change the parent
// directory; any other request may be rejected with ErrUnsupported so the
// caller falls back to Move. Results are returned one per request in order.
type BatchMover interface {
	BatchMoveLimit() int
	BatchMoveIfUnchanged(ctx context.Context, reqs []BatchMoveRequest) []BatchMoveResult
}

// BatchDeleteLimit returns the backend's batch deletion size, or 0 when it
// cannot batch deletions.
func BatchDeleteLimit(b Backend) int {
	if bd, ok := b.(BatchDeleter); ok {
		if n := bd.BatchDeleteLimit(); n > 1 {
			return n
		}
	}
	return 0
}

// BatchMoveLimit returns the backend's batch move size, or 0 when it cannot
// batch moves.
func BatchMoveLimit(b Backend) int {
	if bm, ok := b.(BatchMover); ok {
		if n := bm.BatchMoveLimit(); n > 1 {
			return n
		}
	}
	return 0
}

// IsBatchableMove reports whether src -> dst keeps its base name and changes
// parent directory, the only shape BatchMover implementations must support.
func IsBatchableMove(src, dst string) bool {
	src, dst = strings.Trim(src, "/"), strings.Trim(dst, "/")
	if src == "" || dst == "" || src == dst {
		return false
	}
	return path.Base(src) == path.Base(dst) && BatchParentPath(src) != BatchParentPath(dst)
}

// BatchParentPath returns the slash-separated parent of a cleaned relative path.
func BatchParentPath(rel string) string {
	rel = strings.Trim(rel, "/")
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[:i]
	}
	return ""
}

// CheckBatchSourceParent resolves each source directory path against the live
// backend once per request group. An ID from the scan can still be accessible
// after its directory has been moved or replaced.
func CheckBatchSourceParent(ctx context.Context, parents map[string]string, source, expected string, resolve func(context.Context, string) (string, error)) error {
	parent := BatchParentPath(source)
	current, ok := parents[parent]
	if !ok {
		var err error
		current, err = resolve(WithFreshMetadata(ctx), parent)
		if errors.Is(err, ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			current = ""
		} else if err != nil {
			return err
		}
		parents[parent] = current
	}
	if expected != current {
		return fmt.Errorf("%w: parent of %q has been replaced", ErrRemoteChanged, source)
	}
	return nil
}

// BatchGroup is a set of request indexes that share one or two parent paths.
type BatchGroup struct {
	Parent    string
	DstParent string
	Indexes   []int
}

// GroupBatchByParent buckets indexes by key while preserving first-seen order.
func GroupBatchByParent(n int, key func(i int) (parent, dstParent string)) []BatchGroup {
	var groups []BatchGroup
	pos := make(map[[2]string]int)
	for i := 0; i < n; i++ {
		p, d := key(i)
		k := [2]string{p, d}
		idx, ok := pos[k]
		if !ok {
			idx = len(groups)
			pos[k] = idx
			groups = append(groups, BatchGroup{Parent: p, DstParent: d})
		}
		groups[idx].Indexes = append(groups[idx].Indexes, i)
	}
	return groups
}

// ChunkIndexes splits idx into slices of at most size elements.
func ChunkIndexes(idx []int, size int) [][]int {
	if size <= 0 {
		size = len(idx)
	}
	var out [][]int
	for len(idx) > 0 {
		n := min(size, len(idx))
		out = append(out, idx[:n])
		idx = idx[n:]
	}
	return out
}

// FillErrors sets err on every index in idx that has no error yet.
func FillErrors(errs []error, idx []int, err error) {
	for _, i := range idx {
		if errs[i] == nil {
			errs[i] = err
		}
	}
}
