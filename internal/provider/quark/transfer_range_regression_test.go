package quark

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"
)

// ignoreRangeTransport strips the Range header so the test server behaves like
// a CDN that ignores range requests and always answers with HTTP 200.
type ignoreRangeTransport struct {
	base http.RoundTripper
}

func (t ignoreRangeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.Header.Del("Range")
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func TestDownloadSegmentsWhenServerIgnoresRange(t *testing.T) {
	srv := newTestQuarkServer(t)
	data := bytes.Repeat([]byte("a"), 8192)
	fid := srv.addFile(RootFID, "file.bin", data, time.Now().UnixMilli())
	client := srv.newClient()
	client.downloadSegmentBytes = 2048
	client.httpClient.Transport = ignoreRangeTransport{base: client.httpClient.Transport}
	client.streamClient.Transport = ignoreRangeTransport{base: client.streamClient.Transport}

	for _, offset := range []int64{0, 2048, 3000, 5000} {
		rc, err := client.Download(context.Background(), fid, offset)
		if err != nil {
			t.Fatalf("download offset %d: %v", offset, err)
		}
		got, readErr := io.ReadAll(rc)
		_ = rc.Close()
		if readErr != nil {
			t.Fatalf("offset %d: received %d of %d bytes, err=%v", offset, len(got), len(data)-int(offset), readErr)
		}
		if !bytes.Equal(got, data[offset:]) {
			t.Fatalf("offset %d: payload mismatch: got %d bytes", offset, len(got))
		}
	}
}

func TestOpenDownloadStreamRangeIgnoredTotalIsFullLength(t *testing.T) {
	srv := newTestQuarkServer(t)
	data := bytes.Repeat([]byte("b"), 4096)
	fid := srv.addFile(RootFID, "file.bin", data, time.Now().UnixMilli())
	client := srv.newClient()
	client.httpClient.Transport = ignoreRangeTransport{base: client.httpClient.Transport}
	client.streamClient.Transport = ignoreRangeTransport{base: client.streamClient.Transport}

	body, total, err := client.openDownloadStream(context.Background(), fid, 1000, 2000)
	if err != nil {
		t.Fatalf("openDownloadStream: %v", err)
	}
	got, readErr := io.ReadAll(body)
	_ = body.Close()
	if readErr != nil {
		t.Fatalf("read body: %v", readErr)
	}
	if !bytes.Equal(got, data[1000:]) {
		t.Fatalf("body = %d bytes, want %d", len(got), len(data)-1000)
	}
	if total != int64(len(data)) {
		t.Fatalf("total = %d, want full length %d", total, len(data))
	}
}
