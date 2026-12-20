package fnos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
		mu          sync.Mutex
		statusCode  = http.StatusOK
		respBody    string
		gotMethod   string
		gotPath     string
		gotAuth     string
		gotReqName  string
		gotReqID    string
		gotAppName  string
		gotReqPaths []string
		gotReqLang  string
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
			Req     string `json:"req"`
			ReqID   string `json:"reqId"`
			AppName string `json:"appName"`
			Data    struct {
				Path     []string `json:"path"`
				Language string   `json:"language"`
			} `json:"data"`
		}
		_ = json.Unmarshal(raw, &reqObj)

		mu.Lock()
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotReqName = reqObj.Req
		gotReqID = reqObj.ReqID
		gotAppName = reqObj.AppName
		gotReqPaths = reqObj.Data.Path
		gotReqLang = reqObj.Data.Language
		code := statusCode
		body := respBody
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	})

	t.Setenv("TRIM_APPNAME", "opensync")
	t.Setenv("TRIM_SYS_LANGUAGE", "zh-CN")
	ctx := context.Background()

	shapes := []struct {
		name string
		body string
		want string
	}{
		{name: "trimapp semanticPath", body: `{"reqId":"r0","code":0,"msg":"","data":[{"path":"/vol1/1000/Photos","semanticPath":"存储空间 1/chenbin 的文件/Photos"}]}`, want: "存储空间 1/chenbin 的文件/Photos"},
		{name: "trimapp data array displayPath", body: `{"reqId":"r1","code":0,"msg":"","data":[{"path":"/vol1/1000/Photos","displayPath":"/我的文件/Photos"}]}`, want: "/我的文件/Photos"},
		{name: "data.display_path", body: `{"code":0,"data":{"display_path":"/我的文件/Photos/"}}`, want: "/我的文件/Photos"},
		{name: "data.displayPath", body: `{"code":0,"data":{"displayPath":"/我的文件/Docs"}}`, want: "/我的文件/Docs"},
		{name: "data.path", body: `{"code":0,"data":{"path":"/我的文件/Video"}}`, want: "/我的文件/Video"},
		{name: "data.virtual_path", body: `{"code":0,"data":{"virtual_path":"/共享空间/Music"}}`, want: "/共享空间/Music"},
		{name: "data string", body: `{"code":0,"data":"/我的文件/Backup"}`, want: "/我的文件/Backup"},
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
			m, p, a, rn, rid, an, rps, rl := gotMethod, gotPath, gotAuth, gotReqName, gotReqID, gotAppName, gotReqPaths, gotReqLang
			mu.Unlock()
			if m != http.MethodPost || p != "/api/v1/trimapp" || a != "Bearer test-token" || rn != "trim.file.convertPath" || rid == "" || an != "opensync" || rl != "zh-CN" || len(rps) != 1 || rps[0] != "/vol1/1000/Photos" {
				t.Fatalf("unexpected request: method=%q path=%q auth=%q req=%q reqId=%q appName=%q lang=%q reqPaths=%v", m, p, a, rn, rid, an, rl, rps)
			}
		})
	}

	// Non-zero business code envelope must fail even on HTTP 200.
	setResp(http.StatusOK, `{"reqId":"r-err","code":200003,"msg":"Forbidden","data":null}`)
	if _, err := ConvertPath(ctx, sockPath, "test-token", "/vol1/1000/Photos"); err == nil {
		t.Fatalf("expected error on business code 200003")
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

func TestDynamicAuthorizedRootsLiveRefresh(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "folderA")
	dirB := filepath.Join(base, "folderB")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	var (
		mu       sync.Mutex
		liveList = []string{dirA}
		errCode  = 0
	)
	sockPath := startMockOpenAPIUnixServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/trimapp" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":"not_found","message":"api not found"}`)
			return
		}
		var req struct {
			Req     string `json:"req"`
			ReqID   string `json:"reqId"`
			AppName string `json:"appName"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Req != "trim.file.getSharedAccessibleFolders" || req.AppName == "" || req.ReqID == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"reqId": req.ReqID, "code": 200001, "msg": "Invalid Params", "data": nil})
			return
		}
		if r.Header.Get("Authorization") != "Bearer live-token" {
			_ = json.NewEncoder(w).Encode(map[string]any{"reqId": req.ReqID, "code": 200004, "msg": "Unauthorized", "data": nil})
			return
		}
		mu.Lock()
		code := errCode
		paths := append([]string(nil), liveList...)
		mu.Unlock()
		if code != 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{"reqId": req.ReqID, "code": code, "msg": "Forbidden", "data": nil})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"reqId": req.ReqID,
			"code":  0,
			"msg":   "",
			"data":  map[string]any{"paths": paths},
		})
	})

	// Startup env is empty; Open API dynamically provides authorized folders without restarting.
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", "")
	t.Setenv("TRIM_APPNAME", "opensync")
	t.Setenv("TRIM_API_SOCKET", sockPath)
	t.Setenv("TRIM_API_TOKEN", "live-token")

	mgr := NewManager(false, nil)
	ctx := context.Background()

	if _, err := mgr.ValidatePath(dirA); err != nil {
		t.Fatalf("expected dirA authorized dynamically, got %v", err)
	}
	if _, err := mgr.ValidatePath(dirB); !errors.Is(err, ErrPathNotAuthorized) {
		t.Fatalf("expected dirB unauthorized initially, got %v", err)
	}

	// Simulate user adding dirB in fnOS App Center without restarting OpenSync.
	mu.Lock()
	liveList = []string{dirA, dirB}
	mu.Unlock()

	if _, err := mgr.ValidatePath(dirB); err != nil {
		t.Fatalf("expected dirB authorized immediately without restart, got %v", err)
	}

	// Simulate user revoking dirA in fnOS App Center without restarting OpenSync.
	mu.Lock()
	liveList = []string{dirB}
	mu.Unlock()

	if _, err := mgr.ValidatePath(dirA); !errors.Is(err, ErrPathNotAuthorized) {
		t.Fatalf("expected dirA revoked immediately without restart, got %v", err)
	}
	if roots := mgr.DynamicAuthorizedRoots(ctx); len(roots) != 1 || roots[0] != dirB {
		t.Fatalf("expected live roots [%s], got %v", dirB, roots)
	}

	// Simulate Open API error -> falls back to static TRIM_DATA_ACCESSIBLE_PATHS.
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", dirA)
	mu.Lock()
	errCode = 200003
	mu.Unlock()

	if roots := mgr.DynamicAuthorizedRoots(ctx); len(roots) != 1 || roots[0] != dirA {
		t.Fatalf("expected fallback to static root [%s] on Open API error, got %v", dirA, roots)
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
		if r.URL.Path != "/api/v1/trimapp" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Req  string `json:"req"`
			Data struct {
				Path []string `json:"path"`
			} `json:"data"`
		}
		_ = json.Unmarshal(raw, &req)
		switch req.Req {
		case "trim.file.getSharedAccessibleFolders":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"paths": []string{root}},
			})
		case "trim.file.convertPath":
			if len(req.Data.Path) > 0 && req.Data.Path[0] == failTarget {
				failedCalls.Add(1)
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, `{"error":"unavailable"}`)
				return
			}
			convertCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": []map[string]string{
					{"path": root, "semanticPath": "/我的文件/媒体库"},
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

