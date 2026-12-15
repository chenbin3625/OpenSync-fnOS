package wps

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type mockFile struct {
	ID         int64
	GroupID    int64
	ParentID   int64
	Name       string
	IsDir      bool
	Data       []byte
	Mtime      int64
	DownloadOK bool
}

type mockWPS struct {
	t                 *testing.T
	mu                sync.Mutex
	company           bool
	rotate            bool
	ignoreRange       bool
	list429           int
	groups            []Group
	files             []mockFile
	nextID            int64
	uploads           map[string][]byte
	create            map[string]string
	uploadUA          string
	uploadCK          string
	uploadMethod      string
	formData          map[string]string
	duplicateMoveOnce bool
	uploadStatus      int // when non-zero, uploads fail with this status before reading the body
}

func newMockWPS(t *testing.T) (*mockWPS, *httptest.Server) {
	t.Helper()
	mock := &mockWPS{
		t:       t,
		groups:  []Group{{ID: 10, Name: "我的云文档"}},
		nextID:  100,
		uploads: make(map[string][]byte),
	}
	server := httptest.NewServer(mock)
	t.Cleanup(server.Close)
	return mock, server
}

func (m *mockWPS) addFile(groupID, parentID int64, name string, isDir bool, data []byte) mockFile {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	file := mockFile{
		ID: m.nextID, GroupID: groupID, ParentID: parentID, Name: name,
		IsDir: isDir, Data: append([]byte(nil), data...), Mtime: time.Now().Unix(), DownloadOK: true,
	}
	m.files = append(m.files, file)
	return file
}

func (m *mockWPS) findByName(groupID, parentID int64, name string) (mockFile, bool) {
	for _, file := range m.files {
		if file.GroupID == groupID && file.ParentID == parentID && file.Name == name {
			return file, true
		}
	}
	return mockFile{}, false
}

func (m *mockWPS) findID(id int64) (int, mockFile, bool) {
	for index, file := range m.files {
		if file.ID == id {
			return index, file, true
		}
	}
	return 0, mockFile{}, false
}

func (m *mockWPS) deleteRecursive(id int64) {
	index, file, ok := m.findID(id)
	if !ok {
		return
	}
	if file.IsDir {
		var children []int64
		for _, candidate := range m.files {
			if candidate.GroupID == file.GroupID && candidate.ParentID == file.ID {
				children = append(children, candidate.ID)
			}
		}
		for _, child := range children {
			m.deleteRecursive(child)
		}
		if idx, _, found := m.findID(id); found {
			m.files = append(m.files[:idx], m.files[idx+1:]...)
		}
		return
	}
	m.files = append(m.files[:index], m.files[index+1:]...)
}

func (m *mockWPS) cookieOK(cookie string) bool {
	return strings.Contains(cookie, "wps_sid=good") || strings.Contains(cookie, "wps_sid=rotated")
}

func (m *mockWPS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	path := r.URL.Path
	lower := strings.ToLower(path)
	if strings.HasPrefix(lower, "/dl/") || strings.HasPrefix(lower, "/upload/") {
		m.serveData(w, r, path)
		return
	}
	if !m.cookieOK(r.Header.Get("Cookie")) {
		writeMockJSON(w, http.StatusUnauthorized, map[string]any{"result": "not_login", "msg": "login required"})
		return
	}
	if path == "/api/v3/islogin" {
		if m.rotate {
			http.SetCookie(w, &http.Cookie{Name: "wps_sid", Value: "rotated", Path: "/"})
		}
		mode := "personal"
		companyID := int64(0)
		if m.company {
			mode = "company"
			companyID = 77
		}
		writeMockJSON(w, http.StatusOK, map[string]any{
			"result": "ok", "account_num": 1, "companyid": companyID,
			"current_companyid": companyID, "is_company_account": m.company,
			"is_plus": true, "loginmode": mode, "userid": 9,
		})
		return
	}
	if path == "/3rd/plus/groups/v1/companies/77/users/self/groups/private" {
		writeMockJSON(w, http.StatusOK, map[string]any{"groups": []map[string]any{
			{"group_id": 10, "company_id": 77, "name": "企业云盘", "type": "private"},
		}})
		return
	}
	if path == "/api/v3/groups" {
		if m.company {
			groups := make([]map[string]any, 0, len(m.groups))
			for _, group := range m.groups {
				groups = append(groups, map[string]any{"group_id": group.ID, "name": group.Name})
			}
			writeMockJSON(w, http.StatusOK, map[string]any{"result": "ok", "groups": groups})
			return
		}
		groups := make([]map[string]any, 0, len(m.groups))
		for _, group := range m.groups {
			groups = append(groups, map[string]any{"id": group.ID, "name": group.Name})
		}
		writeMockJSON(w, http.StatusOK, map[string]any{"result": "ok", "groups": groups})
		return
	}
	if strings.HasPrefix(path, "/3rd/drive/") {
		path = strings.TrimPrefix(path, "/3rd/drive")
	}
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) >= 2 && segments[0] == "api" && segments[1] == "v5" {
		m.serveV5(w, r, segments)
		return
	}
	if len(segments) >= 2 && segments[0] == "api" && segments[1] == "v3" {
		m.serveV3(w, r, segments)
		return
	}
	writeMockJSON(w, http.StatusNotFound, map[string]any{"result": "not_found", "msg": path})
}

