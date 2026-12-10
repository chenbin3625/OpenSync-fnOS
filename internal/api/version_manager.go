package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const (
	fileVersionRootName = "versions"
	fileVersionHashAlgo = "sha256"
)

type fileVersionMetadata struct {
	SourceAction   string `json:"source_action,omitempty"`
	RunID          string `json:"run_id,omitempty"`
	CryptEnabled   bool   `json:"crypt_enabled,omitempty"`
	LocalModTimeNs int64  `json:"local_mtime_ns,omitempty"`
	LocalDev       uint64 `json:"local_dev,omitempty"`
	LocalIno       uint64 `json:"local_ino,omitempty"`
	RemoteID       string `json:"remote_id,omitempty"`
	RemoteSize     int64  `json:"remote_size,omitempty"`
	RemoteModTime  int64  `json:"remote_mtime_ns,omitempty"`
	RemoteHashAlgo string `json:"remote_hash_algo,omitempty"`
	RemoteHash     string `json:"remote_hash,omitempty"`
	RemoteETag     string `json:"remote_etag,omitempty"`
	CapturedBy     string `json:"captured_by,omitempty"`
}

// FileVersionManager owns archive bytes under <app-data>/versions and records
// rows in file_versions. It implements engine.VersionManager.
type FileVersionManager struct {
	store *store.Store
	root  string

	settingsMu        sync.Mutex
	settingsCachedAt  time.Time
	settingsEnabled   bool
	settingsRetention int
	settingsMax       int
}

var _ engine.VersionManager = (*FileVersionManager)(nil)

// NewFileVersionManager creates an archive manager rooted at the app data dir.
func NewFileVersionManager(st *store.Store) *FileVersionManager {
	root := filepath.Join(st.DataDir(), fileVersionRootName)
	return &FileVersionManager{store: st, root: root}
}

// Root returns the directory that holds archive bytes.
func (m *FileVersionManager) Root() string {
	if m == nil {
		return ""
	}
	return m.root
}

func (m *FileVersionManager) settings(ctx context.Context) (enabled bool, retentionDays, maxPerPath int, err error) {
	const cacheTTL = 5 * time.Second
	m.settingsMu.Lock()
	defer m.settingsMu.Unlock()
	if !m.settingsCachedAt.IsZero() && time.Since(m.settingsCachedAt) < cacheTTL {
		return m.settingsEnabled, m.settingsRetention, m.settingsMax, nil
	}
	settings, err := m.store.GetSettings(ctx)
	if err != nil {
		return false, 0, 0, fmt.Errorf("load version settings: %w", err)
	}
	m.settingsCachedAt = time.Now()
	m.settingsEnabled = settings.VersionHistoryEnabled
	m.settingsRetention = settings.VersionRetentionDays
	m.settingsMax = settings.VersionMaxPerPath
	return m.settingsEnabled, m.settingsRetention, m.settingsMax, nil
}

// CaptureLocal archives an existing regular local file before it is overwritten
// or removed. Missing paths and non-regular files are ignored.
func (m *FileVersionManager) CaptureLocal(
	ctx context.Context,
	task engine.TaskSpec,
	root *os.Root,
	relPath, sourceAction, runID string,
) error {
	return m.CaptureLocalPath(ctx, task, root, relPath, relPath, sourceAction, runID)
}

// CaptureLocalPath archives an existing regular local file from actualRelPath
// while indexing the version under logical relPath.
func (m *FileVersionManager) CaptureLocalPath(
	ctx context.Context,
	task engine.TaskSpec,
	root *os.Root,
	relPath, actualRelPath, sourceAction, runID string,
) error {
	enabled, _, _, err := m.settings(ctx)
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	if root == nil {
		return errors.New("capture local version: task root is not open")
	}
	clean, err := cleanVersionRelPath(relPath)
	if err != nil {
		return err
	}
	cleanActual, err := cleanVersionRelPath(actualRelPath)
	if err != nil {
		return err
	}
	name := filepath.FromSlash(cleanActual)
	before, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat local version source %q: %w", clean, err)
	}
	if !before.Mode().IsRegular() {
		return nil
	}

	src, err := root.Open(name)
	if err != nil {
		return fmt.Errorf("open local version source %q: %w", clean, err)
	}
	defer src.Close()
	opened, err := src.Stat()
	if err != nil {
		return fmt.Errorf("stat opened local version source %q: %w", clean, err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		return fmt.Errorf("local version source %q changed before capture", clean)
	}

	tmp, tmpPath, finalPath, key, err := m.createArchiveTemp(task.ID)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	size, sum, err := copyWithSHA256(tmp, src)
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("archive local version %q: %w", clean, err)
	}
	after, statErr := src.Stat()
	if statErr != nil || after.Size() != opened.Size() || after.ModTime() != opened.ModTime() {
		_ = tmp.Close()
		return fmt.Errorf("local version source %q changed during capture", clean)
	}
	if err := finishArchiveFile(tmp); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("commit local version archive %q: %w", clean, err)
	}
	committed = true
	syncArchiveDir(filepath.Dir(finalPath))

	meta := fileVersionMetadata{
		SourceAction:   sourceAction,
		RunID:          runID,
		CryptEnabled:   task.CryptEnabled,
		LocalModTimeNs: opened.ModTime().UnixNano(),
		CapturedBy:     "sync",
	}
	meta.LocalDev, meta.LocalIno = fileVersionDevIno(opened)
	rawMeta, _ := json.Marshal(meta)
	version := store.FileVersion{
		ID:           strings.TrimSuffix(path.Base(key), ".bin"),
		TaskID:       task.ID,
		RelPath:      clean,
		Side:         store.FileVersionSideLocal,
		CapturedAt:   time.Now().Unix(),
		Size:         size,
		HashAlgo:     fileVersionHashAlgo,
		Hash:         sum,
		StorageKey:   key,
		SourceAction: sourceAction,
		RunID:        runID,
		ContentType:  "file",
		Status:       "ready",
		MetadataJSON: string(rawMeta),
	}
	if err := m.store.InsertFileVersion(ctx, version); err != nil {
		_ = os.Remove(finalPath)
		return err
	}
	return nil
}

