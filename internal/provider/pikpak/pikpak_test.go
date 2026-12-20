package pikpak

import (
	"bytes"
	"context"
	"crypto/md5"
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
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type fakeNode struct {
	ID       string
	ParentID string
	Name     string
	Kind     string
	Phase    string
	Size     int64
	MD5      string
	Content  []byte
	ModTime  time.Time
}

type fakeUpload struct {
	fileID string
	key    string
	parts  map[int][]byte
}

type fakePikPak struct {
	t      *testing.T
	server *httptest.Server

	mu               sync.Mutex
	nodes            map[string]*fakeNode
	nextID           int
	access           string
	refresh          string
	pageSize         int
	rapid            bool
	refreshCount     int
	loginCount       int
	captchaCount     int
	invalidRefresh   bool
	unauthorizedOnce bool
	rateLimitOnce    bool
	ignoreRange      bool
	uploadSeq        int
	uploads          map[string]*fakeUpload
	failParts        map[int]int
	partRequests     map[int]int
	lastGCID         string
	ossRetryAfter    string
	ossLimitSingle   int
	ossLimitParts    map[int]int
	ossPartAttempts  map[int]int
	ossSingleAttempt int
	// hook intercepts a request before normal handling; returning true means
	// the hook already wrote the response.
	hook func(w http.ResponseWriter, r *http.Request) bool
}

func newFakePikPak(t *testing.T) *fakePikPak {
	t.Helper()
	fake := &fakePikPak{
		t:               t,
		nodes:           make(map[string]*fakeNode),
		access:          "access-1",
		refresh:         "refresh-1",
		uploads:         make(map[string]*fakeUpload),
		failParts:       make(map[int]int),
		partRequests:    make(map[int]int),
		ossLimitParts:   map[int]int{},
		ossPartAttempts: make(map[int]int),
	}
	fake.nodes["root"] = &fakeNode{ID: "root", Kind: kindFolder, Phase: phaseComplete}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakePikPak) url() string { return f.server.URL }

func (f *fakePikPak) addNode(parentID, name, kind string, content []byte) *fakeNode {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addNodeLocked(parentID, name, kind, content)
}

func (f *fakePikPak) addNodeLocked(parentID, name, kind string, content []byte) *fakeNode {
	f.nextID++
	node := &fakeNode{
		ID:       fmt.Sprintf("node-%d", f.nextID),
		ParentID: parentID,
		Name:     name,
		Kind:     kind,
		Phase:    phaseComplete,
		Size:     int64(len(content)),
		ModTime:  time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC),
	}
	if kind == kindFile {
		node.Content = append([]byte(nil), content...)
		sum := md5.Sum(content)
		node.MD5 = hex.EncodeToString(sum[:])
	}
	f.nodes[node.ID] = node
	return node
}

