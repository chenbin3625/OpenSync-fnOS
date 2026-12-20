//go:build e2e_bench

package perfbench

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const webDAVCopyBufSize = 256 << 10

var webDAVCopyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, webDAVCopyBufSize)
		return &buf
	},
}

// webDAVServer is a disk-backed RFC 4918 WebDAV server used as the in-process
// cloud endpoint. It streams request and response bodies instead of buffering
// them, so the 5 GiB large-file scenario does not need 5 GiB of RAM.
type webDAVServer struct {
	root   string
	prefix string // URL prefix, e.g. "/dav"

	requests  atomic.Int64
	bytesUp   atomic.Int64
	bytesDown atomic.Int64

	fsMu sync.Mutex // serializes rename/remove/mkdir with each other
}

type serverCounters struct {
	Requests  int64
	BytesUp   int64
	BytesDown int64
}

func (s *webDAVServer) counters() serverCounters {
	return serverCounters{
		Requests:  s.requests.Load(),
		BytesUp:   s.bytesUp.Load(),
		BytesDown: s.bytesDown.Load(),
	}
}

func newWebDAVServer(root, prefix string) (*webDAVServer, error) {
	if root == "" {
		return nil, fmt.Errorf("webdav root must not be empty")
	}
	if err := os.MkdirAll(filepath.Join(root, "sync"), 0o755); err != nil {
		return nil, fmt.Errorf("create webdav root: %w", err)
	}
	prefix = "/" + strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix == "/" {
		prefix = ""
	}
	return &webDAVServer{root: root, prefix: prefix}, nil
}

