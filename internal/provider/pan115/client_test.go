package pan115

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// --- Stateful fake 115 Open + Aliyun OSS server for unit tests ---

type mockNode struct {
	FID      string
	ParentID string
	Name     string
	IsDir    bool
	Data     []byte
	SHA1     string
	PickCode string
	ModTime  int64
}

type mockUploadSession struct {
	Bucket      string
	Object      string
	ParentID    string
	FileName    string
	FileSize    int64
	FullSHA1    string
	PreSHA1     string
	SignKey     string
	SignStart   int64
	SignEnd     int64
	Callback    string
	CallbackVar string
}

type mockMultipartState struct {
	Bucket     string
	Object     string
	Sequential bool
	Parts      map[int][]byte
	PartETags  map[int]string
}

type mock115Server struct {
	t   *testing.T
	srv *httptest.Server

	mu sync.Mutex

	// Auth state
	validAccessToken  string
	validRefreshToken string
	nextTokenSeq      int
	refreshCalls      int
	failRefresh       bool
	apiErrCodeOnAuth  int64 // e.g. 40140119

	// Device auth state
	deviceSessions map[string]*mockDeviceState

	// Filesystem state
	nodes  map[string]*mockNode // fid -> node
	nextID int64

	// Upload / OSS state
	rapidCatalog      map[string][]byte // UPPER SHA1 -> content (instant rapid upload)
	twoStepCatalog    map[string][]byte // UPPER SHA1 -> content (requires status=7 sign_check)
	pendingUploads    map[string]*mockUploadSession
	multipartUploads  map[string]*mockMultipartState
	nextUploadID      int
	stsAccessKeyID    string
	stsAccessKeySec   string
	stsSecurityToken  string
	stsTokenSeq       int
	expireSTSOnceFor  string // "put" | "init" | "part" | "complete"
	stsExpiredTrigger bool
	ossGetTokenCalls  int
	lastOSSSequential bool

	// Recorded telemetry
	listCalls           int
	mkdirCalls          int
	moveCalls           int
	updateCalls         int
	deleteCalls         int
	downURLUAs          []string
	downloadUAs         []string
	downloadIgnoreRange bool
	downloadHTTPStatus  int
	downloadRetryAfter  string
	refreshOmitExpires  bool
	lastOSSCallback     string
	lastOSSCallbackVar  string
	lastOSSSinglePUT    bool
	lastOSSMultipart    bool
	ossPartCount        int

	// Error injection
	injectHTTPStatus int
	injectRetryAfter string
	injectAPICode    int64
	injectAPIMsg     string
}

type mockDeviceState struct {
	ClientID      string
	CodeChallenge string
	UID           string
	Time          int64
	Sign          string
	QRCode        string
	StatusQueue   []int
	StatusIdx     int
	ForceState0   bool
	ForceCode     int64
	ForceMsg      string
}

func newMock115Server(t *testing.T) *mock115Server {
	t.Helper()
	m := &mock115Server{
		t:                 t,
		validAccessToken:  "access-token-1",
		validRefreshToken: "refresh-token-1",
		apiErrCodeOnAuth:  40140119,
		deviceSessions:    make(map[string]*mockDeviceState),
		nodes: map[string]*mockNode{
			"0": {FID: "0", ParentID: "", Name: "", IsDir: true, ModTime: time.Now().Unix()},
		},
		nextID:           1000,
		rapidCatalog:     make(map[string][]byte),
		twoStepCatalog:   make(map[string][]byte),
		pendingUploads:   make(map[string]*mockUploadSession),
		multipartUploads: make(map[string]*mockMultipartState),
		stsAccessKeyID:   "STS.AK1",
		stsAccessKeySec:  "STS.SK1",
		stsSecurityToken: "STS.TOKEN1",
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handleHTTP))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mock115Server) newClient(t *testing.T, opts ...func(*provider.Pan115Options)) *Client {
	t.Helper()
	o := provider.Pan115Options{
		ClientID:        "test-app-id",
		AccessToken:     m.validAccessToken,
		RefreshToken:    m.validRefreshToken,
		TokenExpiresAt:  time.Now().Add(time.Hour),
		PageSize:        50,
		RateLimitQPS:    1000, // fast tests
		APIBaseURL:      m.srv.URL,
		PassportBaseURL: m.srv.URL,
		UploadBaseURL:   m.srv.URL + "/oss",
	}
	for _, fn := range opts {
		fn(&o)
	}
	c, err := NewClient(o)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (m *mock115Server) seedDir(parentID, name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	fid := strconv.FormatInt(m.nextID, 10)
	m.nodes[fid] = &mockNode{
		FID:      fid,
		ParentID: parentID,
		Name:     name,
		IsDir:    true,
		ModTime:  time.Now().Unix(),
	}
	return fid
}

func (m *mock115Server) seedFile(parentID, name string, data []byte) *mockNode {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	fid := strconv.FormatInt(m.nextID, 10)
	sum := sha1.Sum(data)
	sha1Hex := strings.ToUpper(hex.EncodeToString(sum[:]))
	n := &mockNode{
		FID:      fid,
		ParentID: parentID,
		Name:     name,
		IsDir:    false,
		Data:     append([]byte(nil), data...),
		SHA1:     sha1Hex,
		PickCode: "pc_" + fid,
		ModTime:  1700000000,
	}
	m.nodes[fid] = n
	return n
}

func (m *mock115Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == pathAuthDeviceCode:
		m.handleAuthDeviceCode(w, r)
	case r.URL.Path == pathQRCodeStatus:
		m.handleQRCodeStatus(w, r)
	case r.URL.Path == pathDeviceCodeToken:
		m.handleDeviceCodeToken(w, r)
	case r.URL.Path == pathRefreshToken:
		m.handleRefreshToken(w, r)
	case strings.HasPrefix(r.URL.Path, "/oss/"):
		m.handleOSS(w, r)
	case strings.HasPrefix(r.URL.Path, "/download/"):
		m.handleDownload(w, r)
	default:
		m.handleProAPI(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (m *mock115Server) handleAuthDeviceCode(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	clientID := r.FormValue("client_id")
	challenge := r.FormValue("code_challenge")
	method := r.FormValue("code_challenge_method")
	if clientID == "" || challenge == "" || method != "sha256" {
		writeJSON(w, http.StatusOK, map[string]any{"state": 0, "code": 40100000, "message": "invalid params"})
		return
	}
	m.mu.Lock()
	uid := fmt.Sprintf("uid-%d", len(m.deviceSessions)+1)
	st := &mockDeviceState{
		ClientID:      clientID,
		CodeChallenge: challenge,
		UID:           uid,
		Time:          1700000123,
		Sign:          "sig-" + uid,
		QRCode:        "https://115.com/scan/dg-" + uid,
		StatusQueue:   []int{0, 1, 2},
	}
	m.deviceSessions[uid] = st
	m.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"state":   1,
		"code":    0,
		"message": "",
		"data": map[string]any{
			"uid":    st.UID,
			"time":   st.Time,
			"sign":   st.Sign,
			"qrcode": st.QRCode,
		},
	})
}

func (m *mock115Server) handleQRCodeStatus(w http.ResponseWriter, r *http.Request) {
	uid := r.URL.Query().Get("uid")
	m.mu.Lock()
	st, ok := m.deviceSessions[uid]
	if !ok {
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"state": 0, "code": 40199002, "message": "qrcode expired"})
		return
	}
	if st.ForceState0 {
		code := st.ForceCode
		msg := st.ForceMsg
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"state": 0, "code": code, "message": msg})
		return
	}
	idx := st.StatusIdx
	if idx >= len(st.StatusQueue) {
		idx = len(st.StatusQueue) - 1
	} else {
		st.StatusIdx++
	}
	status := st.StatusQueue[idx]
	m.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"state":   1,
		"code":    0,
		"message": "",
		"data": map[string]any{
			"status":  status,
			"msg":     fmt.Sprintf("status-%d", status),
			"version": "1.0",
		},
	})
}

func (m *mock115Server) handleDeviceCodeToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	uid := r.FormValue("uid")
	verifier := r.FormValue("code_verifier")

	m.mu.Lock()
	st, ok := m.deviceSessions[uid]
	m.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"state": 0, "code": 40140110, "message": "unknown uid"})
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	expectedChallenge := base64.StdEncoding.EncodeToString(sum[:])
	if expectedChallenge != st.CodeChallenge {
		writeJSON(w, http.StatusOK, map[string]any{"state": 0, "code": 40140111, "message": "pkce mismatch"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"state":   1,
		"code":    0,
		"message": "",
		"data": map[string]any{
			"access_token":  "device-access-token",
			"refresh_token": "device-refresh-token",
			"expires_in":    7200,
		},
	})
}