func nodeJSON(fake *fakePikPak, node *fakeNode, withLinks bool) map[string]any {
	parentID := node.ParentID
	if parentID == "root" {
		parentID = ""
	}
	out := map[string]any{
		"id":            node.ID,
		"parent_id":     parentID,
		"name":          node.Name,
		"kind":          node.Kind,
		"phase":         node.Phase,
		"size":          strconv.FormatInt(node.Size, 10),
		"md5_checksum":  node.MD5,
		"modified_time": node.ModTime.UTC().Format(time.RFC3339Nano),
		"mime_type":     "application/octet-stream",
	}
	if withLinks && node.Kind == kindFile {
		link := fake.url() + "/download/" + node.ID
		out["links"] = map[string]any{"application/octet-stream": map[string]any{"url": link}}
		out["web_content_link"] = link
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeAPIError(w http.ResponseWriter, status, code int, reason string) {
	writeJSON(w, status, map[string]any{"error_code": code, "error": reason})
}

func (f *fakePikPak) authorized(r *http.Request) bool {
	return r.Header.Get("Authorization") == "Bearer "+f.access
}

func (f *fakePikPak) retryAfterHeader() string {
	if f.ossRetryAfter == "" {
		return "1"
	}
	return f.ossRetryAfter
}

func (f *fakePikPak) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	hook := f.hook
	f.mu.Unlock()
	if hook != nil && hook(w, r) {
		return
	}
	switch {
	case r.URL.Path == "/v1/auth/token":
		f.handleRefresh(w, r)
	case r.URL.Path == "/v1/auth/signin":
		f.handleLogin(w, r)
	case r.URL.Path == "/v1/shield/captcha/init":
		f.handleCaptcha(w, r)
	case r.URL.Path == "/drive/v1/about":
		f.handleAbout(w, r)
	case r.URL.Path == "/drive/v1/files":
		f.handleFiles(w, r)
	case strings.HasPrefix(r.URL.Path, "/drive/v1/files:"):
		f.handleBatch(w, r)
	case strings.HasPrefix(r.URL.Path, "/drive/v1/files/"):
		f.handleFile(w, r)
	case strings.HasPrefix(r.URL.Path, "/drive/v1/tasks/"):
		writeJSON(w, http.StatusOK, map[string]any{"phase": phaseComplete, "progress": 100})
	case strings.HasPrefix(r.URL.Path, "/download/"):
		f.handleDownload(w, r)
	case strings.HasPrefix(r.URL.Path, "/oss/"):
		f.handleOSS(w, r)
	default:
		f.t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

func (f *fakePikPak) handleRefresh(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.invalidRefresh {
		writeAPIError(w, http.StatusBadRequest, 4126, "invalid_grant")
		return
	}
	if body["grant_type"] != "refresh_token" || body["refresh_token"] != f.refresh {
		writeAPIError(w, http.StatusBadRequest, 4126, "invalid_grant")
		return
	}
	f.refreshCount++
	time.Sleep(50 * time.Millisecond)
	f.access = fmt.Sprintf("access-refreshed-%d", f.refreshCount)
	f.refresh = fmt.Sprintf("refresh-refreshed-%d", f.refreshCount)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": f.access, "refresh_token": f.refresh, "expires_in": 3600, "sub": "user-1",
	})
}

func (f *fakePikPak) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if body["username"] != "user@example.com" || body["password"] != "secret-pass" ||
		strings.TrimSpace(body["captcha_token"]) == "" {
		writeAPIError(w, http.StatusBadRequest, 4002, "captcha_invalid")
		return
	}
	f.loginCount++
	f.access = fmt.Sprintf("access-login-%d", f.loginCount)
	f.refresh = fmt.Sprintf("refresh-login-%d", f.loginCount)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": f.access, "refresh_token": f.refresh, "expires_in": 3600, "sub": "user-login",
	})
}

func (f *fakePikPak) handleCaptcha(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	f.captchaCount++
	count := f.captchaCount
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"captcha_token": fmt.Sprintf("captcha-%d", count), "expires_in": 300})
}

func (f *fakePikPak) handleAbout(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	limited := f.rateLimitOnce
	if limited {
		f.rateLimitOnce = false
	}
	unauthorized := f.unauthorizedOnce
	if unauthorized {
		f.unauthorizedOnce = false
	}
	f.mu.Unlock()
	if limited {
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, http.StatusTooManyRequests, 10, "too frequent")
		return
	}
	if unauthorized || !f.authorized(r) {
		writeAPIError(w, http.StatusUnauthorized, 16, "unauthenticated")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"quota": map[string]any{"limit": "1024", "usage": "0"}})
}

