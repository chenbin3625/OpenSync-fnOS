package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"

	// Selectively import ONLY the required lightweight rclone backends (NEVER backend/all!).
	_ "github.com/rclone/rclone/backend/azureblob"
	_ "github.com/rclone/rclone/backend/box"
	_ "github.com/rclone/rclone/backend/compress"
	_ "github.com/rclone/rclone/backend/crypt"
	_ "github.com/rclone/rclone/backend/dropbox"
	_ "github.com/rclone/rclone/backend/iclouddrive"
	icloudapi "github.com/rclone/rclone/backend/iclouddrive/api"
	_ "github.com/rclone/rclone/backend/mega"
	_ "github.com/rclone/rclone/backend/onedrive"
	_ "github.com/rclone/rclone/backend/pcloud"
	_ "github.com/rclone/rclone/backend/seafile"
	_ "github.com/rclone/rclone/backend/sftp"
	_ "github.com/rclone/rclone/backend/smb"
	_ "github.com/rclone/rclone/backend/webdav"

	"github.com/rclone/rclone/backend/crypt"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"google.golang.org/api/googleapi"
)

// DeltaProvider supplies incremental change listings for backends that support Delta/Changes APIs.
type DeltaProvider interface {
	DeltaList(ctx context.Context, cursor string) (changes []DeltaChange, nextCursor string, resetRequired bool, err error)
}

// RcloneBackend adapts an rclone fs.Fs (plain or crypt-wrapped) into provider.Backend.
type RcloneBackend struct {
	driver             DriverType
	rfs                fs.Fs
	cryptEnabled       bool
	compressionEnabled bool
	proxyURL           string
	insecureSkipVerify bool
	pacer              *AdaptivePacer
	httpPaced          bool
	nutstore           bool
	copyThenDelete     bool
	transportWrapper   func(http.RoundTripper) http.RoundTripper
	caps               Capabilities
	delta              DeltaProvider
	onClose            func() error
	// cryptCipher and rawFS power cross-restart encrypted upload resume. They
	// are set only for crypt-wrapped, non-compressed remotes whose driver has a
	// native multipart uploader with cross-restart state.
	cryptCipher *crypt.Cipher
	rawFS       fs.Fs
}

// Compile-time checks that *RcloneBackend implements Backend and PacerProvider.
var (
	_ Backend          = (*RcloneBackend)(nil)
	_ PacerProvider    = (*RcloneBackend)(nil)
	_ BatchDeleter     = (*RcloneBackend)(nil)
	_ BatchMover       = (*RcloneBackend)(nil)
	_ VersionedMover   = (*RcloneBackend)(nil)
	_ versionedDeleter = (*RcloneBackend)(nil)
)

// NewRcloneBackend wraps an instantiated rclone fs.Fs into a provider.Backend.
func NewRcloneBackend(
	driver DriverType,
	rfs fs.Fs,
	cryptEnabled bool,
	compressionEnabled bool,
	proxyURL string,
	insecureSkipVerify bool,
	rateLimitQPS float64,
	delta DeltaProvider,
	onClose func() error,
) *RcloneBackend {
	caps := computeCapabilities(driver, rfs, cryptEnabled, compressionEnabled, rateLimitQPS)
	var pacer *AdaptivePacer
	if rateLimitQPS > 0 {
		pacer = NewAdaptivePacer(rateLimitQPS, max(caps.DefaultConcurrency*2, 4))
	}
	return newRcloneBackendWithPacer(
		driver,
		rfs,
		cryptEnabled,
		compressionEnabled,
		proxyURL,
		insecureSkipVerify,
		rateLimitQPS,
		pacer,
		delta,
		onClose,
	)
}

func newRcloneBackendWithPacer(
	driver DriverType,
	rfs fs.Fs,
	cryptEnabled bool,
	compressionEnabled bool,
	proxyURL string,
	insecureSkipVerify bool,
	rateLimitQPS float64,
	pacer *AdaptivePacer,
	delta DeltaProvider,
	onClose func() error,
) *RcloneBackend {
	caps := computeCapabilities(driver, rfs, cryptEnabled, compressionEnabled, rateLimitQPS)
	if cryptEnabled || compressionEnabled {
		delta = nil
	}
	b := &RcloneBackend{
		driver:             driver,
		rfs:                rfs,
		cryptEnabled:       cryptEnabled,
		compressionEnabled: compressionEnabled,
		proxyURL:           strings.TrimSpace(proxyURL),
		insecureSkipVerify: insecureSkipVerify,
		pacer:              pacer,
		httpPaced:          driver == DriverS3,
		copyThenDelete:     driver == DriverAzureBlob && !cryptEnabled && !compressionEnabled,
		caps:               caps,
		delta:              delta,
		onClose:            onClose,
	}
	b.rebuildTransportWrapper()
	return b
}

func (b *RcloneBackend) rebuildTransportWrapper() {
	if b == nil {
		return
	}
	if b.httpPaced && !b.nutstore && b.pacer != nil && usesRcloneHTTP(b.driver) {
		driver := b.driver
		pacer := b.pacer
		b.transportWrapper = func(base http.RoundTripper) http.RoundTripper {
			return pacedRcloneTransport{base: base, driver: driver, pacer: pacer}
		}
		return
	}
	b.transportWrapper = nil
}

// SetPacer attaches a shared account-level AdaptivePacer to this RcloneBackend.
func (b *RcloneBackend) SetPacer(pacer *AdaptivePacer) {
	if b == nil {
		return
	}
	b.pacer = pacer
	if pacer != nil {
		b.caps.DefaultQPS = pacer.BaseQPS()
	}
	b.rebuildTransportWrapper()
}

// Pacer returns the AdaptivePacer governing this backend, if any.
func (b *RcloneBackend) Pacer() *AdaptivePacer {
	if b == nil {
		return nil
	}
	return b.pacer
}

func (b *RcloneBackend) waitPacer(ctx context.Context) error {
	if b.pacer == nil || b.httpPaced {
		return ctx.Err()
	}
	return b.pacer.Wait(ctx)
}

func (b *RcloneBackend) recordPacerOutcome(err error) error {
	if b.pacer == nil || b.httpPaced {
		return err
	}
	if err == nil {
		b.pacer.OnSuccess()
		return nil
	}
	return b.pacer.RecordRateLimit(err)
}

