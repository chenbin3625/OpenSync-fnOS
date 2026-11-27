package fnos

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestAuthorizedPathsAndSymlinkTraversalProtection(t *testing.T) {
	base := t.TempDir()
	allowed := filepath.Join(base, "allowed")
	sub := filepath.Join(allowed, "photos")
	outside := filepath.Join(base, "secret")

	for _, d := range []string{sub, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	// Symlink inside allowed pointing outside must be rejected!
	escapeLink := filepath.Join(allowed, "escape")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", allowed)
	mgr := NewManager(false, nil)

	valid, err := mgr.ValidatePath(sub)
	if err != nil {
		t.Fatalf("expected authorized subpath, got err: %v", err)
	}
	if valid == "" {
		t.Fatalf("empty valid path")
	}

	if _, err := mgr.ValidatePath(outside); !errors.Is(err, ErrPathNotAuthorized) {
		t.Fatalf("expected ErrPathNotAuthorized for outside dir, got %v", err)
	}
	if _, err := mgr.ValidatePath(escapeLink); !errors.Is(err, ErrPathNotAuthorized) {
		t.Fatalf("expected ErrPathNotAuthorized for escaping symlink, got %v", err)
	}

	probe := mgr.ProbeFolder(sub)
	if !probe.Authorized || !probe.Readable || !probe.Writable {
		t.Fatalf("expected readable+writable probe, got %+v", probe)
	}
}

func startMockOpenAPIUnixServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()

	// Use short /tmp dir to stay well under macOS 104-byte Unix socket sun_path limit.
	sockDir, err := os.MkdirTemp("/tmp", "fnos-openapi-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "api.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sockPath
}

func TestConvertPathResponseShapesAndErrors(t *testing.T) {
	var (
		mu         sync.Mutex
		statusCode = http.StatusOK
		respBody   string
		gotMethod  string
		gotPath    string
		gotAuth    string
		gotReqPath string
	)
	setResp := func(code int, body string) {
		mu.Lock()
		statusCode = code
		respBody = body
		mu.Unlock()
	}

	sockPath := startMockOpenAPIUnixServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var reqObj struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(raw, &reqObj)

		mu.Lock()
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotReqPath = reqObj.Path
		code := statusCode
		body := respBody
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	})

	ctx := context.Background()

	shapes := []struct {
		name string
		body string
		want string
	}{
		{name: "data.display_path", body: `{"data":{"display_path":"/我的文件/Photos/"}}`, want: "/我的文件/Photos"},
		{name: "data.displayPath", body: `{"data":{"displayPath":"/我的文件/Docs"}}`, want: "/我的文件/Docs"},
		{name: "data.path", body: `{"data":{"path":"/我的文件/Video"}}`, want: "/我的文件/Video"},
		{name: "data.virtual_path", body: `{"data":{"virtual_path":"/共享空间/Music"}}`, want: "/共享空间/Music"},
		{name: "data string", body: `{"data":"/我的文件/Backup"}`, want: "/我的文件/Backup"},
		{name: "top display_path", body: `{"display_path":"/我的文件/Top1"}`, want: "/我的文件/Top1"},
		{name: "top displayPath", body: `{"displayPath":"/我的文件/Top2"}`, want: "/我的文件/Top2"},
		{name: "top path", body: `{"path":"/我的文件/Top3"}`, want: "/我的文件/Top3"},
		{name: "top virtual_path", body: `{"virtual_path":"/我的文件/Top4"}`, want: "/我的文件/Top4"},
		{name: "top result", body: `{"result":"/我的文件/Top5"}`, want: "/我的文件/Top5"},
		{name: "prefer display_path over path", body: `{"data":{"path":"/vol1/1000/Photos","display_path":"/我的文件/Photos"}}`, want: "/我的文件/Photos"},
	}

	for _, tc := range shapes {
		t.Run(tc.name, func(t *testing.T) {
			setResp(http.StatusOK, tc.body)
			got, err := ConvertPath(ctx, sockPath, "test-token", "/vol1/1000/Photos")
			if err != nil {
				t.Fatalf("ConvertPath failed: %v", err)
			}
			if got != tc.want {
				t.Fatalf("ConvertPath = %q, want %q", got, tc.want)
			}
			mu.Lock()
			m, p, a, rp := gotMethod, gotPath, gotAuth, gotReqPath
			mu.Unlock()
			if m != http.MethodPost || p != "/trim.file.convertPath" || a != "Bearer test-token" || rp != "/vol1/1000/Photos" {
				t.Fatalf("unexpected request: method=%q path=%q auth=%q reqPath=%q", m, p, a, rp)
			}
		})
	}

	// Non-2xx HTTP status must fail.
	setResp(http.StatusInternalServerError, `{"error":"boom"}`)
	if _, err := ConvertPath(ctx, sockPath, "", "/vol1/1000/Photos"); err == nil {
		t.Fatalf("expected error on HTTP 500")
	}

	// Empty / missing path payloads must fail.
	for _, body := range []string{"", "{}", `{"data":""}`, `{"data":{}}`, "not-json"} {
		setResp(http.StatusOK, body)
		if _, err := ConvertPath(ctx, sockPath, "", "/vol1/1000/Photos"); err == nil {
			t.Fatalf("expected error for body %q", body)
		}
	}

	// Empty args must fail.
	if _, err := ConvertPath(ctx, "", "", "/vol1/1000/Photos"); err == nil {
		t.Fatalf("expected error for empty socket path")
	}
	if _, err := ConvertPath(ctx, sockPath, "", ""); err == nil {
		t.Fatalf("expected error for empty real path")
	}
}

