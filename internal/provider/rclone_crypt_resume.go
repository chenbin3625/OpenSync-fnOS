package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/bits"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/crypt"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
)

const (
	// cryptSpoolMetaVersion guards the on-disk spool metadata format. Version 2
	// binds the spool to a SHA-256 of the plaintext it encrypts; version 1
	// spools carry no content digest and are rebuilt.
	cryptSpoolMetaVersion = 2
	// cryptSpoolProbeName is encrypted with the configured name key and stored
	// in the spool metadata. If any crypt setting changes the probe changes and
	// a stale spool is discarded instead of being uploaded with the wrong key.
	cryptSpoolProbeName = "__opensync_crypt_spool_probe__"
)

// cryptUploadSpoolMinSize is the threshold below which a full streaming crypt
// upload is cheaper than materialising a local ciphertext spool. It is a
// variable so tests can exercise the resume path with small fixtures.
var cryptUploadSpoolMinSize int64 = 8 << 20

// CryptResumableUploader is optionally implemented by backends that can resume
// a client-side encrypted upload across process restarts.
//
// The backend must persist a complete ciphertext representation ("spool") of
// the plaintext source locally and upload the spool through its underlying
// native multipart uploader, which is the only layer that knows how to resume
// completed parts.
type CryptResumableUploader interface {
	// CryptUploadResumeSupported reports whether this backend is configured for
	// crypt upload resume and its native driver can persist multipart sessions.
	CryptUploadResumeSupported() bool
	// PutCryptResumable uploads the plaintext reader to remotePath. spoolPath
	// and statePath are deterministic per task and relative path; the caller
	// preserves them across process restarts and removes them after success or
	// a non-retryable failure.
	PutCryptResumable(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time, spoolPath, statePath string) (RemoteEntry, error)
}

// LogicalFileInfo describes a remote object in the caller-visible plaintext
// namespace, i.e. after client-side crypt/compression transforms are undone.
type LogicalFileInfo struct {
	Size     int64    `json:"size"`
	HashAlgo HashAlgo `json:"hash_algo,omitempty"`
	Hash     string   `json:"hash,omitempty"`
}

// LogicalStatter is optionally implemented by backends that expose a
// transformed remote namespace (client-side crypt/compression). RemoteEntry
// sizes and hashes for those backends describe the stored representation, so
// download resume and verification need the logical (plaintext) view.
type LogicalStatter interface {
	// LogicalInfo returns the plaintext size and, when the transformation
	// preserves a content hash, the plaintext hash. rawSize is the stored size
	// from the remote snapshot and lets crypt-only backends derive the
	// plaintext size without an extra remote call.
	LogicalInfo(ctx context.Context, remotePath string, rawSize int64) (LogicalFileInfo, error)
}

// EnableCryptSpoolUpload attaches the crypt cipher and the raw (unwrapped)
// rclone filesystem used to upload locally encrypted spools.
func (b *RcloneBackend) EnableCryptSpoolUpload(cipher *crypt.Cipher, rawFS fs.Fs) {
	if b == nil || cipher == nil || rawFS == nil {
		return
	}
	b.cryptCipher = cipher
	b.rawFS = rawFS
}

// CryptUploadResumeSupported reports whether crypt upload resume is available.
// It requires the crypt wrapper (without a compression wrapper), the cipher and
// raw fs plumbing, and a native driver that persists multipart sessions across
// restarts.
func (b *RcloneBackend) CryptUploadResumeSupported() bool {
	return b != nil &&
		b.cryptEnabled &&
		!b.compressionEnabled &&
		b.cryptCipher != nil &&
		b.rawFS != nil &&
		driverSupportsCrossRestartUploadResume(b.driver)
}

// driverSupportsCrossRestartUploadResume lists drivers whose native backends
// persist multipart upload sessions (and therefore can resume a seekable
// ciphertext stream across process restarts).
func driverSupportsCrossRestartUploadResume(d DriverType) bool {
	switch d {
	case DriverS3, DriverQuark, DriverUC, DriverPan123, DriverPikPak, DriverHuaweiDrive,
		DriverCloud139, DriverAliyunDrive, DriverBaiduPan:
		return true
	default:
		return false
	}
}