func newTestClient(t *testing.T, fake *fakePikPak, opts provider.PikPakOptions) *Client {
	t.Helper()
	opts.APIBaseURL = fake.url()
	opts.AuthBaseURL = fake.url()
	opts.Platform = "web"
	if opts.AccessToken == "" && opts.RefreshToken == "" && opts.Username == "" && opts.Session == nil {
		opts.AccessToken = fake.access
	}
	opts.Pacer = provider.NewAdaptivePacer(1000, 8)
	client, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func (f *fakePikPak) handleFiles(w http.ResponseWriter, r *http.Request) {
	if !f.authorized(r) {
		writeAPIError(w, http.StatusUnauthorized, 16, "unauthenticated")
		return
	}
	switch r.Method {
	case http.MethodGet:
		f.listFiles(w, r)
	case http.MethodPost:
		f.createFile(w, r)
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

func (f *fakePikPak) listFiles(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	parentID := query.Get("parent_id")
	if parentID == "" {
		parentID = "root"
	}
	kindFilter := ""
	phaseFilter := ""
	var filters map[string]map[string]any
	if raw := query.Get("filters"); raw != "" {
		_ = json.Unmarshal([]byte(raw), &filters)
		if kind, ok := filters["kind"]; ok {
			kindFilter, _ = kind["eq"].(string)
		}
		if phase, ok := filters["phase"]; ok {
			phaseFilter, _ = phase["eq"].(string)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var children []*fakeNode
	for _, node := range f.nodes {
		if node.ParentID != parentID ||
			(kindFilter != "" && node.Kind != kindFilter) ||
			(phaseFilter != "" && node.Phase != phaseFilter) {
			continue
		}
		children = append(children, node)
	}
	sort.Slice(children, func(i, j int) bool { return children[i].Name < children[j].Name })
	offset := 0
	if token := query.Get("page_token"); token != "" {
		offset, _ = strconv.Atoi(token)
	}
	pageSize := f.pageSize
	if pageSize <= 0 {
		pageSize = max(len(children), 1)
	}
	if offset > len(children) {
		offset = len(children)
	}
	end := min(offset+pageSize, len(children))
	files := make([]any, 0, end-offset)
	for _, node := range children[offset:end] {
		files = append(files, nodeJSON(f, node, false))
	}
	next := ""
	if end < len(children) {
		next = strconv.Itoa(end)
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files, "next_page_token": next})
}

func (f *fakePikPak) createFile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind     string `json:"kind"`
		Name     string `json:"name"`
		ParentID string `json:"parent_id"`
		Size     int64  `json:"size"`
		Hash     string `json:"hash"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAPIError(w, http.StatusBadRequest, 400, "invalid_request")
		return
	}
	if body.ParentID == "" {
		body.ParentID = "root"
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, node := range f.nodes {
		if node.ParentID == body.ParentID && node.Name == body.Name {
			writeAPIError(w, http.StatusBadRequest, 3, "file_duplicated_name")
			return
		}
	}
	if body.Kind == kindFolder {
		node := f.addNodeLocked(body.ParentID, body.Name, kindFolder, nil)
		writeJSON(w, http.StatusOK, map[string]any{"file": nodeJSON(f, node, false)})
		return
	}
	f.lastGCID = body.Hash
	f.nextID++
	node := &fakeNode{
		ID:       fmt.Sprintf("node-%d", f.nextID),
		ParentID: body.ParentID,
		Name:     body.Name,
		Kind:     kindFile,
		Phase:    "PHASE_TYPE_PENDING",
		Size:     body.Size,
		ModTime:  time.Now().UTC(),
	}
	f.nodes[node.ID] = node
	response := map[string]any{"file": nodeJSON(f, node, false)}
	if f.rapid || body.Size == 0 {
		node.Phase = phaseComplete
		response["file"] = nodeJSON(f, node, false)
		writeJSON(w, http.StatusOK, response)
		return
	}
	f.uploadSeq++
	key := fmt.Sprintf("uploads/%s/object-%d", node.ID, f.uploadSeq)
	response["resumable"] = map[string]any{
		"kind":     "drive#resumable",
		"provider": "PROVIDER_ALIYUN",
		"params": map[string]any{
			"access_key_id":     "ak",
			"access_key_secret": "sk",
			"bucket":            "bucket",
			"endpoint":          f.server.URL + "/oss",
			"expiration":        time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
			"key":               key,
			"security_token":    "sts-token",
		},
	}
	writeJSON(w, http.StatusOK, response)
}

func (f *fakePikPak) handleFile(w http.ResponseWriter, r *http.Request) {
	if !f.authorized(r) {
		writeAPIError(w, http.StatusUnauthorized, 16, "unauthenticated")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/drive/v1/files/")
	f.mu.Lock()
	defer f.mu.Unlock()
	node := f.nodes[id]
	if node == nil {
		writeAPIError(w, http.StatusNotFound, 404, "file_not_found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, nodeJSON(f, node, true))
	case http.MethodPatch:
		var body struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, sibling := range f.nodes {
			if sibling.ID != node.ID && sibling.ParentID == node.ParentID && sibling.Name == body.Name {
				writeAPIError(w, http.StatusBadRequest, 3, "file_duplicated_name")
				return
			}
		}
		node.Name = body.Name
		writeJSON(w, http.StatusOK, nodeJSON(f, node, false))
	case http.MethodDelete:
		delete(f.nodes, node.ID)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

func (f *fakePikPak) handleBatch(w http.ResponseWriter, r *http.Request) {
	if !f.authorized(r) {
		writeAPIError(w, http.StatusUnauthorized, 16, "unauthenticated")
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/drive/v1/files:")
	var body struct {
		IDs []string `json:"ids"`
		To  struct {
			ParentID string `json:"parent_id"`
		} `json:"to"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	destination := body.To.ParentID
	if destination == "" {
		destination = "root"
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range body.IDs {
		node := f.nodes[id]
		if node == nil {
			continue
		}
		switch action {
		case "batchTrash", "batchDelete":
			f.removeNodeLocked(id)
		case "batchMove":
			f.attachNodeLocked(node, destination)
		case "batchCopy":
			f.copyNodeLocked(node, destination)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (f *fakePikPak) removeNodeLocked(id string) {
	for childID, child := range f.nodes {
		if child.ParentID == id {
			f.removeNodeLocked(childID)
		}
	}
	delete(f.nodes, id)
}

func (f *fakePikPak) uniqueNameLocked(parentID, name string) string {
	exists := func(candidate string) bool {
		for _, node := range f.nodes {
			if node.ParentID == parentID && node.Name == candidate {
				return true
			}
		}
		return false
	}
	if !exists(name) {
		return name
	}
	for index := 1; ; index++ {
		candidate := fmt.Sprintf("%s(%d)", name, index)
		if !exists(candidate) {
			return candidate
		}
	}
}

func (f *fakePikPak) attachNodeLocked(node *fakeNode, parentID string) {
	node.ParentID = parentID
	node.Name = f.uniqueNameLocked(parentID, node.Name)
}

func (f *fakePikPak) copyNodeLocked(node *fakeNode, parentID string) {
	f.nextID++
	copyNode := *node
	copyNode.ID = fmt.Sprintf("node-%d", f.nextID)
	copyNode.ParentID = parentID
	copyNode.Name = f.uniqueNameLocked(parentID, node.Name)
	copyNode.Content = append([]byte(nil), node.Content...)
	f.nodes[copyNode.ID] = &copyNode
}

func (f *fakePikPak) handleDownload(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/download/")
	f.mu.Lock()
	node := f.nodes[id]
	ignoreRange := f.ignoreRange
	f.mu.Unlock()
	if node == nil {
		http.NotFound(w, r)
		return
	}
	content := node.Content
	rangeHeader := r.Header.Get("Range")
	if ignoreRange || rangeHeader == "" {
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
		return
	}
	var start int
	if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-", &start); err != nil || start < 0 || start > len(content) {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	part := content[start:]
	w.Header().Set("Content-Length", strconv.Itoa(len(part)))
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(content)-1, len(content)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(part)
}

func (f *fakePikPak) handleOSS(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "OSS ak:") ||
		r.Header.Get("X-OSS-Security-Token") != "sts-token" {
		http.Error(w, "bad oss auth", http.StatusForbidden)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/oss/")
	query := r.URL.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && query.Has("uploads"):
		f.uploadSeq++
		uploadID := fmt.Sprintf("upload-%d", f.uploadSeq)
		fileID := ""
		if parts := strings.Split(key, "/"); len(parts) > 1 {
			fileID = parts[1]
		}
		f.uploads[uploadID] = &fakeUpload{fileID: fileID, key: key, parts: make(map[int][]byte)}
		_, _ = fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, key, uploadID)
	case r.Method == http.MethodPut && query.Get("uploadId") != "":
		uploadID := query.Get("uploadId")
		partNumber, _ := strconv.Atoi(query.Get("partNumber"))
		f.ossPartAttempts[partNumber]++
		if f.ossLimitParts[partNumber] > 0 {
			f.ossLimitParts[partNumber]--
			w.Header().Set("Retry-After", f.retryAfterHeader())
			http.Error(w, "oss part throttled", http.StatusTooManyRequests)
			return
		}
		upload := f.uploads[uploadID]
		if upload == nil {
			http.Error(w, "missing upload", http.StatusNotFound)
			return
		}
		if remaining := f.failParts[partNumber]; remaining > 0 {
			f.failParts[partNumber] = remaining - 1
			http.Error(w, "injected part failure", http.StatusInternalServerError)
			return
		}
		data, _ := io.ReadAll(r.Body)
		upload.parts[partNumber] = data
		f.partRequests[partNumber]++
		w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, partNumber))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && query.Get("uploadId") != "":
		uploadID := query.Get("uploadId")
		upload := f.uploads[uploadID]
		if upload == nil {
			http.Error(w, "missing upload", http.StatusNotFound)
			return
		}
		var content []byte
		for part := 1; part <= len(upload.parts); part++ {
			content = append(content, upload.parts[part]...)
		}
		node := f.nodes[upload.fileID]
		if node != nil {
			node.Content = content
			node.Size = int64(len(content))
			sum := md5.Sum(content)
			node.MD5 = hex.EncodeToString(sum[:])
			node.Phase = phaseComplete
		}
		delete(f.uploads, uploadID)
		_, _ = fmt.Fprintf(w, `<CompleteMultipartUploadResult><Bucket>bucket</Bucket><Key>%s</Key><ETag>"done"</ETag></CompleteMultipartUploadResult>`, key)
	case r.Method == http.MethodDelete && query.Get("uploadId") != "":
		delete(f.uploads, query.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		f.ossSingleAttempt++
		if f.ossLimitSingle > 0 {
			f.ossLimitSingle--
			w.Header().Set("Retry-After", f.retryAfterHeader())
			http.Error(w, "oss single put throttled", http.StatusTooManyRequests)
			return
		}
		data, _ := io.ReadAll(r.Body)
		parts := strings.Split(key, "/")
		fileID := ""
		if len(parts) > 1 {
			fileID = parts[1]
		}
		node := f.nodes[fileID]
		if node == nil {
			http.Error(w, "missing file", http.StatusNotFound)
			return
		}
		node.Content = data
		node.Size = int64(len(data))
		sum := md5.Sum(data)
		node.MD5 = hex.EncodeToString(sum[:])
		node.Phase = phaseComplete
		w.WriteHeader(http.StatusOK)
	default:
		f.t.Errorf("unexpected OSS request: %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

func TestPikPakSharedRefreshLoginAndPersistence(t *testing.T) {
	t.Run("shared refresh", func(t *testing.T) {
		fake := newFakePikPak(t)
		var persistMu sync.Mutex
		var saved []map[string]string
		session := provider.NewPikPakSession(provider.PikPakToken{
			OAuthToken: provider.OAuthToken{
				AccessToken: "expired-access", RefreshToken: "refresh-1",
				Expiry: time.Now().Add(-time.Hour),
			},
			UserID: "user-1",
		}, "0123456789abcdef0123456789abcdef", func(changes map[string]string) error {
			persistMu.Lock()
			saved = append(saved, changes)
			persistMu.Unlock()
			return nil
		})
		first := newTestClient(t, fake, provider.PikPakOptions{Session: session})
		second := newTestClient(t, fake, provider.PikPakOptions{Session: session})
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, client := range []*Client{first, second} {
			wg.Add(1)
			go func(client *Client) {
				defer wg.Done()
				errs <- client.TestConnection(context.Background())
			}(client)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if fake.refreshCount != 1 {
			t.Fatalf("refresh count = %d, want 1", fake.refreshCount)
		}
		persistMu.Lock()
		defer persistMu.Unlock()
		var tokenChanges []map[string]string
		for _, changes := range saved {
			if changes["access_token"] != "" {
				tokenChanges = append(tokenChanges, changes)
			}
		}
		if len(tokenChanges) != 1 || tokenChanges[0]["access_token"] != fake.access || tokenChanges[0]["refresh_token"] == "" {
			t.Fatalf("unexpected persisted credentials: %+v", saved)
		}
	})

	t.Run("username password login", func(t *testing.T) {
		fake := newFakePikPak(t)
		client := newTestClient(t, fake, provider.PikPakOptions{
			Username: "user@example.com", Password: "secret-pass",
		})
		if err := client.TestConnection(context.Background()); err != nil {
			t.Fatal(err)
		}
		if fake.loginCount != 1 || fake.captchaCount == 0 {
			t.Fatalf("login = %d, captcha = %d", fake.loginCount, fake.captchaCount)
		}
		if client.Credentials().UserID != "user-login" {
			t.Fatalf("user id = %q", client.Credentials().UserID)
		}
	})
}

func TestPikPakPaginationRangeAndErrors(t *testing.T) {
	fake := newFakePikPak(t)
	fake.pageSize = 1
	fake.addNode("root", "docs", kindFolder, nil)
	fake.addNode("root", "a.txt", kindFile, []byte("abcdef"))
	fake.addNode("root", "b.txt", kindFile, []byte("123456"))
	client := newTestClient(t, fake, provider.PikPakOptions{})
	entries, err := client.List(context.Background(), "/")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	var foundA bool
	for _, entry := range entries {
		if entry.Name == "a.txt" {
			foundA = true
			if entry.Hash != "e80b5017098950fc58aad83c8c14978e" || entry.Size != 6 || entry.HashAlgo != provider.HashMD5 {
				t.Fatalf("unexpected a.txt entry: %+v", entry)
			}
		}
	}
	if !foundA {
		t.Fatal("a.txt not found")
	}
	body, err := client.Open(context.Background(), "a.txt", 3)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(body)
	body.Close()
	if err != nil || string(data) != "def" {
		t.Fatalf("range download = %q, err = %v", data, err)
	}
	fake.mu.Lock()
	fake.ignoreRange = true
	fake.mu.Unlock()
	if _, err := client.Open(context.Background(), "a.txt", 3); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("ignored range error = %v, want ErrUnsupported", err)
	}
	fake.mu.Lock()
	fake.ignoreRange = false
	fake.rateLimitOnce = true
	fake.mu.Unlock()
	err = client.TestConnection(context.Background())
	var rateLimit *provider.RateLimitError
	if !errors.As(err, &rateLimit) || !errors.Is(err, provider.ErrRateLimited) || rateLimit.RetryAfter != time.Second {
		t.Fatalf("rate limit error = %v", err)
	}
}

func TestPikPakTestConnectionVerifiesRootFolder(t *testing.T) {
	fake := newFakePikPak(t)
	folder := fake.addNode("root", "docs", kindFolder, nil)
	file := fake.addNode("root", "a.txt", kindFile, []byte("hello"))

	valid := newTestClient(t, fake, provider.PikPakOptions{RootFolderID: folder.ID})
	if err := valid.TestConnection(context.Background()); err != nil {
		t.Fatalf("valid root folder: %v", err)
	}

	missing := newTestClient(t, fake, provider.PikPakOptions{RootFolderID: "missing-folder"})
	if err := missing.TestConnection(context.Background()); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("missing root folder error = %v, want ErrNotFound", err)
	}

	notDir := newTestClient(t, fake, provider.PikPakOptions{RootFolderID: file.ID})
	if err := notDir.TestConnection(context.Background()); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("file root folder error = %v, want ErrNotFound", err)
	}
}

func TestPikPakRapidSingleAndMultipartUpload(t *testing.T) {
	t.Run("rapid upload", func(t *testing.T) {
		fake := newFakePikPak(t)
		fake.rapid = true
		client := newTestClient(t, fake, provider.PikPakOptions{SinglePutCutoff: 1})
		content := []byte("rapid-content")
		entry, err := client.Put(context.Background(), "docs/rapid.txt", bytes.NewReader(content), int64(len(content)), time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if entry.RelPath != "docs/rapid.txt" || entry.Size != int64(len(content)) {
			t.Fatalf("entry = %+v", entry)
		}
		fake.mu.Lock()
		gcid := fake.lastGCID
		fake.mu.Unlock()
		if len(gcid) != 40 || gcid != strings.ToUpper(gcid) {
			t.Fatalf("gcid = %q", gcid)
		}
	})

	t.Run("single put", func(t *testing.T) {
		fake := newFakePikPak(t)
		client := newTestClient(t, fake, provider.PikPakOptions{SinglePutCutoff: 1024})
		content := []byte("hello")
		entry, err := client.Put(context.Background(), "small.txt", bytes.NewReader(content), int64(len(content)), time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if entry.Size != 5 || entry.Hash != "5d41402abc4b2a76b9719d911017c592" {
			t.Fatalf("entry = %+v", entry)
		}
		if fake.partRequests[1] != 0 {
			t.Fatalf("unexpected multipart requests: %+v", fake.partRequests)
		}
	})

	t.Run("multipart with state cleanup", func(t *testing.T) {
		fake := newFakePikPak(t)
		statePath := filepath.Join(t.TempDir(), "upload.json")
		client := newTestClient(t, fake, provider.PikPakOptions{PartSize: 4, SinglePutCutoff: 1})
		content := []byte("0123456789")
		ctx := provider.WithUploadResumePath(context.Background(), statePath)
		entry, err := client.Put(ctx, "multi.bin", bytes.NewReader(content), int64(len(content)), time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if entry.Size != int64(len(content)) {
			t.Fatalf("entry = %+v", entry)
		}
		for part := 1; part <= 3; part++ {
			if fake.partRequests[part] != 1 {
				t.Fatalf("part %d requests = %d", part, fake.partRequests[part])
			}
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Fatalf("resume state still exists: %v", err)
		}
	})

	t.Run("single put waits shared retry-after", func(t *testing.T) {
		fake := newFakePikPak(t)
		fake.ossLimitSingle = 1
		client := newTestClient(t, fake, provider.PikPakOptions{SinglePutCutoff: 1024})
		content := []byte("hello")
		start := time.Now()
		entry, err := client.Put(context.Background(), "limited.txt", bytes.NewReader(content), int64(len(content)), time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed < time.Second {
			t.Fatalf("single PUT retried after %s, want shared Retry-After wait", elapsed)
		}
		if fake.ossSingleAttempt != 2 {
			t.Fatalf("single PUT attempts = %d, want 2", fake.ossSingleAttempt)
		}
		if entry.Size != int64(len(content)) {
			t.Fatalf("entry = %+v", entry)
		}
	})

	t.Run("multipart part waits shared retry-after", func(t *testing.T) {
		fake := newFakePikPak(t)
		fake.ossLimitParts[2] = 1
		client := newTestClient(t, fake, provider.PikPakOptions{PartSize: 4, SinglePutCutoff: 1})
		content := []byte("0123456789")
		start := time.Now()
		entry, err := client.Put(context.Background(), "limited.bin", bytes.NewReader(content), int64(len(content)), time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed < time.Second {
			t.Fatalf("multipart retried after %s, want shared Retry-After wait", elapsed)
		}
		if fake.ossPartAttempts[2] != 2 {
			t.Fatalf("part 2 attempts = %d, want 2", fake.ossPartAttempts[2])
		}
		if entry.Size != int64(len(content)) {
			t.Fatalf("entry = %+v", entry)
		}
	})
}

func TestPikPakResumeAcrossClients(t *testing.T) {
	fake := newFakePikPak(t)
	statePath := filepath.Join(t.TempDir(), "resume.json")
	content := []byte("abcdefghijkl")
	opts := provider.PikPakOptions{PartSize: 4, SinglePutCutoff: 1}
	first := newTestClient(t, fake, opts)
	fake.mu.Lock()
	fake.failParts[2] = 3
	fake.mu.Unlock()
	ctx := provider.WithUploadResumePath(context.Background(), statePath)
	if _, err := first.Put(ctx, "resume.bin", bytes.NewReader(content), int64(len(content)), time.Time{}); err == nil {
		t.Fatal("first upload unexpectedly succeeded")
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("resume state missing: %v", err)
	}
	fake.mu.Lock()
	fake.failParts = make(map[int]int)
	fake.partRequests = make(map[int]int)
	fake.mu.Unlock()
	second := newTestClient(t, fake, opts)
	entry, err := second.Put(ctx, "resume.bin", bytes.NewReader(content), int64(len(content)), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if entry.Size != int64(len(content)) {
		t.Fatalf("entry = %+v", entry)
	}
	if fake.partRequests[1] != 0 {
		t.Fatalf("part 1 re-uploaded after resume: %+v", fake.partRequests)
	}
	if fake.partRequests[2] != 1 {
		t.Fatalf("part 2 requests = %d", fake.partRequests[2])
	}
}

func TestPikPakMoveCopyDelete(t *testing.T) {
	fake := newFakePikPak(t)
	fake.addNode("root", "docs", kindFolder, nil)
	fake.addNode("root", "archive", kindFolder, nil)
	fake.addNode("root", "a.txt", kindFile, []byte("hello"))
	client := newTestClient(t, fake, provider.PikPakOptions{})
	ctx := context.Background()
	if err := client.Move(ctx, "a.txt", "archive/b.txt"); err != nil {
		t.Fatal(err)
	}
	moved, err := client.Stat(ctx, "archive/b.txt")
	if err != nil || moved.Size != 5 {
		t.Fatalf("moved = %+v, err = %v", moved, err)
	}
	if _, err := client.Stat(ctx, "a.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("source still exists: %v", err)
	}
	if err := client.Copy(ctx, "archive/b.txt", "docs"); err != nil {
		t.Fatal(err)
	}
	copied, err := client.Stat(ctx, "docs/b.txt")
	if err != nil || copied.Size != 5 {
		t.Fatalf("copied = %+v, err = %v", copied, err)
	}
	if err := client.Delete(ctx, "archive/b.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Stat(ctx, "archive/b.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("deleted file still exists: %v", err)
	}
}

func TestPikPakAuthErrorMapping(t *testing.T) {
	t.Run("invalid refresh", func(t *testing.T) {
		fake := newFakePikPak(t)
		fake.invalidRefresh = true
		client := newTestClient(t, fake, provider.PikPakOptions{
			AccessToken: "expired", RefreshToken: "bad-refresh",
			TokenExpiresAt: time.Now().Add(-time.Hour),
		})
		if err := client.TestConnection(context.Background()); !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("error = %v, want ErrAuthExpired", err)
		}
	})

	t.Run("401 rotates token", func(t *testing.T) {
		fake := newFakePikPak(t)
		fake.unauthorizedOnce = true
		client := newTestClient(t, fake, provider.PikPakOptions{
			AccessToken: "access-1", RefreshToken: "refresh-1",
		})
		if err := client.TestConnection(context.Background()); err != nil {
			t.Fatal(err)
		}
		if fake.refreshCount != 1 {
			t.Fatalf("refresh count = %d", fake.refreshCount)
		}
	})
}

func TestPikPakCapabilitiesAndValidation(t *testing.T) {
	fake := newFakePikPak(t)
	client := newTestClient(t, fake, provider.PikPakOptions{})
	caps := client.Capabilities()
	if !caps.HasFileID || !caps.SupportsServerMove || caps.SupportsDelta || caps.SupportsSetModTime ||
		caps.PreferredHash != provider.HashMD5 {
		t.Fatalf("caps = %+v", caps)
	}
	if err := provider.ValidatePikPakConfig(map[string]string{"username": "only"}); err == nil {
		t.Fatal("expected incomplete password config to fail")
	}
	if err := provider.ValidatePikPakConfig(map[string]string{"refresh_token": "r", "platform": "web"}); err != nil {
		t.Fatal(err)
	}
}

func TestOSSSignatureVector(t *testing.T) {
	upload := &ossUpload{
		bucket:      "oss-example",
		key:         "nelson",
		accessKeyID: "44CF9590006BF252F707",
		secret:      "OtxrzxIsfpFjA7SwPzILwy8Bw21TLhquhboDYROV",
	}
	req, err := http.NewRequest(http.MethodPut, "https://oss-example.oss-cn-hangzhou.aliyuncs.com/nelson", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-MD5", "ODBGOERFMDMzQTczRUY3NUE3NzA5QzdFNUYzMDQxNEM=")
	req.Header.Set("Content-Type", "text/html")
	req.Header.Set("Date", "Thu, 17 Nov 2005 18:49:58 GMT")
	req.Header.Set("x-oss-magic", "abracadabra")
	req.Header.Set("x-oss-meta-author", "foo@bar.com")
	upload.sign(req, "text/html", req.Header.Get("Date"))
	if got, want := req.Header.Get("Authorization"), "OSS 44CF9590006BF252F707:26NBxoKdsyly4EDv6inkoDft/yA="; got != want {
		t.Fatalf("Authorization = %q, want %q", got, want)
	}
}

func TestPikPakFactoryDirectOpen(t *testing.T) {
	fake := newFakePikPak(t)
	fake.addNode("root", "docs", kindFolder, nil)
	fake.addNode("root", "hello.txt", kindFile, []byte("hello"))
	previous := provider.GetPikPakOpener()
	provider.RegisterPikPakOpener(func(_ context.Context, opts provider.PikPakOptions) (provider.Backend, error) {
		return NewClient(opts)
	})
	t.Cleanup(func() { provider.RegisterPikPakOpener(previous) })

	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	backend, err := factory.Open(context.Background(), provider.RemoteSpec{
		ID: "pikpak-factory-test", Revision: 1, Driver: provider.DriverPikPak,
		ProxyURL: "direct", RateLimitQPS: 1000,
		Config: map[string]string{
			"access_token":       fake.access,
			"platform":           "web",
			"device_id":          "0123456789abcdef0123456789abcdef",
			"api_base_url":       fake.url(),
			"auth_base_url":      fake.url(),
			"upload_concurrency": "7",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	if err := backend.TestConnection(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := backend.Capabilities().DefaultConcurrency; got != 7 {
		t.Fatalf("upload concurrency = %d, want 7", got)
	}
	entries, err := backend.List(context.Background(), "/")
	if err != nil || len(entries) != 2 {
		t.Fatalf("factory list = %+v, err = %v", entries, err)
	}
}
