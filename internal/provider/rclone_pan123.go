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

// Pan123Options carries all settings required to construct a dual-protocol 123Pan backend.
type Pan123Options struct {
	Protocol string // "open_api" (default) or "web"

	// OpenAPI credentials
	ClientID       string
	ClientSecret   string
	AccessToken    string
	TokenExpiresAt time.Time
	UseDirectLink  bool
	DirectLinkKey  string
	DirectLinkTTL  int // minutes

	// Personal Web credentials
	Username string
	Password string
	Platform string

	// Common options
	RootFolderID       string
	UserAgent          string
	HTTPClient         *http.Client
	ProxyURL           string
	InsecureSkipVerify bool
	RateLimitQPS       float64
	Pacer              *AdaptivePacer
	UploadConcurrency  int
	OnTokenUpdate      func(accessToken string, expiresAt time.Time)

	// Optional endpoint overrides (primarily for unit tests).
	OpenAPIBaseURL string
	WebLoginURL    string
	WebAPIURL      string
	WebOrigin      string
}

// Pan123Opener constructs a 123Pan Backend from Pan123Options.
// Registered via RegisterPan123Opener to keep internal/provider decoupled from
// internal/provider/pan123 without circular imports.
type Pan123Opener func(ctx context.Context, opts Pan123Options) (Backend, error)

var (
	pan123OpenerMu sync.RWMutex
	pan123OpenerFn Pan123Opener
)

// RegisterPan123Opener registers the global 123Pan backend constructor used by
// both Factory.Open and the registered rclone "pan123" fs.Fs backend.
func RegisterPan123Opener(opener Pan123Opener) {
	pan123OpenerMu.Lock()
	pan123OpenerFn = opener
	pan123OpenerMu.Unlock()
}

// GetPan123Opener returns the currently registered global Pan123Opener, or nil if unset.
func GetPan123Opener() Pan123Opener {
	pan123OpenerMu.RLock()
	fn := pan123OpenerFn
	pan123OpenerMu.RUnlock()
	return fn
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:        "pan123",
		Description: "123Pan (opensync dual-protocol backend)",
		NewFs:       newPan123Fs,
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{
				Name: "protocol",
				Help: "123Pan protocol mode: open_api (default) or web.",
			},
			{
				Name: "client_id",
				Help: "123Pan OpenAPI Client ID.",
			},
			{
				Name:      "client_secret",
				Help:      "123Pan OpenAPI Client Secret.",
				Sensitive: true,
			},
			{
				Name:      "access_token",
				Help:      "123Pan OpenAPI or personal Web Access Token.",
				Sensitive: true,
			},
			{
				Name:     "token_expires_at",
				Help:     "RFC3339 expiration timestamp of the cached access_token.",
				Advanced: true,
			},
			{
				Name:     "use_direct_link",
				Help:     "Enable OpenAPI direct-link download endpoint when true.",
				Advanced: true,
			},
			{
				Name:      "direct_link_key",
				Help:      "Private signing key for 123Pan direct-link auth_key.",
				Sensitive: true,
				Advanced:  true,
			},
			{
				Name:     "direct_link_ttl",
				Help:     "Direct-link signed URL validity duration in minutes.",
				Advanced: true,
			},
			{
				Name: "web_user",
				Help: "123Pan personal Web login username (phone or email).",
			},
			{
				Name:     "web_username",
				Help:     "Alias for web_user (123Pan personal Web login username).",
				Advanced: true,
			},
			{
				Name:      "web_password",
				Help:      "123Pan personal Web login password.",
				Sensitive: true,
			},
			{
				Name:     "platform",
				Help:     "123Pan personal Web platform header (defaults to web).",
				Advanced: true,
			},
			{
				Name:     "root_folder_id",
				Help:     "Root folder ID on 123Pan (defaults to 0).",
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
				Name:     "upload_concurrency",
				Help:     "Number of concurrent upload slices per file.",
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
			{
				Name:     "open_api_base_url",
				Help:     "Override 123Pan OpenAPI base URL (for testing).",
				Advanced: true,
			},
			{
				Name:     "web_login_url",
				Help:     "Override 123Pan Web login base URL (for testing).",
				Advanced: true,
			},
			{
				Name:     "web_api_url",
				Help:     "Override 123Pan Web API base URL (for testing).",
				Advanced: true,
			},
			{
				Name:     "web_origin",
				Help:     "Override 123Pan Web Origin/Referer URL (for testing).",
				Advanced: true,
			},
		},
	})
}

