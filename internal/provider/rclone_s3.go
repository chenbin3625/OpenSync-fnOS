// Copyright 2026 opensync Contributors
// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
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

// S3Options carries all settings required to construct a pure-Go S3-compatible backend.
type S3Options struct {
	Provider             string
	Endpoint             string
	Region               string
	Bucket               string
	AccessKeyID          string
	SecretAccessKey      string
	SessionToken         string
	UserAgentSuffix      string
	ForcePathStyle       *bool // nil = auto-detect (MinIO / localhost / IP / custom non-AWS default smartly)
	ACL                  string
	StorageClass         string
	ServerSideEncryption string
	ChunkSize            int64 // default 8 MiB, min 5 MiB
	UploadConcurrency    int   // default 3
	DirectoryMarkers     bool
	HTTPClient           *http.Client
	ProxyURL             string
	InsecureSkipVerify   bool
	DisableHTTP2         bool
	ListVersion          string
	ETagMD5Mode          string
	RateLimitQPS         float64
	Pacer                *AdaptivePacer
}

// S3Opener constructs an S3-compatible Backend from S3Options.
// Registered via RegisterS3Opener to keep internal/provider decoupled from
// internal/provider/s3 without circular imports.
type S3Opener func(ctx context.Context, opts S3Options) (Backend, error)

var (
	s3OpenerMu sync.RWMutex
	s3OpenerFn S3Opener
)

// RegisterS3Opener registers the global S3 backend constructor used by
// both Factory.Open and the registered rclone "s3" fs.Fs backend.
func RegisterS3Opener(opener S3Opener) {
	s3OpenerMu.Lock()
	s3OpenerFn = opener
	s3OpenerMu.Unlock()
}

// GetS3Opener returns the currently registered global S3Opener, or nil if unset.
func GetS3Opener() S3Opener {
	s3OpenerMu.RLock()
	fn := s3OpenerFn
	s3OpenerMu.RUnlock()
	return fn
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:        "s3",
		Description: "S3-compatible object storage (opensync pure-Go backend)",
		NewFs:       newS3Fs,
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{
				Name: "provider",
				Help: "S3 provider flavor (AWS, Minio, Cloudflare, Alibaba, TencentCOS, Backblaze, Other, etc.).",
			},
			{
				Name: "endpoint",
				Help: "S3 API endpoint URL or host (leave blank for standard AWS S3 region endpoint).",
			},
			{
				Name: "region",
				Help: "S3 signing region (defaults to us-east-1).",
			},
			{
				Name: "bucket",
				Help: "Target S3 bucket name.",
			},
			{
				Name: "access_key_id",
				Help: "S3 Access Key ID.",
			},
			{
				Name:      "secret_access_key",
				Help:      "S3 Secret Access Key.",
				Sensitive: true,
			},
			{
				Name:      "session_token",
				Help:      "Optional STS temporary Session Token.",
				Sensitive: true,
				Advanced:  true,
			},
			{
				Name:     "force_path_style",
				Help:     "Force path-style requests (true/false); leave blank for smart auto-detection.",
				Advanced: true,
			},
			{
				Name:     "acl",
				Help:     "Canned ACL applied to uploaded objects (e.g. private, public-read).",
				Advanced: true,
			},
			{
				Name:     "storage_class",
				Help:     "Storage class applied to uploaded objects (e.g. STANDARD, STANDARD_IA).",
				Advanced: true,
			},
			{
				Name:     "server_side_encryption",
				Help:     "Server-side encryption algorithm (e.g. AES256, aws:kms).",
				Advanced: true,
			},
			{
				Name:     "chunk_size",
				Help:     "Multipart upload chunk size in bytes or size suffix (default 8MiB, min 5MiB).",
				Advanced: true,
			},
			{
				Name:     "upload_concurrency",
				Help:     "Number of concurrent multipart upload parts per file (default 3).",
				Advanced: true,
			},
			{
				Name:     "directory_markers",
				Help:     "Create 0-byte trailing-slash directory marker objects on Mkdir when true.",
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
				Name:     "rate_limit_qps",
				Help:     "API rate limit in requests per second.",
				Advanced: true,
			},
			{
				Name:     "disable_http2",
				Help:     "Disable HTTP/2 and use HTTP/1.1 for S3 requests.",
				Advanced: true,
			},
			{
				Name:     "user_agent_suffix",
				Help:     "Optional label appended to the OpenSync S3 User-Agent.",
				Advanced: true,
			},
			{
				Name:     "list_version",
				Help:     "S3 list API version: 1, 2, or auto.",
				Advanced: true,
			},
			{
				Name:     "etag_md5",
				Help:     "ETag MD5 verification mode: auto, always, or never.",
				Advanced: true,
			},
		},
	})
}