func TestManagerListFoldersDisplayPathAndCache(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "Media")
	child2025 := filepath.Join(root, "2025")
	child2026 := filepath.Join(root, "2026")
	grandchild := filepath.Join(child2026, "Summer")
	for _, d := range []string{child2025, grandchild} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	var convertCalls atomic.Int32
	var failedCalls atomic.Int32
	failTarget := filepath.Join(base, "Broken")

	sockPath := startMockOpenAPIUnixServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/trim.file.getSharedAccessibleFolders":
			_, _ = io.WriteString(w, `{"data":[]}`)
		case "/trim.file.convertPath":
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(raw, &req)
			if req.Path == failTarget {
				failedCalls.Add(1)
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, `{"error":"unavailable"}`)
				return
			}
			convertCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]string{
					"display_path": "/我的文件/媒体库",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", root)
	t.Setenv("TRIM_API_SOCKET", sockPath)
	t.Setenv("TRIM_API_TOKEN", "cache-token")

	mgr := NewManager(false, nil)

	// 1. Listing roots converts root display path via 1 Open API call.
	roots, err := mgr.ListFolders("")
	if err != nil {
		t.Fatalf("ListFolders root failed: %v", err)
	}
	if len(roots) != 1 {
		t.Fatalf("expected 1 root, got %+v", roots)
	}
	if roots[0].DisplayPath != "/我的文件/媒体库" {
		t.Fatalf("expected root DisplayPath=/我的文件/媒体库, got %q", roots[0].DisplayPath)
	}
	if got := convertCalls.Load(); got != 1 {
		t.Fatalf("expected 1 convertPath call, got %d", got)
	}

	// 2. Listing roots again hits TTL cache (no new RPC).
	rootsAgain, err := mgr.ListFolders("")
	if err != nil || len(rootsAgain) != 1 || rootsAgain[0].DisplayPath != "/我的文件/媒体库" {
		t.Fatalf("unexpected cached roots: %+v err=%v", rootsAgain, err)
	}
	if got := convertCalls.Load(); got != 1 {
		t.Fatalf("expected cached root lookup to make 0 extra RPC calls, total=%d", got)
	}

	// 3. Listing children reuses cached parent DisplayPath + name (still 1 total RPC call).
	children, err := mgr.ListFolders(root)
	if err != nil {
		t.Fatalf("ListFolders(root) failed: %v", err)
	}
	if len(children) != 2 {
		t.Fatalf("expected 2 child dirs, got %+v", children)
	}
	if children[0].Name != "2025" || children[0].DisplayPath != "/我的文件/媒体库/2025" {
		t.Fatalf("unexpected child[0]: %+v", children[0])
	}
	if children[1].Name != "2026" || children[1].DisplayPath != "/我的文件/媒体库/2026" {
		t.Fatalf("unexpected child[1]: %+v", children[1])
	}
	if got := convertCalls.Load(); got != 1 {
		t.Fatalf("expected child derivation to reuse cached parent without RPC, total=%d", got)
	}

	// 4. Drilling into grandchild reuses cached child DisplayPath (still 1 total RPC call).
	grandchildren, err := mgr.ListFolders(children[1].Path)
	if err != nil {
		t.Fatalf("ListFolders(2026) failed: %v", err)
	}
	if len(grandchildren) != 1 || grandchildren[0].Name != "Summer" || grandchildren[0].DisplayPath != "/我的文件/媒体库/2026/Summer" {
		t.Fatalf("unexpected grandchildren: %+v", grandchildren)
	}
	if got := convertCalls.Load(); got != 1 {
		t.Fatalf("expected grandchild derivation to reuse cached child without RPC, total=%d", got)
	}

	// 5. Negative cache avoids hammering failing endpoints repeatedly.
	ctx := context.Background()
	if dp := mgr.ConvertDisplayPath(ctx, failTarget); dp != "" {
		t.Fatalf("expected empty DisplayPath on HTTP 502, got %q", dp)
	}
	if dp := mgr.ConvertDisplayPath(ctx, failTarget); dp != "" {
		t.Fatalf("expected cached empty DisplayPath on second call, got %q", dp)
	}
	if got := failedCalls.Load(); got != 1 {
		t.Fatalf("expected negative cache to keep failed RPC count at 1, got %d", got)
	}

	// 6. Concurrent ConvertDisplayPath calls must be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if dp := mgr.ConvertDisplayPath(ctx, root); dp != "/我的文件/媒体库" {
					t.Errorf("concurrent ConvertDisplayPath mismatch: %q", dp)
				}
			}
		}()
	}
	wg.Wait()
}
