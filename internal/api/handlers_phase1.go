package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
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
)

const (
	quarkQRSessionTTL  = 5 * time.Minute
	maxQuarkQRSessions = 16
	maxOAuthSessions   = 32
)

type oneDriveDeviceSession struct {
	Region     string
	TenantID   string
	ClientID   string
	DriveID    string
	DeviceCode string
	ProxyURL   string
	ExpiresAt  time.Time
}

type oneDrivePKCESession struct {
	Region       string
	TenantID     string
	ClientID     string
	ClientSecret string
	DriveID      string
	RedirectURI  string
	State        string
	Verifier     string
	ProxyURL     string
	ExpiresAt    time.Time
}

type gdrivePKCESession struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string
	State        string
	Verifier     string
	ExpiresAt    time.Time
}

type providerOAuthSession struct {
	Driver       string
	ClientID     string
	ClientSecret string
	RedirectURI  string
	State        string
	Verifier     string
	ProxyURL     string
	ExpiresAt    time.Time
}

type icloudAuthSessionEntry struct {
	Session   *provider.ICloudDriveAuthSession
	ExpiresAt time.Time
}

type quarkQRSessionEntry struct {
	mu        *sync.Mutex
	Session   *quark.QRAuthSession
	ExpiresAt time.Time
}

type oauthSessionStore struct {
	mu            sync.Mutex
	onedrive      map[string]oneDriveDeviceSession
	onedrivePKCE  map[string]oneDrivePKCESession
	gdrive        map[string]gdrivePKCESession
	providerOAuth map[string]providerOAuthSession
	icloudAuth    map[string]icloudAuthSessionEntry
	quarkQR       map[string]quarkQRSessionEntry
	pan115QR      map[string]pan115QRSessionEntry
	cloud139QR    map[string]cloud139QRSessionEntry
	guangyapan    map[string]guangYaPanQRSessionEntry
}

func closeQuarkQRSession(entry quarkQRSessionEntry) {
	if entry.Session == nil {
		return
	}
	if entry.mu != nil {
		entry.mu.Lock()
		_ = entry.Session.Close()
		entry.mu.Unlock()
		return
	}
	_ = entry.Session.Close()
}

func newOAuthSessionStore() *oauthSessionStore {
	return &oauthSessionStore{
		onedrive:      make(map[string]oneDriveDeviceSession),
		onedrivePKCE:  make(map[string]oneDrivePKCESession),
		gdrive:        make(map[string]gdrivePKCESession),
		providerOAuth: make(map[string]providerOAuthSession),
		icloudAuth:    make(map[string]icloudAuthSessionEntry),
		quarkQR:       make(map[string]quarkQRSessionEntry),
		pan115QR:      make(map[string]pan115QRSessionEntry),
		cloud139QR:    make(map[string]cloud139QRSessionEntry),
		guangyapan:    make(map[string]guangYaPanQRSessionEntry),
	}
}

type closedOAuthSessions struct {
	quark      []quarkQRSessionEntry
	pan115     []pan115QRSessionEntry
	cloud139   []cloud139QRSessionEntry
	guangyapan []guangYaPanQRSessionEntry
}

func (c closedOAuthSessions) close() {
	for _, entry := range c.quark {
		closeQuarkQRSession(entry)
	}
	for _, entry := range c.pan115 {
		closePan115QRSession(entry)
	}
	for _, entry := range c.cloud139 {
		closeCloud139QRSession(entry)
	}
	for _, entry := range c.guangyapan {
		closeGuangYaPanQRSession(entry)
	}
}

func evictOldestSessions[T any](m map[string]T, limit int, expiresAt func(T) time.Time) []T {
	if limit <= 0 || len(m) < limit {
		return nil
	}
	var evicted []T
	for len(m) >= limit {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range m {
			exp := expiresAt(v)
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
			}
		}
		if oldestKey == "" {
			break
		}
		evicted = append(evicted, m[oldestKey])
		delete(m, oldestKey)
	}
	return evicted
}

func (o *oauthSessionStore) pruneLocked(now time.Time) closedOAuthSessions {
	var closed closedOAuthSessions
	for k, v := range o.onedrive {
		if now.After(v.ExpiresAt) {
			delete(o.onedrive, k)
		}
	}
	for k, v := range o.onedrivePKCE {
		if now.After(v.ExpiresAt) {
			delete(o.onedrivePKCE, k)
		}
	}
	for k, v := range o.gdrive {
		if now.After(v.ExpiresAt) {
			delete(o.gdrive, k)
		}
	}
	for k, v := range o.providerOAuth {
		if now.After(v.ExpiresAt) {
			delete(o.providerOAuth, k)
		}
	}
	for k, v := range o.icloudAuth {
		if now.After(v.ExpiresAt) {
			delete(o.icloudAuth, k)
		}
	}
	for k, v := range o.quarkQR {
		if now.After(v.ExpiresAt) {
			closed.quark = append(closed.quark, v)
			delete(o.quarkQR, k)
		}
	}
	for k, v := range o.pan115QR {
		if now.After(v.ExpiresAt) {
			closed.pan115 = append(closed.pan115, v)
			delete(o.pan115QR, k)
		}
	}
	for k, v := range o.cloud139QR {
		if now.After(v.ExpiresAt) {
			closed.cloud139 = append(closed.cloud139, v)
			delete(o.cloud139QR, k)
		}
	}
	for k, v := range o.guangyapan {
		if now.After(v.ExpiresAt) {
			closed.guangyapan = append(closed.guangyapan, v)
			delete(o.guangyapan, k)
		}
	}
	return closed
}

func (o *oauthSessionStore) putQuarkQR(sid string, sess *quark.QRAuthSession, ttl time.Duration) {
	now := time.Now()
	o.mu.Lock()
	closed := o.pruneLocked(now)
	closed.quark = append(closed.quark, evictOldestSessions(o.quarkQR, maxQuarkQRSessions, func(e quarkQRSessionEntry) time.Time {
		return e.ExpiresAt
	})...)
	if prev, ok := o.quarkQR[sid]; ok {
		closed.quark = append(closed.quark, prev)
	}
	o.quarkQR[sid] = quarkQRSessionEntry{
		mu:        &sync.Mutex{},
		Session:   sess,
		ExpiresAt: now.Add(ttl),
	}
	o.mu.Unlock()
	closed.close()
}

func (o *oauthSessionStore) deleteQuarkQR(sid string) {
	o.mu.Lock()
	entry, ok := o.quarkQR[sid]
	if ok {
		delete(o.quarkQR, sid)
	}
	o.mu.Unlock()
	if ok {
		closeQuarkQRSession(entry)
	}
}

func (o *oauthSessionStore) Close() {
	o.mu.Lock()
	sessions := make([]quarkQRSessionEntry, 0, len(o.quarkQR))
	for k, v := range o.quarkQR {
		sessions = append(sessions, v)
		delete(o.quarkQR, k)
	}
	pan115Sessions := make([]pan115QRSessionEntry, 0, len(o.pan115QR))
	for k, v := range o.pan115QR {
		pan115Sessions = append(pan115Sessions, v)
		delete(o.pan115QR, k)
	}
	cloud139Sessions := make([]cloud139QRSessionEntry, 0, len(o.cloud139QR))
	for k, v := range o.cloud139QR {
		cloud139Sessions = append(cloud139Sessions, v)
		delete(o.cloud139QR, k)
	}
	guangYaPanSessions := make([]guangYaPanQRSessionEntry, 0, len(o.guangyapan))
	for k, v := range o.guangyapan {
		guangYaPanSessions = append(guangYaPanSessions, v)
		delete(o.guangyapan, k)
	}
	clear(o.onedrive)
	clear(o.onedrivePKCE)
	clear(o.gdrive)
	clear(o.providerOAuth)
	clear(o.icloudAuth)
	o.mu.Unlock()

	for _, entry := range sessions {
		closeQuarkQRSession(entry)
	}
	for _, entry := range pan115Sessions {
		closePan115QRSession(entry)
	}
	for _, entry := range cloud139Sessions {
		closeCloud139QRSession(entry)
	}
	for _, entry := range guangYaPanSessions {
		closeGuangYaPanQRSession(entry)
	}
}

func (s *Server) resolveProxy(ctx context.Context, override string) string {
	override = strings.TrimSpace(override)
	if override != "" {
		return override
	}
	if settings, err := s.store.GetSettings(ctx); err == nil {
		return strings.TrimSpace(settings.ProxyURL)
	}
	return ""
}

func (s *Server) remoteProxySnapshot(ctx context.Context, rem store.Remote) (resolved string, inherited *string, err error) {
	if proxyURL := strings.TrimSpace(rem.ProxyURL); proxyURL != "" {
		return proxyURL, nil, nil
	}
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return "", nil, err
	}
	return strings.TrimSpace(settings.ProxyURL), &settings.ProxyURL, nil
}

func (s *Server) openRemoteBackend(
	ctx context.Context,
	rem store.Remote,
	remotePath string,
	compressionEnabled bool,
	compressionMode string,
	compressionLevel int,
) (provider.Backend, error) {
	return s.openRemoteBackendWithProxyOptions(ctx, rem, remotePath, nil, true, compressionEnabled, compressionMode, compressionLevel)
}

func (s *Server) openRemoteBackendWithProxy(ctx context.Context, rem store.Remote, remotePath string, resolvedProxyURL *string) (provider.Backend, error) {
	return s.openRemoteBackendWithProxyOptions(ctx, rem, remotePath, resolvedProxyURL, true, false, "", 0)
}

func (s *Server) openRemoteBackendWithProxyOptions(
	ctx context.Context,
	rem store.Remote,
	remotePath string,
	resolvedProxyURL *string,
	persistCredentialRefresh bool,
	compressionEnabled bool,
	compressionMode string,
	compressionLevel int,
) (provider.Backend, error) {
	if s.factory == nil {
		return nil, errors.New("storage provider factory is not initialized")
	}
	driver, err := provider.ParseDriverType(rem.Driver)
	if err != nil {
		return nil, err
	}
	return s.factory.Open(ctx, provider.RemoteSpec{
		ID:                    rem.ID,
		Revision:              rem.Revision,
		Driver:                driver,
		Config:                rem.Config,
		ProxyURL:              rem.ProxyURL,
		ResolvedProxyURL:      resolvedProxyURL,
		CryptEnabled:          rem.CryptEnabled,
		CryptConfig:           rem.CryptConfig,
		CompressionEnabled:    compressionEnabled,
		CompressionMode:       compressionMode,
		CompressionLevel:      compressionLevel,
		RateLimitQPS:          rem.RateLimitQPS,
		RemoteRoot:            remotePath,
		SkipCredentialRefresh: !persistCredentialRefresh,
	})
}

func (s *Server) validateSMBTaskRoot(ctx context.Context, rem store.Remote, remotePath string) error {
	if rem.Driver != string(provider.DriverSMB) {
		return nil
	}
	clean := strings.Trim(strings.TrimSpace(remotePath), "/")
	if clean == "" {
		return errors.New("SMB 任务根必须包含共享名称，请从顶层共享列表中选择")
	}
	share := strings.SplitN(clean, "/", 2)[0]
	proxyURL, _, err := s.remoteProxySnapshot(ctx, rem)
	if err != nil {
		return err
	}
	probe := withoutCrypt(rem)
	backend, err := s.openRemoteBackendWithProxyOptions(ctx, probe, "", &proxyURL, false, false, "", 0)
	if err != nil {
		return fmt.Errorf("SMB 共享校验失败: %w", err)
	}
	defer backend.Close()
	entries, err := backend.List(ctx, "")
	if err != nil {
		return fmt.Errorf("SMB 共享校验失败: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir && strings.EqualFold(strings.TrimSpace(entry.Name), share) {
			return nil
		}
	}
	return fmt.Errorf("SMB 共享 %q 不可用，请从顶层共享列表中选择", share)
}

func withoutCrypt(rem store.Remote) store.Remote {
	rem.CryptEnabled = false
	rem.CryptConfig = nil
	return rem
}

// validateTaskSMBRoot rejects task roots that do not name an existing SMB
// share. Non-SMB remotes and missing remotes are left to the normal task path.
func (s *Server) validateTaskSMBRootForRemote(ctx context.Context, rem store.Remote, remotePath string) error {
	if rem.Driver != string(provider.DriverSMB) {
		return nil
	}
	if !provider.ValidSMBTaskRoot(remotePath) {
		return errors.New("SMB 任务根必须包含共享名称，请从顶层共享列表中选择")
	}
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return s.validateSMBTaskRoot(probeCtx, rem, remotePath)
}

func (s *Server) validateTaskSMBRoot(ctx context.Context, remoteID, remotePath string) error {
	rem, err := s.store.GetRemote(ctx, s.cipher, strings.TrimSpace(remoteID))
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取网盘配置失败: %w", err)
	}
	return s.validateTaskSMBRootForRemote(ctx, rem, remotePath)
}

func (s *Server) openSMBBrowseBackend(
	ctx context.Context,
	rem store.Remote,
	browsePath string,
	resolvedProxyURL *string,
) (provider.Backend, string, bool, error) {
	if rem.Driver != string(provider.DriverSMB) || !rem.CryptEnabled {
		backend, err := s.openRemoteBackendWithProxy(ctx, rem, "", resolvedProxyURL)
		return backend, browsePath, false, err
	}
	clean := strings.Trim(strings.TrimSpace(browsePath), "/")
	if clean == "" {
		probe := withoutCrypt(rem)
		backend, err := s.openRemoteBackendWithProxy(ctx, probe, "", resolvedProxyURL)
		return backend, "", true, err
	}
	backend, err := s.openRemoteBackendWithProxy(ctx, rem, clean, resolvedProxyURL)
	return backend, "", true, err
}