func (m *mock115Server) handleRefreshToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	rt := r.FormValue("refresh_token")

	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshCalls++
	if m.failRefresh || rt != m.validRefreshToken {
		writeJSON(w, http.StatusOK, map[string]any{
			"state":   0,
			"code":    40140117,
			"message": "refresh token invalid or expired",
		})
		return
	}
	m.nextTokenSeq++
	m.validAccessToken = fmt.Sprintf("access-token-refreshed-%d", m.nextTokenSeq)
	m.validRefreshToken = fmt.Sprintf("refresh-token-refreshed-%d", m.nextTokenSeq)
	data := map[string]any{
		"access_token":  m.validAccessToken,
		"refresh_token": m.validRefreshToken,
	}
	if !m.refreshOmitExpires {
		data["expires_in"] = 7200
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"state":   1,
		"code":    0,
		"message": "",
		"data":    data,
	})
}

func (m *mock115Server) checkBearer(w http.ResponseWriter, r *http.Request) bool {
	m.mu.Lock()
	injectStatus := m.injectHTTPStatus
	injectRetry := m.injectRetryAfter
	injectCode := m.injectAPICode
	injectMsg := m.injectAPIMsg
	valid := m.validAccessToken
	authErrCode := m.apiErrCodeOnAuth
	m.mu.Unlock()

	if injectStatus != 0 {
		if injectRetry != "" {
			w.Header().Set("Retry-After", injectRetry)
		}
		w.WriteHeader(injectStatus)
		_, _ = w.Write([]byte("injected error"))
		return false
	}
	if injectCode != 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"state":   false,
			"code":    injectCode,
			"message": injectMsg,
		})
		return false
	}

	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if got == "" || got != valid {
		writeJSON(w, http.StatusOK, map[string]any{
			"state":   false,
			"code":    authErrCode,
			"message": "access token expired",
		})
		return false
	}
	return true
}

func (m *mock115Server) handleProAPI(w http.ResponseWriter, r *http.Request) {
	if !m.checkBearer(w, r) {
		return
	}
	switch r.URL.Path {
	case pathUserInfo:
		writeJSON(w, http.StatusOK, map[string]any{
			"state": true,
			"code":  0,
			"data": map[string]any{
				"user_id":   987654,
				"user_name": "opensync_tester",
				"rt_space_info": map[string]any{
					"all_total":  map[string]any{"size": 1099511627776, "size_format": "1TB"},
					"all_use":    map[string]any{"size": 2147483648, "size_format": "2GB"},
					"all_remain": map[string]any{"size": 1097364144128, "size_format": "1022GB"},
				},
				"vip_info": map[string]any{
					"level_name": "VIP",
					"expire":     1893456000,
				},
			},
		})
	case pathFilesList:
		m.handleFilesList(w, r)
	case pathFolderAdd:
		m.handleFolderAdd(w, r)
	case pathFileDownURL:
		m.handleDownURL(w, r)
	case pathFileUpdate:
		m.handleFileUpdate(w, r)
	case pathFileMove:
		m.handleFileMove(w, r)
	case pathFileDelete:
		m.handleFileDelete(w, r)
	case pathUploadInit:
		m.handleUploadInit(w, r)
	case pathUploadGetToken:
		m.handleUploadGetToken(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (m *mock115Server) handleFilesList(w http.ResponseWriter, r *http.Request) {
	cid := r.URL.Query().Get("cid")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if limit <= 0 {
		limit = 200
	}

	m.mu.Lock()
	m.listCalls++
	if _, exists := m.nodes[cid]; !exists {
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"state": false, "code": 430004, "message": "folder not found"})
		return
	}
	var children []*mockNode
	for _, n := range m.nodes {
		if n.ParentID == cid {
			children = append(children, n)
		}
	}
	sort.Slice(children, func(i, j int) bool {
		return children[i].Name < children[j].Name
	})
	total := len(children)
	start := min(offset, total)
	end := min(start+limit, total)
	page := children[start:end]
	items := make([]map[string]any, 0, len(page))
	for _, n := range page {
		fc := "1"
		if n.IsDir {
			fc = "0"
		}
		items = append(items, map[string]any{
			"fid":  n.FID,
			"pid":  n.ParentID,
			"fc":   fc,
			"fn":   n.Name,
			"pc":   n.PickCode,
			"upt":  n.ModTime,
			"sha1": n.SHA1,
			"fs":   len(n.Data),
		})
	}
	m.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"state":  true,
		"code":   0,
		"count":  total,
		"offset": offset,
		"limit":  limit,
		"data":   items,
	})
}

func (m *mock115Server) handleFolderAdd(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	pid := r.FormValue("pid")
	name := r.FormValue("file_name")

	m.mu.Lock()
	defer m.mu.Unlock()
	m.mkdirCalls++
	if _, ok := m.nodes[pid]; !ok {
		writeJSON(w, http.StatusOK, map[string]any{"state": false, "code": 430004, "message": "parent not found"})
		return
	}
	for _, n := range m.nodes {
		if n.ParentID == pid && n.Name == name {
			writeJSON(w, http.StatusOK, map[string]any{"state": false, "code": 20004, "message": "目录已存在"})
			return
		}
	}
	m.nextID++
	fid := strconv.FormatInt(m.nextID, 10)
	m.nodes[fid] = &mockNode{
		FID:      fid,
		ParentID: pid,
		Name:     name,
		IsDir:    true,
		ModTime:  time.Now().Unix(),
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"state": true,
		"code":  0,
		"data": map[string]any{
			"file_id":   fid,
			"file_name": name,
		},
	})
}

func (m *mock115Server) handleDownURL(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	pc := r.FormValue("pick_code")
	ua := r.Header.Get("User-Agent")

	m.mu.Lock()
	m.downURLUAs = append(m.downURLUAs, ua)
	var target *mockNode
	for _, n := range m.nodes {
		if !n.IsDir && n.PickCode == pc {
			target = n
			break
		}
	}
	m.mu.Unlock()

	if target == nil {
		writeJSON(w, http.StatusOK, map[string]any{"state": true, "code": 0, "data": []any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"state": true,
		"code":  0,
		"data": map[string]any{
			target.FID: map[string]any{
				"file_name": target.Name,
				"file_size": len(target.Data),
				"pick_code": target.PickCode,
				"sha1":      target.SHA1,
				"url": map[string]any{
					"url": m.srv.URL + "/download/" + target.FID,
				},
			},
		},
	})
}

func (m *mock115Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	fid := strings.TrimPrefix(r.URL.Path, "/download/")
	m.mu.Lock()
	m.downloadUAs = append(m.downloadUAs, r.Header.Get("User-Agent"))
	n, ok := m.nodes[fid]
	ignoreRange := m.downloadIgnoreRange
	status := m.downloadHTTPStatus
	retryAfter := m.downloadRetryAfter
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
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	rangeHdr := r.Header.Get("Range")
	if rangeHdr != "" && !ignoreRange && strings.HasPrefix(rangeHdr, "bytes=") {
		spec := strings.TrimPrefix(rangeHdr, "bytes=")
		parts := strings.SplitN(spec, "-", 2)
		start, _ := strconv.Atoi(parts[0])
		if start < 0 || start > len(data) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		slice := data[start:]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (m *mock115Server) handleFileUpdate(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	fid := r.FormValue("file_id")
	newName := r.FormValue("file_name")

	m.mu.Lock()
	defer m.mu.Unlock()
	m.updateCalls++
	n, ok := m.nodes[fid]
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"state": false, "code": 430004, "message": "not found"})
		return
	}
	for _, other := range m.nodes {
		if other.ParentID == n.ParentID && other.Name == newName && other.FID != fid {
			writeJSON(w, http.StatusOK, map[string]any{"state": false, "code": 20004, "message": "name collision"})
			return
		}
	}
	n.Name = newName
	writeJSON(w, http.StatusOK, map[string]any{
		"state": true,
		"code":  0,
		"data":  map[string]any{"file_name": newName},
	})
}

