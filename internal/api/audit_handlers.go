package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func (s *Server) handleStartTaskAudit(w http.ResponseWriter, r *http.Request) {
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "AUDIT_UNAVAILABLE", "同步运行时尚未就绪，暂时无法执行哈希校验")
		return
	}
	taskID := r.PathValue("id")
	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	var (
		run engine.AuditRun
		err error
	)
	switch mode {
	case "", "full":
		run, err = s.scheduler.StartAudit(r.Context(), taskID, engine.TriggerManual)
	case "sample":
		percent := 0
		if raw := strings.TrimSpace(r.URL.Query().Get("sample_percent")); raw != "" {
			parsed, parseErr := strconv.Atoi(raw)
			if parseErr != nil || parsed < 1 || parsed > 100 {
				writeError(w, http.StatusBadRequest, "INVALID_SAMPLE_PERCENT", "sample_percent 必须为 1 到 100 之间的整数")
				return
			}
			percent = parsed
		}
		if percent == 0 {
			settings, settingsErr := s.store.GetSettings(r.Context())
			if settingsErr != nil {
				writeError(w, http.StatusInternalServerError, "AUDIT_START_FAILED", settingsErr.Error())
				return
			}
			_, percent = settings.EffectiveHashlessAudit()
		}
		run, err = s.scheduler.StartSamplingAudit(r.Context(), taskID, engine.TriggerManual, percent)
	default:
		writeError(w, http.StatusBadRequest, "INVALID_AUDIT_MODE", "mode 仅支持 full 或 sample")
		return
	}
	switch {
	case err == nil:
		writeData(w, http.StatusAccepted, run)
	case errors.Is(err, engine.ErrTaskAlreadyRunning):
		writeError(w, http.StatusConflict, "TASK_BUSY", "任务正在同步或已有哈希校验在运行，请稍后重试")
	case errors.Is(err, engine.ErrAuditUnsupported):
		writeError(w, http.StatusServiceUnavailable, "AUDIT_UNAVAILABLE", "当前存储不支持哈希校验记录")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", "同步任务不存在")
	case errors.Is(err, engine.ErrTaskResolvingConflict):
		writeError(w, http.StatusConflict, "TASK_BUSY", "任务正在处理文件冲突，请稍后重试")
	case errors.Is(err, context.Canceled):
		writeError(w, http.StatusServiceUnavailable, "AUDIT_UNAVAILABLE", "同步运行时已停止")
	default:
		writeError(w, http.StatusInternalServerError, "AUDIT_START_FAILED", err.Error())
	}
}

func (s *Server) handleCancelTaskAudit(w http.ResponseWriter, r *http.Request) {
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "AUDIT_UNAVAILABLE", "同步运行时尚未就绪")
		return
	}
	taskID := r.PathValue("id")
	if err := s.scheduler.CancelAudit(taskID); err != nil {
		switch {
		case errors.Is(err, engine.ErrAuditNotRunning):
			writeError(w, http.StatusConflict, "AUDIT_NOT_RUNNING", "该任务当前没有正在运行的哈希校验")
		default:
			writeError(w, http.StatusInternalServerError, "AUDIT_CANCEL_FAILED", err.Error())
		}
		return
	}
	writeData(w, http.StatusOK, map[string]string{"status": "cancelling", "task_id": taskID})
}

func (s *Server) handleListTaskAudits(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if _, err := s.store.GetTask(r.Context(), taskID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "同步任务不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "AUDIT_LIST_FAILED", err.Error())
		return
	}
	limit := 30
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			writeError(w, http.StatusBadRequest, "INVALID_LIMIT", "limit 必须为 1 到 200 之间的整数")
			return
		}
		limit = parsed
	}
	runs, err := s.store.ListAuditRuns(r.Context(), taskID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "AUDIT_LIST_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, runs)
}

func (s *Server) handleGetAudit(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetAuditRun(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "哈希校验记录不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "AUDIT_READ_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, run)
}

func (s *Server) handleListAuditItems(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	if _, err := s.store.GetAuditRun(r.Context(), runID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "哈希校验记录不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "AUDIT_ITEMS_FAILED", err.Error())
		return
	}
	limit, offset := 50, 0
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 200 {
			writeError(w, http.StatusBadRequest, "INVALID_LIMIT", "limit 必须为 1 到 200 之间的整数")
			return
		}
		limit = parsed
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, "INVALID_OFFSET", "offset 必须为非负整数")
			return
		}
		offset = parsed
	}
	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	switch status {
	case "", "all", engine.AuditItemMatch, engine.AuditItemMismatch, engine.AuditItemUnverifiable, engine.AuditItemSkipped, engine.AuditItemError:
	default:
		writeError(w, http.StatusBadRequest, "INVALID_AUDIT_STATUS", "status 仅支持 match / mismatch / unverifiable / skipped / error")
		return
	}
	page, err := s.store.SearchAuditItems(r.Context(), store.AuditItemFilter{
		RunID: runID, Status: status, Query: r.URL.Query().Get("q"), Limit: limit, Offset: offset,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "AUDIT_ITEMS_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, page)
}
