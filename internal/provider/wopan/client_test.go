package wopan

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	testAccess  = "mock-access-token-initial"
	testRefresh = "mock-refresh-token-initial"
)

func TestWopanConfigValidation(t *testing.T) {
	if err := ValidateConfig(map[string]string{"refresh_token": testRefresh}, ""); err != nil {
		t.Fatalf("refresh token should be accepted: %v", err)
	}
	const accessToken = "令牌0123456789"
	if err := ValidateConfig(map[string]string{"access_token": accessToken}, accessToken); err != nil {
		t.Fatalf("16-byte access token should be accepted: %v", err)
	}
	if err := ValidateConfig(map[string]string{"access_token": "short"}, "short"); err == nil {
		t.Fatal("short access token unexpectedly accepted")
	}
	if err := ValidateConfig(map[string]string{"access_token": "short", "refresh_token": testRefresh}, ""); err != nil {
		t.Fatalf("saved short access token should allow refresh: %v", err)
	}
	if err := ValidateConfig(map[string]string{"refresh_token": testRefresh, "root_folder_id": "bad/id"}, ""); err == nil {
		t.Fatal("root folder ID with slash unexpectedly accepted")
	}
	if err := ValidateConfig(map[string]string{"refresh_token": testRefresh, "family_id": "family-mock"}, ""); err != nil {
		t.Fatalf("family ID should accept provider identifiers: %v", err)
	}
	config := map[string]string{"access_token": "********", "refresh_token": "  "}
	NormalizeConfig(config)
	if _, ok := config["access_token"]; ok {
		t.Fatal("masked access token was retained")
	}
	if config["root_folder_id"] != "0" {
		t.Fatalf("root folder default = %q, want 0", config["root_folder_id"])
	}
}

type mockNode struct {
	listedFile
	parent string
	data   []byte
}

type mockUpload struct {
	name   string
	parent string
	total  int
	next   int
	data   []byte
}

type wopanMock struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex

	nodes       map[string]*mockNode
	uploads     map[string]*mockUpload
	sequence    int
	access      string
	refresh     string
	rotations   int
	family      string
	failRename  string
	restoreID   string
	failUpload  bool
	upload429   int
	uploadCode  string
	lostRename  string
	staleLink   bool
	ignoreRange bool
	download429 string
	listStatus  int
	listCalls   int
	links       int
	partSizes   []int
}

func newWopanMock(t *testing.T) *wopanMock {
	t.Helper()
	m := &wopanMock{t: t, nodes: map[string]*mockNode{}, uploads: map[string]*mockUpload{}, access: testAccess, refresh: testRefresh}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *wopanMock) add(parent, name string, isDir bool, data []byte) *mockNode {
	m.sequence++
	id := strconv.Itoa(m.sequence)
	node := &mockNode{listedFile: listedFile{ID: id, FID: "fid-" + id, Name: name, Size: int64(len(data)), Type: 1, CreateTime: "20261209142300"}, parent: parent, data: data}
	if isDir {
		node.Type = 0
	}
	m.nodes[id] = node
	return node
}

func (m *wopanMock) options() provider.WopanOptions {
	return provider.WopanOptions{AccessToken: testAccess, APIBaseURL: m.srv.URL, UploadBaseURL: m.srv.URL, RateLimitQPS: 1000}
}