type s3Fs struct {
	name     string
	root     string
	backend  Backend
	features *fs.Features
}

type s3Object struct {
	fs     *s3Fs
	remote string
	entry  RemoteEntry
}

var (
	_ fs.Fs          = (*s3Fs)(nil)
	_ fs.Mover       = (*s3Fs)(nil)
	_ fs.DirMover    = (*s3Fs)(nil)
	_ fs.PutStreamer = (*s3Fs)(nil)
	_ fs.Shutdowner  = (*s3Fs)(nil)
	_ fs.Object      = (*s3Object)(nil)
)

func newS3Fs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener := openers.s3
	if opener == nil {
		opener = GetS3Opener()
	}
	if opener == nil {
		return nil, errors.New("s3 backend opener is not registered: call provider.RegisterS3Opener first")
	}

	providerName, _ := m.Get("provider")
	endpoint, _ := m.Get("endpoint")
	region, _ := m.Get("region")
	bucket, _ := m.Get("bucket")
	accessKeyID, _ := m.Get("access_key_id")
	secretAccessKey, _ := m.Get("secret_access_key")
	sessionToken, _ := m.Get("session_token")
	userAgentSuffix, _ := m.Get("user_agent_suffix")
	forcePathStyleStr, _ := m.Get("force_path_style")
	acl, _ := m.Get("acl")
	storageClass, _ := m.Get("storage_class")
	sse, _ := m.Get("server_side_encryption")
	chunkSizeStr, _ := m.Get("chunk_size")
	concStr, _ := m.Get("upload_concurrency")
	dirMarkersStr, _ := m.Get("directory_markers")
	proxyURL, _ := m.Get("proxy_url")
	insecureStr, _ := m.Get("insecure_skip_verify")
	qpsStr, _ := m.Get("rate_limit_qps")
	disableHTTP2Str, _ := m.Get("disable_http2")
	listVersion, _ := m.Get("list_version")
	etagMD5Mode, _ := m.Get("etag_md5")

	ci := fs.GetConfig(ctx)
	if strings.TrimSpace(proxyURL) == "" && ci != nil && ci.HTTPProxy != "" {
		proxyURL = ci.HTTPProxy
	}
	insecure := parseBoolFlag(insecureStr) || (ci != nil && ci.InsecureSkipVerify)

	var forcePathStyle *bool
	if rawFPS := strings.TrimSpace(forcePathStyleStr); rawFPS != "" {
		v := parseBoolFlag(rawFPS)
		forcePathStyle = &v
	}

	var chunkSize int64
	if rawChunk := strings.TrimSpace(chunkSizeStr); rawChunk != "" {
		parsed, err := parseConfiguredS3ChunkSize(rawChunk)
		if err != nil {
			return nil, err
		}
		chunkSize = parsed
	}

	var uploadConc int
	if rawConc := strings.TrimSpace(concStr); rawConc != "" {
		if parsed, err := strconv.Atoi(rawConc); err == nil && parsed > 0 {
			uploadConc = parsed
		}
	}

	var qps float64
	if rawQPS := strings.TrimSpace(qpsStr); rawQPS != "" {
		if parsed, err := strconv.ParseFloat(rawQPS, 64); err == nil && parsed > 0 {
			qps = parsed
		}
	}

	normRoot := normalizeRemotePath(root)
	bucket = strings.TrimSpace(bucket)
	if bucket == "" && normRoot != "" {
		b, rest, _ := strings.Cut(normRoot, "/")
		bucket = b
		normRoot = rest
	}

	disableHTTP2 := parseBoolFlag(disableHTTP2Str)
	httpClient, err := NewHTTPClientWithOptions(HTTPClientOptions{
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecure,
		DisableHTTP2:       disableHTTP2,
	})
	if err != nil {
		return nil, fmt.Errorf("configure s3 http client: %w", err)
	}

	dirMarkers := parseBoolFlag(dirMarkersStr)

	opts := S3Options{
		Provider:             strings.TrimSpace(providerName),
		Endpoint:             strings.TrimSpace(endpoint),
		Region:               strings.TrimSpace(region),
		Bucket:               bucket,
		AccessKeyID:          strings.TrimSpace(accessKeyID),
		SecretAccessKey:      secretAccessKey,
		SessionToken:         strings.TrimSpace(sessionToken),
		UserAgentSuffix:      userAgentSuffix,
		ForcePathStyle:       forcePathStyle,
		ACL:                  strings.TrimSpace(acl),
		StorageClass:         strings.TrimSpace(storageClass),
		ServerSideEncryption: strings.TrimSpace(sse),
		ChunkSize:            chunkSize,
		UploadConcurrency:    uploadConc,
		DirectoryMarkers:     dirMarkers,
		HTTPClient:           httpClient,
		ProxyURL:             proxyURL,
		InsecureSkipVerify:   insecure,
		DisableHTTP2:         disableHTTP2,
		ListVersion:          strings.TrimSpace(listVersion),
		ETagMD5Mode:          canonicalS3ETagMD5Mode(etagMD5Mode),
		RateLimitQPS:         qps,
		Pacer:                openers.pacer,
	}

	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("open s3 backend: %w", err)
	}

	sf := &s3Fs{
		name:    name,
		root:    normRoot,
		backend: backend,
	}
	sf.features = (&fs.Features{
		CanHaveEmptyDirectories: dirMarkers,
	}).Fill(ctx, sf)

	// Per rclone contract (used by crypt.NewFs when probing a path), if root points to an
	// existing file, move root to its parent directory and return fs.ErrorIsFile.
	if normRoot != "" {
		entry, statErr := backend.Stat(ctx, normRoot)
		if statErr == nil && !entry.IsDir {
			parent, _ := splitRemoteParentBase(normRoot)
			sf.root = parent
			return sf, fs.ErrorIsFile
		}
	}

	return sf, nil
}