func (m *mock115Server) handleFileMove(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	fids := strings.Split(r.FormValue("file_ids"), ",")
	toCID := r.FormValue("to_cid")

	m.mu.Lock()
	defer m.mu.Unlock()
	m.moveCalls++
	for _, fid := range fids {
		fid = strings.TrimSpace(fid)
		n, ok := m.nodes[fid]
		if !ok {
			writeJSON(w, http.StatusOK, map[string]any{"state": false, "code": 430004, "message": "not found"})
			return
		}
		if _, ok := m.nodes[toCID]; !ok {
			writeJSON(w, http.StatusOK, map[string]any{"state": false, "code": 430004, "message": "dest folder not found"})
			return
		}
		for _, other := range m.nodes {
			if other.ParentID == toCID && other.Name == n.Name && other.FID != fid {
				writeJSON(w, http.StatusOK, map[string]any{"state": false, "code": 20004, "message": "dest name collision"})
				return
			}
		}
		n.ParentID = toCID
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": true, "code": 0, "data": []any{}})
}

func (m *mock115Server) handleFileDelete(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	fids := strings.Split(r.FormValue("file_ids"), ",")

	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleteCalls++
	for _, fid := range fids {
		fid = strings.TrimSpace(fid)
		if _, ok := m.nodes[fid]; !ok {
			writeJSON(w, http.StatusOK, map[string]any{"state": false, "code": 430004, "message": "not found"})
			return
		}
	}
	for _, fid := range fids {
		fid = strings.TrimSpace(fid)
		// Delete node and descendants.
		toDelete := []string{fid}
		for len(toDelete) > 0 {
			cur := toDelete[0]
			toDelete = toDelete[1:]
			delete(m.nodes, cur)
			for id, n := range m.nodes {
				if n.ParentID == cur {
					toDelete = append(toDelete, id)
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": true, "code": 0, "data": fids})
}

func (m *mock115Server) handleUploadInit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	fileName := r.FormValue("file_name")
	fileSize, _ := strconv.ParseInt(r.FormValue("file_size"), 10, 64)
	target := r.FormValue("target")
	fileIDSHA1 := strings.ToUpper(r.FormValue("fileid"))
	preID := strings.ToUpper(r.FormValue("preid"))
	signKey := r.FormValue("sign_key")
	signVal := strings.ToUpper(r.FormValue("sign_val"))

	if !strings.HasPrefix(target, "U_1_") {
		writeJSON(w, http.StatusOK, map[string]any{"state": false, "code": 40001, "message": "invalid target format"})
		return
	}
	parentID := strings.TrimPrefix(target, "U_1_")

	m.mu.Lock()
	defer m.mu.Unlock()

	// 1. Instant rapid upload catalog.
	if data, ok := m.rapidCatalog[fileIDSHA1]; ok && int64(len(data)) == fileSize {
		m.nextID++
		fid := strconv.FormatInt(m.nextID, 10)
		m.nodes[fid] = &mockNode{
			FID:      fid,
			ParentID: parentID,
			Name:     fileName,
			IsDir:    false,
			Data:     append([]byte(nil), data...),
			SHA1:     fileIDSHA1,
			PickCode: "pc_" + fid,
			ModTime:  time.Now().Unix(),
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"state": true,
			"code":  0,
			"data": map[string]any{
				"status":    2,
				"file_id":   fid,
				"pick_code": "pc_" + fid,
				"callback":  []any{}, // real 115 returns empty array on rapid upload
			},
		})
		return
	}

	// 2. Two-step secondary verification catalog (status == 7).
	if data, ok := m.twoStepCatalog[fileIDSHA1]; ok && int64(len(data)) == fileSize {
		start := int64(10)
		end := min(int64(50), fileSize-1)
		if signKey == "" {
			writeJSON(w, http.StatusOK, map[string]any{
				"state": true,
				"code":  0,
				"data": map[string]any{
					"status":     7,
					"sign_key":   "sk-verify-123",
					"sign_check": fmt.Sprintf("%d-%d", start, end),
					"callback":   []any{},
				},
			})
			return
		}
		rangeSum := sha1.Sum(data[start : end+1])
		expectedVal := strings.ToUpper(hex.EncodeToString(rangeSum[:]))
		if signKey != "sk-verify-123" || signVal != expectedVal {
			writeJSON(w, http.StatusOK, map[string]any{"state": false, "code": 40009, "message": "sign_val mismatch"})
			return
		}
		m.nextID++
		fid := strconv.FormatInt(m.nextID, 10)
		m.nodes[fid] = &mockNode{
			FID:      fid,
			ParentID: parentID,
			Name:     fileName,
			IsDir:    false,
			Data:     append([]byte(nil), data...),
			SHA1:     fileIDSHA1,
			PickCode: "pc_" + fid,
			ModTime:  time.Now().Unix(),
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"state": true,
			"code":  0,
			"data": map[string]any{
				"status":    2,
				"file_id":   fid,
				"pick_code": "pc_" + fid,
				"callback":  []any{},
			},
		})
		return
	}

	// 3. Standard OSS upload (status == 1).
	bucket := "fhnfile"
	object := fmt.Sprintf("115obj/%s/%s", parentID, fileName)
	cbStr := `{"callbackUrl":"https://uplb.115.com/cb","callbackBody":"fid=${object}"}`
	cbVarStr := fmt.Sprintf(`{"x:parent_id":"%s","x:file_name":"%s"}`, parentID, fileName)
	m.pendingUploads[bucket+"/"+object] = &mockUploadSession{
		Bucket:      bucket,
		Object:      object,
		ParentID:    parentID,
		FileName:    fileName,
		FileSize:    fileSize,
		FullSHA1:    fileIDSHA1,
		PreSHA1:     preID,
		Callback:    cbStr,
		CallbackVar: cbVarStr,
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"state": true,
		"code":  0,
		"data": map[string]any{
			"status":   1,
			"bucket":   bucket,
			"object":   object,
			"pickcode": "",
			"callback": map[string]any{
				"callback":     cbStr,
				"callback_var": cbVarStr,
			},
		},
	})
}

func (m *mock115Server) handleUploadGetToken(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.ossGetTokenCalls++
	m.stsTokenSeq++
	m.stsAccessKeyID = fmt.Sprintf("STS.AK%d", m.stsTokenSeq)
	m.stsAccessKeySec = fmt.Sprintf("STS.SK%d", m.stsTokenSeq)
	m.stsSecurityToken = fmt.Sprintf("STS.TOKEN%d", m.stsTokenSeq)
	ak, sk, tok := m.stsAccessKeyID, m.stsAccessKeySec, m.stsSecurityToken
	m.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"state": true,
		"code":  0,
		"data": map[string]any{
			"endpoint":        "https://oss-cn-shenzhen.aliyuncs.com",
			"AccessKeyId":     ak,
			"AccessKeySecret": sk,
			"SecurityToken":   tok,
			"expiration":      time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		},
	})
}

func (m *mock115Server) verifyOSSSignature(r *http.Request, bucket, object string, subresources map[string]string) error {
	m.mu.Lock()
	ak := m.stsAccessKeyID
	sk := m.stsAccessKeySec
	secTok := m.stsSecurityToken
	m.mu.Unlock()

	if r.Header.Get("x-oss-security-token") != secTok {
		return fmt.Errorf("x-oss-security-token mismatch: got %q want %q", r.Header.Get("x-oss-security-token"), secTok)
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "OSS "+ak+":") {
		return fmt.Errorf("authorization prefix mismatch: got %q want prefix %q", auth, "OSS "+ak+":")
	}
	gotSig := strings.TrimPrefix(auth, "OSS "+ak+":")

	stringToSign := strings.ToUpper(r.Method) + "\n" +
		r.Header.Get("Content-MD5") + "\n" +
		r.Header.Get("Content-Type") + "\n" +
		r.Header.Get("Date") + "\n" +
		buildCanonicalizedOSSHeaders(r.Header) +
		buildCanonicalizedOSSResource(bucket, object, subresources)

	mac := hmac.New(sha1.New, []byte(sk))
	_, _ = mac.Write([]byte(stringToSign))
	wantSig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if gotSig != wantSig {
		return fmt.Errorf("OSS signature mismatch:\ngot:  %s\nwant: %s\nstringToSign:\n%s", gotSig, wantSig, stringToSign)
	}
	return nil
}

func writeOSSExpiredError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`<Error><Code>SecurityTokenExpired</Code><Message>The security token you provided has expired.</Message></Error>`))
}

