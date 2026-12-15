package cloud139

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func (m *mockCloud139FS) newClient(t *testing.T, transport http.RoundTripper) *Client {
	t.Helper()
	client, err := NewClient(provider.Cloud139Options{
		Authorization:        makeTestAuth("13800138000", time.Now().Add(25*24*time.Hour)),
		RouteBaseURL:         m.server.URL,
		HTTPClient:           &http.Client{Transport: transport},
		CustomUploadPartSize: MinPartSize,
		UploadConcurrency:    2,
		RateLimitQPS:         100,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func TestDeleteIfUnchangedAfterParentRename(t *testing.T) {
	fs := newMockCloud139FS(t)
	client := fs.newClient(t, nil)
	ctx := t.Context()
	fs.mu.Lock()
	fs.nodes["original-dir"] = &mockNode{id: "original-dir", parentID: "/", name: "photos", isDir: true}
	fs.nodes["original-file"] = &mockNode{id: "original-file", parentID: "original-dir", name: "one"}
	fs.mu.Unlock()
	expected, err := client.Stat(ctx, "photos/one") // populate ancestor and leaf caches
	if err != nil {
		t.Fatal(err)
	}
	fs.mu.Lock()
	fs.nodes["original-dir"].name = "archive"
	fs.mu.Unlock()
	if err := client.DeleteIfUnchanged(ctx, "photos/one", expected); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("delete using the missing path: got %v, want ErrNotFound", err)
	}

	fs.mu.Lock()
	fs.nodes["new-dir"] = &mockNode{id: "new-dir", parentID: "/", name: "photos", isDir: true}
	fs.nodes["new-file"] = &mockNode{id: "new-file", parentID: "new-dir", name: "one"}
	fs.mu.Unlock()
	if err := client.DeleteIfUnchanged(ctx, "photos/one", expected); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("delete using the replaced path: got %v, want ErrRemoteChanged", err)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.lastDeleteEndpoint != "" || fs.nodes["original-file"] == nil || fs.nodes["new-file"] == nil {
		t.Fatal("conditional delete modified the renamed or replacement directory")
	}
}

func TestVerifyProbesFirstPageWithoutCachingPartialListing(t *testing.T) {
	fs := newMockCloud139FS(t)
	client := fs.newClient(t, nil)
	fs.mu.Lock()
	for _, name := range []string{"a", "b", "c"} { // mock pages contain at most two items
		fs.nodes[name] = &mockNode{id: name, parentID: "/", name: name}
	}
	fs.mu.Unlock()
	if _, err := client.Verify(t.Context()); err != nil {
		t.Fatal(err)
	}
	fs.mu.Lock()
	calls := fs.listRequests
	fs.mu.Unlock()
	if calls != 1 {
		t.Fatalf("Verify made %d list requests, want 1", calls)
	}
	entries, err := client.List(t.Context(), "")
	if err != nil || len(entries) != 3 {
		t.Fatalf("List after Verify: got %d entries, err %v", len(entries), err)
	}
}

func TestPendingCreateWithoutPartURLsUploadsContent(t *testing.T) {
	fs := newMockCloud139FS(t)
	client := fs.newClient(t, nil)
	fs.mu.Lock()
	fs.omitInitialPartURLs = true
	fs.mu.Unlock()

	body := []byte("pending upload contents")
	entry, err := client.Put(t.Context(), "doc", bytes.NewReader(body), int64(len(body)), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	stored := fs.findChildLocked("/", "doc")
	if stored == nil || stored.id != entry.RemoteID || !bytes.Equal(stored.data, body) || len(fs.uploads) != 0 {
		t.Fatal("Put returned success before the pending session published the file")
	}
}

func TestResumeAfterAllPartsWhenSessionIsGone(t *testing.T) {
	const target = "doc"
	const staging = ".opensync.tmp.recovery.doc"
	const contents = "contents"
	for _, tc := range []struct {
		name       string
		uploadName string
		stored     string
		reuse      bool
	}{
		{"expired before commit", target, "", false},
		{"completion response lost", target, contents, true},
		{"staging completion response lost", staging, contents, true},
		{"same size but different hash", target, "obsolete", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := newMockCloud139FS(t)
			client := fs.newClient(t, nil)
			resumePath := filepath.Join(t.TempDir(), "resume.json")
			ctx := provider.WithUploadResumePath(t.Context(), resumePath)
			modTime := time.Now().UTC()
			saved := uploadResumeState{
				ParentFileID: "/", RequestedName: target, UploadName: tc.uploadName,
				Size: int64(len(contents)), ModTimeNs: modTime.UnixNano(),
				ContentHash: fmt.Sprintf("%x", sha256.Sum256([]byte(contents))),
				PartSize:    MinPartSize, TotalParts: 1, DoneParts: []int{1},
				FileID: "saved-file", UploadID: "expired-upload",
			}
			saveResumeState(resumePath, saved)
			fs.mu.Lock()
			if tc.stored != "" {
				fs.nodes[saved.FileID] = &mockNode{
					id: saved.FileID, parentID: "/", name: tc.uploadName, data: []byte(tc.stored),
					hash: fmt.Sprintf("%x", sha256.Sum256([]byte(tc.stored))),
				}
			}
			if tc.uploadName == staging {
				fs.nodes["original"] = &mockNode{id: "original", parentID: "/", name: target, data: []byte("original")}
			}
			fs.mu.Unlock()

			src := newMockUploadSource([]byte(contents))
			entry, err := client.Put(ctx, target, src, saved.Size, modTime)
			if err != nil {
				t.Fatal(err)
			}
			if reused := entry.RemoteID == saved.FileID; reused != tc.reuse {
				t.Fatalf("reused saved file: got %v, want %v", reused, tc.reuse)
			}
			wantBytes := saved.Size
			if tc.reuse {
				wantBytes = 0
			}
			if got := src.throttled.Load(); got != wantBytes {
				t.Fatalf("uploaded %d bytes, want %d", got, wantBytes)
			}
			if _, err := os.Stat(resumePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("resume state still present after success: %v", err)
			}
			fs.mu.Lock()
			defer fs.mu.Unlock()
			published := fs.findChildLocked("/", target)
			if published == nil || published.id != entry.RemoteID || string(published.data) != contents || len(fs.nodes) != 2 {
				t.Fatalf("unexpected files after publication: %+v", fs.nodes)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestCompletionFailureKeepsResumeState(t *testing.T) {
	fs := newMockCloud139FS(t)
	client := fs.newClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/personal/file/complete" {
			r.Body.Close()
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Body:       io.NopCloser(strings.NewReader(`{"message":"暂时无法访问上传会话"}`)),
				Header:     make(http.Header),
			}, nil
		}
		return http.DefaultTransport.RoundTrip(r)
	}))
	resumePath := filepath.Join(t.TempDir(), "resume.json")
	ctx := provider.WithUploadResumePath(t.Context(), resumePath)
	body := []byte("contents")
	modTime := time.Now().UTC()
	saved := uploadResumeState{
		ParentFileID: "/", RequestedName: "doc", UploadName: "doc",
		Size: int64(len(body)), ModTimeNs: modTime.UnixNano(), ContentHash: fmt.Sprintf("%x", sha256.Sum256(body)),
		PartSize: MinPartSize, TotalParts: 1, DoneParts: []int{1},
		FileID: "saved-file", UploadID: "saved-upload",
	}
	saveResumeState(resumePath, saved)
	src := newMockUploadSource(body)
	_, err := client.Put(ctx, "doc", src, saved.Size, modTime)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusForbidden {
		t.Fatalf("expected completion error, got %v", err)
	}
	var retained uploadResumeState
	if !loadResumeJSON(resumePath, &retained) || retained.UploadID != saved.UploadID || src.throttled.Load() != 0 {
		t.Fatal("completion error discarded the saved session or restarted the upload")
	}
}

func TestCancelParallelUploadWithAllSlotsBusy(t *testing.T) {
	fs := newMockCloud139FS(t)
	synctest.Test(t, func(t *testing.T) {
		var started atomic.Int32
		release := make(chan struct{})
		client := fs.newClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			if r.Method == http.MethodPut {
				started.Add(1)
				<-release
				return nil, r.Context().Err()
			}
			w := httptest.NewRecorder()
			fs.handle(w, r)
			return w.Result(), nil
		}))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			payload := make([]byte, 2*MinPartSize+1) // three parts competing for two slots
			_, err := client.Put(ctx, "doc", bytes.NewReader(payload), int64(len(payload)), time.Now())
			result <- err
		}()
		synctest.Wait()
		active := started.Load()
		cancel()
		synctest.Wait() // let the blocked scheduler observe cancellation before either PUT returns
		close(release)
		synctest.Wait()
		if active != 2 || started.Load() != 2 {
			t.Fatalf("started PUTs before/after cancellation: %d/%d, want 2/2", active, started.Load())
		}
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Put returned %v, want context.Canceled", err)
			}
		default:
			t.Fatal("Put did not return after both canceled workers exited")
		}
	})
}

