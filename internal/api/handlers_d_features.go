package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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

type notificationGlobalSettingsDTO struct {
	Enabled bool            `json:"enabled"`
	Events  map[string]bool `json:"events"`
}

type notificationChannelResponse struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	Enabled       bool              `json:"enabled"`
	Config        map[string]string `json:"config"`
	SecretStatus  map[string]bool   `json:"secret_status"`
	Events        map[string]bool   `json:"events"`
	ProxyURL      string            `json:"proxy_url"`
	SortOrder     int               `json:"sort_order"`
	LastSuccessAt int64             `json:"last_success_at"`
	LastErrorAt   int64             `json:"last_error_at"`
	LastError     string            `json:"last_error"`
	PendingCount  int               `json:"pending_count"`
	CreatedAt     int64             `json:"created_at"`
	UpdatedAt     int64             `json:"updated_at"`
}

type notificationChannelUpsertRequest struct {
	Name         string            `json:"name"`
	Type         string            `json:"type"`
	Enabled      bool              `json:"enabled"`
	Config       map[string]string `json:"config"`
	Secrets      map[string]string `json:"secrets"`
	ClearSecrets []string          `json:"clear_secrets"`
	Events       map[string]bool   `json:"events"` // omitted or null => nil (inherit global); {} => custom empty override
	ProxyURL     string            `json:"proxy_url"`
	SortOrder    *int              `json:"sort_order"`
}

type notificationChannelDraftTestRequest struct {
	ID           string            `json:"id"`
	Type         string            `json:"type"`
	Config       map[string]string `json:"config"`
	Secrets      map[string]string `json:"secrets"`
	ClearSecrets []string          `json:"clear_secrets"`
	ProxyURL     string            `json:"proxy_url"`
}

type notificationDeliveryResponse struct {
	EventID        string `json:"event_id"`
	Channel        string `json:"channel"`
	ChannelName    string `json:"channel_name,omitempty"`
	Phase          string `json:"phase"`
	EventType      string `json:"event_type"`
	Title          string `json:"title"`
	Message        string `json:"message"`
	DueAt          int64  `json:"due_at"`
	Attempts       int    `json:"attempts"`
	LastError      string `json:"last_error"`
	EventCreatedAt int64  `json:"event_created_at"`
}

type credentialExpiry struct {
	RemoteID      string `json:"remote_id"`
	RemoteName    string `json:"remote_name"`
	ExpiresAt     int64  `json:"expires_at"`
	DaysRemaining int    `json:"days_remaining"`
	Status        string `json:"status"`
	AutoRefresh   bool   `json:"auto_refresh"`
}

type healthTask struct {
	TaskID              string `json:"task_id"`
	RemoteID            string `json:"remote_id"`
	Status              string `json:"status"`
	Enabled             bool   `json:"enabled"`
	LastSuccessAt       int64  `json:"last_success_at"`
	LastSuccessKnown    bool   `json:"last_success_known"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	PendingCount        *int   `json:"pending_count"`
	LongTimeWithoutSync bool   `json:"long_time_without_sync"`
}

type healthReport struct {
	GeneratedAt         int64            `json:"generated_at"`
	Tasks               []healthTask     `json:"tasks"`
	TotalTasks          int              `json:"total_tasks"`
	HealthyTasks        int              `json:"healthy_tasks"`
	PendingCount        int              `json:"pending_count"`
	LongTimeWithoutSync int              `json:"long_time_without_sync"`
	Today               store.DailyStats `json:"today"`
}

type pendingItem struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Title     string `json:"title"`
	Message   string `json:"message"`
	RemoteID  string `json:"remote_id,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	CreatedAt int64  `json:"created_at"`
	Status    string `json:"status"`
}

func (s *Server) RegisterDFeatureRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/notifications", s.handleListNotifications)
	mux.HandleFunc("POST /api/v1/notifications/read", s.handleReadNotifications)
	mux.HandleFunc("GET /api/v1/system/notification-providers", s.handleListNotificationProviders)
	mux.HandleFunc("GET /api/v1/system/notification-settings", s.handleGetNotificationSettings)
	mux.HandleFunc("PUT /api/v1/system/notification-settings", s.handlePutNotificationSettings)
	mux.HandleFunc("GET /api/v1/system/notification-channels", s.handleListNotificationChannels)
	mux.HandleFunc("POST /api/v1/system/notification-channels", s.handleCreateNotificationChannel)
	mux.HandleFunc("PUT /api/v1/system/notification-channels/{id}", s.handleUpdateNotificationChannel)
	mux.HandleFunc("DELETE /api/v1/system/notification-channels/{id}", s.handleDeleteNotificationChannel)
	mux.HandleFunc("POST /api/v1/system/notification-channels/{id}/test", s.handleTestSavedNotificationChannel)
	mux.HandleFunc("POST /api/v1/system/notification-channels/test", s.handleTestDraftNotificationChannel)
	mux.HandleFunc("POST /api/v1/system/notification-test", s.handleNotificationTest)
	mux.HandleFunc("GET /api/v1/system/notification-deliveries", s.handleListNotificationDeliveries)
	mux.HandleFunc("POST /api/v1/system/notification-deliveries/retry", s.handleRetryNotificationDeliveries)
	mux.HandleFunc("DELETE /api/v1/system/notification-deliveries", s.handleClearNotificationDeliveries)
	mux.HandleFunc("GET /api/v1/system/health", s.handleHealthReport)
	mux.HandleFunc("GET /api/v1/system/pending", s.handlePendingCenter)
	mux.HandleFunc("GET /api/v1/remotes/credential-expiry", s.handleCredentialExpiry)
	mux.HandleFunc("GET /api/v1/system/config/auto-backup", s.handleGetAutomaticBackup)
	mux.HandleFunc("PUT /api/v1/system/config/auto-backup", s.handlePutAutomaticBackup)
	mux.HandleFunc("POST /api/v1/system/config/auto-backup/run", s.handleRunAutomaticBackup)
}

func (s *Server) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	var items []store.NotificationEvent
	var err error
	if r.URL.Query().Get("view") == "center-history" {
		items, err = s.store.ListCenterNotifications(r.Context(), true)
	} else {
		items, err = s.store.ListNotificationEvents(r.Context(), r.URL.Query().Get("status") != "all", 200)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATIONS_READ_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]any{"items": items, "open_count": countOpenNotifications(items)})
}

