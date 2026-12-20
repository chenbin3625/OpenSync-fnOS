package cloud189

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// --- Stateful mock 189PC server for end-to-end driver testing ---

type mockNode struct {
	ID       string
	ParentID string
	Name     string
	IsDir    bool
	Data     []byte
	MD5      string
	ModTime  string
}

type mockUploadSession struct {
	ID             string
	ParentID       string
	FileName       string
	FileSize       int64
	SliceSize      int64
	FileMD5        string
	SliceMD5       string
	LazyCheck      bool
	FileDataExists bool
	Parts          map[int][]byte
	Committed      bool
}

type mockBatchJob struct {
	Type     string
	Polls    int
	Conflict bool
	Resolved bool
	Done     bool
	Failed   bool
	Target   string
	Pending  []batchTaskInfo
}

type mock189Server struct {
	t *testing.T

	srv *httptest.Server

	rsaPriv *rsa.PrivateKey
	rsaPub  string // base64 PKIX DER

	mu sync.Mutex

	// Auth state
	validSessionKey          string
	validSessionSecret       string
	validFamilySessionKey    string
	validFamilySessionSecret string
	validAccessToken         string
	validRefreshToken        string
	expectedUsername         string
	expectedPassword         string
	requireSecondAuth        bool
	expectedSMSCode          string
	issuedDeviceID           string

	// Injected behaviors
	failNextSessionCount  int
	invalidOpenTokenOnce  bool
	rateLimitNextHTTP429  bool
	rateLimitNextPartPut  bool
	rateLimitNextDownload bool
	rateLimitRetryAfter   string
	dayFlowOverLimitOnce  bool
	ignoreRangeOnce       bool
	conflictOnNextMove    bool
	batchPollsBeforeDone  int
	// moveOutcomes is consumed once per MOVE task: "applied-failed" applies the
	// move but reports failedCount=1, "rejected" reports failure without moving.
	moveOutcomes []string
	// renameHook runs under mu before a rename; returning true fails it.
	renameHook func(id, newName string) bool

	// Counters
	listCalls          atomic.Int32
	initUploadCalls    atomic.Int32
	getUploadURLCalls  atomic.Int32
	partPutCalls       atomic.Int32
	commitUploadCalls  atomic.Int32
	refreshTokenCalls  atomic.Int32
	getSessionCalls    atomic.Int32
	renameFileCalls    atomic.Int32
	renameFolderCalls  atomic.Int32
	batchCreateCalls   atomic.Int32
	batchCheckCalls    atomic.Int32
	batchManageCalls   atomic.Int32
	lastRangeHeader    string
	lastCommitOperType string
	lastInitParams     map[string]string
	lastCommitParams   map[string]string
	lastLoginUsername  string
	lastLoginPassword  string
	lastSecondAuthSMS  string
	lastPartPutHeader  http.Header

	// Filesystem state (keyed by node ID)
	nextID       int64
	familyID     string
	nodes        map[string]*mockNode
	rapidStore   map[string][]byte // "FILEMD5|SLICEMD5" -> content
	uploads      map[string]*mockUploadSession
	batchJobs    map[string]*mockBatchJob
	redirectHits atomic.Int32
}

func newMock189Server(t *testing.T) *mock189Server {
	t.Helper()

	priv, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal pubkey: %v", err)
	}

	m := &mock189Server{
		t:                        t,
		rsaPriv:                  priv,
		rsaPub:                   base64.StdEncoding.EncodeToString(pubDER),
		validSessionKey:          "sk-personal-001",
		validSessionSecret:       "0123456789abcdef0123456789abcdef",
		validFamilySessionKey:    "sk-family-001",
		validFamilySessionSecret: "fedcba9876543210fedcba9876543210",
		validAccessToken:         "at-001",
		validRefreshToken:        "rt-001",
		expectedUsername:         "13800138000",
		expectedPassword:         "secret-pass-189",
		expectedSMSCode:          "654321",
		issuedDeviceID:           "dev-cookie-999",
		familyID:                 "fam-778899",
		nextID:                   1000,
		nodes:                    make(map[string]*mockNode),
		rapidStore:               make(map[string][]byte),
		uploads:                  make(map[string]*mockUploadSession),
		batchJobs:                make(map[string]*mockBatchJob),
		batchPollsBeforeDone:     1,
	}

	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mock189Server) url() string { return m.srv.URL }

func (m *mock189Server) nextNodeID() string {
	m.nextID++
	return strconv.FormatInt(m.nextID, 10)
}

func (m *mock189Server) addFolder(parentID, name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextNodeID()
	m.nodes[id] = &mockNode{
		ID:       id,
		ParentID: parentID,
		Name:     name,
		IsDir:    true,
		ModTime:  "2026-08-11 10:37:18",
	}
	return id
}

func (m *mock189Server) addFile(parentID, name string, data []byte, modTime string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextNodeID()
	if modTime == "" {
		modTime = "2026-08-11 10:37:18"
	}
	sum := md5.Sum(data)
	m.nodes[id] = &mockNode{
		ID:       id,
		ParentID: parentID,
		Name:     name,
		IsDir:    false,
		Data:     append([]byte(nil), data...),
		MD5:      strings.ToUpper(hex.EncodeToString(sum[:])),
		ModTime:  modTime,
	}
	return id
}

func (m *mock189Server) seedRapidContent(data []byte, sliceSize int64) {
	sum, err := computeUploadHashes(context.Background(), bytes.NewReader(data), int64(len(data)), sliceSize)
	if err != nil {
		m.t.Fatalf("computeUploadHashes: %v", err)
	}
	m.mu.Lock()
	m.rapidStore[sum.FileMD5Upper+"|"+sum.SliceMD5Upper] = append([]byte(nil), data...)
	m.mu.Unlock()
}

