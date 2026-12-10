package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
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
	nutstoreRetryMaxWait  = 75 * time.Second
	nutstoreRcloneName    = "opensync-nutstore"
)

type nutstoreBackend struct {
	endpoint *url.URL
	user     string
	pass     string
	client   *http.Client
	pacer    *AdaptivePacer
}

var (
	_ Backend       = (*nutstoreBackend)(nil)
	_ PacerProvider = (*nutstoreBackend)(nil)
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

func isNutstoreWebDAV(spec RemoteSpec) bool {
	return spec.Driver == DriverWebDAV && strings.EqualFold(strings.TrimSpace(spec.Config["vendor"]), "nutstore")
}

func newNutstoreBackend(ctx context.Context, cfg map[string]string, proxy string, insecureSkipVerify bool, pacer *AdaptivePacer) (*nutstoreBackend, error) {
	user, pass := strings.TrimSpace(cfg["user"]), strings.TrimSpace(cfg["pass"])
	if user == "" || strings.Contains(user, ":") || pass == "" {
		return nil, errors.New("坚果云 WebDAV 需要账号和第三方应用密码")
	}
	rawURL := strings.TrimSpace(cfg["url"])
	if rawURL == "" {
		rawURL = nutstoreDAVURL
	}
	endpoint, err := url.Parse(rawURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.ForceQuery || endpoint.RawQuery != "" || endpoint.Fragment != "" ||
		!ValidTaskRoot(endpoint.Path) || strings.Contains(strings.ToLower(endpoint.EscapedPath()), "%2f") {
		return nil, errors.New("坚果云 WebDAV 地址必须是 HTTPS 目录地址")
	}
	endpoint.Path, endpoint.RawPath = strings.TrimSuffix(endpoint.Path, "/")+"/", ""
	client := fshttp.NewClient(buildRcloneContext(ctx, proxy, insecureSkipVerify))
	b := &nutstoreBackend{endpoint: endpoint, user: user, pass: pass, client: client, pacer: pacer}
	client.CheckRedirect = b.checkRedirect
	return b, nil
}

func (b *nutstoreBackend) Pacer() *AdaptivePacer { return b.pacer }

func (b *nutstoreBackend) Capabilities() Capabilities {
	caps := DefaultCapabilities(DriverWebDAV)
	caps.DefaultConcurrency = 1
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
		resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
			return nil, &nutstoreHTTPError{method: method, status: resp.StatusCode}
		}

		retryAfter := parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now())
		if retryAfter <= 0 {
			retryAfter = nutstoreRetryFallback
		}
		b.pacer.onRateLimit(retryAfter, 0)
		wait := b.pacer.CooldownRemaining()
		deadline, hasDeadline := ctx.Deadline()
		if attempt >= 3 || (method != "PROPFIND" && method != http.MethodGet) ||
			wait > nutstoreRetryMaxWait || (hasDeadline && time.Until(deadline) <= wait) {
			return nil, &RateLimitError{RetryAfter: wait, Message: fmt.Sprintf("nutstore %s HTTP %d", method, resp.StatusCode)}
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
	defer resp.Body.Close()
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
	return nil
}
