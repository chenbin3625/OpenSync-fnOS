package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

type copyDeleteObject struct {
	fs     *copyDeleteFs
	remote string
	size   int64
}

func (o *copyDeleteObject) Fs() fs.Info                                     { return o.fs }
func (o *copyDeleteObject) String() string                                  { return o.remote }
func (o *copyDeleteObject) Remote() string                                  { return o.remote }
func (o *copyDeleteObject) ModTime(context.Context) time.Time               { return time.Unix(1700000000, 0) }
func (o *copyDeleteObject) Size() int64                                     { return o.size }
func (o *copyDeleteObject) Hash(context.Context, hash.Type) (string, error) { return "", nil }
func (o *copyDeleteObject) Storable() bool                                  { return true }
func (o *copyDeleteObject) SetModTime(context.Context, time.Time) error     { return nil }
func (o *copyDeleteObject) Open(context.Context, ...fs.OpenOption) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(nil)), nil
}
func (o *copyDeleteObject) Update(context.Context, io.Reader, fs.ObjectInfo, ...fs.OpenOption) error {
	return nil
}
func (o *copyDeleteObject) Remove(context.Context) error {
	if o.fs.failRemove[o.remote] {
		return errors.New("remove failed")
	}
	delete(o.fs.files, o.remote)
	o.fs.removed = append(o.fs.removed, o.remote)
	return nil
}

type copyDeleteFs struct {
	files      map[string]*copyDeleteObject
	dirs       map[string]bool
	features   *fs.Features
	copied     []string
	removed    []string
	putCalls   int
	failCopy   map[string]bool
	failRemove map[string]bool
}

func newCopyDeleteFs() *copyDeleteFs {
	f := &copyDeleteFs{
		files:      map[string]*copyDeleteObject{},
		dirs:       map[string]bool{},
		failCopy:   map[string]bool{},
		failRemove: map[string]bool{},
	}
	f.features = (&fs.Features{}).Fill(context.Background(), f)
	return f
}

func (f *copyDeleteFs) Name() string             { return "copy-delete-test" }
func (f *copyDeleteFs) Root() string             { return "" }
func (f *copyDeleteFs) String() string           { return "copy-delete-test:" }
func (f *copyDeleteFs) Precision() time.Duration { return time.Second }
func (f *copyDeleteFs) Hashes() hash.Set         { return hash.Set(hash.None) }
func (f *copyDeleteFs) Features() *fs.Features   { return f.features }
func (f *copyDeleteFs) Mkdir(_ context.Context, dir string) error {
	f.dirs[strings.Trim(dir, "/")] = true
	return nil
}
func (f *copyDeleteFs) Rmdir(_ context.Context, dir string) error {
	dir = strings.Trim(dir, "/")
	for file := range f.files {
		if path.Dir(file) == dir {
			return fs.ErrorDirectoryNotEmpty
		}
	}
	for sub := range f.dirs {
		if sub != dir && path.Dir(sub) == dir {
			return fs.ErrorDirectoryNotEmpty
		}
	}
	delete(f.dirs, dir)
	return nil
}
func (f *copyDeleteFs) List(_ context.Context, dir string) (fs.DirEntries, error) {
	dir = strings.Trim(dir, "/")
	var out fs.DirEntries
	for name := range f.files {
		if path.Dir(name) == dir || (dir == "" && path.Dir(name) == ".") {
			out = append(out, f.files[name])
		}
	}
	for name := range f.dirs {
		if name == dir {
			continue
		}
		if path.Dir(name) == dir || (dir == "" && path.Dir(name) == ".") {
			out = append(out, fs.NewDir(name, time.Unix(1700000000, 0)))
		}
	}
	return out, nil
}
func (f *copyDeleteFs) NewObject(_ context.Context, remote string) (fs.Object, error) {
	remote = strings.Trim(remote, "/")
	if f.dirs[remote] {
		return nil, fs.ErrorIsDir
	}
	if obj, ok := f.files[remote]; ok {
		return obj, nil
	}
	return nil, fs.ErrorObjectNotFound
}
func (f *copyDeleteFs) Put(context.Context, io.Reader, fs.ObjectInfo, ...fs.OpenOption) (fs.Object, error) {
	f.putCalls++
	return nil, errors.New("Put must not be called")
}
func (f *copyDeleteFs) Copy(_ context.Context, src fs.Object, remote string) (fs.Object, error) {
	remote = strings.Trim(remote, "/")
	if f.failCopy[remote] {
		return nil, errors.New("copy failed")
	}
	srcObj, ok := src.(*copyDeleteObject)
	if !ok {
		return nil, fs.ErrorCantCopy
	}
	dst := &copyDeleteObject{fs: f, remote: remote, size: srcObj.size}
	f.files[remote] = dst
	f.copied = append(f.copied, remote)
	return dst, nil
}

func newCopyDeleteBackend(f *copyDeleteFs) *RcloneBackend {
	return &RcloneBackend{
		driver:         DriverAzureBlob,
		rfs:            f,
		copyThenDelete: true,
		caps:           DefaultCapabilities(DriverAzureBlob),
	}
}