// effectiveS3Provider resolves the provider that preset defaults should be
// based on, including the implicit AWS/Other selection for blank providers.
func effectiveS3Provider(cfg map[string]string) string {
	normalized := provider.NormalizeS3Provider(cfg["provider"])
	if normalized != "" {
		return normalized
	}
	if strings.TrimSpace(cfg["endpoint"]) == "" {
		return "AWS"
	}
	return "Other"
}

func (s *Server) handleUpdateRemote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Name                *string           `json:"name"`
		Config              map[string]string `json:"config"`
		ProxyURL            *string           `json:"proxy_url"`
		CryptEnabled        *bool             `json:"crypt_enabled"`
		CryptConfig         map[string]string `json:"crypt_config"`
		PreserveSyncHistory bool              `json:"preserve_sync_history"`
		RateLimitQPS        *float64          `json:"rate_limit_qps"`
		PollingIntervalSec  *int              `json:"polling_interval_sec"`
		BandwidthUpKBps     *int              `json:"bandwidth_up_kbps"`
		BandwidthDownKBps   *int              `json:"bandwidth_down_kbps"`
		ScheduleEnabled     *bool             `json:"schedule_enabled"`
		ScheduleGrid        json.RawMessage   `json:"schedule_grid"`
	}
	if err := decodeJSON(w, r, maxDefaultJSONBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if req.PollingIntervalSec != nil && (*req.PollingIntervalSec < 10 || *req.PollingIntervalSec > 86400) {
		writeError(w, http.StatusBadRequest, "INVALID_POLLING_INTERVAL", "处理周期必须在 10 到 86400 秒之间")
		return
	}
	if req.BandwidthUpKBps != nil && *req.BandwidthUpKBps < 0 {
		writeError(w, http.StatusBadRequest, "INVALID_BANDWIDTH", "上传限速不能为负数")
		return
	}
	if req.BandwidthDownKBps != nil && *req.BandwidthDownKBps < 0 {
		writeError(w, http.StatusBadRequest, "INVALID_BANDWIDTH", "下载限速不能为负数")
		return
	}
	var scheduleGrid *[][]bool
	if trimmedGrid := bytes.TrimSpace(req.ScheduleGrid); len(trimmedGrid) > 0 {
		var grid [][]bool
		if string(trimmedGrid) != "null" {
			if err := json.Unmarshal(trimmedGrid, &grid); err != nil {
				writeError(w, http.StatusBadRequest, "INVALID_SCHEDULE_GRID", "排程网格格式不正确")
				return
			}
			if err := store.ValidateScheduleGrid(grid); err != nil {
				writeError(w, http.StatusBadRequest, "INVALID_SCHEDULE_GRID", err.Error())
				return
			}
		}
		scheduleGrid = &grid
	}

	pan123ProtocolChanged := false
	edit := func(existing *store.Remote) error {
		if req.RateLimitQPS != nil && *req.RateLimitQPS != existing.RateLimitQPS {
			if err := provider.ValidateConfiguredQPS(*req.RateLimitQPS); err != nil {
				return err
			}
		}
		if raw, ok := req.Config["rate_limit_qps"]; ok && raw != existing.Config["rate_limit_qps"] {
			if err := validateRemoteQPS(nil, req.Config); err != nil {
				return err
			}
		}
		if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
			existing.Name = strings.TrimSpace(*req.Name)
		}
		if req.ProxyURL != nil {
			existing.ProxyURL = strings.TrimSpace(*req.ProxyURL)
		}
		if req.RateLimitQPS != nil {
			existing.RateLimitQPS = *req.RateLimitQPS
		}
		if req.CryptEnabled != nil {
			existing.CryptEnabled = *req.CryptEnabled
		}
		if req.PollingIntervalSec != nil {
			existing.PollingIntervalSec = *req.PollingIntervalSec
		}
		if req.BandwidthUpKBps != nil {
			existing.BandwidthUpKBps = *req.BandwidthUpKBps
		}
		if req.BandwidthDownKBps != nil {
			existing.BandwidthDownKBps = *req.BandwidthDownKBps
		}
		if req.ScheduleEnabled != nil {
			existing.ScheduleEnabled = *req.ScheduleEnabled
		}
		if scheduleGrid != nil {
			existing.ScheduleGrid = *scheduleGrid
		}

		oldAuthFlow := strings.ToLower(strings.TrimSpace(existing.Config["auth_flow"]))
		oldAuthMode := strings.ToLower(strings.TrimSpace(existing.Config["auth_mode"]))
		oldClientID, oldClientSecret := existing.Config["client_id"], existing.Config["client_secret"]
		oldPCloudHostname := strings.ToLower(strings.TrimSpace(existing.Config["hostname"]))
		oldPCloudToken, oldPCloudPassword := existing.Config["token"], existing.Config["password"]
		oldAccessToken, oldRefreshToken := existing.Config["access_token"], existing.Config["refresh_token"]
		oldPan115Cookie := existing.Config["cookie"]
		oldS3Provider := ""
		if existing.Driver == string(provider.DriverS3) {
			oldS3Provider = effectiveS3Provider(existing.Config)
		}
		oldBoxAuthMode := ""
		if existing.Driver == string(provider.DriverBox) {
			oldBoxAuthMode = provider.BoxAuthModeForConfig(existing.Config)
		}
		oldSeafileURL := strings.TrimSpace(existing.Config["url"])
		oldSeafileUser := strings.TrimSpace(existing.Config["user"])
		oldSeafileLibrary := strings.TrimSpace(existing.Config["library"])
		oldAzureAccount := strings.TrimSpace(existing.Config["account"])
		oldAzureTenant := strings.TrimSpace(existing.Config["tenant"])
		oldAzureClientID := strings.TrimSpace(existing.Config["client_id"])
		updateHuaweiConfig := req.Config != nil && existing.Driver == string(provider.DriverHuaweiDrive)
		var oldHuaweiConfig map[string]string
		if updateHuaweiConfig {
			oldHuaweiConfig = maps.Clone(existing.Config)
		}
		isWopan := existing.Driver == string(provider.DriverWopan)
		oldAppleID, oldICloudRegion := existing.Config["apple_id"], existing.Config["region"]
		var oldPan123 pan123.Options
		if existing.Driver == string(provider.DriverPan123) && req.Config != nil {
			oldPan123 = pan123RemoteOptions(existing.Config)
		}
		oldAuthorization := firstNonEmptyTrimmed(existing.Config["authorization"], existing.Config["access_token"])
		oldRootFolderID := ""
		oldCloud139Account := ""
		if existing.Driver == string(provider.DriverCloud139) {
			oldRootFolderID = cloud139.NormalizeRootFolderID(existing.Config["root_folder_id"])
			if info, err := cloud139.ParseAuthorization(oldAuthorization); err == nil {
				oldCloud139Account = info.Account
			}
		}
		oldMegaUser, oldMegaPass, oldMegaTwoFA := existing.Config["user"], existing.Config["pass"], existing.Config["2fa"]
		credentialsChanged := false
		if req.Config != nil {
			if existing.Config == nil {
				existing.Config = map[string]string{}
			}
			for k, v := range req.Config {
				if isWopan && (k == "access_token" || k == "refresh_token" || k == "token_expires_at") {
					v = provider.NormalizeWopanToken(v)
					if v == "" {
						continue
					}
				}
				// Preserve existing stored secrets if the UI sent a mask placeholder or empty secret.
				if v == "********" && (existing.Driver != string(provider.DriverS3) || k != "user_agent_suffix") {
					continue
				}
				if store.IsRemoteSecretKey(k) && strings.TrimSpace(v) == "" {
					continue
				}
				if existing.Config[k] != v {
					credentialsChanged = true
				}
				existing.Config[k] = v
			}
		}
		if req.RateLimitQPS != nil && *req.RateLimitQPS == 0 {
			if _, explicitLegacy := req.Config["rate_limit_qps"]; !explicitLegacy {
				delete(existing.Config, "rate_limit_qps")
			}
		}
		newAuthFlow := strings.ToLower(strings.TrimSpace(existing.Config["auth_flow"]))
		newAuthMode := strings.ToLower(strings.TrimSpace(existing.Config["auth_mode"]))
		newPCloudHostname := strings.ToLower(strings.TrimSpace(existing.Config["hostname"]))
		clearCredential := func(key string) {
			if _, ok := existing.Config[key]; ok {
				delete(existing.Config, key)
				credentialsChanged = true
			}
		}
		provided := func(key string) bool {
			v := strings.TrimSpace(req.Config[key])
			return v != "" && v != "********"
		}
		if isWopan && req.Config != nil {
			refreshChanged := provider.NormalizeWopanToken(existing.Config["refresh_token"]) != provider.NormalizeWopanToken(oldRefreshToken)
			accessChanged := provider.NormalizeWopanToken(existing.Config["access_token"]) != provider.NormalizeWopanToken(oldAccessToken)
			if refreshChanged && provider.NormalizeWopanToken(req.Config["access_token"]) == "" {
				clearCredential("access_token")
			}
			if (refreshChanged || accessChanged) && provider.NormalizeWopanToken(req.Config["token_expires_at"]) == "" {
				clearCredential("token_expires_at")
			}
			if err := wopan.ValidateConfig(existing.Config, req.Config["access_token"]); err != nil {
				return err
			}
			wopan.NormalizeConfig(existing.Config)
		}
		if existing.Driver == string(provider.DriverICloudDrive) && req.Config != nil {
			accountChanged := !strings.EqualFold(strings.TrimSpace(oldAppleID), strings.TrimSpace(existing.Config["apple_id"]))
			if accountChanged && !provided("trust_token") {
				return errors.New("更换 Apple ID 时，请提交新账号的 trust token")
			}
			previousRegion, _ := provider.NormalizeICloudRegion(oldICloudRegion)
			nextRegion, _ := provider.NormalizeICloudRegion(existing.Config["region"])
			if (accountChanged || previousRegion != nextRegion || provided("trust_token")) && !provided("cookies") {
				clearCredential("cookies")
			}
		}
		if existing.Driver == string(provider.DriverDropbox) && req.Config != nil {
			newClientID := strings.TrimSpace(existing.Config["client_id"])
			if newClientID == "" {
				clearCredential("client_id")
				clearCredential("client_secret")
			} else if newClientID != strings.TrimSpace(oldClientID) {
				if raw, ok := req.Config["client_secret"]; !ok || raw == "********" || strings.TrimSpace(raw) == "" {
					clearCredential("client_secret")
				}
			}
		}
		if existing.Driver == string(provider.DriverBaiduPan) || existing.Driver == string(provider.DriverPan115) {
			refreshChanged := existing.Config["refresh_token"] != oldRefreshToken
			if refreshChanged && (strings.TrimSpace(req.Config["access_token"]) == "" || req.Config["access_token"] == "********") {
				clearCredential("access_token")
			}
			if (refreshChanged || existing.Config["access_token"] != oldAccessToken) && strings.TrimSpace(req.Config["token_expires_at"]) == "" {
				clearCredential("token_expires_at")
			}
		}
		if existing.Driver == string(provider.DriverXunlei) {
			refreshChanged := existing.Config["refresh_token"] != oldRefreshToken
			if refreshChanged && (strings.TrimSpace(req.Config["access_token"]) == "" || req.Config["access_token"] == "********") {
				clearCredential("access_token")
			}
			if (refreshChanged || existing.Config["access_token"] != oldAccessToken) && strings.TrimSpace(req.Config["token_expires_at"]) == "" {
				clearCredential("token_expires_at")
			}
		}
		if existing.Driver == string(provider.DriverGuangYaPan) {
			refreshChanged := existing.Config["refresh_token"] != oldRefreshToken
			if refreshChanged && (strings.TrimSpace(req.Config["access_token"]) == "" || req.Config["access_token"] == "********") {
				clearCredential("access_token")
			}
			if refreshChanged && strings.TrimSpace(req.Config["token_expires_at"]) == "" {
				clearCredential("token_expires_at")
			}
		}
		if existing.Driver == string(provider.DriverPan123) && req.Config != nil {
			next := pan123RemoteOptions(existing.Config)
			protocolChanged := oldPan123.Protocol != next.Protocol
			if protocolChanged {
				pan123ProtocolChanged = true
				credentialKeys := []string{"access_token", "token", "refresh_token", "client_id", "client_secret", "web_user", "web_username", "username", "web_password", "password"}
				for _, key := range credentialKeys {
					if value := strings.TrimSpace(req.Config[key]); value == "" || value == "********" {
						clearCredential(key)
					}
				}
			}
			token := strings.TrimSpace(req.Config["access_token"])
			newTokenSupplied := token != "" && token != "********"
			loginChanged := next.ClientID != oldPan123.ClientID || next.ClientSecret != oldPan123.ClientSecret
			if next.Protocol == pan123.ProtocolWeb {
				loginChanged = next.Username != oldPan123.Username || next.Password != oldPan123.Password
			}
			if !newTokenSupplied && loginChanged {
				clearCredential("access_token")
			}
			expiry := strings.TrimSpace(req.Config["token_expires_at"])
			if next.Protocol == pan123.ProtocolWeb || (!newTokenSupplied && (protocolChanged || loginChanged)) ||
				(newTokenSupplied && (protocolChanged || token != oldAccessToken) && (expiry == "" || expiry == "********")) {
				clearCredential("token_expires_at")
			}
			if err := pan123RemoteOptions(existing.Config).Validate(); err != nil {
				return err
			}
		}
		if existing.Driver == string(provider.DriverCloud139) {
			if req.Config != nil {
				if raw, ok := req.Config["root_folder_id"]; ok {
					existing.Config["root_folder_id"] = cloud139.NormalizeRootFolderID(raw)
				}
			}
			if raw, ok := existing.Config["root_folder_id"]; ok {
				existing.Config["root_folder_id"] = cloud139.NormalizeRootFolderID(raw)
			}
			newAuthorization := firstNonEmptyTrimmed(existing.Config["authorization"], existing.Config["access_token"])
			authChanged := newAuthorization != oldAuthorization
			tokenExpiry, expiryProvided := req.Config["token_expires_at"]
			if authChanged || !expiryProvided || strings.TrimSpace(tokenExpiry) == "" {
				if info, err := cloud139.ParseAuthorization(newAuthorization); err == nil && !info.ExpiresAt.IsZero() {
					existing.Config["token_expires_at"] = info.ExpiresAt.UTC().Format(time.RFC3339)
				} else if authChanged || expiryProvided {
					delete(existing.Config, "token_expires_at")
				}
			}
			if err := cloud139.ValidateConfig(existing.Config); err != nil {
				return err
			}
			if req.PreserveSyncHistory {
				if oldCloud139Account != "" && newAuthorization != "" {
					if info, err := cloud139.ParseAuthorization(newAuthorization); err == nil &&
						info.Account != "" && info.Account != oldCloud139Account {
						return fmt.Errorf("%w: 保留同步历史时只能更新同一账号的 Authorization", cloud139.ErrInvalidConfig)
					}
				}
				if cloud139.NormalizeRootFolderID(existing.Config["root_folder_id"]) != oldRootFolderID {
					return fmt.Errorf("%w: 保留同步历史时不能更换根目录", cloud139.ErrInvalidConfig)
				}
			}
		}
		if (existing.Driver == string(provider.DriverOneDrive) && oldAuthFlow != newAuthFlow) ||
			(existing.Driver == string(provider.DriverGDrive) && oldAuthMode != newAuthMode) {
			if !provided("token") {
				return errors.New("切换授权方式时，请提交新方式生成的 Token")
			}
			for _, key := range []string{"refresh_token", "access_token", "token_expires_at"} {
				if !provided(key) {
					clearCredential(key)
				}
			}
		}
		if existing.Driver == string(provider.DriverGDrive) && req.Config != nil {
			modeChanged := newAuthMode != oldAuthMode
			clientIDChanged := strings.TrimSpace(oldClientID) != strings.TrimSpace(existing.Config["client_id"])
			clientSecretChanged := strings.TrimSpace(oldClientSecret) != strings.TrimSpace(existing.Config["client_secret"])
			if modeChanged || clientIDChanged || clientSecretChanged {
				if token := strings.TrimSpace(req.Config["token"]); token == "" || token == "********" {
					return errors.New("修改 Google Drive 授权方式或客户端凭据时，请提供本次授权的 Token")
				}
				if modeChanged {
					clearCredential("refresh_token")
				}
				if modeChanged && newAuthMode == provider.GDriveAuthModeRclone {
					if req.Config["client_id"] == "" || req.Config["client_id"] == "********" {
						clearCredential("client_id")
					}
					clearCredential("redirect_uri")
				}
				if modeChanged || clientIDChanged {
					if secret := strings.TrimSpace(req.Config["client_secret"]); secret == "" || secret == "********" {
						clearCredential("client_secret")
					}
				}
			}
			if err := provider.ValidateGDriveConfig(existing.Config); err != nil {
				return err
			}
			clearCredential("callback_url")
			clearCredential("auth_code")
		}
		if updateHuaweiConfig {
			if strings.TrimSpace(oldHuaweiConfig["client_id"]) != strings.TrimSpace(existing.Config["client_id"]) && !provided("client_secret") {
				return errors.New("更新华为云空间 Client ID 时，请同时填写该应用的 Client Secret")
			}
			if err := provider.ValidateHuaweiDriveConfigUpdate(oldHuaweiConfig, existing.Config); err != nil {
				return err
			}
		}
		if existing.Driver == string(provider.DriverMega) {
			userChanged := !strings.EqualFold(strings.TrimSpace(existing.Config["user"]), strings.TrimSpace(oldMegaUser))
			if userChanged || existing.Config["pass"] != oldMegaPass || existing.Config["2fa"] != oldMegaTwoFA {
				sessionID := strings.TrimSpace(req.Config["session_id"])
				masterKey := strings.TrimSpace(req.Config["master_key"])
				if (sessionID == "" || sessionID == "********") && (masterKey == "" || masterKey == "********") {
					clearCredential("session_id")
					clearCredential("master_key")
				}
			}
		}
		if existing.Driver == string(provider.DriverPCloud) && oldAuthMode != "" && newAuthMode != "" && oldAuthMode != newAuthMode {
			// pCloud token mode carries a freshly supplied token that must be kept.
			if newAuthMode != "token" {
				for _, key := range []string{"token", "refresh_token"} {
					clearCredential(key)
				}
			}
		}
		if existing.Driver == string(provider.DriverPCloud) {
			if oldAuthMode != newAuthMode {
				switch newAuthMode {
				case "password":
					// Force a fresh userinfo login for the new account/mode.
					clearCredential("token")
				case "token":
					clearCredential("username")
					clearCredential("password")
				}
			}
			if oldPCloudHostname != "" && newPCloudHostname != "" && oldPCloudHostname != newPCloudHostname {
				// Drop stale region-bound credentials unless the request supplied
				// replacements for the new region.
				if existing.Config["token"] == oldPCloudToken {
					clearCredential("token")
				}
				if existing.Config["password"] == oldPCloudPassword {
					clearCredential("password")
				}
			}
		}
		if req.Config != nil && existing.Driver == string(provider.DriverHuaweiDrive) {
			if err := provider.ValidateHuaweiDriveConfig(existing.Config); err != nil {
				return err
			}
		}
		if req.Config != nil && existing.Driver == string(provider.DriverWPS) {
			if err := wps.ValidateConfig(existing.Config); err != nil {
				return err
			}
		}
		if req.Config != nil && existing.Driver == string(provider.DriverXunlei) {
			if err := xunlei.ValidateConfig(existing.Config); err != nil {
				return err
			}
		}
		if req.Config != nil && existing.Driver == string(provider.DriverGuangYaPan) {
			if err := guangyapan.ValidateConfig(existing.Config); err != nil {
				return err
			}
		}
		if req.Config != nil && existing.Driver == string(provider.DriverPikPak) {
			if err := provider.ValidatePikPakConfig(existing.Config); err != nil {
				return err
			}
		}
		if req.Config != nil && existing.Driver == string(provider.DriverWebDAV) {
			if err := provider.ValidateWebDAVConfig(existing.Config); err != nil {
				return err
			}
		}
		if req.Config != nil && existing.Driver == string(provider.DriverPan115) {
			if err := pan115.ValidateConfig(existing.Config); err != nil {
				return err
			}
			keepPan115Credentials(existing.Config)
			if newCookie := existing.Config["cookie"]; req.PreserveSyncHistory && oldPan115Cookie != "" && newCookie != "" &&
				newCookie != oldPan115Cookie && !pan115.SameCookieAccount(oldPan115Cookie, newCookie) {
				return errors.New("保留同步历史时只能更新同一 115 账号的 Cookie，请选择更换账号或目录")
			}
		}
		if req.Config != nil && existing.Driver == string(provider.DriverAliyunDrive) {
			if err := aliyundrive.ValidateConfig(existing.Config); err != nil {
				return err
			}
		}
		if req.Config != nil {
			switch provider.DriverType(existing.Driver) {
			case provider.DriverUC:
				if err := quark.ValidateUCConfig(existing.Config["cookie"], existing.Config["root_folder_id"], existing.Config["base_url"]); err != nil {
					return err
				}
			case provider.DriverBaiduPan:
				if err := provider.ValidateBaiduPanConfig(existing.Config); err != nil {
					return err
				}
			case provider.DriverCloud189:
				if err := cloud189.ValidateConfig(existing.Config); err != nil {
					return err
				}
			case provider.DriverDropbox, provider.DriverMega, provider.DriverPCloud, provider.DriverICloudDrive:
				if err := provider.ValidateInternationalRcloneConfig(provider.DriverType(existing.Driver), existing.Config); err != nil {
					return err
				}
			}
			if existing.Driver == string(provider.DriverSMB) {
				if err := provider.ValidateSMBConfig(existing.Config); err != nil {
					return err
				}
			}
		}
		if req.Config != nil && provider.IsNutstoreWebDAV(provider.DriverType(existing.Driver), existing.Config["vendor"]) {
			if err := provider.ValidateNutstoreConfig(existing.Config); err != nil {
				return err
			}
		}
		if req.CryptConfig != nil {
			if existing.CryptConfig == nil {
				existing.CryptConfig = map[string]string{}
			}
			for k, v := range req.CryptConfig {
				if v == "********" || ((k == "password" || k == "password2") && strings.TrimSpace(v) == "") {
					continue
				}
				existing.CryptConfig[k] = v
			}
		}
		if existing.Driver == string(provider.DriverCtFile) && req.Config != nil {
			if err := ctfile.ValidateConfig(existing.Config["session"], existing.Config["cloud_type"], existing.Config["root_folder_id"]); err != nil {
				return err
			}
		}
		if existing.Driver == string(provider.DriverSFTP) && req.Config != nil {
			if authMode, ok := req.Config["auth_mode"]; ok {
				switch strings.ToLower(strings.TrimSpace(authMode)) {
				case "password":
					clearCredential("key_pem")
					clearCredential("key_file")
					clearCredential("key_file_pass")
					clearCredential("pubkey")
					clearCredential("pubkey_file")
				case "key":
					clearCredential("pass")
				}
			}
			if err := provider.NormalizeSFTPConfig(existing.Config); err != nil {
				return err
			}
		}
		if existing.Driver == string(provider.DriverS3) {
			if req.Config != nil && oldS3Provider != effectiveS3Provider(existing.Config) {
				for _, key := range []string{"endpoint", "region", "force_path_style", "list_version", "disable_http2", "etag_md5"} {
					if _, explicit := req.Config[key]; !explicit {
						delete(existing.Config, key)
					}
				}
			}
			normalized, err := provider.NormalizeS3Config(existing.Config)
			if err != nil {
				return err
			}
			existing.Config = normalized
		}
		if existing.Driver == string(provider.DriverBox) {
			nextMode := provider.BoxAuthModeForConfig(existing.Config)
			if req.Config != nil && nextMode != oldBoxAuthMode {
				switch nextMode {
				case provider.BoxAuthModeJWT:
					if raw := strings.TrimSpace(req.Config["config_credentials"]); raw == "" || raw == "********" {
						return errors.New("切换 Box 授权方式时，请提交新的 JWT config.json")
					}
				case provider.BoxAuthModeToken:
					if raw := strings.TrimSpace(req.Config["token"]); raw == "" || raw == "********" {
						return errors.New("切换 Box 授权方式时，请提交新的 OAuth Token")
					}
				}
				credentialsChanged = true
			}
			if nextMode == provider.BoxAuthModeToken && req.Config != nil {
				newClientID := strings.TrimSpace(existing.Config["client_id"])
				if newClientID != strings.TrimSpace(oldClientID) {
					if secret := strings.TrimSpace(req.Config["client_secret"]); secret == "" || secret == "********" {
						clearCredential("client_secret")
					}
				}
			}
			if req.Config != nil {
				if raw, explicit := req.Config["impersonate"]; explicit && strings.TrimSpace(raw) == "" {
					clearCredential("impersonate")
				}
			}
			normalized, err := provider.NormalizeBoxConfig(existing.Config)
			if err != nil {
				return err
			}
			existing.Config = normalized
		}
		if existing.Driver == string(provider.DriverAzureBlob) {
			nextMode := strings.ToLower(strings.TrimSpace(existing.Config["auth_mode"]))
			if req.Config != nil && nextMode != oldAuthMode {
				for _, key := range []string{
					"account", "key", "sas_url", "connection_string",
					"tenant", "client_id", "client_secret",
					"use_msi", "msi_object_id", "msi_client_id", "msi_mi_res_id", "env_auth",
				} {
					if _, explicit := req.Config[key]; !explicit {
						delete(existing.Config, key)
					}
				}
				credentialsChanged = true
			}
			if req.Config != nil {
				nextAccount := strings.TrimSpace(existing.Config["account"])
				nextTenant := strings.TrimSpace(existing.Config["tenant"])
				nextClientID := strings.TrimSpace(existing.Config["client_id"])
				if nextAccount != oldAzureAccount || nextTenant != oldAzureTenant || nextClientID != oldAzureClientID {
					if secret := strings.TrimSpace(req.Config["client_secret"]); secret == "" || secret == "********" {
						clearCredential("client_secret")
					}
				}
			}
			normalized, err := provider.NormalizeAzureBlobConfig(existing.Config)
			if err != nil {
				return err
			}
			existing.Config = normalized
		}
		if existing.Driver == string(provider.DriverSeafile) {
			if req.Config != nil {
				oldURL, _ := provider.NormalizeSeafileURL(oldSeafileURL)
				nextURL, _ := provider.NormalizeSeafileURL(existing.Config["url"])
				urlChanged := oldURL != nextURL
				userChanged := oldSeafileUser != strings.TrimSpace(existing.Config["user"])
				libraryChanged := oldSeafileLibrary != strings.TrimSpace(existing.Config["library"])
				if urlChanged || userChanged {
					if token := strings.TrimSpace(req.Config["auth_token"]); token == "" || token == "********" {
						clearCredential("auth_token")
					}
					credentialsChanged = true
				}
				if libraryChanged {
					if key := strings.TrimSpace(req.Config["library_key"]); key == "" || key == "********" {
						clearCredential("library_key")
					}
					credentialsChanged = true
				}
			}
			normalized, err := provider.NormalizeSeafileConfig(existing.Config)
			if err != nil {
				return err
			}
			existing.Config = normalized
		}
		if credentialsChanged {
			existing.Status = "ready"
			existing.LastError = ""
		}
		return nil
	}

	var saved store.Remote
	update := func() error {
		var err error
		saved, err = s.store.EditRemote(r.Context(), s.cipher, id, req.PreserveSyncHistory, edit)
		return err
	}
	var err error
	if s.scheduler != nil {
		err = s.scheduler.UpdateRemoteSettings(id, update)
	} else {
		err = update()
	}
	if isNotFound(err) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "网盘不存在")
		return
	}
	if errors.Is(err, engine.ErrTaskAlreadyRunning) || errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, "REMOTE_UPDATE_CONFLICT", "有任务正在运行或网盘配置已变化，请刷新后重试")
		return
	}
	if errors.Is(err, provider.ErrInvalidWebDAVConfig) {
		writeError(w, http.StatusBadRequest, "INVALID_WEBDAV_CONFIG", err.Error())
		return
	}
	if errors.Is(err, provider.ErrInvalidS3Config) {
		writeError(w, http.StatusBadRequest, "INVALID_S3_CONFIG", err.Error())
		return
	}
	if errors.Is(err, provider.ErrInvalidBoxConfig) {
		writeError(w, http.StatusBadRequest, "INVALID_BOX_CONFIG", err.Error())
		return
	}
	if errors.Is(err, provider.ErrInvalidAzureBlobConfig) {
		writeError(w, http.StatusBadRequest, "INVALID_AZUREBLOB_CONFIG", err.Error())
		return
	}
	if errors.Is(err, provider.ErrInvalidSeafileConfig) {
		writeError(w, http.StatusBadRequest, "INVALID_SEAFILE_CONFIG", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "REMOTE_UPDATE_FAILED", err.Error())
		return
	}
	if pan123ProtocolChanged && s.factory != nil {
		s.factory.ResetPacer(id)
	}
	if s.scheduler != nil {
		_ = s.scheduler.ReloadTasks(context.Background())
	}
	writeData(w, http.StatusOK, newRemoteResponse(saved))
}