func countOpenNotifications(items []store.NotificationEvent) int {
	count := 0
	for _, item := range items {
		if item.Status == "open" && item.ReadAt == 0 {
			count++
		}
	}
	return count
}

func (s *Server) handleReadNotifications(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if err := s.store.MarkNotificationEventsRead(r.Context(), req.IDs); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATIONS_UPDATE_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]int{"read": len(req.IDs)})
}

func (s *Server) ensureNotificationV2Locked(ctx context.Context) error {
	return s.store.EnsureNotificationSettingsV2(ctx, s.cipher)
}

func (s *Server) ensureNotificationV2(ctx context.Context) error {
	s.notificationMu.Lock()
	defer s.notificationMu.Unlock()
	return s.ensureNotificationV2Locked(ctx)
}

func normalizeChannelProxy(p notify.Provider, raw string) (string, error) {
	if !p.Meta().SupportsProxy {
		return "", nil
	}
	trimmed := strings.TrimSpace(raw)
	if strings.EqualFold(trimmed, "direct") {
		return "direct", nil
	}
	if trimmed != "" {
		if err := provider.ValidateProxySetting(trimmed); err != nil {
			return "", errors.New("代理地址无效，仅支持 http、https、socks5、socks5h 或 direct")
		}
	}
	return trimmed, nil
}

func cloneStrMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneBoolMap(in map[string]bool) map[string]bool {
	if in == nil {
		return nil
	}
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func mergeNotificationSecrets(p notify.Provider, oldCfg, newCfg, oldSecrets, incomingSecrets map[string]string, clearSecrets []string) (map[string]string, error) {
	merged, err := notify.MergeSecrets(p, oldCfg, newCfg, oldSecrets, incomingSecrets, clearSecrets)
	if err != nil {
		return nil, err
	}
	bindings := p.SecretBindings()
	if len(bindings) == 0 {
		return merged, nil
	}
	meta := p.Meta()
	secKeys := notify.SecretKeys(meta)
	labels := make(map[string]string, len(meta.Fields))
	for _, f := range meta.Fields {
		if strings.TrimSpace(f.Label) != "" {
			labels[f.Key] = f.Label
		} else {
			labels[f.Key] = f.Key
		}
	}
	clearSet := make(map[string]bool, len(clearSecrets))
	for _, k := range clearSecrets {
		if t := strings.TrimSpace(k); t != "" {
			clearSet[t] = true
		}
	}
	_, normOldSec := p.Normalize(nil, cloneStrMap(oldSecrets))
	_, normNewSec := p.Normalize(nil, cloneStrMap(merged))
	for _, f := range meta.Fields {
		if !f.Secret {
			continue
		}
		secKey := f.Key
		if incomingSecrets[secKey] != "" || clearSet[secKey] || oldSecrets[secKey] == "" {
			continue
		}
		var changed []string
		seen := make(map[string]bool)
		for _, boundKey := range bindings[secKey] {
			if !secKeys[boundKey] {
				continue
			}
			if normOldSec[boundKey] != normNewSec[boundKey] {
				lbl := labels[boundKey]
				if lbl == "" {
					lbl = boundKey
				}
				if !seen[lbl] {
					seen[lbl] = true
					changed = append(changed, lbl)
				}
			}
		}
		if len(changed) > 0 {
			return nil, fmt.Errorf("%w: 更改 %s 后请重新输入%s",
				notify.ErrSecretReentryRequired,
				strings.Join(changed, "、"),
				labels[secKey],
			)
		}
	}
	return merged, nil
}

func publicNotificationChannel(ch store.NotificationChannelRecord, pendingCount int) notificationChannelResponse {
	cfg := ch.Config
	if cfg == nil {
		cfg = map[string]string{}
	}
	status := map[string]bool{}
	if p, ok := notify.Get(ch.Type); ok {
		status = notify.SecretStatus(p.Meta(), ch.Secrets)
	}
	return notificationChannelResponse{
		ID:            ch.ID,
		Name:          ch.Name,
		Type:          ch.Type,
		Enabled:       ch.Enabled,
		Config:        cfg,
		SecretStatus:  status,
		Events:        ch.Events,
		ProxyURL:      ch.ProxyURL,
		SortOrder:     ch.SortOrder,
		LastSuccessAt: ch.LastSuccessAt,
		LastErrorAt:   ch.LastErrorAt,
		LastError:     ch.LastError,
		PendingCount:  pendingCount,
		CreatedAt:     ch.CreatedAt,
		UpdatedAt:     ch.UpdatedAt,
	}
}

func (s *Server) handleListNotificationProviders(w http.ResponseWriter, r *http.Request) {
	writeData(w, http.StatusOK, notify.ListMeta())
}

func (s *Server) handleGetNotificationSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.ensureNotificationV2(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_SETTINGS_READ_FAILED", err.Error())
		return
	}
	settings, err := s.store.GetNotificationGlobalSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_SETTINGS_READ_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, notificationGlobalSettingsDTO{
		Enabled: settings.Enabled,
		Events:  settings.Events,
	})
}

func (s *Server) handlePutNotificationSettings(w http.ResponseWriter, r *http.Request) {
	var req notificationGlobalSettingsDTO
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if req.Events == nil {
		req.Events = map[string]bool{}
	}
	ctx := r.Context()
	s.notificationMu.Lock()
	defer s.notificationMu.Unlock()
	if err := s.ensureNotificationV2Locked(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_SETTINGS_SAVE_FAILED", err.Error())
		return
	}
	settings := store.NotificationGlobalSettings{
		SchemaVersion: 2,
		Enabled:       req.Enabled,
		Events:        req.Events,
	}
	if err := s.store.SaveNotificationGlobalSettings(ctx, settings); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_SETTINGS_SAVE_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, notificationGlobalSettingsDTO{
		Enabled: settings.Enabled,
		Events:  settings.Events,
	})
}

