package wps

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestEnsureModeAndVerifyDoNotResolveWithoutCompanyID(t *testing.T) {
	var loginCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/islogin" {
			n := loginCalls.Add(1)
			companyID := int64(0)
			if n >= 3 {
				companyID = 99
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":             "ok",
				"userid":             42,
				"is_company_account": true,
				"current_companyid":  companyID,
			})
			return
		}
		if strings.Contains(r.URL.Path, "/groups") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "ok",
				"groups": []map[string]any{{"group_id": 7, "name": "企业空间"}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, ModeBusiness, "wps_sid=good")
	if err := c.ensureMode(context.Background()); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("first ensureMode = %v, want ErrAuthExpired", err)
	}
	if c.resolved {
		t.Fatal("ensureMode marked client resolved despite missing company_id")
	}
	if _, err := c.Verify(context.Background()); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("Verify without company_id = %v, want ErrAuthExpired", err)
	}
	if c.resolved {
		t.Fatal("Verify marked client resolved despite missing company_id")
	}
	res, err := c.Verify(context.Background())
	if err != nil || res.CompanyID != 99 || !c.resolved {
		t.Fatalf("third Verify = %+v, err=%v, resolved=%v", res, err, c.resolved)
	}
}

func TestUploadDataMultipartUsesExactContentLength(t *testing.T) {
	var (
		gotLength   int64
		gotTransfer []string
		gotFile     []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLength = r.ContentLength
		gotTransfer = append([]string(nil), r.TransferEncoding...)
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Errorf("ParseMultipartForm: %v", err)
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			t.Errorf("FormFile: %v", err)
		} else {
			gotFile, _ = io.ReadAll(f)
			_ = f.Close()
		}
		w.Header().Set("ETag", `"etag-1"`)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, ModeAuto, "wps_sid=good")
	payload := []byte("hello exact multipart content length")
	ticket := uploadCreateResponse{Method: http.MethodPost, URL: srv.URL + "/upload"}
	ticket.Request.FormData = map[string]string{"token": "abc"}

	res, err := c.uploadData(context.Background(), ticket, "hello.txt", bytes.NewReader(payload), int64(len(payload)), "")
	if err != nil {
		t.Fatalf("uploadData: %v", err)
	}
	if res.ETag != "etag-1" {
		t.Fatalf("ETag = %q, want etag-1", res.ETag)
	}
	if gotLength <= int64(len(payload)) {
		t.Fatalf("ContentLength = %d, want exact length > %d", gotLength, len(payload))
	}
	if len(gotTransfer) > 0 {
		t.Fatalf("unexpected Transfer-Encoding %v (should not be chunked)", gotTransfer)
	}
	if !bytes.Equal(gotFile, payload) {
		t.Fatalf("uploaded file = %q, want %q", gotFile, payload)
	}
}

type readSeekerOnly struct {
	data []byte
	pos  int64
}

func (r *readSeekerOnly) Read(p []byte) (int, error) {
	if r.pos >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += int64(n)
	return n, nil
}

func (r *readSeekerOnly) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = r.pos + offset
	case io.SeekEnd:
		next = int64(len(r.data)) + offset
	}
	r.pos = next
	return next, nil
}

func TestPrepareUploadBodyFastPaths(t *testing.T) {
	full := []byte("prefix-hello-world-body")
	wantPart := full[7:]
	s1 := sha1.Sum(wantPart)
	s2 := sha256.Sum256(wantPart)
	wantSHA1, wantSHA256 := hex.EncodeToString(s1[:]), hex.EncodeToString(s2[:])

	t.Run("ReaderAt with offset", func(t *testing.T) {
		br := bytes.NewReader(full)
		_, _ = br.Seek(7, io.SeekStart)
		h1, h2, body, cleanup, err := prepareUploadBody(br, int64(len(wantPart)))
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		got, _ := io.ReadAll(body)
		if h1 != wantSHA1 || h2 != wantSHA256 || !bytes.Equal(got, wantPart) {
			t.Fatalf("got h1=%s h2=%s body=%q", h1, h2, got)
		}
	})

	t.Run("ReadSeeker without ReaderAt", func(t *testing.T) {
		rs := &readSeekerOnly{data: full, pos: 7}
		h1, h2, body, cleanup, err := prepareUploadBody(rs, int64(len(wantPart)))
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		got, _ := io.ReadAll(body)
		if h1 != wantSHA1 || h2 != wantSHA256 || !bytes.Equal(got, wantPart) {
			t.Fatalf("got h1=%s h2=%s body=%q", h1, h2, got)
		}
	})
}

func TestMoveRejectsSelfDescendantAndStagesCollision(t *testing.T) {
	mock, server := newMockWPS(t)
	dirA := mock.addFile(10, 0, "dirA", true, nil)
	dirB := mock.addFile(10, 0, "dirB", true, nil)
	src := mock.addFile(10, dirA.ID, "same.txt", false, []byte("from-A"))
	existing := mock.addFile(10, dirB.ID, "same.txt", false, []byte("stay-in-B"))
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	ctx := context.Background()

	if err := client.Move(ctx, "我的云文档/dirA", "我的云文档/dirA/sub"); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("self-descendant Move = %v, want ErrUnsupported", err)
	}
	if err := client.Move(ctx, "我的云文档/dirA/same.txt", "我的云文档/dirB/renamed.txt"); err != nil {
		t.Fatalf("cross-dir move+rename with collision failed: %v", err)
	}
	mock.mu.Lock()
	_, moved, okMoved := mock.findID(src.ID)
	_, kept, okKept := mock.findID(existing.ID)
	mock.mu.Unlock()
	if !okMoved || moved.ParentID != dirB.ID || moved.Name != "renamed.txt" {
		t.Fatalf("moved = %+v ok=%v", moved, okMoved)
	}
	if !okKept || kept.ParentID != dirB.ID || kept.Name != "same.txt" || string(kept.Data) != "stay-in-B" {
		t.Fatalf("colliding file was disturbed: %+v ok=%v", kept, okKept)
	}
}

func TestWPSDirAndGroupCacheRespectsFreshMetadata(t *testing.T) {
	var (
		mu         sync.Mutex
		groupCalls int
		listCalls  int
	)
	now := time.Unix(1700000000, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v3/islogin":
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "ok", "userid": 1, "is_company_account": false})
		case r.URL.Path == "/api/v3/groups":
			mu.Lock()
			groupCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "ok", "groups": []map[string]any{{"id": 10, "name": "我的云文档"}}})
		case strings.HasSuffix(r.URL.Path, "/files"):
			mu.Lock()
			listCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "ok", "files": []map[string]any{}, "next_offset": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, ModeAuto, "wps_sid=good")
	c.now = func() time.Time { return now }
	if _, err := c.List(context.Background(), "我的云文档"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(context.Background(), "我的云文档"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gc, lc := groupCalls, listCalls
	mu.Unlock()
	if gc != 1 || lc != 1 {
		t.Fatalf("expected cache hit (groups=1, list=1), got groups=%d list=%d", gc, lc)
	}
	if _, err := c.List(provider.WithFreshMetadata(context.Background()), "我的云文档"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gc, lc = groupCalls, listCalls
	mu.Unlock()
	if gc != 2 || lc != 2 {
		t.Fatalf("FreshMetadataRequired should bypass cache, got groups=%d list=%d", gc, lc)
	}
}
