package quark

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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

func boolPtr(b bool) *bool { return &b }

func TestListDirRejectsIncompletePages(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"missing list", `{"code":0,"data":{},"metadata":{"_total":0}}`},
		{"short page", `{"code":0,"data":{"list":[{"fid":"f1","file_name":"one.txt"}]},"metadata":{"_total":3}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client, err := NewClient(Config{BaseURL: server.URL, HTTPClient: server.Client(), PageSize: 2})
			if err != nil {
				t.Fatal(err)
			}
			if entries, err := client.ListDir(context.Background(), RootFID); err == nil || len(entries) != 0 {
				t.Fatalf("incomplete listing accepted: %v (%v)", entries, err)
			}
		})
	}
}

// --- Reusable stateful mock Quark/UC server for comprehensive protocol tests ---

type mockNode struct {
	FID        string
	ParentFID  string
	Name       string
	IsDir      bool
	Size       int64
	UpdatedAt  int64
	MD5        string
	FormatType string
}

type mockUploadSession struct {
	TaskID        string
	UploadID      string
	ObjKey        string
	PdirFID       string
	FileName      string
	FormatType    string
	Size          int64
	MD5           string
	Parts         map[int][]byte
	PartOrder     []int
	Committed     bool
	CommitXML     string
	CommitMD5     string
	CommitCB      string
	Finished      bool
	FinishRawBody string
	FID           string
}

type testQuarkServer struct {
	t      *testing.T
	server *httptest.Server

	mu              sync.Mutex
	nextFID         int
	files           map[string]*mockNode
	contents        map[string][]byte
	rapidHashes     map[string]string // md5|sha1 -> "ok"
	tasks           map[string]int    // taskID -> pending polls remaining
	uploads         map[string]*mockUploadSession
	uploadPreOrder  []string
	authMetas       []string
	partContentType []string
	seenPR          []string
	seenReferers    []string
	seenOrigins     []string
	seenUAs         []string
	seenRanges      []string
	seenEncodings   []string
	seenCookies     []string
	cookieUpdates   string
	emitNewPuus     string

	partSize int64
	pageSize int

	sortCalls         atomic.Int32
	pathInfoCalls     atomic.Int32
	mkdirCalls        atomic.Int32
	memberCalls       atomic.Int32
	accountInfoCalls  atomic.Int32
	downloadLinkCalls atomic.Int32
	hashCalls         atomic.Int32
	authCalls         atomic.Int32
	ossPutCalls       atomic.Int32
	ossCommitCalls    atomic.Int32
	finishCalls       atomic.Int32
	deleteCalls       atomic.Int32
	moveCalls         atomic.Int32
	renameCalls       atomic.Int32

	emptyMemberNickname bool
	forceCDN403         atomic.Bool
	forceCDN412         atomic.Bool
	forceDeleteFail     atomic.Bool
	forcePublishFail    atomic.Bool
	failFirstSessionPut string // OSS XML error code (e.g. "PartNotSequential") on 1st upload session part #2
	failFirstCommit404  atomic.Bool
	failPartPutAlways   atomic.Bool
	partPutHook         func(uploadID string, partNum int) bool // if returns true, block until r.Context().Done()
	putAttempts         []string                                // "<uploadID>#<partNum>" recorded per OSS part PUT

	// QR auth mock state
	qrToken   string
	qrPolls   atomic.Int32
	qrExpired atomic.Bool
}

func newTestQuarkServer(t *testing.T) *testQuarkServer {
	t.Helper()
	m := &testQuarkServer{
		t:           t,
		nextFID:     100,
		files:       make(map[string]*mockNode),
		contents:    make(map[string][]byte),
		rapidHashes: make(map[string]string),
		tasks:       make(map[string]int),
		uploads:     make(map[string]*mockUploadSession),
		partSize:    4,
		pageSize:    100,
		qrToken:     "mock-qr-token-xyz",
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *testQuarkServer) allocFIDLocked(prefix string) string {
	m.nextFID++
	return fmt.Sprintf("%s_%d", prefix, m.nextFID)
}

func (m *testQuarkServer) addDir(parentFID, name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	fid := m.allocFIDLocked("dir")
	m.files[fid] = &mockNode{
		FID:       fid,
		ParentFID: parentFID,
		Name:      name,
		IsDir:     true,
		UpdatedAt: time.Now().UnixMilli(),
	}
	return fid
}

func (m *testQuarkServer) addFile(parentFID, name string, content []byte, updatedMs int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	fid := m.allocFIDLocked("file")
	if updatedMs == 0 {
		updatedMs = time.Now().UnixMilli()
	}
	sum := md5.Sum(content)
	m.files[fid] = &mockNode{
		FID:       fid,
		ParentFID: parentFID,
		Name:      name,
		IsDir:     false,
		Size:      int64(len(content)),
		UpdatedAt: updatedMs,
		MD5:       hex.EncodeToString(sum[:]),
	}
	cp := make([]byte, len(content))
	copy(cp, content)
	m.contents[fid] = cp
	return fid
}

func TestDeleteDoesNotUseCachedFIDAfterRemoteMove(t *testing.T) {
	ctx := context.Background()
	mock := newTestQuarkServer(t)
	dst := mock.addDir("0", "other")
	fid := mock.addFile("0", "report.txt", []byte("keep"), 0)
	client := mock.newClient()
	if _, err := client.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	mock.files[fid].ParentFID = dst
	mock.mu.Unlock()
	if err := client.Delete(ctx, "report.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("deletion after remote move = %v, want ErrNotFound", err)
	}
	if _, err := client.Stat(ctx, "other/report.txt"); err != nil {
		t.Fatalf("read moved file: %v", err)
	}
}

func TestFreshResolveDoesNotReuseReplacedParentFID(t *testing.T) {
	server := newTestQuarkServer(t)
	oldDir := server.addDir(RootFID, "docs")
	server.addFile(oldDir, "report.txt", []byte("old"), time.Now().Add(-time.Minute).UnixMilli())
	client := server.newClient()
	if _, err := client.Stat(t.Context(), "docs/report.txt"); err != nil {
		t.Fatal(err)
	}

	server.mu.Lock()
	otherDir := server.allocFIDLocked("dir")
	server.files[otherDir] = &mockNode{FID: otherDir, ParentFID: RootFID, Name: "other", IsDir: true, UpdatedAt: time.Now().UnixMilli()}
	server.files[oldDir].ParentFID = otherDir
	server.mu.Unlock()
	newDir := server.addDir(RootFID, "docs")
	newFile := server.addFile(newDir, "report.txt", []byte("new"), time.Now().UnixMilli())
	// Force the directory-enumeration fallback so the regression covers the
	// stale-parent case after the preferred path API is unavailable.
	client.pathLookupUnavailable.Store(true)

	entry, err := client.Stat(provider.WithFreshMetadata(t.Context()), "docs/report.txt")
	if err != nil {
		t.Fatalf("fresh stat after parent replacement: %v", err)
	}
	if entry.RemoteID != newFile || entry.ParentID != newDir {
		t.Fatalf("fresh stat reused replaced parent: %+v, want fid=%s parent=%s", entry, newFile, newDir)
	}
}

func TestTestConnectionVerifiesConfiguredRootFolder(t *testing.T) {
	server := newTestQuarkServer(t)
	client := server.newClient(func(cfg *Config) {
		cfg.RootFolderID = "missing-root"
	})
	if err := client.TestConnection(t.Context()); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("missing configured root passed connection test: %v", err)
	}
}

func (m *testQuarkServer) newClient(opts ...func(*Config)) *Client {
	cfg := Config{
		BaseURL:          m.server.URL,
		AccountURL:       m.server.URL,
		QRAuthURL:        m.server.URL,
		Cookie:           "__pus=test_pus; __puus=initial_puus",
		RateLimitQPS:     1000,
		RateLimitBurst:   200,
		CacheTTL:         5 * time.Second,
		DownloadURLTTL:   5 * time.Second,
		TaskPollInterval: 2 * time.Millisecond,
		Backoff: &BackoffConfig{
			Initial:    2 * time.Millisecond,
			Multiplier: 2,
			Max:        10 * time.Millisecond,
			MaxRetries: 2,
		},
	}
	for _, fn := range opts {
		fn(&cfg)
	}
	c, err := NewClient(cfg)
	if err != nil {
		m.t.Fatalf("NewClient: %v", err)
	}
	m.t.Cleanup(func() { _ = c.Close() })
	return c
}

func writeTestJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (m *testQuarkServer) handle(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path

	switch p {
	case "/cas/ajax/getTokenForQrcodeLogin":
		writeTestJSON(w, 200, map[string]any{
			"status":  qrStatusSuccess,
			"message": "ok",
			"data": map[string]any{
				"members": map[string]any{"token": m.qrToken},
			},
		})
		return

	case "/cas/ajax/getServiceTicketByQrcodeToken":
		if m.qrExpired.Load() {
			writeTestJSON(w, 200, map[string]any{"status": qrStatusExpired, "message": "expired"})
			return
		}
		if m.qrPolls.Add(1) == 1 {
			writeTestJSON(w, 200, map[string]any{"status": qrStatusWaiting, "message": "waiting"})
			return
		}
		writeTestJSON(w, 200, map[string]any{
			"status":  qrStatusSuccess,
			"message": "ok",
			"data": map[string]any{
				"members": map[string]any{"service_ticket": "st-mock-777"},
			},
		})
		return

	case "/account/info":
		m.accountInfoCalls.Add(1)
		if r.URL.Query().Get("st") == "st-mock-777" {
			http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "scanned_pus"})
		}
		writeTestJSON(w, 200, map[string]any{
			"success": true,
			"code":    "OK",
			"data": map[string]any{
				"nickname":  "QuarkProfileUser",
				"avatarUri": "https://example.invalid/avatar.png",
			},
		})
		return
	}

	if strings.HasPrefix(p, "/cdn/") {
		m.handleCDN(w, r)
		return
	}
	if strings.HasPrefix(p, "/mock-bucket/") {
		m.handleOSS(w, r)
		return
	}

	if strings.HasPrefix(p, "/1/clouddrive/") {
		m.mu.Lock()
		m.seenPR = append(m.seenPR, r.URL.Query().Get("pr"))
		m.seenReferers = append(m.seenReferers, r.Header.Get("Referer"))
		m.seenOrigins = append(m.seenOrigins, r.Header.Get("Origin"))
		m.seenUAs = append(m.seenUAs, r.Header.Get("User-Agent"))
		newPuus := m.emitNewPuus
		m.emitNewPuus = ""
		m.mu.Unlock()
		if newPuus != "" {
			http.SetCookie(w, &http.Cookie{Name: "__puus", Value: newPuus, Path: "/"})
		}

		sub := strings.TrimPrefix(p, "/1/clouddrive")
		switch sub {
		case "/member":
			m.handleMember(w, r)
		case "/file/sort":
			m.handleSort(w, r)
		case "/file/info/path_list":
			m.handlePathInfo(w, r)
		case "/file/info":
			m.handleFileInfo(w, r)
		case "/file":
			m.handleMkdir(w, r)
		case "/file/rename":
			m.handleRename(w, r)
		case "/file/move":
			m.handleMove(w, r)
		case "/file/delete":
			m.handleDelete(w, r)
		case "/task":
			m.handleTask(w, r)
		case "/file/download":
			m.handleDownloadLink(w, r)
		case "/file/upload/pre":
			m.handleUpPre(w, r)
		case "/file/update/hash":
			m.handleUpHash(w, r)
		case "/file/upload/auth":
			m.handleUpAuth(w, r)
		case "/file/upload/finish":
			m.handleUpFinish(w, r)
		default:
			http.NotFound(w, r)
		}
		return
	}

	http.NotFound(w, r)
}

func (m *testQuarkServer) handlePathInfo(w http.ResponseWriter, r *http.Request) {
	m.pathInfoCalls.Add(1)
	var payload struct {
		Paths     []string `json:"file_path"`
		Namespace string   `json:"namespace"`
	}
	if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Namespace != "0" {
		http.Error(w, "invalid path lookup", http.StatusBadRequest)
		return
	}
	items := make([]map[string]any, 0, len(payload.Paths))
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, fullPath := range payload.Paths {
		parent := RootFID
		var found *mockNode
		for _, segment := range strings.Split(strings.TrimPrefix(fullPath, "/"), "/") {
			found = nil
			for _, node := range m.files {
				if node.ParentFID == parent && node.Name == segment && (found == nil || node.UpdatedAt > found.UpdatedAt) {
					found = node
				}
			}
			if found == nil {
				break
			}
			parent = found.FID
		}
		if found != nil && found.IsDir {
			items = append(items, map[string]any{
				"file_path": fullPath, "fid": found.FID, "pdir_fid": found.ParentFID,
				"file_name": found.Name, "size": found.Size, "dir": found.IsDir,
				"file": !found.IsDir, "md5": found.MD5, "updated_at": found.UpdatedAt,
			})
		}
	}
	writeTestJSON(w, http.StatusOK, map[string]any{"status": 200, "code": 0, "data": items})
}

func (m *testQuarkServer) handleFileInfo(w http.ResponseWriter, r *http.Request) {
	fid := r.URL.Query().Get("fid")
	m.mu.Lock()
	node, ok := m.files[fid]
	m.mu.Unlock()
	if !ok {
		writeTestJSON(w, http.StatusOK, map[string]any{"status": 404, "code": 31003, "message": "not found"})
		return
	}
	writeTestJSON(w, http.StatusOK, map[string]any{
		"status": 200,
		"code":   0,
		"data": map[string]any{
			"fid": fid, "pdir_fid": node.ParentFID, "file_name": node.Name, "size": node.Size,
			"dir": node.IsDir, "file": !node.IsDir, "md5": node.MD5,
			"updated_at": node.UpdatedAt, "l_updated_at": node.UpdatedAt,
		},
	})
}

func (m *testQuarkServer) handleMember(w http.ResponseWriter, _ *http.Request) {
	m.memberCalls.Add(1)
	nick := "NASAdmin"
	if m.emptyMemberNickname {
		nick = ""
	}
	writeTestJSON(w, 200, map[string]any{
		"status": 200,
		"code":   0,
		"data": map[string]any{
			"nickname":       nick,
			"member_type":    "SUPER_VIP",
			"use_capacity":   int64(1048576),
			"total_capacity": int64(6597069766656),
		},
	})
}

func (m *testQuarkServer) handleSort(w http.ResponseWriter, r *http.Request) {
	m.sortCalls.Add(1)
	if strings.Contains(r.Header.Get("Cookie"), "scanned_pus") && !strings.Contains(r.Header.Get("Cookie"), "__puus=") {
		http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "scanned_puus", Path: "/"})
	}
	pdir := r.URL.Query().Get("pdir_fid")
	page, _ := strconv.Atoi(r.URL.Query().Get("_page"))
	if page <= 0 {
		page = 1
	}
	size, _ := strconv.Atoi(r.URL.Query().Get("_size"))
	if size <= 0 {
		size = m.pageSize
	}

	m.mu.Lock()
	var list []FileItem
	for _, f := range m.files {
		if f.ParentFID != pdir {
			continue
		}
		isFile := !f.IsDir
		list = append(list, FileItem{
			FID:        f.FID,
			FileName:   f.Name,
			PdirFID:    f.ParentFID,
			Size:       f.Size,
			FormatType: f.FormatType,
			Dir:        f.IsDir,
			File:       &isFile,
			MD5:        f.MD5,
			UpdatedAt:  f.UpdatedAt,
		})
	}
	m.mu.Unlock()
	sort.Slice(list, func(i, j int) bool {
		if list[i].FileName != list[j].FileName {
			return list[i].FileName < list[j].FileName
		}
		return list[i].FID < list[j].FID
	})

	total := len(list)
	start := (page - 1) * size
	if start > total {
		start = total
	}
	end := min(start+size, total)
	writeTestJSON(w, 200, map[string]any{
		"status": 200,
		"code":   0,
		"metadata": map[string]any{
			"_page":  page,
			"_size":  size,
			"_count": end - start,
			"_total": total,
		},
		"data": map[string]any{"list": list[start:end]},
	})
}

func (m *testQuarkServer) handleMkdir(w http.ResponseWriter, r *http.Request) {
	m.mkdirCalls.Add(1)
	var body struct {
		PdirFID  string `json:"pdir_fid"`
		FileName string `json:"file_name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	fid := m.addDir(body.PdirFID, body.FileName)
	writeTestJSON(w, 200, map[string]any{
		"status": 200,
		"code":   0,
		"data":   map[string]any{"fid": fid, "finish": true},
	})
}

