package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/oklog/ulid/v2"
	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const (
	trashPageSize       = 50
	trashListTimeout    = 30 * time.Second
	trashRestoreTimeout = 60 * time.Second
)

func (s *Server) taskTrashLock(taskID string) *sync.RWMutex {
	s.trashLocksMu.Lock()
	defer s.trashLocksMu.Unlock()
	if s.trashLocks == nil {
		s.trashLocks = make(map[string]*sync.RWMutex)
	}
	mu := s.trashLocks[taskID]
	if mu == nil {
		mu = &sync.RWMutex{}
		s.trashLocks[taskID] = mu
	}
	return mu
}

type trashItem struct {
	Path         string `json:"path"`
	OriginalPath string `json:"original_path,omitempty"`
	DeletedAt    int64  `json:"deleted_at"`
	ExpiresAt    int64  `json:"expires_at"`
	Size         int64  `json:"size"`
	Version      string `json:"version"`
}

type trashRestoreItem struct {
	Path    string `json:"path"`
	Version string `json:"version"`
}

type trashRestoreResult struct {
	Path   string `json:"path"`
	Target string `json:"target,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (s *Server) openAuthorizedTrashRoot(name string) (*os.Root, string, error) {
	if s.fnosMgr == nil {
		return nil, "", fnos.ErrPathNotAuthorized
	}
	valid, err := s.fnosMgr.ValidatePath(name)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(valid)
	if err != nil {
		return nil, "", err
	}
	confirmed, err := s.fnosMgr.ValidatePath(name)
	if err == nil && confirmed == valid {
		opened, statErr := root.Stat(".")
		current, pathErr := os.Lstat(valid)
		if statErr == nil && pathErr == nil && os.SameFile(opened, current) {
			return root, valid, nil
		}
	}
	_ = root.Close()
	return nil, "", fnos.ErrPathNotAuthorized
}

func (s *Server) openTaskTrashRoot(ctx context.Context, runtime store.TaskRuntimeState) (*os.Root, string, error) {
	root, valid, err := s.openAuthorizedTrashRoot(runtime.Task.LocalPath)
	if err != nil {
		return nil, "", err
	}
	if err := s.reconcileTaskLocalRoot(ctx, runtime, root); err != nil {
		_ = root.Close()
		if errors.Is(err, engine.ErrLocalRootReplaced) {
			return nil, "", errors.New("本地同步根目录已更换，请在任务设置中确认目录授权")
		}
		return nil, "", err
	}
	return root, valid, nil
}

// reconcileTaskLocalRoot checks that root is the directory bound to the task,
// migrating stored device numbers when only the kernel's numbering changed.
func (s *Server) reconcileTaskLocalRoot(ctx context.Context, runtime store.TaskRuntimeState, root *os.Root) error {
	_, err := engine.ReconcileLocalRoot(ctx, NewStoreEngineAdapter(s.store, s.cipher, s.factory), runtime.Task.ID, engine.LocalRootBinding{
		Dev: runtime.LocalRootDev, Ino: runtime.LocalRootIno, Fsid: runtime.LocalRootFsid,
	}, root)
	return err
}

func trashPathParts(trashPath string) (time.Time, string, bool) {
	if !fs.ValidPath(trashPath) || trashPath == "." || strings.ContainsRune(trashPath, 0) {
		return time.Time{}, "", false
	}
	stamp, relative, found := strings.Cut(trashPath, "/")
	deleted, err := time.Parse(fnos.TrashStampLayout, stamp)
	return deleted, relative, found && err == nil
}

func safeTrashTarget(rel string) bool {
	if !fs.ValidPath(rel) || rel == "." || strings.ContainsRune(rel, 0) {
		return false
	}
	for _, component := range strings.Split(rel, "/") {
		if component == fnos.TrashDirName || strings.HasPrefix(component, engine.TempPrefix) {
			return false
		}
	}
	return true
}

func trashOriginalPath(rel string, log store.TransferLog, mode engine.SyncMode) string {
	first, rest, nested := strings.Cut(rel, "/")
	_, runIDErr := ulid.ParseStrict(first)
	suffix := path.Ext(rel)
	_, suffixErr := ulid.ParseStrict(strings.TrimPrefix(suffix, "."))
	if safeTrashTarget(log.RelPath) {
		// Keep the original spelling in new trash paths even when sync uses NFC.
		for _, candidate := range []string{rel, rest, strings.TrimSuffix(rel, suffix), strings.TrimSuffix(rest, suffix)} {
			if safeTrashTarget(candidate) && norm.NFC.String(candidate) == norm.NFC.String(log.RelPath) {
				return candidate
			}
		}
		return log.RelPath
	}
	if mode != engine.ModeMirrorDownload && !(nested && runIDErr == nil) && suffixErr != nil && safeTrashTarget(rel) {
		return rel
	}
	return ""
}

func trashVersion(info fs.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Sprintf("%d-%d", info.Size(), info.ModTime().UnixNano())
	}
	return fmt.Sprintf("%d-%d-%d-%d-%d-%d", stat.Dev, stat.Ino, info.Size(), info.ModTime().UnixNano(), stat.Ctim.Sec, stat.Ctim.Nsec)
}

// Open each directory under its parent and pin it before continuing. Symlinks
// are excluded even if the link points inside the authorized root.
func openTrashDirectory(root *os.Root, name string, create bool) (*os.Root, error) {
	current, err := root.OpenRoot(".")
	if err != nil || name == "." {
		return current, err
	}
	for _, component := range strings.Split(name, "/") {
		info, err := current.Lstat(component)
		if errors.Is(err, fs.ErrNotExist) && create {
			if err = current.Mkdir(component, 0o755); err == nil || errors.Is(err, fs.ErrExist) {
				info, err = current.Lstat(component)
			}
		}
		if err == nil && !info.IsDir() {
			err = errors.New("路径包含符号链接或非目录")
		}
		if err != nil {
			_ = current.Close()
			return nil, err
		}
		next, err := current.OpenRoot(component)
		_ = current.Close()
		if err != nil {
			return nil, err
		}
		opened, err := next.Stat(".")
		if err != nil || !os.SameFile(info, opened) {
			_ = next.Close()
			return nil, errors.New("目录已更换，请刷新后重试")
		}
		current = next
	}
	return current, nil
}

func (s *Server) handleListTaskTrash(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), trashListTimeout)
	defer cancel()
	taskID := r.PathValue("id")
	runtime, err := s.store.GetTaskRuntime(ctx, taskID)
	if err != nil {
		writeTrashTaskError(w, err)
		return
	}
	query := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
	if r.URL.Query().Get("offset") != "" && (err != nil || offset < 0) {
		writeError(w, http.StatusBadRequest, "INVALID_OFFSET", "偏移量须为非负整数")
		return
	}
	taskMu := s.taskTrashLock(taskID)
	s.trashMu.RLock()
	defer s.trashMu.RUnlock()
	taskMu.RLock()
	defer taskMu.RUnlock()
	root, _, err := s.openTaskTrashRoot(ctx, runtime)
	if err != nil {
		writeError(w, http.StatusForbidden, "TRASH_PATH_UNAVAILABLE", err.Error())
		return
	}
	defer root.Close()
	items := make([]trashItem, 0, trashPageSize)
	total := 0
	trash, err := openTrashDirectory(root, fnos.TrashDirName, false)
	if err == nil {
		defer trash.Close()
		settings, settingsErr := s.store.GetSettings(ctx)
		logs, logsErr := s.store.ListTrashLogs(ctx, runtime.Task.ID)
		if err = errors.Join(settingsErr, logsErr); err == nil {
			retention := time.Duration(trashRetentionDays(settings.TrashRetentionDays)) * 24 * time.Hour
			mode := engine.SyncMode(runtime.Task.Mode)
			stampModTimes := make(map[string]time.Time)
			err = fs.WalkDir(trash.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if rel == "." {
					return nil
				}
				stamp, name, valid := trashPathParts(rel)
				if d.IsDir() {
					if !strings.Contains(rel, "/") {
						if _, err := time.Parse(fnos.TrashStampLayout, rel); err != nil {
							return fs.SkipDir
						}
						if info, ierr := d.Info(); ierr == nil {
							stampModTimes[rel] = info.ModTime()
						}
					}
					return nil
				}
				if !valid || !d.Type().IsRegular() {
					return nil
				}
				log := logs[path.Join(fnos.TrashDirName, rel)]
				var original string
				if query != "" {
					original = trashOriginalPath(name, log, mode)
					if !strings.Contains(strings.ToLower(original+"\n"+rel), query) {
						return nil
					}
				}
				total++
				if total <= offset || len(items) >= trashPageSize {
					return nil
				}
				if query == "" {
					original = trashOriginalPath(name, log, mode)
				}
				info, err := d.Info()
				if err != nil || !info.Mode().IsRegular() {
					return err
				}
				deleted := log.CreatedAt
				if deleted == 0 {
					deleted = stamp.Unix()
				}
				retentionStart := stamp
				stampDir := stamp.Format(fnos.TrashStampLayout)
				modTime, cached := stampModTimes[stampDir]
				if !cached {
					if dir, lerr := trash.Lstat(stampDir); lerr == nil {
						modTime = dir.ModTime()
						stampModTimes[stampDir] = modTime
						cached = true
					}
				}
				if cached && modTime.Before(stamp) {
					retentionStart = modTime
				}
				items = append(items, trashItem{Path: rel, OriginalPath: original, DeletedAt: deleted,
					ExpiresAt: retentionStart.Add(retention).Unix(), Size: info.Size(), Version: trashVersion(info)})
				return nil
			})
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TRASH_LIST_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]any{"items": items, "total": total, "limit": trashPageSize, "offset": offset})
}

func trashRetentionDays(days int) int {
	if days < 1 {
		return 14
	}
	return min(days, 106751) // upper bound of a time.Duration in days
}

func writeTrashTaskError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "同步任务不存在")
		return
	}
	writeError(w, http.StatusInternalServerError, "TRASH_TASK_FAILED", err.Error())
}

func (s *Server) handleRestoreTaskTrash(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Items         []trashRestoreItem `json:"items"`
		Destination   string             `json:"destination"`
		ConfirmMirror bool               `json:"confirm_mirror"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil || len(req.Items) < 1 || len(req.Items) > trashPageSize {
		writeError(w, http.StatusBadRequest, "INVALID_TRASH_RESTORE", "每批须选择 1 到 50 个回收站文件")
		return
	}
	for _, item := range req.Items {
		if _, _, valid := trashPathParts(item.Path); !valid || item.Version == "" {
			writeError(w, http.StatusBadRequest, "INVALID_TRASH_PATH", "回收站文件路径或版本无效")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), trashRestoreTimeout)
	defer cancel()
	taskID := r.PathValue("id")
	if s.scheduler != nil {
		operation, release, err := s.scheduler.AcquireTaskForConflict(ctx, taskID, 15*time.Second)
		if err != nil {
			writeError(w, http.StatusConflict, "TRASH_TASK_BUSY", err.Error())
			return
		}
		defer release(false)
		ctx = operation
	}
	runtime, err := s.store.GetTaskRuntime(ctx, taskID)
	if err != nil {
		writeTrashTaskError(w, err)
		return
	}
	taskMu := s.taskTrashLock(taskID)
	s.trashMu.RLock()
	defer s.trashMu.RUnlock()
	taskMu.Lock()
	defer taskMu.Unlock()
	root, sourcePath, err := s.openTaskTrashRoot(ctx, runtime)
	if err != nil {
		writeError(w, http.StatusForbidden, "TRASH_PATH_UNAVAILABLE", err.Error())
		return
	}
	defer root.Close()
	target, targetPath := root, sourcePath
	if req.Destination != "" {
		target, targetPath, err = s.openAuthorizedTrashRoot(req.Destination)
		if err != nil {
			writeError(w, http.StatusForbidden, "TRASH_DESTINATION_UNAVAILABLE", err.Error())
			return
		}
		defer target.Close()
		// Only the source task is locked. Another mirror could immediately
		// remove files restored into its target, even after a later resume.
		tasks, err := s.store.ListTasks(ctx)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "TASKS_LIST_FAILED", "无法检查目标目录的镜像任务，请稍后重试")
			return
		}
		for _, task := range tasks {
			if task.ID == taskID || engine.SyncMode(task.Mode) != engine.ModeMirrorDownload {
				continue
			}
			kind := store.CheckLocalPathConflict(targetPath, resolveCanonicalPathForCompare(task.LocalPath))
			if kind == store.PathConflictDuplicate || kind == store.PathConflictSubdir {
				writeError(w, http.StatusConflict, "TRASH_OTHER_MIRROR", "目标目录受另一个镜像下载任务管理，恢复的文件可能再次被清理。请选择镜像范围外的目录")
				return
			}
		}
	}
	for _, directory := range []string{targetPath, filepath.Clean(req.Destination)} {
		if directory != "." && !safeTrashTarget(filepath.ToSlash(strings.TrimLeft(directory, string(filepath.Separator)))) && directory != string(filepath.Separator) {
			writeError(w, http.StatusBadRequest, "INVALID_TRASH_DESTINATION", "目标目录不能位于回收站或同步临时目录中")
			return
		}
	}
	trash, err := openTrashDirectory(root, fnos.TrashDirName, false)
	if errors.Is(err, fs.ErrNotExist) {
		writeError(w, http.StatusGone, "TRASH_PURGED", "文件已恢复或已被清理")
		return
	}
	if err != nil {
		writeError(w, http.StatusForbidden, "TRASH_PATH_UNAVAILABLE", err.Error())
		return
	}
	defer trash.Close()
	logs, err := s.store.ListTrashLogs(ctx, taskID)
	if err != nil {
		writeTrashTaskError(w, err)
		return
	}
	mode := engine.SyncMode(runtime.Task.Mode)
	// A custom directory deliberately receives filenames only. This lets a
	// caller safely recover entries whose original folders cannot be inferred.
	inMirrorScope := targetPath == sourcePath || strings.HasPrefix(targetPath, strings.TrimRight(sourcePath, "/")+"/")
	if mode == engine.ModeMirrorDownload && inMirrorScope {
		if !req.ConfirmMirror || runtime.Task.Status != engine.StatusPaused {
			writeError(w, http.StatusConflict, "TRASH_MIRROR_PAUSE_REQUIRED", "请先暂停镜像任务并确认风险。恢复后再次运行镜像可能重新清理这些文件")
			return
		}
	}
	results := make([]trashRestoreResult, 0, len(req.Items))
	for _, item := range req.Items {
		result := trashRestoreResult{Path: item.Path}
		_, name, _ := trashPathParts(item.Path)
		original := trashOriginalPath(name, logs[path.Join(fnos.TrashDirName, item.Path)], mode)
		destination := original
		if req.Destination != "" {
			destination = path.Base(original)
			if original == "" {
				destination = path.Base(name)
			}
		}
		if err := ctx.Err(); err != nil {
			result.Error = "恢复已取消"
		} else if !safeTrashTarget(destination) {
			result.Error = "无法确认原路径，请选择授权目录"
		} else if err := restoreTrashFile(ctx, trash, target, item, destination); err != nil {
			result.Error = err.Error()
		} else {
			result.Target = filepath.Join(targetPath, filepath.FromSlash(destination))
		}
		results = append(results, result)
	}
	writeData(w, http.StatusOK, results)
}

