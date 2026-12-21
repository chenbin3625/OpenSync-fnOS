package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/notify"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

// configBackupSchema is the version of the decrypted payload layout.
const configBackupSchema = 1

// maxConfigBackupBytes bounds import request bodies (the envelope is base64 JSON).
const maxConfigBackupBytes = 16 << 20

// Leave room for JSON escaping, passphrase, task selections and path overrides.
const maxSealedBackupBytes = maxConfigBackupBytes - (1 << 20)

// configBackupPayload is the plaintext sealed inside the encrypted backup envelope.
type configBackupPayload struct {
	Schema        int                             `json:"schema"`
	AppVersion    string                          `json:"app_version"`
	ExportedAt    int64                           `json:"exported_at"`
	Remotes       []backupRemote                  `json:"remotes"`
	Tasks         []backupTask                    `json:"tasks"`
	Settings      *config.AppSettings             `json:"settings,omitempty"`
	Notifications *store.NotificationBackupBundle `json:"notifications,omitempty"`
}

type backupRemote struct {
	ID                 string            `json:"id"`
	Name               string            `json:"name"`
	Driver             string            `json:"driver"`
	Config             map[string]string `json:"config"`
	ProxyURL           string            `json:"proxy_url"`
	CryptEnabled       bool              `json:"crypt_enabled"`
	CryptConfig        map[string]string `json:"crypt_config,omitempty"`
	RateLimitQPS       float64           `json:"rate_limit_qps"`
	PollingIntervalSec int               `json:"polling_interval_sec"`
	BandwidthUpKBps    int               `json:"bandwidth_up_kbps"`
	BandwidthDownKBps  int               `json:"bandwidth_down_kbps"`
	ScheduleEnabled    bool              `json:"schedule_enabled"`
	ScheduleGrid       [][]bool          `json:"schedule_grid,omitempty"`
}

type backupTask struct {
	ID                  string   `json:"id"`
	RemoteID            string   `json:"remote_id"`
	LocalPath           string   `json:"local_path"`
	RemotePath          string   `json:"remote_path"`
	Priority            string   `json:"priority"`
	SortOrder           int      `json:"sort_order,omitempty"`
	Mode                string   `json:"mode"`
	ConflictPolicy      string   `json:"conflict_policy"`
	DeletePolicy        string   `json:"delete_policy"`
	IgnoreRules         []string `json:"ignore_rules"`
	ExcludedCategories  []string `json:"excluded_categories,omitempty"`
	WatchEnabled        bool     `json:"watch_enabled"`
	ScanIntervalSec     int      `json:"scan_interval_sec"`
	DeltaIntervalSec    int      `json:"delta_interval_sec"`
	FullScanIntervalSec int      `json:"full_scan_interval_sec,omitempty"`
	Concurrency         int      `json:"concurrency"`
	BandwidthUpKBps     int      `json:"bandwidth_up_kbps"`
	BandwidthDownKBps   int      `json:"bandwidth_down_kbps"`
	MinFileSizeBytes    int64    `json:"min_file_size_bytes"`
	MaxFileSizeBytes    int64    `json:"max_file_size_bytes"`
	MassDeleteThreshold float64  `json:"mass_delete_threshold"`
	MassDeleteMinCount  int      `json:"mass_delete_min_count,omitempty"`
	DirDeleteMinCount   int      `json:"dir_delete_min_count,omitempty"`
	DeleteGuardDisabled bool     `json:"delete_guard_disabled,omitempty"`
	CompressionEnabled  bool     `json:"compression_enabled"`
	CompressionMode     string   `json:"compression_mode"`
	CompressionLevel    int      `json:"compression_level"`
	NormalizeNFC        bool     `json:"normalize_nfc"`
}

// RegisterConfigBackupRoutes mounts encrypted configuration export and import endpoints.
func (s *Server) RegisterConfigBackupRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/system/config/export", s.handleConfigExport)
	mux.HandleFunc("POST /api/v1/system/config/import/preview", s.handleConfigImportPreview)
	mux.HandleFunc("POST /api/v1/system/config/import", s.handleConfigImport)
}