type pan123Fs struct {
	name     string
	root     string
	backend  Backend
	features *fs.Features
}

type pan123Object struct {
	fs     *pan123Fs
	remote string
	entry  RemoteEntry
}

var (
	_ fs.Fs         = (*pan123Fs)(nil)
	_ fs.Mover      = (*pan123Fs)(nil)
	_ fs.DirMover   = (*pan123Fs)(nil)
	_ fs.Shutdowner = (*pan123Fs)(nil)
	_ fs.Object     = (*pan123Object)(nil)
	_ fs.IDer       = (*pan123Object)(nil)
)

func newPan123Fs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener := openers.pan123
	if opener == nil {
		opener = GetPan123Opener()
	}
	if opener == nil {
		return nil, errors.New("pan123 backend opener is not registered: call provider.RegisterPan123Opener first")
	}

	protocol, _ := m.Get("protocol")
	clientID, _ := m.Get("client_id")
	clientSecret, _ := m.Get("client_secret")
	accessToken, _ := m.Get("access_token")
	tokenExpStr, _ := m.Get("token_expires_at")
	useDirectLinkStr, _ := m.Get("use_direct_link")
	directLinkKey, _ := m.Get("direct_link_key")
	directLinkTTLStr, _ := m.Get("direct_link_ttl")

	username, _ := m.Get("web_user")
	if strings.TrimSpace(username) == "" {
		username, _ = m.Get("web_username")
	}
	if strings.TrimSpace(username) == "" {
		username, _ = m.Get("username")
	}
	password, _ := m.Get("web_password")
	if password == "" {
		password, _ = m.Get("password")
	}
	platform, _ := m.Get("platform")

	rootFolderID, _ := m.Get("root_folder_id")
	userAgent, _ := m.Get("user_agent")
	proxyURL, _ := m.Get("proxy_url")
	qpsStr, _ := m.Get("rate_limit_qps")
	concStr, _ := m.Get("upload_concurrency")
	insecureStr, _ := m.Get("insecure_skip_verify")

	openAPIBaseURL, _ := m.Get("open_api_base_url")
	webLoginURL, _ := m.Get("web_login_url")
	webAPIURL, _ := m.Get("web_api_url")
	webOrigin, _ := m.Get("web_origin")

	ci := fs.GetConfig(ctx)
	if strings.TrimSpace(proxyURL) == "" && ci != nil && ci.HTTPProxy != "" {
		proxyURL = ci.HTTPProxy
	}
	insecure := parseBoolFlag(insecureStr) || (ci != nil && ci.InsecureSkipVerify)

	var tokenExpiresAt time.Time
	if rawExp := strings.TrimSpace(tokenExpStr); rawExp != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, rawExp); err == nil {
			tokenExpiresAt = parsed.UTC()
		} else if parsed, err := time.Parse(time.RFC3339, rawExp); err == nil {
			tokenExpiresAt = parsed.UTC()
		}
	}

	var directLinkTTL int
	if rawTTL := strings.TrimSpace(directLinkTTLStr); rawTTL != "" {
		if parsed, err := strconv.Atoi(rawTTL); err == nil && parsed > 0 {
			directLinkTTL = parsed
		}
	}

	var qps float64
	if strings.TrimSpace(qpsStr) != "" {
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(qpsStr), 64); err == nil && parsed > 0 {
			qps = parsed
		}
	}
	if openers.pan123Pacer != nil {
		qps = openers.pan123Pacer.BaseQPS()
	}

	var uploadConc int
	if strings.TrimSpace(concStr) != "" {
		if parsed, err := strconv.Atoi(strings.TrimSpace(concStr)); err == nil && parsed > 0 {
			uploadConc = parsed
		}
	}

	httpClient, err := NewHTTPClient(proxyURL, insecure, 60*time.Second)
	if err != nil {
		return nil, fmt.Errorf("configure pan123 http client: %w", err)
	}

	opts := Pan123Options{
		Protocol:           strings.TrimSpace(protocol),
		ClientID:           strings.TrimSpace(clientID),
		ClientSecret:       strings.TrimSpace(clientSecret),
		AccessToken:        strings.TrimSpace(accessToken),
		TokenExpiresAt:     tokenExpiresAt,
		UseDirectLink:      parseBoolFlag(useDirectLinkStr),
		DirectLinkKey:      strings.TrimSpace(directLinkKey),
		DirectLinkTTL:      directLinkTTL,
		Username:           strings.TrimSpace(username),
		Password:           password,
		Platform:           strings.TrimSpace(platform),
		RootFolderID:       strings.TrimSpace(rootFolderID),
		UserAgent:          strings.TrimSpace(userAgent),
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecure,
		RateLimitQPS:       qps,
		Pacer:              openers.pan123Pacer,
		UploadConcurrency:  uploadConc,
		OpenAPIBaseURL:     strings.TrimSpace(openAPIBaseURL),
		WebLoginURL:        strings.TrimSpace(webLoginURL),
		WebAPIURL:          strings.TrimSpace(webAPIURL),
		WebOrigin:          strings.TrimSpace(webOrigin),
		OnTokenUpdate: func(tok string, exp time.Time) {
			// Persist refreshed tokens through rclone configmap -> SQLiteConfigStorage.
			m.Set("access_token", tok)
			if !exp.IsZero() {
				m.Set("token_expires_at", exp.UTC().Format(time.RFC3339))
			} else {
				m.Set("token_expires_at", "")
			}
		},
	}

	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("open pan123 backend: %w", err)
	}

	normRoot := normalizeRemotePath(root)
	pf := &pan123Fs{
		name:    name,
		root:    normRoot,
		backend: backend,
	}
	pf.features = (&fs.Features{
		CanHaveEmptyDirectories: true,
	}).Fill(ctx, pf)

	// Per rclone contract (used by crypt.NewFs when probing a path), if root points to an
	// existing file, move root to its parent directory and return fs.ErrorIsFile.
	if normRoot != "" {
		entry, statErr := backend.Stat(ctx, normRoot)
		if statErr == nil && !entry.IsDir {
			parent, _ := splitRemoteParentBase(normRoot)
			pf.root = parent
			return pf, fs.ErrorIsFile
		}
	}

	return pf, nil
}