func (m *mock115Server) handleOSS(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/oss/")
	slash := strings.IndexByte(trimmed, '/')
	if slash <= 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	bucket := trimmed[:slash]
	object := trimmed[slash+1:]
	q := r.URL.Query()

	sub := make(map[string]string)
	for _, key := range []string{"uploads", "sequential", "partNumber", "uploadId"} {
		if q.Has(key) {
			sub[key] = q.Get(key)
		}
	}

	if err := m.verifyOSSSignature(r, bucket, object, sub); err != nil {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<Error><Code>SignatureDoesNotMatch</Code><Message>` + err.Error() + `</Message></Error>`))
		return
	}

	// Determine OSS operation.
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		m.mu.Lock()
		if m.expireSTSOnceFor == "init" && !m.stsExpiredTrigger {
			m.stsExpiredTrigger = true
			m.mu.Unlock()
			writeOSSExpiredError(w)
			return
		}
		m.nextUploadID++
		uid := fmt.Sprintf("UPID-%d", m.nextUploadID)
		m.multipartUploads[uid] = &mockMultipartState{
			Bucket:     bucket,
			Object:     object,
			Sequential: q.Has("sequential"),
			Parts:      make(map[int][]byte),
			PartETags:  make(map[int]string),
		}
		m.lastOSSSequential = q.Has("sequential")
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, bucket, object, uid)

	case r.Method == http.MethodPut && q.Has("uploadId") && q.Has("partNumber"):
		uploadID := q.Get("uploadId")
		partNum, _ := strconv.Atoi(q.Get("partNumber"))
		body, _ := io.ReadAll(r.Body)

		m.mu.Lock()
		if m.expireSTSOnceFor == "part" && !m.stsExpiredTrigger {
			m.stsExpiredTrigger = true
			m.mu.Unlock()
			writeOSSExpiredError(w)
			return
		}
		mp, ok := m.multipartUploads[uploadID]
		if !ok {
			m.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchUpload</Code><Message>upload not found</Message></Error>`))
			return
		}
		sum := sha1.Sum(body)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		mp.Parts[partNum] = body
		mp.PartETags[partNum] = etag
		m.ossPartCount++
		m.mu.Unlock()

		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)

	case r.Method == http.MethodPost && q.Has("uploadId"):
		uploadID := q.Get("uploadId")
		body, _ := io.ReadAll(r.Body)

		m.mu.Lock()
		if m.expireSTSOnceFor == "complete" && !m.stsExpiredTrigger {
			m.stsExpiredTrigger = true
			m.mu.Unlock()
			writeOSSExpiredError(w)
			return
		}
		mp, ok := m.multipartUploads[uploadID]
		if !ok {
			m.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req ossCompleteMultipartReq
		if err := xml.Unmarshal(body, &req); err != nil {
			m.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var assembled bytes.Buffer
		for _, p := range req.Parts {
			if mp.PartETags[p.PartNumber] != p.ETag {
				m.mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`<Error><Code>InvalidPart</Code><Message>ETag mismatch</Message></Error>`))
				return
			}
			assembled.Write(mp.Parts[p.PartNumber])
		}
		delete(m.multipartUploads, uploadID)
		m.lastOSSMultipart = true
		m.lastOSSCallback = r.Header.Get("x-oss-callback")
		m.lastOSSCallbackVar = r.Header.Get("x-oss-callback-var")
		fid := m.finalizeOSSObjectLocked(bucket, object, assembled.Bytes())
		m.mu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{
			"state": true,
			"code":  0,
			"data": map[string]any{
				"file_id":   fid,
				"pick_code": "pc_" + fid,
				"file_size": assembled.Len(),
			},
		})

	case r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		if m.expireSTSOnceFor == "put" && !m.stsExpiredTrigger {
			m.stsExpiredTrigger = true
			m.mu.Unlock()
			writeOSSExpiredError(w)
			return
		}
		m.lastOSSSinglePUT = true
		m.lastOSSCallback = r.Header.Get("x-oss-callback")
		m.lastOSSCallbackVar = r.Header.Get("x-oss-callback-var")
		fid := m.finalizeOSSObjectLocked(bucket, object, body)
		m.mu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{
			"state": true,
			"code":  0,
			"data": map[string]any{
				"file_id":   fid,
				"pick_code": "pc_" + fid,
				"file_size": len(body),
			},
		})

	case r.Method == http.MethodDelete && q.Has("uploadId"):
		m.mu.Lock()
		delete(m.multipartUploads, q.Get("uploadId"))
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (m *mock115Server) finalizeOSSObjectLocked(bucket, object string, data []byte) string {
	sess := m.pendingUploads[bucket+"/"+object]
	delete(m.pendingUploads, bucket+"/"+object)
	m.nextID++
	fid := strconv.FormatInt(m.nextID, 10)
	sum := sha1.Sum(data)
	parentID := "0"
	fileName := object
	if sess != nil {
		parentID = sess.ParentID
		fileName = sess.FileName
	}
	m.nodes[fid] = &mockNode{
		FID:      fid,
		ParentID: parentID,
		Name:     fileName,
		IsDir:    false,
		Data:     append([]byte(nil), data...),
		SHA1:     strings.ToUpper(hex.EncodeToString(sum[:])),
		PickCode: "pc_" + fid,
		ModTime:  time.Now().Unix(),
	}
	return fid
}

// --- Unit Tests ---

func TestDeviceAuthFlow(t *testing.T) {
	ctx := context.Background()
	srv := newMock115Server(t)

	sess, err := StartDeviceAuth(ctx, "app-115-test", srv.srv.Client(), srv.srv.URL)
	if err != nil {
		t.Fatalf("StartDeviceAuth failed: %v", err)
	}
	if sess.UID == "" || sess.QRCode == "" || sess.Sign == "" || sess.CodeVerifier == "" {
		t.Fatalf("incomplete DeviceAuthSession: %+v", sess)
	}
	if len(sess.CodeVerifier) < 43 || len(sess.CodeVerifier) > 128 {
		t.Fatalf("code_verifier length %d out of PKCE range", len(sess.CodeVerifier))
	}

	// Poll 1: Pending
	res1, err := PollDeviceAuth(ctx, sess, srv.srv.Client(), srv.srv.URL)
	if err != nil {
		t.Fatalf("PollDeviceAuth (pending) failed: %v", err)
	}
	if res1.Status != DeviceAuthStatusPending {
		t.Fatalf("expected pending, got %q", res1.Status)
	}

	// Poll 2: Scanned
	res2, err := PollDeviceAuth(ctx, sess, srv.srv.Client(), srv.srv.URL)
	if err != nil {
		t.Fatalf("PollDeviceAuth (scanned) failed: %v", err)
	}
	if res2.Status != DeviceAuthStatusScanned {
		t.Fatalf("expected scanned, got %q", res2.Status)
	}

	// Poll 3: Authorized -> exchanges code_verifier for tokens
	res3, err := PollDeviceAuth(ctx, sess, srv.srv.Client(), srv.srv.URL)
	if err != nil {
		t.Fatalf("PollDeviceAuth (authorized) failed: %v", err)
	}
	if res3.Status != DeviceAuthStatusAuthorized {
		t.Fatalf("expected authorized, got %q", res3.Status)
	}
	if res3.AccessToken != "device-access-token" || res3.RefreshToken != "device-refresh-token" {
		t.Fatalf("unexpected tokens: %+v", res3)
	}
	if res3.ExpiresIn != 7200 || res3.ExpiresAt.IsZero() {
		t.Fatalf("expected valid expiry, got expiresIn=%d expiresAt=%v", res3.ExpiresIn, res3.ExpiresAt)
	}

	// Poll expired & canceled QR states
	srv.mu.Lock()
	srv.deviceSessions["uid-exp"] = &mockDeviceState{UID: "uid-exp", ForceState0: true, ForceCode: 40199002, ForceMsg: "qrcode expired"}
	srv.deviceSessions["uid-can"] = &mockDeviceState{UID: "uid-can", StatusQueue: []int{-2}}
	srv.mu.Unlock()

	expRes, err := PollDeviceAuth(ctx, &DeviceAuthSession{UID: "uid-exp", CodeVerifier: "v"}, srv.srv.Client(), srv.srv.URL)
	if err != nil || expRes.Status != DeviceAuthStatusExpired {
		t.Fatalf("expected expired without error, got res=%+v err=%v", expRes, err)
	}
	canRes, err := PollDeviceAuth(ctx, &DeviceAuthSession{UID: "uid-can", CodeVerifier: "v"}, srv.srv.Client(), srv.srv.URL)
	if err != nil || canRes.Status != DeviceAuthStatusCanceled {
		t.Fatalf("expected canceled without error, got res=%+v err=%v", canRes, err)
	}
}

