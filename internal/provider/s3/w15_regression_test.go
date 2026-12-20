// Copyright 2026 opensync Contributors
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestListPartsStopsOnRepeatedAndNonAdvancingMarkers(t *testing.T) {
	cases := []struct {
		name      string
		pages     []string
		wantError string
	}{
		{
			name: "repeated marker",
			pages: []string{
				`<ListPartsResult><IsTruncated>true</IsTruncated><NextPartNumberMarker>2</NextPartNumberMarker><Part><PartNumber>1</PartNumber><ETag>"e1"</ETag></Part><Part><PartNumber>2</PartNumber><ETag>"e2"</ETag></Part></ListPartsResult>`,
				`<ListPartsResult><IsTruncated>true</IsTruncated><NextPartNumberMarker>2</NextPartNumberMarker><Part><PartNumber>2</PartNumber><ETag>"e2"</ETag></Part></ListPartsResult>`,
			},
			wantError: "repeated part marker",
		},
		{
			name: "backward marker",
			pages: []string{
				`<ListPartsResult><IsTruncated>true</IsTruncated><NextPartNumberMarker>3</NextPartNumberMarker><Part><PartNumber>3</PartNumber><ETag>"e3"</ETag></Part></ListPartsResult>`,
				`<ListPartsResult><IsTruncated>true</IsTruncated><NextPartNumberMarker>2</NextPartNumberMarker><Part><PartNumber>2</PartNumber><ETag>"e2"</ETag></Part></ListPartsResult>`,
			},
			wantError: "did not advance",
		},
		{
			name: "repeated part numbers with advancing marker",
			pages: []string{
				`<ListPartsResult><IsTruncated>true</IsTruncated><NextPartNumberMarker>2</NextPartNumberMarker><Part><PartNumber>2</PartNumber><ETag>"e2"</ETag></Part></ListPartsResult>`,
				`<ListPartsResult><IsTruncated>true</IsTruncated><NextPartNumberMarker>3</NextPartNumberMarker><Part><PartNumber>2</PartNumber><ETag>"e2"</ETag></Part></ListPartsResult>`,
			},
			wantError: "part numbers did not advance",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				idx := int(calls.Add(1)) - 1
				if idx >= len(tc.pages) {
					t.Errorf("listParts did not terminate after %d pages (hit %d)", len(tc.pages), idx+1)
					idx = len(tc.pages) - 1
				}
				w.Header().Set("Content-Type", "application/xml")
				_, _ = io.WriteString(w, tc.pages[idx])
			}))
			defer srv.Close()

			forcePath := true
			c, err := NewClient(Options{
				Endpoint:        srv.URL,
				Bucket:          "b",
				AccessKeyID:     "ak",
				SecretAccessKey: "sk",
				ForcePathStyle:  &forcePath,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = c.listParts(context.Background(), "obj", "up-1")
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("listParts err = %v, want substring %q", err, tc.wantError)
			}
			if got := int(calls.Load()); got != len(tc.pages) {
				t.Fatalf("listParts made %d calls, want %d", got, len(tc.pages))
			}
		})
	}
}

