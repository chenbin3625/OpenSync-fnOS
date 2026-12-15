package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
)

// QuarkOptions carries all settings required to construct a clean-room Quark/UC Pan backend.
type QuarkOptions struct {
	Provider           string
	BaseURL            string
	RootFolderID       string
	Cookie             string
	UserAgent          string
	HTTPClient         *http.Client
	ProxyURL           string
	InsecureSkipVerify bool
	RateLimitQPS       float64
	Pacer              *AdaptivePacer
	OnCookieUpdate     func(newCookie string)
}

// QuarkOpener constructs a Quark Pan Backend from QuarkOptions.
// Registered via RegisterQuarkOpener (or Factory.SetQuarkOpener) to keep internal/provider
// decoupled from internal/provider/quark without circular imports.
type QuarkOpener func(ctx context.Context, opts QuarkOptions) (Backend, error)

var (
	quarkOpenerMu sync.RWMutex
	quarkOpenerFn QuarkOpener
)

// RegisterQuarkOpener registers the global Quark Pan backend constructor used by
// both Factory.Open and the registered rclone "quark" fs.Fs backend.
func RegisterQuarkOpener(opener QuarkOpener) {
	quarkOpenerMu.Lock()
	quarkOpenerFn = opener
	quarkOpenerMu.Unlock()
}

// GetQuarkOpener returns the currently registered global QuarkOpener, or nil if unset.
func GetQuarkOpener() QuarkOpener {
	quarkOpenerMu.RLock()
	fn := quarkOpenerFn
	quarkOpenerMu.RUnlock()
	return fn
}

func init() {
	registerQuarkFamilyFs(
		string(DriverQuark),
		"Quark Pan (opensync clean-room backend)",
		"Browser Cookie header string for Quark Pan.",
		"Override Quark API base URL (optional, defaults to https://drive-pc.quark.cn).",
	)
	registerQuarkFamilyFs(
		string(DriverUC),
		"UC Pan (opensync clean-room backend)",
		"Browser Cookie header string for UC Pan.",
		"Override UC API base URL (optional, defaults to https://pc-api.uc.cn).",
	)
}

func registerQuarkFamilyFs(driverName, description, cookieHelp, baseURLHelp string) {
	fs.Register(&fs.RegInfo{
		Name:        driverName,
		Description: description,
		NewFs:       newQuarkFsFor(driverName),
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{
				Name:     "provider",
				Help:     "Cloud drive provider flavor: quark or uc.",
				Advanced: true,
			},
			{
				Name:      "cookie",
				Help:      cookieHelp,
				Sensitive: true,
			},
			{
				Name:     "root_folder_id",
				Help:     "Root folder FID (optional, defaults to 0).",
				Advanced: true,
			},
			{
				Name:     "base_url",
				Help:     baseURLHelp,
				Advanced: true,
			},
			{
				Name:     "user_agent",
				Help:     "Override User-Agent header.",
				Advanced: true,
			},
			{
				Name:     "rate_limit_qps",
				Help:     "API rate limit in requests per second.",
				Advanced: true,
			},
			{
				Name:     "proxy_url",
				Help:     "Per-remote HTTP/HTTPS/SOCKS5 proxy URL or 'direct'.",
				Advanced: true,
			},
			{
				Name:     "insecure_skip_verify",
				Help:     "Skip TLS certificate verification if set to true.",
				Advanced: true,
			},
		},
	})
}

type quarkFs struct {
	driverName string
	name       string
	root       string
	backend    Backend
	features   *fs.Features
}

type quarkObject struct {
	fs     *quarkFs
	remote string
	entry  RemoteEntry
}

var (
	_ fs.Fs         = (*quarkFs)(nil)
	_ fs.Mover      = (*quarkFs)(nil)
	_ fs.DirMover   = (*quarkFs)(nil)
	_ fs.Shutdowner = (*quarkFs)(nil)
	_ fs.Object     = (*quarkObject)(nil)
	_ fs.IDer       = (*quarkObject)(nil)
)

