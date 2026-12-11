package pan123

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// readSeekerOnly wraps *bytes.Reader while intentionally NOT implementing io.ReaderAt,
// exercising the mutex-protected seekReaderAt zero-spill upload path.
type readSeekerOnly struct {
	br *bytes.Reader
}

func (r *readSeekerOnly) Read(p []byte) (int, error)                { return r.br.Read(p) }
func (r *readSeekerOnly) Seek(off int64, whence int) (int64, error) { return r.br.Seek(off, whence) }

// readerOnly wraps io.Reader while intentionally implementing neither io.ReaderAt nor io.Seeker.
type readerOnly struct {
	r io.Reader
}

func (r readerOnly) Read(p []byte) (int, error) { return r.r.Read(p) }

func TestOpenAPIRejectsMissingListFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{}}`)
	}))
	defer server.Close()
	b, err := newOpenAPIBackend(Options{OpenAPIBaseURL: server.URL, AccessToken: "test"}, "test", 1, server.Client(), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := b.ListDir(context.Background(), 0); !errors.Is(err, ErrInconsistentListing) || len(entries) != 0 {
		t.Fatalf("listing without fields was accepted: %v (%v)", entries, err)
	}
}

func TestOpenAPIMultipartRejectsHTTPFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"message":"upstream unavailable"}`)
	}))
	defer server.Close()
	b, err := newOpenAPIBackend(Options{OpenAPIBaseURL: server.URL, AccessToken: "test"}, "test", 1, server.Client(), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var apiErr *openAPIError
	err = b.postMultipart(context.Background(), server.URL, openAPIUploadSlicePath, "test", nil, "file", "chunk.bin", strings.NewReader("data"), nil)
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("multipart upload error = %v, want HTTP 502", err)
	}
}

func TestOpenAPIRejectsEmptyNonterminalPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("lastFileId") == "" {
			_, _ = io.WriteString(w, `{"code":0,"data":{"lastFileId":101,"fileList":[{"fileId":101,"filename":"one.txt"}]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"lastFileId":102,"fileList":[]}}`)
	}))
	defer server.Close()
	b, err := newOpenAPIBackend(Options{OpenAPIBaseURL: server.URL, AccessToken: "test"}, "test", 1, server.Client(), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := b.ListDir(context.Background(), 0); !errors.Is(err, ErrInconsistentListing) || len(entries) != 0 {
		t.Fatalf("partial listing was accepted: %v (%v)", entries, err)
	}
}

