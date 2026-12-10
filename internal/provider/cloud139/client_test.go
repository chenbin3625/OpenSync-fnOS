package cloud139

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func makeTestAuth(account string, expiresAt time.Time) string {
	tok := fmt.Sprintf("t1|t2|t3|%d", expiresAt.UnixMilli())
	return base64.StdEncoding.EncodeToString([]byte("pc:" + account + ":" + tok))
}

type mockUploadSource struct {
	data        []byte
	offset      int64
	unthrottled atomic.Int32
	throttled   atomic.Int64
	reported    atomic.Int64
}

func newMockUploadSource(data []byte) *mockUploadSource {
	return &mockUploadSource{data: data}
}

func (s *mockUploadSource) Read(p []byte) (int, error) {
	if s.offset >= int64(len(s.data)) {
		return 0, io.EOF
	}
	n := copy(p, s.data[s.offset:])
	s.offset += int64(n)
	return n, nil
}

func (s *mockUploadSource) UnthrottledReaderAt() io.ReaderAt {
	s.unthrottled.Add(1)
	return bytes.NewReader(s.data)
}

func (s *mockUploadSource) ThrottleBytes(_ context.Context, n int) error {
	s.throttled.Add(int64(n))
	return nil
}

func (s *mockUploadSource) ReportProgress(delta int64) {
	s.reported.Add(delta)
}

