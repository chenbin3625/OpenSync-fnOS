package aliyundrive

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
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

// --- Stateful in-memory AliyunDrive OpenAPI mock server ---

type mockNode struct {
	FileID       string
	ParentFileID string
	Name         string
	IsDir        bool
	Data         []byte
	SHA1         string
	ModTime      time.Time
}

type mockUploadSession struct {
	FileID       string
	ParentFileID string
	Name         string
	Size         int64
	UploadID     string
	Parts        map[int][]byte
	Version      int
}

type mockAliyunServer struct {
	mu sync.Mutex

	server *httptest.Server

	validAccessToken string
	validRefreshTok  string
	clientID         string
	clientSecret     string

	driveInfo driveInfoResp
	nodes     map[string]*mockNode // file_id -> node
	uploads   map[string]*mockUploadSession

	nextID atomic.Int64

	// Configurable behaviors / counters for assertions
	listPageSize       int
	rapidHashes        map[string]string // sha1(first 1KB) -> full uppercase sha1
	failPartOnce       map[int]int       // partNo -> HTTP status code to return once
	failPartAlways     map[int]int       // partNo -> HTTP status code to return always
	ignoreRangeOnOpen  bool
	expireURLVersion   map[int]bool // version -> reject PUT with 403
	tokenRefreshCount  atomic.Int32
	listCalls          atomic.Int32
	trashCalls         atomic.Int32
	deleteCalls        atomic.Int32
	updateCalls        atomic.Int32
	failUpdateAt       int32
	loseUpdateAt       int32
	failTrashAt        int32
	onUpdateSuccess    func(call int32, fileID, name string)
	moveCalls          atomic.Int32
	batchCalls         atomic.Int32
	getUploadURLCalls  atomic.Int32
	completeCalls      atomic.Int32
	partPUTCalls       atomic.Int32
	lastRangeHeader    string
	lastMoveOverwrite  *bool
	lastCreateCheckMod string
	downloadStatusOnce int
	downloadRetryAfter string
}

func newMockAliyunServer(t *testing.T) *mockAliyunServer {
	t.Helper()
	m := &mockAliyunServer{
		validAccessToken: "access-token-initial",
		validRefreshTok:  "refresh-token-initial",
		clientID:         "cid-123",
		clientSecret:     "csec-456",
		driveInfo: driveInfoResp{
			UserID:          "user-001",
			UserName:        "alice",
			NickName:        "Alice",
			DefaultDriveID:  "drive-default",
			ResourceDriveID: "drive-resource",
			BackupDriveID:   "drive-backup",
		},
		nodes:            make(map[string]*mockNode),
		uploads:          make(map[string]*mockUploadSession),
		rapidHashes:      make(map[string]string),
		failPartOnce:     make(map[int]int),
		failPartAlways:   make(map[int]int),
		expireURLVersion: make(map[int]bool),
	}
	m.nodes["root"] = &mockNode{
		FileID: "root",
		Name:   "root",
		IsDir:  true,
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockAliyunServer) url() string {
	return m.server.URL
}

func (m *mockAliyunServer) addFile(parentID, name string, data []byte) *mockNode {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := fmt.Sprintf("file-%d", m.nextID.Add(1))
	sum := sha1.Sum(data)
	node := &mockNode{
		FileID:       id,
		ParentFileID: parentID,
		Name:         name,
		IsDir:        false,
		Data:         append([]byte(nil), data...),
		SHA1:         strings.ToUpper(hex.EncodeToString(sum[:])),
		ModTime:      time.Now().UTC().Truncate(time.Second),
	}
	m.nodes[id] = node
	return node
}

func (m *mockAliyunServer) addDir(parentID, name string) *mockNode {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := fmt.Sprintf("dir-%d", m.nextID.Add(1))
	node := &mockNode{
		FileID:       id,
		ParentFileID: parentID,
		Name:         name,
		IsDir:        true,
		ModTime:      time.Now().UTC().Truncate(time.Second),
	}
	m.nodes[id] = node
	return node
}

func (m *mockAliyunServer) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (m *mockAliyunServer) checkAuth(w http.ResponseWriter, r *http.Request) (string, bool) {
	m.mu.Lock()
	want := m.validAccessToken
	m.mu.Unlock()
	auth := r.Header.Get("Authorization")
	if auth != "Bearer "+want {
		m.writeJSON(w, http.StatusUnauthorized, apiErrResp{
			Code:    "AccessTokenExpired",
			Message: "access token expired",
		})
		return "", false
	}
	return want, true
}

func (m *mockAliyunServer) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/oauth/access_token":
		m.handleOAuthRefresh(w, r, false)
	case r.URL.Path == "/online/refresh":
		m.handleOAuthRefresh(w, r, true)
	case r.URL.Path == "/adrive/v1.0/user/getDriveInfo":
		if _, ok := m.checkAuth(w, r); !ok {
			return
		}
		m.mu.Lock()
		info := m.driveInfo
		m.mu.Unlock()
		m.writeJSON(w, http.StatusOK, info)
	case r.URL.Path == "/adrive/v1.0/openFile/list":
		m.handleList(w, r)
	case r.URL.Path == "/adrive/v1.0/openFile/create":
		m.handleCreate(w, r)
	case r.URL.Path == "/adrive/v1.0/openFile/getUploadUrl":
		m.handleGetUploadURL(w, r)
	case r.URL.Path == "/adrive/v1.0/openFile/complete":
		m.handleComplete(w, r)
	case r.URL.Path == "/adrive/v1.0/openFile/getDownloadUrl":
		m.handleGetDownloadURL(w, r)
	case r.URL.Path == "/adrive/v1.0/openFile/update":
		m.handleUpdate(w, r)
	case r.URL.Path == "/adrive/v1.0/openFile/move":
		m.handleMove(w, r)
	case r.URL.Path == "/adrive/v1.0/openFile/recyclebin/trash":
		m.handleDelete(w, r, false)
	case r.URL.Path == "/adrive/v1.0/openFile/delete":
		m.handleDelete(w, r, true)
	case r.URL.Path == "/adrive/v3/batch":
		m.handleBatch(w, r)
	case strings.HasPrefix(r.URL.Path, "/oss/upload/"):
		m.handleOSSUpload(w, r)
	case strings.HasPrefix(r.URL.Path, "/oss/download/"):
		m.handleOSSDownload(w, r)
	default:
		m.writeJSON(w, http.StatusNotFound, apiErrResp{Code: "NotFound", Message: "unknown endpoint " + r.URL.Path})
	}
}