func computeCapabilities(driver DriverType, rfs fs.Fs, cryptEnabled, compressionEnabled bool, rateLimitQPS float64) Capabilities {
	caps := DefaultCapabilities(driver)
	if driver == DriverAzureBlob && (cryptEnabled || compressionEnabled) {
		// Wrappers cannot expose a reliable server-side Copy primitive, so
		// directory/file moves must fall back to the engine's re-upload path.
		caps.SupportsServerMove = false
	}

	if rfs != nil {
		if driver == DriverWebDAV || driver == DriverSFTP {
			feats := rfs.Features()
			if feats != nil {
				caps.SupportsServerMove = feats.Move != nil
			}
			caps.SupportsSetModTime = rfs.Precision() != fs.ModTimeNotSupported
			hashes := rfs.Hashes()
			switch {
			case hashes.Contains(hash.MD5):
				caps.PreferredHash = HashMD5
			case hashes.Contains(hash.SHA1):
				caps.PreferredHash = HashSHA1
			default:
				caps.PreferredHash = HashNone
			}
		}
		if driver == DriverPCloud {
			hashes := rfs.Hashes()
			if !hashes.Contains(hash.MD5) && hashes.Contains(hash.SHA1) {
				caps.PreferredHash = HashSHA1
			}
		}
		if driver == DriverBox || driver == DriverAzureBlob || driver == DriverSeafile {
			feats := rfs.Features()
			switch driver {
			case DriverBox:
				if feats != nil {
					caps.SupportsServerMove = feats.Move != nil && feats.DirMove != nil
				}
			case DriverAzureBlob:
				// Azure has no native Move/DirMove. The adapter supplies a
				// Copy+Delete implementation for plain (non-wrapped) remotes.
				caps.SupportsServerMove = !cryptEnabled && !compressionEnabled && feats != nil && feats.Copy != nil
			case DriverSeafile:
				// Seafile 6.x has no DirMove. Downgrade the pair so a directory
				// rename falls back cleanly instead of failing after a move.
				if feats != nil {
					caps.SupportsServerMove = feats.Move != nil && feats.DirMove != nil
				}
			}
			caps.SupportsSetModTime = rfs.Precision() != fs.ModTimeNotSupported
			hashes := rfs.Hashes()
			switch {
			case hashes.Contains(hash.MD5):
				caps.PreferredHash = HashMD5
			case hashes.Contains(hash.SHA1):
				caps.PreferredHash = HashSHA1
			default:
				caps.PreferredHash = HashNone
			}
			if feats != nil && feats.OpenChunkWriter != nil {
				caps.SupportsMultipartUpload = true
			}
		}
	}

	caps = TransformCapabilities(caps, cryptEnabled, compressionEnabled)

	if rateLimitQPS > 0 {
		caps.DefaultQPS = rateLimitQPS
	}
	return caps
}

// TransformCapabilities applies the effect of client-side crypt/compression
// wrappers to a plain provider capability set.
func TransformCapabilities(caps Capabilities, cryptEnabled, compressionEnabled bool) Capabilities {
	if cryptEnabled {
		// Crypt exposes a transformed namespace. Delta clients return the
		// underlying raw namespace, and local plaintext hashes must never be
		// compared with the remote ciphertext representation.
		caps.PreferredHash = HashNone
		caps.SupportsDelta = false
	}
	if compressionEnabled {
		// Compression exposes a transformed remote representation but local
		// hashing still uses the provider's preferred plaintext algorithm.
		caps.SupportsDelta = false
	}
	if cryptEnabled || compressionEnabled {
		// Transformed streams need separate resume support. Crypt resume is
		// enabled by the live backend once a seekable ciphertext spool is available.
		caps.SupportsUploadResume = false
	}
	caps.CompressionEnabled = compressionEnabled
	return caps
}

// StaticCapabilities returns the capabilities a driver is expected to expose
// without opening a backend, including crypt/compression effects.
func StaticCapabilities(driver DriverType, cryptEnabled, compressionEnabled bool, rateLimitQPS float64) Capabilities {
	return computeCapabilities(driver, nil, cryptEnabled, compressionEnabled, rateLimitQPS)
}

// FS returns the underlying (or crypt-wrapped) rclone fs.Fs.
func (b *RcloneBackend) FS() fs.Fs {
	return b.rfs
}

// Capabilities returns the resolved capabilities for this backend.
func (b *RcloneBackend) Capabilities() Capabilities {
	caps := b.caps
	if b.CryptUploadResumeSupported() {
		caps.SupportsMultipartUpload = true
		caps.SupportsUploadResume = true
	}
	return caps
}

// BatchDeleteLimit reports the underlying fs's native multi-item deletion
// capability. rclone fs wrappers use a plain fs.Fs, so only the clean-room
// quark/pan123 wrappers implement BatchDeleter; crypt/compress layers never do.
func (b *RcloneBackend) BatchDeleteLimit() int {
	if b.cryptEnabled || b.compressionEnabled {
		return 0
	}
	if bd, ok := b.rfs.(BatchDeleter); ok {
		return bd.BatchDeleteLimit()
	}
	return 0
}

// BatchDeleteIfUnchanged delegates to the underlying fs's batch capability.
func (b *RcloneBackend) BatchDeleteIfUnchanged(ctx context.Context, reqs []BatchDeleteRequest) []error {
	if b.cryptEnabled || b.compressionEnabled {
		return unsupportedBatchDeleteErrors(len(reqs))
	}
	if bd, ok := b.rfs.(BatchDeleter); ok {
		return bd.BatchDeleteIfUnchanged(ctx, reqs)
	}
	return unsupportedBatchDeleteErrors(len(reqs))
}

// BatchMoveLimit reports the underlying fs's native multi-item move capability.
func (b *RcloneBackend) BatchMoveLimit() int {
	if b.cryptEnabled || b.compressionEnabled {
		return 0
	}
	if bm, ok := b.rfs.(BatchMover); ok {
		return bm.BatchMoveLimit()
	}
	return 0
}

// BatchMoveIfUnchanged delegates to the underlying fs's batch capability.
func (b *RcloneBackend) BatchMoveIfUnchanged(ctx context.Context, reqs []BatchMoveRequest) []BatchMoveResult {
	if b.cryptEnabled || b.compressionEnabled {
		return unsupportedBatchMoveResults(len(reqs))
	}
	if bm, ok := b.rfs.(BatchMover); ok {
		return bm.BatchMoveIfUnchanged(ctx, reqs)
	}
	return unsupportedBatchMoveResults(len(reqs))
}

func unsupportedBatchDeleteErrors(n int) []error {
	errs := make([]error, n)
	for i := range errs {
		errs[i] = ErrUnsupported
	}
	return errs
}

func unsupportedBatchMoveResults(n int) []BatchMoveResult {
	out := make([]BatchMoveResult, n)
	for i := range out {
		out[i].Err = ErrUnsupported
	}
	return out
}

func (b *RcloneBackend) withConfig(ctx context.Context) context.Context {
	rctx, ci := fs.AddConfig(ctx)
	ci.HTTPProxy = b.proxyURL
	ci.InsecureSkipVerify = b.insecureSkipVerify
	if b.transportWrapper != nil {
		ci.HTTPTransportWrapper = b.transportWrapper
	}
	return rctx
}

// buildRcloneContext carries the transport settings for a single connection.
func buildRcloneContext(ctx context.Context, proxyURL string, insecureSkipVerify bool) context.Context {
	rctx, ci := fs.AddConfig(ctx)
	ci.HTTPProxy = strings.TrimSpace(proxyURL)
	ci.InsecureSkipVerify = insecureSkipVerify
	return rctx
}

func usesRcloneHTTP(driver DriverType) bool {
	switch driver {
	case DriverWebDAV, DriverOneDrive, DriverGDrive, DriverDropbox, DriverMega, DriverPCloud, DriverICloudDrive,
		DriverBox, DriverAzureBlob, DriverSeafile:
		return true
	default:
		return false
	}
}

type pacedRcloneTransport struct {
	base   http.RoundTripper
	driver DriverType
	pacer  *AdaptivePacer
}

func withRcloneHTTPPacer(ctx context.Context, driver DriverType, pacer *AdaptivePacer) context.Context {
	return fshttp.WithTransportWrapper(ctx, func(base http.RoundTripper) http.RoundTripper {
		return pacedRcloneTransport{base: base, driver: driver, pacer: pacer}
	})
}