// CaptureRemote streams and archives the current remote regular file before it
// is overwritten or deleted. Missing paths and directories are ignored.
func (m *FileVersionManager) CaptureRemote(
	ctx context.Context,
	task engine.TaskSpec,
	backend provider.Backend,
	relPath, sourceAction, runID string,
) error {
	return m.CaptureRemotePath(ctx, task, backend, relPath, relPath, sourceAction, runID)
}

// CaptureRemotePath streams and archives the current remote regular file from
// actualRelPath while indexing the version under logical relPath.
func (m *FileVersionManager) CaptureRemotePath(
	ctx context.Context,
	task engine.TaskSpec,
	backend provider.Backend,
	relPath, actualRelPath, sourceAction, runID string,
) error {
	enabled, _, _, err := m.settings(ctx)
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	if backend == nil {
		return errors.New("capture remote version: backend is nil")
	}
	clean, err := cleanVersionRelPath(relPath)
	if err != nil {
		return err
	}
	cleanActual, err := cleanVersionRelPath(actualRelPath)
	if err != nil {
		return err
	}
	before, err := backend.Stat(ctx, cleanActual)
	if errors.Is(err, provider.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat remote version source %q: %w", clean, err)
	}
	if before.IsDir {
		return nil
	}

	src, err := backend.Open(ctx, cleanActual, 0)
	if err != nil {
		return fmt.Errorf("open remote version source %q: %w", clean, err)
	}
	defer src.Close()

	tmp, tmpPath, finalPath, key, err := m.createArchiveTemp(task.ID)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	size, sum, err := copyWithSHA256(tmp, src)
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("archive remote version %q: %w", clean, err)
	}
	after, statErr := backend.Stat(ctx, cleanActual)
	if statErr != nil {
		_ = tmp.Close()
		return fmt.Errorf("revalidate remote version source %q: %w", clean, statErr)
	}
	if !sameRemoteVersion(before, after) {
		_ = tmp.Close()
		return fmt.Errorf("remote version source %q changed during capture", clean)
	}
	if !task.CryptEnabled && !task.CompressionEnabled && before.Size > 0 && size != before.Size {
		_ = tmp.Close()
		return fmt.Errorf("remote version source %q size changed during capture: got %d, want %d", clean, size, before.Size)
	}
	if err := finishArchiveFile(tmp); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("commit remote version archive %q: %w", clean, err)
	}
	committed = true
	syncArchiveDir(filepath.Dir(finalPath))

	meta := fileVersionMetadata{
		SourceAction:   sourceAction,
		RunID:          runID,
		CryptEnabled:   task.CryptEnabled,
		RemoteID:       before.RemoteID,
		RemoteSize:     before.Size,
		RemoteModTime:  before.ModTime.UnixNano(),
		RemoteHashAlgo: string(before.HashAlgo),
		RemoteHash:     before.Hash,
		RemoteETag:     before.ETag,
		CapturedBy:     "sync",
	}
	rawMeta, _ := json.Marshal(meta)
	version := store.FileVersion{
		ID:           strings.TrimSuffix(path.Base(key), ".bin"),
		TaskID:       task.ID,
		RelPath:      clean,
		Side:         store.FileVersionSideRemote,
		CapturedAt:   time.Now().Unix(),
		Size:         size,
		HashAlgo:     fileVersionHashAlgo,
		Hash:         sum,
		StorageKey:   key,
		SourceAction: sourceAction,
		RunID:        runID,
		ContentType:  "file",
		Status:       "ready",
		MetadataJSON: string(rawMeta),
	}
	if err := m.store.InsertFileVersion(ctx, version); err != nil {
		_ = os.Remove(finalPath)
		return err
	}
	return nil
}