func (m *testQuarkServer) handleRename(w http.ResponseWriter, r *http.Request) {
	m.renameCalls.Add(1)
	var body struct {
		FID      string `json:"fid"`
		FileName string `json:"file_name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.FileName == "report.txt" && m.forcePublishFail.CompareAndSwap(true, false) {
		writeTestJSON(w, 200, map[string]any{"status": 400, "code": 40001, "message": "simulated publish failure"})
		return
	}
	m.mu.Lock()
	f, ok := m.files[body.FID]
	if ok {
		for _, other := range m.files {
			if other.FID != body.FID && other.ParentFID == f.ParentFID && other.Name == body.FileName {
				m.mu.Unlock()
				writeTestJSON(w, 200, map[string]any{"status": 400, "code": 23008, "message": "file is doloading[存在同名文件]"})
				return
			}
		}
		f.Name = body.FileName
		f.UpdatedAt = time.Now().UnixMilli()
	}
	m.mu.Unlock()
	writeTestJSON(w, 200, map[string]any{"status": 200, "code": 0})
}

func (m *testQuarkServer) handleMove(w http.ResponseWriter, r *http.Request) {
	m.moveCalls.Add(1)
	var body struct {
		Filelist  []string `json:"filelist"`
		ToPdirFID string   `json:"to_pdir_fid"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	for _, fid := range body.Filelist {
		if f, ok := m.files[fid]; ok {
			f.ParentFID = body.ToPdirFID
		}
	}
	taskID := "task_move_" + strconv.Itoa(len(m.tasks)+1)
	m.tasks[taskID] = 0
	m.mu.Unlock()
	writeTestJSON(w, 200, map[string]any{
		"status": 200,
		"code":   0,
		"data":   map[string]any{"task_id": taskID, "finish": true},
	})
}

func (m *testQuarkServer) handleDelete(w http.ResponseWriter, r *http.Request) {
	m.deleteCalls.Add(1)
	var body struct {
		Filelist []string `json:"filelist"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if m.forceDeleteFail.CompareAndSwap(true, false) {
		writeTestJSON(w, 200, map[string]any{
			"status":  500,
			"code":    50001,
			"message": "simulated delete failure",
		})
		return
	}
	m.mu.Lock()
	for _, fid := range body.Filelist {
		delete(m.files, fid)
		delete(m.contents, fid)
	}
	taskID := "task_del_" + strconv.Itoa(len(m.tasks)+1)
	m.tasks[taskID] = 2 // takes 2 pending polls then succeeds on 3rd
	m.mu.Unlock()
	writeTestJSON(w, 200, map[string]any{
		"status": 200,
		"code":   0,
		"data":   map[string]any{"task_id": taskID, "finish": false},
	})
}

func (m *testQuarkServer) handleTask(w http.ResponseWriter, r *http.Request) {
	taskID := r.URL.Query().Get("task_id")
	m.mu.Lock()
	rem := m.tasks[taskID]
	status := 2
	if rem > 0 {
		m.tasks[taskID] = rem - 1
		status = 1
	}
	m.mu.Unlock()
	writeTestJSON(w, 200, map[string]any{
		"status": 200,
		"code":   0,
		"data":   map[string]any{"task_id": taskID, "status": status},
	})
}

func (m *testQuarkServer) handleDownloadLink(w http.ResponseWriter, r *http.Request) {
	m.downloadLinkCalls.Add(1)
	var body struct {
		FIDs []string `json:"fids"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if len(body.FIDs) == 0 {
		writeTestJSON(w, 200, map[string]any{"status": 404, "code": 31003, "message": "not found"})
		return
	}
	fid := body.FIDs[0]
	m.mu.Lock()
	node, ok := m.files[fid]
	m.mu.Unlock()
	if !ok {
		writeTestJSON(w, 200, map[string]any{"status": 404, "code": 31003, "message": "not found"})
		return
	}
	writeTestJSON(w, 200, map[string]any{
		"status": 200,
		"code":   0,
		"data": []map[string]any{
			{
				"fid": fid, "file_name": node.Name, "size": node.Size, "md5": node.MD5,
				"download_url": m.server.URL + "/cdn/" + fid,
			},
		},
	})
}

func (m *testQuarkServer) handleCDN(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.seenRanges = append(m.seenRanges, r.Header.Get("Range"))
	m.seenEncodings = append(m.seenEncodings, r.Header.Get("Accept-Encoding"))
	m.seenCookies = append(m.seenCookies, r.Header.Get("Cookie"))
	m.mu.Unlock()
	if m.forceCDN403.CompareAndSwap(true, false) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if m.forceCDN412.CompareAndSwap(true, false) {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	fid := strings.TrimPrefix(r.URL.Path, "/cdn/")
	m.mu.Lock()
	data, ok := m.contents[fid]
	m.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, fid, time.Unix(1700000000, 0), bytes.NewReader(data))
}

func (m *testQuarkServer) handleUpPre(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PdirFID    string `json:"pdir_fid"`
		FileName   string `json:"file_name"`
		FormatType string `json:"format_type"`
		Size       int64  `json:"size"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	fmtType := body.FormatType
	if fmtType == "" {
		fmtType = "application/octet-stream"
	}

	m.mu.Lock()
	idx := len(m.uploads) + 1
	taskID := fmt.Sprintf("up_task_%d", idx)
	uploadID := fmt.Sprintf("up_id_%d", idx)
	objKey := fmt.Sprintf("obj/%d/%s", idx, body.FileName)
	m.uploads[taskID] = &mockUploadSession{
		TaskID:     taskID,
		UploadID:   uploadID,
		ObjKey:     objKey,
		PdirFID:    body.PdirFID,
		FileName:   body.FileName,
		FormatType: fmtType,
		Size:       body.Size,
		Parts:      make(map[int][]byte),
	}
	m.uploadPreOrder = append(m.uploadPreOrder, taskID)
	ps := m.partSize
	m.mu.Unlock()

	writeTestJSON(w, 200, map[string]any{
		"status": 200,
		"code":   0,
		"metadata": map[string]any{
			"part_size": ps,
		},
		"data": map[string]any{
			"task_id":     taskID,
			"finish":      false,
			"upload_id":   uploadID,
			"obj_key":     objKey,
			"upload_url":  m.server.URL,
			"bucket":      "mock-bucket",
			"auth_info":   "mock-auth-info",
			"format_type": fmtType,
			"callback": map[string]any{
				"callbackUrl":  "https://callback.invalid/oss",
				"callbackBody": "ok=1",
			},
		},
	})
}

func (m *testQuarkServer) handleUpHash(w http.ResponseWriter, r *http.Request) {
	m.hashCalls.Add(1)
	var body struct {
		TaskID string `json:"task_id"`
		MD5    string `json:"md5"`
		SHA1   string `json:"sha1"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	m.mu.Lock()
	up := m.uploads[body.TaskID]
	if up != nil {
		up.MD5 = body.MD5
	}
	key := body.MD5 + "|" + body.SHA1
	if _, rapid := m.rapidHashes[key]; rapid && up != nil {
		fid := m.allocFIDLocked("rapid")
		m.files[fid] = &mockNode{
			FID:        fid,
			ParentFID:  up.PdirFID,
			Name:       up.FileName,
			IsDir:      false,
			Size:       up.Size,
			UpdatedAt:  time.Now().UnixMilli(),
			MD5:        body.MD5,
			FormatType: up.FormatType,
		}
		up.Finished = true
		up.FID = fid
		m.mu.Unlock()
		writeTestJSON(w, 200, map[string]any{
			"status": 200,
			"code":   0,
			"data":   map[string]any{"finish": true, "fid": fid},
		})
		return
	}
	m.mu.Unlock()

	writeTestJSON(w, 200, map[string]any{
		"status": 200,
		"code":   0,
		"data":   map[string]any{"finish": false},
	})
}

func (m *testQuarkServer) handleUpAuth(w http.ResponseWriter, r *http.Request) {
	m.authCalls.Add(1)
	var body struct {
		AuthInfo string `json:"auth_info"`
		AuthMeta string `json:"auth_meta"`
		TaskID   string `json:"task_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.AuthInfo == "" || body.AuthMeta == "" || body.TaskID == "" {
		writeTestJSON(w, 400, map[string]any{"status": 400, "code": 400, "message": "missing auth params"})
		return
	}
	m.mu.Lock()
	m.authMetas = append(m.authMetas, body.AuthMeta)
	m.mu.Unlock()
	writeTestJSON(w, 200, map[string]any{
		"status": 200,
		"code":   0,
		"data":   map[string]any{"auth_key": "OSS mock:sig"},
	})
}

func (m *testQuarkServer) handleOSS(w http.ResponseWriter, r *http.Request) {
	uploadID := r.URL.Query().Get("uploadId")
	m.mu.Lock()
	var up *mockUploadSession
	for _, cand := range m.uploads {
		if cand.UploadID == uploadID {
			up = cand
			break
		}
	}
	isFirstSession := len(m.uploadPreOrder) > 0 && up != nil && m.uploadPreOrder[0] == up.TaskID
	failCode := m.failFirstSessionPut
	m.mu.Unlock()

	if up == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchUpload</Code><Message>not found</Message></Error>`))
		return
	}
	if r.Header.Get("Authorization") != "OSS mock:sig" ||
		r.Header.Get("X-Oss-Date") == "" ||
		r.Header.Get("X-Oss-User-Agent") == "" ||
		r.Header.Get("Referer") == "" ||
		r.Header.Get("Origin") == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	if r.Method == http.MethodPut {
		partNum, _ := strconv.Atoi(r.URL.Query().Get("partNumber"))
		m.mu.Lock()
		m.putAttempts = append(m.putAttempts, fmt.Sprintf("%s#%d", uploadID, partNum))
		hook := m.partPutHook
		m.mu.Unlock()
		if hook != nil && hook(uploadID, partNum) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if m.failPartPutAlways.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`<Error><Code>InvalidArgument</Code><Message>forced failure</Message></Error>`))
			return
		}
		if isFirstSession && failCode != "" && partNum == 2 {
			status := http.StatusBadRequest
			if failCode == "PartAlreadyExist" {
				status = http.StatusConflict
			} else if failCode == "NoSuchUpload" {
				status = http.StatusNotFound
			}
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>simulated</Message></Error>`, failCode)
			return
		}

		data, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.partContentType = append(m.partContentType, r.Header.Get("Content-Type"))
		if _, exists := up.Parts[partNum]; exists {
			m.mu.Unlock()
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>PartAlreadyExist</Code></Error>`))
			return
		}
		if partNum != len(up.Parts)+1 {
			m.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>PartNotSequential</Code></Error>`))
			return
		}
		up.Parts[partNum] = data
		up.PartOrder = append(up.PartOrder, partNum)
		m.mu.Unlock()

		m.ossPutCalls.Add(1)
		sum := md5.Sum(data)
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sum))
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method == http.MethodPost {
		m.ossCommitCalls.Add(1)
		if isFirstSession && m.failFirstCommit404.CompareAndSwap(true, false) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchUpload</Code><Message>expired</Message></Error>`))
			return
		}

		rawXML, _ := io.ReadAll(r.Body)
		sum := md5.Sum(rawXML)
		wantMD5 := base64.StdEncoding.EncodeToString(sum[:])
		if gotMD5 := r.Header.Get("Content-MD5"); gotMD5 != wantMD5 {
			http.Error(w, fmt.Sprintf("Content-MD5 mismatch: got %s want %s", gotMD5, wantMD5), http.StatusBadRequest)
			return
		}
		if r.Header.Get("Content-Type") != "application/xml" {
			http.Error(w, "unexpected Content-Type: "+r.Header.Get("Content-Type"), http.StatusBadRequest)
			return
		}
		if r.Header.Get("X-Oss-Callback") == "" {
			http.Error(w, "missing X-Oss-Callback", http.StatusBadRequest)
			return
		}

		var doc struct {
			Parts []struct {
				PartNumber int    `xml:"PartNumber"`
				ETag       string `xml:"ETag"`
			} `xml:"Part"`
		}
		if err := xml.Unmarshal(rawXML, &doc); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		var assembled bytes.Buffer
		m.mu.Lock()
		for _, part := range doc.Parts {
			assembled.Write(up.Parts[part.PartNumber])
		}
		up.Committed = true
		up.CommitXML = string(rawXML)
		up.CommitMD5 = r.Header.Get("Content-MD5")
		up.CommitCB = r.Header.Get("X-Oss-Callback")
		fid := m.allocFIDLocked("up")
		up.FID = fid
		data := assembled.Bytes()
		fileMD5 := md5.Sum(data)
		m.files[fid] = &mockNode{
			FID:        fid,
			ParentFID:  up.PdirFID,
			Name:       up.FileName,
			IsDir:      false,
			Size:       int64(len(data)),
			UpdatedAt:  time.Now().UnixMilli(),
			MD5:        hex.EncodeToString(fileMD5[:]),
			FormatType: up.FormatType,
		}
		m.contents[fid] = data
		m.mu.Unlock()

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<CompleteMultipartUploadResult/>`))
		return
	}

	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

func (m *testQuarkServer) handleUpFinish(w http.ResponseWriter, r *http.Request) {
	m.finishCalls.Add(1)
	rawBody, _ := io.ReadAll(r.Body)
	var body struct {
		ObjKey string `json:"obj_key"`
		TaskID string `json:"task_id"`
	}
	_ = json.Unmarshal(rawBody, &body)

	m.mu.Lock()
	up := m.uploads[body.TaskID]
	var fid string
	if up != nil {
		up.Finished = true
		up.FinishRawBody = string(rawBody)
		fid = up.FID
	}
	m.mu.Unlock()
	writeTestJSON(w, 200, map[string]any{
		"status": 200,
		"code":   0,
		"data":   map[string]any{"fid": fid, "finish": true},
	})
}

// --- Unit & Protocol Tests ---

func TestComputeMD5AndSHA1(t *testing.T) {
	payload := []byte("opensync clean-room quark transfer payload 1234567890")
	gotMD5, gotSHA1, gotSize, err := ComputeMD5AndSHA1(bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("ComputeMD5AndSHA1 failed: %v", err)
	}
	wantMD5 := md5.Sum(payload)
	wantSHA1 := sha1.Sum(payload)
	if gotMD5 != hex.EncodeToString(wantMD5[:]) {
		t.Fatalf("md5 mismatch: got %q want %q", gotMD5, hex.EncodeToString(wantMD5[:]))
	}
	if gotSHA1 != hex.EncodeToString(wantSHA1[:]) {
		t.Fatalf("sha1 mismatch: got %q want %q", gotSHA1, hex.EncodeToString(wantSHA1[:]))
	}
	if gotSize != int64(len(payload)) {
		t.Fatalf("size mismatch: got %d want %d", gotSize, len(payload))
	}
}

func TestRateLimiterAndBackoff(t *testing.T) {
	def := NewRateLimiter(0, 0)
	if def.QPS() != DefaultQPS {
		t.Fatalf("expected default QPS %.1f, got %.1f", DefaultQPS, def.QPS())
	}

	rl := NewRateLimiter(50, 1)
	if err := rl.Wait(context.Background()); err != nil {
		t.Fatalf("first wait should succeed immediately: %v", err)
	}

	slow := NewRateLimiter(0.2, 1)
	if !slow.Allow() {
		t.Fatalf("expected initial burst token")
	}
	cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	if err := slow.Wait(cancelCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	fast := NewRateLimiter(200, 2)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fast.Wait(context.Background()); err != nil {
				t.Errorf("concurrent wait error: %v", err)
			}
		}()
	}
	wg.Wait()

	cfg := DefaultBackoffConfig()
	if d0 := cfg.NextDelay(0, 0); d0 != 30*time.Second {
		t.Fatalf("attempt 0 delay: got %v want 30s", d0)
	}
	if d1 := cfg.NextDelay(1, 0); d1 != 2*time.Minute {
		t.Fatalf("attempt 1 delay: got %v want 2m", d1)
	}
	if d3 := cfg.NextDelay(3, 0); d3 != 10*time.Minute {
		t.Fatalf("attempt 3 delay should cap at 10m, got %v", d3)
	}
	if dRA := cfg.NextDelay(0, 90*time.Second); dRA != 90*time.Second {
		t.Fatalf("Retry-After should override smaller computed delay, got %v", dRA)
	}
}

func TestCookieStorePrefixValidationRotationAndConcurrency(t *testing.T) {
	var mu sync.Mutex
	var rotated []string
	// Leading "Cookie:" prefix copied from browser DevTools must be stripped cleanly.
	cs := NewCookieStore("Cookie: __pus=abc=def; __puus=old_token; b-user-id=u1", func(newCookie string) {
		mu.Lock()
		rotated = append(rotated, newCookie)
		mu.Unlock()
	})

	if v, ok := cs.Get("__pus"); !ok || v != "abc=def" {
		t.Fatalf("cookie with 'Cookie:' prefix and '=' value parsed wrongly: %q (ok=%v)", v, ok)
	}
	if !ValidateCookieFormat("Cookie: __puus=valid_token") {
		t.Fatalf("expected ValidateCookieFormat to accept Cookie: prefixed __puus")
	}
	if !ValidateCookieFormat("a=1; b=2") {
		t.Fatalf("expected ValidateCookieFormat to accept 2+ cookie pairs")
	}
	if ValidateCookieFormat("") || ValidateCookieFormat("garbage_without_equals") || ValidateCookieFormat("foo=bar") {
		t.Fatalf("expected ValidateCookieFormat to reject invalid/single non-core cookies")
	}

	// Same value should NOT trigger callback; "deleted" non-expired cookie must be ignored.
	changed, _ := cs.Merge([]*http.Cookie{
		{Name: "__puus", Value: "old_token"},
		{Name: "__pus", Value: "deleted"},
	})
	if changed {
		t.Fatalf("expected no change for identical/deleted cookie values")
	}

	// Rotating __puus and adding a new cookie MUST trigger callback.
	changed, updated := cs.Merge([]*http.Cookie{
		{Name: "__puus", Value: "new_token_v2"},
		{Name: "ctoken", Value: "xyz"},
	})
	if !changed {
		t.Fatalf("expected cookie rotation to report changed=true")
	}
	if !strings.Contains(updated, "__puus=new_token_v2") || !strings.Contains(updated, "__pus=abc=def") || !strings.Contains(updated, "ctoken=xyz") {
		t.Fatalf("unexpected merged cookie string: %q", updated)
	}
	mu.Lock()
	if len(rotated) != 1 || rotated[0] != updated {
		t.Fatalf("expected 1 callback with updated cookie, got %v", rotated)
	}
	mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			cs.Set("k"+strconv.Itoa(i), "v"+strconv.Itoa(i))
			_ = cs.Header()
		}()
	}
	wg.Wait()
}

func TestQuarkRapidAndFullMultipartProtocol(t *testing.T) {
	srv := newTestQuarkServer(t)
	srv.partSize = 4 // 10-byte file -> 3 parts (4 + 4 + 2)
	docsFID := srv.addDir(RootFID, "Docs")
	ctx := context.Background()

	var cookieMu sync.Mutex
	var cookieUpdates []string
	srv.mu.Lock()
	srv.emitNewPuus = "rotated_puus_999"
	srv.mu.Unlock()

	client := srv.newClient(func(cfg *Config) {
		cfg.OnCookieUpdate = func(newCookie string) {
			cookieMu.Lock()
			cookieUpdates = append(cookieUpdates, newCookie)
			cookieMu.Unlock()
		}
	})

	// 1. Account verification + __puus rotation callback.
	acct, err := client.VerifyAccount(ctx)
	if err != nil || acct.Nickname != "NASAdmin" {
		t.Fatalf("VerifyAccount failed: acct=%+v err=%v", acct, err)
	}
	cookieMu.Lock()
	if len(cookieUpdates) != 1 || !strings.Contains(cookieUpdates[0], "__puus=rotated_puus_999") {
		t.Fatalf("expected __puus rotation callback, got %v", cookieUpdates)
	}
	cookieMu.Unlock()

	// 2. Rapid upload via /1/clouddrive/file/update/hash (NOT /upload/update/hash).
	rapidPayload := []byte("rapid-upload-already-exists-on-quark")
	rapidMD5, rapidSHA1, _, _ := ComputeMD5AndSHA1(bytes.NewReader(rapidPayload))
	srv.mu.Lock()
	srv.rapidHashes[rapidMD5+"|"+rapidSHA1] = "ok"
	srv.mu.Unlock()

	rapidRes, err := client.Upload(ctx, docsFID, "fast.bin", bytes.NewReader(rapidPayload), int64(len(rapidPayload)), time.Now())
	if err != nil {
		t.Fatalf("rapid upload failed: %v", err)
	}
	if !rapidRes.RapidUpload || rapidRes.FID == "" {
		t.Fatalf("expected rapid upload hit, got %+v", rapidRes)
	}
	if srv.hashCalls.Load() != 1 || srv.authCalls.Load() != 0 || srv.ossPutCalls.Load() != 0 || srv.ossCommitCalls.Load() != 0 || srv.finishCalls.Load() != 0 {
		t.Fatalf("rapid upload called unexpected endpoints: hash=%d auth=%d put=%d commit=%d finish=%d",
			srv.hashCalls.Load(), srv.authCalls.Load(), srv.ossPutCalls.Load(), srv.ossCommitCalls.Load(), srv.finishCalls.Load())
	}

	// 3. Full non-rapid multipart upload of a .txt file (MIME type "text/plain", NOT hardcoded application/octet-stream!).
	multiPayload := []byte("0123456789") // 10 bytes -> 3 parts (4 + 4 + 2)
	nonSeekable := io.NopCloser(bytes.NewBuffer(multiPayload))
	entry, err := client.Put(ctx, "Docs/notes.txt", nonSeekable, int64(len(multiPayload)), time.Now())
	if err != nil {
		t.Fatalf("multipart Put failed: %v", err)
	}
	if entry.RemoteID == "" || entry.Size != int64(len(multiPayload)) {
		t.Fatalf("unexpected Put entry: %+v", entry)
	}

	// 3 part PUT auths + 1 POST CompleteMultipartUpload auth = 4 auth calls total.
	if srv.authCalls.Load() != 4 || srv.ossPutCalls.Load() != 3 || srv.ossCommitCalls.Load() != 1 || srv.finishCalls.Load() != 1 {
		t.Fatalf("unexpected multipart call counts: auth=%d put=%d commit=%d finish=%d",
			srv.authCalls.Load(), srv.ossPutCalls.Load(), srv.ossCommitCalls.Load(), srv.finishCalls.Load())
	}

	// Verify MIME type "text/plain" was used in BOTH OSS part auth_meta and OSS PUT Content-Type header!
	srv.mu.Lock()
	for i, ct := range srv.partContentType {
		if ct != "text/plain" {
			t.Fatalf("part #%d Content-Type = %q, want %q", i+1, ct, "text/plain")
		}
	}
	if len(srv.authMetas) != 4 {
		t.Fatalf("expected 4 auth_meta strings, got %d", len(srv.authMetas))
	}
	for i := 0; i < 3; i++ {
		if !strings.Contains(srv.authMetas[i], "PUT\n\ntext/plain\n") {
			t.Fatalf("part #%d auth_meta missing MIME text/plain: %q", i+1, srv.authMetas[i])
		}
	}
	commitMeta := srv.authMetas[3]
	if !strings.HasPrefix(commitMeta, "POST\n") || !strings.Contains(commitMeta, "\napplication/xml\n") || !strings.Contains(commitMeta, "x-oss-callback:") {
		t.Fatalf("unexpected commit auth_meta: %q", commitMeta)
	}

	var notesSession *mockUploadSession
	for _, up := range srv.uploads {
		if up.FileName == "notes.txt" {
			notesSession = up
			break
		}
	}
	if notesSession == nil || !notesSession.Committed || !notesSession.Finished {
		t.Fatalf("expected notes.txt session committed & finished, got %+v", notesSession)
	}
	if !strings.HasPrefix(notesSession.CommitXML, xml.Header) || !strings.Contains(notesSession.CommitXML, "<CompleteMultipartUpload>") {
		t.Fatalf("unexpected CompleteMultipartUpload XML: %q", notesSession.CommitXML)
	}
	cbJSON, err := base64.StdEncoding.DecodeString(notesSession.CommitCB)
	if err != nil || !strings.Contains(string(cbJSON), "callbackUrl") || !strings.Contains(string(cbJSON), "callbackBody") {
		t.Fatalf("unexpected X-Oss-Callback base64 JSON: %q err=%v", string(cbJSON), err)
	}
	// upload/finish must contain ONLY obj_key & task_id (no parts or callback).
	var finishBody map[string]any
	if err := json.Unmarshal([]byte(notesSession.FinishRawBody), &finishBody); err != nil {
		t.Fatalf("unmarshal upload/finish body: %v", err)
	}
	if _, hasParts := finishBody["parts"]; hasParts {
		t.Fatalf("upload/finish must not include parts: %s", notesSession.FinishRawBody)
	}
	if _, hasCB := finishBody["callback"]; hasCB {
		t.Fatalf("upload/finish must not include callback: %s", notesSession.FinishRawBody)
	}
	if finishBody["obj_key"] != notesSession.ObjKey || finishBody["task_id"] != notesSession.TaskID {
		t.Fatalf("upload/finish missing obj_key/task_id: %s", notesSession.FinishRawBody)
	}
	srv.mu.Unlock()

	// Verify downloaded content matches uploaded bytes.
	rc, err := client.Open(ctx, "Docs/notes.txt", 0)
	if err != nil {
		t.Fatalf("Open uploaded file failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, multiPayload) {
		t.Fatalf("downloaded content mismatch: got %q want %q", got, multiPayload)
	}
}

func TestOverwriteRestoresOriginalWhenPublishFails(t *testing.T) {
	srv := newTestQuarkServer(t)
	old := []byte("original content")
	oldFID := srv.addFile(RootFID, "report.txt", old, time.Now().UnixMilli())
	client := srv.newClient()
	ctx := context.Background()
	srv.forcePublishFail.Store(true)
	replacement := []byte("replacement content")
	if _, err := client.Put(ctx, "report.txt", bytes.NewReader(replacement), int64(len(replacement)), time.Now()); err == nil {
		t.Error("expected replacement publication to fail")
	}
	entry, err := client.Stat(ctx, "report.txt")
	if err != nil || entry.RemoteID != oldFID {
		t.Fatalf("original target = %+v, %v; want FID %s", entry, err, oldFID)
	}
}

type changingUploadReader struct {
	*bytes.Reader
	replacement []byte
}

func (r *changingUploadReader) Seek(off int64, whence int) (int64, error) {
	if off == 0 && whence == io.SeekStart && r.replacement != nil {
		r.Reset(r.replacement)
		r.replacement = nil
	}
	return r.Reader.Seek(off, whence)
}

func TestUploadRejectsChangedReplay(t *testing.T) {
	srv := newTestQuarkServer(t)
	client := srv.newClient()
	original := []byte("original payload")
	for _, data := range [][]byte{[]byte("short"), []byte("modified payload")} {
		r := &changingUploadReader{Reader: bytes.NewReader(original), replacement: data}
		if _, err := client.Put(context.Background(), "upload.bin", r, int64(len(original)), time.Now()); err == nil {
			t.Errorf("changed stream with %d bytes was published", len(data))
		}
	}
	if _, err := client.Stat(context.Background(), "upload.bin"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("file exists after rejected upload: %v", err)
	}
}

func TestAtomicOverwriteSwap(t *testing.T) {
	srv := newTestQuarkServer(t)
	srv.partSize = 16
	docsFID := srv.addDir(RootFID, "Docs")
	oldContent := []byte("original-file-content-v1")
	oldFID := srv.addFile(docsFID, "report.txt", oldContent, time.Now().UnixMilli())
	ctx := context.Background()
	client := srv.newClient()

	// 1. Overwriting an existing directory must fail without uploading.
	if _, err := client.Put(ctx, "Docs", bytes.NewReader([]byte("x")), 1, time.Now()); err == nil {
		t.Fatalf("expected error when Put targets an existing directory")
	}

	// 2. If upload fails mid-transfer, old file must remain completely untouched.
	srv.failPartPutAlways.Store(true)
	_, err := client.Put(ctx, "Docs/report.txt", bytes.NewReader([]byte("failing-v2")), 10, time.Now())
	if err == nil {
		t.Fatalf("expected Put to fail when OSS PUT errors")
	}
	srv.failPartPutAlways.Store(false)

	stOld, err := client.Stat(ctx, "Docs/report.txt")
	if err != nil || stOld.RemoteID != oldFID || stOld.Size != int64(len(oldContent)) {
		t.Fatalf("old file should be preserved on failed overwrite: st=%+v err=%v", stOld, err)
	}

	// Successful overwrite publishes the replacement before deleting the original backup.
	newContent := []byte("brand-new-replacement-content-v3")
	entry, err := client.Put(ctx, "Docs/report.txt", bytes.NewReader(newContent), int64(len(newContent)), time.Now())
	if err != nil {
		t.Fatalf("atomic overwrite Put failed: %v", err)
	}
	if entry.RemoteID == "" || entry.RemoteID == oldFID || entry.Name != "report.txt" {
		t.Fatalf("unexpected overwritten entry: %+v (oldFID=%s)", entry, oldFID)
	}

	// Verify temp sibling name was used during upload/pre.
	srv.mu.Lock()
	sawTempUpload := false
	for _, up := range srv.uploads {
		if strings.HasPrefix(up.FileName, ".opensync-up-") && strings.HasSuffix(up.FileName, "-report.txt") && up.Finished {
			sawTempUpload = true
			break
		}
	}
	srv.mu.Unlock()
	if !sawTempUpload {
		t.Fatalf("expected upload under .opensync-up-<rand6hex>-report.txt temp name")
	}

	// Immediate List and Open must reflect the newly swapped file with no duplicates.
	entries, err := client.List(ctx, "Docs")
	if err != nil {
		t.Fatalf("List Docs after overwrite: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "report.txt" || entries[0].RemoteID != entry.RemoteID {
		t.Fatalf("expected single swapped file in Docs, got %+v", entries)
	}
	rc, err := client.Open(ctx, "Docs/report.txt", 0)
	if err != nil {
		t.Fatalf("Open after overwrite: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, newContent) {
		t.Fatalf("content after atomic overwrite mismatch: got %q want %q", got, newContent)
	}
}

func TestOverwriteCleanupFailureRetainsBothFiles(t *testing.T) {
	srv := newTestQuarkServer(t)
	oldFID := srv.addFile(RootFID, "report.txt", []byte("old version"), time.Now().UnixMilli())
	client := srv.newClient()
	ctx := context.Background()
	srv.forceDeleteFail.Store(true)
	newContent := []byte("new version")
	if _, err := client.Put(ctx, "report.txt", bytes.NewReader(newContent), int64(len(newContent)), time.Now()); err == nil {
		t.Error("expected the cleanup error")
	}
	entries, err := client.List(ctx, "")
	if err != nil || len(entries) != 2 {
		t.Fatalf("directory after cleanup failure = %+v, %v", entries, err)
	}
	for _, entry := range entries {
		if entry.RemoteID == oldFID && !strings.HasPrefix(entry.Name, ".opensync.tmp.swap.quark.") {
			t.Fatalf("original version was not kept as a backup: %+v", entry)
		}
		if entry.RemoteID != oldFID && entry.Name != "report.txt" {
			t.Fatalf("new version was not published: %+v", entry)
		}
	}
}

func TestOSSSessionInvalidAutomaticRetry(t *testing.T) {
	ctx := context.Background()
	payload := []byte("ABCDEFGHIJKL") // 12 bytes -> 3 parts of 4 bytes

	t.Run("PartNotSequentialRetriesFreshSession", func(t *testing.T) {
		srv := newTestQuarkServer(t)
		srv.partSize = 4
		srv.failFirstSessionPut = "PartNotSequential"
		client := srv.newClient()

		res, err := client.Upload(ctx, RootFID, "retry-seq.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
		if err != nil {
			t.Fatalf("expected automatic retry on PartNotSequential, got error: %v", err)
		}
		if res.Size != int64(len(payload)) || len(res.Parts) != 3 {
			t.Fatalf("unexpected retry UploadResult: %+v", res)
		}
		srv.mu.Lock()
		sessions := len(srv.uploadPreOrder)
		srv.mu.Unlock()
		if sessions != 2 {
			t.Fatalf("expected 2 upload/pre sessions (1 failed + 1 fresh retry), got %d", sessions)
		}
		rc, err := client.Open(ctx, "retry-seq.bin", 0)
		if err != nil {
			t.Fatalf("Open retried file: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, payload) {
			t.Fatalf("retried content mismatch: got %q want %q", got, payload)
		}
	})

	t.Run("CommitNoSuchUploadRetriesFreshSession", func(t *testing.T) {
		srv := newTestQuarkServer(t)
		srv.partSize = 4
		srv.failFirstCommit404.Store(true)
		client := srv.newClient()

		res, err := client.Upload(ctx, RootFID, "retry-commit.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
		if err != nil {
			t.Fatalf("expected automatic retry on commit 404 NoSuchUpload, got error: %v", err)
		}
		if res.Size != int64(len(payload)) || srv.ossCommitCalls.Load() != 2 {
			t.Fatalf("expected 2 commit attempts, got commits=%d res=%+v", srv.ossCommitCalls.Load(), res)
		}
	})
}

func TestZeroSpillSeekableLargeStreamingAndUnknownSizeUploads(t *testing.T) {
	ctx := context.Background()

	t.Run("SeekableReaderZeroTempFiles", func(t *testing.T) {
		isolatedTmp := t.TempDir()
		t.Setenv("TMPDIR", isolatedTmp)

		srv := newTestQuarkServer(t)
		srv.partSize = 64
		client := srv.newClient()
		client.streamRapidLimit = 32 // smaller than payload, yet io.ReadSeeker still uses seek+hash zero-spill!

		payload := bytes.Repeat([]byte("SEEKABLE-ZERO-SPILL!"), 10) // 200 bytes
		res, err := client.Upload(ctx, RootFID, "seekable.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
		if err != nil {
			t.Fatalf("seekable upload failed: %v", err)
		}
		if srv.hashCalls.Load() != 1 {
			t.Fatalf("expected rapid-upload hash check on seekable reader, got %d calls", srv.hashCalls.Load())
		}
		if res.Size != int64(len(payload)) {
			t.Fatalf("unexpected size: %+v", res)
		}
		entries, _ := os.ReadDir(isolatedTmp)
		if len(entries) != 0 {
			t.Fatalf("expected 0 temp files for seekable reader, found %d", len(entries))
		}
	})

	t.Run("LargeNonSeekableDirectChunkStreamingZeroTempFiles", func(t *testing.T) {
		isolatedTmp := t.TempDir()
		t.Setenv("TMPDIR", isolatedTmp)

		srv := newTestQuarkServer(t)
		srv.partSize = 32
		client := srv.newClient()
		client.streamRapidLimit = 64 // simulate > 32 MiB threshold cleanly

		payload := bytes.Repeat([]byte("STREAM-CHUNK-DIRECT!"), 10) // 200 bytes > 64-byte threshold
		wantMD5, wantSHA1, _, _ := ComputeMD5AndSHA1(bytes.NewReader(payload))

		nonSeekable := io.NopCloser(bytes.NewReader(payload))
		res, err := client.Upload(ctx, RootFID, "stream-large.bin", nonSeekable, int64(len(payload)), time.Now())
		if err != nil {
			t.Fatalf("large streaming upload failed: %v", err)
		}
		// Large known-size non-seekable streams skip /file/update/hash and compute hashes on the fly!
		if srv.hashCalls.Load() != 0 {
			t.Fatalf("expected 0 hash calls for large non-seekable stream, got %d", srv.hashCalls.Load())
		}
		if res.MD5 != wantMD5 || res.SHA1 != wantSHA1 || res.Size != int64(len(payload)) {
			t.Fatalf("on-the-fly hashes mismatch: got md5=%s sha1=%s size=%d", res.MD5, res.SHA1, res.Size)
		}
		entries, _ := os.ReadDir(isolatedTmp)
		if len(entries) != 0 {
			t.Fatalf("expected 0 temp files for large non-seekable streaming upload, found %d", len(entries))
		}
		rc, err := client.Open(ctx, "stream-large.bin", 0)
		if err != nil {
			t.Fatalf("Open streamed file: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, payload) {
			t.Fatalf("streamed file bytes mismatch")
		}
	})

	t.Run("UnknownSizeNonSeekableSpoolsAndCleansUp", func(t *testing.T) {
		isolatedTmp := t.TempDir()
		t.Setenv("TMPDIR", isolatedTmp)

		srv := newTestQuarkServer(t)
		srv.partSize = 16
		client := srv.newClient()

		payload := []byte("unknown-size-stream-content-1234567890")
		nonSeekable := io.NopCloser(bytes.NewReader(payload))
		res, err := client.Upload(ctx, RootFID, "unknown.bin", nonSeekable, -1, time.Now())
		if err != nil {
			t.Fatalf("unknown-size upload failed: %v", err)
		}
		if res.Size != int64(len(payload)) || srv.hashCalls.Load() != 1 {
			t.Fatalf("unexpected unknown-size result: res=%+v hashCalls=%d", res, srv.hashCalls.Load())
		}
		entries, _ := os.ReadDir(isolatedTmp)
		if len(entries) != 0 {
			t.Fatalf("expected temp spool file cleaned up via defer, found %d leftovers", len(entries))
		}
	})
}

func TestUCPanProfileEndpointsRootFolderIDAndAccountFallback(t *testing.T) {
	ctx := context.Background()

	// Verify profile definitions.
	ucProf := ProfileFor(ProviderUC)
	if ucProf.Name != ProviderUC || ucProf.BaseURL != "https://pc-api.uc.cn" ||
		ucProf.AccountURL != "https://drive.uc.cn" || ucProf.QRAuthURL != "https://uop.uc.cn" ||
		ucProf.Referer != "https://drive.uc.cn/" || ucProf.Origin != "https://drive.uc.cn" ||
		ucProf.PR != "UCBrowser" || !strings.Contains(ucProf.DefaultUA, "uc-cloud-drive") {
		t.Fatalf("unexpected UC profile: %+v", ucProf)
	}
	qkProf := ProfileFor("")
	if qkProf.Name != ProviderQuark || qkProf.BaseURL != DefaultBaseURL || qkProf.PR != "ucpro" {
		t.Fatalf("unexpected default Quark profile: %+v", qkProf)
	}

	srv := newTestQuarkServer(t)
	srv.emptyMemberNickname = true
	customRootFID := srv.addDir(RootFID, "SyncRoot")
	srv.addFile(customRootFID, "hello.txt", []byte("uc-world"), time.Now().UnixMilli())

	client := srv.newClient(func(cfg *Config) {
		cfg.Provider = ProviderUC
		cfg.RootFolderID = customRootFID
	})

	// Capabilities must reflect DriverUC.
	wantCaps := provider.DefaultCapabilities(provider.DriverUC)
	gotCaps := client.Capabilities()
	if gotCaps.PreferredHash != wantCaps.PreferredHash || !gotCaps.HasFileID || !gotCaps.SupportsServerMove {
		t.Fatalf("unexpected UC capabilities: %+v", gotCaps)
	}

	// VerifyAccount falls back to /account/info when /member nickname is empty!
	acct, err := client.VerifyAccount(ctx)
	if err != nil {
		t.Fatalf("UC VerifyAccount failed: %v", err)
	}
	if acct.Nickname != "QuarkProfileUser" || acct.Avatar != "https://example.invalid/avatar.png" {
		t.Fatalf("expected fallback nickname/avatar from /account/info, got %+v", acct)
	}
	if srv.accountInfoCalls.Load() != 1 {
		t.Fatalf("expected 1 /account/info call, got %d", srv.accountInfoCalls.Load())
	}

	// Verify UC headers & pr=UCBrowser on requests.
	srv.mu.Lock()
	if len(srv.seenPR) == 0 || srv.seenPR[0] != "UCBrowser" {
		t.Fatalf("expected pr=UCBrowser, got %v", srv.seenPR)
	}
	if srv.seenReferers[0] != "https://drive.uc.cn/" || srv.seenOrigins[0] != "https://drive.uc.cn" {
		t.Fatalf("unexpected UC Referer/Origin: ref=%v orig=%v", srv.seenReferers, srv.seenOrigins)
	}
	if !strings.Contains(srv.seenUAs[0], "uc-cloud-drive") {
		t.Fatalf("unexpected UC User-Agent: %q", srv.seenUAs[0])
	}
	srv.mu.Unlock()

	// Verify non-default RootFolderID across Stat, List, Mkdir, Put, Open, Move, Delete.
	rootStat, err := client.Stat(ctx, "/")
	if err != nil || rootStat.RemoteID != customRootFID {
		t.Fatalf("Stat('/') should return customRootFID=%s, got %+v err=%v", customRootFID, rootStat, err)
	}
	entries, err := client.List(ctx, "")
	if err != nil || len(entries) != 1 || entries[0].Name != "hello.txt" {
		t.Fatalf("List('') under custom RootFolderID failed: entries=%+v err=%v", entries, err)
	}
	if _, err := client.Mkdir(ctx, "sub"); err != nil {
		t.Fatalf("Mkdir under custom root failed: %v", err)
	}
	if _, err := client.Put(ctx, "sub/doc.txt", bytes.NewReader([]byte("uc-doc")), 6, time.Now()); err != nil {
		t.Fatalf("Put under custom root failed: %v", err)
	}
	rc, err := client.Open(ctx, "sub/doc.txt", 0)
	if err != nil {
		t.Fatalf("Open under custom root failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "uc-doc" {
		t.Fatalf("unexpected content: %q", got)
	}
	if err := client.Move(ctx, "sub/doc.txt", "doc-moved.txt"); err != nil {
		t.Fatalf("Move under custom root failed: %v", err)
	}
	if err := client.Delete(ctx, "doc-moved.txt"); err != nil {
		t.Fatalf("Delete under custom root failed: %v", err)
	}
}

func TestQRCodeAndQRAuthFlow(t *testing.T) {
	srv := newTestQuarkServer(t)
	ctx := context.Background()

	sess, err := StartQRAuth(ctx, Config{
		BaseURL:      srv.server.URL,
		AccountURL:   srv.server.URL,
		QRAuthURL:    srv.server.URL,
		RateLimitQPS: 100,
	})
	if err != nil {
		t.Fatalf("StartQRAuth failed: %v", err)
	}
	defer sess.Close()

	if sess.Token() != "mock-qr-token-xyz" {
		t.Fatalf("unexpected token: %q", sess.Token())
	}
	if !strings.Contains(sess.QRCodeURL(), "token=mock-qr-token-xyz") {
		t.Fatalf("unexpected QRCodeURL: %q", sess.QRCodeURL())
	}
	if !strings.HasPrefix(sess.QRCodeImage(), "data:image/svg+xml;base64,") {
		t.Fatalf("unexpected QRCodeImage prefix: %q", sess.QRCodeImage())
	}
	rawSVG, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sess.QRCodeImage(), "data:image/svg+xml;base64,"))
	if err != nil || !strings.Contains(string(rawSVG), "<svg") || !strings.Contains(string(rawSVG), "<path") {
		t.Fatalf("invalid QR SVG: err=%v", err)
	}

	// Poll 1 -> waiting
	p1, err := sess.Poll(ctx)
	if err != nil || p1.State != QRAuthWaiting {
		t.Fatalf("expected QRAuthWaiting, got %+v err=%v", p1, err)
	}

	// Poll 2 -> confirmed -> harvests __pus (from /account/info) + __puus (from /1/clouddrive/file/sort) & nickname.
	p2, err := sess.Poll(ctx)
	if err != nil || p2.State != QRAuthConfirmed {
		t.Fatalf("expected QRAuthConfirmed, got %+v err=%v", p2, err)
	}
	if p2.Nickname != "QuarkProfileUser" || !strings.Contains(p2.Cookie, "__pus=scanned_pus") || !strings.Contains(p2.Cookie, "__puus=scanned_puus") {
		t.Fatalf("unexpected confirmed QRPollResult: %+v", p2)
	}

	// Expired QR code flow.
	srv.qrExpired.Store(true)
	pExp, err := sess.Poll(ctx)
	if err != nil || pExp.State != QRAuthExpired {
		t.Fatalf("expected QRAuthExpired, got %+v err=%v", pExp, err)
	}

	// QR matrix structural validation across small & large payloads.
	if _, err := EncodeQRMatrix(""); err == nil {
		t.Fatalf("expected error on empty QR content")
	}
	for _, sample := range []string{"hello", sess.QRCodeURL()} {
		grid, err := EncodeQRMatrix(sample)
		if err != nil {
			t.Fatalf("EncodeQRMatrix(%d bytes): %v", len(sample), err)
		}
		n := len(grid)
		if n < 21 || (n-21)%4 != 0 {
			t.Fatalf("invalid QR matrix dimension %d", n)
		}
		if !grid[3][3] || grid[7][7] {
			t.Fatalf("invalid finder/separator modules in %dx%d matrix", n, n)
		}
	}
}

func TestHTMLUnescapeUnsafeFilterAndDuplicateDedup(t *testing.T) {
	srv := newTestQuarkServer(t)
	srv.addFile(RootFID, "rock&#39;n&#39;roll &amp; blues.txt", []byte("music"), 1700000010000)
	srv.addFile(RootFID, "../evil.txt", []byte("bad"), 1700000010000)
	srv.addFile(RootFID, "dup.txt", []byte("older"), 1700000001000)
	newerFID := srv.addFile(RootFID, "dup.txt", []byte("newer-version"), 1700000099000)

	client := srv.newClient()
	ctx := context.Background()

	entries, err := client.List(ctx, "/")
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 safe deduplicated entries, got %d: %+v", len(entries), entries)
	}

	stRock, err := client.Stat(ctx, "rock'n'roll & blues.txt")
	if err != nil || stRock.Name != "rock'n'roll & blues.txt" {
		t.Fatalf("expected unescaped filename, got %+v err=%v", stRock, err)
	}
	stDup, err := client.Stat(ctx, "dup.txt")
	if err != nil || stDup.RemoteID != newerFID || stDup.Size != int64(len("newer-version")) {
		t.Fatalf("expected newest duplicate kept (fid=%s), got %+v err=%v", newerFID, stDup, err)
	}
	// Both Stat calls must have hit the directory listing cache (1 /file/sort call total).
	if srv.sortCalls.Load() != 1 {
		t.Fatalf("expected 1 cached /file/sort call, got %d", srv.sortCalls.Load())
	}
}

func TestDownloadURLCacheSingleflight403RetryAndEviction(t *testing.T) {
	srv := newTestQuarkServer(t)
	payload := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	fid := srv.addFile(RootFID, "video.bin", payload, time.Now().UnixMilli())
	client := srv.newClient()
	ctx := context.Background()

	// Concurrent downloads share a single /1/clouddrive/file/download call via singleflight + cache.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rc, err := client.Download(ctx, fid, 10)
			if err != nil {
				t.Errorf("concurrent Download failed: %v", err)
				return
			}
			got, _ := io.ReadAll(rc)
			_ = rc.Close()
			if string(got) != "ABCDEFGHIJKLMNOPQRSTUVWXYZ" {
				t.Errorf("unexpected range payload: %q", string(got))
			}
		}()
	}
	wg.Wait()
	if calls := srv.downloadLinkCalls.Load(); calls != 1 {
		t.Fatalf("expected 1 deduplicated /file/download call, got %d", calls)
	}

	// Simulate expired CDN link (HTTP 403) -> must evict cache, re-fetch link, and succeed!
	srv.forceCDN403.Store(true)
	rc, err := client.Download(ctx, fid, 0)
	if err != nil {
		t.Fatalf("Download after 403 failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("retried download mismatch")
	}
	if calls := srv.downloadLinkCalls.Load(); calls != 2 {
		t.Fatalf("expected 2 /file/download calls after 403 retry, got %d", calls)
	}

	// Move evicts cached download URL.
	if err := client.Move(ctx, "video.bin", "video-renamed.bin"); err != nil {
		t.Fatalf("Move failed: %v", err)
	}
	if _, err := client.GetDownloadURL(ctx, fid); err != nil {
		t.Fatalf("GetDownloadURL after Move failed: %v", err)
	}
	if calls := srv.downloadLinkCalls.Load(); calls != 3 {
		t.Fatalf("expected Move to evict download URL cache (want 3 calls, got %d)", calls)
	}

	// Delete evicts cached download URL.
	if err := client.Delete(ctx, "video-renamed.bin"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	client.dlCacheMu.Lock()
	_, stillCached := client.dlCache[fid]
	client.dlCacheMu.Unlock()
	if stillCached {
		t.Fatalf("expected Delete to evict fid from download URL cache")
	}
}

func TestDownloadSendsRangeIdentityAndSessionCookie(t *testing.T) {
	srv := newTestQuarkServer(t)
	payload := []byte("range-and-cookie")
	fid := srv.addFile(RootFID, "range.bin", payload, time.Now().UnixMilli())
	client := srv.newClient()

	rc, err := client.Download(context.Background(), fid, 0)
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("download payload mismatch: %q", got)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.seenRanges) != 1 || srv.seenRanges[0] != "bytes=0-" {
		t.Fatalf("expected Range bytes=0-, got %v", srv.seenRanges)
	}
	if len(srv.seenEncodings) != 1 || srv.seenEncodings[0] != "identity" {
		t.Fatalf("expected Accept-Encoding identity, got %v", srv.seenEncodings)
	}
	if len(srv.seenCookies) != 1 || !strings.Contains(srv.seenCookies[0], "__puus=initial_puus") {
		t.Fatalf("expected session cookie on same-origin download, got %v", srv.seenCookies)
	}
}

func TestDownloadSegmentsLargeFilesIntoBoundedRanges(t *testing.T) {
	srv := newTestQuarkServer(t)
	payload := bytes.Repeat([]byte("0123456789abcdef"), 512) // 8192 bytes
	fid := srv.addFile(RootFID, "large.bin", payload, time.Now().UnixMilli())
	client := srv.newClient()
	client.downloadSegmentBytes = 2048

	rc, err := client.Download(context.Background(), fid, 0)
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("segmented download mismatch: got %d bytes, err=%v", len(got), err)
	}

	srv.mu.Lock()
	ranges := append([]string(nil), srv.seenRanges...)
	srv.mu.Unlock()
	want := "bytes=0-2047,bytes=2048-4095,bytes=4096-6143,bytes=6144-8191"
	if strings.Join(ranges, ",") != want {
		t.Fatalf("unexpected ranges:\n got %v\nwant %s", ranges, want)
	}

	// Resuming from the middle of a segment must start a new bounded range there.
	rc, err = client.Download(context.Background(), fid, 5000)
	if err != nil {
		t.Fatalf("resumed Download failed: %v", err)
	}
	got, err = io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, payload[5000:]) {
		t.Fatalf("resumed download mismatch: got %d bytes, err=%v", len(got), err)
	}

	srv.mu.Lock()
	ranges = append([]string(nil), srv.seenRanges[4:]...)
	srv.mu.Unlock()
	want = "bytes=5000-7047,bytes=7048-8191"
	if strings.Join(ranges, ",") != want {
		t.Fatalf("unexpected resumed ranges:\n got %v\nwant %s", ranges, want)
	}
}

func TestParseContentRange(t *testing.T) {
	start, end, total, ok := parseContentRange("bytes 0-52428799/188774411")
	if !ok || start != 0 || end != 52428799 || total != 188774411 {
		t.Fatalf("parseContentRange = (%d,%d,%d,%v)", start, end, total, ok)
	}
	if _, _, total, ok := parseContentRange("bytes 0-99/*"); !ok || total != -1 {
		t.Fatalf("wildcard total parse failed: total=%d ok=%v", total, ok)
	}
	if _, _, _, ok := parseContentRange("bytes */100"); ok {
		t.Fatal("unsatisfied range must not report a byte span")
	}
	if _, _, _, ok := parseContentRange(""); ok {
		t.Fatal("empty header must not parse")
	}
}

func TestDownloadEmptyFileWithRangeRequest(t *testing.T) {
	srv := newTestQuarkServer(t)
	fid := srv.addFile(RootFID, "empty.txt", nil, time.Now().UnixMilli())
	client := srv.newClient()

	rc, err := client.Download(context.Background(), fid, 0)
	if err != nil {
		t.Fatalf("Download empty file failed: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || len(got) != 0 {
		t.Fatalf("empty file download = %q, err=%v", got, err)
	}
}

func TestDownloadHeadersForwardCookieToFirstPartyCDNHost(t *testing.T) {
	client, err := NewClient(Config{
		Provider: ProviderQuark,
		BaseURL:  "https://drive-pc.quark.cn",
		Cookie:   "__pus=test_pus; __puus=test_puus",
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer client.Close()

	req, _ := http.NewRequest(http.MethodGet, "https://dl-pan.quark.cn/file", nil)
	downloadURL, sameOrigin, err := client.validateDownloadURL(req.URL.String())
	if err != nil {
		t.Fatalf("validateDownloadURL failed: %v", err)
	}
	client.applyDownloadHeaders(req, downloadURL.Hostname(), sameOrigin)
	if got := req.Header.Get("Cookie"); !strings.Contains(got, "__puus=test_puus") {
		t.Fatalf("expected __puus cookie forwarded to Quark CDN, got %q", got)
	}

	untrusted, _ := http.NewRequest(http.MethodGet, "https://example.com/file", nil)
	untrustedURL, untrustedSameOrigin, err := client.validateDownloadURL(untrusted.URL.String())
	if err != nil {
		t.Fatalf("validateDownloadURL(untrusted) failed: %v", err)
	}
	client.applyDownloadHeaders(untrusted, untrustedURL.Hostname(), untrustedSameOrigin)
	if got := untrusted.Header.Get("Cookie"); got != "" {
		t.Fatalf("expected no cookie to leak to untrusted host, got %q", got)
	}
}

func TestQuarkDownloadRetriesPreconditionFailedWithFreshLink(t *testing.T) {
	srv := newTestQuarkServer(t)
	payload := []byte("retry-412")
	fid := srv.addFile(RootFID, "precondition.bin", payload, time.Now().UnixMilli())
	client := srv.newClient()

	srv.forceCDN412.Store(true)
	rc, err := client.Download(context.Background(), fid, 0)
	if err != nil {
		t.Fatalf("Download after 412 failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("retried download mismatch: %q", got)
	}
	if calls := srv.downloadLinkCalls.Load(); calls != 2 {
		t.Fatalf("expected 2 /file/download calls after 412 retry, got %d", calls)
	}
}

func TestConcurrentMkdirSerializationAndCacheInvalidation(t *testing.T) {
	srv := newTestQuarkServer(t)
	client := srv.newClient()
	ctx := context.Background()

	// Warm root directory cache first so we also verify cache invalidation after Mkdir!
	if initial, err := client.List(ctx, ""); err != nil || len(initial) != 0 {
		t.Fatalf("initial List failed: entries=%+v err=%v", initial, err)
	}

	const workers = 8
	fids := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			e, err := client.Mkdir(ctx, "shared/nested/leaf")
			fids[i] = e.RemoteID
			errs[i] = err
		}()
	}
	wg.Wait()

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d Mkdir failed: %v", i, errs[i])
		}
		if fids[i] == "" || fids[i] != fids[0] {
			t.Fatalf("worker %d got inconsistent FID %q vs %q", i, fids[i], fids[0])
		}
	}
	// Exactly 3 directories created: shared, nested, leaf (zero duplicates!).
	if got := srv.mkdirCalls.Load(); got != 3 {
		t.Fatalf("expected exactly 3 MkdirFID calls across %d concurrent callers, got %d", workers, got)
	}

	// Immediate List/Stat must see the newly created directory (dirCache was invalidated).
	rootEntries, err := client.List(ctx, "")
	if err != nil || len(rootEntries) != 1 || rootEntries[0].Name != "shared" {
		t.Fatalf("expected fresh List to see 'shared', got %+v err=%v", rootEntries, err)
	}
	if st, err := client.Stat(ctx, "shared/nested/leaf"); err != nil || !st.IsDir || st.RemoteID != fids[0] {
		t.Fatalf("expected Stat(shared/nested/leaf) to succeed, got %+v err=%v", st, err)
	}
}

func TestMaybeKeepaliveAndBuildOSSURL(t *testing.T) {
	srv := newTestQuarkServer(t)
	var cookieMu sync.Mutex
	var cookieUpdates []string
	client := srv.newClient(func(cfg *Config) {
		cfg.OnCookieUpdate = func(newCookie string) {
			cookieMu.Lock()
			cookieUpdates = append(cookieUpdates, newCookie)
			cookieMu.Unlock()
		}
	})
	ctx := context.Background()

	// Recent keepalive -> MaybeKeepalive is a no-op.
	client.keepaliveMu.Lock()
	client.lastKeepalive = time.Now()
	client.keepaliveMu.Unlock()
	client.MaybeKeepalive(ctx)
	if srv.memberCalls.Load() != 0 {
		t.Fatalf("expected MaybeKeepalive no-op within KeepaliveInterval, got %d calls", srv.memberCalls.Load())
	}

	// Stale keepalive (>45m ago) -> MaybeKeepalive fires /1/clouddrive/member and persists rotated __puus.
	srv.mu.Lock()
	srv.emitNewPuus = "keepalive_puus_v2"
	srv.mu.Unlock()
	client.keepaliveMu.Lock()
	client.lastKeepalive = time.Now().Add(-KeepaliveInterval - time.Minute)
	client.keepaliveMu.Unlock()
	client.MaybeKeepalive(ctx)
	if srv.memberCalls.Load() != 1 {
		t.Fatalf("expected MaybeKeepalive to trigger 1 /member call, got %d", srv.memberCalls.Load())
	}
	cookieMu.Lock()
	if len(cookieUpdates) != 1 || !strings.Contains(cookieUpdates[0], "__puus=keepalive_puus_v2") {
		cookieMu.Unlock()
		t.Fatalf("expected rotated __puus persisted from keepalive, got %v", cookieUpdates)
	}
	cookieMu.Unlock()

	// During a multi-part upload, keepalive fires inside uploadPartsFromReader when keepaliveInterval elapses.
	srv.partSize = 4
	srv.mu.Lock()
	srv.emitNewPuus = "upload_keepalive_puus_v3"
	srv.mu.Unlock()
	client.keepaliveMu.Lock()
	client.keepaliveInterval = time.Millisecond
	client.lastKeepalive = time.Now().Add(-time.Second)
	client.keepaliveMu.Unlock()

	payload := []byte("0123456789AB") // 3 parts
	if _, err := client.Put(ctx, "long-upload.bin", bytes.NewReader(payload), int64(len(payload)), time.Now()); err != nil {
		t.Fatalf("Put during keepalive test failed: %v", err)
	}
	if srv.memberCalls.Load() < 2 {
		t.Fatalf("expected upload loop to trigger /1/clouddrive/member keepalive, got %d calls", srv.memberCalls.Load())
	}
	if gotPuus, ok := client.Cookies().Get("__puus"); !ok || gotPuus != "upload_keepalive_puus_v3" {
		t.Fatalf("expected __puus updated during upload keepalive, got %q (ok=%v)", gotPuus, ok)
	}

	// buildOSSURL: virtual-hosted real OSS + safe path escaping without double-encoding.
	gotReal, err := buildOSSURL("pds-cn-hangzhou.oss-cn-hangzhou.aliyuncs.com", "my-bucket", "dir/hello world/测试.txt", nil)
	if err != nil {
		t.Fatalf("buildOSSURL real OSS failed: %v", err)
	}
	wantReal := "https://my-bucket.pds-cn-hangzhou.oss-cn-hangzhou.aliyuncs.com/dir/hello%20world/%E6%B5%8B%E8%AF%95.txt"
	if gotReal != wantReal {
		t.Fatalf("buildOSSURL real OSS mismatch:\n got: %s\nwant: %s", gotReal, wantReal)
	}

	// buildOSSURL: localhost path-style without base path -> /<bucket>/<key>.
	gotLocalBucket, err := buildOSSURL("http://127.0.0.1:9000", "mock-bucket", "obj/a b.bin", nil)
	if err != nil || gotLocalBucket != "http://127.0.0.1:9000/mock-bucket/obj/a%20b.bin" {
		t.Fatalf("buildOSSURL localhost bucket style mismatch: got %q err=%v", gotLocalBucket, err)
	}

	// buildOSSURL: localhost with explicit /oss prefix -> /oss/<key>.
	gotLocalPrefix, err := buildOSSURL("http://127.0.0.1:9000/oss", "mock-bucket", "obj/a b.bin", nil)
	if err != nil || gotLocalPrefix != "http://127.0.0.1:9000/oss/obj/a%20b.bin" {
		t.Fatalf("buildOSSURL localhost explicit prefix mismatch: got %q err=%v", gotLocalPrefix, err)
	}
}

func TestResumableMultipartUpload(t *testing.T) {
	ctx := context.Background()
	payload := []byte("PART1-DATA!!PART2-DATA!!PART3-END") // 33 bytes -> with partSize=12: 12 + 12 + 9 = 3 parts

	t.Run("ContiguousETagPrefix", func(t *testing.T) {
		got := contiguousETagPrefix([]UploadedPart{
			{PartNumber: 4, ETag: `"e4"`},
			{PartNumber: 2, ETag: `"e2"`},
			{PartNumber: 1, ETag: `"e1"`},
			{PartNumber: 0, ETag: `"bad"`},
			{PartNumber: 3, ETag: "   "},
		})
		if len(got) != 2 || got[0].PartNumber != 1 || got[0].ETag != `"e1"` || got[1].PartNumber != 2 || got[1].ETag != `"e2"` {
			t.Fatalf("contiguousETagPrefix = %+v, want parts 1..2", got)
		}
	})

	t.Run("InterruptedUploadResumesSkippingUploadedParts", func(t *testing.T) {
		srv := newTestQuarkServer(t)
		srv.partSize = 12
		client := srv.newClient()
		statePath := filepath.Join(t.TempDir(), "resume-state.json")

		run1Ctx, cancelRun1 := context.WithCancel(provider.WithUploadResumePath(ctx, statePath))
		defer cancelRun1()

		srv.mu.Lock()
		srv.partPutHook = func(_ string, partNum int) bool {
			if partNum == 2 {
				cancelRun1()
				return true
			}
			return false
		}
		srv.mu.Unlock()

		_, err := client.Put(run1Ctx, "resumable.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on interrupted upload, got %v", err)
		}

		// Resume state must exist on disk with part #1 persisted.
		saved, ok := loadUploadResumeState(statePath)
		if !ok {
			t.Fatalf("expected saved resume state at %s", statePath)
		}
		if len(saved.Parts) != 1 || saved.Parts[0].PartNumber != 1 || saved.Parts[0].ETag == "" {
			t.Fatalf("expected 1 saved part (#1), got %+v", saved.Parts)
		}
		savedUploadID := saved.UploadID

		// Clear interruption hook and record only retry PUTs.
		srv.mu.Lock()
		srv.partPutHook = nil
		srv.putAttempts = nil
		srv.mu.Unlock()

		// Retry with the same resume state path -> must skip part #1 and reuse existing session!
		entry, err := client.Put(provider.WithUploadResumePath(ctx, statePath), "resumable.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
		if err != nil {
			t.Fatalf("resumed Put failed: %v", err)
		}
		if entry.Size != int64(len(payload)) || entry.RemoteID == "" {
			t.Fatalf("unexpected resumed entry: %+v", entry)
		}

		srv.mu.Lock()
		retryAttempts := append([]string(nil), srv.putAttempts...)
		preCount := len(srv.uploadPreOrder)
		srv.mu.Unlock()

		if preCount != 1 {
			t.Fatalf("expected 1 upload/pre session reused across resume, got %d", preCount)
		}
		wantAttempts := []string{savedUploadID + "#2", savedUploadID + "#3"}
		if len(retryAttempts) != len(wantAttempts) || retryAttempts[0] != wantAttempts[0] || retryAttempts[1] != wantAttempts[1] {
			t.Fatalf("retry PUT attempts = %v, want %v (part #1 must NOT be re-sent!)", retryAttempts, wantAttempts)
		}
		if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected resume state removed after completion, stat err=%v", err)
		}

		// Verify assembled file content matches byte-for-byte.
		rc, err := client.Open(ctx, "resumable.bin", 0)
		if err != nil {
			t.Fatalf("Open resumed file failed: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, payload) {
			t.Fatalf("resumed file content mismatch: got %q want %q", got, payload)
		}
	})

	t.Run("StaleNoSuchUploadClearsStateAndRecovers", func(t *testing.T) {
		srv := newTestQuarkServer(t)
		srv.partSize = 12
		client := srv.newClient()
		statePath := filepath.Join(t.TempDir(), "stale-resume.json")

		md5Hex, sha1Hex, _, _ := ComputeMD5AndSHA1(bytes.NewReader(payload))
		if err := saveUploadResumeState(statePath, uploadResumeState{
			ParentFID:  RootFID,
			FileName:   "stale.bin",
			Size:       int64(len(payload)),
			MD5:        md5Hex,
			SHA1:       sha1Hex,
			TaskID:     "expired_task_id",
			UploadID:   "expired_upload_id",
			ObjKey:     "obj/expired/stale.bin",
			UploadURL:  srv.server.URL,
			Bucket:     "mock-bucket",
			AuthInfo:   "mock-auth-info",
			FormatType: "application/octet-stream",
			Callback:   upCallback{CallbackURL: "https://callback.invalid/oss", CallbackBody: "ok=1"},
			PartSize:   12,
			Parts:      []UploadedPart{{PartNumber: 1, ETag: `"stale-etag-1"`}},
		}); err != nil {
			t.Fatalf("saveUploadResumeState: %v", err)
		}

		entry, err := client.Put(provider.WithUploadResumePath(ctx, statePath), "stale.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
		if err != nil {
			t.Fatalf("expected automatic recovery from stale NoSuchUpload, got error: %v", err)
		}
		if entry.Size != int64(len(payload)) || entry.RemoteID == "" {
			t.Fatalf("unexpected recovered entry: %+v", entry)
		}
		if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected resume state removed after stale recovery, stat err=%v", err)
		}
		srv.mu.Lock()
		preCount := len(srv.uploadPreOrder)
		srv.mu.Unlock()
		if preCount != 1 {
			t.Fatalf("expected 1 fresh upload/pre session after stale recovery, got %d", preCount)
		}

		rc, err := client.Open(ctx, "stale.bin", 0)
		if err != nil {
			t.Fatalf("Open recovered file failed: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, payload) {
			t.Fatalf("recovered file content mismatch: got %q want %q", got, payload)
		}
	})
}

func TestQuarkAuthExpiredAndRateLimit429(t *testing.T) {
	ctx := context.Background()

	// Case A: HTTP 401 -> provider.ErrAuthExpired.
	srv401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status":401,"code":31001,"message":"not login"}`))
	}))
	defer srv401.Close()

	c401, err := NewClient(Config{BaseURL: srv401.URL, Cookie: "__puus=dead", RateLimitQPS: 100})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	if err := c401.TestConnection(ctx); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected provider.ErrAuthExpired on HTTP 401, got %v", err)
	}

	// Case B: Quark JSON code 31001 with HTTP 200 -> provider.ErrAuthExpired.
	srvBizAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":200,"code":31001,"message":"用户未登录"}`))
	}))
	defer srvBizAuth.Close()

	cBizAuth, _ := NewClient(Config{BaseURL: srvBizAuth.URL, Cookie: "__puus=dead", RateLimitQPS: 100})
	if _, err := cBizAuth.VerifyAccount(ctx); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected provider.ErrAuthExpired on business code 31001, got %v", err)
	}

	// Case C: HTTP 403 without an auth payload is a transient API/WAF failure,
	// not an expired cookie.
	srv403 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("Forbidden"))
	}))
	defer srv403.Close()

	c403, _ := NewClient(Config{BaseURL: srv403.URL, Cookie: "__puus=dead", RateLimitQPS: 100})
	err = c403.TestConnection(ctx)
	if err == nil || errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected non-auth HTTP 403 error, got %v", err)
	}
	if !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected HTTP 403 in error, got %v", err)
	}

	// Case D: Transient HTTP 429 recovers via exponential backoff.
	var attempts int32
	srv429Recover := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"status":429,"code":429,"message":"too many requests"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"nickname":"Recovered"}}`))
	}))
	defer srv429Recover.Close()

	cRecover, _ := NewClient(Config{
		BaseURL:      srv429Recover.URL,
		Cookie:       "__puus=ok",
		RateLimitQPS: 1000,
		Backoff: &BackoffConfig{
			Initial:    3 * time.Millisecond,
			Multiplier: 2,
			Max:        20 * time.Millisecond,
			MaxRetries: 3,
		},
	})
	info, err := cRecover.VerifyAccount(ctx)
	if err != nil || info.Nickname != "Recovered" || atomic.LoadInt32(&attempts) != 3 {
		t.Fatalf("expected recovery after 2x 429, got info=%+v err=%v attempts=%d", info, err, attempts)
	}

	// Case E: Persistent HTTP 429 returns provider.ErrRateLimited after exhausting retries.
	var persistentAttempts int32
	srv429Always := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&persistentAttempts, 1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv429Always.Close()

	cAlways, _ := NewClient(Config{
		BaseURL:      srv429Always.URL,
		Cookie:       "__puus=ok",
		RateLimitQPS: 1000,
		Backoff: &BackoffConfig{
			Initial:    2 * time.Millisecond,
			Multiplier: 2,
			Max:        10 * time.Millisecond,
			MaxRetries: 2,
		},
	})
	_, err = cAlways.VerifyAccount(ctx)
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected provider.ErrRateLimited, got %v", err)
	}
	if atomic.LoadInt32(&persistentAttempts) != 3 {
		t.Fatalf("expected 3 total attempts (1 initial + 2 retries), got %d", persistentAttempts)
	}

	// Business-level JSON 429 must preserve Retry-After just like an HTTP 429.
	srv429JSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		writeTestJSON(w, http.StatusOK, map[string]any{
			"status":  429,
			"code":    429,
			"message": "too many requests",
		})
	}))
	defer srv429JSON.Close()
	cJSON, _ := NewClient(Config{
		BaseURL:      srv429JSON.URL,
		Cookie:       "__puus=ok",
		RateLimitQPS: 1000,
		Backoff: &BackoffConfig{
			Initial:    time.Millisecond,
			Multiplier: 2,
			Max:        2 * time.Millisecond,
			MaxRetries: 0,
		},
	})
	_, err = cJSON.VerifyAccount(ctx)
	var jsonRateLimit *provider.RateLimitError
	if !errors.As(err, &jsonRateLimit) || jsonRateLimit.RetryAfter != 7*time.Second {
		t.Fatalf("JSON 429 lost Retry-After: err=%v", err)
	}

	// DeltaList remains unsupported.
	if _, _, _, err := cAlways.DeltaList(ctx, ""); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported from DeltaList, got %v", err)
	}
}

func TestQuarkCDN403DoesNotMarkCredentialsExpired(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/clouddrive/file/download":
			writeTestJSON(w, 200, map[string]any{
				"status": 200,
				"code":   0,
				"data": []map[string]any{{
					"fid": "fid-403", "file_name": "blocked.bin", "size": 4,
					"download_url": srv.URL + "/cdn/fid-403",
				}},
			})
		case "/cdn/fid-403":
			w.WriteHeader(http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{BaseURL: srv.URL, Cookie: "__puus=ok", RateLimitQPS: 100})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	if _, err := client.Download(context.Background(), "fid-403", 0); err == nil {
		t.Fatal("expected CDN 403 to fail the download")
	} else if errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("CDN 403 must not be reported as ErrAuthExpired: %v", err)
	} else if !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected HTTP 403 in error, got %v", err)
	}
}

func TestQuarkRetriesOnceAfterUnauthorizedCookieRotation(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if !strings.Contains(r.Header.Get("Cookie"), "__puus=fresh") {
			http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "fresh", Path: "/"})
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"status": 401, "code": 31001, "message": "not login"})
			return
		}
		writeTestJSON(w, http.StatusOK, map[string]any{
			"status": 200,
			"code":   0,
			"data":   map[string]any{"nickname": "Recovered"},
		})
	}))
	defer srv.Close()

	client, err := NewClient(Config{BaseURL: srv.URL, Cookie: "__puus=stale", RateLimitQPS: 100})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	info, err := client.VerifyAccount(context.Background())
	if err != nil {
		t.Fatalf("VerifyAccount failed after cookie rotation: %v", err)
	}
	if info.Nickname != "Recovered" || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("unexpected retry result: info=%+v calls=%d", info, calls)
	}
	if got, ok := client.Cookies().Get("__puus"); !ok || got != "fresh" {
		t.Fatalf("expected rotated __puus cookie, got %q (ok=%v)", got, ok)
	}
}

func TestPathFIDCacheLRU(t *testing.T) {
	cache := NewPathFIDCache(2)
	cache.Put("a", "fid-a")
	cache.Put("b", "fid-b")
	if fid, ok := cache.Get("/a/"); !ok || fid != "fid-a" {
		t.Fatalf("expected fid-a, got %q ok=%v", fid, ok)
	}
	cache.Put("c", "fid-c") // Evicts "b".
	if _, ok := cache.Get("b"); ok {
		t.Fatalf("expected b to be evicted")
	}
	if fid, ok := cache.Get("c"); !ok || fid != "fid-c" {
		t.Fatalf("expected fid-c")
	}
	if fid, ok := cache.Get("/"); !ok || fid != RootFID {
		t.Fatalf("expected root path to always resolve to %q", RootFID)
	}

	cache2 := NewPathFIDCache(10)
	cache2.Warm(map[string]string{
		"dir":        "f1",
		"dir/a":      "f2",
		"dir/sub/b":  "f3",
		"other/file": "f4",
	})
	cache2.DeletePrefix("dir")
	if cache2.Len() != 1 {
		t.Fatalf("expected only other/file remaining, len=%d", cache2.Len())
	}
	if fid, ok := cache2.Get("other/file"); !ok || fid != "f4" {
		t.Fatalf("other/file should survive DeletePrefix(dir)")
	}
}

func TestBatchDeleteAndMoveIfUnchanged(t *testing.T) {
	ctx := provider.WithFreshMetadata(context.Background())
	mock := newTestQuarkServer(t)
	src := mock.addDir("0", "src")
	dst := mock.addDir("0", "dst")
	for i := 0; i < 4; i++ {
		mock.addFile(src, fmt.Sprintf("f%d.txt", i), []byte(fmt.Sprintf("payload-%d", i)), 0)
	}
	client := mock.newClient()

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
	errs := client.BatchDeleteIfUnchanged(ctx, []provider.BatchDeleteRequest{
		{Path: "src/f0.txt", Expected: stale},
		{Path: "src/f1.txt", Expected: byName["f1.txt"]},
		{Path: "src/f2.txt", Expected: byName["f2.txt"]},
	})
	if !errors.Is(errs[0], provider.ErrRemoteChanged) {
		t.Fatalf("f0 err = %v, want ErrRemoteChanged", errs[0])
	}
	if errs[1] != nil || errs[2] != nil {
		t.Fatalf("unexpected batch delete errors: %v", errs)
	}
	if got := mock.deleteCalls.Load(); got != 1 {
		t.Fatalf("delete API calls = %d, want 1 for the whole batch", got)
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
	results := client.BatchMoveIfUnchanged(ctx, append(moveReqs, moveReqs[0]))
	if len(results) != 3 || !errors.Is(results[2].Err, provider.ErrRemoteChanged) {
		t.Fatalf("duplicate destination must be rejected: %+v", results)
	}
	for i, res := range results[:2] {
		if res.Err != nil {
			t.Fatalf("move %d error: %v", i, res.Err)
		}
		if res.Entry.ParentID != dst {
			t.Fatalf("move %d parent = %q, want %q", i, res.Entry.ParentID, dst)
		}
	}
	if got := mock.moveCalls.Load(); got != 1 {
		t.Fatalf("move API calls = %d, want 1 for the whole batch", got)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	for _, e := range survivors {
		if node := mock.files[e.RemoteID]; node == nil || node.ParentFID != dst {
			t.Fatalf("file %s not moved to dst", e.RemoteID)
		}
	}
}

func TestBatchMutationsRequireObservedSourcePath(t *testing.T) {
	ctx := t.Context()
	mock := newTestQuarkServer(t)
	top := mock.addDir(RootFID, "top")
	src := mock.addDir(top, "src")
	empty := mock.addDir(src, "empty")
	mock.addDir(RootFID, "dst")
	client := mock.newClient()
	const observedPath = "top/src/empty"
	expected, err := client.Stat(ctx, observedPath)
	if err != nil {
		t.Fatal(err)
	}
	reqs := []provider.BatchDeleteRequest{{Path: observedPath, Expected: expected}}

	mock.mu.Lock()
	mock.files[empty].Name = "renamed"
	mock.mu.Unlock()
	if err := client.BatchDeleteIfUnchanged(ctx, reqs)[0]; !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("delete through old name: %v", err)
	}
	mock.addDir(src, "empty")
	if err := client.BatchDeleteIfUnchanged(ctx, reqs)[0]; !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("delete through replaced path: %v", err)
	}

	mock.mu.Lock()
	mock.files[empty].Name = "other"
	mock.files[top].Name = "moved"
	mock.mu.Unlock()
	if err := client.BatchDeleteIfUnchanged(ctx, reqs)[0]; !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("delete through moved ancestor: %v", err)
	}
	move := []provider.BatchMoveRequest{{Src: observedPath, Dst: "dst/empty", Expected: expected}}
	if err := client.BatchMoveIfUnchanged(ctx, move)[0].Err; !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("move through moved ancestor: %v", err)
	}
	if mock.deleteCalls.Load() != 0 || mock.moveCalls.Load() != 0 {
		t.Fatal("stale paths reached a mutation endpoint")
	}
}
