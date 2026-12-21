package guangyapan

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type httpStatusCodeError int

func (e httpStatusCodeError) Error() string       { return fmt.Sprintf("http status %d", int(e)) }
func (e httpStatusCodeError) HttpStatusCode() int { return int(e) }

type gotStatusError int

func (e gotStatusError) Error() string { return fmt.Sprintf("got status %d", int(e)) }
func (e gotStatusError) Got() int      { return int(e) }

func TestOSSUploadSinglePartSuccess(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), 128)
	var (
		mu          sync.Mutex
		calls       int
		gotMethod   string
		gotPath     string
		gotAuth     string
		gotToken    string
		gotCL       int64
		gotBody     []byte
		progressSum int64
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		calls++
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotToken = r.Header.Get("X-Oss-Security-Token")
		gotCL = r.ContentLength
		gotBody = body
		mu.Unlock()
		w.Header().Set("ETag", `"single-etag"`)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	uploader := newAliyunOSSUploader(srv.Client(), nil)
	err := uploader.Upload(
		context.Background(),
		ossCredentials{
			BucketName:      "bucket",
			Endpoint:        srv.URL,
			ObjectPath:      "dir/object.bin",
			AccessKeyID:     "ak",
			SecretAccessKey: "sk",
			SessionToken:    "sts-token",
		},
		"dir/object.bin",
		bytes.NewReader(payload),
		int64(len(payload)),
		1<<20,
		1,
		nil,
		func(n int64) { progressSum += n },
	)
	if err != nil {
		t.Fatalf("Upload error = %v, want nil", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("OSS requests = %d, want 1", calls)
	}
	if gotMethod != http.MethodPut || gotPath != "/bucket/dir/object.bin" {
		t.Fatalf("request = %s %s, want PUT /bucket/dir/object.bin", gotMethod, gotPath)
	}
	if !strings.HasPrefix(gotAuth, "OSS ak:") {
		t.Fatalf("Authorization = %q, want V1 header starting with %q", gotAuth, "OSS ak:")
	}
	if gotToken != "sts-token" {
		t.Fatalf("X-Oss-Security-Token = %q, want %q", gotToken, "sts-token")
	}
	if gotCL != int64(len(payload)) {
		t.Fatalf("Content-Length = %d, want %d", gotCL, len(payload))
	}
	if !bytes.Equal(gotBody, payload) {
		t.Fatalf("uploaded body mismatch: got %d bytes, want %d bytes", len(gotBody), len(payload))
	}
	if progressSum != int64(len(payload)) {
		t.Fatalf("progress sum = %d, want %d", progressSum, len(payload))
	}
}

func TestOSSUploadMultipartSuccess(t *testing.T) {
	const partSize = int64(1 << 20)
	payload := make([]byte, int(2*partSize+512))
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	var (
		mu              sync.Mutex
		phaseOrder      []string
		initiateCalls   int
		partBodies      = make(map[int][]byte)
		partETags       = make(map[int]string)
		partCLs         = make(map[int]int64)
		completeCalls   int
		completePayload oss.CompleteMultipartUpload
		progressSum     atomic.Int64
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); !strings.HasPrefix(auth, "OSS ak:") {
			t.Errorf("Authorization = %q, want V1 header starting with %q", auth, "OSS ak:")
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			mu.Lock()
			initiateCalls++
			phaseOrder = append(phaseOrder, "initiate")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<InitiateMultipartUploadResult>
  <Bucket>bucket</Bucket>
  <Key>dir/large.bin</Key>
  <UploadId>upload-123</UploadId>
</InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut && r.URL.Query().Get("uploadId") == "upload-123":
			partNum, err := strconv.Atoi(r.URL.Query().Get("partNumber"))
			if err != nil {
				t.Errorf("invalid partNumber %q: %v", r.URL.Query().Get("partNumber"), err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read part %d body: %v", partNum, err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			etag := fmt.Sprintf(`"etag-%d"`, partNum)
			mu.Lock()
			phaseOrder = append(phaseOrder, "part")
			partBodies[partNum] = body
			partETags[partNum] = etag
			partCLs[partNum] = r.ContentLength
			mu.Unlock()
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") == "upload-123":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read complete body: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			var parsed oss.CompleteMultipartUpload
			if err := xml.Unmarshal(body, &parsed); err != nil {
				t.Errorf("unmarshal CompleteMultipartUpload XML %q: %v", string(body), err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			completeCalls++
			phaseOrder = append(phaseOrder, "complete")
			completePayload = parsed
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<CompleteMultipartUploadResult>
  <Location>http://bucket.oss/dir/large.bin</Location>
  <Bucket>bucket</Bucket>
  <Key>dir/large.bin</Key>
  <ETag>"final-etag"</ETag>
</CompleteMultipartUploadResult>`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	uploader := newAliyunOSSUploader(srv.Client(), nil)
	err := uploader.Upload(
		context.Background(),
		ossCredentials{
			BucketName:      "bucket",
			Endpoint:        srv.URL,
			ObjectPath:      "dir/large.bin",
			AccessKeyID:     "ak",
			SecretAccessKey: "sk",
		},
		"dir/large.bin",
		bytes.NewReader(payload),
		int64(len(payload)),
		partSize,
		2,
		nil,
		func(n int64) { progressSum.Add(n) },
	)
	if err != nil {
		t.Fatalf("Upload error = %v, want nil", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if initiateCalls != 1 || len(partBodies) != 3 || completeCalls != 1 {
		t.Fatalf("calls initiate=%d parts=%d complete=%d, want 1/3/1", initiateCalls, len(partBodies), completeCalls)
	}
	wantPhases := []string{"initiate", "part", "part", "part", "complete"}
	if len(phaseOrder) != len(wantPhases) {
		t.Fatalf("phaseOrder = %v, want %v", phaseOrder, wantPhases)
	}
	for i := range wantPhases {
		if phaseOrder[i] != wantPhases[i] {
			t.Fatalf("phaseOrder = %v, want %v", phaseOrder, wantPhases)
		}
	}
	if len(completePayload.Parts) != 3 {
		t.Fatalf("complete parts = %+v, want 3 parts", completePayload.Parts)
	}
	for i := 0; i < 3; i++ {
		partNum := i + 1
		offset := int64(i) * partSize
		end := offset + partSize
		if end > int64(len(payload)) {
			end = int64(len(payload))
		}
		wantSlice := payload[offset:end]
		if partCLs[partNum] != int64(len(wantSlice)) {
			t.Fatalf("part %d Content-Length = %d, want %d", partNum, partCLs[partNum], len(wantSlice))
		}
		if !bytes.Equal(partBodies[partNum], wantSlice) {
			t.Fatalf("part %d body mismatch", partNum)
		}
		gotPart := completePayload.Parts[i]
		if gotPart.PartNumber != int32(partNum) {
			t.Fatalf("complete part[%d].PartNumber = %d, want %d", i, gotPart.PartNumber, partNum)
		}
		if gotPart.ETag == nil || *gotPart.ETag != partETags[partNum] {
			t.Fatalf("complete part[%d].ETag = %v, want %q", i, gotPart.ETag, partETags[partNum])
		}
	}
	if got := progressSum.Load(); got != int64(len(payload)) {
		t.Fatalf("progress sum = %d, want %d", got, len(payload))
	}
}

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
		{name: "service pointer", err: &oss.ServiceError{StatusCode: http.StatusTooManyRequests}, wantRate: true},
		{name: "http status code", err: httpStatusCodeError(http.StatusTooManyRequests), wantRate: true},
		{name: "got status", err: gotStatusError(http.StatusTooManyRequests), wantRate: true},
		{name: "server error", err: &oss.ServiceError{StatusCode: http.StatusInternalServerError}},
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