func cleanVersionRelPath(relPath string) (string, error) {
	clean := strings.TrimSpace(relPath)
	if clean == "" || !provider.ValidRelativePath(clean) {
		return "", fmt.Errorf("invalid version path %q", relPath)
	}
	first := strings.SplitN(clean, "/", 2)[0]
	if first == engine.TrashDir || strings.HasPrefix(first, engine.TempPrefix) {
		return "", fmt.Errorf("refusing to version internal path %q", relPath)
	}
	return clean, nil
}

func (m *FileVersionManager) createArchiveTemp(taskID string) (*os.File, string, string, string, error) {
	if m == nil || m.store == nil {
		return nil, "", "", "", errors.New("version manager is not initialized")
	}
	if err := validateVersionPathPart(taskID); err != nil {
		return nil, "", "", "", fmt.Errorf("invalid version task id: %w", err)
	}
	taskDir := filepath.Join(m.root, taskID)
	if err := os.MkdirAll(taskDir, 0o700); err != nil {
		return nil, "", "", "", fmt.Errorf("create version dir: %w", err)
	}
	id := ulid.Make().String()
	tmpPath := filepath.Join(taskDir, "."+id+".tmp")
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, "", "", "", fmt.Errorf("create version temp file: %w", err)
	}
	key := path.Join(taskID, id+".bin")
	finalPath := filepath.Join(taskDir, id+".bin")
	return f, tmpPath, finalPath, key, nil
}

func validateVersionPathPart(part string) error {
	part = strings.TrimSpace(part)
	if part == "" || part == "." || part == ".." ||
		strings.ContainsAny(part, `/\`) || filepath.Base(part) != part {
		return fmt.Errorf("%q is not a safe path component", part)
	}
	return nil
}

func copyWithSHA256(dst io.Writer, src io.Reader) (int64, string, error) {
	hasher := sha256.New()
	size, err := io.Copy(io.MultiWriter(dst, hasher), src)
	if err != nil {
		return size, "", err
	}
	return size, hex.EncodeToString(hasher.Sum(nil)), nil
}

func finishArchiveFile(f *os.File) error {
	if f == nil {
		return errors.New("archive file is nil")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync version archive: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close version archive: %w", err)
	}
	return nil
}

func syncArchiveDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	defer d.Close()
	_ = d.Sync()
}

func sameRemoteVersion(a, b provider.RemoteEntry) bool {
	if a.IsDir != b.IsDir || a.RemoteID != b.RemoteID || a.Size != b.Size || a.ETag != b.ETag {
		return false
	}
	if !a.ModTime.Equal(b.ModTime) {
		return false
	}
	return strings.EqualFold(string(a.HashAlgo), string(b.HashAlgo)) && strings.EqualFold(a.Hash, b.Hash)
}

func (m *FileVersionManager) resolveArchivePath(key string) (string, error) {
	if m == nil || m.root == "" {
		return "", errors.New("version manager is not initialized")
	}
	clean := strings.TrimSpace(key)
	if clean == "" || path.IsAbs(clean) || clean != path.Clean(clean) ||
		clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("invalid version storage key %q", key)
	}
	full := filepath.Join(m.root, filepath.FromSlash(clean))
	rel, err := filepath.Rel(m.root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("version storage key %q escapes archive root", key)
	}
	return full, nil
}

// OpenArchive opens one archived version for reading after validating its key.
func (m *FileVersionManager) OpenArchive(key string) (*os.File, error) {
	full, err := m.resolveArchivePath(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, fmt.Errorf("open version archive: %w", err)
	}
	return f, nil
}

// SecureDeleteKeys removes archive files. It overwrites the first and last
// 64KiB (best effort on copy-on-write filesystems) before unlinking.
func (m *FileVersionManager) SecureDeleteKeys(keys []string) int {
	deleted := 0
	for _, key := range keys {
		if err := m.secureDeleteKey(key); err == nil {
			deleted++
		}
	}
	return deleted
}

func (m *FileVersionManager) secureDeleteKey(key string) error {
	full, err := m.resolveArchivePath(key)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(full, os.O_WRONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		zeroFileEdges(f)
		_ = f.Close()
	}
	if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func zeroFileEdges(f *os.File) {
	const edge = 64 * 1024
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return
	}
	zero := make([]byte, edge)
	if fi.Size() <= 2*edge {
		n := fi.Size()
		if n > edge {
			n = edge
		}
		_, _ = f.WriteAt(zero[:n], 0)
		_ = f.Sync()
		return
	}
	_, _ = f.WriteAt(zero, 0)
	_, _ = f.WriteAt(zero, fi.Size()-edge)
	_ = f.Sync()
}
