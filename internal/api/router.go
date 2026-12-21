package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/filecategory"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/membudget"
	"github.com/chenbin3625/OpenSync-fnOS/internal/notify"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/aliyundrive"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/cloud139"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/cloud189"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/ctfile"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/guangyapan"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/pan115"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/pan123"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/quark"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/s3"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/wopan"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/wps"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/xunlei"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
	"github.com/chenbin3625/OpenSync-fnOS/internal/webui"
)

const maxDefaultJSONBytes int64 = 1 << 20

// Server wires HTTP REST endpoints, WebSocket hub, and embedded React/Semi SPA.
type Server struct {
	devMode          bool
	gatewayPrefix    string
	startedAt        time.Time
	store            *store.Store
	cipher           *config.Cipher
	fnosMgr          *fnos.Manager
	wsHub            *WSHub
	factory          *provider.Factory
	scheduler        *engine.Scheduler
	oauthSessions    *oauthSessionStore
	updateChecker    *UpdateChecker
	updateHTTP       *http.Client
	settingsMu       sync.Mutex
	notificationMu   sync.Mutex
	autoBackupMu     sync.Mutex
	backupCryptoMu   sync.Mutex
	notificationWake  chan struct{}
	autoBackupWake    chan struct{}
	notificationHTTP  *http.Client
	defaultNotifyHTTP *http.Client
	notifyPool        *notify.ClientPool
	trashMu           sync.RWMutex
	trashLocksMu     sync.Mutex
	trashLocks       map[string]*sync.RWMutex
	bgWG             sync.WaitGroup
	bgCtx            context.Context
	bgCancel         context.CancelFunc

	adminPasswordGuard  adminPasswordGuard
	verifyAdminPassword adminPasswordVerifier

	// Optional test hooks for injecting mock upstream URLs without exposing SSRF parameters.
	quarkVerifyConfigHook          func(*quark.Config)
	quarkQRStartFn                 func(ctx context.Context, cfg quark.Config) (*quark.QRAuthSession, error)
	pan123VerifyOptionsHook        func(*pan123.Options)
	cloud139VerifyOptionsHook      func(*provider.Cloud139Options)
	cloud139QROptionsHook          func(*cloud139.QROptions)
	pan115VerifyOptionsHook        func(*provider.Pan115Options)
	baidupanVerifyOptionsHook      func(*provider.BaiduPanOptions)
	wpsVerifyOptionsHook           func(*provider.WPSOptions)
	guangyapanVerifyOptionsHook    func(*guangyapan.Options)
	guangyapanDeviceAuthConfigHook func(*guangyapan.DeviceAuthConfig)
	s3VerifyOptionsHook            func(*s3.Options)
	pikpakVerifyOptionsHook        func(*provider.PikPakOptions)
	updateAPIBaseURL               string
	updateVersionOverride          string
	updateArchOverride             string
}

func newSharedNotificationHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 8 * time.Second,
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// NewServer constructs an HTTP API server.
func NewServer(devMode bool, gatewayPrefix string, st *store.Store, cipher *config.Cipher, fnosMgr *fnos.Manager) *Server {
	wsHub := NewWSHub()
	wsHub.devMode = devMode
	bgCtx, bgCancel := context.WithCancel(context.Background())
	notifHTTP := newSharedNotificationHTTPClient()
	return &Server{
		devMode:           devMode,
		gatewayPrefix:     gatewayPrefix,
		startedAt:         time.Now(),
		store:             st,
		cipher:            cipher,
		fnosMgr:           fnosMgr,
		wsHub:             wsHub,
		oauthSessions:     newOAuthSessionStore(),
		updateChecker:     newUpdateChecker(),
		updateHTTP:        newUpdateCheckHTTPClient(15 * time.Second),
		notificationWake:  make(chan struct{}, 1),
		autoBackupWake:    make(chan struct{}, 1),
		notificationHTTP:  notifHTTP,
		defaultNotifyHTTP: notifHTTP,
		notifyPool:        notify.NewClientPool(notifHTTP),
		trashLocks:        make(map[string]*sync.RWMutex),
		bgCtx:             bgCtx,
		bgCancel:          bgCancel,
	}
}

// loopContext returns a child context cancelled when either caller ctx or s.bgCtx ends.
func (s *Server) loopContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.bgCtx == nil {
		return context.WithCancel(ctx)
	}
	loopCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.bgCtx, cancel)
	return loopCtx, func() {
		stop()
		cancel()
	}
}

