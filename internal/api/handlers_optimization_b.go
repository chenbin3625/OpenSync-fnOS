package api

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func (s *Server) registerOptimizationBRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/tasks/{id}/plans/{plan}", s.handleTaskPlan)
	mux.HandleFunc("DELETE /api/v1/tasks/{id}/plans/{plan}", s.handleDiscardPlan)
	mux.HandleFunc("POST /api/v1/tasks/{id}/dry-run", s.handleDryRun)
	mux.HandleFunc("POST /api/v1/tasks/{id}/actions/retry", s.handleRetryActions)
	mux.HandleFunc("GET /api/v1/tasks/{id}/file-status", s.handleFileStatus)
}

func (s *Server) handleTaskPlan(w http.ResponseWriter, r *http.Request) {
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "SCHEDULER_UNAVAILABLE", "调度器尚未启动")
		return
	}
	q := r.URL.Query()
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	var export func(engine.DeletePlanItem) error
	var writer *csv.Writer
	startCSV := func() error {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="opensync-plan-`+r.PathValue("plan")+`.csv"`)
		writer = csv.NewWriter(w)
		return writer.Write([]string{"operation", "direction", "path", "target_path", "entry_type", "size", "overwrite", "destination", "reason"})
	}
	if q.Get("format") == "csv" {
		export = func(item engine.DeletePlanItem) error {
			if writer == nil {
				if err := startCSV(); err != nil {
					return err
				}
			}
			size := ""
			if item.SizeKnown {
				size = strconv.FormatInt(item.Size, 10)
			}
			return writer.Write([]string{item.Operation, item.Direction, safePlanCSV(item.Path), safePlanCSV(item.TargetPath),
				string(item.EntryType), size, strconv.FormatBool(item.Overwrite), item.Destination, safePlanCSV(item.Reason)})
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	page, err := s.scheduler.ReadPlan(r.Context(), r.PathValue("id"), r.PathValue("plan"), q.Get("operation"), q.Get("direction"), q.Get("q"), q.Get("directory"), offset, limit, export)
	switch {
	case errors.Is(err, engine.ErrDeletePlanChanged):
		writeError(w, http.StatusGone, "PLAN_EXPIRED", err.Error())
	case err != nil:
		if writer == nil {
			writeError(w, http.StatusInternalServerError, "PLAN_READ_FAILED", err.Error())
		}
	case export != nil:
		if writer == nil {
			_ = startCSV()
		}
		writer.Flush()
	default:
		writeData(w, http.StatusOK, page)
	}
}

func safePlanCSV(value string) string {
	trimmed := strings.TrimLeftFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || r == '\ufeff' })
	if strings.HasPrefix(value, "\t") || strings.HasPrefix(value, "\r") || strings.HasPrefix(value, "\n") || trimmed != "" && strings.ContainsAny(trimmed[:1], "=+-@") {
		return "'" + value
	}
	return value
}

func (s *Server) handleDryRun(w http.ResponseWriter, r *http.Request) {
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "SCHEDULER_UNAVAILABLE", "调度器尚未启动")
		return
	}
	result, err := s.scheduler.PreviewTask(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, context.Canceled):
		writeError(w, http.StatusRequestTimeout, "DRY_RUN_CANCELLED", "试运行已取消")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "TASK_NOT_FOUND", "任务不存在")
	case errors.Is(err, engine.ErrTaskAlreadyRunning):
		writeError(w, http.StatusConflict, "DRY_RUN_BUSY", "已有试运行正在扫描此任务")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "DRY_RUN_FAILED", err.Error())
	default:
		writeData(w, http.StatusOK, result)
	}
}

func (s *Server) handleDiscardPlan(w http.ResponseWriter, r *http.Request) {
	if s.scheduler != nil {
		s.scheduler.DiscardPlan(r.PathValue("id"), r.PathValue("plan"))
	}
	writeData(w, http.StatusOK, true)
}

func (s *Server) handleRetryActions(w http.ResponseWriter, r *http.Request) {
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "SCHEDULER_UNAVAILABLE", "调度器尚未启动")
		return
	}
	var req struct {
		LogIDs []int64 `json:"log_ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if len(req.LogIDs) == 0 || len(req.LogIDs) > 100 {
		writeError(w, http.StatusBadRequest, "INVALID_SELECTION", "请选择 1 至 100 条失败文件记录")
		return
	}
	taskID := r.PathValue("id")
	selected := make(map[string]engine.ActionType)
	for _, id := range req.LogIDs {
		log, err := s.store.RetryableTransferLog(r.Context(), taskID, id)
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusConflict, "STALE_FAILED_FILE", "所选记录已过期、已有更新结果或涉及冲突，请刷新历史")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "RETRY_READ_FAILED", err.Error())
			return
		}
		selected[log.RelPath] = engine.ActionType(log.ActionType)
	}
	if err := s.scheduler.RetryFailedPaths(r.Context(), taskID, selected); err != nil {
		message := err.Error()
		if errors.Is(err, engine.ErrFileRetryBlocked) {
			message = "任务需要先处理暂停、授权、首次保护、审批或中断恢复"
		}
		if errors.Is(err, engine.ErrTaskAlreadyRunning) {
			message = "任务已排队或正在运行"
		}
		writeError(w, http.StatusConflict, "RETRY_START_FAILED", message)
		return
	}
	s.writeTaskRunAccepted(w, taskID, engine.StatusScanning)
}

