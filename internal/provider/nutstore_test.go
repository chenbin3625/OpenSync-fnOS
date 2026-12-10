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
	t.Cleanup(func() { _ = unauthorized.Close() })
	if err := unauthorized.TestConnection(t.Context()); !errors.Is(err, provider.ErrAuthExpired) || calls.Load() != 1 {
		t.Fatalf("invalid application password: %v, calls %d", err, calls.Load())
	}
	if caps := unauthorized.Capabilities(); caps.DefaultQPS != 0.3 || caps.DefaultConcurrency != 1 {
		t.Fatalf("Nutstore capabilities = %+v", caps)
	}
	if err := unauthorized.Close(); err != nil {
		t.Fatal(err)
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
	pacer := b.(provider.PacerProvider).Pacer()
	if !errors.As(err, &rateLimit) || rateLimit.RetryAfter < 1199*time.Second || calls.Load() != 2 || pacer.ConsecutiveRateLimits() != 1 {
		t.Fatalf("503 retry hint: %v, calls %d, rate limits %d", err, calls.Load(), pacer.ConsecutiveRateLimits())
	}
	spec.ID = "nutstore-sibling"
	spec.RemoteRoot = "/photos"
	spec.Config["pass"] = "another-application-password"
	sibling, err := factory.Open(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer sibling.Close()
	if shared := sibling.(provider.PacerProvider).Pacer(); shared != pacer || shared.CooldownRemaining() < 1199*time.Second {
		t.Fatalf("another connection for the same account lost shared cooldown: %s", shared.CooldownRemaining())
	}
}

func TestNutstoreAccountPacerUsesLowestOpenRate(t *testing.T) {
	factory := provider.NewFactory(nil, nil, nil)
	open := func(id, endpoint, user, password string, qps float64) provider.Backend {
		t.Helper()
		b, err := factory.Open(t.Context(), provider.RemoteSpec{
			ID: id, Driver: provider.DriverWebDAV, ProxyURL: "direct", RateLimitQPS: qps,
			Config: map[string]string{"vendor": " Nutstore ", "url": endpoint, "user": user, "pass": password},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		return b
	}
	fast := open("fast", "https://DAV.JIANGUOYUN.COM:443/dav/photos/", "Test@Example.com", nutstoreTestPassword, 0.7)
	slow := open("slow", "", " test@example.com ", "different-app-password", 0)
	otherAccount := open("other", "", "other@example.com", nutstoreTestPassword, 0.5)
	otherService := open("service", "https://dav.example.test/dav/", "test@example.com", nutstoreTestPassword, 0.6)
	pacer := factory.PacerFor("fast")
	if factory.PacerFor("slow") != pacer || fast.Capabilities().DefaultQPS != 0.3 || slow.Capabilities().DefaultQPS != 0.3 {
		t.Fatalf("shared QPS = %v/%v, want 0.3", fast.Capabilities().DefaultQPS, slow.Capabilities().DefaultQPS)
	}
	if factory.PacerFor("other") == pacer || factory.PacerFor("service") == pacer ||
		otherAccount.Capabilities().DefaultQPS != 0.5 || otherService.Capabilities().DefaultQPS != 0.6 {
		t.Fatal("different accounts or services shared the same account limit")
	}
	if err := slow.Close(); err != nil {
		t.Fatal(err)
	}
	if qps := fast.Capabilities().DefaultQPS; qps != 0.7 {
		t.Fatalf("QPS after closing slower connection = %v, want 0.7", qps)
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
	for _, tc := range []struct {
		name                  string
		encrypted, compressed bool
	}{
		{name: "plain"},
		{name: "crypt", encrypted: true},
		{name: "compressed", compressed: true},
		{name: "crypt+compressed", encrypted: true, compressed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			spec.CryptEnabled = tc.encrypted
			spec.CryptConfig = map[string]string{"password": "test-vault-secret", "filename_encryption": "standard"}
			spec.CompressionEnabled = tc.compressed
			spec.CompressionMode = "gzip"
			b, err := provider.NewFactory(nil, nil, nil).Open(t.Context(), spec)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if caps := b.Capabilities(); caps.CompressionEnabled != tc.compressed || caps.SupportsDelta ||
				!caps.SupportsServerMove || caps.SupportsSetModTime || caps.PreferredHash != provider.HashNone ||
				caps.DefaultConcurrency != 1 || caps.DefaultQPS != spec.RateLimitQPS {
				t.Fatalf("Nutstore capabilities = %+v", caps)
			}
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
			if !tc.compressed {
				if err := b.Move(ctx, src, dst); !errors.Is(err, provider.ErrRemoteChanged) {
					t.Fatalf("MOVE onto existing file: %v", err)
				}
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
