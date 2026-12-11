package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/filecategory"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/membudget"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const (
	diagnosticsLogTailBytes = 64 * 1024
	maintenanceLoopInterval = 12 * time.Hour
)

var (
	reURLCredentials  = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/@\s"']+?)@`)
	reAuthHeader      = regexp.MustCompile(`(?i)(\bauthorization\s*[:=]\s*["']?(?:bearer|basic)\s+)([^\s"',;}\]]+)`)
	reBearerToken     = regexp.MustCompile(`(?i)(\bbearer\s+)([A-Za-z0-9\-._~+/]+=*)`)
	reCookieKV        = regexp.MustCompile(`(?i)\b(__puus|__pus|__kp|__kps|__ktd|__uid|b-user-id|uid|cid|seid|kid)\s*=\s*([^\s;"',}\]]+)`)
	reCookieHeader    = regexp.MustCompile(`(?i)((?:set-)?cookie\s*[:=]\s*["']?)([^"'\r\n}]+)`)
	reJSONSecretField = regexp.MustCompile(`(?i)(\\?"?\b(?:` + loggedSecretFields + `)\\?"?\s*:\s*\\?")((?:[^"\\]|\\[^"])+)(\\?")`)
	reKVSecretField   = regexp.MustCompile(`(?i)(\b(?:` + loggedSecretFields + `)\s*=\s*["']?)([^\s"',;}\]]+)`)
)

const loggedSecretFields = `access_token|refresh_token|id_token|bearer_token|session_token|session_id|session_key|session_secret|session|master_key|authorization|auth_code|client_secret|secret_access_key|key_pem|key_file_pass|api_token|trim_api_token|auth_token|captcha_token|trust_token|token|web_password|direct_link_key|password|password2|passwd|pass|secret|cookie|cookies|user_finger|device_sign|sub|2fa`

// RegisterPhase3Routes wires Phase 3 task editing, log search, system stats,
// history clearing, diagnostics export, and maintenance cleanup endpoints onto mux.
func (s *Server) RegisterPhase3Routes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/v1/tasks/{id}", s.handleUpdateTask)
	mux.HandleFunc("GET /api/v1/logs/search", s.handleSearchLogs)
	mux.HandleFunc("POST /api/v1/history/clear", s.handleClearHistory)
	mux.HandleFunc("GET /api/v1/system/stats", s.handleSystemStats)
	mux.HandleFunc("GET /api/v1/system/diagnostics", s.handleDiagnosticsExport)
	mux.HandleFunc("POST /api/v1/system/maintenance/cleanup", s.handleMaintenanceCleanup)
}