// CloseWS closes the WebSocket hub immediately without waiting for background loops.
func (s *Server) CloseWS() {
	if s.wsHub != nil {
		s.wsHub.Close()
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

// Close stops background loops and releases WebSocket, auth session, and HTTP resources.
func (s *Server) Close() {
	if s.bgCancel != nil {
		s.bgCancel()
	}
	s.bgWG.Wait()
	if s.oauthSessions != nil {
		s.oauthSessions.Close()
	}
	if s.wsHub != nil {
		s.wsHub.Close()
	}
	if s.notifyPool != nil {
		s.notifyPool.Close()
	}
	if s.notificationHTTP != nil {
		s.notificationHTTP.CloseIdleConnections()
	}
	if s.updateHTTP != nil {
		s.updateHTTP.CloseIdleConnections()
	}
	closeDoHTransports()
	evictSettingsCache(s.store)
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
	protected.HandleFunc("GET /api/v1/system/file-categories", s.handleListFileCategories)
	protected.HandleFunc("POST /api/v1/system/proxy/test", s.handleProxyTest)
	protected.HandleFunc("GET /api/v1/system/update", s.handleCheckUpdate)
	protected.HandleFunc("GET /api/v1/system/update/download", s.handleDownloadUpdateAsset)

	// Remotes CRUD, connectivity testing, remote browsing & OAuth/Cookie verification
	protected.HandleFunc("GET /api/v1/remotes", s.handleListRemotes)
	protected.HandleFunc("POST /api/v1/remotes", s.handleCreateRemote)
	protected.HandleFunc("PUT /api/v1/remotes/{id}", s.handleUpdateRemote)
	protected.HandleFunc("DELETE /api/v1/remotes/{id}", s.handleDeleteRemote)
	protected.HandleFunc("POST /api/v1/remotes/{id}/test", s.handleTestRemote)
	protected.HandleFunc("POST /api/v1/remotes/{id}/pause", s.handlePauseRemote)
	protected.HandleFunc("POST /api/v1/remotes/{id}/resume", s.handleResumeRemote)
	protected.HandleFunc("POST /api/v1/remotes/{id}/run", s.handleRunRemote)
	protected.HandleFunc("PUT /api/v1/remotes/{id}/task-order", s.handleReorderTasks)
	protected.HandleFunc("GET /api/v1/remotes/{id}/browse", s.handleBrowseRemote)
	protected.HandleFunc("POST /api/v1/remotes/{id}/crypt-export", s.handleExportRemoteCrypt)
	protected.HandleFunc("GET /api/v1/remotes/{id}/capabilities", s.handleRemoteCapabilities)
	protected.HandleFunc("GET /api/v1/drivers/{driver}/capabilities", s.handleDriverCapabilities)
	protected.HandleFunc("POST /api/v1/remotes/oauth/onedrive/device", s.handleOneDriveStartDevice)
	protected.HandleFunc("GET /api/v1/remotes/oauth/onedrive/device/{sid}", s.handleOneDrivePollDevice)
	protected.HandleFunc("POST /api/v1/remotes/oauth/onedrive/auth-url", s.handleOneDriveAuthURL)
	protected.HandleFunc("POST /api/v1/remotes/oauth/onedrive/exchange", s.handleOneDriveExchange)
	protected.HandleFunc("POST /api/v1/remotes/oauth/gdrive/auth-url", s.handleGDriveAuthURL)
	protected.HandleFunc("POST /api/v1/remotes/oauth/gdrive/exchange", s.handleGDriveExchange)
	protected.HandleFunc("POST /api/v1/remotes/oauth/dropbox/auth-url", s.handleDropboxAuthURL)
	protected.HandleFunc("POST /api/v1/remotes/oauth/dropbox/exchange", s.handleDropboxExchange)
	protected.HandleFunc("POST /api/v1/remotes/oauth/huaweidrive/auth-url", s.handleHuaweiDriveAuthURL)
	protected.HandleFunc("POST /api/v1/remotes/oauth/huaweidrive/exchange", s.handleHuaweiDriveExchange)
	protected.HandleFunc("POST /api/v1/remotes/oauth/aliyundrive/auth-url", s.handleAliyunDriveAuthURL)
	protected.HandleFunc("POST /api/v1/remotes/oauth/aliyundrive/exchange", s.handleAliyunDriveExchange)
	protected.HandleFunc("POST /api/v1/remotes/oauth/baidupan/auth-url", s.handleBaiduPanAuthURL)
	protected.HandleFunc("POST /api/v1/remotes/oauth/baidupan/exchange", s.handleBaiduPanExchange)
	protected.HandleFunc("POST /api/v1/remotes/oauth/iclouddrive/start", s.handleICloudDriveAuthStart)
	protected.HandleFunc("POST /api/v1/remotes/oauth/iclouddrive/step", s.handleICloudDriveAuthStep)
	protected.HandleFunc("POST /api/v1/remotes/quark/verify", s.handleQuarkVerify)
	protected.HandleFunc("POST /api/v1/remotes/quark/qr/start", s.handleQuarkQRStart)
	protected.HandleFunc("GET /api/v1/remotes/quark/qr/{sid}", s.handleQuarkQRPoll)
	protected.HandleFunc("DELETE /api/v1/remotes/quark/qr/{sid}", s.handleQuarkQRCancel)
	protected.HandleFunc("POST /api/v1/remotes/pan123/verify", s.handlePan123Verify)
	protected.HandleFunc("POST /api/v1/remotes/cloud189/verify", s.handleCloud189Verify)
	protected.HandleFunc("POST /api/v1/remotes/cloud139/verify", s.handleCloud139Verify)
	protected.HandleFunc("POST /api/v1/remotes/cloud139/qr/start", s.handleCloud139QRStart)
	protected.HandleFunc("GET /api/v1/remotes/cloud139/qr/{sid}", s.handleCloud139QRPoll)
	protected.HandleFunc("DELETE /api/v1/remotes/cloud139/qr/{sid}", s.handleCloud139QRCancel)
	protected.HandleFunc("POST /api/v1/remotes/pan115/verify", s.handlePan115Verify)
	protected.HandleFunc("POST /api/v1/remotes/pan115/qr/start", s.handlePan115QRStart)
	protected.HandleFunc("GET /api/v1/remotes/pan115/qr/{sid}", s.handlePan115QRPoll)
	protected.HandleFunc("DELETE /api/v1/remotes/pan115/qr/{sid}", s.handlePan115QRCancel)
	protected.HandleFunc("POST /api/v1/remotes/aliyundrive/verify", s.handleAliyunDriveVerify)
	protected.HandleFunc("POST /api/v1/remotes/baidupan/verify", s.handleBaiduPanVerify)
	protected.HandleFunc("POST /api/v1/remotes/wps/verify", s.handleWPSVerify)
	protected.HandleFunc("POST /api/v1/remotes/xunlei/verify", s.handleXunleiVerify)
	protected.HandleFunc("POST /api/v1/remotes/guangyapan/verify", s.handleGuangYaPanVerify)
	protected.HandleFunc("POST /api/v1/remotes/guangyapan/qr/start", s.handleGuangYaPanQRStart)
	protected.HandleFunc("GET /api/v1/remotes/guangyapan/qr/{sid}", s.handleGuangYaPanQRPoll)
	protected.HandleFunc("DELETE /api/v1/remotes/guangyapan/qr/{sid}", s.handleGuangYaPanQRCancel)
	protected.HandleFunc("POST /api/v1/remotes/sftp/hostkey", s.handleSFTPFetchHostKey)
	protected.HandleFunc("POST /api/v1/remotes/s3/verify", s.handleS3Verify)
	protected.HandleFunc("POST /api/v1/remotes/pikpak/verify", s.handlePikPakVerify)
	protected.HandleFunc("POST /api/v1/remotes/box/verify", s.handleBoxVerify)
	protected.HandleFunc("POST /api/v1/remotes/azureblob/verify", s.handleAzureBlobVerify)
	protected.HandleFunc("POST /api/v1/remotes/seafile/auth-token", s.handleSeafileAuthToken)
	protected.HandleFunc("POST /api/v1/remotes/seafile/verify", s.handleSeafileVerify)

	// Tasks CRUD & runtime controls
	protected.HandleFunc("GET /api/v1/tasks", s.handleListTasks)
	protected.HandleFunc("POST /api/v1/tasks", s.handleCreateTask)
	protected.HandleFunc("POST /api/v1/tasks/precheck", s.handlePrecheckTask)
	protected.HandleFunc("POST /api/v1/tasks/filter-preview", s.handleTaskFilterPreview)
	protected.HandleFunc("DELETE /api/v1/tasks/{id}", s.handleDeleteTask)
	protected.HandleFunc("POST /api/v1/tasks/{id}/run", s.handleRunTask)
	protected.HandleFunc("POST /api/v1/tasks/{id}/pause", s.handlePauseTask)
	protected.HandleFunc("POST /api/v1/tasks/{id}/resume", s.handleResumeTask)
	protected.HandleFunc("POST /api/v1/tasks/{id}/rescan", s.handleRescanTask)
	protected.HandleFunc("POST /api/v1/tasks/{id}/audit", s.handleStartTaskAudit)
	protected.HandleFunc("POST /api/v1/tasks/{id}/audit/cancel", s.handleCancelTaskAudit)
	protected.HandleFunc("GET /api/v1/tasks/{id}/audits", s.handleListTaskAudits)
	protected.HandleFunc("POST /api/v1/tasks/{id}/circuit/approve", s.handleApproveCircuit)
	s.registerOptimizationBRoutes(protected)
	protected.HandleFunc("GET /api/v1/tasks/{id}/runs", s.handleListTaskRuns)
	protected.HandleFunc("GET /api/v1/runs", s.handleListRuns)
	protected.HandleFunc("GET /api/v1/audits/{id}", s.handleGetAudit)
	protected.HandleFunc("GET /api/v1/audits/{id}/items", s.handleListAuditItems)
	protected.HandleFunc("GET /api/v1/tasks/{id}/trash", s.handleListTaskTrash)
	protected.HandleFunc("POST /api/v1/tasks/{id}/trash/restore", s.handleRestoreTaskTrash)
	protected.HandleFunc("GET /api/v1/tasks/{id}/capacity", s.handleTaskTransferCapacity)

	// Conflicts, logs & live transfer snapshots
	protected.HandleFunc("GET /api/v1/conflicts", s.handleListConflicts)
	protected.HandleFunc("GET /api/v1/conflicts/search", s.handleSearchConflicts)
	protected.HandleFunc("POST /api/v1/conflicts/acknowledge-all", s.handleAcknowledgeAllConflicts)
	protected.HandleFunc("POST /api/v1/conflicts/{id}/resolve", s.handleResolveConflict)
	protected.HandleFunc("GET /api/v1/logs", s.handleListLogs)
	protected.HandleFunc("GET /api/v1/transfers/active", s.handleActiveTransfers)

	// Phase 3 endpoints (task editing, log search, today stats, redacted diagnostics zip, maintenance cleanup)
	s.RegisterPhase3Routes(protected)

	// P1 endpoints (task action history, Google Drive web OAuth callback)
	s.RegisterP1Routes(protected)

	// Encrypted configuration backup export/import (connections, tasks, global settings)
	s.RegisterConfigBackupRoutes(protected)

	// Durable notifications, health reporting, credential expiry and automatic backups.
	s.RegisterDFeatureRoutes(protected)

	// Real-time WebSocket stream
	protected.HandleFunc("POST /api/v1/ws/ticket", s.handleIssueWSTicket)
	protected.Handle("GET /api/v1/ws", s.wsHub)

	// Embedded React + Semi Design SPA
	protected.Handle("/", webui.Handler())

	root.Handle("/", AdminOnlyMiddleware(s.devMode)(protected))

	return StripGatewayPrefix(s.gatewayPrefix)(root)
}

func (s *Server) handleIssueWSTicket(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "禁止跨站请求实时连接凭据")
		return
	}
	ticket, err := s.wsHub.IssueTicket()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "WS_UNAVAILABLE", "实时连接服务不可用")
		return
	}
	writeData(w, http.StatusOK, map[string]any{
		"ticket":     ticket,
		"expires_in": int(wsTicketTTL / time.Second),
	})
}

