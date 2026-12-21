package compress

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
)

var errMetaRejected = errors.New("metadata write rejected")

// memFs is an in-memory wrapped remote. Writes to ".json" names fail while
// failMeta is set, mirroring a server that rejects metadata uploads but still
// allows deletes.
type memFs struct {
	mu       sync.Mutex
	files    map[string][]byte
	failMeta bool
}

type memObject struct {
	f      *memFs
	remote string
}

func (m *memFs) Name() string             { return "mem" }
func (m *memFs) Root() string             { return "" }
func (m *memFs) String() string           { return "mem" }
func (m *memFs) Precision() time.Duration { return time.Second }
func (m *memFs) Hashes() hash.Set         { return hash.Set(hash.None) }
func (m *memFs) Features() *fs.Features {
	return &fs.Features{Move: m.move}
}
func (m *memFs) List(context.Context, string) (fs.DirEntries, error) { return nil, nil }
func (m *memFs) Mkdir(context.Context, string) error                 { return nil }
func (m *memFs) Rmdir(context.Context, string) error                 { return nil }

func (m *memFs) NewObject(_ context.Context, remote string) (fs.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.files[remote]; !ok {
		return nil, fs.ErrorObjectNotFound
	}
	return &memObject{f: m, remote: remote}, nil
}

func (m *memFs) write(remote string, in io.Reader) error {
	data, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failMeta && strings.HasSuffix(remote, metaFileExt) {
		return errMetaRejected
	}
	m.files[remote] = data
	return nil
}

func (m *memFs) Put(_ context.Context, in io.Reader, src fs.ObjectInfo, _ ...fs.OpenOption) (fs.Object, error) {
	o := &memObject{f: m, remote: src.Remote()}
	return o, m.write(src.Remote(), in)
}

func (m *memFs) move(_ context.Context, src fs.Object, remote string) (fs.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.files[src.Remote()]
	if !ok {
		return nil, fs.ErrorObjectNotFound
	}
	delete(m.files, src.Remote())
	m.files[remote] = data
	return &memObject{f: m, remote: remote}, nil
}

func (m *memFs) names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.files {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (o *memObject) Fs() fs.Info                                 { return o.f }
func (o *memObject) String() string                              { return o.remote }
func (o *memObject) Remote() string                              { return o.remote }
func (o *memObject) ModTime(context.Context) time.Time           { return time.Unix(0, 0) }
func (o *memObject) Storable() bool                              { return true }
func (o *memObject) SetModTime(context.Context, time.Time) error { return nil }
func (o *memObject) Hash(context.Context, hash.Type) (string, error) {
	return "", hash.ErrUnsupported
}
func (o *memObject) Size() int64 {
	o.f.mu.Lock()
	defer o.f.mu.Unlock()
	return int64(len(o.f.files[o.remote]))
}
func (o *memObject) Open(_ context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	o.f.mu.Lock()
	data, ok := o.f.files[o.remote]
	o.f.mu.Unlock()
	if !ok {
		return nil, fs.ErrorObjectNotFound
	}
	var offset, limit int64 = 0, -1
	for _, option := range options {
		switch x := option.(type) {
		case *fs.RangeOption:
			offset, limit = x.Decode(int64(len(data)))
		case *fs.SeekOption:
			offset = x.Offset
		}
	}
	data = data[offset:]
	if limit >= 0 && limit < int64(len(data)) {
		data = data[:limit]
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
func (o *memObject) Update(_ context.Context, in io.Reader, _ fs.ObjectInfo, _ ...fs.OpenOption) error {
	return o.f.write(o.remote, in)
}
func (o *memObject) Remove(context.Context) error {
	o.f.mu.Lock()
	defer o.f.mu.Unlock()
	delete(o.f.files, o.remote)
	return nil
}

func newOverwriteFs(t *testing.T, mode int) (*Fs, *memFs) {
	t.Helper()
	m := &memFs{files: map[string][]byte{}}
	f := &Fs{Fs: m, name: "press", mode: mode, opt: Options{CompressionLevel: -1, RAMCacheLimit: 20 * 1024 * 1024}}
	switch mode {
	case Gzip:
		f.modeHandler = &gzipModeHandler{}
		f.opt.CompressionMode = "gzip"
	case Zstd:
		f.modeHandler = &zstdModeHandler{level: 1}
		f.opt.CompressionMode = "zstd"
		f.opt.CompressionLevel = 1
	}
	return f, m
}

func putFile(ctx context.Context, t *testing.T, f *Fs, remote string, data []byte) {
	t.Helper()
	src := object.NewStaticObjectInfo(remote, time.Now(), int64(len(data)), true, nil, nil)
	if _, err := f.Put(ctx, bytes.NewReader(data), src); err != nil {
		t.Fatalf("put %s: %v", remote, err)
	}
}

func readFile(ctx context.Context, t *testing.T, f *Fs, remote string) []byte {
	t.Helper()
	o, err := f.NewObject(ctx, remote)
	if err != nil {
		t.Fatalf("previous version is no longer readable: %v", err)
	}
	rc, err := o.Open(ctx)
	if err != nil {
		t.Fatalf("open previous version: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read previous version: %v", err)
	}
	return got
}

// A failed metadata write while overwriting must leave the previous version
// intact, whether or not the new data object gets a different name.
func TestOverwriteKeepsPreviousVersionWhenMetadataFails(t *testing.T) {
	compressible := func(b byte, n int) []byte { return bytes.Repeat([]byte{b}, n) }
	random := func(n int) []byte {
		out := make([]byte, n)
		x := uint32(2463534242)
		for i := range out {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			out[i] = byte(x)
		}
		return out
	}
	for _, tc := range []struct {
		name     string
		mode     int
		old, new []byte
	}{
		{"gzip different size", Gzip, compressible('a', 8192), compressible('b', 9000)},
		{"gzip same size", Gzip, compressible('a', 8192), compressible('b', 8192)},
		{"zstd same size", Zstd, compressible('a', 8192), compressible('b', 8192)},
		{"uncompressed to uncompressed", Gzip, random(8192), random(8192)[1:]},
		{"compressed to uncompressed", Gzip, compressible('a', 8192), random(8192)},
		{"uncompressed to compressed", Gzip, random(8192), compressible('b', 8192)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, m := newOverwriteFs(t, tc.mode)
			putFile(ctx, t, f, "dir/file.txt", tc.old)
			before := m.names()

			m.failMeta = true
			src := object.NewStaticObjectInfo("dir/file.txt", time.Now(), int64(len(tc.new)), true, nil, nil)
			if _, err := f.Put(ctx, bytes.NewReader(tc.new), src); !errors.Is(err, errMetaRejected) {
				t.Fatalf("overwrite error = %v, want %v", err, errMetaRejected)
			}
			m.failMeta = false

			if after := m.names(); strings.Join(after, ",") != strings.Join(before, ",") {
				t.Fatalf("remote objects changed from %v to %v", before, after)
			}
			if got := readFile(ctx, t, f, "dir/file.txt"); !bytes.Equal(got, tc.old) {
				t.Fatalf("previous content changed: got %d bytes", len(got))
			}

			// A later successful overwrite replaces the previous version and
			// leaves no backup or stale data objects behind.
			putFile(ctx, t, f, "dir/file.txt", tc.new)
			if got := readFile(ctx, t, f, "dir/file.txt"); !bytes.Equal(got, tc.new) {
				t.Fatalf("new content mismatch: got %d bytes", len(got))
			}
			if names := m.names(); len(names) != 2 {
				t.Fatalf("expected data and metadata objects only, got %v", names)
			}
		})
	}
}