func (s *Server) loadRemoteTasks(w http.ResponseWriter, r *http.Request) (string, []store.SyncTask, bool) {
	id := r.PathValue("id")
	if _, err := s.store.GetRemote(r.Context(), s.cipher, id); isNotFound(err) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "网盘不存在")
		return "", nil, false
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "REMOTE_READ_FAILED", err.Error())
		return "", nil, false
	}

	tasks, err := s.store.ListTasks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASKS_LIST_FAILED", err.Error())
		return "", nil, false
	}
	return id, tasks, true
}

func (s *Server) handlePauseRemote(w http.ResponseWriter, r *http.Request) {
	id, tasks, ok := s.loadRemoteTasks(w, r)
	if !ok {
		return
	}

	affected := 0
	for _, t := range tasks {
		if t.RemoteID != id {
			continue
		}
		if s.scheduler != nil {
			if err := s.scheduler.Pause(t.ID); err == nil {
				affected++
			}
		} else {
			if err := s.store.UpdateTaskStatus(r.Context(), t.ID, engine.StatusPaused, ""); err == nil {
				affected++
				if s.wsHub != nil {
					s.wsHub.Broadcast("task.state", map[string]any{"task_id": t.ID, "status": engine.StatusPaused})
				}
			}
		}
	}

	writeData(w, http.StatusOK, map[string]any{
		"remote_id": id,
		"affected":  affected,
	})
}

