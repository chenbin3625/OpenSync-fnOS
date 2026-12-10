package xunlei

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func writeJSON(t *testing.T, w http.ResponseWriter, status int, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("encode response: %v", err)
	}
}

func newTestClient(t *testing.T, srv *httptest.Server, opts Options) *Client {
	t.Helper()
	if opts.AccessToken == "" && opts.RefreshToken == "" {
		opts.AccessToken = "access-1"
	}
	if opts.DeviceID == "" {
		opts.DeviceID = strings.Repeat("d", 32)
	}
	opts.APIBaseURL = srv.URL + "/drive/v1"
	opts.AuthBaseURL = srv.URL + "/v1"
	opts.HTTPClient = srv.Client()
	opts.RateLimitQPS = 1000
	client, err := NewClient(opts)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestListPaginationHeadersAndStatMissing(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/drive/v1/files" {
			http.NotFound(w, r)
			return
		}
		calls++
		if got := r.Header.Get("Authorization"); got != "Bearer access-1" {
			t.Fatalf("Authorization = %q", got)
		}
		if got := r.Header.Get("X-Device-Id"); got != strings.Repeat("d", 32) {
			t.Fatalf("X-Device-Id = %q", got)
		}
		if got := r.Header.Get("X-Client-Id"); got != "test-client" {
			t.Fatalf("X-Client-Id = %q", got)
		}
		if got := r.URL.Query().Get("parent_id"); got != "root-id" {
			t.Fatalf("parent_id = %q", got)
		}
		if r.URL.Query().Get("filters") == "" {
			t.Fatal("missing filters")
		}
		if r.URL.Query().Get("page_token") == "" {
			writeJSON(t, w, http.StatusOK, map[string]any{
				"files": []map[string]any{
					{"kind": kindFile, "id": "f1", "parent_id": "root-id", "name": "a.txt", "size": "5", "hash": "gcid-a"},
				},
				"next_page_token": "page-2",
			})
			return
		}
		writeJSON(t, w, http.StatusOK, map[string]any{
			"files": []map[string]any{
				{"kind": kindFolder, "id": "d1", "parent_id": "root-id", "name": "docs"},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{
		ClientID:     "test-client",
		RootFolderID: "root-id",
	})
	entries, err := client.List(context.Background(), "/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 2 || calls != 2 {
		t.Fatalf("entries=%d calls=%d", len(entries), calls)
	}
	if entries[0].RelPath != "a.txt" || entries[0].Size != 5 {
		t.Fatalf("unexpected file entry: %+v", entries[0])
	}
	if !entries[1].IsDir || entries[1].RelPath != "docs" {
		t.Fatalf("unexpected dir entry: %+v", entries[1])
	}

	if _, err := client.Stat(context.Background(), "missing.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("Stat missing error = %v", err)
	}
}

func TestRefreshOnUnauthorizedPersistsRotatedTokens(t *testing.T) {
	var filesCalls int
	var persisted map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v1/files":
			filesCalls++
			if filesCalls == 1 {
				writeJSON(t, w, http.StatusUnauthorized, map[string]any{"error": "token expired"})
				return
			}
			if got := r.Header.Get("Authorization"); got != "Bearer new-access" {
				t.Fatalf("Authorization after refresh = %q", got)
			}
			writeJSON(t, w, http.StatusOK, map[string]any{"files": []any{}})
		case "/v1/auth/token":
			var payload map[string]string
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode refresh: %v", err)
			}
			if payload["grant_type"] != "refresh_token" || payload["refresh_token"] != "refresh-1" || payload["client_id"] != "cid" {
				t.Fatalf("unexpected refresh payload: %+v", payload)
			}
			writeJSON(t, w, http.StatusOK, map[string]any{
				"token_type":    "Bearer",
				"access_token":  "new-access",
				"refresh_token": "refresh-2",
				"expires_in":    3600,
				"user_id":       "user-1",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{
		AccessToken:  "old-access",
		RefreshToken: "refresh-1",
		ClientID:     "cid",
		ClientSecret: "secret",
		OnCredentialUpdate: func(changes map[string]string) error {
			persisted = changes
			return nil
		},
	})
	if _, err := client.List(context.Background(), "/"); err != nil {
		t.Fatalf("List: %v", err)
	}
	if persisted["access_token"] != "new-access" || persisted["refresh_token"] != "refresh-2" || persisted["user_id"] != "user-1" {
		t.Fatalf("unexpected persisted credentials: %+v", persisted)
	}
	if persisted["token_expires_at"] == "" {
		t.Fatal("token_expires_at was not persisted")
	}
}

func TestInvalidRefreshTokenMapsAuthExpired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v1/files":
			writeJSON(t, w, http.StatusUnauthorized, map[string]any{"error": "token expired"})
		case "/v1/auth/token":
			writeJSON(t, w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{AccessToken: "old", RefreshToken: "bad"})
	if _, err := client.List(context.Background(), "/"); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("List error = %v", err)
	}
}

func TestRateLimitMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "2")
		writeJSON(t, w, http.StatusTooManyRequests, map[string]any{"error": "too many requests"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{AccessToken: "access"})
	_, err := client.List(context.Background(), "/")
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("List error = %v", err)
	}
	var rateErr *provider.RateLimitError
	if !errors.As(err, &rateErr) || rateErr.RetryAfter != 2*time.Second {
		t.Fatalf("RetryAfter mismatch: %+v", err)
	}
}

func TestCaptchaSignatureDefaultsAndRefresh(t *testing.T) {
	if got, want := captchaSignature("cid", "ver", "pkg", "dev", "123", nil), "1.67df3bc27c6384bda64af8620024d8a9"; got != want {
		t.Fatalf("captcha signature = %q, want %q", got, want)
	}

	var filesCalls int
	var persisted map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v1/files":
			filesCalls++
			if filesCalls == 1 {
				writeJSON(t, w, http.StatusOK, map[string]any{"error_code": 9, "error": "captcha token expired"})
				return
			}
			if got := r.Header.Get("X-Captcha-Token"); got != "cap-2" {
				t.Fatalf("X-Captcha-Token = %q", got)
			}
			writeJSON(t, w, http.StatusOK, map[string]any{"files": []any{}})
		case "/v1/shield/captcha/init":
			var payload captchaInitRequest
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode captcha init: %v", err)
			}
			if payload.Action != "GET:/drive/v1/files" {
				t.Fatalf("captcha action = %q", payload.Action)
			}
			if payload.CaptchaToken != "cap-1" || payload.ClientID != "cid" || payload.DeviceID != "dev" {
				t.Fatalf("unexpected captcha payload: %+v", payload)
			}
			if payload.Meta["timestamp"] == "" || !strings.HasPrefix(payload.Meta["captcha_sign"], "1.") {
				t.Fatalf("missing captcha signature meta: %+v", payload.Meta)
			}
			if want := captchaSignature("cid", "ver", "pkg", "dev", payload.Meta["timestamp"], nil); want != payload.Meta["captcha_sign"] {
				t.Fatalf("captcha_sign = %q, want %q", payload.Meta["captcha_sign"], want)
			}
			writeJSON(t, w, http.StatusOK, map[string]any{"captcha_token": "cap-2", "expires_in": 3600})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{
		AccessToken:   "access",
		ClientID:      "cid",
		ClientSecret:  "secret",
		ClientVersion: "ver",
		PackageName:   "pkg",
		DeviceID:      "dev",
		CaptchaToken:  "cap-1",
		OnCredentialUpdate: func(changes map[string]string) error {
			persisted = changes
			return nil
		},
	})
	if _, err := client.List(context.Background(), "/"); err != nil {
		t.Fatalf("List: %v", err)
	}
	if persisted["captcha_token"] != "cap-2" || persisted["captcha_token_expires_at"] == "" {
		t.Fatalf("captcha token was not persisted: %+v", persisted)
	}
}