func TestOpenAPIRestartsExpiredMultipartCompletion(t *testing.T) {
	var creates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/upload/v2/file/upload_complete":
			_, _ = io.WriteString(w, `{"code":400,"message":"preupload ID expired"}`)
		case "/upload/v2/file/create":
			creates.Add(1)
			_, _ = io.WriteString(w, `{"code":0,"data":{"fileID":123,"reuse":true}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	b, err := newOpenAPIBackend(Options{OpenAPIBaseURL: server.URL, AccessToken: "test"}, "test", 1, server.Client(), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.CreateTemp(t.TempDir(), "*.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	data := make([]byte, 2<<20)
	if _, err := file.Write(data); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(t.TempDir(), "resume.json")
	saveResumeJSON(statePath, openAPIResumeState{
		FileName: "big.bin", Size: int64(len(data)), MD5: md5Hex(data), PreuploadID: "stale",
		SliceSize: 1 << 20, Servers: []string{server.URL}, DoneSlices: []int64{1, 2},
	})
	opts := UploadFileOptions{File: file, Size: int64(len(data)), ResumeStatePath: statePath}
	if _, err := b.UploadFile(context.Background(), 0, "big.bin", opts, nil); err == nil || creates.Load() != 0 {
		t.Fatalf("expected stale completion before creating a new session: %v", err)
	}
	result, err := b.UploadFile(context.Background(), 0, "big.bin", opts, nil)
	if err != nil || creates.Load() != 1 || result == nil || result.FID != 123 {
		t.Fatalf("retry did not start a new session: %+v (%v)", result, err)
	}
}

func TestOpenAPI_AuthListMutationsDownloadAndUpload(t *testing.T) {
	ctx := context.Background()

	var (
		mu             sync.Mutex
		tokenIssued    int
		activeToken    = "tok-v1"
		force401Once   = true
		nextFID        = int64(200)
		filesByParent  = map[int64][]map[string]any{}
		storedPayload  = map[int64][]byte{}
		singleUploads  int
		sliceUploads   = map[int64][]byte{}
		completePolls  int
		directLinkHits int
	)

	helloData := []byte("hello-123pan-openapi-download")
	filesByParent[0] = []map[string]any{
		{
			"fileId":       int64(101),
			"filename":     "hello.txt",
			"type":         0,
			"size":         int64(len(helloData)),
			"etag":         md5Hex(helloData),
			"parentFileId": int64(0),
			"trashed":      0,
			"updateAt":     "2026-10-01 12:30:00",
		},
		{
			"fileId":       int64(102),
			"filename":     "deleted.txt",
			"type":         0,
			"size":         int64(5),
			"etag":         md5Hex([]byte("12345")),
			"parentFileId": int64(0),
			"trashed":      1, // must be filtered out even when API returns it
			"updateAt":     "2026-10-01 12:31:00",
		},
	}
	storedPayload[101] = helloData

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/access_token":
			tokenIssued++
			activeToken = fmt.Sprintf("tok-v%d", tokenIssued)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accessToken": activeToken,
					"expiredAt":   time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339),
				},
			})
			return

		case "/cdn/file":
			data := storedPayload[101]
			if rng := r.Header.Get("Range"); rng == "bytes=0-4" {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-4/%d", len(data)))
				w.Header().Set("Content-Length", "5")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data[:5])
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}

		if r.Header.Get("Platform") != openAPIPlatformHeader {
			http.Error(w, "missing platform", http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+activeToken {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "expired"})
			return
		}

		switch r.URL.Path {
		case "/api/v1/user/info":
			if force401Once {
				force401Once = false
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "token invalid"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"uid":            int64(888001),
					"nickname":       "OpenAPI测试号",
					"spaceUsed":      int64(1000),
					"spacePermanent": int64(5000),
					"spaceTemp":      int64(2000),
				},
			})

		case "/api/v2/file/list":
			pid, _ := strconv.ParseInt(r.URL.Query().Get("parentFileId"), 10, 64)
			list := filesByParent[pid]
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"lastFileId": int64(-1),
					"fileList":   list,
				},
			})

		case "/upload/v1/file/mkdir":
			var req struct {
				Name     string `json:"name"`
				ParentID int64  `json:"parentID"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			nextFID++
			id := nextFID
			filesByParent[req.ParentID] = append(filesByParent[req.ParentID], map[string]any{
				"fileId":       id,
				"filename":     req.Name,
				"type":         1,
				"size":         int64(0),
				"parentFileId": req.ParentID,
				"trashed":      0,
				"updateAt":     "2026-10-01 13:00:00",
			})
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"dirID": id}})

		case "/api/v1/file/download_info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"downloadUrl": srvURL + "/cdn/file"},
			})

		case "/api/v1/direct-link/url":
			directLinkHits++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"url": srvURL + "/cdn/file"},
			})

		case "/upload/v2/file/domain":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": []string{srvURL},
			})

		case "/upload/v2/file/single/create":
			_ = r.ParseMultipartForm(4 << 20)
			singleUploads++
			pid, _ := strconv.ParseInt(r.FormValue("parentFileID"), 10, 64)
			fname := r.FormValue("filename")
			etag := r.FormValue("etag")
			f, _, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			payload, _ := io.ReadAll(f)
			_ = f.Close()
			nextFID++
			id := nextFID
			storedPayload[id] = payload
			filesByParent[pid] = append(filesByParent[pid], map[string]any{
				"fileId":       id,
				"filename":     fname,
				"type":         0,
				"size":         int64(len(payload)),
				"etag":         etag,
				"parentFileId": pid,
				"trashed":      0,
				"updateAt":     "2026-10-01 14:00:00",
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"fileID": id, "completed": true},
			})

		case "/upload/v2/file/create":
			var req struct {
				ParentFileID int64  `json:"parentFileID"`
				Filename     string `json:"filename"`
				Etag         string `json:"etag"`
				Size         int64  `json:"size"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Filename == "rapid.bin" {
				nextFID++
				id := nextFID
				filesByParent[req.ParentFileID] = append(filesByParent[req.ParentFileID], map[string]any{
					"fileId":       id,
					"filename":     req.Filename,
					"type":         0,
					"size":         req.Size,
					"etag":         req.Etag,
					"parentFileId": req.ParentFileID,
					"trashed":      0,
				})
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"fileID": id, "reuse": true},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"preuploadID": "pre-multi-1",
					"reuse":       false,
					"sliceSize":   int64(512 << 10), // 512 KiB slices for test
					"servers":     []string{srvURL},
				},
			})

		case "/upload/v2/file/slice":
			_ = r.ParseMultipartForm(4 << 20)
			no, _ := strconv.ParseInt(r.FormValue("sliceNo"), 10, 64)
			wantMD5 := r.FormValue("sliceMD5")
			f, _, err := r.FormFile("slice")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			chunk, _ := io.ReadAll(f)
			_ = f.Close()
			if md5Hex(chunk) != wantMD5 {
				http.Error(w, "slice md5 mismatch", http.StatusBadRequest)
				return
			}
			sliceUploads[no] = chunk
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})

		case "/upload/v2/file/upload_complete":
			completePolls++
			if completePolls == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"completed": false, "fileID": 0},
				})
				return
			}
			nextFID++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"completed": true, "fileID": nextFID},
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	var tokenUpdates []string
	client, err := NewClient(Options{
		Protocol:       ProtocolOpenAPI,
		ClientID:       "cid",
		ClientSecret:   "csec",
		UseDirectLink:  true,
		DirectLinkKey:  "my-secret-key",
		DirectLinkTTL:  15,
		OpenAPIBaseURL: srv.URL,
		TPSLimit:       20,
		OnTokenUpdate: func(tok string, _ time.Time) {
			tokenUpdates = append(tokenUpdates, tok)
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer client.Close()

	// 1. About triggers initial token fetch + 401 forced refresh retry.
	info, quota, err := client.AccountInfo(ctx)
	if err != nil {
		t.Fatalf("AccountInfo failed: %v", err)
	}
	if info.UID != 888001 || quota.Total != 7000 || quota.Free != 6000 {
		t.Fatalf("unexpected account/quota: %+v %+v", info, quota)
	}
	if len(tokenUpdates) < 2 {
		t.Fatalf("expected initial + refreshed token updates, got %v", tokenUpdates)
	}

	// 2. ListDir filters out trashed entries.
	entries, err := client.ListDir(ctx, "")
	if err != nil {
		t.Fatalf("ListDir failed: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "hello.txt" {
		t.Fatalf("expected only non-trashed hello.txt, got %+v", entries)
	}
	if entries[0].ModTime.UTC().Format("2006-01-02 15:04:05") != "2026-10-01 04:30:00" {
		t.Fatalf("expected UTC+8 conversion to 04:30:00 UTC, got %v", entries[0].ModTime)
	}

	// 3. DownloadStream uses direct link + Range passthrough.
	rc, _, status, err := client.DownloadStream(ctx, "hello.txt", "bytes=0-4", "")
	if err != nil {
		t.Fatalf("DownloadStream failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if status != http.StatusPartialContent || string(got) != "hello" {
		t.Fatalf("unexpected ranged download: status=%d body=%q", status, got)
	}
	if directLinkHits == 0 {
		t.Fatal("expected direct link endpoint to be used")
	}

	// 4. Small file upload uses V2 SingleCreate fast path.
	tmpDir := t.TempDir()
	smallPath := filepath.Join(tmpDir, "small.txt")
	smallBytes := []byte("tiny payload for single create")
	if err := os.WriteFile(smallPath, smallBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	sf, _ := os.Open(smallPath)
	res, err := client.UploadFile(ctx, "sub/small.txt", UploadFileOptions{
		File:      sf,
		Size:      int64(len(smallBytes)),
		Overwrite: true,
	})
	_ = sf.Close()
	if err != nil {
		t.Fatalf("small upload failed: %v", err)
	}
	if singleUploads != 1 || res.MD5 != md5Hex(smallBytes) {
		t.Fatalf("expected single upload path, hits=%d res=%+v", singleUploads, res)
	}

	// 5. Large file (> 1 MiB) rapid upload.
	rapidPath := filepath.Join(tmpDir, "rapid.bin")
	rapidBytes := bytes.Repeat([]byte("R"), (1<<20)+128)
	_ = os.WriteFile(rapidPath, rapidBytes, 0o600)
	rf, _ := os.Open(rapidPath)
	rRes, err := client.UploadFile(ctx, "rapid.bin", UploadFileOptions{
		File:      rf,
		Size:      int64(len(rapidBytes)),
		Overwrite: true,
	})
	_ = rf.Close()
	if err != nil || !rRes.Rapid {
		t.Fatalf("expected rapid upload, got res=%+v err=%v", rRes, err)
	}

	// 6. Large file multipart concurrent upload with pre-seeded resume state (skip slice 1).
	multiPath := filepath.Join(tmpDir, "multi.bin")
	multiBytes := bytes.Repeat([]byte("M"), (8<<20)+64<<10) // 17 slices of 512 KiB
	_ = os.WriteFile(multiPath, multiBytes, 0o600)
	resumePath := filepath.Join(tmpDir, "resume.json")
	saveResumeJSON(resumePath, openAPIResumeState{
		ParentID:    0,
		FileName:    "multi.bin",
		Size:        int64(len(multiBytes)),
		MD5:         md5Hex(multiBytes),
		PreuploadID: "pre-multi-1",
		SliceSize:   512 << 10,
		Servers:     []string{srv.URL},
		DoneSlices:  []int64{1},
	})
	mf, _ := os.Open(multiPath)
	mRes, err := client.UploadFile(ctx, "multi.bin", UploadFileOptions{
		File:            mf,
		Size:            int64(len(multiBytes)),
		Concurrency:     2,
		ResumeStatePath: resumePath,
		Overwrite:       true,
	})
	_ = mf.Close()
	if err != nil || mRes.FID <= 0 {
		t.Fatalf("multipart upload failed: res=%+v err=%v", mRes, err)
	}
	if _, uploaded1 := sliceUploads[1]; uploaded1 {
		t.Fatal("expected slice 1 to be skipped via resume state")
	}
	if len(sliceUploads) != 16 || sliceUploads[2] == nil || sliceUploads[17] == nil {
		t.Fatalf("expected slices 2 through 17 uploaded, got %d slices", len(sliceUploads))
	}
	if _, err := os.Stat(resumePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected resume file removed after completion")
	}

	// Hold the first HTTP request until cancellation while the next slice waits
	// for the only concurrency slot.
	backend := client.backend.(*openAPIBackend)
	sliceStarted := make(chan struct{})
	releaseSlice := make(chan struct{})
	backend.streamClient = &http.Client{Transport: testRoundTripper(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		close(sliceStarted)
		<-releaseSlice
		return nil, req.Context().Err()
	})}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelFile, err := os.Open(multiPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelFile.Close()
	uploadErr := make(chan error, 1)
	go func() {
		_, err := client.UploadFile(cancelCtx, "cancel.bin", UploadFileOptions{
			File: cancelFile, Size: int64(len(multiBytes)), Concurrency: 1,
		})
		uploadErr <- err
	}()
	select {
	case <-sliceStarted:
	case <-time.After(5 * time.Second):
		close(releaseSlice)
		t.Fatal("no in-flight slice to cancel")
	}
	cancel()
	// Let the cancelled scheduler leave the select before the worker completes.
	time.Sleep(10 * time.Millisecond)
	close(releaseSlice)
	select {
	case err := <-uploadErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled upload did not release its concurrency slot")
	}
}

func TestOpenAPI_DirectLinkAuthKeyAndServerRotationAndPagination(t *testing.T) {
	ctx := context.Background()

	// Verify signDirectLinkURL produces a valid auth_key=ts-rand-uid-md5 signature.
	signedRaw, err := signDirectLinkURL("https://cdn.123pan.cn/files/test.bin?foo=bar", "priv-key-99", 4242, 20*time.Minute)
	if err != nil {
		t.Fatalf("signDirectLinkURL failed: %v", err)
	}
	u, err := url.Parse(signedRaw)
	if err != nil {
		t.Fatalf("parse signed url: %v", err)
	}
	authKey := u.Query().Get("auth_key")
	parts := strings.Split(authKey, "-")
	if len(parts) != 4 {
		t.Fatalf("expected 4 dash-separated parts in auth_key, got %q", authKey)
	}
	wantPayload := fmt.Sprintf("%s-%s-%s-%s-%s", u.Path, parts[0], parts[1], parts[2], "priv-key-99")
	if parts[2] != "4242" || parts[3] != md5Hex([]byte(wantPayload)) {
		t.Fatalf("auth_key signature mismatch: got %q, want md5 %s", authKey, md5Hex([]byte(wantPayload)))
	}

	// Verify multi-page cursor pagination and slice server rotation on failure.
	var (
		mu          sync.Mutex
		badNodeHits int
		goodNodeHit = map[int64]bool{}
	)
	badNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		badNodeHits++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"code":500,"message":"node down"}`)
	}))
	defer badNode.Close()

	var apiSrvURL string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/file/list":
			cursor := r.URL.Query().Get("lastFileId")
			if cursor == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"lastFileId": int64(2),
						"fileList": []map[string]any{
							{"fileId": 1, "filename": "a.txt", "type": 0, "size": 10, "parentFileId": 0},
							{"fileId": 2, "filename": "b.txt", "type": 0, "size": 20, "parentFileId": 0},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"lastFileId": int64(-1),
					"fileList": []map[string]any{
						{"fileId": 3, "filename": "c.txt", "type": 0, "size": 30, "parentFileId": 0},
					},
				},
			})
		case "/upload/v2/file/create":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"preuploadID": "pre-rot",
					"reuse":       false,
					"sliceSize":   int64(700 << 10),
					"servers":     []string{badNode.URL, apiSrvURL},
				},
			})
		case "/upload/v2/file/slice":
			_ = r.ParseMultipartForm(4 << 20)
			no, _ := strconv.ParseInt(r.FormValue("sliceNo"), 10, 64)
			mu.Lock()
			goodNodeHit[no] = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		case "/upload/v2/file/upload_complete":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"completed": true, "fileID": int64(9001)},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()
	apiSrvURL = apiSrv.URL

	c, err := NewClient(Options{
		Protocol:       ProtocolOpenAPI,
		AccessToken:    "tok",
		OpenAPIBaseURL: apiSrv.URL,
		TPSLimit:       100,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	entries, err := c.List(ctx, "")
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries across 2 pages, got %d", len(entries))
	}

	payload := bytes.Repeat([]byte("Z"), (1<<20)+100<<10) // > 1 MiB, 2 slices
	re, err := c.Put(ctx, "rotated.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
	if err != nil {
		t.Fatalf("Put with server rotation failed: %v", err)
	}
	if re.RemoteID != "9001" {
		t.Fatalf("unexpected RemoteID: %+v", re)
	}
	if badNodeHits == 0 || !goodNodeHit[1] || !goodNodeHit[2] {
		t.Fatalf("expected rotation from badNode to goodNode: badHits=%d good=%v", badNodeHits, goodNodeHit)
	}
}

func TestWeb_SignURLChallengeFailClosedListAndPresignedUpload(t *testing.T) {
	ctx := context.Background()

	// Verify deterministic Web URL signature format.
	signed, err := SignWebURL("https://api.123278.com/b/api/user/info", time.Unix(1700000000, 0), 123456)
	if err != nil {
		t.Fatalf("SignWebURL failed: %v", err)
	}
	if !strings.Contains(signed, "=1700000000-123456-") {
		t.Fatalf("unexpected signed URL: %s", signed)
	}

	// Verify auth challenge short-circuits without retry loops and maps to provider.ErrAuthExpired.
	var challengeCalls atomic.Int32
	challengeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		challengeCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    400,
			"message": "当前账号存在安全风险，请使用短信验证码或者微信进行登录",
		})
	}))
	defer challengeSrv.Close()

	chClient, err := NewClient(Options{
		Protocol:    ProtocolWeb,
		Username:    "13800000000",
		Password:    "secret",
		WebLoginURL: challengeSrv.URL,
		WebAPIURL:   challengeSrv.URL + "/b/api",
		TPSLimit:    20,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer chClient.Close()

	if _, err := chClient.About(ctx); !errors.Is(err, ErrAuthChallenge) {
		t.Fatalf("expected ErrAuthChallenge, got %v", err)
	}
	// Calling TestConnection / Backend.List must return cached challenge mapped to provider.ErrAuthExpired.
	if err := chClient.TestConnection(ctx); !errors.Is(err, provider.ErrAuthExpired) || !errors.Is(err, ErrAuthChallenge) {
		t.Fatalf("expected provider.ErrAuthExpired wrapping ErrAuthChallenge, got %v", err)
	}
	if challengeCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 login call before circuit-break, got %d", challengeCalls.Load())
	}

	// Full Web flow: login, fail-closed list drift recovery, base64 params download,
	// zero-ID rapid upload verification, and presigned multipart upload with 403 refresh.
	var (
		mu             sync.Mutex
		listDriftOnce  = true
		zeroIDCreated  bool
		zeroIDSize     int64
		zeroIDMD5      string
		part1Forbidden = true
		presignedRev   = 0
		uploadedParts  = map[int64][]byte{}
		sawAuthOnData  bool
		dlContent      = []byte("web-download-content-0123456789")
	)

	var srvURL string
	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.URL.Path == "/api/user/sign_in":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{"token": "web-jwt-token"},
			})
			return

		case r.URL.Path == "/first-dl":
			w.Header().Set("Location", srvURL+"/final-cdn")
			w.WriteHeader(http.StatusFound)
			return

		case r.URL.Path == "/final-cdn":
			if r.Header.Get("Authorization") != "" {
				sawAuthOnData = true
			}
			if r.Header.Get("Range") == "bytes=4-11" {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 4-11/%d", len(dlContent)))
				w.Header().Set("Content-Length", "8")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(dlContent[4:12])
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(dlContent)))
			_, _ = w.Write(dlContent)
			return

		case strings.HasPrefix(r.URL.Path, "/s3-part/"):
			if r.Header.Get("Authorization") != "" {
				sawAuthOnData = true
			}
			partStr := strings.TrimPrefix(r.URL.Path, "/s3-part/")
			partNo, _ := strconv.ParseInt(partStr, 10, 64)
			if partNo == 1 && part1Forbidden && r.URL.Query().Get("rev") == "1" {
				part1Forbidden = false
				w.WriteHeader(http.StatusForbidden)
				return
			}
			data, _ := io.ReadAll(r.Body)
			uploadedParts[partNo] = data
			w.WriteHeader(http.StatusOK)
			return
		}

		if r.Header.Get("Authorization") != "Bearer web-jwt-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "unauthorized"})
			return
		}

		switch r.URL.Path {
		case "/b/api/user/info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"UID":            int64(777),
					"Nickname":       "Web测试号",
					"SpaceUsed":      int64(512),
					"SpacePermanent": int64(2048),
					"SpaceTemp":      int64(0),
				},
			})

		case "/b/api/file/list/new":
			if listDriftOnce {
				listDriftOnce = false
				// Report Total=2 but Next=-1 with only 1 item -> must trigger fail-closed retry.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"Next":  "-1",
						"Total": 2,
						"InfoList": []map[string]any{{
							"FileId": 10, "FileName": "doc.txt", "Size": len(dlContent), "Type": 0,
							"Etag": md5Hex(dlContent), "S3KeyFlag": "123-0", "ParentFileId": 0,
							"UpdateAt": time.Now().UTC(),
						}},
					},
				})
				return
			}
			items := []map[string]any{{
				"FileId": 10, "FileName": "doc.txt", "Size": len(dlContent), "Type": 0,
				"Etag": md5Hex(dlContent), "S3KeyFlag": "123-0", "ParentFileId": 0,
				"UpdateAt": time.Now().UTC(),
			}}
			if zeroIDCreated {
				items = append(items, map[string]any{
					"FileId": 99, "FileName": "zero-rapid.bin", "Size": zeroIDSize, "Type": 0,
					"Etag": zeroIDMD5, "S3KeyFlag": "123-0", "ParentFileId": 0,
					"UpdateAt": time.Now().UTC(),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"Next":     "-1",
					"Total":    len(items),
					"InfoList": items,
				},
			})

		case "/b/api/file/download_info":
			encoded := base64.StdEncoding.EncodeToString([]byte(srvURL + "/first-dl"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"DownloadUrl": srvURL + "/wrap?params=" + encoded},
			})

		case "/b/api/file/upload_request":
			var req struct {
				FileName string `json:"fileName"`
				Size     int64  `json:"size"`
				ETag     string `json:"etag"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.FileName == "zero-rapid.bin" {
				zeroIDCreated = true
				zeroIDSize = req.Size
				zeroIDMD5 = req.ETag
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"FileId": 0, "Reuse": true},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"FileId":      int64(500),
					"Reuse":       false,
					"Bucket":      "bkt",
					"Key":         "obj/key",
					"StorageNode": "node1",
					"UploadId":    "up-web-1",
					"SliceSize":   strconv.Itoa(4096), // 4 KiB slices for test
				},
			})

		case "/b/api/file/s3_list_upload_parts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"Parts": nil},
			})

		case "/b/api/file/s3_repare_upload_parts_batch":
			var req struct {
				PartNumberStart int64 `json:"partNumberStart"`
				PartNumberEnd   int64 `json:"partNumberEnd"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			presignedRev++
			urls := map[string]string{}
			for no := req.PartNumberStart; no < req.PartNumberEnd; no++ {
				urls[strconv.FormatInt(no, 10)] = fmt.Sprintf("%s/s3-part/%d?rev=%d", srvURL, no, presignedRev)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"presignedUrls": urls},
			})

		case "/b/api/file/upload_complete/v2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"file_info": map[string]any{
						"FileId": 500, "FileName": "multi-web.bin", "Size": 10000, "Type": 0,
					},
				},
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer webSrv.Close()
	srvURL = webSrv.URL

	var persistedWebTok string
	wc, err := NewClient(Options{
		Protocol:    ProtocolWeb,
		Username:    "user@example.com",
		Password:    "pass123",
		WebLoginURL: webSrv.URL,
		WebAPIURL:   webSrv.URL + "/b/api",
		WebOrigin:   webSrv.URL,
		TPSLimit:    20,
		OnTokenUpdate: func(tok string, _ time.Time) {
			persistedWebTok = tok
		},
	})
	if err != nil {
		t.Fatalf("NewClient web failed: %v", err)
	}
	defer wc.Close()

	if _, err := wc.About(ctx); err != nil {
		t.Fatalf("web About failed: %v", err)
	}
	if persistedWebTok != "web-jwt-token" {
		t.Fatalf("expected persisted web token, got %q", persistedWebTok)
	}

	// ListDir recovers from first inconsistent page and returns complete listing.
	entries, err := wc.ListDir(ctx, "")
	if err != nil || len(entries) != 1 || entries[0].Name != "doc.txt" {
		t.Fatalf("web ListDir failed: entries=%+v err=%v", entries, err)
	}

	// DownloadStream decodes params base64, follows 302, supports Range, and omits Authorization.
	rc, _, status, err := wc.DownloadStream(ctx, "doc.txt", "bytes=4-11", "")
	if err != nil {
		t.Fatalf("web DownloadStream failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if status != http.StatusPartialContent || string(got) != "download" {
		t.Fatalf("unexpected web download: status=%d got=%q", status, got)
	}

	// Zero-ID rapid upload verifies visibility through listing.
	tmpDir := t.TempDir()
	zPath := filepath.Join(tmpDir, "zero-rapid.bin")
	zData := []byte("zero-id-rapid-content")
	_ = os.WriteFile(zPath, zData, 0o600)
	zf, _ := os.Open(zPath)
	zRes, err := wc.UploadFile(ctx, "zero-rapid.bin", UploadFileOptions{File: zf, Size: int64(len(zData)), Overwrite: true})
	_ = zf.Close()
	if err != nil || !zRes.Rapid || zRes.FID != 99 {
		t.Fatalf("zero-ID rapid upload failed: res=%+v err=%v", zRes, err)
	}

	// Multipart presigned upload handles 403 URL refresh and uploads all 3 slices without Authorization.
	mPath := filepath.Join(tmpDir, "multi-web.bin")
	mData := bytes.Repeat([]byte("W"), 10000) // 4096 + 4096 + 1808 = 3 parts
	_ = os.WriteFile(mPath, mData, 0o600)
	mf, _ := os.Open(mPath)
	mRes, err := wc.UploadFile(ctx, "multi-web.bin", UploadFileOptions{
		File:        mf,
		Size:        int64(len(mData)),
		Concurrency: 3,
		Overwrite:   true,
	})
	_ = mf.Close()
	if err != nil || mRes.FID != 500 {
		t.Fatalf("web multipart upload failed: res=%+v err=%v", mRes, err)
	}
	if len(uploadedParts) != 3 || presignedRev < 2 {
		t.Fatalf("expected 3 parts and presigned refresh on 403, got parts=%d rev=%d", len(uploadedParts), presignedRev)
	}
	if sawAuthOnData {
		t.Fatal("data-plane request must never send control-plane Authorization header")
	}
}

