package compress

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
)

type spoolFs struct{ fs.Fs }

func (f spoolFs) Features() *fs.Features { return &fs.Features{} }

func TestSpoolTempFailure(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir()+"/no-such-dir")
	f := &Fs{Fs: spoolFs{}, opt: Options{RAMCacheLimit: 1}}
	defer func() {
		if e := recover(); e != nil {
			t.Errorf("spooling to unavailable dir panics: %v", e)
		}
	}()
	_, e := f.rcat(context.Background(), "tmp", io.NopCloser(strings.NewReader("file")), time.Now(), nil)
	if e == nil {
		t.Fatal("missing error")
	}
}

type moveFs struct {
	fs.Fs
	entries map[string]bool
	failKey string
}
type moveObject struct {
	fs.Object
	fs  *moveFs
	key string
}

func (o moveObject) Remote() string { return o.key }
func (o moveObject) Remove(_ context.Context) error {
	if o.fs != nil {
		delete(o.fs.entries, o.key)
	}
	return nil
}
func (m *moveFs) Features() *fs.Features {
	return &fs.Features{
		Move: func(ctx context.Context, o fs.Object, dst string) (fs.Object, error) {
			if o.Remote() == m.failKey {
				return nil, io.ErrUnexpectedEOF
			}
			delete(m.entries, o.Remote())
			m.entries[dst] = true
			return moveObject{fs: m, key: dst}, nil
		},
		Copy: func(ctx context.Context, o fs.Object, dst string) (fs.Object, error) {
			if o.Remote() == m.failKey {
				return nil, io.ErrUnexpectedEOF
			}
			m.entries[dst] = true
			return moveObject{fs: m, key: dst}, nil
		},
	}
}
func (m *moveFs) NewObject(_ context.Context, k string) (fs.Object, error) {
	if m.entries[k] {
		return moveObject{fs: m, key: k}, nil
	}
	return nil, fs.ErrorObjectNotFound
}

func TestMoveRestoresMetadataOnDataFailure(t *testing.T) {
	data, md := makeDataName("a", 55, Gzip), makeMetadataName("a")
	m := &moveFs{entries: map[string]bool{data: true, md: true}, failKey: data}
	f := &Fs{Fs: m}
	src := &Object{Object: moveObject{fs: m, key: data}, f: f, mo: moveObject{fs: m, key: md}, meta: &ObjectMetadata{Size: 55, Mode: Gzip}}
	_, err := f.Move(context.Background(), src, "b")
	if err != io.ErrUnexpectedEOF || !m.entries[md] || !m.entries[data] || m.entries[makeMetadataName("b")] {
		t.Errorf("move err=%v, stranded objects=%v", err, m.entries)
	}
}

func TestCopyRemovesOrphanedMetadataOnDataFailure(t *testing.T) {
	data, md := makeDataName("a", 55, Gzip), makeMetadataName("a")
	m := &moveFs{entries: map[string]bool{data: true, md: true}, failKey: data}
	f := &Fs{Fs: m}
	src := &Object{Object: moveObject{fs: m, key: data}, f: f, mo: moveObject{fs: m, key: md}, meta: &ObjectMetadata{Size: 55, Mode: Gzip}}
	_, err := f.Copy(context.Background(), src, "b")
	if err != io.ErrUnexpectedEOF || m.entries[makeMetadataName("b")] {
		t.Errorf("copy err=%v, stranded objects=%v", err, m.entries)
	}
}

func TestMoveSelfDoesNotDeleteSource(t *testing.T) {
	data, md := makeDataName("a", 55, Gzip), makeMetadataName("a")
	m := &moveFs{entries: map[string]bool{data: true, md: true}}
	f := &Fs{Fs: m}
	src := &Object{Object: moveObject{fs: m, key: data}, f: f, mo: moveObject{fs: m, key: md}, meta: &ObjectMetadata{Size: 55, Mode: Gzip}}
	got, err := f.Move(context.Background(), src, "a")
	if err != nil || got != src || !m.entries[md] || !m.entries[data] {
		t.Errorf("self move err=%v, entries=%v", err, m.entries)
	}
}