func (m *mockWPS) serveV5(w http.ResponseWriter, r *http.Request, segments []string) {
	switch {
	case len(segments) == 5 && segments[2] == "groups" && segments[4] == "files":
		groupID, _ := strconv.ParseInt(segments[3], 10, 64)
		if m.list429 > 0 {
			m.list429--
			writeMockJSON(w, http.StatusTooManyRequests, map[string]any{"result": "rate_limited", "msg": "slow down"})
			return
		}
		parentID, _ := strconv.ParseInt(r.URL.Query().Get("parentid"), 10, 64)
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		var matches []mockFile
		for _, file := range m.files {
			if file.GroupID == groupID && file.ParentID == parentID {
				matches = append(matches, file)
			}
		}
		const pageSize = 2
		end := min(offset+pageSize, len(matches))
		if offset > len(matches) {
			offset = len(matches)
			end = offset
		}
		files := make([]map[string]any, 0, end-offset)
		for _, file := range matches[offset:end] {
			kind := "file"
			if file.IsDir {
				kind = "folder"
			}
			download := 1
			if !file.DownloadOK {
				download = 0
			}
			files = append(files, map[string]any{
				"groupid": file.GroupID, "parentid": file.ParentID, "fname": file.Name,
				"fsize": len(file.Data), "ftype": kind, "ctime": file.Mtime, "mtime": file.Mtime,
				"id": file.ID, "file_perms_acl": map[string]any{"download": download},
			})
		}
		next := -1
		if end < len(matches) {
			next = end
		}
		writeMockJSON(w, http.StatusOK, map[string]any{"result": "ok", "files": files, "next_offset": next})
	case len(segments) == 4 && segments[2] == "files" && segments[3] == "folder":
		var body struct {
			GroupID  int64  `json:"groupid"`
			Name     string `json:"name"`
			ParentID int64  `json:"parentid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeMockJSON(w, http.StatusBadRequest, map[string]any{"result": "invalid_param", "msg": err.Error()})
			return
		}
		if strings.HasPrefix(body.Name, ".") {
			writeMockJSON(w, http.StatusBadRequest, map[string]any{"result": "invalid_name", "msg": "hidden names are rejected"})
			return
		}
		m.nextID++
		m.files = append(m.files, mockFile{
			ID: m.nextID, GroupID: body.GroupID, ParentID: body.ParentID, Name: body.Name,
			IsDir: true, Mtime: time.Now().Unix(),
		})
		writeMockJSON(w, http.StatusOK, map[string]any{"result": "ok"})
	case len(segments) == 5 && segments[2] == "files" && segments[3] == "upload" && segments[4] == "create_update":
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeMockJSON(w, http.StatusBadRequest, map[string]any{"result": "invalid_param", "msg": err.Error()})
			return
		}
		if strings.HasPrefix(body["name"], ".") {
			writeMockJSON(w, http.StatusBadRequest, map[string]any{"result": "invalid_name", "msg": "hidden names are rejected"})
			return
		}
		name := body["name"]
		if name == "" {
			writeMockJSON(w, http.StatusBadRequest, map[string]any{"result": "invalid_param", "msg": "empty name"})
			return
		}
		m.create = body
		method := m.uploadMethod
		if method == "" {
			method = "PUT"
		}
		formData := m.formData
		if formData == nil {
			formData = map[string]string{}
		}
		writeMockJSON(w, http.StatusOK, map[string]any{
			"result": "ok", "method": method,
			"url":   mockBaseURL(r) + "/upload/" + url.PathEscape(name),
			"store": "ks3",
			"request": map[string]any{
				"headers":  map[string]string{"X-Upload-Token": "mock"},
				"formData": formData,
			},
			"response": map[string]any{
				"expect_code": []int{200, 201},
				"args_etag":   "header.ETag",
				"args_key":    "",
			},
		})
	case len(segments) == 4 && segments[2] == "files" && segments[3] == "file":
		var body struct {
			ETag     string `json:"etag"`
			GroupID  int64  `json:"groupid"`
			Key      string `json:"key"`
			Name     string `json:"name"`
			ParentID int64  `json:"parentid"`
			SHA1     string `json:"sha1"`
			Size     int64  `json:"size"`
			Store    string `json:"store"`
			StoreKey string `json:"storekey"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ETag == "" {
			writeMockJSON(w, http.StatusBadRequest, map[string]any{"result": "invalid_param", "msg": "missing etag"})
			return
		}
		data := append([]byte(nil), m.uploads[body.Name]...)
		if int64(len(data)) != body.Size {
			writeMockJSON(w, http.StatusBadRequest, map[string]any{"result": "size_mismatch", "msg": "upload size mismatch"})
			return
		}
		m.nextID++
		if existing, ok := m.findByName(body.GroupID, body.ParentID, body.Name); ok {
			idx, _, _ := m.findID(existing.ID)
			m.files[idx].Data = data
			m.files[idx].Mtime = time.Now().Unix()
		} else {
			m.files = append(m.files, mockFile{
				ID: m.nextID, GroupID: body.GroupID, ParentID: body.ParentID, Name: body.Name,
				Data: data, Mtime: time.Now().Unix(), DownloadOK: true,
			})
		}
		writeMockJSON(w, http.StatusOK, map[string]any{"result": "ok"})
	case len(segments) == 7 && segments[2] == "groups" && segments[4] == "files" && segments[6] == "download":
		fileID, _ := strconv.ParseInt(segments[5], 10, 64)
		if _, _, ok := m.findID(fileID); !ok {
			writeMockJSON(w, http.StatusNotFound, map[string]any{"result": "file_not_exist", "msg": "missing"})
			return
		}
		writeMockJSON(w, http.StatusOK, map[string]any{"result": "ok", "url": mockBaseURL(r) + "/dl/" + strconv.FormatInt(fileID, 10)})
	default:
		writeMockJSON(w, http.StatusNotFound, map[string]any{"result": "not_found", "msg": "v5"})
	}
}

func (m *mockWPS) serveV3(w http.ResponseWriter, r *http.Request, segments []string) {
	switch {
	case len(segments) == 6 && segments[2] == "groups" && segments[4] == "files":
		if r.Method != http.MethodPut {
			writeMockJSON(w, http.StatusMethodNotAllowed, map[string]any{"result": "invalid_method"})
			return
		}
		fileID, _ := strconv.ParseInt(segments[5], 10, 64)
		var body struct {
			Name string `json:"fname"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeMockJSON(w, http.StatusBadRequest, map[string]any{"result": "invalid_param", "msg": err.Error()})
			return
		}
		if strings.HasPrefix(body.Name, ".") {
			writeMockJSON(w, http.StatusBadRequest, map[string]any{"result": "invalid_name", "msg": "hidden names are rejected"})
			return
		}
		index, _, ok := m.findID(fileID)
		if !ok {
			writeMockJSON(w, http.StatusNotFound, map[string]any{"result": "file_not_exist"})
			return
		}
		m.files[index].Name = body.Name
		writeMockJSON(w, http.StatusOK, map[string]any{"result": "ok"})
	case len(segments) == 7 && segments[2] == "groups" && segments[4] == "files" && segments[5] == "batch":
		var body struct {
			FileIDs        []int64 `json:"fileids"`
			GroupID        int64   `json:"groupid"`
			TargetGroupID  int64   `json:"target_groupid"`
			TargetParentID int64   `json:"target_parentid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeMockJSON(w, http.StatusBadRequest, map[string]any{"result": "invalid_param", "msg": err.Error()})
			return
		}
		switch segments[6] {
		case "move":
			if m.duplicateMoveOnce {
				m.duplicateMoveOnce = false
				writeMockJSON(w, http.StatusForbidden, map[string]any{"result": "fileTaskDuplicated", "msg": "duplicate task"})
				return
			}
			for _, id := range body.FileIDs {
				index, _, ok := m.findID(id)
				if !ok {
					writeMockJSON(w, http.StatusNotFound, map[string]any{"result": "file_not_exist"})
					return
				}
				m.files[index].GroupID = body.TargetGroupID
				m.files[index].ParentID = body.TargetParentID
			}
		case "copy":
			for _, id := range body.FileIDs {
				index, file, ok := m.findID(id)
				if !ok {
					writeMockJSON(w, http.StatusNotFound, map[string]any{"result": "file_not_exist"})
					return
				}
				_ = index
				copied := file
				m.nextID++
				copied.ID = m.nextID
				copied.GroupID = body.TargetGroupID
				copied.ParentID = body.TargetParentID
				m.files = append(m.files, copied)
			}
		case "delete":
			for _, id := range body.FileIDs {
				m.deleteRecursive(id)
			}
		default:
			writeMockJSON(w, http.StatusNotFound, map[string]any{"result": "not_found"})
			return
		}
		writeMockJSON(w, http.StatusOK, map[string]any{"result": "ok"})
	default:
		writeMockJSON(w, http.StatusNotFound, map[string]any{"result": "not_found", "msg": "v3"})
	}
}

func (m *mockWPS) serveData(w http.ResponseWriter, r *http.Request, path string) {
	if strings.HasPrefix(path, "/upload/") {
		if m.uploadStatus != 0 {
			w.Header().Set("Connection", "close")
			w.WriteHeader(m.uploadStatus)
			return
		}
		m.uploadCK = r.Header.Get("Cookie")
		m.uploadUA = r.Header.Get("User-Agent")
		name, _ := url.PathUnescape(strings.TrimPrefix(path, "/upload/"))
		contentType := r.Header.Get("Content-Type")
		if strings.HasPrefix(contentType, "multipart/form-data") {
			mediaType, params, err := mime.ParseMediaType(contentType)
			if err != nil || mediaType != "multipart/form-data" {
				http.Error(w, "bad multipart", http.StatusBadRequest)
				return
			}
			reader := multipart.NewReader(r.Body, params["boundary"])
			found := false
			for {
				part, err := reader.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if part.FileName() == "" {
					continue
				}
				name = part.FileName()
				data, _ := io.ReadAll(part)
				m.uploads[name] = data
				found = true
				break
			}
			if !found {
				http.Error(w, "missing multipart file", http.StatusBadRequest)
				return
			}
		} else {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			m.uploads[name] = data
		}
		w.Header().Set("ETag", `"etag-`+name+`"`)
		writeMockJSON(w, http.StatusOK, map[string]any{"sha1": ""})
		return
	}
	fileID, _ := strconv.ParseInt(strings.TrimPrefix(path, "/dl/"), 10, 64)
	_, file, ok := m.findID(fileID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	data := file.Data
	rangeHeader := r.Header.Get("Range")
	if rangeHeader != "" && !m.ignoreRange {
		var start int
		if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-", &start); err == nil {
			if start > len(data) {
				start = len(data)
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, max(start, len(data)-1), len(data)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[start:])
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func mockBaseURL(r *http.Request) string {
	return "http://" + r.Host
}

func writeMockJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func newTestClient(t *testing.T, endpoint, mode, cookie string) *Client {
	t.Helper()
	client, err := NewClient(provider.WPSOptions{
		Cookie:          cookie,
		Mode:            mode,
		LoginBaseURL:    endpoint,
		PersonalBaseURL: endpoint,
		BusinessBaseURL: endpoint,
		RateLimitQPS:    1000,
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestWPSValidateConfig(t *testing.T) {
	for _, cookie := range []string{"", "********", "csrf=token", "other_wps_sid=good", "wps_sid=", `wps_sid=" "`, "wps_sid=********"} {
		if err := ValidateConfig(map[string]string{"cookie": cookie}); !errors.Is(err, provider.ErrAuthExpired) {
			t.Errorf("invalid Cookie %q: %v", cookie, err)
		}
	}
	for _, cookie := range []string{"good", "wps_sid=good; csrf=token", "Cookie: wps_sid=good", `curl -H "Cookie: wps_sid=good"`} {
		if err := ValidateConfig(map[string]string{"cookie": cookie, "mode": "personal"}); err != nil {
			t.Errorf("valid Cookie %q: %v", cookie, err)
		}
	}
	if err := ValidateConfig(map[string]string{"cookie": "wps_sid=good", "mode": "unsupported"}); err == nil {
		t.Fatal("invalid mode accepted")
	}
	if mode, err := NormalizeMode("enterprise"); err != nil || mode != ModeBusiness {
		t.Fatalf("enterprise alias: %q %v", mode, err)
	}
}

func TestWPSDeleteResponse(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		success    bool
	}{
		{name: "HTML login", body: "\ufeff  <html><title>Sign in</title></html>", status: http.StatusOK},
		{name: "malformed JSON", body: `{"result":`, status: http.StatusOK},
		{name: "empty 200", status: http.StatusOK, success: true},
		{name: "empty 204", status: http.StatusNoContent, success: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const target = "我的云文档/audit.txt"
			mock, _ := newMockWPS(t)
			mock.addFile(10, 0, "audit.txt", false, []byte("local test"))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/files/batch/delete") {
					mock.ServeHTTP(w, r)
					return
				}
				if tc.success {
					res := httptest.NewRecorder()
					mock.ServeHTTP(res, r)
					if res.Code != http.StatusOK {
						t.Errorf("mock delete: HTTP %d", res.Code)
					}
				}
				w.WriteHeader(tc.status)
				if tc.body != "" {
					_, _ = io.WriteString(w, tc.body)
				}
			}))
			defer server.Close()
			client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
			err := client.Delete(t.Context(), target)
			if (err == nil) != tc.success || (tc.name == "HTML login" && !errors.Is(err, provider.ErrAuthExpired)) {
				t.Fatalf("Delete: %v", err)
			}
			_, err = client.Stat(t.Context(), target)
			if (tc.success && !errors.Is(err, provider.ErrNotFound)) || (!tc.success && err != nil) {
				t.Fatalf("Stat after Delete: %v", err)
			}
		})
	}
}

func TestWPSCookieAuthPaginationAndBusinessMode(t *testing.T) {
	mock, server := newMockWPS(t)
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good; csrf=token")
	if err := client.TestConnection(context.Background()); err != nil {
		t.Fatalf("test connection: %v", err)
	}
	groups, err := client.List(context.Background(), "")
	if err != nil || len(groups) != 1 || groups[0].Name != "我的云文档" {
		t.Fatalf("groups: %v %+v", err, groups)
	}
	mock.addFile(10, 0, "a.txt", false, []byte("a"))
	mock.addFile(10, 0, "b.txt", false, []byte("b"))
	mock.addFile(10, 0, "c.txt", false, []byte("c"))
	entries, err := client.List(context.Background(), "我的云文档")
	if err != nil || len(entries) != 3 {
		t.Fatalf("paged list: %v %+v", err, entries)
	}
	if entries[0].Name != "a.txt" || entries[2].Name != "c.txt" {
		t.Fatalf("unexpected paged order: %+v", entries)
	}

	bad := newTestClient(t, server.URL, ModeAuto, "wps_sid=bad")
	if _, err := bad.List(context.Background(), ""); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("bad cookie error = %v", err)
	}
	if _, _, _, err := client.DeltaList(context.Background(), ""); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("delta error = %v", err)
	}

	mock.company = true
	mock.groups = []Group{{ID: 10, Name: "企业云盘"}}
	business := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	result, err := business.Verify(context.Background())
	if err != nil || !result.IsCompanyAccount || result.Mode != ModeBusiness || result.CompanyID != 77 {
		t.Fatalf("business verify: %v %+v", err, result)
	}
}