func TestVerifyAndAutoTokenRefreshConcurrent(t *testing.T) {
	ctx := context.Background()
	srv := newMock115Server(t)

	var (
		cbMu           sync.Mutex
		cbCalls        int
		savedAccess    string
		savedRefresh   string
		savedExpiresAt time.Time
	)

	// Start with an invalid/expired access token so the API returns 40140119
	// and triggers automatic refresh + persistence callback.
	c := srv.newClient(t, func(o *provider.Pan115Options) {
		o.AccessToken = "stale-access-token"
		o.OnTokenUpdate = func(access, refresh string, exp time.Time) {
			cbMu.Lock()
			cbCalls++
			savedAccess = access
			savedRefresh = refresh
			savedExpiresAt = exp
			cbMu.Unlock()
		}
	})

	// Fire 5 concurrent Verify calls to ensure mutex prevents duplicate single-use refreshes.
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	results := make(chan *VerifyResult, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := c.Verify(ctx)
			if err != nil {
				errs <- err
				return
			}
			results <- res
		}()
	}
	wg.Wait()
	close(errs)
	close(results)

	for err := range errs {
		t.Fatalf("concurrent Verify failed: %v", err)
	}
	for res := range results {
		if res.UserID != 987654 || res.UserName != "opensync_tester" {
			t.Fatalf("unexpected verify user info: %+v", res)
		}
		if res.TotalSpace != 1099511627776 || res.UsedSpace != 2147483648 {
			t.Fatalf("unexpected space info: %+v", res)
		}
		if res.AccessToken != "access-token-refreshed-1" || res.RefreshToken != "refresh-token-refreshed-1" {
			t.Fatalf("expected refreshed tokens in VerifyResult, got %+v", res)
		}
	}

	srv.mu.Lock()
	refreshCalls := srv.refreshCalls
	srv.mu.Unlock()
	if refreshCalls != 1 {
		t.Fatalf("expected exactly 1 refreshToken call across 5 concurrent requests, got %d", refreshCalls)
	}

	cbMu.Lock()
	defer cbMu.Unlock()
	if cbCalls != 1 || savedAccess != "access-token-refreshed-1" || savedRefresh != "refresh-token-refreshed-1" || savedExpiresAt.IsZero() {
		t.Fatalf("unexpected OnTokenUpdate state: calls=%d access=%q refresh=%q exp=%v", cbCalls, savedAccess, savedRefresh, savedExpiresAt)
	}

	// TestConnection should also succeed using the refreshed token.
	if err := c.TestConnection(ctx); err != nil {
		t.Fatalf("TestConnection failed: %v", err)
	}
}

func TestPaginatedListStatAndMkdir(t *testing.T) {
	ctx := context.Background()
	srv := newMock115Server(t)

	// Seed 5 files in root and configure PageSize=2 to exercise 3 pages.
	for i := 1; i <= 5; i++ {
		srv.seedFile("0", fmt.Sprintf("file-%02d.txt", i), []byte(fmt.Sprintf("payload-%d", i)))
	}
	subID := srv.seedDir("0", "nested")
	deepID := srv.seedDir(subID, "deep")
	srv.seedFile(deepID, "leaf.bin", []byte("leaf-bytes"))

	c := srv.newClient(t, func(o *provider.Pan115Options) {
		o.PageSize = 2
	})

	entries, err := c.List(ctx, "")
	if err != nil {
		t.Fatalf("List root failed: %v", err)
	}
	if len(entries) != 6 {
		t.Fatalf("expected 6 entries in root across pages, got %d", len(entries))
	}
	// Verify SHA1 lowercase normalization and RemoteEntry fields.
	var foundFile1 bool
	for _, e := range entries {
		if e.Name == "file-01.txt" {
			foundFile1 = true
			sum := sha1.Sum([]byte("payload-1"))
			wantSHA1 := hex.EncodeToString(sum[:])
			if e.IsDir || e.Size != int64(len("payload-1")) || e.HashAlgo != provider.HashSHA1 || e.Hash != wantSHA1 {
				t.Fatalf("unexpected file-01.txt metadata: %+v", e)
			}
			if e.RelPath != "file-01.txt" || e.ParentID != "0" || e.RemoteID == "" {
				t.Fatalf("unexpected path/ID fields: %+v", e)
			}
		}
	}
	if !foundFile1 {
		t.Fatalf("file-01.txt missing from root listing")
	}

	// Second List call should hit cache without extra API calls.
	srv.mu.Lock()
	callsBefore := srv.listCalls
	srv.mu.Unlock()
	entriesCached, err := c.List(ctx, "/")
	if err != nil || len(entriesCached) != 6 {
		t.Fatalf("cached List failed: len=%d err=%v", len(entriesCached), err)
	}
	srv.mu.Lock()
	callsAfter := srv.listCalls
	srv.mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatalf("expected cached List to avoid API calls, before=%d after=%d", callsBefore, callsAfter)
	}

	// Stat root, nested dir, and deep file.
	rootSt, err := c.Stat(ctx, "")
	if err != nil || !rootSt.IsDir || rootSt.RemoteID != "0" {
		t.Fatalf("Stat root unexpected: %+v err=%v", rootSt, err)
	}
	leafSt, err := c.Stat(ctx, "nested/deep/leaf.bin")
	if err != nil || leafSt.IsDir || leafSt.Size != int64(len("leaf-bytes")) || leafSt.RelPath != "nested/deep/leaf.bin" {
		t.Fatalf("Stat leaf unexpected: %+v err=%v", leafSt, err)
	}
	if _, err := c.Stat(ctx, "nested/does-not-exist.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing path, got %v", err)
	}

	// Recursive & idempotent Mkdir.
	mkEntry, err := c.Mkdir(ctx, "alpha/beta/gamma")
	if err != nil {
		t.Fatalf("Mkdir recursive failed: %v", err)
	}
	if !mkEntry.IsDir || mkEntry.Name != "gamma" || mkEntry.RelPath != "alpha/beta/gamma" || mkEntry.RemoteID == "" {
		t.Fatalf("unexpected Mkdir entry: %+v", mkEntry)
	}

	srv.mu.Lock()
	mkdirBefore := srv.mkdirCalls
	srv.mu.Unlock()

	mkAgain, err := c.Mkdir(ctx, "alpha/beta/gamma")
	if err != nil {
		t.Fatalf("idempotent Mkdir failed: %v", err)
	}
	if mkAgain.RemoteID != mkEntry.RemoteID {
		t.Fatalf("idempotent Mkdir returned different ID: %q vs %q", mkAgain.RemoteID, mkEntry.RemoteID)
	}
	srv.mu.Lock()
	mkdirAfter := srv.mkdirCalls
	srv.mu.Unlock()
	if mkdirAfter != mkdirBefore {
		t.Fatalf("expected idempotent Mkdir to make 0 extra mkdir calls, got %d", mkdirAfter-mkdirBefore)
	}
}

type testUploadSource struct {
	data           []byte
	throttleCalls  atomic.Int64
	throttledBytes atomic.Int64
	progressBytes  atomic.Int64
}

func (s *testUploadSource) Read(p []byte) (int, error) {
	return 0, errors.New("should use UnthrottledReaderAt instead of Read")
}

func (s *testUploadSource) UnthrottledReaderAt() io.ReaderAt {
	return bytes.NewReader(s.data)
}

func (s *testUploadSource) ThrottleBytes(_ context.Context, n int) error {
	s.throttleCalls.Add(1)
	s.throttledBytes.Add(int64(n))
	return nil
}

func (s *testUploadSource) ReportProgress(delta int64) {
	s.progressBytes.Add(delta)
}