func (f *pan123Fs) Name() string {
	return f.name
}

func (f *pan123Fs) Root() string {
	return f.root
}

func (f *pan123Fs) String() string {
	return fmt.Sprintf("pan123:%s", f.root)
}

func (f *pan123Fs) Precision() time.Duration {
	return fs.ModTimeNotSupported
}

func (f *pan123Fs) Hashes() hash.Set {
	return hash.NewHashSet(hash.MD5)
}

func (f *pan123Fs) Features() *fs.Features {
	return f.features
}

func (f *pan123Fs) fullPath(rel string) string {
	norm := normalizeRemotePath(rel)
	if f.root == "" {
		return norm
	}
	if norm == "" {
		return f.root
	}
	return f.root + "/" + norm
}

func (f *pan123Fs) stripRoot(rel string) string {
	norm := normalizeRemotePath(rel)
	if f.root == "" {
		return norm
	}
	return strings.TrimPrefix(norm, f.root+"/")
}

// BatchDeleteLimit/IfUnchanged expose the native backend's multi-ID deletion
// capability through the rclone fs wrapper.
func (f *pan123Fs) BatchDeleteLimit() int {
	if bd, ok := f.backend.(BatchDeleter); ok {
		return bd.BatchDeleteLimit()
	}
	return 0
}

func (f *pan123Fs) BatchDeleteIfUnchanged(ctx context.Context, reqs []BatchDeleteRequest) []error {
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

// BatchMoveLimit/IfUnchanged expose the native backend's multi-ID move
// capability through the rclone fs wrapper.
func (f *pan123Fs) BatchMoveLimit() int {
	if bm, ok := f.backend.(BatchMover); ok {
		return bm.BatchMoveLimit()
	}
	return 0
}

func (f *pan123Fs) BatchMoveIfUnchanged(ctx context.Context, reqs []BatchMoveRequest) []BatchMoveResult {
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

func (f *pan123Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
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
			out = append(out, &pan123Object{
				fs:     f,
				remote: rel,
				entry:  e,
			})
		}
	}
	return out, nil
}

