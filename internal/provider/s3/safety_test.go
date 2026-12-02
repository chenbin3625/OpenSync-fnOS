// Copyright 2026 fn-cloudsync Contributors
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

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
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