// PutCryptResumable uploads plaintext to a crypt-enabled remote by first
// materialising the rclone crypt ciphertext into a local spool, then handing
// that seekable spool to the raw backend together with the native resume state
// path. Reusing the same nonce/header across restarts is what makes native part
// resume safe: the ciphertext prefix never changes.
func (b *RcloneBackend) PutCryptResumable(
	ctx context.Context,
	remotePath string,
	r io.Reader,
	size int64,
	modTime time.Time,
	spoolPath, statePath string,
) (RemoteEntry, error) {
	if !b.CryptUploadResumeSupported() || strings.TrimSpace(spoolPath) == "" {
		return b.Put(ctx, remotePath, r, size, modTime)
	}
	if size < cryptUploadSpoolMinSize {
		// Small files gain nothing from a spool; drop any leftover artefacts
		// from an earlier larger attempt and stream normally.
		RemoveCryptSpool(spoolPath)
		return b.Put(ctx, remotePath, r, size, modTime)
	}
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}

	probe := b.cryptCipher.EncryptFileName(cryptSpoolProbeName)
	if err := b.ensureCryptSpool(ctx, spoolPath, strings.TrimSpace(statePath), r, size, modTime, probe); err != nil {
		return RemoteEntry{}, err
	}

	spool, err := os.Open(spoolPath)
	if err != nil {
		return RemoteEntry{}, fmt.Errorf("open crypt upload spool: %w", err)
	}
	defer spool.Close()
	spoolInfo, err := spool.Stat()
	if err != nil {
		return RemoteEntry{}, fmt.Errorf("stat crypt upload spool: %w", err)
	}
	cipherSize := spoolInfo.Size()
	if want := b.cryptCipher.EncryptedSize(size); cipherSize != want {
		RemoveCryptSpool(spoolPath)
		return RemoteEntry{}, fmt.Errorf("crypt upload spool size %d does not match expected %d", cipherSize, want)
	}

	if err := b.waitPacer(ctx); err != nil {
		return RemoteEntry{}, err
	}
	rctx := b.withConfig(ctx)
	uploadCtx := WithUploadResumePath(rctx, strings.TrimSpace(statePath))

	encPath := b.cryptCipher.EncryptFileName(normalizeRemotePath(remotePath))
	srcInfo := object.NewStaticObjectInfo(encPath, modTime, cipherSize, true, nil, b.rawFS)
	wrapped := newCryptSpoolReader(rctx, spool, r, size, cipherSize)

	obj, err := b.rawFS.Put(uploadCtx, wrapped, srcInfo)
	if err != nil {
		classified := ClassifyError(err)
		b.recordPacerOutcome(classified)
		return RemoteEntry{}, classified
	}
	b.recordPacerOutcome(nil)

	rel := normalizeRemotePath(remotePath)
	if obj == nil {
		return RemoteEntry{
			Name:    path.Base(rel),
			RelPath: rel,
			IsDir:   false,
			Size:    cipherSize,
			ModTime: modTime,
		}, nil
	}
	entry := b.objectToRemoteEntry(rctx, obj)
	// The wrapped rclone object reports the encrypted path; callers expect the
	// plaintext path in the crypt namespace.
	entry.Name = path.Base(rel)
	entry.RelPath = rel
	return entry, nil
}