func TestDisplayPathCacheEnforcesMaxEntries(t *testing.T) {
	mgr := NewManager(false, nil)
	const total = displayPathCacheMaxEntries + 250
	for i := 0; i < total; i++ {
		mgr.storeDisplayPathCache("/sock", fmt.Sprintf("/vol1/dir-%d", i), fmt.Sprintf("/display/dir-%d", i), time.Minute)
	}
	mgr.displayPathMu.Lock()
	gotLen := len(mgr.displayPathCache)
	orderLen := mgr.displayPathOrder.Len()
	mgr.displayPathMu.Unlock()
	if gotLen > displayPathCacheMaxEntries {
		t.Fatalf("displayPathCache len = %d, want <= %d", gotLen, displayPathCacheMaxEntries)
	}
	if orderLen != gotLen {
		t.Fatalf("displayPathOrder len = %d, want %d", orderLen, gotLen)
	}
	if dp, ok := mgr.lookupDisplayPathCache("/sock", fmt.Sprintf("/vol1/dir-%d", total-1)); !ok || dp != fmt.Sprintf("/display/dir-%d", total-1) {
		t.Fatalf("expected newest entry retained, got (%q, %v)", dp, ok)
	}
	if _, ok := mgr.lookupDisplayPathCache("/sock", "/vol1/dir-0"); ok {
		t.Fatalf("expected oldest entry evicted")
	}
}