func (s *Server) handleUpdateTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := s.store.GetTask(r.Context(), id)
	if isNotFound(err) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "同步任务不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASK_READ_FAILED", err.Error())
		return
	}
	origLocalPath, origMode := existing.LocalPath, existing.Mode

	var req struct {
		LocalPath           *string   `json:"local_path"`
		RemotePath          *string   `json:"remote_path"`
		Mode                *string   `json:"mode"`
		Priority            *string   `json:"priority"`
		ConflictPolicy      *string   `json:"conflict_policy"`
		DeletePolicy        *string   `json:"delete_policy"`
		IgnoreRules         *[]string `json:"ignore_rules"`
		ExcludedCategories  *[]string `json:"excluded_categories"`
		WatchEnabled        *bool     `json:"watch_enabled"`
		ScanIntervalSec     *int      `json:"scan_interval_sec"`
		DeltaIntervalSec    *int      `json:"delta_interval_sec"`
		FullScanIntervalSec *int      `json:"full_scan_interval_sec"`
		Concurrency         *int      `json:"concurrency"`
		BandwidthUpKBps     *int      `json:"bandwidth_up_kbps"`
		BandwidthDownKBps   *int      `json:"bandwidth_down_kbps"`
		MinFileSizeBytes    *int64    `json:"min_file_size_bytes"`
		MaxFileSizeBytes    *int64    `json:"max_file_size_bytes"`
		MassDeleteThreshold *float64  `json:"mass_delete_threshold"`
		MassDeleteMinCount  *int      `json:"mass_delete_min_count"`
		DirDeleteMinCount   *int      `json:"dir_delete_min_count"`
		CompressionEnabled  *bool     `json:"compression_enabled"`
		CompressionMode     *string   `json:"compression_mode"`
		CompressionLevel    *int      `json:"compression_level"`
		NormalizeNFC        *bool     `json:"normalize_nfc"`
		Enabled             *bool     `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	if req.RemotePath != nil {
		rp := strings.TrimSpace(*req.RemotePath)
		if rp == "" || !provider.ValidTaskRoot(rp) {
			writeError(w, http.StatusBadRequest, "INVALID_TASK", "远端路径为空或包含不支持的目录段")
			return
		}
		if err := s.validateTaskSMBRoot(r.Context(), existing.RemoteID, rp); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_TASK", err.Error())
			return
		}
		existing.RemotePath = rp
	}
	if req.Mode != nil {
		mode := strings.TrimSpace(*req.Mode)
		switch mode {
		case "upload_only", "download_only", "bidirectional":
			existing.Mode = mode
		default:
			writeError(w, http.StatusBadRequest, "INVALID_MODE", "同步模式仅支持 upload_only / download_only / bidirectional")
			return
		}
	}
	if req.Priority != nil {
		priority, perr := store.NormalizeTaskPriority(*req.Priority)
		if perr != nil {
			writeError(w, http.StatusBadRequest, "INVALID_PRIORITY", perr.Error())
			return
		}
		existing.Priority = priority
	}
	if req.ConflictPolicy != nil {
		cp := strings.TrimSpace(*req.ConflictPolicy)
		if cp != "" {
			switch cp {
			case "keep_both_rename_local", "local_wins", "remote_wins", "skip":
				existing.ConflictPolicy = cp
			default:
				writeError(w, http.StatusBadRequest, "INVALID_CONFLICT_POLICY", "不支持的冲突处理策略")
				return
			}
		}
	}
	if req.DeletePolicy != nil {
		dp := strings.TrimSpace(*req.DeletePolicy)
		if dp != "" {
			switch dp {
			case "propagate", "trash_local", "ignore_delete":
				existing.DeletePolicy = dp
			default:
				writeError(w, http.StatusBadRequest, "INVALID_DELETE_POLICY", "不支持的删除传播策略")
				return
			}
		}
	}
	if req.LocalPath != nil {
		if s.fnosMgr == nil {
			writeError(w, http.StatusInternalServerError, "FNOS_UNAVAILABLE", "fnOS 路径校验器未初始化")
			return
		}
		validLocal, verr := s.fnosMgr.ValidatePath(*req.LocalPath)
		if verr != nil {
			code := http.StatusBadRequest
			if errors.Is(verr, fnos.ErrPathNotAuthorized) {
				code = http.StatusForbidden
			}
			writeError(w, code, "INVALID_LOCAL_PATH", verr.Error())
			return
		}
		existing.LocalPath = validLocal
	}
	// Re-validate overlaps when the folder or mode changes. The cross-remote mode rule
	// only applies to such changes so legacy overlapping tasks stay editable.
	pathOrModeChanged := existing.LocalPath != origLocalPath || existing.Mode != origMode
	if pathOrModeChanged || req.LocalPath != nil {
		if cerr := s.validateTaskLocalPathConflict(r.Context(), existing.RemoteID, existing.LocalPath, existing.Mode, id, pathOrModeChanged); cerr != nil {
			if writeTaskPathConflictError(w, cerr) {
				return
			}
			writeError(w, http.StatusInternalServerError, "TASKS_LIST_FAILED", cerr.Error())
			return
		}
	}
	if req.IgnoreRules != nil {
		if *req.IgnoreRules == nil {
			existing.IgnoreRules = []string{}
		} else {
			rules := make([]string, len(*req.IgnoreRules))
			copy(rules, *req.IgnoreRules)
			existing.IgnoreRules = rules
		}
	}
	if req.ExcludedCategories != nil {
		ids, cerr := filecategory.NormalizeCategories(*req.ExcludedCategories)
		if cerr != nil {
			writeError(w, http.StatusBadRequest, "INVALID_EXCLUDED_CATEGORIES", cerr.Error())
			return
		}
		existing.ExcludedCategories = ids
	}
	if req.WatchEnabled != nil {
		existing.WatchEnabled = *req.WatchEnabled
	}
	if req.ScanIntervalSec != nil {
		if *req.ScanIntervalSec <= 0 {
			existing.ScanIntervalSec = 0
		} else {
			existing.ScanIntervalSec = *req.ScanIntervalSec
		}
	}
	if req.DeltaIntervalSec != nil {
		if *req.DeltaIntervalSec <= 0 {
			existing.DeltaIntervalSec = 0
		} else {
			existing.DeltaIntervalSec = *req.DeltaIntervalSec
		}
	}
	if req.FullScanIntervalSec != nil {
		if *req.FullScanIntervalSec <= 0 {
			existing.FullScanIntervalSec = 0
		} else {
			existing.FullScanIntervalSec = *req.FullScanIntervalSec
		}
	}
	if req.Concurrency != nil {
		c := *req.Concurrency
		if c <= 0 {
			c = 3
		} else if c > 16 {
			c = 16
		}
		existing.Concurrency = c
	}
	if req.BandwidthUpKBps != nil {
		if *req.BandwidthUpKBps < 0 {
			existing.BandwidthUpKBps = 0
		} else {
			existing.BandwidthUpKBps = *req.BandwidthUpKBps
		}
	}
	if req.BandwidthDownKBps != nil {
		if *req.BandwidthDownKBps < 0 {
			existing.BandwidthDownKBps = 0
		} else {
			existing.BandwidthDownKBps = *req.BandwidthDownKBps
		}
	}
	if req.MinFileSizeBytes != nil {
		if *req.MinFileSizeBytes < 0 {
			existing.MinFileSizeBytes = 0
		} else {
			existing.MinFileSizeBytes = *req.MinFileSizeBytes
		}
	}
	if req.MaxFileSizeBytes != nil {
		if *req.MaxFileSizeBytes < 0 {
			existing.MaxFileSizeBytes = 0
		} else {
			existing.MaxFileSizeBytes = *req.MaxFileSizeBytes
		}
	}
	if existing.MaxFileSizeBytes > 0 && existing.MinFileSizeBytes > existing.MaxFileSizeBytes {
		existing.MinFileSizeBytes = existing.MaxFileSizeBytes
	}
	if req.MassDeleteThreshold != nil {
		th := *req.MassDeleteThreshold
		if th <= 0 {
			th = 0.5
		} else if th > 1.0 {
			th = 1.0
		}
		existing.MassDeleteThreshold = th
	}
	if req.MassDeleteMinCount != nil {
		if *req.MassDeleteMinCount < 0 {
			writeError(w, http.StatusBadRequest, "INVALID_TASK", "批量删除熔断最小数量不能为负数")
			return
		}
		existing.MassDeleteMinCount = *req.MassDeleteMinCount
	}
	if req.DirDeleteMinCount != nil {
		if *req.DirDeleteMinCount < 0 {
			writeError(w, http.StatusBadRequest, "INVALID_TASK", "整目录删除保护最小文件数不能为负数")
			return
		}
		existing.DirDeleteMinCount = *req.DirDeleteMinCount
	}
	if req.CompressionEnabled != nil {
		existing.CompressionEnabled = *req.CompressionEnabled
	}
	if req.CompressionMode != nil {
		existing.CompressionMode = strings.TrimSpace(*req.CompressionMode)
	}
	if req.CompressionLevel != nil {
		existing.CompressionLevel = *req.CompressionLevel
	}
	if req.NormalizeNFC != nil {
		existing.NormalizeNFC = *req.NormalizeNFC
	}
	if err := s.validateTaskCompression(r.Context(), existing.RemoteID, existing.CompressionEnabled); err != nil {
		writeError(w, http.StatusBadRequest, "COMPRESSION_UNSUPPORTED", err.Error())
		return
	}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}

	update := func() error { return s.store.UpdateTask(r.Context(), existing) }
	if s.scheduler == nil {
		err = update()
	} else {
		err = s.scheduler.UpdateTaskConfig(id, update)
	}
	if err != nil {
		if errors.Is(err, engine.ErrTaskAlreadyRunning) {
			writeError(w, http.StatusConflict, "TASK_ALREADY_RUNNING", "请等待当前同步结束后再编辑任务")
			return
		}
		if errors.Is(err, store.ErrCompressionLayoutLocked) {
			writeError(w, http.StatusConflict, "COMPRESSION_LAYOUT_LOCKED", "任务已经同步过，不能在压缩与非压缩布局之间切换；请新建任务")
			return
		}
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "同步任务不存在")
			return
		}
		if writeTaskPathConflictError(w, err) {
			return
		}
		writeError(w, http.StatusBadRequest, "TASK_UPDATE_FAILED", err.Error())
		return
	}

	updated, err := s.store.GetTask(r.Context(), id)
	if err != nil {
		updated = existing
	}

	if s.scheduler != nil {
		_ = s.scheduler.ReloadTasks(context.Background())
	}
	if s.wsHub != nil {
		s.wsHub.Broadcast("task.state", map[string]any{
			"task_id": updated.ID,
			"status":  updated.Status,
			"enabled": updated.Enabled,
		})
	}
	writeData(w, http.StatusOK, updated)
}

func (s *Server) handleSearchLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	beforeID, _ := strconv.ParseInt(strings.TrimSpace(q.Get("before_id")), 10, 64)
	limit, _ := strconv.Atoi(strings.TrimSpace(q.Get("limit")))

	page, err := s.store.SearchTransferLogs(r.Context(), store.LogFilter{
		TaskID:     strings.TrimSpace(q.Get("task_id")),
		RemoteID:   strings.TrimSpace(q.Get("remote_id")),
		ActionType: strings.TrimSpace(q.Get("action_type")),
		Status:     strings.TrimSpace(q.Get("status")),
		Query:      strings.TrimSpace(q.Get("q")),
		BeforeID:   beforeID,
		Limit:      limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "LOGS_SEARCH_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, page)
}

func (s *Server) handleClearHistory(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind       string `json:"kind"`
		RemoteID   string `json:"remote_id"`
		TaskID     string `json:"task_id"`
		ActionType string `json:"action_type"`
		Status     string `json:"status"`
		Query      string `json:"q"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "清除历史记录的请求格式无效")
		return
	}

	var deleted int64
	var err error
	switch req.Kind {
	case "logs":
		deleted, err = s.store.ClearTransferLogs(r.Context(), store.LogFilter{
			RemoteID: req.RemoteID, TaskID: req.TaskID, ActionType: req.ActionType,
			Status: req.Status, Query: req.Query,
		})
	case "runs":
		if req.ActionType != "" || req.Status != "" || req.Query != "" {
			writeError(w, http.StatusBadRequest, "INVALID_HISTORY_FILTER", "执行批次仅支持按连接和任务筛选")
			return
		}
		deleted, err = s.store.ClearSyncRuns(r.Context(), strings.TrimSpace(req.TaskID), strings.TrimSpace(req.RemoteID))
	default:
		writeError(w, http.StatusBadRequest, "INVALID_HISTORY_KIND", "请选择要清除的历史记录类型")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "HISTORY_CLEAR_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]int64{"deleted": deleted})
}