// ensureCryptSpool creates (or reuses) the ciphertext spool for src.
//
// A spool is reused only when its metadata matches, the current cipher can
// decrypt it, and the source still hashes to the plaintext digest recorded when
// the spool was built. Size and mtime alone cannot prove the content is
// unchanged. Whenever the spool is rebuilt the native multipart resume state is
// removed too: a new spool carries a new nonce, so parts committed from the old
// ciphertext must never be combined with it.
func (b *RcloneBackend) ensureCryptSpool(ctx context.Context, spoolPath, statePath string, r io.Reader, size int64, modTime time.Time, probe string) error {
	open := cryptPlainOpener(r, size)
	reusable, err := b.cryptSpoolReusable(ctx, spoolPath, open, size, modTime, probe)
	if err != nil {
		return err
	}
	if reusable {
		return nil
	}
	RemoveCryptSpool(spoolPath)
	if statePath != "" {
		if err := os.Remove(statePath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("discard stale upload resume state: %w", err)
		}
	}
	if open == nil {
		// A non-replayable source is never reused (the check above does
		// not read it), so it can be encrypted straight from the reader.
		open = func() (io.Reader, error) { return io.LimitReader(r, size), nil }
	}
	dir := filepath.Dir(spoolPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create crypt upload spool dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(spoolPath)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create crypt upload spool: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	src, err := open()
	if err != nil {
		cleanup()
		return err
	}
	// Hash the exact plaintext bytes fed to the cipher so the digest always
	// describes this spool, even if the source changes during encryption.
	plainHash := sha256.New()
	plain := io.TeeReader(&ctxReader{ctx: ctx, r: src}, plainHash)

	encrypted, err := b.cryptCipher.EncryptData(plain)
	if err != nil {
		cleanup()
		return fmt.Errorf("encrypt upload spool: %w", err)
	}
	wantCipherSize := b.cryptCipher.EncryptedSize(size)
	var dst io.Writer = tmp
	if wrap, ok := ctx.Value(cryptSpoolWriterKey{}).(CryptSpoolWriter); ok {
		writer, release, err := wrap(dir, tmp, wantCipherSize)
		if err != nil {
			cleanup()
			return err
		}
		defer release()
		dst = writer
	}
	written, err := io.Copy(dst, encrypted)
	if err != nil {
		cleanup()
		return fmt.Errorf("write crypt upload spool: %w", err)
	}
	if written != wantCipherSize {
		cleanup()
		return fmt.Errorf("encrypted %d bytes, expected %d", written, wantCipherSize)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync crypt upload spool: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close crypt upload spool: %w", err)
	}
	if err := os.Rename(tmpPath, spoolPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("publish crypt upload spool: %w", err)
	}
	meta := cryptSpoolMeta{
		Version:    cryptSpoolMetaVersion,
		Size:       size,
		ModTimeNs:  modTime.UnixNano(),
		CipherSize: wantCipherSize,
		Probe:      probe,
		PlainSHA:   hex.EncodeToString(plainHash.Sum(nil)),
	}
	if err := writeCryptSpoolMeta(spoolPath, meta); err != nil {
		RemoveCryptSpool(spoolPath)
		return err
	}
	return nil
}

type cryptSpoolMeta struct {
	Version    int    `json:"version"`
	Size       int64  `json:"size"`
	ModTimeNs  int64  `json:"mod_time_ns"`
	CipherSize int64  `json:"cipher_size"`
	Probe      string `json:"probe"`
	// PlainSHA is the hex SHA-256 of the plaintext encrypted into the spool.
	PlainSHA string `json:"plain_sha256"`
}

func cryptSpoolMetaPath(spoolPath string) string { return spoolPath + ".json" }

// cryptPlainOpener returns a function that yields the plaintext source from
// its first byte each time it is called, or nil when the reader cannot be
// replayed. A ReaderAt view of the engine's upload source is preferred so local
// hashing and encryption never consume bandwidth tokens or skew progress.
func cryptPlainOpener(r io.Reader, size int64) func() (io.Reader, error) {
	if src, ok := r.(UploadSource); ok {
		if ra := src.UnthrottledReaderAt(); ra != nil {
			return func() (io.Reader, error) { return io.NewSectionReader(ra, 0, size), nil }
		}
	}
	if seeker, ok := r.(io.ReadSeeker); ok {
		start, err := seeker.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil
		}
		return func() (io.Reader, error) {
			if _, err := seeker.Seek(start, io.SeekStart); err != nil {
				return nil, fmt.Errorf("rewind upload source: %w", err)
			}
			return io.LimitReader(seeker, size), nil
		}
	}
	return nil
}

