package wps

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestWPSMkdirCreatesMissingIntermediates(t *testing.T) {
	mock, server := newMockWPS(t)
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	ctx := context.Background()

	entry, err := client.Mkdir(ctx, "我的云文档/a/b")
	if err != nil {
		t.Fatalf("Mkdir nested: %v", err)
	}
	if !entry.IsDir || entry.RelPath != "我的云文档/a/b" {
		t.Fatalf("Mkdir entry = %+v", entry)
	}
	mock.mu.Lock()
	a, okA := mock.findByName(10, 0, "a")
	b, okB := mock.findByName(10, a.ID, "b")
	folders := len(mock.files)
	mock.mu.Unlock()
	if !okA || !okB || !a.IsDir || !b.IsDir {
		t.Fatalf("intermediate folders missing: a=%+v b=%+v", a, b)
	}

	// Repeated and concurrent calls reuse existing segments.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := client.Mkdir(ctx, "我的云文档/a/b"); err != nil {
				t.Errorf("concurrent Mkdir: %v", err)
			}
		})
	}
	wg.Wait()
	mock.mu.Lock()
	after := len(mock.files)
	mock.mu.Unlock()
	if after != folders {
		t.Fatalf("idempotent Mkdir created extra entries: %d -> %d", folders, after)
	}

	mock.addFile(10, a.ID, "occupied", false, []byte("x"))
	if _, err := client.Mkdir(ctx, "我的云文档/a/occupied/c"); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("Mkdir through file = %v, want ErrRemoteChanged", err)
	}
	if _, err := client.Mkdir(ctx, "不存在的空间/a"); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("Mkdir in missing group = %v, want ErrUnsupported", err)
	}
}

func TestWPSPutCreatesMissingParents(t *testing.T) {
	_, server := newMockWPS(t)
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	ctx := context.Background()
	content := []byte("nested upload")
	entry, err := client.Put(ctx, "我的云文档/a/b/file.txt", bytes.NewReader(content), int64(len(content)), time.Time{})
	if err != nil {
		t.Fatalf("Put nested: %v", err)
	}
	if entry.RelPath != "我的云文档/a/b/file.txt" || entry.Size != int64(len(content)) {
		t.Fatalf("Put entry = %+v", entry)
	}
	reader, err := client.Open(ctx, "我的云文档/a/b/file.txt", 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if !bytes.Equal(data, content) {
		t.Fatalf("download = %q", data)
	}
}

// trackedBody mimics Put's spooled temp file: after uploadData returns, the
// caller's cleanup "closes" it with a plain write that the race detector sees.
type trackedBody struct {
	remaining  int
	closed     bool // written by the test after uploadData returns, unsynchronized
	afterClose atomic.Int32
}

func (b *trackedBody) Read(p []byte) (int, error) {
	if b.closed {
		b.afterClose.Add(1)
		return 0, errors.New("read after cleanup")
	}
	if b.remaining == 0 {
		return 0, io.EOF
	}
	time.Sleep(200 * time.Microsecond)
	n := min(len(p), b.remaining, 4<<10)
	clear(p[:n])
	b.remaining -= n
	return n, nil
}

func TestWPSMultipartUploadJoinsPipeGoroutineOnEarlyError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reject without reading the body, like an object store refusing the upload.
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")

	for range 5 {
		const size = 8 << 20
		body := &trackedBody{remaining: size}
		ticket := uploadCreateResponse{Method: http.MethodPost, URL: server.URL + "/upload/x"}
		ticket.Request.FormData = map[string]string{"token": "t"}
		_, err := client.uploadData(context.Background(), ticket, "x.bin", body, size, "")
		if err == nil {
			t.Fatal("uploadData succeeded despite server error")
		}
		body.closed = true // what Put's deferred cleanup does to the temp file
		time.Sleep(5 * time.Millisecond)
		if n := body.afterClose.Load(); n != 0 {
			t.Fatalf("copy goroutine read the body %d times after uploadData returned", n)
		}
	}
}

func TestWPSPutMultipartEarlyErrorReturns(t *testing.T) {
	mock, server := newMockWPS(t)
	mock.uploadMethod = "POST"
	mock.formData = map[string]string{"uploadToken": "mock-token"}
	mock.uploadStatus = http.StatusInternalServerError
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	content := bytes.Repeat([]byte("x"), 4<<20)
	if _, err := client.Put(context.Background(), "我的云文档/big.bin", bytes.NewReader(content), int64(len(content)), time.Time{}); err == nil {
		t.Fatal("Put succeeded despite upload error")
	}
}

func TestWPSHiddenNameEscapingIsReversible(t *testing.T) {
	cases := []struct{ local, remote string }{
		{".config", "_.config"},
		{"_.config", "__.config"},
		{"__.config", "___.config"},
		{"_.", "__."},
		{"_.a", "__.a"},
		{"_foo", "_foo"},
		{"__", "__"},
		{"a.txt", "a.txt"},
	}
	for _, tc := range cases {
		if got := safeName(tc.local); got != tc.remote {
			t.Errorf("safeName(%q) = %q, want %q", tc.local, got, tc.remote)
		}
		if got := displayName(tc.remote); got != tc.local {
			t.Errorf("displayName(%q) = %q, want %q", tc.remote, got, tc.local)
		}
	}
}