func (s *Server) handleListNotificationChannels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.ensureNotificationV2(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_CHANNELS_READ_FAILED", err.Error())
		return
	}
	channels, err := s.store.ListNotificationChannels(ctx, s.cipher)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_CHANNELS_READ_FAILED", err.Error())
		return
	}
	pendingCounts, err := s.store.CountPendingNotificationDeliveriesByChannel(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_CHANNELS_READ_FAILED", err.Error())
		return
	}
	items := make([]notificationChannelResponse, 0, len(channels))
	for _, ch := range channels {
		items = append(items, publicNotificationChannel(ch, pendingCounts[ch.ID]))
	}
	writeData(w, http.StatusOK, items)
}

func validateNotificationChannelName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("请填写通知渠道名称")
	}
	if len([]rune(name)) > 64 {
		return "", errors.New("通知渠道名称不能超过 64 个字符")
	}
	return name, nil
}

func (s *Server) handleCreateNotificationChannel(w http.ResponseWriter, r *http.Request) {
	var req notificationChannelUpsertRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	p, ok := notify.Get(strings.TrimSpace(req.Type))
	if !ok {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", "不支持的通知渠道")
		return
	}
	name, err := validateNotificationChannelName(req.Name)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", err.Error())
		return
	}
	proxyURL, err := normalizeChannelProxy(p, req.ProxyURL)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	cfg, secrets, err := notify.FilterMaps(p.Meta(), req.Config, req.Secrets)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", err.Error())
		return
	}
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", err.Error())
		return
	}
	ctx := r.Context()
	s.notificationMu.Lock()
	defer s.notificationMu.Unlock()
	if err := s.ensureNotificationV2Locked(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_CHANNEL_SAVE_FAILED", err.Error())
		return
	}
	sortOrder := 0
	if req.SortOrder != nil {
		sortOrder = *req.SortOrder
	} else if existing, err := s.store.ListNotificationChannels(ctx, s.cipher); err == nil {
		sortOrder = len(existing)
	}
	now := time.Now().Unix()
	rec := store.NotificationChannelRecord{
		ID:        ulid.Make().String(),
		Name:      name,
		Type:      p.Meta().Type,
		Enabled:   req.Enabled,
		Config:    normCfg,
		Secrets:   normSecrets,
		Events:    cloneBoolMap(req.Events),
		ProxyURL:  proxyURL,
		SortOrder: sortOrder,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.store.CreateNotificationChannel(ctx, s.cipher, rec); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_CHANNEL_SAVE_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusCreated, publicNotificationChannel(rec, 0))
}

func (s *Server) handleUpdateNotificationChannel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", "缺少通知渠道 ID")
		return
	}
	var req notificationChannelUpsertRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	ctx := r.Context()
	s.notificationMu.Lock()
	defer s.notificationMu.Unlock()
	if err := s.ensureNotificationV2Locked(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_CHANNEL_SAVE_FAILED", err.Error())
		return
	}
	existing, err := s.store.GetNotificationChannel(ctx, s.cipher, id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "NOTIFICATION_CHANNEL_NOT_FOUND", "通知渠道不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_CHANNEL_READ_FAILED", err.Error())
		return
	}
	reqType := strings.TrimSpace(req.Type)
	if reqType != "" && reqType != existing.Type {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", "不支持更改已有通知渠道的类型")
		return
	}
	p, ok := notify.Get(existing.Type)
	if !ok {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", "不支持的通知渠道")
		return
	}
	name, err := validateNotificationChannelName(req.Name)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", err.Error())
		return
	}
	proxyURL, err := normalizeChannelProxy(p, req.ProxyURL)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	cfg, secrets, err := notify.FilterMaps(p.Meta(), req.Config, req.Secrets)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", err.Error())
		return
	}
	mergedSecrets, err := mergeNotificationSecrets(p, existing.Config, cfg, existing.Secrets, secrets, req.ClearSecrets)
	if err != nil {
		if errors.Is(err, notify.ErrSecretReentryRequired) {
			writeError(w, http.StatusBadRequest, "NOTIFICATION_SECRET_REQUIRED", err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", err.Error())
		return
	}
	normCfg, normSecrets := p.Normalize(cfg, mergedSecrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", err.Error())
		return
	}
	updated := existing
	updated.Name = name
	updated.Enabled = req.Enabled
	updated.Config = normCfg
	updated.Secrets = normSecrets
	updated.Events = cloneBoolMap(req.Events)
	updated.ProxyURL = proxyURL
	if req.SortOrder != nil {
		updated.SortOrder = *req.SortOrder
	}
	updated.UpdatedAt = time.Now().Unix()
	if err := s.store.UpdateNotificationChannel(ctx, s.cipher, updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "NOTIFICATION_CHANNEL_NOT_FOUND", "通知渠道不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_CHANNEL_SAVE_FAILED", err.Error())
		return
	}
	pendingCount := 0
	if counts, err := s.store.CountPendingNotificationDeliveriesByChannel(ctx); err == nil {
		pendingCount = counts[updated.ID]
	}
	writeData(w, http.StatusOK, publicNotificationChannel(updated, pendingCount))
}

func (s *Server) handleDeleteNotificationChannel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", "缺少通知渠道 ID")
		return
	}
	ctx := r.Context()
	s.notificationMu.Lock()
	defer s.notificationMu.Unlock()
	if err := s.ensureNotificationV2Locked(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_CHANNEL_DELETE_FAILED", err.Error())
		return
	}
	if err := s.store.DeleteNotificationChannel(ctx, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "NOTIFICATION_CHANNEL_NOT_FOUND", "通知渠道不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_CHANNEL_DELETE_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleTestSavedNotificationChannel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", "缺少通知渠道 ID")
		return
	}
	ctx := r.Context()
	if err := s.ensureNotificationV2(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_TEST_FAILED", err.Error())
		return
	}
	ch, err := s.store.GetNotificationChannel(ctx, s.cipher, id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "NOTIFICATION_CHANNEL_NOT_FOUND", "通知渠道不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_TEST_FAILED", err.Error())
		return
	}
	testMsg := notify.BuildMessage("test-"+ulid.Make().String(), "test", string(notify.PhaseTest), "OpenSync 测试通知", "这是一条渠道测试消息", time.Now())
	err = s.deliverToChannel(ctx, ch, testMsg)
	errStr := ""
	if err != nil {
		errStr = notify.ClampErrorMessage(err.Error(), 256)
	}
	_ = s.store.RecordNotificationChannelHealth(ctx, ch.ID, err == nil, errStr, time.Now().Unix())
	if err != nil {
		writeError(w, http.StatusBadGateway, "NOTIFICATION_TEST_FAILED", errStr)
		return
	}
	writeData(w, http.StatusOK, map[string]any{"ok": true, "channel": ch.ID, "message": "测试通知已发送"})
}

