package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/readers"
	"github.com/rclone/rclone/lib/rest"
)

const (
	nutstoreDAVURL        = "https://dav.jianguoyun.com/dav/"
	nutstoreDefaultQPS    = 0.3 // 540 requests per 30 minutes, below the free-account quota of 600.
	nutstoreRetryFallback = time.Minute
	nutstoreRcloneName    = "opensync-nutstore"
)

// NutstoreDefaultConcurrency is the default for new tasks on the Nutstore preset.
const NutstoreDefaultConcurrency = 1

type nutstoreBackend struct {
	endpoint *url.URL
	user     string
	pass     string
	client   *http.Client
	pacer    *AdaptivePacer
	release  func()
}

type nutstoreAccount struct {
	host string
	port uint64
	user string
}

type nutstoreAccountPacer struct {
	pacer     *AdaptivePacer
	openRates map[float64]int
}

var (
	_ Backend        = (*nutstoreBackend)(nil)
	_ PacerProvider  = (*nutstoreBackend)(nil)
	_ VersionedMover = (*nutstoreBackend)(nil)
)

func init() {
	fs.Register(&fs.RegInfo{
		Name:        nutstoreRcloneName,
		Description: "Nutstore WebDAV",
		Overview:    &overview.BackendConfig{},
		NewFs: func(ctx context.Context, name, root string, _ configmap.Mapper) (fs.Fs, error) {
			backend := globalStorageRouter.openersFor(name).nutstore
			if backend == nil {
				return nil, errors.New("missing Nutstore WebDAV connection")
			}
			return wrapBackendAsFs(ctx, DriverWebDAV, name, root, backend, hash.NewHashSet())
		},
	})
}

// IsNutstoreWebDAV reports whether the remote uses the Nutstore WebDAV preset.
func IsNutstoreWebDAV(driver DriverType, vendor string) bool {
	return driver == DriverWebDAV && strings.EqualFold(strings.TrimSpace(vendor), "nutstore")
}

// ValidateNutstoreConfig checks the credentials and endpoint without making a request.
func ValidateNutstoreConfig(cfg map[string]string) error {
	_, _, _, err := parseNutstoreConfig(cfg)
	return err
}

func containsEncodedSlash(s string) bool {
	for i := 0; i+2 < len(s); i++ {
		if s[i] == '%' && s[i+1] == '2' && (s[i+2] == 'f' || s[i+2] == 'F') {
			return true
		}
	}
	return false
}

func parseNutstoreConfig(cfg map[string]string) (string, string, *url.URL, error) {
	user, pass := strings.TrimSpace(cfg["user"]), strings.TrimSpace(cfg["pass"])
	if user == "" || user == "********" || strings.ContainsAny(user, ":\x00\r\n") || pass == "" || pass == "********" {
		return "", "", nil, errors.New("请填写有效的坚果云账号和第三方应用密码")
	}
	rawURL := strings.TrimSpace(cfg["url"])
	if rawURL == "" {
		rawURL = nutstoreDAVURL
	}
	endpoint, err := url.Parse(rawURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.ForceQuery || endpoint.RawQuery != "" || strings.Contains(rawURL, "#") ||
		!ValidTaskRoot(endpoint.Path) || containsEncodedSlash(endpoint.EscapedPath()) {
		return "", "", nil, errors.New("坚果云 WebDAV 地址必须是 HTTPS 目录地址")
	}
	if port := endpoint.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return "", "", nil, errors.New("坚果云 WebDAV 地址的端口必须在 1 到 65535 之间")
		}
	}
	endpoint.Path, endpoint.RawPath = strings.TrimSuffix(endpoint.Path, "/")+"/", ""
	return user, pass, endpoint, nil
}

func (f *Factory) openNutstore(ctx context.Context, spec RemoteSpec, proxy string, insecureSkipVerify bool) (*nutstoreBackend, error) {
	user, pass, endpoint, err := parseNutstoreConfig(spec.Config)
	if err != nil {
		return nil, err
	}
	pacer, release := f.acquireNutstorePacer(spec, endpoint, user)
	client := fshttp.NewClient(buildRcloneContext(ctx, proxy, insecureSkipVerify))
	b := &nutstoreBackend{endpoint: endpoint, user: user, pass: pass, client: client, pacer: pacer, release: release}
	client.CheckRedirect = b.checkRedirect
	return b, nil
}