func TestParseAuthorizationFormats(t *testing.T) {
	exp := time.Now().Add(20 * 24 * time.Hour).Truncate(time.Millisecond).UTC()
	b64 := makeTestAuth("13800138000", exp)

	// 1. With "Basic " prefix.
	info, err := ParseAuthorization("Basic " + b64)
	if err != nil {
		t.Fatalf("ParseAuthorization(Basic): %v", err)
	}
	if info.Account != "13800138000" || info.Prefix != "pc" || !info.ExpiresAt.Equal(exp) || info.Authorization != b64 {
		t.Fatalf("unexpected info: %+v", info)
	}

	// 2. Plaintext "pc:account:token" pasted directly.
	raw := fmt.Sprintf("pc:13911112222:aaa|bbb|ccc|%d", exp.UnixMilli())
	info2, err := ParseAuthorization(raw)
	if err != nil {
		t.Fatalf("ParseAuthorization(plaintext): %v", err)
	}
	if info2.Account != "13911112222" || !info2.ExpiresAt.Equal(exp) {
		t.Fatalf("unexpected plaintext info: %+v", info2)
	}

	// 3. Invalid inputs.
	for _, bad := range []string{"", "Basic ", "not-valid", base64.StdEncoding.EncodeToString([]byte("pc:onlytwo"))} {
		if _, err := ParseAuthorization(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}

func TestEncodeURIComponentAndCalcSign(t *testing.T) {
	// Filenames with JS-safe punctuation (! ' ( ) *) and spaces must match JS encodeURIComponent.
	body := `{"name":"Movie (2024) - Bob's Cut!*.mkv"}`
	enc := encodeURIComponent(body)
	for _, kept := range []string{"(", ")", "'", "!", "*", "%20"} {
		if !strings.Contains(enc, kept) {
			t.Fatalf("encodeURIComponent(%q) = %q, expected literal %q", body, enc, kept)
		}
	}
	for _, wrong := range []string{"+", "%21", "%27", "%28", "%29", "%2A"} {
		if strings.Contains(enc, wrong) {
			t.Fatalf("encodeURIComponent(%q) = %q, unexpectedly contained %q", body, enc, wrong)
		}
	}

	// Deterministic signature verification.
	sig1 := calcSign(body, "2026-12-09 12:00:00", "abcdef0123456789")
	sig2 := calcSign(body, "2026-12-09 12:00:00", "abcdef0123456789")
	if len(sig1) != 32 || sig1 != sig2 || sig1 != strings.ToUpper(sig1) {
		t.Fatalf("invalid signature: %q", sig1)
	}
}

func TestTokenProactiveRefreshAndDualCandidateFallback(t *testing.T) {
	soonExp := time.Now().Add(5 * 24 * time.Hour).UTC()
	freshExp := time.Now().Add(29 * 24 * time.Hour).Truncate(time.Millisecond).UTC()
	initialAuth := makeTestAuth("13800138000", soonExp)
	freshToken := fmt.Sprintf("newtok|x|y|%d", freshExp.UnixMilli())

	var refreshCalls atomic.Int32
	var receivedTokens []string
	var mu sync.Mutex

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tellin/authTokenRefresh.do":
			raw, _ := io.ReadAll(r.Body)
			bodyStr := string(raw)
			call := refreshCalls.Add(1)
			mu.Lock()
			receivedTokens = append(receivedTokens, bodyStr)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			if call == 1 {
				// Reject full token blob to exercise dual-candidate fallback to leading segment.
				_, _ = w.Write([]byte(`<root><return>1</return><desc>token does not exist</desc></root>`))
				return
			}
			_, _ = fmt.Fprintf(w, `<root><return>0</return><token>%s</token></root>`, freshToken)
		case "/user/route/qryRoutePolicy":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"code":    "0000",
				"data": map[string]any{
					"userDomainId": "dom-1",
					"routePolicyList": []map[string]any{
						{"modName": "personal", "httpsUrl": srv.URL + "/personal"},
					},
				},
			})
		case "/user/disk/quota/detail":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"code":    "0000",
				"data":    map[string]any{"diskSize": 20480, "freeDiskSize": 15360},
			})
		case "/personal/file/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"code":    "0000",
				"data":    map[string]any{"items": []any{}, "nextPageCursor": ""},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var persistedAuth string
	var persistedExp time.Time
	client, err := NewClient(provider.Cloud139Options{
		Authorization: initialAuth,
		RouteBaseURL:  srv.URL,
		RefreshURL:    srv.URL + "/tellin/authTokenRefresh.do",
		RateLimitQPS:  100,
		OnAuthorizationUpdate: func(auth string, exp time.Time) {
			persistedAuth = auth
			persistedExp = exp
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	res, err := client.Verify(context.Background())
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if refreshCalls.Load() != 2 {
		t.Fatalf("expected 2 refresh attempts (full blob + leading segment), got %d", refreshCalls.Load())
	}
	if !strings.Contains(receivedTokens[0], "<token>t1|t2|t3|") || !strings.Contains(receivedTokens[1], "<token>t1</token>") {
		t.Fatalf("unexpected refresh payloads: %+v", receivedTokens)
	}
	wantAuth := base64.StdEncoding.EncodeToString([]byte("pc:13800138000:" + freshToken))
	if persistedAuth != wantAuth || !persistedExp.Equal(freshExp) {
		t.Fatalf("unexpected persisted credentials: auth=%q exp=%v", persistedAuth, persistedExp)
	}
	if res.TotalSpace != 20480*(1<<20) || res.FreeSpace != 15360*(1<<20) || res.UsedSpace != 5120*(1<<20) {
		t.Fatalf("unexpected quota: %+v", res)
	}
}

func TestOnDemandAuthRecoveryAndRegionalHostRefresh(t *testing.T) {
	validExp := time.Now().Add(25 * 24 * time.Hour).UTC()
	oldAuth := makeTestAuth("13800138000", validExp)
	newToken := fmt.Sprintf("rotated|x|y|%d", validExp.UnixMilli())
	newAuth := base64.StdEncoding.EncodeToString([]byte("pc:13800138000:" + newToken))

	var routeCalls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/route/qryRoutePolicy":
			n := routeCalls.Add(1)
			host := srv.URL + "/region1"
			if n >= 2 {
				host = srv.URL + "/region2"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"routePolicyList": []map[string]any{
						{"modName": "personal", "httpsUrl": host},
					},
				},
			})
		case "/tellin/authTokenRefresh.do":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, `<root><return>0</return><token>%s</token></root>`, newToken)
		case "/region1/file/list":
			// Always reject on stale region1 even after token refresh so client re-resolves route!
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "code": "9000", "message": "auth expired"})
		case "/region2/file/list":
			if r.Header.Get("Authorization") != "Basic "+newAuth {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"items": []map[string]any{
						{"fileId": "f1", "name": "hello.txt", "type": "file", "size": 5},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewClient(provider.Cloud139Options{
		Authorization: oldAuth,
		RouteBaseURL:  srv.URL,
		RefreshURL:    srv.URL + "/tellin/authTokenRefresh.do",
		RateLimitQPS:  100,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	entries, err := client.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List with recovery failed: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "hello.txt" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
	if routeCalls.Load() < 2 {
		t.Fatalf("expected regional host re-resolution, routeCalls=%d", routeCalls.Load())
	}
}

func TestDownloadAndUploadPartRateLimitsSharePacer(t *testing.T) {
	t.Run("download 429 records shared cooldown", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/file/list":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"code":    "0000",
					"data": map[string]any{
						"items": []map[string]any{{
							"fileId": "f1", "name": "big.bin", "type": "file", "size": 10,
						}},
					},
				})
			case "/file/getDownloadUrl":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"code":    "0000",
					"data":    map[string]any{"cdnUrl": srv.URL + "/cdn/big.bin"},
				})
			case "/cdn/big.bin":
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`rate limited`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		client, err := NewClient(provider.Cloud139Options{
			Authorization:   makeTestAuth("13800138000", time.Now().Add(20*24*time.Hour)),
			PersonalBaseURL: srv.URL,
			RateLimitQPS:    100,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer client.Close()

		_, err = client.Open(context.Background(), "big.bin", 0)
		var rateLimit *provider.RateLimitError
		if !errors.As(err, &rateLimit) {
			t.Fatalf("download 429 should surface RateLimitError, got %v", err)
		}
		if client.Pacer().CooldownRemaining() <= 0 {
			t.Fatal("download 429 did not update the shared pacer cooldown")
		}
	})

	t.Run("upload part waits for shared cooldown and records 429", func(t *testing.T) {
		var requested atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requested.Add(1)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		client, err := NewClient(provider.Cloud139Options{
			Authorization: makeTestAuth("13800138000", time.Now().Add(20*24*time.Hour)),
			RateLimitQPS:  100,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer client.Close()

		client.Pacer().OnRateLimit(80 * time.Millisecond)
		start := time.Now()
		err = client.putUploadPart(context.Background(), bytes.NewReader([]byte("hello")),
			uploadPartSpec{PartNumber: 1, PartSize: 5}, srv.URL, nil, nil)
		elapsed := time.Since(start)

		var rateLimit *provider.RateLimitError
		if !errors.As(err, &rateLimit) {
			t.Fatalf("upload part 429 should surface RateLimitError, got %v", err)
		}
		if requested.Load() != 1 {
			t.Fatalf("unexpected upload part request count: %d", requested.Load())
		}
		if elapsed < 50*time.Millisecond {
			t.Fatalf("upload part did not wait for the shared cooldown: %v", elapsed)
		}
		if client.Pacer().CooldownRemaining() <= 0 {
			t.Fatal("upload part 429 did not update the shared pacer cooldown")
		}
	})
}

// mockCloud139FS simulates the 139 new personal cloud API in-memory for end-to-end CRUD,
// parallel & sequential upload, resume, URL expiry renewal, and atomic overwrite tests.
type mockCloud139FS struct {
	mu      sync.Mutex
	server  *httptest.Server
	nextID  int
	nodes   map[string]*mockNode
	uploads map[string]*mockUploadSess

	// Fault injection hooks
	rejectParallelCreate bool
	omitInitialPartURLs  bool
	failPartURLOnce      map[int]bool
	failRenameTarget     string
	expireDownloadOnce   bool
	downloadServedCount  int
	listRequests         int
	lastClientInfo       string
	lastDeleteEndpoint   string
	sawParallelCreate    bool
	sawParallelHashCtx   bool
}

type mockNode struct {
	id       string
	parentID string
	name     string
	isDir    bool
	data     []byte
	hash     string
	modTime  time.Time
}

type mockUploadSess struct {
	fileID      string
	parentID    string
	name        string
	size        int64
	contentHash string
	parallel    bool
	parts       map[int][]byte
	partOffsets map[int]int64
}

func newMockCloud139FS(t *testing.T) *mockCloud139FS {
	t.Helper()
	m := &mockCloud139FS{
		nodes: map[string]*mockNode{
			"/": {id: "/", name: "", isDir: true, modTime: time.Now().UTC()},
		},
		uploads:         make(map[string]*mockUploadSess),
		failPartURLOnce: make(map[int]bool),
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(func() { m.server.Close() })
	return m
}

func (m *mockCloud139FS) newID(prefix string) string {
	m.nextID++
	return fmt.Sprintf("%s-%d", prefix, m.nextID)
}

func (m *mockCloud139FS) childrenLocked(parentID string) []*mockNode {
	var out []*mockNode
	for _, n := range m.nodes {
		if n.id != "/" && n.parentID == parentID {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (m *mockCloud139FS) findChildLocked(parentID, name string) *mockNode {
	for _, n := range m.nodes {
		if n.id != "/" && n.parentID == parentID && n.name == name {
			return n
		}
	}
	return nil
}

func (m *mockCloud139FS) handle(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/eos/upload/") {
		m.handleEOSUpload(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/cdn/download/") {
		m.handleCDNDownload(w, r)
		return
	}

	rawBody, _ := io.ReadAll(r.Body)

	// Verify Mcloud-Sign on every signed API call.
	if signHdr := r.Header.Get("Mcloud-Sign"); signHdr != "" {
		parts := strings.Split(signHdr, ",")
		if len(parts) != 3 || calcSign(string(rawBody), parts[0], parts[1]) != parts[2] {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "code": "SIGN_ERR", "message": "bad mcloud-sign"})
			return
		}
	}

	m.mu.Lock()
	if ci := r.Header.Get("X-Yun-Client-Info"); ci != "" {
		m.lastClientInfo = ci
	}
	m.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/user/route/qryRoutePolicy":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"code":    "0000",
			"data": map[string]any{
				"userDomainId": "dom-mock",
				"routePolicyList": []map[string]any{
					{"modName": "personal", "httpsUrl": m.server.URL + "/personal"},
				},
			},
		})
	case "/personal/file/list":
		var req struct {
			ParentFileID string `json:"parentFileId"`
			PageInfo     struct {
				PageCursor string `json:"pageCursor"`
				PageSize   int    `json:"pageSize"`
			} `json:"pageInfo"`
		}
		_ = json.Unmarshal(rawBody, &req)
		m.mu.Lock()
		m.listRequests++
		children := m.childrenLocked(req.ParentFileID)
		// Paginate 2 items per page when > 2 children to exercise cursor pagination.
		start := 0
		if req.PageInfo.PageCursor != "" {
			start, _ = strconv.Atoi(req.PageInfo.PageCursor)
		}
		pageLen := 2
		end := min(start+pageLen, len(children))
		var items []map[string]any
		for _, c := range children[start:end] {
			typ := "file"
			if c.isDir {
				typ = "folder"
			}
			item := map[string]any{
				"fileId":       c.id,
				"parentFileId": c.parentID,
				"name":         c.name,
				"size":         len(c.data),
				"type":         typ,
				"updatedAt":    c.modTime.Format(time.RFC3339),
			}
			if !c.isDir && c.hash != "" {
				item["contentHash"] = c.hash
				item["contentHashAlgorithm"] = "SHA256"
			}
			items = append(items, item)
		}
		nextCursor := ""
		if end < len(children) {
			nextCursor = strconv.Itoa(end)
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"code":    "0000",
			"data": map[string]any{
				"items":          items,
				"nextPageCursor": nextCursor,
			},
		})
	case "/personal/file/create":
		m.handleCreate(w, rawBody)
	case "/personal/file/getUploadUrl":
		m.handleGetUploadURL(w, rawBody)
	case "/personal/file/complete":
		m.handleComplete(w, rawBody)
	case "/personal/file/getDownloadUrl":
		var req struct {
			FileID string `json:"fileId"`
		}
		_ = json.Unmarshal(rawBody, &req)
		m.mu.Lock()
		n, ok := m.nodes[req.FileID]
		m.mu.Unlock()
		if !ok || n.isDir {
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "code": "404", "message": "not found"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"code":    "0000",
			"data": map[string]any{
				"cdnUrl":   m.server.URL + "/cdn/download/" + n.id,
				"fileName": n.name,
				"size":     len(n.data),
			},
		})
	case "/personal/file/update":
		var req struct {
			FileID string `json:"fileId"`
			Name   string `json:"name"`
		}
		_ = json.Unmarshal(rawBody, &req)
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.failRenameTarget != "" && req.Name == m.failRenameTarget {
			m.failRenameTarget = ""
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "code": "5001", "message": "injected rename error"})
			return
		}
		n, ok := m.nodes[req.FileID]
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "code": "404", "message": "not found"})
			return
		}
		n.name = req.Name
		n.modTime = time.Now().UTC()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "code": "0000"})
	case "/personal/file/batchMove":
		var req struct {
			FileIDs        []string `json:"fileIds"`
			ToParentFileID string   `json:"toParentFileId"`
		}
		_ = json.Unmarshal(rawBody, &req)
		m.mu.Lock()
		for _, id := range req.FileIDs {
			if n, ok := m.nodes[id]; ok {
				n.parentID = req.ToParentFileID
			}
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "code": "0000"})
	case "/personal/recyclebin/batchTrash", "/personal/file/batchDelete":
		var req struct {
			FileIDs []string `json:"fileIds"`
		}
		_ = json.Unmarshal(rawBody, &req)
		m.mu.Lock()
		m.lastDeleteEndpoint = r.URL.Path
		for _, id := range req.FileIDs {
			delete(m.nodes, id)
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "code": "0000"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (m *mockCloud139FS) handleCreate(w http.ResponseWriter, rawBody []byte) {
	var req struct {
		ParentFileID   string           `json:"parentFileId"`
		Name           string           `json:"name"`
		Type           string           `json:"type"`
		Size           int64            `json:"size"`
		ContentHash    string           `json:"contentHash"`
		ParallelUpload bool             `json:"parallelUpload"`
		PartInfos      []uploadPartSpec `json:"partInfos"`
	}
	_ = json.Unmarshal(rawBody, &req)

	m.mu.Lock()
	defer m.mu.Unlock()

	if req.Type == "folder" {
		id := m.newID("dir")
		name := req.Name
		if m.findChildLocked(req.ParentFileID, name) != nil {
			name = name + " (1)"
		}
		m.nodes[id] = &mockNode{id: id, parentID: req.ParentFileID, name: name, isDir: true, modTime: time.Now().UTC()}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"code":    "0000",
			"data":    map[string]any{"fileId": id, "name": name, "fileName": name},
		})
		return
	}

	if req.ParallelUpload {
		m.sawParallelCreate = true
		for _, p := range req.PartInfos {
			if p.PartNumber > 1 && p.ParallelHashCtx != nil && len(p.ParallelHashCtx.H) == 8 {
				m.sawParallelHashCtx = true
			}
		}
		if m.rejectParallelCreate {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": false,
				"code":    "4001",
				"message": "parallel upload unsupported on node",
			})
			return
		}
	}

	// Check rapid upload by existing contentHash in cloud.
	if req.Size > 0 && req.ContentHash != "" {
		for _, existing := range m.nodes {
			if !existing.isDir && existing.hash == req.ContentHash {
				newID := m.newID("rapid")
				cp := append([]byte(nil), existing.data...)
				m.nodes[newID] = &mockNode{
					id:       newID,
					parentID: req.ParentFileID,
					name:     req.Name,
					data:     cp,
					hash:     req.ContentHash,
					modTime:  time.Now().UTC(),
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"code":    "0000",
					"data": map[string]any{
						"fileId":      newID,
						"fileName":    req.Name,
						"rapidUpload": true,
					},
				})
				return
			}
		}
	}

	fileID := m.newID("file")
	uploadID := m.newID("up")
	sess := &mockUploadSess{
		fileID:      fileID,
		parentID:    req.ParentFileID,
		name:        req.Name,
		size:        req.Size,
		contentHash: req.ContentHash,
		parallel:    req.ParallelUpload,
		parts:       make(map[int][]byte),
		partOffsets: make(map[int]int64),
	}
	m.uploads[uploadID] = sess

	if req.Size == 0 || m.omitInitialPartURLs {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"code":    "0000",
			"data": map[string]any{
				"fileId":    fileID,
				"fileName":  req.Name,
				"uploadId":  uploadID,
				"partInfos": []any{},
			},
		})
		return
	}

	partURLs := make([]uploadPartURL, 0, len(req.PartInfos))
	for _, p := range req.PartInfos {
		if p.ParallelHashCtx != nil {
			sess.partOffsets[p.PartNumber] = p.ParallelHashCtx.PartOffset
		}
		partURLs = append(partURLs, uploadPartURL{
			PartNumber: p.PartNumber,
			UploadURL:  fmt.Sprintf("%s/eos/upload/%s/%d?gen=1", m.server.URL, uploadID, p.PartNumber),
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"code":    "0000",
		"data": map[string]any{
			"fileId":    fileID,
			"fileName":  req.Name,
			"uploadId":  uploadID,
			"partInfos": partURLs,
		},
	})
}

