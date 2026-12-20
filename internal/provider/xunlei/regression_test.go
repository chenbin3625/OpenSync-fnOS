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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type xlMockItem struct {
	ID       string
	ParentID string
	Name     string
	Kind     string
	Size     int
}

// xlMock is a small stateful Xunlei API used by the regression tests below.
type xlMock struct {
	t  *testing.T
	mu sync.Mutex

	nextID     int
	items      map[string]*xlMockItem
	uploads    map[string][]byte
	creates    []string // "parentID/name" of folder creations, in order
	fileParent []string // parent_id of file upload sessions
	failRename bool
	failUpload bool

	// pageSplit, when set, makes the listing of parentID pageSplit return its
	// first child on page one and the rest on page two.
	pageSplit string
	// beforePageTwo, when set, runs (outside the lock) after page two's
	// response is computed and before it is written.
	beforePageTwo func()
}

func newXLMock(t *testing.T) (*xlMock, *httptest.Server) {
	t.Helper()
	m := &xlMock{t: t, items: make(map[string]*xlMockItem), uploads: make(map[string][]byte)}
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return m, srv
}

func (m *xlMock) add(parentID, name, kind string, size int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addLocked(parentID, name, kind, size)
}

func (m *xlMock) addLocked(parentID, name, kind string, size int) string {
	m.nextID++
	id := fmt.Sprintf("id%d", m.nextID)
	m.items[id] = &xlMockItem{ID: id, ParentID: parentID, Name: name, Kind: kind, Size: size}
	return id
}

func (m *xlMock) childLocked(parentID, name string) *xlMockItem {
	for _, item := range m.items {
		if item.ParentID == parentID && item.Name == name {
			return item
		}
	}
	return nil
}

func (m *xlMock) find(path string) *xlMockItem {
	m.mu.Lock()
	defer m.mu.Unlock()
	parent := ""
	var cur *xlMockItem
	for _, name := range strings.Split(path, "/") {
		cur = m.childLocked(parent, name)
		if cur == nil {
			return nil
		}
		parent = cur.ID
	}
	return cur
}

func itemJSON(item *xlMockItem) map[string]any {
	return map[string]any{
		"kind": item.Kind, "id": item.ID, "parent_id": item.ParentID, "name": item.Name,
		"size": fmt.Sprint(item.Size), "phase": "PHASE_TYPE_COMPLETE",
	}
}