func (m *wopanMock) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.UserAgent() != defaultUserAgent || r.Header.Get("Origin") != webOrigin || r.Referer() != webOrigin+"/" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch r.URL.Path {
	case "/openapi/client/upload2C":
		m.serveUpload(w, r)
	case "/download":
		m.serveDownload(w, r)
	case "/wohome/dispatcher", "/api-user/dispatcher":
		m.serveDispatcher(w, r)
	default:
		m.t.Errorf("unexpected endpoint %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (m *wopanMock) serveDispatcher(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Header dispatcherHeader           `json:"header"`
		Body   map[string]json.RawMessage `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		m.t.Errorf("decode dispatcher request: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	header := request.Header
	expectedSign := fmt.Sprintf("%x", md5.Sum([]byte(fmt.Sprintf("%s%d%d%s%s", header.Key, header.ResTime, header.ReqSeq, header.Channel, header.Version))))
	if r.Method != http.MethodPost || r.URL.Path != "/"+header.Channel+"/dispatcher" || header.Sign != expectedSign {
		m.t.Errorf("invalid dispatcher envelope for %s", header.Key)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	key := clientSecret
	if header.Channel == "wohome" {
		if r.Header.Get("Accesstoken") != m.access {
			m.respond(w, "9999", nil)
			return
		}
		key = m.access[:16]
	}
	var params map[string]any
	if err := decodeData(request.Body["param"], key, &params); err != nil {
		m.t.Errorf("decrypt %s: %v", header.Key, err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if header.Key == "ClassifyRule" || header.Key == "GetZoneInfo" {
		if string(request.Body["key"]) != "true" || request.Body["secret"] != nil {
			m.t.Errorf("unexpected zone or classification request envelope")
		}
	} else if string(request.Body["secret"]) != "true" {
		m.t.Errorf("missing secret flag for %s", header.Key)
	}
	if (header.Key == "QueryAllFiles" || header.Key == "CreateDirectory" || header.Key == "RenameFileOrDirectory") && m.family != "" && (params["familyId"] != m.family || params["spaceType"] != "1") {
		m.respond(w, "404", nil)
		return
	}
	switch header.Key {
	case "AppRefreshToken":
		if params["refreshToken"] != m.refresh || params["clientSecret"] != clientSecret || string(request.Body["clientId"]) != `"1001000021"` {
			m.respond(w, "invalid_grant", nil)
			return
		}
		m.rotations++
		m.access, m.refresh = fmt.Sprintf("mock-access-token-%d", m.rotations), fmt.Sprintf("mock-refresh-token-%d", m.rotations)
		m.respond(w, "0000", map[string]any{"access_token": m.access, "refresh_token": m.refresh, "expires_in": 3600})
	case "QueryAllFiles":
		m.listCalls++
		if m.listStatus != 0 {
			status := m.listStatus
			m.listStatus = 0
			w.Header().Set("Retry-After", "8")
			w.WriteHeader(status)
			return
		}
		root := params["parentDirectoryId"].(string)
		if dir := m.nodes[root]; root != "0" && (dir == nil || dir.Type != 0) {
			m.respond(w, "404", nil)
			return
		}
		files := make([]listedFile, 0)
		for _, node := range m.nodes {
			if node.parent == root {
				files = append(files, node.listedFile)
			}
		}
		sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
		start := min(len(files), int(params["pageNum"].(float64))*pageSize)
		end := min(len(files), start+pageSize)
		m.respondEncrypted(w, key, map[string]any{"files": files[start:end]})
	case "FamilyUserCurrentEncode":
		m.respond(w, "0000", map[string]any{"defaultHomeId": 42})
	case "CreateDirectory":
		if m.family == "" && (params["familyId"] != "42" || params["spaceType"] != "0") {
			m.t.Errorf("personal CreateDirectory missing default family")
		}
		dir := m.add(params["parentDirectoryId"].(string), params["directoryName"].(string), true, nil)
		m.respond(w, "0000", map[string]string{"id": dir.ID})
	case "ClassifyRule":
		m.respond(w, "0000", map[string]any{"fileTypes": map[string]fileType{"txt": {Type: "4"}}})
	case "GetZoneInfo":
		m.respond(w, "0000", map[string]string{"url": "https://gxupload.pan.wo.cn:8443"})
	case "RenameFileOrDirectory":
		name := params["name"].(string)
		node := m.nodes[params["id"].(string)]
		if node == nil || (name == m.failRename && node.ID != m.restoreID) {
			m.respond(w, "0222", nil)
			return
		}
		for _, entry := range m.nodes {
			if entry.parent == node.parent && entry.ID != node.ID && entry.Name == name {
				m.respond(w, "0222", nil)
				return
			}
		}
		if name == m.lostRename {
			node.Name = name
			m.lostRename = ""
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		node.Name = name
		m.respond(w, "0000", nil)
	case "MoveFile", "DeleteFile":
		for _, field := range []string{"dirList", "fileList"} {
			for _, raw := range params[field].([]any) {
				id := raw.(string)
				if header.Key == "MoveFile" {
					m.nodes[id].parent = params["targetDirId"].(string)
				} else {
					delete(m.nodes, id)
				}
			}
		}
		m.respond(w, "0000", nil)
	case "GetDownloadUrlV2":
		m.links++
		fid := params["fidList"].([]any)[0].(string)
		m.respond(w, "0000", map[string]any{"list": []map[string]string{{"fid": fid, "downloadUrl": m.srv.URL + "/download?fid=" + fid}}})
	default:
		m.t.Errorf("unexpected dispatcher method %s", header.Key)
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (m *wopanMock) respondEncrypted(w http.ResponseWriter, key string, data map[string]any) {
	encoded, err := encryptParam(data, key)
	if err != nil {
		m.t.Error(err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	m.respond(w, "0000", encoded)
}

func (m *wopanMock) respond(w http.ResponseWriter, code string, data any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"STATUS": "200", "RSP": map[string]any{"RSP_CODE": code, "DATA": data}})
}

func (m *wopanMock) serveDownload(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Accesstoken") != "" || r.Header.Get("Authorization") != "" {
		m.t.Error("download received account credentials")
	}
	if m.staleLink {
		m.staleLink = false
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if m.download429 != "" {
		w.Header().Set("Retry-After", m.download429)
		m.download429 = ""
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	node := m.nodes[strings.TrimPrefix(r.URL.Query().Get("fid"), "fid-")]
	if node == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if m.ignoreRange {
		_, _ = w.Write(node.data)
		return
	}
	http.ServeContent(w, r, node.Name, time.Time{}, bytes.NewReader(node.data))
}

func (m *wopanMock) serveUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(12 << 20); err != nil {
		m.t.Errorf("parse multipart: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	defer r.MultipartForm.RemoveAll()
	if r.FormValue("accessToken") != m.access {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		m.t.Errorf("part missing file: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	defer file.Close()
	part, err := io.ReadAll(file)
	if err != nil {
		m.t.Error(err)
	}
	name, parent := r.FormValue("fileName"), r.FormValue("directoryId")
	total, _ := strconv.Atoi(r.FormValue("totalPart"))
	index, _ := strconv.Atoi(r.FormValue("partIndex"))
	size, _ := strconv.Atoi(r.FormValue("fileSize"))
	var info map[string]any
	if err := decodeData(json.RawMessage(strconv.Quote(r.FormValue("fileInfo"))), m.access[:16], &info); err != nil {
		m.t.Errorf("decrypt fileInfo: %v", err)
	}
	if name != header.Filename || info["fileName"] != name || info["directoryId"] != parent || info["fileSize"] != float64(size) || r.FormValue("channel") != "wocloud" {
		m.t.Errorf("inconsistent upload metadata")
	}
	if m.family != "" && (info["familyId"] != m.family || info["spaceType"] != "1") {
		m.t.Error("missing family in upload request")
	}
	expectedLength := uploadPartSize
	if index == total {
		expectedLength = size - (total-1)*uploadPartSize
	}
	if r.FormValue("partSize") != strconv.Itoa(len(part)) || len(part) != expectedLength || total != max(size/uploadPartSize, 1) {
		m.t.Errorf("bad part %d/%d, length %d", index, total, len(part))
	}
	m.partSizes = append(m.partSizes, len(part))
	if m.upload429 == index {
		m.upload429 = 0
		w.Header().Set("Retry-After", "8")
		if m.uploadCode != "" {
			_ = json.NewEncoder(w).Encode(map[string]string{"code": m.uploadCode})
		} else {
			w.WriteHeader(http.StatusTooManyRequests)
		}
		return
	}
	if m.failUpload && index == total {
		m.failUpload = false
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	unique := r.FormValue("uniqueId")
	session := m.uploads[unique]
	if session == nil {
		session = &mockUpload{name: name, parent: parent, total: total, next: 1}
		m.uploads[unique] = session
	}
	if session.name != name || session.parent != parent || session.total != total || session.next != index {
		m.t.Errorf("part %d did not reuse its correct upload session", index)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	session.next++
	session.data = append(session.data, part...)
	var fid string
	if index == total {
		if len(session.data) != size {
			m.t.Errorf("received %d bytes, want %d", len(session.data), size)
		}
		fid = m.add(parent, name, false, session.data).FID
		delete(m.uploads, unique)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"code": "0000", "data": map[string]string{"fid": fid}})
}

func TestWopanRefreshSharedAcrossFactoryClients(t *testing.T) {
	m := newWopanMock(t)
	ctx := context.Background()
	var updates []map[string]string
	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, func(id string, rev int64, expected, changes map[string]string) error {
		if id != "wopan-auth" || rev != 1 || (len(updates) == 0 && expected["refresh_token"] != testRefresh) ||
			(len(updates) == 1 && expected["refresh_token"] != updates[0]["refresh_token"]) {
			t.Errorf("unexpected credential persistence precondition")
		}
		updates = append(updates, changes)
		return nil
	})
	factory.SetWopanOpener(func(_ context.Context, opts provider.WopanOptions) (provider.Backend, error) { return NewClient(opts) })
	spec := provider.RemoteSpec{ID: "wopan-auth", Revision: 1, Driver: provider.DriverWopan, RateLimitQPS: 1000, Config: map[string]string{
		"refresh_token": testRefresh, "api_base_url": m.srv.URL,
	}}
	first, err := factory.Open(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	spec.CryptEnabled = true
	spec.CryptConfig = map[string]string{"password": "mock-encryption-password"}
	second, err := factory.Open(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	for _, backend := range []provider.Backend{first, second} {
		if err := backend.TestConnection(provider.WithoutWopanRefresh(ctx)); !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("read-only proxy check: %v", err)
		}
	}
	for cycle := 1; cycle <= 2; cycle++ {
		if cycle == 2 {
			m.mu.Lock()
			m.access = "server-expired-old-token"
			m.mu.Unlock()
			if err := second.TestConnection(provider.WithoutWopanRefresh(ctx)); !errors.Is(err, provider.ErrAuthExpired) {
				t.Fatalf("read-only proxy check of rejected access token: %v", err)
			}
		}
		var wg sync.WaitGroup
		for _, backend := range []provider.Backend{first, second} {
			wg.Go(func() {
				if err := backend.TestConnection(ctx); err != nil {
					t.Errorf("check connection %d: %v", cycle, err)
				}
			})
		}
		wg.Wait()
		m.mu.Lock()
		rotations, refresh, access := m.rotations, m.refresh, m.access
		m.mu.Unlock()
		if rotations != cycle || len(updates) != cycle || updates[cycle-1]["refresh_token"] != refresh || updates[cycle-1]["access_token"] != access || updates[0]["token_expires_at"] == "" {
			t.Fatalf("cycle %d: rotations=%d writes=%d", cycle, rotations, len(updates))
		}
	}
}

func TestWopanConnectionChecksFamilyRoot(t *testing.T) {
	m := newWopanMock(t)
	m.mu.Lock()
	m.family = "family-fixture"
	dir := m.add("0", "家人共享", true, nil)
	file := m.add(dir.ID, "记录.txt", false, []byte("test"))
	m.mu.Unlock()
	opts := m.options()
	opts.RootFolderID, opts.FamilyID = dir.ID, "family-fixture"
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.TestConnection(t.Context()); err != nil {
		t.Fatal(err)
	}
	entries, err := c.List(t.Context(), "")
	if err != nil || len(entries) != 1 || entries[0].RemoteID != file.ID {
		t.Fatalf("family root listing: %+v, %v", entries, err)
	}
	opts.RootFolderID = file.ID
	c, err = NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.TestConnection(t.Context()); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("file ID accepted as root: %v", err)
	}
	opts.RootFolderID, opts.FamilyID = dir.ID, "other-family"
	c, err = NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.TestConnection(t.Context()); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("unavailable family accepted: %v", err)
	}
}

func TestWopanPaginatedListingAndRangeDownload(t *testing.T) {
	m := newWopanMock(t)
	m.mu.Lock()
	for i := 0; i < pageSize; i++ {
		m.add("0", fmt.Sprintf("dir-%03d", i), true, nil)
	}
	m.add("0", "文件.txt", false, []byte("0123456789"))
	m.listStatus = http.StatusBadGateway
	m.staleLink = true
	m.mu.Unlock()
	c, err := NewClient(m.options())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	entries, err := c.List(ctx, "")
	m.mu.Lock()
	listCalls := m.listCalls
	m.mu.Unlock()
	if err != nil || len(entries) != pageSize+1 || listCalls != 3 {
		t.Fatalf("list entries=%d calls=%d err=%v", len(entries), listCalls, err)
	}
	entry, err := c.Stat(ctx, "文件.txt")
	if err != nil || entry.Name != "文件.txt" || entry.ParentID != "0" || entry.ModTime.UTC().Hour() != 6 || entry.Size != 10 {
		t.Fatalf("stat: %+v, %v", entry, err)
	}
	for _, ignoreRange := range []bool{false, true} {
		m.mu.Lock()
		m.ignoreRange = ignoreRange
		m.mu.Unlock()
		body, err := c.Open(ctx, "文件.txt", 6)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(body)
		_ = body.Close()
		if err != nil || string(data) != "6789" {
			t.Fatalf("read range: %q, %v", data, err)
		}
	}
	m.mu.Lock()
	links := m.links
	m.mu.Unlock()
	if links != 3 {
		t.Fatalf("requested %d signed links, want 3", links)
	}
}

func TestWopanHTTP403AndRateLimit(t *testing.T) {
	m := newWopanMock(t)
	opts := m.options()
	opts.UserAgent = "unsupported-ua"
	opts.RefreshToken = testRefresh
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	err = c.TestConnection(context.Background())
	m.mu.Lock()
	rotations := m.rotations
	m.listStatus = http.StatusTooManyRequests
	m.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "User-Agent") || errors.Is(err, provider.ErrAuthExpired) || rotations != 0 {
		t.Fatalf("invalid UA produced %v and %d refreshes", err, rotations)
	}
	c, err = NewClient(m.options())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var rateLimit *provider.RateLimitError
	if err := c.TestConnection(context.Background()); !errors.As(err, &rateLimit) || rateLimit.RetryAfter != 8*time.Second || c.Pacer().CooldownRemaining() <= 0 {
		t.Fatalf("rate-limit response: %v", err)
	}
}

func TestWopanDispatcherBody429(t *testing.T) {
	for _, response := range []string{`{"STATUS":"429"}`, `{"STATUS":"200","RSP":{"RSP_CODE":"429"}}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "8")
			_, _ = io.WriteString(w, response)
		}))
		c, err := NewClient(provider.WopanOptions{APIBaseURL: srv.URL, AccessToken: testAccess, RateLimitQPS: 1000})
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}
		err = c.TestConnection(t.Context())
		_ = c.Close()
		srv.Close()
		var limited *provider.RateLimitError
		if !errors.As(err, &limited) || limited.RetryAfter != 8*time.Second || c.Pacer().ConsecutiveRateLimits() != 1 {
			t.Fatalf("response %s: %v", response, err)
		}
	}
}

