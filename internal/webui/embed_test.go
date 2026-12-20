package webui

import (
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

func testHandler(t *testing.T) (http.Handler, fs.FS) {
	t.Helper()
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		t.Fatalf("fs.Sub: %v", err)
	}
	return Handler(), sub
}

func TestHandlerCompressesHashedAssets(t *testing.T) {
	handler, sub := testHandler(t)
	assets, err := fs.Glob(sub, "assets/*.js")
	if err != nil || len(assets) == 0 {
		t.Fatalf("find asset: %v (assets=%d)", err, len(assets))
	}
	name := assets[0]
	raw, err := fs.ReadFile(sub, name)
	if err != nil {
		t.Fatalf("read asset: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/"+name, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := rec.Header().Get("ETag"); !strings.HasSuffix(got, `-gzip"`) {
		t.Fatalf("gzip ETag = %q, want -gzip suffix", got)
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer zr.Close()
	decoded, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	if string(decoded) != string(raw) {
		t.Fatalf("decoded asset differs from embedded file")
	}
}

func TestHandlerSupportsETagRevalidation(t *testing.T) {
	handler, sub := testHandler(t)
	assets, err := fs.Glob(sub, "assets/*.css")
	if err != nil || len(assets) == 0 {
		t.Fatalf("find asset: %v (assets=%d)", err, len(assets))
	}
	path := "/" + assets[0]

	first := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	handler.ServeHTTP(first, req)
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	second := httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("If-None-Match", etag)
	handler.ServeHTTP(second, req)
	if second.Code != http.StatusNotModified {
		t.Fatalf("status = %d, want 304", second.Code)
	}
}

func TestHandlerSupportsWeakETagRevalidation(t *testing.T) {
	handler, sub := testHandler(t)
	assets, err := fs.Glob(sub, "assets/*.css")
	if err != nil || len(assets) == 0 {
		t.Fatalf("find asset: %v (assets=%d)", err, len(assets))
	}
	path := "/" + assets[0]

	first := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	handler.ServeHTTP(first, req)
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	second := httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("If-None-Match", "W/"+etag)
	handler.ServeHTTP(second, req)
	if second.Code != http.StatusNotModified {
		t.Fatalf("weak ETag status = %d, want 304", second.Code)
	}
}

func TestHandlerUsesDistinctStrongETagsForIdentityAndGzip(t *testing.T) {
	handler, _ := testHandler(t)

	idRec := httptest.NewRecorder()
	idReq := httptest.NewRequest(http.MethodGet, "/", nil)
	handler.ServeHTTP(idRec, idReq)
	idETag := idRec.Header().Get("ETag")
	if idETag == "" || strings.HasPrefix(idETag, "W/") || strings.HasSuffix(idETag, `-gzip"`) {
		t.Fatalf("identity ETag = %q, want strong un-suffixed ETag", idETag)
	}

	gzRec := httptest.NewRecorder()
	gzReq := httptest.NewRequest(http.MethodGet, "/", nil)
	gzReq.Header.Set("Accept-Encoding", "gzip")
	handler.ServeHTTP(gzRec, gzReq)
	gzETag := gzRec.Header().Get("ETag")
	if gzETag == "" || strings.HasPrefix(gzETag, "W/") || !strings.HasSuffix(gzETag, `-gzip"`) {
		t.Fatalf("gzip ETag = %q, want strong -gzip ETag", gzETag)
	}
	if idETag == gzETag {
		t.Fatalf("identity and gzip ETags must differ, both %q", idETag)
	}

	// Identity index.html supports 304 Not Modified.
	revalID := httptest.NewRecorder()
	revalReq := httptest.NewRequest(http.MethodGet, "/", nil)
	revalReq.Header.Set("If-None-Match", idETag)
	handler.ServeHTTP(revalID, revalReq)
	if revalID.Code != http.StatusNotModified {
		t.Fatalf("identity index.html revalidation = %d, want 304", revalID.Code)
	}

	// Cross-representation ETag must not yield 304.
	cross := httptest.NewRecorder()
	crossReq := httptest.NewRequest(http.MethodGet, "/", nil)
	crossReq.Header.Set("Accept-Encoding", "gzip")
	crossReq.Header.Set("If-None-Match", idETag)
	handler.ServeHTTP(cross, crossReq)
	if cross.Code != http.StatusOK {
		t.Fatalf("cross-representation status = %d, want 200", cross.Code)
	}
}

func TestHandlerRejectsNonGetMethods(t *testing.T) {
	handler, _ := testHandler(t)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
		t.Fatalf("Allow = %q", got)
	}
}

func TestHandlerFallsBackToIndexWithoutCaching(t *testing.T) {
	handler, _ := testHandler(t)
	req := httptest.NewRequest(http.MethodGet, "/connections/123", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("Cache-Control = %q, want no-cache", got)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
}

func TestHandlerServesIdentityWhenGzipDisabled(t *testing.T) {
	handler, _ := testHandler(t)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip;q=0")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want empty", got)
	}
	if got := rec.Header().Get("Vary"); got != "Accept-Encoding" {
		t.Fatalf("Vary = %q, want Accept-Encoding", got)
	}
	if !strings.Contains(rec.Body.String(), "<html") {
		t.Fatalf("identity response does not look like index.html")
	}
}

func TestHandlerReturns404ForAssetsDirAndMissingAssets(t *testing.T) {
	handler, _ := testHandler(t)
	for _, target := range []string{"/assets", "/assets/", "/assets/does-not-exist.js", "/assets/sub/"} {
		t.Run(target, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET %s status = %d, want 404 (location=%q)", target, rec.Code, rec.Header().Get("Location"))
			}
		})
	}
}