func (s *Server) handleResumeRemote(w http.ResponseWriter, r *http.Request) {
	id, tasks, ok := s.loadRemoteTasks(w, r)
	if !ok {
		return
	}

	affected := 0
	var toRun []string
	for _, t := range tasks {
		if t.RemoteID != id || t.Status != engine.StatusPaused {
			continue
		}
		if s.scheduler != nil {
			resumeCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			err := s.scheduler.Unpause(resumeCtx, t.ID)
			cancel()
			if err == nil {
				affected++
				toRun = append(toRun, t.ID)
			} else if errors.Is(err, engine.ErrTaskAlreadyRunning) {
				affected++
			}
		} else {
			if err := s.store.UpdateTaskStatus(r.Context(), t.ID, engine.StatusIdle, ""); err == nil {
				affected++
				if s.wsHub != nil {
					s.wsHub.Broadcast("task.state", map[string]any{"task_id": t.ID, "status": engine.StatusIdle})
				}
			}
		}
	}
	if s.scheduler != nil && len(toRun) > 0 {
		s.scheduler.RunNowBatch(context.Background(), toRun, engine.TriggerResume)
	}

	writeData(w, http.StatusOK, map[string]any{
		"remote_id": id,
		"affected":  affected,
	})
}

func (s *Server) handleRunRemote(w http.ResponseWriter, r *http.Request) {
	id, tasks, ok := s.loadRemoteTasks(w, r)
	if !ok {
		return
	}

	var taskIDs []string
	for _, t := range tasks {
		if t.RemoteID != id || !t.Enabled || t.Status == engine.StatusCircuitOpen || t.Status == engine.StatusPaused {
			continue
		}
		taskIDs = append(taskIDs, t.ID)
	}

	triggered := 0
	if s.scheduler != nil && len(taskIDs) > 0 {
		triggered = s.scheduler.RunNowBatch(context.Background(), taskIDs, engine.TriggerManual)
	}

	writeData(w, http.StatusOK, map[string]any{
		"remote_id": id,
		"triggered": triggered,
	})
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	taskID := strings.TrimSpace(q.Get("task_id"))
	remoteID := strings.TrimSpace(q.Get("remote_id"))
	limit, _ := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	runs, err := s.store.ListSyncRunsByFilter(r.Context(), taskID, remoteID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "RUNS_LIST_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, runs)
}

func (s *Server) savedRemotePacer(rem store.Remote) *provider.AdaptivePacer {
	return s.factory.PacerForSpec(provider.RemoteSpec{
		ID: rem.ID, Driver: provider.DriverType(rem.Driver), Config: rem.Config, RateLimitQPS: rem.RateLimitQPS,
	})
}

func (s *Server) probeRemoteConnection(ctx context.Context, rem store.Remote, proxyURL string, persistCredentialRefresh bool) (accountInfo map[string]any, latencyMs int64, testErr error) {
	start := time.Now()
	defer func() {
		latencyMs = time.Since(start).Milliseconds()
	}()
	if !persistCredentialRefresh && rem.Driver == string(provider.DriverWopan) {
		ctx = provider.WithoutWopanRefresh(ctx)
	}
	rem.RateLimitQPS = provider.EffectiveQPS(provider.RemoteSpec{
		Driver: provider.DriverType(rem.Driver), Config: rem.Config, RateLimitQPS: rem.RateLimitQPS,
	})

	var updateCredentials func(map[string]string) error
	if persistCredentialRefresh {
		updateCredentials = provider.NewCredentialUpdater(provider.RemoteSpec{
			ID: rem.ID, Revision: rem.Revision, Driver: provider.DriverType(rem.Driver), Config: rem.Config,
		}, func(id string, revision int64, expected, changes map[string]string) error {
			return s.store.UpdateRemoteConfig(ctx, s.cipher, id, revision, expected, changes)
		})
	}

	switch rem.Driver {
	case string(provider.DriverQuark), string(provider.DriverUC):
		httpClient, herr := provider.NewHTTPClient(proxyURL, parseAPIBool(rem.Config["insecure_skip_verify"]), 20*time.Second)
		if herr != nil {
			testErr = herr
		} else {
			defer httpClient.CloseIdleConnections()
			var onCookieUpdate func(string)
			if updateCredentials != nil {
				onCookieUpdate = func(newCookie string) {
					_ = updateCredentials(map[string]string{"cookie": newCookie})
				}
			}
			qcfg := quark.Config{
				Provider:       rem.Driver,
				BaseURL:        rem.Config["base_url"],
				RootFolderID:   strings.TrimSpace(rem.Config["root_folder_id"]),
				Cookie:         rem.Config["cookie"],
				UserAgent:      rem.Config["user_agent"],
				HTTPClient:     httpClient,
				RateLimitQPS:   rem.RateLimitQPS,
				Pacer:          s.savedRemotePacer(rem),
				OnCookieUpdate: onCookieUpdate,
			}
			if rem.Driver == string(provider.DriverUC) {
				qcfg.Backoff = &quark.BackoffConfig{
					Initial: time.Millisecond, Max: time.Millisecond, MaxRetries: 1,
				}
			}
			qc, cerr := quark.NewClient(qcfg)
			if cerr != nil {
				testErr = cerr
			} else {
				defer qc.Close()
				info, verr := qc.VerifyAccount(ctx)
				if verr != nil {
					testErr = verr
				} else {
					accountInfo = map[string]any{
						"nickname":    info.Nickname,
						"member_type": info.MemberType,
						"used_bytes":  info.UseCapacity,
						"total_bytes": info.TotalCapacity,
					}
				}
			}
		}
	case string(provider.DriverPan123):
		opts := pan123RemoteOptions(rem.Config)
		opts.ProxyURL = proxyURL
		if rem.RateLimitQPS > 0 {
			opts.TPSLimit = rem.RateLimitQPS
		}
		opts.Pacer = s.savedRemotePacer(rem)
		httpClient, herr := provider.NewHTTPClient(proxyURL, opts.InsecureSkipVerify, 20*time.Second)
		if herr != nil {
			testErr = herr
		} else {
			defer httpClient.CloseIdleConnections()
			opts.HTTPClient = httpClient
			var refreshed map[string]string
			if updateCredentials != nil {
				opts.OnTokenUpdate = func(accessToken string, expiresAt time.Time) {
					refreshed = map[string]string{"access_token": accessToken, "token_expires_at": ""}
					if !expiresAt.IsZero() {
						refreshed["token_expires_at"] = expiresAt.UTC().Format(time.RFC3339)
					}
				}
			}
			pc, cerr := pan123.NewClient(opts)
			if cerr != nil {
				testErr = cerr
			} else {
				defer pc.Close()
				info, quota, verr := pc.VerifyAccount(ctx)
				if verr != nil {
					testErr = verr
				} else {
					if refreshed != nil {
						_ = updateCredentials(refreshed)
					}
					accountInfo = map[string]any{
						"uid":         info.UID,
						"nickname":    info.Nickname,
						"used_bytes":  quota.Used,
						"total_bytes": quota.Total,
						"free_bytes":  quota.Free,
					}
				}
			}
		}
	case string(provider.DriverCloud189):
		accountInfo, testErr = s.testCloud189Remote(ctx, rem, proxyURL, updateCredentials)
	case string(provider.DriverCloud139):
		accountInfo, testErr = s.testCloud139Remote(ctx, rem, proxyURL, updateCredentials)
	case string(provider.DriverGuangYaPan):
		accountInfo, testErr = s.testGuangYaPanRemote(ctx, rem, proxyURL, updateCredentials)
	case string(provider.DriverPan115):
		accountInfo, testErr = s.testPan115Remote(ctx, rem, proxyURL, updateCredentials)
	case string(provider.DriverAliyunDrive):
		accountInfo, testErr = s.testAliyunDriveRemote(ctx, rem, proxyURL, updateCredentials)
	case string(provider.DriverBaiduPan):
		accountInfo, testErr = s.testBaiduPanRemote(ctx, rem, proxyURL, updateCredentials)
	case string(provider.DriverS3):
		backend, oerr := s.openRemoteBackendWithProxyOptions(ctx, rem, "", &proxyURL, persistCredentialRefresh, false, "", 0)
		if oerr != nil {
			testErr = oerr
		} else {
			defer backend.Close()
			testErr = backend.TestConnection(ctx)
			if testErr == nil {
				info := map[string]any{
					"bucket": strings.TrimSpace(rem.Config["bucket"]),
				}
				if ep := strings.TrimSpace(rem.Config["endpoint"]); ep != "" {
					info["endpoint"] = ep
				}
				if reg := strings.TrimSpace(rem.Config["region"]); reg != "" {
					info["region"] = reg
				}
				if sc, ok := backend.(*s3.Client); ok {
					info["bucket"] = sc.Bucket()
					info["endpoint"] = sc.Endpoint()
					info["region"] = sc.Region()
				}
				accountInfo = info
			}
		}
	case string(provider.DriverSMB):
		// SMB mounts the server root here; crypt only applies once a share and
		// task root are known, so test the plain SMB connection and shares.
		backend, oerr := s.openRemoteBackendWithProxyOptions(ctx, withoutCrypt(rem), "", &proxyURL, persistCredentialRefresh, false, "", 0)
		if oerr != nil {
			testErr = oerr
		} else {
			defer backend.Close()
			testErr = backend.TestConnection(ctx)
		}
	default:
		backend, oerr := s.openRemoteBackendWithProxyOptions(ctx, rem, "", &proxyURL, persistCredentialRefresh, false, "", 0)
		if oerr != nil {
			testErr = oerr
		} else {
			defer backend.Close()
			testErr = backend.TestConnection(ctx)
		}
	}

	return accountInfo, latencyMs, testErr
}

func (s *Server) handleTestRemote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rem, err := s.store.GetRemote(r.Context(), s.cipher, id)
	if isNotFound(err) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "网盘不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "REMOTE_READ_FAILED", err.Error())
		return
	}

	proxyURL, inheritedProxy, err := s.remoteProxySnapshot(r.Context(), rem)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "SETTINGS_READ_FAILED", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	accountInfo, latency, testErr := s.probeRemoteConnection(ctx, rem, proxyURL, true)

	if r.Context().Err() != nil {
		return
	}
	status, lastError := "ready", ""
	if testErr != nil {
		status, lastError = "error", testErr.Error()
		if errors.Is(testErr, provider.ErrAuthExpired) {
			status = "auth_expired"
		}
	}
	if err := s.store.UpdateRemoteStatusIfCurrent(r.Context(), rem, inheritedProxy, status, lastError); err != nil {
		if r.Context().Err() != nil {
			return
		}
		if errors.Is(err, store.ErrConflict) {
			writeError(w, http.StatusConflict, "REMOTE_TEST_STALE", "测试期间连接配置已变化，请重新测试")
		} else {
			writeError(w, http.StatusInternalServerError, "REMOTE_TEST_STATUS_FAILED", err.Error())
		}
		return
	}
	if testErr != nil {
		if rem.Driver == string(provider.DriverPan123) {
			setPan123RetryAfter(w, testErr)
		}
		writeData(w, http.StatusOK, map[string]any{
			"ok":         false,
			"latency_ms": latency,
			"message":    lastError,
		})
		return
	}

	resp := map[string]any{
		"ok":         true,
		"latency_ms": latency,
		"message":    "连接正常",
	}
	if accountInfo != nil {
		resp["account"] = accountInfo
	}
	writeData(w, http.StatusOK, resp)
}