func (m *mock189Server) rsaDecrypt(val string) (string, error) {
	trimmed := strings.TrimPrefix(val, "{NRP}")
	raw, err := hex.DecodeString(trimmed)
	if err != nil {
		return "", err
	}
	plain, err := rsa.DecryptPKCS1v15(rand.Reader, m.rsaPriv, raw)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func (m *mock189Server) verifySignature(r *http.Request, isFamily bool) (secret string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.failNextSessionCount > 0 {
		m.failNextSessionCount--
		return "", false
	}

	sk := r.Header.Get("SessionKey")
	var expectedKey, expectedSecret string
	if isFamily {
		expectedKey = m.validFamilySessionKey
		expectedSecret = m.validFamilySessionSecret
	} else {
		expectedKey = m.validSessionKey
		expectedSecret = m.validSessionSecret
	}
	// Also allow fallback if client only has family session key.
	if sk != expectedKey {
		if !isFamily && sk == m.validFamilySessionKey {
			expectedKey = m.validFamilySessionKey
			expectedSecret = m.validFamilySessionSecret
		} else {
			return "", false
		}
	}

	dateHdr := r.Header.Get("Date")
	encParams := r.URL.Query().Get("params")
	wantSig := signatureOfHmac(expectedSecret, expectedKey, r.Method, m.srv.URL+r.URL.Path, dateHdr, encParams)
	if r.Header.Get("Signature") != wantSig {
		m.t.Errorf("invalid HMAC signature for %s %s: got %q, want %q", r.Method, r.URL.Path, r.Header.Get("Signature"), wantSig)
		return "", false
	}
	return expectedSecret, true
}

func decodeQueryKV(s string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(s, "&") {
		if k, v, ok := strings.Cut(part, "="); ok {
			out[k] = v
		}
	}
	return out
}

func (m *mock189Server) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	if m.rateLimitNextPartPut && strings.HasPrefix(r.URL.Path, "/upload-part/") {
		m.rateLimitNextPartPut = false
		ra := m.rateLimitRetryAfter
		m.mu.Unlock()
		if ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":"TooManyRequests","msg":"part rate limited"}`))
		return
	}
	if m.rateLimitNextDownload && strings.HasPrefix(r.URL.Path, "/cdn-file/") {
		m.rateLimitNextDownload = false
		ra := m.rateLimitRetryAfter
		m.mu.Unlock()
		if ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":"TooManyRequests","msg":"download rate limited"}`))
		return
	}
	if m.rateLimitNextHTTP429 {
		m.rateLimitNextHTTP429 = false
		ra := m.rateLimitRetryAfter
		m.mu.Unlock()
		if ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":"TooManyRequests","msg":"rate limited"}`))
		return
	}
	if m.dayFlowOverLimitOnce {
		m.dayFlowOverLimitOnce = false
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":"UserDayFlowOverLimited","msg":"sessionKey=abc,data flow is out"}`))
		return
	}
	m.mu.Unlock()

	switch r.URL.Path {
	// --- Auth endpoints ---
	case "/api/portal/unifyLoginForPC.action":
		http.Redirect(w, r, m.srv.URL+"/loginPage?lt=LT-TEST-01&reqId=REQ-TEST-01", http.StatusFound)
		return
	case "/loginPage":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html>login page</html>"))
		return
	case "/api/logbox/oauth2/appConf.do":
		if r.Header.Get("lt") != "LT-TEST-01" || r.Header.Get("REQID") != "REQ-TEST-01" || r.Header.Get("user-finger") == "" {
			http.Error(w, "missing login headers", http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]any{
			"result": "0",
			"data": map[string]any{
				"paramId":     "PARAM-ID-01",
				"accountType": "02",
			},
		})
		return
	case "/api/logbox/config/encryptConf.do":
		writeJSON(w, map[string]any{
			"result": 0,
			"data": map[string]any{
				"pre":    "{NRP}",
				"pubKey": m.rsaPub,
			},
		})
		return
	case "/api/logbox/oauth2/needcaptcha.do":
		_, _ = w.Write([]byte("0"))
		return
	case "/api/logbox/oauth2/loginSubmit.do":
		_ = r.ParseForm()
		user, err1 := m.rsaDecrypt(r.FormValue("userName"))
		pass, err2 := m.rsaDecrypt(r.FormValue("password"))
		if err1 != nil || err2 != nil {
			writeJSON(w, map[string]any{"result": -1, "msg": "rsa decrypt failed"})
			return
		}
		m.mu.Lock()
		m.lastLoginUsername = user
		m.lastLoginPassword = pass
		wantUser, wantPass := m.expectedUsername, m.expectedPassword
		needSecond := m.requireSecondAuth
		devID := m.issuedDeviceID
		m.mu.Unlock()

		if user != wantUser || pass != wantPass {
			writeJSON(w, map[string]any{"result": -2, "msg": "invalid credentials"})
			return
		}
		if needSecond {
			writeJSON(w, map[string]any{
				"result": secondDeviceAuthResult,
				"msg":    "second device auth required",
				"mobile": "enc-mobile-138",
			})
			return
		}
		http.SetCookie(w, &http.Cookie{Name: deviceIDCookie, Value: devID, Path: "/"})
		writeJSON(w, map[string]any{
			"result": 0,
			"toUrl":  m.srv.URL + "/redirectSuccess?ticket=ok",
		})
		return
	case "/api/logbox/oauth2/sendSmsCodeForSecondAuth.do":
		writeJSON(w, map[string]any{"result": 0, "msg": "sms sent"})
		return
	case "/api/logbox/oauth2/submitForSecondAuth.do":
		_ = r.ParseForm()
		sms, err := m.rsaDecrypt(r.FormValue("epd"))
		if err != nil {
			writeJSON(w, map[string]any{"result": -1, "msg": "invalid epd"})
			return
		}
		m.mu.Lock()
		m.lastSecondAuthSMS = sms
		wantSMS := m.expectedSMSCode
		devID := m.issuedDeviceID
		m.mu.Unlock()
		if sms != wantSMS {
			writeJSON(w, map[string]any{"result": -3, "msg": "wrong sms code"})
			return
		}
		http.SetCookie(w, &http.Cookie{Name: deviceIDCookie, Value: devID, Path: "/"})
		writeJSON(w, map[string]any{
			"result": 0,
			"toUrl":  m.srv.URL + "/redirectSuccess?ticket=sms-ok",
		})
		return
	case "/api/oauth2/refreshToken.do":
		m.refreshTokenCalls.Add(1)
		_ = r.ParseForm()
		rt := r.FormValue("refreshToken")
		m.mu.Lock()
		validRT := m.validRefreshToken
		if rt != validRT {
			m.mu.Unlock()
			writeJSON(w, map[string]any{"result": -100, "msg": "invalid refresh token"})
			return
		}
		m.validAccessToken = "at-refreshed-" + strconv.Itoa(int(m.refreshTokenCalls.Load()))
		m.validRefreshToken = "rt-refreshed-" + strconv.Itoa(int(m.refreshTokenCalls.Load()))
		at, newRT := m.validAccessToken, m.validRefreshToken
		m.mu.Unlock()
		writeJSON(w, map[string]any{
			"result":       0,
			"accessToken":  at,
			"refreshToken": newRT,
			"expiresIn":    7200,
		})
		return
	case "/getSessionForPC.action":
		m.getSessionCalls.Add(1)
		q := r.URL.Query()
		m.mu.Lock()
		if q.Get("redirectURL") != "" {
			resp := map[string]any{
				"res_code":            0,
				"loginName":           "13800138000@189.cn",
				"accessToken":         m.validAccessToken,
				"refreshToken":        m.validRefreshToken,
				"sessionKey":          m.validSessionKey,
				"sessionSecret":       m.validSessionSecret,
				"familySessionKey":    m.validFamilySessionKey,
				"familySessionSecret": m.validFamilySessionSecret,
			}
			m.mu.Unlock()
			writeJSON(w, resp)
			return
		}
		if m.invalidOpenTokenOnce {
			m.invalidOpenTokenOnce = false
			m.mu.Unlock()
			writeJSON(w, map[string]any{
				"res_code":    userInvalidOpenTokenError,
				"res_message": "open token invalid",
			})
			return
		}
		if q.Get("accessToken") != m.validAccessToken {
			m.mu.Unlock()
			writeJSON(w, map[string]any{
				"res_code":    userInvalidOpenTokenError,
				"res_message": "access token mismatch",
			})
			return
		}
		m.validSessionKey = "sk-personal-refreshed-" + strconv.Itoa(int(m.getSessionCalls.Load()))
		m.validFamilySessionKey = "sk-family-refreshed-" + strconv.Itoa(int(m.getSessionCalls.Load()))
		resp := map[string]any{
			"res_code":            0,
			"loginName":           "13800138000@189.cn",
			"sessionKey":          m.validSessionKey,
			"sessionSecret":       m.validSessionSecret,
			"familySessionKey":    m.validFamilySessionKey,
			"familySessionSecret": m.validFamilySessionSecret,
		}
		m.mu.Unlock()
		writeJSON(w, resp)
		return

	// --- Signed API endpoints ---
	case "/portal/getUserSizeInfo.action":
		if _, ok := m.verifySignature(r, false); !ok {
			writeJSON(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "invalid session"})
			return
		}
		writeJSON(w, map[string]any{
			"res_code": 0,
			"account":  "13800138000@189.cn",
			"cloudCapacityInfo": map[string]any{
				"totalSize": int64(10 << 30),
				"usedSize":  int64(2 << 30),
				"freeSize":  int64(8 << 30),
			},
			"familyCapacityInfo": map[string]any{
				"totalSize": int64(20 << 30),
				"usedSize":  int64(5 << 30),
				"freeSize":  int64(15 << 30),
			},
		})
		return

	case "/family/manage/getFamilyList.action":
		if _, ok := m.verifySignature(r, true); !ok {
			writeJSON(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "invalid family session"})
			return
		}
		writeJSON(w, map[string]any{
			"familyInfoResp": []map[string]any{
				{"familyId": m.familyID, "remarkName": "13800138000", "type": 1},
			},
		})
		return

	case "/listFiles.action", "/family/file/listFiles.action":
		isFamily := strings.HasPrefix(r.URL.Path, "/family/")
		if _, ok := m.verifySignature(r, isFamily); !ok {
			writeJSON(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "invalid session"})
			return
		}
		m.listCalls.Add(1)
		q := r.URL.Query()
		folderID := q.Get("folderId")
		pageNum, _ := strconv.Atoi(q.Get("pageNum"))
		pageSize, _ := strconv.Atoi(q.Get("pageSize"))
		if pageNum < 1 {
			pageNum = 1
		}
		if pageSize < 1 {
			pageSize = 1000
		}

		m.mu.Lock()
		var children []*mockNode
		for _, n := range m.nodes {
			if n.ParentID == folderID {
				children = append(children, n)
			}
		}
		sort.Slice(children, func(i, j int) bool {
			if children[i].IsDir != children[j].IsDir {
				return children[i].IsDir
			}
			return children[i].Name < children[j].Name
		})
		total := len(children)
		start := (pageNum - 1) * pageSize
		end := start + pageSize
		if start > total {
			start = total
		}
		if end > total {
			end = total
		}
		pageItems := children[start:end]

		var folders []map[string]any
		var files []map[string]any
		for _, n := range pageItems {
			if n.IsDir {
				folders = append(folders, map[string]any{
					"id":         n.ID,
					"parentId":   n.ParentID,
					"name":       n.Name,
					"lastOpTime": n.ModTime,
					"createDate": n.ModTime,
				})
			} else {
				files = append(files, map[string]any{
					"id":         n.ID,
					"parentId":   n.ParentID,
					"name":       n.Name,
					"size":       int64(len(n.Data)),
					"md5":        n.MD5,
					"lastOpTime": n.ModTime,
					"createDate": n.ModTime,
				})
			}
		}
		m.mu.Unlock()

		writeJSON(w, map[string]any{
			"res_code": 0,
			"fileListAO": map[string]any{
				"count":      total,
				"folderList": folders,
				"fileList":   files,
			},
		})
		return

	case "/createFolder.action", "/family/file/createFolder.action":
		isFamily := strings.HasPrefix(r.URL.Path, "/family/")
		if _, ok := m.verifySignature(r, isFamily); !ok {
			writeJSON(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "invalid session"})
			return
		}
		q := r.URL.Query()
		parentID := q.Get("parentFolderId")
		if isFamily {
			parentID = q.Get("parentId")
		}
		name := q.Get("folderName")

		m.mu.Lock()
		for _, n := range m.nodes {
			if n.ParentID == parentID && n.Name == name {
				m.mu.Unlock()
				writeJSON(w, map[string]any{"res_code": "FolderAlreadyExists", "res_message": "folder already exists"})
				return
			}
		}
		id := m.nextNodeID()
		m.nodes[id] = &mockNode{
			ID:       id,
			ParentID: parentID,
			Name:     name,
			IsDir:    true,
			ModTime:  "2026-08-11 10:37:18",
		}
		m.mu.Unlock()

		writeJSON(w, map[string]any{
			"res_code":   0,
			"id":         id,
			"parentId":   parentID,
			"name":       name,
			"lastOpTime": "2026-08-11 10:37:18",
			"createDate": "2026-08-11 10:37:18",
		})
		return

	case "/getFileDownloadUrl.action", "/family/file/getFileDownloadUrl.action":
		isFamily := strings.HasPrefix(r.URL.Path, "/family/")
		if _, ok := m.verifySignature(r, isFamily); !ok {
			writeJSON(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "invalid session"})
			return
		}
		fileID := r.URL.Query().Get("fileId")
		m.mu.Lock()
		_, exists := m.nodes[fileID]
		m.mu.Unlock()
		if !exists {
			writeJSON(w, map[string]any{"res_code": "FileNotFound", "res_message": "file not found"})
			return
		}
		writeJSON(w, map[string]any{
			"res_code":        0,
			"fileDownloadUrl": m.srv.URL + "/dl-redirect?fileId=" + fileID + "&amp;sig=abc",
		})
		return

	case "/dl-redirect":
		m.redirectHits.Add(1)
		fileID := r.URL.Query().Get("fileId")
		http.Redirect(w, r, m.srv.URL+"/cdn-file/"+fileID, http.StatusFound)
		return

	case "/renameFile.action", "/family/file/renameFile.action":
		isFamily := strings.HasPrefix(r.URL.Path, "/family/")
		if _, ok := m.verifySignature(r, isFamily); !ok {
			writeJSON(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "invalid session"})
			return
		}
		m.renameFileCalls.Add(1)
		q := r.URL.Query()
		id := q.Get("fileId")
		newName := q.Get("destFileName")
		m.handleRename(w, id, newName)
		return

	case "/renameFolder.action", "/family/file/renameFolder.action":
		isFamily := strings.HasPrefix(r.URL.Path, "/family/")
		if _, ok := m.verifySignature(r, isFamily); !ok {
			writeJSON(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "invalid session"})
			return
		}
		m.renameFolderCalls.Add(1)
		q := r.URL.Query()
		id := q.Get("folderId")
		newName := q.Get("destFolderName")
		m.handleRename(w, id, newName)
		return

	case "/batch/createBatchTask.action":
		_ = r.ParseForm()
		isFamily := r.FormValue("familyId") != ""
		if _, ok := m.verifySignature(r, isFamily); !ok {
			writeJSON(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "invalid session"})
			return
		}
		m.batchCreateCalls.Add(1)
		taskType := r.FormValue("type")
		targetFolderID := r.FormValue("targetFolderId")
		var infos []batchTaskInfo
		_ = json.Unmarshal([]byte(r.FormValue("taskInfos")), &infos)

		m.mu.Lock()
		taskID := "task-" + m.nextNodeID()
		job := &mockBatchJob{Type: taskType}
		if taskType == "MOVE" && m.conflictOnNextMove {
			m.conflictOnNextMove = false
			job.Conflict = true
		}

		outcome := ""
		if taskType == "MOVE" && len(m.moveOutcomes) > 0 {
			outcome = m.moveOutcomes[0]
			m.moveOutcomes = m.moveOutcomes[1:]
		}
		for _, info := range infos {
			switch taskType {
			case "DELETE":
				delete(m.nodes, info.FileID)
			case "MOVE":
				if outcome != "" {
					job.Failed = true
				}
				if outcome == "rejected" {
					continue
				}
				n, ok := m.nodes[info.FileID]
				if !ok {
					continue
				}
				if job.Conflict || m.childByNameLocked(targetFolderID, n.Name, n.ID) != nil {
					// Real 189PC holds name conflicts until manageBatchTask decides.
					job.Conflict = true
					job.Target = targetFolderID
					job.Pending = append(job.Pending, info)
					continue
				}
				n.ParentID = targetFolderID
			}
		}
		m.batchJobs[taskID] = job
		m.mu.Unlock()

		writeJSON(w, map[string]any{"res_code": 0, "taskId": taskID})
		return

	case "/batch/checkBatchTask.action":
		if _, ok := m.verifySignature(r, false); !ok {
			writeJSON(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "invalid session"})
			return
		}
		m.batchCheckCalls.Add(1)
		_ = r.ParseForm()
		taskID := r.FormValue("taskId")
		m.mu.Lock()
		job, ok := m.batchJobs[taskID]
		if !ok {
			m.mu.Unlock()
			writeJSON(w, map[string]any{"res_code": "TaskNotFound", "res_message": "task not found"})
			return
		}
		job.Polls++
		status := 3
		if job.Conflict && !job.Resolved {
			status = 2
		} else if job.Polls >= m.batchPollsBeforeDone {
			status = 4
			job.Done = true
		}
		succeeded, failed := 1, 0
		if job.Failed {
			succeeded, failed = 0, 1
		}
		m.mu.Unlock()
		writeJSON(w, map[string]any{
			"taskId":         taskID,
			"taskStatus":     status,
			"successedCount": succeeded,
			"failedCount":    failed,
		})
		return

	case "/batch/manageBatchTask.action":
		if _, ok := m.verifySignature(r, false); !ok {
			writeJSON(w, map[string]any{"errorCode": "InvalidSessionKey", "errorMsg": "invalid session"})
			return
		}
		m.batchManageCalls.Add(1)
		_ = r.ParseForm()
		taskID := r.FormValue("taskId")
		var infos []batchTaskInfo
		_ = json.Unmarshal([]byte(r.FormValue("taskInfos")), &infos)
		m.mu.Lock()
		if job, ok := m.batchJobs[taskID]; ok {
			job.Resolved = true
			for _, info := range infos {
				n, ok := m.nodes[info.FileID]
				if !ok || job.Target == "" {
					continue
				}
				if info.DealWay == 3 { // overwrite: the conflicting target is destroyed
					if victim := m.childByNameLocked(job.Target, n.Name, n.ID); victim != nil {
						delete(m.nodes, victim.ID)
					}
					n.ParentID = job.Target
				}
			}
		}
		m.mu.Unlock()
		writeJSON(w, map[string]any{"res_code": 0})
		return

	// --- Upload endpoints ---
	case "/person/initMultiUpload", "/family/initMultiUpload":
		isFamily := strings.HasPrefix(r.URL.Path, "/family/")
		secret, ok := m.verifySignature(r, isFamily)
		if !ok {
			writeJSON(w, map[string]any{"code": "InvalidSessionKey", "msg": "invalid session"})
			return
		}
		m.initUploadCalls.Add(1)
		plain, err := aesECBDecrypt(r.URL.Query().Get("params"), secret[:16])
		if err != nil {
			http.Error(w, "aes decrypt failed: "+err.Error(), http.StatusBadRequest)
			return
		}
		kv := decodeQueryKV(plain)
		fileName, _ := url.QueryUnescape(kv["fileName"])
		fileSize, _ := strconv.ParseInt(kv["fileSize"], 10, 64)
		sliceSize, _ := strconv.ParseInt(kv["sliceSize"], 10, 64)

		m.mu.Lock()
		m.lastInitParams = kv
		upID := "up-" + m.nextNodeID()
		sess := &mockUploadSession{
			ID:        upID,
			ParentID:  kv["parentFolderId"],
			FileName:  fileName,
			FileSize:  fileSize,
			SliceSize: sliceSize,
			FileMD5:   kv["fileMd5"],
			SliceMD5:  kv["sliceMd5"],
			LazyCheck: kv["lazyCheck"] == "1",
			Parts:     make(map[int][]byte),
		}
		fileDataExists := 0
		if !sess.LazyCheck && sess.FileMD5 != "" {
			if _, exists := m.rapidStore[sess.FileMD5+"|"+sess.SliceMD5]; exists {
				fileDataExists = 1
				sess.FileDataExists = true
			}
		}
		m.uploads[upID] = sess
		m.mu.Unlock()

		writeJSON(w, map[string]any{
			"code": "SUCCESS",
			"data": map[string]any{
				"uploadType":     1,
				"uploadHost":     m.srv.URL,
				"uploadFileId":   upID,
				"fileDataExists": fileDataExists,
			},
		})
		return

	case "/person/getMultiUploadUrls", "/family/getMultiUploadUrls":
		isFamily := strings.HasPrefix(r.URL.Path, "/family/")
		secret, ok := m.verifySignature(r, isFamily)
		if !ok {
			writeJSON(w, map[string]any{"code": "InvalidSessionKey", "msg": "invalid session"})
			return
		}
		m.getUploadURLCalls.Add(1)
		plain, err := aesECBDecrypt(r.URL.Query().Get("params"), secret[:16])
		if err != nil {
			http.Error(w, "aes decrypt failed: "+err.Error(), http.StatusBadRequest)
			return
		}
		kv := decodeQueryKV(plain)
		upID := kv["uploadFileId"]
		partInfos := strings.Split(kv["partInfo"], ",")
		urlsMap := make(map[string]any, len(partInfos))
		for _, pi := range partInfos {
			numStr, md5B64, _ := strings.Cut(pi, "-")
			urlsMap["partNumber_"+numStr] = map[string]any{
				"requestURL":    fmt.Sprintf("%s/upload-part/%s/%s", m.srv.URL, upID, numStr),
				"requestHeader": fmt.Sprintf("Content-MD5=%s&X-Test-Part=%s", md5B64, numStr),
			}
		}
		writeJSON(w, map[string]any{
			"code":       "SUCCESS",
			"uploadUrls": urlsMap,
		})
		return

	case "/person/commitMultiUploadFile", "/family/commitMultiUploadFile":
		isFamily := strings.HasPrefix(r.URL.Path, "/family/")
		secret, ok := m.verifySignature(r, isFamily)
		if !ok {
			writeJSON(w, map[string]any{"code": "InvalidSessionKey", "msg": "invalid session"})
			return
		}
		m.commitUploadCalls.Add(1)
		plain, err := aesECBDecrypt(r.URL.Query().Get("params"), secret[:16])
		if err != nil {
			http.Error(w, "aes decrypt failed: "+err.Error(), http.StatusBadRequest)
			return
		}
		kv := decodeQueryKV(plain)
		upID := kv["uploadFileId"]

		m.mu.Lock()
		m.lastCommitOperType = kv["opertype"]
		m.lastCommitParams = kv
		sess, ok := m.uploads[upID]
		if !ok {
			m.mu.Unlock()
			writeJSON(w, map[string]any{"code": "UploadNotFound", "msg": "upload session not found"})
			return
		}

		var assembled []byte
		if sess.FileDataExists {
			assembled = append([]byte(nil), m.rapidStore[sess.FileMD5+"|"+sess.SliceMD5]...)
		} else {
			partNums := make([]int, 0, len(sess.Parts))
			for pn := range sess.Parts {
				partNums = append(partNums, pn)
			}
			sort.Ints(partNums)
			for _, pn := range partNums {
				assembled = append(assembled, sess.Parts[pn]...)
			}
		}

		if kv["opertype"] == "3" {
			// Overwrite existing file with the same name in parent folder.
			for id, n := range m.nodes {
				if n.ParentID == sess.ParentID && n.Name == sess.FileName && !n.IsDir {
					delete(m.nodes, id)
				}
			}
		}

		sum := md5.Sum(assembled)
		md5Upper := strings.ToUpper(hex.EncodeToString(sum[:]))
		fileID := m.nextNodeID()
		m.nodes[fileID] = &mockNode{
			ID:       fileID,
			ParentID: sess.ParentID,
			Name:     sess.FileName,
			IsDir:    false,
			Data:     assembled,
			MD5:      md5Upper,
			ModTime:  "2026-08-11 10:37:18",
		}
		sess.Committed = true
		m.mu.Unlock()

		writeJSON(w, map[string]any{
			"code": "SUCCESS",
			"file": map[string]any{
				"userFileId": fileID,
				"fileName":   sess.FileName,
				"fileSize":   int64(len(assembled)),
				"fileMd5":    md5Upper,
				"createDate": "2026-08-11 10:37:18",
			},
		})
		return
	}

	// Dynamic prefix routes: /cdn-file/<id> and /upload-part/<upID>/<partNum>
	if strings.HasPrefix(r.URL.Path, "/cdn-file/") {
		fileID := strings.TrimPrefix(r.URL.Path, "/cdn-file/")
		m.mu.Lock()
		n, ok := m.nodes[fileID]
		ignoreRange := m.ignoreRangeOnce
		m.ignoreRangeOnce = false
		m.lastRangeHeader = r.Header.Get("Range")
		m.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		rng := r.Header.Get("Range")
		if rng != "" && !ignoreRange {
			// Parse "bytes=<start>-"
			startStr := strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-")
			start, err := strconv.ParseInt(startStr, 10, 64)
			if err != nil || start < 0 || start >= int64(len(n.Data)) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(n.Data[start:])
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(n.Data)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/upload-part/") {
		rest := strings.TrimPrefix(r.URL.Path, "/upload-part/")
		upID, partStr, _ := strings.Cut(rest, "/")
		partNum, _ := strconv.Atoi(partStr)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		m.partPutCalls.Add(1)
		m.mu.Lock()
		m.lastPartPutHeader = r.Header.Clone()
		if sess, ok := m.uploads[upID]; ok {
			sess.Parts[partNum] = body
		}
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}

	http.NotFound(w, r)
}