type fileStatusResponse struct {
	TaskID  string `json:"task_id"`
	Path    string `json:"path"`
	Status  string `json:"status"`
	FreshAt int64  `json:"fresh_at,omitempty"`
	store.PathHistory
	Error        string `json:"error,omitempty"`
	FilterReason string `json:"filter_reason,omitempty"`
}

func (s *Server) handleFileStatus(w http.ResponseWriter, r *http.Request) {
	taskID, rel := r.PathValue("id"), r.URL.Query().Get("path")
	if !fs.ValidPath(rel) || rel == "." || strings.ContainsRune(rel, 0) {
		writeError(w, http.StatusBadRequest, "PATH_REQUIRED", "请提供任务内的相对路径")
		return
	}
	ctx := r.Context()
	spec, err := NewStoreEngineAdapter(s.store, s.cipher, s.factory).GetTaskSpec(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "TASK_NOT_FOUND", "任务不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASK_READ_FAILED", err.Error())
		return
	}
	rel = engine.NormalizeRelPathNFC(rel, spec.NormalizeNFC)
	history, err := s.store.ReadPathHistory(ctx, taskID, rel)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "FILE_HISTORY_FAILED", err.Error())
		return
	}
	response := fileStatusResponse{TaskID: taskID, Path: rel, Status: "not_scanned", PathHistory: history, FreshAt: spec.LastFullScanAt}
	base, local, remote := history.Baseline, history.Local, history.Remote
	entryType := "file"
	var syncedAt int64
	if base != nil {
		syncedAt = base.SyncedAt
		response.FreshAt = max(response.FreshAt, syncedAt)
		response.Status, entryType = "synced", base.EntryType
		if (local == nil || remote == nil) && (local != nil || remote != nil || spec.LastFullScanAt > 0 && spec.LastFullScanAt >= syncedAt) {
			response.Status = "pending"
			if spec.DeletePolicy == engine.DeleteIgnore && !spec.Mode.IsMirror() {
				response.Status = "missing"
			}
		}
	}
	if local != nil {
		entryType = local.EntryType
		if base == nil || local.EntryType != base.EntryType || local.EntryType == "file" && (local.Size != base.Size || local.ModTimeNs != base.LocalModTimeNs) {
			response.Status = "pending"
		}
	}
	if remote != nil {
		entryType = remote.EntryType
		if base == nil || remote.EntryType != base.EntryType || remote.EntryType == "file" && (remote.Size != base.RemoteSize || remote.ModTimeNs != base.RemoteModTimeNs) {
			response.Status = "pending"
		}
	}
	if log := history.Log; log != nil {
		response.FreshAt = max(response.FreshAt, log.CreatedAt)
		if log.CreatedAt >= syncedAt {
			switch log.Status {
			case "failed", "error":
				response.Status, response.Error = "failed", log.ErrorMsg
			case "ok", "success":
				if log.RelPath == rel && log.TargetPath != "" && strings.HasPrefix(log.ActionType, "move_") && base == nil {
					response.Status = "moved"
				}
				if base == nil && (strings.HasPrefix(log.ActionType, "delete_") || log.ActionType == "trash_local") {
					response.Status = "removed"
				}
			}
		}
	}
	if action := history.Action; action != nil {
		response.FreshAt = max(response.FreshAt, action.UpdatedAt)
		if action.UpdatedAt >= syncedAt && (history.Log == nil || action.UpdatedAt > history.Log.CreatedAt || action.RunID == history.Log.RunID) {
			switch action.State {
			case "failed":
				response.Status, response.Error = "failed", action.ErrorMsg
			case "pending", "running":
				response.Status = "pending"
			}
		}
	}
	ignore := engine.NewIgnoreMatcher(append(engine.DefaultIgnoreRules(), spec.IgnoreRules...))
	filter := engine.FileSizeFilter{MinBytes: spec.MinFileSizeBytes, MaxBytes: spec.MaxFileSizeBytes}
	switch {
	case ignore.Match(rel, entryType == "dir") || local == nil && remote == nil && base == nil && ignore.Match(rel, true):
		response.FilterReason = "命中当前忽略规则或类别过滤"
	case local != nil && local.EntryType == "file" && filter.Excludes(local.Size),
		!spec.CryptEnabled && !spec.CompressionEnabled && remote != nil && remote.EntryType == "file" && remote.Size >= 0 && filter.Excludes(remote.Size):
		response.FilterReason = "最近扫描记录的文件大小超出当前过滤范围"
	default:
		driver := provider.DriverType(spec.RemoteDriver)
		if driver.Valid() && !spec.Mode.IsDownload() && local != nil {
			report := engine.PrecheckPaths(driver, spec.RemotePath, []string{rel})
			if len(report.Items) > 0 {
				response.FilterReason = report.Items[0].Reason
			}
		}
	}
	if response.FilterReason != "" {
		response.Status = "ignored"
	}
	writeData(w, http.StatusOK, response)
}