func TestWopanTransfer429(t *testing.T) {
	t.Run("download", func(t *testing.T) {
		m := newWopanMock(t)
		m.mu.Lock()
		m.add("0", "文件.txt", false, []byte("0123456789"))
		m.download429 = time.Now().Add(8 * time.Second).UTC().Format(http.TimeFormat)
		m.mu.Unlock()
		c, err := NewClient(m.options())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		body, err := c.Open(t.Context(), "文件.txt", 6)
		if body != nil {
			_ = body.Close()
		}
		var limited *provider.RateLimitError
		if !errors.As(err, &limited) || limited.RetryAfter < 6*time.Second || c.Pacer().ConsecutiveRateLimits() != 1 {
			t.Fatalf("download 429: %v", err)
		}
		m.mu.Lock()
		links, rotations := m.links, m.rotations
		m.mu.Unlock()
		if links != 1 || rotations != 0 {
			t.Fatalf("download requested %d links and %d rotations", links, rotations)
		}
	})
	t.Run("upload", func(t *testing.T) {
		for _, code := range []string{"", "429"} {
			m := newWopanMock(t)
			m.mu.Lock()
			m.upload429, m.uploadCode = 2, code
			m.mu.Unlock()
			c, err := NewClient(m.options())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			payload := bytes.Repeat([]byte{'x'}, 2*uploadPartSize)
			_, err = c.Put(t.Context(), "文件.txt", bytes.NewReader(payload), int64(len(payload)), time.Time{})
			var limited *provider.RateLimitError
			if !errors.As(err, &limited) || limited.RetryAfter != 8*time.Second || c.Pacer().ConsecutiveRateLimits() != 1 {
				t.Fatalf("upload 429 (%q): %v", code, err)
			}
			m.mu.Lock()
			parts, nodes, listCalls := len(m.partSizes), len(m.nodes), m.listCalls
			m.mu.Unlock()
			if parts != 2 || nodes != 0 || listCalls != 1 {
				t.Fatalf("rejected upload: %d part requests, %d published entries, %d list checks", parts, nodes, listCalls)
			}
		}
	})
}