func TestHandlerFallsBackForNonAssetDirectory(t *testing.T) {
	sub := fstest.MapFS{
		"index.html":    {Data: []byte("<html>spa</html>")},
		"sub/file.txt":  {Data: []byte("hello")},
		"assets/a.webp": {Data: []byte("RIFFfakewebp")},
	}
	handler := newHandler(sub)

	for _, target := range []string{"/sub", "/sub/"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (location=%q)", target, rec.Code, rec.Header().Get("Location"))
		}
		if rec.Body.String() != "<html>spa</html>" {
			t.Fatalf("GET %s body = %q, want SPA index.html", target, rec.Body.String())
		}
	}
}

func TestHandlerServesBinaryAssetsWithETagAnd304(t *testing.T) {
	sub := fstest.MapFS{
		"index.html":     {Data: []byte("<html>spa</html>")},
		"assets/a.webp":  {Data: []byte("RIFFwebp")},
		"assets/b.png":   {Data: []byte("PNGDATA")},
		"assets/c.ico":   {Data: []byte("ICODATA")},
		"assets/d.woff2": {Data: []byte("WOF2DATA")},
		"assets/e.svg":   {Data: []byte("<svg/>")},
		"assets/f.map":   {Data: []byte("{}")},
	}
	handler := newHandler(sub)

	cases := []struct {
		path        string
		contentType string
		compressed  bool
	}{
		{"/assets/a.webp", "image/webp", false},
		{"/assets/b.png", "image/png", false},
		{"/assets/c.ico", "image/x-icon", false},
		{"/assets/d.woff2", "font/woff2", false},
		{"/assets/e.svg", "image/svg+xml", true},
		{"/assets/f.map", "application/octet-stream", false},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != tc.contentType {
				t.Fatalf("Content-Type = %q, want %q", got, tc.contentType)
			}
			if tc.compressed && rec.Header().Get("Content-Encoding") != "gzip" {
				t.Fatalf("expected gzip encoding for %s", tc.path)
			}
			if !tc.compressed && rec.Header().Get("Content-Encoding") != "" {
				t.Fatalf("unexpected Content-Encoding %q for %s", rec.Header().Get("Content-Encoding"), tc.path)
			}
			etag := rec.Header().Get("ETag")
			if etag == "" {
				t.Fatalf("missing ETag for %s", tc.path)
			}

			reval := httptest.NewRequest(http.MethodGet, tc.path, nil)
			reval.Header.Set("Accept-Encoding", "gzip")
			reval.Header.Set("If-None-Match", etag)
			revalRec := httptest.NewRecorder()
			handler.ServeHTTP(revalRec, reval)
			if revalRec.Code != http.StatusNotModified {
				t.Fatalf("304 revalidation status = %d, want 304", revalRec.Code)
			}
		})
	}
}

func TestHandlerHeadReturnsExplicit200AndNoBody(t *testing.T) {
	handler, _ := testHandler(t)
	for _, enc := range []string{"", "gzip"} {
		req := httptest.NewRequest(http.MethodHead, "/", nil)
		if enc != "" {
			req.Header.Set("Accept-Encoding", enc)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD (enc=%q) status = %d, want 200", enc, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("HEAD (enc=%q) wrote %d bytes", enc, rec.Body.Len())
		}
		if rec.Header().Get("Content-Length") == "" || rec.Header().Get("ETag") == "" {
			t.Fatalf("HEAD (enc=%q) missing Content-Length or ETag", enc)
		}
	}
}

func TestDistEmbedExcludesDotfiles(t *testing.T) {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		t.Fatalf("fs.Sub: %v", err)
	}
	err = fs.WalkDir(sub, ".", func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		for _, part := range strings.Split(p, "/") {
			if strings.HasPrefix(part, ".") {
				t.Fatalf("dotfile embedded in distFS: %s", p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
}

func TestAssetCacheCompressesOnceConcurrently(t *testing.T) {
	sub := fstest.MapFS{
		"index.html": {Data: []byte(strings.Repeat("<html>hello world</html>", 50))},
	}
	cache := newAssetCache()
	var wg sync.WaitGroup
	results := make([][]byte, 16)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			asset := cache.get("index.html", sub)
			if asset == nil {
				t.Errorf("asset nil")
				return
			}
			results[idx] = asset.gzipped()
		}(i)
	}
	wg.Wait()
	if len(results[0]) == 0 {
		t.Fatal("empty gzip result")
	}
	for i := 1; i < len(results); i++ {
		if &results[i][0] != &results[0][0] {
			t.Fatalf("goroutine %d got different gzip slice backing array", i)
		}
	}
}