func (m *mock189Server) childByNameLocked(parentID, name, exceptID string) *mockNode {
	for id, n := range m.nodes {
		if id != exceptID && n.ParentID == parentID && n.Name == name {
			return n
		}
	}
	return nil
}

func (m *mock189Server) handleRename(w http.ResponseWriter, id, newName string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[id]
	if !ok {
		writeJSON(w, map[string]any{"res_code": "FileNotFound", "res_message": "not found"})
		return
	}
	if m.renameHook != nil && m.renameHook(id, newName) {
		writeJSON(w, map[string]any{"res_code": "InternalError", "res_message": "injected rename failure"})
		return
	}
	for otherID, other := range m.nodes {
		if otherID != id && other.ParentID == n.ParentID && other.Name == newName {
			writeJSON(w, map[string]any{"res_code": "FileAlreadyExists", "res_message": "already exists"})
			return
		}
	}
	n.Name = newName
	writeJSON(w, map[string]any{
		"res_code":   0,
		"id":         n.ID,
		"parentId":   n.ParentID,
		"name":       n.Name,
		"size":       int64(len(n.Data)),
		"md5":        n.MD5,
		"lastOpTime": n.ModTime,
		"createDate": n.ModTime,
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	_ = json.NewEncoder(w).Encode(v)
}

func newTestClient(t *testing.T, m *mock189Server, extra ...func(*provider.Cloud189Options)) *Client {
	t.Helper()
	opts := provider.Cloud189Options{
		SessionKey:    m.validSessionKey,
		SessionSecret: m.validSessionSecret,
		AccessToken:   m.validAccessToken,
		RefreshToken:  m.validRefreshToken,
		RapidUpload:   true,
		RateLimitQPS:  1000,
		APIBaseURL:    m.url(),
		AuthBaseURL:   m.url(),
		UploadBaseURL: m.url(),
	}
	for _, fn := range extra {
		fn(&opts)
	}
	c, err := NewClient(opts)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c.batchPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// mockUploadSource implements provider.UploadSource + io.Reader to verify
// unthrottled hashing and progress reporting.
type mockUploadSource struct {
	data          []byte
	reader        *bytes.Reader
	unthrottled   atomic.Int32
	throttleCalls atomic.Int32
	throttledSum  atomic.Int64
	progressSum   atomic.Int64
}

func newMockUploadSource(data []byte) *mockUploadSource {
	return &mockUploadSource{
		data:   data,
		reader: bytes.NewReader(data),
	}
}

func (s *mockUploadSource) Read(p []byte) (int, error) {
	return s.reader.Read(p)
}

func (s *mockUploadSource) UnthrottledReaderAt() io.ReaderAt {
	s.unthrottled.Add(1)
	return bytes.NewReader(s.data)
}

func (s *mockUploadSource) ThrottleBytes(_ context.Context, n int) error {
	s.throttleCalls.Add(1)
	s.throttledSum.Add(int64(n))
	return nil
}

func (s *mockUploadSource) ReportProgress(delta int64) {
	s.progressSum.Add(delta)
}

// --- Unit Tests ---

func TestCryptoAndSliceSize(t *testing.T) {
	// HMAC-SHA1 signature determinism & params inclusion.
	sigNoParams := signatureOfHmac("secret1234567890", "sessKey", "GET", "https://api.cloud.189.cn/listFiles.action?x=1", "Tue, 11 Aug 2026 10:37:18 GMT", "")
	sigWithParams := signatureOfHmac("secret1234567890", "sessKey", "GET", "https://api.cloud.189.cn/listFiles.action?x=1", "Tue, 11 Aug 2026 10:37:18 GMT", "ABCDEF")
	if len(sigNoParams) != 40 || sigNoParams != strings.ToUpper(sigNoParams) {
		t.Fatalf("unexpected HMAC-SHA1 hex: %q", sigNoParams)
	}
	if sigNoParams == sigWithParams {
		t.Fatalf("signature with params must differ from signature without params")
	}

	// AES-ECB round-trip.
	key := "0123456789abcdef"
	plain := (params{"fileName": "test.txt", "fileSize": "123", "parentFolderId": "-11"}).Encode()
	if plain != "fileName=test.txt&fileSize=123&parentFolderId=-11" {
		t.Fatalf("unexpected sorted params: %q", plain)
	}
	enc, err := aesECBEncrypt(plain, key)
	if err != nil {
		t.Fatalf("aesECBEncrypt: %v", err)
	}
	dec, err := aesECBDecrypt(enc, key)
	if err != nil {
		t.Fatalf("aesECBDecrypt: %v", err)
	}
	if dec != plain {
		t.Fatalf("aesECB round-trip mismatch: got %q, want %q", dec, plain)
	}

	// AES-CBC encryption.
	cbcHex, err := aesCBCEncrypt("hello world", key, "fedcba9876543210")
	if err != nil || len(cbcHex) != 32 {
		t.Fatalf("aesCBCEncrypt failed: %q, err=%v", cbcHex, err)
	}

	// RSA PKCS#1 v1.5 encryption round-trip.
	priv, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pemStr := fmt.Sprintf("-----BEGIN PUBLIC KEY-----\n%s\n-----END PUBLIC KEY-----", base64.StdEncoding.EncodeToString(pubDER))
	rsaHex, err := rsaEncrypt(pemStr, "my-secret-password")
	if err != nil {
		t.Fatalf("rsaEncrypt: %v", err)
	}
	rawEnc, _ := hex.DecodeString(rsaHex)
	rawPlain, err := rsa.DecryptPKCS1v15(rand.Reader, priv, rawEnc)
	if err != nil || string(rawPlain) != "my-secret-password" {
		t.Fatalf("rsa decrypt mismatch: %q, err=%v", string(rawPlain), err)
	}

	// Slice size rules.
	const tenMiB int64 = 10 << 20
	cases := []struct {
		size int64
		want int64
	}{
		{0, tenMiB},
		{1, tenMiB},
		{tenMiB * 999, tenMiB},
		{tenMiB*999 + 1, 2 * tenMiB},
		{tenMiB * 2 * 999, 2 * tenMiB},
		{tenMiB*2*999 + 1, 5 * tenMiB},
		{100 << 30, 6 * tenMiB},
	}
	for _, tc := range cases {
		if got := calcSliceSize(tc.size); got != tc.want {
			t.Fatalf("calcSliceSize(%d) = %d, want %d", tc.size, got, tc.want)
		}
	}
}

func TestCloud189TimeUnmarshal(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  time.Time
	}{
		{"numeric", `"2026-08-11 10:37:18"`, time.Date(2026, 8, 11, 10, 37, 18, 0, cnLoc)},
		{"legacy month", `"Aug 11, 2026 10:37:18 PM"`, time.Date(2026, 8, 11, 22, 37, 18, 0, cnLoc)},
		{"comma with tz", `"Aug 11, 2026, 10:37:18 PM +08"`, time.Date(2026, 8, 11, 22, 37, 18, 0, cnLoc)},
		{"comma no tz", `"Aug 11, 2026, 10:37:18 PM"`, time.Date(2026, 8, 11, 22, 37, 18, 0, cnLoc)},
		{"narrow nbsp", "\"Aug 12, 2026, 12:35:41\u202fAM +08\"", time.Date(2026, 8, 12, 0, 35, 41, 0, cnLoc)},
		{"nbsp", "\"Aug 12, 2026, 12:35:41\u00a0AM +08\"", time.Date(2026, 8, 12, 0, 35, 41, 0, cnLoc)},
		{"json escaped narrow nbsp", `"Sep 4, 2026, 10:59:33\u202fPM +08"`, time.Date(2026, 9, 4, 22, 59, 33, 0, cnLoc)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var tm cloud189Time
			if err := json.Unmarshal([]byte(tc.input), &tm); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.input, err)
			}
			if !tc.want.Equal(tm.Time()) {
				t.Fatalf("got %v, want %v", tm.Time(), tc.want)
			}
		})
	}

	var xmlTm cloud189Time
	if err := xml.Unmarshal([]byte(`<time>Sep 4, 2026, 10:59:33&#x202f;PM +08</time>`), &xmlTm); err != nil {
		t.Fatalf("xml unmarshal: %v", err)
	}
	wantXML := time.Date(2026, 9, 4, 22, 59, 33, 0, cnLoc)
	if !wantXML.Equal(xmlTm.Time()) {
		t.Fatalf("xml got %v, want %v", xmlTm.Time(), wantXML)
	}

	var bad cloud189Time
	if err := json.Unmarshal([]byte(`"not-a-valid-date"`), &bad); err == nil {
		t.Fatal("expected error for invalid time string")
	}
}