func TestWopanFactorySharesRequestPacer(t *testing.T) {
	m := newWopanMock(t)
	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	var pacers []*provider.AdaptivePacer
	factory.SetWopanOpener(func(_ context.Context, opts provider.WopanOptions) (provider.Backend, error) {
		pacers = append(pacers, opts.Pacer)
		return NewClient(opts)
	})
	spec := provider.RemoteSpec{ID: "wopan-request-pacing", Driver: provider.DriverWopan, RateLimitQPS: 0.2, Config: map[string]string{
		"access_token": testAccess, "api_base_url": m.srv.URL,
	}}
	direct, err := factory.Open(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = direct.Close() })
	spec.CryptEnabled = true
	spec.CryptConfig = map[string]string{"password": "mock-encryption-password"}
	crypt, err := factory.Open(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = crypt.Close() })
	pacer := factory.PacerFor(spec.ID)
	if len(pacers) != 2 || pacer == nil || pacers[0] != pacer || pacers[1] != pacer {
		t.Fatalf("expected the same native request pacer for direct and crypt: %v", pacers)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := crypt.TestConnection(ctx); err != nil {
		t.Fatalf("one crypt HTTP request should fit the initial request budget: %v", err)
	}
	shortCtx, shortCancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer shortCancel()
	if err := direct.TestConnection(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("direct request should share the depleted budget: %v", err)
	}
	pacer.UpdateBaseQPS(1000)
	m.mu.Lock()
	m.listStatus = http.StatusTooManyRequests
	m.mu.Unlock()
	var limited *provider.RateLimitError
	err = crypt.TestConnection(t.Context())
	if !errors.As(err, &limited) || limited.RetryAfter != 8*time.Second || pacer.ConsecutiveRateLimits() != 1 {
		t.Fatalf("crypt 429 was not recorded exactly once: %v, count=%d", err, pacer.ConsecutiveRateLimits())
	}
	if err = pacer.RecordRateLimit(err); pacer.ConsecutiveRateLimits() != 1 {
		t.Fatalf("outer rate-limit feedback counted the same request again: %v", err)
	}
	err = direct.TestConnection(t.Context())
	if !errors.Is(err, provider.ErrRateLimited) || provider.RateLimitRetryAfter(err) <= provider.MaxInlineRetryAfter {
		t.Fatalf("direct request should return the crypt request cooldown: %v", err)
	}
	if err = pacer.RecordRateLimit(err); pacer.ConsecutiveRateLimits() != 1 {
		t.Fatalf("checking the active cooldown counted a new rate limit: %v", err)
	}
	m.mu.Lock()
	listCalls := m.listCalls
	m.mu.Unlock()
	if listCalls != 2 {
		t.Fatalf("HTTP list requests = %d, want 2", listCalls)
	}
}