func (m *xlMock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/files":
		m.serveList(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files":
		var payload struct {
			Kind     string `json:"kind"`
			Name     string `json:"name"`
			ParentID string `json:"parent_id"`
			Size     int    `json:"size"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		m.mu.Lock()
		if payload.Kind == kindFolder {
			m.creates = append(m.creates, payload.ParentID+"/"+payload.Name)
			if existing := m.childLocked(payload.ParentID, payload.Name); existing != nil {
				m.mu.Unlock()
				writeJSON(m.t, w, http.StatusBadRequest, map[string]any{"error": "file_name_duplicated", "error_code": 3})
				return
			}
			id := m.addLocked(payload.ParentID, payload.Name, kindFolder, 0)
			item := *m.items[id]
			m.mu.Unlock()
			writeJSON(m.t, w, http.StatusOK, map[string]any{"file": itemJSON(&item)})
			return
		}
		m.fileParent = append(m.fileParent, payload.ParentID)
		if existing := m.childLocked(payload.ParentID, payload.Name); existing != nil {
			delete(m.items, existing.ID)
		}
		id := m.addLocked(payload.ParentID, payload.Name, kindFile, payload.Size)
		m.mu.Unlock()
		writeJSON(m.t, w, http.StatusOK, map[string]any{
			"upload_type": uploadTypeResumable,
			"resumable": map[string]any{"params": map[string]any{
				"access_key_id": "ak", "access_key_secret": "sk", "bucket": "bucket",
				"endpoint": srvURL(r), "key": "obj-" + id,
			}},
			"file": map[string]any{"kind": kindFile, "id": id, "parent_id": payload.ParentID, "name": payload.Name, "phase": "PHASE_TYPE_PENDING"},
		})
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/bucket/obj-"):
		data, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		fail := m.failUpload
		if !fail {
			m.uploads[strings.TrimPrefix(r.URL.Path, "/bucket/obj-")] = data
		}
		m.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code></Error>`)
			return
		}
		w.Header().Set("ETag", `"etag"`)
	case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files:batchMove":
		var payload struct {
			To struct {
				ParentID string `json:"parent_id"`
			} `json:"to"`
			IDs []string `json:"ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		m.mu.Lock()
		for _, id := range payload.IDs {
			if item := m.items[id]; item != nil {
				item.ParentID = payload.To.ParentID
			}
		}
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/trash"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/drive/v1/files/"), "/trash")
		m.mu.Lock()
		delete(m.items, id)
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/drive/v1/files/"):
		m.mu.Lock()
		fail := m.failRename
		m.mu.Unlock()
		if fail {
			writeJSON(m.t, w, http.StatusInternalServerError, map[string]any{"error": "internal", "error_code": 500})
			return
		}
		var payload struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		m.mu.Lock()
		if item := m.items[strings.TrimPrefix(r.URL.Path, "/drive/v1/files/")]; item != nil {
			item.Name = payload.Name
		}
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/drive/v1/files/"):
		m.mu.Lock()
		item := m.items[strings.TrimPrefix(r.URL.Path, "/drive/v1/files/")]
		var body map[string]any
		if item != nil {
			body = itemJSON(item)
		}
		m.mu.Unlock()
		if body == nil {
			writeJSON(m.t, w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		writeJSON(m.t, w, http.StatusOK, body)
	default:
		http.NotFound(w, r)
	}
}

func (m *xlMock) serveList(w http.ResponseWriter, r *http.Request) {
	parentID := r.URL.Query().Get("parent_id")
	token := r.URL.Query().Get("page_token")
	m.mu.Lock()
	var children []map[string]any
	for _, item := range m.items {
		if item.ParentID == parentID {
			children = append(children, itemJSON(item))
		}
	}
	split := m.pageSplit != "" && parentID == m.pageSplit && len(children) > 1
	hook := m.beforePageTwo
	m.mu.Unlock()
	if split {
		// Stable order: sort by name so page one is deterministic.
		for i := range children {
			for j := i + 1; j < len(children); j++ {
				if children[j]["name"].(string) < children[i]["name"].(string) {
					children[i], children[j] = children[j], children[i]
				}
			}
		}
		if token == "" {
			writeJSON(m.t, w, http.StatusOK, map[string]any{"files": children[:1], "next_page_token": "p2"})
			return
		}
		if hook != nil {
			hook()
		}
		writeJSON(m.t, w, http.StatusOK, map[string]any{"files": children[1:]})
		return
	}
	if children == nil {
		children = []map[string]any{}
	}
	writeJSON(m.t, w, http.StatusOK, map[string]any{"files": children})
}

// plainReader hides io.ReaderAt/io.Seeker so uploadReader must spool to disk,
// as it does for rclone crypt/compress streams.
type plainReader struct{ r io.Reader }

func (p plainReader) Read(b []byte) (int, error) { return p.r.Read(b) }

func TestUploadReaderRewindsSpoolForPlainReader(t *testing.T) {
	content := []byte("spooled upload body")
	body, ra, size, cleanup, err := uploadReader(plainReader{bytes.NewReader(content)}, int64(len(content)))
	if err != nil {
		t.Fatalf("uploadReader: %v", err)
	}
	defer cleanup()
	if size != int64(len(content)) {
		t.Fatalf("size = %d", size)
	}
	got, err := io.ReadAll(body)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("spooled body = %q, %v; want %q", got, err, content)
	}
	if seeker, ok := body.(io.Seeker); ok {
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
	}
	gcid, err := ComputeGCID(ra, size)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := ComputeGCID(bytes.NewReader(content), size)
	if gcid != want {
		t.Fatalf("GCID = %s, want %s", gcid, want)
	}
}

func TestPutPlainReaderUploadsFullContent(t *testing.T) {
	mock, srv := newXLMock(t)
	client := newTestClient(t, srv, Options{})
	content := []byte("crypt-compressed stream payload")
	entry, err := client.Put(context.Background(), "stream.bin", plainReader{bytes.NewReader(content)}, int64(len(content)), time.Time{})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	mock.mu.Lock()
	got := mock.uploads[entry.RemoteID]
	mock.mu.Unlock()
	if !bytes.Equal(got, content) {
		t.Fatalf("uploaded %q, want %q", got, content)
	}
}

func TestPathCacheExpiresAfterTTL(t *testing.T) {
	now := time.Unix(1700000000, 0)
	client := &Client{cacheTTL: 30 * time.Second, now: func() time.Time { return now }}
	client.cacheEntry("a.txt", provider.RemoteEntry{RemoteID: "f1", RelPath: "a.txt"})
	if _, ok := client.cachedEntry("a.txt", false); !ok {
		t.Fatal("fresh entry missing")
	}
	now = now.Add(29 * time.Second)
	if _, ok := client.cachedEntry("a.txt", false); !ok {
		t.Fatal("entry expired before TTL")
	}
	now = now.Add(time.Second)
	if _, ok := client.cachedEntry("a.txt", false); ok {
		t.Fatal("entry still cached after TTL")
	}
}

func TestInFlightListingDoesNotResurrectDeletedEntry(t *testing.T) {
	mock, srv := newXLMock(t)
	docs := mock.add("", "docs", kindFolder, 0)
	mock.add(docs, "a.txt", kindFile, 1)
	mock.add(docs, "b.txt", kindFile, 1)
	mock.pageSplit = docs // a.txt on page one, b.txt on page two

	client := newTestClient(t, srv, Options{})
	ctx := context.Background()

	// Hold the first List on page two (whose response already contains b.txt)
	// while b.txt is deleted concurrently.
	pageTwoReached := make(chan struct{})
	release := make(chan struct{})
	var once atomic.Bool
	mock.beforePageTwo = func() {
		if once.CompareAndSwap(false, true) {
			close(pageTwoReached)
			<-release
		}
	}

	listDone := make(chan error, 1)
	var listed []provider.RemoteEntry
	go func() {
		var err error
		listed, err = client.List(ctx, "docs")
		listDone <- err
	}()
	<-pageTwoReached
	if err := client.Delete(ctx, "docs/b.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	close(release)
	if err := <-listDone; err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("stale listing should still report what it saw, got %+v", listed)
	}
	if entry, ok := client.cachedEntry("docs/b.txt", false); ok {
		t.Fatalf("deleted entry resurrected in cache: %+v", entry)
	}
	if _, err := client.Stat(ctx, "docs/b.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("Stat deleted entry = %v, want ErrNotFound", err)
	}
}

func TestConcurrentListAndMutationsKeepCacheConsistent(t *testing.T) {
	mock, srv := newXLMock(t)
	docs := mock.add("", "docs", kindFolder, 0)
	for i := range 8 {
		mock.add(docs, fmt.Sprintf("f%d.txt", i), kindFile, 1)
	}
	client := newTestClient(t, srv, Options{})
	ctx := context.Background()

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 10 {
				if _, err := client.List(ctx, "docs"); err != nil {
					t.Errorf("List: %v", err)
					return
				}
			}
		})
	}
	for i := range 8 {
		wg.Go(func() {
			if err := client.Delete(ctx, fmt.Sprintf("docs/f%d.txt", i)); err != nil {
				t.Errorf("Delete: %v", err)
			}
		})
	}
	wg.Wait()
	for i := range 8 {
		if entry, ok := client.cachedEntry(fmt.Sprintf("docs/f%d.txt", i), false); ok {
			t.Fatalf("deleted entry still cached: %+v", entry)
		}
	}
}

func TestMoveInvalidatesCacheOnPartialFailure(t *testing.T) {
	mock, srv := newXLMock(t)
	docs := mock.add("", "docs", kindFolder, 0)
	mock.add("", "archive", kindFolder, 0)
	mock.add(docs, "a.txt", kindFile, 3)
	mock.failRename = true

	client := newTestClient(t, srv, Options{})
	ctx := context.Background()
	if _, err := client.Stat(ctx, "docs/a.txt"); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if _, err := client.Stat(ctx, "archive"); err != nil {
		t.Fatalf("Stat archive: %v", err)
	}
	// batchMove succeeds, the follow-up rename fails, and Move rolls back to docs/a.txt.
	if err := client.Move(ctx, "docs/a.txt", "archive/b.txt"); err == nil {
		t.Fatal("Move succeeded despite rename failure")
	}
	if mock.find("archive/a.txt") != nil || mock.find("docs/a.txt") == nil {
		t.Fatalf("expected rollback to restore docs/a.txt; archive/a.txt=%+v docs/a.txt=%+v",
			mock.find("archive/a.txt"), mock.find("docs/a.txt"))
	}
	if entry, ok := client.cachedEntry("docs/a.txt", false); ok {
		t.Fatalf("moved source still cached after partial failure: %+v", entry)
	}
	if entry, err := client.Stat(ctx, "docs/a.txt"); err != nil || entry.Name != "a.txt" {
		t.Fatalf("Stat restored source = %+v, %v", entry, err)
	}
}

func TestPutInvalidatesCacheOnUploadFailure(t *testing.T) {
	mock, srv := newXLMock(t)
	dir := mock.add("", "dir", kindFolder, 0)
	mock.add(dir, "one.txt", kindFile, 3)

	client := newTestClient(t, srv, Options{})
	ctx := context.Background()
	if _, err := client.Stat(ctx, "dir/one.txt"); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	mock.mu.Lock()
	mock.failUpload = true
	mock.mu.Unlock()
	if _, err := client.Put(ctx, "dir/one.txt", strings.NewReader("new!"), 4, time.Time{}); err == nil {
		t.Fatal("Put succeeded despite upload failure")
	}
	if entry, ok := client.cachedEntry("dir/one.txt", false); ok {
		t.Fatalf("overwritten entry still cached after failed Put: %+v", entry)
	}
}

func TestMkdirRecursiveIdempotent(t *testing.T) {
	mock, srv := newXLMock(t)
	client := newTestClient(t, srv, Options{})
	ctx := context.Background()

	entry, err := client.Mkdir(ctx, "a/b/c")
	if err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	c := mock.find("a/b/c")
	if c == nil || c.Kind != kindFolder || entry.RemoteID != c.ID || entry.RelPath != "a/b/c" || !entry.IsDir {
		t.Fatalf("Mkdir entry = %+v, remote = %+v", entry, c)
	}
	mock.mu.Lock()
	created := len(mock.creates)
	mock.mu.Unlock()
	if created != 3 {
		t.Fatalf("folder creates = %d, want 3", created)
	}

	// Repeated and concurrent calls reuse existing segments.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := client.Mkdir(ctx, "a/b/c/d"); err != nil {
				t.Errorf("concurrent Mkdir: %v", err)
			}
		})
	}
	wg.Wait()
	mock.mu.Lock()
	created = len(mock.creates)
	mock.mu.Unlock()
	if created != 4 {
		t.Fatalf("folder creates after concurrent Mkdir = %d, want 4", created)
	}
	if again, err := client.Mkdir(provider.WithFreshMetadata(ctx), "a/b/c"); err != nil || again.RemoteID != c.ID {
		t.Fatalf("repeated Mkdir = %+v, %v", again, err)
	}

	mock.add(mock.find("a").ID, "file.txt", kindFile, 1)
	if _, err := client.Mkdir(ctx, "a/file.txt/x"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("Mkdir through file = %v, want ErrNotFound", err)
	}
	if mock.find("a/file.txt/x") != nil {
		t.Fatal("Mkdir created a child under a file")
	}
}

func TestPutCreatesMissingParents(t *testing.T) {
	mock, srv := newXLMock(t)
	client := newTestClient(t, srv, Options{})
	content := []byte("nested")
	entry, err := client.Put(context.Background(), "x/y/file.txt", bytes.NewReader(content), int64(len(content)), time.Time{})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	y := mock.find("x/y")
	if y == nil || y.Kind != kindFolder {
		t.Fatalf("parent folders not created: %+v", y)
	}
	mock.mu.Lock()
	parents := append([]string(nil), mock.fileParent...)
	got := mock.uploads[entry.RemoteID]
	mock.mu.Unlock()
	if len(parents) != 1 || parents[0] != y.ID {
		t.Fatalf("upload parent_id = %v, want %s", parents, y.ID)
	}
	if entry.RelPath != "x/y/file.txt" || !bytes.Equal(got, content) {
		t.Fatalf("Put entry = %+v, uploaded %q", entry, got)
	}
}
