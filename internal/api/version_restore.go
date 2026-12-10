package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const (
	restoreSideLocal  = "local"
	restoreSideRemote = "remote"
	restoreSideBoth   = "both"
)

var (
	errVersionOverwriteRequired = errors.New("当前目标文件已存在，需要确认覆盖")
	errVersionTargetChanged     = errors.New("当前目标文件已变化")
	errVersionArchiveMissing    = errors.New("版本存档不存在")
	errVersionArchiveCorrupted  = errors.New("版本存档校验失败")
)

type versionTarget struct {
	Present   bool   `json:"present"`
	EntryType string `json:"entry_type,omitempty"`
	Size      int64  `json:"size,omitempty"`
	ModTimeNs int64  `json:"mtime_ns,omitempty"`
	HashAlgo  string `json:"hash_algo,omitempty"`
	Hash      string `json:"hash,omitempty"`
	Dev       uint64 `json:"dev,omitempty"`
	Ino       uint64 `json:"ino,omitempty"`
	RemoteID  string `json:"remote_id,omitempty"`
	ETag      string `json:"etag,omitempty"`
}

type versionTargetsResponse struct {
	Local  *versionTarget `json:"local,omitempty"`
	Remote *versionTarget `json:"remote,omitempty"`
}

func (s *Server) handleListFileVersions(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	side := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("side")))
	if side != "" && side != store.FileVersionSideLocal && side != store.FileVersionSideRemote {
		writeError(w, http.StatusBadRequest, "INVALID_VERSION_SIDE", "版本侧必须为 local 或 remote")
		return
	}
	page, err := s.store.ListFileVersions(r.Context(), store.FileVersionFilter{
		TaskID:   r.URL.Query().Get("task_id"),
		RemoteID: r.URL.Query().Get("remote_id"),
		RelPath:  r.URL.Query().Get("rel_path"),
		Side:     side,
		Query:    r.URL.Query().Get("q"),
		Limit:    limit,
		Offset:   offset,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "VERSIONS_LIST_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, page)
}

func (s *Server) handleVersionTargets(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	relPath, err := cleanVersionRelPath(r.URL.Query().Get("rel_path"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_VERSION_PATH", err.Error())
		return
	}
	side := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("side")))
	if side == "" {
		side = restoreSideBoth
	}
	if side != restoreSideLocal && side != restoreSideRemote && side != restoreSideBoth {
		writeError(w, http.StatusBadRequest, "INVALID_VERSION_SIDE", "恢复目标必须为 local、remote 或 both")
		return
	}
	runtime, err := s.store.GetTaskRuntime(r.Context(), taskID)
	if isNotFound(err) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "同步任务不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASK_READ_FAILED", err.Error())
		return
	}
	localActualRel, remoteActualRel := s.resolveVersionActualPaths(r.Context(), runtime.Task, relPath)
	resp := versionTargetsResponse{}
	if side == restoreSideLocal || side == restoreSideBoth {
		root, err := s.openTaskLocalRoot(runtime)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "TASK_ROOT_FAILED", err.Error())
			return
		}
		target, err := localVersionTarget(root, localActualRel)
		_ = root.Close()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "VERSION_TARGET_LOCAL_FAILED", err.Error())
			return
		}
		resp.Local = &target
	}
	if side == restoreSideRemote || side == restoreSideBoth {
		rem, backend, err := s.openTaskBackend(r.Context(), runtime.Task)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "VERSION_TARGET_REMOTE_FAILED", err.Error())
			return
		}
		defer backend.Close()
		_ = rem
		target, err := remoteVersionTarget(r.Context(), backend, remoteActualRel)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "VERSION_TARGET_REMOTE_FAILED", err.Error())
			return
		}
		resp.Remote = &target
	}
	writeData(w, http.StatusOK, resp)
}

