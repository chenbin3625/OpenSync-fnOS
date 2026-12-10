package guangyapan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestOSSUpload429TriggersSharedPacerCooldown(t *testing.T) {
	pacer := provider.NewAdaptivePacer(100, 2)
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	uploader := newAliyunOSSUploader(srv.Client(), pacer)
	payload := bytes.Repeat([]byte("x"), 32)
	err := uploader.Upload(
		context.Background(),
		ossCredentials{
			BucketName:      "bucket",
			Endpoint:        srv.URL,
			ObjectPath:      "object",
			AccessKeyID:     "ak",
			SecretAccessKey: "sk",
		},
		"object",
		bytes.NewReader(payload),
		int64(len(payload)),
		1<<20,
		1,
		nil,
		nil,
	)
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("Upload error = %v, want ErrRateLimited", err)
	}
	if pacer.CooldownRemaining() <= 0 {
		t.Fatalf("expected shared pacer cooldown after OSS 429")
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 1 {
		t.Fatalf("OSS requests = %d, want 1", requests)
	}
}

func TestOSSClassifyErrorMaps429(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantRate bool
	}{
		{name: "service value", err: oss.ServiceError{StatusCode: http.StatusTooManyRequests}, wantRate: true},
		{name: "service pointer", err: &oss.ServiceError{StatusCode: http.StatusTooManyRequests}, wantRate: true},
		{name: "unexpected status", err: oss.CheckRespCode(http.StatusTooManyRequests, []int{http.StatusOK}), wantRate: true},
		{name: "server error", err: oss.ServiceError{StatusCode: http.StatusInternalServerError}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pacer := provider.NewAdaptivePacer(10, 2)
			uploader := &aliyunOSSUploader{pacer: pacer}
			got := uploader.classifyError(tc.err)
			if tc.wantRate {
				if !errors.Is(got, provider.ErrRateLimited) {
					t.Fatalf("classifyError(%v) = %v, want ErrRateLimited", tc.err, got)
				}
				if pacer.CooldownRemaining() <= 0 {
					t.Fatalf("expected pacer cooldown for %v", tc.err)
				}
				return
			}
			if !errors.Is(got, tc.err) {
				t.Fatalf("classifyError(%v) = %v, want original error", tc.err, got)
			}
		})
	}
}

func TestOSSUploadMultipart429Aborts(t *testing.T) {
	var mu sync.Mutex
	var initiateCalls, partCalls, abortCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			mu.Lock()
			initiateCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<InitiateMultipartUploadResult>
  <Bucket>bucket</Bucket>
  <Key>object</Key>
  <UploadId>upload-1</UploadId>
</InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut:
			mu.Lock()
			partCalls++
			mu.Unlock()
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusTooManyRequests)
		case r.Method == http.MethodDelete:
			mu.Lock()
			abortCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	uploader := newAliyunOSSUploader(srv.Client(), nil)
	payload := bytes.Repeat([]byte("y"), 2<<20)
	err := uploader.Upload(
		context.Background(),
		ossCredentials{
			BucketName:      "bucket",
			Endpoint:        srv.URL,
			ObjectPath:      "object",
			AccessKeyID:     "ak",
			SecretAccessKey: "sk",
		},
		"object",
		bytes.NewReader(payload),
		int64(len(payload)),
		1<<20,
		1,
		nil,
		nil,
	)
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("Upload error = %v, want ErrRateLimited", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if initiateCalls != 1 || partCalls < 1 || abortCalls != 1 {
		t.Fatalf("calls initiate=%d part=%d abort=%d, want 1/>=1/1", initiateCalls, partCalls, abortCalls)
	}
}