func newQuarkFsFor(defaultProvider string) func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	return func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
		openers := globalStorageRouter.openersFor(name)
		opener := openers.quark
		if opener == nil {
			opener = GetQuarkOpener()
		}
		if opener == nil {
			return nil, errors.New("quark backend opener is not registered: call provider.RegisterQuarkOpener first")
		}

		providerName, _ := m.Get("provider")
		providerName = strings.ToLower(strings.TrimSpace(providerName))
		if providerName == "" {
			providerName = defaultProvider
		}
		if providerName == "" {
			providerName = string(DriverQuark)
		}

		cookie, _ := m.Get("cookie")
		rootFolderID, _ := m.Get("root_folder_id")
		baseURL, _ := m.Get("base_url")
		userAgent, _ := m.Get("user_agent")
		proxyURL, _ := m.Get("proxy_url")
		qpsStr, _ := m.Get("rate_limit_qps")
		insecureStr, _ := m.Get("insecure_skip_verify")

		ci := fs.GetConfig(ctx)
		if strings.TrimSpace(proxyURL) == "" && ci != nil && ci.HTTPProxy != "" {
			proxyURL = ci.HTTPProxy
		}
		insecure := parseBoolFlag(insecureStr) || (ci != nil && ci.InsecureSkipVerify)

		var qps float64
		if strings.TrimSpace(qpsStr) != "" {
			if parsed, err := strconv.ParseFloat(strings.TrimSpace(qpsStr), 64); err == nil && parsed > 0 {
				qps = parsed
			}
		}

		httpClient, err := NewHTTPClient(proxyURL, insecure, 0)
		if err != nil {
			return nil, fmt.Errorf("configure %s http client: %w", providerName, err)
		}

		opts := QuarkOptions{
			Provider:           providerName,
			BaseURL:            strings.TrimSpace(baseURL),
			RootFolderID:       strings.TrimSpace(rootFolderID),
			Cookie:             cookie,
			UserAgent:          strings.TrimSpace(userAgent),
			HTTPClient:         httpClient,
			ProxyURL:           proxyURL,
			InsecureSkipVerify: insecure,
			RateLimitQPS:       qps,
			Pacer:              openers.pacer,
			OnCookieUpdate: func(newCookie string) {
				// Persist rotated __puus session cookies through rclone configmap -> SQLiteConfigStorage.
				m.Set("cookie", newCookie)
			},
		}

		backend, err := opener(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("open %s backend: %w", providerName, err)
		}

		normRoot := normalizeRemotePath(root)
		qf := &quarkFs{
			driverName: providerName,
			name:       name,
			root:       normRoot,
			backend:    backend,
		}
		qf.features = (&fs.Features{
			CanHaveEmptyDirectories: true,
		}).Fill(ctx, qf)

		// Per rclone contract (used by crypt.NewFs when probing a path), if root points to an
		// existing file, move root to its parent directory and return fs.ErrorIsFile.
		if normRoot != "" {
			entry, statErr := backend.Stat(ctx, normRoot)
			if statErr == nil && !entry.IsDir {
				parent, _ := splitRemoteParentBase(normRoot)
				qf.root = parent
				return qf, fs.ErrorIsFile
			}
		}

		return qf, nil
	}
}

func (f *quarkFs) Name() string {
	return f.name
}

func (f *quarkFs) Root() string {
	return f.root
}

func (f *quarkFs) String() string {
	driver := f.driverName
	if driver == "" {
		driver = string(DriverQuark)
	}
	return fmt.Sprintf("%s:%s", driver, f.root)
}

func (f *quarkFs) Precision() time.Duration {
	return fs.ModTimeNotSupported
}

func (f *quarkFs) Hashes() hash.Set {
	return hash.NewHashSet(hash.MD5, hash.SHA1)
}

func (f *quarkFs) Features() *fs.Features {
	return f.features
}

func (f *quarkFs) fullPath(rel string) string {
	norm := normalizeRemotePath(rel)
	if f.root == "" {
		return norm
	}
	if norm == "" {
		return f.root
	}
	return f.root + "/" + norm
}

func (f *quarkFs) stripRoot(rel string) string {
	norm := normalizeRemotePath(rel)
	if f.root == "" {
		return norm
	}
	return strings.TrimPrefix(norm, f.root+"/")
}

// BatchDeleteLimit/IfUnchanged expose the native backend's multi-FID deletion
// capability through the rclone fs wrapper.
func (f *quarkFs) BatchDeleteLimit() int {
	if bd, ok := f.backend.(BatchDeleter); ok {
		return bd.BatchDeleteLimit()
	}
	return 0
}

func (f *quarkFs) BatchDeleteIfUnchanged(ctx context.Context, reqs []BatchDeleteRequest) []error {
	bd, ok := f.backend.(BatchDeleter)
	if !ok {
		errs := make([]error, len(reqs))
		for i := range errs {
			errs[i] = ErrUnsupported
		}
		return errs
	}
	scoped := make([]BatchDeleteRequest, len(reqs))
	for i, req := range reqs {
		scoped[i] = BatchDeleteRequest{Path: f.fullPath(req.Path), Expected: req.Expected}
	}
	return bd.BatchDeleteIfUnchanged(ctx, scoped)
}