func (s *Server) handleRestoreFileVersion(w http.ResponseWriter, r *http.Request) {
	versionID := r.PathValue("id")
	var req struct {
		Side             string         `json:"side"`
		ConfirmOverwrite bool           `json:"confirm_overwrite"`
		ExpectedLocal    *versionTarget `json:"expected_local,omitempty"`
		ExpectedRemote   *versionTarget `json:"expected_remote,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	side := strings.ToLower(strings.TrimSpace(req.Side))
	if side != restoreSideLocal && side != restoreSideRemote && side != restoreSideBoth {
		writeError(w, http.StatusBadRequest, "INVALID_VERSION_SIDE", "恢复目标必须为 local、remote 或 both")
		return
	}
	version, err := s.store.GetFileVersion(r.Context(), versionID)
	if isNotFound(err) {
		writeError(w, http.StatusNotFound, "VERSION_NOT_FOUND", "版本记录不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "VERSION_READ_FAILED", err.Error())
		return
	}
	if version.Status != "ready" {
		writeError(w, http.StatusConflict, "VERSION_NOT_READY", "该版本存档不可用于恢复")
		return
	}
	if _, err := cleanVersionRelPath(version.RelPath); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_VERSION_PATH", err.Error())
		return
	}
	runtime, err := s.store.GetTaskRuntime(r.Context(), version.TaskID)
	if isNotFound(err) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "同步任务不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASK_READ_FAILED", err.Error())
		return
	}

	ctx := r.Context()
	release := func(bool) {}
	if s.scheduler != nil {
		var acquireErr error
		ctx, release, acquireErr = s.scheduler.AcquireTaskForConflict(ctx, version.TaskID, 30*time.Second)
		if acquireErr != nil {
			switch {
			case errors.Is(acquireErr, engine.ErrTaskResolvingConflict):
				writeError(w, http.StatusConflict, "TASK_OPERATION_BUSY", "同步任务正在执行同步、冲突处理或其他恢复操作")
			case errors.Is(acquireErr, context.Canceled), errors.Is(acquireErr, context.DeadlineExceeded):
				writeError(w, http.StatusConflict, "TASK_STILL_RUNNING", "本次版本恢复未能开始，请稍后重试")
			case isNotFound(acquireErr):
				writeError(w, http.StatusNotFound, "NOT_FOUND", "同步任务不存在")
			default:
				writeError(w, http.StatusInternalServerError, "TASK_READ_FAILED", acquireErr.Error())
			}
			return
		}
	}
	reconcileAfterRelease := false
	defer func() { release(reconcileAfterRelease) }()

	rem, err := s.store.GetRemote(ctx, s.cipher, runtime.Task.RemoteID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "REMOTE_READ_FAILED", err.Error())
		return
	}
	var localRoot *os.Root
	if side == restoreSideLocal || side == restoreSideBoth {
		localRoot, err = s.openTaskLocalRoot(runtime)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "TASK_ROOT_FAILED", err.Error())
			return
		}
		defer localRoot.Close()
	}
	var backend provider.Backend
	if side == restoreSideRemote || side == restoreSideBoth {
		backend, err = s.openRemoteBackend(ctx, rem, runtime.Task.RemotePath,
			runtime.Task.CompressionEnabled, runtime.Task.CompressionMode, runtime.Task.CompressionLevel)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "REMOTE_OPEN_FAILED", err.Error())
			return
		}
		defer backend.Close()
	}

	taskSpec := engine.TaskSpec{
		ID:                 runtime.Task.ID,
		RemoteID:           runtime.Task.RemoteID,
		LocalPath:          runtime.Task.LocalPath,
		RemotePath:         runtime.Task.RemotePath,
		Mode:               engine.SyncMode(runtime.Task.Mode),
		CryptEnabled:       rem.CryptEnabled,
		CompressionEnabled: runtime.Task.CompressionEnabled,
		CompressionMode:    runtime.Task.CompressionMode,
		CompressionLevel:   runtime.Task.CompressionLevel,
		NormalizeNFC:       runtime.Task.NormalizeNFC,
	}
	localActualRel, remoteActualRel := s.resolveVersionActualPaths(ctx, runtime.Task, version.RelPath)
	var (
		localResult  *versionTarget
		remoteResult *versionTarget
	)
	if side == restoreSideLocal || side == restoreSideBoth {
		target, restoreErr := restoreLocalVersion(ctx, s.versions, taskSpec, localRoot, version, localActualRel,
			req.ExpectedLocal, req.ConfirmOverwrite)
		if restoreErr != nil {
			writeVersionRestoreError(w, restoreErr)
			return
		}
		localResult = &target
	}
	if side == restoreSideRemote || side == restoreSideBoth {
		target, restoreErr := restoreRemoteVersion(ctx, s.versions, taskSpec, backend, version, remoteActualRel,
			req.ExpectedRemote, req.ConfirmOverwrite)
		if restoreErr != nil {
			if localResult != nil {
				reconcileAfterRelease = true
			}
			writeVersionRestoreError(w, restoreErr)
			return
		}
		remoteResult = &target
	}

	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if side == restoreSideRemote || side == restoreSideBoth {
		if err := s.store.UpdateTaskCursor(commitCtx, runtime.Task.ID, ""); err != nil {
			writeError(w, http.StatusInternalServerError, "TASK_CURSOR_FAILED", err.Error())
			return
		}
	}
	baselineUpdated, err := s.updateBaselineAfterRestore(commitCtx, runtime, rem, version.RelPath, localResult, remoteResult)
	if err != nil {
		reconcileAfterRelease = true
		writeError(w, http.StatusInternalServerError, "BASELINE_UPDATE_FAILED", err.Error())
		return
	}
	reconcileAfterRelease = true
	writeData(w, http.StatusOK, map[string]any{
		"id":               version.ID,
		"side":             side,
		"local":            localResult,
		"remote":           remoteResult,
		"baseline_updated": baselineUpdated,
	})
}

func writeVersionRestoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errVersionOverwriteRequired):
		writeError(w, http.StatusConflict, "VERSION_OVERWRITE_CONFIRMATION_REQUIRED", "目标文件已存在，确认覆盖后才能恢复")
	case errors.Is(err, errVersionTargetChanged), errors.Is(err, provider.ErrRemoteChanged):
		writeError(w, http.StatusConflict, "VERSION_TARGET_CHANGED", "当前目标文件已变化，请刷新版本信息后重试")
	case errors.Is(err, errVersionArchiveMissing):
		writeError(w, http.StatusConflict, "VERSION_ARCHIVE_MISSING", "版本存档文件不存在")
	case errors.Is(err, errVersionArchiveCorrupted):
		writeError(w, http.StatusConflict, "VERSION_ARCHIVE_CORRUPTED", "版本存档校验失败，无法恢复")
	default:
		writeError(w, http.StatusInternalServerError, "VERSION_RESTORE_FAILED", err.Error())
	}
}

func (s *Server) openTaskLocalRoot(runtime store.TaskRuntimeState) (*os.Root, error) {
	if s.fnosMgr == nil {
		return nil, errors.New("local path authorization is not initialized")
	}
	validRoot, err := s.fnosMgr.ValidatePath(runtime.Task.LocalPath)
	if err != nil {
		return nil, fmt.Errorf("validate task local path: %w", err)
	}
	root, err := os.OpenRoot(validRoot)
	if err != nil {
		return nil, fmt.Errorf("open task local root: %w", err)
	}
	revalidated, err := s.fnosMgr.ValidatePath(validRoot)
	if err != nil || filepath.Clean(revalidated) != filepath.Clean(validRoot) {
		_ = root.Close()
		if err == nil {
			err = errors.New("task local path changed during validation")
		}
		return nil, fmt.Errorf("revalidate task local root: %w", err)
	}
	rootInfo, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	currentRootInfo, err := os.Lstat(validRoot)
	if err != nil || !os.SameFile(rootInfo, currentRootInfo) ||
		!engine.MatchesLocalVersion(engine.LocalEntry{
			EntryType: engine.EntryDir, Dev: runtime.LocalRootDev, Ino: runtime.LocalRootIno,
		}, rootInfo) {
		_ = root.Close()
		return nil, errors.New("本地同步根目录已更换")
	}
	return root, nil
}

func (s *Server) openTaskBackend(ctx context.Context, task store.SyncTask) (store.Remote, provider.Backend, error) {
	rem, err := s.store.GetRemote(ctx, s.cipher, task.RemoteID)
	if err != nil {
		return store.Remote{}, nil, fmt.Errorf("load remote: %w", err)
	}
	backend, err := s.openRemoteBackend(ctx, rem, task.RemotePath,
		task.CompressionEnabled, task.CompressionMode, task.CompressionLevel)
	if err != nil {
		return store.Remote{}, nil, fmt.Errorf("open remote backend: %w", err)
	}
	return rem, backend, nil
}

func localVersionTarget(root *os.Root, relPath string) (versionTarget, error) {
	name := filepath.FromSlash(relPath)
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return versionTarget{Present: false}, nil
	}
	if err != nil {
		return versionTarget{}, fmt.Errorf("stat local version target %q: %w", relPath, err)
	}
	target := versionTarget{
		Present:   true,
		Size:      info.Size(),
		ModTimeNs: info.ModTime().UnixNano(),
	}
	target.Dev, target.Ino = fileVersionDevIno(info)
	if info.IsDir() {
		target.EntryType = "dir"
		return target, nil
	}
	if !info.Mode().IsRegular() {
		target.EntryType = "other"
		return target, nil
	}
	f, err := root.Open(name)
	if err != nil {
		return versionTarget{}, fmt.Errorf("open local version target %q: %w", relPath, err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return versionTarget{}, fmt.Errorf("local version target %q changed while inspecting", relPath)
	}
	hasher := sha256.New()
	size, err := io.Copy(hasher, f)
	if err != nil {
		return versionTarget{}, fmt.Errorf("hash local version target %q: %w", relPath, err)
	}
	target.EntryType = "file"
	target.Size = size
	target.HashAlgo = fileVersionHashAlgo
	target.Hash = hex.EncodeToString(hasher.Sum(nil))
	return target, nil
}

func remoteVersionTarget(ctx context.Context, backend provider.Backend, relPath string) (versionTarget, error) {
	entry, err := backend.Stat(provider.WithFreshMetadata(ctx), relPath)
	if errors.Is(err, provider.ErrNotFound) {
		return versionTarget{Present: false}, nil
	}
	if err != nil {
		return versionTarget{}, fmt.Errorf("stat remote version target %q: %w", relPath, err)
	}
	target := versionTarget{
		Present:   true,
		Size:      entry.Size,
		ModTimeNs: timeToUnixNanoVersion(entry.ModTime),
		HashAlgo:  string(entry.HashAlgo),
		Hash:      entry.Hash,
		RemoteID:  entry.RemoteID,
		ETag:      entry.ETag,
	}
	if entry.IsDir {
		target.EntryType = "dir"
	} else {
		target.EntryType = "file"
	}
	return target, nil
}

func timeToUnixNanoVersion(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func localTargetMatches(current, expected versionTarget) bool {
	if current.Present != expected.Present {
		return false
	}
	if !current.Present {
		return true
	}
	if current.EntryType != expected.EntryType || current.Size != expected.Size ||
		current.ModTimeNs != expected.ModTimeNs || current.Dev != expected.Dev || current.Ino != expected.Ino {
		return false
	}
	return expected.Hash == "" || (current.HashAlgo == expected.HashAlgo &&
		strings.EqualFold(current.Hash, expected.Hash))
}

func remoteTargetMatches(current, expected versionTarget) bool {
	if current.Present != expected.Present {
		return false
	}
	if !current.Present {
		return true
	}
	return provider.MatchesRemoteVersion(versionTargetRemoteEntry(expected), versionTargetRemoteEntry(current))
}

func versionTargetRemoteEntry(target versionTarget) provider.RemoteEntry {
	var modTime time.Time
	if target.ModTimeNs != 0 {
		modTime = time.Unix(0, target.ModTimeNs)
	}
	return provider.RemoteEntry{
		IsDir:    target.EntryType == "dir",
		RemoteID: target.RemoteID,
		Size:     target.Size,
		ModTime:  modTime,
		HashAlgo: provider.HashAlgo(target.HashAlgo),
		Hash:     target.Hash,
		ETag:     target.ETag,
	}
}

func archiveModTime(version store.FileVersion) time.Time {
	var meta fileVersionMetadata
	if json.Unmarshal([]byte(version.MetadataJSON), &meta) == nil {
		ns := meta.LocalModTimeNs
		if version.Side == store.FileVersionSideRemote || ns == 0 {
			ns = meta.RemoteModTime
		}
		if ns > 0 {
			return time.Unix(0, ns)
		}
	}
	return time.Time{}
}

func openVerifiedVersionArchive(manager *FileVersionManager, version store.FileVersion) (*os.File, error) {
	if manager == nil {
		return nil, errors.New("version manager is not initialized")
	}
	f, err := manager.OpenArchive(version.StorageKey)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", errVersionArchiveMissing, version.StorageKey)
	}
	if err != nil {
		return nil, err
	}
	hasher := sha256.New()
	size, err := io.Copy(hasher, f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("read version archive: %w", err)
	}
	sum := hex.EncodeToString(hasher.Sum(nil))
	if size != version.Size || (version.Hash != "" && !strings.EqualFold(sum, version.Hash)) {
		_ = f.Close()
		return nil, fmt.Errorf("%w: size=%d hash=%s", errVersionArchiveCorrupted, size, sum)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("rewind version archive: %w", err)
	}
	return f, nil
}

func (s *Server) resolveVersionActualPaths(ctx context.Context, task store.SyncTask, logicalRel string) (localActual, remoteActual string) {
	localActual = logicalRel
	remoteActual = logicalRel
	if !task.NormalizeNFC || s == nil || s.store == nil || logicalRel == "" {
		return localActual, remoteActual
	}
	if localTree, err := s.store.LoadLocalTree(ctx, task.ID); err == nil {
		if row, ok := localTree[logicalRel]; ok && row.RawRelPath != "" {
			localActual = row.RawRelPath
		} else {
			ancs := engine.AncestorDirs(logicalRel)
			for i := len(ancs) - 1; i >= 0; i-- {
				if row, ok := localTree[ancs[i]]; ok && row.RawRelPath != "" {
					localActual = row.RawRelPath + strings.TrimPrefix(logicalRel, ancs[i])
					break
				}
			}
		}
	}
	if remoteTree, err := s.store.LoadRemoteTree(ctx, task.ID); err == nil {
		if row, ok := remoteTree[logicalRel]; ok && row.RawRelPath != "" {
			remoteActual = row.RawRelPath
		} else {
			ancs := engine.AncestorDirs(logicalRel)
			for i := len(ancs) - 1; i >= 0; i-- {
				if row, ok := remoteTree[ancs[i]]; ok && row.RawRelPath != "" {
					remoteActual = row.RawRelPath + strings.TrimPrefix(logicalRel, ancs[i])
					break
				}
			}
		}
	}
	return localActual, remoteActual
}

func restoreLocalVersion(
	ctx context.Context,
	manager *FileVersionManager,
	task engine.TaskSpec,
	root *os.Root,
	version store.FileVersion,
	actualRelPath string,
	expected *versionTarget,
	confirmOverwrite bool,
) (versionTarget, error) {
	if root == nil {
		return versionTarget{}, errors.New("local restore root is not open")
	}
	relPath := actualRelPath
	if relPath == "" {
		relPath = version.RelPath
	}
	current, err := localVersionTarget(root, relPath)
	if err != nil {
		return versionTarget{}, err
	}
	if current.Present {
		if current.EntryType != "file" {
			return versionTarget{}, fmt.Errorf("%w: 当前目标不是普通文件", errVersionTargetChanged)
		}
		if !confirmOverwrite {
			return versionTarget{}, errVersionOverwriteRequired
		}
		if expected != nil && !localTargetMatches(current, *expected) {
			return versionTarget{}, errVersionTargetChanged
		}
	} else if expected != nil && expected.Present {
		return versionTarget{}, errVersionTargetChanged
	}

	archive, err := openVerifiedVersionArchive(manager, version)
	if err != nil {
		return versionTarget{}, err
	}
	defer archive.Close()

	name := filepath.FromSlash(relPath)
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return versionTarget{}, fmt.Errorf("prepare local restore directory: %w", err)
	}
	tmpName := filepath.Join(filepath.Dir(name), engine.TempPrefix+"restore."+ulid.Make().String())
	out, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return versionTarget{}, fmt.Errorf("create local restore temp: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(out, archive); err != nil {
		_ = out.Close()
		return versionTarget{}, fmt.Errorf("write local restore temp: %w", err)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return versionTarget{}, fmt.Errorf("sync local restore temp: %w", err)
	}
	if err := out.Close(); err != nil {
		return versionTarget{}, fmt.Errorf("close local restore temp: %w", err)
	}
	inheritVersionParentOwner(root, tmpName)
	if mt := archiveModTime(version); !mt.IsZero() {
		_ = root.Chtimes(tmpName, mt, mt)
	}

	reviewed, err := localVersionTarget(root, relPath)
	if err != nil {
		return versionTarget{}, err
	}
	if expected != nil && !localTargetMatches(reviewed, *expected) {
		return versionTarget{}, errVersionTargetChanged
	}
	if current.Present != reviewed.Present || (current.Present && !localTargetMatches(reviewed, current)) {
		return versionTarget{}, errVersionTargetChanged
	}
	if manager != nil {
		if err := manager.CaptureLocalPath(ctx, task, root, version.RelPath, relPath, "restore", version.ID); err != nil {
			return versionTarget{}, fmt.Errorf("capture current local version before restore: %w", err)
		}
	}
	finalReview, err := localVersionTarget(root, relPath)
	if err != nil {
		return versionTarget{}, err
	}
	if current.Present != finalReview.Present ||
		(current.Present && !localTargetMatches(finalReview, current)) ||
		(expected != nil && !localTargetMatches(finalReview, *expected)) {
		return versionTarget{}, errVersionTargetChanged
	}
	if err := root.Rename(tmpName, name); err != nil {
		return versionTarget{}, fmt.Errorf("atomic rename local restore: %w", err)
	}
	cleanup = false
	result, err := localVersionTarget(root, relPath)
	if err != nil {
		return versionTarget{}, err
	}
	result.HashAlgo = version.HashAlgo
	result.Hash = version.Hash
	return result, nil
}

func restoreRemoteVersion(
	ctx context.Context,
	manager *FileVersionManager,
	task engine.TaskSpec,
	backend provider.Backend,
	version store.FileVersion,
	actualRelPath string,
	expected *versionTarget,
	confirmOverwrite bool,
) (versionTarget, error) {
	if backend == nil {
		return versionTarget{}, errors.New("remote restore backend is nil")
	}
	relPath := actualRelPath
	if relPath == "" {
		relPath = version.RelPath
	}
	current, err := remoteVersionTarget(ctx, backend, relPath)
	if err != nil {
		return versionTarget{}, err
	}
	if current.Present {
		if current.EntryType != "file" {
			return versionTarget{}, fmt.Errorf("%w: 当前云端目标不是普通文件", errVersionTargetChanged)
		}
		if !confirmOverwrite {
			return versionTarget{}, errVersionOverwriteRequired
		}
		if expected != nil && !remoteTargetMatches(current, *expected) {
			return versionTarget{}, errVersionTargetChanged
		}
	} else if expected != nil && expected.Present {
		return versionTarget{}, errVersionTargetChanged
	}

	archive, err := openVerifiedVersionArchive(manager, version)
	if err != nil {
		return versionTarget{}, err
	}
	defer archive.Close()

	if manager != nil && current.Present {
		if err := manager.CaptureRemotePath(ctx, task, backend, version.RelPath, relPath, "restore", version.ID); err != nil {
			return versionTarget{}, fmt.Errorf("capture current remote version before restore: %w", err)
		}
	}
	reviewed, err := remoteVersionTarget(ctx, backend, relPath)
	if err != nil {
		return versionTarget{}, err
	}
	if expected != nil && !remoteTargetMatches(reviewed, *expected) {
		return versionTarget{}, errVersionTargetChanged
	}
	if current.Present != reviewed.Present || (current.Present && !remoteTargetMatches(reviewed, current)) {
		return versionTarget{}, errVersionTargetChanged
	}

	modTime := archiveModTime(version)
	putEntry, err := backend.Put(ctx, relPath, archive, version.Size, modTime)
	if err != nil {
		return versionTarget{}, fmt.Errorf("restore remote %q: %w", relPath, err)
	}
	if putEntry.IsDir || (putEntry.RemoteID == "" && putEntry.Size == 0 && putEntry.ModTime.IsZero()) {
		if statEntry, statErr := backend.Stat(provider.WithFreshMetadata(ctx), relPath); statErr == nil {
			putEntry = statEntry
		}
	}
	target := versionTarget{
		Present:   true,
		EntryType: "file",
		Size:      putEntry.Size,
		ModTimeNs: timeToUnixNanoVersion(putEntry.ModTime),
		HashAlgo:  string(putEntry.HashAlgo),
		Hash:      putEntry.Hash,
		RemoteID:  putEntry.RemoteID,
		ETag:      putEntry.ETag,
	}
	if target.Size == 0 && version.Size == 0 {
		target.Size = 0
	}
	return target, nil
}

func (s *Server) updateBaselineAfterRestore(
	ctx context.Context,
	runtime store.TaskRuntimeState,
	rem store.Remote,
	relPath string,
	localResult, remoteResult *versionTarget,
) (bool, error) {
	local := localResult
	if local == nil {
		root, err := s.openTaskLocalRoot(runtime)
		if err != nil {
			return false, err
		}
		target, targetErr := localVersionTarget(root, relPath)
		_ = root.Close()
		if targetErr != nil {
			return false, targetErr
		}
		local = &target
	}
	remote := remoteResult
	if remote == nil {
		backend, err := s.openRemoteBackend(ctx, rem, runtime.Task.RemotePath,
			runtime.Task.CompressionEnabled, runtime.Task.CompressionMode, runtime.Task.CompressionLevel)
		if err != nil {
			return false, err
		}
		target, targetErr := remoteVersionTarget(ctx, backend, relPath)
		_ = backend.Close()
		if targetErr != nil {
			return false, targetErr
		}
		remote = &target
	}
	if !local.Present || !remote.Present || local.EntryType != "file" || remote.EntryType != "file" {
		if err := s.store.BatchUpdateBaseline(ctx, runtime.Task.ID, nil, []string{relPath}); err != nil {
			return false, err
		}
		return false, nil
	}
	row := store.TreeBaselineRow{
		TaskID:          runtime.Task.ID,
		RelPath:         relPath,
		ParentPath:      engine.ParentPath(relPath),
		EntryType:       string(engine.EntryFile),
		Size:            local.Size,
		LocalModTimeNs:  local.ModTimeNs,
		LocalDev:        local.Dev,
		LocalIno:        local.Ino,
		LocalHashAlgo:   local.HashAlgo,
		LocalHash:       local.Hash,
		RemoteID:        remote.RemoteID,
		RemoteSize:      remote.Size,
		RemoteModTimeNs: remote.ModTimeNs,
		RemoteHashAlgo:  remote.HashAlgo,
		RemoteHash:      remote.Hash,
		RemoteETag:      remote.ETag,
		SyncedAt:        time.Now().Unix(),
	}
	if err := s.store.BatchUpdateBaseline(ctx, runtime.Task.ID, []store.TreeBaselineRow{row}, nil); err != nil {
		return false, err
	}
	return true, nil
}
