package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

//go:embed dist
var distFS embed.FS

type cachedAsset struct {
	raw         []byte
	etag        string
	gzipETag    string
	contentType string
	compress    bool

	gzipOnce sync.Once
	gzipData []byte
}

func (a *cachedAsset) gzipped() []byte {
	a.gzipOnce.Do(func() {
		var compressed bytes.Buffer
		zw, err := gzip.NewWriterLevel(&compressed, gzip.BestCompression)
		if err != nil {
			return
		}
		if _, err := zw.Write(a.raw); err != nil {
			_ = zw.Close()
			return
		}
		if err := zw.Close(); err != nil {
			return
		}
		a.gzipData = compressed.Bytes()
	})
	return a.gzipData
}

type assetCache struct {
	mu      sync.RWMutex
	entries map[string]*cachedAsset
}

func newAssetCache() *assetCache {
	return &assetCache{entries: make(map[string]*cachedAsset)}
}

func (c *assetCache) get(name string, sub fs.FS) *cachedAsset {
	c.mu.RLock()
	entry := c.entries[name]
	c.mu.RUnlock()
	if entry != nil {
		return entry
	}

	raw, err := fs.ReadFile(sub, name)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(raw)
	tagHex := hex.EncodeToString(sum[:8])
	entry = &cachedAsset{
		raw:         raw,
		etag:        `"` + tagHex + `"`,
		gzipETag:    `"` + tagHex + `-gzip"`,
		contentType: contentTypeFor(name),
		compress:    compressibleAsset(name),
	}

	c.mu.Lock()
	if existing := c.entries[name]; existing != nil {
		entry = existing
	} else {
		c.entries[name] = entry
	}
	c.mu.Unlock()
	return entry
}

func contentTypeFor(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".html":
		return "text/html; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".txt":
		return "text/plain; charset=utf-8"
	case ".webp":
		return "image/webp"
	case ".png":
		return "image/png"
	case ".ico":
		return "image/x-icon"
	case ".woff2":
		return "font/woff2"
	default:
		return "application/octet-stream"
	}
}

func compressibleAsset(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".js", ".mjs", ".css", ".html", ".json", ".svg", ".txt":
		return true
	default:
		return false
	}
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		encoding := strings.TrimSpace(part)
		if encoding == "" {
			continue
		}
		name, params, _ := strings.Cut(encoding, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		for _, param := range strings.Split(params, ";") {
			key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(strings.TrimSpace(key), "q") {
				if q, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && q <= 0 {
					return false
				}
			}
		}
		return true
	}
	return false
}

func cacheControlFor(name string) string {
	if strings.HasPrefix(name, "assets/") {
		return "public, max-age=31536000, immutable"
	}
	if name == "index.html" {
		return "no-cache"
	}
	return "public, max-age=3600"
}

func isAssetsPath(cleanPath string) bool {
	return cleanPath == "assets" || strings.HasPrefix(cleanPath, "assets/")
}

func etagMatches(r *http.Request, etag string) bool {
	for _, candidate := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if candidate == etag || candidate == "*" {
			return true
		}
	}
	return false
}

// Handler serves the embedded React + Semi Design SPA with index.html fallback.
func Handler() http.Handler {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		panic("webui dist embed missing: " + err.Error())
	}
	return newHandler(sub)
}

func newHandler(sub fs.FS) http.Handler {
	cache := newAssetCache()

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		cleanPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if cleanPath == "" {
			cleanPath = "index.html"
		}
		if info, statErr := fs.Stat(sub, cleanPath); statErr != nil || info.IsDir() {
			if isAssetsPath(cleanPath) {
				http.NotFound(w, r)
				return
			}
			// Fallback to index.html for SPA routes and non-asset directories.
			cleanPath = "index.html"
		}

		asset := cache.get(cleanPath, sub)
		if asset == nil {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Cache-Control", cacheControlFor(cleanPath))
		w.Header().Set("Content-Type", asset.contentType)

		body := asset.raw
		etag := asset.etag
		if asset.compress {
			w.Header().Set("Vary", "Accept-Encoding")
			if acceptsGzip(r) {
				if gz := asset.gzipped(); len(gz) > 0 {
					body = gz
					etag = asset.gzipETag
					w.Header().Set("Content-Encoding", "gzip")
				}
			}
		}

		w.Header().Set("ETag", etag)
		if etagMatches(r, etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}

		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	})
}