func (s *Server) handleBrowseRemote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	browsePath := r.URL.Query().Get("path")
	if !provider.ValidTaskRoot(browsePath) {
		writeError(w, http.StatusBadRequest, "INVALID_REMOTE_PATH", "远端路径包含不支持的目录段")
		return
	}

	rem, err := s.store.GetRemote(r.Context(), s.cipher, id)
	if isNotFound(err) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "网盘不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "REMOTE_READ_FAILED", err.Error())
		return
	}
	proxyURL, inheritedProxy, err := s.remoteProxySnapshot(r.Context(), rem)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "SETTINGS_READ_FAILED", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	backend, backendPath, smbCryptRoot, err := s.openSMBBrowseBackend(ctx, rem, browsePath, &proxyURL)
	if err != nil {
		writeError(w, http.StatusBadRequest, "BACKEND_OPEN_FAILED", err.Error())
		return
	}
	defer backend.Close()

	entries, err := backend.List(ctx, backendPath)
	if err != nil {
		if errors.Is(err, provider.ErrAuthExpired) {
			if updateErr := s.store.UpdateRemoteStatusIfCurrent(r.Context(), rem, inheritedProxy, "auth_expired", err.Error()); errors.Is(updateErr, store.ErrConflict) {
				writeError(w, http.StatusConflict, "REMOTE_BROWSE_STALE", "浏览期间连接配置已变化，请重试")
				return
			}
			writeError(w, http.StatusUnauthorized, "AUTH_EXPIRED", err.Error())
			return
		}
		writeError(w, http.StatusBadGateway, "REMOTE_BROWSE_FAILED", err.Error())
		return
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})

	type browseEntry struct {
		Name    string `json:"name"`
		RelPath string `json:"rel_path"`
		IsDir   bool   `json:"is_dir"`
		Size    int64  `json:"size"`
		ModTime string `json:"mod_time"`
	}
	out := make([]browseEntry, 0, len(entries))
	for _, e := range entries {
		mt := ""
		if !e.ModTime.IsZero() {
			mt = e.ModTime.UTC().Format(time.RFC3339)
		}
		relPath := e.RelPath
		if smbCryptRoot && strings.TrimSpace(browsePath) != "" {
			relPath = path.Join(strings.Trim(browsePath, "/"), relPath)
		}
		out = append(out, browseEntry{
			Name:    e.Name,
			RelPath: relPath,
			IsDir:   e.IsDir,
			Size:    e.Size,
			ModTime: mt,
		})
	}

	writeData(w, http.StatusOK, map[string]any{
		"path":    browsePath,
		"entries": out,
	})
}

func (s *Server) handleOneDriveStartDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Region   string `json:"region"`
		TenantID string `json:"tenant_id"`
		ClientID string `json:"client_id"`
		DriveID  string `json:"drive_id"`
		ProxyURL string `json:"proxy_url"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	req.ClientID = strings.TrimSpace(req.ClientID)
	req.TenantID = strings.TrimSpace(req.TenantID)
	if req.TenantID == "" {
		req.TenantID = "common"
	}
	if req.ClientID == "" {
		writeError(w, http.StatusBadRequest, "MISSING_CLIENT_ID", "请填写 Azure 应用 Client ID")
		return
	}
	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 15*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	dc, err := provider.StartDeviceCodeWithTenant(r.Context(), httpClient, req.Region, req.TenantID, req.ClientID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "ONEDRIVE_DEVICE_START_FAILED", err.Error())
		return
	}

	sid := ulid.Make().String()
	expSec := dc.ExpiresIn
	if expSec <= 0 {
		expSec = 900
	}
	s.oauthSessions.mu.Lock()
	closed := s.oauthSessions.pruneLocked(time.Now())
	evictOldestSessions(s.oauthSessions.onedrive, maxOAuthSessions, func(e oneDriveDeviceSession) time.Time { return e.ExpiresAt })
	s.oauthSessions.onedrive[sid] = oneDriveDeviceSession{
		Region:     req.Region,
		TenantID:   req.TenantID,
		ClientID:   req.ClientID,
		DriveID:    strings.TrimSpace(req.DriveID),
		DeviceCode: dc.DeviceCode,
		ProxyURL:   proxyURL,
		ExpiresAt:  time.Now().Add(time.Duration(expSec) * time.Second),
	}
	s.oauthSessions.mu.Unlock()
	closed.close()

	writeData(w, http.StatusOK, map[string]any{
		"session_id":       sid,
		"user_code":        dc.UserCode,
		"verification_uri": dc.VerificationURI,
		"expires_in":       dc.ExpiresIn,
		"interval":         dc.Interval,
		"message":          dc.Message,
	})
}

func (s *Server) handleOneDrivePollDevice(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	s.oauthSessions.mu.Lock()
	sess, ok := s.oauthSessions.onedrive[sid]
	if ok && time.Now().After(sess.ExpiresAt) {
		delete(s.oauthSessions.onedrive, sid)
		ok = false
	}
	s.oauthSessions.mu.Unlock()
	if !ok {
		writeData(w, http.StatusOK, map[string]any{
			"status":  string(provider.DevicePollExpired),
			"message": "设备码会话已过期，请重新获取",
		})
		return
	}

	httpClient, err := provider.NewHTTPClient(sess.ProxyURL, false, 15*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()
	res, err := provider.PollDeviceTokenWithTenant(r.Context(), httpClient, sess.Region, sess.TenantID, sess.ClientID, sess.DeviceCode)
	if err != nil {
		writeError(w, http.StatusBadGateway, "ONEDRIVE_DEVICE_POLL_FAILED", err.Error())
		return
	}

	out := map[string]any{
		"status":  string(res.Status),
		"message": res.Message,
	}
	if res.Status == provider.DevicePollAuthorized && res.Token != nil {
		raw, _ := json.Marshal(res.Token)
		out["token_json"] = string(raw)
		if !res.Token.Expiry.IsZero() {
			out["expiry"] = res.Token.Expiry.UTC().Format(time.RFC3339)
		}
		addOneDriveDriveInfo(r.Context(), httpClient, sess.Region, sess.DriveID, res.Token.AccessToken, out)
	}
	if res.Status == provider.DevicePollAuthorized || res.Status == provider.DevicePollExpired || res.Status == provider.DevicePollDenied {
		s.oauthSessions.mu.Lock()
		delete(s.oauthSessions.onedrive, sid)
		s.oauthSessions.mu.Unlock()
	}
	writeData(w, http.StatusOK, out)
}

func (s *Server) handleOneDriveAuthURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Region       string `json:"region"`
		TenantID     string `json:"tenant_id"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		DriveID      string `json:"drive_id"`
		RedirectURI  string `json:"redirect_uri"`
		ProxyURL     string `json:"proxy_url"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	req.ClientID = strings.TrimSpace(req.ClientID)
	req.ClientSecret = strings.TrimSpace(req.ClientSecret)
	req.TenantID = strings.TrimSpace(req.TenantID)
	if req.TenantID == "" {
		req.TenantID = "common"
	}
	if req.ClientID == "" {
		writeError(w, http.StatusBadRequest, "INVALID_ONEDRIVE_CLIENT", "请填写 Azure 应用 Client ID")
		return
	}
	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI == "" {
		redirectURI = provider.OneDriveLoopbackRedirectURI
	}

	pkce, err := provider.GeneratePKCE()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "PKCE_FAILED", err.Error())
		return
	}
	sid := ulid.Make().String()
	state := ulid.Make().String()
	authURL, err := provider.BuildOneDriveAuthURL(req.Region, req.TenantID, req.ClientID, state, pkce, redirectURI)
	if err != nil {
		writeError(w, http.StatusBadRequest, "AUTH_URL_FAILED", err.Error())
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	s.oauthSessions.mu.Lock()
	closed := s.oauthSessions.pruneLocked(time.Now())
	evictOldestSessions(s.oauthSessions.onedrivePKCE, maxOAuthSessions, func(e oneDrivePKCESession) time.Time { return e.ExpiresAt })
	s.oauthSessions.onedrivePKCE[sid] = oneDrivePKCESession{
		Region:       req.Region,
		TenantID:     req.TenantID,
		ClientID:     req.ClientID,
		ClientSecret: req.ClientSecret,
		DriveID:      strings.TrimSpace(req.DriveID),
		RedirectURI:  redirectURI,
		State:        state,
		Verifier:     pkce.Verifier,
		ProxyURL:     proxyURL,
		ExpiresAt:    time.Now().Add(15 * time.Minute),
	}
	s.oauthSessions.mu.Unlock()
	closed.close()

	writeData(w, http.StatusOK, map[string]any{
		"session_id":   sid,
		"auth_url":     authURL,
		"state":        state,
		"redirect_uri": redirectURI,
	})
}

func (s *Server) handleOneDriveExchange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID     string `json:"session_id"`
		CallbackInput string `json:"callback_input"`
		ProxyURL      string `json:"proxy_url"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	sid := strings.TrimSpace(req.SessionID)
	s.oauthSessions.mu.Lock()
	sess, ok := s.oauthSessions.onedrivePKCE[sid]
	s.oauthSessions.mu.Unlock()
	if !ok || time.Now().After(sess.ExpiresAt) {
		writeError(w, http.StatusBadRequest, "SESSION_EXPIRED", "授权会话不存在或已过期，请重新生成微软授权链接")
		return
	}

	code, _, err := provider.ParseCodeFromInput(req.CallbackInput, sess.State)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_AUTH_CODE", err.Error())
		return
	}

	proxyURL := strings.TrimSpace(req.ProxyURL)
	if proxyURL == "" {
		proxyURL = sess.ProxyURL
	}
	proxyURL = s.resolveProxy(r.Context(), proxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	tok, err := provider.ExchangeOneDriveAuthCode(
		r.Context(),
		httpClient,
		sess.Region,
		sess.TenantID,
		sess.ClientID,
		sess.ClientSecret,
		code,
		sess.Verifier,
		sess.RedirectURI,
	)
	if err != nil {
		writeError(w, http.StatusBadGateway, "ONEDRIVE_EXCHANGE_FAILED", err.Error())
		return
	}

	s.oauthSessions.mu.Lock()
	delete(s.oauthSessions.onedrivePKCE, sid)
	s.oauthSessions.mu.Unlock()

	raw, _ := json.Marshal(tok)
	expiry := ""
	if !tok.Expiry.IsZero() {
		expiry = tok.Expiry.UTC().Format(time.RFC3339)
	}
	resp := map[string]any{
		"token_json": string(raw),
		"expiry":     expiry,
	}
	addOneDriveDriveInfo(r.Context(), httpClient, sess.Region, sess.DriveID, tok.AccessToken, resp)
	writeData(w, http.StatusOK, resp)
}

func addOneDriveDriveInfo(ctx context.Context, client *http.Client, region, driveID, accessToken string, out map[string]any) {
	info, err := provider.DiscoverOneDriveDriveByID(ctx, client, region, "", driveID, accessToken)
	if err != nil {
		return
	}
	out["drive_id"] = info.DriveID
	out["drive_type"] = info.DriveType
	if info.DriveName != "" {
		out["drive_name"] = info.DriveName
	}
	if info.OwnerName != "" {
		out["owner_name"] = info.OwnerName
	}
	if info.TotalBytes > 0 {
		out["used_bytes"] = info.UsedBytes
		out["total_bytes"] = info.TotalBytes
	}
}