func (s *webDAVServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)

	rel, ok := s.relPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}

	switch r.Method {
	case "PROPFIND":
		s.handlePropfind(w, r, rel)
	case http.MethodPut:
		s.handlePut(w, r, rel)
	case http.MethodGet, http.MethodHead:
		s.handleGet(w, r, rel)
	case "MKCOL":
		s.handleMkcol(w, r, rel)
	case "MOVE":
		s.handleMove(w, r, rel)
	case http.MethodDelete:
		s.handleDelete(w, r, rel)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// relPath converts a URL path below the configured prefix into a root-relative
// slash path. The empty string denotes the WebDAV root itself.
func (s *webDAVServer) relPath(urlPath string) (string, bool) {
	if s.prefix == "" {
		return cleanRelPath(urlPath)
	}
	if urlPath == s.prefix {
		return "", true
	}
	if !strings.HasPrefix(urlPath, s.prefix+"/") {
		return "", false
	}
	return cleanRelPath(strings.TrimPrefix(urlPath, s.prefix))
}

func cleanRelPath(p string) (string, bool) {
	clean := path.Clean("/" + p)
	rel := strings.TrimPrefix(clean, "/")
	if rel == "." {
		rel = ""
	}
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return rel, true
}

func (s *webDAVServer) diskPath(rel string) (string, bool) {
	if rel == "" {
		return s.root, true
	}
	fsPath := filepath.FromSlash(rel)
	clean := filepath.Clean(fsPath)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.Join(s.root, clean), true
}

func (s *webDAVServer) handlePropfind(w http.ResponseWriter, r *http.Request, rel string) {
	disk, ok := s.diskPath(rel)
	if !ok {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(disk)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	type entry struct {
		rel   string
		isDir bool
		size  int64
		mod   time.Time
	}
	entries := []entry{{rel: rel, isDir: info.IsDir(), size: info.Size(), mod: info.ModTime()}}
	if info.IsDir() && r.Header.Get("Depth") != "0" {
		children, err := os.ReadDir(disk)
		if err != nil {
			http.Error(w, "read directory: "+err.Error(), http.StatusInternalServerError)
			return
		}
		for _, child := range children {
			childInfo, err := child.Info()
			if err != nil {
				continue
			}
			childRel := path.Join(rel, child.Name())
			entries = append(entries, entry{
				rel:   childRel,
				isDir: childInfo.IsDir(),
				size:  childInfo.Size(),
				mod:   childInfo.ModTime(),
			})
		}
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
	for _, e := range entries {
		writeDAVResponse(&b, s.href(e.rel, e.isDir), e.isDir, e.size, e.mod)
	}
	b.WriteString(`</D:multistatus>`)

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, b.String())
}

func writeDAVResponse(b *strings.Builder, href string, isDir bool, size int64, mod time.Time) {
	b.WriteString(`<D:response><D:href>`)
	_ = xml.EscapeText(b, []byte(href))
	b.WriteString(`</D:href><D:propstat><D:prop>`)
	if isDir {
		b.WriteString(`<D:resourcetype><D:collection/></D:resourcetype>`)
	} else {
		b.WriteString(`<D:resourcetype/><D:getcontentlength>`)
		b.WriteString(strconv.FormatInt(size, 10))
		b.WriteString(`</D:getcontentlength><D:getetag>`)
		_ = xml.EscapeText(b, []byte(fmt.Sprintf(`"%x-%x"`, size, mod.UnixNano())))
		b.WriteString(`</D:getetag>`)
	}
	b.WriteString(`<D:getlastmodified>`)
	_ = xml.EscapeText(b, []byte(mod.UTC().Format(http.TimeFormat)))
	b.WriteString(`</D:getlastmodified></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
}

func (s *webDAVServer) href(rel string, isDir bool) string {
	p := s.prefix + "/"
	if rel != "" {
		p += rel
	}
	if isDir && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return (&url.URL{Path: p}).EscapedPath()
}

func (s *webDAVServer) handlePut(w http.ResponseWriter, r *http.Request, rel string) {
	if rel == "" {
		http.Error(w, "cannot write the WebDAV root", http.StatusConflict)
		return
	}
	disk, ok := s.diskPath(rel)
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.fsMu.Lock()
	if info, err := os.Stat(disk); err == nil && info.IsDir() {
		s.fsMu.Unlock()
		http.Error(w, "destination is a directory", http.StatusConflict)
		return
	}
	if err := os.MkdirAll(filepath.Dir(disk), 0o755); err != nil {
		s.fsMu.Unlock()
		http.Error(w, "create parent: "+err.Error(), http.StatusInternalServerError)
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(disk), ".perf-put-*")
	s.fsMu.Unlock()
	if err != nil {
		http.Error(w, "create temp: "+err.Error(), http.StatusInternalServerError)
		return
	}
	tmpName := tmp.Name()
	reader := &countingReader{r: r.Body}
	bufPtr := webDAVCopyBufPool.Get().(*[]byte)
	_, copyErr := io.CopyBuffer(tmp, reader, *bufPtr)
	webDAVCopyBufPool.Put(bufPtr)
	closeErr := tmp.Close()
	s.bytesUp.Add(reader.n)

	if copyErr == nil && closeErr != nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = os.Remove(tmpName)
		http.Error(w, "write upload: "+copyErr.Error(), http.StatusInternalServerError)
		return
	}
	s.fsMu.Lock()
	if info, err := os.Stat(disk); err == nil && info.IsDir() {
		s.fsMu.Unlock()
		_ = os.Remove(tmpName)
		http.Error(w, "destination is a directory", http.StatusConflict)
		return
	}
	if err := os.MkdirAll(filepath.Dir(disk), 0o755); err != nil {
		s.fsMu.Unlock()
		_ = os.Remove(tmpName)
		http.Error(w, "create parent: "+err.Error(), http.StatusInternalServerError)
		return
	}
	err = os.Rename(tmpName, disk)
	s.fsMu.Unlock()
	if err != nil {
		_ = os.Remove(tmpName)
		http.Error(w, "publish upload: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *webDAVServer) handleGet(w http.ResponseWriter, r *http.Request, rel string) {
	disk, ok := s.diskPath(rel)
	if !ok {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(disk)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if info.IsDir() {
		http.Error(w, "is a directory", http.StatusMethodNotAllowed)
		return
	}
	f, err := os.Open(disk)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()

	cw := &countingResponseWriter{ResponseWriter: w}
	http.ServeContent(cw, r, filepath.Base(disk), info.ModTime(), f)
	s.bytesDown.Add(cw.n)
}

func (s *webDAVServer) handleMkcol(w http.ResponseWriter, r *http.Request, rel string) {
	disk, ok := s.diskPath(rel)
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.fsMu.Lock()
	defer s.fsMu.Unlock()
	if info, err := os.Stat(disk); err == nil {
		if info.IsDir() {
			// RFC 4918 says 405 for an existing collection; rclone treats it as OK.
			http.Error(w, "collection already exists", http.StatusMethodNotAllowed)
			return
		}
		http.Error(w, "path is a file", http.StatusConflict)
		return
	}
	if err := os.MkdirAll(disk, 0o755); err != nil {
		http.Error(w, "mkdir: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *webDAVServer) handleMove(w http.ResponseWriter, r *http.Request, srcRel string) {
	dstRel, ok := s.destinationRel(r)
	if !ok {
		http.Error(w, "invalid Destination header", http.StatusBadRequest)
		return
	}
	srcDisk, ok := s.diskPath(srcRel)
	if !ok {
		http.NotFound(w, r)
		return
	}
	dstDisk, ok := s.diskPath(dstRel)
	if !ok {
		http.Error(w, "invalid destination path", http.StatusBadRequest)
		return
	}
	if srcDisk == dstDisk {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if srcRel == "" || dstRel == "" {
		http.Error(w, "cannot move the WebDAV root", http.StatusForbidden)
		return
	}

	s.fsMu.Lock()
	defer s.fsMu.Unlock()

	if _, err := os.Stat(srcDisk); err != nil {
		http.NotFound(w, r)
		return
	}
	overwrote := false
	if _, err := os.Stat(dstDisk); err == nil {
		if strings.EqualFold(r.Header.Get("Overwrite"), "F") {
			http.Error(w, "destination exists", http.StatusPreconditionFailed)
			return
		}
		if err := os.RemoveAll(dstDisk); err != nil {
			http.Error(w, "replace destination: "+err.Error(), http.StatusInternalServerError)
			return
		}
		overwrote = true
	}
	if err := os.MkdirAll(filepath.Dir(dstDisk), 0o755); err != nil {
		http.Error(w, "create destination parent: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.Rename(srcDisk, dstDisk); err != nil {
		http.Error(w, "move: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if overwrote {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func (s *webDAVServer) destinationRel(r *http.Request) (string, bool) {
	raw := strings.TrimSpace(r.Header.Get("Destination"))
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	return s.relPath(u.Path)
}

func (s *webDAVServer) handleDelete(w http.ResponseWriter, r *http.Request, rel string) {
	disk, ok := s.diskPath(rel)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if rel == "" {
		http.Error(w, "cannot delete the WebDAV root", http.StatusForbidden)
		return
	}
	s.fsMu.Lock()
	defer s.fsMu.Unlock()
	if _, err := os.Stat(disk); err != nil {
		http.NotFound(w, r)
		return
	}
	if err := os.RemoveAll(disk); err != nil {
		http.Error(w, "delete: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type countingResponseWriter struct {
	http.ResponseWriter
	n int64
}

func (c *countingResponseWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	return n, err
}