func (t pacedRcloneTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.pacer.Wait(req.Context()); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	retryAfter := ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	var limitErr *RateLimitError
	if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusServiceUnavailable && retryAfter > 0) {
		if t.driver == DriverDropbox && resp.StatusCode == http.StatusTooManyRequests {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
			restoreResponseBody(resp, body)
			if hinted := dropboxRetryAfter(body); hinted > retryAfter {
				retryAfter = hinted
			}
		}
		limitErr = &RateLimitError{
			RetryAfter: retryAfter,
			Message:    fmt.Sprintf("%s HTTP %d", t.driver, resp.StatusCode),
		}
	} else if t.driver == DriverDropbox && resp.StatusCode == http.StatusConflict {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		restoreResponseBody(resp, body)
		msg := strings.ToLower(string(body))
		if strings.Contains(msg, "too_many_write_operations") || strings.Contains(msg, "too_many_requests") {
			limitErr = &RateLimitError{
				RetryAfter: retryAfter,
				Message:    fmt.Sprintf("%s HTTP %d", t.driver, resp.StatusCode),
			}
		}
	} else if t.driver == DriverGDrive && resp.StatusCode == http.StatusForbidden {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		restoreResponseBody(resp, body)
		limitErr = gdriveResponseRateLimit(resp, body)
	}
	if limitErr != nil {
		drainAndClose(resp.Body)
		return nil, t.pacer.RecordRateLimit(limitErr)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		t.pacer.OnSuccess()
	}
	return resp, nil
}

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.CopyN(io.Discard, body, 64<<10)
	_ = body.Close()
}

func restoreResponseBody(resp *http.Response, body []byte) {
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
}

