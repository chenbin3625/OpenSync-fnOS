package provider_test

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const nutstoreTestPassword = "app-password-1234567890"

func nutstoreTestSpec(server *httptest.Server) provider.RemoteSpec {
	return provider.RemoteSpec{
		ID: "nutstore-test", Driver: provider.DriverWebDAV, ProxyURL: "direct", RateLimitQPS: 1000,
		Config: map[string]string{
			"vendor": "nutstore", "url": server.URL + "/dav", "user": "test@example.com",
			"pass": nutstoreTestPassword, "insecure_skip_verify": "true",
		},
	}
}

func nutstoreTestEntry(w io.Writer, href string, dir bool) {
	fmt.Fprint(w, `<response><href>`)
	_ = xml.EscapeText(w, []byte(href))
	fmt.Fprint(w, `</href><propstat><prop>`)
	if dir {
		fmt.Fprint(w, `<resourcetype><collection/></resourcetype>`)
	} else {
		fmt.Fprint(w, `<resourcetype/><getcontentlength>0</getcontentlength><getetag>"version"</getetag>`)
	}
	fmt.Fprint(w, `</prop><status>HTTP/1.1 200 OK</status></propstat></response>`)
}

func TestNutstorePagedListRetriesOnlyFailedPage(t *testing.T) {
	var firstPage, secondPage atomic.Int32
	dir := (&url.URL{Path: "/dav/中文 目录/"}).EscapedPath()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		body, err := io.ReadAll(r.Body)
		if !ok || user != "test@example.com" || pass != nutstoreTestPassword || r.Method != "PROPFIND" ||
			r.Header.Get("Depth") != "1" || r.URL.EscapedPath() != dir || err != nil || !strings.Contains(string(body), "<getetag/>") {
			t.Error("missing PROPFIND path, XML, Depth or application password")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.RawQuery == "" {
			firstPage.Add(1)
			w.Header().Add("Link", `<?c=last>; rel="last"`)
			w.Header().Add("Link", `<?c=prev>; rel=prev, <?c=abc%2B123>; title="page, two"; rel="next"`)
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprint(w, `<multistatus xmlns="DAV:">`)
			for i := range 749 {
				nutstoreTestEntry(w, fmt.Sprintf("%s%03d.txt", dir, i), false)
			}
			nutstoreTestEntry(w, dir, true) // The directory may appear anywhere in the response.
		} else {
			if r.URL.RawQuery != "c=abc%2B123" {
				t.Errorf("continuation query = %q", r.URL.RawQuery)
			}
			if secondPage.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprint(w, `<multistatus xmlns="DAV:">`)
			nutstoreTestEntry(w, dir, true)
			nutstoreTestEntry(w, dir+url.PathEscape("中文 #%?.txt"), false)
		}
		fmt.Fprint(w, `</multistatus>`)
	}))
	defer srv.Close()
	spec := nutstoreTestSpec(srv)
	spec.RemoteRoot = "/中文 目录/"
	b, err := provider.NewFactory(nil, nil, nil).Open(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	entries, err := b.List(t.Context(), "/")
	if err != nil || len(entries) != 750 || firstPage.Load() != 1 || secondPage.Load() != 2 {
		t.Fatalf("List = %d entries, %v, page requests %d/%d", len(entries), err, firstPage.Load(), secondPage.Load())
	}
	if got := entries[749]; got.Name != "中文 #%?.txt" || got.RelPath != got.Name || got.ETag != `"version"` {
		t.Fatalf("continued entry = %+v", got)
	}
}