func restoreTrashFile(ctx context.Context, trash, target *os.Root, item trashRestoreItem, destination string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, _, valid := trashPathParts(item.Path); !valid || !safeTrashTarget(destination) {
		return errors.New("恢复路径无效")
	}
	from, err := openTrashDirectory(trash, path.Dir(item.Path), false)
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("文件已恢复或已被清理")
	}
	if err != nil {
		return err
	}
	defer from.Close()
	name := path.Base(item.Path)
	info, err := from.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("文件已恢复或已被清理")
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || trashVersion(info) != item.Version {
		return errors.New("回收站文件已变化，请刷新列表")
	}
	to, err := openTrashDirectory(target, path.Dir(destination), true)
	if err != nil {
		return err
	}
	defer to.Close()
	fromDir, err := from.Open(".")
	if err != nil {
		return err
	}
	defer fromDir.Close()
	toDir, err := to.Open(".")
	if err != nil {
		return err
	}
	defer toDir.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	base := path.Base(destination)
	fromFD, toFD := int(fromDir.Fd()), int(toDir.Fd())
	switch err := unix.Renameat2(fromFD, name, toFD, base, unix.RENAME_NOREPLACE); {
	case errors.Is(err, unix.EXDEV):
		return errors.New("所选目标位于另一个卷，请选择同卷目录")
	case errors.Is(err, fs.ErrExist):
		return errors.New("目标存在同名文件，请选择其它目录")
	case err != nil:
		return err
	}
	if restored, err := to.Lstat(base); err == nil && restored.Mode().IsRegular() && os.SameFile(info, restored) {
		return nil
	}
	if err := unix.Renameat2(toFD, base, fromFD, name, unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("恢复时文件发生变化，且无法移回回收站，请检查目标目录: %w", err)
	}
	return errors.New("恢复时文件发生变化，请刷新列表")
}