func TestMkdirMoveCopyDelete(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	record := func(r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/files":
			record(r)
			parent := r.URL.Query().Get("parent_id")
			switch parent {
			case "":
				writeJSON(t, w, http.StatusOK, map[string]any{"files": []map[string]any{
					{"kind": kindFolder, "id": "d1", "parent_id": "", "name": "docs"},
					{"kind": kindFolder, "id": "d2", "parent_id": "", "name": "archive"},
				}})
			case "d1":
				writeJSON(t, w, http.StatusOK, map[string]any{"files": []map[string]any{
					{"kind": kindFile, "id": "f1", "parent_id": "d1", "name": "a.txt", "size": "3", "hash": "h1"},
				}})
			default:
				writeJSON(t, w, http.StatusOK, map[string]any{"files": []any{}})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files":
			record(r)
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if payload["kind"] != kindFolder || payload["name"] != "newdir" || payload["parent_id"] != "" {
				t.Fatalf("unexpected mkdir payload: %+v", payload)
			}
			writeJSON(t, w, http.StatusOK, map[string]any{"kind": kindFolder, "id": "d3", "name": "newdir", "parent_id": ""})
		case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files:batchMove":
			record(r)
			var payload struct {
				To struct {
					ParentID string `json:"parent_id"`
				} `json:"to"`
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if payload.To.ParentID != "d2" || len(payload.IDs) != 1 || payload.IDs[0] != "f1" {
				t.Fatalf("unexpected move payload: %+v", payload)
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files:batchCopy":
			record(r)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPatch && r.URL.Path == "/drive/v1/files/f1":
			record(r)
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if payload["name"] != "b.txt" {
				t.Fatalf("unexpected rename payload: %+v", payload)
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPatch && r.URL.Path == "/drive/v1/files/f1/trash":
			record(r)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{AccessToken: "access"})
	ctx := context.Background()
	if _, err := client.Mkdir(ctx, "newdir"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := client.Move(ctx, "docs/a.txt", "archive/b.txt"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if err := client.Copy(ctx, "docs/a.txt", "archive"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if err := client.Delete(ctx, "docs/a.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	joined := strings.Join(requests, "\n")
	for _, want := range []string{
		"POST /drive/v1/files:batchMove",
		"PATCH /drive/v1/files/f1",
		"POST /drive/v1/files:batchCopy",
		"PATCH /drive/v1/files/f1/trash",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing request %q in:\n%s", want, joined)
		}
	}
}

func TestOpenDownloadOffset(t *testing.T) {
	for _, ignoreRange := range []bool{false, true} {
		t.Run(fmt.Sprintf("ignore_range=%v", ignoreRange), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/drive/v1/files":
					writeJSON(t, w, http.StatusOK, map[string]any{"files": []map[string]any{
						{"kind": kindFile, "id": "f1", "parent_id": "", "name": "hello.txt", "size": "10"},
					}})
				case "/drive/v1/files/f1":
					writeJSON(t, w, http.StatusOK, map[string]any{
						"kind": kindFile, "id": "f1", "parent_id": "", "name": "hello.txt", "size": "10",
						"web_content_link": srvURL(r) + "/download",
					})
				case "/download":
					if r.Header.Get("User-Agent") == "" {
						t.Fatal("missing download User-Agent")
					}
					if ignoreRange {
						if got := r.Header.Get("Range"); got != "bytes=5-" {
							t.Fatalf("Range = %q", got)
						}
						_, _ = io.WriteString(w, "helloworld")
						return
					}
					if got := r.Header.Get("Range"); got != "bytes=5-" {
						t.Fatalf("Range = %q", got)
					}
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, "world")
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			client := newTestClient(t, srv, Options{AccessToken: "access"})
			rc, err := client.Open(context.Background(), "hello.txt", 5)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			body, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if string(body) != "world" {
				t.Fatalf("body = %q", body)
			}
		})
	}
}

func srvURL(r *http.Request) string {
	return "http://" + r.Host
}

func TestUploadMultipart(t *testing.T) {
	content := []byte("hello world")
	wantGCID, err := ComputeGCID(bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	if wantGCID != "67becf85308acf0261750da1075681ee5c412f05" {
		t.Fatalf("unexpected GCID vector: %s", wantGCID)
	}

	var mu sync.Mutex
	parts := make(map[int][]byte)
	var uploadCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode upload create: %v", err)
			}
			if payload["hash"] != wantGCID || payload["size"].(float64) != float64(len(content)) || payload["name"] != "big.bin" {
				t.Fatalf("unexpected upload create: %+v", payload)
			}
			writeJSON(t, w, http.StatusOK, map[string]any{
				"upload_type": uploadTypeResumable,
				"resumable": map[string]any{
					"kind":     "drive#resumable",
					"provider": "S3",
					"params": map[string]any{
						"access_key_id":     "ak",
						"access_key_secret": "sk",
						"bucket":            "bucket",
						"endpoint":          srvURL(r),
						"key":               "uploads/key.bin",
						"security_token":    "sts",
					},
				},
				"file": map[string]any{
					"kind": kindFile, "id": "f-up", "parent_id": "", "name": "big.bin", "size": fmt.Sprint(len(content)),
				},
			})
		case strings.HasPrefix(r.URL.Path, "/bucket/uploads/key.bin"):
			if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") ||
				!strings.Contains(r.Header.Get("Authorization"), "/xunlei/s3/aws4_request") {
				t.Fatalf("unexpected S3 Authorization: %q", r.Header.Get("Authorization"))
			}
			query := r.URL.Query()
			if r.Method == http.MethodPost && query.Has("uploads") {
				_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>uploads/key.bin</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`)
				return
			}
			if r.Method == http.MethodPut {
				partNumber := 0
				_, _ = fmt.Sscanf(query.Get("partNumber"), "%d", &partNumber)
				data, _ := io.ReadAll(r.Body)
				mu.Lock()
				parts[partNumber] = data
				uploadCalls++
				mu.Unlock()
				w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, partNumber))
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method == http.MethodPost && query.Get("uploadId") == "u1" {
				_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><ETag>"final"</ETag></CompleteMultipartUploadResult>`)
				return
			}
			http.NotFound(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/files/f-up":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"kind": kindFile, "id": "f-up", "parent_id": "", "name": "big.bin", "size": fmt.Sprint(len(content)), "phase": "PHASE_TYPE_COMPLETE",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, Options{
		AccessToken:       "access",
		UploadChunkSize:   5,
		UploadMinPartSize: 5,
		UploadConcurrency: 2,
	})
	entry, err := client.Put(context.Background(), "/big.bin", bytes.NewReader(content), int64(len(content)), time.Unix(1700000000, 0))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if entry.RemoteID != "f-up" || entry.RelPath != "big.bin" || entry.Size != int64(len(content)) {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	mu.Lock()
	defer mu.Unlock()
	if uploadCalls != 3 {
		t.Fatalf("upload part calls = %d, want 3", uploadCalls)
	}
	nums := make([]int, 0, len(parts))
	for n := range parts {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	var combined []byte
	for _, n := range nums {
		combined = append(combined, parts[n]...)
	}
	if !bytes.Equal(combined, content) {
		t.Fatalf("uploaded content = %q", combined)
	}
}

func TestUploadConfirmationFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"missing", http.StatusNotFound, `{"error":"not found"}`, provider.ErrNotFound},
		{"empty", http.StatusOK, "", provider.ErrRecoveryRequired},
		{"processing failed", http.StatusOK, `{"id":"upload-id","phase":"PHASE_TYPE_ERROR"}`, provider.ErrRecoveryRequired},
		{"canceled", http.StatusOK, `{"id":"upload-id","phase":"PHASE_TYPE_PENDING"}`, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var uploads, confirmations atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files":
					fmt.Fprintf(w, `{"upload_type":"UPLOAD_TYPE_RESUMABLE","resumable":{"params":{"endpoint":%q,"key":"obj","bucket":"bucket","access_key_id":"mock-id","access_key_secret":"mock-secret"}},"file":{"id":"upload-id","name":"one.txt","kind":"drive#file","phase":"PHASE_TYPE_PENDING"}}`, srvURL(r))
				case r.Method == http.MethodPut && r.URL.Path == "/bucket/obj":
					uploads.Add(1)
					w.Header().Set("ETag", `"ok"`)
				case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/files/upload-id":
					confirmations.Add(1)
					if tc.want == context.Canceled {
						cancel()
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			client := newTestClient(t, srv, Options{})
			entry, err := client.Put(ctx, "one.txt", strings.NewReader("x"), 1, time.Time{})
			if !errors.Is(err, tc.want) || entry.RemoteID != "" || uploads.Load() != 1 || confirmations.Load() != 1 {
				t.Fatalf("Put = %+v, %v; uploads=%d confirmations=%d", entry, err, uploads.Load(), confirmations.Load())
			}
			if _, cached := client.cachedEntry("one.txt", false); cached {
				t.Fatal("unconfirmed upload was cached")
			}
		})
	}
}

func TestRequestRateLimitsSharePacer(t *testing.T) {
	for name, throttledPath := range map[string]string{
		"drive": "/drive/v1/files", "refresh": "/v1/auth/token", "captcha": "/v1/shield/captcha/init",
		"download": "/download", "oss": "/bucket/obj",
	} {
		t.Run(name, func(t *testing.T) {
			var calls, throttled atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path == throttledPath {
					throttled.Add(1)
					w.Header().Set("Retry-After", "12")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				switch {
				case name == "captcha" && r.URL.Path == "/drive/v1/files":
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":"captcha_required","error_code":9}`)
				case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files":
					fmt.Fprintf(w, `{"upload_type":"UPLOAD_TYPE_RESUMABLE","resumable":{"params":{"endpoint":%q,"key":"obj","bucket":"bucket","access_key_id":"mock-id","access_key_secret":"mock-secret"}},"file":{"id":"upload-id"}}`, srvURL(r))
				case r.URL.Path == "/drive/v1/files":
					fmt.Fprint(w, `{"files":[{"kind":"drive#file","id":"download-id","name":"one.txt"}]}`)
				case r.URL.Path == "/drive/v1/files/download-id":
					fmt.Fprintf(w, `{"kind":"drive#file","id":"download-id","name":"one.txt","web_content_link":%q}`, srvURL(r)+"/download")
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			opts := Options{}
			if name == "refresh" {
				opts.RefreshToken = "refresh-only"
			}
			client := newTestClient(t, srv, opts)
			var err error
			switch name {
			case "oss":
				_, err = client.Put(t.Context(), "one.txt", strings.NewReader("x"), 1, time.Time{})
			case "download":
				var reader io.ReadCloser
				reader, err = client.Open(t.Context(), "one.txt", 0)
				if reader != nil {
					reader.Close()
				}
			default:
				_, err = client.List(t.Context(), "")
			}
			var rateErr *provider.RateLimitError
			if !errors.As(err, &rateErr) || rateErr.RetryAfter != 12*time.Second || throttled.Load() != 1 {
				t.Fatalf("throttled request = %v, calls=%d", err, throttled.Load())
			}
			pacer := client.Pacer()
			if pacer.CooldownRemaining() <= 0 || pacer.ConsecutiveRateLimits() != 1 || pacer.CurrentQPS() >= pacer.BaseQPS() {
				t.Fatalf("429 did not update shared Pacer once: cooldown=%v count=%d QPS=%v", pacer.CooldownRemaining(), pacer.ConsecutiveRateLimits(), pacer.CurrentQPS())
			}
			before := calls.Load()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			if _, err := client.List(ctx, ""); !errors.Is(err, context.DeadlineExceeded) || calls.Load() != before {
				t.Fatalf("List during cooldown = %v; requests before=%d after=%d", err, before, calls.Load())
			}
		})
	}
}

func TestDeltaListUnsupported(t *testing.T) {
	client := &Client{}
	if _, _, _, err := client.DeltaList(context.Background(), ""); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("DeltaList error = %v", err)
	}
}

func TestValidateConfigRejectsMaskedPlaceholders(t *testing.T) {
	if err := ValidateConfig(map[string]string{"access_token": "********"}); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("masked access token error = %v", err)
	}
	if err := ValidateConfig(map[string]string{"refresh_token": "refresh"}); err != nil {
		t.Fatalf("valid refresh token rejected: %v", err)
	}
	if _, err := NewClient(Options{AccessToken: "********"}); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("NewClient masked token error = %v", err)
	}
}
