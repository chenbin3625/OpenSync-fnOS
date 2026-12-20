package pikpak

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type eofReaderAt struct {
	data []byte
}

func (r eofReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[off:])
	// Always return io.EOF when reaching the end of the slice, matching os.File.ReadAt.
	if off+int64(n) == int64(len(r.data)) {
		return n, io.EOF
	}
	return n, nil
}

func TestPikPakSinglePutStreamsWithoutInitiateOrEOFError(t *testing.T) {
	fake := newFakePikPak(t)
	var initiateCalls atomic.Int32
	var putBody atomic.Value
	fake.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, "/oss/") && r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
			initiateCalls.Add(1)
		}
		if strings.HasPrefix(r.URL.Path, "/oss/") && r.Method == http.MethodPut && !r.URL.Query().Has("partNumber") {
			data, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(data))
			putBody.Store(string(data))
		}
		return false
	}

	client, err := NewClient(provider.PikPakOptions{
		APIBaseURL:      fake.url(),
		AuthBaseURL:     fake.url(),
		AccessToken:     fake.access,
		RefreshToken:    fake.refresh,
		DeviceID:        "12345678901234567890123456789012",
		SinglePutCutoff: 1 << 20,
		RateLimitQPS:    1000,
	})
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte("hello-single-put-eof-safe")
	r := io.NewSectionReader(eofReaderAt{data: payload}, 0, int64(len(payload)))
	entry, err := client.Put(context.Background(), "single.txt", r, int64(len(payload)), time.Now())
	if err != nil {
		t.Fatalf("Put single: %v", err)
	}
	if entry.Size != int64(len(payload)) {
		t.Fatalf("entry.Size = %d, want %d", entry.Size, len(payload))
	}
	if got := initiateCalls.Load(); got != 0 {
		t.Fatalf("single PUT must not call OSS initiate (?uploads), got %d calls", got)
	}
	if got, _ := putBody.Load().(string); got != string(payload) {
		t.Fatalf("single PUT body = %q, want %q", got, payload)
	}
}

func TestPikPakCanonicalResourceAndEntryHashAlgo(t *testing.T) {
	o := &ossUpload{
		bucket:             "my-bucket",
		key:                "folder/hello world.txt",
		pathIncludesBucket: false,
	}
	req, _ := http.NewRequest(http.MethodPut, "https://example.com/folder/hello%20world.txt?partNumber=1&uploadId=u1", nil)
	if got, want := o.canonicalResource(req), "/my-bucket/folder/hello world.txt?partNumber=1&uploadId=u1"; got != want {
		t.Fatalf("canonicalResource = %q, want %q", got, want)
	}
	o.pathIncludesBucket = true
	req2, _ := http.NewRequest(http.MethodPut, "https://example.com/my-bucket/folder/hello%20world.txt", nil)
	if got, want := o.canonicalResource(req2), "/my-bucket/folder/hello world.txt"; got != want {
		t.Fatalf("canonicalResource (pathIncludesBucket) = %q, want %q", got, want)
	}
	_ = url.Values{}

	c := &Client{rootID: "root"}
	dirEntry, err := c.entryFromFile(&File{ID: "d1", Name: "dir", Kind: kindFolder, Md5Checksum: "abc"}, "", "root")
	if err != nil {
		t.Fatal(err)
	}
	if dirEntry.HashAlgo != provider.HashNone || dirEntry.Hash != "" {
		t.Fatalf("folder entry must have HashNone, got algo=%s hash=%q", dirEntry.HashAlgo, dirEntry.Hash)
	}
	noHashFile, err := c.entryFromFile(&File{ID: "f1", Name: "f.txt", Kind: kindFile, Size: 5}, "", "root")
	if err != nil {
		t.Fatal(err)
	}
	if noHashFile.HashAlgo != provider.HashNone || noHashFile.Hash != "" {
		t.Fatalf("hashless file must have HashNone, got algo=%s hash=%q", noHashFile.HashAlgo, noHashFile.Hash)
	}
	withHashFile, err := c.entryFromFile(&File{ID: "f2", Name: "g.txt", Kind: kindFile, Size: 5, Md5Checksum: "AABB"}, "", "root")
	if err != nil {
		t.Fatal(err)
	}
	if withHashFile.HashAlgo != provider.HashMD5 || withHashFile.Hash != "aabb" {
		t.Fatalf("hashed file got algo=%s hash=%q", withHashFile.HashAlgo, withHashFile.Hash)
	}
}

func TestPikPakDirCacheBoundsFreshAndGCIDCancel(t *testing.T) {
	c := &Client{dirCacheMax: 3, dirCacheTTL: time.Minute}
	for i := 0; i < 6; i++ {
		id := "p" + strconv.Itoa(i)
		gen := c.dirCacheSnapshotGen()
		c.setCachedDir(id, gen, []provider.RemoteEntry{{RemoteID: "e" + strconv.Itoa(i), Name: "a", IsDir: i%2 == 0}})
	}
	if len(c.dirCache) != 3 {
		t.Fatalf("dirCache len = %d, want 3", len(c.dirCache))
	}
	if got, ok := c.getCachedDir("p5", ""); !ok || len(got) != 1 {
		t.Fatalf("expected p5 cached, got ok=%v len=%d", ok, len(got))
	}
	if got, ok := c.getCachedDir("p5", kindFolder); !ok || len(got) != 0 {
		t.Fatalf("expected kindFolder filter to return 0 for file entry, got ok=%v len=%d", ok, len(got))
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := calcGCID(canceled, bytes.NewReader([]byte("abc")), 3); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from calcGCID, got %v", err)
	}
}
