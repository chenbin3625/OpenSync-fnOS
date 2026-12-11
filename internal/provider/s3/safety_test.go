// Copyright 2026 opensync Contributors
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestResumeReuploadsChangedPart(t *testing.T) {
	mock := newMockS3Server(t, "review-bucket")
	mock.failUploadPartHook = func(partNum int, attempt int) (int, string, string) {
		if partNum == 2 && attempt == 1 {
			return http.StatusInternalServerError, "InternalError", "simulated interrupted upload"
		}
		return 0, "", ""
	}
	client := newTestClient(t, mock, func(options *Options) {
		options.MinPartSize = 128 << 10
		options.ChunkSize = 128 << 10
		options.UploadConcurrency = 1
	})
	ctx := provider.WithUploadResumePath(context.Background(), filepath.Join(t.TempDir(), "resume.json"))
	const key = "archive.bin"
	data := makePatternBytes(300<<10, 19)
	start := time.Now()
	if _, err := client.Put(ctx, key, bytes.NewReader(data), int64(len(data)), start); err == nil {
		t.Fatal("expected an interrupted first upload")
	}
	index := 96 << 10
	data[index] ^= 0xff
	if _, err := client.Put(ctx, key, bytes.NewReader(data), int64(len(data)), start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	got := mock.objects[key].data[index]
	firstPartUploads := mock.partUploadCounts[1]
	mock.mu.Unlock()
	if got != data[index] {
		t.Errorf("successful resume stored stale byte at offset %d (first part uploaded %d time)", index, firstPartUploads)
	}
}

type truncatedCopyTransport struct {
	base http.RoundTripper
}

func (transport truncatedCopyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("X-Amz-Copy-Source") != "" {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       brokenCopyBody{},
			Header:     make(http.Header),
			Request:    req,
		}, nil
	}
	return transport.base.RoundTrip(req)
}

type brokenCopyBody struct{}

func (brokenCopyBody) Read([]byte) (int, error) {
	return 0, errors.New("simulated connection failure after CopyObject response headers")
}
func (brokenCopyBody) Close() error { return nil }

func TestIncompleteCopyPreservesSource(t *testing.T) {
	ctx := context.Background()
	mock := newMockS3Server(t, "review-bucket")
	client := newTestClient(t, mock, func(options *Options) {
		base := options.HTTPClient.Transport
		options.HTTPClient = &http.Client{Transport: truncatedCopyTransport{base: base}}
	})
	if _, err := client.Put(ctx, "before.txt", strings.NewReader("safe"), 4, time.Now()); err != nil {
		t.Fatal(err)
	}
	moveErr := client.Move(ctx, "before.txt", "after.txt")
	_, sourceErr := client.Stat(ctx, "before.txt")
	_, destErr := client.Stat(ctx, "after.txt")
	if moveErr == nil && errors.Is(sourceErr, provider.ErrNotFound) && errors.Is(destErr, provider.ErrNotFound) {
		t.Error("Move returned success after deleting the source even though CopyObject never created the destination")
	}
}

func TestMoveUsesMultipartCopyAboveSingleCopyLimit(t *testing.T) {
	ctx := context.Background()
	mock := newMockS3Server(t, "review-bucket")
	client := newTestClient(t, mock, func(options *Options) {
		options.MinPartSize = 1
		options.ChunkSize = 2
	})
	data := []byte("abcdefgh")
	if _, err := client.putObject(ctx, "large.bin", data, ""); err != nil {
		t.Fatal(err)
	}
	client.singleCopyLimit = 1

	if err := client.Move(ctx, "large.bin", "moved.bin"); err != nil {
		t.Fatal(err)
	}
	assertRemoteContent(t, client, "moved.bin", data)
	if _, err := client.Stat(ctx, "large.bin"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("source after successful multipart move = %v, want ErrNotFound", err)
	}
	mock.mu.Lock()
	copyCalls, partCopyCalls := mock.copyObjectCalls, mock.uploadPartCopyCalls
	mock.mu.Unlock()
	if copyCalls != 0 || partCopyCalls < 2 {
		t.Fatalf("multipart move calls: CopyObject=%d UploadPartCopy=%d", copyCalls, partCopyCalls)
	}
}

func TestCopyObjectTooLargeFallsBackToMultipart(t *testing.T) {
	ctx := context.Background()
	mock := newMockS3Server(t, "review-bucket")
	mock.copyObjectErrorStatus = http.StatusBadRequest
	mock.copyObjectErrorCode = "EntityTooLarge"
	client := newTestClient(t, mock, func(options *Options) {
		options.MinPartSize = 1
		options.ChunkSize = 2
	})
	data := []byte("abcdefgh")
	if _, err := client.putObject(ctx, "large.bin", data, ""); err != nil {
		t.Fatal(err)
	}

	if err := client.Move(ctx, "large.bin", "moved.bin"); err != nil {
		t.Fatal(err)
	}
	assertRemoteContent(t, client, "moved.bin", data)
	mock.mu.Lock()
	copyCalls, partCopyCalls := mock.copyObjectCalls, mock.uploadPartCopyCalls
	mock.mu.Unlock()
	if copyCalls != 1 || partCopyCalls < 2 {
		t.Fatalf("fallback calls: CopyObject=%d UploadPartCopy=%d", copyCalls, partCopyCalls)
	}
}