func (s *Server) handleTestDraftNotificationChannel(w http.ResponseWriter, r *http.Request) {
	var req notificationChannelDraftTestRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	p, ok := notify.Get(strings.TrimSpace(req.Type))
	if !ok {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", "不支持的通知渠道")
		return
	}
	proxyURL, err := normalizeChannelProxy(p, req.ProxyURL)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	cfg, secrets, err := notify.FilterMaps(p.Meta(), req.Config, req.Secrets)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", err.Error())
		return
	}
	ctx := r.Context()
	if id := strings.TrimSpace(req.ID); id != "" {
		if err := s.ensureNotificationV2(ctx); err != nil {
			writeError(w, http.StatusInternalServerError, "NOTIFICATION_TEST_FAILED", err.Error())
			return
		}
		existing, err := s.store.GetNotificationChannel(ctx, s.cipher, id)
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "NOTIFICATION_CHANNEL_NOT_FOUND", "通知渠道不存在")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "NOTIFICATION_TEST_FAILED", err.Error())
			return
		}
		if existing.Type != p.Meta().Type {
			writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", "不支持更改已有通知渠道的类型")
			return
		}
		secrets, err = mergeNotificationSecrets(p, existing.Config, cfg, existing.Secrets, secrets, req.ClearSecrets)
		if err != nil {
			if errors.Is(err, notify.ErrSecretReentryRequired) {
				writeError(w, http.StatusBadRequest, "NOTIFICATION_SECRET_REQUIRED", err.Error())
				return
			}
			writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", err.Error())
			return
		}
	}
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_NOTIFICATION_CHANNEL", err.Error())
		return
	}
	draft := store.NotificationChannelRecord{
		ID:       strings.TrimSpace(req.ID),
		Type:     p.Meta().Type,
		Enabled:  true,
		Config:   normCfg,
		Secrets:  normSecrets,
		ProxyURL: proxyURL,
	}
	testMsg := notify.BuildMessage("test-"+ulid.Make().String(), "test", string(notify.PhaseTest), "OpenSync 测试通知", "这是一条渠道测试消息", time.Now())
	if err := s.deliverToChannel(ctx, draft, testMsg); err != nil {
		writeError(w, http.StatusBadGateway, "NOTIFICATION_TEST_FAILED", notify.ClampErrorMessage(err.Error(), 256))
		return
	}
	writeData(w, http.StatusOK, map[string]any{"ok": true, "channel": p.Meta().Type, "message": "测试通知已发送"})
}

func (s *Server) handleNotificationTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Channel string `json:"channel"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	channel := strings.TrimSpace(req.Channel)
	if channel == "" {
		channel = "in_app"
	}
	ctx := r.Context()
	if channel == "in_app" {
		test := newAlert("test", ulid.Make().String(), "测试通知", "应用内通知已送达")
		test.Status = "summary"
		if err := s.store.SaveNotificationEvent(ctx, test, nil); err != nil {
			writeError(w, http.StatusInternalServerError, "NOTIFICATION_TEST_FAILED", "无法写入测试通知")
			return
		}
		writeData(w, http.StatusOK, map[string]any{"ok": true, "channel": channel, "message": "测试通知已发送"})
		return
	}
	if err := s.ensureNotificationV2(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_TEST_FAILED", err.Error())
		return
	}
	ch, err := s.store.GetNotificationChannel(ctx, s.cipher, channel)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "NOTIFICATION_CHANNEL_NOT_FOUND", "通知渠道不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_TEST_FAILED", err.Error())
		return
	}
	testMsg := notify.BuildMessage("test-"+ulid.Make().String(), "test", string(notify.PhaseTest), "OpenSync 测试通知", "这是一条渠道测试消息", time.Now())
	err = s.deliverToChannel(ctx, ch, testMsg)
	errStr := ""
	if err != nil {
		errStr = notify.ClampErrorMessage(err.Error(), 256)
	}
	_ = s.store.RecordNotificationChannelHealth(ctx, ch.ID, err == nil, errStr, time.Now().Unix())
	if err != nil {
		writeError(w, http.StatusBadGateway, "NOTIFICATION_TEST_FAILED", errStr)
		return
	}
	writeData(w, http.StatusOK, map[string]any{"ok": true, "channel": channel, "message": "测试通知已发送"})
}

func (s *Server) handleListNotificationDeliveries(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.ensureNotificationV2(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_DELIVERIES_READ_FAILED", err.Error())
		return
	}
	deliveries, err := s.store.ListNotificationDeliveries(ctx, 200)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_DELIVERIES_READ_FAILED", err.Error())
		return
	}
	channels, err := s.store.ListNotificationChannels(ctx, s.cipher)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_DELIVERIES_READ_FAILED", err.Error())
		return
	}
	names := make(map[string]string, len(channels))
	for _, ch := range channels {
		names[ch.ID] = ch.Name
	}
	items := make([]notificationDeliveryResponse, 0, len(deliveries))
	for _, d := range deliveries {
		items = append(items, notificationDeliveryResponse{
			EventID:        d.EventID,
			Channel:        d.Channel,
			ChannelName:    names[d.Channel],
			Phase:          d.Phase,
			EventType:      d.EventType,
			Title:          d.Title,
			Message:        d.Message,
			DueAt:          d.DueAt,
			Attempts:       d.Attempts,
			LastError:      d.LastError,
			EventCreatedAt: d.EventCreatedAt,
		})
	}
	writeData(w, http.StatusOK, items)
}

func (s *Server) handleRetryNotificationDeliveries(w http.ResponseWriter, r *http.Request) {
	var req struct {
		EventID string `json:"event_id"`
		Channel string `json:"channel"`
		Phase   string `json:"phase"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	retried, err := s.store.RetryNotificationDeliveries(
		r.Context(),
		strings.TrimSpace(req.EventID),
		strings.TrimSpace(req.Channel),
		strings.TrimSpace(req.Phase),
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_DELIVERIES_RETRY_FAILED", err.Error())
		return
	}
	if retried > 0 {
		select {
		case s.notificationWake <- struct{}{}:
		default:
		}
	}
	writeData(w, http.StatusOK, map[string]int64{"retried": retried})
}

