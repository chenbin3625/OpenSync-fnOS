package compress

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
)

type putStreamMemFs struct {
	*memFs
}

func (p *putStreamMemFs) Features() *fs.Features {
	return &fs.Features{
		Move: p.move,
		PutStream: func(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
			return p.Put(ctx, in, src, options...)
		},
	}
}

type failRemoveObject struct {
	*memObject
	removeErr error
}

func (f *failRemoveObject) Remove(context.Context) error {
	return f.removeErr
}

func TestPutStreamRestoresDataOnUncompressedOverwriteFailure(t *testing.T) {
	base := &memFs{files: map[string][]byte{}}
	wrapped := &putStreamMemFs{memFs: base}
	f := &Fs{Fs: wrapped, name: "press", mode: Gzip, opt: Options{CompressionLevel: -1, RAMCacheLimit: 1 << 20}, modeHandler: &gzipModeHandler{}}
	ctx := context.Background()

	// Seed an uncompressed object (PNG magic bytes so checkCompressAndType picks Uncompressed).
	orig := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("original-png")...)
	if _, err := f.Put(ctx, bytes.NewReader(orig), object.NewStaticObjectInfo("img.png", time.Now(), int64(len(orig)), true, nil, nil)); err != nil {
		t.Fatalf("seed Put: %v", err)
	}

	// Reject metadata upload on PutStream overwrite and verify original data is restored.
	base.failMeta = true
	next := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("new-png")...)
	if _, err := f.PutStream(ctx, bytes.NewReader(next), object.NewStaticObjectInfo("img.png", time.Now(), -1, true, nil, nil)); !errors.Is(err, errMetaRejected) {
		t.Fatalf("PutStream err = %v, want errMetaRejected", err)
	}
	base.failMeta = false

	obj, err := f.NewObject(ctx, "img.png")
	if err != nil {
		t.Fatalf("NewObject after failed PutStream: %v", err)
	}
	rc, err := obj.Open(ctx)
	if err != nil {
		t.Fatalf("Open after failed PutStream: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, orig) {
		t.Fatalf("data after failed PutStream = %q, want %q", got, orig)
	}
}

func TestUpdateSetsNewObjectBeforeRemovingOldData(t *testing.T) {
	f, base := newOverwriteFs(t, Gzip)
	ctx := context.Background()

	orig := bytes.Repeat([]byte("a"), 1024)
	o, err := f.Put(ctx, bytes.NewReader(orig), object.NewStaticObjectInfo("doc.txt", time.Now(), int64(len(orig)), true, nil, nil))
	if err != nil {
		t.Fatalf("seed Put: %v", err)
	}
	obj := o.(*Object)
	oldRemote := obj.Object.Remote()
	errRemove := errors.New("remove failed")
	obj.Object = &failRemoveObject{memObject: obj.Object.(*memObject), removeErr: errRemove}

	next := bytes.Repeat([]byte("b"), 2048)
	err = obj.Update(ctx, bytes.NewReader(next), object.NewStaticObjectInfo("doc.txt", time.Now(), int64(len(next)), true, nil, nil))
	if !errors.Is(err, errRemove) {
		t.Fatalf("Update err = %v, want %v", err, errRemove)
	}
	if obj.Object.Remote() == oldRemote {
		t.Fatalf("Update left stale obj.Object pointing to %q after oldData.Remove failed", oldRemote)
	}
	if obj.size != int64(len(next)) || obj.meta.Size != int64(len(next)) {
		t.Fatalf("Update left stale size=%d meta.Size=%d, want %d", obj.size, obj.meta.Size, len(next))
	}
	_ = base
}
