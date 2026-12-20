package provider_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/pan123"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/quark"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/s3"
)

func newQuarkOpener() provider.QuarkOpener {
	return func(ctx context.Context, opts provider.QuarkOptions) (provider.Backend, error) {
		return quark.NewClient(quark.Config{
			Provider:         opts.Provider,
			BaseURL:          opts.BaseURL,
			RootFolderID:     opts.RootFolderID,
			Cookie:           opts.Cookie,
			UserAgent:        opts.UserAgent,
			HTTPClient:       opts.HTTPClient,
			RateLimitQPS:     opts.RateLimitQPS,
			RateLimitBurst:   100,
			TaskPollInterval: 2 * time.Millisecond,
			OnCookieUpdate:   opts.OnCookieUpdate,
		})
	}
}

func newPan123Opener() provider.Pan123Opener {
	return func(ctx context.Context, opts provider.Pan123Options) (provider.Backend, error) {
		return pan123.NewClient(pan123.Options{
			Protocol:           opts.Protocol,
			ClientID:           opts.ClientID,
			ClientSecret:       opts.ClientSecret,
			AccessToken:        opts.AccessToken,
			TokenExpiresAt:     opts.TokenExpiresAt,
			UseDirectLink:      opts.UseDirectLink,
			DirectLinkKey:      opts.DirectLinkKey,
			DirectLinkTTL:      opts.DirectLinkTTL,
			Username:           opts.Username,
			Password:           opts.Password,
			Platform:           opts.Platform,
			RootFolderID:       opts.RootFolderID,
			UserAgent:          opts.UserAgent,
			HTTPClient:         opts.HTTPClient,
			ProxyURL:           opts.ProxyURL,
			InsecureSkipVerify: opts.InsecureSkipVerify,
			TPSLimit:           opts.RateLimitQPS,
			Pacer:              opts.Pacer,
			UploadConcurrency:  opts.UploadConcurrency,
			OnTokenUpdate:      opts.OnTokenUpdate,
			OpenAPIBaseURL:     opts.OpenAPIBaseURL,
			WebLoginURL:        opts.WebLoginURL,
			WebAPIURL:          opts.WebAPIURL,
			WebOrigin:          opts.WebOrigin,
		})
	}
}

func newS3Opener() provider.S3Opener {
	return func(ctx context.Context, opts provider.S3Options) (provider.Backend, error) {
		return s3.NewClient(s3.Options{
			Provider:             opts.Provider,
			Endpoint:             opts.Endpoint,
			Region:               opts.Region,
			Bucket:               opts.Bucket,
			AccessKeyID:          opts.AccessKeyID,
			SecretAccessKey:      opts.SecretAccessKey,
			SessionToken:         opts.SessionToken,
			UserAgentSuffix:      opts.UserAgentSuffix,
			ForcePathStyle:       opts.ForcePathStyle,
			ACL:                  opts.ACL,
			StorageClass:         opts.StorageClass,
			ServerSideEncryption: opts.ServerSideEncryption,
			ChunkSize:            opts.ChunkSize,
			UploadConcurrency:    opts.UploadConcurrency,
			DirectoryMarkers:     opts.DirectoryMarkers,
			HTTPClient:           opts.HTTPClient,
			ProxyURL:             opts.ProxyURL,
			InsecureSkipVerify:   opts.InsecureSkipVerify,
			RateLimitQPS:         opts.RateLimitQPS,
			Pacer:                opts.Pacer,
		})
	}
}

// --- 1. SQLiteConfigStorage tests ---

func TestSQLiteConfigStoragePersistenceAndCrypt(t *testing.T) {
	storage := provider.NewSQLiteConfigStorage()
	storage.Install()
	t.Cleanup(func() {
		for _, section := range storage.GetSectionList() {
			storage.DeleteSection(section)
		}
	})

	var (
		mu             sync.Mutex
		persistedIDs   []string
		persistedState []map[string]string
	)

	// SetSection seeds config without firing onPersist.
	if err := storage.SetSection("od_remote_1", map[string]string{
		"type":  "onedrive",
		"token": `{"access_token":"old-access","refresh_token":"ref-1"}`,
	}, func(remoteID string, updated map[string]string) error {
		mu.Lock()
		persistedIDs = append(persistedIDs, remoteID)
		cp := make(map[string]string, len(updated))
		for k, v := range updated {
			cp[k] = v
		}
		persistedState = append(persistedState, cp)
		mu.Unlock()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if !storage.HasSection("od_remote_1") {
		t.Fatalf("expected section od_remote_1 to exist")
	}
	if v, ok := storage.GetValue("od_remote_1", "type"); !ok || v != "onedrive" {
		t.Fatalf("unexpected type value: %q ok=%v", v, ok)
	}
	mu.Lock()
	if len(persistedIDs) != 0 {
		t.Fatalf("SetSection should not trigger persistence callback, got %d calls", len(persistedIDs))
	}
	mu.Unlock()

	// Simulate oauthutil token refresh via SetValue -> must trigger onPersist with full section map!
	newTok := `{"access_token":"fresh-access-2","refresh_token":"ref-2"}`
	storage.SetValue("od_remote_1", "token", newTok)

	mu.Lock()
	if len(persistedIDs) != 1 || persistedIDs[0] != "od_remote_1" {
		t.Fatalf("expected 1 persist call for od_remote_1, got %v", persistedIDs)
	}
	if persistedState[0]["token"] != newTok || persistedState[0]["type"] != "onedrive" {
		t.Fatalf("persisted snapshot missing expected fields: %+v", persistedState[0])
	}
	mu.Unlock()

	// Test RegisterCryptSection auto-obscuring plaintext password/password2 and preserving already-obscured ones.
	if err := storage.RegisterCryptSection("crypt_1", "od_remote_1:Backup", map[string]string{
		"password":  "my-super-secret-pass",
		"password2": "my-salt-pass-2",
	}); err != nil {
		t.Fatalf("RegisterCryptSection failed: %v", err)
	}
	gotPass, ok := storage.GetValue("crypt_1", "password")
	if !ok || gotPass == "my-super-secret-pass" {
		t.Fatalf("expected obscured password, got %q (ok=%v)", gotPass, ok)
	}
	revealed, err := obscure.Reveal(gotPass)
	if err != nil || revealed != "my-super-secret-pass" {
		t.Fatalf("obscure.Reveal(password) mismatch: got %q err=%v", revealed, err)
	}
	gotPass2, ok := storage.GetValue("crypt_1", "password2")
	if !ok || gotPass2 == "my-salt-pass-2" {
		t.Fatalf("expected obscured password2, got %q (ok=%v)", gotPass2, ok)
	}
	revealed2, err := obscure.Reveal(gotPass2)
	if err != nil || revealed2 != "my-salt-pass-2" {
		t.Fatalf("obscure.Reveal(password2) mismatch: got %q err=%v", revealed2, err)
	}

	// Registering with an explicit password_obscured=true flag must NOT double-obscure.
	if err := storage.RegisterCryptSection("crypt_2", "od_remote_1:Backup", map[string]string{
		"password":          gotPass,
		"password_obscured": "true",
	}); err != nil {
		t.Fatalf("RegisterCryptSection already obscured failed: %v", err)
	}
	gotPassAgain, _ := storage.GetValue("crypt_2", "password")
	if gotPassAgain != gotPass {
		t.Fatalf("already-obscured password was double-obscured: got %q want %q", gotPassAgain, gotPass)
	}

	// Verify Load/Save/Serialize and DeleteSection.
	if err := storage.Load(); err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if err := storage.Save(); err != nil {
		t.Fatalf("Save returned error: %v", err)
	}
	ser, err := storage.Serialize()
	if err != nil || !strings.Contains(ser, "[od_remote_1]") || !strings.Contains(ser, "[crypt_1]") {
		t.Fatalf("unexpected Serialize output: err=%v out=%q", err, ser)
	}

	// Concurrent reads/writes under -race.
	if err := storage.SetSection("race_sec", nil, nil); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			storage.SetValue("race_sec", fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
			_, _ = storage.GetValue("race_sec", fmt.Sprintf("k%d", i))
			_ = storage.GetKeyList("race_sec")
			_ = storage.GetSectionList()
		}()
	}
	wg.Wait()
	if keys := storage.GetKeyList("race_sec"); len(keys) != 8 {
		t.Fatalf("expected 8 concurrent writes, got %d", len(keys))
	}

	storage.DeleteSection("crypt_2")
	if storage.HasSection("crypt_2") {
		t.Fatalf("expected crypt_2 to be deleted")
	}
}

// --- 2. Minimal In-Memory WebDAV Server + Plain & rclone/backend/crypt Tests ---

type memWebDAVNode struct {
	isDir   bool
	data    []byte
	modTime time.Time
}

type memWebDAVRequest struct {
	Method string
	Path   string
	At     time.Time
}

type memWebDAVServer struct {
	mu       sync.RWMutex
	user     string
	pass     string
	nodes    map[string]*memWebDAVNode
	fixedMod time.Time // simulates WebDAV servers overriding client mtime on PUT
	srv      *httptest.Server

	reqMu    sync.Mutex
	requests []memWebDAVRequest
}

func newMemWebDAVServer(user, pass string, fixedMod time.Time) *memWebDAVServer {
	s := &memWebDAVServer{
		user:     user,
		pass:     pass,
		fixedMod: fixedMod.UTC().Truncate(time.Second),
		nodes: map[string]*memWebDAVNode{
			"": {isDir: true, modTime: fixedMod.UTC().Truncate(time.Second)},
		},
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	return s
}

func (s *memWebDAVServer) Close() {
	s.srv.Close()
}

func (s *memWebDAVServer) URL() string {
	return s.srv.URL + "/dav"
}

func (s *memWebDAVServer) snapshotFiles() map[string][]byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string][]byte)
	for k, n := range s.nodes {
		if !n.isDir {
			out[k] = append([]byte(nil), n.data...)
		}
	}
	return out
}

func (s *memWebDAVServer) relFromURLPath(p string) string {
	p = strings.TrimPrefix(p, "/dav")
	p = strings.Trim(p, "/")
	if p == "." {
		return ""
	}
	return p
}

func (s *memWebDAVServer) recordRequest(r *http.Request) {
	s.reqMu.Lock()
	s.requests = append(s.requests, memWebDAVRequest{Method: r.Method, Path: r.URL.Path, At: time.Now()})
	s.reqMu.Unlock()
}

func (s *memWebDAVServer) takeRequests() []memWebDAVRequest {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	out := s.requests
	s.requests = nil
	return out
}

func (s *memWebDAVServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.recordRequest(r)
	if s.user != "" || s.pass != "" {
		u, p, ok := r.BasicAuth()
		if !ok || u != s.user || p != s.pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="webdav"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("401 Unauthorized"))
			return
		}
	}

	rel := s.relFromURLPath(r.URL.Path)

	switch r.Method {
	case "PROPFIND":
		s.handlePropfind(w, r, rel)
	case http.MethodPut:
		s.handlePut(w, r, rel)
	case http.MethodGet, http.MethodHead:
		s.handleGet(w, r, rel)
	case "MKCOL":
		s.handleMkcol(w, rel)
	case "MOVE":
		s.handleMove(w, r, rel)
	case http.MethodDelete:
		s.handleDelete(w, rel)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *memWebDAVServer) handlePropfind(w http.ResponseWriter, r *http.Request, rel string) {
	depth := r.Header.Get("Depth")
	if depth == "" {
		depth = "1"
	}

	s.mu.RLock()
	target, exists := s.nodes[rel]
	if !exists {
		s.mu.RUnlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}

	type davProp struct {
		XMLName         xml.Name `xml:"d:prop"`
		DisplayName     string   `xml:"d:displayname,omitempty"`
		ContentLength   int64    `xml:"d:getcontentlength,omitempty"`
		LastModified    string   `xml:"d:getlastmodified,omitempty"`
		ResourceTypeDir *struct {
			Collection struct{} `xml:"d:collection"`
		} `xml:"d:resourcetype"`
	}
	type davPropStat struct {
		Prop   davProp `xml:"d:prop"`
		Status string  `xml:"d:status"`
	}
	type davResponse struct {
		Href     string      `xml:"d:href"`
		PropStat davPropStat `xml:"d:propstat"`
	}
	type davMultiStatus struct {
		XMLName   xml.Name      `xml:"d:multistatus"`
		Xmlns     string        `xml:"xmlns:d,attr"`
		Responses []davResponse `xml:"d:response"`
	}

	makeResp := func(p string, n *memWebDAVNode) davResponse {
		href := "/dav/"
		if p != "" {
			segs := strings.Split(p, "/")
			for i, seg := range segs {
				segs[i] = url.PathEscape(seg)
			}
			href = "/dav/" + strings.Join(segs, "/")
			if n.isDir {
				href += "/"
			}
		}
		prop := davProp{
			DisplayName:  path.Base(p),
			LastModified: n.modTime.UTC().Format(http.TimeFormat),
		}
		if n.isDir {
			prop.ResourceTypeDir = &struct {
				Collection struct{} `xml:"d:collection"`
			}{}
		} else {
			prop.ContentLength = int64(len(n.data))
		}
		return davResponse{
			Href: href,
			PropStat: davPropStat{
				Prop:   prop,
				Status: "HTTP/1.1 200 OK",
			},
		}
	}

	resps := []davResponse{makeResp(rel, target)}
	if target.isDir && depth != "0" {
		var childKeys []string
		for k := range s.nodes {
			if k == "" || k == rel {
				continue
			}
			var parent string
			if idx := strings.LastIndexByte(k, '/'); idx >= 0 {
				parent = k[:idx]
			}
			if parent == rel {
				childKeys = append(childKeys, k)
			}
		}
		sort.Strings(childKeys)
		for _, ck := range childKeys {
			resps = append(resps, makeResp(ck, s.nodes[ck]))
		}
	}
	s.mu.RUnlock()

	ms := davMultiStatus{
		Xmlns:     "DAV:",
		Responses: resps,
	}
	out, err := xml.Marshal(ms)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(out)
}