func (s *Server) handleSystemInfo(w http.ResponseWriter, r *http.Request) {
	dbStats, err := s.store.Stats(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]any{
		"version":     config.Version,
		"github_repo": config.GitHubRepo,
		"commit":      config.Commit,
		"build_time":  config.BuildTime,
		"go_version":  runtime.Version(),
		"os":          runtime.GOOS,
		"arch":        runtime.GOARCH,
		"dev_mode":    s.devMode,
		"uptime_sec":  int64(time.Since(s.startedAt).Seconds()),
		"ws_clients":  s.wsHub.ClientCount(),
		"gateway":     ExtractGatewayIdentity(r),
		"fnos":        s.fnosMgr.Snapshot(),
		"db":          dbStats,
		"supported_drivers": provider.SupportedDrivers(),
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
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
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
	settings.EnableBetaBidiSync = true
	writeData(w, http.StatusOK, settings)
}

type settingsValidationError struct {
	code    string
	message string
}

// normalizeAppSettings validates user-supplied global settings and clamps optional fields in place.
func normalizeAppSettings(settings *config.AppSettings) *settingsValidationError {
	settings.ProxyURL = strings.TrimSpace(settings.ProxyURL)
	if strings.EqualFold(settings.ProxyURL, "direct") {
		settings.ProxyURL = "direct"
	}
	if err := provider.ValidateProxySetting(settings.ProxyURL); err != nil {
		return &settingsValidationError{code: "INVALID_PROXY_URL", message: "请输入有效的 HTTP、HTTPS 或 SOCKS5 代理地址，或填写 direct"}
	}
	if settings.BandwidthSchedule != nil {
		schedule := settings.BandwidthSchedule
		if schedule.TimeZone != "" {
			if _, err := time.LoadLocation(schedule.TimeZone); err != nil {
				return &settingsValidationError{code: "INVALID_BANDWIDTH_TIME_ZONE", message: "请输入有效的 IANA 时区，例如 Asia/Shanghai"}
			}
		}
		if len(schedule.Grid) != 0 {
			if len(schedule.Grid) != 7 {
				return &settingsValidationError{code: "INVALID_BANDWIDTH_GRID", message: "分时限速须设置 7 天 × 24 小时"}
			}
			for _, day := range schedule.Grid {
				if len(day) != 24 {
					return &settingsValidationError{code: "INVALID_BANDWIDTH_GRID", message: "分时限速须设置 7 天 × 24 小时"}
				}
			}
		}
		if settings.BandwidthSchedule.StartHour < 0 || settings.BandwidthSchedule.StartHour > 23 ||
			settings.BandwidthSchedule.EndHour < 0 || settings.BandwidthSchedule.EndHour > 23 {
			return &settingsValidationError{code: "INVALID_BANDWIDTH_SCHEDULE", message: "定时限速时间段的小时数必须在 0-23 之间"}
		}
		if settings.BandwidthSchedule.UpKBps < 0 {
			settings.BandwidthSchedule.UpKBps = 0
		}
		if settings.BandwidthSchedule.DownKBps < 0 {
			settings.BandwidthSchedule.DownKBps = 0
		}
	}
	for _, value := range []int{settings.LocalSpaceReserveMiB, settings.CloudSpaceReserveMiB, settings.AuditReadBudgetMiB} {
		if value < 0 || value > config.MaxTransferSpaceMiB {
			return &settingsValidationError{code: "INVALID_TRANSFER_SPACE", message: "预留空间和审计预算须在 0 到 1073741824 MiB 之间"}
		}
	}
	if settings.LogRetentionDays < config.MinLogRetentionDays {
		settings.LogRetentionDays = config.DefaultLogRetentionDays
	}
	if settings.LogRetentionMaxEntries < config.MinLogRetentionMaxEntries || settings.LogRetentionMaxEntries > config.MaxLogRetentionMaxEntries {
		return &settingsValidationError{code: "INVALID_LOG_RETENTION_MAX", message: fmt.Sprintf("日志条数上限必须在 %d 到 %d 之间", config.MinLogRetentionMaxEntries, config.MaxLogRetentionMaxEntries)}
	}
	if settings.TrashRetentionDays < config.MinTrashRetentionDays {
		settings.TrashRetentionDays = config.DefaultTrashRetentionDays
	}
	if settings.FullRescanIntervalDays < config.MinFullRescanIntervalDays {
		settings.FullRescanIntervalDays = config.DefaultFullRescanIntervalDays
	} else if settings.FullRescanIntervalDays > config.MaxFullRescanIntervalDays {
		settings.FullRescanIntervalDays = config.MaxFullRescanIntervalDays
	}
	if settings.SyncFoldersPerRemote < config.MinSyncFoldersPerRemote || settings.SyncFoldersPerRemote > config.MaxSyncFoldersPerRemote {
		return &settingsValidationError{code: "INVALID_SYNC_FOLDERS_PER_REMOTE", message: fmt.Sprintf("同一存储的并行同步文件夹数必须为 %d 到 %d", config.MinSyncFoldersPerRemote, config.MaxSyncFoldersPerRemote)}
	}
	if settings.TransferMemoryMB < 0 {
		return &settingsValidationError{code: "INVALID_TRANSFER_MEMORY", message: "传输内存预算不能为负数"}
	}
	if settings.TransferMemoryMB > 0 &&
		(settings.TransferMemoryMB < membudget.MinLimitMB || settings.TransferMemoryMB > membudget.MaxLimitMB) {
		return &settingsValidationError{code: "INVALID_TRANSFER_MEMORY",
			message: fmt.Sprintf("传输内存预算必须为 0（自动）或 %d 到 %d MB 之间的值", membudget.MinLimitMB, membudget.MaxLimitMB)}
	}
	if settings.RemoteBatchSize < 1 || settings.RemoteBatchSize > config.MaxRemoteBatchSize {
		return &settingsValidationError{code: "INVALID_REMOTE_BATCH_SIZE",
			message: fmt.Sprintf("云端批量操作数量必须为 1 到 %d（1 表示逐个提交）", config.MaxRemoteBatchSize)}
	}
	if settings.AuditIntervalDays < config.MinAuditIntervalDays {
		settings.AuditIntervalDays = config.MinAuditIntervalDays
	} else if settings.AuditIntervalDays > config.MaxAuditIntervalDays {
		return &settingsValidationError{code: "INVALID_AUDIT_INTERVAL", message: fmt.Sprintf("哈希校验周期必须在 %d 到 %d 天之间，0 表示关闭定时校验", config.MinAuditIntervalDays, config.MaxAuditIntervalDays)}
	}
	if settings.HashlessAuditIntervalDays < config.MinHashlessAuditIntervalDays || settings.HashlessAuditIntervalDays > config.MaxHashlessAuditIntervalDays {
		return &settingsValidationError{code: "INVALID_HASHLESS_AUDIT_INTERVAL", message: fmt.Sprintf("无哈希云盘抽样审计周期必须在 %d 到 %d 天之间，0 表示关闭抽样审计", config.MinHashlessAuditIntervalDays, config.MaxHashlessAuditIntervalDays)}
	}
	if settings.HashlessAuditSamplePercent < config.MinHashlessAuditSamplePercent || settings.HashlessAuditSamplePercent > config.MaxHashlessAuditSamplePercent {
		return &settingsValidationError{code: "INVALID_HASHLESS_AUDIT_SAMPLE", message: fmt.Sprintf("抽样比例必须为 %d 到 %d 之间的整数", config.MinHashlessAuditSamplePercent, config.MaxHashlessAuditSamplePercent)}
	}
	if settings.WatchDirtyPathLimit < 0 || settings.WatchDirtyDirLimit < 0 || settings.WatchQuotaPercent < 0 {
		return &settingsValidationError{code: "INVALID_WATCH_THRESHOLD", message: "本地监听阈值不能为负数，0 表示自动"}
	}
	if settings.WatchQuotaPercent > config.MaxWatchQuotaPercent {
		return &settingsValidationError{code: "INVALID_WATCH_QUOTA_PERCENT", message: fmt.Sprintf("inotify 配额占用比例不能超过 %d%%", config.MaxWatchQuotaPercent)}
	}
	settings.Normalize()
	categoryExtensions, err := filecategory.NormalizeCustomExtensions(settings.CategoryExtensions)
	if err != nil {
		return &settingsValidationError{code: "INVALID_CATEGORY_EXTENSIONS", message: err.Error()}
	}
	settings.CategoryExtensions = categoryExtensions
	return nil
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var patch json.RawMessage
	if err := decodeJSON(w, r, 64<<10, &patch); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()

	previous, err := s.store.GetSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "SETTINGS_LOAD_FAILED", err.Error())
		return
	}
	settings := previous
	var patchKeys map[string]json.RawMessage
	if err := json.Unmarshal(patch, &patchKeys); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if _, ok := patchKeys["category_extensions"]; ok {
		// Go's json.Unmarshal merges into non-nil maps; replace category_extensions
		// wholesale when the caller explicitly supplies it (including "{}").
		settings.CategoryExtensions = nil
	}
	if err := json.Unmarshal(patch, &settings); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if verr := normalizeAppSettings(&settings); verr != nil {
		writeError(w, http.StatusBadRequest, verr.code, verr.message)
		return
	}
	err = s.applyGlobalSettingsLocked(ctx, previous, settings, func(resetTaskIDs []string) error {
		return s.store.SaveSettingsAndResetTasks(ctx, settings, resetTaskIDs)
	})
	if err != nil {
		if errors.Is(err, engine.ErrTaskAlreadyRunning) {
			writeError(w, http.StatusConflict, "TASK_ALREADY_RUNNING", "修改文件类别扩展名会影响正在同步的任务，请等待同步结束后再保存")
			return
		}
		writeError(w, http.StatusInternalServerError, "SETTINGS_SAVE_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, settings)
}

func (s *Server) applyGlobalSettings(ctx context.Context, settings config.AppSettings, persist func([]string) error) error {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	previous, err := s.store.GetSettings(ctx)
	if err != nil {
		return err
	}
	return s.applyGlobalSettingsLocked(ctx, previous, settings, persist)
}

func (s *Server) applyGlobalSettingsLocked(ctx context.Context, previous, settings config.AppSettings, persist func([]string) error) error {
	resetTaskIDs, err := s.tasksAffectedByCategoryExtensions(ctx, previous, settings.CategoryExtensions)
	if err != nil {
		return err
	}
	if s.scheduler != nil {
		err = s.scheduler.UpdateGlobalSettings(settings.SyncFoldersPerRemote, resetTaskIDs, func() error { return persist(resetTaskIDs) })
	} else {
		err = persist(resetTaskIDs)
	}
	if err != nil {
		return err
	}
	invalidateSettingsCache(s.store)
	membudget.Configure(settings.TransferMemoryMB)
	if s.scheduler != nil {
		s.scheduler.UpdateWatchThresholds(WatchThresholdsFromSettings(settings))
		if len(resetTaskIDs) > 0 {
			_ = s.scheduler.ReloadTasks(context.Background())
		}
	}
	return nil
}

// tasksAffectedByCategoryExtensions lists tasks excluding a category whose
// custom extensions differ from the saved settings. Their cached trees and
// cursor must be rebuilt, like a direct ignore-rule edit does.
func (s *Server) tasksAffectedByCategoryExtensions(ctx context.Context, current config.AppSettings, next map[string][]string) ([]string, error) {
	changed := filecategory.ChangedCategories(current.CategoryExtensions, next)
	if len(changed) == 0 {
		return nil, nil
	}
	tasks, err := s.store.ListTasks(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, t := range tasks {
		for _, c := range t.ExcludedCategories {
			if slices.Contains(changed, c) {
				ids = append(ids, t.ID)
				break
			}
		}
	}
	return ids, nil
}

// handleListFileCategories returns the built-in file categories and their default extensions.
func (s *Server) handleListFileCategories(w http.ResponseWriter, _ *http.Request) {
	writeData(w, http.StatusOK, filecategory.Categories())
}

func remoteTargetSummary(rem store.Remote) string {
	switch rem.Driver {
	case string(provider.DriverWebDAV):
		if u := strings.TrimSpace(rem.Config["url"]); u != "" {
			return redactURLCredentials(u)
		}
		return "WebDAV"
	case string(provider.DriverS3):
		endpoint := redactURLCredentials(strings.TrimSpace(rem.Config["endpoint"]))
		bucket := strings.TrimSpace(rem.Config["bucket"])
		region := strings.TrimSpace(rem.Config["region"])
		switch {
		case endpoint != "" && bucket != "":
			return strings.TrimRight(endpoint, "/") + "/" + bucket
		case endpoint != "":
			return endpoint
		case bucket != "" && region != "":
			return fmt.Sprintf("s3://%s (%s)", bucket, region)
		case bucket != "":
			return "s3://" + bucket
		default:
			return "S3"
		}
	case string(provider.DriverBox):
		root := strings.TrimSpace(rem.Config["root_folder_id"])
		if root != "" && root != "0" {
			return "Box · 根目录 " + root
		}
		return "Box"
	case string(provider.DriverAzureBlob):
		container := strings.TrimSpace(rem.Config["container"])
		endpoint := redactURLCredentials(strings.TrimSpace(rem.Config["endpoint"]))
		switch {
		case endpoint != "" && container != "":
			return strings.TrimRight(endpoint, "/") + "/" + container
		case endpoint != "":
			return endpoint
		case container != "":
			return "azureblob://" + container
		default:
			return "Azure Blob"
		}
	case string(provider.DriverSeafile):
		base := redactURLCredentials(strings.TrimSpace(rem.Config["url"]))
		library := strings.TrimSpace(rem.Config["library"])
		if base != "" && library != "" {
			return strings.TrimRight(base, "/") + " · " + library
		}
		if base != "" {
			return base
		}
		return "Seafile"
	case string(provider.DriverSFTP):
		host := strings.TrimSpace(rem.Config["host"])
		port := strings.TrimSpace(rem.Config["port"])
		if host != "" {
			if port == "" {
				port = "22"
			}
			return fmt.Sprintf("sftp://%s:%s", host, port)
		}
		return "SFTP"
	case string(provider.DriverSMB):
		host := strings.TrimSpace(rem.Config["host"])
		port := strings.TrimSpace(rem.Config["port"])
		if host != "" {
			if port != "" && port != "445" {
				return fmt.Sprintf("smb://%s:%s", host, port)
			}
			return fmt.Sprintf("smb://%s", host)
		}
		return "SMB"
	case string(provider.DriverQuark):
		if base := strings.TrimSpace(rem.Config["base_url"]); base != "" {
			return redactURLCredentials(base)
		}
		return "https://drive-pc.quark.cn"
	case string(provider.DriverUC):
		if base := strings.TrimSpace(rem.Config["base_url"]); base != "" {
			return redactURLCredentials(base)
		}
		return "https://pc-api.uc.cn"
	case string(provider.DriverPan123):
		if pan123.NormalizeProtocol(rem.Config["protocol"]) == pan123.ProtocolWeb {
			if webAPI := strings.TrimSpace(rem.Config["web_api_url"]); webAPI != "" {
				return redactURLCredentials(webAPI)
			}
			return "123 云盘 (Web)"
		}
		if openAPI := strings.TrimSpace(rem.Config["open_api_base_url"]); openAPI != "" {
			return redactURLCredentials(openAPI)
		}
		return "123 云盘 (Open API)"
	case string(provider.DriverCloud189):
		if strings.EqualFold(strings.TrimSpace(rem.Config["type"]), "family") {
			return "天翼云盘 (家庭云)"
		}
		return "天翼云盘 (个人云)"
	case string(provider.DriverCloud139):
		return "移动云盘 (新个人云)"
	case string(provider.DriverWopan):
		return "联通云盘 (沃盘)"
	case string(provider.DriverPan115):
		if strings.EqualFold(strings.TrimSpace(rem.Config["login_mode"]), provider.Pan115LoginCookie) {
			return "115 网盘 (Cookie)"
		}
		return "115 网盘 (开放平台)"
	case string(provider.DriverAliyunDrive):
		switch strings.ToLower(strings.TrimSpace(rem.Config["drive_type"])) {
		case "backup":
			return "阿里云盘 (备份盘)"
		case "default":
			return "阿里云盘 (默认盘)"
		default:
			return "阿里云盘 (资源库)"
		}
	case string(provider.DriverBaiduPan):
		if rp := strings.TrimSpace(rem.Config["root_path"]); rp != "" && rp != "/" {
			return fmt.Sprintf("百度网盘 (%s)", rp)
		}
		return "百度网盘 (开放平台)"
	case string(provider.DriverCtFile):
		if strings.EqualFold(strings.TrimSpace(rem.Config["cloud_type"]), "private") {
			return "城通网盘 (私有空间)"
		}
		return "城通网盘 (公共空间)"
	case string(provider.DriverHuaweiDrive):
		return "华为云空间 (Drive API)"
	case string(provider.DriverWPS):
		if strings.EqualFold(strings.TrimSpace(rem.Config["mode"]), "business") {
			return "WPS 365 企业云盘 (Cookie)"
		}
		return "WPS 云盘 (Cookie)"
	case string(provider.DriverXunlei):
		return "迅雷云盘"
	case string(provider.DriverGuangYaPan):
		if root := strings.TrimSpace(rem.Config["root_path"]); root != "" && root != "/" {
			return fmt.Sprintf("光鸭云盘 (%s)", root)
		}
		return "光鸭云盘"
	case string(provider.DriverPikPak):
		if root := strings.TrimSpace(rem.Config["root_folder_id"]); root != "" {
			return fmt.Sprintf("PikPak (目录 %s)", root)
		}
		return "PikPak"
	case string(provider.DriverOneDrive):
		if strings.EqualFold(strings.TrimSpace(rem.Config["region"]), "cn") {
			return "Microsoft Graph (21Vianet CN)"
		}
		return "Microsoft Graph (Global)"
	case string(provider.DriverGDrive):
		return "Google Drive API"
	case string(provider.DriverDropbox):
		return "Dropbox API"
	case string(provider.DriverMega):
		return "MEGA"
	case string(provider.DriverPCloud):
		region := "US"
		if provider.NormalizePCloudHostname(rem.Config["hostname"]) == "eapi.pcloud.com" {
			region = "EU"
		}
		if root := strings.TrimSpace(rem.Config["root_folder_id"]); root != "" && root != "d0" && root != "0" {
			return fmt.Sprintf("pCloud (%s) · %s", region, root)
		}
		return fmt.Sprintf("pCloud (%s)", region)
	case string(provider.DriverICloudDrive):
		if strings.EqualFold(strings.TrimSpace(rem.Config["region"]), "china") {
			return "iCloud Drive (China)"
		}
		return "iCloud Drive (Global)"
	default:
		return rem.Driver
	}
}

func (s *Server) handleProxyTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProxyURL *string `json:"proxy_url"`
	}
	if err := decodeOptionalJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	var proxyURL string
	if req.ProxyURL != nil {
		proxyURL = strings.TrimSpace(*req.ProxyURL)
	} else {
		settings, err := s.store.GetSettings(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "SETTINGS_READ_FAILED", err.Error())
			return
		}
		proxyURL = strings.TrimSpace(settings.ProxyURL)
	}

	if strings.EqualFold(proxyURL, "direct") {
		proxyURL = "direct"
	}
	if err := provider.ValidateProxySetting(proxyURL); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", "请输入有效的 HTTP、HTTPS 或 SOCKS5 代理地址，或填写 direct")
		return
	}

	remotes, err := s.store.ListRemotes(r.Context(), s.cipher)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "REMOTES_LIST_FAILED", err.Error())
		return
	}

	type targetResult struct {
		RemoteID       string `json:"remote_id,omitempty"`
		Name           string `json:"name"`
		Driver         string `json:"driver,omitempty"`
		URL            string `json:"url"`
		ProxySource    string `json:"proxy_source,omitempty"`
		EffectiveProxy string `json:"effective_proxy,omitempty"`
		Reachable      bool   `json:"reachable"`
		LatencyMs      int64  `json:"latency_ms"`
		Error          string `json:"error,omitempty"`
	}

	results := make([]targetResult, len(remotes))
	if len(remotes) > 0 {
		const maxConcurrentProbes = 4
		sem := make(chan struct{}, maxConcurrentProbes)
		var wg sync.WaitGroup
		for i, rem := range remotes {
			if r.Context().Err() != nil {
				break
			}
			wg.Add(1)
			go func(idx int, rem store.Remote) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-r.Context().Done():
					return
				}

				effectiveProxy := proxyURL
				proxySource := "global"
				if override := strings.TrimSpace(rem.ProxyURL); override != "" {
					effectiveProxy = override
					if strings.EqualFold(override, "direct") {
						proxySource = "direct"
					} else {
						proxySource = "remote_override"
					}
				}

				probeCtx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
				_, latencyMs, testErr := s.probeRemoteConnection(probeCtx, rem, effectiveProxy, false)
				cancel()

				tr := targetResult{
					RemoteID:       rem.ID,
					Name:           rem.Name,
					Driver:         rem.Driver,
					URL:            remoteTargetSummary(rem),
					ProxySource:    proxySource,
					EffectiveProxy: redactURLCredentials(effectiveProxy),
					Reachable:      testErr == nil,
					LatencyMs:      latencyMs,
				}
				if testErr != nil {
					tr.Error = testErr.Error()
				}
				results[idx] = tr
			}(i, rem)
		}
		wg.Wait()
	}
	if r.Context().Err() != nil {
		return
	}

	writeData(w, http.StatusOK, map[string]any{
		"proxy_url": redactURLCredentials(proxyURL),
		"results":   results,
	})
}