func (s *Server) handleClearNotificationDeliveries(w http.ResponseWriter, r *http.Request) {
	cleared, err := s.store.ClearFailedNotificationDeliveries(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "NOTIFICATION_DELIVERIES_CLEAR_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]int64{"cleared": cleared})
}

func newAlert(eventType, key, title, message string) store.NotificationEvent {
	return store.NotificationEvent{ID: ulid.Make().String(), EventType: eventType, EventKey: key, Title: title, Message: message}
}

func (s *Server) refreshPersistentAlerts(ctx context.Context) error {
	if err := s.ensureNotificationV2(ctx); err != nil {
		return err
	}
	settings, err := s.store.GetNotificationGlobalSettings(ctx)
	if err != nil {
		return err
	}
	channels, err := s.store.ListNotificationChannels(ctx, s.cipher)
	if err != nil {
		return err
	}
	return s.refreshPersistentAlertsWithSettings(ctx, settings, channels)
}

func (s *Server) refreshPersistentAlertsWithSettings(ctx context.Context, settings store.NotificationGlobalSettings, channels []store.NotificationChannelRecord) error {
	remotes, err := s.store.ListRemotes(ctx, s.cipher)
	if err != nil {
		return err
	}
	tasks, err := s.store.ListTasks(ctx)
	if err != nil {
		return err
	}
	metrics, err := s.store.ReadHealthMetrics(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	byRemote := make(map[string]store.Remote, len(remotes))
	var alerts []store.NotificationEvent
	watchStates := map[string]bool{}
	if s.scheduler != nil {
		watchStates = s.scheduler.TaskWatchCoverage()
	}
	for _, remote := range remotes {
		byRemote[remote.ID] = remote
		var alert store.NotificationEvent
		if remote.Status == "auth_expired" {
			alert = newAlert("credential_expired", remote.ID, "凭据认证失败", "请检查连接并更新授权")
		} else if expiry := getCredentialExpiry(remote, now); !expiry.AutoRefresh && (expiry.Status == "expiring" || expiry.Status == "expired") {
			alert = newAlert("credential_expiring", remote.ID, "凭据到期提醒", "请检查凭据有效期并更新授权")
		} else if remote.Status == "error" {
			alert = newAlert("remote_error", remote.ID, "连接异常", "请检查连接状态")
		}
		if alert.ID != "" {
			alert.RemoteID = remote.ID
			alerts = append(alerts, alert)
		}
	}
	byTask := make(map[string]store.SyncTask, len(tasks))
	for _, task := range tasks {
		byTask[task.ID] = task
		m := metrics[task.ID]
		add := func(kind, title, message string) {
			alert := newAlert(kind, task.ID, title, message)
			alert.TaskID, alert.RemoteID = task.ID, task.RemoteID
			alerts = append(alerts, alert)
		}
		if m.Conflicts > 0 {
			add("conflicts", "存在待处理冲突", fmt.Sprintf("有 %d 项冲突等待处理", m.Conflicts))
		}
		if task.Status == engine.StatusCircuitOpen {
			add("circuit_open", "删除计划待确认", "请检查任务的删除清单")
		}
		if !task.Enabled || task.Status == engine.StatusPaused {
			continue
		}
		if strings.Contains(task.LastError, "SPACE_INSUFFICIENT") || strings.Contains(m.LatestError, "SPACE_INSUFFICIENT") && m.Failures > 0 {
			add("capacity", "存储空间不足", "请检查 NAS 或云盘剩余空间后重试")
		} else if m.Failures >= 2 || task.Status == engine.StatusError || m.LatestStatus == engine.RunStatusPartial {
			add("task_error", "同步任务失败", "请检查最近的执行批次")
		}
		if longWithoutSuccess(task, byRemote[task.RemoteID], m, now) {
			add("stale_sync", "长时间未成功同步", "请检查任务执行记录和计划")
		}
		if complete, known := watchStates[task.ID]; task.WatchEnabled && known && !complete {
			add("watch_degraded", "本地监听降级", "当前目录依赖计划扫描发现部分变更")
		}
	}
	backup, err := s.store.GetAutomaticBackupSettings(ctx)
	if err != nil {
		return err
	}
	if backup.Enabled && backup.LastError != "" {
		alerts = append(alerts, newAlert("backup_failed", "automatic", "自动备份失败", "请在系统与维护中检查备份设置"))
	}
	current := make(map[[2]string]bool, len(alerts))
	for _, alert := range alerts {
		current[[2]string{alert.EventType, alert.EventKey}] = true
	}
	open, err := s.store.ListNotificationEvents(ctx, true, -1)
	if err != nil {
		return err
	}
	for _, alert := range open {
		if alert.EventType == "test" || alert.EventType == "watch_degraded" && s.scheduler == nil {
			continue
		}
		if !current[[2]string{alert.EventType, alert.EventKey}] {
			// Leaving a schedule window suppresses new alerts but is not a recovery.
			if alert.EventType == "stale_sync" && syncOverdue(byTask[alert.TaskID], metrics[alert.TaskID], now) {
				continue
			}
			alert.Status = "resolved"
			alerts = append(alerts, alert)
		}
	}
	if settings.Events["daily_summary"] {
		yesterday := now.AddDate(0, 0, -1)
		stats, err := s.store.TransferStatsForDay(ctx, yesterday)
		if err != nil {
			return err
		}
		date := yesterday.Format(time.DateOnly)
		summary := newAlert("daily_summary", date, "同步每日摘要", fmt.Sprintf("%s 上传 %d，下载 %d，失败 %d。当前有 %d 项待处理", date, stats.UploadedCnt, stats.DownloadedCnt, stats.FailedCnt, len(current)))
		summary.ID, summary.Status = "summary-"+date, "summary"
		alerts = append(alerts, summary)
	}
	for _, alert := range alerts {
		if err := s.store.SaveNotificationEvent(ctx, alert, resolveNotificationChannels(settings, channels, alert.EventType)); err != nil {
			return err
		}
	}
	return nil
}

func longWithoutSuccess(task store.SyncTask, remote store.Remote, m store.TaskHealthMetrics, now time.Time) bool {
	return engine.IsScheduleAllowed(remote.ScheduleEnabled, remote.ScheduleGrid, now) && syncOverdue(task, m, now)
}

func syncOverdue(task store.SyncTask, m store.TaskHealthMetrics, now time.Time) bool {
	if !task.Enabled || task.Status == engine.StatusPaused || task.RestorePending {
		return false
	}
	since := m.LastSuccessAt
	if since == 0 {
		since = m.FirstRunAt
		if since == 0 {
			// Older installations may have pruned all prior runs.
			if task.LastSyncAt > 0 || task.CreatedAt == 0 {
				return false
			}
			since = task.CreatedAt
		}
	}
	return now.Sub(time.Unix(since, 0)) >= 7*24*time.Hour
}

func (s *Server) handleHealthReport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tasks, err := s.store.ListTasks(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "HEALTH_REPORT_FAILED", err.Error())
		return
	}
	remotes, err := s.store.ListRemoteMetadata(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "HEALTH_REPORT_FAILED", err.Error())
		return
	}
	metrics, err := s.store.ReadHealthMetrics(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "HEALTH_REPORT_FAILED", err.Error())
		return
	}
	today, err := s.store.TodayTransferStats(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "HEALTH_REPORT_FAILED", err.Error())
		return
	}
	byRemote := make(map[string]store.Remote, len(remotes))
	for _, remote := range remotes {
		byRemote[remote.ID] = remote
	}
	now := time.Now()
	result := healthReport{GeneratedAt: now.Unix(), Tasks: make([]healthTask, 0, len(tasks)), Today: today}
	for _, task := range tasks {
		if id := r.URL.Query().Get("remote_id"); id != "" && id != task.RemoteID {
			continue
		}
		m := metrics[task.ID]
		item := healthTask{TaskID: task.ID, RemoteID: task.RemoteID, Status: task.Status, Enabled: task.Enabled,
			LastSuccessAt: m.LastSuccessAt, LastSuccessKnown: m.LastSuccessAt > 0, ConsecutiveFailures: m.Failures,
			LongTimeWithoutSync: longWithoutSuccess(task, byRemote[task.RemoteID], m, now)}
		pending := m.Conflicts + m.PendingActions
		if m.LatestStatus == engine.RunStatusPartial && item.Status == engine.StatusIdle {
			item.Status = "partial"
		}
		if item.Status != engine.StatusCircuitOpen && (item.Status != engine.StatusError || m.Failures > 0) {
			item.PendingCount = &pending
		}
		if item.LongTimeWithoutSync {
			result.LongTimeWithoutSync++
		}
		if task.Enabled && item.Status == engine.StatusIdle && m.Failures == 0 && !item.LongTimeWithoutSync {
			result.HealthyTasks++
		}
		result.PendingCount += pending
		result.Tasks = append(result.Tasks, item)
	}
	result.TotalTasks = len(result.Tasks)
	writeData(w, http.StatusOK, result)
}

