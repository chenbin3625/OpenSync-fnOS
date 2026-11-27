package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/fn-cloudsync/fn-cloudsync/internal/config"
	"github.com/fn-cloudsync/fn-cloudsync/internal/engine"
	"github.com/fn-cloudsync/fn-cloudsync/internal/fnos"
	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
	"github.com/fn-cloudsync/fn-cloudsync/internal/provider/pan123"
	"github.com/fn-cloudsync/fn-cloudsync/internal/provider/quark"
	"github.com/fn-cloudsync/fn-cloudsync/internal/provider/s3"
	"github.com/fn-cloudsync/fn-cloudsync/internal/store"
	"github.com/fn-cloudsync/fn-cloudsync/internal/webui"
)

// Server wires HTTP REST endpoints, WebSocket hub, and embedded React/Semi SPA.
type Server struct {
	devMode       bool
	gatewayPrefix string
	startedAt     time.Time
	store         *store.Store
	cipher        *config.Cipher
	fnosMgr       *fnos.Manager
	wsHub         *WSHub
	factory       *provider.Factory
	scheduler     *engine.Scheduler
	oauthSessions *oauthSessionStore

	// Optional test hooks for injecting mock upstream URLs without exposing SSRF parameters.
	quarkVerifyConfigHook   func(*quark.Config)
	quarkQRStartFn          func(ctx context.Context, cfg quark.Config) (*quark.QRAuthSession, error)
	pan123VerifyOptionsHook func(*pan123.Options)
	sftpHostKeyFn           func(ctx context.Context, host, port string) (provider.SFTPHostKeyResult, error)
	s3VerifyOptionsHook     func(*s3.Options)
}

// NewServer constructs an HTTP API server.
func NewServer(devMode bool, gatewayPrefix string, st *store.Store, cipher *config.Cipher, fnosMgr *fnos.Manager) *Server {
	return &Server{
		devMode:       devMode,
		gatewayPrefix: gatewayPrefix,
		startedAt:     time.Now(),
		store:         st,
		cipher:        cipher,
		fnosMgr:       fnosMgr,
		wsHub:         NewWSHub(),
		oauthSessions: newOAuthSessionStore(),
	}
}

// WSHub exposes the server's WebSocket hub so the sync scheduler can broadcast live events.
func (s *Server) WSHub() *WSHub {
	return s.wsHub
}

// SetRuntime attaches the Phase 1 provider Factory and sync Scheduler.
func (s *Server) SetRuntime(factory *provider.Factory, scheduler *engine.Scheduler) {
	s.factory = factory
	s.scheduler = scheduler
}

// Close releases background WebSocket and auth session resources.
func (s *Server) Close() {
	if s.oauthSessions != nil {
		s.oauthSessions.Close()
	}
	if s.wsHub != nil {
		s.wsHub.Close()
	}
}