func (s *Server) handleSystemStats(w http.ResponseWriter, r *http.Request) {
	today, err := s.store.TodayTransferStats(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "STATS_READ_FAILED", err.Error())
		return
	}
	todayByRemote, err := s.store.TodayTransferStatsByRemote(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "STATS_BY_REMOTE_FAILED", err.Error())
		return
	}
	remotesSummary, err := s.store.GetRemotesSummary(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "REMOTES_SUMMARY_FAILED", err.Error())
		return
	}
	openConflictsByRemote, err := s.store.OpenConflictsByRemote(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CONFLICTS_BY_REMOTE_FAILED", err.Error())
		return
	}
	watchUsed, watchLimit := s.currentWatchStats()

	writeData(w, http.StatusOK, map[string]any{
		"today":                    today,
		"today_by_remote":          todayByRemote,
		"open_conflicts_by_remote": openConflictsByRemote,
		"watch_used":               watchUsed,
		"watch_limit":              watchLimit,
		"remotes_summary":          remotesSummary,
		"memory_budget":            membudget.Global().Stats(),
	})
}

func (s *Server) currentWatchStats() (used int, limit int) {
	if s.scheduler != nil {
		used, limit = s.scheduler.WatchStats()
	}
	if limit == 0 {
		limit = fnos.ReadInotifyInfo().MaxUserWatches
	}
	return used, limit
}