func (f *Factory) acquireNutstorePacer(spec RemoteSpec, endpoint *url.URL, user string) (*AdaptivePacer, func()) {
	port := uint64(443)
	if value := endpoint.Port(); value != "" {
		port, _ = strconv.ParseUint(value, 10, 16)
	}
	key := nutstoreAccount{
		host: strings.ToLower(strings.TrimSuffix(endpoint.Hostname(), ".")),
		port: port,
		user: strings.ToLower(user),
	}
	qps := EffectiveQPS(spec)
	f.pacerMu.Lock()
	defer f.pacerMu.Unlock()
	if f.nutstorePacers == nil {
		f.nutstorePacers = make(map[nutstoreAccount]*nutstoreAccountPacer)
	}
	if f.pacers == nil {
		f.pacers = make(map[string]remotePacer)
	}
	account := f.nutstorePacers[key]
	if account == nil {
		account = &nutstoreAccountPacer{pacer: NewAdaptivePacer(qps, 4), openRates: make(map[float64]int)}
		f.nutstorePacers[key] = account
	}
	if len(account.openRates) == 0 || qps < account.pacer.BaseQPS() {
		account.pacer.UpdateBaseQPS(qps)
	}
	account.openRates[qps]++
	f.pacers[strings.TrimSpace(spec.ID)] = remotePacer{pacer: account.pacer, nutstore: true}
	return account.pacer, sync.OnceFunc(func() {
		f.pacerMu.Lock()
		defer f.pacerMu.Unlock()
		if account.openRates[qps] > 1 {
			account.openRates[qps]--
			return
		}
		delete(account.openRates, qps)
		// Retain the pacer even when idle so reopening preserves tokens and cooldown.
		if len(account.openRates) > 0 {
			var lowest float64
			for rate := range account.openRates {
				if lowest == 0 || rate < lowest {
					lowest = rate
				}
			}
			account.pacer.UpdateBaseQPS(lowest)
		}
	})
}

func (b *nutstoreBackend) Pacer() *AdaptivePacer { return b.pacer }

func (b *nutstoreBackend) Capabilities() Capabilities {
	caps := DefaultCapabilities(DriverWebDAV)
	caps.DefaultConcurrency = NutstoreDefaultConcurrency
	caps.DefaultQPS = b.pacer.BaseQPS()
	return caps
}

func (b *nutstoreBackend) target(rel string, dir bool) *url.URL {
	u := *b.endpoint
	u.Path += rel
	if dir && !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	return &u
}

func (b *nutstoreBackend) checkRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" || req.URL.User != nil || len(via) >= 10 {
		return http.ErrUseLastResponse
	}
	previous := via[len(via)-1]
	switch previous.Method {
	case http.MethodGet:
		if !rest.SameHost(req.URL, previous.URL) || previous.Header.Get("Authorization") == "" {
			req.Header.Del("Authorization")
		}
	case "PROPFIND":
		// Follow directory slash redirects on the DAV endpoint with the original request body.
		if !rest.SameHost(req.URL, previous.URL) || req.URL.Path == previous.URL.Path ||
			strings.TrimSuffix(req.URL.Path, "/") != strings.TrimSuffix(previous.URL.Path, "/") || req.URL.RawQuery != previous.URL.RawQuery {
			return http.ErrUseLastResponse
		}
		if req.Method != previous.Method {
			var err error
			req.Body, err = previous.GetBody()
			if err != nil {
				return err
			}
			req.Method, req.ContentLength = previous.Method, previous.ContentLength
		}
		req.GetBody = previous.GetBody
	default:
		return http.ErrUseLastResponse
	}
	return b.pacer.Wait(req.Context())
}