func TestPasswordLoginVerifyAndCredentialPersistence(t *testing.T) {
	m := newMock189Server(t)

	var (
		cbMu      sync.Mutex
		persisted = make(map[string]string)
		cbCount   int
	)

	c, err := NewClient(provider.Cloud189Options{
		LoginType:     LoginTypePassword,
		Username:      m.expectedUsername,
		Password:      m.expectedPassword,
		RateLimitQPS:  1000,
		APIBaseURL:    m.url(),
		AuthBaseURL:   m.url(),
		UploadBaseURL: m.url(),
		OnCredentialUpdate: func(changes map[string]string) error {
			cbMu.Lock()
			cbCount++
			for k, v := range changes {
				persisted[k] = v
			}
			cbMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	res, err := c.Verify(context.Background())
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Account != "13800138000@189.cn" {
		t.Fatalf("Account = %q, want 13800138000@189.cn", res.Account)
	}
	if res.TotalSpace != int64(10<<30) || res.UsedSpace != int64(2<<30) || res.FreeSpace != int64(8<<30) {
		t.Fatalf("unexpected capacity: %+v", res)
	}
	if res.RootFolderID != DefaultPersonalRootID {
		t.Fatalf("RootFolderID = %q, want %q", res.RootFolderID, DefaultPersonalRootID)
	}

	m.mu.Lock()
	gotUser, gotPass := m.lastLoginUsername, m.lastLoginPassword
	m.mu.Unlock()
	if gotUser != m.expectedUsername || gotPass != m.expectedPassword {
		t.Fatalf("RSA decrypted login creds mismatch: user=%q pass=%q", gotUser, gotPass)
	}

	cbMu.Lock()
	defer cbMu.Unlock()
	if cbCount == 0 {
		t.Fatal("expected OnCredentialUpdate callback to be invoked")
	}
	for _, key := range []string{"access_token", "refresh_token", "device_id", "user_finger", "session_key", "session_secret"} {
		if persisted[key] == "" {
			t.Fatalf("expected persisted credential %q to be non-empty, got map=%v", key, persisted)
		}
		if res.Credentials[key] == "" {
			t.Fatalf("expected VerifyResult.Credentials[%q] to be non-empty", key)
		}
	}
	if persisted["device_id"] != m.issuedDeviceID {
		t.Fatalf("device_id = %q, want %q", persisted["device_id"], m.issuedDeviceID)
	}
}

func TestSecondDeviceAuthFlow(t *testing.T) {
	m := newMock189Server(t)
	m.requireSecondAuth = true

	// Step 1: without sms_code -> requests SMS and returns ErrAuthExpired + ErrSecondDeviceAuthRequired.
	c1, err := NewClient(provider.Cloud189Options{
		Username:      m.expectedUsername,
		Password:      m.expectedPassword,
		RateLimitQPS:  1000,
		APIBaseURL:    m.url(),
		AuthBaseURL:   m.url(),
		UploadBaseURL: m.url(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()

	_, err = c1.Verify(context.Background())
	if !errors.Is(err, provider.ErrAuthExpired) || !errors.Is(err, ErrSecondDeviceAuthRequired) {
		t.Fatalf("expected ErrAuthExpired + ErrSecondDeviceAuthRequired, got %v", err)
	}

	// Step 2: with sms_code -> completes second-device verification and receives DEVICEID.
	c2, err := NewClient(provider.Cloud189Options{
		Username:      m.expectedUsername,
		Password:      m.expectedPassword,
		SmsCode:       m.expectedSMSCode,
		RateLimitQPS:  1000,
		APIBaseURL:    m.url(),
		AuthBaseURL:   m.url(),
		UploadBaseURL: m.url(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	res, err := c2.Verify(context.Background())
	if err != nil {
		t.Fatalf("Verify with SMS code failed: %v", err)
	}
	if res.Credentials["device_id"] != m.issuedDeviceID {
		t.Fatalf("expected device_id %q, got %q", m.issuedDeviceID, res.Credentials["device_id"])
	}
	m.mu.Lock()
	gotSMS := m.lastSecondAuthSMS
	m.mu.Unlock()
	if gotSMS != m.expectedSMSCode {
		t.Fatalf("server decrypted sms = %q, want %q", gotSMS, m.expectedSMSCode)
	}
}

func TestAutoRefreshSessionAndTokenOnExpiry(t *testing.T) {
	m := newMock189Server(t)
	m.addFile(DefaultPersonalRootID, "hello.txt", []byte("hello"), "")

	// Force first signed call to get InvalidSessionKey, and first getSessionForPC to get UserInvalidOpenToken,
	// triggering refreshToken.do -> getSessionForPC -> retry List.
	m.failNextSessionCount = 1
	m.invalidOpenTokenOnce = true

	var (
		cbMu      sync.Mutex
		lastCreds map[string]string
	)
	c := newTestClient(t, m, func(o *provider.Cloud189Options) {
		o.OnCredentialUpdate = func(changes map[string]string) error {
			cbMu.Lock()
			lastCreds = changes
			cbMu.Unlock()
			return nil
		}
	})

	entries, err := c.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List after auto-refresh failed: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "hello.txt" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
	if m.refreshTokenCalls.Load() != 1 {
		t.Fatalf("expected 1 refreshToken call, got %d", m.refreshTokenCalls.Load())
	}
	if m.getSessionCalls.Load() != 2 {
		t.Fatalf("expected 2 getSessionForPC calls, got %d", m.getSessionCalls.Load())
	}

	cbMu.Lock()
	defer cbMu.Unlock()
	if !strings.HasPrefix(lastCreds["access_token"], "at-refreshed-") {
		t.Fatalf("expected refreshed access_token in callback, got %v", lastCreds)
	}
	if !strings.HasPrefix(lastCreds["session_key"], "sk-personal-refreshed-") {
		t.Fatalf("expected refreshed session_key in callback, got %v", lastCreds)
	}
}

func TestCapabilitiesAndDeltaList(t *testing.T) {
	m := newMock189Server(t)
	c := newTestClient(t, m, func(o *provider.Cloud189Options) {
		o.RateLimitQPS = 0
	})

	caps := c.Capabilities()
	want := provider.DefaultCapabilities(provider.DriverCloud189)
	if caps != want {
		t.Fatalf("Capabilities() = %+v, want %+v", caps, want)
	}

	changes, cursor, reset, err := c.DeltaList(context.Background(), "cur")
	if !errors.Is(err, provider.ErrUnsupported) || changes != nil || cursor != "" || reset {
		t.Fatalf("DeltaList = (%v, %q, %v, %v), want ErrUnsupported", changes, cursor, reset, err)
	}
}

func TestPaginatedListAndStatCache(t *testing.T) {
	m := newMock189Server(t)
	dirID := m.addFolder(DefaultPersonalRootID, "docs")
	m.addFile(DefaultPersonalRootID, "a.txt", []byte("alpha"), "2026-08-11 10:37:18")
	m.addFile(DefaultPersonalRootID, "b.txt", []byte("beta"), "Aug 11, 2026, 10:37:18 PM +08")
	m.addFile(DefaultPersonalRootID, "c.txt", []byte("gamma"), "Aug 12, 2026, 12:35:41\u202fAM +08")
	m.addFile(dirID, "nested.txt", []byte("nested-data"), "")

	c := newTestClient(t, m)
	c.pageSize = 2 // force 2+ pages for 4 root entries

	entries, err := c.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 root entries, got %d: %+v", len(entries), entries)
	}
	if m.listCalls.Load() != 3 {
		// Page 1: 2 items, Page 2: 2 items, Page 3: 0 items -> 3 calls.
		t.Fatalf("expected 3 paginated listFiles calls, got %d", m.listCalls.Load())
	}

	// Verify metadata & lowercase MD5.
	var foundA *provider.RemoteEntry
	for i := range entries {
		if entries[i].Name == "a.txt" {
			foundA = &entries[i]
		}
	}
	if foundA == nil {
		t.Fatal("a.txt missing from root listing")
	}
	wantSum := md5.Sum([]byte("alpha"))
	wantMD5 := hex.EncodeToString(wantSum[:])
	if foundA.HashAlgo != provider.HashMD5 || foundA.Hash != wantMD5 {
		t.Fatalf("a.txt hash = (%q, %q), want (%q, %q)", foundA.HashAlgo, foundA.Hash, provider.HashMD5, wantMD5)
	}
	if foundA.ParentID != DefaultPersonalRootID || foundA.RelPath != "a.txt" || foundA.Size != 5 {
		t.Fatalf("unexpected a.txt entry: %+v", *foundA)
	}

	// Cached Stat must not issue any new listFiles call.
	callsBefore := m.listCalls.Load()
	st, err := c.Stat(context.Background(), "a.txt")
	if err != nil {
		t.Fatalf("Stat a.txt: %v", err)
	}
	if st.RemoteID != foundA.RemoteID || st.Size != 5 {
		t.Fatalf("unexpected Stat result: %+v", st)
	}
	if m.listCalls.Load() != callsBefore {
		t.Fatalf("expected cached Stat to make 0 API calls, made %d", m.listCalls.Load()-callsBefore)
	}

	// Non-existent path returns provider.ErrNotFound.
	_, err = c.Stat(context.Background(), "does-not-exist.txt")
	if !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Fresh metadata forces a new API call.
	_, err = c.Stat(provider.WithFreshMetadata(context.Background()), "a.txt")
	if err != nil {
		t.Fatalf("Fresh Stat a.txt: %v", err)
	}
	if m.listCalls.Load() <= callsBefore {
		t.Fatalf("expected fresh Stat to query API")
	}

	// Nested Stat resolves directory and file.
	nested, err := c.Stat(context.Background(), "docs/nested.txt")
	if err != nil {
		t.Fatalf("Stat docs/nested.txt: %v", err)
	}
	if nested.ParentID != dirID || nested.RelPath != "docs/nested.txt" || nested.Size != int64(len("nested-data")) {
		t.Fatalf("unexpected nested Stat: %+v", nested)
	}
}

func TestMkdirRecursiveAndIdempotent(t *testing.T) {
	m := newMock189Server(t)
	c := newTestClient(t, m)

	leaf, err := c.Mkdir(context.Background(), "level1/level2/level3")
	if err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if !leaf.IsDir || leaf.Name != "level3" || leaf.RelPath != "level1/level2/level3" || leaf.RemoteID == "" {
		t.Fatalf("unexpected Mkdir result: %+v", leaf)
	}

	// Idempotent second call returns the same folder ID.
	leaf2, err := c.Mkdir(context.Background(), "level1/level2/level3")
	if err != nil {
		t.Fatalf("second Mkdir: %v", err)
	}
	if leaf2.RemoteID != leaf.RemoteID {
		t.Fatalf("idempotent Mkdir returned different ID: %q vs %q", leaf2.RemoteID, leaf.RemoteID)
	}

	// Verify Stat sees intermediate and leaf folders.
	st, err := c.Stat(context.Background(), "level1/level2")
	if err != nil || !st.IsDir {
		t.Fatalf("Stat level1/level2: entry=%+v err=%v", st, err)
	}
}

func TestPutEmptyMultipartRapidOverwriteAndStream(t *testing.T) {
	m := newMock189Server(t)
	c := newTestClient(t, m)
	c.sliceSizeOverride = 64 // 64-byte slices to test multi-part quickly

	// 1. Empty (0-byte) file upload.
	emptyEntry, err := c.Put(context.Background(), "dir/empty.txt", bytes.NewReader(nil), 0, time.Now())
	if err != nil {
		t.Fatalf("Put empty file: %v", err)
	}
	if emptyEntry.Size != 0 || emptyEntry.HashAlgo != provider.HashMD5 || emptyEntry.Hash != "d41d8cd98f00b204e9800998ecf8427e" {
		t.Fatalf("unexpected empty entry: %+v", emptyEntry)
	}

	// 2. Multi-part upload (180 bytes -> 3 parts of 64, 64, 52 bytes).
	payload := bytes.Repeat([]byte("0123456789abcdefghij"), 9) // 180 bytes
	wantSum := md5.Sum(payload)
	wantMD5 := hex.EncodeToString(wantSum[:])

	m.partPutCalls.Store(0)
	m.getUploadURLCalls.Store(0)
	entry, err := c.Put(context.Background(), "dir/multi.bin", bytes.NewReader(payload), int64(len(payload)), time.Now())
	if err != nil {
		t.Fatalf("Put multipart: %v", err)
	}
	if entry.Size != 180 || entry.Hash != wantMD5 || entry.HashAlgo != provider.HashMD5 {
		t.Fatalf("unexpected multipart entry: %+v (want md5=%s)", entry, wantMD5)
	}
	if m.partPutCalls.Load() != 3 || m.getUploadURLCalls.Load() != 1 {
		t.Fatalf("expected 3 part uploads and 1 batched URL fetch, got put=%d url=%d", m.partPutCalls.Load(), m.getUploadURLCalls.Load())
	}
	m.mu.Lock()
	if m.lastCommitOperType != "3" {
		t.Fatalf("expected commit opertype=3 (overwrite), got %q", m.lastCommitOperType)
	}
	if m.lastPartPutHeader.Get("X-Test-Part") == "" || m.lastPartPutHeader.Get("Content-MD5") == "" {
		t.Fatalf("expected parsed RequestHeader headers on part PUT, got %v", m.lastPartPutHeader)
	}
	m.mu.Unlock()

	// Verify downloaded bytes match uploaded payload exactly.
	rc, err := c.Open(context.Background(), "dir/multi.bin", 0)
	if err != nil {
		t.Fatalf("Open uploaded file: %v", err)
	}
	gotBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("downloaded bytes mismatch: len=%d", len(gotBytes))
	}

	// 3. Rapid upload with provider.UploadSource (zero throttle during hashing, zero part PUTs).
	rapidData := bytes.Repeat([]byte("RAPID-DATA-BLOCK!"), 10) // 170 bytes (3 slices)
	m.seedRapidContent(rapidData, 64)
	upSrc := newMockUploadSource(rapidData)

	m.partPutCalls.Store(0)
	m.getUploadURLCalls.Store(0)
	rapidEntry, err := c.Put(context.Background(), "dir/rapid.bin", upSrc, int64(len(rapidData)), time.Now())
	if err != nil {
		t.Fatalf("Put rapid: %v", err)
	}
	if m.partPutCalls.Load() != 0 || m.getUploadURLCalls.Load() != 0 {
		t.Fatalf("rapid upload should not fetch upload URLs or PUT parts: url=%d put=%d", m.getUploadURLCalls.Load(), m.partPutCalls.Load())
	}
	if upSrc.unthrottled.Load() != 1 {
		t.Fatalf("expected UnthrottledReaderAt to be used once, got %d", upSrc.unthrottled.Load())
	}
	if upSrc.throttleCalls.Load() != 0 {
		t.Fatalf("expected 0 ThrottleBytes calls during rapid upload, got %d", upSrc.throttleCalls.Load())
	}
	if upSrc.progressSum.Load() != int64(len(rapidData)) {
		t.Fatalf("expected ReportProgress(%d), got %d", len(rapidData), upSrc.progressSum.Load())
	}
	if rapidEntry.Size != int64(len(rapidData)) {
		t.Fatalf("unexpected rapidEntry: %+v", rapidEntry)
	}

	// 4. Overwrite existing file and confirm cache invalidation.
	newPayload := []byte("overwritten-content-v2")
	overEntry, err := c.Put(context.Background(), "dir/multi.bin", bytes.NewReader(newPayload), int64(len(newPayload)), time.Now())
	if err != nil {
		t.Fatalf("Put overwrite: %v", err)
	}
	st, err := c.Stat(context.Background(), "dir/multi.bin")
	if err != nil {
		t.Fatalf("Stat overwritten file: %v", err)
	}
	if st.Size != int64(len(newPayload)) || st.RemoteID != overEntry.RemoteID {
		t.Fatalf("cache was not invalidated after overwrite: stat=%+v put=%+v", st, overEntry)
	}

	// 5. Non-rapid upload mode (lazyCheck=1).
	cStream := newTestClient(t, m, func(o *provider.Cloud189Options) {
		o.RapidUpload = false
	})
	cStream.sliceSizeOverride = 64
	streamData := []byte("stream-mode-payload-with-lazy-check")
	if _, err := cStream.Put(context.Background(), "dir/stream.bin", bytes.NewReader(streamData), int64(len(streamData)), time.Now()); err != nil {
		t.Fatalf("Put stream mode: %v", err)
	}
	m.mu.Lock()
	initLazy := m.lastInitParams["lazyCheck"]
	commitLazy := m.lastCommitParams["lazyCheck"]
	commitFileMD5 := m.lastCommitParams["fileMd5"]
	m.mu.Unlock()
	if initLazy != "1" || commitLazy != "1" || commitFileMD5 == "" {
		t.Fatalf("expected lazyCheck=1 upload params, got init=%v commit=%v", m.lastInitParams, m.lastCommitParams)
	}
}

func TestOpenFullRangeAndFallback(t *testing.T) {
	m := newMock189Server(t)
	content := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	m.addFile(DefaultPersonalRootID, "sample.txt", content, "")

	c := newTestClient(t, m)

	// Full download (follows 302 redirect).
	rc, err := c.Open(context.Background(), "sample.txt", 0)
	if err != nil {
		t.Fatalf("Open offset=0: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, content) {
		t.Fatalf("full Open got %q, want %q", got, content)
	}
	if m.redirectHits.Load() < 1 {
		t.Fatal("expected download to follow 302 redirect")
	}

	// Range offset download (206 Partial Content with Range preserved across redirect).
	rc2, err := c.Open(context.Background(), "sample.txt", 10)
	if err != nil {
		t.Fatalf("Open offset=10: %v", err)
	}
	got2, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if !bytes.Equal(got2, content[10:]) {
		t.Fatalf("range Open got %q, want %q", got2, content[10:])
	}
	m.mu.Lock()
	rng := m.lastRangeHeader
	m.mu.Unlock()
	if rng != "bytes=10-" {
		t.Fatalf("expected Range header 'bytes=10-', got %q", rng)
	}

	// Fallback when server ignores Range and responds with 200 OK.
	m.mu.Lock()
	m.ignoreRangeOnce = true
	m.mu.Unlock()
	rc3, err := c.Open(context.Background(), "sample.txt", 15)
	if err != nil {
		t.Fatalf("Open 200 fallback: %v", err)
	}
	got3, _ := io.ReadAll(rc3)
	_ = rc3.Close()
	if !bytes.Equal(got3, content[15:]) {
		t.Fatalf("200 fallback Open got %q, want %q", got3, content[15:])
	}
}

func TestMoveRenameCrossDirAndMoveRename(t *testing.T) {
	m := newMock189Server(t)
	m.batchPollsBeforeDone = 2 // exercise polling loop (status=3 -> status=4)
	srcDir := m.addFolder(DefaultPersonalRootID, "src")
	m.addFolder(DefaultPersonalRootID, "dst")
	m.addFile(srcDir, "a.txt", []byte("file-a"), "")
	m.addFile(srcDir, "b.txt", []byte("file-b"), "")
	m.addFile(srcDir, "c.txt", []byte("file-c"), "")
	m.addFolder(srcDir, "sub")

	c := newTestClient(t, m)

	// 1. Same-directory file rename.
	if err := c.Move(context.Background(), "src/a.txt", "src/a-renamed.txt"); err != nil {
		t.Fatalf("rename file: %v", err)
	}
	if m.renameFileCalls.Load() != 1 || m.batchCreateCalls.Load() != 0 {
		t.Fatalf("expected 1 renameFile and 0 batch tasks, got rename=%d batch=%d", m.renameFileCalls.Load(), m.batchCreateCalls.Load())
	}
	if _, err := c.Stat(context.Background(), "src/a-renamed.txt"); err != nil {
		t.Fatalf("Stat renamed file: %v", err)
	}
	if _, err := c.Stat(context.Background(), "src/a.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected old name to return ErrNotFound, got %v", err)
	}

	// 2. Same-directory folder rename.
	if err := c.Move(context.Background(), "src/sub", "src/sub-renamed"); err != nil {
		t.Fatalf("rename folder: %v", err)
	}
	if m.renameFolderCalls.Load() != 1 {
		t.Fatalf("expected 1 renameFolder call, got %d", m.renameFolderCalls.Load())
	}

	// 3. Cross-directory move (same name). A batch conflict (status=2) is
	// reported instead of being resolved by overwriting the target.
	m.mu.Lock()
	m.conflictOnNextMove = true
	m.mu.Unlock()
	if err := c.Move(context.Background(), "src/b.txt", "dst/b.txt"); !errors.Is(err, ErrBatchConflict) {
		t.Fatalf("cross-dir move with conflict: got %v, want ErrBatchConflict", err)
	}
	if m.batchManageCalls.Load() != 0 {
		t.Fatalf("conflict must not be resolved by overwrite, got manage=%d", m.batchManageCalls.Load())
	}
	if _, err := c.Stat(context.Background(), "src/b.txt"); err != nil {
		t.Fatalf("source should stay in place after conflict: %v", err)
	}
	if err := c.Move(context.Background(), "src/b.txt", "dst/b.txt"); err != nil {
		t.Fatalf("cross-dir move: %v", err)
	}
	if m.batchCreateCalls.Load() != 2 {
		t.Fatalf("expected 2 batch move tasks, got create=%d", m.batchCreateCalls.Load())
	}
	if _, err := c.Stat(context.Background(), "dst/b.txt"); err != nil {
		t.Fatalf("Stat moved file: %v", err)
	}

	// 4. Cross-directory move AND rename: stage-rename, move, final rename.
	if err := c.Move(context.Background(), "src/c.txt", "dst/c-final.txt"); err != nil {
		t.Fatalf("cross-dir move+rename: %v", err)
	}
	if m.batchCreateCalls.Load() != 3 || m.renameFileCalls.Load() != 3 {
		t.Fatalf("expected 3 batch tasks and 3 renameFile calls, got batch=%d rename=%d", m.batchCreateCalls.Load(), m.renameFileCalls.Load())
	}
	if _, err := c.Stat(context.Background(), "dst/c-final.txt"); err != nil {
		t.Fatalf("Stat moved+renamed file: %v", err)
	}
	if _, err := c.Stat(context.Background(), "src/c.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected src/c.txt ErrNotFound, got %v", err)
	}
}

func TestDeleteAndBatchPolling(t *testing.T) {
	m := newMock189Server(t)
	m.batchPollsBeforeDone = 2
	m.addFile(DefaultPersonalRootID, "trash-me.txt", []byte("bye"), "")

	c := newTestClient(t, m)

	// Warm cache first.
	if _, err := c.Stat(context.Background(), "trash-me.txt"); err != nil {
		t.Fatalf("warm Stat: %v", err)
	}

	if err := c.Delete(context.Background(), "trash-me.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if m.batchCreateCalls.Load() != 1 || m.batchCheckCalls.Load() != 2 {
		t.Fatalf("expected 1 createBatchTask and 2 checkBatchTask calls, got create=%d check=%d", m.batchCreateCalls.Load(), m.batchCheckCalls.Load())
	}

	// Subsequent Stat must see ErrNotFound (cache invalidated).
	if _, err := c.Stat(context.Background(), "trash-me.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after Delete, got %v", err)
	}

	// Deleting missing file returns ErrNotFound.
	if err := c.Delete(context.Background(), "trash-me.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting missing file, got %v", err)
	}
}

func TestFamilyCloudOperations(t *testing.T) {
	m := newMock189Server(t)

	c := newTestClient(t, m, func(o *provider.Cloud189Options) {
		o.Type = TypeFamily
		o.FamilyID = "" // test auto-discovery via getFamilyList.action
		o.SessionKey = m.validFamilySessionKey
		o.SessionSecret = m.validFamilySessionSecret
	})

	// Verify resolves FamilyID automatically and returns family space metrics.
	res, err := c.Verify(context.Background())
	if err != nil {
		t.Fatalf("Family Verify: %v", err)
	}
	if res.FamilyID != m.familyID {
		t.Fatalf("FamilyID = %q, want %q", res.FamilyID, m.familyID)
	}
	if res.TotalSpace != int64(20<<30) || res.UsedSpace != int64(5<<30) {
		t.Fatalf("expected family capacity, got %+v", res)
	}
	if res.RootFolderID != DefaultFamilyRootID {
		t.Fatalf("expected empty family root ID, got %q", res.RootFolderID)
	}

	// Put + List + Rename + Open + Delete in family space.
	data := []byte("family-cloud-photo-bytes")
	if _, err := c.Put(context.Background(), "albums/pic.jpg", bytes.NewReader(data), int64(len(data)), time.Now()); err != nil {
		t.Fatalf("Family Put: %v", err)
	}
	if err := c.Move(context.Background(), "albums/pic.jpg", "albums/pic2.jpg"); err != nil {
		t.Fatalf("Family Rename: %v", err)
	}
	rc, err := c.Open(context.Background(), "albums/pic2.jpg", 0)
	if err != nil {
		t.Fatalf("Family Open: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, data) {
		t.Fatalf("Family Open mismatch: got %q, want %q", got, data)
	}
	if err := c.Delete(context.Background(), "albums/pic2.jpg"); err != nil {
		t.Fatalf("Family Delete: %v", err)
	}
}

func TestErrorClassificationAndPacer(t *testing.T) {
	m := newMock189Server(t)
	pacer := provider.NewAdaptivePacer(1000, 4)

	// 1. Invalid configuration errors.
	if _, err := NewClient(provider.Cloud189Options{}); err == nil {
		t.Fatal("expected error when no credentials provided")
	}
	if _, err := NewClient(provider.Cloud189Options{Type: "invalid", AccessToken: "at"}); err == nil {
		t.Fatal("expected error for invalid space type")
	}

	// 2. HTTP 429 with Retry-After -> RateLimitError wrapping ErrRateLimited + pacer updated.
	c := newTestClient(t, m, func(o *provider.Cloud189Options) {
		o.Pacer = pacer
	})
	m.mu.Lock()
	m.rateLimitNextHTTP429 = true
	m.rateLimitRetryAfter = "7"
	m.mu.Unlock()

	_, err := c.List(context.Background(), "")
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on HTTP 429, got %v", err)
	}
	var rlErr *provider.RateLimitError
	if !errors.As(err, &rlErr) || rlErr.RetryAfter != 7*time.Second {
		t.Fatalf("expected RateLimitError with RetryAfter=7s, got %#v", rlErr)
	}
	if pacer.ConsecutiveRateLimits() < 1 || pacer.CooldownRemaining() < 5*time.Second {
		t.Fatalf("expected pacer to record 429 cooldown, consecutive=%d rem=%v", pacer.ConsecutiveRateLimits(), pacer.CooldownRemaining())
	}

	// 3. HTTP 200 UserDayFlowOverLimited -> RateLimitError wrapping ErrRateLimited.
	c2 := newTestClient(t, m)
	m.mu.Lock()
	m.dayFlowOverLimitOnce = true
	m.mu.Unlock()
	_, err = c2.List(context.Background(), "")
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on UserDayFlowOverLimited, got %v", err)
	}
	if !isRateLimitError(&RespErr{ResCode: "429"}) {
		t.Fatal("expected JSON res_code=429 to classify as rate limited")
	}

	// 4. Auth expired when session cannot be refreshed -> ErrAuthExpired.
	cExpired := newTestClient(t, m, func(o *provider.Cloud189Options) {
		o.SessionKey = "bad-session-key"
		o.SessionSecret = "0123456789abcdef0123456789abcdef"
		o.AccessToken = ""
		o.RefreshToken = ""
		o.Username = ""
		o.Password = ""
	})
	_, err = cExpired.List(context.Background(), "")
	if !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired when session invalid and non-refreshable, got %v", err)
	}
}

func TestConcurrentOperationsRaceFree(t *testing.T) {
	m := newMock189Server(t)
	m.addFile(DefaultPersonalRootID, "shared.txt", []byte("shared-content-for-race-test"), "")
	c := newTestClient(t, m)
	c.sliceSizeOverride = 32

	var wg sync.WaitGroup
	errCh := make(chan error, 20)

	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if _, err := c.List(context.Background(), ""); err != nil {
				errCh <- fmt.Errorf("list %d: %w", idx, err)
				return
			}
			if _, err := c.Stat(context.Background(), "shared.txt"); err != nil {
				errCh <- fmt.Errorf("stat %d: %w", idx, err)
				return
			}
			data := []byte(fmt.Sprintf("concurrent-payload-%02d-extra-bytes-to-split-slices", idx))
			name := fmt.Sprintf("concurrent/file-%d.txt", idx)
			if _, err := c.Put(context.Background(), name, bytes.NewReader(data), int64(len(data)), time.Now()); err != nil {
				errCh <- fmt.Errorf("put %d: %w", idx, err)
				return
			}
			rc, err := c.Open(context.Background(), name, 0)
			if err != nil {
				errCh <- fmt.Errorf("open %d: %w", idx, err)
				return
			}
			got, _ := io.ReadAll(rc)
			_ = rc.Close()
			if !bytes.Equal(got, data) {
				errCh <- fmt.Errorf("open mismatch %d: got %q, want %q", idx, got, data)
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestValidateConfigMatchesNewClient(t *testing.T) {
	cases := []struct {
		name string
		cfg  map[string]string
	}{
		{"password", map[string]string{"type": "personal", "username": "u", "password": "p"}},
		{"refresh token", map[string]string{"refresh_token": "rt"}},
		{"session pair", map[string]string{"session_key": "sk", "session_secret": "ss"}},
		{"empty", map[string]string{}},
		{"bad type", map[string]string{"type": "bogus", "access_token": "at"}},
		{"bad login type", map[string]string{"login_type": "bogus", "access_token": "at"}},
		{"masked password", map[string]string{"username": "u", "password": "********"}},
		{"half session", map[string]string{"session_key": "sk"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			configErr := ValidateConfig(tc.cfg)
			opts := provider.Cloud189Options{
				LoginType:     tc.cfg["login_type"],
				Username:      tc.cfg["username"],
				Password:      tc.cfg["password"],
				AccessToken:   tc.cfg["access_token"],
				RefreshToken:  tc.cfg["refresh_token"],
				SessionKey:    tc.cfg["session_key"],
				SessionSecret: tc.cfg["session_secret"],
				Type:          tc.cfg["type"],
			}
			c, clientErr := NewClient(opts)
			if c != nil {
				_ = c.Close()
			}
			if (configErr == nil) != (clientErr == nil) {
				t.Fatalf("ValidateConfig err=%v, NewClient err=%v", configErr, clientErr)
			}
		})
	}
}

func TestNewClientPersistsGeneratedUserFingerAndPropagatesErrors(t *testing.T) {
	var saved map[string]string
	c, err := NewClient(provider.Cloud189Options{
		AccessToken:  "at",
		RefreshToken: "rt",
		RateLimitQPS: 1000,
		OnCredentialUpdate: func(changes map[string]string) error {
			saved = changes
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()
	if saved["user_finger"] == "" {
		t.Fatalf("expected generated user_finger to be persisted, got %v", saved)
	}

	persistErr := errors.New("credential store unavailable")
	_, err = NewClient(provider.Cloud189Options{
		AccessToken: "at",
		OnCredentialUpdate: func(map[string]string) error {
			return persistErr
		},
	})
	if !errors.Is(err, persistErr) {
		t.Fatalf("expected user_finger persist error, got %v", err)
	}
}

func TestRefreshCredentialCallbackErrorIsReturned(t *testing.T) {
	m := newMock189Server(t)
	persistErr := errors.New("credential store unavailable")
	c := newTestClient(t, m, func(o *provider.Cloud189Options) {
		o.UserFinger = "existing-finger"
		o.OnCredentialUpdate = func(map[string]string) error {
			return persistErr
		}
	})
	m.mu.Lock()
	m.failNextSessionCount = 1
	m.mu.Unlock()

	_, err := c.List(context.Background(), "")
	if !errors.Is(err, persistErr) {
		t.Fatalf("expected refresh persist error to propagate, got %v", err)
	}
}

func TestFreshMetadataResolvesReplacedParentAndProtectsDelete(t *testing.T) {
	m := newMock189Server(t)
	oldDir := m.addFolder(DefaultPersonalRootID, "docs")
	oldFile := m.addFile(oldDir, "report.txt", []byte("old"), "")
	c := newTestClient(t, m)

	expected, err := c.Stat(context.Background(), "docs/report.txt")
	if err != nil {
		t.Fatalf("warm Stat: %v", err)
	}

	m.mu.Lock()
	m.nodes[oldDir].Name = "docs-archive"
	newDir := m.nextNodeID()
	m.nodes[newDir] = &mockNode{
		ID: newDir, ParentID: DefaultPersonalRootID, Name: "docs", IsDir: true, ModTime: "2026-08-11 10:37:18",
	}
	newFile := m.nextNodeID()
	m.nodes[newFile] = &mockNode{
		ID: newFile, ParentID: newDir, Name: "report.txt", Data: []byte("brand-new"), MD5: "UNUSED", ModTime: "2026-08-11 10:37:18",
	}
	m.mu.Unlock()

	fresh, err := c.Stat(provider.WithFreshMetadata(context.Background()), "docs/report.txt")
	if err != nil {
		t.Fatalf("fresh Stat: %v", err)
	}
	if fresh.RemoteID != newFile || fresh.Size != int64(len("brand-new")) {
		t.Fatalf("fresh Stat resolved stale parent: %+v (want id=%s)", fresh, newFile)
	}

	if err := c.DeleteIfUnchanged(context.Background(), "docs/report.txt", expected); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("expected ErrRemoteChanged for replaced parent, got %v", err)
	}
	m.mu.Lock()
	_, oldExists := m.nodes[oldFile]
	_, newExists := m.nodes[newFile]
	m.mu.Unlock()
	if !oldExists || !newExists {
		t.Fatalf("conditional delete removed the wrong file: old=%v new=%v", oldExists, newExists)
	}
}

func TestPartAndDownloadRateLimitFeedSharedPacer(t *testing.T) {
	m := newMock189Server(t)
	m.addFile(DefaultPersonalRootID, "payload.bin", bytes.Repeat([]byte("0123456789abcdef"), 12), "")

	uploadPacer := provider.NewAdaptivePacer(1000, 4)
	uploadClient := newTestClient(t, m, func(o *provider.Cloud189Options) {
		o.Pacer = uploadPacer
		o.UploadConcurrency = 1
	})
	uploadClient.sliceSizeOverride = 64

	m.mu.Lock()
	m.rateLimitNextPartPut = true
	m.rateLimitRetryAfter = "2"
	m.mu.Unlock()
	_, err := uploadClient.Put(context.Background(), "blocked.bin", bytes.NewReader(bytes.Repeat([]byte("0123456789abcdef"), 12)), 192, time.Now())
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("part upload expected ErrRateLimited, got %v", err)
	}
	if uploadPacer.ConsecutiveRateLimits() < 1 {
		t.Fatalf("part upload did not record 429 on shared pacer")
	}

	downloadPacer := provider.NewAdaptivePacer(1000, 4)
	downloadClient := newTestClient(t, m, func(o *provider.Cloud189Options) {
		o.Pacer = downloadPacer
	})
	m.mu.Lock()
	m.rateLimitNextDownload = true
	m.rateLimitRetryAfter = "2"
	m.mu.Unlock()
	_, err = downloadClient.Open(context.Background(), "payload.bin", 0)
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("download expected ErrRateLimited, got %v", err)
	}
	if downloadPacer.ConsecutiveRateLimits() < 1 {
		t.Fatalf("download did not record 429 on shared pacer")
	}
}

// Test-only crypto helpers moved from crypto.go.
func aesECBDecrypt(hexCipher, key string) (string, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(hexCipher))
	if err != nil {
		return "", fmt.Errorf("cloud189: decode AES-ECB hex: %w", err)
	}
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return "", fmt.Errorf("cloud189: init AES-ECB cipher: %w", err)
	}
	bs := block.BlockSize()
	if len(raw) == 0 || len(raw)%bs != 0 {
		return "", errors.New("cloud189: invalid AES-ECB ciphertext length")
	}
	out := make([]byte, len(raw))
	for off := 0; off < len(raw); off += bs {
		block.Decrypt(out[off:off+bs], raw[off:off+bs])
	}
	unpadded, err := pkcs7Unpad(out, bs)
	if err != nil {
		return "", err
	}
	return string(unpadded), nil
}

func aesCBCEncrypt(plaintext, key, iv string) (string, error) {
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return "", fmt.Errorf("cloud189: init AES-CBC cipher: %w", err)
	}
	bs := block.BlockSize()
	if len(iv) != bs {
		return "", fmt.Errorf("cloud189: invalid AES-CBC IV length %d (want %d)", len(iv), bs)
	}
	padded := pkcs7Pad([]byte(plaintext), bs)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, []byte(iv)).CryptBlocks(out, padded)
	return strings.ToUpper(hex.EncodeToString(out)), nil
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("cloud189: invalid PKCS#7 padded length")
	}
	padLen := int(data[len(data)-1])
	if padLen == 0 || padLen > blockSize || padLen > len(data) {
		return nil, errors.New("cloud189: invalid PKCS#7 padding byte")
	}
	for i := len(data) - padLen; i < len(data); i++ {
		if int(data[i]) != padLen {
			return nil, errors.New("cloud189: corrupted PKCS#7 padding")
		}
	}
	return data[:len(data)-padLen], nil
}