func (m *mockAliyunServer) handleOAuthRefresh(w http.ResponseWriter, r *http.Request, online bool) {
	var body map[string]string
	if online {
		if r.Method != http.MethodGet {
			m.writeJSON(w, http.StatusMethodNotAllowed, apiErrResp{Code: "InvalidMethod", Message: "online renew must use GET"})
			return
		}
		query := r.URL.Query()
		if query.Get("server_use") != "true" || query.Get("driver_txt") == "" {
			m.writeJSON(w, http.StatusBadRequest, apiErrResp{Code: "InvalidParameter", Message: "missing renew query parameters"})
			return
		}
		body = map[string]string{
			"grant_type":    "refresh_token",
			"refresh_token": query.Get("refresh_ui"),
		}
	} else {
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["grant_type"] != "refresh_token" {
			m.writeJSON(w, http.StatusBadRequest, apiErrResp{Code: "InvalidParameter", Message: "bad grant_type"})
			return
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !online {
		if body["client_id"] != m.clientID || body["client_secret"] != m.clientSecret {
			m.writeJSON(w, http.StatusUnauthorized, apiErrResp{Code: "InvalidClient", Message: "bad client credentials"})
			return
		}
	}
	if body["refresh_token"] != m.validRefreshTok {
		m.writeJSON(w, http.StatusUnauthorized, apiErrResp{Code: "RefreshTokenInvalid", Message: "invalid refresh token"})
		return
	}
	n := m.tokenRefreshCount.Add(1)
	m.validAccessToken = fmt.Sprintf("access-token-v%d", n)
	m.validRefreshTok = fmt.Sprintf("refresh-token-v%d", n)
	m.writeJSON(w, http.StatusOK, oauthTokenResp{
		TokenType:    "Bearer",
		AccessToken:  m.validAccessToken,
		RefreshToken: m.validRefreshTok,
		ExpiresIn:    7200,
	})
}

func (m *mockAliyunServer) handleList(w http.ResponseWriter, r *http.Request) {
	if _, ok := m.checkAuth(w, r); !ok {
		return
	}
	m.listCalls.Add(1)
	var body struct {
		DriveID      string `json:"drive_id"`
		ParentFileID string `json:"parent_file_id"`
		Limit        int    `json:"limit"`
		Marker       string `json:"marker"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	m.mu.Lock()
	defer m.mu.Unlock()
	parent, ok := m.nodes[body.ParentFileID]
	if !ok || !parent.IsDir {
		m.writeJSON(w, http.StatusNotFound, apiErrResp{Code: "NotFound.File", Message: "parent folder not found"})
		return
	}
	var children []*mockNode
	for _, n := range m.nodes {
		if n.ParentFileID == body.ParentFileID {
			children = append(children, n)
		}
	}
	sort.Slice(children, func(i, j int) bool { return children[i].Name < children[j].Name })

	start := 0
	if body.Marker != "" {
		start, _ = strconv.Atoi(body.Marker)
	}
	pageSize := body.Limit
	if m.listPageSize > 0 && (pageSize == 0 || m.listPageSize < pageSize) {
		pageSize = m.listPageSize
	}
	if pageSize <= 0 {
		pageSize = len(children)
	}
	end := min(start+pageSize, len(children))
	nextMarker := ""
	if end < len(children) {
		nextMarker = strconv.Itoa(end)
	}

	items := make([]fileItem, 0, end-start)
	for _, n := range children[start:end] {
		typ := "file"
		if n.IsDir {
			typ = "folder"
		}
		items = append(items, fileItem{
			DriveID:      body.DriveID,
			FileID:       n.FileID,
			ParentFileID: n.ParentFileID,
			Name:         n.Name,
			Type:         typ,
			Size:         int64(len(n.Data)),
			ContentHash:  n.SHA1,
			CreatedAt:    n.ModTime,
			UpdatedAt:    n.ModTime,
		})
	}
	m.writeJSON(w, http.StatusOK, listFilesResp{Items: items, NextMarker: nextMarker})
}

func (m *mockAliyunServer) findChildLocked(parentID, name string) *mockNode {
	for _, n := range m.nodes {
		if n.ParentFileID == parentID && n.Name == name {
			return n
		}
	}
	return nil
}

func (m *mockAliyunServer) handleCreate(w http.ResponseWriter, r *http.Request) {
	tok, ok := m.checkAuth(w, r)
	if !ok {
		return
	}
	var body struct {
		DriveID         string     `json:"drive_id"`
		ParentFileID    string     `json:"parent_file_id"`
		Name            string     `json:"name"`
		Type            string     `json:"type"`
		CheckNameMode   string     `json:"check_name_mode"`
		Size            int64      `json:"size"`
		PreHash         string     `json:"pre_hash"`
		ContentHash     string     `json:"content_hash"`
		ContentHashName string     `json:"content_hash_name"`
		ProofCode       string     `json:"proof_code"`
		ProofVersion    string     `json:"proof_version"`
		PartInfoList    []partInfo `json:"part_info_list"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastCreateCheckMod = body.CheckNameMode

	if _, ok := m.nodes[body.ParentFileID]; !ok {
		m.writeJSON(w, http.StatusNotFound, apiErrResp{Code: "NotFound.ParentFileId", Message: "parent not found"})
		return
	}

	existing := m.findChildLocked(body.ParentFileID, body.Name)
	if existing != nil && body.CheckNameMode == "refuse" {
		if body.Type == "folder" && existing.IsDir {
			m.writeJSON(w, http.StatusOK, createFileResp{
				DriveID:      body.DriveID,
				FileID:       existing.FileID,
				ParentFileID: existing.ParentFileID,
				FileName:     existing.Name,
				Type:         "folder",
				Exist:        true,
			})
			return
		}
		m.writeJSON(w, http.StatusConflict, apiErrResp{Code: "AlreadyExist.File", Message: "file already exists"})
		return
	}

	if body.Type == "folder" {
		id := fmt.Sprintf("dir-%d", m.nextID.Add(1))
		m.nodes[id] = &mockNode{
			FileID:       id,
			ParentFileID: body.ParentFileID,
			Name:         body.Name,
			IsDir:        true,
			ModTime:      time.Now().UTC().Truncate(time.Second),
		}
		m.writeJSON(w, http.StatusOK, createFileResp{
			DriveID:      body.DriveID,
			FileID:       id,
			ParentFileID: body.ParentFileID,
			FileName:     body.Name,
			Type:         "folder",
		})
		return
	}

	// File upload: check pre_hash first.
	if body.PreHash != "" {
		if _, matched := m.rapidHashes[strings.ToLower(body.PreHash)]; matched {
			m.writeJSON(w, http.StatusConflict, apiErrResp{
				Code:    "PreHashMatched",
				Message: "pre_hash matched, please provide content_hash and proof_code",
			})
			return
		}
	}

	// File upload: check rapid upload via content_hash + proof_code.
	if body.ContentHash != "" {
		for _, wantFull := range m.rapidHashes {
			if strings.EqualFold(wantFull, body.ContentHash) {
				if body.ProofVersion != "v1" || body.ContentHashName != "sha1" || body.ProofCode == "" {
					m.writeJSON(w, http.StatusBadRequest, apiErrResp{Code: "InvalidParameter.ProofCode", Message: "missing proof_code"})
					return
				}
				// Verify proof_code against any existing seeded rapid data if recorded.
				if expectedProof, hasProof := m.rapidHashes["proof:"+strings.ToUpper(wantFull)+":"+tok]; hasProof && body.ProofCode != expectedProof {
					m.writeJSON(w, http.StatusBadRequest, apiErrResp{Code: "InvalidParameter.ProofCode", Message: "proof_code mismatch"})
					return
				}
				id := fmt.Sprintf("file-%d", m.nextID.Add(1))
				m.nodes[id] = &mockNode{
					FileID:       id,
					ParentFileID: body.ParentFileID,
					Name:         body.Name,
					IsDir:        false,
					Data:         make([]byte, body.Size),
					SHA1:         strings.ToUpper(body.ContentHash),
					ModTime:      time.Now().UTC().Truncate(time.Second),
				}
				m.writeJSON(w, http.StatusOK, createFileResp{
					DriveID:      body.DriveID,
					FileID:       id,
					ParentFileID: body.ParentFileID,
					FileName:     body.Name,
					Type:         "file",
					RapidUpload:  true,
				})
				return
			}
		}
	}

	// Regular upload session.
	fileID := fmt.Sprintf("file-%d", m.nextID.Add(1))
	uploadID := fmt.Sprintf("upload-%d", m.nextID.Add(1))
	sess := &mockUploadSession{
		FileID:       fileID,
		ParentFileID: body.ParentFileID,
		Name:         body.Name,
		Size:         body.Size,
		UploadID:     uploadID,
		Parts:        make(map[int][]byte),
		Version:      1,
	}
	m.uploads[uploadID] = sess

	partsOut := make([]partInfo, 0, len(body.PartInfoList))
	for _, p := range body.PartInfoList {
		partsOut = append(partsOut, partInfo{
			PartNumber: p.PartNumber,
			UploadURL:  fmt.Sprintf("%s/oss/upload/%s/%d?v=%d", m.server.URL, uploadID, p.PartNumber, sess.Version),
		})
	}
	m.writeJSON(w, http.StatusOK, createFileResp{
		DriveID:      body.DriveID,
		FileID:       fileID,
		ParentFileID: body.ParentFileID,
		FileName:     body.Name,
		Type:         "file",
		UploadID:     uploadID,
		RapidUpload:  false,
		PartInfoList: partsOut,
	})
}

func (m *mockAliyunServer) handleGetUploadURL(w http.ResponseWriter, r *http.Request) {
	if _, ok := m.checkAuth(w, r); !ok {
		return
	}
	m.getUploadURLCalls.Add(1)
	var body struct {
		DriveID      string     `json:"drive_id"`
		FileID       string     `json:"file_id"`
		UploadID     string     `json:"upload_id"`
		PartInfoList []partInfo `json:"part_info_list"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.uploads[body.UploadID]
	if !ok || sess.FileID != body.FileID {
		m.writeJSON(w, http.StatusNotFound, apiErrResp{Code: "NotFound.UploadId", Message: "upload session not found"})
		return
	}
	sess.Version++
	partsOut := make([]partInfo, 0, len(body.PartInfoList))
	for _, p := range body.PartInfoList {
		partsOut = append(partsOut, partInfo{
			PartNumber: p.PartNumber,
			UploadURL:  fmt.Sprintf("%s/oss/upload/%s/%d?v=%d", m.server.URL, sess.UploadID, p.PartNumber, sess.Version),
		})
	}
	m.writeJSON(w, http.StatusOK, getUploadURLResp{
		DriveID:      body.DriveID,
		FileID:       sess.FileID,
		UploadID:     sess.UploadID,
		PartInfoList: partsOut,
	})
}

func (m *mockAliyunServer) handleOSSUpload(w http.ResponseWriter, r *http.Request) {
	m.partPUTCalls.Add(1)
	rest := strings.TrimPrefix(r.URL.Path, "/oss/upload/")
	segs := strings.Split(rest, "/")
	if len(segs) != 2 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	uploadID := segs[0]
	partNo, _ := strconv.Atoi(segs[1])
	ver, _ := strconv.Atoi(r.URL.Query().Get("v"))

	data, _ := io.ReadAll(r.Body)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.expireURLVersion[ver] {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<Error><Code>AccessDenied</Code><Message>Request has expired.</Message></Error>"))
		return
	}
	if status, ok := m.failPartAlways[partNo]; ok {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("injected permanent part failure"))
		return
	}
	if status, ok := m.failPartOnce[partNo]; ok {
		delete(m.failPartOnce, partNo)
		w.WriteHeader(status)
		_, _ = w.Write([]byte("injected transient part failure"))
		return
	}
	sess, ok := m.uploads[uploadID]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	sess.Parts[partNo] = data
	w.WriteHeader(http.StatusOK)
}

func (m *mockAliyunServer) handleComplete(w http.ResponseWriter, r *http.Request) {
	if _, ok := m.checkAuth(w, r); !ok {
		return
	}
	m.completeCalls.Add(1)
	var body struct {
		DriveID  string `json:"drive_id"`
		FileID   string `json:"file_id"`
		UploadID string `json:"upload_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.uploads[body.UploadID]
	if !ok || sess.FileID != body.FileID {
		m.writeJSON(w, http.StatusNotFound, apiErrResp{Code: "NotFound.UploadId", Message: "upload session not found"})
		return
	}
	var partNums []int
	for pno := range sess.Parts {
		partNums = append(partNums, pno)
	}
	sort.Ints(partNums)
	var merged bytes.Buffer
	for _, pno := range partNums {
		merged.Write(sess.Parts[pno])
	}
	data := merged.Bytes()
	sum := sha1.Sum(data)
	sha1Upper := strings.ToUpper(hex.EncodeToString(sum[:]))
	now := time.Now().UTC().Truncate(time.Second)

	m.nodes[sess.FileID] = &mockNode{
		FileID:       sess.FileID,
		ParentFileID: sess.ParentFileID,
		Name:         sess.Name,
		IsDir:        false,
		Data:         data,
		SHA1:         sha1Upper,
		ModTime:      now,
	}
	delete(m.uploads, body.UploadID)

	m.writeJSON(w, http.StatusOK, fileItem{
		DriveID:      body.DriveID,
		FileID:       sess.FileID,
		ParentFileID: sess.ParentFileID,
		Name:         sess.Name,
		Type:         "file",
		Size:         int64(len(data)),
		ContentHash:  sha1Upper,
		CreatedAt:    now,
		UpdatedAt:    now,
	})
}

func (m *mockAliyunServer) handleGetDownloadURL(w http.ResponseWriter, r *http.Request) {
	if _, ok := m.checkAuth(w, r); !ok {
		return
	}
	var body struct {
		DriveID string `json:"drive_id"`
		FileID  string `json:"file_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[body.FileID]
	if !ok || n.IsDir {
		m.writeJSON(w, http.StatusNotFound, apiErrResp{Code: "NotFound.File", Message: "file not found"})
		return
	}
	m.writeJSON(w, http.StatusOK, getDownloadURLResp{
		URL: fmt.Sprintf("%s/oss/download/%s", m.server.URL, n.FileID),
	})
}

func (m *mockAliyunServer) handleOSSDownload(w http.ResponseWriter, r *http.Request) {
	fileID := strings.TrimPrefix(r.URL.Path, "/oss/download/")
	m.mu.Lock()
	status := m.downloadStatusOnce
	m.downloadStatusOnce = 0
	retryAfter := m.downloadRetryAfter
	n, ok := m.nodes[fileID]
	ignoreRange := m.ignoreRangeOnOpen
	m.lastRangeHeader = r.Header.Get("Range")
	var data []byte
	if ok {
		data = append([]byte(nil), n.Data...)
	}
	m.mu.Unlock()

	if status != 0 {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte("injected download failure"))
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	rng := r.Header.Get("Range")
	if rng != "" && !ignoreRange && strings.HasPrefix(rng, "bytes=") {
		spec := strings.TrimPrefix(rng, "bytes=")
		parts := strings.SplitN(spec, "-", 2)
		start, _ := strconv.Atoi(parts[0])
		if start >= len(data) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start:])
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (m *mockAliyunServer) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if _, ok := m.checkAuth(w, r); !ok {
		return
	}
	call := m.updateCalls.Add(1)
	if call == m.failUpdateAt {
		m.writeJSON(w, http.StatusBadRequest, apiErrResp{Code: "BadRequest", Message: "rename failed"})
		return
	}
	var body struct {
		DriveID string `json:"drive_id"`
		FileID  string `json:"file_id"`
		Name    string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[body.FileID]
	if !ok {
		m.writeJSON(w, http.StatusNotFound, apiErrResp{Code: "NotFound.File", Message: "file not found"})
		return
	}
	if other := m.findChildLocked(n.ParentFileID, body.Name); other != nil && other.FileID != n.FileID {
		m.writeJSON(w, http.StatusConflict, apiErrResp{Code: "AlreadyExist.File", Message: "name already exists"})
		return
	}
	n.Name = body.Name
	n.ModTime = time.Now().UTC().Truncate(time.Second)
	if m.onUpdateSuccess != nil {
		m.onUpdateSuccess(call, body.FileID, body.Name)
	}
	if call == m.loseUpdateAt {
		m.writeJSON(w, http.StatusBadRequest, apiErrResp{Code: "BadRequest", Message: "lost rename result"})
		return
	}
	typ := "file"
	if n.IsDir {
		typ = "folder"
	}
	m.writeJSON(w, http.StatusOK, fileItem{
		DriveID:      body.DriveID,
		FileID:       n.FileID,
		ParentFileID: n.ParentFileID,
		Name:         n.Name,
		Type:         typ,
		Size:         int64(len(n.Data)),
		ContentHash:  n.SHA1,
		UpdatedAt:    n.ModTime,
	})
}

func (m *mockAliyunServer) handleMove(w http.ResponseWriter, r *http.Request) {
	if _, ok := m.checkAuth(w, r); !ok {
		return
	}
	m.moveCalls.Add(1)
	var body struct {
		DriveID        string `json:"drive_id"`
		FileID         string `json:"file_id"`
		ToParentFileID string `json:"to_parent_file_id"`
		Overwrite      *bool  `json:"overwrite"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastMoveOverwrite = body.Overwrite
	n, ok := m.nodes[body.FileID]
	if !ok {
		m.writeJSON(w, http.StatusNotFound, apiErrResp{Code: "NotFound.File", Message: "file not found"})
		return
	}
	if _, ok := m.nodes[body.ToParentFileID]; !ok {
		m.writeJSON(w, http.StatusNotFound, apiErrResp{Code: "NotFound.ParentFileId", Message: "target dir not found"})
		return
	}
	if existing := m.findChildLocked(body.ToParentFileID, n.Name); existing != nil && existing.FileID != n.FileID {
		if body.Overwrite != nil && *body.Overwrite {
			delete(m.nodes, existing.FileID)
		} else {
			m.writeJSON(w, http.StatusConflict, apiErrResp{Code: "AlreadyExist.File", Message: "target already exists"})
			return
		}
	}
	n.ParentFileID = body.ToParentFileID
	m.writeJSON(w, http.StatusOK, moveResp{
		DriveID: body.DriveID,
		FileID:  n.FileID,
		Exist:   false,
	})
}

func (m *mockAliyunServer) handleBatch(w http.ResponseWriter, r *http.Request) {
	if _, ok := m.checkAuth(w, r); !ok {
		return
	}
	m.batchCalls.Add(1)
	var env struct {
		Requests []struct {
			ID     string          `json:"id"`
			Method string          `json:"method"`
			URL    string          `json:"url"`
			Body   json.RawMessage `json:"body"`
		} `json:"requests"`
	}
	_ = json.NewDecoder(r.Body).Decode(&env)

	m.mu.Lock()
	defer m.mu.Unlock()
	type subResp struct {
		ID     string `json:"id"`
		Status int    `json:"status"`
		Body   string `json:"body"`
	}
	responses := make([]subResp, 0, len(env.Requests))
	for _, sub := range env.Requests {
		resp := subResp{ID: sub.ID, Status: http.StatusOK}
		switch sub.URL {
		case "/file/recyclebin/trash", "/file/delete":
			var body struct {
				FileID string `json:"file_id"`
			}
			_ = json.Unmarshal(sub.Body, &body)
			if _, ok := m.nodes[body.FileID]; !ok {
				resp.Status = http.StatusNotFound
				resp.Body = `{"code":"NotFound.File","message":"file not found"}`
			} else {
				delete(m.nodes, body.FileID)
				resp.Status = http.StatusNoContent
			}
		case "/file/move":
			var body struct {
				FileID         string `json:"file_id"`
				ToParentFileID string `json:"to_parent_file_id"`
			}
			_ = json.Unmarshal(sub.Body, &body)
			n, ok := m.nodes[body.FileID]
			if !ok {
				resp.Status = http.StatusNotFound
				resp.Body = `{"code":"NotFound.File","message":"file not found"}`
				break
			}
			if _, ok := m.nodes[body.ToParentFileID]; !ok {
				resp.Status = http.StatusNotFound
				resp.Body = `{"code":"NotFound.ParentFileId","message":"target dir not found"}`
				break
			}
			if existing := m.findChildLocked(body.ToParentFileID, n.Name); existing != nil && existing.FileID != n.FileID {
				resp.Status = http.StatusConflict
				resp.Body = `{"code":"AlreadyExist.File","message":"target already exists"}`
				break
			}
			n.ParentFileID = body.ToParentFileID
			resp.Body = `{"exist":false}`
		default:
			resp.Status = http.StatusNotFound
			resp.Body = `{"code":"NotFound","message":"unknown batch url"}`
		}
		responses = append(responses, resp)
	}
	m.writeJSON(w, http.StatusOK, map[string]any{"responses": responses})
}

func (m *mockAliyunServer) handleDelete(w http.ResponseWriter, r *http.Request, permanent bool) {
	if _, ok := m.checkAuth(w, r); !ok {
		return
	}
	if permanent {
		m.deleteCalls.Add(1)
	} else {
		call := m.trashCalls.Add(1)
		if call == m.failTrashAt {
			m.writeJSON(w, http.StatusInternalServerError, apiErrResp{Code: "InternalError", Message: "trash failed"})
			return
		}
	}
	var body struct {
		DriveID string `json:"drive_id"`
		FileID  string `json:"file_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.nodes[body.FileID]; !ok {
		m.writeJSON(w, http.StatusNotFound, apiErrResp{Code: "NotFound.File", Message: "file not found"})
		return
	}
	delete(m.nodes, body.FileID)
	w.WriteHeader(http.StatusNoContent)
}

// --- Test helpers ---

type countingUploadSource struct {
	data          []byte
	ra            *bytes.Reader
	throttleBytes atomic.Int64
	progressBytes atomic.Int64
}

func (f *countingUploadSource) Read(p []byte) (int, error)       { return f.ra.Read(p) }
func (f *countingUploadSource) UnthrottledReaderAt() io.ReaderAt { return bytes.NewReader(f.data) }
func (f *countingUploadSource) ThrottleBytes(_ context.Context, n int) error {
	f.throttleBytes.Add(int64(n))
	return nil
}
func (f *countingUploadSource) ReportProgress(delta int64) { f.progressBytes.Add(delta) }

type nonSeekReader struct {
	r io.Reader
}

func (n nonSeekReader) Read(p []byte) (int, error) { return n.r.Read(p) }

// --- Unit Tests ---

func TestNewClientValidationAndBasics(t *testing.T) {
	if _, err := NewClient(provider.AliyunDriveOptions{}); err == nil {
		t.Fatal("expected error when no token/credentials provided")
	}
	if _, err := NewClient(provider.AliyunDriveOptions{RefreshToken: "rt"}); err == nil {
		t.Fatal("expected error when refresh_token has neither client_id/secret nor oauth_token_url")
	}
	if _, err := NewClient(provider.AliyunDriveOptions{AccessToken: "at", DriveType: "invalid"}); err == nil {
		t.Fatal("expected error for invalid drive_type")
	}
	if _, err := NewClient(provider.AliyunDriveOptions{AccessToken: "at", RemoveWay: "shred"}); err == nil {
		t.Fatal("expected error for invalid remove_way")
	}

	c, err := NewClient(provider.AliyunDriveOptions{
		AccessToken:  "at",
		RateLimitQPS: 5.0,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer c.Close()

	caps := c.Capabilities()
	wantCaps := provider.DefaultCapabilities(provider.DriverAliyunDrive)
	if caps.PreferredHash != wantCaps.PreferredHash || !caps.HasFileID || !caps.SupportsServerMove || caps.DefaultQPS != 5.0 {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	if _, _, _, err := c.DeltaList(context.Background(), ""); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported from DeltaList, got %v", err)
	}
}

func TestValidateConfigSharedRules(t *testing.T) {
	if err := ValidateConfig(nil); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("nil config error = %v, want ErrAuthExpired", err)
	}
	if err := ValidateConfig(map[string]string{"access_token": "at"}); err != nil {
		t.Fatalf("access_token-only config rejected: %v", err)
	}
	if err := ValidateConfig(map[string]string{"refresh_token": "rt"}); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("refresh_token without renewal method error = %v, want ErrAuthExpired", err)
	}
	if err := ValidateConfig(map[string]string{
		"refresh_token":   "rt",
		"oauth_token_url": "https://renew.example/oauth",
		"api_url_address": "not a url",
	}); err != nil {
		t.Fatalf("oauth_token_url should win over legacy alias: %v", err)
	}
	if got := ResolveOAuthTokenURL("https://new.example/oauth", "https://legacy.example/oauth"); got != "https://new.example/oauth" {
		t.Fatalf("ResolveOAuthTokenURL = %q, want oauth_token_url", got)
	}
	if got := ResolveOAuthTokenURL("", "https://legacy.example/oauth"); got != "https://legacy.example/oauth" {
		t.Fatalf("ResolveOAuthTokenURL legacy fallback = %q", got)
	}
	if err := ValidateConfig(map[string]string{
		"refresh_token":   "rt",
		"api_url_address": "https://renew.example/legacy",
	}); err != nil {
		t.Fatalf("legacy api_url_address rejected: %v", err)
	}
	if err := ValidateConfig(map[string]string{
		"refresh_token":   "rt",
		"oauth_token_url": "https://renew.example/oauth",
		"drive_type":      "invalid",
	}); err == nil {
		t.Fatal("expected invalid drive_type to be rejected")
	}
	if err := ValidateConfig(map[string]string{
		"refresh_token":   "rt",
		"oauth_token_url": "https://renew.example/oauth",
		"remove_way":      "shred",
	}); err == nil {
		t.Fatal("expected invalid remove_way to be rejected")
	}
	if err := ValidateConfig(map[string]string{
		"refresh_token":    "rt",
		"oauth_token_url":  "https://renew.example/oauth",
		"token_expires_at": "not-a-time",
	}); err == nil {
		t.Fatal("expected invalid token_expires_at to be rejected")
	}
	if err := ValidateConfig(map[string]string{
		"access_token":  "********",
		"refresh_token": "********",
	}); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("masked credentials error = %v, want ErrAuthExpired", err)
	}
}

func TestOAuthRefreshSelfHostedAndConcurrentCoalescing(t *testing.T) {
	mock := newMockAliyunServer(t)
	mock.addFile("root", "hello.txt", []byte("world"))

	var credMu sync.Mutex
	persisted := make(map[string]string)

	client, err := NewClient(provider.AliyunDriveOptions{
		ClientID:     mock.clientID,
		ClientSecret: mock.clientSecret,
		AccessToken:  "stale-expired-token",
		RefreshToken: mock.validRefreshTok,
		APIBaseURL:   mock.url(),
		OAuthBaseURL: mock.url(),
		OnCredentialUpdate: func(changes map[string]string) {
			credMu.Lock()
			for k, v := range changes {
				persisted[k] = v
			}
			credMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	// Fire 8 concurrent List requests with an expired access token -> should coalesce into 1 refresh!
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entries, err := client.List(context.Background(), "")
			if err != nil {
				errs <- err
				return
			}
			if len(entries) != 1 || entries[0].Name != "hello.txt" {
				errs <- fmt.Errorf("unexpected entries: %+v", entries)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent List failed: %v", err)
	}

	if got := mock.tokenRefreshCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 coalesced token refresh, got %d", got)
	}

	credMu.Lock()
	defer credMu.Unlock()
	if persisted["access_token"] != "access-token-v1" {
		t.Fatalf("persisted access_token = %q, want access-token-v1", persisted["access_token"])
	}
	if persisted["refresh_token"] != "refresh-token-v1" {
		t.Fatalf("persisted refresh_token = %q, want refresh-token-v1", persisted["refresh_token"])
	}
	if persisted["token_expires_at"] == "" {
		t.Fatal("expected token_expires_at to be persisted")
	}
	if persisted["drive_id"] != "drive-resource" {
		t.Fatalf("persisted drive_id = %q, want drive-resource", persisted["drive_id"])
	}
}

func TestOAuthRefreshOnlineURL(t *testing.T) {
	mock := newMockAliyunServer(t)

	var credMu sync.Mutex
	persisted := make(map[string]string)

	client, err := NewClient(provider.AliyunDriveOptions{
		RefreshToken:  mock.validRefreshTok,
		OAuthTokenURL: mock.url() + "/online/refresh",
		APIBaseURL:    mock.url(),
		OnCredentialUpdate: func(changes map[string]string) {
			credMu.Lock()
			for k, v := range changes {
				persisted[k] = v
			}
			credMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	res, err := client.Verify(context.Background())
	if err != nil {
		t.Fatalf("Verify with online refresh failed: %v", err)
	}
	if res.UserID != "user-001" || res.DriveID != "drive-resource" {
		t.Fatalf("unexpected VerifyResult: %+v", res)
	}
	if res.Credentials["access_token"] != "access-token-v1" || res.Credentials["refresh_token"] != "refresh-token-v1" || res.Credentials["drive_id"] != "drive-resource" {
		t.Fatalf("unexpected credentials snapshot: %+v", res.Credentials)
	}
	if mock.tokenRefreshCount.Load() != 1 {
		t.Fatalf("expected 1 online refresh call, got %d", mock.tokenRefreshCount.Load())
	}

	credMu.Lock()
	defer credMu.Unlock()
	if persisted["access_token"] != "access-token-v1" || persisted["drive_id"] != "drive-resource" {
		t.Fatalf("unexpected persisted credentials: %+v", persisted)
	}
}

func TestVerifyDriveTypeAutoDiscovery(t *testing.T) {
	cases := []struct {
		driveType string
		wantID    string
	}{
		{"", "drive-resource"},
		{"resource", "drive-resource"},
		{"backup", "drive-backup"},
		{"default", "drive-default"},
	}

	for _, tc := range cases {
		t.Run("drive_"+tc.driveType, func(t *testing.T) {
			mock := newMockAliyunServer(t)
			var savedDriveID string
			client, err := NewClient(provider.AliyunDriveOptions{
				DriveType:   tc.driveType,
				AccessToken: mock.validAccessToken,
				APIBaseURL:  mock.url(),
				OnCredentialUpdate: func(changes map[string]string) {
					if v := changes["drive_id"]; v != "" {
						savedDriveID = v
					}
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
			if res.DriveID != tc.wantID {
				t.Fatalf("DriveID = %q, want %q", res.DriveID, tc.wantID)
			}
			if savedDriveID != tc.wantID {
				t.Fatalf("persisted drive_id = %q, want %q", savedDriveID, tc.wantID)
			}
			if err := client.TestConnection(context.Background()); err != nil {
				t.Fatalf("TestConnection: %v", err)
			}
		})
	}
}

func TestListPaginationStatCacheAndMkdir(t *testing.T) {
	mock := newMockAliyunServer(t)
	mock.listPageSize = 2

	dirA := mock.addDir("root", "dirA")
	mock.addFile("root", "a.txt", []byte("alpha"))
	mock.addFile("root", "b.txt", []byte("beta"))
	mock.addFile("root", "c.txt", []byte("gamma"))
	mock.addFile(dirA.FileID, "nested.bin", []byte("123456"))

	client, err := NewClient(provider.AliyunDriveOptions{
		AccessToken: mock.validAccessToken,
		DriveID:     "drive-resource",
		APIBaseURL:  mock.url(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx := context.Background()
	entries, err := client.List(ctx, "")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 root entries across paginated pages, got %d", len(entries))
	}
	if mock.listCalls.Load() != 2 {
		t.Fatalf("expected 2 paginated list API calls, got %d", mock.listCalls.Load())
	}

	// Verify lowercase SHA1 hash and RemoteEntry fields.
	var foundA *provider.RemoteEntry
	for i := range entries {
		if entries[i].Name == "a.txt" {
			foundA = &entries[i]
		}
	}
	if foundA == nil {
		t.Fatal("a.txt not found")
	}
	wantSum := sha1.Sum([]byte("alpha"))
	wantHex := hex.EncodeToString(wantSum[:])
	if foundA.HashAlgo != provider.HashSHA1 || foundA.Hash != wantHex || foundA.Size != 5 || foundA.IsDir {
		t.Fatalf("unexpected RemoteEntry for a.txt: %+v", foundA)
	}

	// Second Stat on cached root child should NOT trigger new list API call.
	beforeCalls := mock.listCalls.Load()
	st, err := client.Stat(ctx, "a.txt")
	if err != nil {
		t.Fatalf("Stat cached a.txt: %v", err)
	}
	if st.RemoteID != foundA.RemoteID || st.RelPath != "a.txt" {
		t.Fatalf("unexpected Stat result: %+v", st)
	}
	if mock.listCalls.Load() != beforeCalls {
		t.Fatalf("expected cache hit on Stat, listCalls increased from %d to %d", beforeCalls, mock.listCalls.Load())
	}

	// Missing entry -> ErrNotFound.
	if _, err := client.Stat(ctx, "does-not-exist.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	// File used as parent directory -> ErrNotFound.
	if _, err := client.Stat(ctx, "a.txt/child"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for child under file, got %v", err)
	}

	// Recursive Mkdir + idempotency.
	mkEntry, err := client.Mkdir(ctx, "x/y/z")
	if err != nil {
		t.Fatalf("Mkdir x/y/z: %v", err)
	}
	if !mkEntry.IsDir || mkEntry.RelPath != "x/y/z" || mkEntry.RemoteID == "" {
		t.Fatalf("unexpected Mkdir entry: %+v", mkEntry)
	}
	mkAgain, err := client.Mkdir(ctx, "x/y/z")
	if err != nil {
		t.Fatalf("idempotent Mkdir x/y/z: %v", err)
	}
	if mkAgain.RemoteID != mkEntry.RemoteID {
		t.Fatalf("idempotent Mkdir returned different ID: %q vs %q", mkAgain.RemoteID, mkEntry.RemoteID)
	}
}

func TestPutRapidUploadProofCodeAndUploadSource(t *testing.T) {
	mock := newMockAliyunServer(t)
	payload := bytes.Repeat([]byte("AliyunDriveRapidUploadPayload!"), 128) // 3840 bytes (> 1KB)

	preSum := sha1.Sum(payload[:1024])
	preHex := hex.EncodeToString(preSum[:])
	fullSum := sha1.Sum(payload)
	fullHexLower := hex.EncodeToString(fullSum[:])
	fullHexUpper := strings.ToUpper(fullHexLower)

	// Compute expected proof_code independently to verify our client's proof_code calculation.
	md5Sum := md5.Sum([]byte(mock.validAccessToken))
	md5Prefix := hex.EncodeToString(md5Sum[:])[:16]
	idx, err := strconv.ParseUint(md5Prefix, 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	start := int64(idx % uint64(len(payload)))
	end := min(start+8, int64(len(payload)))
	wantProof := base64.StdEncoding.EncodeToString(payload[start:end])

	mock.rapidHashes[preHex] = fullHexUpper
	mock.rapidHashes["proof:"+fullHexUpper+":"+mock.validAccessToken] = wantProof

	client, err := NewClient(provider.AliyunDriveOptions{
		AccessToken: mock.validAccessToken,
		DriveID:     "drive-resource",
		RapidUpload: true,
		APIBaseURL:  mock.url(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	src := &countingUploadSource{data: payload, ra: bytes.NewReader(payload)}
	entry, err := client.Put(context.Background(), "rapid/file.bin", src, int64(len(payload)), time.Now())
	if err != nil {
		t.Fatalf("Put rapid upload failed: %v", err)
	}
	if entry.RemoteID == "" || entry.HashAlgo != provider.HashSHA1 || entry.Hash != fullHexLower || entry.Size != int64(len(payload)) {
		t.Fatalf("unexpected rapid upload entry: %+v", entry)
	}
	if mock.partPUTCalls.Load() != 0 {
		t.Fatalf("rapid upload must not PUT any parts, got %d", mock.partPUTCalls.Load())
	}
	if mock.completeCalls.Load() != 0 {
		t.Fatalf("rapid upload must return directly without calling /complete, got %d", mock.completeCalls.Load())
	}
	if src.throttleBytes.Load() != 0 {
		t.Fatalf("rapid upload consumed %d throttle bytes during hashing, want 0", src.throttleBytes.Load())
	}
	if src.progressBytes.Load() != int64(len(payload)) {
		t.Fatalf("rapid upload progress = %d, want %d", src.progressBytes.Load(), len(payload))
	}
	if mock.lastCreateCheckMod != "refuse" {
		t.Fatalf("check_name_mode = %q, want refuse", mock.lastCreateCheckMod)
	}
}

func TestCreateConflictPreservesConcurrentFile(t *testing.T) {
	mock := newMockAliyunServer(t)
	original := mock.addFile("root", "target", []byte("concurrent"))
	client, err := NewClient(provider.AliyunDriveOptions{
		AccessToken: mock.validAccessToken, DriveID: "drive-resource", APIBaseURL: mock.url(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, _, err = client.createFileWithRapid(t.Context(), "drive-resource", "root", "target",
		bytes.NewReader([]byte("new")), 3, time.Now(), 1, "")
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if !errors.Is(err, provider.ErrRemoteChanged) || mock.trashCalls.Load() != 0 || mock.findChildLocked("root", "target") != original {
		t.Fatalf("create conflict did not protect concurrent file: %v", err)
	}
}

func TestPutMultipartUploadURLRenewalResumeZeroByteAndOverwrite(t *testing.T) {
	t.Run("multipart_and_url_renewal", func(t *testing.T) {
		mock := newMockAliyunServer(t)
		// Expire version 1 upload URLs so the client must call /openFile/getUploadUrl to renew to version 2!
		mock.expireURLVersion[1] = true

		client, err := NewClient(provider.AliyunDriveOptions{
			AccessToken:       mock.validAccessToken,
			DriveID:           "drive-resource",
			RapidUpload:       true,
			UploadConcurrency: 2,
			APIBaseURL:        mock.url(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		client.uploadPartSize = 4096 // 4 KiB parts for fast multipart testing

		payload := bytes.Repeat([]byte("0123456789abcdef"), 700) // 11200 bytes -> 3 parts
		entry, err := client.Put(context.Background(), "multi/data.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
		if err != nil {
			t.Fatalf("multipart Put failed: %v", err)
		}

		wantSum := sha1.Sum(payload)
		wantHash := hex.EncodeToString(wantSum[:])
		if entry.Hash != wantHash || entry.HashAlgo != provider.HashSHA1 || entry.Size != int64(len(payload)) {
			t.Fatalf("unexpected multipart entry: %+v", entry)
		}
		if mock.getUploadURLCalls.Load() < 1 {
			t.Fatalf("expected /openFile/getUploadUrl renewal call on 403, got %d", mock.getUploadURLCalls.Load())
		}
		if mock.completeCalls.Load() != 1 {
			t.Fatalf("expected 1 /complete call, got %d", mock.completeCalls.Load())
		}

		// Verify uploaded bytes by downloading back via Open.
		rc, err := client.Open(context.Background(), "multi/data.bin", 0)
		if err != nil {
			t.Fatalf("Open uploaded file: %v", err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("downloaded bytes mismatch: got %d bytes, want %d", len(got), len(payload))
		}
	})

	t.Run("multipart_resume", func(t *testing.T) {
		mock := newMockAliyunServer(t)
		original := mock.addFile("root", "resume.bin", []byte("original"))
		// Force part 2 to fail permanently on the first attempt so part 1 persists in resume state.
		mock.failPartAlways[2] = http.StatusBadRequest

		client, err := NewClient(provider.AliyunDriveOptions{
			AccessToken:       mock.validAccessToken,
			DriveID:           "drive-resource",
			RapidUpload:       false,
			UploadConcurrency: 1, // deterministic part 1 -> part 2 order
			APIBaseURL:        mock.url(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		client.uploadPartSize = 4096

		payload := bytes.Repeat([]byte("RESUMEDATA"), 1000) // 10000 bytes -> 3 parts
		resumePath := filepath.Join(t.TempDir(), "resume.json")
		ctx := provider.WithUploadResumePath(context.Background(), resumePath)
		modTime := time.Unix(1700000100, 0).UTC()

		if _, err := client.Put(ctx, "resume.bin", bytes.NewReader(payload), int64(len(payload)), modTime); err == nil {
			t.Fatal("expected first Put attempt to fail on part 2")
		}

		mock.mu.Lock()
		kept := mock.findChildLocked("root", "resume.bin") == original && string(original.Data) == "original"
		mock.mu.Unlock()
		if !kept || mock.trashCalls.Load() != 0 {
			t.Fatal("failed multipart overwrite removed the original")
		}

		// Verify resume state file was persisted with part 1 recorded as done.
		var saved uploadResumeState
		if !loadResumeJSON(resumePath, &saved) {
			t.Fatal("expected resume state file to exist after partial failure")
		}
		if len(saved.DoneParts) != 1 || saved.DoneParts[0] != 1 {
			t.Fatalf("expected DoneParts=[1], got %v", saved.DoneParts)
		}

		// Clear failure and resume upload; part 1 should NOT be re-uploaded!
		mock.mu.Lock()
		delete(mock.failPartAlways, 2)
		mock.mu.Unlock()
		putsBeforeResume := mock.partPUTCalls.Load()

		entry, err := client.Put(ctx, "resume.bin", bytes.NewReader(payload), int64(len(payload)), modTime)
		if err != nil {
			t.Fatalf("resumed Put failed: %v", err)
		}
		if putsDelta := mock.partPUTCalls.Load() - putsBeforeResume; putsDelta != 2 {
			t.Fatalf("resumed Put should upload only remaining 2 parts, got %d PUTs", putsDelta)
		}
		if mock.getUploadURLCalls.Load() < 1 {
			t.Fatalf("resumed Put should call /getUploadUrl for remaining parts")
		}
		if _, statErr := os.Stat(resumePath); !os.IsNotExist(statErr) {
			t.Fatalf("expected resume state file to be removed after completion")
		}
		wantSum := sha1.Sum(payload)
		if entry.Hash != hex.EncodeToString(wantSum[:]) {
			t.Fatalf("resumed file hash mismatch: got %q, want %q", entry.Hash, hex.EncodeToString(wantSum[:]))
		}
	})

	for _, failure := range []string{"publish_failure", "first_rename_result_lost", "second_rename_result_lost"} {
		t.Run(failure, func(t *testing.T) {
			mock := newMockAliyunServer(t)
			original := mock.addFile("root", "target", []byte("original"))
			switch failure {
			case "publish_failure":
				mock.failUpdateAt = 2
			case "first_rename_result_lost":
				mock.loseUpdateAt = 1
			case "second_rename_result_lost":
				mock.loseUpdateAt = 2
			}
			client, err := NewClient(provider.AliyunDriveOptions{
				AccessToken: mock.validAccessToken, DriveID: "drive-resource", APIBaseURL: mock.url(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			entry, err := client.Put(context.Background(), "target", bytes.NewReader([]byte("new")), 3, time.Now())
			if failure == "second_rename_result_lost" {
				mock.mu.Lock()
				defer mock.mu.Unlock()
				dest := mock.findChildLocked("root", "target")
				if err != nil || dest == nil || dest.FileID != entry.RemoteID || string(dest.Data) != "new" {
					t.Fatalf("committed rename lost: %+v, %v", entry, err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected publish failure")
			}
			mock.mu.Lock()
			defer mock.mu.Unlock()
			if mock.findChildLocked("root", "target") != original || string(original.Data) != "original" {
				t.Fatal("failed publish did not restore the original")
			}
		})
	}

	t.Run("zero_byte_and_overwrite", func(t *testing.T) {
		mock := newMockAliyunServer(t)
		mock.addFile("root", "target.txt", []byte("old-content"))

		client, err := NewClient(provider.AliyunDriveOptions{
			AccessToken: mock.validAccessToken,
			DriveID:     "drive-resource",
			APIBaseURL:  mock.url(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		// Upload 0-byte file.
		zeroEntry, err := client.Put(context.Background(), "empty.txt", bytes.NewReader(nil), 0, time.Now())
		if err != nil {
			t.Fatalf("Put 0-byte failed: %v", err)
		}
		if zeroEntry.Size != 0 || zeroEntry.Hash != emptyFileSHA1 {
			t.Fatalf("unexpected 0-byte entry: %+v", zeroEntry)
		}

		// Overwrite existing target.txt.
		newContent := []byte("brand-new-content")
		overwritten, err := client.Put(context.Background(), "target.txt", bytes.NewReader(newContent), int64(len(newContent)), time.Now())
		if err != nil {
			t.Fatalf("Put overwrite failed: %v", err)
		}
		if mock.trashCalls.Load() < 1 {
			t.Fatalf("expected existing file to be trashed after successful replacement")
		}
		if overwritten.Size != int64(len(newContent)) {
			t.Fatalf("unexpected overwritten size: %d", overwritten.Size)
		}

		rc, err := client.Open(context.Background(), "target.txt", 0)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, newContent) {
			t.Fatalf("overwritten content = %q, want %q", string(got), string(newContent))
		}
	})

	t.Run("non_seekable_stream_and_expired_resume_fallback", func(t *testing.T) {
		mock := newMockAliyunServer(t)
		client, err := NewClient(provider.AliyunDriveOptions{
			AccessToken:       mock.validAccessToken,
			DriveID:           "drive-resource",
			RapidUpload:       false,
			UploadConcurrency: 2,
			APIBaseURL:        mock.url(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		client.uploadPartSize = 4096

		payload := bytes.Repeat([]byte("STREAM-TEST-"), 800) // 9600 bytes -> 3 parts
		preSum := sha1.Sum(payload[:1024])
		tailSum := sha1.Sum(payload[len(payload)-1024:])
		modTime := time.Unix(1700000000, 0).UTC()

		// Seed a stale resume state pointing at a non-existent upload_id.
		resumePath := filepath.Join(t.TempDir(), "stale-resume.json")
		saveResumeJSON(resumePath, uploadResumeState{
			DriveID:      "drive-resource",
			ParentFileID: "root",
			FileName:     "stream.bin",
			Size:         int64(len(payload)),
			ModTimeNs:    modTime.UnixNano(),
			PreHash:      hex.EncodeToString(preSum[:]),
			TailHash:     hex.EncodeToString(tailSum[:]),
			FileID:       "expired-file",
			UploadID:     "expired-upload-id",
			PartSize:     4096,
			TotalParts:   3,
			DoneParts:    []int{1},
		})

		ctx := provider.WithUploadResumePath(context.Background(), resumePath)
		entry, err := client.Put(ctx, "stream.bin", nonSeekReader{r: bytes.NewReader(payload)}, int64(len(payload)), modTime)
		if err != nil {
			t.Fatalf("Put non-seekable with stale resume failed: %v", err)
		}
		wantSum := sha1.Sum(payload)
		if entry.Hash != hex.EncodeToString(wantSum[:]) {
			t.Fatalf("hash mismatch: got %q, want %q", entry.Hash, hex.EncodeToString(wantSum[:]))
		}
		if _, statErr := os.Stat(resumePath); !os.IsNotExist(statErr) {
			t.Fatal("expected resume file to be removed after fresh completion")
		}
	})
}

func TestCalcPartSizeAndInternalUploadRewrite(t *testing.T) {
	if got := calcPartSize(50<<20, DefaultPartSize); got != DefaultPartSize {
		t.Fatalf("50MiB partSize = %d, want %d", got, DefaultPartSize)
	}
	// 200 GiB with 10 MiB default -> > 10000 parts, must scale up so parts <= 10000.
	size200G := int64(200) << 30
	ps := calcPartSize(size200G, DefaultPartSize)
	if parts := (size200G + ps - 1) / ps; parts > MaxUploadParts {
		t.Fatalf("200GiB parts = %d > MaxUploadParts (%d)", parts, MaxUploadParts)
	}
	if ps <= DefaultPartSize {
		t.Fatalf("expected scaled partSize > %d, got %d", DefaultPartSize, ps)
	}

	raw := "https://cn-beijing-data.aliyundrive.net/bucket/key?Expires=123"
	if got := rewriteUploadURL(raw, false); got != raw {
		t.Fatalf("rewriteUploadURL(false) altered URL: %q", got)
	}
	wantInternal := "http://ccp-bj29-bj-1592982087.oss-cn-beijing-internal.aliyuncs.com/bucket/key?Expires=123"
	if got := rewriteUploadURL(raw, true); got != wantInternal {
		t.Fatalf("rewriteUploadURL(true) = %q, want %q", got, wantInternal)
	}
}

func TestOpenFullAndRangeOffset(t *testing.T) {
	mock := newMockAliyunServer(t)
	content := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	mock.addFile("root", "doc.txt", content)
	mock.addFile("root", "empty.txt", nil)

	client, err := NewClient(provider.AliyunDriveOptions{
		AccessToken: mock.validAccessToken,
		DriveID:     "drive-resource",
		APIBaseURL:  mock.url(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx := context.Background()

	// 1. Full read (offset 0).
	rc, err := client.Open(ctx, "doc.txt", 0)
	if err != nil {
		t.Fatalf("Open(0): %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("Open(0) got %q (err=%v), want %q", string(got), err, string(content))
	}

	// 2. Range read (offset 10 -> 206 Partial Content).
	rc, err = client.Open(ctx, "doc.txt", 10)
	if err != nil {
		t.Fatalf("Open(10): %v", err)
	}
	got, err = io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, content[10:]) {
		t.Fatalf("Open(10) got %q (err=%v), want %q", string(got), err, string(content[10:]))
	}
	mock.mu.Lock()
	gotRange := mock.lastRangeHeader
	mock.mu.Unlock()
	if gotRange != "bytes=10-" {
		t.Fatalf("Range header = %q, want bytes=10-", gotRange)
	}

	// 3. Fallback when origin ignores Range and returns 200 OK.
	mock.mu.Lock()
	mock.ignoreRangeOnOpen = true
	mock.mu.Unlock()
	rc, err = client.Open(ctx, "doc.txt", 15)
	if err != nil {
		t.Fatalf("Open(15) 200 fallback: %v", err)
	}
	got, err = io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, content[15:]) {
		t.Fatalf("Open(15) 200 fallback got %q (err=%v), want %q", string(got), err, string(content[15:]))
	}

	// 4. 0-byte file read.
	rc, err = client.Open(ctx, "empty.txt", 0)
	if err != nil {
		t.Fatalf("Open empty: %v", err)
	}
	got, _ = io.ReadAll(rc)
	_ = rc.Close()
	if len(got) != 0 {
		t.Fatalf("expected 0 bytes, got %d", len(got))
	}
}

func TestMoveRenameCrossDirAndCombo(t *testing.T) {
	mock := newMockAliyunServer(t)
	dirA := mock.addDir("root", "dirA")
	dirB := mock.addDir("root", "dirB")
	mock.addFile(dirA.FileID, "one.txt", []byte("111"))
	mock.addFile(dirA.FileID, "two.txt", []byte("222"))
	mock.addFile(dirA.FileID, "collide.txt", []byte("from-A"))
	mock.addFile(dirB.FileID, "collide.txt", []byte("stay-in-B"))

	client, err := NewClient(provider.AliyunDriveOptions{
		AccessToken: mock.validAccessToken,
		DriveID:     "drive-resource",
		APIBaseURL:  mock.url(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx := context.Background()

	// Warm caches before moves.
	if _, err := client.List(ctx, "dirA"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.List(ctx, "dirB"); err != nil {
		t.Fatal(err)
	}

	// 1. Same-dir rename -> /openFile/update.
	if err := client.Move(ctx, "dirA/one.txt", "dirA/one-renamed.txt"); err != nil {
		t.Fatalf("same-dir rename: %v", err)
	}
	if mock.updateCalls.Load() != 1 || mock.moveCalls.Load() != 0 {
		t.Fatalf("same-dir rename calls: update=%d move=%d, want 1/0", mock.updateCalls.Load(), mock.moveCalls.Load())
	}
	if _, err := client.Stat(ctx, "dirA/one-renamed.txt"); err != nil {
		t.Fatalf("Stat renamed file: %v", err)
	}
	if _, err := client.Stat(ctx, "dirA/one.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected old name not found, got %v", err)
	}

	// 2. Cross-dir move (same name) -> /openFile/move with overwrite=true.
	if err := client.Move(ctx, "dirA/two.txt", "dirB/two.txt"); err != nil {
		t.Fatalf("cross-dir move: %v", err)
	}
	if mock.moveCalls.Load() != 1 {
		t.Fatalf("expected 1 move call, got %d", mock.moveCalls.Load())
	}
	if mock.lastMoveOverwrite == nil || !*mock.lastMoveOverwrite {
		t.Fatalf("expected overwrite=true on /openFile/move")
	}
	if _, err := client.Stat(ctx, "dirB/two.txt"); err != nil {
		t.Fatalf("Stat moved file: %v", err)
	}

	// 3. Cross-dir move + rename (normal, no collision on old name in dst).
	if err := client.Move(ctx, "dirA/one-renamed.txt", "dirB/final-one.txt"); err != nil {
		t.Fatalf("cross-dir move+rename: %v", err)
	}
	if _, err := client.Stat(ctx, "dirB/final-one.txt"); err != nil {
		t.Fatalf("Stat cross-dir renamed file: %v", err)
	}

	// 4. Cross-dir move + rename when dstDir already has an unrelated file named srcName ("collide.txt").
	if err := client.Move(ctx, "dirA/collide.txt", "dirB/renamed-collide.txt"); err != nil {
		t.Fatalf("cross-dir move+rename with srcName collision: %v", err)
	}
	// Verify unrelated dirB/collide.txt was preserved untouched!
	rc, err := client.Open(ctx, "dirB/collide.txt", 0)
	if err != nil {
		t.Fatalf("unrelated dirB/collide.txt should still exist: %v", err)
	}
	keepBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(keepBytes) != "stay-in-B" {
		t.Fatalf("unrelated dirB/collide.txt was clobbered: got %q", string(keepBytes))
	}
	rc2, err := client.Open(ctx, "dirB/renamed-collide.txt", 0)
	if err != nil {
		t.Fatalf("moved dirB/renamed-collide.txt missing: %v", err)
	}
	movedBytes, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if string(movedBytes) != "from-A" {
		t.Fatalf("moved file content = %q, want from-A", string(movedBytes))
	}
}

func TestDeleteTrashAndPermanentModes(t *testing.T) {
	t.Run("trash_default", func(t *testing.T) {
		mock := newMockAliyunServer(t)
		mock.addFile("root", "a.txt", []byte("abc"))

		client, err := NewClient(provider.AliyunDriveOptions{
			AccessToken: mock.validAccessToken,
			DriveID:     "drive-resource",
			APIBaseURL:  mock.url(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		if err := client.Delete(context.Background(), "a.txt"); err != nil {
			t.Fatalf("Delete trash: %v", err)
		}
		if mock.trashCalls.Load() != 1 || mock.deleteCalls.Load() != 0 {
			t.Fatalf("expected trash=1 delete=0, got %d/%d", mock.trashCalls.Load(), mock.deleteCalls.Load())
		}
		if _, err := client.Stat(context.Background(), "a.txt"); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("expected ErrNotFound after delete, got %v", err)
		}
	})

	t.Run("permanent_delete", func(t *testing.T) {
		mock := newMockAliyunServer(t)
		mock.addFile("root", "b.txt", []byte("xyz"))

		client, err := NewClient(provider.AliyunDriveOptions{
			AccessToken: mock.validAccessToken,
			DriveID:     "drive-resource",
			RemoveWay:   "delete",
			APIBaseURL:  mock.url(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		if err := client.Delete(context.Background(), "b.txt"); err != nil {
			t.Fatalf("Delete permanent: %v", err)
		}
		if mock.deleteCalls.Load() != 1 || mock.trashCalls.Load() != 0 {
			t.Fatalf("expected delete=1 trash=0, got %d/%d", mock.deleteCalls.Load(), mock.trashCalls.Load())
		}
	})

	t.Run("delete_if_unchanged_conflict", func(t *testing.T) {
		mock := newMockAliyunServer(t)
		n := mock.addFile("root", "c.txt", []byte("v1"))

		client, err := NewClient(provider.AliyunDriveOptions{
			AccessToken: mock.validAccessToken,
			DriveID:     "drive-resource",
			APIBaseURL:  mock.url(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		stale := provider.RemoteEntry{
			RemoteID: n.FileID,
			Name:     "c.txt",
			RelPath:  "c.txt",
			Size:     999, // mismatched size
		}
		err = client.DeleteIfUnchanged(context.Background(), "c.txt", stale)
		if !errors.Is(err, provider.ErrRemoteChanged) {
			t.Fatalf("expected ErrRemoteChanged, got %v", err)
		}
		if mock.trashCalls.Load() != 0 {
			t.Fatal("file must not be deleted when version check fails")
		}
	})
}

func TestErrorClassificationAndPacerIntegration(t *testing.T) {
	t.Run("auth_expired_401_without_refresh", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(apiErrResp{
				Code:    "AccessTokenInvalid",
				Message: "token invalid",
			})
		}))
		defer srv.Close()

		client, err := NewClient(provider.AliyunDriveOptions{
			AccessToken: "bad-token",
			DriveID:     "drive-1",
			APIBaseURL:  srv.URL,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		if _, err := client.List(context.Background(), ""); !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired, got %v", err)
		}
	})

	t.Run("rate_limit_429_and_pacer", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "9")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(apiErrResp{
				Code:    "TooManyRequests",
				Message: "too many requests",
			})
		}))
		defer srv.Close()

		pacer := provider.NewAdaptivePacer(100, 4)
		client, err := NewClient(provider.AliyunDriveOptions{
			AccessToken: "tok",
			DriveID:     "drive-1",
			APIBaseURL:  srv.URL,
			Pacer:       pacer,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		_, err = client.List(context.Background(), "")
		if !errors.Is(err, provider.ErrRateLimited) {
			t.Fatalf("expected ErrRateLimited, got %v", err)
		}
		var rlErr *provider.RateLimitError
		if !errors.As(err, &rlErr) || rlErr.RetryAfter != 9*time.Second {
			t.Fatalf("expected RateLimitError with RetryAfter=9s, got %#v", err)
		}
		if pacer.ConsecutiveRateLimits() < 1 {
			t.Fatalf("expected pacer to record rate limit event")
		}
		if pacer.CooldownRemaining() < 8*time.Second {
			t.Fatalf("expected pacer cooldown >= 8s, got %v", pacer.CooldownRemaining())
		}
	})

	t.Run("oss_upload_429_and_503_share_pacer", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			t.Run(strconv.Itoa(status), func(t *testing.T) {
				mock := newMockAliyunServer(t)
				pacer := provider.NewAdaptivePacer(1000, 4)
				client, err := NewClient(provider.AliyunDriveOptions{
					AccessToken:       mock.validAccessToken,
					DriveID:           "drive-resource",
					RapidUpload:       false,
					UploadConcurrency: 1,
					APIBaseURL:        mock.url(),
					Pacer:             pacer,
				})
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				client.uploadPartSize = 4096
				mock.failPartOnce[1] = status

				payload := []byte("rate limited upload")
				if _, err := client.Put(context.Background(), "limited.bin", bytes.NewReader(payload), int64(len(payload)), time.Now()); !errors.Is(err, provider.ErrRateLimited) {
					t.Fatalf("status %d: expected ErrRateLimited, got %v", status, err)
				}
				if pacer.ConsecutiveRateLimits() < 1 {
					t.Fatalf("status %d: expected upload 429/503 to reach the shared pacer", status)
				}
			})
		}
	})

	t.Run("download_429_and_503_share_pacer", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			t.Run(strconv.Itoa(status), func(t *testing.T) {
				mock := newMockAliyunServer(t)
				mock.addFile("root", "limited.bin", []byte("download payload"))
				mock.downloadStatusOnce = status
				mock.downloadRetryAfter = "7"
				pacer := provider.NewAdaptivePacer(1000, 4)
				client, err := NewClient(provider.AliyunDriveOptions{
					AccessToken: mock.validAccessToken,
					DriveID:     "drive-resource",
					APIBaseURL:  mock.url(),
					Pacer:       pacer,
				})
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()

				_, err = client.Open(context.Background(), "limited.bin", 0)
				if !errors.Is(err, provider.ErrRateLimited) {
					t.Fatalf("status %d: expected ErrRateLimited, got %v", status, err)
				}
				var rateLimitErr *provider.RateLimitError
				if !errors.As(err, &rateLimitErr) || rateLimitErr.RetryAfter != 7*time.Second {
					t.Fatalf("status %d: expected RateLimitError with RetryAfter=7s, got %#v", status, err)
				}
				if pacer.ConsecutiveRateLimits() < 1 {
					t.Fatalf("status %d: expected download 429/503 to reach the shared pacer", status)
				}
			})
		}
	})

	t.Run("not_found_file", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(apiErrResp{
				Code:    "NotFound.File",
				Message: "file does not exist",
			})
		}))
		defer srv.Close()

		client, err := NewClient(provider.AliyunDriveOptions{
			AccessToken: "tok",
			DriveID:     "drive-1",
			APIBaseURL:  srv.URL,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		if _, err := client.List(context.Background(), ""); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
	})

	t.Run("jwt_sub_mismatch_rejected", func(t *testing.T) {
		mkJWT := func(sub string) string {
			hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256"}`))
			pay := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":"%s"}`, sub)))
			return hdr + "." + pay + ".sig"
		}
		oldJWT := mkJWT("user-A")
		newJWT := mkJWT("user-B")
		if err := verifyJWTSubMatch(oldJWT, newJWT); err == nil {
			t.Fatal("expected error for mismatched JWT sub")
		}
		if err := verifyJWTSubMatch(oldJWT, mkJWT("user-A")); err != nil {
			t.Fatalf("expected matching JWT sub to succeed, got %v", err)
		}
		if err := verifyJWTSubMatch("opaque-1", "opaque-2"); err != nil {
			t.Fatalf("expected opaque tokens to succeed, got %v", err)
		}
	})
}

func TestBatchDeleteAndMoveIfUnchanged(t *testing.T) {
	mock := newMockAliyunServer(t)
	src := mock.addDir("root", "src")
	dst := mock.addDir("root", "dst")
	for i := 0; i < 4; i++ {
		mock.addFile(src.FileID, fmt.Sprintf("f%d.txt", i), []byte(fmt.Sprintf("payload-%d", i)))
	}
	client, err := NewClient(provider.AliyunDriveOptions{
		AccessToken: mock.validAccessToken,
		DriveID:     "drive-resource",
		APIBaseURL:  mock.url(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx := provider.WithFreshMetadata(context.Background())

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
	if got := mock.batchCalls.Load(); got != 1 {
		t.Fatalf("batch calls = %d, want 1 for the whole delete batch", got)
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
	results := client.BatchMoveIfUnchanged(ctx, moveReqs)
	for i, res := range results {
		if res.Err != nil {
			t.Fatalf("move %d error: %v", i, res.Err)
		}
		if res.Entry.ParentID != dst.FileID {
			t.Fatalf("move %d parent = %q, want %q", i, res.Entry.ParentID, dst.FileID)
		}
	}
	if got := mock.batchCalls.Load(); got != 2 {
		t.Fatalf("batch calls = %d, want 2 (delete + move)", got)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	for _, e := range survivors {
		if node := mock.nodes[e.RemoteID]; node == nil || node.ParentFileID != dst.FileID {
			t.Fatalf("file %s not moved to dst", e.RemoteID)
		}
	}
}

func TestPublishOverwriteNeverTrashesMovedOriginal(t *testing.T) {
	mock := newMockAliyunServer(t)
	archive := mock.addDir("root", "archive")
	orig := mock.addFile("root", "report.txt", []byte("original-content"))
	mock.onUpdateSuccess = func(call int32, fileID, name string) {
		// Right after publishing staged -> report.txt (2nd rename), another client moves the backup to archive/.
		if call == 2 {
			if n, ok := mock.nodes[orig.FileID]; ok {
				n.ParentFileID = archive.FileID
				n.Name = "kept.txt"
			}
		}
	}

	client, err := NewClient(provider.AliyunDriveOptions{
		AccessToken: mock.validAccessToken,
		DriveID:     "drive-resource",
		APIBaseURL:  mock.url(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	_, err = client.Put(context.Background(), "report.txt", bytes.NewReader([]byte("replacement")), int64(len("replacement")), time.Now())
	if !errors.Is(err, provider.ErrRecoveryRequired) {
		t.Fatalf("Put when original moved out before trash = %v, want ErrRecoveryRequired", err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.trashCalls.Load() != 0 {
		t.Fatalf("expected 0 trash calls for moved original, got %d", mock.trashCalls.Load())
	}
	if moved := mock.nodes[orig.FileID]; moved == nil || moved.ParentFileID != archive.FileID || moved.Name != "kept.txt" {
		t.Fatalf("moved original was corrupted or deleted: %+v", moved)
	}
}

func TestResumableOverwriteRetriesAfterPublishAndTrashFailure(t *testing.T) {
	mock := newMockAliyunServer(t)
	mock.addFile("root", "doc.bin", []byte("old-version"))
	// Fail the first publish rename (1st update call) AND fail cleanup trash (1st trash call),
	// leaving the staged upload file behind on the server.
	mock.failUpdateAt = 1
	mock.failTrashAt = 1

	client, err := NewClient(provider.AliyunDriveOptions{
		AccessToken: mock.validAccessToken,
		DriveID:     "drive-resource",
		APIBaseURL:  mock.url(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	resumePath := filepath.Join(t.TempDir(), "resume.json")
	ctx := provider.WithUploadResumePath(context.Background(), resumePath)
	payload := []byte("new-version-payload")
	modTime := time.Now().UTC().Truncate(time.Second)

	if _, err := client.Put(ctx, "doc.bin", bytes.NewReader(payload), int64(len(payload)), modTime); err == nil {
		t.Fatal("expected first overwrite Put to fail when publish rename fails")
	}

	// Retry with the exact same resumePath and file: must succeed cleanly instead of deadlocking on AlreadyExist.File.
	entry, err := client.Put(ctx, "doc.bin", bytes.NewReader(payload), int64(len(payload)), modTime)
	if err != nil {
		t.Fatalf("retry resumable overwrite Put failed: %v", err)
	}
	if entry.Size != int64(len(payload)) {
		t.Fatalf("unexpected retry entry: %+v", entry)
	}
	mock.mu.Lock()
	got := mock.findChildLocked("root", "doc.bin")
	mock.mu.Unlock()
	if got == nil || string(got.Data) != string(payload) {
		t.Fatalf("final doc.bin = %+v, want %q", got, string(payload))
	}
}

func TestBatchMoveRejectsNonBatchableMoves(t *testing.T) {
	mock := newMockAliyunServer(t)
	src := mock.addDir("root", "src")
	f1 := mock.addFile(src.FileID, "a.txt", []byte("1"))
	f2 := mock.addFile(src.FileID, "b.txt", []byte("2"))
	client, err := NewClient(provider.AliyunDriveOptions{
		AccessToken: mock.validAccessToken,
		DriveID:     "drive-resource",
		APIBaseURL:  mock.url(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	e1 := provider.RemoteEntry{RemoteID: f1.FileID, ParentID: f1.ParentFileID, Name: f1.Name, RelPath: "src/a.txt", Size: int64(len(f1.Data))}
	e2 := provider.RemoteEntry{RemoteID: f2.FileID, ParentID: f2.ParentFileID, Name: f2.Name, RelPath: "src/b.txt", Size: int64(len(f2.Data))}
	results := client.BatchMoveIfUnchanged(context.Background(), []provider.BatchMoveRequest{
		{Src: "src/a.txt", Dst: "src/renamed.txt", Expected: e1}, // same dir rename
		{Src: "src/b.txt", Dst: "dst/renamed.txt", Expected: e2}, // cross dir + rename
		{Src: "src/a.txt", Dst: "src/a.txt", Expected: e1},       // same path
	})
	for i, res := range results {
		if !errors.Is(res.Err, provider.ErrUnsupported) {
			t.Fatalf("result[%d].Err = %v, want ErrUnsupported", i, res.Err)
		}
	}
	if mock.batchCalls.Load() != 0 {
		t.Fatalf("expected 0 batch calls for non-batchable moves, got %d", mock.batchCalls.Load())
	}
}

func TestDirCachePreservesSubdirsOnRootInvalidationAndSingleflightDetaches(t *testing.T) {
	dc := newDirCache("root", 50*time.Millisecond)
	dc.setDirLocked("root", "", []fileEntry{
		{FileID: "dir-1", ParentFileID: "root", Name: "sub", IsDir: true},
		{FileID: "file-1", ParentFileID: "root", Name: "top.txt", IsDir: false},
	})
	dc.setDirLocked("dir-1", "sub", []fileEntry{
		{FileID: "file-2", ParentFileID: "dir-1", Name: "nested.txt", IsDir: false},
	})

	if _, ok := dc.getPathID("top.txt"); ok {
		t.Fatal("pathID should only cache directory IDs, not files")
	}
	if id, ok := dc.getPathID("sub"); !ok || id != "dir-1" {
		t.Fatalf("sub pathID = %q (ok=%v), want dir-1", id, ok)
	}

	// Invalidating root directory or a root-level file must not wipe unrelated subdirs.
	dc.invalidateDir("root", "")
	dc.invalidateSubtree("root", "top.txt")
	if id, ok := dc.getPathID("sub"); !ok || id != "dir-1" {
		t.Fatalf("sub pathID wiped after root invalidation: %q (ok=%v)", id, ok)
	}
	if _, ok := dc.getDir("dir-1"); !ok {
		t.Fatal("unrelated subdir listing wiped after root invalidation")
	}

	// TTL expiry for pathID.
	time.Sleep(60 * time.Millisecond)
	if _, ok := dc.getPathID("sub"); ok {
		t.Fatal("expired pathID should not be returned")
	}

	// Size bound enforcement.
	bounded := newDirCache("root", time.Minute)
	for i := 0; i < maxCacheDirs+50; i++ {
		bounded.setDirLocked(fmt.Sprintf("d-%d", i), fmt.Sprintf("p-%d", i), nil)
	}
	if len(bounded.dirs) > maxCacheDirs {
		t.Fatalf("dirs size %d exceeded maxCacheDirs %d", len(bounded.dirs), maxCacheDirs)
	}
	for i := 0; i < maxCachePathIDs+50; i++ {
		bounded.setPathID(fmt.Sprintf("extra-%d", i), fmt.Sprintf("id-%d", i))
	}
	if len(bounded.pathID) > maxCachePathIDs {
		t.Fatalf("pathID size %d exceeded maxCachePathIDs %d", len(bounded.pathID), maxCachePathIDs)
	}

	// Singleflight fetch context detachment.
	started := make(chan struct{})
	release := make(chan struct{})
	var listCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/adrive/v1.0/openFile/list" {
			listCalls.Add(1)
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			_ = json.NewEncoder(w).Encode(listFilesResp{
				Items: []fileItem{{FileID: "f1", ParentFileID: "root", Name: "ok.txt", Type: "file", Size: 1}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	customHTTP := srv.Client()
	client, err := NewClient(provider.AliyunDriveOptions{
		AccessToken: "tok",
		DriveID:     "drive-1",
		APIBaseURL:  srv.URL,
		HTTPClient:  customHTTP,
	})
	if err != nil {
		t.Fatal(err)
	}
	if client.ownsHTTP {
		t.Fatal("ownsHTTP should be false when custom HTTPClient provided")
	}
	if client.streamClient.Transport != client.httpClient.Transport {
		t.Fatal("streamClient should share transport with httpClient")
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := client.List(ctx1, "")
		err1Ch <- err
	}()
	<-started

	var (
		got2 []provider.RemoteEntry
		err2 error
		wg   sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		got2, err2 = client.List(context.Background(), "")
	}()
	time.Sleep(20 * time.Millisecond)
	cancel1()
	close(release)
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller got %v, want context.Canceled", err)
	}
	wg.Wait()
	if err2 != nil || len(got2) != 1 || got2[0].Name != "ok.txt" {
		t.Fatalf("peer waiter failed: err=%v entries=%+v", err2, got2)
	}
	if listCalls.Load() != 1 {
		t.Fatalf("expected 1 singleflight list call, got %d", listCalls.Load())
	}

	// normalizeSHA1 rejects malformed non-40-char strings.
	if got := normalizeSHA1("not-a-sha1"); got != "" {
		t.Fatalf("normalizeSHA1 invalid = %q, want empty", got)
	}
	validSHA1 := strings.Repeat("a", 40)
	if got := normalizeSHA1(strings.ToUpper(validSHA1)); got != validSHA1 {
		t.Fatalf("normalizeSHA1 valid = %q, want %q", got, validSHA1)
	}
}