func dropboxRetryAfter(body []byte) time.Duration {
	var payload struct {
		Error struct {
			RetryAfter int `json:"retry_after"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.Error.RetryAfter <= 0 {
		return 0
	}
	return time.Duration(payload.Error.RetryAfter) * time.Second
}

// List enumerates direct children under remotePath.
func (b *RcloneBackend) List(ctx context.Context, remotePath string) ([]RemoteEntry, error) {
	if err := b.waitPacer(ctx); err != nil {
		return nil, err
	}
	rctx := b.withConfig(ctx)
	rel := normalizeRemotePath(remotePath)

	var entries fs.DirEntries
	err := b.retryTransientAuth(ctx, func() error {
		var listErr error
		entries, listErr = b.rfs.List(rctx, rel)
		return listErr
	})
	if err != nil {
		return nil, b.recordPacerOutcome(ClassifyError(err))
	}
	b.recordPacerOutcome(nil)

	out := make([]RemoteEntry, 0, len(entries))
	for _, de := range entries {
		if remote := de.Remote(); !ValidRelativePath(remote) {
			return nil, fmt.Errorf("invalid rclone path %q in directory %q", remote, rel)
		}
		out = append(out, b.dirEntryToRemoteEntry(rctx, de))
	}
	return out, nil
}

// Stat retrieves metadata for a single file or directory at remotePath.
func (b *RcloneBackend) Stat(ctx context.Context, remotePath string) (RemoteEntry, error) {
	rel := normalizeRemotePath(remotePath)
	if rel == "" {
		return RemoteEntry{
			Name:    "",
			RelPath: "",
			IsDir:   true,
		}, nil
	}
	if err := b.waitPacer(ctx); err != nil {
		return RemoteEntry{}, err
	}
	rctx := b.withConfig(ctx)

	var obj fs.Object
	err := b.retryTransientAuth(ctx, func() error {
		var objErr error
		obj, objErr = b.rfs.NewObject(rctx, rel)
		return objErr
	})
	if err == nil {
		b.recordPacerOutcome(nil)
		return b.objectToRemoteEntry(rctx, obj), nil
	}
	if errors.Is(err, fs.ErrorDirNotFound) {
		b.recordPacerOutcome(nil)
		return RemoteEntry{}, fmt.Errorf("%w: %s", ErrNotFound, rel)
	}
	if !errors.Is(err, fs.ErrorObjectNotFound) && !errors.Is(err, fs.ErrorIsDir) {
		return RemoteEntry{}, b.recordPacerOutcome(ClassifyError(err))
	}
	if errors.Is(err, fs.ErrorObjectNotFound) && b.reliableObjectNotFound() {
		b.recordPacerOutcome(nil)
		return RemoteEntry{}, fmt.Errorf("%w: %s", ErrNotFound, rel)
	}

	return b.statInParent(ctx, rctx, rel)
}

func (b *RcloneBackend) reliableObjectNotFound() bool {
	return !b.cryptEnabled && !b.compressionEnabled && unwrapProviderFs(b.rfs) != nil
}

func (b *RcloneBackend) statInParent(ctx, rctx context.Context, rel string) (RemoteEntry, error) {
	if err := b.waitPacer(ctx); err != nil {
		return RemoteEntry{}, err
	}
	parent, base := splitRemoteParentBase(rel)
	var entries fs.DirEntries
	listErr := b.retryTransientAuth(ctx, func() error {
		var lerr error
		entries, lerr = b.rfs.List(rctx, parent)
		return lerr
	})
	if listErr != nil {
		if errors.Is(listErr, fs.ErrorDirNotFound) || errors.Is(listErr, fs.ErrorObjectNotFound) {
			b.recordPacerOutcome(nil)
			return RemoteEntry{}, fmt.Errorf("%w: %s", ErrNotFound, rel)
		}
		return RemoteEntry{}, b.recordPacerOutcome(ClassifyError(listErr))
	}
	b.recordPacerOutcome(nil)

	for _, de := range entries {
		entryRel := normalizeRemotePath(de.Remote())
		if entryRel == rel || path.Base(entryRel) == base {
			return b.dirEntryToRemoteEntry(rctx, de), nil
		}
	}
	return RemoteEntry{}, fmt.Errorf("%w: %s", ErrNotFound, rel)
}

// Put uploads r to remotePath and returns the post-upload remote metadata.
// For WebDAV remotes (plain or crypt-wrapped), Put performs a follow-up Stat so
// server-assigned mtimes and ciphertext sizes are faithfully recorded.
func (b *RcloneBackend) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (RemoteEntry, error) {
	rel := normalizeRemotePath(remotePath)
	if rel == "" {
		return RemoteEntry{}, errors.New("put requires a non-empty remote path")
	}
	if r == nil {
		return RemoteEntry{}, errors.New("put reader must not be nil")
	}
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}
	if err := b.waitPacer(ctx); err != nil {
		return RemoteEntry{}, err
	}

	rctx := b.withConfig(ctx)
	srcInfo := object.NewStaticObjectInfo(rel, modTime, size, true, nil, b.rfs)
	obj, err := b.rfs.Put(rctx, r, srcInfo)
	if err != nil {
		return RemoteEntry{}, b.recordPacerOutcome(ClassifyError(err))
	}
	b.recordPacerOutcome(nil)

	// WebDAV servers frequently ignore client ModTime on PUT; re-stat to capture real server metadata.
	if (b.driver == DriverWebDAV && !b.nutstore) || obj == nil {
		if st, statErr := b.Stat(ctx, rel); statErr == nil {
			return st, nil
		}
	}
	if obj != nil {
		return b.objectToRemoteEntry(rctx, obj), nil
	}
	return RemoteEntry{
		Name:    path.Base(rel),
		RelPath: rel,
		IsDir:   false,
		Size:    size,
		ModTime: modTime,
	}, nil
}

// Open opens remotePath for streaming reads starting at byte offset.
func (b *RcloneBackend) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	if offset < 0 {
		return nil, fmt.Errorf("invalid open offset: %d", offset)
	}
	rel := normalizeRemotePath(remotePath)
	if rel == "" {
		return nil, errors.New("open requires a non-empty file path")
	}
	if err := b.waitPacer(ctx); err != nil {
		return nil, err
	}

	rctx := b.withConfig(ctx)
	var obj fs.Object
	err := b.retryTransientAuth(ctx, func() error {
		var objErr error
		obj, objErr = b.rfs.NewObject(rctx, rel)
		return objErr
	})
	if err != nil {
		return nil, b.recordPacerOutcome(ClassifyError(err))
	}

	var rc io.ReadCloser
	err = b.retryTransientAuth(ctx, func() error {
		var openErr error
		if offset > 0 {
			rc, openErr = obj.Open(rctx, &fs.RangeOption{Start: offset, End: -1})
		} else {
			rc, openErr = obj.Open(rctx)
		}
		return openErr
	})
	if err != nil {
		return nil, b.recordPacerOutcome(ClassifyError(err))
	}
	b.recordPacerOutcome(nil)
	return rc, nil
}

// Mkdir creates remotePath (and any missing parent directories supported by the backend).
func (b *RcloneBackend) Mkdir(ctx context.Context, remotePath string) (RemoteEntry, error) {
	if err := b.waitPacer(ctx); err != nil {
		return RemoteEntry{}, err
	}
	rctx := b.withConfig(ctx)
	rel := normalizeRemotePath(remotePath)

	if err := b.retryTransientAuth(ctx, func() error {
		return b.rfs.Mkdir(rctx, rel)
	}); err != nil {
		return RemoteEntry{}, b.recordPacerOutcome(ClassifyError(err))
	}
	b.recordPacerOutcome(nil)
	if rel == "" {
		return RemoteEntry{IsDir: true}, nil
	}
	if b.caps.HasFileID {
		if st, err := b.Stat(ctx, rel); err == nil {
			return st, nil
		}
	}
	return RemoteEntry{
		Name:    path.Base(rel),
		RelPath: rel,
		IsDir:   true,
		ModTime: time.Now().UTC(),
	}, nil
}

// Delete removes either a file (via Object.Remove) or an empty directory (via Fs.Rmdir).
func (b *RcloneBackend) Delete(ctx context.Context, remotePath string) error {
	rel := normalizeRemotePath(remotePath)
	if rel == "" {
		return errors.New("cannot delete remote root directory")
	}
	if err := b.waitPacer(ctx); err != nil {
		return err
	}
	if b.driver == DriverPan123 {
		ctx = WithFreshMetadata(ctx)
	}
	rctx := b.withConfig(ctx)

	var obj fs.Object
	err := b.retryTransientAuth(ctx, func() error {
		var objErr error
		obj, objErr = b.rfs.NewObject(rctx, rel)
		return objErr
	})
	if err == nil {
		rmErr := ClassifyError(b.retryTransientAuth(ctx, func() error {
			return obj.Remove(rctx)
		}))
		return b.recordPacerOutcome(rmErr)
	}
	if !errors.Is(err, fs.ErrorObjectNotFound) && !errors.Is(err, fs.ErrorDirNotFound) && !errors.Is(err, fs.ErrorIsDir) {
		return b.recordPacerOutcome(ClassifyError(err))
	}

	rmErr := b.retryTransientAuth(ctx, func() error {
		return b.rfs.Rmdir(rctx, rel)
	})
	if rmErr != nil {
		if errors.Is(rmErr, fs.ErrorDirNotFound) || errors.Is(rmErr, fs.ErrorObjectNotFound) {
			b.recordPacerOutcome(nil)
			return fmt.Errorf("%w: %s", ErrNotFound, rel)
		}
		return b.recordPacerOutcome(ClassifyError(rmErr))
	}
	b.recordPacerOutcome(nil)
	return nil
}

// DeleteIfUnchanged removes remotePath only if its fresh live metadata still
// matches expected, using conditional ETag deletion for Azure Blob objects and
// avoiding redundant NewObject lookups that could mask concurrent overwrites.
func (b *RcloneBackend) DeleteIfUnchanged(ctx context.Context, remotePath string, expected RemoteEntry) error {
	rel := normalizeRemotePath(remotePath)
	if rel == "" {
		return errors.New("cannot delete remote root directory")
	}
	ctx = WithFreshMetadata(ctx)

	if expected.IsDir {
		rctx := b.withConfig(ctx)
		current, err := b.statInParent(ctx, rctx, rel)
		if err != nil {
			return err
		}
		if !MatchesRemoteVersion(expected, current) {
			return fmt.Errorf("%w: %q", ErrRemoteChanged, rel)
		}
		children, err := b.List(ctx, rel)
		if err != nil {
			return err
		}
		if len(children) != 0 {
			return fmt.Errorf("%w: directory %q is no longer empty", ErrRemoteChanged, rel)
		}
		if err := b.waitPacer(ctx); err != nil {
			return err
		}
		rmErr := b.retryTransientAuth(ctx, func() error {
			return b.rfs.Rmdir(rctx, rel)
		})
		if rmErr != nil {
			if errors.Is(rmErr, fs.ErrorDirNotFound) || errors.Is(rmErr, fs.ErrorObjectNotFound) {
				b.recordPacerOutcome(nil)
				return fmt.Errorf("%w: %s", ErrNotFound, rel)
			}
			return b.recordPacerOutcome(ClassifyError(rmErr))
		}
		b.recordPacerOutcome(nil)
		return nil
	}

	if err := b.waitPacer(ctx); err != nil {
		return err
	}
	rctx := b.withConfig(ctx)
	var obj fs.Object
	err := b.retryTransientAuth(ctx, func() error {
		var objErr error
		obj, objErr = b.rfs.NewObject(rctx, rel)
		return objErr
	})
	if err != nil {
		if errors.Is(err, fs.ErrorIsDir) {
			b.recordPacerOutcome(nil)
			return fmt.Errorf("%w: %q", ErrRemoteChanged, rel)
		}
		if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound) {
			b.recordPacerOutcome(nil)
			if errors.Is(err, fs.ErrorDirNotFound) || b.reliableObjectNotFound() {
				return fmt.Errorf("%w: %s", ErrNotFound, rel)
			}
			if _, statErr := b.statInParent(ctx, rctx, rel); statErr == nil {
				return fmt.Errorf("%w: %q", ErrRemoteChanged, rel)
			} else {
				return statErr
			}
		}
		return b.recordPacerOutcome(ClassifyError(err))
	}

	current := b.objectToRemoteEntry(rctx, obj)
	if !MatchesRemoteVersion(expected, current) {
		b.recordPacerOutcome(nil)
		return fmt.Errorf("%w: %q", ErrRemoteChanged, rel)
	}

	rawObj := unwrapObject(obj)
	if versioned, ok := rawObj.(rcloneETagObject); ok {
		pinETag := expected.ETag
		if pinETag == "" {
			pinETag = current.ETag
		}
		if pinETag == "" {
			pinETag = versioned.ETag()
		}
		if strings.TrimSpace(pinETag) != "" {
			rmErr := b.retryTransientAuth(ctx, func() error {
				return versioned.RemoveIfETag(rctx, pinETag)
			})
			if rmErr != nil {
				return b.recordPacerOutcome(ClassifyError(classifyAzureConditionalError(rmErr)))
			}
			if b.compressionEnabled {
				cleanupErr := b.retryTransientAuth(ctx, func() error {
					return obj.Remove(rctx)
				})
				if cleanupErr != nil && !errors.Is(cleanupErr, fs.ErrorObjectNotFound) {
					return b.recordPacerOutcome(ClassifyError(cleanupErr))
				}
			}
			b.recordPacerOutcome(nil)
			return nil
		}
	}

	rmErr := b.retryTransientAuth(ctx, func() error {
		return obj.Remove(rctx)
	})
	return b.recordPacerOutcome(ClassifyError(rmErr))
}

// Move executes a server-side move/rename for either a file (fs.Mover) or directory (fs.DirMover),
// returning ErrUnsupported when the underlying backend does not support server-side moves.
func (b *RcloneBackend) Move(ctx context.Context, srcPath, dstPath string) error {
	srcRel := normalizeRemotePath(srcPath)
	dstRel := normalizeRemotePath(dstPath)
	if srcRel == "" || dstRel == "" {
		return errors.New("move requires non-empty source and destination paths")
	}
	if srcRel == dstRel {
		return nil
	}
	if err := b.waitPacer(ctx); err != nil {
		return err
	}
	if b.driver == DriverPan123 {
		ctx = WithFreshMetadata(ctx)
	}

	rctx := b.withConfig(ctx)
	feats := b.rfs.Features()

	var obj fs.Object
	err := b.retryTransientAuth(ctx, func() error {
		var objErr error
		obj, objErr = b.rfs.NewObject(rctx, srcRel)
		return objErr
	})
	if err == nil {
		if feats == nil || feats.Move == nil {
			if b.copyThenDelete && feats != nil && feats.Copy != nil {
				return b.moveFileByCopy(ctx, rctx, obj, dstRel, "")
			}
			return ErrUnsupported
		}
		if moveErr := b.retryTransientAuth(ctx, func() error {
			_, merr := feats.Move(rctx, obj, dstRel)
			return merr
		}); moveErr != nil {
			if errors.Is(moveErr, fs.ErrorCantMove) {
				return ErrUnsupported
			}
			return b.recordPacerOutcome(ClassifyError(moveErr))
		}
		b.recordPacerOutcome(nil)
		return nil
	}

	if !errors.Is(err, fs.ErrorIsDir) && !errors.Is(err, fs.ErrorObjectNotFound) && !errors.Is(err, fs.ErrorDirNotFound) {
		return b.recordPacerOutcome(ClassifyError(err))
	}

	// Ensure source directory actually exists before checking DirMove support.
	if !errors.Is(err, fs.ErrorIsDir) {
		st, statErr := b.Stat(ctx, srcRel)
		if statErr != nil {
			return statErr
		}
		if !st.IsDir {
			return fmt.Errorf("%w: %s", ErrNotFound, srcRel)
		}
	}

	if feats == nil || feats.DirMove == nil {
		if b.copyThenDelete && feats != nil && feats.Copy != nil {
			return b.moveDirByCopy(ctx, rctx, srcRel, dstRel)
		}
		return ErrUnsupported
	}
	if dmErr := b.retryTransientAuth(ctx, func() error {
		return feats.DirMove(rctx, b.rfs, srcRel, dstRel)
	}); dmErr != nil {
		if errors.Is(dmErr, fs.ErrorCantDirMove) {
			return ErrUnsupported
		}
		return b.recordPacerOutcome(ClassifyError(dmErr))
	}
	b.recordPacerOutcome(nil)
	return nil
}

// MoveIfUnchanged provides conditional Copy+Delete for Azure Blob. Other
// rclone-backed providers retain the existing fresh-check then Move behavior.
func (b *RcloneBackend) MoveIfUnchanged(ctx context.Context, srcPath, dstPath string, expected RemoteEntry) error {
	ctx = WithFreshMetadata(ctx)
	if !b.copyThenDelete {
		if hasRemoteVersionExpectation(expected) {
			if err := CheckRemoteVersion(ctx, b, srcPath, &expected); err != nil {
				return err
			}
		}
		if err := CheckRemoteVersion(ctx, b, dstPath, nil); err != nil {
			return err
		}
		return b.Move(ctx, srcPath, dstPath)
	}

	srcRel := normalizeRemotePath(srcPath)
	dstRel := normalizeRemotePath(dstPath)
	if srcRel == "" || dstRel == "" {
		return errors.New("conditional move requires non-empty source and destination paths")
	}
	if srcRel == dstRel {
		return nil
	}
	rctx := b.withConfig(ctx)
	if err := b.waitPacer(ctx); err != nil {
		return err
	}
	var obj fs.Object
	err := b.retryTransientAuth(ctx, func() error {
		var objErr error
		obj, objErr = b.rfs.NewObject(rctx, srcRel)
		return objErr
	})
	if err == nil {
		b.recordPacerOutcome(nil)
		current := b.objectToRemoteEntry(rctx, obj)
		if hasRemoteVersionExpectation(expected) && !MatchesRemoteVersion(expected, current) {
			return fmt.Errorf("%w: %s", ErrRemoteChanged, srcRel)
		}
		if _, statErr := b.Stat(ctx, dstRel); statErr == nil {
			return fmt.Errorf("%w: destination %s already exists", ErrRemoteChanged, dstRel)
		} else if !errors.Is(statErr, ErrNotFound) {
			return statErr
		}
		pinETag := expected.ETag
		if pinETag == "" {
			pinETag = current.ETag
		}
		return b.moveFileByCopy(ctx, rctx, obj, dstRel, pinETag)
	}
	if errors.Is(err, fs.ErrorDirNotFound) {
		b.recordPacerOutcome(nil)
		return fmt.Errorf("%w: %s", ErrNotFound, srcRel)
	}
	if !errors.Is(err, fs.ErrorIsDir) && !errors.Is(err, fs.ErrorObjectNotFound) {
		return b.recordPacerOutcome(ClassifyError(err))
	}
	if errors.Is(err, fs.ErrorObjectNotFound) && b.reliableObjectNotFound() {
		b.recordPacerOutcome(nil)
		return fmt.Errorf("%w: %s", ErrNotFound, srcRel)
	}
	current, statErr := b.statInParent(ctx, rctx, srcRel)
	if statErr != nil {
		return statErr
	}
	if hasRemoteVersionExpectation(expected) && !MatchesRemoteVersion(expected, current) {
		return fmt.Errorf("%w: %s", ErrRemoteChanged, srcRel)
	}
	if _, statErr := b.Stat(ctx, dstRel); statErr == nil {
		return fmt.Errorf("%w: destination %s already exists", ErrRemoteChanged, dstRel)
	} else if !errors.Is(statErr, ErrNotFound) {
		return statErr
	}
	return b.moveDirByCopy(ctx, rctx, srcRel, dstRel)
}

type rcloneETagObject interface {
	ETag() string
	RemoveIfETag(ctx context.Context, etag string) error
}

// moveFileByCopy implements a server-side rename for object stores that expose
// Copy but not Move (Azure Blob). The source is deleted only after the copy
// succeeds, so a failed copy never loses data.
func (b *RcloneBackend) moveFileByCopy(ctx context.Context, rctx context.Context, src fs.Object, dstRel, expectedETag string) error {
	if src == nil {
		return fmt.Errorf("%w: source object is missing", ErrNotFound)
	}
	versioned, ok := src.(rcloneETagObject)
	if !ok || strings.TrimSpace(versioned.ETag()) == "" {
		return fmt.Errorf("%w: Azure source ETag is unavailable for conditional move", ErrUnsupported)
	}
	sourceETag := versioned.ETag()
	if expectedETag != "" && sourceETag != expectedETag {
		return fmt.Errorf("%w: source changed before copy", ErrRemoteChanged)
	}
	if _, err := b.rfs.Features().Copy(rctx, src, dstRel); err != nil {
		return b.recordPacerOutcome(classifyAzureConditionalError(err))
	}
	if err := versioned.RemoveIfETag(rctx, sourceETag); err != nil {
		return b.recordPacerOutcome(recoveryAfterCopy("delete source file", classifyAzureConditionalError(err)))
	}
	b.recordPacerOutcome(nil)
	return nil
}

// moveDirByCopy implements Copy+Delete for a whole directory tree. Every object
// is copied before any source object is removed. Deletion then runs bottom-up
// so a failure leaves the source tree available for recovery.
func (b *RcloneBackend) moveDirByCopy(ctx context.Context, rctx context.Context, srcRel, dstRel string) error {
	if dstRel == srcRel || strings.HasPrefix(dstRel, srcRel+"/") {
		return fmt.Errorf("cannot move directory %q into itself", srcRel)
	}
	type dirCopyFile struct {
		rel string
		obj fs.Object
	}
	var dirs []string
	var files []dirCopyFile
	filesByRemote := make(map[string]struct {
		object     fs.Object
		sourceETag string
	})
	var walk func(string) error
	walk = func(dir string) error {
		entries, err := b.rfs.List(rctx, dir)
		if err != nil {
			return err
		}
		for _, de := range entries {
			rel := normalizeRemotePath(de.Remote())
			if rel == "" || !ValidRelativePath(rel) {
				return fmt.Errorf("invalid rclone path %q while copying %q", de.Remote(), srcRel)
			}
			if _, ok := de.(fs.Directory); ok {
				dirs = append(dirs, rel)
				if err := walk(rel); err != nil {
					return err
				}
				continue
			}
			obj, _ := de.(fs.Object)
			files = append(files, dirCopyFile{rel: rel, obj: obj})
		}
		return nil
	}
	if err := walk(srcRel); err != nil {
		return b.recordPacerOutcome(ClassifyError(err))
	}

	// Create every destination directory first, including empty subdirectories.
	if err := b.rfs.Mkdir(rctx, dstRel); err != nil {
		return b.recordPacerOutcome(ClassifyError(err))
	}
	for _, dir := range dirs {
		target := dstRel + strings.TrimPrefix(dir, srcRel)
		if err := b.rfs.Mkdir(rctx, target); err != nil {
			return b.recordPacerOutcome(ClassifyError(err))
		}
	}

	// Copy all files. Any failure aborts before source deletion.
	for _, file := range files {
		obj := file.obj
		if obj == nil {
			var err error
			obj, err = b.rfs.NewObject(rctx, file.rel)
			if err != nil {
				return b.recordPacerOutcome(ClassifyError(err))
			}
		}
		versioned, ok := obj.(rcloneETagObject)
		if !ok || strings.TrimSpace(versioned.ETag()) == "" {
			return fmt.Errorf("%w: Azure source ETag is unavailable for %s", ErrUnsupported, file.rel)
		}
		sourceETag := versioned.ETag()
		target := dstRel + strings.TrimPrefix(file.rel, srcRel)
		if _, err := b.rfs.Features().Copy(rctx, obj, target); err != nil {
			return b.recordPacerOutcome(classifyAzureConditionalError(err))
		}
		filesByRemote[file.rel] = struct {
			object     fs.Object
			sourceETag string
		}{object: obj, sourceETag: sourceETag}
	}

	// Delete source files, then directories bottom-up, then the root.
	for _, file := range files {
		moveState, ok := filesByRemote[file.rel]
		if !ok {
			return b.recordPacerOutcome(fmt.Errorf("%w: missing conditional source state for %s", ErrRecoveryRequired, file.rel))
		}
		versioned, ok := moveState.object.(rcloneETagObject)
		if !ok {
			return b.recordPacerOutcome(recoveryAfterCopy("delete source file "+file.rel, ErrUnsupported))
		}
		if err := versioned.RemoveIfETag(rctx, moveState.sourceETag); err != nil {
			return b.recordPacerOutcome(recoveryAfterCopy("delete source file "+file.rel, classifyAzureConditionalError(err)))
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := b.rfs.Rmdir(rctx, dirs[i]); err != nil {
			return b.recordPacerOutcome(recoveryAfterCopy("remove source directory "+dirs[i], err))
		}
	}
	if err := b.rfs.Rmdir(rctx, srcRel); err != nil {
		return b.recordPacerOutcome(recoveryAfterCopy("remove source root "+srcRel, err))
	}
	remaining, err := b.rfs.List(rctx, srcRel)
	if err != nil && !errors.Is(err, fs.ErrorDirNotFound) && !errors.Is(err, fs.ErrorObjectNotFound) {
		return b.recordPacerOutcome(ClassifyError(err))
	}
	if len(remaining) != 0 {
		return b.recordPacerOutcome(fmt.Errorf("%w: source directory changed while moving", ErrRecoveryRequired))
	}
	b.recordPacerOutcome(nil)
	return nil
}

func recoveryAfterCopy(stage string, err error) error {
	return fmt.Errorf("%w: %s failed after a successful copy: %v", ErrRecoveryRequired, stage, ClassifyError(err))
}

func classifyAzureConditionalError(err error) error {
	var responseErr *azcore.ResponseError
	if errors.As(err, &responseErr) && (responseErr.StatusCode == http.StatusPreconditionFailed || responseErr.StatusCode == http.StatusConflict) {
		return fmt.Errorf("%w: %v", ErrRemoteChanged, err)
	}
	return err
}

// DeltaList delegates to the configured DeltaProvider (OneDrive Graph Delta or Google Drive Changes),
// or returns ErrUnsupported for backends without native delta cursors.
func (b *RcloneBackend) DeltaList(ctx context.Context, cursor string) ([]DeltaChange, string, bool, error) {
	if b.delta == nil {
		return nil, "", false, ErrUnsupported
	}
	return b.delta.DeltaList(ctx, cursor)
}

// InitDeltaCursor obtains a starting delta cursor without enumerating existing
// items when supported by the underlying DeltaProvider.
func (b *RcloneBackend) InitDeltaCursor(ctx context.Context) (string, error) {
	if b.delta == nil {
		return "", ErrUnsupported
	}
	if initer, ok := b.delta.(DeltaCursorInitializer); ok {
		return initer.InitDeltaCursor(ctx)
	}
	_, cursor, reset, err := b.delta.DeltaList(ctx, "")
	if err != nil {
		return "", err
	}
	if reset {
		return "", nil
	}
	return cursor, nil
}

// TestConnection verifies connectivity and credentials by listing the backend root.
func (b *RcloneBackend) TestConnection(ctx context.Context) error {
	if err := b.waitPacer(ctx); err != nil {
		return err
	}
	rctx := b.withConfig(ctx)
	_, err := b.rfs.List(rctx, "")
	return b.recordPacerOutcome(ClassifyError(err))
}

// Close shuts down the underlying rclone Fs (if it implements Shutdown) and releases resources.
func (b *RcloneBackend) Close() error {
	var firstErr error
	if closer, ok := b.delta.(io.Closer); ok {
		if err := closer.Close(); err != nil {
			firstErr = err
		}
	}
	if b.rfs != nil {
		if feats := b.rfs.Features(); feats != nil && feats.Shutdown != nil {
			if err := feats.Shutdown(context.Background()); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if b.onClose != nil {
		if err := b.onClose(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (b *RcloneBackend) dirEntryToRemoteEntry(ctx context.Context, de fs.DirEntry) RemoteEntry {
	switch v := de.(type) {
	case fs.Object:
		return b.objectToRemoteEntry(ctx, v)
	case fs.Directory:
		rel := normalizeRemotePath(v.Remote())
		name := ""
		if rel != "" {
			name = path.Base(rel)
		}
		entry := RemoteEntry{
			RemoteID: v.ID(),
			Name:     name,
			RelPath:  rel,
			IsDir:    true,
			Size:     0,
			ModTime:  v.ModTime(ctx),
		}
		type parentIDer interface {
			ParentID() string
		}
		if p, ok := v.(parentIDer); ok {
			entry.ParentID = p.ParentID()
		}
		return entry
	default:
		rel := normalizeRemotePath(de.Remote())
		name := ""
		if rel != "" {
			name = path.Base(rel)
		}
		return RemoteEntry{
			Name:    name,
			RelPath: rel,
			Size:    de.Size(),
			ModTime: de.ModTime(ctx),
		}
	}
}

func (b *RcloneBackend) objectToRemoteEntry(ctx context.Context, obj fs.Object) RemoteEntry {
	rel := normalizeRemotePath(obj.Remote())
	name := ""
	if rel != "" {
		name = path.Base(rel)
	}

	rawObj := unwrapObject(obj)

	logicalSize := obj.Size()
	size := logicalSize
	if (b.cryptEnabled || b.compressionEnabled) && rawObj != nil {
		// Record the remote storage size (compressed and/or encrypted) so
		// tree_baseline keeps it independent from the local plaintext size.
		size = rawObj.Size()
	}

	remoteID := ""
	if ider, ok := obj.(fs.IDer); ok {
		remoteID = ider.ID()
	}
	if remoteID == "" && rawObj != nil {
		if ider, ok := rawObj.(fs.IDer); ok {
			remoteID = ider.ID()
		}
	}
	var parentID string
	if p, ok := rawObj.(interface{ ParentID() string }); ok {
		parentID = p.ParentID()
	}

	hashTarget := obj
	if (b.cryptEnabled || b.compressionEnabled) && rawObj != nil {
		hashTarget = rawObj
	}
	hashAlgo, hashVal := extractObjectHash(ctx, hashTarget, b.driver)
	var etag string
	if tagged, ok := hashTarget.(interface{ ETag() string }); ok {
		etag = tagged.ETag()
	}

	return RemoteEntry{
		RemoteID:       remoteID,
		ParentID:       parentID,
		Name:           name,
		RelPath:        rel,
		IsDir:          false,
		Size:           size,
		LogicalSize:    logicalSize,
		HasLogicalSize: (b.cryptEnabled || b.compressionEnabled) && logicalSize >= 0,
		ModTime:        obj.ModTime(ctx),
		HashAlgo:       hashAlgo,
		Hash:           hashVal,
		ETag:           etag,
	}
}

func unwrapObject(o fs.Object) fs.Object {
	type objectUnwrapper interface {
		UnWrap() fs.Object
	}
	cur := o
	for cur != nil {
		u, ok := cur.(objectUnwrapper)
		if !ok {
			return cur
		}
		next := u.UnWrap()
		if next == nil || next == cur {
			return cur
		}
		cur = next
	}
	return cur
}

var (
	quickXorHashType = sync.OnceValue(func() hash.Type {
		var ht hash.Type
		if err := ht.Set("quickxor"); err != nil {
			return hash.None
		}
		return ht
	})
	dropboxHashType = sync.OnceValue(func() hash.Type {
		var ht hash.Type
		if err := ht.Set("dropbox"); err != nil {
			return hash.None
		}
		return ht
	})
)

func extractObjectHash(ctx context.Context, obj fs.Object, driver DriverType) (HashAlgo, string) {
	if obj == nil {
		return HashNone, ""
	}
	tryHash := func(ht hash.Type, algo HashAlgo) (HashAlgo, string, bool) {
		if ht == hash.None {
			return HashNone, "", false
		}
		h, err := obj.Hash(ctx, ht)
		if err == nil && h != "" {
			return algo, strings.ToLower(h), true
		}
		return HashNone, "", false
	}

	switch driver {
	case DriverOneDrive:
		if algo, h, ok := tryHash(quickXorHashType(), HashQuickXor); ok {
			return algo, h
		}
		if algo, h, ok := tryHash(hash.SHA1, HashSHA1); ok {
			return algo, h
		}
	case DriverGDrive, DriverQuark, DriverUC, DriverPan123, DriverCloud189, DriverBaiduPan, DriverCtFile, DriverPikPak:
		if algo, h, ok := tryHash(hash.MD5, HashMD5); ok {
			return algo, h
		}
		if algo, h, ok := tryHash(hash.SHA1, HashSHA1); ok {
			return algo, h
		}
	case DriverPCloud:
		if tagged, ok := obj.(interface{ ETag() string }); ok && tagged.ETag() != "" {
			// pCloud list/upload metadata already carries a content hash.
			// Expose it as ETag and skip per-file checksumfile calls.
			return HashNone, ""
		}
		if algo, h, ok := tryHash(hash.MD5, HashMD5); ok {
			return algo, h
		}
		if algo, h, ok := tryHash(hash.SHA1, HashSHA1); ok {
			return algo, h
		}
	case DriverDropbox:
		if algo, h, ok := tryHash(dropboxHashType(), HashDropbox); ok {
			return algo, h
		}
	case DriverPan115, DriverAliyunDrive:
		if algo, h, ok := tryHash(hash.SHA1, HashSHA1); ok {
			return algo, h
		}
		if algo, h, ok := tryHash(hash.MD5, HashMD5); ok {
			return algo, h
		}
	case DriverCloud139, DriverHuaweiDrive:
		if algo, h, ok := tryHash(hash.SHA256, HashSHA256); ok {
			return algo, h
		}
		if algo, h, ok := tryHash(hash.MD5, HashMD5); ok {
			return algo, h
		}
	case DriverS3:
		if algo, h, ok := tryHash(hash.MD5, HashMD5); ok {
			return algo, h
		}
	case DriverBox:
		if algo, h, ok := tryHash(hash.SHA1, HashSHA1); ok {
			return algo, h
		}
	case DriverAzureBlob:
		if algo, h, ok := tryHash(hash.MD5, HashMD5); ok {
			return algo, h
		}
	case DriverWebDAV, DriverSFTP:
		if algo, h, ok := tryHash(hash.MD5, HashMD5); ok {
			return algo, h
		}
		if algo, h, ok := tryHash(hash.SHA1, HashSHA1); ok {
			return algo, h
		}
	}
	return HashNone, ""
}

// webdavTransientAuthBackoffs defines the retry delays for WebDAV HTTP 401
// responses. Some WebDAV gateways (such as 123pan) return transient 401
// Unauthorized errors under burst traffic even when static Basic Auth
// credentials remain valid; retrying briefly avoids falsely marking the entire
// remote auth_expired on a single gateway hiccup.
var webdavTransientAuthBackoffs = []time.Duration{
	500 * time.Millisecond,
	1500 * time.Millisecond,
}

func (b *RcloneBackend) retryTransientAuth(ctx context.Context, fn func() error) error {
	if b.nutstore {
		return fn()
	}
	return retryTransientWebDAVAuth(ctx, b.driver, fn)
}

func retryTransientWebDAVAuth(ctx context.Context, driver DriverType, fn func() error) error {
	err := fn()
	if err == nil || driver != DriverWebDAV || !errors.Is(ClassifyError(err), ErrAuthExpired) {
		return err
	}
	for _, delay := range webdavTransientAuthBackoffs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		err = fn()
		if err == nil || !errors.Is(ClassifyError(err), ErrAuthExpired) {
			return err
		}
	}
	return err
}

// ClassifyError maps rclone, OAuth2, and HTTP status errors into provider sentinel errors
// (ErrAuthExpired, ErrRateLimited, ErrNotFound, ErrCursorExpired, ErrUnsupported).
func ClassifyError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrAuthExpired) ||
		errors.Is(err, ErrRateLimited) ||
		errors.Is(err, ErrNotFound) ||
		errors.Is(err, ErrCursorExpired) ||
		errors.Is(err, ErrUnsupported) ||
		errors.Is(err, ErrRecoveryRequired) ||
		errors.Is(err, ErrRemoteChanged) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	if errors.Is(err, fs.ErrorPermissionDenied) {
		return fmt.Errorf("%w: %v", ErrPermissionDenied, err)
	}
	if errors.Is(err, fs.ErrorCantMove) || errors.Is(err, fs.ErrorCantDirMove) || errors.Is(err, fs.ErrorNotImplemented) {
		return fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	var googleErr *googleapi.Error
	if errors.As(err, &googleErr) {
		if limit := gdriveRateLimitError(googleErr); limit != nil {
			return limit
		}
		switch googleErr.Code {
		case http.StatusUnauthorized:
			return fmt.Errorf("%w: %v", ErrAuthExpired, err)
		case http.StatusNotFound:
			return fmt.Errorf("%w: %v", ErrNotFound, err)
		}
		return err
	}
	var azureErr *azcore.ResponseError
	if errors.As(err, &azureErr) {
		switch azureErr.StatusCode {
		case http.StatusUnauthorized:
			return fmt.Errorf("%w: %v", ErrAuthExpired, err)
		case http.StatusForbidden:
			return fmt.Errorf("%w: %v", ErrPermissionDenied, err)
		case http.StatusNotFound:
			return fmt.Errorf("%w: %v", ErrNotFound, err)
		case http.StatusTooManyRequests:
			retryAfter := time.Duration(0)
			if azureErr.RawResponse != nil {
				retryAfter = ParseRetryAfter(azureErr.RawResponse.Header.Get("Retry-After"), time.Now())
			}
			return &RateLimitError{RetryAfter: retryAfter, Message: err.Error()}
		case http.StatusInsufficientStorage:
			return fmt.Errorf("%w: %v", ErrQuotaExceeded, err)
		}
	}
	var icloudResponse *icloudapi.ResponseError
	if errors.As(err, &icloudResponse) {
		switch icloudResponse.StatusCode {
		case http.StatusTooManyRequests:
			return &RateLimitError{RetryAfter: ParseRetryAfter(icloudResponse.RetryAfter, time.Now()), Message: icloudResponse.Error()}
		case http.StatusUnauthorized, http.StatusMisdirectedRequest:
			return fmt.Errorf("%w: %w", ErrAuthExpired, err)
		}
	}
	if errors.Is(err, icloudapi.ErrAuthExpired) {
		return fmt.Errorf("%w: %w", ErrAuthExpired, err)
	}

	// pCloud reports failures as numeric API result codes: 4xxx is throttling,
	// 5xxx is a transient server error, and 1000/2000/2094/2095 are auth errors.
	var resultCoder interface{ ResultCode() int }
	if errors.As(err, &resultCoder) {
		switch code := resultCoder.ResultCode(); {
		case code == 429 || code/1000 == 4:
			return &RateLimitError{Message: err.Error()}
		case code == 1000 || code == 2000 || code == 2094 || code == 2095:
			return fmt.Errorf("%w: %v", ErrAuthExpired, err)
		}
	}

	msg := strings.ToLower(err.Error())

	if strings.Contains(msg, "401") && (strings.Contains(msg, "unauthorized") || strings.Contains(msg, "unauthenticated") || strings.Contains(msg, "status")) ||
		strings.Contains(msg, "invalid_grant") ||
		strings.Contains(msg, "invalid_access_token") ||
		strings.Contains(msg, "expired_access_token") ||
		strings.Contains(msg, "invalid_select_user") ||
		strings.Contains(msg, "invalid_select_admin") ||
		strings.Contains(msg, "user_suspended") ||
		strings.Contains(msg, "missing_scope") ||
		strings.Contains(msg, "route_access_denied") ||
		strings.Contains(msg, "invalidauthenticationtoken") ||
		strings.Contains(msg, "token has been expired or revoked") ||
		strings.Contains(msg, "token expired") ||
		strings.Contains(msg, "session expired") ||
		strings.Contains(msg, "trust token") ||
		strings.Contains(msg, "invalid or expired user session") ||
		strings.Contains(msg, "please relogin") ||
		strings.Contains(msg, "multi-factor authentication required") ||
		strings.Contains(msg, "unauthorized") {
		return fmt.Errorf("%w: %v", ErrAuthExpired, err)
	}

	if strings.Contains(msg, "429") ||
		strings.Contains(msg, "too many requests") ||
		strings.Contains(msg, "too_many_requests") ||
		strings.Contains(msg, "too_many_write_operations") ||
		strings.Contains(msg, "rate_limit") ||
		strings.Contains(msg, "rate limit reached") ||
		strings.Contains(msg, "too many connections") ||
		strings.Contains(msg, "ratelimitexceeded") ||
		strings.Contains(msg, "userratelimitexceeded") ||
		strings.Contains(msg, "activitylimitreached") ||
		strings.Contains(msg, "rate limit exceeded") ||
		strings.Contains(msg, "throttl") {
		return &RateLimitError{Message: err.Error()}
	}

	if strings.Contains(msg, "not supported in shared") {
		return fmt.Errorf("%w: %v", ErrUnsupported, err)
	}

	if (strings.Contains(msg, "410") && strings.Contains(msg, "gone")) ||
		strings.Contains(msg, "resyncrequired") {
		return fmt.Errorf("%w: %v", ErrCursorExpired, err)
	}

	return err
}

func parseHTTPStatusError(resp *http.Response, body []byte, op string) error {
	msg := strings.TrimSpace(string(body))
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: %s HTTP 401: %s", ErrAuthExpired, op, msg)
	case http.StatusTooManyRequests:
		return &RateLimitError{
			RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			Message:    fmt.Sprintf("%s HTTP 429: %s", op, msg),
		}
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s HTTP 404: %s", ErrNotFound, op, msg)
	default:
		return fmt.Errorf("%s failed with HTTP %d: %s", op, resp.StatusCode, msg)
	}
}

func normalizeRemotePath(p string) string {
	if p == "" || p == "/" || p == "." {
		return ""
	}
	cleaned := path.Clean("/" + p)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func splitRemoteParentBase(norm string) (string, string) {
	idx := strings.LastIndexByte(norm, '/')
	if idx < 0 {
		return "", norm
	}
	return norm[:idx], norm[idx+1:]
}

func parseBoolFlag(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