func (s *Server) handleDiagnosticsExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	dbStats, err := s.store.Stats(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	settings.ProxyURL = redactURLCredentials(settings.ProxyURL)

	remotes, err := s.store.ListRemotes(ctx, s.cipher)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	redactedRemotes := make([]store.Remote, 0, len(remotes))
	for _, rm := range remotes {
		redactedRemotes = append(redactedRemotes, sanitizeRemoteForDiagnostics(rm))
	}

	tasks, err := s.store.ListTasks(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	for i := range tasks {
		tasks[i].LastError = redactSecretsText(tasks[i].LastError)
	}

	recentRuns, err := s.store.ListRecentRunsAll(ctx, 30)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	for i := range recentRuns {
		recentRuns[i].ErrorSummary = redactSecretsText(recentRuns[i].ErrorSummary)
	}

	openConflicts, err := s.store.ListConflicts(ctx, "open", "", 200)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}

	errorPage, err := s.store.SearchTransferLogs(ctx, store.LogFilter{
		Status: "failed",
		Limit:  200,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	for i := range errorPage.Items {
		errorPage.Items[i].ErrorMsg = redactSecretsText(errorPage.Items[i].ErrorMsg)
	}

	watchUsed, watchLimit := s.currentWatchStats()
	var fnosSnap any
	if s.fnosMgr != nil {
		fnosSnap = s.fnosMgr.Snapshot()
	}
	systemDoc := map[string]any{
		"generated_at": time.Now().UTC().Format(time.RFC3339),
		"version":      config.Version,
		"commit":       config.Commit,
		"build_time":   config.BuildTime,
		"go_version":   runtime.Version(),
		"os":           runtime.GOOS,
		"arch":         runtime.GOARCH,
		"dev_mode":     s.devMode,
		"uptime_sec":   int64(time.Since(s.startedAt).Seconds()),
		"fnos":         fnosSnap,
		"db":           dbStats,
		"watch_stats": map[string]int{
			"watch_used":  watchUsed,
			"watch_limit": watchLimit,
		},
		"memory_budget": membudget.Global().Stats(),
	}

	appLogTail := readAppLogTail(diagnosticsLogTailBytes)

	type zipPayload struct {
		name    string
		content []byte
	}
	entries := make([]zipPayload, 0, 8)
	appendJSON := func(name string, v any) error {
		raw, merr := json.MarshalIndent(v, "", "  ")
		if merr != nil {
			return fmt.Errorf("marshal %s: %w", name, merr)
		}
		scrubbed := redactSecretsText(string(raw))
		entries = append(entries, zipPayload{name: name, content: []byte(scrubbed + "\n")})
		return nil
	}

	if err := appendJSON("system.json", systemDoc); err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	if err := appendJSON("settings.json", settings); err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	if err := appendJSON("remotes.json", redactedRemotes); err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	if err := appendJSON("tasks.json", tasks); err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	if err := appendJSON("recent_runs.json", recentRuns); err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	if err := appendJSON("open_conflicts.json", openConflicts); err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	if err := appendJSON("recent_errors.json", errorPage.Items); err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_FAILED", err.Error())
		return
	}
	entries = append(entries, zipPayload{
		name:    "app_log_tail.txt",
		content: []byte(redactSecretsText(appLogTail)),
	})

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	now := time.Now()
	for _, item := range entries {
		hdr := &zip.FileHeader{
			Name:     item.name,
			Method:   zip.Deflate,
			Modified: now,
		}
		fw, cerr := zw.CreateHeader(hdr)
		if cerr != nil {
			_ = zw.Close()
			writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_ZIP_FAILED", cerr.Error())
			return
		}
		if _, werr := fw.Write(item.content); werr != nil {
			_ = zw.Close()
			writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_ZIP_FAILED", werr.Error())
			return
		}
	}
	if err := zw.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, "DIAGNOSTICS_ZIP_FAILED", err.Error())
		return
	}

	filename := fmt.Sprintf("opensync-diagnostics-%s.zip", now.Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleMaintenanceCleanup(w http.ResponseWriter, r *http.Request) {
	logsDeleted, runsDeleted, trashDeleted, versionsDeleted, err := s.RunMaintenanceCleanup(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "MAINTENANCE_CLEANUP_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]any{
		"logs_deleted":       logsDeleted,
		"runs_deleted":       runsDeleted,
		"trash_dirs_deleted": trashDeleted,
		"versions_deleted":   versionsDeleted,
	})
}