// BatchMoveLimit/IfUnchanged expose the native backend's multi-FID move
// capability through the rclone fs wrapper.
func (f *quarkFs) BatchMoveLimit() int {
	if bm, ok := f.backend.(BatchMover); ok {
		return bm.BatchMoveLimit()
	}
	return 0
}

func (f *quarkFs) BatchMoveIfUnchanged(ctx context.Context, reqs []BatchMoveRequest) []BatchMoveResult {
	bm, ok := f.backend.(BatchMover)
	if !ok {
		out := make([]BatchMoveResult, len(reqs))
		for i := range out {
			out[i].Err = ErrUnsupported
		}
		return out
	}
	scoped := make([]BatchMoveRequest, len(reqs))
	for i, req := range reqs {
		scoped[i] = BatchMoveRequest{Src: f.fullPath(req.Src), Dst: f.fullPath(req.Dst), Expected: req.Expected}
	}
	out := bm.BatchMoveIfUnchanged(ctx, scoped)
	for i := range out {
		if out[i].Err == nil {
			out[i].Entry.RelPath = f.stripRoot(out[i].Entry.RelPath)
		}
	}
	return out
}

func (f *quarkFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	dirNorm := normalizeRemotePath(dir)
	entries, err := f.backend.List(ctx, f.fullPath(dirNorm))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fs.ErrorDirNotFound
		}
		return nil, err
	}

	out := make(fs.DirEntries, 0, len(entries))
	for _, e := range entries {
		rel := e.Name
		if dirNorm != "" {
			rel = dirNorm + "/" + e.Name
		}
		if e.IsDir {
			d := fs.NewDir(rel, e.ModTime)
			if e.RemoteID != "" {
				d.SetID(e.RemoteID)
			}
			if e.ParentID != "" {
				d.SetParentID(e.ParentID)
			}
			out = append(out, d)
		} else {
			out = append(out, &quarkObject{
				fs:     f,
				remote: rel,
				entry:  e,
			})
		}
	}
	return out, nil
}

func (f *quarkFs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	rel := normalizeRemotePath(remote)
	if rel == "" {
		return nil, fs.ErrorIsDir
	}
	entry, err := f.backend.Stat(ctx, f.fullPath(rel))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	if entry.IsDir {
		return nil, fs.ErrorIsDir
	}
	return &quarkObject{
		fs:     f,
		remote: rel,
		entry:  entry,
	}, nil
}

func (f *quarkFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	rel := normalizeRemotePath(src.Remote())
	if rel == "" {
		return nil, errors.New("quark put requires non-empty remote path")
	}
	target := f.fullPath(rel)
	if parent, _ := splitRemoteParentBase(target); parent != "" {
		if _, err := f.backend.Mkdir(ctx, parent); err != nil {
			return nil, err
		}
	}
	entry, err := f.backend.Put(ctx, target, in, src.Size(), src.ModTime(ctx))
	if err != nil {
		return nil, err
	}
	return &quarkObject{
		fs:     f,
		remote: rel,
		entry:  entry,
	}, nil
}

func (f *quarkFs) Mkdir(ctx context.Context, dir string) error {
	target := f.fullPath(dir)
	if target == "" {
		return nil
	}
	_, err := f.backend.Mkdir(ctx, target)
	return err
}

func (f *quarkFs) Rmdir(ctx context.Context, dir string) error {
	target := f.fullPath(dir)
	if target == "" {
		return nil
	}
	ctx = WithFreshMetadata(ctx)
	entry, err := f.backend.Stat(ctx, target)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return fs.ErrorDirNotFound
		}
		return err
	}
	if !entry.IsDir {
		return fs.ErrorIsFile
	}
	entries, err := f.backend.List(ctx, target)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return fs.ErrorDirNotFound
		}
		return err
	}
	if len(entries) > 0 {
		return fs.ErrorDirectoryNotEmpty
	}
	if err := DeleteIfUnchanged(ctx, f.backend, target, entry); err != nil {
		if errors.Is(err, ErrNotFound) {
			return fs.ErrorDirNotFound
		}
		return err
	}
	return nil
}