// cryptSpoolReusable reports whether the spool at spoolPath still encrypts the
// current source with the current cipher. Cheap metadata checks run first;
// the source is re-hashed only when everything else matches. A read error on
// the source is returned so the caller does not silently re-encrypt from a
// broken reader.
func (b *RcloneBackend) cryptSpoolReusable(ctx context.Context, spoolPath string, open func() (io.Reader, error), size int64, modTime time.Time, probe string) (bool, error) {
	if open == nil {
		return false, nil
	}
	data, err := os.ReadFile(cryptSpoolMetaPath(spoolPath))
	if err != nil {
		return false, nil
	}
	var meta cryptSpoolMeta
	if json.Unmarshal(data, &meta) != nil {
		return false, nil
	}
	if meta.Version != cryptSpoolMetaVersion ||
		meta.Size != size ||
		meta.ModTimeNs != modTime.UnixNano() ||
		meta.Probe != probe ||
		len(meta.PlainSHA) != sha256.Size*2 {
		return false, nil
	}
	info, err := os.Stat(spoolPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() != meta.CipherSize || meta.CipherSize <= 0 {
		return false, nil
	}
	if !b.cryptSpoolDecryptsWithCurrentKey(spoolPath, size) {
		return false, nil
	}
	src, err := open()
	if err != nil {
		return false, err
	}
	h := sha256.New()
	n, err := io.Copy(h, &ctxReader{ctx: ctx, r: src})
	if err != nil {
		return false, fmt.Errorf("verify crypt upload source: %w", err)
	}
	return n == size && hex.EncodeToString(h.Sum(nil)) == meta.PlainSHA, nil
}

// cryptSpoolDecryptsWithCurrentKey checks the rclone crypt header and
// authenticates the first data block with the configured data key. The name
// probe alone does not cover the data key: with filename_encryption=off it is
// the same for every password.
func (b *RcloneBackend) cryptSpoolDecryptsWithCurrentKey(spoolPath string, size int64) bool {
	f, err := os.Open(spoolPath)
	if err != nil {
		return false
	}
	defer f.Close()
	header := make([]byte, len(cryptFileMagic))
	if _, err := io.ReadFull(f, header); err != nil || !bytes.Equal(header, []byte(cryptFileMagic)) {
		return false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false
	}
	dec, err := b.cryptCipher.DecryptData(f)
	if err != nil {
		return false
	}
	const cryptBlockSize = 64 * 1024
	_, err = io.CopyN(io.Discard, dec, min(size, cryptBlockSize))
	return err == nil
}

// cryptFileMagic mirrors the rclone crypt file header magic. It is used only
// as a cheap local sanity check before reusing a spool.
const cryptFileMagic = "RCLONE\x00\x00"

func writeCryptSpoolMeta(spoolPath string, meta cryptSpoolMeta) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	metaPath := cryptSpoolMetaPath(spoolPath)
	tmp, err := os.CreateTemp(filepath.Dir(metaPath), filepath.Base(metaPath)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create crypt spool metadata: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write crypt spool metadata: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close crypt spool metadata: %w", err)
	}
	if err := os.Rename(tmpPath, metaPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("publish crypt spool metadata: %w", err)
	}
	return nil
}

// RemoveCryptSpool removes an encrypted upload spool and its metadata. It is
// safe to call with an empty path or when the files are already gone.
func RemoveCryptSpool(spoolPath string) {
	if spoolPath == "" {
		return
	}
	_ = os.Remove(spoolPath)
	_ = os.Remove(cryptSpoolMetaPath(spoolPath))
}

// cryptSpoolReader presents the persisted ciphertext spool to the native
// uploader while applying task bandwidth limits and progress reporting to the
// bytes that are actually sent. UnthrottledReaderAt stays available for
// provider-side pre-upload hashing at disk speed.
type cryptSpoolReader struct {
	ctx        context.Context
	f          *os.File
	source     UploadSource
	plainSize  int64
	cipherSize int64

	mu       sync.Mutex
	reported int64
}

var (
	_ io.ReadSeeker = (*cryptSpoolReader)(nil)
	_ io.ReaderAt   = (*cryptSpoolReader)(nil)
	_ UploadSource  = (*cryptSpoolReader)(nil)
)

func newCryptSpoolReader(ctx context.Context, f *os.File, src io.Reader, plainSize, cipherSize int64) *cryptSpoolReader {
	r := &cryptSpoolReader{ctx: ctx, f: f, plainSize: plainSize, cipherSize: cipherSize}
	if up, ok := src.(UploadSource); ok {
		r.source = up
	}
	return r
}

func (r *cryptSpoolReader) Read(p []byte) (int, error) {
	n, err := r.f.Read(p)
	if n > 0 && r.source != nil {
		if terr := r.source.ThrottleBytes(r.ctx, n); terr != nil {
			return n, terr
		}
		pos, _ := r.f.Seek(0, io.SeekCurrent)
		r.reportUpTo(r.progressAt(pos))
	}
	return n, err
}