// serveVia returns a transport that answers through fs.handle after letting
// hook observe (and optionally replace) the decoded request body.
func serveVia(fs *mockCloud139FS, hook func(path string, body []byte) (*http.Response, bool)) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
			r.Body.Close()
		}
		if hook != nil {
			if resp, handled := hook(r.URL.Path, body); handled {
				return resp, nil
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		w := httptest.NewRecorder()
		fs.handle(w, r)
		return w.Result(), nil
	}
}

func TestPutFailureAfterRemoteMutationInvalidatesParentCache(t *testing.T) {
	fs := newMockCloud139FS(t)
	var client *Client
	client = fs.newClient(t, serveVia(fs, func(path string, body []byte) (*http.Response, bool) {
		// The backup rename reaches the server but its response is lost.
		if path != "/personal/file/update" || !bytes.Contains(body, []byte(swapBackupPrefix)) {
			return nil, false
		}
		req, _ := http.NewRequest(http.MethodPost, fs.server.URL+path, bytes.NewReader(body))
		fs.handle(httptest.NewRecorder(), req)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"success":false,"code":"5001","message":"injected lost response"}`)),
		}, true
	}))
	fs.mu.Lock()
	fs.nodes["original"] = &mockNode{id: "original", parentID: "/", name: "doc", data: []byte("old")}
	fs.mu.Unlock()

	ctx := t.Context()
	if _, err := client.List(ctx, ""); err != nil { // cache the root listing
		t.Fatal(err)
	}
	body := []byte("replacement")
	if _, err := client.Put(ctx, "doc", bytes.NewReader(body), int64(len(body)), time.Now()); err == nil {
		t.Fatal("Put succeeded despite the injected rename failure")
	}
	fs.mu.Lock()
	stillNamed := fs.findChildLocked("/", "doc") != nil
	fs.mu.Unlock()
	if stillNamed {
		t.Fatal("test setup: the original should have been renamed to its backup name")
	}
	if st, err := client.Stat(ctx, "doc"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("stale cache after failed Put: Stat = %+v, %v; want ErrNotFound", st, err)
	}
}

func TestMoveResolvesDestinationParentFreshly(t *testing.T) {
	fs := newMockCloud139FS(t)
	client := fs.newClient(t, nil)
	fs.mu.Lock()
	fs.nodes["file-a"] = &mockNode{id: "file-a", parentID: "/", name: "a", data: []byte("a")}
	fs.nodes["old-dst"] = &mockNode{id: "old-dst", parentID: "/", name: "dst", isDir: true}
	fs.mu.Unlock()

	ctx := t.Context()
	if _, err := client.List(ctx, ""); err != nil { // cache root, including dst -> old-dst
		t.Fatal(err)
	}
	fs.mu.Lock()
	fs.nodes["old-dst"].name = "dst-archive"
	fs.mu.Unlock()

	if err := client.Move(ctx, "a", "dst/a"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	parent := fs.nodes["file-a"].parentID
	current := fs.findChildLocked("/", "dst")
	if parent == "old-dst" || current == nil || current.id != parent {
		t.Fatalf("Move used stale cached destination parent: file parent=%s, current dst=%+v", parent, current)
	}
}

func TestMkdirAutoRenameInvalidatesParentListing(t *testing.T) {
	fs := newMockCloud139FS(t)
	client := fs.newClient(t, serveVia(fs, func(path string, body []byte) (*http.Response, bool) {
		// Another client creates "x" between our fresh listing and create call.
		if path == "/personal/file/create" && bytes.Contains(body, []byte(`"name":"x"`)) {
			fs.mu.Lock()
			if fs.findChildLocked("/", "x") == nil {
				fs.nodes["concurrent-x"] = &mockNode{id: "concurrent-x", parentID: "/", name: "x", isDir: true}
			}
			fs.mu.Unlock()
		}
		return nil, false
	}))

	ctx := t.Context()
	if _, err := client.List(ctx, ""); err != nil { // cache the empty root listing
		t.Fatal(err)
	}
	entry, err := client.Mkdir(ctx, "x")
	if err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if entry.RemoteID != "concurrent-x" {
		t.Fatalf("Mkdir returned %q, want the concurrently created folder", entry.RemoteID)
	}
	st, err := client.Stat(ctx, "x")
	if err != nil || st.RemoteID != "concurrent-x" {
		t.Fatalf("parent listing stayed stale after auto-rename: Stat = %+v, %v", st, err)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if dup := fs.findChildLocked("/", "x (1)"); dup != nil {
		t.Fatal("auto-renamed duplicate folder was not cleaned up")
	}
}