func (s *memWebDAVServer) handlePut(w http.ResponseWriter, r *http.Request, rel string) {
	if rel == "" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if idx := strings.LastIndexByte(rel, '/'); idx >= 0 {
		parent := rel[:idx]
		if pNode, ok := s.nodes[parent]; !ok || !pNode.isDir {
			w.WriteHeader(http.StatusConflict)
			return
		}
	}
	_, existed := s.nodes[rel]
	s.nodes[rel] = &memWebDAVNode{
		isDir:   false,
		data:    body,
		modTime: s.fixedMod,
	}
	if existed {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func (s *memWebDAVServer) handleGet(w http.ResponseWriter, r *http.Request, rel string) {
	s.mu.RLock()
	node, exists := s.nodes[rel]
	if !exists || node.isDir {
		s.mu.RUnlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	data := append([]byte(nil), node.data...)
	mod := node.modTime
	s.mu.RUnlock()

	w.Header().Set("Last-Modified", mod.UTC().Format(http.TimeFormat))
	w.Header().Set("Accept-Ranges", "bytes")

	rangeHdr := r.Header.Get("Range")
	if strings.HasPrefix(rangeHdr, "bytes=") {
		spec := strings.TrimPrefix(rangeHdr, "bytes=")
		parts := strings.SplitN(spec, "-", 2)
		if len(parts) == 2 {
			total := int64(len(data))
			start, err1 := strconv.ParseInt(parts[0], 10, 64)
			var end int64 = total - 1
			if parts[1] != "" {
				parsedEnd, err2 := strconv.ParseInt(parts[1], 10, 64)
				if err2 == nil {
					end = parsedEnd
				}
			}
			if err1 == nil && start >= 0 && start < total {
				if end >= total {
					end = total - 1
				}
				if end >= start {
					slice := data[start : end+1]
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
					w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
					w.WriteHeader(http.StatusPartialContent)
					if r.Method != http.MethodHead {
						_, _ = w.Write(slice)
					}
					return
				}
			}
		}
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (s *memWebDAVServer) handleMkcol(w http.ResponseWriter, rel string) {
	if rel == "" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.nodes[rel]; exists {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if idx := strings.LastIndexByte(rel, '/'); idx >= 0 {
		parent := rel[:idx]
		if pNode, ok := s.nodes[parent]; !ok || !pNode.isDir {
			w.WriteHeader(http.StatusConflict)
			return
		}
	}
	s.nodes[rel] = &memWebDAVNode{isDir: true, modTime: s.fixedMod}
	w.WriteHeader(http.StatusCreated)
}

func (s *memWebDAVServer) handleMove(w http.ResponseWriter, r *http.Request, srcRel string) {
	destHdr := r.Header.Get("Destination")
	u, err := url.Parse(destHdr)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	dstRel := s.relFromURLPath(u.Path)

	s.mu.Lock()
	defer s.mu.Unlock()
	srcNode, ok := s.nodes[srcRel]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if idx := strings.LastIndexByte(dstRel, '/'); idx >= 0 {
		parent := dstRel[:idx]
		if pNode, ok := s.nodes[parent]; !ok || !pNode.isDir {
			w.WriteHeader(http.StatusConflict)
			return
		}
	}

	if srcNode.isDir {
		prefix := srcRel + "/"
		toMove := make(map[string]*memWebDAVNode)
		for k, v := range s.nodes {
			if k == srcRel {
				toMove[dstRel] = v
			} else if strings.HasPrefix(k, prefix) {
				toMove[dstRel+"/"+strings.TrimPrefix(k, prefix)] = v
			}
		}
		for k := range s.nodes {
			if k == srcRel || strings.HasPrefix(k, prefix) {
				delete(s.nodes, k)
			}
		}
		for k, v := range toMove {
			s.nodes[k] = v
		}
	} else {
		s.nodes[dstRel] = srcNode
		delete(s.nodes, srcRel)
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *memWebDAVServer) handleDelete(w http.ResponseWriter, rel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	node, exists := s.nodes[rel]
	if !exists {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if node.isDir {
		prefix := rel + "/"
		for k := range s.nodes {
			if strings.HasPrefix(k, prefix) {
				delete(s.nodes, k)
			}
		}
	}
	delete(s.nodes, rel)
	w.WriteHeader(http.StatusNoContent)
}

func TestRcloneCryptBackendsUseIndependentScopes(t *testing.T) {
	ctx := context.Background()
	dav := newMemWebDAVServer("fixture", "password", time.Now())
	defer dav.Close()
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, nil)
	spec := provider.RemoteSpec{
		ID: "shared", Driver: provider.DriverWebDAV, CryptEnabled: true, ProxyURL: "direct",
		Config:      map[string]string{"url": dav.URL(), "user": "fixture", "pass": "password"},
		CryptConfig: map[string]string{"password": "fixture-crypt-password"},
	}
	spec.RemoteRoot = "/First"
	first, err := factory.Open(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	spec.RemoteRoot = "/Second "
	second, err := factory.Open(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	firstName := first.(*provider.RcloneBackend).FS().Name()
	secondName := second.(*provider.RcloneBackend).FS().Name()
	if firstName == secondName {
		t.Fatalf("both backends are using the same crypt section %q", firstName)
	}
	firstSection, _ := storage.GetSection(firstName)
	secondSection, _ := storage.GetSection(secondName)
	if !strings.HasSuffix(firstSection["remote"], ":First") || !strings.HasSuffix(secondSection["remote"], ":Second ") {
		t.Fatal("opened backends lost their configured root paths")
	}
	if _, err := first.Put(ctx, "note.txt", strings.NewReader("first"), 5, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Put(ctx, "note.txt", strings.NewReader("second"), 6, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := storage.GetSection(firstName); ok {
		t.Fatal("closed backend left a crypt section behind")
	}
	if _, ok := storage.GetSection(secondName); !ok {
		t.Fatal("closing one backend removed the other backend's configuration")
	}
	var firstFile, secondFile bool
	for name := range dav.snapshotFiles() {
		firstFile = firstFile || strings.HasPrefix(name, "First/")
		secondFile = secondFile || strings.HasPrefix(name, "Second /")
	}
	if !firstFile || !secondFile {
		t.Fatal("encrypted files were not written to both exact scopes")
	}
}

func TestWebDAVBackendPlainAndCrypt(t *testing.T) {
	ctx := context.Background()
	serverModTime := time.Date(2026, 5, 10, 12, 30, 0, 0, time.UTC)
	dav := newMemWebDAVServer("admin", "secret-pass", serverModTime)
	defer dav.Close()

	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, nil)

	t.Run("PlainWebDAV", func(t *testing.T) {
		be, err := factory.Open(ctx, provider.RemoteSpec{
			ID:     "wd-plain",
			Driver: provider.DriverWebDAV,
			Config: map[string]string{
				"url":    dav.URL(),
				"user":   "admin",
				"pass":   "secret-pass", // plaintext -> auto-obscured by Factory
				"vendor": "standard",    // mapped to "other"
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Factory.Open plain webdav failed: %v", err)
		}
		defer be.Close()

		if err := be.TestConnection(ctx); err != nil {
			t.Fatalf("TestConnection failed: %v", err)
		}

		// Mkdir + Put
		if _, err := be.Mkdir(ctx, "docs"); err != nil {
			t.Fatalf("Mkdir failed: %v", err)
		}
		payload := []byte("hello plain webdav world 0123456789!")
		clientMod := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		putEntry, err := be.Put(ctx, "docs/hello.txt", bytes.NewReader(payload), int64(len(payload)), clientMod)
		if err != nil {
			t.Fatalf("Put failed: %v", err)
		}
		if putEntry.Size != int64(len(payload)) {
			t.Fatalf("unexpected Put size: got %d want %d", putEntry.Size, len(payload))
		}
		// Post-upload Stat must capture server's real ModTime, not the ignored clientMod!
		if !putEntry.ModTime.Equal(serverModTime) {
			t.Fatalf("expected post-upload Stat to capture server ModTime %v, got %v", serverModTime, putEntry.ModTime)
		}

		// List & Stat (file, dir, missing)
		entries, err := be.List(ctx, "docs")
		if err != nil || len(entries) != 1 || entries[0].Name != "hello.txt" {
			t.Fatalf("List docs unexpected: entries=%+v err=%v", entries, err)
		}
		dirStat, err := be.Stat(ctx, "docs")
		if err != nil || !dirStat.IsDir || dirStat.RelPath != "docs" {
			t.Fatalf("Stat dir unexpected: %+v err=%v", dirStat, err)
		}
		if _, err := be.Stat(ctx, "docs/missing.txt"); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("expected ErrNotFound for missing file, got %v", err)
		}

		// Open full + Open with Range offset
		rc, err := be.Open(ctx, "docs/hello.txt", 0)
		if err != nil {
			t.Fatalf("Open(0) failed: %v", err)
		}
		fullData, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(fullData, payload) {
			t.Fatalf("full download mismatch: got %q want %q", fullData, payload)
		}

		rc2, err := be.Open(ctx, "docs/hello.txt", 6)
		if err != nil {
			t.Fatalf("Open(6) failed: %v", err)
		}
		tailData, _ := io.ReadAll(rc2)
		_ = rc2.Close()
		if !bytes.Equal(tailData, payload[6:]) {
			t.Fatalf("offset download mismatch: got %q want %q", tailData, payload[6:])
		}

		// Server-side Move (file & dir)
		if err := be.Move(ctx, "docs/hello.txt", "docs/renamed.txt"); err != nil {
			t.Fatalf("Move file failed: %v", err)
		}
		if _, err := be.Stat(ctx, "docs/renamed.txt"); err != nil {
			t.Fatalf("Stat renamed file failed: %v", err)
		}
		if err := be.Move(ctx, "docs", "archive"); err != nil {
			t.Fatalf("Move dir failed: %v", err)
		}
		if _, err := be.Stat(ctx, "archive/renamed.txt"); err != nil {
			t.Fatalf("Stat file under moved dir failed: %v", err)
		}

		// Delete file + empty dir
		if err := be.Delete(ctx, "archive/renamed.txt"); err != nil {
			t.Fatalf("Delete file failed: %v", err)
		}
		if err := be.Delete(ctx, "archive"); err != nil {
			t.Fatalf("Delete dir failed: %v", err)
		}
		if _, _, _, err := be.DeltaList(ctx, ""); !errors.Is(err, provider.ErrUnsupported) {
			t.Fatalf("expected ErrUnsupported from WebDAV DeltaList, got %v", err)
		}
	})

	t.Run("WebDAVAuthExpired401", func(t *testing.T) {
		badBE, err := factory.Open(ctx, provider.RemoteSpec{
			ID:     "wd-badauth",
			Driver: provider.DriverWebDAV,
			Config: map[string]string{
				"url":    dav.URL(),
				"user":   "admin",
				"pass":   "wrong-password",
				"vendor": "openlist",
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Open badauth failed: %v", err)
		}
		defer badBE.Close()

		if err := badBE.TestConnection(ctx); !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired on HTTP 401, got %v", err)
		}
	})

	t.Run("WebDAVWithRealRcloneCrypt", func(t *testing.T) {
		cryptBE, err := factory.Open(ctx, provider.RemoteSpec{
			ID:           "wd-crypt",
			Driver:       provider.DriverWebDAV,
			RemoteRoot:   "/Vault",
			CryptEnabled: true,
			Config: map[string]string{
				"url":    dav.URL(),
				"user":   "admin",
				"pass":   "secret-pass",
				"vendor": "other",
			},
			CryptConfig: map[string]string{
				"password":  "correct-horse-battery-staple",
				"password2": "extra-salt-value",
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Factory.Open crypt webdav failed: %v", err)
		}
		defer cryptBE.Close()

		caps := cryptBE.Capabilities()
		if caps.PreferredHash != provider.HashNone {
			t.Fatalf("expected PreferredHash=HashNone under crypt, got %q", caps.PreferredHash)
		}
		if !caps.SupportsServerMove {
			t.Fatalf("expected SupportsServerMove preserved under crypt WebDAV")
		}

		// Create a 70 KiB plaintext payload spanning multiple 64 KiB rclone crypt blocks!
		plaintext := make([]byte, 70*1024+123)
		if _, err := io.ReadFull(rand.Reader, plaintext); err != nil {
			t.Fatalf("rand fill: %v", err)
		}

		if _, err := cryptBE.Mkdir(ctx, "secrets"); err != nil {
			t.Fatalf("crypt Mkdir failed: %v", err)
		}
		putEntry, err := cryptBE.Put(ctx, "secrets/diary.bin", bytes.NewReader(plaintext), int64(len(plaintext)), time.Now())
		if err != nil {
			t.Fatalf("crypt Put failed: %v", err)
		}
		// RemoteEntry.Size under crypt captures ciphertext size (> plaintext size).
		if putEntry.Size <= int64(len(plaintext)) {
			t.Fatalf("expected encrypted RemoteEntry.Size > plaintext (%d), got %d", len(plaintext), putEntry.Size)
		}

		// Inspect raw files stored on the WebDAV server wire:
		// 1. Plaintext path "diary.bin" MUST NOT exist on the server.
		// 2. Stored ciphertext differs from plaintext and has size > len(plaintext).
		wireFiles := dav.snapshotFiles()
		if len(wireFiles) != 1 {
			t.Fatalf("expected 1 encrypted file on WebDAV server, got %d: %v", len(wireFiles), wireFiles)
		}
		for wirePath, wireData := range wireFiles {
			if strings.Contains(wirePath, "diary.bin") || strings.Contains(wirePath, "secrets") {
				t.Fatalf("plaintext filename leaked on wire: %q", wirePath)
			}
			if !strings.HasPrefix(wirePath, "Vault/") {
				t.Fatalf("expected encrypted object under RemoteRoot Vault/, got %q", wirePath)
			}
			if bytes.Equal(wireData, plaintext) {
				t.Fatalf("ciphertext on wire equals plaintext!")
			}
			if len(wireData) <= len(plaintext) {
				t.Fatalf("expected ciphertext len (%d) > plaintext len (%d)", len(wireData), len(plaintext))
			}
			if int64(len(wireData)) != putEntry.Size {
				t.Fatalf("RemoteEntry.Size (%d) should match wire ciphertext size (%d)", putEntry.Size, len(wireData))
			}
		}

		// Decrypt full file via Open(0) and verify byte-for-byte equality.
		rc, err := cryptBE.Open(ctx, "secrets/diary.bin", 0)
		if err != nil {
			t.Fatalf("crypt Open(0) failed: %v", err)
		}
		decrypted, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read decrypted stream failed: %v", err)
		}
		if !bytes.Equal(decrypted, plaintext) {
			t.Fatalf("decrypted content does not match original plaintext (got %d bytes, want %d bytes)", len(decrypted), len(plaintext))
		}

		// Decrypt with byte offset crossing into second 64 KiB crypt block!
		offset := int64(66*1024 + 17)
		rcOff, err := cryptBE.Open(ctx, "secrets/diary.bin", offset)
		if err != nil {
			t.Fatalf("crypt Open(offset) failed: %v", err)
		}
		decryptedTail, err := io.ReadAll(rcOff)
		_ = rcOff.Close()
		if err != nil {
			t.Fatalf("read decrypted tail failed: %v", err)
		}
		if !bytes.Equal(decryptedTail, plaintext[offset:]) {
			t.Fatalf("offset-decrypted bytes mismatch (got %d bytes, want %d bytes)", len(decryptedTail), len(plaintext[offset:]))
		}

		// List, Stat, Move, Delete through crypt.
		listEntries, err := cryptBE.List(ctx, "secrets")
		if err != nil || len(listEntries) != 1 || listEntries[0].Name != "diary.bin" || listEntries[0].Size != putEntry.Size {
			t.Fatalf("crypt List mismatch: entries=%+v err=%v", listEntries, err)
		}
		if err := cryptBE.Move(ctx, "secrets/diary.bin", "secrets/diary-v2.bin"); err != nil {
			t.Fatalf("crypt Move failed: %v", err)
		}
		if _, err := cryptBE.Stat(ctx, "secrets/diary-v2.bin"); err != nil {
			t.Fatalf("crypt Stat after move failed: %v", err)
		}
		if err := cryptBE.Delete(ctx, "secrets/diary-v2.bin"); err != nil {
			t.Fatalf("crypt Delete failed: %v", err)
		}
		if _, err := cryptBE.Stat(ctx, "secrets/diary-v2.bin"); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("expected ErrNotFound after crypt delete, got %v", err)
		}
	})
}

func TestWebDAVPacesEveryHTTPRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	base := newMemWebDAVServer("", "", time.Now())
	defer base.Close()
	base.nodes["audit.txt"] = &memWebDAVNode{data: []byte("data"), modTime: time.Now()}
	var mu sync.Mutex
	var calls []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, time.Now())
		mu.Unlock()
		base.serveHTTP(w, r)
	}))
	defer server.Close()
	f := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	spec := provider.RemoteSpec{ID: "paced-webdav", Driver: provider.DriverWebDAV, ProxyURL: "direct", RateLimitQPS: 1,
		Config: map[string]string{"url": server.URL + "/dav", "vendor": "other"}}
	for range 2 {
		backend, err := f.Open(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		defer backend.Close()
		r, err := backend.Open(ctx, "audit.txt", 0)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r)
		r.Close()
		if err != nil || string(body) != "data" {
			t.Fatalf("body = %q, error = %v", body, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 4 {
		t.Fatalf("expected 4 HTTP requests, got %d", len(calls))
	}
	for i := 1; i < len(calls); i++ {
		if gap := calls[i].Sub(calls[i-1]); gap < 900*time.Millisecond {
			t.Fatalf("gap before request %d: %s", i+1, gap)
		}
	}
}

func TestWebDAVCryptRetainsRequestPacerAndRetryAfter(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", time.Now().Add(20*time.Minute).UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	f := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	spec := provider.RemoteSpec{ID: "paced-crypt", Driver: provider.DriverWebDAV, ProxyURL: "direct", RateLimitQPS: 3,
		Config: map[string]string{"url": server.URL, "vendor": "other"}, CryptEnabled: true, CryptConfig: map[string]string{"password": "test-only"}}
	backend, err := f.Open(ctx, spec)
	if err == nil {
		defer backend.Close()
		err = backend.TestConnection(ctx)
	}
	if !errors.Is(err, provider.ErrRateLimited) || provider.RateLimitRetryAfter(err) < 19*time.Minute {
		t.Fatalf("expected HTTP-date cooldown, got %v", err)
	}
	p := f.PacerFor(spec.ID)
	if requests.Load() != 1 || p.CurrentQPS() != 1.5 || p.ConsecutiveRateLimits() != 1 {
		t.Fatalf("requests=%d QPS=%g feedback=%d", requests.Load(), p.CurrentQPS(), p.ConsecutiveRateLimits())
	}
}

// --- 3. OneDrive Delta Client Tests ---

func TestOneDriveDeltaPreservesScopeAndIdentity(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"value":[
			{"id":"moved","name":"moved.txt","parentReference":{"id":"other","path":"/drive/root:/Other"}},
			{"id":"nested","name":"nested.txt","parentReference":{"id":"sub"}},
			{"id":"inside","name":"inside.txt","parentReference":{"id":"root","path":"/drive/root:/PHOTOS"}},
			{"id":"deleted","parentReference":{"id":"root"},"deleted":{"state":"deleted"}}
		],"@odata.deltaLink":"next"}`)
	}))
	defer server.Close()
	client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
		BaseURL: server.URL, DriveID: "drive", RemoteRoot: "/Photos", HTTPClient: server.Client(), AccessToken: "fixture",
	})
	changes, next, reset, err := client.DeltaList(ctx, "previous")
	if err != nil || reset || next != "next" || len(changes) != 4 {
		t.Fatalf("scoped delta = %+v, %q, %t, %v", changes, next, reset, err)
	}
	if !changes[0].Deleted || changes[0].RemoteID != "drive#moved" || changes[0].RelPath != "" {
		t.Fatalf("moved-out item = %+v", changes[0])
	}
	if changes[1].RemoteID != "drive#nested" || changes[1].ParentID != "drive#sub" || changes[1].Name != "nested.txt" || changes[1].RelPath != "" {
		t.Fatalf("pathless nested item = %+v", changes[1])
	}
	if changes[2].RelPath != "inside.txt" || changes[2].ParentID != "drive#root" || changes[2].Deleted {
		t.Fatalf("case-insensitive scope item = %+v", changes[2])
	}
	if !changes[3].Deleted || changes[3].RemoteID != "drive#deleted" {
		t.Fatalf("pathless deletion = %+v", changes[3])
	}
}

func TestCryptBackendDoesNotExposeRawDelta(t *testing.T) {
	for _, driver := range []provider.DriverType{provider.DriverOneDrive, provider.DriverGDrive} {
		t.Run(string(driver), func(t *testing.T) {
			raw := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{})
			backend := provider.NewRcloneBackend(driver, nil, true, false, "", false, 0, raw, nil)
			if backend.Capabilities().SupportsDelta {
				t.Fatal("crypt backend advertises raw provider delta")
			}
			if _, _, _, err := backend.DeltaList(t.Context(), "cursor"); !errors.Is(err, provider.ErrUnsupported) {
				t.Fatalf("encrypted backend delta = %v, want ErrUnsupported", err)
			}
		})
	}
}

func TestOneDriveDeltaClient(t *testing.T) {
	ctx := context.Background()

	// Build a valid 20-byte QuickXorHash base64 value to verify hex decoding.
	rawQX := make([]byte, 20)
	for i := range rawQX {
		rawQX[i] = byte(i + 1)
	}
	qxB64 := base64.StdEncoding.EncodeToString(rawQX)
	qxHex := hex.EncodeToString(rawQX)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer valid-od-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken","message":"expired"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")

		tok := r.URL.Query().Get("token")
		switch {
		case r.URL.Path == "/v1.0/me/drive/root:/Photos:/delta" && tok == "":
			// Page 1 of initial scoped delta.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":   "root-id",
						"name": "root",
						"root": map[string]any{},
					},
					{
						"id":                   "dir-photos",
						"name":                 "Photos",
						"folder":               map[string]any{"childCount": 2},
						"lastModifiedDateTime": "2026-04-01T10:00:00Z",
						"parentReference":      map[string]any{"id": "root-id", "path": "/drive/root:"},
					},
					{
						"id":              "file-outside",
						"name":            "ignore.txt",
						"size":            12,
						"file":            map[string]any{"mimeType": "text/plain"},
						"parentReference": map[string]any{"id": "root-id", "path": "/drive/root:"},
					},
					{
						"id":                   "file-1",
						"name":                 "pic 1.jpg",
						"size":                 2048,
						"eTag":                 `"etag-1"`,
						"lastModifiedDateTime": "2026-04-02T11:22:33Z",
						"file": map[string]any{
							"hashes": map[string]any{"quickXorHash": qxB64},
						},
						"parentReference": map[string]any{"id": "dir-photos", "path": "/drive/root:/Photos/2026"},
					},
				},
				"@odata.nextLink": srv.URL + "/v1.0/me/drive/root:/Photos:/delta?token=page2",
			})

		case r.URL.Path == "/v1.0/me/drive/root:/Photos:/delta" && tok == "page2":
			// Page 2 finishes initial scoped delta and returns deltaLink.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":                   "dir-2026",
						"name":                 "2026",
						"folder":               map[string]any{"childCount": 1},
						"lastModifiedDateTime": "2026-04-02T09:00:00Z",
						"parentReference":      map[string]any{"id": "dir-photos", "path": "/drive/root:/Photos"},
					},
				},
				"@odata.deltaLink": srv.URL + "/v1.0/me/drive/root:/Photos:/delta?token=delta-v1",
			})

		case r.URL.Path == "/v1.0/me/drive/root:/Photos:/delta" && tok == "delta-v1":
			// Incremental page with deletion and update.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":      "file-1",
						"name":    "pic 1.jpg",
						"deleted": map[string]any{"state": "deleted"},
						"parentReference": map[string]any{
							"id":   "dir-photos",
							"path": "/drive/root:/Photos/2026",
						},
					},
				},
				"@odata.deltaLink": srv.URL + "/v1.0/me/drive/root:/Photos:/delta?token=delta-v2",
			})

		case tok == "expired-cursor":
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(`{"error":{"code":"resyncRequired","message":"Resync required"}}`))

		case tok == "rate-limited":
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":"activityLimitReached","message":"slow down"}}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
		BaseURL:     srv.URL + "/v1.0",
		RemoteRoot:  "/Photos",
		HTTPClient:  srv.Client(),
		AccessToken: "valid-od-token",
	})

	// 1. Initial multi-page delta with RemoteRoot filtering & stripping.
	changes, nextCursor, resetRequired, err := client.DeltaList(ctx, "")
	if err != nil || resetRequired {
		t.Fatalf("initial DeltaList failed: reset=%v err=%v", resetRequired, err)
	}
	if !strings.HasSuffix(nextCursor, "token=delta-v1") {
		t.Fatalf("unexpected deltaLink cursor: %q", nextCursor)
	}
	if len(changes) != 2 {
		t.Fatalf("expected 2 scoped changes (root, Photos itself, and ignore.txt skipped), got %d: %+v", len(changes), changes)
	}
	if changes[0].RemoteID != "file-1" || changes[0].RelPath != "2026/pic 1.jpg" ||
		changes[0].HashAlgo != provider.HashQuickXor || changes[0].Hash != qxHex ||
		changes[0].Size != 2048 || changes[0].ETag != `"etag-1"` || changes[0].EntryType != "file" {
		t.Fatalf("unexpected first change: %+v", changes[0])
	}
	if changes[1].RemoteID != "dir-2026" || changes[1].RelPath != "2026" || changes[1].EntryType != "dir" {
		t.Fatalf("unexpected second change: %+v", changes[1])
	}

	// 2. Incremental delta using deltaLink directly.
	incChanges, nextCursor2, resetRequired, err := client.DeltaList(ctx, nextCursor)
	if err != nil || resetRequired {
		t.Fatalf("incremental DeltaList failed: reset=%v err=%v", resetRequired, err)
	}
	if !strings.HasSuffix(nextCursor2, "token=delta-v2") {
		t.Fatalf("unexpected next cursor: %q", nextCursor2)
	}
	if len(incChanges) != 1 || !incChanges[0].Deleted || incChanges[0].RemoteID != "file-1" {
		t.Fatalf("expected deleted change for file-1, got %+v", incChanges)
	}

	// 3. HTTP 410 Gone -> resetRequired=true.
	_, _, resetRequired, err = client.DeltaList(ctx, srv.URL+"/v1.0/me/drive/root:/Photos:/delta?token=expired-cursor")
	if err != nil || !resetRequired {
		t.Fatalf("expected resetRequired=true and nil err on 410 Gone, got reset=%v err=%v", resetRequired, err)
	}

	// 4. HTTP 429 -> ErrRateLimited with RetryAfter.
	_, _, _, err = client.DeltaList(ctx, srv.URL+"/v1.0/me/drive/root:/Photos:/delta?token=rate-limited")
	var rlErr *provider.RateLimitError
	if !errors.As(err, &rlErr) || !errors.Is(err, provider.ErrRateLimited) || rlErr.RetryAfter != 7*time.Second {
		t.Fatalf("expected RateLimitError with RetryAfter=7s, got %v", err)
	}

	// 5. HTTP 401 -> ErrAuthExpired.
	badClient := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
		BaseURL:     srv.URL + "/v1.0",
		HTTPClient:  srv.Client(),
		AccessToken: "bad-token",
	})
	if _, _, _, err := badClient.DeltaList(ctx, ""); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired on HTTP 401, got %v", err)
	}
}

// --- 4. Google Drive Changes Client Tests ---

func TestGDriveDeltaClient(t *testing.T) {
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer valid-gd-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Invalid Credentials"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/drive/v3/changes/startPageToken":
			if r.URL.Query().Get("supportsAllDrives") != "true" {
				t.Errorf("expected supportsAllDrives=true on startPageToken")
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"startPageToken": "100"})

		case "/drive/v3/changes":
			q := r.URL.Query()
			if q.Get("supportsAllDrives") != "true" || q.Get("includeItemsFromAllDrives") != "true" {
				t.Errorf("missing shared drive flags on /changes: %s", r.URL.RawQuery)
			}
			switch q.Get("pageToken") {
			case "100":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"nextPageToken": "101",
					"changes": []map[string]any{
						{
							"fileId":  "gd-file-1",
							"removed": false,
							"file": map[string]any{
								"id":           "gd-file-1",
								"name":         "report.pdf",
								"mimeType":     "application/pdf",
								"parents":      []string{"gd-folder-root"},
								"md5Checksum":  "AABBCCDD11223344",
								"size":         "4096", // Drive API returns size as JSON string!
								"modifiedTime": "2026-04-05T08:15:00Z",
								"trashed":      false,
							},
						},
						{
							// Virtual Google Doc -> MUST be skipped!
							"fileId":  "gd-vdoc-1",
							"removed": false,
							"file": map[string]any{
								"id":       "gd-vdoc-1",
								"name":     "Team Notes",
								"mimeType": "application/vnd.google-apps.document",
								"parents":  []string{"gd-folder-root"},
							},
						},
						{
							// Folder -> included with entry_type="dir"
							"fileId":  "gd-dir-1",
							"removed": false,
							"file": map[string]any{
								"id":           "gd-dir-1",
								"name":         "Invoices",
								"mimeType":     "application/vnd.google-apps.folder",
								"parents":      []string{"gd-folder-root"},
								"modifiedTime": "2026-04-05T08:10:00Z",
							},
						},
					},
				})
			case "101":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"newStartPageToken": "102",
					"changes": []map[string]any{
						{
							// Trashed file -> Deleted=true
							"fileId":  "gd-trashed-1",
							"removed": false,
							"file": map[string]any{
								"id":       "gd-trashed-1",
								"name":     "old.zip",
								"mimeType": "application/zip",
								"parents":  []string{"gd-folder-root"},
								"trashed":  true,
							},
						},
						{
							// Permanently removed (file == nil) -> Deleted=true
							"fileId":  "gd-removed-1",
							"removed": true,
						},
					},
				})
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := provider.NewGDriveDeltaClient(provider.GDriveDeltaConfig{
		BaseURL:     srv.URL + "/drive/v3",
		HTTPClient:  srv.Client(),
		AccessToken: "valid-gd-token",
	})

	// 1. Initial bootstrap fetches startPageToken.
	initChanges, startToken, resetRequired, err := client.DeltaList(ctx, "")
	if err != nil || resetRequired || len(initChanges) != 0 || startToken != "100" {
		t.Fatalf("unexpected startPageToken result: changes=%v token=%q reset=%v err=%v", initChanges, startToken, resetRequired, err)
	}

	// 2. Multi-page incremental changes: virtual doc skipped, trashed & removed marked Deleted=true.
	changes, nextToken, resetRequired, err := client.DeltaList(ctx, startToken)
	if err != nil || resetRequired || nextToken != "102" {
		t.Fatalf("unexpected changes pagination result: token=%q reset=%v err=%v", nextToken, resetRequired, err)
	}
	if len(changes) != 4 {
		t.Fatalf("expected 4 changes (virtual doc filtered out), got %d: %+v", len(changes), changes)
	}
	if changes[0].RemoteID != "gd-file-1" || changes[0].ParentID != "gd-folder-root" ||
		changes[0].Name != "report.pdf" || changes[0].RelPath != "" || changes[0].Size != 4096 ||
		changes[0].HashAlgo != provider.HashMD5 || changes[0].Hash != "aabbccdd11223344" || changes[0].Deleted {
		t.Fatalf("unexpected file change: %+v", changes[0])
	}
	if changes[1].RemoteID != "gd-dir-1" || changes[1].EntryType != "dir" || changes[1].Name != "Invoices" || changes[1].RelPath != "" {
		t.Fatalf("unexpected folder change: %+v", changes[1])
	}
	if changes[2].RemoteID != "gd-trashed-1" || !changes[2].Deleted {
		t.Fatalf("expected trashed file to have Deleted=true: %+v", changes[2])
	}
	if changes[3].RemoteID != "gd-removed-1" || !changes[3].Deleted {
		t.Fatalf("expected removed file to have Deleted=true: %+v", changes[3])
	}

	// 3. HTTP 401 -> ErrAuthExpired.
	badClient := provider.NewGDriveDeltaClient(provider.GDriveDeltaConfig{
		BaseURL:     srv.URL + "/drive/v3",
		HTTPClient:  srv.Client(),
		AccessToken: "expired-token",
	})
	if _, _, _, err := badClient.DeltaList(ctx, "100"); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired on 401, got %v", err)
	}
}

// --- 5. Stateful Mock Quark Server + Direct & rclone/backend/crypt Quark Tests ---

type mockQuarkNode struct {
	fid     string
	pdirFID string
	name    string
	isDir   bool
	data    []byte
	md5     string
	modMs   int64
}

type mockQuarkUploadSession struct {
	taskID    string
	pdirFID   string
	fileName  string
	md5       string
	parts     map[int][]byte
	committed bool
}

type mockQuarkServer struct {
	mu         sync.Mutex
	nextFID    int
	nodes      map[string]*mockQuarkNode // fid -> node
	uploads    map[string]*mockQuarkUploadSession
	rotateNext string // if non-empty, next API response emits Set-Cookie: __puus=<rotateNext>
	lastPR     string
	srv        *httptest.Server
}

func newMockQuarkServer() *mockQuarkServer {
	m := &mockQuarkServer{
		nextFID: 1,
		nodes: map[string]*mockQuarkNode{
			"0": {fid: "0", pdirFID: "", name: "", isDir: true, modMs: time.Now().UnixMilli()},
		},
		uploads: make(map[string]*mockQuarkUploadSession),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	return m
}

func (m *mockQuarkServer) Close()      { m.srv.Close() }
func (m *mockQuarkServer) URL() string { return m.srv.URL }

func (m *mockQuarkServer) seenPR() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastPR
}

func (m *mockQuarkServer) setNextCookieRotation(puus string) {
	m.mu.Lock()
	m.rotateNext = puus
	m.mu.Unlock()
}

func (m *mockQuarkServer) snapshotFiles() map[string][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string][]byte)
	for _, n := range m.nodes {
		if !n.isDir {
			out[n.name] = append([]byte(nil), n.data...)
		}
	}
	return out
}

func (m *mockQuarkServer) allocFID(prefix string) string {
	id := fmt.Sprintf("%s-%d", prefix, m.nextFID)
	m.nextFID++
	return id
}

func (m *mockQuarkServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// Emit queued __puus Set-Cookie rotation and record client pr profile on API requests.
	if strings.HasPrefix(r.URL.Path, "/1/clouddrive/") {
		m.mu.Lock()
		if pr := r.URL.Query().Get("pr"); pr != "" {
			m.lastPR = pr
		}
		rot := m.rotateNext
		m.rotateNext = ""
		m.mu.Unlock()
		if rot != "" {
			http.SetCookie(w, &http.Cookie{Name: "__puus", Value: rot, Path: "/"})
		}
	}

	switch r.URL.Path {
	case "/1/clouddrive/member":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0,
			"data": map[string]any{"nickname": "QuarkTester", "total_capacity": 1000000000},
		})

	case "/1/clouddrive/file/sort":
		pdir := r.URL.Query().Get("pdir_fid")
		m.mu.Lock()
		var list []map[string]any
		for _, n := range m.nodes {
			if n.fid == "0" || n.pdirFID != pdir {
				continue
			}
			isFile := !n.isDir
			list = append(list, map[string]any{
				"fid":        n.fid,
				"file_name":  n.name,
				"pdir_fid":   n.pdirFID,
				"size":       len(n.data),
				"dir":        n.isDir,
				"file":       isFile,
				"md5":        n.md5,
				"updated_at": n.modMs,
			})
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":   200,
			"code":     0,
			"metadata": map[string]any{"_total": len(list), "_count": len(list)},
			"data":     map[string]any{"list": list},
		})

	case "/1/clouddrive/file":
		var req struct {
			PdirFID  string `json:"pdir_fid"`
			FileName string `json:"file_name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		fid := ""
		for _, n := range m.nodes {
			if n.pdirFID == req.PdirFID && n.name == req.FileName && n.isDir {
				fid = n.fid
				break
			}
		}
		if fid == "" {
			fid = m.allocFID("dir")
			m.nodes[fid] = &mockQuarkNode{
				fid:     fid,
				pdirFID: req.PdirFID,
				name:    req.FileName,
				isDir:   true,
				modMs:   time.Now().UnixMilli(),
			}
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0, "data": map[string]any{"fid": fid},
		})

	case "/1/clouddrive/file/upload/pre":
		var req struct {
			PdirFID  string `json:"pdir_fid"`
			FileName string `json:"file_name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		taskID := m.allocFID("task")
		m.uploads[taskID] = &mockQuarkUploadSession{
			taskID:   taskID,
			pdirFID:  req.PdirFID,
			fileName: req.FileName,
			parts:    make(map[int][]byte),
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":   200,
			"code":     0,
			"metadata": map[string]any{"part_size": 32768},
			"data": map[string]any{
				"task_id":     taskID,
				"finish":      false,
				"upload_id":   taskID,
				"obj_key":     "obj/" + taskID,
				"upload_url":  m.srv.URL + "/oss",
				"bucket":      "mock-bucket",
				"auth_info":   "mock-auth",
				"format_type": "application/octet-stream",
			},
		})

	case "/1/clouddrive/file/update/hash":
		var req struct {
			MD5    string `json:"md5"`
			TaskID string `json:"task_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		if sess, ok := m.uploads[req.TaskID]; ok {
			sess.md5 = req.MD5
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0, "data": map[string]any{"finish": false},
		})

	case "/1/clouddrive/file/upload/auth":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0, "data": map[string]any{"auth_key": "OSS signed"},
		})

	case "/1/clouddrive/file/upload/finish":
		var req struct {
			TaskID string `json:"task_id"`
			ObjKey string `json:"obj_key"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		sess := m.uploads[req.TaskID]
		if sess != nil && len(sess.parts) > 0 && !sess.committed {
			m.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":400,"code":40001,"message":"missing OSS CompleteMultipartUpload commit"}`))
			return
		}
		var full []byte
		if sess != nil {
			var partNums []int
			for pn := range sess.parts {
				partNums = append(partNums, pn)
			}
			sort.Ints(partNums)
			for _, pn := range partNums {
				full = append(full, sess.parts[pn]...)
			}
		}
		// Replace existing file with same name in same parent if present.
		fid := ""
		if sess != nil {
			for id, n := range m.nodes {
				if n.pdirFID == sess.pdirFID && n.name == sess.fileName && !n.isDir {
					fid = id
					break
				}
			}
			if fid == "" {
				fid = m.allocFID("file")
			}
			m.nodes[fid] = &mockQuarkNode{
				fid:     fid,
				pdirFID: sess.pdirFID,
				name:    sess.fileName,
				isDir:   false,
				data:    full,
				md5:     sess.md5,
				modMs:   time.Now().UnixMilli(),
			}
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0, "data": map[string]any{"fid": fid},
		})

	case "/1/clouddrive/file/download":
		var req struct {
			FIDs []string `json:"fids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		var links []map[string]any
		if len(req.FIDs) > 0 {
			if n, ok := m.nodes[req.FIDs[0]]; ok && !n.isDir {
				links = append(links, map[string]any{
					"fid":          n.fid,
					"file_name":    n.name,
					"size":         len(n.data),
					"download_url": m.srv.URL + "/dl/" + n.fid,
				})
			}
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0, "data": links})

	case "/1/clouddrive/file/rename":
		var req struct {
			FID      string `json:"fid"`
			FileName string `json:"file_name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		if n, ok := m.nodes[req.FID]; ok {
			n.name = req.FileName
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0})

	case "/1/clouddrive/file/move":
		var req struct {
			ToPdirFID string   `json:"to_pdir_fid"`
			Filelist  []string `json:"filelist"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		for _, fid := range req.Filelist {
			if n, ok := m.nodes[fid]; ok {
				n.pdirFID = req.ToPdirFID
			}
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0, "data": map[string]any{"finish": true},
		})

	case "/1/clouddrive/file/delete":
		var req struct {
			Filelist []string `json:"filelist"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		for _, fid := range req.Filelist {
			delete(m.nodes, fid)
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 200, "code": 0, "data": map[string]any{"finish": true},
		})

	default:
		if strings.HasPrefix(r.URL.Path, "/oss/") && r.Method == http.MethodPut {
			uploadID := r.URL.Query().Get("uploadId")
			partNum, _ := strconv.Atoi(r.URL.Query().Get("partNumber"))
			body, _ := io.ReadAll(r.Body)
			m.mu.Lock()
			if sess, ok := m.uploads[uploadID]; ok {
				sess.parts[partNum] = body
			}
			m.mu.Unlock()
			w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, partNum))
			w.WriteHeader(http.StatusOK)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/oss/") && r.Method == http.MethodPost {
			uploadID := r.URL.Query().Get("uploadId")
			if strings.TrimSpace(r.Header.Get("Content-MD5")) == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var commitDoc struct {
				XMLName xml.Name `xml:"CompleteMultipartUpload"`
				Parts   []struct {
					PartNumber int    `xml:"PartNumber"`
					ETag       string `xml:"ETag"`
				} `xml:"Part"`
			}
			if err := xml.Unmarshal(body, &commitDoc); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			m.mu.Lock()
			if sess, ok := m.uploads[uploadID]; ok {
				sess.committed = true
			}
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><Key>ok</Key></CompleteMultipartUploadResult>`))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/dl/") && r.Method == http.MethodGet {
			fid := strings.TrimPrefix(r.URL.Path, "/dl/")
			m.mu.Lock()
			node, ok := m.nodes[fid]
			var data []byte
			if ok {
				data = append([]byte(nil), node.data...)
			}
			m.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			rangeHdr := r.Header.Get("Range")
			if strings.HasPrefix(rangeHdr, "bytes=") {
				startStr := strings.TrimSuffix(strings.TrimPrefix(rangeHdr, "bytes="), "-")
				start, err := strconv.Atoi(startStr)
				if err == nil && start >= 0 && start <= len(data) {
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(data[start:])
					return
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestQuarkBackendDirectAndRcloneCrypt(t *testing.T) {
	ctx := context.Background()
	provider.RegisterQuarkOpener(newQuarkOpener())

	mock := newMockQuarkServer()
	defer mock.Close()

	var (
		persistMu sync.Mutex
		persisted = make(map[string][]map[string]string)
	)
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, func(remoteID string, _ int64, _, updated map[string]string) error {
		persistMu.Lock()
		cp := make(map[string]string, len(updated))
		for k, v := range updated {
			cp[k] = v
		}
		persisted[remoteID] = append(persisted[remoteID], cp)
		persistMu.Unlock()
		return nil
	})

	t.Run("QuarkWrappedWithRealRcloneCrypt", func(t *testing.T) {
		be, err := factory.Open(ctx, provider.RemoteSpec{
			ID:           "qk-crypt",
			Driver:       provider.DriverQuark,
			CryptEnabled: true,
			RateLimitQPS: 1000,
			Config: map[string]string{
				"base_url": mock.URL(),
				"cookie":   "__pus=abc; __puus=initial_puus",
			},
			CryptConfig: map[string]string{
				"password":  "quark-crypt-master-password",
				"password2": "quark-crypt-salt",
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Factory.Open crypt quark failed: %v", err)
		}
		defer be.Close()

		// Capabilities: PreferredHash=HashNone, while HasFileID & SupportsServerMove remain true!
		caps := be.Capabilities()
		if caps.PreferredHash != provider.HashNone || !caps.HasFileID || !caps.SupportsServerMove || caps.SupportsDelta {
			t.Fatalf("unexpected crypt quark capabilities: %+v", caps)
		}

		// Queue a __puus cookie rotation and trigger API traffic -> must persist through configmap -> SQLiteConfigStorage!
		mock.setNextCookieRotation("rotated_puus_crypt_777")
		if err := be.TestConnection(ctx); err != nil {
			t.Fatalf("crypt quark TestConnection failed: %v", err)
		}

		persistMu.Lock()
		updates := persisted["qk-crypt"]
		persistMu.Unlock()
		if len(updates) == 0 || !strings.Contains(updates[len(updates)-1]["cookie"], "__puus=rotated_puus_crypt_777") {
			t.Fatalf("expected rotated __puus persisted via SQLiteConfigStorage, got %+v", updates)
		}

		// Upload plaintext via crypt -> Quark multipart upload.
		plaintext := bytes.Repeat([]byte("Quark-Crypt-End-To-End-Payload-1234567890!"), 2000) // ~84 KiB (> 64 KiB block)
		if _, err := be.Mkdir(ctx, "backup"); err != nil {
			t.Fatalf("crypt quark Mkdir failed: %v", err)
		}
		putEntry, err := be.Put(ctx, "backup/secret.dat", bytes.NewReader(plaintext), int64(len(plaintext)), time.Now())
		if err != nil {
			t.Fatalf("crypt quark Put failed: %v", err)
		}
		if putEntry.RemoteID == "" {
			t.Fatalf("expected Quark fid preserved as RemoteID through crypt")
		}
		if putEntry.Size <= int64(len(plaintext)) {
			t.Fatalf("expected ciphertext RemoteEntry.Size > plaintext (%d), got %d", len(plaintext), putEntry.Size)
		}

		// Confirm Quark server only saw encrypted filename and encrypted bytes.
		stored := mock.snapshotFiles()
		if len(stored) != 1 {
			t.Fatalf("expected 1 file stored in mock Quark, got %d", len(stored))
		}
		for storedName, storedData := range stored {
			if strings.Contains(storedName, "secret.dat") {
				t.Fatalf("plaintext filename leaked to Quark: %q", storedName)
			}
			if bytes.Equal(storedData, plaintext) {
				t.Fatalf("plaintext bytes leaked to Quark!")
			}
			if len(storedData) <= len(plaintext) {
				t.Fatalf("expected stored ciphertext size (%d) > plaintext size (%d)", len(storedData), len(plaintext))
			}
		}

		// Download full and with Range offset across 64 KiB boundary!
		rc, err := be.Open(ctx, "backup/secret.dat", 0)
		if err != nil {
			t.Fatalf("crypt quark Open(0) failed: %v", err)
		}
		gotFull, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(gotFull, plaintext) {
			t.Fatalf("crypt quark full decrypt mismatch: err=%v len=%d want=%d", err, len(gotFull), len(plaintext))
		}

		const seekOff = int64(65536 + 99)
		rcOff, err := be.Open(ctx, "backup/secret.dat", seekOff)
		if err != nil {
			t.Fatalf("crypt quark Open(offset) failed: %v", err)
		}
		gotTail, err := io.ReadAll(rcOff)
		_ = rcOff.Close()
		if err != nil || !bytes.Equal(gotTail, plaintext[seekOff:]) {
			t.Fatalf("crypt quark offset decrypt mismatch: err=%v len=%d want=%d", err, len(gotTail), len(plaintext[seekOff:]))
		}

		// List, Move, Delete through crypt -> rclone_quark -> quark.Client.
		entries, err := be.List(ctx, "backup")
		if err != nil || len(entries) != 1 || entries[0].Name != "secret.dat" || entries[0].RemoteID == "" {
			t.Fatalf("crypt quark List unexpected: entries=%+v err=%v", entries, err)
		}
		if err := be.Move(ctx, "backup/secret.dat", "backup/moved.dat"); err != nil {
			t.Fatalf("crypt quark Move failed: %v", err)
		}
		if _, err := be.Stat(ctx, "backup/moved.dat"); err != nil {
			t.Fatalf("crypt quark Stat after move failed: %v", err)
		}
		if err := be.Delete(ctx, "backup/moved.dat"); err != nil {
			t.Fatalf("crypt quark Delete failed: %v", err)
		}
		if _, err := be.Stat(ctx, "backup/moved.dat"); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("expected ErrNotFound after delete, got %v", err)
		}
	})

	t.Run("QuarkDirectWithoutCrypt", func(t *testing.T) {
		be, err := factory.Open(ctx, provider.RemoteSpec{
			ID:           "qk-direct",
			Driver:       provider.DriverQuark,
			CryptEnabled: false,
			RemoteRoot:   "/PlainRoot",
			RateLimitQPS: 1000,
			Config: map[string]string{
				"base_url": mock.URL(),
				"cookie":   "__pus=direct; __puus=direct_v1",
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Factory.Open direct quark failed: %v", err)
		}
		defer be.Close()

		if _, err := be.Mkdir(ctx, ""); err != nil {
			t.Fatalf("direct quark Mkdir root failed: %v", err)
		}
		data := []byte("plain quark direct file")
		entry, err := be.Put(ctx, "note.txt", bytes.NewReader(data), int64(len(data)), time.Now())
		if err != nil || entry.RelPath != "note.txt" {
			t.Fatalf("direct quark Put failed: entry=%+v err=%v", entry, err)
		}
		rc, err := be.Open(ctx, "note.txt", 6)
		if err != nil {
			t.Fatalf("direct quark Open failed: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "quark direct file" {
			t.Fatalf("direct quark read mismatch: got %q", string(got))
		}
	})
}

func TestUCBackendDirectAndRcloneCrypt(t *testing.T) {
	ctx := context.Background()
	provider.RegisterQuarkOpener(newQuarkOpener())

	mock := newMockQuarkServer()
	defer mock.Close()

	var (
		persistMu sync.Mutex
		persisted = make(map[string][]map[string]string)
	)
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, func(remoteID string, _ int64, _, updated map[string]string) error {
		persistMu.Lock()
		cp := make(map[string]string, len(updated))
		for k, v := range updated {
			cp[k] = v
		}
		persisted[remoteID] = append(persisted[remoteID], cp)
		persistMu.Unlock()
		return nil
	})

	t.Run("UCWrappedWithRealRcloneCrypt", func(t *testing.T) {
		be, err := factory.Open(ctx, provider.RemoteSpec{
			ID:           "uc-crypt",
			Driver:       provider.DriverUC,
			CryptEnabled: true,
			RateLimitQPS: 1000,
			Config: map[string]string{
				"base_url": mock.URL(),
				"cookie":   "__pus=uc-abc; __puus=uc_init",
			},
			CryptConfig: map[string]string{
				"password":  "uc-crypt-master-password",
				"password2": "uc-crypt-salt",
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Factory.Open crypt uc failed: %v", err)
		}
		defer be.Close()

		caps := be.Capabilities()
		if caps.PreferredHash != provider.HashNone || !caps.HasFileID || !caps.SupportsServerMove || caps.SupportsDelta {
			t.Fatalf("unexpected crypt uc capabilities: %+v", caps)
		}

		mock.setNextCookieRotation("uc_rotated_puus_999")
		if err := be.TestConnection(ctx); err != nil {
			t.Fatalf("crypt uc TestConnection failed: %v", err)
		}
		if gotPR := mock.seenPR(); gotPR != "UCBrowser" {
			t.Fatalf("expected UC pr=UCBrowser, got %q", gotPR)
		}

		persistMu.Lock()
		updates := persisted["uc-crypt"]
		persistMu.Unlock()
		if len(updates) == 0 || !strings.Contains(updates[len(updates)-1]["cookie"], "__puus=uc_rotated_puus_999") {
			t.Fatalf("expected rotated UC __puus persisted via SQLiteConfigStorage, got %+v", updates)
		}

		plaintext := bytes.Repeat([]byte("UC-Pan-Crypt-Payload-ABCDEF0123456789!"), 2000) // ~76 KiB (> 64 KiB block)
		if _, err := be.Mkdir(ctx, "ucvault"); err != nil {
			t.Fatalf("crypt uc Mkdir failed: %v", err)
		}
		putEntry, err := be.Put(ctx, "ucvault/doc.bin", bytes.NewReader(plaintext), int64(len(plaintext)), time.Now())
		if err != nil || putEntry.RemoteID == "" || putEntry.Size <= int64(len(plaintext)) {
			t.Fatalf("crypt uc Put unexpected: entry=%+v err=%v", putEntry, err)
		}

		for storedName, storedData := range mock.snapshotFiles() {
			if strings.Contains(storedName, "doc.bin") || bytes.Equal(storedData, plaintext) {
				t.Fatalf("UC crypt leaked plaintext name or bytes: %q", storedName)
			}
		}

		rc, err := be.Open(ctx, "ucvault/doc.bin", 0)
		if err != nil {
			t.Fatalf("crypt uc Open(0) failed: %v", err)
		}
		gotFull, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(gotFull, plaintext) {
			t.Fatalf("crypt uc full decrypt mismatch: err=%v len=%d want=%d", err, len(gotFull), len(plaintext))
		}

		const seekOff = int64(65536 + 77)
		rcOff, err := be.Open(ctx, "ucvault/doc.bin", seekOff)
		if err != nil {
			t.Fatalf("crypt uc Open(offset) failed: %v", err)
		}
		gotTail, err := io.ReadAll(rcOff)
		_ = rcOff.Close()
		if err != nil || !bytes.Equal(gotTail, plaintext[seekOff:]) {
			t.Fatalf("crypt uc offset decrypt mismatch: err=%v len=%d want=%d", err, len(gotTail), len(plaintext[seekOff:]))
		}

		if err := be.Move(ctx, "ucvault/doc.bin", "ucvault/renamed.bin"); err != nil {
			t.Fatalf("crypt uc Move failed: %v", err)
		}
		entries, err := be.List(ctx, "ucvault")
		if err != nil || len(entries) != 1 || entries[0].Name != "renamed.bin" {
			t.Fatalf("crypt uc List unexpected: entries=%+v err=%v", entries, err)
		}
		if err := be.Delete(ctx, "ucvault/renamed.bin"); err != nil {
			t.Fatalf("crypt uc Delete failed: %v", err)
		}
		if _, err := be.Stat(ctx, "ucvault/renamed.bin"); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("expected ErrNotFound after UC delete, got %v", err)
		}
	})

	t.Run("UCDirectWithoutCrypt", func(t *testing.T) {
		be, err := factory.Open(ctx, provider.RemoteSpec{
			ID:           "uc-direct",
			Driver:       provider.DriverUC,
			CryptEnabled: false,
			RemoteRoot:   "/UCRoot",
			RateLimitQPS: 1000,
			Config: map[string]string{
				"base_url": mock.URL(),
				"cookie":   "__pus=uc-dir; __puus=uc-dir-v1",
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Factory.Open direct uc failed: %v", err)
		}
		defer be.Close()

		if _, err := be.Mkdir(ctx, ""); err != nil {
			t.Fatalf("direct uc Mkdir failed: %v", err)
		}
		data := []byte("plain uc direct file")
		entry, err := be.Put(ctx, "hello.txt", bytes.NewReader(data), int64(len(data)), time.Now())
		if err != nil || entry.RelPath != "hello.txt" {
			t.Fatalf("direct uc Put failed: entry=%+v err=%v", entry, err)
		}
		if gotPR := mock.seenPR(); gotPR != "UCBrowser" {
			t.Fatalf("expected direct UC pr=UCBrowser, got %q", gotPR)
		}
		rc, err := be.Open(ctx, "hello.txt", 6)
		if err != nil {
			t.Fatalf("direct uc Open failed: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "uc direct file" {
			t.Fatalf("direct uc read mismatch: got %q", string(got))
		}
	})
}

// --- 5b. Stateful Mock 123Pan OpenAPI Server + Direct & rclone/backend/crypt Tests ---

type mockPan123Node struct {
	id        int64
	parentID  int64
	name      string
	isDir     bool
	data      []byte
	etag      string
	updatedAt string
	trashed   bool
}

type mockPan123Upload struct {
	preuploadID string
	parentID    int64
	name        string
	etag        string
	duplicate   int
	slices      map[int][]byte
}

type mockPan123Server struct {
	mu             sync.Mutex
	nextID         int64
	nodes          map[int64]*mockPan123Node
	uploads        map[string]*mockPan123Upload
	token          string
	forceMultipart bool
	srv            *httptest.Server
}

func newMockPan123Server() *mockPan123Server {
	m := &mockPan123Server{
		nextID:  100,
		nodes:   make(map[int64]*mockPan123Node),
		uploads: make(map[string]*mockPan123Upload),
		token:   "pan123-mock-token-1",
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	return m
}

func (m *mockPan123Server) Close()      { m.srv.Close() }
func (m *mockPan123Server) URL() string { return m.srv.URL }

func (m *mockPan123Server) snapshotFiles() map[string][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string][]byte)
	for _, n := range m.nodes {
		if !n.isDir && !n.trashed {
			out[n.name] = append([]byte(nil), n.data...)
		}
	}
	return out
}

func (m *mockPan123Server) upsertFileLocked(parentID int64, name, etag string, duplicate int, data []byte) int64 {
	if duplicate == 2 {
		for _, n := range m.nodes {
			if !n.trashed && !n.isDir && n.parentID == parentID && n.name == name {
				n.data = append([]byte(nil), data...)
				n.etag = etag
				n.updatedAt = time.Now().UTC().Format(time.RFC3339)
				return n.id
			}
		}
	}
	m.nextID++
	id := m.nextID
	m.nodes[id] = &mockPan123Node{
		id:        id,
		parentID:  parentID,
		name:      name,
		isDir:     false,
		data:      append([]byte(nil), data...),
		etag:      etag,
		updatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	return id
}

func (m *mockPan123Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/dl/") && r.Method == http.MethodGet {
		fid, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/dl/"), 10, 64)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		n, ok := m.nodes[fid]
		var data []byte
		if ok && !n.trashed && !n.isDir {
			data = append([]byte(nil), n.data...)
		} else {
			ok = false
		}
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rangeHdr := r.Header.Get("Range")
		if strings.HasPrefix(rangeHdr, "bytes=") {
			spec := strings.TrimPrefix(rangeHdr, "bytes=")
			parts := strings.SplitN(spec, "-", 2)
			start, sErr := strconv.Atoi(parts[0])
			end := len(data) - 1
			if len(parts) == 2 && parts[1] != "" {
				if parsedEnd, eErr := strconv.Atoi(parts[1]); eErr == nil && parsedEnd < end {
					end = parsedEnd
				}
			}
			if sErr == nil && start >= 0 && start <= len(data) {
				if start == len(data) {
					w.WriteHeader(http.StatusPartialContent)
					return
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data[start : end+1])
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/api/v1/access_token" {
		var req struct {
			ClientID     string `json:"clientID"`
			ClientSecret string `json:"clientSecret"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ClientID == "" || req.ClientSecret == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"accessToken": m.token,
				"expiredAt":   time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
			},
		})
		return
	}

	if r.Header.Get("Authorization") != "Bearer "+m.token {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "unauthorized"})
		return
	}

	switch r.URL.Path {
	case "/api/v1/user/info":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"uid":            123456,
				"nickname":       "Pan123Tester",
				"spaceUsed":      1024,
				"spacePermanent": 1073741824,
				"spaceTemp":      0,
			},
		})

	case "/api/v2/file/list":
		parentID, _ := strconv.ParseInt(r.URL.Query().Get("parentFileId"), 10, 64)
		m.mu.Lock()
		var list []map[string]any
		for _, n := range m.nodes {
			if n.trashed || n.parentID != parentID {
				continue
			}
			tVal := 0
			sz := len(n.data)
			if n.isDir {
				tVal = 1
				sz = 0
			}
			list = append(list, map[string]any{
				"fileId":       n.id,
				"filename":     n.name,
				"type":         tVal,
				"size":         sz,
				"etag":         n.etag,
				"parentFileId": n.parentID,
				"trashed":      0,
				"updateAt":     n.updatedAt,
			})
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"lastFileId": -1,
				"fileList":   list,
			},
		})

	case "/upload/v1/file/mkdir":
		var req struct {
			Name     string `json:"name"`
			ParentID int64  `json:"parentID"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		var dirID int64
		for _, n := range m.nodes {
			if !n.trashed && n.isDir && n.parentID == req.ParentID && n.name == req.Name {
				dirID = n.id
				break
			}
		}
		if dirID == 0 {
			m.nextID++
			dirID = m.nextID
			m.nodes[dirID] = &mockPan123Node{
				id:        dirID,
				parentID:  req.ParentID,
				name:      req.Name,
				isDir:     true,
				updatedAt: time.Now().UTC().Format(time.RFC3339),
			}
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"dirID": dirID},
		})

	case "/upload/v2/file/domain":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": []string{m.srv.URL},
		})

	case "/upload/v2/file/single/create":
		m.mu.Lock()
		forceMulti := m.forceMultipart
		m.mu.Unlock()
		if forceMulti {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 500, "message": "force multipart"})
			return
		}
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		parentID, _ := strconv.ParseInt(r.FormValue("parentFileID"), 10, 64)
		name := r.FormValue("filename")
		etag := r.FormValue("etag")
		dup, _ := strconv.Atoi(r.FormValue("duplicate"))
		f, _, err := r.FormFile("file")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(f)
		_ = f.Close()
		m.mu.Lock()
		fid := m.upsertFileLocked(parentID, name, etag, dup, data)
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"fileID": fid, "completed": true},
		})

	case "/upload/v2/file/create":
		var req struct {
			ParentFileID int64  `json:"parentFileID"`
			Filename     string `json:"filename"`
			Etag         string `json:"etag"`
			Size         int64  `json:"size"`
			Duplicate    int    `json:"duplicate"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		m.nextID++
		preID := fmt.Sprintf("pre-%d", m.nextID)
		m.uploads[preID] = &mockPan123Upload{
			preuploadID: preID,
			parentID:    req.ParentFileID,
			name:        req.Filename,
			etag:        req.Etag,
			duplicate:   req.Duplicate,
			slices:      make(map[int][]byte),
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"preuploadID": preID,
				"reuse":       false,
				"sliceSize":   32768,
				"servers":     []string{m.srv.URL},
			},
		})

	case "/upload/v2/file/slice":
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		preID := r.FormValue("preuploadID")
		sliceNo, _ := strconv.Atoi(r.FormValue("sliceNo"))
		f, _, err := r.FormFile("slice")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(f)
		_ = f.Close()
		m.mu.Lock()
		if up, ok := m.uploads[preID]; ok {
			up.slices[sliceNo] = data
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})

	case "/upload/v2/file/upload_complete":
		var req struct {
			PreuploadID string `json:"preuploadID"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		up := m.uploads[req.PreuploadID]
		var fid int64
		if up != nil {
			var nums []int
			for no := range up.slices {
				nums = append(nums, no)
			}
			sort.Ints(nums)
			var full []byte
			for _, no := range nums {
				full = append(full, up.slices[no]...)
			}
			fid = m.upsertFileLocked(up.parentID, up.name, up.etag, up.duplicate, full)
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"completed": true, "fileID": fid},
		})

	case "/api/v1/file/download_info":
		fid, _ := strconv.ParseInt(r.URL.Query().Get("fileId"), 10, 64)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"downloadUrl": fmt.Sprintf("%s/dl/%d", m.srv.URL, fid),
			},
		})

	case "/api/v1/file/move":
		var req struct {
			FileIDs        []int64 `json:"fileIDs"`
			ToParentFileID int64   `json:"toParentFileID"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		for _, id := range req.FileIDs {
			if n, ok := m.nodes[id]; ok {
				n.parentID = req.ToParentFileID
			}
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})

	case "/api/v1/file/name":
		var req struct {
			FileID   int64  `json:"fileId"`
			FileName string `json:"fileName"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		if n, ok := m.nodes[req.FileID]; ok {
			n.name = req.FileName
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})

	case "/api/v1/file/trash":
		var req struct {
			FileIDs []int64 `json:"fileIDs"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		for _, id := range req.FileIDs {
			if n, ok := m.nodes[id]; ok {
				n.trashed = true
			}
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestPan123BackendDirectAndRcloneCrypt(t *testing.T) {
	ctx := context.Background()
	provider.RegisterPan123Opener(newPan123Opener())

	mock := newMockPan123Server()
	defer mock.Close()

	var (
		persistMu sync.Mutex
		persisted = make(map[string][]map[string]string)
	)
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, func(remoteID string, _ int64, _, updated map[string]string) error {
		persistMu.Lock()
		cp := make(map[string]string, len(updated))
		for k, v := range updated {
			cp[k] = v
		}
		persisted[remoteID] = append(persisted[remoteID], cp)
		persistMu.Unlock()
		return nil
	})

	t.Run("Pan123WrappedWithRealRcloneCrypt", func(t *testing.T) {
		openerCalls := 0
		opener := newPan123Opener()
		factory.SetPan123Opener(func(ctx context.Context, opts provider.Pan123Options) (provider.Backend, error) {
			openerCalls++
			if opts.Pacer == nil || opts.Pacer != factory.PacerFor("pan123-crypt") || opts.RateLimitQPS != 1000 {
				t.Errorf("OpenAPI crypt did not receive the factory pacer and configured rate: %v QPS", opts.RateLimitQPS)
			}
			return opener(ctx, opts)
		})
		t.Cleanup(func() { factory.SetPan123Opener(nil) })
		be, err := factory.Open(ctx, provider.RemoteSpec{
			ID:           "pan123-crypt",
			Driver:       provider.DriverPan123,
			CryptEnabled: true,
			Config: map[string]string{
				"protocol":          "open_api",
				"client_id":         "cid-pan123",
				"client_secret":     "csec-pan123",
				"open_api_base_url": mock.URL(),
				"rate_limit_qps":    "1000",
			},
			CryptConfig: map[string]string{
				"password":  "pan123-crypt-master-password",
				"password2": "pan123-crypt-salt",
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Factory.Open crypt pan123 failed: %v", err)
		}
		defer be.Close()
		if openerCalls != 1 {
			t.Errorf("local 123Pan opener called %d times, want 1", openerCalls)
		}

		caps := be.Capabilities()
		if caps.PreferredHash != provider.HashNone || !caps.HasFileID || !caps.SupportsServerMove || caps.SupportsDelta || caps.DefaultQPS != 1000 {
			t.Fatalf("unexpected crypt pan123 capabilities: %+v", caps)
		}

		if err := be.TestConnection(ctx); err != nil {
			t.Fatalf("crypt pan123 TestConnection failed: %v", err)
		}

		persistMu.Lock()
		updates := persisted["pan123-crypt"]
		persistMu.Unlock()
		merged := make(map[string]string)
		for _, upd := range updates {
			for k, v := range upd {
				merged[k] = v
			}
		}
		if merged["access_token"] != "pan123-mock-token-1" || merged["token_expires_at"] == "" {
			t.Fatalf("expected acquired 123Pan access_token persisted via SQLiteConfigStorage, got %+v", updates)
		}

		// Force multipart upload path as well to verify multi-slice encryption upload.
		mock.mu.Lock()
		mock.forceMultipart = true
		mock.mu.Unlock()
		defer func() {
			mock.mu.Lock()
			mock.forceMultipart = false
			mock.mu.Unlock()
		}()

		plaintext := bytes.Repeat([]byte("Pan123-Crypt-End-To-End-Payload-9876543210!"), 2000) // ~86 KiB (> 64 KiB block)
		if _, err := be.Mkdir(ctx, "vault"); err != nil {
			t.Fatalf("crypt pan123 Mkdir failed: %v", err)
		}
		putEntry, err := be.Put(ctx, "vault/secret.dat", bytes.NewReader(plaintext), int64(len(plaintext)), time.Now())
		if err != nil {
			t.Fatalf("crypt pan123 Put failed: %v", err)
		}
		if putEntry.RemoteID == "" || putEntry.Size <= int64(len(plaintext)) {
			t.Fatalf("crypt pan123 Put unexpected entry: %+v", putEntry)
		}

		stored := mock.snapshotFiles()
		if len(stored) != 1 {
			t.Fatalf("expected 1 file stored in mock 123Pan, got %d", len(stored))
		}
		for storedName, storedData := range stored {
			if strings.Contains(storedName, "secret.dat") || bytes.Equal(storedData, plaintext) {
				t.Fatalf("plaintext filename or bytes leaked to 123Pan: %q", storedName)
			}
			if len(storedData) <= len(plaintext) {
				t.Fatalf("expected ciphertext size (%d) > plaintext (%d)", len(storedData), len(plaintext))
			}
		}

		rc, err := be.Open(ctx, "vault/secret.dat", 0)
		if err != nil {
			t.Fatalf("crypt pan123 Open(0) failed: %v", err)
		}
		gotFull, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(gotFull, plaintext) {
			t.Fatalf("crypt pan123 full decrypt mismatch: err=%v len=%d want=%d", err, len(gotFull), len(plaintext))
		}

		const seekOff = int64(65536 + 123)
		rcOff, err := be.Open(ctx, "vault/secret.dat", seekOff)
		if err != nil {
			t.Fatalf("crypt pan123 Open(offset) failed: %v", err)
		}
		gotTail, err := io.ReadAll(rcOff)
		_ = rcOff.Close()
		if err != nil || !bytes.Equal(gotTail, plaintext[seekOff:]) {
			t.Fatalf("crypt pan123 offset decrypt mismatch: err=%v len=%d want=%d", err, len(gotTail), len(plaintext[seekOff:]))
		}

		entries, err := be.List(ctx, "vault")
		if err != nil || len(entries) != 1 || entries[0].Name != "secret.dat" || entries[0].RemoteID == "" {
			t.Fatalf("crypt pan123 List unexpected: entries=%+v err=%v", entries, err)
		}
		if err := be.Move(ctx, "vault/secret.dat", "vault/moved.dat"); err != nil {
			t.Fatalf("crypt pan123 Move failed: %v", err)
		}
		if _, err := be.Stat(ctx, "vault/moved.dat"); err != nil {
			t.Fatalf("crypt pan123 Stat after move failed: %v", err)
		}
		if err := be.Delete(ctx, "vault/moved.dat"); err != nil {
			t.Fatalf("crypt pan123 Delete failed: %v", err)
		}
		if _, err := be.Stat(ctx, "vault/moved.dat"); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("expected ErrNotFound after 123Pan delete, got %v", err)
		}
	})

	t.Run("Pan123DirectWithoutCrypt", func(t *testing.T) {
		be, err := factory.Open(ctx, provider.RemoteSpec{
			ID:           "pan123-direct",
			Driver:       provider.DriverPan123,
			CryptEnabled: false,
			RemoteRoot:   "/PanRoot",
			RateLimitQPS: 1000,
			Config: map[string]string{
				"protocol":          "open_api",
				"client_id":         "cid-pan123",
				"client_secret":     "csec-pan123",
				"open_api_base_url": mock.URL(),
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Factory.Open direct pan123 failed: %v", err)
		}
		defer be.Close()

		caps := be.Capabilities()
		if caps.PreferredHash != provider.HashMD5 || !caps.HasFileID || !caps.SupportsServerMove {
			t.Fatalf("unexpected direct pan123 capabilities: %+v", caps)
		}

		if _, err := be.Mkdir(ctx, ""); err != nil {
			t.Fatalf("direct pan123 Mkdir root failed: %v", err)
		}
		data := []byte("plain 123pan direct file")
		entry, err := be.Put(ctx, "note.txt", bytes.NewReader(data), int64(len(data)), time.Now())
		if err != nil || entry.RelPath != "note.txt" || entry.RemoteID == "" {
			t.Fatalf("direct pan123 Put failed: entry=%+v err=%v", entry, err)
		}
		rc, err := be.Open(ctx, "note.txt", 6)
		if err != nil {
			t.Fatalf("direct pan123 Open failed: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "123pan direct file" {
			t.Fatalf("direct pan123 read mismatch: got %q", string(got))
		}
	})
}

func TestPan123WebDirectAndCryptShareAccountPacer(t *testing.T) {
	var mu sync.Mutex
	var filename string
	var encrypted []byte
	var published, limited bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/file/list/new":
			var records []map[string]any
			if published {
				records = append(records, map[string]any{"FileId": 42, "FileName": filename, "Size": len(encrypted)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"Next": "-1", "Total": len(records), "InfoList": records}})
		case "/file/upload_request":
			var body struct{ FileName string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			filename = body.FileName
			_, _ = io.WriteString(w, `{"code":0,"data":{"FileId":42,"Bucket":"b","Key":"k","StorageNode":"n","UploadId":"u","SliceSize":"1048576"}}`)
		case "/file/s3_upload_object/auth":
			_, _ = fmt.Fprintf(w, `{"code":0,"data":{"presignedUrls":{"1":"http://%s/put"}}}`, r.Host)
		case "/put":
			var err error
			encrypted, err = io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/file/upload_complete/v2":
			published = true
			_, _ = io.WriteString(w, `{"code":0,"data":{"file_info":{"FileId":42}}}`)
		case "/file/download_info":
			_, _ = fmt.Fprintf(w, `{"code":0,"data":{"DownloadUrl":"http://%s/redirect"}}`, r.Host)
		case "/redirect":
			http.Redirect(w, r, "/download", http.StatusFound)
		case "/download":
			if limited {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(encrypted))
		default:
			t.Errorf("unexpected Web endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx := t.Context()
	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	opener := newPan123Opener()
	factory.SetPan123Opener(func(ctx context.Context, opts provider.Pan123Options) (provider.Backend, error) {
		if opts.Pacer == nil || opts.Pacer != factory.PacerFor("pan123-web") || opts.RateLimitQPS != 100 {
			t.Errorf("unexpected Web pacing options: %v QPS", opts.RateLimitQPS)
		}
		return opener(ctx, opts)
	})
	spec := provider.RemoteSpec{
		ID: "pan123-web", Driver: provider.DriverPan123, ProxyURL: "direct",
		Config: map[string]string{
			"protocol": "web", "access_token": "fixture", "web_api_url": server.URL, "rate_limit_qps": "100",
		},
		CryptConfig: map[string]string{"password": "fixture-key", "password2": "fixture-salt"},
	}
	direct, err := factory.Open(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	spec.CryptEnabled = true
	crypt, err := factory.Open(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer crypt.Close()
	data := bytes.Repeat([]byte("pan123 Web crypt"), 5000)
	if _, err := crypt.Put(ctx, "document.bin", bytes.NewReader(data), int64(len(data)), time.Now()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	plainExposed := filename == "document.bin" || bytes.Contains(encrypted, data)
	mu.Unlock()
	if plainExposed {
		t.Fatal("crypt sent plaintext to the Web backend")
	}
	const offset = 65539
	rc, err := crypt.Open(ctx, "document.bin", offset)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, data[offset:]) {
		t.Fatalf("Web crypt range read returned %d bytes: %v", len(got), err)
	}
	mu.Lock()
	limited = true
	mu.Unlock()
	_, err = crypt.Open(ctx, "document.bin", 0)
	pacer := factory.PacerFor(spec.ID)
	var limit *provider.RateLimitError
	if !errors.As(err, &limit) || limit.RetryAfter != 7*time.Second || pacer.ConsecutiveRateLimits() != 1 || pacer.CooldownRemaining() < 6*time.Second {
		t.Fatalf("crypt CDN rate limit = %v, cooldown=%v, events=%d", err, pacer.CooldownRemaining(), pacer.ConsecutiveRateLimits())
	}
	directCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, err := direct.List(directCtx, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("direct listing during crypt cooldown: %v", err)
	}
}

// --- 5b. Pure-Go S3 Backend (Direct + Real rclone crypt) & SFTP/SMB Section Config Tests ---

type mockS3Obj struct {
	data    []byte
	etag    string
	modTime time.Time
}

type mockRcloneS3Server struct {
	mu            sync.Mutex
	bucket        string
	accessKey     string
	wantUserAgent string
	objects       map[string]*mockS3Obj
	srv           *httptest.Server
}

func newMockRcloneS3Server(bucket, accessKey string) *mockRcloneS3Server {
	m := &mockRcloneS3Server{
		bucket:    bucket,
		accessKey: accessKey,
		objects:   make(map[string]*mockS3Obj),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	return m
}

func (m *mockRcloneS3Server) Close()      { m.srv.Close() }
func (m *mockRcloneS3Server) URL() string { return m.srv.URL }

func (m *mockRcloneS3Server) snapshotObjects() map[string][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string][]byte, len(m.objects))
	for k, v := range m.objects {
		if !strings.HasSuffix(k, "/") {
			out[k] = append([]byte(nil), v.data...)
		}
	}
	return out
}

func (m *mockRcloneS3Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") || !strings.Contains(auth, "Credential="+m.accessKey+"/") {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<Error><Code>InvalidAccessKeyId</Code><Message>bad credentials</Message></Error>`))
		return
	}

	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(trimmed, "/")
	if bucket != m.bucket {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<Error><Code>NoSuchBucket</Code><Message>bucket not found</Message></Error>`))
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if r.UserAgent() != m.wantUserAgent {
		http.Error(w, fmt.Sprintf("User-Agent = %q, want %q", r.UserAgent(), m.wantUserAgent), http.StatusBadRequest)
		return
	}

	if key == "" {
		switch r.Method {
		case http.MethodHead:
			w.WriteHeader(http.StatusOK)
			return
		case http.MethodGet:
			m.handleListV2Locked(w, r.URL.Query())
			return
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
	}

	switch r.Method {
	case http.MethodHead:
		obj, ok := m.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", obj.etag)
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.Header().Set("Last-Modified", obj.modTime.UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)

	case http.MethodGet:
		obj, ok := m.objects[key]
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code><Message>not found</Message></Error>`))
			return
		}
		w.Header().Set("ETag", obj.etag)
		w.Header().Set("Last-Modified", obj.modTime.UTC().Format(http.TimeFormat))
		if rh := r.Header.Get("Range"); strings.HasPrefix(rh, "bytes=") {
			spec := strings.TrimPrefix(rh, "bytes=")
			startStr, endStr, _ := strings.Cut(spec, "-")
			start, _ := strconv.ParseInt(startStr, 10, 64)
			end := int64(len(obj.data))
			if endStr != "" {
				if e, err := strconv.ParseInt(endStr, 10, 64); err == nil && e+1 <= end {
					end = e + 1
				}
			}
			slice := obj.data[start:end]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, len(obj.data)))
			w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(slice)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.data)

	case http.MethodPut:
		if copySrc := r.Header.Get("X-Amz-Copy-Source"); copySrc != "" {
			decoded, err := url.PathUnescape(copySrc)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			sb, sk, ok := strings.Cut(strings.TrimPrefix(decoded, "/"), "/")
			if !ok || sb != m.bucket {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			srcObj, exists := m.objects[sk]
			if !exists {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code><Message>src missing</Message></Error>`))
				return
			}
			cp := &mockS3Obj{
				data:    append([]byte(nil), srcObj.data...),
				etag:    srcObj.etag,
				modTime: time.Now().UTC().Truncate(time.Second),
			}
			m.objects[key] = cp
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `<CopyObjectResult><ETag>%s</ETag></CopyObjectResult>`, cp.etag)
			return
		}
		sum := md5.Sum(body)
		etag := `"` + hex.EncodeToString(sum[:]) + `"`
		m.objects[key] = &mockS3Obj{
			data:    append([]byte(nil), body...),
			etag:    etag,
			modTime: time.Now().UTC().Truncate(time.Second),
		}
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)

	case http.MethodDelete:
		delete(m.objects, key)
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (m *mockRcloneS3Server) handleListV2Locked(w http.ResponseWriter, q url.Values) {
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")

	type contentXML struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
	}
	type prefixXML struct {
		Prefix string `xml:"Prefix"`
	}
	type listResultXML struct {
		XMLName        xml.Name     `xml:"ListBucketResult"`
		IsTruncated    bool         `xml:"IsTruncated"`
		Contents       []contentXML `xml:"Contents"`
		CommonPrefixes []prefixXML  `xml:"CommonPrefixes"`
	}

	keys := make([]string, 0, len(m.objects))
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	var res listResultXML
	seenCP := make(map[string]struct{})
	for _, k := range keys {
		if delimiter != "" {
			rest := strings.TrimPrefix(k, prefix)
			if idx := strings.Index(rest, delimiter); idx >= 0 {
				if k == prefix {
					obj := m.objects[k]
					res.Contents = append(res.Contents, contentXML{
						Key:          k,
						LastModified: obj.modTime.UTC().Format(time.RFC3339),
						ETag:         obj.etag,
						Size:         int64(len(obj.data)),
					})
					continue
				}
				cp := prefix + rest[:idx+len(delimiter)]
				if _, ok := seenCP[cp]; !ok {
					seenCP[cp] = struct{}{}
					res.CommonPrefixes = append(res.CommonPrefixes, prefixXML{Prefix: cp})
				}
				continue
			}
		}
		obj := m.objects[k]
		res.Contents = append(res.Contents, contentXML{
			Key:          k,
			LastModified: obj.modTime.UTC().Format(time.RFC3339),
			ETag:         obj.etag,
			Size:         int64(len(obj.data)),
		})
	}

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(res)
}

func TestS3BackendDirectAndRcloneCrypt(t *testing.T) {
	ctx := context.Background()
	provider.RegisterS3Opener(newS3Opener())

	mock := newMockRcloneS3Server("test-bucket", "AKIA-TEST")
	defer mock.Close()

	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, nil)
	openerCalls := 0
	opener := newS3Opener()
	factory.SetS3Opener(func(ctx context.Context, opts provider.S3Options) (provider.Backend, error) {
		openerCalls++
		return opener(ctx, opts)
	})

	t.Run("S3WrappedWithRealRcloneCrypt", func(t *testing.T) {
		mock.mu.Lock()
		mock.wantUserAgent = "opensync-s3/1.0 (vault)"
		mock.mu.Unlock()
		be, err := factory.Open(ctx, provider.RemoteSpec{
			ID:           "s3-crypt",
			Driver:       provider.DriverS3,
			CryptEnabled: true,
			RemoteRoot:   "/Vault",
			RateLimitQPS: 1000,
			Config: map[string]string{
				"provider":          "Minio",
				"endpoint":          mock.URL(),
				"region":            "us-east-1",
				"bucket":            "test-bucket",
				"access_key_id":     "AKIA-TEST",
				"secret_access_key": "SECRET-TEST",
				"user_agent_suffix": "vault",
				"force_path_style":  "true",
				"directory_markers": "true",
			},
			CryptConfig: map[string]string{
				"password":  "s3-crypt-master-pass",
				"password2": "s3-crypt-salt-value",
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Factory.Open crypt s3 failed: %v", err)
		}
		defer be.Close()
		if openerCalls != 1 {
			t.Errorf("local S3 opener called %d times, want 1", openerCalls)
		}

		caps := be.Capabilities()
		if caps.PreferredHash != provider.HashNone || !caps.SupportsServerMove || caps.SupportsDelta || caps.HasFileID {
			t.Fatalf("unexpected crypt s3 capabilities: %+v", caps)
		}

		if err := be.TestConnection(ctx); err != nil {
			t.Fatalf("crypt s3 TestConnection failed: %v", err)
		}

		// > 64 KiB payload crossing multiple rclone crypt blocks.
		plaintext := make([]byte, 72*1024+137)
		if _, err := io.ReadFull(rand.Reader, plaintext); err != nil {
			t.Fatalf("rand fill: %v", err)
		}

		if _, err := be.Mkdir(ctx, "secrets"); err != nil {
			t.Fatalf("crypt s3 Mkdir failed: %v", err)
		}
		putEntry, err := be.Put(ctx, "secrets/vault.bin", bytes.NewReader(plaintext), int64(len(plaintext)), time.Now())
		if err != nil {
			t.Fatalf("crypt s3 Put failed: %v", err)
		}
		if putEntry.Size <= int64(len(plaintext)) {
			t.Fatalf("expected encrypted RemoteEntry.Size > plaintext (%d), got %d", len(plaintext), putEntry.Size)
		}
		if putEntry.HashAlgo != provider.HashMD5 || putEntry.Hash == "" {
			t.Fatalf("expected ciphertext MD5 hash extracted for S3 crypt object, got algo=%q hash=%q", putEntry.HashAlgo, putEntry.Hash)
		}

		stored := mock.snapshotObjects()
		if len(stored) != 1 {
			t.Fatalf("expected 1 ciphertext object in mock S3, got %d", len(stored))
		}
		for wireKey, wireBytes := range stored {
			if strings.Contains(wireKey, "vault.bin") || strings.Contains(wireKey, "secrets") {
				t.Fatalf("plaintext path leaked to S3 object key: %q", wireKey)
			}
			if !strings.HasPrefix(wireKey, "Vault/") {
				t.Fatalf("expected ciphertext object under Vault/, got %q", wireKey)
			}
			if bytes.Equal(wireBytes, plaintext) {
				t.Fatalf("plaintext bytes leaked to S3")
			}
			if int64(len(wireBytes)) != putEntry.Size {
				t.Fatalf("wire ciphertext size (%d) != RemoteEntry.Size (%d)", len(wireBytes), putEntry.Size)
			}
		}

		// Full decrypt via Open(0).
		rc, err := be.Open(ctx, "secrets/vault.bin", 0)
		if err != nil {
			t.Fatalf("crypt s3 Open(0) failed: %v", err)
		}
		gotFull, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(gotFull, plaintext) {
			t.Fatalf("crypt s3 full decrypt mismatch: err=%v len=%d want=%d", err, len(gotFull), len(plaintext))
		}

		// Range-offset decrypt crossing the 64 KiB crypt block boundary.
		const seekOff = int64(66*1024 + 53)
		rcOff, err := be.Open(ctx, "secrets/vault.bin", seekOff)
		if err != nil {
			t.Fatalf("crypt s3 Open(offset) failed: %v", err)
		}
		gotTail, err := io.ReadAll(rcOff)
		_ = rcOff.Close()
		if err != nil || !bytes.Equal(gotTail, plaintext[seekOff:]) {
			t.Fatalf("crypt s3 offset decrypt mismatch: err=%v len=%d want=%d", err, len(gotTail), len(plaintext[seekOff:]))
		}

		// List, Move, Stat, Delete.
		entries, err := be.List(ctx, "secrets")
		if err != nil || len(entries) != 1 || entries[0].Name != "vault.bin" {
			t.Fatalf("crypt s3 List unexpected: entries=%+v err=%v", entries, err)
		}
		if err := be.Move(ctx, "secrets/vault.bin", "secrets/moved.bin"); err != nil {
			t.Fatalf("crypt s3 Move failed: %v", err)
		}
		if _, err := be.Stat(ctx, "secrets/moved.bin"); err != nil {
			t.Fatalf("crypt s3 Stat moved file failed: %v", err)
		}
		if _, err := be.Stat(ctx, "secrets/vault.bin"); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("expected ErrNotFound for old path after Move, got %v", err)
		}
		if err := be.Delete(ctx, "secrets/moved.bin"); err != nil {
			t.Fatalf("crypt s3 Delete failed: %v", err)
		}
		if _, err := be.Stat(ctx, "secrets/moved.bin"); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("expected ErrNotFound after Delete, got %v", err)
		}
	})

	t.Run("S3DirectWithoutCrypt", func(t *testing.T) {
		mock.mu.Lock()
		mock.wantUserAgent = "opensync-s3/1.0 (direct)"
		mock.mu.Unlock()
		be, err := factory.Open(ctx, provider.RemoteSpec{
			ID:           "s3-direct",
			Driver:       provider.DriverS3,
			CryptEnabled: false,
			RemoteRoot:   "/DirectPrefix",
			RateLimitQPS: 1000,
			Config: map[string]string{
				"provider":           "Minio",
				"endpoint":           mock.URL(),
				"region":             "us-east-1",
				"bucket":             "test-bucket",
				"access_key_id":      "AKIA-TEST",
				"secret_access_key":  "SECRET-TEST",
				"user_agent_suffix":  "direct",
				"force_path_style":   "true",
				"chunk_size":         "5MiB",
				"upload_concurrency": "2",
				"directory_markers":  "true",
			},
			ProxyURL: "direct",
		})
		if err != nil {
			t.Fatalf("Factory.Open direct s3 failed: %v", err)
		}
		defer be.Close()

		caps := be.Capabilities()
		if caps.PreferredHash != provider.HashMD5 || !caps.SupportsServerMove || caps.DefaultConcurrency != 2 {
			t.Fatalf("unexpected direct s3 capabilities: %+v", caps)
		}
		if err := be.TestConnection(ctx); err != nil {
			t.Fatalf("direct s3 TestConnection failed: %v", err)
		}

		payload := []byte("plain direct s3 object payload")
		putEntry, err := be.Put(ctx, "docs/readme.txt", bytes.NewReader(payload), int64(len(payload)), time.Now())
		if err != nil || putEntry.RelPath != "docs/readme.txt" || putEntry.HashAlgo != provider.HashMD5 || putEntry.Hash == "" {
			t.Fatalf("direct s3 Put unexpected: entry=%+v err=%v", putEntry, err)
		}

		stored := mock.snapshotObjects()
		if got, ok := stored["DirectPrefix/docs/readme.txt"]; !ok || !bytes.Equal(got, payload) {
			t.Fatalf("expected object at DirectPrefix/docs/readme.txt, stored keys=%v", stored)
		}

		rc, err := be.Open(ctx, "docs/readme.txt", 6)
		if err != nil {
			t.Fatalf("direct s3 Open(6) failed: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "direct s3 object payload" {
			t.Fatalf("direct s3 Open(6) mismatch: got %q", string(got))
		}

		if err := be.Move(ctx, "docs/readme.txt", "docs/renamed.txt"); err != nil {
			t.Fatalf("direct s3 Move failed: %v", err)
		}
		entries, err := be.List(ctx, "docs")
		if err != nil || len(entries) != 1 || entries[0].RelPath != "docs/renamed.txt" {
			t.Fatalf("direct s3 List unexpected: entries=%+v err=%v", entries, err)
		}
		if err := be.Delete(ctx, "docs/renamed.txt"); err != nil {
			t.Fatalf("direct s3 Delete failed: %v", err)
		}
	})
}

func TestSFTPAndSMBRcloneSectionConfig(t *testing.T) {
	ctx := context.Background()
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, nil)

	// Start a local SSH server to verify end-to-end SFTP PEM parsing, passphrase obscure,
	// password obscure, and normalized host_keys pinning through real rclone/backend/sftp.
	_, srvPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate server ed25519 key: %v", err)
	}
	srvSigner, err := ssh.NewSignerFromKey(srvPriv)
	if err != nil {
		t.Fatalf("server signer: %v", err)
	}
	sshCfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
			return nil, errors.New("reject auth")
		},
	}
	sshCfg.AddHostKey(srvSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sc, _, _, serr := ssh.NewServerConn(conn, sshCfg)
				if serr == nil && sc != nil {
					_ = sc.Close()
				}
			}(c)
		}
	}()
	sshHost, sshPort, _ := net.SplitHostPort(ln.Addr().String())

	// Encrypted client private key PEM with CRLF newlines.
	_, cliPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client ed25519 key: %v", err)
	}
	pemBlock, err := ssh.MarshalPrivateKeyWithPassphrase(cliPriv, "", []byte("pem-secret-1"))
	if err != nil {
		t.Fatalf("marshal encrypted client key: %v", err)
	}
	crlfPEM := strings.ReplaceAll(string(pem.EncodeToMemory(pemBlock)), "\n", "\r\n")

	// Pin a different host key via known_hosts format so rclone sftp parses key_pem,
	// key_file_pass, pass, and normalized host_keys, then fails immediately on mismatch.
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate other ed25519 key: %v", err)
	}
	otherPub, err := ssh.NewPublicKey(otherPriv.Public())
	if err != nil {
		t.Fatalf("ssh public key: %v", err)
	}
	knownLine := knownhosts.Line([]string{net.JoinHostPort(sshHost, sshPort)}, otherPub)

	_, sftpErr := factory.Open(ctx, provider.RemoteSpec{
		ID:       "sftp-sec-1",
		Driver:   provider.DriverSFTP,
		ProxyURL: "direct",
		Config: map[string]string{
			"host":              sshHost,
			"port":              sshPort,
			"user":              "alice",
			"pass":              "sftp-pass-1",
			"key_pem":           crlfPEM,
			"key_file_pass":     "pem-secret-1",
			"known_hosts":       knownLine,
			"shell_type":        "unix",
			"disable_hashcheck": "true",
			"set_modtime":       "true",
			"idle_timeout":      "1m",
			"concurrency":       "32",
			"chunk_size":        "64k",
		},
	})
	if sftpErr == nil || !strings.Contains(strings.ToLower(sftpErr.Error()), "host key mismatch") {
		t.Fatalf("expected SFTP host key mismatch after valid PEM/pass/host_keys parsing, got: %v", sftpErr)
	}

	// SMB opens cleanly with default port=445, domain=WORKGROUP, obscured pass.
	smbBE, err := factory.Open(ctx, provider.RemoteSpec{
		ID:       "smb-sec-1",
		Driver:   provider.DriverSMB,
		ProxyURL: "direct",
		Config: map[string]string{
			"host":               "127.0.0.1",
			"user":               "smbuser",
			"pass":               "smb-clear-pass",
			"spn":                "cifs/fileserver",
			"hide_special_share": "true",
			"case_insensitive":   "true",
			"idle_timeout":       "2m",
		},
	})
	if err != nil {
		t.Fatalf("Factory.Open SMB failed: %v", err)
	}
	defer smbBE.Close()

	var smbSec map[string]string
	for _, secName := range storage.GetSectionList() {
		if secName == "smb_smb-sec-1" || strings.HasPrefix(secName, "smb_smb-sec-1_") {
			if sec, ok := storage.GetSection(secName); ok {
				smbSec = sec
				break
			}
		}
	}
	if smbSec == nil {
		t.Fatalf("expected active smb section registered in storage, sections=%v", storage.GetSectionList())
	}
	if smbSec["type"] != "smb" || smbSec["port"] != "445" || smbSec["domain"] != "WORKGROUP" || smbSec["user"] != "smbuser" {
		t.Fatalf("unexpected smb section defaults: %+v", smbSec)
	}
	if rev, err := obscure.Reveal(smbSec["pass"]); err != nil || rev != "smb-clear-pass" {
		t.Fatalf("unexpected obscured smb pass: %q (err=%v)", rev, err)
	}
	if smbSec["spn"] != "cifs/fileserver" || smbSec["hide_special_share"] != "true" || smbSec["case_insensitive"] != "true" || smbSec["idle_timeout"] != "2m" {
		t.Fatalf("unexpected smb optional fields: %+v", smbSec)
	}
}

// --- 6. Proxy Validation & Error Classification Tests ---

func TestFactoryProxyAndErrorClassification(t *testing.T) {
	ctx := context.Background()
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, func(context.Context) string {
		return "ftp://invalid-global-proxy:21"
	}, nil)

	// Invalid global proxy should fail validation when spec.ProxyURL is empty.
	_, err := factory.Open(ctx, provider.RemoteSpec{
		ID:     "bad-proxy",
		Driver: provider.DriverWebDAV,
		Config: map[string]string{"url": "http://127.0.0.1:1/dav"},
	})
	if err == nil {
		t.Fatalf("expected error for unsupported global proxy scheme")
	}

	// Explicit "direct" overrides invalid global proxy!
	be, err := factory.Open(ctx, provider.RemoteSpec{
		ID:       "direct-override",
		Driver:   provider.DriverWebDAV,
		ProxyURL: "direct",
		Config:   map[string]string{"url": "http://127.0.0.1:1/dav"},
	})
	if err != nil {
		t.Fatalf("expected ProxyURL=direct to override global proxy, got %v", err)
	}
	_ = be.Close()

	// Verify ClassifyError mappings.
	if !errors.Is(provider.ClassifyError(fs.ErrorObjectNotFound), provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for fs.ErrorObjectNotFound")
	}
	if !errors.Is(provider.ClassifyError(errors.New("oauth2: cannot fetch token: 400 Bad Request, invalid_grant")), provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired for invalid_grant")
	}
	if !errors.Is(provider.ClassifyError(errors.New("HTTP 401 Unauthorized")), provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired for HTTP 401")
	}
	if !errors.Is(provider.ClassifyError(errors.New("HTTP 429 Too Many Requests")), provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for HTTP 429")
	}
}