func (s *Server) handleGDriveAuthURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		RedirectURI  string `json:"redirect_uri"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	req.ClientID = strings.TrimSpace(req.ClientID)
	req.ClientSecret = strings.TrimSpace(req.ClientSecret)
	if req.ClientID == "" || req.ClientSecret == "" {
		writeError(w, http.StatusBadRequest, "INVALID_GDRIVE_CLIENT", "请填写 Google OAuth Client ID 与 Client Secret")
		return
	}
	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI == "" {
		redirectURI = provider.GDriveLoopbackRedirectURI
	}

	pkce, err := provider.GeneratePKCE()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "PKCE_FAILED", err.Error())
		return
	}
	sid := ulid.Make().String()
	state := ulid.Make().String()
	authURL, err := provider.BuildAuthURL(req.ClientID, state, pkce, redirectURI)
	if err != nil {
		writeError(w, http.StatusBadRequest, "AUTH_URL_FAILED", err.Error())
		return
	}

	s.oauthSessions.mu.Lock()
	closed := s.oauthSessions.pruneLocked(time.Now())
	evictOldestSessions(s.oauthSessions.gdrive, maxOAuthSessions, func(e gdrivePKCESession) time.Time { return e.ExpiresAt })
	s.oauthSessions.gdrive[sid] = gdrivePKCESession{
		ClientID:     req.ClientID,
		ClientSecret: req.ClientSecret,
		RedirectURI:  redirectURI,
		State:        state,
		Verifier:     pkce.Verifier,
		ExpiresAt:    time.Now().Add(15 * time.Minute),
	}
	s.oauthSessions.mu.Unlock()
	closed.close()

	writeData(w, http.StatusOK, map[string]any{
		"session_id":   sid,
		"auth_url":     authURL,
		"state":        state,
		"redirect_uri": redirectURI,
	})
}

func (s *Server) handleGDriveExchange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID     string `json:"session_id"`
		CallbackInput string `json:"callback_input"`
		ProxyURL      string `json:"proxy_url"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	sid := strings.TrimSpace(req.SessionID)
	s.oauthSessions.mu.Lock()
	sess, ok := s.oauthSessions.gdrive[sid]
	s.oauthSessions.mu.Unlock()
	if !ok || time.Now().After(sess.ExpiresAt) {
		writeError(w, http.StatusBadRequest, "SESSION_EXPIRED", "授权会话不存在或已过期，请重新生成授权链接")
		return
	}

	code, _, err := provider.ParseCodeFromInput(req.CallbackInput, sess.State)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_AUTH_CODE", err.Error())
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	tok, err := provider.ExchangeAuthCode(r.Context(), httpClient, sess.ClientID, sess.ClientSecret, code, sess.Verifier, sess.RedirectURI)
	if err != nil {
		writeError(w, http.StatusBadGateway, "GDRIVE_EXCHANGE_FAILED", err.Error())
		return
	}

	s.oauthSessions.mu.Lock()
	delete(s.oauthSessions.gdrive, sid)
	s.oauthSessions.mu.Unlock()

	raw, _ := json.Marshal(tok)
	expiry := ""
	if !tok.Expiry.IsZero() {
		expiry = tok.Expiry.UTC().Format(time.RFC3339)
	}
	writeData(w, http.StatusOK, map[string]any{
		"token_json": string(raw),
		"expiry":     expiry,
	})
}

type providerOAuthAuthURLBuilder func(clientID, state string, pkce provider.PKCEPair, redirectURI string) (string, error)

type providerOAuthCodeExchanger func(
	ctx context.Context,
	client *http.Client,
	clientID, clientSecret, code, verifier, redirectURI string,
) (*provider.OAuthToken, error)

func (s *Server) startProviderOAuth(
	w http.ResponseWriter,
	r *http.Request,
	driver, defaultRedirect string,
	requireSecret, usePKCE bool,
	buildAuthURL providerOAuthAuthURLBuilder,
) {
	var req struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		RedirectURI  string `json:"redirect_uri"`
		ProxyURL     string `json:"proxy_url"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	req.ClientID = strings.TrimSpace(req.ClientID)
	req.ClientSecret = strings.TrimSpace(req.ClientSecret)
	if req.ClientID == "" {
		writeError(w, http.StatusBadRequest, "INVALID_OAUTH_CLIENT", "请填写 OAuth Client ID")
		return
	}
	if requireSecret && req.ClientSecret == "" {
		writeError(w, http.StatusBadRequest, "INVALID_OAUTH_CLIENT", "请填写 OAuth Client Secret")
		return
	}
	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI == "" {
		redirectURI = defaultRedirect
	}

	var (
		pkce provider.PKCEPair
		err  error
	)
	if usePKCE {
		pkce, err = provider.GeneratePKCE()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "PKCE_FAILED", err.Error())
			return
		}
	}

	sid := ulid.Make().String()
	state := ulid.Make().String()
	authURL, err := buildAuthURL(req.ClientID, state, pkce, redirectURI)
	if err != nil {
		writeError(w, http.StatusBadRequest, "AUTH_URL_FAILED", err.Error())
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	s.oauthSessions.mu.Lock()
	closed := s.oauthSessions.pruneLocked(time.Now())
	evictOldestSessions(s.oauthSessions.providerOAuth, maxOAuthSessions, func(e providerOAuthSession) time.Time { return e.ExpiresAt })
	s.oauthSessions.providerOAuth[sid] = providerOAuthSession{
		Driver:       driver,
		ClientID:     req.ClientID,
		ClientSecret: req.ClientSecret,
		RedirectURI:  redirectURI,
		State:        state,
		Verifier:     pkce.Verifier,
		ProxyURL:     proxyURL,
		ExpiresAt:    time.Now().Add(15 * time.Minute),
	}
	s.oauthSessions.mu.Unlock()
	closed.close()

	writeData(w, http.StatusOK, map[string]any{
		"session_id":   sid,
		"auth_url":     authURL,
		"state":        state,
		"redirect_uri": redirectURI,
	})
}

func (s *Server) exchangeProviderOAuth(
	w http.ResponseWriter,
	r *http.Request,
	driver string,
	exchange providerOAuthCodeExchanger,
) {
	var req struct {
		SessionID     string `json:"session_id"`
		CallbackInput string `json:"callback_input"`
		ProxyURL      string `json:"proxy_url"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	sid := strings.TrimSpace(req.SessionID)
	s.oauthSessions.mu.Lock()
	sess, ok := s.oauthSessions.providerOAuth[sid]
	s.oauthSessions.mu.Unlock()
	if !ok || time.Now().After(sess.ExpiresAt) || sess.Driver != driver {
		writeError(w, http.StatusBadRequest, "SESSION_EXPIRED", "授权会话不存在或已过期，请重新生成授权链接")
		return
	}

	code, _, err := provider.ParseCodeFromInput(req.CallbackInput, sess.State)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_AUTH_CODE", err.Error())
		return
	}

	proxyURL := strings.TrimSpace(req.ProxyURL)
	if proxyURL == "" {
		proxyURL = sess.ProxyURL
	}
	proxyURL = s.resolveProxy(r.Context(), proxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	tok, err := exchange(
		r.Context(),
		httpClient,
		sess.ClientID,
		sess.ClientSecret,
		code,
		sess.Verifier,
		sess.RedirectURI,
	)
	if err != nil {
		writeError(w, http.StatusBadGateway, "OAUTH_EXCHANGE_FAILED", err.Error())
		return
	}

	s.oauthSessions.mu.Lock()
	delete(s.oauthSessions.providerOAuth, sid)
	s.oauthSessions.mu.Unlock()

	raw, _ := json.Marshal(tok)
	expiry := ""
	if !tok.Expiry.IsZero() {
		expiry = tok.Expiry.UTC().Format(time.RFC3339)
	}
	writeData(w, http.StatusOK, map[string]any{
		"token_json":    string(raw),
		"access_token":  tok.AccessToken,
		"refresh_token": tok.RefreshToken,
		"token_type":    tok.TokenType,
		"expiry":        expiry,
	})
}

func (s *Server) handleDropboxAuthURL(w http.ResponseWriter, r *http.Request) {
	s.startProviderOAuth(
		w,
		r,
		"dropbox",
		provider.DropboxLoopbackRedirectURI,
		false,
		true,
		provider.BuildDropboxAuthURL,
	)
}

func (s *Server) handleDropboxExchange(w http.ResponseWriter, r *http.Request) {
	s.exchangeProviderOAuth(w, r, "dropbox", provider.ExchangeDropboxAuthCode)
}

func (s *Server) handleHuaweiDriveAuthURL(w http.ResponseWriter, r *http.Request) {
	s.startProviderOAuth(
		w,
		r,
		"huaweidrive",
		provider.HuaweiDriveLoopbackRedirectURI,
		true,
		false,
		provider.BuildHuaweiDriveAuthURL,
	)
}

func (s *Server) handleHuaweiDriveExchange(w http.ResponseWriter, r *http.Request) {
	s.exchangeProviderOAuth(w, r, "huaweidrive", provider.ExchangeHuaweiDriveAuthCode)
}

func (s *Server) handleAliyunDriveAuthURL(w http.ResponseWriter, r *http.Request) {
	s.startProviderOAuth(
		w,
		r,
		"aliyundrive",
		provider.AliyunDriveOOBRedirectURI,
		true,
		false,
		provider.BuildAliyunDriveAuthURL,
	)
}

func (s *Server) handleAliyunDriveExchange(w http.ResponseWriter, r *http.Request) {
	s.exchangeProviderOAuth(w, r, "aliyundrive", provider.ExchangeAliyunDriveAuthCode)
}

func (s *Server) handleBaiduPanAuthURL(w http.ResponseWriter, r *http.Request) {
	s.startProviderOAuth(
		w,
		r,
		"baidupan",
		provider.BaiduPanOOBRedirectURI,
		true,
		false,
		provider.BuildBaiduPanAuthURL,
	)
}

func (s *Server) handleBaiduPanExchange(w http.ResponseWriter, r *http.Request) {
	s.exchangeProviderOAuth(w, r, "baidupan", provider.ExchangeBaiduPanAuthCode)
}

func (s *Server) handleICloudDriveAuthStart(w http.ResponseWriter, r *http.Request) {
	var req provider.ICloudDriveAuthOptions
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	req.ProxyURL = s.resolveProxy(r.Context(), req.ProxyURL)
	session, err := provider.NewICloudDriveAuthSession(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ICLOUD_AUTH", err.Error())
		return
	}
	step, err := session.Start(r.Context())
	if err != nil {
		writeICloudDriveAuthFailure(w, "ICLOUD_AUTH_FAILED", err)
		return
	}
	sid := ulid.Make().String()
	if !step.Done {
		s.oauthSessions.mu.Lock()
		closed := s.oauthSessions.pruneLocked(time.Now())
		evictOldestSessions(s.oauthSessions.icloudAuth, maxOAuthSessions, func(e icloudAuthSessionEntry) time.Time { return e.ExpiresAt })
		s.oauthSessions.icloudAuth[sid] = icloudAuthSessionEntry{
			Session:   session,
			ExpiresAt: time.Now().Add(15 * time.Minute),
		}
		s.oauthSessions.mu.Unlock()
		closed.close()
	}
	writeData(w, http.StatusOK, map[string]any{
		"session_id": sid,
		"step":       step,
	})
}

func (s *Server) handleICloudDriveAuthStep(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
		Result    string `json:"result"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	sid := strings.TrimSpace(req.SessionID)
	s.oauthSessions.mu.Lock()
	entry, ok := s.oauthSessions.icloudAuth[sid]
	if ok && time.Now().After(entry.ExpiresAt) {
		delete(s.oauthSessions.icloudAuth, sid)
		ok = false
	}
	s.oauthSessions.mu.Unlock()
	if !ok {
		writeError(w, http.StatusBadRequest, "SESSION_EXPIRED", "iCloud 授权会话不存在或已过期，请重新开始授权")
		return
	}

	step, err := entry.Session.Continue(r.Context(), req.Result)
	if err != nil {
		writeICloudDriveAuthFailure(w, "ICLOUD_AUTH_STEP_FAILED", err)
		return
	}
	if step.Done {
		s.oauthSessions.mu.Lock()
		delete(s.oauthSessions.icloudAuth, sid)
		s.oauthSessions.mu.Unlock()
	} else {
		s.oauthSessions.mu.Lock()
		if current, exists := s.oauthSessions.icloudAuth[sid]; exists {
			current.ExpiresAt = time.Now().Add(15 * time.Minute)
			s.oauthSessions.icloudAuth[sid] = current
		}
		s.oauthSessions.mu.Unlock()
	}
	writeData(w, http.StatusOK, map[string]any{"step": step})
}

func writeICloudDriveAuthFailure(w http.ResponseWriter, code string, err error) {
	err = provider.ClassifyError(err)
	status := http.StatusBadGateway
	if errors.Is(err, provider.ErrRateLimited) {
		status = http.StatusTooManyRequests
		if retryAfter := provider.RateLimitRetryAfter(err); retryAfter > 0 {
			seconds := (retryAfter-1)/time.Second + 1
			w.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
		}
	}
	writeError(w, status, code, err.Error())
}

func (s *Server) handleQuarkVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Cookie             string  `json:"cookie"`
		Provider           string  `json:"provider"`
		RootFolderID       string  `json:"root_folder_id"`
		ProxyURL           string  `json:"proxy_url"`
		RateLimitQPS       float64 `json:"rate_limit_qps"`
		BaseURL            string  `json:"base_url"`
		UserAgent          string  `json:"user_agent"`
		InsecureSkipVerify bool    `json:"insecure_skip_verify"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	req.Cookie = strings.TrimSpace(req.Cookie)
	if req.Cookie == "" {
		writeError(w, http.StatusBadRequest, "EMPTY_COOKIE", "Cookie 不能为空")
		return
	}
	providerName := strings.ToLower(strings.TrimSpace(req.Provider))
	if providerName == "" {
		providerName = quark.ProviderQuark
	}
	if providerName != quark.ProviderQuark && providerName != quark.ProviderUC {
		writeError(w, http.StatusBadRequest, "UNSUPPORTED_PROVIDER", fmt.Sprintf("不支持的网盘类型: %s（仅支持 quark 或 uc）", req.Provider))
		return
	}
	var (
		refMu     sync.Mutex
		refreshed string
	)
	cfg := quark.Config{
		Provider:     providerName,
		RootFolderID: strings.TrimSpace(req.RootFolderID),
		Cookie:       req.Cookie,
		RateLimitQPS: quark.DefaultQPS,
		OnCookieUpdate: func(newCookie string) {
			refMu.Lock()
			refreshed = newCookie
			refMu.Unlock()
		},
	}
	insecure := false
	if providerName == quark.ProviderUC {
		if err := provider.ValidateConfiguredQPS(req.RateLimitQPS); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_RATE_LIMIT_QPS", err.Error())
			return
		}
		cfg.RateLimitQPS = provider.EffectiveQPS(provider.RemoteSpec{Driver: provider.DriverUC, RateLimitQPS: req.RateLimitQPS})
		// Keep the one-shot 401 cookie refresh retry, but do not block verification
		// on the transfer-layer backoff for tens of seconds.
		cfg.Backoff = &quark.BackoffConfig{
			Initial: time.Millisecond, Max: time.Millisecond, MaxRetries: 1,
		}
		cfg.BaseURL = req.BaseURL
		cfg.UserAgent = req.UserAgent
		insecure = req.InsecureSkipVerify
	}
	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, insecure, 15*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()
	cfg.HTTPClient = httpClient
	if s.quarkVerifyConfigHook != nil {
		s.quarkVerifyConfigHook(&cfg)
	}
	qc, err := quark.NewClient(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, "QUARK_INIT_FAILED", err.Error())
		return
	}
	defer qc.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	info, err := qc.VerifyAccount(ctx)
	if err != nil {
		code := http.StatusBadGateway
		errCode := "QUARK_VERIFY_FAILED"
		if errors.Is(err, provider.ErrAuthExpired) {
			code = http.StatusUnauthorized
			errCode = "QUARK_AUTH_EXPIRED"
		} else if providerName == quark.ProviderUC && errors.Is(err, provider.ErrRateLimited) {
			code = http.StatusTooManyRequests
			errCode = "UC_RATE_LIMITED"
			if retryAfter := provider.RateLimitRetryAfter(err); retryAfter > 0 {
				seconds := (retryAfter-1)/time.Second + 1
				w.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
			}
		}
		writeError(w, code, errCode, err.Error())
		return
	}

	refMu.Lock()
	refreshedCookie := refreshed
	refMu.Unlock()

	resp := map[string]any{
		"valid":          true,
		"nickname":       info.Nickname,
		"member_type":    info.MemberType,
		"use_capacity":   info.UseCapacity,
		"total_capacity": info.TotalCapacity,
	}
	if refreshedCookie != "" && refreshedCookie != req.Cookie {
		resp["refreshed_cookie"] = refreshedCookie
	}
	writeData(w, http.StatusOK, resp)
}