func parseS3ByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, nil
	}

	upper := strings.ToUpper(s)
	type suffixScale struct {
		suffix string
		mult   int64
	}
	scales := []suffixScale{
		{"GIB", 1 << 30},
		{"MIB", 1 << 20},
		{"KIB", 1 << 10},
		{"GB", 1 << 30},
		{"MB", 1 << 20},
		{"KB", 1 << 10},
		{"GI", 1 << 30},
		{"MI", 1 << 20},
		{"KI", 1 << 10},
		{"G", 1 << 30},
		{"M", 1 << 20},
		{"K", 1 << 10},
		{"B", 1},
	}
	for _, sc := range scales {
		if strings.HasSuffix(upper, sc.suffix) {
			numPart := strings.TrimSpace(upper[:len(upper)-len(sc.suffix)])
			if n, err := strconv.ParseInt(numPart, 10, 64); err == nil {
				if n < 0 || n > int64(^uint64(0)>>1)/sc.mult {
					return 0, fmt.Errorf("byte size %q overflows int64", raw)
				}
				return n * sc.mult, nil
			}
			if f, err := strconv.ParseFloat(numPart, 64); err == nil {
				value := f * float64(sc.mult)
				if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > float64(int64(^uint64(0)>>1)) {
					return 0, fmt.Errorf("byte size %q overflows int64", raw)
				}
				return int64(value), nil
			}
			return 0, fmt.Errorf("invalid byte size %q", raw)
		}
	}
	return 0, fmt.Errorf("invalid byte size %q", raw)
}

const (
	minS3ChunkSize = 5 << 20
	maxS3ChunkSize = 5 << 30
)