// Handler returns the root http.Handler with gateway prefix stripping and admin guard.
func (s *Server) Handler() http.Handler {
	root := http.NewServeMux()

	// Unauthenticated liveness probe for local socket health checks.
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeData(w, http.StatusOK, map[string]any{
			"status":     "ok",
			"version":    config.Version,
			"uptime_sec": int64(time.Since(s.startedAt).Seconds()),
		})
	})

	protected := http.NewServeMux()
	// System & Phase 0 fnOS hardware verification endpoints
	protected.HandleFunc("GET /api/v1/system/info", s.handleSystemInfo)
	protected.HandleFunc("GET /api/v1/system/folders", s.handleSystemFolders)
	protected.HandleFunc("POST /api/v1/system/folders/probe", s.handleFolderProbe)
	protected.HandleFunc("GET /api/v1/system/settings", s.handleGetSettings)
	protected.HandleFunc("PUT /api/v1/system/settings", s.handlePutSettings)
	protected.HandleFunc("POST /api/v1/system/proxy/test", s.handleProxyTest)

	// Remotes CRUD, connectivity testing, remote browsing & OAuth/Cookie verification
	protected.HandleFunc("GET /api/v1/remotes", s.handleListRemotes)
	protected.HandleFunc("POST /api/v1/remotes", s.handleCreateRemote)
	protected.HandleFunc("PUT /api/v1/remotes/{id}", s.handleUpdateRemote)
	protected.HandleFunc("DELETE /api/v1/remotes/{id}", s.handleDeleteRemote)
	protected.HandleFunc("POST /api/v1/remotes/{id}/test", s.handleTestRemote)
	protected.HandleFunc("POST /api/v1/remotes/{id}/pause", s.handlePauseRemote)
	protected.HandleFunc("POST /api/v1/remotes/{id}/resume", s.handleResumeRemote)
	protected.HandleFunc("POST /api/v1/remotes/{id}/run", s.handleRunRemote)
	protected.HandleFunc("GET /api/v1/remotes/{id}/browse", s.handleBrowseRemote)
	protected.HandleFunc("POST /api/v1/remotes/oauth/onedrive/device", s.handleOneDriveStartDevice)
	protected.HandleFunc("GET /api/v1/remotes/oauth/onedrive/device/{sid}", s.handleOneDrivePollDevice)
	protected.HandleFunc("POST /api/v1/remotes/oauth/onedrive/auth-url", s.handleOneDriveAuthURL)
	protected.HandleFunc("POST /api/v1/remotes/oauth/onedrive/exchange", s.handleOneDriveExchange)
	protected.HandleFunc("POST /api/v1/remotes/oauth/gdrive/auth-url", s.handleGDriveAuthURL)
	protected.HandleFunc("POST /api/v1/remotes/oauth/gdrive/exchange", s.handleGDriveExchange)
	protected.HandleFunc("POST /api/v1/remotes/quark/verify", s.handleQuarkVerify)
	protected.HandleFunc("POST /api/v1/remotes/quark/qr/start", s.handleQuarkQRStart)
	protected.HandleFunc("GET /api/v1/remotes/quark/qr/{sid}", s.handleQuarkQRPoll)
	protected.HandleFunc("DELETE /api/v1/remotes/quark/qr/{sid}", s.handleQuarkQRCancel)
	protected.HandleFunc("POST /api/v1/remotes/pan123/verify", s.handlePan123Verify)
	protected.HandleFunc("POST /api/v1/remotes/sftp/hostkey", s.handleSFTPFetchHostKey)
	protected.HandleFunc("POST /api/v1/remotes/s3/verify", s.handleS3Verify)

	// Tasks CRUD & runtime controls
	protected.HandleFunc("GET /api/v1/tasks", s.handleListTasks)
	protected.HandleFunc("POST /api/v1/tasks", s.handleCreateTask)
	protected.HandleFunc("DELETE /api/v1/tasks/{id}", s.handleDeleteTask)
	protected.HandleFunc("POST /api/v1/tasks/{id}/run", s.handleRunTask)
	protected.HandleFunc("POST /api/v1/tasks/{id}/pause", s.handlePauseTask)
	protected.HandleFunc("POST /api/v1/tasks/{id}/resume", s.handleResumeTask)
	protected.HandleFunc("POST /api/v1/tasks/{id}/rescan", s.handleRescanTask)
	protected.HandleFunc("POST /api/v1/tasks/{id}/circuit/approve", s.handleApproveCircuit)
	protected.HandleFunc("GET /api/v1/tasks/{id}/runs", s.handleListTaskRuns)
	protected.HandleFunc("GET /api/v1/runs", s.handleListRuns)

	// Conflicts, logs & live transfer snapshots
	protected.HandleFunc("GET /api/v1/conflicts", s.handleListConflicts)
	protected.HandleFunc("GET /api/v1/conflicts/search", s.handleSearchConflicts)
	protected.HandleFunc("POST /api/v1/conflicts/{id}/resolve", s.handleResolveConflict)
	protected.HandleFunc("GET /api/v1/logs", s.handleListLogs)
	protected.HandleFunc("GET /api/v1/transfers/active", s.handleActiveTransfers)

	// Phase 3 endpoints (task editing, log search, today stats, redacted diagnostics zip, maintenance cleanup)
	s.RegisterPhase3Routes(protected)

	// P1 endpoints (task action history, Google Drive web OAuth callback)
	s.RegisterP1Routes(protected)

	// Real-time WebSocket stream
	protected.Handle("GET /api/v1/ws", s.wsHub)

	// Embedded React + Semi Design SPA
	protected.Handle("/", webui.Handler())

	root.Handle("/", AdminOnlyMiddleware(s.devMode)(protected))

	return StripGatewayPrefix(s.gatewayPrefix)(root)
}