func TestNutstoreRejectsIncompletePagination(t *testing.T) {
	for _, link := range []string{
		`</dav/>; rel="next"`,
		`<https://another.example.com/dav/>; rel="next"`,
		`</dav/another/>; rel="next"`,
		`<?c=prev>; rel="prev", <?c=next; rel="next"`,
		`<?c=next; rel="next", <?c=prev>; rel="prev"`,
		`<?broken=1>; rel="next"`,
		`<?expired=1>; rel="next"`,
	} {
		t.Run(link, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("expired") {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Link", link)
				w.WriteHeader(http.StatusMultiStatus)
				fmt.Fprint(w, `<multistatus xmlns="DAV:">`)
				if r.URL.RawQuery != "" {
					return // Partial XML from the second page.
				}
				nutstoreTestEntry(w, "/dav/", true)
				nutstoreTestEntry(w, "/dav/initial.txt", false)
				fmt.Fprint(w, `</multistatus>`)
			}))
			defer srv.Close()
			b, err := provider.NewFactory(nil, nil, nil).Open(t.Context(), nutstoreTestSpec(srv))
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if entries, err := b.List(t.Context(), "/"); err == nil || entries != nil || errors.Is(err, provider.ErrNotFound) {
				t.Fatalf("List returned incomplete entries %+v, %v", entries, err)
			}
		})
	}
}

func TestNutstoreAuthenticationAndSharedCooldown(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if _, pass, _ := r.BasicAuth(); pass != nutstoreTestPassword {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Retry-After", "1200")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	factory := provider.NewFactory(nil, nil, nil)
	spec := nutstoreTestSpec(srv)
	spec.RateLimitQPS = 0
	spec.Config["pass"] = "revoked"
	unauthorized, err := factory.Open(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer unauthorized.Close()
	if err := unauthorized.TestConnection(t.Context()); !errors.Is(err, provider.ErrAuthExpired) || calls.Load() != 1 {
		t.Fatalf("invalid application password: %v, calls %d", err, calls.Load())
	}
	if caps := unauthorized.Capabilities(); caps.DefaultQPS != 0.3 || caps.DefaultConcurrency != 1 {
		t.Fatalf("Nutstore capabilities = %+v", caps)
	}
	spec.Config["pass"] = nutstoreTestPassword
	spec.RateLimitQPS = 1000
	b, err := factory.Open(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	err = b.TestConnection(t.Context())
	var rateLimit *provider.RateLimitError
	if !errors.As(err, &rateLimit) || rateLimit.RetryAfter < 1199*time.Second || calls.Load() != 2 {
		t.Fatalf("503 retry hint: %v, calls %d", err, calls.Load())
	}
	spec.RemoteRoot = "/photos"
	sibling, err := factory.Open(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer sibling.Close()
	if wait := sibling.(provider.PacerProvider).Pacer().CooldownRemaining(); wait < 1199*time.Second {
		t.Fatalf("another backend for the same connection lost shared cooldown: %s", wait)
	}
}

func TestNutstorePutReturnsRateLimitWithoutReplayingBody(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPut || string(body) != "content" || r.ContentLength != 7 {
			t.Errorf("unexpected upload: %s, length %d, body %q, error %v", r.Method, r.ContentLength, body, err)
		}
		w.Header().Set("Retry-After", time.Now().Add(30*time.Second).UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	b, err := provider.NewFactory(nil, nil, nil).Open(t.Context(), nutstoreTestSpec(srv))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	_, err = b.Put(t.Context(), "file.txt", strings.NewReader("content"), 7, time.Time{})
	var rateLimit *provider.RateLimitError
	if !errors.As(err, &rateLimit) || rateLimit.RetryAfter < 28*time.Second || calls.Load() != 1 {
		t.Fatalf("Put = %v, calls %d", err, calls.Load())
	}
}

func TestNutstoreRangedDownloadRejectsFullBodyAfterRedirect(t *testing.T) {
	var calls atomic.Int32
	download := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("Range") != "bytes=3-" {
			t.Error("download redirect forwarded credentials or dropped the byte range")
		}
		fmt.Fprint(w, "unranged content")
	}))
	defer download.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, download.URL+"/signed", http.StatusFound)
	}))
	defer srv.Close()
	b, err := provider.NewFactory(nil, nil, nil).Open(t.Context(), nutstoreTestSpec(srv))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	rc, err := b.Open(t.Context(), "remote.txt", 3)
	if rc != nil {
		rc.Close()
	}
	if !errors.Is(err, provider.ErrUnsupported) || calls.Load() != 1 {
		t.Fatalf("Open returned %v, download calls %d", err, calls.Load())
	}
}