func TestFamilyVerifyRefreshesExpiredPersonalSession(t *testing.T) {
	m := newMock189Server(t)
	m.mu.Lock()
	m.validSessionKey = "sk-personal-002"
	m.mu.Unlock()

	c := newTestClient(t, m, func(o *provider.Cloud189Options) {
		o.Type = TypeFamily
		o.FamilyID = m.familyID
		o.AccessToken = m.validAccessToken
		o.RefreshToken = m.validRefreshToken
	})
	c.authMu.Lock()
	c.sessionKey = "sk-personal-expired"
	c.sessionSecret = m.validSessionSecret
	c.familySessionKey = m.validFamilySessionKey
	c.familySessionSecret = m.validFamilySessionSecret
	c.authMu.Unlock()

	res, err := c.Verify(context.Background())
	if err != nil {
		t.Fatalf("family Verify failed to refresh expired personal session: %v", err)
	}
	if res.FamilyID != m.familyID {
		t.Fatalf("FamilyID = %q, want %q", res.FamilyID, m.familyID)
	}
	c.authMu.RLock()
	gotSK := c.sessionKey
	c.authMu.RUnlock()
	if gotSK != "sk-personal-refreshed-1" {
		t.Fatalf("personal sessionKey = %q, want sk-personal-refreshed-1", gotSK)
	}
}