// request paces each HTTP request, including metadata and list continuations. Only
// reads can be retried here. The executor can reopen the source for a rejected PUT.
func (b *nutstoreBackend) request(ctx context.Context, method string, target *url.URL, headers http.Header, body io.Reader, size int64) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		if err := b.pacer.Wait(ctx); err != nil {
			return nil, err
		}
		if method == "PROPFIND" {
			body = strings.NewReader(nutstorePropertiesXML)
		}
		var uploadDone chan struct{}
		if method == http.MethodPut && size > 0 {
			uploadDone = make(chan struct{})
			body = readers.NoCloserNotify(body, func() { close(uploadDone) })
		}
		req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
		if err != nil {
			return nil, err
		}
		if headers != nil {
			req.Header = headers.Clone()
		}
		req.SetBasicAuth(b.user, b.pass)
		if method == http.MethodPut {
			req.ContentLength = size
		}
		resp, err := b.client.Do(req)
		if uploadDone != nil {
			<-uploadDone
		}
		if err != nil {
			var requestErr *url.Error
			if errors.As(err, &requestErr) {
				err = requestErr.Err // A download or continuation URL may contain a signed token.
			}
			return nil, fmt.Errorf("nutstore %s: %w", method, err)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			b.pacer.OnSuccess()
			return resp, nil
		}
		drainAndClose(resp.Body)
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
			return nil, &nutstoreHTTPError{method: method, status: resp.StatusCode}
		}

		retryAfter := ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		if retryAfter <= 0 {
			retryAfter = nutstoreRetryFallback
		}
		limited := b.pacer.RecordRateLimit(&RateLimitError{RetryAfter: retryAfter, Message: fmt.Sprintf("nutstore %s HTTP %d", method, resp.StatusCode)})
		wait := b.pacer.CooldownRemaining()
		deadline, hasDeadline := ctx.Deadline()
		if attempt >= 3 || (method != "PROPFIND" && method != http.MethodGet) ||
			wait > MaxInlineRetryAfter || (hasDeadline && time.Until(deadline) <= wait) {
			return nil, limited
		}
	}
}

type nutstoreHTTPError struct {
	method string
	status int
}

func (e *nutstoreHTTPError) Error() string {
	return fmt.Sprintf("nutstore %s HTTP %d", e.method, e.status)
}

func (e *nutstoreHTTPError) Unwrap() error {
	switch e.status {
	case http.StatusUnauthorized:
		return ErrAuthExpired
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusPreconditionFailed:
		return ErrRemoteChanged
	}
	return nil
}

func (b *nutstoreBackend) Put(ctx context.Context, rel string, r io.Reader, size int64, _ time.Time) (RemoteEntry, error) {
	if !ValidRelativePath(rel) || r == nil || size < 0 {
		return RemoteEntry{}, errors.New("nutstore PUT requires a file path, reader and known size")
	}
	headers := http.Header{"Content-Type": {"application/octet-stream"}}
	if size == 0 {
		r = http.NoBody
	} else {
		headers.Set("Expect", "100-continue")
	}
	if err := b.mutate(ctx, http.MethodPut, b.target(rel, false), headers, r, size); err != nil {
		return RemoteEntry{}, err
	}
	entry, err := b.Stat(ctx, rel)
	if err != nil {
		return RemoteEntry{}, fmt.Errorf("%w: uploaded %q but could not read its metadata: %w", ErrRecoveryRequired, rel, err)
	}
	if entry.IsDir || entry.Size != size {
		return RemoteEntry{}, fmt.Errorf("%w: unexpected metadata after uploading %q", ErrRecoveryRequired, rel)
	}
	return entry, nil
}