func (s *Server) handlePendingCenter(w http.ResponseWriter, r *http.Request) {
	events, err := s.store.ListCenterNotifications(r.Context(), false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "PENDING_READ_FAILED", err.Error())
		return
	}
	items := make([]pendingItem, 0)
	q := r.URL.Query()
	for _, event := range events {
		if id := q.Get("remote_id"); id != "" && id != event.RemoteID {
			continue
		}
		if id := q.Get("task_id"); id != "" && id != event.TaskID {
			continue
		}
		items = append(items, pendingItem{ID: event.ID, Kind: event.EventType, Title: event.Title, Message: event.Message, RemoteID: event.RemoteID, TaskID: event.TaskID, CreatedAt: event.CreatedAt, Status: event.Status})
	}
	writeData(w, http.StatusOK, map[string]any{"items": items, "count": len(items), "generated_at": time.Now().Unix()})
}

func (s *Server) handleCredentialExpiry(w http.ResponseWriter, r *http.Request) {
	remotes, err := s.store.ListRemotes(r.Context(), s.cipher)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CREDENTIAL_EXPIRY_FAILED", err.Error())
		return
	}
	now := time.Now()
	items := make([]credentialExpiry, 0, len(remotes))
	for _, remote := range remotes {
		items = append(items, getCredentialExpiry(remote, now))
	}
	writeData(w, http.StatusOK, items)
}

func getCredentialExpiry(remote store.Remote, now time.Time) credentialExpiry {
	result := credentialExpiry{RemoteID: remote.ID, RemoteName: remote.Name, Status: "unknown"}
	var expiry time.Time
	switch remote.Driver {
	case "onedrive", "gdrive", "dropbox", "huaweidrive", "box", "pcloud":
		var token struct {
			Expiry  time.Time `json:"expiry"`
			Refresh string    `json:"refresh_token"`
		}
		if json.Unmarshal([]byte(remote.Config["token"]), &token) == nil {
			expiry = token.Expiry
			result.AutoRefresh = token.Refresh != ""
		}
	case "aliyundrive", "baidupan", "cloud139", "cloud189", "pan115", "pan123", "pikpak", "wopan", "xunlei", "guangyapan":
		expiry, _ = time.Parse(time.RFC3339, remote.Config["token_expires_at"])
		result.AutoRefresh = remote.Config["refresh_token"] != "" || remote.Driver == "pan123" && remote.Config["client_id"] != "" && remote.Config["client_secret"] != ""
	}
	if !expiry.IsZero() {
		remaining := expiry.Sub(now)
		result.ExpiresAt, result.DaysRemaining, result.Status = expiry.Unix(), int(remaining/(24*time.Hour)), "valid"
		if remaining <= 0 {
			result.Status = "expired"
		} else if remaining <= 7*24*time.Hour {
			result.Status = "expiring"
		}
	}
	return result
}

type automaticBackupResponse struct {
	Enabled              bool                    `json:"enabled"`
	Path                 string                  `json:"path"`
	IntervalHours        int                     `json:"interval_hours"`
	Retain               int                     `json:"retain"`
	LastSuccessAt        int64                   `json:"last_success_at"`
	LastError            string                  `json:"last_error,omitempty"`
	Backups              []store.AutomaticBackup `json:"backups"`
	PassphraseConfigured bool                    `json:"passphrase_configured"`
	LastExportAt         int64                   `json:"last_export_at"`
	ChangedSinceExport   *bool                   `json:"changed_since_export"`
	ChangedSinceBackup   *bool                   `json:"changed_since_backup"`
}