func TestWPSHiddenNamesDoNotCollide(t *testing.T) {
	mock, server := newMockWPS(t)
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	ctx := context.Background()

	dotContent := []byte("dot-config")
	underContent := []byte("underscore-config")
	dotEntry, err := client.Put(ctx, "我的云文档/.config", bytes.NewReader(dotContent), int64(len(dotContent)), time.Time{})
	if err != nil {
		t.Fatalf("put .config: %v", err)
	}
	underEntry, err := client.Put(ctx, "我的云文档/_.config", bytes.NewReader(underContent), int64(len(underContent)), time.Time{})
	if err != nil {
		t.Fatalf("put _.config: %v", err)
	}
	if dotEntry.RemoteID == underEntry.RemoteID {
		t.Fatalf(".config and _.config collapsed to the same remote file %s", dotEntry.RemoteID)
	}
	if dotEntry.Name != ".config" || dotEntry.RelPath != "我的云文档/.config" {
		t.Fatalf(".config entry = %+v", dotEntry)
	}
	if underEntry.Name != "_.config" || underEntry.RelPath != "我的云文档/_.config" {
		t.Fatalf("_.config entry = %+v", underEntry)
	}

	for _, tc := range []struct {
		path string
		name string
		want []byte
	}{
		{"我的云文档/.config", ".config", dotContent},
		{"我的云文档/_.config", "_.config", underContent},
	} {
		reader, err := client.Open(ctx, tc.path, 0)
		if err != nil {
			t.Fatalf("open %s: %v", tc.path, err)
		}
		got, readErr := io.ReadAll(reader)
		_ = reader.Close()
		if readErr != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("read %s = %q err=%v, want %q", tc.path, got, readErr, tc.want)
		}
		entry, err := client.Stat(ctx, tc.path)
		if err != nil || entry.Name != tc.name {
			t.Fatalf("stat %s = %+v err=%v", tc.path, entry, err)
		}
	}

	entries, err := client.List(ctx, "我的云文档")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	names := map[string]bool{}
	for _, entry := range entries {
		names[entry.Name] = true
	}
	if !names[".config"] || !names["_.config"] || len(names) != 2 {
		t.Fatalf("listed names = %v", names)
	}

	mock.mu.Lock()
	dotRaw, _ := mock.findByName(10, 0, "_.config")
	underRaw, _ := mock.findByName(10, 0, "__.config")
	fileCount := len(mock.files)
	mock.mu.Unlock()
	if !bytes.Equal(dotRaw.Data, dotContent) || !bytes.Equal(underRaw.Data, underContent) || fileCount != 2 {
		t.Fatalf("remote raw files: count=%d dot=%q under=%q", fileCount, dotRaw.Data, underRaw.Data)
	}
}

func TestWPSLegacyHiddenRemoteNameStaysCompatible(t *testing.T) {
	mock, server := newMockWPS(t)
	legacy := mock.addFile(10, 0, "_.env", false, []byte("legacy-env"))
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	ctx := context.Background()

	entry, err := client.Stat(ctx, "我的云文档/.env")
	if err != nil || entry.RemoteID != fmtID(legacy.ID) || entry.Name != ".env" {
		t.Fatalf("stat legacy .env = %+v err=%v", entry, err)
	}
	reader, err := client.Open(ctx, "我的云文档/.env", 0)
	if err != nil {
		t.Fatalf("open legacy .env: %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "legacy-env" {
		t.Fatalf("legacy .env content = %q", data)
	}
	// A local file literally named _.<name> must not resolve to the legacy
	// remote name that belongs to .<name>.
	if _, err := client.Stat(ctx, "我的云文档/_.env"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("stat _.env against legacy remote raw name = %v, want ErrNotFound", err)
	}

	updated := []byte("updated-env")
	updatedEntry, err := client.Put(ctx, "我的云文档/.env", bytes.NewReader(updated), int64(len(updated)), time.Time{})
	if err != nil || updatedEntry.RemoteID != entry.RemoteID {
		t.Fatalf("put .env update = %+v err=%v", updatedEntry, err)
	}
	mock.mu.Lock()
	fileCount := len(mock.files)
	_, legacyNow, _ := mock.findID(legacy.ID)
	mock.mu.Unlock()
	if fileCount != 1 || legacyNow.Name != "_.env" || !bytes.Equal(legacyNow.Data, updated) {
		t.Fatalf("legacy update created extra files: count=%d legacy=%+v", fileCount, legacyNow)
	}

	underContent := []byte("literal-underscore-env")
	underEntry, err := client.Put(ctx, "我的云文档/_.env", bytes.NewReader(underContent), int64(len(underContent)), time.Time{})
	if err != nil {
		t.Fatalf("put _.env: %v", err)
	}
	if underEntry.RemoteID == entry.RemoteID {
		t.Fatal("_.env overwrote legacy .env")
	}
	reader, err = client.Open(ctx, "我的云文档/.env", 0)
	if err != nil {
		t.Fatalf("reopen .env: %v", err)
	}
	data, _ = io.ReadAll(reader)
	_ = reader.Close()
	if !bytes.Equal(data, updated) {
		t.Fatalf(".env content after _.env upload = %q", data)
	}
	reader, err = client.Open(ctx, "我的云文档/_.env", 0)
	if err != nil {
		t.Fatalf("open _.env: %v", err)
	}
	data, _ = io.ReadAll(reader)
	_ = reader.Close()
	if !bytes.Equal(data, underContent) {
		t.Fatalf("_.env content = %q", data)
	}
}

func fmtID(id int64) string {
	return strconv.FormatInt(id, 10)
}