func (m *mockCloud139FS) handleGetUploadURL(w http.ResponseWriter, rawBody []byte) {
	var req struct {
		FileID    string           `json:"fileId"`
		UploadID  string           `json:"uploadId"`
		PartInfos []uploadPartSpec `json:"partInfos"`
	}
	_ = json.Unmarshal(rawBody, &req)

	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.uploads[req.UploadID]
	if !ok {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "code": "404", "message": "uploadId expired"})
		return
	}
	partURLs := make([]uploadPartURL, 0, len(req.PartInfos))
	for _, p := range req.PartInfos {
		if p.ParallelHashCtx != nil {
			sess.partOffsets[p.PartNumber] = p.ParallelHashCtx.PartOffset
		}
		partURLs = append(partURLs, uploadPartURL{
			PartNumber: p.PartNumber,
			UploadURL:  fmt.Sprintf("%s/eos/upload/%s/%d?gen=2", m.server.URL, req.UploadID, p.PartNumber),
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"code":    "0000",
		"data":    map[string]any{"partInfos": partURLs},
	})
}

func (m *mockCloud139FS) handleEOSUpload(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/eos/upload/")
	segs := strings.Split(trimmed, "/")
	if len(segs) != 2 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	uploadID := segs[0]
	partNo, _ := strconv.Atoi(segs[1])
	body, _ := io.ReadAll(r.Body)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failPartURLOnce[partNo] && r.URL.Query().Get("gen") == "1" {
		m.failPartURLOnce[partNo] = false
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<Error><Code>RequestExpired</Code><Message>Request has expired</Message></Error>`))
		return
	}
	sess, ok := m.uploads[uploadID]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	sess.parts[partNo] = body
	w.WriteHeader(http.StatusOK)
}

func (m *mockCloud139FS) handleComplete(w http.ResponseWriter, rawBody []byte) {
	var req struct {
		FileID      string `json:"fileId"`
		UploadID    string `json:"uploadId"`
		ContentHash string `json:"contentHash"`
	}
	_ = json.Unmarshal(rawBody, &req)

	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.uploads[req.UploadID]
	if !ok {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "code": "404", "message": "uploadId not found"})
		return
	}
	var assembled bytes.Buffer
	partNums := make([]int, 0, len(sess.parts))
	for pno := range sess.parts {
		partNums = append(partNums, pno)
	}
	sort.Ints(partNums)
	for _, pno := range partNums {
		assembled.Write(sess.parts[pno])
	}
	sum := sha256.Sum256(assembled.Bytes())
	gotHash := hex.EncodeToString(sum[:])
	if gotHash != req.ContentHash {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"code":    "HASH_MISMATCH",
			"message": fmt.Sprintf("hash mismatch got=%s want=%s", gotHash, req.ContentHash),
		})
		return
	}
	m.nodes[sess.fileID] = &mockNode{
		id:       sess.fileID,
		parentID: sess.parentID,
		name:     sess.name,
		data:     assembled.Bytes(),
		hash:     gotHash,
		modTime:  time.Now().UTC(),
	}
	delete(m.uploads, req.UploadID)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "code": "0000"})
}

func (m *mockCloud139FS) handleCDNDownload(w http.ResponseWriter, r *http.Request) {
	fileID := strings.TrimPrefix(r.URL.Path, "/cdn/download/")
	m.mu.Lock()
	m.downloadServedCount++
	if m.expireDownloadOnce {
		m.expireDownloadOnce = false
		m.mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		return
	}
	n, ok := m.nodes[fileID]
	m.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	data := n.data
	if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
		spec := strings.TrimPrefix(rng, "bytes=")
		startStr, _, _ := strings.Cut(spec, "-")
		start, _ := strconv.Atoi(startStr)
		if start >= len(data) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start:])
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func TestBackendCRUDPaginationDownloadAndDeleteIfUnchanged(t *testing.T) {
	fs := newMockCloud139FS(t)
	auth := makeTestAuth("13800138000", time.Now().Add(25*24*time.Hour))
	client, err := NewClient(provider.Cloud139Options{
		Authorization: auth,
		RouteBaseURL:  fs.server.URL,
		ClientType:    ClientTypePC,
		RemoveWay:     RemoveWayDelete,
		RateLimitQPS:  100,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	ctx := context.Background()

	// 1. Recursive idempotent Mkdir.
	dirEntry, err := client.Mkdir(ctx, "Movies (2024)/Bob's Cuts!")
	if err != nil || !dirEntry.IsDir || dirEntry.RemoteID == "" {
		t.Fatalf("Mkdir failed: entry=%+v err=%v", dirEntry, err)
	}
	// Verify PC client header (type 13 = 500GB upload limit).
	if !strings.Contains(fs.lastClientInfo, "||13|") {
		t.Fatalf("expected PC client header ||13|, got %q", fs.lastClientInfo)
	}
	// Second Mkdir on same path is idempotent (same RemoteID).
	dirEntry2, err := client.Mkdir(ctx, "Movies (2024)/Bob's Cuts!")
	if err != nil || dirEntry2.RemoteID != dirEntry.RemoteID {
		t.Fatalf("Mkdir not idempotent: first=%+v second=%+v err=%v", dirEntry, dirEntry2, err)
	}

	// 2. Upload 3 files (triggers multi-page cursor pagination in mock) + 0-byte file.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"a.txt", "alpha-content"},
		{"b.txt", "beta-content-123456"},
		{"empty.txt", ""},
	} {
		entry, err := client.Put(ctx, "Movies (2024)/Bob's Cuts!/"+tc.name, strings.NewReader(tc.body), int64(len(tc.body)), time.Now())
		if err != nil {
			t.Fatalf("Put %s: %v", tc.name, err)
		}
		if entry.Size != int64(len(tc.body)) || entry.HashAlgo != provider.HashSHA256 {
			t.Fatalf("unexpected Put entry for %s: %+v", tc.name, entry)
		}
	}

	listed, err := client.List(provider.WithFreshMetadata(ctx), "Movies (2024)/Bob's Cuts!")
	if err != nil || len(listed) != 3 {
		t.Fatalf("List paginated: len=%d err=%v", len(listed), err)
	}

	// 3. Open with stale CDN URL retry + offset read.
	fs.expireDownloadOnce = true
	rc, err := client.Open(ctx, "Movies (2024)/Bob's Cuts!/b.txt", 5)
	if err != nil {
		t.Fatalf("Open with stale URL retry: %v", err)
	}
	gotBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(gotBytes) != "content-123456" {
		t.Fatalf("Open offset mismatch: got %q", string(gotBytes))
	}
	if fs.downloadServedCount != 2 {
		t.Fatalf("expected 2 CDN attempts (403 then 206), got %d", fs.downloadServedCount)
	}

	// 4. Move: cross-directory move + rename.
	if err := client.Move(ctx, "Movies (2024)/Bob's Cuts!/a.txt", "Archive/renamed-a.txt"); err != nil {
		t.Fatalf("Move cross-dir+rename: %v", err)
	}
	if _, err := client.Stat(provider.WithFreshMetadata(ctx), "Archive/renamed-a.txt"); err != nil {
		t.Fatalf("Stat moved file: %v", err)
	}
	if _, err := client.Stat(provider.WithFreshMetadata(ctx), "Movies (2024)/Bob's Cuts!/a.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for old path, got %v", err)
	}

	// 5. DeleteIfUnchanged rejects mismatched size and non-empty directory; deletes matching file via batchDelete.
	st, err := client.Stat(provider.WithFreshMetadata(ctx), "Archive/renamed-a.txt")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	wrongExpected := st
	wrongExpected.Size = 999999
	if err := client.DeleteIfUnchanged(ctx, "Archive/renamed-a.txt", wrongExpected); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("expected ErrRemoteChanged on size mismatch, got %v", err)
	}
	dirSt, _ := client.Stat(provider.WithFreshMetadata(ctx), "Archive")
	if err := client.DeleteIfUnchanged(ctx, "Archive", dirSt); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("expected ErrRemoteChanged on non-empty dir, got %v", err)
	}
	if err := client.DeleteIfUnchanged(ctx, "Archive/renamed-a.txt", st); err != nil {
		t.Fatalf("DeleteIfUnchanged matching file: %v", err)
	}
	if fs.lastDeleteEndpoint != "/personal/file/batchDelete" {
		t.Fatalf("expected permanent delete endpoint, got %q", fs.lastDeleteEndpoint)
	}
}

func TestParallelMultipartUploadMidstateFallbackResumeAndAtomicOverwrite(t *testing.T) {
	fs := newMockCloud139FS(t)
	auth := makeTestAuth("13800138000", time.Now().Add(25*24*time.Hour))

	// Use 1 MiB custom part size (multiple of 64 bytes) so a 3.3 MiB payload spans 4 parts.
	client, err := NewClient(provider.Cloud139Options{
		Authorization:        auth,
		RouteBaseURL:         fs.server.URL,
		CustomUploadPartSize: MinPartSize,
		UploadConcurrency:    3,
		RateLimitQPS:         100,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	ctx := context.Background()
	payload := make([]byte, 3*int(MinPartSize)+300*1024)
	for i := range payload {
		payload[i] = byte((i*31 + 17) & 0xff)
	}
	wantSum := sha256.Sum256(payload)
	wantHash := hex.EncodeToString(wantSum[:])

	// 1. Parallel multipart upload with SHA-256 midstate + expired part #2 URL auto-refresh!
	fs.failPartURLOnce[2] = true
	upSrc := newMockUploadSource(payload)
	entry, err := client.Put(ctx, "video/clip.bin", upSrc, int64(len(payload)), time.Now())
	if err != nil {
		t.Fatalf("Parallel Put failed: %v", err)
	}
	if !fs.sawParallelCreate || !fs.sawParallelHashCtx {
		t.Fatalf("expected parallelUpload=true with SHA-256 midstate registers: create=%v hashCtx=%v", fs.sawParallelCreate, fs.sawParallelHashCtx)
	}
	if entry.Hash != wantHash || entry.Size != int64(len(payload)) {
		t.Fatalf("unexpected parallel upload entry: %+v", entry)
	}
	if upSrc.unthrottled.Load() != 1 || upSrc.throttled.Load() < int64(len(payload)) {
		t.Fatalf("UploadSource hooks mismatch: unthrottled=%d throttled=%d", upSrc.unthrottled.Load(), upSrc.throttled.Load())
	}

	// Verify roundtrip read matches exact payload.
	rc, err := client.Open(ctx, "video/clip.bin", 0)
	if err != nil {
		t.Fatalf("Open uploaded file: %v", err)
	}
	gotData, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(gotData, payload) {
		t.Fatalf("downloaded data does not match uploaded parallel payload")
	}

	// 2. Rapid upload of identical payload uses zero network part PUTs.
	rapidSrc := newMockUploadSource(payload)
	rapidEntry, err := client.Put(ctx, "video/clip-copy.bin", rapidSrc, int64(len(payload)), time.Now())
	if err != nil {
		t.Fatalf("Rapid Put failed: %v", err)
	}
	if rapidEntry.Hash != wantHash || rapidSrc.throttled.Load() != 0 || rapidSrc.reported.Load() != int64(len(payload)) {
		t.Fatalf("expected zero-throttle rapid upload: entry=%+v throttled=%d reported=%d", rapidEntry, rapidSrc.throttled.Load(), rapidSrc.reported.Load())
	}

	// 3. Fallback from parallelUpload=true to sequential when server rejects parallelUpload.
	fs.rejectParallelCreate = true
	payload2 := make([]byte, 2*int(MinPartSize)+1024)
	for i := range payload2 {
		payload2[i] = byte((i*13 + 7) & 0xff)
	}
	if _, err := client.Put(ctx, "video/fallback.bin", bytes.NewReader(payload2), int64(len(payload2)), time.Now()); err != nil {
		t.Fatalf("Sequential fallback Put failed: %v", err)
	}
	fs.rejectParallelCreate = false

	// 4. Atomic overwrite safety: if final rename fails, original file MUST remain intact!
	origData := []byte("original-precious-data")
	if _, err := client.Put(ctx, "safe/doc.txt", bytes.NewReader(origData), int64(len(origData)), time.Now()); err != nil {
		t.Fatalf("Put original doc.txt: %v", err)
	}
	fs.failRenameTarget = "doc.txt"
	if _, err := client.Put(ctx, "safe/doc.txt", strings.NewReader("replacement-data-v2"), 19, time.Now()); err == nil {
		t.Fatalf("expected error when target rename fails")
	}
	fs.failRenameTarget = ""

	rc, err = client.Open(provider.WithFreshMetadata(ctx), "safe/doc.txt", 0)
	if err != nil {
		t.Fatalf("original doc.txt must survive failed overwrite: %v", err)
	}
	survived, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(survived, origData) {
		t.Fatalf("original file corrupted after failed overwrite: got %q want %q", string(survived), string(origData))
	}

	// Succeeding overwrite atomically replaces doc.txt with v2.
	v2Data := []byte("replacement-data-v2")
	if _, err := client.Put(ctx, "safe/doc.txt", bytes.NewReader(v2Data), int64(len(v2Data)), time.Now()); err != nil {
		t.Fatalf("overwrite doc.txt v2 failed: %v", err)
	}
	rc, err = client.Open(provider.WithFreshMetadata(ctx), "safe/doc.txt", 0)
	if err != nil {
		t.Fatalf("Open v2 doc.txt: %v", err)
	}
	gotV2, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(gotV2, v2Data) {
		t.Fatalf("expected v2 data %q, got %q", string(v2Data), string(gotV2))
	}

	// 5. Cross-restart multipart resume skips already-completed parts.
	resumeFile := filepath.Join(t.TempDir(), "resume.json")
	resumePayload := make([]byte, 3*int(MinPartSize)+512)
	for i := range resumePayload {
		resumePayload[i] = byte((i*7 + 3) & 0xff)
	}
	resumeMod := time.Now().UTC().Truncate(time.Second)

	// Pre-create a partial session on the server with part 1 already uploaded.
	seqClient, err := NewClient(provider.Cloud139Options{
		Authorization:        auth,
		RouteBaseURL:         fs.server.URL,
		CustomUploadPartSize: MinPartSize,
		UploadConcurrency:    1,
		RateLimitQPS:         100,
	})
	if err != nil {
		t.Fatalf("NewClient seq: %v", err)
	}
	defer seqClient.Close()

	resumeSum := sha256.Sum256(resumePayload)
	resumeHash := hex.EncodeToString(resumeSum[:])
	fs.mu.Lock()
	fs.uploads["up-resumed-1"] = &mockUploadSess{
		fileID:      "file-resumed-1",
		parentID:    "/",
		name:        "resumed.bin",
		size:        int64(len(resumePayload)),
		contentHash: resumeHash,
		parts:       map[int][]byte{1: append([]byte(nil), resumePayload[:MinPartSize]...)},
		partOffsets: map[int]int64{1: 0},
	}
	fs.mu.Unlock()

	saveResumeState(resumeFile, uploadResumeState{
		ParentFileID:  "/",
		RequestedName: "resumed.bin",
		UploadName:    "resumed.bin",
		Size:          int64(len(resumePayload)),
		ModTimeNs:     resumeMod.UnixNano(),
		ContentHash:   resumeHash,
		PartSize:      MinPartSize,
		TotalParts:    4,
		Parallel:      false,
		FileID:        "file-resumed-1",
		UploadID:      "up-resumed-1",
		DoneParts:     []int{1},
	})

	resumeSrc := newMockUploadSource(resumePayload)
	resumeCtx := provider.WithUploadResumePath(ctx, resumeFile)
	resEntry, err := seqClient.Put(resumeCtx, "resumed.bin", resumeSrc, int64(len(resumePayload)), resumeMod)
	if err != nil {
		t.Fatalf("Resumed Put failed: %v", err)
	}
	if resEntry.RemoteID != "file-resumed-1" || resEntry.Hash != resumeHash {
		t.Fatalf("unexpected resumed entry: %+v", resEntry)
	}
	// Only parts 2, 3, 4 should have been transferred over the network (throttled < full size).
	if resumeSrc.throttled.Load() != int64(len(resumePayload))-MinPartSize {
		t.Fatalf("expected part 1 skipped on resume: throttled=%d want=%d", resumeSrc.throttled.Load(), int64(len(resumePayload))-MinPartSize)
	}
}

func encryptTestECB(t *testing.T, key, plain []byte) string {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	padded := pkcs7Pad(plain, aes.BlockSize)
	out := make([]byte, len(padded))
	for i := 0; i < len(padded); i += aes.BlockSize {
		block.Encrypt(out[i:i+aes.BlockSize], padded[i:i+aes.BlockSize])
	}
	return hex.EncodeToString(out)
}

func TestQRLoginEncryptedRoundTripAndStates(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pubB64 := base64.StdEncoding.EncodeToString(pubDER)

	futureMs := time.Now().Add(28 * 24 * time.Hour).Truncate(time.Millisecond).UnixMilli()
	credPlain, _ := json.Marshal(map[string]any{
		"account": "13988887777",
		"token":   fmt.Sprintf("qr1|qr2|qr3|%d", futureMs),
	})
	encDataHex := encryptTestECB(t, []byte(qrDataKey), credPlain)
	successJSON, _ := json.Marshal(map[string]any{
		"success": true,
		"code":    "0000",
		"data":    encDataHex,
	})
	successEnvelope, err := qrEncryptCBC(successJSON)
	if err != nil {
		t.Fatalf("qrEncryptCBC: %v", err)
	}

	var step atomic.Int32
	var gotSkey atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pubkey":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"publicKey": pubB64},
			})
		case "/user/thirdlogin":
			if r.Header.Get("mcloud-skey") != "" {
				gotSkey.Store(true)
			}
			if r.Header.Get("Hcy-Cool-Flag") != "1" || r.Header.Get("Authorization") != "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			body, _ := io.ReadAll(r.Body)
			plain, decErr := qrDecryptEnvelope(body)
			if decErr != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// Verify plaintext signature + SHA1 secinfo.
			parts := strings.Split(r.Header.Get("Mcloud-Sign"), ",")
			if len(parts) != 3 || calcSign(string(plain), parts[0], parts[1]) != parts[2] {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var payload qrPollPayload
			_ = json.Unmarshal(plain, &payload)
			sum := sha1.Sum([]byte("fetion.com.cn:" + payload.Dycpwd))
			if payload.Secinfo != strings.ToUpper(hex.EncodeToString(sum[:])) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}

			switch step.Add(1) {
			case 1:
				waitEnv, _ := qrEncryptCBC([]byte(`{"success":false,"code":"200059541","message":"未找到设备的二维码信息"}`))
				_, _ = w.Write([]byte(waitEnv))
			case 2:
				_, _ = w.Write([]byte(`{"success":false,"code":"200059548","message":"已扫码"}`))
			default:
				_, _ = w.Write([]byte(successEnvelope))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	opts := QROptions{
		RouteBaseURL: srv.URL,
		PublicKeyURL: srv.URL + "/pubkey",
	}
	sess, err := StartQRLogin(context.Background(), srv.Client(), opts)
	if err != nil {
		t.Fatalf("StartQRLogin: %v", err)
	}
	parsed, err := url.Parse(sess.QRCodeURL)
	if err != nil || parsed.Host != "yun.139.com" || !strings.HasPrefix(parsed.Fragment, "/qrcLogin?") {
		t.Fatalf("unexpected QR URL: %q", sess.QRCodeURL)
	}
	if sess.Skey == "" {
		t.Fatalf("expected RSA-encrypted mcloud-skey when public key endpoint is available")
	}

	for _, want := range []QRLoginStatus{QRStatusWaiting, QRStatusScanned, QRStatusConfirmed} {
		res, err := PollQRLogin(context.Background(), sess, srv.Client(), opts)
		if err != nil {
			t.Fatalf("PollQRLogin(%s): %v", want, err)
		}
		if res.Status != want {
			t.Fatalf("PollQRLogin got status=%s, want=%s (msg=%q)", res.Status, want, res.Message)
		}
		if want == QRStatusConfirmed {
			if res.Account != "13988887777" || res.Authorization == "" || res.ExpiresAt.UnixMilli() != futureMs {
				t.Fatalf("unexpected confirmed QR result: %+v", res)
			}
			// Verify terminal state caching avoids re-polling upstream.
			cached, err := PollQRLogin(context.Background(), sess, srv.Client(), opts)
			if err != nil || cached.Status != QRStatusConfirmed || step.Load() != 3 {
				t.Fatalf("expected cached terminal result with 3 upstream calls, got %+v calls=%d", cached, step.Load())
			}
		}
	}
	if !gotSkey.Load() {
		t.Fatalf("expected mcloud-skey header sent to thirdlogin")
	}
}