// remoteResponse adds read-only capability hints to a stored remote. It is
// derived from the driver's declared capabilities and never persisted.
type remoteResponse struct {
	store.Remote
	HashAvailable bool `json:"hash_available"`
}

func newRemoteResponse(rem store.Remote) remoteResponse {
	return remoteResponse{
		Remote:        store.MaskRemoteSecrets(rem),
		HashAvailable: remoteHashAvailable(rem),
	}
}

func (s *Server) handleListRemotes(w http.ResponseWriter, r *http.Request) {
	remotes, err := s.store.ListRemotes(r.Context(), s.cipher)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "REMOTES_LIST_FAILED", err.Error())
		return
	}
	views := make([]remoteResponse, 0, len(remotes))
	for _, rm := range remotes {
		views = append(views, newRemoteResponse(rm))
	}
	writeData(w, http.StatusOK, views)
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
	if err := decodeJSON(w, r, maxDefaultJSONBytes, &rawReq); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if err := validateRemoteQPS(&rawReq.RateLimitQPS, rawReq.Config); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_RATE_LIMIT", err.Error())
		return
	}

	pollingInterval := config.DefaultPollingIntervalSec
	if rawReq.PollingIntervalSec != nil {
		if *rawReq.PollingIntervalSec < 10 || *rawReq.PollingIntervalSec > 86400 {
			writeError(w, http.StatusBadRequest, "INVALID_POLLING_INTERVAL", "处理周期必须在 10 到 86400 秒之间")
			return
		}
		pollingInterval = *rawReq.PollingIntervalSec
	} else if !rawReq.CryptEnabled {
		if driver, err := provider.ParseDriverType(strings.ToLower(strings.TrimSpace(rawReq.Driver))); err == nil &&
			provider.DefaultCapabilities(driver).SupportsDelta {
			pollingInterval = config.DefaultDeltaPollingIntervalSec
		}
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
	if provider.IsNutstoreWebDAV(provider.DriverType(req.Driver), req.Config["vendor"]) {
		if err := provider.ValidateNutstoreConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_NUTSTORE_CONFIG", err.Error())
			return
		}
	}
	switch req.Driver {
	case string(provider.DriverWebDAV):
		if err := provider.ValidateWebDAVConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_WEBDAV_CONFIG", err.Error())
			return
		}
	case "quark", "onedrive":
	case string(provider.DriverGDrive):
		if err := provider.ValidateGDriveConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_GDRIVE_CONFIG", err.Error())
			return
		}
		delete(req.Config, "callback_url")
		delete(req.Config, "auth_code")
	case string(provider.DriverUC):
		if err := quark.ValidateUCConfig(req.Config["cookie"], req.Config["root_folder_id"], req.Config["base_url"]); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_UC_CONFIG", err.Error())
			return
		}
	case string(provider.DriverPan123):
		opts := pan123RemoteOptions(req.Config)
		if err := opts.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_PAN123_CONFIG", err.Error())
			return
		}
	case string(provider.DriverCloud139):
		if raw, ok := req.Config["root_folder_id"]; ok {
			req.Config["root_folder_id"] = cloud139.NormalizeRootFolderID(raw)
		}
		if err := cloud139.ValidateConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_CLOUD139_CONFIG", err.Error())
			return
		}
	case string(provider.DriverPan115):
		if err := pan115.ValidateConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_PAN115_CONFIG", err.Error())
			return
		}
		keepPan115Credentials(req.Config)
	case string(provider.DriverAliyunDrive):
		if err := aliyundrive.ValidateConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_ALIYUNDRIVE_CONFIG", err.Error())
			return
		}
	case "baidupan":
		if err := provider.ValidateBaiduPanConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_BAIDUPAN_CONFIG", err.Error())
			return
		}
	case "cloud189":
		if err := cloud189.ValidateConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_CLOUD189_CONFIG", err.Error())
			return
		}
	case string(provider.DriverDropbox), string(provider.DriverMega), string(provider.DriverPCloud), string(provider.DriverICloudDrive):
		driver := provider.DriverType(req.Driver)
		if err := provider.ValidateInternationalRcloneConfig(driver, req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_RCLONE_DRIVER_CONFIG", err.Error())
			return
		}
	case string(provider.DriverWopan):
		if err := wopan.ValidateConfig(req.Config, req.Config["access_token"]); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_WOPAN_CONFIG", err.Error())
			return
		}
		wopan.NormalizeConfig(req.Config)
	case string(provider.DriverCtFile):
		if err := ctfile.ValidateConfig(req.Config["session"], req.Config["cloud_type"], req.Config["root_folder_id"]); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_CTFILE_CONFIG", err.Error())
			return
		}
	case string(provider.DriverHuaweiDrive):
		if err := provider.ValidateHuaweiDriveConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_HUAWEI_DRIVE_CONFIG", err.Error())
			return
		}
	case string(provider.DriverWPS):
		if err := wps.ValidateConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_WPS_CONFIG", err.Error())
			return
		}
	case string(provider.DriverXunlei):
		if err := xunlei.ValidateConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_XUNLEI_CONFIG", err.Error())
			return
		}
	case string(provider.DriverGuangYaPan):
		if err := guangyapan.ValidateConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_GUANGYAPAN_CONFIG", err.Error())
			return
		}
	case string(provider.DriverPikPak):
		if err := provider.ValidatePikPakConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_PIKPAK_CONFIG", err.Error())
			return
		}
	case "sftp":
		if err := provider.NormalizeSFTPConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_SFTP_CONFIG", err.Error())
			return
		}
	case "smb":
		if err := provider.ValidateSMBConfig(req.Config); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_SMB_CONFIG", err.Error())
			return
		}
	case "s3":
		normalized, err := provider.NormalizeS3Config(req.Config)
		if err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_S3_CONFIG", err.Error())
			return
		}
		req.Config = normalized
	case string(provider.DriverBox):
		normalized, err := provider.NormalizeBoxConfig(req.Config)
		if err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_BOX_CONFIG", err.Error())
			return
		}
		req.Config = normalized
	case string(provider.DriverAzureBlob):
		normalized, err := provider.NormalizeAzureBlobConfig(req.Config)
		if err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_AZUREBLOB_CONFIG", err.Error())
			return
		}
		req.Config = normalized
	case string(provider.DriverSeafile):
		normalized, err := provider.NormalizeSeafileConfig(req.Config)
		if err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_SEAFILE_CONFIG", err.Error())
			return
		}
		req.Config = normalized
	default:
		writeError(w, http.StatusBadRequest, "UNSUPPORTED_DRIVER", fmt.Sprintf("不支持的网盘驱动: %s", req.Driver))
		return
	}
	req.RateLimitQPS = provider.EffectiveQPS(provider.RemoteSpec{
		Driver: provider.DriverType(req.Driver), Config: req.Config, RateLimitQPS: req.RateLimitQPS,
	})
	req.ID = ulid.Make().String()
	if err := s.store.CreateRemote(r.Context(), s.cipher, req); err != nil {
		writeError(w, http.StatusBadRequest, "REMOTE_CREATE_FAILED", err.Error())
		return
	}
	created, err := s.store.GetRemote(r.Context(), s.cipher, req.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "REMOTE_READ_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusCreated, newRemoteResponse(created))
}