func (s *Server) handleConfigExport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Passphrase      string `json:"passphrase"`
		AdminPassword   string `json:"admin_password"`
		IncludeSettings *bool  `json:"include_settings"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if len([]rune(req.Passphrase)) < config.BackupMinPassphraseLen {
		writeError(w, http.StatusBadRequest, "BACKUP_PASSPHRASE_TOO_SHORT",
			fmt.Sprintf("备份口令至少需要 %d 个字符", config.BackupMinPassphraseLen))
		return
	}
	if !s.confirmAdminPassword(w, r, req.AdminPassword) {
		return
	}
	ctx := r.Context()
	payload, err := s.buildConfigBackupPayload(ctx, req.IncludeSettings == nil || *req.IncludeSettings)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CONFIG_EXPORT_FAILED", err.Error())
		return
	}
	plain, err := json.Marshal(payload)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CONFIG_EXPORT_FAILED", err.Error())
		return
	}
	s.backupCryptoMu.Lock()
	sealed, err := config.SealBackup(req.Passphrase, plain)
	s.backupCryptoMu.Unlock()
	clear(plain)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CONFIG_EXPORT_FAILED", err.Error())
		return
	}
	if len(sealed) > maxSealedBackupBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "CONFIG_BACKUP_TOO_LARGE", "配置过大，超出导入大小限制")
		return
	}
	filename := "opensync-config-" + time.Now().Format("20060102-150405") + ".osbak"
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(sealed); err == nil {
		if fingerprint, err := backupFingerprint(payload); err == nil {
			if encrypted, err := store.EncryptAutomaticBackupPassphrase(s.cipher, fingerprint); err == nil {
				_ = s.store.SaveConfigExportStatus(ctx, store.ConfigExportStatus{
					ExportedAt: payload.ExportedAt, IncludeSettings: payload.Settings != nil, Fingerprint: encrypted,
				})
			}
		}
	}
}

func (s *Server) buildConfigBackupPayload(ctx context.Context, includeSettings bool) (configBackupPayload, error) {
	remotes, err := s.store.ListRemotes(ctx, s.cipher)
	if err != nil {
		return configBackupPayload{}, fmt.Errorf("list remotes: %w", err)
	}
	tasks, err := s.store.ListTasks(ctx)
	if err != nil {
		return configBackupPayload{}, fmt.Errorf("list tasks: %w", err)
	}
	payload := configBackupPayload{
		Schema:     configBackupSchema,
		AppVersion: config.Version,
		ExportedAt: time.Now().Unix(),
		Remotes:    make([]backupRemote, 0, len(remotes)),
		Tasks:      make([]backupTask, 0, len(tasks)),
	}
	for _, rm := range remotes {
		payload.Remotes = append(payload.Remotes, backupRemote{
			ID: rm.ID, Name: rm.Name, Driver: rm.Driver, Config: rm.Config, ProxyURL: rm.ProxyURL,
			CryptEnabled: rm.CryptEnabled, CryptConfig: rm.CryptConfig, RateLimitQPS: rm.RateLimitQPS,
			PollingIntervalSec: rm.PollingIntervalSec, BandwidthUpKBps: rm.BandwidthUpKBps,
			BandwidthDownKBps: rm.BandwidthDownKBps, ScheduleEnabled: rm.ScheduleEnabled, ScheduleGrid: rm.ScheduleGrid,
		})
	}
	for _, t := range tasks {
		payload.Tasks = append(payload.Tasks, backupTask{
			ID: t.ID, RemoteID: t.RemoteID, LocalPath: t.LocalPath, RemotePath: t.RemotePath,
			Priority: t.Priority, SortOrder: t.SortOrder, Mode: t.Mode, ConflictPolicy: t.ConflictPolicy, DeletePolicy: t.DeletePolicy,
			IgnoreRules: t.IgnoreRules, WatchEnabled: t.WatchEnabled, ScanIntervalSec: t.ScanIntervalSec,
			ExcludedCategories: t.ExcludedCategories, FullScanIntervalSec: t.FullScanIntervalSec,
			DeltaIntervalSec: t.DeltaIntervalSec, Concurrency: t.Concurrency, BandwidthUpKBps: t.BandwidthUpKBps,
			BandwidthDownKBps: t.BandwidthDownKBps, MinFileSizeBytes: t.MinFileSizeBytes, MaxFileSizeBytes: t.MaxFileSizeBytes,
			MassDeleteThreshold: t.MassDeleteThreshold, CompressionEnabled: t.CompressionEnabled,
			MassDeleteMinCount: t.MassDeleteMinCount, DirDeleteMinCount: t.DirDeleteMinCount,
			DeleteGuardDisabled: t.DeleteGuardDisabled,
			CompressionMode:     t.CompressionMode, CompressionLevel: t.CompressionLevel, NormalizeNFC: t.NormalizeNFC,
		})
	}
	if includeSettings {
		settings, err := s.store.GetSettings(ctx)
		if err != nil {
			return configBackupPayload{}, fmt.Errorf("read settings: %w", err)
		}
		payload.Settings = &settings

		if err := s.ensureNotificationV2(ctx); err != nil {
			return configBackupPayload{}, fmt.Errorf("migrate notifications: %w", err)
		}
		globalNotif, err := s.store.GetNotificationGlobalSettings(ctx)
		if err != nil {
			return configBackupPayload{}, fmt.Errorf("read notification settings: %w", err)
		}
		globalNotif.SchemaVersion = 2
		if globalNotif.Events == nil {
			globalNotif.Events = map[string]bool{}
		}
		channels, err := s.store.ListNotificationChannels(ctx, s.cipher)
		if err != nil {
			return configBackupPayload{}, fmt.Errorf("list notification channels: %w", err)
		}
		cleanChannels := make([]store.NotificationChannelRecord, 0, len(channels))
		for _, ch := range channels {
			cleanChannels = append(cleanChannels, store.NotificationChannelRecord{
				ID:        ch.ID,
				Name:      ch.Name,
				Type:      ch.Type,
				Enabled:   ch.Enabled,
				Config:    cloneStrMap(ch.Config),
				Secrets:   cloneStrMap(ch.Secrets),
				Events:    cloneBoolMap(ch.Events),
				ProxyURL:  ch.ProxyURL,
				SortOrder: ch.SortOrder,
			})
		}
		payload.Notifications = &store.NotificationBackupBundle{
			Global:   globalNotif,
			Channels: cleanChannels,
		}
	}
	return payload, nil
}

// configImportRequest is shared by preview and import.
type configImportRequest struct {
	Backup     string `json:"backup"`
	Passphrase string `json:"passphrase"`
	// RemoteIDs selects backup connection IDs to import; nil imports every connection.
	RemoteIDs []string `json:"remote_ids"`
	// TaskIDs selects backup task IDs to import; nil imports every task without issues.
	TaskIDs []string `json:"task_ids"`
	// LocalPathOverrides maps a backup task ID to the local directory to use on this instance.
	LocalPathOverrides  map[string]string `json:"local_path_overrides"`
	ImportSettings      bool              `json:"import_settings"`
	ImportNotifications *bool             `json:"import_notifications,omitempty"`
}

type configImportRemotePlan struct {
	SourceID     string `json:"source_id"`
	Name         string `json:"name"`
	OriginalName string `json:"original_name"`
	Driver       string `json:"driver"`
	Renamed      bool   `json:"renamed"`
	CryptEnabled bool   `json:"crypt_enabled"`
	ID           string `json:"id,omitempty"`
}

type configImportTaskPlan struct {
	SourceID          string `json:"source_id"`
	RemoteSourceID    string `json:"remote_source_id"`
	RemoteName        string `json:"remote_name"`
	OriginalLocalPath string `json:"original_local_path"`
	LocalPath         string `json:"local_path"`
	RemotePath        string `json:"remote_path"`
	Mode              string `json:"mode"`
	// Status is ready, conflict, missing_path or invalid in previews; imported or skipped after import.
	Status           string                          `json:"status"`
	Message          string                          `json:"message,omitempty"`
	ID               string                          `json:"id,omitempty"`
	RemotePathIssues []store.RemotePathConflictError `json:"remote_path_issues,omitempty"`
}

type configImportPlan struct {
	AppVersion               string                   `json:"app_version"`
	ExportedAt               int64                    `json:"exported_at"`
	Remotes                  []configImportRemotePlan `json:"remotes"`
	Tasks                    []configImportTaskPlan   `json:"tasks"`
	HasSettings              bool                     `json:"has_settings"`
	SettingsImported         bool                     `json:"settings_imported"`
	HasNotifications         bool                     `json:"has_notifications"`
	NotificationChannelCount int                      `json:"notification_channel_count"`
	NotificationsImported    bool                     `json:"notifications_imported"`

	remotes       []store.Remote
	tasks         []store.SyncTask
	settings      *config.AppSettings
	notifications *store.NotificationBackupBundle
}

func (s *Server) decodeConfigImportRequest(w http.ResponseWriter, r *http.Request) (configImportRequest, configBackupPayload, bool) {
	var req configImportRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxConfigBackupBytes)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return req, configBackupPayload{}, false
	}
	if strings.TrimSpace(req.Backup) == "" {
		writeError(w, http.StatusBadRequest, "BACKUP_FILE_REQUIRED", "请选择要导入的配置备份文件")
		return req, configBackupPayload{}, false
	}
	if req.Passphrase == "" {
		writeError(w, http.StatusBadRequest, "BACKUP_PASSPHRASE_REQUIRED", "请输入导出备份时设置的口令")
		return req, configBackupPayload{}, false
	}
	s.backupCryptoMu.Lock()
	plain, err := config.OpenBackup(req.Passphrase, []byte(req.Backup))
	s.backupCryptoMu.Unlock()
	if errors.Is(err, config.ErrBackupPassphrase) {
		writeError(w, http.StatusBadRequest, "BACKUP_PASSPHRASE_INVALID", "备份口令错误，或备份文件已损坏、被修改，无法解密")
		return req, configBackupPayload{}, false
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "BACKUP_FORMAT_INVALID", "不是有效的 OpenSync 配置备份文件")
		return req, configBackupPayload{}, false
	}
	defer clear(plain)
	var decoded struct {
		configBackupPayload
		RawSettings *json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(plain, &decoded); err != nil {
		writeError(w, http.StatusBadRequest, "BACKUP_FORMAT_INVALID", "配置备份内容无法解析")
		return req, configBackupPayload{}, false
	}
	payload := decoded.configBackupPayload
	if decoded.RawSettings != nil {
		settings := config.DefaultAppSettings()
		if err := json.Unmarshal(*decoded.RawSettings, &settings); err != nil {
			writeError(w, http.StatusBadRequest, "BACKUP_FORMAT_INVALID", "配置备份中的全局设置无法解析")
			return req, configBackupPayload{}, false
		}
		payload.Settings = &settings
	}
	if payload.Schema != configBackupSchema {
		writeError(w, http.StatusBadRequest, "BACKUP_SCHEMA_UNSUPPORTED",
			fmt.Sprintf("不支持的配置备份版本 %d，请升级 OpenSync 后重试", payload.Schema))
		return req, configBackupPayload{}, false
	}
	return req, payload, true
}

func (s *Server) handleConfigImportPreview(w http.ResponseWriter, r *http.Request) {
	req, payload, ok := s.decodeConfigImportRequest(w, r)
	if !ok {
		return
	}
	plan, err := s.planConfigImport(r.Context(), req, payload)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CONFIG_IMPORT_PREVIEW_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, plan)
}

func (s *Server) handleConfigImport(w http.ResponseWriter, r *http.Request) {
	req, payload, ok := s.decodeConfigImportRequest(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	plan, err := s.planConfigImport(ctx, req, payload)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CONFIG_IMPORT_FAILED", err.Error())
		return
	}
	var settings *config.AppSettings
	if req.ImportSettings && plan.settings != nil {
		normalized := *plan.settings
		if verr := normalizeAppSettings(&normalized); verr != nil {
			writeError(w, http.StatusBadRequest, verr.code, "备份中的全局设置无效："+verr.message)
			return
		}
		settings = &normalized
	}
	wantNotifications := plan.notifications != nil && ((req.ImportNotifications != nil && *req.ImportNotifications) || (req.ImportNotifications == nil && req.ImportSettings))
	var notifBundle *store.NotificationBackupBundle
	if wantNotifications {
		validated, verr := validateNotificationBackupBundle(plan.notifications)
		if verr != nil {
			writeError(w, http.StatusBadRequest, "CONFIG_IMPORT_FAILED", "备份中的通知配置无效："+verr.Error())
			return
		}
		notifBundle = validated
	}
	importAll := func(resetTaskIDs []string) error {
		return s.store.ImportConfigWithNotifications(ctx, s.cipher, plan.remotes, plan.tasks, settings, resetTaskIDs, notifBundle)
	}
	if settings != nil {
		err = s.applyGlobalSettings(ctx, *settings, importAll)
	} else {
		err = importAll(nil)
	}
	if err != nil {
		if errors.Is(err, engine.ErrTaskAlreadyRunning) {
			writeError(w, http.StatusConflict, "TASK_ALREADY_RUNNING", "备份中的文件类别扩展名会影响正在同步的任务，请等待同步结束后再导入")
			return
		}
		if writeTaskPathConflictError(w, err) {
			return
		}
		if writeTaskRemotePathConflictError(w, err) {
			return
		}
		writeError(w, http.StatusBadRequest, "CONFIG_IMPORT_FAILED", err.Error())
		return
	}
	plan.SettingsImported = settings != nil
	plan.NotificationsImported = notifBundle != nil
	if s.scheduler != nil {
		_ = s.scheduler.ReloadTasks(context.Background())
	}
	for _, t := range plan.tasks {
		s.Broadcast("task.state", map[string]any{"task_id": t.ID, "status": engine.StatusPaused})
	}
	writeData(w, http.StatusOK, plan)
}

// planConfigImport maps backup records onto this instance: it renames remotes whose name
// is taken, assigns new IDs, and checks every selected task's local directory for
// existence, authorization and overlap with existing or other imported tasks.
func (s *Server) planConfigImport(ctx context.Context, req configImportRequest, payload configBackupPayload) (configImportPlan, error) {
	plan := configImportPlan{
		AppVersion:       payload.AppVersion,
		ExportedAt:       payload.ExportedAt,
		Remotes:          make([]configImportRemotePlan, 0, len(payload.Remotes)),
		Tasks:            make([]configImportTaskPlan, 0, len(payload.Tasks)),
		HasSettings:      payload.Settings != nil,
		HasNotifications: payload.Notifications != nil,
		settings:         payload.Settings,
		notifications:    payload.Notifications,
	}
	if payload.Notifications != nil {
		plan.NotificationChannelCount = len(payload.Notifications.Channels)
	}
	existingRemotes, err := s.store.ListRemotes(ctx, s.cipher)
	if err != nil {
		return plan, fmt.Errorf("list remotes: %w", err)
	}
	usedNames := make(map[string]bool, len(existingRemotes)+len(payload.Remotes))
	for _, rm := range existingRemotes {
		usedNames[rm.Name] = true
	}

	selectedRemotes := selectionSet(req.RemoteIDs)
	remoteByID := make(map[string]*configImportRemotePlan, len(payload.Remotes))
	newRemoteIDs := make(map[string]string, len(payload.Remotes))
	for _, br := range payload.Remotes {
		driver := strings.ToLower(strings.TrimSpace(br.Driver))
		name := strings.TrimSpace(br.Name)
		if _, err := provider.ParseDriverType(driver); err != nil || name == "" || br.ID == "" {
			continue
		}
		if newRemoteIDs[br.ID] != "" || (selectedRemotes != nil && !selectedRemotes[br.ID]) {
			continue
		}
		finalName := uniqueImportedRemoteName(name, usedNames)
		usedNames[finalName] = true
		id := ulid.Make().String()
		newRemoteIDs[br.ID] = id
		cfg := br.Config
		if cfg == nil {
			cfg = map[string]string{}
		}
		plan.remotes = append(plan.remotes, store.Remote{
			ID: id, Name: finalName, Driver: driver, Config: cfg, ProxyURL: strings.TrimSpace(br.ProxyURL),
			CryptEnabled: br.CryptEnabled, CryptConfig: br.CryptConfig, RateLimitQPS: br.RateLimitQPS,
			PollingIntervalSec: br.PollingIntervalSec, BandwidthUpKBps: br.BandwidthUpKBps,
			BandwidthDownKBps: br.BandwidthDownKBps, ScheduleEnabled: br.ScheduleEnabled, ScheduleGrid: br.ScheduleGrid,
			Status: "ready",
		})
		plan.Remotes = append(plan.Remotes, configImportRemotePlan{
			SourceID: br.ID, Name: finalName, OriginalName: name, Driver: driver,
			Renamed: finalName != name, CryptEnabled: br.CryptEnabled, ID: id,
		})
	}
	for i := range plan.Remotes {
		remoteByID[plan.Remotes[i].SourceID] = &plan.Remotes[i]
	}

	existingTasks, err := s.store.ListTasks(ctx)
	if err != nil {
		return plan, fmt.Errorf("list tasks: %w", err)
	}
	backup, err := s.store.GetAutomaticBackupSettings(ctx)
	if err != nil {
		return plan, err
	}
	type claimedPath struct {
		path, canon, owner string
		remoteID, mode     string
	}
	claimed := make([]claimedPath, 0, len(existingTasks)+len(payload.Tasks))
	for _, t := range existingTasks {
		claimed = append(claimed, claimedPath{
			path:     store.NormalizeLocalPath(t.LocalPath),
			canon:    resolveCanonicalPathForCompare(t.LocalPath),
			owner:    "已有任务",
			remoteID: t.RemoteID, mode: t.Mode,
		})
	}
	selected := selectionSet(req.TaskIDs)
	remoteClaims := make(map[string][]store.SyncTask)

	for _, bt := range payload.Tasks {
		item := configImportTaskPlan{
			SourceID: bt.ID, RemoteSourceID: bt.RemoteID, OriginalLocalPath: bt.LocalPath,
			LocalPath: bt.LocalPath, RemotePath: bt.RemotePath, Mode: bt.Mode, Status: "ready",
		}
		if override, ok := req.LocalPathOverrides[bt.ID]; ok && strings.TrimSpace(override) != "" {
			item.LocalPath = strings.TrimSpace(override)
		}
		rp := remoteByID[bt.RemoteID]
		if rp != nil {
			item.RemoteName = rp.Name
		}
		if selected != nil && !selected[bt.ID] {
			item.Status = "skipped"
			item.Message = "未选择导入"
			plan.Tasks = append(plan.Tasks, item)
			continue
		}
		msg := validateBackupTask(bt, rp)
		if rp == nil && selectedRemotes != nil && backupHasRemote(payload.Remotes, bt.RemoteID) {
			msg = "关联的网盘连接未选择导入"
		}
		if msg != "" {
			item.Status = "invalid"
			item.Message = msg
			plan.Tasks = append(plan.Tasks, item)
			continue
		}
		validLocal, err := s.fnosMgr.ValidatePath(item.LocalPath)
		if err != nil {
			item.Status = "missing_path"
			switch {
			case errors.Is(err, fnos.ErrPathNotAuthorized):
				item.Message = "本地目录未授权给 OpenSync，请在 fnOS 应用设置中授权或改用其他目录"
			case errors.Is(err, fnos.ErrPathNotDir):
				item.Message = "本地路径不是目录"
			default:
				item.Message = "本地目录不存在，请先创建目录或改用其他目录"
			}
			plan.Tasks = append(plan.Tasks, item)
			continue
		}
		item.LocalPath = validLocal
		if backup.Enabled && store.CheckLocalPathConflict(validLocal, backup.Path) != store.PathConflictNone {
			item.Status, item.Message = "conflict", store.ErrBackupPathConflict.Error()
			plan.Tasks = append(plan.Tasks, item)
			continue
		}
		candCanon := resolveCanonicalPathForCompare(validLocal)
		for _, c := range claimed {
			kind, overlap := store.ClassifyTaskPathConflict(candCanon, rp.ID, bt.Mode, c.canon, c.remoteID, c.mode, true)
			if kind == store.PathConflictNone {
				kind, overlap = store.ClassifyTaskPathConflict(validLocal, rp.ID, bt.Mode, c.path, c.remoteID, c.mode, true)
			}
			if kind == store.PathConflictNone {
				continue
			}
			item.Status = "conflict"
			switch overlap {
			case store.PathConflictDuplicate:
				item.Message = fmt.Sprintf("本地目录与%s（%s）相同", c.owner, c.path)
			case store.PathConflictSubdir:
				item.Message = fmt.Sprintf("本地目录位于%s（%s）的目录内", c.owner, c.path)
			default:
				item.Message = fmt.Sprintf("本地目录包含%s（%s）的目录", c.owner, c.path)
			}
			break
		}
		if item.Status != "ready" {
			plan.Tasks = append(plan.Tasks, item)
			continue
		}
		candidate := store.SyncTask{ID: bt.ID, RemoteID: rp.ID, RemotePath: bt.RemotePath, Mode: bt.Mode}
		for _, other := range remoteClaims[rp.ID] {
			if issue := store.ClassifyTaskRemotePath(rp.Driver, candidate, other); issue != nil {
				item.RemotePathIssues = append(item.RemotePathIssues, *issue)
				if issue.Severity == "blocked" {
					item.Status = "conflict"
				}
				if item.Message == "" || issue.Severity == "blocked" {
					item.Message = issue.Error()
				}
			}
		}
		if item.Status != "ready" {
			plan.Tasks = append(plan.Tasks, item)
			continue
		}
		remoteClaims[rp.ID] = append(remoteClaims[rp.ID], candidate)
		claimed = append(claimed, claimedPath{
			path: validLocal, canon: candCanon, owner: "本次导入的其他任务", remoteID: rp.ID, mode: bt.Mode,
		})
		item.ID = ulid.Make().String()
		plan.tasks = append(plan.tasks, store.SyncTask{
			ID: item.ID, RemoteID: rp.ID, LocalPath: validLocal, RemotePath: bt.RemotePath,
			Priority: bt.Priority, SortOrder: bt.SortOrder, Mode: bt.Mode, ConflictPolicy: bt.ConflictPolicy, DeletePolicy: bt.DeletePolicy,
			IgnoreRules: bt.IgnoreRules, WatchEnabled: bt.WatchEnabled, ScanIntervalSec: bt.ScanIntervalSec,
			ExcludedCategories: bt.ExcludedCategories, FullScanIntervalSec: bt.FullScanIntervalSec,
			DeltaIntervalSec: bt.DeltaIntervalSec, Concurrency: bt.Concurrency, BandwidthUpKBps: bt.BandwidthUpKBps,
			BandwidthDownKBps: bt.BandwidthDownKBps, MinFileSizeBytes: bt.MinFileSizeBytes, MaxFileSizeBytes: bt.MaxFileSizeBytes,
			MassDeleteThreshold: bt.MassDeleteThreshold, CompressionEnabled: bt.CompressionEnabled,
			MassDeleteMinCount: bt.MassDeleteMinCount, DirDeleteMinCount: bt.DirDeleteMinCount,
			DeleteGuardDisabled: bt.DeleteGuardDisabled,
			CompressionMode:     bt.CompressionMode, CompressionLevel: bt.CompressionLevel, NormalizeNFC: bt.NormalizeNFC,
			// Imported tasks wait for the user to start them and full-scan before any deletion.
			Enabled: true, Status: engine.StatusPaused, RestorePending: true,
		})
		plan.Tasks = append(plan.Tasks, item)
	}
	return plan, nil
}

// validateBackupTask returns a user-facing reason when a backup task cannot be imported as-is.
func validateBackupTask(bt backupTask, rp *configImportRemotePlan) string {
	if rp == nil {
		return "关联的网盘连接不在备份中"
	}
	if !engine.SyncMode(bt.Mode).Valid() {
		return "同步模式无效"
	}
	if strings.TrimSpace(bt.LocalPath) == "" || bt.RemotePath == "" || !provider.ValidTaskRoot(bt.RemotePath) {
		return "本地目录或远端路径无效"
	}
	if _, err := store.NormalizeTaskPriority(bt.Priority); err != nil {
		return "任务优先级无效"
	}
	if bt.SortOrder < 0 {
		return "任务排序无效"
	}
	if bt.CompressionEnabled {
		driver, err := provider.ParseDriverType(rp.Driver)
		if err != nil || !provider.CompressionSupported(driver) {
			return "当前连接类型不支持客户端压缩"
		}
	}
	return ""
}

// selectionSet returns nil (select all) for a nil list, otherwise the set of listed IDs.
func selectionSet(ids []string) map[string]bool {
	if ids == nil {
		return nil
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

func backupHasRemote(remotes []backupRemote, id string) bool {
	for _, r := range remotes {
		if r.ID == id {
			return true
		}
	}
	return false
}

func uniqueImportedRemoteName(name string, used map[string]bool) string {
	if !used[name] {
		return name
	}
	candidate := name + " (导入)"
	for i := 2; used[candidate]; i++ {
		candidate = fmt.Sprintf("%s (导入 %d)", name, i)
	}
	return candidate
}

func validateNotificationBackupBundle(bundle *store.NotificationBackupBundle) (*store.NotificationBackupBundle, error) {
	global := bundle.Global
	global.SchemaVersion = 2
	if global.Events == nil {
		global.Events = map[string]bool{}
	} else {
		global.Events = cloneBoolMap(global.Events)
	}
	seenIDs := make(map[string]bool, len(bundle.Channels))
	cleanChannels := make([]store.NotificationChannelRecord, 0, len(bundle.Channels))
	for _, ch := range bundle.Channels {
		name, err := validateNotificationChannelName(ch.Name)
		if err != nil {
			return nil, err
		}
		p, ok := notify.Get(strings.TrimSpace(ch.Type))
		if !ok {
			return nil, fmt.Errorf("不支持的通知渠道类型 %q", ch.Type)
		}
		proxyURL, err := normalizeChannelProxy(p, ch.ProxyURL)
		if err != nil {
			return nil, err
		}
		cfg, secrets, err := notify.FilterMaps(p.Meta(), ch.Config, ch.Secrets)
		if err != nil {
			return nil, err
		}
		normCfg, normSecrets := p.Normalize(cfg, secrets)
		if err := p.Validate(normCfg, normSecrets); err != nil {
			return nil, err
		}
		id := strings.TrimSpace(ch.ID)
		if id == "" {
			id = ulid.Make().String()
		}
		if seenIDs[id] {
			return nil, fmt.Errorf("通知渠道 ID %q 重复", id)
		}
		seenIDs[id] = true
		cleanChannels = append(cleanChannels, store.NotificationChannelRecord{
			ID:        id,
			Name:      name,
			Type:      p.Meta().Type,
			Enabled:   ch.Enabled,
			Config:    normCfg,
			Secrets:   normSecrets,
			Events:    cloneBoolMap(ch.Events),
			ProxyURL:  proxyURL,
			SortOrder: ch.SortOrder,
		})
	}
	return &store.NotificationBackupBundle{
		Global:   global,
		Channels: cleanChannels,
	}, nil
}