func TestWPSUploadDownloadAndHiddenNames(t *testing.T) {
	mock, server := newMockWPS(t)
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	content := []byte("hello wps")
	entry, err := client.Put(context.Background(), "我的云文档/.env", bytes.NewReader(content), int64(len(content)), time.Time{})
	if err != nil {
		t.Fatalf("put hidden file: %v", err)
	}
	if entry.Name != ".env" || entry.RelPath != "我的云文档/.env" {
		t.Fatalf("hidden upload entry: %+v", entry)
	}
	if mock.create["sha1"] != fmt.Sprintf("%x", sha1.Sum(content)) {
		t.Fatalf("sha1 mismatch: %s", mock.create["sha1"])
	}
	if mock.create["sha256"] != fmt.Sprintf("%x", sha256.Sum256(content)) {
		t.Fatalf("sha256 mismatch: %s", mock.create["sha256"])
	}
	if mock.uploadCK != "" {
		t.Fatalf("upload request leaked cookie: %q", mock.uploadCK)
	}
	if mock.uploadUA == "" {
		t.Fatal("upload request missing user agent")
	}
	reader, err := client.Open(context.Background(), "我的云文档/.env", 0)
	if err != nil {
		t.Fatalf("open hidden fallback: %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if !bytes.Equal(data, content) {
		t.Fatalf("download = %q", data)
	}

	empty, err := client.Put(context.Background(), "我的云文档/empty.txt", bytes.NewReader(nil), 0, time.Time{})
	if err != nil || empty.Size != 0 {
		t.Fatalf("zero-byte upload: %v %+v", err, empty)
	}
	if _, err := client.Stat(context.Background(), "我的云文档/empty.txt"); err != nil {
		t.Fatalf("stat zero-byte: %v", err)
	}
}

func TestWPSMultipartUpload(t *testing.T) {
	mock, server := newMockWPS(t)
	mock.uploadMethod = "POST"
	mock.formData = map[string]string{"uploadToken": "mock-token"}
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	content := []byte("multipart upload")
	entry, err := client.Put(context.Background(), "我的云文档/posted.txt", bytes.NewReader(content), int64(len(content)), time.Time{})
	if err != nil {
		t.Fatalf("multipart put: %v", err)
	}
	if entry.Size != int64(len(content)) {
		t.Fatalf("multipart entry size = %d", entry.Size)
	}
	reader, err := client.Open(context.Background(), "我的云文档/posted.txt", 0)
	if err != nil {
		t.Fatalf("open multipart: %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if !bytes.Equal(data, content) {
		t.Fatalf("multipart download = %q", data)
	}
	empty, err := client.Put(context.Background(), "我的云文档/empty-post.txt", bytes.NewReader(nil), 0, time.Time{})
	if err != nil || empty.Size != 0 {
		t.Fatalf("multipart zero-byte put: %v %+v", err, empty)
	}
}

func TestWPSDownloadOffsetAndFallback(t *testing.T) {
	mock, server := newMockWPS(t)
	file := mock.addFile(10, 0, "range.txt", false, []byte("0123456789"))
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	reader, err := client.Open(context.Background(), "我的云文档/range.txt", 4)
	if err != nil {
		t.Fatalf("open offset: %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "456789" {
		t.Fatalf("range download = %q", data)
	}
	if file.ID == 0 {
		t.Fatal("seed file missing id")
	}

	mock.ignoreRange = true
	reader, err = client.Open(context.Background(), "我的云文档/range.txt", 4)
	if err != nil {
		t.Fatalf("open fallback offset: %v", err)
	}
	data, _ = io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "456789" {
		t.Fatalf("fallback range download = %q", data)
	}
	reader, err = client.Open(context.Background(), "我的云文档/range.txt", 10)
	if err != nil {
		t.Fatalf("open at EOF: %v", err)
	}
	data, _ = io.ReadAll(reader)
	_ = reader.Close()
	if len(data) != 0 {
		t.Fatalf("EOF download = %q", data)
	}
}

func TestWPSMoveCopyRenameDelete(t *testing.T) {
	mock, server := newMockWPS(t)
	mock.addFile(10, 0, "archive", true, nil)
	source := mock.addFile(10, 0, "a.txt", false, []byte("a"))
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	ctx := context.Background()

	mock.duplicateMoveOnce = true
	if err := client.Move(ctx, "我的云文档/a.txt", "我的云文档/archive/b.txt"); err != nil {
		t.Fatalf("move+rename: %v", err)
	}
	_, moved, ok := mock.findID(source.ID)
	if !ok || moved.Name != "b.txt" || moved.ParentID == 0 {
		t.Fatalf("moved file: %+v %v", moved, ok)
	}
	if err := client.Move(ctx, "我的云文档/archive/b.txt", "我的云文档/archive/.secret.txt"); err != nil {
		t.Fatalf("rename hidden: %v", err)
	}
	_, hidden, _ := mock.findID(source.ID)
	if hidden.Name != "_.secret.txt" {
		t.Fatalf("hidden rename = %q", hidden.Name)
	}
	if _, err := client.Stat(ctx, "我的云文档/archive/.secret.txt"); err != nil {
		t.Fatalf("hidden stat fallback: %v", err)
	}

	if _, err := client.Mkdir(ctx, "我的云文档/copies"); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	hiddenDir, err := client.Mkdir(ctx, "我的云文档/.cache")
	if err != nil || hiddenDir.Name != ".cache" {
		t.Fatalf("hidden mkdir: %v %+v", err, hiddenDir)
	}
	if err := client.Copy(ctx, "我的云文档/archive/.secret.txt", "我的云文档/copies"); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if _, err := client.Stat(ctx, "我的云文档/copies/.secret.txt"); err != nil {
		t.Fatalf("stat copied: %v", err)
	}
	if err := client.Delete(ctx, "我的云文档/copies"); err != nil {
		t.Fatalf("delete dir: %v", err)
	}
	if _, err := client.Stat(ctx, "我的云文档/copies"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("deleted dir stat = %v", err)
	}
}

func TestWPSRateLimitNotFoundAndCookieRotation(t *testing.T) {
	mock, server := newMockWPS(t)
	mock.list429 = 1
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	_, err := client.List(context.Background(), "我的云文档")
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("429 mapping = %v", err)
	}
	var limited *provider.RateLimitError
	if !errors.As(err, &limited) {
		t.Fatalf("rate limit type = %T %v", err, err)
	}
	if limited.RetryAfter <= 0 {
		t.Fatalf("rate limit retry-after = %v", limited.RetryAfter)
	}
	fresh := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	if _, err := fresh.Stat(context.Background(), "我的云文档/missing"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("404 mapping = %v", err)
	}

	var persisted string
	var persistMu sync.Mutex
	mock.rotate = true
	rotating, err := NewClient(provider.WPSOptions{
		Cookie:          "wps_sid=good; csrf=old",
		Mode:            ModeAuto,
		LoginBaseURL:    server.URL,
		PersonalBaseURL: server.URL,
		BusinessBaseURL: server.URL,
		RateLimitQPS:    1000,
		OnCookieUpdate: func(cookie string) {
			persistMu.Lock()
			persisted = cookie
			persistMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rotating.Close()
	if err := rotating.TestConnection(context.Background()); err != nil {
		t.Fatalf("rotation test: %v", err)
	}
	persistMu.Lock()
	cookie := persisted
	persistMu.Unlock()
	if !strings.Contains(cookie, "wps_sid=rotated") || !strings.Contains(cookie, "csrf=old") {
		t.Fatalf("persisted cookie = %q", cookie)
	}
	if masked := MaskCookie(cookie); strings.Contains(masked, "rotated") || strings.Contains(masked, "old") {
		t.Fatalf("mask leaked value: %q", masked)
	}
}

func TestWPSCookieUpdateIsConcurrentSafe(t *testing.T) {
	_, server := newMockWPS(t)
	client := newTestClient(t, server.URL, ModeAuto, "wps_sid=good")
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			client.UpdateCookie("wps_sid=good; csrf=one")
		}()
		go func() {
			defer wg.Done()
			_, _ = client.List(context.Background(), "")
		}()
	}
	wg.Wait()
}