// RunMaintenanceCleanup executes SQLite log/run retention pruning and local .opensync_trash
// cleanup across all configured sync task roots.
func (s *Server) RunMaintenanceCleanup(ctx context.Context) (logsDeleted int64, runsDeleted int64, trashDeleted, versionsDeleted int, err error) {
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("load settings for cleanup: %w", err)
	}
	if settings.LogRetentionDays < 1 {
		settings.LogRetentionDays = 30
	}
	if settings.TrashRetentionDays < 1 {
		settings.TrashRetentionDays = 14
	}
	if settings.LogRetentionMaxEntries < 5 {
		settings.LogRetentionMaxEntries = 100000
	} else if settings.LogRetentionMaxEntries > 100000 {
		settings.LogRetentionMaxEntries = 100000
	}

	logsDeleted, runsDeleted, err = s.store.CleanupOldRecords(ctx, settings.LogRetentionDays, settings.LogRetentionMaxEntries)
	if err != nil {
		return 0, 0, 0, 0, err
	}

	if keys, pruneErr := s.store.PruneFileVersions(ctx, settings.VersionRetentionDays, settings.VersionMaxPerPath, time.Now()); pruneErr != nil {
		return logsDeleted, runsDeleted, 0, 0, fmt.Errorf("prune file versions: %w", pruneErr)
	} else {
		versionsDeleted = len(keys)
		if s.versions != nil {
			s.versions.SecureDeleteKeys(keys)
		}
	}

	tasks, err := s.store.ListTasks(ctx)
	if err != nil {
		return logsDeleted, runsDeleted, 0, versionsDeleted, fmt.Errorf("list tasks for trash cleanup: %w", err)
	}
	roots := make([]string, 0, len(tasks))
	for _, t := range tasks {
		if s.fnosMgr == nil {
			break
		}
		if info, err := os.Lstat(t.LocalPath); err == nil && info.IsDir() {
			if p, err := s.fnosMgr.ValidatePath(t.LocalPath); err == nil {
				roots = append(roots, p)
			}
		}
	}

	trashDeleted, err = fnos.CleanupTrashDirs(roots, settings.TrashRetentionDays)
	if err != nil {
		return logsDeleted, runsDeleted, trashDeleted, versionsDeleted, err
	}
	return logsDeleted, runsDeleted, trashDeleted, versionsDeleted, nil
}