func (f *pan123Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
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
	return &pan123Object{
		fs:     f,
		remote: rel,
		entry:  entry,
	}, nil
}

func (f *pan123Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	rel := normalizeRemotePath(src.Remote())
	if rel == "" {
		return nil, errors.New("pan123 put requires non-empty remote path")
	}
	target := f.fullPath(rel)
	entry, err := f.backend.Put(ctx, target, in, src.Size(), src.ModTime(ctx))
	if err != nil {
		return nil, err
	}
	return &pan123Object{
		fs:     f,
		remote: rel,
		entry:  entry,
	}, nil
}

func (f *pan123Fs) Mkdir(ctx context.Context, dir string) error {
	target := f.fullPath(dir)
	if target == "" {
		return nil
	}
	_, err := f.backend.Mkdir(ctx, target)
	return err
}

func (f *pan123Fs) Rmdir(ctx context.Context, dir string) error {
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
		return fs.ErrorDirNotFound
	}
	entries, err := f.backend.List(ctx, target)
	if err != nil {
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

func (f *pan123Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*pan123Object)
	if !ok || srcObj.fs.backend != f.backend {
		return nil, fs.ErrorCantMove
	}
	dstRel := normalizeRemotePath(remote)
	if dstRel == "" {
		return nil, fs.ErrorCantMove
	}
	srcFull := srcObj.fs.fullPath(srcObj.remote)
	dstFull := f.fullPath(dstRel)
	if err := MoveIfUnchanged(WithFreshMetadata(ctx), f.backend, srcFull, dstFull, srcObj.entry); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	updated := srcObj.entry
	updated.RelPath = dstFull
	updated.Name = path.Base(dstRel)
	return &pan123Object{
		fs:     f,
		remote: dstRel,
		entry:  updated,
	}, nil
}

func (f *pan123Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*pan123Fs)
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
	if err := MoveIfUnchanged(ctx, f.backend, srcFull, dstFull, srcEntry); err != nil {
		if errors.Is(err, ErrNotFound) {
			return fs.ErrorDirNotFound
		}
		return err
	}
	return nil
}

func (f *pan123Fs) Shutdown(ctx context.Context) error {
	if f.backend != nil {
		return f.backend.Close()
	}
	return nil
}

// pan123Object methods

func (o *pan123Object) Fs() fs.Info {
	return o.fs
}

func (o *pan123Object) String() string {
	return o.remote
}

func (o *pan123Object) Remote() string {
	return o.remote
}

func (o *pan123Object) ModTime(ctx context.Context) time.Time {
	return o.entry.ModTime
}

func (o *pan123Object) Size() int64 {
	return o.entry.Size
}

func (o *pan123Object) ID() string {
	return o.entry.RemoteID
}

func (o *pan123Object) Storable() bool {
	return true
}

func (o *pan123Object) Hash(ctx context.Context, ty hash.Type) (string, error) {
	switch ty {
	case hash.MD5:
		if o.entry.HashAlgo == HashMD5 {
			return o.entry.Hash, nil
		}
		return "", nil
	default:
		return "", hash.ErrUnsupported
	}
}

func (o *pan123Object) SetModTime(ctx context.Context, t time.Time) error {
	return fs.ErrorCantSetModTime
}

func (o *pan123Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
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

func (o *pan123Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	entry, err := o.fs.backend.Put(ctx, o.fs.fullPath(o.remote), in, src.Size(), src.ModTime(ctx))
	if err != nil {
		return err
	}
	o.entry = entry
	return nil
}

func (o *pan123Object) Remove(ctx context.Context) error {
	err := DeleteIfUnchanged(WithFreshMetadata(ctx), o.fs.backend, o.fs.fullPath(o.remote), o.entry)
	if errors.Is(err, ErrNotFound) {
		return fs.ErrorObjectNotFound
	}
	return err
}