func (s *Server) handleQuarkQRStart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProxyURL string `json:"proxy_url"`
	}
	if err := decodeOptionalJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 15*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}

	startFn := quark.StartQRAuth
	if s.quarkQRStartFn != nil {
		startFn = s.quarkQRStartFn
	}
	sess, err := startFn(r.Context(), quark.Config{HTTPClient: httpClient})
	if err != nil {
		httpClient.CloseIdleConnections()
		writeError(w, http.StatusBadGateway, "QUARK_QR_START_FAILED", err.Error())
		return
	}

	sid := ulid.Make().String()
	s.oauthSessions.putQuarkQR(sid, sess, quarkQRSessionTTL)

	writeData(w, http.StatusOK, map[string]any{
		"session_id":    sid,
		"qr_code_url":   sess.QRCodeURL(),
		"qr_code_image": sess.QRCodeImage(),
		"expires_in":    int(quarkQRSessionTTL / time.Second),
	})
}

func (s *Server) handleQuarkQRPoll(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.PathValue("sid"))
	s.oauthSessions.mu.Lock()
	entry, ok := s.oauthSessions.quarkQR[sid]
	expired := !ok || time.Now().After(entry.ExpiresAt)
	if ok && expired {
		delete(s.oauthSessions.quarkQR, sid)
	}
	s.oauthSessions.mu.Unlock()

	if expired {
		if ok && entry.Session != nil {
			closeQuarkQRSession(entry)
		}
		writeData(w, http.StatusOK, map[string]any{
			"status":  string(quark.QRAuthExpired),
			"message": "二维码会话已过期，请刷新二维码重新扫码",
		})
		return
	}

	entry.mu.Lock()
	res, err := entry.Session.Poll(r.Context())
	entry.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusBadGateway, "QUARK_QR_POLL_FAILED", err.Error())
		return
	}

	switch res.State {
	case quark.QRAuthWaiting:
		writeData(w, http.StatusOK, map[string]any{
			"status":  string(quark.QRAuthWaiting),
			"message": "请使用夸克 App 扫描二维码并在手机上确认",
		})
	case quark.QRAuthExpired:
		s.oauthSessions.deleteQuarkQR(sid)
		writeData(w, http.StatusOK, map[string]any{
			"status":  string(quark.QRAuthExpired),
			"message": "登录二维码已过期，请刷新二维码重新扫码",
		})
	case quark.QRAuthConfirmed:
		s.oauthSessions.deleteQuarkQR(sid)
		writeData(w, http.StatusOK, map[string]any{
			"status":   string(quark.QRAuthConfirmed),
			"cookie":   res.Cookie,
			"nickname": res.Nickname,
			"message":  "扫码登录成功",
		})
	default:
		writeError(w, http.StatusBadGateway, "QUARK_QR_POLL_FAILED", fmt.Sprintf("未知扫码状态: %s", res.State))
	}
}

func (s *Server) handleQuarkQRCancel(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.PathValue("sid"))
	s.oauthSessions.deleteQuarkQR(sid)
	writeData(w, http.StatusOK, map[string]string{
		"cancelled": sid,
	})
}

func pan123RemoteOptions(config map[string]string) pan123.Options {
	password := config["web_password"]
	if password == "" {
		password = config["password"]
	}
	qps, _ := strconv.ParseFloat(strings.TrimSpace(config["rate_limit_qps"]), 64)
	if !(qps > 0) {
		qps = provider.DefaultCapabilities(provider.DriverPan123).DefaultQPS
	}
	return pan123.Options{
		Protocol:           pan123.NormalizeProtocol(config["protocol"]),
		ClientID:           strings.TrimSpace(config["client_id"]),
		ClientSecret:       strings.TrimSpace(config["client_secret"]),
		AccessToken:        strings.TrimSpace(config["access_token"]),
		TokenExpiresAt:     parseAPIRFC3339(config["token_expires_at"]),
		UseDirectLink:      parseAPIBool(config["use_direct_link"]),
		DirectLinkKey:      strings.TrimSpace(config["direct_link_key"]),
		DirectLinkTTL:      parseAPIPosInt(config["direct_link_ttl"]),
		Username:           firstNonEmptyTrimmed(config["web_user"], config["web_username"], config["username"]),
		Password:           password,
		Platform:           strings.TrimSpace(config["platform"]),
		RootFolderID:       strings.TrimSpace(config["root_folder_id"]),
		UserAgent:          strings.TrimSpace(config["user_agent"]),
		InsecureSkipVerify: parseAPIBool(config["insecure_skip_verify"]),
		TPSLimit:           qps,
		UploadConcurrency:  parseAPIPosInt(config["upload_concurrency"]),
		OpenAPIBaseURL:     strings.TrimSpace(config["open_api_base_url"]),
		WebLoginURL:        strings.TrimSpace(config["web_login_url"]),
		WebAPIURL:          strings.TrimSpace(config["web_api_url"]),
		WebOrigin:          strings.TrimSpace(config["web_origin"]),
	}
}

func setPan123RetryAfter(w http.ResponseWriter, err error) {
	var limit *provider.RateLimitError
	if errors.As(err, &limit) && limit.RetryAfter > 0 {
		seconds := (limit.RetryAfter-1)/time.Second + 1
		w.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
	}
}

func (s *Server) handlePan123Verify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Protocol       string `json:"protocol"`
		ClientID       string `json:"client_id"`
		ClientSecret   string `json:"client_secret"`
		AccessToken    string `json:"access_token"`
		TokenExpiresAt string `json:"token_expires_at"`
		WebUser        string `json:"web_user"`
		WebPassword    string `json:"web_password"`
		RootFolderID   string `json:"root_folder_id"`
		UseDirectLink  bool   `json:"use_direct_link"`
		DirectLinkKey  string `json:"direct_link_key"`
		DirectLinkTTL  int    `json:"direct_link_ttl"`
		ProxyURL       string `json:"proxy_url"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	protocol := pan123.NormalizeProtocol(req.Protocol)
	parsedExp := time.Time{}
	if protocol == pan123.ProtocolOpenAPI {
		parsedExp = parseAPIRFC3339(req.TokenExpiresAt)
	}
	var (
		tokMu        sync.Mutex
		latestToken  = strings.TrimSpace(req.AccessToken)
		latestExpiry = parsedExp
	)

	opts := pan123.Options{
		Protocol:       protocol,
		ClientID:       strings.TrimSpace(req.ClientID),
		ClientSecret:   strings.TrimSpace(req.ClientSecret),
		AccessToken:    strings.TrimSpace(req.AccessToken),
		TokenExpiresAt: parsedExp,
		UseDirectLink:  req.UseDirectLink,
		DirectLinkKey:  strings.TrimSpace(req.DirectLinkKey),
		DirectLinkTTL:  req.DirectLinkTTL,
		Username:       strings.TrimSpace(req.WebUser),
		Password:       req.WebPassword,
		RootFolderID:   strings.TrimSpace(req.RootFolderID),
		HTTPClient:     httpClient,
		ProxyURL:       proxyURL,
		TPSLimit:       provider.DefaultCapabilities(provider.DriverPan123).DefaultQPS,
		OnTokenUpdate: func(accessToken string, expiresAt time.Time) {
			tokMu.Lock()
			latestToken = accessToken
			latestExpiry = expiresAt
			tokMu.Unlock()
		},
	}
	if s.pan123VerifyOptionsHook != nil {
		s.pan123VerifyOptionsHook(&opts)
	}
	if opts.Pacer == nil {
		opts.Pacer = provider.NewAdaptivePacer(opts.TPSLimit, 0)
	}

	pc, err := pan123.NewClient(opts)
	if err != nil {
		writeError(w, http.StatusBadRequest, "PAN123_INIT_FAILED", err.Error())
		return
	}
	defer pc.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	info, quota, err := pc.VerifyAccount(ctx)
	if err != nil {
		code := http.StatusBadGateway
		errCode := "PAN123_VERIFY_FAILED"
		if errors.Is(err, provider.ErrRateLimited) {
			code = http.StatusTooManyRequests
			errCode = "PAN123_RATE_LIMITED"
			setPan123RetryAfter(w, err)
		} else if errors.Is(err, provider.ErrAuthExpired) {
			code = http.StatusUnauthorized
			errCode = "PAN123_AUTH_EXPIRED"
		}
		writeError(w, code, errCode, err.Error())
		return
	}

	tokMu.Lock()
	tok := latestToken
	exp := latestExpiry
	tokMu.Unlock()

	resp := map[string]any{
		"valid":       true,
		"uid":         info.UID,
		"nickname":    info.Nickname,
		"used_bytes":  quota.Used,
		"total_bytes": quota.Total,
		"free_bytes":  quota.Free,
	}
	if tok != "" {
		resp["access_token"] = tok
	}
	if !exp.IsZero() {
		resp["token_expires_at"] = exp.UTC().Format(time.RFC3339)
	}
	writeData(w, http.StatusOK, resp)
}

func (s *Server) handleSFTPFetchHostKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Host     string          `json:"host"`
		Port     json.RawMessage `json:"port"`
		ProxyURL string          `json:"proxy_url"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	port := "22"
	if trimmedPort := bytes.TrimSpace(req.Port); len(trimmedPort) > 0 && string(trimmedPort) != "null" {
		var portStr string
		if err := json.Unmarshal(trimmedPort, &portStr); err == nil {
			portStr = strings.TrimSpace(portStr)
			if portStr != "" {
				port = portStr
			}
		} else {
			var portInt int
			if err := json.Unmarshal(trimmedPort, &portInt); err == nil {
				port = strconv.Itoa(portInt)
			} else {
				writeError(w, http.StatusBadRequest, "INVALID_SFTP_HOST", "SFTP 端口格式不正确")
				return
			}
		}
	}
	cleanHost, cleanPort, err := provider.NormalizeSFTPHostPort(req.Host, port)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_SFTP_HOST", err.Error())
		return
	}

	proxyURL := strings.TrimSpace(req.ProxyURL)
	if proxyURL == "" {
		proxyURL = s.resolveProxy(r.Context(), "")
	}
	if err := provider.ValidateProxySetting(proxyURL); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", "请输入有效的 HTTP、HTTPS 或 SOCKS5 代理地址，或填写 direct")
		return
	}

	fetchFn := provider.FetchSFTPHostKeyWithProxy
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	res, err := fetchFn(ctx, cleanHost, cleanPort, proxyURL)
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "invalid sftp host") || strings.Contains(lower, "invalid sftp port") {
			writeError(w, http.StatusBadRequest, "INVALID_SFTP_HOST", err.Error())
			return
		}
		if strings.Contains(lower, "invalid proxy") || strings.Contains(lower, "unsupported proxy") ||
			strings.Contains(lower, "missing host") {
			writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
			return
		}
		writeError(w, http.StatusBadGateway, "SFTP_HOSTKEY_FETCH_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, res)
}