// StartMaintenanceLoop launches a background goroutine that invokes RunMaintenanceCleanup
// every 12 hours until ctx is canceled.
func (s *Server) StartMaintenanceLoop(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		ticker := time.NewTicker(maintenanceLoopInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
				logsDel, runsDel, trashDel, versionsDel, err := s.RunMaintenanceCleanup(runCtx)
				cancel()
				if err != nil {
					slog.Warn("scheduled maintenance cleanup failed", "err", err)
					continue
				}
				if logsDel > 0 || runsDel > 0 || trashDel > 0 || versionsDel > 0 {
					slog.Info("scheduled maintenance cleanup completed",
						"logs_deleted", logsDel,
						"runs_deleted", runsDel,
						"trash_dirs_deleted", trashDel,
						"versions_deleted", versionsDel,
					)
				}
			}
		}
	}()
}

func sanitizeRemoteForDiagnostics(rm store.Remote) store.Remote {
	masked := store.MaskRemoteSecrets(rm)
	masked.ProxyURL = redactURLCredentials(masked.ProxyURL)
	masked.LastError = redactSecretsText(masked.LastError)

	if len(masked.Config) > 0 {
		clean := make(map[string]string, len(masked.Config))
		for k, v := range masked.Config {
			if (store.IsRemoteSecretKey(k) || isSecretKeyName(k)) && v != "" {
				clean[k] = "********"
			} else {
				clean[k] = redactSecretsText(v)
			}
		}
		masked.Config = clean
	}
	if len(masked.CryptConfig) > 0 {
		clean := make(map[string]string, len(masked.CryptConfig))
		for k, v := range masked.CryptConfig {
			if (store.IsRemoteSecretKey(k) || isSecretKeyName(k)) && v != "" {
				clean[k] = "********"
			} else {
				clean[k] = redactSecretsText(v)
			}
		}
		masked.CryptConfig = clean
	}
	return masked
}