func TestWeb_FailClosedPaginationRejectsAllInconsistencies(t *testing.T) {
	cases := []struct {
		name    string
		handler func(page string) map[string]any
	}{
		{
			name: "total_drift",
			handler: func(page string) map[string]any {
				if page == "1" {
					return map[string]any{
						"Next": "2", "Total": 2,
						"InfoList": []map[string]any{{"FileId": 1, "FileName": "a.txt", "Size": 1, "Type": 0}},
					}
				}
				return map[string]any{
					"Next": "-1", "Total": 3, // drifted!
					"InfoList": []map[string]any{{"FileId": 2, "FileName": "b.txt", "Size": 1, "Type": 0}},
				}
			},
		},
		{
			name: "premature_empty_page",
			handler: func(page string) map[string]any {
				return map[string]any{"Next": "2", "Total": 2, "InfoList": []map[string]any{}}
			},
		},
		{
			name: "duplicate_file_id",
			handler: func(page string) map[string]any {
				if page == "1" {
					return map[string]any{
						"Next": "2", "Total": 2,
						"InfoList": []map[string]any{{"FileId": 10, "FileName": "a.txt", "Size": 1, "Type": 0}},
					}
				}
				return map[string]any{
					"Next": "-1", "Total": 2,
					"InfoList": []map[string]any{{"FileId": 10, "FileName": "b.txt", "Size": 1, "Type": 0}},
				}
			},
		},
		{
			name: "stalled_cursor",
			handler: func(page string) map[string]any {
				return map[string]any{
					"Next": "same-cursor", "Total": 5,
					"InfoList": []map[string]any{{"FileId": 100 + int(page[0]), "FileName": "f" + page, "Size": 1, "Type": 0}},
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": tc.handler(r.URL.Query().Get("Page")),
				})
			}))
			defer srv.Close()

			c, err := NewClient(Options{
				Protocol:    ProtocolWeb,
				AccessToken: "tok",
				WebAPIURL:   srv.URL,
				TPSLimit:    100,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()

			_, err = c.List(context.Background(), "")
			if !errors.Is(err, ErrInconsistentListing) {
				t.Fatalf("expected ErrInconsistentListing for %s, got %v", tc.name, err)
			}
			if hits.Load() < webListConsistencyTrials {
				t.Fatalf("expected at least %d retry attempts, got %d", webListConsistencyTrials, hits.Load())
			}
		})
	}
}