func TestWopanMultipartOverwriteAndRollback(t *testing.T) {
	m := newWopanMock(t)
	m.mu.Lock()
	m.family = "family-mock"
	dir := m.add("0", "docs", true, nil)
	old := m.add(dir.ID, "报告.txt", false, []byte("original"))
	m.failUpload = true
	m.lostRename = "报告.txt"
	m.mu.Unlock()
	opts := m.options()
	opts.FamilyID = m.family
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	payload := append(bytes.Repeat([]byte{'x'}, 2*uploadPartSize), 'e', 'n', 'd')
	entry, err := c.Put(ctx, "docs/报告.txt", bytes.NewReader(payload), int64(len(payload)), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	partSizes := append([]int(nil), m.partSizes...)
	node := m.nodes[entry.RemoteID]
	replaced := m.nodes[old.ID] == nil && node != nil && bytes.Equal(node.data, payload)
	m.failRename, m.restoreID = entry.Name, entry.RemoteID
	m.mu.Unlock()
	if len(partSizes) != 3 || partSizes[0] != uploadPartSize || partSizes[1] != uploadPartSize+3 || partSizes[2] != uploadPartSize+3 {
		t.Fatalf("part lengths = %v", partSizes)
	}
	if !replaced || entry.Name != "报告.txt" || entry.ParentID != dir.ID {
		t.Fatalf("replacement incomplete: %+v", entry)
	}
	if _, err := c.Put(ctx, "docs/报告.txt", strings.NewReader("next"), 4, time.Time{}); err == nil || errors.Is(err, provider.ErrRecoveryRequired) {
		t.Fatalf("expected a rolled-back publication error, got %v", err)
	}
	entries, err := c.List(ctx, "docs")
	if err != nil || len(entries) != 1 || entries[0].RemoteID != entry.RemoteID || entries[0].Name != entry.Name {
		t.Fatalf("original not restored: %+v, %v", entries, err)
	}
}

func TestWopanEmptyUploadAndSizeValidation(t *testing.T) {
	m := newWopanMock(t)
	c, err := NewClient(m.options())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	if entry, err := c.Put(ctx, "empty.txt", strings.NewReader(""), 0, time.Time{}); err != nil || entry.Size != 0 {
		t.Fatalf("empty upload: %+v, %v", entry, err)
	}
	if _, err := c.Put(ctx, "short.txt", strings.NewReader("ab"), 3, time.Time{}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short source: %v", err)
	}
	if _, err := c.Put(ctx, "long.txt", strings.NewReader("abc"), 2, time.Time{}); err == nil {
		t.Fatal("upload accepted extra bytes")
	}
	entries, err := c.List(ctx, "")
	if err != nil || len(entries) != 1 || entries[0].Name != "empty.txt" {
		t.Fatalf("unexpected files after rejected uploads: %+v, %v", entries, err)
	}
}

func TestWopanFactoryCryptAndMove(t *testing.T) {
	for _, cryptEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("crypt=%t", cryptEnabled), func(t *testing.T) {
			m := newWopanMock(t)
			factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
			factory.SetWopanOpener(func(_ context.Context, opts provider.WopanOptions) (provider.Backend, error) { return NewClient(opts) })
			ctx := context.Background()
			backend, err := factory.Open(ctx, provider.RemoteSpec{
				ID: "wopan-crypt", Driver: provider.DriverWopan, RemoteRoot: "/scoped", RateLimitQPS: 1000,
				CryptEnabled: cryptEnabled, CryptConfig: map[string]string{"password": "mock-encryption-password"},
				Config: map[string]string{"access_token": testAccess, "api_base_url": m.srv.URL, "upload_base_url": m.srv.URL},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			if _, err := backend.Mkdir(ctx, "left/subdir"); err != nil {
				t.Fatal(err)
			}
			const payload = "WoPan crypt round trip and offset"
			put, err := backend.Put(ctx, "left/plain.txt", strings.NewReader(payload), int64(len(payload)), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if err := backend.Move(ctx, "left/plain.txt", "right/renamed.txt"); err != nil {
				t.Fatal(err)
			}
			if err := backend.Move(ctx, "left/subdir", "right/newdir"); err != nil {
				t.Fatal(err)
			}
			entry, err := backend.Stat(ctx, "right/renamed.txt")
			if err != nil || entry.RemoteID != put.RemoteID || entry.RelPath != "right/renamed.txt" {
				t.Fatalf("stat moved entry: %+v, %v", entry, err)
			}
			body, err := backend.Open(ctx, "right/renamed.txt", 6)
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(body)
			_ = body.Close()
			if err != nil || string(data) != payload[6:] {
				t.Fatalf("read moved file: %q, %v", data, err)
			}
			if err := provider.DeleteIfUnchanged(ctx, backend, "right/renamed.txt", entry); err != nil {
				t.Fatal(err)
			}
			if _, err := backend.Stat(ctx, "right/renamed.txt"); !errors.Is(err, provider.ErrNotFound) {
				t.Fatalf("stat deleted file: %v", err)
			}
			m.mu.Lock()
			for _, node := range m.nodes {
				if node.parent == "0" && node.Name == "scoped" {
					m.add(node.ID, recoveryPrefix+"interrupted", false, []byte("backup"))
					break
				}
			}
			m.mu.Unlock()
			if _, err := backend.List(provider.WithDirectorySnapshot(ctx), ""); !errors.Is(err, provider.ErrRecoveryRequired) {
				t.Fatalf("sync did not stop for an interrupted publication: %v", err)
			}
		})
	}
}