func TestMoveUsesBoundedEmptinessChecks(t *testing.T) {
	var (
		mu              sync.Mutex
		dstListMaxKeys  []string
		srcPostMaxKeys  []string
		deletedSrcCount int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			http.NotFound(w, r)
		case http.MethodGet:
			prefix := r.URL.Query().Get("prefix")
			maxKeys := r.URL.Query().Get("max-keys")
			mu.Lock()
			deleted := deletedSrcCount
			if prefix == "dst/" {
				dstListMaxKeys = append(dstListMaxKeys, maxKeys)
			} else if prefix == "src/" && deleted > 0 {
				srcPostMaxKeys = append(srcPostMaxKeys, maxKeys)
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			if prefix == "src/" && deleted == 0 {
				_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>src/a.txt</Key><ETag>"e1"</ETag><Size>3</Size></Contents></ListBucketResult>`)
				return
			}
			_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
		case http.MethodPut:
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"e1"</ETag></CopyObjectResult>`)
		case http.MethodDelete:
			mu.Lock()
			deletedSrcCount++
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	forcePath := true
	c, err := NewClient(Options{
		Endpoint:        srv.URL,
		Bucket:          "b",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		ForcePathStyle:  &forcePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Move(context.Background(), "src", "dst"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dstListMaxKeys) != 1 || dstListMaxKeys[0] != "1" {
		t.Fatalf("dst emptiness max-keys = %v, want [1]", dstListMaxKeys)
	}
	if len(srcPostMaxKeys) != 1 || srcPostMaxKeys[0] != "1" {
		t.Fatalf("post-move src emptiness max-keys = %v, want [1]", srcPostMaxKeys)
	}
}

func TestCopyObjectMultipartRunsInParallel(t *testing.T) {
	var (
		inFlight atomic.Int32
		maxInFly atomic.Int32
	)
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	var releaseOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>up-par</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut && r.URL.Query().Has("partNumber"):
			cur := inFlight.Add(1)
			for {
				prev := maxInFly.Load()
				if cur <= prev || maxInFly.CompareAndSwap(prev, cur) {
					break
				}
			}
			started <- struct{}{}
			if cur >= 2 {
				releaseOnce.Do(func() { close(release) })
			}
			select {
			case <-release:
			case <-time.After(2 * time.Second):
			}
			inFlight.Add(-1)
			pn := r.URL.Query().Get("partNumber")
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, `<CopyPartResult><ETag>"p%s"</ETag></CopyPartResult>`, pn)
		case r.Method == http.MethodPost && r.URL.Query().Has("uploadId"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><ETag>"done"</ETag></CompleteMultipartUploadResult>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	forcePath := true
	c, err := NewClient(Options{
		Endpoint:          srv.URL,
		Bucket:            "b",
		AccessKeyID:       "ak",
		SecretAccessKey:   "sk",
		ForcePathStyle:    &forcePath,
		MinPartSize:       1,
		ChunkSize:         2,
		UploadConcurrency: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.copyObjectMultipart(context.Background(), "src.bin", "dst.bin", 6, `"src-etag"`); err != nil {
		t.Fatalf("copyObjectMultipart: %v", err)
	}
	if got := maxInFly.Load(); got < 2 {
		t.Fatalf("peak UploadPartCopy concurrency = %d, want >= 2", got)
	}
}

func TestUploadSeekableMultipartSinglePassHashAndResume(t *testing.T) {
	data := []byte("part-one-data-and-part-two-data")
	var (
		mu       sync.Mutex
		partHash = map[int]string{}
		uploaded = map[int]string{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>up-r1</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodGet && r.URL.Query().Has("uploadId"):
			mu.Lock()
			var b strings.Builder
			b.WriteString(`<ListPartsResult><IsTruncated>false</IsTruncated>`)
			for pn, etag := range uploaded {
				fmt.Fprintf(&b, `<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>`, pn, etag)
			}
			b.WriteString(`</ListPartsResult>`)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, b.String())
		case r.Method == http.MethodPut && r.URL.Query().Has("partNumber"):
			pn, _ := strconv.Atoi(r.URL.Query().Get("partNumber"))
			payload, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(payload)
			wantSHA := hex.EncodeToString(sum[:])
			if gotSHA := r.Header.Get("X-Amz-Content-Sha256"); gotSHA != wantSHA {
				t.Errorf("part %d X-Amz-Content-Sha256 = %q, want %q", pn, gotSHA, wantSHA)
			}
			etag := fmt.Sprintf(`"e-%d"`, pn)
			mu.Lock()
			partHash[pn] = wantSHA
			uploaded[pn] = etag
			mu.Unlock()
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Query().Has("uploadId"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><ETag>"final"</ETag></CompleteMultipartUploadResult>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	forcePath := true
	c, err := NewClient(Options{
		Endpoint:          srv.URL,
		Bucket:            "b",
		AccessKeyID:       "ak",
		SecretAccessKey:   "sk",
		ForcePathStyle:    &forcePath,
		MinPartSize:       1,
		ChunkSize:         8,
		UploadConcurrency: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	resumePath := filepath.Join(t.TempDir(), "resume.json")
	if _, err := c.uploadSeekableMultipart(context.Background(), "k.bin", bytes.NewReader(data), int64(len(data)), resumePath); err != nil {
		t.Fatalf("uploadSeekableMultipart: %v", err)
	}
	if len(uploaded) != 4 {
		t.Fatalf("uploaded parts = %d, want 4", len(uploaded))
	}
	// Verify pre-saved partial record skips verified parts cleanly on resume.
	resumePath2 := filepath.Join(t.TempDir(), "resume2.json")
	p1Sum := sha256.Sum256(data[:8])
	rec := s3ResumeRecord{
		Bucket:   "b",
		Key:      "k2.bin",
		UploadID: "up-r1",
		PartSize: 8,
		FileSize: int64(len(data)),
		HeadHash: func() string { h, _ := computeHeadHash(bytes.NewReader(data), int64(len(data))); return h }(),
		Parts:    map[int]s3ResumePart{1: {ETag: `"e-1"`, SHA256: hex.EncodeToString(p1Sum[:])}},
	}
	if err := saveResumeRecord(resumePath2, rec); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	clear(uploaded)
	uploaded[1] = `"e-1"`
	clear(partHash)
	mu.Unlock()
	if _, err := c.uploadSeekableMultipart(context.Background(), "k2.bin", bytes.NewReader(data), int64(len(data)), resumePath2); err != nil {
		t.Fatalf("resumed uploadSeekableMultipart: %v", err)
	}
	if _, exists := partHash[1]; exists {
		t.Fatal("verified part 1 was re-uploaded on resume")
	}
}

func TestDeleteUsesBatchDeleteObjectsAndFallsBackOn405(t *testing.T) {
	for _, fallbackStatus := range []int{0, http.StatusMethodNotAllowed, http.StatusNotImplemented} {
		t.Run(fmt.Sprintf("status=%d", fallbackStatus), func(t *testing.T) {
			var (
				mu            sync.Mutex
				batchCalls    int
				singleDeletes []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodHead:
					http.NotFound(w, r)
				case r.Method == http.MethodGet:
					w.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>dir/a.txt</Key></Contents><Contents><Key>dir/b.txt</Key></Contents></ListBucketResult>`)
				case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
					mu.Lock()
					batchCalls++
					mu.Unlock()
					if r.Header.Get("Content-MD5") == "" {
						t.Error("DeleteObjects missing Content-MD5")
					}
					if fallbackStatus != 0 {
						w.WriteHeader(fallbackStatus)
						return
					}
					var req deleteObjectsRequest
					body, _ := io.ReadAll(r.Body)
					if err := xml.Unmarshal(body, &req); err != nil || len(req.Objects) != 2 {
						t.Errorf("bad DeleteObjects body: %q err=%v", body, err)
					}
					w.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(w, `<DeleteResult></DeleteResult>`)
				case r.Method == http.MethodDelete:
					mu.Lock()
					singleDeletes = append(singleDeletes, r.URL.Path)
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			forcePath := true
			c, err := NewClient(Options{
				Endpoint:        srv.URL,
				Bucket:          "b",
				AccessKeyID:     "ak",
				SecretAccessKey: "sk",
				ForcePathStyle:  &forcePath,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Delete(context.Background(), "dir"); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if batchCalls != 1 {
				t.Fatalf("batchCalls = %d, want 1", batchCalls)
			}
			if fallbackStatus == 0 && len(singleDeletes) != 0 {
				t.Fatalf("expected batch delete only, got single deletes %v", singleDeletes)
			}
			if fallbackStatus != 0 && len(singleDeletes) != 2 {
				t.Fatalf("expected 2 fallback single deletes, got %v", singleDeletes)
			}
		})
	}
}

func TestResolveForcePathStyleHuaweiOBSAndOwnsHTTP(t *testing.T) {
	u, _ := url.Parse("https://custom.example.com")
	if resolveForcePathStyle(nil, "huaweiobs", u) {
		t.Fatal("huaweiobs should default to virtual-host style")
	}
	callerHTTP := &http.Client{}
	c, err := NewClient(Options{
		Endpoint:        "https://s3.example.com",
		Bucket:          "b",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		HTTPClient:      callerHTTP,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.ownsHTTP {
		t.Fatal("ownsHTTP should be false when caller provides HTTPClient")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}
