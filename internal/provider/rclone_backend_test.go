package provider

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

type stubHashObject struct {
	remote string
	size   int64
	hashes map[hash.Type]string
}

func (o *stubHashObject) Fs() fs.Info                       { return nil }
func (o *stubHashObject) String() string                    { return o.remote }
func (o *stubHashObject) Remote() string                    { return o.remote }
func (o *stubHashObject) ModTime(context.Context) time.Time { return time.Unix(1700000000, 0).UTC() }
func (o *stubHashObject) Size() int64                       { return o.size }
func (o *stubHashObject) Storable() bool                    { return true }
func (o *stubHashObject) SetModTime(context.Context, time.Time) error {
	return fs.ErrorCantSetModTime
}
func (o *stubHashObject) Open(context.Context, ...fs.OpenOption) (io.ReadCloser, error) {
	return nil, fs.ErrorNotImplemented
}
func (o *stubHashObject) Update(context.Context, io.Reader, fs.ObjectInfo, ...fs.OpenOption) error {
	return fs.ErrorNotImplemented
}
func (o *stubHashObject) Remove(context.Context) error { return fs.ErrorNotImplemented }
func (o *stubHashObject) Hash(_ context.Context, ty hash.Type) (string, error) {
	if h, ok := o.hashes[ty]; ok {
		return h, nil
	}
	return "", hash.ErrUnsupported
}

type wrappedStubObject struct {
	*stubHashObject
	inner fs.Object
}

func (w *wrappedStubObject) UnWrap() fs.Object { return w.inner }

// Item 8: extractObjectHash must preserve content hashes for DriverPikPak (MD5)
// and DriverHuaweiDrive (SHA256), including when wrapped by crypt/compress.
func TestExtractObjectHashPikPakAndHuaweiDrive(t *testing.T) {
	ctx := context.Background()

	const (
		pikpakMD5    = "0123456789abcdef0123456789abcdef"
		huaweiSHA256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)

	pikpakRaw := &stubHashObject{
		remote: "cipher-pikpak",
		size:   128,
		hashes: map[hash.Type]string{hash.MD5: "0123456789ABCDEF0123456789ABCDEF"},
	}
	algo, val := extractObjectHash(ctx, pikpakRaw, DriverPikPak)
	if algo != HashMD5 || val != pikpakMD5 {
		t.Fatalf("extractObjectHash(DriverPikPak) = (%q, %q), want (%q, %q)", algo, val, HashMD5, pikpakMD5)
	}

	huaweiRaw := &stubHashObject{
		remote: "cipher-huawei",
		size:   256,
		hashes: map[hash.Type]string{hash.SHA256: "0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF"},
	}
	algo, val = extractObjectHash(ctx, huaweiRaw, DriverHuaweiDrive)
	if algo != HashSHA256 || val != huaweiSHA256 {
		t.Fatalf("extractObjectHash(DriverHuaweiDrive) = (%q, %q), want (%q, %q)", algo, val, HashSHA256, huaweiSHA256)
	}

	// Verify crypt/compress wrapped RcloneBackend unwraps to rawObj and preserves
	// the remote content hash for both drivers.
	pikpakWrapped := &wrappedStubObject{
		stubHashObject: &stubHashObject{remote: "dir/file.bin", size: 64},
		inner:          pikpakRaw,
	}
	pikpakBackend := NewRcloneBackend(DriverPikPak, nil, true, false, "", false, 0, nil, nil)
	pikpakEntry := pikpakBackend.objectToRemoteEntry(ctx, pikpakWrapped)
	if pikpakEntry.HashAlgo != HashMD5 || pikpakEntry.Hash != pikpakMD5 || pikpakEntry.Size != 128 || pikpakEntry.LogicalSize != 64 {
		t.Fatalf("wrapped PikPak objectToRemoteEntry = %+v", pikpakEntry)
	}

	huaweiWrapped := &wrappedStubObject{
		stubHashObject: &stubHashObject{remote: "dir/doc.bin", size: 100},
		inner:          huaweiRaw,
	}
	huaweiBackend := NewRcloneBackend(DriverHuaweiDrive, nil, false, true, "", false, 0, nil, nil)
	huaweiEntry := huaweiBackend.objectToRemoteEntry(ctx, huaweiWrapped)
	if huaweiEntry.HashAlgo != HashSHA256 || huaweiEntry.Hash != huaweiSHA256 || huaweiEntry.Size != 256 || huaweiEntry.LogicalSize != 100 {
		t.Fatalf("wrapped HuaweiDrive objectToRemoteEntry = %+v", huaweiEntry)
	}
}