func (s *Server) handleSystemInfo(w http.ResponseWriter, r *http.Request) {
	dbStats, err := s.store.Stats(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]any{
		"version":         config.Version,
		"commit":          config.Commit,
		"build_time":      config.BuildTime,
		"go_version":      runtime.Version(),
		"os":              runtime.GOOS,
		"arch":            runtime.GOARCH,
		"dev_mode":        s.devMode,
		"uptime_sec":      int64(time.Since(s.startedAt).Seconds()),
		"ws_clients":      s.wsHub.ClientCount(),
		"gateway":         ExtractGatewayIdentity(r),
		"fnos":            s.fnosMgr.Snapshot(),
		"db":                dbStats,
		"supported_drivers": []string{"webdav", "quark", "uc", "pan123", "onedrive", "gdrive", "sftp", "smb", "s3"},
	})
}

func (s *Server) handleSystemFolders(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	entries, err := s.fnosMgr.ListFolders(path)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, fnos.ErrPathNotAuthorized) {
			code = http.StatusForbidden
		}
		writeError(w, code, "FOLDER_LIST_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]any{
		"path":    path,
		"entries": entries,
	})
}

func (s *Server) handleFolderProbe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	res := s.fnosMgr.ProbeFolder(req.Path)
	writeData(w, http.StatusOK, res)
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "SETTINGS_READ_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, settings)
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var settings config.AppSettings
	if err := json.NewDecoder(r.Body).Decode(&settings); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if settings.ProxyURL != "" {
		if _, err := url.ParseRequestURI(settings.ProxyURL); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", "代理地址格式不正确，例如 http://127.0.0.1:7890 或 socks5://127.0.0.1:7891")
			return
		}
	}
	if settings.BandwidthSchedule != nil {
		if settings.BandwidthSchedule.StartHour < 0 || settings.BandwidthSchedule.StartHour > 23 ||
			settings.BandwidthSchedule.EndHour < 0 || settings.BandwidthSchedule.EndHour > 23 {
			writeError(w, http.StatusBadRequest, "INVALID_BANDWIDTH_SCHEDULE", "定时限速时间段的小时数必须在 0-23 之间")
			return
		}
		if settings.BandwidthSchedule.UpKBps < 0 {
			settings.BandwidthSchedule.UpKBps = 0
		}
		if settings.BandwidthSchedule.DownKBps < 0 {
			settings.BandwidthSchedule.DownKBps = 0
		}
	}
	if settings.LogRetentionDays < 1 {
		settings.LogRetentionDays = 30
	}
	if settings.TrashRetentionDays < 1 {
		settings.TrashRetentionDays = 14
	}
	if err := s.store.SaveSettings(r.Context(), settings); err != nil {
		writeError(w, http.StatusInternalServerError, "SETTINGS_SAVE_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, settings)
}

func (s *Server) handleProxyTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProxyURL string `json:"proxy_url"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	proxyURL := strings.TrimSpace(req.ProxyURL)
	if proxyURL == "" {
		if settings, err := s.store.GetSettings(r.Context()); err == nil {
			proxyURL = settings.ProxyURL
		}
	}

	transport := &http.Transport{
		TLSHandshakeTimeout: 6 * time.Second,
	}
	if proxyURL != "" && proxyURL != "direct" {
		parsed, err := url.Parse(proxyURL)
		if err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
			return
		}
		transport.Proxy = http.ProxyURL(parsed)
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   8 * time.Second,
	}

	targets := []struct {
		Name string
		URL  string
	}{
		{Name: "OneDrive (Microsoft Graph)", URL: "https://graph.microsoft.com/v1.0/$metadata"},
		{Name: "Google Drive (Google APIs)", URL: "https://www.googleapis.com/discovery/v1/apis/drive/v3/rest"},
		{Name: "Quark Pan", URL: "https://drive-pc.quark.cn/"},
	}

	type targetResult struct {
		Name       string `json:"name"`
		URL        string `json:"url"`
		Reachable  bool   `json:"reachable"`
		StatusCode int    `json:"status_code,omitempty"`
		LatencyMs  int64  `json:"latency_ms"`
		Error      string `json:"error,omitempty"`
	}

	results := make([]targetResult, 0, len(targets))
	for _, t := range targets {
		start := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		httpReq, _ := http.NewRequestWithContext(ctx, http.MethodHead, t.URL, nil)
		resp, err := client.Do(httpReq)
		cancel()
		tr := targetResult{
			Name:      t.Name,
			URL:       t.URL,
			LatencyMs: time.Since(start).Milliseconds(),
		}
		if err != nil {
			tr.Error = err.Error()
		} else {
			tr.Reachable = true
			tr.StatusCode = resp.StatusCode
			_ = resp.Body.Close()
		}
		results = append(results, tr)
	}

	writeData(w, http.StatusOK, map[string]any{
		"proxy_url": proxyURL,
		"results":   results,
	})
}

func (s *Server) handleListRemotes(w http.ResponseWriter, r *http.Request) {
	remotes, err := s.store.ListRemotes(r.Context(), s.cipher)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "REMOTES_LIST_FAILED", err.Error())
		return
	}
	masked := make([]store.Remote, 0, len(remotes))
	for _, rm := range remotes {
		masked = append(masked, store.MaskRemoteSecrets(rm))
	}
	writeData(w, http.StatusOK, masked)
}

func (s *Server) handleCreateRemote(w http.ResponseWriter, r *http.Request) {
	var rawReq struct {
		Name               string            `json:"name"`
		Driver             string            `json:"driver"`
		Config             map[string]string `json:"config"`
		ProxyURL           string            `json:"proxy_url"`
		CryptEnabled       bool              `json:"crypt_enabled"`
		CryptConfig        map[string]string `json:"crypt_config"`
		RateLimitQPS       float64           `json:"rate_limit_qps"`
		PollingIntervalSec *int              `json:"polling_interval_sec"`
		BandwidthUpKBps    *int              `json:"bandwidth_up_kbps"`
		BandwidthDownKBps  *int              `json:"bandwidth_down_kbps"`
		ScheduleEnabled    bool              `json:"schedule_enabled"`
		ScheduleGrid       json.RawMessage   `json:"schedule_grid"`
	}
	if err := json.NewDecoder(r.Body).Decode(&rawReq); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	pollingInterval := 120
	if rawReq.PollingIntervalSec != nil {
		if *rawReq.PollingIntervalSec < 30 {
			writeError(w, http.StatusBadRequest, "INVALID_POLLING_INTERVAL", "轮询间隔不能小于 30 秒")
			return
		}
		pollingInterval = *rawReq.PollingIntervalSec
	}
	bwUp := 0
	if rawReq.BandwidthUpKBps != nil {
		if *rawReq.BandwidthUpKBps < 0 {
			writeError(w, http.StatusBadRequest, "INVALID_BANDWIDTH", "上传限速不能为负数")
			return
		}
		bwUp = *rawReq.BandwidthUpKBps
	}
	bwDown := 0
	if rawReq.BandwidthDownKBps != nil {
		if *rawReq.BandwidthDownKBps < 0 {
			writeError(w, http.StatusBadRequest, "INVALID_BANDWIDTH", "下载限速不能为负数")
			return
		}
		bwDown = *rawReq.BandwidthDownKBps
	}
	var schedGrid [][]bool
	if trimmedGrid := strings.TrimSpace(string(rawReq.ScheduleGrid)); trimmedGrid != "" && trimmedGrid != "null" {
		if err := json.Unmarshal([]byte(trimmedGrid), &schedGrid); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_SCHEDULE_GRID", "排程网格格式不正确")
			return
		}
		if err := store.ValidateScheduleGrid(schedGrid); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_SCHEDULE_GRID", err.Error())
			return
		}
	}

	req := store.Remote{
		Name:               strings.TrimSpace(rawReq.Name),
		Driver:             strings.ToLower(strings.TrimSpace(rawReq.Driver)),
		Config:             rawReq.Config,
		ProxyURL:           strings.TrimSpace(rawReq.ProxyURL),
		CryptEnabled:       rawReq.CryptEnabled,
		CryptConfig:        rawReq.CryptConfig,
		RateLimitQPS:       rawReq.RateLimitQPS,
		PollingIntervalSec: pollingInterval,
		BandwidthUpKBps:    bwUp,
		BandwidthDownKBps:  bwDown,
		ScheduleEnabled:    rawReq.ScheduleEnabled,
		ScheduleGrid:       schedGrid,
	}
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "INVALID_NAME", "网盘名称不能为空")
		return
	}
	if req.Config == nil {
		req.Config = map[string]string{}
	}
	switch req.Driver {
	case "webdav", "quark", "uc", "pan123", "onedrive", "gdrive":
	case "sftp":
		if strings.TrimSpace(req.Config["host"]) == "" || strings.TrimSpace(req.Config["user"]) == "" {
			writeError(w, http.StatusBadRequest, "INVALID_SFTP_CONFIG", "SFTP 主机地址与用户名不能为空")
			return
		}
	case "smb":
		if strings.TrimSpace(req.Config["host"]) == "" {
			writeError(w, http.StatusBadRequest, "INVALID_SMB_CONFIG", "SMB 主机地址不能为空")
			return
		}
	case "s3":
		if strings.TrimSpace(req.Config["bucket"]) == "" ||
			strings.TrimSpace(req.Config["access_key_id"]) == "" ||
			req.Config["secret_access_key"] == "" {
			writeError(w, http.StatusBadRequest, "INVALID_S3_CONFIG", "S3 存储桶名称、Access Key ID 与 Secret Access Key 均为必填项")
			return
		}
	default:
		writeError(w, http.StatusBadRequest, "UNSUPPORTED_DRIVER", fmt.Sprintf("不支持的网盘驱动: %s", req.Driver))
		return
	}
	if (req.Driver == "quark" || req.Driver == "uc") && req.RateLimitQPS <= 0 {
		req.RateLimitQPS = 2.0
	}
	if req.Driver == "pan123" && req.RateLimitQPS <= 0 {
		req.RateLimitQPS = 3.0
	}
	req.ID = ulid.Make().String()
	if err := s.store.CreateRemote(r.Context(), s.cipher, req); err != nil {
		writeError(w, http.StatusBadRequest, "REMOTE_CREATE_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusCreated, store.MaskRemoteSecrets(req))
}

func (s *Server) handleDeleteRemote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cascadeRaw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("cascade")))
	if cascadeRaw == "true" || cascadeRaw == "1" {
		if s.scheduler != nil {
			if tasks, terr := s.store.ListTasks(r.Context()); terr == nil {
				for _, t := range tasks {
					if t.RemoteID == id {
						_ = s.scheduler.Pause(t.ID)
					}
				}
			}
		}
		err := s.store.DeleteRemoteCascade(r.Context(), id)
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "网盘不存在")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "REMOTE_DELETE_FAILED", err.Error())
			return
		}
		if s.scheduler != nil {
			_ = s.scheduler.ReloadTasks(context.Background())
		}
		writeData(w, http.StatusOK, map[string]string{"deleted": id})
		return
	}

	err := s.store.DeleteRemote(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "网盘不存在")
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, "REMOTE_IN_USE", "请先删除关联的同步任务")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "REMOTE_DELETE_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.store.ListTasks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASKS_LIST_FAILED", err.Error())
		return
	}
	type taskResponse struct {
		store.SyncTask
		DeletePlanID string `json:"delete_plan_id,omitempty"`
	}
	response := make([]taskResponse, len(tasks))
	for i, task := range tasks {
		response[i].SyncTask = task
		if task.Status == engine.StatusCircuitOpen && s.scheduler != nil {
			response[i].DeletePlanID = s.scheduler.DeletePlanID(task.ID)
		}
	}
	writeData(w, http.StatusOK, response)
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req store.SyncTask
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.RemoteID = strings.TrimSpace(req.RemoteID)
	if req.Name == "" || req.RemoteID == "" || req.RemotePath == "" {
		writeError(w, http.StatusBadRequest, "INVALID_TASK", "任务名称、关联网盘和远端路径均为必填项")
		return
	}
	if !provider.ValidTaskRoot(req.RemotePath) {
		writeError(w, http.StatusBadRequest, "INVALID_REMOTE_PATH", "远端路径包含不支持的路径分隔符或目录段")
		return
	}
	switch req.Mode {
	case "upload_only", "download_only", "bidirectional":
	default:
		writeError(w, http.StatusBadRequest, "INVALID_MODE", "同步模式仅支持 upload_only / download_only / bidirectional")
		return
	}
	validLocal, err := s.fnosMgr.ValidatePath(req.LocalPath)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, fnos.ErrPathNotAuthorized) {
			code = http.StatusForbidden
		}
		writeError(w, code, "INVALID_LOCAL_PATH", err.Error())
		return
	}
	if req.MaxFileSizeMB < 0 {
		req.MaxFileSizeMB = 0
	}
	req.LocalPath = validLocal
	req.ID = ulid.Make().String()
	req.Enabled = true
	if err := s.store.CreateTask(r.Context(), req); err != nil {
		writeError(w, http.StatusBadRequest, "TASK_CREATE_FAILED", err.Error())
		return
	}
	if s.scheduler != nil {
		_ = s.scheduler.ReloadTasks(context.Background())
	}
	s.wsHub.Broadcast("task.state", map[string]any{"task_id": req.ID, "status": "idle"})
	writeData(w, http.StatusCreated, req)
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.scheduler != nil {
		_ = s.scheduler.Pause(id)
	}
	err := s.store.DeleteTask(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "同步任务不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASK_DELETE_FAILED", err.Error())
		return
	}
	if s.scheduler != nil {
		_ = s.scheduler.ReloadTasks(context.Background())
	}
	writeData(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) handleListConflicts(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	taskID := r.URL.Query().Get("task_id")
	remoteID := strings.TrimSpace(r.URL.Query().Get("remote_id"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := s.store.ListConflicts(r.Context(), status, taskID, limit, remoteID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CONFLICTS_LIST_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, items)
}

func (s *Server) handleSearchConflicts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	beforeID := q.Get("before_id")
	beforeAt, err := strconv.ParseInt(q.Get("before_created_at"), 10, 64)
	if beforeID != "" && (err != nil || beforeAt < 0) {
		writeError(w, http.StatusBadRequest, "INVALID_CURSOR", "冲突列表游标无效")
		return
	}
	page, err := s.store.SearchConflicts(r.Context(), store.ConflictFilter{
		Status: q.Get("status"), TaskID: q.Get("task_id"), RemoteID: strings.TrimSpace(q.Get("remote_id")), Query: q.Get("q"),
		BeforeID: beforeID, BeforeCreatedAt: beforeAt, Limit: limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CONFLICTS_SEARCH_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, page)
}

func (s *Server) handleListLogs(w http.ResponseWriter, r *http.Request) {
	taskID := r.URL.Query().Get("task_id")
	status := r.URL.Query().Get("status")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := s.store.ListTransferLogs(r.Context(), taskID, status, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "LOGS_LIST_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, items)
}

func (s *Server) handleActiveTransfers(w http.ResponseWriter, r *http.Request) {
	if s.scheduler != nil {
		writeData(w, http.StatusOK, s.scheduler.ActiveTransfers())
		return
	}
	writeData(w, http.StatusOK, engine.TransferSnapshot{
		UploadBPS:   0,
		DownloadBPS: 0,
		Transfers:   []engine.ActiveTransfer{},
	})
}

func writeData(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	})
}