func (f *quarkFs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*quarkObject)
	if !ok || srcObj.fs.backend != f.backend {
		return nil, fs.ErrorCantMove
	}
	dstRel := normalizeRemotePath(remote)
	if dstRel == "" {
		return nil, fs.ErrorCantMove
	}
	srcFull := srcObj.fs.fullPath(srcObj.remote)
	dstFull := f.fullPath(dstRel)
	if parent, _ := splitRemoteParentBase(dstFull); parent != "" {
		if _, err := f.backend.Mkdir(ctx, parent); err != nil {
			return nil, err
		}
	}
	if err := MoveIfUnchanged(WithFreshMetadata(ctx), f.backend, srcFull, dstFull, srcObj.entry); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	updated := srcObj.entry
	updated.RelPath = dstFull
	updated.Name = path.Base(dstRel)
	return &quarkObject{
		fs:     f,
		remote: dstRel,
		entry:  updated,
	}, nil
}

func (f *quarkFs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*quarkFs)
	if !ok || srcFs.backend != f.backend {
		return fs.ErrorCantDirMove
	}
	srcFull := srcFs.fullPath(srcRemote)
	dstFull := f.fullPath(dstRemote)
	if srcFull == "" || dstFull == "" {
		return fs.ErrorCantDirMove
	}
	ctx = WithFreshMetadata(ctx)
	srcEntry, err := f.backend.Stat(ctx, srcFull)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return fs.ErrorDirNotFound
		}
		return err
	}
	if !srcEntry.IsDir {
		return fs.ErrorIsFile
	}
	if _, err := f.backend.Stat(ctx, dstFull); err == nil {
		return fs.ErrorDirExists
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if parent, _ := splitRemoteParentBase(dstFull); parent != "" {
		if _, err := f.backend.Mkdir(ctx, parent); err != nil {
			return err
		}
	}
	if err := MoveIfUnchanged(ctx, f.backend, srcFull, dstFull, srcEntry); err != nil {
		if errors.Is(err, ErrNotFound) {
			return fs.ErrorDirNotFound
		}
		return err
	}
	return nil
}

func (f *quarkFs) Shutdown(ctx context.Context) error {
	if f.backend != nil {
		return f.backend.Close()
	}
	return nil
}

// quarkObject methods

func (o *quarkObject) Fs() fs.Info {
	return o.fs
}

func (o *quarkObject) String() string {
	return o.remote
}

func (o *quarkObject) Remote() string {
	return o.remote
}

func (o *quarkObject) ModTime(ctx context.Context) time.Time {
	return o.entry.ModTime
}

func (o *quarkObject) Size() int64 {
	return o.entry.Size
}

func (o *quarkObject) ID() string {
	return o.entry.RemoteID
}

func (o *quarkObject) Storable() bool {
	return true
}

func (o *quarkObject) Hash(ctx context.Context, ty hash.Type) (string, error) {
	switch ty {
	case hash.MD5:
		if o.entry.HashAlgo == HashMD5 {
			return o.entry.Hash, nil
		}
		return "", nil
	case hash.SHA1:
		if o.entry.HashAlgo == HashSHA1 {
			return o.entry.Hash, nil
		}
		return "", nil
	default:
		return "", hash.ErrUnsupported
	}
}

func (o *quarkObject) SetModTime(ctx context.Context, t time.Time) error {
	return fs.ErrorCantSetModTime
}

func (o *quarkObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	var offset int64
	var limit int64 = -1

	for _, opt := range options {
		switch x := opt.(type) {
		case *fs.RangeOption:
			offset, limit = x.Decode(o.Size())
		case *fs.SeekOption:
			offset = x.Offset
		}
	}
	if offset < 0 {
		offset = 0
	}

	rc, err := o.fs.backend.Open(ctx, o.fs.fullPath(o.remote), offset)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	if limit >= 0 {
		return &limitedReadCloser{
			Reader: io.LimitReader(rc, limit),
			Closer: rc,
		}, nil
	}
	return rc, nil
}

func (o *quarkObject) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	entry, err := o.fs.backend.Put(ctx, o.fs.fullPath(o.remote), in, src.Size(), src.ModTime(ctx))
	if err != nil {
		return err
	}
	o.entry = entry
	return nil
}

func (o *quarkObject) Remove(ctx context.Context) error {
	err := DeleteIfUnchanged(WithFreshMetadata(ctx), o.fs.backend, o.fs.fullPath(o.remote), o.entry)
	if errors.Is(err, ErrNotFound) {
		return fs.ErrorObjectNotFound
	}
	return err
}

type limitedReadCloser struct {
	io.Reader
	io.Closer
}