func (s *Server) handleGetAutomaticBackup(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.GetAutomaticBackupSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "AUTO_BACKUP_READ_FAILED", err.Error())
		return
	}
	backups, err := s.store.ListAutomaticBackups(r.Context(), settings.Retain)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "AUTO_BACKUP_READ_FAILED", err.Error())
		return
	}
	manual, err := s.store.GetConfigExportStatus(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "AUTO_BACKUP_READ_FAILED", "无法读取导出记录")
		return
	}
	response := automaticBackupResponse{Enabled: settings.Enabled, Path: settings.Path, IntervalHours: settings.IntervalHours, Retain: settings.Retain,
		LastSuccessAt: settings.LastSuccessAt, LastError: settings.LastError, Backups: backups, PassphraseConfigured: settings.PassphraseEnc != "", LastExportAt: manual.ExportedAt}
	if settings.ConfigFingerprint != "" || manual.Fingerprint != "" {
		if payload, err := s.buildConfigBackupPayload(r.Context(), true); err == nil {
			response.ChangedSinceBackup = s.configChanged(payload, settings.ConfigFingerprint)
			if !manual.IncludeSettings {
				payload.Settings = nil
				payload.Notifications = nil
			}
			response.ChangedSinceExport = s.configChanged(payload, manual.Fingerprint)
		}
	}
	writeData(w, http.StatusOK, response)
}

func (s *Server) configChanged(payload configBackupPayload, encryptedFingerprint string) *bool {
	if encryptedFingerprint == "" {
		return nil
	}
	previous, err := store.DecryptAutomaticBackupPassphrase(s.cipher, encryptedFingerprint)
	if err != nil {
		return nil
	}
	current, err := backupFingerprint(payload)
	if err != nil {
		return nil
	}
	changed := previous != current
	return &changed
}

func (s *Server) handlePutAutomaticBackup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AdminPassword string `json:"admin_password"`
		Enabled       bool   `json:"enabled"`
		Path          string `json:"path"`
		IntervalHours int    `json:"interval_hours"`
		Retain        int    `json:"retain"`
		Passphrase    string `json:"passphrase"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if !s.confirmAdminPassword(w, r, req.AdminPassword) {
		return
	}
	s.autoBackupMu.Lock()
	defer s.autoBackupMu.Unlock()
	settings, err := s.store.GetAutomaticBackupSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "AUTO_BACKUP_READ_FAILED", err.Error())
		return
	}
	settings.Enabled = req.Enabled
	if strings.TrimSpace(req.Path) != "" && (req.Enabled || req.Path != settings.Path) {
		if s.fnosMgr == nil {
			writeError(w, http.StatusInternalServerError, "FNOS_UNAVAILABLE", "fnOS 路径校验器未初始化")
			return
		}
		path, err := s.fnosMgr.ValidatePath(req.Path)
		if err != nil {
			code := http.StatusBadRequest
			if errors.Is(err, fnos.ErrPathNotAuthorized) {
				code = http.StatusForbidden
			}
			writeError(w, code, "INVALID_BACKUP_PATH", err.Error())
			return
		}
		if settings.Path != path {
			settings.LastSuccessAt, settings.LastAttemptAt, settings.ConfigFingerprint, settings.LastError = 0, 0, "", ""
		}
		settings.Path = path
	}
	if req.IntervalHours > 0 {
		settings.IntervalHours = min(req.IntervalHours, 24*30)
	}
	if req.Retain > 0 {
		settings.Retain = min(req.Retain, 100)
	}
	if req.Passphrase != "" {
		if len([]rune(req.Passphrase)) < config.BackupMinPassphraseLen {
			writeError(w, http.StatusBadRequest, "BACKUP_PASSPHRASE_TOO_SHORT", fmt.Sprintf("备份口令至少需要 %d 个字符", config.BackupMinPassphraseLen))
			return
		}
		encoded, err := store.EncryptAutomaticBackupPassphrase(s.cipher, req.Passphrase)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "AUTO_BACKUP_SAVE_FAILED", err.Error())
			return
		}
		settings.PassphraseEnc = encoded
		settings.LastSuccessAt, settings.LastAttemptAt, settings.ConfigFingerprint, settings.LastError = 0, 0, "", ""
	}
	if settings.Enabled && (settings.Path == "" || settings.PassphraseEnc == "") {
		writeError(w, http.StatusBadRequest, "AUTO_BACKUP_INCOMPLETE", "启用自动备份需要授权目录和独立恢复口令")
		return
	}
	if err := s.store.SaveAutomaticBackupSettings(r.Context(), settings); err != nil {
		if errors.Is(err, store.ErrBackupPathConflict) {
			writeError(w, http.StatusBadRequest, "INVALID_BACKUP_PATH", err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "AUTO_BACKUP_SAVE_FAILED", err.Error())
		return
	}
	select {
	case s.autoBackupWake <- struct{}{}:
	default:
	}
	writeData(w, http.StatusOK, map[string]bool{"saved": true})
}

func (s *Server) handleRunAutomaticBackup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AdminPassword string `json:"admin_password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if !s.confirmAdminPassword(w, r, req.AdminPassword) {
		return
	}
	backup, err := s.runAutomaticBackup(r.Context(), false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "AUTO_BACKUP_FAILED", "自动备份失败，请检查是否启用、目录授权、可用空间和恢复口令")
		return
	}
	writeData(w, http.StatusOK, backup)
}