func (r *cryptSpoolReader) progressAt(cipherPos int64) int64 {
	if r.plainSize <= 0 || r.cipherSize <= 0 {
		return 0
	}
	if cipherPos < 0 {
		cipherPos = 0
	}
	if cipherPos >= r.cipherSize {
		return r.plainSize
	}
	// cipherPos*plainSize overflows int64 for multi-GiB files, so compute
	// the exact quotient from the 128-bit product. hi < cipherSize because
	// cipherPos < cipherSize and plainSize <= cipherSize, so Div64 cannot
	// overflow and the result is monotonic in cipherPos.
	hi, lo := bits.Mul64(uint64(cipherPos), uint64(r.plainSize))
	if hi >= uint64(r.cipherSize) {
		return r.plainSize
	}
	q, _ := bits.Div64(hi, lo, uint64(r.cipherSize))
	return min(int64(q), r.plainSize)
}

func (r *cryptSpoolReader) reportUpTo(plainPos int64) {
	if r.source == nil {
		return
	}
	r.mu.Lock()
	if plainPos <= r.reported {
		r.mu.Unlock()
		return
	}
	delta := plainPos - r.reported
	r.reported = plainPos
	r.mu.Unlock()
	r.source.ReportProgress(delta)
}

func (r *cryptSpoolReader) Seek(offset int64, whence int) (int64, error) {
	return r.f.Seek(offset, whence)
}

// ReadAt is used by uploaders that transfer multipart chunks concurrently. It
// applies the same bandwidth limiting and progress accounting as Read so those
// paths cannot bypass the task limits; UnthrottledReaderAt is reserved for
// provider-side pre-upload hashing.
func (r *cryptSpoolReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.f.ReadAt(p, off)
	if n > 0 && r.source != nil {
		if terr := r.source.ThrottleBytes(r.ctx, n); terr != nil {
			return n, terr
		}
		r.reportUpTo(r.progressAt(off + int64(n)))
	}
	return n, err
}

func (r *cryptSpoolReader) UnthrottledReaderAt() io.ReaderAt { return r.f }

func (r *cryptSpoolReader) ThrottleBytes(ctx context.Context, n int) error {
	if r.source == nil {
		return nil
	}
	return r.source.ThrottleBytes(ctx, n)
}

func (r *cryptSpoolReader) ReportProgress(delta int64) {
	if r.source != nil {
		r.source.ReportProgress(delta)
	}
}

// LogicalInfo implements LogicalStatter.
func (b *RcloneBackend) LogicalInfo(ctx context.Context, remotePath string, rawSize int64) (LogicalFileInfo, error) {
	if !b.cryptEnabled && !b.compressionEnabled {
		return LogicalFileInfo{Size: rawSize}, nil
	}
	// Crypt alone encodes the plaintext size in the ciphertext size, so no
	// extra remote call is needed.
	if b.cryptEnabled && !b.compressionEnabled && b.cryptCipher != nil {
		size, err := b.cryptCipher.DecryptedSize(rawSize)
		if err != nil {
			return LogicalFileInfo{}, err
		}
		return LogicalFileInfo{Size: size}, nil
	}

	if err := b.waitPacer(ctx); err != nil {
		return LogicalFileInfo{}, err
	}
	rctx := b.withConfig(ctx)
	rel := normalizeRemotePath(remotePath)
	var obj fs.Object
	err := b.retryTransientAuth(ctx, func() error {
		var objErr error
		obj, objErr = b.rfs.NewObject(rctx, rel)
		return objErr
	})
	if err != nil {
		classified := ClassifyError(err)
		b.recordPacerOutcome(classified)
		return LogicalFileInfo{}, classified
	}
	b.recordPacerOutcome(nil)

	info := LogicalFileInfo{Size: obj.Size()}
	info.HashAlgo, info.Hash = extractObjectHash(rctx, obj, b.driver)
	return info, nil
}

var _ LogicalStatter = (*RcloneBackend)(nil)
var _ CryptResumableUploader = (*RcloneBackend)(nil)

// ctxReader aborts a local spool build promptly when the run is cancelled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