func (s *Server) handleS3Verify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider           string          `json:"provider"`
		Endpoint           string          `json:"endpoint"`
		Region             string          `json:"region"`
		Bucket             string          `json:"bucket"`
		AccessKeyID        string          `json:"access_key_id"`
		SecretAccessKey    string          `json:"secret_access_key"`
		SessionToken       string          `json:"session_token"`
		UserAgentSuffix    string          `json:"user_agent_suffix"`
		ForcePathStyle     json.RawMessage `json:"force_path_style"`
		DisableHTTP2       json.RawMessage `json:"disable_http2"`
		ListVersion        string          `json:"list_version"`
		ETagMD5            string          `json:"etag_md5"`
		InsecureSkipVerify json.RawMessage `json:"insecure_skip_verify"`
		ProxyURL           string          `json:"proxy_url"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	forcePathStyle, err := parseOptionalJSONBool(req.ForcePathStyle)
	if err != nil {
		writeError(w, http.StatusBadRequest, "S3_CONFIG_INVALID", "force_path_style 参数格式不正确")
		return
	}
	disableHTTP2, err := parseOptionalJSONBool(req.DisableHTTP2)
	if err != nil {
		writeError(w, http.StatusBadRequest, "S3_CONFIG_INVALID", "disable_http2 参数格式不正确")
		return
	}
	insecurePtr, err := parseOptionalJSONBool(req.InsecureSkipVerify)
	if err != nil {
		writeError(w, http.StatusBadRequest, "S3_CONFIG_INVALID", "insecure_skip_verify 参数格式不正确")
		return
	}

	cfg := map[string]string{
		"provider":          req.Provider,
		"endpoint":          req.Endpoint,
		"region":            req.Region,
		"bucket":            req.Bucket,
		"access_key_id":     req.AccessKeyID,
		"secret_access_key": req.SecretAccessKey,
		"session_token":     req.SessionToken,
		"user_agent_suffix": req.UserAgentSuffix,
		"list_version":      req.ListVersion,
		"etag_md5":          req.ETagMD5,
	}
	if forcePathStyle != nil {
		cfg["force_path_style"] = strconv.FormatBool(*forcePathStyle)
	}
	if disableHTTP2 != nil {
		cfg["disable_http2"] = strconv.FormatBool(*disableHTTP2)
	}
	if insecurePtr != nil {
		cfg["insecure_skip_verify"] = strconv.FormatBool(*insecurePtr)
	}
	normalized, err := provider.NormalizeS3Config(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, "S3_CONFIG_INVALID", err.Error())
		return
	}

	insecure := strings.EqualFold(strings.TrimSpace(normalized["insecure_skip_verify"]), "true")
	http2Disabled := strings.EqualFold(strings.TrimSpace(normalized["disable_http2"]), "true")
	var normalizedForcePathStyle *bool
	if rawFPS := strings.TrimSpace(normalized["force_path_style"]); rawFPS != "" {
		v := strings.EqualFold(rawFPS, "true")
		normalizedForcePathStyle = &v
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClientWithOptions(provider.HTTPClientOptions{
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecure,
		Timeout:            20 * time.Second,
		DisableHTTP2:       http2Disabled,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "S3_CONFIG_INVALID", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	opts := s3.Options{
		Provider:           normalized["provider"],
		Endpoint:           normalized["endpoint"],
		Region:             normalized["region"],
		Bucket:             normalized["bucket"],
		AccessKeyID:        normalized["access_key_id"],
		SecretAccessKey:    normalized["secret_access_key"],
		SessionToken:       normalized["session_token"],
		UserAgentSuffix:    normalized["user_agent_suffix"],
		ForcePathStyle:     normalizedForcePathStyle,
		DisableHTTP2:       http2Disabled,
		ListVersion:        normalized["list_version"],
		ETagMD5Mode:        normalized["etag_md5"],
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecure,
	}
	if s.s3VerifyOptionsHook != nil {
		s.s3VerifyOptionsHook(&opts)
	}

	client, err := s3.NewClient(opts)
	if err != nil {
		writeError(w, http.StatusBadRequest, "S3_CONFIG_INVALID", err.Error())
		return
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	if err := client.TestConnection(ctx); err != nil {
		switch {
		case errors.Is(err, provider.ErrInvalidS3Config):
			writeError(w, http.StatusBadRequest, "S3_CONFIG_INVALID", err.Error())
		case errors.Is(err, provider.ErrAuthExpired):
			writeError(w, http.StatusUnauthorized, "S3_AUTH_EXPIRED", err.Error())
		case errors.Is(err, provider.ErrPermissionDenied):
			writeError(w, http.StatusForbidden, "S3_PERMISSION_DENIED", err.Error())
		case errors.Is(err, provider.ErrQuotaExceeded):
			writeError(w, http.StatusInsufficientStorage, "S3_QUOTA_EXCEEDED", err.Error())
		case errors.Is(err, provider.ErrNotFound):
			writeError(w, http.StatusNotFound, "S3_BUCKET_NOT_FOUND", err.Error())
		default:
			writeError(w, http.StatusBadGateway, "S3_VERIFY_FAILED", err.Error())
		}
		return
	}

	writeData(w, http.StatusOK, map[string]any{
		"valid":            true,
		"bucket":           client.Bucket(),
		"endpoint":         client.Endpoint(),
		"region":           client.Region(),
		"force_path_style": client.ForcePathStyle(),
		"list_version":     normalized["list_version"],
		"disable_http2":    http2Disabled,
	})
}

func parseOptionalJSONBool(raw json.RawMessage) (*bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	var b bool
	if err := json.Unmarshal(trimmed, &b); err == nil {
		return &b, nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, nil
		}
		switch strings.ToLower(s) {
		case "1", "true", "yes", "on":
			v := true
			return &v, nil
		case "0", "false", "no", "off":
			v := false
			return &v, nil
		default:
			return nil, fmt.Errorf("invalid boolean value %q", s)
		}
	}
	return nil, errors.New("invalid boolean field")
}

func parseAPIRFC3339(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func parseAPIBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func parseAPIPosInt(raw string) int {
	if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v > 0 {
		return v
	}
	return 0
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func (s *Server) handleRunTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "SCHEDULER_UNAVAILABLE", "同步调度器未初始化")
		return
	}
	err := s.scheduler.RunNow(context.Background(), id, engine.TriggerManual)
	if writeTaskRemotePathConflictError(w, err) {
		return
	}
	if errors.Is(err, engine.ErrTaskAlreadyRunning) {
		writeError(w, http.StatusConflict, "ALREADY_RUNNING", "该任务已排队、正在同步或处理文件冲突")
		return
	}
	if isNotFound(err) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "同步任务不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "TASK_RUN_FAILED", err.Error())
		return
	}
	s.writeTaskRunAccepted(w, id, engine.StatusRunning)
}

func (s *Server) handlePauseTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "SCHEDULER_UNAVAILABLE", "同步调度器未初始化")
		return
	}
	if err := s.scheduler.Pause(id); err != nil {
		writeError(w, http.StatusBadRequest, "TASK_PAUSE_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]string{"task_id": id, "status": "paused"})
}

func (s *Server) handleResumeTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "SCHEDULER_UNAVAILABLE", "同步调度器未初始化")
		return
	}
	resumeCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	err := s.scheduler.Resume(resumeCtx, id)
	cancel()
	if writeTaskRemotePathConflictError(w, err) {
		return
	}
	if errors.Is(err, engine.ErrTaskResolvingConflict) {
		writeError(w, http.StatusConflict, "CONFLICT_TASK_BUSY", "该任务正在处理文件冲突，请稍后重试")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "TASK_RESUME_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusAccepted, map[string]string{"task_id": id, "status": s.scheduler.TaskRunStatus(id)})
}

func (s *Server) handleRescanTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "SCHEDULER_UNAVAILABLE", "同步调度器未初始化")
		return
	}
	if err := s.scheduler.Rescan(context.Background(), id); errors.Is(err, engine.ErrTaskAlreadyRunning) {
		writeError(w, http.StatusConflict, "ALREADY_RUNNING", "该任务已排队、正在同步或处理文件冲突")
		return
	} else if writeTaskRemotePathConflictError(w, err) {
		return
	} else if err != nil {
		writeError(w, http.StatusBadRequest, "TASK_RESCAN_FAILED", err.Error())
		return
	}
	s.writeTaskRunAccepted(w, id, engine.StatusScanning)
}

func (s *Server) handleApproveCircuit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "SCHEDULER_UNAVAILABLE", "同步调度器未初始化")
		return
	}
	var req struct {
		PlanID string `json:"plan_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.PlanID == "" {
		writeError(w, http.StatusBadRequest, "DELETE_PLAN_REQUIRED", "请先检查任务的删除计划")
		return
	}
	if err := s.scheduler.ApproveCircuit(r.Context(), id, req.PlanID); err != nil {
		if writeTaskRemotePathConflictError(w, err) {
			return
		}
		status := http.StatusBadRequest
		if errors.Is(err, engine.ErrDeletePlanChanged) || errors.Is(err, engine.ErrTaskAlreadyRunning) {
			status = http.StatusConflict
		}
		writeError(w, status, "CIRCUIT_APPROVE_FAILED", err.Error())
		return
	}
	s.writeTaskRunAccepted(w, id, engine.StatusScanning)
}

func (s *Server) writeTaskRunAccepted(w http.ResponseWriter, taskID, status string) {
	if s.scheduler.TaskQueued(taskID) {
		status = engine.StatusQueued
	}
	writeData(w, http.StatusAccepted, map[string]string{"task_id": taskID, "status": status})
}

func (s *Server) handleListTaskRuns(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 20
	}
	runs, err := s.store.ListSyncRuns(r.Context(), id, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "RUNS_LIST_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, runs)
}

func (s *Server) handleResolveConflict(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Action string `json:"action"` // acknowledge | delete_copy | keep_local | keep_remote
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	nextStatus := "resolved"
	switch req.Action {
	case "acknowledge":
		nextStatus = "acknowledged"
	case "delete_copy", "keep_local", "keep_remote":
	default:
		writeError(w, http.StatusBadRequest, "INVALID_ACTION", "不支持的冲突处理动作")
		return
	}
	c, err := s.store.GetConflict(r.Context(), id)
	if isNotFound(err) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "冲突记录不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CONFLICT_READ_FAILED", err.Error())
		return
	}
	if c.Status != "open" {
		writeError(w, http.StatusConflict, "CONFLICT_CLOSED", "此冲突记录已关闭或已失效")
		return
	}

	ctx := r.Context()
	var reconcileAfterRelease bool
	if nextStatus == "resolved" && s.scheduler != nil {
		var release func(bool)
		ctx, release, err = s.scheduler.AcquireTaskForConflict(ctx, c.TaskID, 30*time.Second)
		if err != nil {
			switch {
			case errors.Is(err, engine.ErrTaskResolvingConflict):
				writeError(w, http.StatusConflict, "CONFLICT_TASK_BUSY", "同一同步任务正在处理另一项文件冲突")
			case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
				writeError(w, http.StatusConflict, "TASK_STILL_RUNNING", "本次冲突处理未能开始，请重试")
			case isNotFound(err):
				writeError(w, http.StatusNotFound, "NOT_FOUND", "同步任务不存在")
			default:
				writeError(w, http.StatusInternalServerError, "TASK_READ_FAILED", err.Error())
			}
			return
		}
		defer func() { release(reconcileAfterRelease) }()
	}

	if err := s.store.ClaimConflict(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "冲突记录不存在")
		} else {
			writeError(w, http.StatusConflict, "CONFLICT_BUSY", "此冲突记录正在由其他请求处理")
		}
		return
	}
	claimed := true
	defer func() {
		if claimed {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_ = s.store.ReleaseConflict(releaseCtx, id)
		}
	}()

	var reconcileDirectory bool
	commitCtx := ctx
	if nextStatus == "resolved" {
		reconcileDirectory, err = s.resolveConflictFiles(ctx, c, req.Action)
		if err != nil {
			code := http.StatusInternalServerError
			errCode := "CONFLICT_FILES_FAILED"
			if errors.Is(err, errConflictVersionChanged) || errors.Is(err, provider.ErrRemoteChanged) {
				code = http.StatusConflict
				errCode = "CONFLICT_FILES_CHANGED"
			} else if errors.Is(err, errConflictModeForbidden) {
				code = http.StatusConflict
				errCode = "CONFLICT_MODE_FORBIDDEN"
			} else if errors.Is(err, errInvalidConflictPath) {
				code = http.StatusBadRequest
				errCode = "INVALID_CONFLICT_PATH"
			} else if errors.Is(err, fnos.ErrPathNotAuthorized) {
				code = http.StatusForbidden
				errCode = "PATH_NOT_AUTHORIZED"
			}
			writeError(w, code, errCode, fmt.Sprintf("执行冲突文件处理失败: %v", err))
			return
		}
		// File writes already succeeded. Persist their outcome even if the client disconnects.
		var cancel context.CancelFunc
		commitCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
	}

	if err := s.store.ResolveConflict(commitCtx, id, nextStatus); err != nil {
		writeError(w, http.StatusInternalServerError, "CONFLICT_RESOLVE_FAILED", err.Error())
		return
	}
	claimed = false
	reconcileAfterRelease = reconcileDirectory
	writeData(w, http.StatusOK, map[string]string{
		"id":     id,
		"status": nextStatus,
	})
}

func (s *Server) handleAcknowledgeAllConflicts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RemoteID string `json:"remote_id"`
		TaskID   string `json:"task_id"`
	}
	if err := decodeOptionalJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	acknowledged, err := s.store.AcknowledgeAllConflicts(r.Context(), req.RemoteID, req.TaskID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CONFLICTS_ACK_ALL_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, map[string]int64{
		"acknowledged": acknowledged,
	})
}