func TestMultipartCopyFailureAbortsAndPreservesSource(t *testing.T) {
	ctx := context.Background()
	mock := newMockS3Server(t, "review-bucket")
	mock.failUploadPartCopyPart = 2
	client := newTestClient(t, mock, func(options *Options) {
		options.MinPartSize = 1
		options.ChunkSize = 2
	})
	data := []byte("abcdefgh")
	if _, err := client.putObject(ctx, "large.bin", data, ""); err != nil {
		t.Fatal(err)
	}
	client.singleCopyLimit = 1

	if err := client.Move(ctx, "large.bin", "moved.bin"); err == nil {
		t.Fatal("expected multipart copy failure")
	}
	assertRemoteContent(t, client, "large.bin", data)
	if _, err := client.Stat(ctx, "moved.bin"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("destination after failed copy = %v, want ErrNotFound", err)
	}
	mock.mu.Lock()
	aborted := len(mock.abortedUploads)
	active := len(mock.uploads)
	mock.mu.Unlock()
	if aborted != 1 || active != 0 {
		t.Fatalf("multipart abort state: aborted=%d active=%d", aborted, active)
	}
}

func TestMultipartCopyUnsupportedReturnsErrUnsupported(t *testing.T) {
	ctx := context.Background()
	mock := newMockS3Server(t, "review-bucket")
	mock.uploadPartCopyUnsupported = true
	client := newTestClient(t, mock, func(options *Options) {
		options.MinPartSize = 1
		options.ChunkSize = 2
	})
	data := []byte("abcdefgh")
	if _, err := client.putObject(ctx, "large.bin", data, ""); err != nil {
		t.Fatal(err)
	}
	client.singleCopyLimit = 1

	err := client.Move(ctx, "large.bin", "moved.bin")
	if !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("Move error = %v, want ErrUnsupported", err)
	}
	assertRemoteContent(t, client, "large.bin", data)
	if _, statErr := client.Stat(ctx, "moved.bin"); !errors.Is(statErr, provider.ErrNotFound) {
		t.Fatalf("destination after unsupported copy = %v, want ErrNotFound", statErr)
	}
}

func TestDirectoryMoveUsesMultipartCopy(t *testing.T) {
	ctx := context.Background()
	mock := newMockS3Server(t, "review-bucket")
	client := newTestClient(t, mock, func(options *Options) {
		options.MinPartSize = 1
		options.ChunkSize = 2
	})
	for key, data := range map[string][]byte{
		"source/a.bin":     []byte("abcdefgh"),
		"source/sub/b.bin": []byte("ijklmnop"),
	} {
		if _, err := client.putObject(ctx, key, data, ""); err != nil {
			t.Fatal(err)
		}
	}
	client.singleCopyLimit = 1

	if err := client.Move(ctx, "source", "dest"); err != nil {
		t.Fatal(err)
	}
	assertRemoteContent(t, client, "dest/a.bin", []byte("abcdefgh"))
	assertRemoteContent(t, client, "dest/sub/b.bin", []byte("ijklmnop"))
	mock.mu.Lock()
	partCopyCalls := mock.uploadPartCopyCalls
	mock.mu.Unlock()
	if partCopyCalls < 2 {
		t.Fatalf("directory move UploadPartCopy calls = %d", partCopyCalls)
	}
}

func TestNewHTTPClientWithOptionsDisableHTTP2(t *testing.T) {
	client, err := provider.NewHTTPClientWithOptions(provider.HTTPClientOptions{
		ProxyURL:     "direct",
		Timeout:      time.Second,
		DisableHTTP2: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport == nil {
		t.Fatalf("transport = %T, want *http.Transport", client.Transport)
	}
	if transport.ForceAttemptHTTP2 {
		t.Fatal("DisableHTTP2 left ForceAttemptHTTP2 enabled")
	}
	if transport.TLSNextProto == nil || len(transport.TLSNextProto) != 0 {
		t.Fatalf("DisableHTTP2 TLSNextProto = %#v, want empty map", transport.TLSNextProto)
	}
}

func TestPutPreservesTrailingSpaceInKey(t *testing.T) {
	ctx := context.Background()
	mock := newMockS3Server(t, "review-bucket")
	client := newTestClient(t, mock, nil)
	if _, err := client.Put(ctx, "a.txt", strings.NewReader("first"), 5, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Put(ctx, "a.txt ", strings.NewReader("second"), 6, time.Now()); err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.objects) == 1 && string(mock.objects["a.txt"].data) == "second" {
		t.Error("two successful PUTs with distinct names wrote the same S3 key")
	}
}

func TestDeleteRemovesDirectoryMarker(t *testing.T) {
	ctx := context.Background()
	mock := newMockS3Server(t, "review-bucket")
	client := newTestClient(t, mock, func(options *Options) { options.DirectoryMarkers = true })
	if _, err := client.Mkdir(ctx, "empty"); err != nil {
		t.Fatal(err)
	}
	if err := client.Delete(ctx, "empty"); err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if _, ok := mock.objects["empty/"]; ok {
		t.Error("successful S3 Delete left the directory marker in place")
	}
}