func isSecretKeyName(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	switch k {
	case "auth_flow", "auth_mode", "token_expires_at", "captcha_token_expires_at", "password_obscured":
		return false
	case "session", "code", "signature":
		return true
	}
	for _, needle := range []string{"pass", "secret", "token", "cookie", "auth", "key", "cred"} {
		if strings.Contains(k, needle) {
			return true
		}
	}
	return false
}

func redactURLCredentials(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw
	}
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.User != nil {
		var b strings.Builder
		b.WriteString(u.Scheme)
		b.WriteString("://***:***@")
		b.WriteString(u.Host)
		b.WriteString(u.EscapedPath())
		appendRedactedURLParts(&b, u)
		return b.String()
	}
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" {
		if u.User != nil {
			u.User = url.UserPassword("***", "***")
		}
		var b strings.Builder
		b.WriteString(u.Scheme)
		b.WriteString("://")
		b.WriteString(u.Host)
		b.WriteString(u.EscapedPath())
		appendRedactedURLParts(&b, u)
		return b.String()
	}
	return reURLCredentials.ReplaceAllString(raw, "${1}***:***@")
}

func appendRedactedURLParts(b *strings.Builder, u *url.URL) {
	if u.RawQuery != "" {
		q := u.Query()
		for key, values := range q {
			if isSecretKeyName(key) {
				for i := range values {
					values[i] = "[REDACTED]"
				}
				q[key] = values
			}
		}
		b.WriteByte('?')
		b.WriteString(q.Encode())
	}
	if u.Fragment != "" {
		b.WriteString("#[REDACTED]")
	}
}

func redactSecretsText(s string) string {
	if s == "" {
		return ""
	}
	s = reURLCredentials.ReplaceAllString(s, "${1}***:***@")
	s = reAuthHeader.ReplaceAllString(s, "${1}[REDACTED]")
	s = reBearerToken.ReplaceAllString(s, "${1}[REDACTED]")
	s = reCookieKV.ReplaceAllString(s, "${1}=[REDACTED]")
	s = reJSONSecretField.ReplaceAllString(s, `${1}********${3}`)
	s = reKVSecretField.ReplaceAllString(s, "${1}********")
	s = reCookieHeader.ReplaceAllString(s, "${1}[REDACTED]")
	return s
}

func readAppLogTail(maxBytes int64) string {
	pkgVar := strings.TrimSpace(os.Getenv("TRIM_PKGVAR"))
	if pkgVar == "" {
		return "(app.log unavailable: TRIM_PKGVAR not set)\n"
	}
	logPath := filepath.Join(pkgVar, "logs", "app.log")
	f, err := os.Open(logPath)
	if err != nil {
		return fmt.Sprintf("(app.log unavailable: %v)\n", err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return fmt.Sprintf("(app.log stat failed: %v)\n", err)
	}
	if fi.Size() > maxBytes {
		if _, serr := f.Seek(fi.Size()-maxBytes, io.SeekStart); serr != nil {
			return fmt.Sprintf("(app.log seek failed: %v)\n", serr)
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return fmt.Sprintf("(app.log read failed: %v)\n", err)
	}
	return string(data)
}