func TestPutVariants(t *testing.T) {
	ctx := context.Background()

	t.Run("RapidUpload_Status2_WithUploadSource", func(t *testing.T) {
		srv := newMock115Server(t)
		data := bytes.Repeat([]byte("rapid-115-data-"), 200)
		sum := sha1.Sum(data)
		srv.rapidCatalog[strings.ToUpper(hex.EncodeToString(sum[:]))] = data

		c := srv.newClient(t)
		src := &testUploadSource{data: data}
		entry, err := c.Put(ctx, "rapid/instant.bin", src, int64(len(data)), time.Now())
		if err != nil {
			t.Fatalf("rapid Put failed: %v", err)
		}
		if entry.HashAlgo != provider.HashSHA1 || entry.Hash != hex.EncodeToString(sum[:]) || entry.Size != int64(len(data)) {
			t.Fatalf("unexpected rapid entry: %+v", entry)
		}
		if src.throttleCalls.Load() != 0 {
			t.Fatalf("expected 0 throttle calls during unthrottled rapid upload, got %d", src.throttleCalls.Load())
		}
		if src.progressBytes.Load() != int64(len(data)) {
			t.Fatalf("expected progress=%d after rapid upload, got %d", len(data), src.progressBytes.Load())
		}
		if srv.ossGetTokenCalls != 0 {
			t.Fatalf("expected 0 OSS get_token calls on rapid upload, got %d", srv.ossGetTokenCalls)
		}
	})

	t.Run("SecondaryVerificationRapidUpload_Status7", func(t *testing.T) {
		srv := newMock115Server(t)
		data := make([]byte, 4096)
		for i := range data {
			data[i] = byte((i * 31) & 0xff)
		}
		sum := sha1.Sum(data)
		srv.twoStepCatalog[strings.ToUpper(hex.EncodeToString(sum[:]))] = data

		c := srv.newClient(t)
		entry, err := c.Put(ctx, "verify/twostep.bin", bytes.NewReader(data), int64(len(data)), time.Now())
		if err != nil {
			t.Fatalf("two-step Put failed: %v", err)
		}
		if entry.Hash != hex.EncodeToString(sum[:]) || entry.RemoteID == "" {
			t.Fatalf("unexpected two-step entry: %+v", entry)
		}
		if srv.ossGetTokenCalls != 0 {
			t.Fatalf("expected 0 OSS calls after two-step rapid upload")
		}
	})

	t.Run("OSSSinglePUT_WithCallbackAndSTSRefresh", func(t *testing.T) {
		srv := newMock115Server(t)
		srv.expireSTSOnceFor = "put"
		data := []byte("hello pure-go aliyun oss single put!")
		sum := sha1.Sum(data)

		c := srv.newClient(t)
		src := &testUploadSource{data: data}
		entry, err := c.Put(ctx, "oss/single.txt", src, int64(len(data)), time.Now())
		if err != nil {
			t.Fatalf("single OSS Put failed: %v", err)
		}
		if !srv.lastOSSSinglePUT || srv.lastOSSMultipart {
			t.Fatalf("expected single PUT path, got single=%v multipart=%v", srv.lastOSSSinglePUT, srv.lastOSSMultipart)
		}
		if srv.ossGetTokenCalls != 2 {
			t.Fatalf("expected 2 get_token calls due to STS expiry retry, got %d", srv.ossGetTokenCalls)
		}
		if srv.lastOSSCallback == "" || srv.lastOSSCallbackVar == "" {
			t.Fatalf("expected x-oss-callback and x-oss-callback-var headers to be sent")
		}
		// Verify callback headers are valid base64 of 115 callback JSON.
		cbBytes, err := base64.StdEncoding.DecodeString(srv.lastOSSCallback)
		if err != nil || !strings.Contains(string(cbBytes), "callbackUrl") {
			t.Fatalf("invalid x-oss-callback header: %q err=%v", srv.lastOSSCallback, err)
		}
		cbVarBytes, err := base64.StdEncoding.DecodeString(srv.lastOSSCallbackVar)
		if err != nil || !strings.Contains(string(cbVarBytes), "single.txt") {
			t.Fatalf("invalid x-oss-callback-var header: %q err=%v", srv.lastOSSCallbackVar, err)
		}
		if entry.Hash != hex.EncodeToString(sum[:]) {
			t.Fatalf("SHA1 mismatch: %+v", entry)
		}
		if src.progressBytes.Load() != int64(len(data)) {
			t.Fatalf("expected rolled-back + retried progress=%d, got %d", len(data), src.progressBytes.Load())
		}

		// Verify uploaded bytes round-trip via Open.
		rc, err := c.Open(ctx, "oss/single.txt", 0)
		if err != nil {
			t.Fatalf("Open uploaded file failed: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, data) {
			t.Fatalf("round-trip content mismatch: got %q want %q", string(got), string(data))
		}
	})

	t.Run("OSSMultipartUpload_WithCallbackAndSTSRefresh", func(t *testing.T) {
		srv := newMock115Server(t)
		srv.expireSTSOnceFor = "part"
		data := make([]byte, 200*1024+137) // > 128 KiB so preid != full sha1
		for i := range data {
			data[i] = byte((i*17 + 3) & 0xff)
		}
		sum := sha1.Sum(data)

		c := srv.newClient(t, func(o *provider.Pan115Options) {
			o.UploadConcurrency = 3
		})
		// Override part size & threshold in test to exercise multi-part upload quickly.
		c.multipartThreshold = 64 * 1024
		c.partSize = 64 * 1024

		entry, err := c.Put(ctx, "oss/multipart.bin", bytes.NewReader(data), int64(len(data)), time.Now())
		if err != nil {
			t.Fatalf("multipart OSS Put failed: %v", err)
		}
		if !srv.lastOSSMultipart || srv.ossPartCount != 4 {
			t.Fatalf("expected 4 OSS parts, got multipart=%v parts=%d", srv.lastOSSMultipart, srv.ossPartCount)
		}
		if !srv.lastOSSSequential {
			t.Fatal("115 multipart upload must use OSS sequential mode")
		}
		if srv.ossGetTokenCalls < 2 {
			t.Fatalf("expected STS token refresh on expired part upload, got %d token calls", srv.ossGetTokenCalls)
		}
		if srv.lastOSSCallback == "" || srv.lastOSSCallbackVar == "" {
			t.Fatalf("expected callback headers on CompleteMultipartUpload")
		}
		if entry.Hash != hex.EncodeToString(sum[:]) || entry.Size != int64(len(data)) {
			t.Fatalf("unexpected multipart entry: %+v", entry)
		}

		rc, err := c.Open(ctx, "oss/multipart.bin", 0)
		if err != nil {
			t.Fatalf("Open multipart file failed: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, data) {
			t.Fatalf("multipart round-trip content mismatch: len got=%d want=%d", len(got), len(data))
		}
	})

	t.Run("ZeroByteFile_And_OverwriteExisting", func(t *testing.T) {
		srv := newMock115Server(t)
		c := srv.newClient(t)

		// 1. Upload 0-byte file
		e0, err := c.Put(ctx, "edge/empty.txt", bytes.NewReader(nil), 0, time.Now())
		if err != nil {
			t.Fatalf("0-byte Put failed: %v", err)
		}
		emptySHA1 := "da39a3ee5e6b4b0d3255bfef95601890afd80709"
		if e0.Size != 0 || e0.Hash != emptySHA1 {
			t.Fatalf("unexpected 0-byte entry: %+v", e0)
		}
		rc0, err := c.Open(ctx, "edge/empty.txt", 0)
		if err != nil {
			t.Fatalf("Open 0-byte file failed: %v", err)
		}
		b0, _ := io.ReadAll(rc0)
		_ = rc0.Close()
		if len(b0) != 0 {
			t.Fatalf("expected 0 bytes, got %d", len(b0))
		}

		// 2. Overwrite existing file with new content
		v2 := []byte("overwritten-version-2")
		e2, err := c.Put(ctx, "edge/empty.txt", bytes.NewReader(v2), int64(len(v2)), time.Now())
		if err != nil {
			t.Fatalf("overwrite Put failed: %v", err)
		}
		if e2.Size != int64(len(v2)) || e2.RemoteID == e0.RemoteID {
			t.Fatalf("expected overwritten entry with new ID & size, got %+v (old=%s)", e2, e0.RemoteID)
		}
		list, err := c.List(ctx, "edge")
		if err != nil || len(list) != 1 || list[0].Size != int64(len(v2)) {
			t.Fatalf("expected single overwritten entry in dir, got %+v err=%v", list, err)
		}
		rc2, err := c.Open(ctx, "edge/empty.txt", 0)
		if err != nil {
			t.Fatalf("Open overwritten file failed: %v", err)
		}
		b2, _ := io.ReadAll(rc2)
		_ = rc2.Close()
		if !bytes.Equal(b2, v2) {
			t.Fatalf("overwritten content mismatch: got %q want %q", string(b2), string(v2))
		}
	})
}

func TestOpenFullRangeAndUAConsistency(t *testing.T) {
	ctx := context.Background()
	srv := newMock115Server(t)
	content := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	srv.seedFile("0", "sample.dat", content)

	customUA := "OpenSync-Custom-115-UA/2.0"
	c := srv.newClient(t, func(o *provider.Pan115Options) {
		o.UserAgent = customUA
	})

	// Full download
	rc, err := c.Open(ctx, "sample.dat", 0)
	if err != nil {
		t.Fatalf("Open full failed: %v", err)
	}
	gotFull, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(gotFull, content) {
		t.Fatalf("full download mismatch: got %q", string(gotFull))
	}

	// Range download (206 Partial Content)
	rc2, err := c.Open(ctx, "sample.dat", 10)
	if err != nil {
		t.Fatalf("Open range failed: %v", err)
	}
	gotRange, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if !bytes.Equal(gotRange, content[10:]) {
		t.Fatalf("range download mismatch: got %q want %q", string(gotRange), string(content[10:]))
	}

	// Range fallback when upstream ignores Range and returns 200 OK
	srv.mu.Lock()
	srv.downloadIgnoreRange = true
	srv.mu.Unlock()
	rc3, err := c.Open(ctx, "sample.dat", 15)
	if err != nil {
		t.Fatalf("Open 200-fallback range failed: %v", err)
	}
	gotFallback, _ := io.ReadAll(rc3)
	_ = rc3.Close()
	if !bytes.Equal(gotFallback, content[15:]) {
		t.Fatalf("200-fallback range mismatch: got %q want %q", string(gotFallback), string(content[15:]))
	}

	// Verify downurl and direct GET used identical custom User-Agent.
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.downURLUAs) != 3 || len(srv.downloadUAs) != 3 {
		t.Fatalf("expected 3 downurl and 3 download requests, got %d/%d", len(srv.downURLUAs), len(srv.downloadUAs))
	}
	for i := 0; i < 3; i++ {
		if srv.downURLUAs[i] != customUA || srv.downloadUAs[i] != customUA {
			t.Fatalf("UA mismatch at call %d: downurl=%q download=%q want=%q", i, srv.downURLUAs[i], srv.downloadUAs[i], customUA)
		}
	}
}

func TestMoveDeleteAndDeltaList(t *testing.T) {
	ctx := context.Background()
	srv := newMock115Server(t)

	dirA := srv.seedDir("0", "dirA")
	dirB := srv.seedDir("0", "dirB")
	srv.seedFile(dirA, "orig.txt", []byte("move-me"))

	c := srv.newClient(t)

	// 1. Same-directory rename -> /open/ufile/update only
	if err := c.Move(ctx, "dirA/orig.txt", "dirA/renamed.txt"); err != nil {
		t.Fatalf("same-dir Move (rename) failed: %v", err)
	}
	if srv.updateCalls != 1 || srv.moveCalls != 0 {
		t.Fatalf("expected update=1 move=0, got update=%d move=%d", srv.updateCalls, srv.moveCalls)
	}
	if _, err := c.Stat(ctx, "dirA/renamed.txt"); err != nil {
		t.Fatalf("Stat renamed file failed: %v", err)
	}
	if _, err := c.Stat(ctx, "dirA/orig.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected old name not found, got %v", err)
	}

	// 2. Cross-directory move (same name) -> /open/ufile/move only
	if err := c.Move(ctx, "dirA/renamed.txt", "dirB/renamed.txt"); err != nil {
		t.Fatalf("cross-dir Move failed: %v", err)
	}
	if srv.updateCalls != 1 || srv.moveCalls != 1 {
		t.Fatalf("expected update=1 move=1, got update=%d move=%d", srv.updateCalls, srv.moveCalls)
	}
	if st, err := c.Stat(ctx, "dirB/renamed.txt"); err != nil || st.ParentID != dirB {
		t.Fatalf("Stat moved file failed: st=%+v err=%v", st, err)
	}

	// 3. Cross-directory move + rename -> both move & update
	// Also seed a same-name collision in dirA ("renamed.txt") to verify collision-safe path.
	srv.seedFile(dirA, "renamed.txt", []byte("collision-in-dirA"))
	if err := c.Move(ctx, "dirB/renamed.txt", "dirA/final.txt"); err != nil {
		t.Fatalf("cross-dir move+rename with collision failed: %v", err)
	}
	stFinal, err := c.Stat(ctx, "dirA/final.txt")
	if err != nil || stFinal.Size != int64(len("move-me")) {
		t.Fatalf("Stat final file failed: st=%+v err=%v", stFinal, err)
	}

	// 4. DeleteIfUnchanged mismatch vs match + Delete
	wrongExpected := stFinal
	wrongExpected.Size = 999
	if err := c.DeleteIfUnchanged(ctx, "dirA/final.txt", wrongExpected); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("expected ErrRemoteChanged, got %v", err)
	}
	if err := c.Delete(ctx, "dirA/final.txt"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := c.Stat(ctx, "dirA/final.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after Delete, got %v", err)
	}
	if err := c.Delete(ctx, "dirA/final.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting missing file, got %v", err)
	}

	// 5. DeltaList must return ErrUnsupported
	changes, cursor, reset, err := c.DeltaList(ctx, "any")
	if !errors.Is(err, provider.ErrUnsupported) || changes != nil || cursor != "" || reset {
		t.Fatalf("expected DeltaList ErrUnsupported, got changes=%v cursor=%q reset=%v err=%v", changes, cursor, reset, err)
	}
}