func TestAzureMoveFileUsesCopyThenDelete(t *testing.T) {
	f := newCopyDeleteFs()
	f.files["src.txt"] = &copyDeleteObject{fs: f, remote: "src.txt", size: 5}
	backend := newCopyDeleteBackend(f)

	if err := backend.Move(context.Background(), "src.txt", "dst.txt"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.files["src.txt"]; ok {
		t.Fatal("source file still exists")
	}
	if _, ok := f.files["dst.txt"]; !ok {
		t.Fatal("destination file was not copied")
	}
	if f.putCalls != 0 {
		t.Fatalf("Put was called %d times; expected server-side Copy only", f.putCalls)
	}
	if len(f.copied) != 1 || len(f.removed) != 1 {
		t.Fatalf("copied=%v removed=%v", f.copied, f.removed)
	}
}

func TestAzureMoveDirectoryCopiesBeforeDeleting(t *testing.T) {
	f := newCopyDeleteFs()
	f.dirs["src"] = true
	f.dirs["src/sub"] = true
	f.dirs["src/empty"] = true
	f.files["src/a.txt"] = &copyDeleteObject{fs: f, remote: "src/a.txt", size: 1}
	f.files["src/sub/b.txt"] = &copyDeleteObject{fs: f, remote: "src/sub/b.txt", size: 2}
	backend := newCopyDeleteBackend(f)

	if err := backend.Move(context.Background(), "src", "dst"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.files["src/a.txt"]; ok {
		t.Fatal("source file still exists")
	}
	if _, ok := f.files["dst/a.txt"]; !ok {
		t.Fatal("destination file missing")
	}
	if _, ok := f.files["dst/sub/b.txt"]; !ok {
		t.Fatal("nested destination file missing")
	}
	if !f.dirs["dst"] || !f.dirs["dst/sub"] || !f.dirs["dst/empty"] {
		t.Fatalf("destination directories missing: %+v", f.dirs)
	}
	if f.dirs["src"] || f.dirs["src/sub"] || f.dirs["src/empty"] {
		t.Fatalf("source directories were not removed: %+v", f.dirs)
	}
	if f.putCalls != 0 {
		t.Fatalf("Put was called %d times", f.putCalls)
	}
}

func TestAzureMoveDirectoryCopyFailureKeepsSource(t *testing.T) {
	f := newCopyDeleteFs()
	f.dirs["src"] = true
	f.files["src/a.txt"] = &copyDeleteObject{fs: f, remote: "src/a.txt", size: 1}
	f.files["src/b.txt"] = &copyDeleteObject{fs: f, remote: "src/b.txt", size: 1}
	f.failCopy["dst/b.txt"] = true
	backend := newCopyDeleteBackend(f)

	if err := backend.Move(context.Background(), "src", "dst"); err == nil {
		t.Fatal("expected copy failure")
	}
	if _, ok := f.files["src/a.txt"]; !ok {
		t.Fatal("source a.txt was deleted after a partial copy")
	}
	if _, ok := f.files["src/b.txt"]; !ok {
		t.Fatal("source b.txt was deleted after a failed copy")
	}
}

func TestAzureMoveFileDeleteFailureReturnsRecoveryRequired(t *testing.T) {
	f := newCopyDeleteFs()
	f.files["src.txt"] = &copyDeleteObject{fs: f, remote: "src.txt", size: 5}
	f.failRemove["src.txt"] = true
	backend := newCopyDeleteBackend(f)

	err := backend.Move(context.Background(), "src.txt", "dst.txt")
	if !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("err = %v, want ErrRecoveryRequired", err)
	}
	if _, ok := f.files["dst.txt"]; !ok {
		t.Fatal("destination copy must remain for recovery")
	}
	if _, ok := f.files["src.txt"]; !ok {
		t.Fatal("source file must remain when delete fails")
	}
}

func TestAzureMoveDirectoryRejectsMovingIntoItself(t *testing.T) {
	f := newCopyDeleteFs()
	f.dirs["src"] = true
	f.files["src/a.txt"] = &copyDeleteObject{fs: f, remote: "src/a.txt", size: 1}
	backend := newCopyDeleteBackend(f)

	err := backend.Move(context.Background(), "src", "src/dst")
	if err == nil || !strings.Contains(err.Error(), "into itself") {
		t.Fatalf("err = %v, want self-subdirectory rejection", err)
	}
	if len(f.copied) != 0 {
		t.Fatalf("self-subdirectory move copied files: %v", f.copied)
	}
}

func TestAzureMoveDirectoryDeleteFailureReturnsRecoveryRequired(t *testing.T) {
	f := newCopyDeleteFs()
	f.dirs["src"] = true
	f.files["src/a.txt"] = &copyDeleteObject{fs: f, remote: "src/a.txt", size: 1}
	f.failRemove["src/a.txt"] = true
	backend := newCopyDeleteBackend(f)

	err := backend.Move(context.Background(), "src", "dst")
	if !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("err = %v, want ErrRecoveryRequired", err)
	}
	if _, ok := f.files["dst/a.txt"]; !ok {
		t.Fatal("destination copy must remain for recovery")
	}
	if _, ok := f.files["src/a.txt"]; !ok {
		t.Fatal("source file must remain when delete fails")
	}
}