func TestListFolderSingleflightDetachedAndCopiesSlice(t *testing.T) {
	var listCalls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/listFiles.action" {
			listCalls.Add(1)
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			writeJSON(w, map[string]any{
				"fileListAO": map[string]any{
					"count": 1,
					"fileList": []map[string]any{
						{"id": "f1", "name": "a.txt", "size": 3, "parentId": DefaultPersonalRootID},
					},
					"folderList": []any{},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c, err := NewClient(provider.Cloud189Options{
		SessionKey:    "sk",
		SessionSecret: "0123456789abcdef0123456789abcdef",
		APIBaseURL:    srv.URL,
		AuthBaseURL:   srv.URL,
		UploadBaseURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := c.List(ctx1, "")
		err1Ch <- err
	}()
	<-started

	var (
		entries2 []provider.RemoteEntry
		err2     error
		wg       sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		entries2, err2 = c.List(context.Background(), "")
	}()
	time.Sleep(20 * time.Millisecond)
	cancel1()
	close(release)

	if err1 := <-err1Ch; !errors.Is(err1, context.Canceled) {
		t.Fatalf("cancelled caller got %v, want context.Canceled", err1)
	}
	wg.Wait()
	if err2 != nil || len(entries2) != 1 || entries2[0].Name != "a.txt" {
		t.Fatalf("peer waiter failed: err=%v entries=%+v", err2, entries2)
	}
	if listCalls.Load() != 1 {
		t.Fatalf("expected 1 singleflight list call, got %d", listCalls.Load())
	}
	// Mutating returned slice must not corrupt cache.
	entries2[0].Name = "mutated"
	entries3, err := c.List(context.Background(), "")
	if err != nil || entries3[0].Name != "a.txt" {
		t.Fatalf("cache mutated by caller: err=%v entries=%+v", err, entries3)
	}
}

func TestReadResponseBodySizeLimit(t *testing.T) {
	oversized := bytes.NewReader(make([]byte, maxAPIResponseBytes+1))
	if _, err := readResponseBody(oversized); err == nil {
		t.Fatal("expected error for oversized response body")
	}
}

func TestUploadPartsBatchingSlotAndMonotonicProgress(t *testing.T) {
	var urlBatchSizes []int
	var mu sync.Mutex
	var putAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/person/getMultiUploadUrls":
			plain, err := aesECBDecrypt(r.URL.Query().Get("params"), "0123456789abcdef")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			kv := decodeQueryKV(plain)
			pis := strings.Split(kv["partInfo"], ",")
			mu.Lock()
			urlBatchSizes = append(urlBatchSizes, len(pis))
			mu.Unlock()
			urlsMap := make(map[string]any, len(pis))
			for _, pi := range pis {
				numStr, _, _ := strings.Cut(pi, "-")
				urlsMap["partNumber_"+numStr] = map[string]any{
					"requestURL": fmt.Sprintf("http://%s/part/%s", r.Host, numStr),
				}
			}
			writeJSON(w, map[string]any{"code": "SUCCESS", "uploadUrls": urlsMap})
		default:
			if strings.HasPrefix(r.URL.Path, "/part/") {
				_, _ = io.Copy(io.Discard, r.Body)
				if r.URL.Path == "/part/1" && putAttempts.Add(1) == 1 {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusOK)
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pacer := provider.NewAdaptivePacer(1000, 1)
	c, err := NewClient(provider.Cloud189Options{
		SessionKey:        "sk",
		SessionSecret:     "0123456789abcdef0123456789abcdef",
		APIBaseURL:        srv.URL,
		AuthBaseURL:       srv.URL,
		UploadBaseURL:     srv.URL,
		UploadConcurrency: 1,
		Pacer:             pacer,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	const numParts = 105
	data := bytes.Repeat([]byte("a"), numParts*4)
	parts := make([]partHashInfo, numParts)
	for i := 0; i < numParts; i++ {
		parts[i] = partHashInfo{
			PartNumber: i + 1,
			Offset:     int64(i * 4),
			Length:     4,
			PartInfo:   fmt.Sprintf("%d-AAAA", i+1),
		}
	}

	var progMu sync.Mutex
	var deltas []int64
	var total int64
	prog := &uploadProgress{
		reportProg: func(d int64) {
			progMu.Lock()
			deltas = append(deltas, d)
			total += d
			progMu.Unlock()
		},
	}

	if err := c.uploadParts(context.Background(), false, "up-1", bytes.NewReader(data), parts, nil, prog); err != nil {
		t.Fatalf("uploadParts: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(urlBatchSizes) < 3 || urlBatchSizes[0] != 100 || urlBatchSizes[1] != 5 {
		t.Fatalf("unexpected getMultiUploadUrls batch sizes: %v", urlBatchSizes)
	}
	for _, d := range deltas {
		if d <= 0 {
			t.Fatalf("progress emitted non-positive delta %d in %v", d, deltas)
		}
	}
	if total != int64(len(data)) {
		t.Fatalf("total reported progress = %d, want %d", total, len(data))
	}
}

func TestOpenRetriesExpiredCDNLinkAndPutRejectsDir(t *testing.T) {
	var dlURLCalls, cdnCalls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/listFiles.action":
			writeJSON(w, map[string]any{
				"fileListAO": map[string]any{
					"count": 2,
					"fileList": []map[string]any{
						{"id": "f1", "name": "file.txt", "size": 5, "parentId": DefaultPersonalRootID},
					},
					"folderList": []map[string]any{
						{"id": "d1", "name": "subdir", "parentId": DefaultPersonalRootID},
					},
				},
			})
		case "/getFileDownloadUrl.action":
			n := dlURLCalls.Add(1)
			writeJSON(w, map[string]any{"fileDownloadUrl": fmt.Sprintf("%s/cdn/%d", srv.URL, n)})
		case "/cdn/1":
			cdnCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("expired"))
		case "/cdn/2":
			cdnCalls.Add(1)
			_, _ = w.Write([]byte("hello"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(provider.Cloud189Options{
		SessionKey:    "sk",
		SessionSecret: "0123456789abcdef0123456789abcdef",
		APIBaseURL:    srv.URL,
		AuthBaseURL:   srv.URL,
		UploadBaseURL: srv.URL,
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.ownsHTTP {
		t.Fatal("ownsHTTP should be false when custom HTTPClient is provided")
	}

	rc, err := c.Open(context.Background(), "file.txt", 0)
	if err != nil {
		t.Fatalf("Open failed on expired CDN retry: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "hello" || dlURLCalls.Load() != 2 || cdnCalls.Load() != 2 {
		t.Fatalf("unexpected retry result: got=%q dlURLCalls=%d cdnCalls=%d", got, dlURLCalls.Load(), cdnCalls.Load())
	}

	if _, err := c.Put(context.Background(), "subdir", bytes.NewReader([]byte("x")), 1, time.Now()); err == nil {
		t.Fatal("expected Put to reject overwriting existing directory")
	}
}