func TestErrorClassification(t *testing.T) {
	ctx := context.Background()

	t.Run("AuthExpired_WhenRefreshFails", func(t *testing.T) {
		srv := newMock115Server(t)
		srv.failRefresh = true
		c := srv.newClient(t, func(o *provider.Pan115Options) {
			o.AccessToken = "bad-token"
		})
		_, err := c.List(ctx, "")
		if !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("expected provider.ErrAuthExpired, got %v", err)
		}
	})

	t.Run("RateLimited_HTTP429_WithRetryAfter", func(t *testing.T) {
		srv := newMock115Server(t)
		srv.injectHTTPStatus = http.StatusTooManyRequests
		srv.injectRetryAfter = "7"
		c := srv.newClient(t)

		_, err := c.List(ctx, "")
		if !errors.Is(err, provider.ErrRateLimited) {
			t.Fatalf("expected provider.ErrRateLimited, got %v", err)
		}
		var rlErr *provider.RateLimitError
		if !errors.As(err, &rlErr) || rlErr.RetryAfter != 7*time.Second {
			t.Fatalf("expected RateLimitError with RetryAfter=7s, got %#v", err)
		}
	})

	t.Run("RateLimited_APICode", func(t *testing.T) {
		srv := newMock115Server(t)
		srv.injectAPICode = 40500001
		srv.injectAPIMsg = "请求频率过快，请稍后再试"
		c := srv.newClient(t)

		_, err := c.List(ctx, "")
		if !errors.Is(err, provider.ErrRateLimited) {
			t.Fatalf("expected provider.ErrRateLimited for API rate-limit code, got %v", err)
		}
	})

	t.Run("NotFound_APICode430004", func(t *testing.T) {
		srv := newMock115Server(t)
		srv.injectAPICode = 430004
		srv.injectAPIMsg = "object not found"
		c := srv.newClient(t)

		_, err := c.List(ctx, "")
		if !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("expected provider.ErrNotFound for code 430004, got %v", err)
		}
	})

	t.Run("NewClientValidation", func(t *testing.T) {
		if _, err := NewClient(provider.Pan115Options{}); err == nil {
			t.Fatalf("expected error when both AccessToken and RefreshToken are empty")
		}
		if _, err := NewClient(provider.Pan115Options{AccessToken: "tok", RootFolderID: "not-a-number"}); err == nil {
			t.Fatalf("expected error for invalid root_folder_id")
		}
	})
}

func TestValidateConfig(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		config  map[string]string
		wantErr bool
	}{
		{name: "nil", wantErr: true},
		{name: "empty", config: map[string]string{}, wantErr: true},
		{name: "access-only", config: map[string]string{"access_token": "tok"}},
		{name: "refresh-only", config: map[string]string{"refresh_token": "rt"}},
		{name: "masked-access", config: map[string]string{"access_token": "********"}, wantErr: true},
		{name: "masked-access-real-refresh", config: map[string]string{"access_token": "********", "refresh_token": "rt"}},
		{name: "bad-expiry", config: map[string]string{"access_token": "tok", "token_expires_at": "tomorrow"}, wantErr: true},
		{name: "nano-expiry", config: map[string]string{"access_token": "tok", "token_expires_at": "2026-12-10T01:02:03.123456789Z"}},
		{name: "bad-root", config: map[string]string{"access_token": "tok", "root_folder_id": "-1"}, wantErr: true},
		{name: "default-root", config: map[string]string{"access_token": "tok", "root_folder_id": " "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateConfig(tc.config)
			if tc.wantErr != (err != nil) {
				t.Fatalf("ValidateConfig() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestOpenDownloadRateLimitSharesPacer(t *testing.T) {
	srv := newMock115Server(t)
	srv.seedFile("0", "rate-limit.txt", []byte("payload"))
	srv.downloadHTTPStatus = http.StatusTooManyRequests
	srv.downloadRetryAfter = "5"
	c := srv.newClient(t)

	_, err := c.Open(context.Background(), "rate-limit.txt", 0)
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected provider.ErrRateLimited, got %v", err)
	}
	var rlErr *provider.RateLimitError
	if !errors.As(err, &rlErr) || rlErr.RetryAfter != 5*time.Second {
		t.Fatalf("expected RateLimitError with RetryAfter=5s, got %#v", err)
	}
	pacer := c.Pacer()
	if pacer == nil {
		t.Fatal("expected client pacer")
	}
	if pacer.ConsecutiveRateLimits() != 1 || pacer.CurrentQPS() != 500 {
		t.Fatalf("download 429 did not update shared pacer: limits=%d qps=%v", pacer.ConsecutiveRateLimits(), pacer.CurrentQPS())
	}
}

func TestRefreshWithoutExpiresInReportsZeroExpiry(t *testing.T) {
	srv := newMock115Server(t)
	srv.refreshOmitExpires = true
	var updates int
	var gotExpiry time.Time
	c := srv.newClient(t, func(o *provider.Pan115Options) {
		o.AccessToken = "stale-token"
		o.TokenExpiresAt = time.Now().Add(time.Hour)
		o.OnTokenUpdate = func(_, _ string, expiry time.Time) {
			updates++
			gotExpiry = expiry
		}
	})

	if _, err := c.List(context.Background(), ""); err != nil {
		t.Fatalf("List failed after refresh: %v", err)
	}
	if updates != 1 || !gotExpiry.IsZero() {
		t.Fatalf("expected one token update with zero expiry, got updates=%d expiry=%v", updates, gotExpiry)
	}
}

func TestOSSRateLimitSharesPacer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`<Error><Code>TooManyRequests</Code><Message>slow down</Message></Error>`))
	}))
	defer srv.Close()

	pacer := provider.NewAdaptivePacer(1000, 0)
	oss := newOSSClient(srv.Client(), srv.URL, "test-ua", pacer)
	_, err := oss.putObject(context.Background(), ossCredentials{
		Endpoint:        srv.URL,
		AccessKeyID:     "ak",
		AccessKeySecret: "sk",
	}, "bucket", "object", strings.NewReader("x"), 1, ossCallbackHeaders{})

	var ossErr *ossServiceError
	if !errors.As(err, &ossErr) || ossErr.HTTPStatus != http.StatusTooManyRequests || ossErr.RetryAfter != 3*time.Second {
		t.Fatalf("expected OSS 429 with RetryAfter=3s, got %#v", err)
	}
	if pacer.ConsecutiveRateLimits() != 1 || pacer.CurrentQPS() != 500 {
		t.Fatalf("OSS 429 did not update shared pacer: limits=%d qps=%v", pacer.ConsecutiveRateLimits(), pacer.CurrentQPS())
	}
	mapped := mapError(err)
	var rlErr *provider.RateLimitError
	if !errors.Is(mapped, provider.ErrRateLimited) || !errors.As(mapped, &rlErr) || rlErr.RetryAfter != 3*time.Second {
		t.Fatalf("expected mapped RateLimitError with RetryAfter=3s, got %v", mapped)
	}
}