func TestWeb_ListAcceptsEmptyNextBeforeFinalPage(t *testing.T) {
	cases := []struct {
		name      string
		pages     map[string]map[string]any
		wantCount int
		wantPages []string
	}{
		{
			name: "empty_next_with_more_pages",
			pages: map[string]map[string]any{
				"1": {
					"Next": "", "Total": 3,
					"InfoList": []map[string]any{
						{"FileId": 1, "FileName": "a.txt", "Size": 1, "Type": 0},
						{"FileId": 2, "FileName": "b.txt", "Size": 1, "Type": 0},
					},
				},
				"2": {
					"Next": "-1", "Total": 3,
					"InfoList": []map[string]any{
						{"FileId": 3, "FileName": "c.txt", "Size": 1, "Type": 0},
					},
				},
			},
			wantCount: 3,
			wantPages: []string{"1", "2"},
		},
		{
			name: "empty_next_with_complete_total",
			pages: map[string]map[string]any{
				"1": {
					"Next": "", "Total": 2,
					"InfoList": []map[string]any{
						{"FileId": 10, "FileName": "x.txt", "Size": 1, "Type": 0},
						{"FileId": 11, "FileName": "y.txt", "Size": 1, "Type": 0},
					},
				},
			},
			wantCount: 2,
			wantPages: []string{"1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pages []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				page := r.URL.Query().Get("Page")
				pages = append(pages, page)
				data, ok := tc.pages[page]
				if !ok {
					t.Errorf("unexpected page %q", page)
					data = map[string]any{"Next": "-1", "Total": 0, "InfoList": []map[string]any{}}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data})
			}))
			defer srv.Close()

			c, err := NewClient(Options{
				Protocol:    ProtocolWeb,
				AccessToken: "tok",
				WebAPIURL:   srv.URL,
				TPSLimit:    1000,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()

			entries, err := c.List(context.Background(), "")
			if err != nil {
				t.Fatalf("expected successful listing, got %v", err)
			}
			if len(entries) != tc.wantCount {
				t.Fatalf("expected %d entries, got %d", tc.wantCount, len(entries))
			}
			if len(pages) != len(tc.wantPages) {
				t.Fatalf("expected pages %v, got %v", tc.wantPages, pages)
			}
			for i := range tc.wantPages {
				if pages[i] != tc.wantPages[i] {
					t.Fatalf("expected pages %v, got %v", tc.wantPages, pages)
				}
			}
		})
	}
}

// --- Stateful in-memory mock OpenAPI server for comprehensive provider.Backend compliance ---

type mockNode struct {
	FID       int64
	ParentFID int64
	Name      string
	IsDir     bool
	Data      []byte
	ModTime   string
}

type mockOpenAPIServer struct {
	mu                   sync.Mutex
	nextFID              int64
	nodes                map[int64]*mockNode
	pendingPreuploads    map[string]*mockPreupload
	ignoreRangeHeader    bool
	expireDownloadOnce   bool
	failRenameTo         string
	failRenameAfterWrite bool
	trashCalls           int
	moveCalls            int
	listCalls            int
	srv                  *httptest.Server
}

type mockPreupload struct {
	parentID int64
	name     string
	size     int64
	slices   map[int64][]byte
}

