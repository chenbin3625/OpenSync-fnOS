package provider

import (
	"context"
	"errors"
	"testing"

	"github.com/rclone/rclone/fs"
)

// fakeBatchFs is an rclone fs.Fs whose only implemented behaviour is the
// optional BatchDeleter/BatchMover surface used by RcloneBackend delegation.
type fakeBatchFs struct {
	fs.Fs

	deleteLimit int
	moveLimit   int
	deleteCalls int
	moveCalls   int
}

func (f *fakeBatchFs) BatchDeleteLimit() int { return f.deleteLimit }
func (f *fakeBatchFs) BatchMoveLimit() int   { return f.moveLimit }

func (f *fakeBatchFs) BatchDeleteIfUnchanged(_ context.Context, reqs []BatchDeleteRequest) []error {
	f.deleteCalls++
	return make([]error, len(reqs))
}

func (f *fakeBatchFs) BatchMoveIfUnchanged(_ context.Context, reqs []BatchMoveRequest) []BatchMoveResult {
	f.moveCalls++
	out := make([]BatchMoveResult, len(reqs))
	for i, req := range reqs {
		out[i].Entry = RemoteEntry{RelPath: req.Dst}
	}
	return out
}

func TestRcloneBackendDelegatesBatchCapability(t *testing.T) {
	underlying := &fakeBatchFs{deleteLimit: 50, moveLimit: 25}
	rb := NewRcloneBackend(DriverQuark, underlying, false, false, "", false, 0, nil, nil)

	if got := rb.BatchDeleteLimit(); got != 50 {
		t.Fatalf("BatchDeleteLimit = %d, want 50", got)
	}
	if got := rb.BatchMoveLimit(); got != 25 {
		t.Fatalf("BatchMoveLimit = %d, want 25", got)
	}

	ctx := context.Background()
	if errs := rb.BatchDeleteIfUnchanged(ctx, []BatchDeleteRequest{{Path: "a"}}); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("unexpected delete results: %v", errs)
	}
	if results := rb.BatchMoveIfUnchanged(ctx, []BatchMoveRequest{{Src: "a", Dst: "b"}}); len(results) != 1 || results[0].Entry.RelPath != "b" {
		t.Fatalf("unexpected move results: %+v", results)
	}
	if underlying.deleteCalls != 1 || underlying.moveCalls != 1 {
		t.Fatalf("delegation counts = %d/%d, want 1/1", underlying.deleteCalls, underlying.moveCalls)
	}

	// Crypt/compress layers transform the namespace, so batching must stay off.
	crypt := NewRcloneBackend(DriverQuark, underlying, true, false, "", false, 0, nil, nil)
	if got := crypt.BatchDeleteLimit(); got != 0 {
		t.Fatalf("crypt BatchDeleteLimit = %d, want 0", got)
	}
	errs := crypt.BatchDeleteIfUnchanged(ctx, []BatchDeleteRequest{{Path: "a"}, {Path: "b"}})
	for i, err := range errs {
		if !errors.Is(err, ErrUnsupported) {
			t.Fatalf("crypt batch delete error %d = %v, want ErrUnsupported", i, err)
		}
	}
	if underlying.deleteCalls != 1 {
		t.Fatalf("crypt layer must not delegate batch deletes (calls=%d)", underlying.deleteCalls)
	}
}

// fakeBatchBackend embeds Backend (nil in tests) purely to satisfy the method
// set while implementing the batch capability.
type fakeBatchBackend struct {
	Backend

	deleteLimit int
	moveLimit   int
	deleteReqs  [][]BatchDeleteRequest
	moveReqs    [][]BatchMoveRequest
}

func (f *fakeBatchBackend) BatchDeleteLimit() int { return f.deleteLimit }
func (f *fakeBatchBackend) BatchMoveLimit() int   { return f.moveLimit }

func (f *fakeBatchBackend) BatchDeleteIfUnchanged(_ context.Context, reqs []BatchDeleteRequest) []error {
	f.deleteReqs = append(f.deleteReqs, append([]BatchDeleteRequest(nil), reqs...))
	return make([]error, len(reqs))
}

func (f *fakeBatchBackend) BatchMoveIfUnchanged(_ context.Context, reqs []BatchMoveRequest) []BatchMoveResult {
	f.moveReqs = append(f.moveReqs, append([]BatchMoveRequest(nil), reqs...))
	out := make([]BatchMoveResult, len(reqs))
	for i, req := range reqs {
		out[i].Entry = RemoteEntry{RelPath: req.Dst}
	}
	return out
}

func TestRcloneFsWrappersScopeBatchPaths(t *testing.T) {
	ctx := context.Background()
	native := &fakeBatchBackend{deleteLimit: 100, moveLimit: 100}

	quark := &providerFs{driver: DriverQuark, root: "sub", backend: native}
	if errs := quark.BatchDeleteIfUnchanged(ctx, []BatchDeleteRequest{{Path: "dir/f.txt"}}); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("quark delete errs = %v", errs)
	}
	if got := native.deleteReqs[0][0].Path; got != "sub/dir/f.txt" {
		t.Fatalf("quark delete path = %q, want sub/dir/f.txt", got)
	}
	results := quark.BatchMoveIfUnchanged(ctx, []BatchMoveRequest{{Src: "a/x.txt", Dst: "b/x.txt"}})
	if got := native.moveReqs[0][0]; got.Src != "sub/a/x.txt" || got.Dst != "sub/b/x.txt" {
		t.Fatalf("quark move paths = %q -> %q", got.Src, got.Dst)
	}
	if results[0].Err != nil || results[0].Entry.RelPath != "b/x.txt" {
		t.Fatalf("quark move result = %+v", results[0])
	}

	pan := &providerFs{driver: DriverPan123, root: "sub", backend: native}
	if errs := pan.BatchDeleteIfUnchanged(ctx, []BatchDeleteRequest{{Path: "dir/f.txt"}}); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("pan123 delete errs = %v", errs)
	}
	if got := native.deleteReqs[1][0].Path; got != "sub/dir/f.txt" {
		t.Fatalf("pan123 delete path = %q, want sub/dir/f.txt", got)
	}
	results = pan.BatchMoveIfUnchanged(ctx, []BatchMoveRequest{{Src: "a/x.txt", Dst: "b/x.txt"}})
	if got := native.moveReqs[1][0]; got.Src != "sub/a/x.txt" || got.Dst != "sub/b/x.txt" {
		t.Fatalf("pan123 move paths = %q -> %q", got.Src, got.Dst)
	}
	if results[0].Err != nil || results[0].Entry.RelPath != "b/x.txt" {
		t.Fatalf("pan123 move result = %+v", results[0])
	}
}