func validateRemoteQPS(qps *float64, cfg map[string]string) error {
	if qps != nil {
		if err := provider.ValidateConfiguredQPS(*qps); err != nil {
			return err
		}
	}
	if raw := strings.TrimSpace(cfg["rate_limit_qps"]); raw != "" {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return errors.New("rate_limit_qps 必须是数字")
		}
		return provider.ValidateConfiguredQPS(value)
	}
	return nil
}

func (s *Server) handleDeleteRemote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cascadeRaw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("cascade")))
	if cascadeRaw == "true" || cascadeRaw == "1" {
		remove := func() error { return s.store.DeleteRemoteCascade(r.Context(), id) }
		var err error
		if s.scheduler != nil {
			var taskIDs []string
			if tasks, terr := s.store.ListTasks(r.Context()); terr == nil {
				for _, t := range tasks {
					if t.RemoteID == id {
						taskIDs = append(taskIDs, t.ID)
					}
				}
			} else {
				writeError(w, http.StatusInternalServerError, "TASKS_LIST_FAILED", terr.Error())
				return
			}
			if err := s.scheduler.CancelRunsForRemoval(taskIDs...); err != nil {
				writeError(w, http.StatusConflict, "REMOTE_TASKS_STILL_RUNNING", "关联同步任务正在处理文件冲突，请稍后重试")
				return
			}
			waitCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			for _, taskID := range taskIDs {
				if werr := s.scheduler.WaitTaskIdle(waitCtx, taskID); werr != nil {
					writeError(w, http.StatusConflict, "REMOTE_TASKS_STILL_RUNNING", "关联同步任务尚未停止，请稍后重试")
					return
				}
			}
			err = s.scheduler.UpdateRemoteSettings(id, remove)
		} else {
			err = remove()
		}
		if errors.Is(err, engine.ErrTaskAlreadyRunning) {
			writeError(w, http.StatusConflict, "REMOTE_TASKS_STILL_RUNNING", "关联同步任务尚未停止，请稍后重试")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "网盘不存在")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "REMOTE_DELETE_FAILED", err.Error())
			return
		}
		if s.factory != nil {
			s.factory.EvictRemote(id)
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
	if s.factory != nil {
		s.factory.EvictRemote(id)
	}
	writeData(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.store.ListTasks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASKS_LIST_FAILED", err.Error())
		return
	}
	scans, err := s.store.LatestLocalScans(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASKS_LIST_FAILED", err.Error())
		return
	}
	type taskResponse struct {
		store.SyncTask
		DeletePlanID  string                    `json:"delete_plan_id,omitempty"`
		MirrorPlan    *engine.MirrorPlanPreview `json:"mirror_plan,omitempty"`
		PlanSummary   *engine.DeletePlanSummary `json:"plan_summary,omitempty"`
		AuditRunning  bool                      `json:"audit_running"`
		LastLocalScan *store.LocalScanInfo      `json:"last_local_scan,omitempty"`
	}
	blockedMirrors, err := s.store.BlockedMirrorUploads(r.Context(), tasks)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASKS_LIST_FAILED", err.Error())
		return
	}
	response := make([]taskResponse, len(tasks))
	for i, task := range tasks {
		response[i].SyncTask = task
		if scan, ok := scans[task.ID]; ok {
			response[i].LastLocalScan = &scan
		}
		if issue := blockedMirrors[task.ID]; issue != nil {
			response[i].LastError = issue.Error()
			response[i].Status = engine.StatusError
			continue
		}
		if s.scheduler == nil {
			continue
		}
		runStatus := s.scheduler.TaskRunStatus(task.ID)
		if runStatus == engine.StatusQueued {
			response[i].Status = engine.StatusQueued
		} else if task.Status == engine.StatusCircuitOpen && runStatus == engine.StatusRunning {
			// Circuit rechecks keep the persisted block until the scan finishes.
			response[i].Status = runStatus
			response[i].LastError = ""
		} else if task.Status == engine.StatusCircuitOpen {
			response[i].DeletePlanID, response[i].PlanSummary, response[i].MirrorPlan = s.scheduler.DeletePlanSummary(task.ID)
		}
		response[i].AuditRunning = s.scheduler.AuditRunning(task.ID)
	}
	writeData(w, http.StatusOK, response)
}