func TestDeleteDoesNotUseCachedEntryAfterRemoteMove(t *testing.T) {
	ctx := context.Background()
	mock := newMockOpenAPIServer()
	defer mock.close()
	client, err := NewClient(Options{OpenAPIBaseURL: mock.url(), AccessToken: "fixture", TPSLimit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Mkdir(ctx, "other"); err != nil {
		t.Fatal(err)
	}
	dir, err := client.StatEntry(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	node := mock.upsertFileLocked(0, "report.txt", []byte("keep"))
	mock.mu.Unlock()
	client.cache.invalidateSubtree(0, "")
	if _, err := client.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	node.ParentFID = dir.FID
	mock.mu.Unlock()
	if err := client.Delete(ctx, "report.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("deletion after remote move = %v, want ErrNotFound", err)
	}
	if _, err := client.Stat(ctx, "other/report.txt"); err != nil {
		t.Fatalf("read moved file: %v", err)
	}
}

func TestOpenAPIFreshMutationsAfterParentReplacement(t *testing.T) {
	mock := newMockOpenAPIServer()
	t.Cleanup(mock.close)
	client, err := NewClient(Options{OpenAPIBaseURL: mock.url(), AccessToken: "fixture", TPSLimit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	testMutationsAfterParentReplacement(t, client, &mock.mu, mock.nodes)
}

func testMutationsAfterParentReplacement(t *testing.T, client *Client, mu *sync.Mutex, nodes map[int64]*mockNode) {
	t.Helper()
	ctx := t.Context()
	const oldSource, newSource, oldDest, newDest int64 = 20001, 20002, 20003, 20004
	mu.Lock()
	nodes[oldSource] = &mockNode{FID: oldSource, Name: "replacement-source", IsDir: true}
	nodes[oldDest] = &mockNode{FID: oldDest, Name: "replacement-dest", IsDir: true}
	nodes[20101] = &mockNode{FID: 20101, ParentFID: oldSource, Name: "delete.txt", Data: []byte("keep")}
	nodes[20102] = &mockNode{FID: 20102, ParentFID: oldSource, Name: "move.txt", Data: []byte("keep")}
	nodes[20103] = &mockNode{FID: 20103, ParentFID: oldDest, Name: "target.txt", Data: []byte("keep")}
	nodes[20104] = &mockNode{FID: 20104, ParentFID: oldDest, Name: "put.txt", Data: []byte("keep")}
	mu.Unlock()
	client.cache.invalidateAll()
	observed, err := client.Stat(ctx, "replacement-source/delete.txt")
	if err != nil || observed.RemoteID != "20101" {
		t.Fatalf("warm source: %+v, %v", observed, err)
	}
	if _, err := client.List(ctx, "replacement-dest"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	nodes[oldSource].Name = "old-source"
	nodes[oldDest].Name = "old-dest"
	nodes[newSource] = &mockNode{FID: newSource, Name: "replacement-source", IsDir: true}
	nodes[newDest] = &mockNode{FID: newDest, Name: "replacement-dest", IsDir: true}
	nodes[20201] = &mockNode{FID: 20201, ParentFID: newSource, Name: "delete.txt", Data: []byte("new")}
	nodes[20202] = &mockNode{FID: 20202, ParentFID: newSource, Name: "move.txt", Data: []byte("new")}
	nodes[20203] = &mockNode{FID: 20203, ParentFID: newDest, Name: "target.txt", Data: []byte("new")}
	nodes[20204] = &mockNode{FID: 20204, ParentFID: newDest, Name: "put.txt", Data: []byte("new")}
	mu.Unlock()

	fresh := provider.WithFreshMetadata(ctx)
	if st, err := client.Stat(fresh, "replacement-source/delete.txt"); err != nil || st.RemoteID != "20201" {
		t.Fatalf("fresh source: %+v, %v", st, err)
	}
	if entries, err := client.List(fresh, "replacement-dest"); err != nil || len(entries) != 2 || entries[0].ParentID != "20004" || entries[1].ParentID != "20004" {
		t.Fatalf("fresh destination: %+v, %v", entries, err)
	}
	if err := client.DeleteIfUnchanged(ctx, "replacement-source/delete.txt", observed); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("guarded deletion: %v", err)
	}
	if err := client.Delete(ctx, "replacement-source/delete.txt"); err != nil {
		t.Fatal(err)
	}
	if err := client.Move(ctx, "replacement-source/move.txt", "replacement-dest/target.txt"); err != nil {
		t.Fatal(err)
	}
	entry, err := client.Put(ctx, "replacement-dest/put.txt", strings.NewReader("updated"), 7, time.Now())
	if err != nil || entry.ParentID != "20004" {
		t.Fatalf("overwrite destination: %+v, %v", entry, err)
	}

	mu.Lock()
	defer mu.Unlock()
	for id, name := range map[int64]string{20101: "delete.txt", 20102: "move.txt", 20103: "target.txt", 20104: "put.txt"} {
		if node := nodes[id]; node == nil || node.Name != name || string(node.Data) != "keep" || (node.ParentFID != oldSource && node.ParentFID != oldDest) {
			t.Errorf("old object %d was changed: %+v", id, node)
		}
	}
	if moved := nodes[20202]; moved == nil || moved.ParentFID != newDest || moved.Name != "target.txt" || nodes[20201] != nil || nodes[20203] != nil || nodes[20204] != nil {
		t.Fatalf("mutation did not apply to the replacement folders: %+v", moved)
	}
}

func TestOverwriteMoveHandlesPublishFailure(t *testing.T) {
	for _, applied := range []bool{false, true} {
		t.Run(fmt.Sprint(applied), func(t *testing.T) {
			mock := newMockOpenAPIServer()
			defer mock.close()
			mock.mu.Lock()
			source := mock.upsertFileLocked(0, "source.txt", []byte("source"))
			target := mock.upsertFileLocked(0, "target.txt", []byte("previous target"))
			mock.failRenameTo = "target.txt"
			mock.failRenameAfterWrite = applied
			mock.mu.Unlock()

			client, err := NewClient(Options{OpenAPIBaseURL: mock.url(), AccessToken: "fixture", TPSLimit: 1000})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			err = client.MoveWithOverwrite(context.Background(), "source.txt", "target.txt", true)
			mock.mu.Lock()
			defer mock.mu.Unlock()
			if applied {
				if err != nil || source.Name != "target.txt" || mock.nodes[target.FID] != nil {
					t.Fatalf("applied publication not recognized: source=%q targetExists=%v err=%v", source.Name, mock.nodes[target.FID] != nil, err)
				}
			} else if err == nil || source.Name != "source.txt" || mock.nodes[target.FID] == nil || target.Name != "target.txt" {
				t.Fatalf("failed publication did not preserve paths: source=%q target=%q targetExists=%v err=%v", source.Name, target.Name, mock.nodes[target.FID] != nil, err)
			}
		})
	}
}

func newMockOpenAPIServer() *mockOpenAPIServer {
	m := &mockOpenAPIServer{
		nextFID:           100,
		nodes:             make(map[int64]*mockNode),
		pendingPreuploads: make(map[string]*mockPreupload),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	return m
}

func (m *mockOpenAPIServer) close()      { m.srv.Close() }
func (m *mockOpenAPIServer) url() string { return m.srv.URL }

func (m *mockOpenAPIServer) upsertFileLocked(parentID int64, name string, data []byte) *mockNode {
	for id, n := range m.nodes {
		if n.ParentFID == parentID && n.Name == name && !n.IsDir {
			delete(m.nodes, id)
		}
	}
	m.nextFID++
	n := &mockNode{
		FID:       m.nextFID,
		ParentFID: parentID,
		Name:      name,
		IsDir:     false,
		Data:      append([]byte(nil), data...),
		ModTime:   "2026-11-01 10:00:00",
	}
	m.nodes[n.FID] = n
	return n
}

func (m *mockOpenAPIServer) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if strings.HasPrefix(r.URL.Path, "/cdn/") {
		fid, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/cdn/"), 10, 64)
		if m.expireDownloadOnce {
			m.expireDownloadOnce = false
			w.WriteHeader(http.StatusForbidden)
			return
		}
		n, ok := m.nodes[fid]
		if !ok || n.IsDir {
			http.NotFound(w, r)
			return
		}
		data := n.Data
		rng := r.Header.Get("Range")
		if rng != "" && !m.ignoreRangeHeader && strings.HasPrefix(rng, "bytes=") {
			spec := strings.TrimPrefix(rng, "bytes=")
			bounds := strings.SplitN(spec, "-", 2)
			start, _ := strconv.ParseInt(bounds[0], 10, 64)
			if start < int64(len(data)) {
				slice := data[start:]
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
				w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(slice)
				return
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/v1/user/info":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"uid":            int64(12345),
				"nickname":       "MockUser",
				"spaceUsed":      int64(100),
				"spacePermanent": int64(10000),
				"spaceTemp":      int64(0),
			},
		})

	case "/api/v2/file/list":
		m.listCalls++
		pid, _ := strconv.ParseInt(r.URL.Query().Get("parentFileId"), 10, 64)
		var list []map[string]any
		for _, n := range m.nodes {
			if n.ParentFID != pid {
				continue
			}
			tp := 0
			sz := int64(len(n.Data))
			etag := md5Hex(n.Data)
			if n.IsDir {
				tp = 1
				sz = 0
				etag = ""
			}
			list = append(list, map[string]any{
				"fileId":       n.FID,
				"filename":     n.Name,
				"type":         tp,
				"size":         sz,
				"etag":         etag,
				"parentFileId": n.ParentFID,
				"trashed":      0,
				"updateAt":     n.ModTime,
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"lastFileId": int64(-1), "fileList": list},
		})

	case "/upload/v1/file/mkdir":
		var req struct {
			Name     string `json:"name"`
			ParentID int64  `json:"parentID"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.nextFID++
		n := &mockNode{FID: m.nextFID, ParentFID: req.ParentID, Name: req.Name, IsDir: true, ModTime: "2026-11-01 10:00:00"}
		m.nodes[n.FID] = n
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"dirID": n.FID}})

	case "/api/v1/file/move":
		m.moveCalls++
		var req struct {
			FileIDs        []int64 `json:"fileIDs"`
			ToParentFileID int64   `json:"toParentFileID"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, fid := range req.FileIDs {
			if n, ok := m.nodes[fid]; ok {
				n.ParentFID = req.ToParentFileID
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})

	case "/api/v1/file/name":
		var req struct {
			FileID   int64  `json:"fileId"`
			FileName string `json:"fileName"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		fail := req.FileName == m.failRenameTo
		if fail {
			m.failRenameTo = ""
		}
		if fail && !m.failRenameAfterWrite {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 400, "message": "injected publish failure"})
			return
		}
		if n, ok := m.nodes[req.FileID]; ok {
			n.Name = req.FileName
		}
		if fail {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 400, "message": "injected response failure after publish"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})

	case "/api/v1/file/trash":
		m.trashCalls++
		var req struct {
			FileIDs []int64 `json:"fileIDs"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, fid := range req.FileIDs {
			delete(m.nodes, fid)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})

	case "/api/v1/file/download_info":
		fid := r.URL.Query().Get("fileId")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"downloadUrl": m.srv.URL + "/cdn/" + fid},
		})

	case "/upload/v2/file/domain":
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": []string{m.srv.URL}})

	case "/upload/v2/file/single/create":
		_ = r.ParseMultipartForm(4 << 20)
		pid, _ := strconv.ParseInt(r.FormValue("parentFileID"), 10, 64)
		fname := r.FormValue("filename")
		f, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(f)
		_ = f.Close()
		n := m.upsertFileLocked(pid, fname, data)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"fileID": n.FID, "completed": true},
		})

	case "/upload/v2/file/create":
		var req struct {
			ParentFileID int64  `json:"parentFileID"`
			Filename     string `json:"filename"`
			Size         int64  `json:"size"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Size == 0 && req.Filename == "empty-direct.txt" {
			n := m.upsertFileLocked(req.ParentFileID, req.Filename, nil)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"fileID": n.FID, "reuse": false},
			})
			return
		}
		preID := fmt.Sprintf("pre-%d", m.nextFID+1)
		m.nextFID++
		m.pendingPreuploads[preID] = &mockPreupload{
			parentID: req.ParentFileID,
			name:     req.Filename,
			size:     req.Size,
			slices:   make(map[int64][]byte),
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"preuploadID": preID,
				"reuse":       false,
				"sliceSize":   int64(512 << 10),
				"servers":     []string{m.srv.URL},
			},
		})

	case "/upload/v2/file/slice":
		_ = r.ParseMultipartForm(8 << 20)
		preID := r.FormValue("preuploadID")
		no, _ := strconv.ParseInt(r.FormValue("sliceNo"), 10, 64)
		wantMD5 := r.FormValue("sliceMD5")
		f, _, err := r.FormFile("slice")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		chunk, _ := io.ReadAll(f)
		_ = f.Close()
		if md5Hex(chunk) != wantMD5 {
			http.Error(w, "md5 mismatch", http.StatusBadRequest)
			return
		}
		m.pendingPreuploads[preID].slices[no] = chunk
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})

	case "/upload/v2/file/upload_complete":
		var req struct {
			PreuploadID string `json:"preuploadID"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		up := m.pendingPreuploads[req.PreuploadID]
		var buf bytes.Buffer
		for i := int64(1); ; i++ {
			chunk, ok := up.slices[i]
			if !ok {
				break
			}
			buf.Write(chunk)
		}
		n := m.upsertFileLocked(up.parentID, up.name, buf.Bytes())
		delete(m.pendingPreuploads, req.PreuploadID)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"completed": true, "fileID": n.FID},
		})

	default:
		http.NotFound(w, r)
	}
}