func parseConfiguredS3ChunkSize(raw string) (int64, error) {
	parsed, err := parseS3ByteSize(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid S3 chunk_size %q: %w", raw, err)
	}
	if parsed < minS3ChunkSize || parsed > maxS3ChunkSize {
		return 0, fmt.Errorf("S3 chunk_size must be between %d and %d bytes", minS3ChunkSize, maxS3ChunkSize)
	}
	return parsed, nil
}

func (f *s3Fs) Name() string {
	return f.name
}

func (f *s3Fs) Root() string {
	return f.root
}

func (f *s3Fs) String() string {
	return fmt.Sprintf("s3:%s", f.root)
}

func (f *s3Fs) Precision() time.Duration {
	return fs.ModTimeNotSupported
}

func (f *s3Fs) Hashes() hash.Set {
	if f.backend == nil || !f.backend.Capabilities().HasContentHash() {
		return hash.NewHashSet()
	}
	return hash.NewHashSet(hash.MD5)
}

func (f *s3Fs) Features() *fs.Features {
	return f.features
}

func (f *s3Fs) fullPath(rel string) string {
	norm := normalizeRemotePath(rel)
	if f.root == "" {
		return norm
	}
	if norm == "" {
		return f.root
	}
	return f.root + "/" + norm
}

func (f *s3Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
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
			out = append(out, fs.NewDir(rel, e.ModTime))
		} else {
			out = append(out, &s3Object{
				fs:     f,
				remote: rel,
				entry:  e,
			})
		}
	}
	return out, nil
}

func (f *s3Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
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
	return &s3Object{
		fs:     f,
		remote: rel,
		entry:  entry,
	}, nil
}

func (f *s3Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	rel := normalizeRemotePath(src.Remote())
	if rel == "" {
		return nil, errors.New("s3 put requires non-empty remote path")
	}
	entry, err := f.backend.Put(ctx, f.fullPath(rel), in, src.Size(), src.ModTime(ctx))
	if err != nil {
		return nil, err
	}
	return &s3Object{
		fs:     f,
		remote: rel,
		entry:  entry,
	}, nil
}

func (f *s3Fs) PutStream(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.Put(ctx, in, src, options...)
}

func (f *s3Fs) Mkdir(ctx context.Context, dir string) error {
	target := f.fullPath(dir)
	if target == "" {
		return nil
	}
	_, err := f.backend.Mkdir(ctx, target)
	return err
}

func (f *s3Fs) Rmdir(ctx context.Context, dir string) error {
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

func (f *s3Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*s3Object)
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
	return &s3Object{
		fs:     f,
		remote: dstRel,
		entry:  updated,
	}, nil
}

func (f *s3Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*s3Fs)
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

func (f *s3Fs) Shutdown(ctx context.Context) error {
	if f.backend != nil {
		return f.backend.Close()
	}
	return nil
}

// s3Object methods

func (o *s3Object) Fs() fs.Info {
	return o.fs
}

func (o *s3Object) String() string {
	return o.remote
}

func (o *s3Object) Remote() string {
	return o.remote
}

func (o *s3Object) ModTime(ctx context.Context) time.Time {
	return o.entry.ModTime
}

func (o *s3Object) Size() int64 {
	return o.entry.Size
}

func (o *s3Object) Storable() bool {
	return true
}

func (o *s3Object) ETag() string {
	return o.entry.ETag
}

func (o *s3Object) Hash(ctx context.Context, ty hash.Type) (string, error) {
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

func (o *s3Object) SetModTime(ctx context.Context, t time.Time) error {
	return fs.ErrorCantSetModTime
}

func (o *s3Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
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

func (o *s3Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	entry, err := o.fs.backend.Put(ctx, o.fs.fullPath(o.remote), in, src.Size(), src.ModTime(ctx))
	if err != nil {
		return err
	}
	o.entry = entry
	return nil
}

func (o *s3Object) Remove(ctx context.Context) error {
	err := DeleteIfUnchanged(WithFreshMetadata(ctx), o.fs.backend, o.fs.fullPath(o.remote), o.entry)
	if errors.Is(err, ErrNotFound) {
		return fs.ErrorObjectNotFound
	}
	return err
}