func TestNutstoreFileOperations(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("crypt=%t", encrypted), func(t *testing.T) {
			mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			dav := &memWebDAVServer{
				user: "test@example.com", pass: nutstoreTestPassword, fixedMod: mtime,
				nodes: map[string]*memWebDAVNode{"": {isDir: true, modTime: mtime}},
			}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "PROPFIND" && !strings.HasSuffix(r.URL.Path, "/") {
					dav.mu.RLock()
					node := dav.nodes[dav.relFromURLPath(r.URL.Path)]
					dav.mu.RUnlock()
					if node != nil && node.isDir {
						http.Redirect(w, r, r.URL.EscapedPath()+"/", http.StatusMovedPermanently)
						return
					}
				}
				if r.Method == "MOVE" {
					if r.Header.Get("Overwrite") != "F" {
						t.Error("MOVE must protect an existing destination")
					}
					u, err := url.Parse(r.Header.Get("Destination"))
					if err != nil || u.Scheme != "https" || u.Host != r.Host {
						t.Error("invalid absolute MOVE destination")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					dav.mu.RLock()
					_, exists := dav.nodes[dav.relFromURLPath(u.Path)]
					dav.mu.RUnlock()
					if exists {
						w.WriteHeader(http.StatusPreconditionFailed)
						return
					}
				}
				dav.serveHTTP(w, r)
			}))
			defer srv.Close()
			spec := nutstoreTestSpec(srv)
			spec.CryptEnabled = encrypted
			spec.CryptConfig = map[string]string{"password": "test-vault-secret", "filename_encryption": "standard"}
			b, err := provider.NewFactory(nil, nil, nil).Open(t.Context(), spec)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			ctx := t.Context()
			if err := b.TestConnection(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Mkdir(ctx, "资料/子目录"); err != nil {
				t.Fatal(err)
			}
			const content = "nutstore test payload"
			const src = "资料/子目录/初稿 #.txt"
			const dst = "资料/定稿 %.txt"
			entry, err := b.Put(ctx, src, strings.NewReader(content), int64(len(content)), mtime.Add(-time.Hour))
			if err != nil || entry.RelPath != src || !entry.ModTime.Equal(mtime) || entry.Size < int64(len(content)) {
				t.Fatalf("Put = %+v, %v", entry, err)
			}
			for _, offset := range []int64{0, 5} {
				rc, err := b.Open(ctx, src, offset)
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(rc)
				rc.Close()
				if err != nil || string(data) != content[offset:] {
					t.Fatalf("Open(%d) = %q, %v", offset, data, err)
				}
			}
			if err := b.Delete(ctx, "资料/子目录"); err == nil {
				t.Fatal("deleted a non-empty directory")
			}
			if err := b.Move(ctx, src, dst); err != nil {
				t.Fatal(err)
			}
			if err := b.Move(ctx, "资料/子目录", "资料/归档"); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Mkdir(ctx, "资料/子目录"); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Put(ctx, src, strings.NewReader(content), int64(len(content)), mtime); err != nil {
				t.Fatal(err)
			}
			if err := b.Move(ctx, src, dst); !errors.Is(err, provider.ErrRemoteChanged) {
				t.Fatalf("MOVE onto existing file: %v", err)
			}
			if err := b.Delete(ctx, dst); err != nil {
				t.Fatal(err)
			}
			if err := b.Delete(ctx, "资料/归档"); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Stat(ctx, dst); !errors.Is(err, provider.ErrNotFound) {
				t.Fatalf("Stat after Delete: %v", err)
			}
		})
	}
}