func (s *Server) runAutomaticBackup(ctx context.Context, scheduled bool) (backup store.AutomaticBackup, err error) {
	s.autoBackupMu.Lock()
	defer s.autoBackupMu.Unlock()
	settings, err := s.store.GetAutomaticBackupSettings(ctx)
	if err != nil {
		return backup, err
	}
	const incomplete = "请先启用并配置自动备份"
	if !settings.Enabled || settings.Path == "" || settings.PassphraseEnc == "" {
		if scheduled {
			return backup, nil
		}
		return backup, errors.New(incomplete)
	}
	now := time.Now()
	if scheduled && (now.Unix()-settings.LastSuccessAt < int64(settings.IntervalHours)*3600 || now.Unix()-settings.LastAttemptAt < 900) {
		return backup, nil
	}
	settings.LastAttemptAt = now.Unix()
	defer func() {
		if err != nil && ctx.Err() == nil {
			settings.LastError = "自动备份失败，请检查授权目录、可用空间和恢复口令"
			_ = s.store.SaveAutomaticBackupSettings(ctx, settings)
		}
		select {
		case s.notificationWake <- struct{}{}:
		default:
		}
	}()
	if s.fnosMgr == nil {
		return backup, errors.New("目录授权校验不可用")
	}
	path, err := s.fnosMgr.ValidatePath(settings.Path)
	if err != nil || path != settings.Path {
		return backup, errors.New("自动备份目录已改变或失去授权")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return backup, err
	}
	defer root.Close()
	if err := verifyBackupRoot(s.fnosMgr, root); err != nil {
		return backup, err
	}
	if err := s.store.ValidateBackupPath(ctx, path); err != nil {
		return backup, err
	}
	passphrase, err := store.DecryptAutomaticBackupPassphrase(s.cipher, settings.PassphraseEnc)
	if err != nil || passphrase == "" {
		return backup, errors.New("自动备份口令无法解密，请重新设置")
	}
	payload, err := s.buildConfigBackupPayload(ctx, true)
	if err != nil {
		return backup, err
	}
	fingerprint, err := backupFingerprint(payload)
	if err != nil {
		return backup, err
	}
	encryptedFingerprint, err := store.EncryptAutomaticBackupPassphrase(s.cipher, fingerprint)
	if err != nil {
		return backup, err
	}
	plain, err := json.Marshal(payload)
	if err != nil {
		return backup, err
	}
	defer clear(plain)
	s.backupCryptoMu.Lock()
	sealed, err := config.SealBackup(passphrase, plain)
	s.backupCryptoMu.Unlock()
	if err != nil {
		return backup, err
	}
	if len(sealed) > maxSealedBackupBytes {
		return backup, errors.New("配置过大，超出导入大小限制")
	}
	id := ulid.Make().String()
	name := "opensync-auto-" + id + ".osbak"
	tempName := "." + name + ".tmp"
	file, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return backup, err
	}
	defer root.Remove(tempName)
	expectedHash := sha256.Sum256(sealed)
	_, writeErr := file.Write(sealed)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return backup, err
	}
	// Stream-verify the written ciphertext matches what was sealed, avoiding a
	// second 64 MiB Argon2id key derivation and full read-back allocation.
	readBack, err := root.Open(tempName)
	if err != nil {
		return backup, err
	}
	verifyHasher := sha256.New()
	writtenSize, copyErr := io.Copy(verifyHasher, readBack)
	closeErr := readBack.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return backup, err
	}
	if writtenSize != int64(len(sealed)) || !strings.EqualFold(hex.EncodeToString(verifyHasher.Sum(nil)), hex.EncodeToString(expectedHash[:])) {
		return backup, errors.New("备份写入校验失败")
	}
	if err := ctx.Err(); err != nil {
		return backup, err
	}
	if err := verifyBackupRoot(s.fnosMgr, root); err != nil {
		return backup, err
	}
	if err := s.store.ValidateBackupPath(ctx, path); err != nil {
		return backup, err
	}
	if err := root.Rename(tempName, name); err != nil {
		return backup, err
	}
	dir, err := root.Open(".")
	if err != nil {
		return backup, err
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return backup, err
	}
	backup = store.AutomaticBackup{ID: id, Path: filepath.Join(path, name), SizeBytes: writtenSize, Checksum: hex.EncodeToString(expectedHash[:]), CreatedAt: time.Now().Unix()}
	success := settings
	success.LastSuccessAt, success.LastError, success.ConfigFingerprint = backup.CreatedAt, "", encryptedFingerprint
	if err := s.store.RecordAutomaticBackup(ctx, backup, success); err != nil {
		return backup, err
	}
	settings = success
	old, err := s.store.ListAutomaticBackups(ctx, -1)
	if err != nil {
		return backup, err
	}
	kept := 0
	for _, entry := range old {
		if filepath.Dir(entry.Path) != path || filepath.Base(entry.Path) != "opensync-auto-"+entry.ID+".osbak" {
			continue
		}
		kept++
		if kept <= settings.Retain {
			continue
		}
		name := filepath.Base(entry.Path)
		info, err := root.Lstat(name)
		if err == nil && info.Mode().IsRegular() && info.Size() == entry.SizeBytes {
			oldFile, openErr := root.Open(name)
			if openErr != nil {
				return backup, openErr
			}
			hasher := sha256.New()
			_, hashErr := io.Copy(hasher, oldFile)
			closeErr := oldFile.Close()
			if err := errors.Join(hashErr, closeErr); err != nil {
				return backup, err
			}
			if hex.EncodeToString(hasher.Sum(nil)) == entry.Checksum {
				if err := root.Remove(name); err != nil {
					return backup, err
				}
			}
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return backup, err
		}
		if err := s.store.ForgetAutomaticBackup(ctx, entry.ID); err != nil {
			return backup, err
		}
	}
	return backup, nil
}

func verifyBackupRoot(manager *fnos.Manager, root *os.Root) error {
	path := root.Name()
	validated, err := manager.ValidatePath(path)
	if err != nil || validated != path {
		return errors.New("自动备份目录已改变或失去授权")
	}
	opened, err := root.Stat(".")
	if err != nil {
		return err
	}
	current, err := os.Stat(path)
	if err != nil || !os.SameFile(opened, current) {
		return errors.New("自动备份目录已被替换")
	}
	return nil
}

func backupFingerprint(payload configBackupPayload) (string, error) {
	payload.ExportedAt = 0
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (s *Server) StartAutomaticBackupLoop(ctx context.Context) {
	loopCtx, cancel := s.loopContext(ctx)
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		defer cancel()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for loopCtx.Err() == nil {
			runCtx, runCancel := context.WithTimeout(loopCtx, 2*time.Minute)
			_, _ = s.runAutomaticBackup(runCtx, true)
			runCancel()
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
			case <-s.autoBackupWake:
			}
		}
	}()
}