func TestOSSSuccessWithoutPacer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	oss := newOSSClient(srv.Client(), srv.URL, "", nil)
	raw, err := oss.putObject(context.Background(), ossCredentials{
		Endpoint:        srv.URL,
		AccessKeyID:     "ak",
		AccessKeySecret: "sk",
	}, "bucket", "object", strings.NewReader("x"), 1, ossCallbackHeaders{})
	if err != nil || string(raw) != "ok" {
		t.Fatalf("putObject without pacer = %q, %v", raw, err)
	}
}

func TestOSSURLAndSignatureHelpers(t *testing.T) {
	// Virtual-hosted style for real Aliyun OSS endpoints.
	prodOSS := newOSSClient(http.DefaultClient, "", DefaultUserAgent)
	u, err := prodOSS.buildOSSObjectURL("oss-cn-shenzhen.aliyuncs.com", "fhnfile", "dir/my file.txt", "uploadId=abc")
	if err != nil {
		t.Fatalf("buildOSSObjectURL prod failed: %v", err)
	}
	if u != "https://fhnfile.oss-cn-shenzhen.aliyuncs.com/dir/my%20file.txt?uploadId=abc" {
		t.Fatalf("unexpected prod OSS URL: %s", u)
	}

	// Path-style for IP/localhost endpoints.
	localURL, err := prodOSS.buildOSSObjectURL("http://127.0.0.1:18080", "fhnfile", "a/b.bin", "")
	if err != nil {
		t.Fatalf("buildOSSObjectURL local failed: %v", err)
	}
	if localURL != "http://127.0.0.1:18080/fhnfile/a/b.bin" {
		t.Fatalf("unexpected local OSS URL: %s", localURL)
	}

	// Verify canonical headers and subresource ordering in OSS V1 signature.
	req, _ := http.NewRequest(http.MethodPost, u, nil)
	req.Header.Set("Content-Type", "application/xml")
	req.Header.Set("x-oss-callback-var", "dmFy")
	req.Header.Set("x-oss-callback", "Y2I=")
	fixedNow := time.Date(2026, 12, 9, 5, 0, 0, 0, time.UTC)
	creds := ossCredentials{
		AccessKeyID:     "AKID",
		AccessKeySecret: "SECRET",
		SecurityToken:   "STSTOK",
	}
	signOSSRequest(req, creds, "fhnfile", "dir/my file.txt", map[string]string{"uploadId": "abc", "partNumber": "2"}, fixedNow)

	expectedSTS := "POST\n\napplication/xml\nWed, 09 Dec 2026 05:00:00 GMT\n" +
		"x-oss-callback:Y2I=\n" +
		"x-oss-callback-var:dmFy\n" +
		"x-oss-security-token:STSTOK\n" +
		"/fhnfile/dir/my file.txt?partNumber=2&uploadId=abc"
	mac := hmac.New(sha1.New, []byte("SECRET"))
	_, _ = mac.Write([]byte(expectedSTS))
	wantAuth := "OSS AKID:" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if got := req.Header.Get("Authorization"); got != wantAuth {
		t.Fatalf("OSS Authorization mismatch:\ngot:  %s\nwant: %s", got, wantAuth)
	}
}

func TestParseOSSCallbackFileIDRequiresCallbackPayload(t *testing.T) {
	t.Parallel()

	if _, err := parseOSSCallbackFileID(nil, "fallback", true); err == nil {
		t.Fatal("expected error for empty callback body")
	}
	if _, err := parseOSSCallbackFileID([]byte("not-json"), "fallback", true); err == nil {
		t.Fatal("expected error for non-JSON callback body")
	}
	if _, err := parseOSSCallbackFileID([]byte(`{"state":true,"data":{}}`), "fallback", true); err == nil {
		t.Fatal("expected error when callback file_id is missing")
	}
	if id, err := parseOSSCallbackFileID([]byte(`{"state":true,"data":{"file_id":"123"}}`), "fallback", true); err != nil || id != "123" {
		t.Fatalf("valid callback = %q, %v; want 123, nil", id, err)
	}
	if id, err := parseOSSCallbackFileID(nil, "fallback", false); err != nil || id != "fallback" {
		t.Fatalf("non-callback fallback = %q, %v; want fallback, nil", id, err)
	}
}

func TestBatchDeleteAndMoveIfUnchanged(t *testing.T) {
	ctx := provider.WithFreshMetadata(context.Background())
	srv := newMock115Server(t)

	dirA := srv.seedDir("0", "dirA")
	dirB := srv.seedDir("0", "dirB")
	for i := 0; i < 5; i++ {
		srv.seedFile(dirA, fmt.Sprintf("f%d.txt", i), []byte(fmt.Sprintf("payload-%d", i)))
	}
	c := srv.newClient(t)

	entries, err := c.List(ctx, "dirA")
	if err != nil || len(entries) != 5 {
		t.Fatalf("List dirA: %v (len=%d)", err, len(entries))
	}
	byName := make(map[string]provider.RemoteEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}

	// f0 has a stale version and must be rejected; f1/f2 are deleted in one call.
	stale := byName["f0.txt"]
	stale.Size++
	errs := c.BatchDeleteIfUnchanged(ctx, []provider.BatchDeleteRequest{
		{Path: "dirA/f0.txt", Expected: stale},
		{Path: "dirA/f1.txt", Expected: byName["f1.txt"]},
		{Path: "dirA/f2.txt", Expected: byName["f2.txt"]},
	})
	if !errors.Is(errs[0], provider.ErrRemoteChanged) {
		t.Fatalf("f0 err = %v, want ErrRemoteChanged", errs[0])
	}
	if errs[1] != nil || errs[2] != nil {
		t.Fatalf("unexpected batch delete errors: %v", errs)
	}
	if srv.deleteCalls != 1 {
		t.Fatalf("delete API calls = %d, want 1 for the whole batch", srv.deleteCalls)
	}
	if _, err := c.Stat(ctx, "dirA/f0.txt"); err != nil {
		t.Fatalf("f0 should remain: %v", err)
	}

	// Move the three survivors to dirB in one request.
	survivors, err := c.List(ctx, "dirA")
	if err != nil || len(survivors) != 3 {
		t.Fatalf("List survivors: %v (len=%d)", err, len(survivors))
	}
	moveReqs := make([]provider.BatchMoveRequest, 0, len(survivors))
	for _, e := range survivors {
		moveReqs = append(moveReqs, provider.BatchMoveRequest{
			Src:      "dirA/" + e.Name,
			Dst:      "dirB/" + e.Name,
			Expected: e,
		})
	}
	results := c.BatchMoveIfUnchanged(ctx, moveReqs)
	for i, res := range results {
		if res.Err != nil {
			t.Fatalf("move %d error: %v", i, res.Err)
		}
		if res.Entry.ParentID != dirB {
			t.Fatalf("move %d returned parent %q, want %q", i, res.Entry.ParentID, dirB)
		}
	}
	if srv.moveCalls != 1 {
		t.Fatalf("move API calls = %d, want 1 for the whole batch", srv.moveCalls)
	}
	for _, e := range survivors {
		st, err := c.Stat(ctx, "dirB/"+e.Name)
		if err != nil || st.ParentID != dirB {
			t.Fatalf("Stat moved %q: %+v err=%v", e.Name, st, err)
		}
	}
}