func TestBackendCompliance_OpenAPI(t *testing.T) {
	ctx := context.Background()
	ms := newMockOpenAPIServer()
	defer ms.close()

	c, err := NewClient(Options{
		Protocol:          ProtocolOpenAPI,
		AccessToken:       "valid-tok",
		OpenAPIBaseURL:    ms.url(),
		TPSLimit:          100,
		UploadConcurrency: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var b provider.Backend = c

	// Capabilities
	caps := b.Capabilities()
	if !caps.HasFileID || !caps.SupportsServerMove || caps.SupportsDelta || caps.PreferredHash != provider.HashMD5 || caps.DefaultQPS != 100 {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}

	// TestConnection & VerifyAccount
	if err := b.TestConnection(ctx); err != nil {
		t.Fatalf("TestConnection failed: %v", err)
	}
	info, quota, err := c.VerifyAccount(ctx)
	if err != nil || info.UID != 12345 || quota.Total != 10000 {
		t.Fatalf("VerifyAccount failed: info=%+v quota=%+v err=%v", info, quota, err)
	}

	// DeltaList -> ErrUnsupported
	if _, _, _, err := b.DeltaList(ctx, ""); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported from DeltaList, got %v", err)
	}

	// Stat root & missing
	rootStat, err := b.Stat(ctx, "")
	if err != nil || !rootStat.IsDir || rootStat.RemoteID != "0" {
		t.Fatalf("unexpected root stat: %+v err=%v", rootStat, err)
	}
	if _, err := b.Stat(ctx, "does-not-exist.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Mkdir nested
	dirEntry, err := b.Mkdir(ctx, "a/b")
	if err != nil || !dirEntry.IsDir || dirEntry.Name != "b" || dirEntry.RelPath != "a/b" || dirEntry.RemoteID == "" {
		t.Fatalf("Mkdir failed: %+v err=%v", dirEntry, err)
	}

	// 1. Put via *os.File (direct io.ReaderAt)
	tmpFilePath := filepath.Join(t.TempDir(), "from-osfile.bin")
	osData := bytes.Repeat([]byte("F"), 2048)
	if err := os.WriteFile(tmpFilePath, osData, 0o600); err != nil {
		t.Fatal(err)
	}
	of, err := os.Open(tmpFilePath)
	if err != nil {
		t.Fatal(err)
	}
	entryOS, err := b.Put(ctx, "a/b/osfile.bin", of, int64(len(osData)), time.Now())
	_ = of.Close()
	if err != nil || entryOS.Size != int64(len(osData)) || entryOS.HashAlgo != provider.HashMD5 || entryOS.Hash != md5Hex(osData) {
		t.Fatalf("Put(*os.File) failed: %+v err=%v", entryOS, err)
	}

	// 2. Put via pure io.ReadSeeker (NOT io.ReaderAt) > 1 MiB across 3 concurrent slices with non-zero initial offset
	rsPayload := make([]byte, (1<<20)+300<<10)
	for i := range rsPayload {
		rsPayload[i] = byte((i*31 + 7) & 0xff)
	}
	prefixed := append([]byte("SKIP-PREFIX-"), rsPayload...)
	rsOnly := &readSeekerOnly{br: bytes.NewReader(prefixed)}
	if _, err := rsOnly.Seek(int64(len("SKIP-PREFIX-")), io.SeekStart); err != nil {
		t.Fatal(err)
	}
	// Pass size=-1 to verify automatic size discovery + concurrent seekReaderAt safety under -race!
	entryRS, err := b.Put(ctx, "seekable.bin", rsOnly, -1, time.Now())
	if err != nil || entryRS.Size != int64(len(rsPayload)) || entryRS.Hash != md5Hex(rsPayload) {
		t.Fatalf("Put(io.ReadSeeker) failed: %+v err=%v", entryRS, err)
	}
	// Download back and verify byte-for-byte match!
	rc, err := b.Open(ctx, "seekable.bin", 0)
	if err != nil {
		t.Fatalf("Open seekable.bin failed: %v", err)
	}
	gotRS, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(gotRS, rsPayload) {
		t.Fatalf("downloaded seekable.bin mismatch: got %d bytes, want %d bytes", len(gotRS), len(rsPayload))
	}

	// 3. Put via non-seekable small io.Reader (<= 4 MiB, memory buffered)
	smallStream := []byte("small non-seekable crypt stream")
	entrySmall, err := b.Put(ctx, "small-stream.txt", readerOnly{r: bytes.NewReader(smallStream)}, int64(len(smallStream)), time.Now())
	if err != nil || entrySmall.Size != int64(len(smallStream)) || entrySmall.Hash != md5Hex(smallStream) {
		t.Fatalf("Put(small non-seekable) failed: %+v err=%v", entrySmall, err)
	}

	// 4. Put via non-seekable large io.Reader (> 4 MiB, temp-file spool + cleanup)
	largeStream := make([]byte, (4<<20)+64<<10)
	for i := range largeStream {
		largeStream[i] = byte((i*17 + 3) & 0xff)
	}
	entryLarge, err := b.Put(ctx, "large-stream.bin", readerOnly{r: bytes.NewReader(largeStream)}, -1, time.Now())
	if err != nil || entryLarge.Size != int64(len(largeStream)) || entryLarge.Hash != md5Hex(largeStream) {
		t.Fatalf("Put(large non-seekable) failed: %+v err=%v", entryLarge, err)
	}
	rcLarge, err := b.Open(ctx, "large-stream.bin", 0)
	if err != nil {
		t.Fatalf("Open large-stream.bin failed: %v", err)
	}
	gotLarge, _ := io.ReadAll(rcLarge)
	_ = rcLarge.Close()
	if !bytes.Equal(gotLarge, largeStream) {
		t.Fatalf("downloaded large-stream.bin mismatch: got %d bytes, want %d bytes", len(gotLarge), len(largeStream))
	}

	// 5. Put 0-byte files (both direct-create and slice-create paths)
	entryEmptyDirect, err := b.Put(ctx, "empty-direct.txt", bytes.NewReader(nil), 0, time.Now())
	if err != nil || entryEmptyDirect.Size != 0 || entryEmptyDirect.Hash != md5Hex(nil) {
		t.Fatalf("Put(0-byte direct) failed: %+v err=%v", entryEmptyDirect, err)
	}
	entryEmptySlice, err := b.Put(ctx, "empty-slice.txt", readerOnly{r: bytes.NewReader(nil)}, 0, time.Now())
	if err != nil || entryEmptySlice.Size != 0 || entryEmptySlice.Hash != md5Hex(nil) {
		t.Fatalf("Put(0-byte slice) failed: %+v err=%v", entryEmptySlice, err)
	}
	rcEmpty, err := b.Open(ctx, "empty-direct.txt", 0)
	if err != nil {
		t.Fatalf("Open(0-byte) failed: %v", err)
	}
	emptyGot, _ := io.ReadAll(rcEmpty)
	_ = rcEmpty.Close()
	if len(emptyGot) != 0 {
		t.Fatalf("expected 0 bytes, got %d", len(emptyGot))
	}
	// Open 0-byte with offset > 0 cleanly returns EOF reader
	rcEmptyOff, err := b.Open(ctx, "empty-direct.txt", 10)
	if err != nil {
		t.Fatalf("Open(0-byte, offset=10) failed: %v", err)
	}
	emptyOffGot, _ := io.ReadAll(rcEmptyOff)
	_ = rcEmptyOff.Close()
	if len(emptyOffGot) != 0 {
		t.Fatalf("expected 0 bytes for offset beyond 0-byte file, got %d", len(emptyOffGot))
	}

	// Open with Range (206), 200-OK fallback, and 403 URL cache eviction retry
	ms.mu.Lock()
	ms.expireDownloadOnce = true
	ms.mu.Unlock()
	rcRange, err := b.Open(ctx, "small-stream.txt", 6)
	if err != nil {
		t.Fatalf("Open(offset=6, 206 + 403 retry) failed: %v", err)
	}
	gotRange, _ := io.ReadAll(rcRange)
	_ = rcRange.Close()
	if string(gotRange) != "non-seekable crypt stream" {
		t.Fatalf("unexpected ranged body: %q", string(gotRange))
	}

	ms.mu.Lock()
	ms.ignoreRangeHeader = true
	ms.mu.Unlock()
	rc200, err := b.Open(ctx, "small-stream.txt", 6)
	if err != nil {
		t.Fatalf("Open(offset=6, 200 fallback) failed: %v", err)
	}
	got200, _ := io.ReadAll(rc200)
	_ = rc200.Close()
	if string(got200) != "non-seekable crypt stream" {
		t.Fatalf("unexpected 200-fallback body: %q", string(got200))
	}
	ms.mu.Lock()
	ms.ignoreRangeHeader = false
	ms.mu.Unlock()

	if _, err := b.Open(ctx, "small-stream.txt", -1); err == nil {
		t.Fatal("expected error for negative offset")
	}
	if _, err := b.Open(ctx, "", 0); err == nil {
		t.Fatal("expected error for empty path")
	}
	if _, err := b.Open(ctx, "missing.txt", 0); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Move: rename in same dir, then cross-dir move + rename
	if err := b.Move(ctx, "small-stream.txt", "small-renamed.txt"); err != nil {
		t.Fatalf("Move rename failed: %v", err)
	}
	if _, err := b.Stat(ctx, "small-stream.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected old name gone, got %v", err)
	}
	if err := b.Move(ctx, "small-renamed.txt", "a/b/moved-final.txt"); err != nil {
		t.Fatalf("Move cross-dir failed: %v", err)
	}
	stMoved, err := b.Stat(ctx, "a/b/moved-final.txt")
	if err != nil || stMoved.RelPath != "a/b/moved-final.txt" || stMoved.Name != "moved-final.txt" {
		t.Fatalf("Stat moved file failed: %+v err=%v", stMoved, err)
	}

	// List nested dir
	children, err := b.List(ctx, "a/b")
	if err != nil || len(children) != 2 {
		t.Fatalf("expected 2 files in a/b, got %+v err=%v", children, err)
	}

	// Delete: existing succeeds, missing returns ErrNotFound, root rejected, DeleteIfExists succeeds on missing
	if err := b.Delete(ctx, "a/b/moved-final.txt"); err != nil {
		t.Fatalf("Delete existing failed: %v", err)
	}
	if err := b.Delete(ctx, "a/b/moved-final.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("Delete missing must return provider.ErrNotFound, got %v", err)
	}
	if err := b.Delete(ctx, ""); err == nil {
		t.Fatal("Delete root must fail")
	}
	if err := c.DeleteIfExists(ctx, "a/b/moved-final.txt"); err != nil {
		t.Fatalf("DeleteIfExists missing failed: %v", err)
	}
}

func TestBackendCompliance_WebZeroByteAndMutations(t *testing.T) {
	ctx := context.Background()

	var (
		mu              sync.Mutex
		nextFID         = int64(300)
		nodes           = map[int64]*mockNode{}
		sawChunkedEmpty bool
		zeroPutSeen     bool
	)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if strings.HasPrefix(r.URL.Path, "/s3-put/") {
			if len(r.TransferEncoding) > 0 {
				sawChunkedEmpty = true
			}
			body, _ := io.ReadAll(r.Body)
			if len(body) == 0 {
				zeroPutSeen = true
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/dl-direct" {
			data := []byte("0123456789abcdef")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/b/api/user/info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"UID": 1, "Nickname": "Web", "SpaceUsed": 0, "SpacePermanent": 1000},
			})
		case "/b/api/file/list/new":
			pid, _ := strconv.ParseInt(r.URL.Query().Get("parentFileId"), 10, 64)
			var list []map[string]any
			for _, n := range nodes {
				if n.ParentFID != pid {
					continue
				}
				tp := 0
				if n.IsDir {
					tp = 1
				}
				list = append(list, map[string]any{
					"FileId": n.FID, "FileName": n.Name, "Size": int64(len(n.Data)), "Type": tp,
					"Etag": md5Hex(n.Data), "S3KeyFlag": "1-0", "ParentFileId": n.ParentFID,
					"UpdateAt": time.Now().UTC(),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"Next": "-1", "Total": len(list), "InfoList": list},
			})
		case "/b/api/file/upload_request":
			var req struct {
				FileName     string `json:"fileName"`
				ParentFileID int64  `json:"parentFileId"`
				Size         int64  `json:"size"`
				Type         int    `json:"type"`
				Duplicate    int    `json:"duplicate"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			nextFID++
			if req.Type == 1 {
				nodes[nextFID] = &mockNode{FID: nextFID, ParentFID: req.ParentFileID, Name: req.FileName, IsDir: true}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"FileId": nextFID}})
				return
			}
			if req.Duplicate == 2 {
				for id, n := range nodes {
					if n.ParentFID == req.ParentFileID && n.Name == req.FileName && !n.IsDir {
						delete(nodes, id)
					}
				}
			}
			if req.Size == 0 && req.FileName == "empty-web-direct.txt" {
				nodes[nextFID] = &mockNode{FID: nextFID, ParentFID: req.ParentFileID, Name: req.FileName}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"FileId": nextFID, "Reuse": false},
				})
				return
			}
			nodes[nextFID] = &mockNode{FID: nextFID, ParentFID: req.ParentFileID, Name: req.FileName, Data: make([]byte, req.Size)}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"FileId": nextFID, "Reuse": false, "Bucket": "b", "Key": "k",
					"StorageNode": "n", "UploadId": "u", "SliceSize": "4096",
				},
			})
		case "/b/api/file/s3_upload_object/auth":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"presignedUrls": map[string]string{"1": srvURL + "/s3-put/1"}},
			})
		case "/b/api/file/upload_complete/v2":
			var req struct {
				FileID int64 `json:"fileId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"file_info": map[string]any{"FileId": req.FileID}},
			})
		case "/b/api/file/mod_pid":
			var req struct {
				FileIDList []struct {
					FileID int64 `json:"FileId"`
				} `json:"fileIdList"`
				ParentFileID int64 `json:"parentFileId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			for _, f := range req.FileIDList {
				if n, ok := nodes[f.FileID]; ok {
					n.ParentFID = req.ParentFileID
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		case "/b/api/file/rename":
			var req struct {
				FileID   int64  `json:"fileId"`
				FileName string `json:"fileName"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if n, ok := nodes[req.FileID]; ok {
				n.Name = req.FileName
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		case "/b/api/file/trash":
			var req struct {
				FileTrashInfoList []struct {
					FileID int64 `json:"FileId"`
				} `json:"fileTrashInfoList"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			for _, f := range req.FileTrashInfoList {
				delete(nodes, f.FileID)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		case "/b/api/file/download_info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"DownloadUrl": srvURL + "/dl-direct"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	wc, err := NewClient(Options{
		Protocol:    ProtocolWeb,
		AccessToken: "web-tok",
		WebAPIURL:   srv.URL + "/b/api",
		WebOrigin:   srv.URL,
		TPSLimit:    100,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer wc.Close()

	var b provider.Backend = wc
	if err := b.TestConnection(ctx); err != nil {
		t.Fatalf("web TestConnection failed: %v", err)
	}

	// 0-byte direct creation on Web
	e1, err := b.Put(ctx, "empty-web-direct.txt", bytes.NewReader(nil), 0, time.Now())
	if err != nil || e1.Size != 0 {
		t.Fatalf("web 0-byte direct failed: %+v err=%v", e1, err)
	}
	// 0-byte S3 presigned PUT on Web (must NOT use chunked transfer encoding)
	e2, err := b.Put(ctx, "empty-web-s3.txt", bytes.NewReader(nil), 0, time.Now())
	if err != nil || e2.Size != 0 {
		t.Fatalf("web 0-byte s3 failed: %+v err=%v", e2, err)
	}
	if !zeroPutSeen || sawChunkedEmpty {
		t.Fatalf("expected clean Content-Length:0 S3 PUT, zeroPutSeen=%v sawChunkedEmpty=%v", zeroPutSeen, sawChunkedEmpty)
	}

	// Non-empty upload + Open with 200 fallback + Move + Delete
	if _, err := b.Put(ctx, "file.bin", bytes.NewReader([]byte("0123456789abcdef")), 16, time.Now()); err != nil {
		t.Fatalf("web Put failed: %v", err)
	}
	rc, err := b.Open(ctx, "file.bin", 10)
	if err != nil {
		t.Fatalf("web Open failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "abcdef" {
		t.Fatalf("expected 'abcdef' from 200-OK skip, got %q", string(got))
	}

	if err := b.Move(ctx, "file.bin", "dir1/renamed.bin"); err != nil {
		t.Fatalf("web Move failed: %v", err)
	}
	if err := b.Delete(ctx, "dir1/renamed.bin"); err != nil {
		t.Fatalf("web Delete failed: %v", err)
	}
	if err := b.Delete(ctx, "dir1/renamed.bin"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("web Delete missing must return ErrNotFound, got %v", err)
	}
	t.Run("parent replacement", func(t *testing.T) {
		testMutationsAfterParentReplacement(t, wc, &mu, nodes)
	})
}

func TestErrorMappingProxyDirectAndOpenerRegistration(t *testing.T) {
	ctx := context.Background()

	// 1. Error mapping: 401 -> ErrAuthExpired, 429 -> RateLimitError, context.Canceled passthrough
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":401,"message":"bad token"}`)
		case 2:
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"code":429,"message":"rate limited"}`)
		default:
			_, _ = io.WriteString(w, `{"code":0,"data":{"lastFileId":-1,"fileList":[]}}`)
		}
	}))
	defer srv.Close()

	// Set a broken HTTP_PROXY env var and verify ProxyURL="direct" bypasses it cleanly.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	c, err := NewClient(Options{
		Protocol:       ProtocolOpenAPI,
		AccessToken:    "static-token",
		OpenAPIBaseURL: srv.URL,
		ProxyURL:       "direct",
		TPSLimit:       100,
	})
	if err != nil {
		t.Fatalf("NewClient with direct proxy failed: %v", err)
	}
	defer c.Close()

	if _, err := c.List(ctx, ""); err != nil {
		t.Fatalf("direct proxy should bypass broken HTTP_PROXY, got: %v", err)
	}

	c.cache.invalidateAll()
	mode.Store(1)
	if _, err := c.List(ctx, ""); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected provider.ErrAuthExpired on 401, got: %v", err)
	}

	// Rate limit check via mapError + 429 response (use short canceled-free test via mapError and live 429)
	if err := mapError(ErrRateLimited); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	var rlErr *provider.RateLimitError
	if !errors.As(mapError(ErrRateLimited), &rlErr) {
		t.Fatalf("expected *provider.RateLimitError")
	}
	if err := mapError(os.ErrNotExist); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected provider.ErrNotFound, got %v", err)
	}
	if err := mapError(context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled passthrough, got %v", err)
	}

	// Invalid proxy rejected
	if _, err := NewClient(Options{
		Protocol:    ProtocolOpenAPI,
		AccessToken: "tok",
		ProxyURL:    "ftp://bad-proxy:8080",
	}); err == nil {
		t.Fatal("expected invalid proxy scheme to fail")
	}

	// Secret scrubbing & filename validation
	scrubbed := scrubSecrets("Bearer abc.def token=xyz https://a.b/c?auth_key=secret")
	if strings.Contains(scrubbed, "abc.def") || strings.Contains(scrubbed, "xyz") || strings.Contains(scrubbed, "secret") {
		t.Fatalf("secret leaked in scrubbed output: %q", scrubbed)
	}
	if err := validateEntryName("bad/name"); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("expected ErrInvalidName, got %v", err)
	}
	if err := validateEntryName(".."); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("expected ErrInvalidName for '..', got %v", err)
	}

	// Pan123Opener registration round-trip
	prevOpener := provider.GetPan123Opener()
	defer provider.RegisterPan123Opener(prevOpener)
	provider.RegisterPan123Opener(func(ctx context.Context, opts provider.Pan123Options) (provider.Backend, error) {
		return NewClient(Options{
			Protocol:           opts.Protocol,
			ClientID:           opts.ClientID,
			ClientSecret:       opts.ClientSecret,
			AccessToken:        opts.AccessToken,
			TokenExpiresAt:     opts.TokenExpiresAt,
			UseDirectLink:      opts.UseDirectLink,
			DirectLinkKey:      opts.DirectLinkKey,
			DirectLinkTTL:      opts.DirectLinkTTL,
			Username:           opts.Username,
			Password:           opts.Password,
			Platform:           opts.Platform,
			RootFolderID:       opts.RootFolderID,
			UserAgent:          opts.UserAgent,
			HTTPClient:         opts.HTTPClient,
			ProxyURL:           opts.ProxyURL,
			InsecureSkipVerify: opts.InsecureSkipVerify,
			TPSLimit:           opts.RateLimitQPS,
			UploadConcurrency:  opts.UploadConcurrency,
			OnTokenUpdate:      opts.OnTokenUpdate,
			OpenAPIBaseURL:     opts.OpenAPIBaseURL,
			WebLoginURL:        opts.WebLoginURL,
			WebAPIURL:          opts.WebAPIURL,
			WebOrigin:          opts.WebOrigin,
		})
	})
	if provider.GetPan123Opener() == nil {
		t.Fatal("expected registered Pan123Opener")
	}
}

func TestPutWithUploadResumePathSkipsUploadedSlices(t *testing.T) {
	ctx := context.Background()

	const sliceSize int64 = 512 << 10
	payload := make([]byte, int(sliceSize*2+256<<10)) // 1.25 MiB -> > 1 MiB single cutoff, 3 slices
	for i := range payload {
		payload[i] = byte((i*29 + 13) & 0xff)
	}

	var (
		mu              sync.Mutex
		nextFID         = int64(500)
		createCalls     int
		sliceCalls      = map[int64]int{}
		pendingSlices   = map[int64][]byte{}
		storedFiles     = map[int64][]byte{}
		cancelOnSlice2  func()
		cancelTriggered bool
	)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/cdn/") {
			fid, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/cdn/"), 10, 64)
			mu.Lock()
			data, ok := storedFiles[fid]
			mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/file/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"lastFileId": int64(-1), "fileList": []any{}},
			})
		case "/upload/v2/file/create":
			mu.Lock()
			createCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"preuploadID": "pre-resume-ctx-1",
					"reuse":       false,
					"sliceSize":   sliceSize,
					"servers":     []string{srvURL},
				},
			})
		case "/upload/v2/file/slice":
			_ = r.ParseMultipartForm(4 << 20)
			no, _ := strconv.ParseInt(r.FormValue("sliceNo"), 10, 64)
			wantMD5 := r.FormValue("sliceMD5")
			f, _, err := r.FormFile("slice")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			chunk, _ := io.ReadAll(f)
			_ = f.Close()
			if md5Hex(chunk) != wantMD5 {
				http.Error(w, "slice md5 mismatch", http.StatusBadRequest)
				return
			}

			mu.Lock()
			if no == 2 && cancelOnSlice2 != nil && !cancelTriggered {
				cancelTriggered = true
				cancelFn := cancelOnSlice2
				mu.Unlock()
				cancelFn()
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			sliceCalls[no]++
			pendingSlices[no] = chunk
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		case "/upload/v2/file/upload_complete":
			mu.Lock()
			var assembled bytes.Buffer
			for i := int64(1); i <= 3; i++ {
				assembled.Write(pendingSlices[i])
			}
			nextFID++
			fid := nextFID
			storedFiles[fid] = assembled.Bytes()
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"completed": true, "fileID": fid},
			})
		case "/api/v1/file/download_info":
			fid := r.URL.Query().Get("fileId")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"downloadUrl": srvURL + "/cdn/" + fid},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	client, err := NewClient(Options{
		Protocol:          ProtocolOpenAPI,
		AccessToken:       "tok-resume",
		OpenAPIBaseURL:    srv.URL,
		TPSLimit:          100,
		UploadConcurrency: 1, // deterministic sequential slice order for cancellation after slice #1
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer client.Close()

	statePath := filepath.Join(t.TempDir(), "pan123-put-resume.json")
	run1Ctx, cancelRun1 := context.WithCancel(provider.WithUploadResumePath(ctx, statePath))
	defer cancelRun1()

	mu.Lock()
	cancelOnSlice2 = cancelRun1
	mu.Unlock()

	_, err = client.Put(run1Ctx, "resumable.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on mid-upload cancellation, got %v", err)
	}

	// Verify slice #1 progress was persisted to statePath.
	var saved openAPIResumeState
	if !loadResumeJSON(statePath, &saved) {
		t.Fatalf("expected resume state persisted at %s", statePath)
	}
	if saved.PreuploadID != "pre-resume-ctx-1" || len(saved.DoneSlices) != 1 || saved.DoneSlices[0] != 1 {
		t.Fatalf("unexpected persisted resume state: %+v", saved)
	}

	// Retry via Client.Put with the same resume state path -> must skip slice #1!
	mu.Lock()
	cancelOnSlice2 = nil
	mu.Unlock()

	entry, err := client.Put(provider.WithUploadResumePath(ctx, statePath), "resumable.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
	if err != nil {
		t.Fatalf("resumed Client.Put failed: %v", err)
	}
	if entry.Size != int64(len(payload)) || entry.Hash != md5Hex(payload) {
		t.Fatalf("unexpected resumed RemoteEntry: %+v", entry)
	}

	mu.Lock()
	gotCreates := createCalls
	gotSlice1 := sliceCalls[1]
	gotSlice2 := sliceCalls[2]
	gotSlice3 := sliceCalls[3]
	fid, _ := strconv.ParseInt(entry.RemoteID, 10, 64)
	gotData := append([]byte(nil), storedFiles[fid]...)
	mu.Unlock()

	if gotCreates != 1 {
		t.Fatalf("expected 1 /upload/v2/file/create call across resume, got %d", gotCreates)
	}
	if gotSlice1 != 1 || gotSlice2 != 1 || gotSlice3 != 1 {
		t.Fatalf("expected each slice uploaded exactly once (slice #1 skipped on retry), got counts: [1]=%d [2]=%d [3]=%d",
			gotSlice1, gotSlice2, gotSlice3)
	}
	if !bytes.Equal(gotData, payload) {
		t.Fatalf("assembled remote payload mismatch: got %d bytes, want %d bytes", len(gotData), len(payload))
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected resume state removed after completion, stat err=%v", err)
	}
}

func TestBatchDeleteAndMoveIfUnchanged(t *testing.T) {
	ctx := provider.WithFreshMetadata(context.Background())
	mock := newMockOpenAPIServer()
	defer mock.close()
	client, err := NewClient(Options{OpenAPIBaseURL: mock.url(), AccessToken: "fixture", TPSLimit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Mkdir(ctx, "src"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Mkdir(ctx, "dst"); err != nil {
		t.Fatal(err)
	}
	src, err := client.StatEntry(ctx, "src")
	if err != nil {
		t.Fatal(err)
	}
	dst, err := client.StatEntry(ctx, "dst")
	if err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	for i := 0; i < 4; i++ {
		mock.upsertFileLocked(src.FID, fmt.Sprintf("f%d.txt", i), []byte(fmt.Sprintf("payload-%d", i)))
	}
	mock.mu.Unlock()
	client.cache.invalidateSubtree(src.FID, "src")

	entries, err := client.List(ctx, "src")
	if err != nil || len(entries) != 4 {
		t.Fatalf("List src: %v (len=%d)", err, len(entries))
	}
	byName := make(map[string]provider.RemoteEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}

	stale := byName["f0.txt"]
	stale.Size++
	mock.mu.Lock()
	mock.trashCalls = 0
	mock.moveCalls = 0
	mock.mu.Unlock()
	errs := client.BatchDeleteIfUnchanged(ctx, []provider.BatchDeleteRequest{
		{Path: "src/f0.txt", Expected: stale},
		{Path: "src/f1.txt", Expected: byName["f1.txt"]},
		{Path: "src/f2.txt", Expected: byName["f2.txt"]},
	})
	if !errors.Is(errs[0], provider.ErrRemoteChanged) {
		t.Fatalf("f0 err = %v, want ErrRemoteChanged", errs[0])
	}
	if errs[1] != nil || errs[2] != nil {
		t.Fatalf("unexpected delete errors: %v", errs)
	}
	mock.mu.Lock()
	trashCalls := mock.trashCalls
	mock.mu.Unlock()
	if trashCalls != 1 {
		t.Fatalf("trash calls = %d, want 1 batch call", trashCalls)
	}

	survivors := []provider.RemoteEntry{byName["f0.txt"], byName["f3.txt"]}
	moveReqs := make([]provider.BatchMoveRequest, 0, len(survivors))
	for _, e := range survivors {
		moveReqs = append(moveReqs, provider.BatchMoveRequest{
			Src:      "src/" + e.Name,
			Dst:      "dst/" + e.Name,
			Expected: e,
		})
	}
	results := client.BatchMoveIfUnchanged(ctx, moveReqs)
	for i, res := range results {
		if res.Err != nil {
			t.Fatalf("move %d error: %v", i, res.Err)
		}
		if res.Entry.ParentID != strconv.FormatInt(dst.FID, 10) {
			t.Fatalf("move %d parent = %q, want %d", i, res.Entry.ParentID, dst.FID)
		}
	}
	mock.mu.Lock()
	moveCalls := mock.moveCalls
	for _, e := range survivors {
		fid, _ := strconv.ParseInt(e.RemoteID, 10, 64)
		if node := mock.nodes[fid]; node == nil || node.ParentFID != dst.FID {
			mock.mu.Unlock()
			t.Fatalf("node %d not moved to dst", fid)
		}
	}
	mock.mu.Unlock()
	if moveCalls != 1 {
		t.Fatalf("move calls = %d, want 1 batch call", moveCalls)
	}
}
