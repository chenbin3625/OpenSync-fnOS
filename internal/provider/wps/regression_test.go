package wps

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