func (s *Server) handleReorderTasks(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TaskIDs []string `json:"task_ids"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	remoteID := r.PathValue("id")
	save := func() error { return s.store.ReorderTasks(r.Context(), remoteID, req.TaskIDs) }
	var err error
	if s.scheduler != nil {
		err = s.scheduler.UpdateTaskOrder(remoteID, req.TaskIDs, save)
	} else {
		err = save()
	}
	switch {
	case errors.Is(err, store.ErrInvalidTaskOrder):
		writeError(w, http.StatusBadRequest, "INVALID_TASK_ORDER", "任务顺序必须包含有效且不重复的任务 ID")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", "网盘不存在")
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "TASK_ORDER_CONFLICT", "任务列表已变化，请刷新后重新排序")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "TASK_ORDER_FAILED", err.Error())
	default:
		writeData(w, http.StatusOK, req)
	}
}

func resolveCanonicalPathForCompare(p string) string {
	clean := store.NormalizeLocalPath(p)
	if clean == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}

// validateTaskLocalPathConflict applies the task overlap rules (see
// store.ClassifyTaskPathConflict) against every other task, comparing both the
// symlink-resolved and the cleaned form of each path.
func (s *Server) validateTaskLocalPathConflict(ctx context.Context, remoteID, validLocal, mode, excludeTaskID string, checkCrossRemote bool) error {
	tasks, err := s.store.ListTasks(ctx)
	if err != nil {
		return err
	}
	rid := strings.TrimSpace(remoteID)
	candCanon := resolveCanonicalPathForCompare(validLocal)
	for _, existing := range tasks {
		if excludeTaskID != "" && existing.ID == excludeTaskID {
			continue
		}
		existingClean := store.NormalizeLocalPath(existing.LocalPath)
		existingCanon := resolveCanonicalPathForCompare(existing.LocalPath)
		pairs := [][2]string{{candCanon, existingCanon}}
		if existingCanon != existingClean || candCanon != validLocal {
			pairs = append(pairs, [2]string{validLocal, existingClean})
		}
		for _, pair := range pairs {
			kind, overlap := store.ClassifyTaskPathConflict(pair[0], rid, mode, pair[1], existing.RemoteID, existing.Mode, checkCrossRemote)
			if kind != store.PathConflictNone {
				return &store.LocalPathConflictError{
					Kind:           kind,
					RemoteID:       rid,
					CandidatePath:  validLocal,
					ExistingTaskID: existing.ID,
					ExistingPath:   existingClean,
					ExistingKind:   overlap,
				}
			}
		}
	}
	return nil
}

func writeTaskPathConflictError(w http.ResponseWriter, err error) bool {
	if errors.Is(err, store.ErrBackupPathConflict) {
		writeError(w, http.StatusConflict, "AUTO_BACKUP_PATH_CONFLICT", err.Error())
		return true
	}
	var pathErr *store.LocalPathConflictError
	if !errors.As(err, &pathErr) {
		return false
	}
	code := "LOCAL_PATH_NESTED"
	switch pathErr.Kind {
	case store.PathConflictDuplicate:
		code = "LOCAL_PATH_DUPLICATE"
	case store.PathConflictModeExclusive:
		code = "LOCAL_PATH_MODE_EXCLUSIVE"
	}
	writeError(w, http.StatusConflict, code, pathErr.Error())
	return true
}

func writeTaskRemotePathConflictError(w http.ResponseWriter, err error) bool {
	var pathErr *store.RemotePathConflictError
	if !errors.As(err, &pathErr) {
		return false
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"code": "REMOTE_PATH_CONFLICT", "message": pathErr.Error(), "details": pathErr},
	})
	return true
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		store.SyncTask
		StartMode *string `json:"start_mode"`
	}
	if err := decodeJSON(w, r, maxDefaultJSONBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	// Zero server-owned fields to prevent mass assignment from client input.
	req.RestorePending = false
	req.MirrorPending = false
	req.LastError = ""
	req.CreatedAt = 0
	req.UpdatedAt = 0
	req.LastSyncAt = 0
	req.NextSyncAt = 0

	req.RemoteID = strings.TrimSpace(req.RemoteID)
	req.LocalPath = strings.TrimSpace(req.LocalPath)
	req.RemotePath = strings.TrimSpace(req.RemotePath)
	startMode := "scheduled"
	if req.StartMode != nil {
		startMode = strings.TrimSpace(*req.StartMode)
	}
	switch startMode {
	case "immediate", "scheduled":
		req.Status = engine.StatusIdle
	case "paused":
		req.Status = engine.StatusPaused
	default:
		writeError(w, http.StatusBadRequest, "INVALID_START_MODE", "请选择立即启动、按计划运行或保存并暂停")
		return
	}
	if req.RemoteID == "" || req.LocalPath == "" || req.RemotePath == "" {
		writeError(w, http.StatusBadRequest, "INVALID_TASK", "关联网盘、源目录和远端路径均为必填项")
		return
	}
	if !provider.ValidTaskRoot(req.RemotePath) {
		writeError(w, http.StatusBadRequest, "INVALID_REMOTE_PATH", "远端路径包含不支持的路径分隔符或目录段")
		return
	}
	remote, err := s.store.GetRemote(r.Context(), s.cipher, req.RemoteID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "TASK_CREATE_FAILED", err.Error())
		return
	}
	if err := s.validateTaskSMBRootForRemote(r.Context(), remote, req.RemotePath); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_REMOTE_PATH", err.Error())
		return
	}
	if err := validateTaskCompressionForDriver(remote.Driver, req.CompressionEnabled); err != nil {
		writeError(w, http.StatusBadRequest, "COMPRESSION_UNSUPPORTED", err.Error())
		return
	}
	if !engine.SyncMode(req.Mode).Valid() {
		writeError(w, http.StatusBadRequest, "INVALID_MODE", "不支持的同步模式")
		return
	}
	priority, err := store.NormalizeTaskPriority(req.Priority)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PRIORITY", err.Error())
		return
	}
	req.Priority = priority
	if req.ExcludedCategories, err = filecategory.NormalizeCategories(req.ExcludedCategories); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_EXCLUDED_CATEGORIES", err.Error())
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
	if err := s.validateTaskLocalPathConflict(r.Context(), req.RemoteID, validLocal, req.Mode, "", true); err != nil {
		if writeTaskPathConflictError(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "TASKS_LIST_FAILED", err.Error())
		return
	}
	if req.MinFileSizeBytes < 0 {
		req.MinFileSizeBytes = 0
	}
	if req.MaxFileSizeBytes < 0 {
		req.MaxFileSizeBytes = 0
	}
	if req.MaxFileSizeBytes > 0 && req.MinFileSizeBytes > req.MaxFileSizeBytes {
		req.MinFileSizeBytes = req.MaxFileSizeBytes
	}
	if req.Concurrency <= 0 {
		req.Concurrency = provider.DefaultRemoteConcurrency(provider.DriverType(remote.Driver), remote.Config)
	}
	req.LocalPath = validLocal
	req.ID = ulid.Make().String()
	req.Enabled = true
	req.SortOrder = 0
	if err := s.store.CreateTask(r.Context(), req.SyncTask); err != nil {
		if writeTaskPathConflictError(w, err) {
			return
		}
		if writeTaskRemotePathConflictError(w, err) {
			return
		}
		writeError(w, http.StatusBadRequest, "TASK_CREATE_FAILED", err.Error())
		return
	}
	if s.scheduler != nil {
		_ = s.scheduler.ReloadTasks(context.Background())
	}
	s.Broadcast("task.state", map[string]any{"task_id": req.ID, "status": req.Status})
	created, err := s.store.GetTask(r.Context(), req.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASK_READ_FAILED", err.Error())
		return
	}
	response := struct {
		store.SyncTask
		StartWarning string `json:"start_warning,omitempty"`
	}{SyncTask: created}
	if startMode == "immediate" {
		if s.scheduler == nil {
			response.StartWarning = "任务已保存，同步调度器尚未初始化。"
		} else if err := s.scheduler.RunNow(context.Background(), req.ID, engine.TriggerManual); err != nil && !errors.Is(err, engine.ErrTaskAlreadyRunning) {
			response.StartWarning = "任务已保存，首次同步启动失败。" + err.Error()
		}
	}
	if issues, ierr := s.store.TaskRemotePathIssues(r.Context(), remote.Driver, req.SyncTask); ierr == nil {
		for _, issue := range issues {
			if issue.Severity != "blocked" {
				response.StartWarning = strings.TrimSpace(response.StartWarning + " " + issue.Error())
			}
		}
	}
	writeData(w, http.StatusCreated, response)
}

// taskPrecheckRequest mirrors the subset of task fields needed to validate a
// local tree against the target remote driver's naming rules.
type taskPrecheckRequest struct {
	taskFilterOptions
	TaskID     string `json:"task_id"`
	RemoteID   string `json:"remote_id"`
	LocalPath  string `json:"local_path"`
	RemotePath string `json:"remote_path"`
	Mode       string `json:"mode"`
}

func (s *Server) handlePrecheckTask(w http.ResponseWriter, r *http.Request) {
	var req taskPrecheckRequest
	if err := decodeJSON(w, r, 256<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	req.RemoteID = strings.TrimSpace(req.RemoteID)
	req.LocalPath = strings.TrimSpace(req.LocalPath)
	req.RemotePath = strings.TrimSpace(req.RemotePath)
	if req.RemoteID == "" || req.LocalPath == "" || req.RemotePath == "" {
		writeError(w, http.StatusBadRequest, "INVALID_TASK", "关联网盘、源目录和远端路径均为必填项")
		return
	}
	if !provider.ValidTaskRoot(req.RemotePath) {
		writeError(w, http.StatusBadRequest, "INVALID_REMOTE_PATH", "远端路径包含不支持的路径分隔符或目录段")
		return
	}
	if req.Mode == "" {
		req.Mode = string(engine.ModeUploadOnly)
	}
	if !engine.SyncMode(req.Mode).Valid() {
		writeError(w, http.StatusBadRequest, "INVALID_MODE", "不支持的同步模式")
		return
	}
	rem, err := s.store.GetRemote(r.Context(), s.cipher, req.RemoteID)
	if err != nil {
		writeError(w, http.StatusNotFound, "REMOTE_NOT_FOUND", "关联网盘不存在")
		return
	}
	driver, err := provider.ParseDriverType(rem.Driver)
	if err != nil {
		writeError(w, http.StatusBadRequest, "UNSUPPORTED_DRIVER", err.Error())
		return
	}
	if driver == provider.DriverSMB && !provider.ValidSMBTaskRoot(req.RemotePath) {
		writeError(w, http.StatusBadRequest, "INVALID_REMOTE_PATH", "SMB 远端路径必须包含共享名称")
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

	backup, err := s.store.GetAutomaticBackupSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "PRECHECK_FAILED", err.Error())
		return
	}
	if backup.Enabled && store.CheckLocalPathConflict(validLocal, backup.Path) != store.PathConflictNone {
		writeTaskPathConflictError(w, store.ErrBackupPathConflict)
		return
	}
	sizes, categoryRules, ok := s.resolveTaskFilter(w, r, req.taskFilterOptions)
	if !ok {
		return
	}
	issues, err := s.store.TaskRemotePathIssues(r.Context(), rem.Driver, store.SyncTask{
		ID: req.TaskID, RemoteID: req.RemoteID, RemotePath: req.RemotePath, Mode: req.Mode,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "PRECHECK_FAILED", err.Error())
		return
	}
	report := engine.NewPathPrecheckReport(driver)
	if !engine.SyncMode(req.Mode).IsDownload() {
		report, err = engine.PrecheckLocalDirectory(
			r.Context(), validLocal, driver, req.RemotePath,
			filecategory.MergeIgnoreRules(categoryRules, req.IgnoreRules), req.NormalizeNFC, sizes,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "PRECHECK_FAILED", fmt.Sprintf("路径预检失败：%v", err))
			return
		}
	}
	writeData(w, http.StatusOK, struct {
		engine.PathPrecheckReport
		RemotePathIssues []store.RemotePathConflictError `json:"remote_path_issues"`
	}{report, issues})
}

func validateTaskCompressionForDriver(rawDriver string, enabled bool) error {
	if !enabled {
		return nil
	}
	driver, err := provider.ParseDriverType(rawDriver)
	if err != nil {
		return err
	}
	if !provider.CompressionSupported(driver) {
		return fmt.Errorf("当前连接类型 %s 不支持客户端压缩", rawDriver)
	}
	return nil
}

func (s *Server) validateTaskCompression(ctx context.Context, remoteID string, enabled bool) error {
	if !enabled {
		return nil
	}
	rem, err := s.store.GetRemoteMetadata(ctx, remoteID)
	if err != nil {
		return fmt.Errorf("load remote for compression validation: %w", err)
	}
	return validateTaskCompressionForDriver(rem.Driver, enabled)
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	remove := func() error { return s.store.DeleteTask(r.Context(), id) }
	var err error
	if s.scheduler != nil {
		if err := s.scheduler.CancelRunsForRemoval(id); err != nil {
			writeError(w, http.StatusConflict, "TASK_STILL_RUNNING", "同步任务正在处理文件冲突，请稍后重试")
			return
		}
		waitCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if err := s.scheduler.WaitTaskIdle(waitCtx, id); err != nil {
			writeError(w, http.StatusConflict, "TASK_STILL_RUNNING", "同步任务尚未停止，请稍后重试")
			return
		}
		err = s.scheduler.UpdateTaskConfig(id, remove)
	} else {
		err = remove()
	}
	if errors.Is(err, engine.ErrTaskAlreadyRunning) {
		writeError(w, http.StatusConflict, "TASK_STILL_RUNNING", "同步任务尚未停止，请稍后重试")
		return
	}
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
		UploadBPS:    0,
		DownloadBPS:  0,
		Transfers:    []engine.ActiveTransfer{},
		TaskProgress: []engine.TaskTransferProgress{},
		ScanProgress: []engine.TaskScanProgress{},
	})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return io.EOF
	}
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes)).Decode(dst)
}

func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return nil
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes)).Decode(dst); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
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