func TestIsDirReadable(t *testing.T) {
	base := t.TempDir()
	emptyDir := filepath.Join(base, "empty")
	nonEmptyDir := filepath.Join(base, "nonempty")
	filePath := filepath.Join(base, "file.txt")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nonEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmptyDir, "a"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !isDirReadable(emptyDir) {
		t.Fatal("expected empty dir to be readable")
	}
	if !isDirReadable(nonEmptyDir) {
		t.Fatal("expected non-empty dir to be readable")
	}
	if isDirReadable(filepath.Join(base, "missing")) {
		t.Fatal("expected missing dir not to be readable")
	}
	if isDirReadable(filePath) {
		t.Fatal("expected regular file not to be readable as dir")
	}
}

func TestCheckOpenAPISocketAndToken(t *testing.T) {
	t.Setenv("TRIM_API_SOCKET", filepath.Join(t.TempDir(), "missing.sock"))
	t.Setenv("FNNAS_GATEWAY_SOCKET", "")
	t.Setenv("TRIM_API_TOKEN", "  token-1  ")
	t.Setenv("FNNAS_API_TOKEN", "  token-2  ")
	if checkOpenAPISocket() {
		t.Fatal("expected checkOpenAPISocket() = false when socket does not exist even with TRIM_API_TOKEN set")
	}
	if got := openAPIToken(); got != "token-1" {
		t.Fatalf("openAPIToken() = %q, want %q", got, "token-1")
	}
	t.Setenv("TRIM_API_TOKEN", "   ")
	if got := openAPIToken(); got != "token-2" {
		t.Fatalf("openAPIToken() fallback = %q, want %q", got, "token-2")
	}
}

func TestParseAccessiblePathsCommaHandling(t *testing.T) {
	single := "/vol1/Photos, Videos"
	if got := parseAccessiblePaths(single); len(got) != 1 || got[0] != single {
		t.Fatalf("parseAccessiblePaths(%q) = %v, want single element", single, got)
	}
	if got := parseAccessiblePaths("/vol1/a,/vol2/b"); len(got) != 2 || got[0] != "/vol1/a" || got[1] != "/vol2/b" {
		t.Fatalf("parseAccessiblePaths comma-abs = %v", got)
	}
	if got := parseAccessiblePaths("/vol1/a, /vol2/b"); len(got) != 2 || got[0] != "/vol1/a" || got[1] != "/vol2/b" {
		t.Fatalf("parseAccessiblePaths comma-space-abs = %v", got)
	}
}

func TestConvertDisplayPathSkipsNegativeCacheOnCancelledCtx(t *testing.T) {
	var calls atomic.Int32
	sockPath := startMockOpenAPIUnixServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"code":0,"data":[{"semanticPath":"/我的文件/OK"}]}`)
	})
	t.Setenv("TRIM_API_SOCKET", sockPath)
	mgr := NewManager(false, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if dp := mgr.ConvertDisplayPath(ctx, "/vol1/test"); dp != "" {
		t.Fatalf("expected empty display path on canceled ctx, got %q", dp)
	}
	if _, ok := mgr.lookupDisplayPathCache(sockPath, "/vol1/test"); ok {
		t.Fatal("expected canceled ctx not to store negative cache entry")
	}
	if dp := mgr.ConvertDisplayPath(context.Background(), "/vol1/test"); dp != "/我的文件/OK" {
		t.Fatalf("expected live lookup to succeed after canceled call, got %q", dp)
	}
}

func TestOpenAPIRejectsOversizedResponse(t *testing.T) {
	sockPath := startMockOpenAPIUnixServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":"`+strings.Repeat("a", maxOpenAPIResponseBytes+10)+`"}`)
	})
	_, err := ConvertPath(context.Background(), sockPath, "", "/vol1/big")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversized response error, got %v", err)
	}
}