func (b *nutstoreBackend) Open(ctx context.Context, rel string, offset int64) (io.ReadCloser, error) {
	if !ValidRelativePath(rel) || offset < 0 {
		return nil, errors.New("nutstore GET requires a file path and non-negative offset")
	}
	headers := http.Header{"Accept-Encoding": {"identity"}}
	var options []fs.OpenOption
	if offset > 0 {
		rangeOption := &fs.RangeOption{Start: offset, End: -1}
		key, value := rangeOption.Header()
		headers.Set(key, value)
		options = append(options, rangeOption)
	}
	resp, err := b.request(ctx, http.MethodGet, b.target(rel, false), headers, nil, 0)
	if err != nil {
		return nil, err
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		resp.Body.Close()
		return nil, fmt.Errorf("nutstore GET returned unexpected Content-Encoding %q", encoding)
	}
	if offset > 0 {
		if err := rest.CheckContentRange(resp, options, -1); err != nil {
			resp.Body.Close()
			if errors.Is(err, fs.ErrorRangeIgnored) {
				return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
			}
			return nil, err
		}
	} else if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("nutstore GET expected HTTP 200, received %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func (b *nutstoreBackend) Mkdir(ctx context.Context, rel string) (RemoteEntry, error) {
	if rel == "" {
		return RemoteEntry{IsDir: true}, b.TestConnection(ctx)
	}
	if !ValidRelativePath(rel) {
		return RemoteEntry{}, fmt.Errorf("invalid Nutstore directory path %q", rel)
	}
	target := b.target(rel, true)
	err := b.mutate(ctx, "MKCOL", target, nil, nil, 0)
	var status *nutstoreHTTPError
	if errors.As(err, &status) && status.status == http.StatusConflict {
		if parent, _ := splitRemoteParentBase(rel); parent != "" {
			if _, err := b.Mkdir(ctx, parent); err != nil {
				return RemoteEntry{}, err
			}
			err = b.mutate(ctx, "MKCOL", target, nil, nil, 0)
		}
	}
	if errors.As(err, &status) && status.status == http.StatusMethodNotAllowed {
		entry, statErr := b.stat(ctx, rel, true)
		if statErr == nil && entry.IsDir {
			return entry, nil
		}
		if statErr != nil && !errors.Is(statErr, ErrNotFound) {
			return RemoteEntry{}, statErr
		}
	}
	if err != nil {
		return RemoteEntry{}, err
	}
	return RemoteEntry{Name: path.Base(rel), RelPath: rel, IsDir: true}, nil
}

func (b *nutstoreBackend) Delete(ctx context.Context, rel string) error {
	return b.delete(ctx, rel, nil)
}

func (b *nutstoreBackend) DeleteIfUnchanged(ctx context.Context, rel string, expected RemoteEntry) error {
	return b.delete(ctx, rel, &expected)
}

func (b *nutstoreBackend) delete(ctx context.Context, rel string, expected *RemoteEntry) error {
	if !ValidRelativePath(rel) {
		return fmt.Errorf("invalid Nutstore deletion path %q", rel)
	}
	entry, err := b.Stat(ctx, rel)
	if err != nil {
		return err
	}
	if expected != nil && !MatchesRemoteVersion(*expected, entry) {
		return fmt.Errorf("%w: %q", ErrRemoteChanged, rel)
	}
	if entry.IsDir {
		children, err := b.List(ctx, rel)
		if err != nil {
			return err
		}
		if len(children) > 0 {
			return fmt.Errorf("%w: directory %q is no longer empty", ErrRemoteChanged, rel)
		}
	}
	headers := make(http.Header)
	if strings.HasPrefix(entry.ETag, `"`) {
		headers.Set("If-Match", entry.ETag)
	}
	return b.mutate(ctx, http.MethodDelete, b.target(rel, entry.IsDir), headers, nil, 0)
}

func (b *nutstoreBackend) Move(ctx context.Context, src, dst string) error {
	return b.move(ctx, src, dst, nil)
}

func (b *nutstoreBackend) MoveIfUnchanged(ctx context.Context, src, dst string, expected RemoteEntry) error {
	return b.move(ctx, src, dst, &expected)
}

func (b *nutstoreBackend) move(ctx context.Context, src, dst string, expected *RemoteEntry) error {
	if !ValidRelativePath(src) || !ValidRelativePath(dst) {
		return errors.New("nutstore MOVE requires source and destination paths")
	}
	if src == dst {
		return nil
	}
	entry, err := b.Stat(ctx, src)
	if err != nil {
		return err
	}
	if expected != nil && hasRemoteVersionExpectation(*expected) && !MatchesRemoteVersion(*expected, entry) {
		return fmt.Errorf("%w: %q", ErrRemoteChanged, src)
	}
	headers := http.Header{"Destination": {b.target(dst, entry.IsDir).String()}, "Overwrite": {"F"}}
	if strings.HasPrefix(entry.ETag, `"`) {
		headers.Set("If-Match", entry.ETag)
	}
	err = b.mutate(ctx, "MOVE", b.target(src, entry.IsDir), headers, nil, 0)
	var status *nutstoreHTTPError
	if errors.As(err, &status) && (status.status == http.StatusMethodNotAllowed || status.status == http.StatusNotImplemented) {
		return fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	return err
}

func (b *nutstoreBackend) mutate(ctx context.Context, method string, target *url.URL, headers http.Header, body io.Reader, size int64) error {
	resp, err := b.request(ctx, method, target, headers, body, size)
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return fmt.Errorf("%w: nutstore %s returned HTTP %d", ErrRecoveryRequired, method, resp.StatusCode)
}

func (b *nutstoreBackend) DeltaList(context.Context, string) ([]DeltaChange, string, bool, error) {
	return nil, "", false, ErrUnsupported
}

func (b *nutstoreBackend) TestConnection(ctx context.Context) error {
	entry, err := b.Stat(ctx, "")
	if err == nil && !entry.IsDir {
		return errors.New("Nutstore WebDAV address does not point to a directory")
	}
	return err
}

func (b *nutstoreBackend) Close() error {
	b.client.CloseIdleConnections()
	b.release()
	return nil
}
