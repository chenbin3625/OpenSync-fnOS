package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/aliyundrive"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/baidupan"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/cloud139"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/cloud189"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/pan115"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/quark"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/wopan"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/wps"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const (
	pan115QRSessionTTL   = 5 * time.Minute
	cloud139QRSessionTTL = 5 * time.Minute
)

type cloud139QRSessionEntry struct {
	mu         *sync.Mutex
	Session    *cloud139.QRSession
	HTTPClient *http.Client
	Options    cloud139.QROptions
	ExpiresAt  time.Time
}

func closeCloud139QRSession(entry cloud139QRSessionEntry) {
	if entry.HTTPClient != nil {
		entry.HTTPClient.CloseIdleConnections()
	}
}

func (o *oauthSessionStore) putCloud139QR(sid string, entry cloud139QRSessionEntry) {
	o.mu.Lock()
	o.pruneLocked(time.Now())
	if prev, exists := o.cloud139QR[sid]; exists {
		closeCloud139QRSession(prev)
	}
	o.cloud139QR[sid] = entry
	o.mu.Unlock()
}

func (o *oauthSessionStore) deleteCloud139QR(sid string) {
	o.mu.Lock()
	entry, ok := o.cloud139QR[sid]
	delete(o.cloud139QR, sid)
	o.mu.Unlock()
	if ok {
		closeCloud139QRSession(entry)
	}
}

type pan115QRSessionEntry struct {
	mu              *sync.Mutex
	Session         *pan115.DeviceAuthSession
	HTTPClient      *http.Client
	PassportBaseURL string
	ExpiresAt       time.Time
}

func closePan115QRSession(entry pan115QRSessionEntry) {
	if entry.HTTPClient != nil {
		entry.HTTPClient.CloseIdleConnections()
	}
}

func (o *oauthSessionStore) putPan115QR(sid string, entry pan115QRSessionEntry) {
	o.mu.Lock()
	o.pruneLocked(time.Now())
	if prev, exists := o.pan115QR[sid]; exists {
		closePan115QRSession(prev)
	}
	o.pan115QR[sid] = entry
	o.mu.Unlock()
}

func (o *oauthSessionStore) deletePan115QR(sid string) {
	o.mu.Lock()
	entry, ok := o.pan115QR[sid]
	delete(o.pan115QR, sid)
	o.mu.Unlock()
	if ok {
		closePan115QRSession(entry)
	}
}

// NewCloud189Opener returns a provider.Cloud189Opener backed by the pure-Go Tianyi Cloud 189PC client.
func NewCloud189Opener() provider.Cloud189Opener {
	return func(_ context.Context, opts provider.Cloud189Options) (provider.Backend, error) {
		if opts.HTTPClient == nil {
			httpClient, err := provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
			if err != nil {
				return nil, err
			}
			opts.HTTPClient = httpClient
		}
		return cloud189.NewClient(opts)
	}
}

// NewCloud139Opener returns a provider.Cloud139Opener backed by the pure-Go China Mobile Cloud Drive client.
func NewCloud139Opener() provider.Cloud139Opener {
	return func(_ context.Context, opts provider.Cloud139Options) (provider.Backend, error) {
		if opts.HTTPClient == nil {
			httpClient, err := provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
			if err != nil {
				return nil, err
			}
			opts.HTTPClient = httpClient
		}
		return cloud139.NewClient(opts)
	}
}

// NewWopanOpener returns the native WoPan client for direct and crypt connections.
func NewWopanOpener() provider.WopanOpener {
	return func(_ context.Context, opts provider.WopanOptions) (provider.Backend, error) {
		return wopan.NewClient(opts)
	}
}

// NewWPSOpener returns the native WPS cloud drive client for direct and crypt connections.
func NewWPSOpener() provider.WPSOpener {
	return func(_ context.Context, opts provider.WPSOptions) (provider.Backend, error) {
		return wps.NewClient(opts)
	}
}

// NewPan115Opener returns the native 115 client for direct and wrapped connections.
func NewPan115Opener() provider.Pan115Opener {
	return func(_ context.Context, opts provider.Pan115Options) (provider.Backend, error) {
		if opts.HTTPClient == nil {
			httpClient, err := provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
			if err != nil {
				return nil, err
			}
			opts.HTTPClient = httpClient
		}
		return pan115.NewClient(opts)
	}
}

// NewAliyunDriveOpener returns a provider.AliyunDriveOpener backed by the pure-Go AliyunDrive Open client.
func NewAliyunDriveOpener() provider.AliyunDriveOpener {
	return func(_ context.Context, opts provider.AliyunDriveOptions) (provider.Backend, error) {
		if opts.HTTPClient == nil {
			httpClient, err := provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
			if err != nil {
				return nil, err
			}
			opts.HTTPClient = httpClient
		}
		return aliyundrive.NewClient(opts)
	}
}

// NewBaiduPanOpener returns a provider.BaiduPanOpener backed by the pure-Go Baidu Netdisk OpenAPI client.
func NewBaiduPanOpener() provider.BaiduPanOpener {
	return func(_ context.Context, opts provider.BaiduPanOptions) (provider.Backend, error) {
		if opts.HTTPClient == nil {
			httpClient, err := provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
			if err != nil {
				return nil, err
			}
			opts.HTTPClient = httpClient
		}
		return baidupan.NewClient(opts)
	}
}

func (s *Server) testCloud189Remote(
	ctx context.Context,
	rem store.Remote,
	proxyURL string,
	updateCredentials func(map[string]string) error,
) (map[string]any, error) {
	insecure := parseAPIBool(rem.Config["insecure_skip_verify"])
	httpClient, err := provider.NewHTTPClient(proxyURL, insecure, 25*time.Second)
	if err != nil {
		return nil, err
	}
	defer httpClient.CloseIdleConnections()

	var onCredUpdate func(map[string]string) error
	if updateCredentials != nil {
		onCredUpdate = func(changes map[string]string) error {
			return updateCredentials(changes)
		}
	}
	opts := provider.Cloud189Options{
		LoginType:          strings.TrimSpace(rem.Config["login_type"]),
		Username:           strings.TrimSpace(rem.Config["username"]),
		Password:           rem.Config["password"],
		ValidateCode:       strings.TrimSpace(rem.Config["validate_code"]),
		SmsCode:            strings.TrimSpace(rem.Config["sms_code"]),
		AccessToken:        strings.TrimSpace(rem.Config["access_token"]),
		RefreshToken:       strings.TrimSpace(rem.Config["refresh_token"]),
		SessionKey:         strings.TrimSpace(rem.Config["session_key"]),
		SessionSecret:      strings.TrimSpace(rem.Config["session_secret"]),
		DeviceID:           strings.TrimSpace(rem.Config["device_id"]),
		ClientSn:           strings.TrimSpace(rem.Config["client_sn"]),
		JgOpenId:           strings.TrimSpace(rem.Config["jg_open_id"]),
		UserFinger:         strings.TrimSpace(rem.Config["user_finger"]),
		Type:               strings.TrimSpace(rem.Config["type"]),
		FamilyID:           strings.TrimSpace(rem.Config["family_id"]),
		RootFolderID:       strings.TrimSpace(rem.Config["root_folder_id"]),
		RapidUpload:        rem.Config["rapid_upload"] == "" || parseAPIBool(rem.Config["rapid_upload"]),
		FamilyTransfer:     parseAPIBool(rem.Config["family_transfer"]),
		UploadConcurrency:  parseAPIPosInt(rem.Config["upload_concurrency"]),
		UserAgent:          strings.TrimSpace(rem.Config["user_agent"]),
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecure,
		RateLimitQPS:       rem.RateLimitQPS,
		Pacer:              s.savedRemotePacer(rem),
		OnCredentialUpdate: onCredUpdate,
		APIBaseURL:         strings.TrimSpace(rem.Config["api_base_url"]),
		AuthBaseURL:        strings.TrimSpace(rem.Config["auth_base_url"]),
		UploadBaseURL:      strings.TrimSpace(rem.Config["upload_base_url"]),
	}
	if s.cloud189VerifyOptionsHook != nil {
		s.cloud189VerifyOptionsHook(&opts)
	}
	client, err := cloud189.NewClient(opts)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	res, err := client.Verify(ctx)
	if err != nil {
		return nil, err
	}
	if len(res.Credentials) > 0 && updateCredentials != nil {
		_ = updateCredentials(res.Credentials)
	}
	return map[string]any{
		"account":        res.Account,
		"login_name":     res.LoginName,
		"type":           res.Type,
		"family_id":      res.FamilyID,
		"root_folder_id": res.RootFolderID,
		"used_bytes":     res.UsedSpace,
		"total_bytes":    res.TotalSpace,
	}, nil
}

func (s *Server) testPan115Remote(
	ctx context.Context,
	rem store.Remote,
	proxyURL string,
	updateCredentials func(map[string]string) error,
) (map[string]any, error) {
	insecure := parseAPIBool(rem.Config["insecure_skip_verify"])
	httpClient, err := provider.NewHTTPClient(proxyURL, insecure, 25*time.Second)
	if err != nil {
		return nil, err
	}
	defer httpClient.CloseIdleConnections()

	var onTokenUpdate func(string, string, time.Time)
	if updateCredentials != nil {
		onTokenUpdate = func(accessTok, refreshTok string, exp time.Time) {
			changes := map[string]string{}
			if accessTok != "" {
				changes["access_token"] = accessTok
			}
			if refreshTok != "" {
				changes["refresh_token"] = refreshTok
			}
			changes["token_expires_at"] = ""
			if !exp.IsZero() {
				changes["token_expires_at"] = exp.UTC().Format(time.RFC3339)
			}
			if len(changes) > 0 {
				_ = updateCredentials(changes)
			}
		}
	}
	opts := provider.Pan115Options{
		LoginMode:          rem.Config["login_mode"],
		Cookie:             rem.Config["cookie"],
		ClientID:           strings.TrimSpace(rem.Config["client_id"]),
		ClientSecret:       strings.TrimSpace(rem.Config["client_secret"]),
		AccessToken:        strings.TrimSpace(rem.Config["access_token"]),
		RefreshToken:       strings.TrimSpace(rem.Config["refresh_token"]),
		TokenExpiresAt:     parseAPIRFC3339(rem.Config["token_expires_at"]),
		RootFolderID:       strings.TrimSpace(rem.Config["root_folder_id"]),
		PageSize:           parseAPIPosInt(rem.Config["page_size"]),
		UploadConcurrency:  parseAPIPosInt(rem.Config["upload_concurrency"]),
		UserAgent:          strings.TrimSpace(rem.Config["user_agent"]),
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecure,
		RateLimitQPS:       rem.RateLimitQPS,
		Pacer:              s.savedRemotePacer(rem),
		OnTokenUpdate:      onTokenUpdate,
		APIBaseURL:         strings.TrimSpace(rem.Config["api_base_url"]),
		PassportBaseURL:    strings.TrimSpace(rem.Config["passport_base_url"]),
		UploadBaseURL:      strings.TrimSpace(rem.Config["upload_base_url"]),
	}
	if s.pan115VerifyOptionsHook != nil {
		s.pan115VerifyOptionsHook(&opts)
	}
	client, err := pan115.NewClient(opts)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	res, err := client.Verify(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"user_id":     res.UserID,
		"nickname":    res.UserName,
		"vip_level":   res.VIPLevel,
		"used_bytes":  res.UsedSpace,
		"total_bytes": res.TotalSpace,
	}, nil
}

func (s *Server) testAliyunDriveRemote(
	ctx context.Context,
	rem store.Remote,
	proxyURL string,
	updateCredentials func(map[string]string) error,
) (map[string]any, error) {
	if err := aliyundrive.ValidateConfig(rem.Config); err != nil {
		return nil, err
	}
	insecure := parseAPIBool(rem.Config["insecure_skip_verify"])
	httpClient, err := provider.NewHTTPClient(proxyURL, insecure, 25*time.Second)
	if err != nil {
		return nil, err
	}
	defer httpClient.CloseIdleConnections()

	var onCredUpdate func(map[string]string)
	if updateCredentials != nil {
		onCredUpdate = func(changes map[string]string) {
			_ = updateCredentials(changes)
		}
	}
	oauthURL := aliyundrive.ResolveOAuthTokenURL(rem.Config["oauth_token_url"], rem.Config["api_url_address"])
	opts := provider.AliyunDriveOptions{
		DriveType:          strings.TrimSpace(rem.Config["drive_type"]),
		DriveID:            strings.TrimSpace(rem.Config["drive_id"]),
		ClientID:           strings.TrimSpace(rem.Config["client_id"]),
		ClientSecret:       strings.TrimSpace(rem.Config["client_secret"]),
		RefreshToken:       strings.TrimSpace(rem.Config["refresh_token"]),
		AccessToken:        strings.TrimSpace(rem.Config["access_token"]),
		TokenExpiresAt:     parseAPIRFC3339(rem.Config["token_expires_at"]),
		OAuthTokenURL:      oauthURL,
		RootFolderID:       strings.TrimSpace(rem.Config["root_folder_id"]),
		RemoveWay:          strings.TrimSpace(rem.Config["remove_way"]),
		RapidUpload:        rem.Config["rapid_upload"] == "" || parseAPIBool(rem.Config["rapid_upload"]),
		InternalUpload:     parseAPIBool(rem.Config["internal_upload"]),
		UploadConcurrency:  parseAPIPosInt(rem.Config["upload_concurrency"]),
		UserAgent:          strings.TrimSpace(rem.Config["user_agent"]),
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecure,
		RateLimitQPS:       rem.RateLimitQPS,
		Pacer:              s.savedRemotePacer(rem),
		OnCredentialUpdate: onCredUpdate,
		APIBaseURL:         strings.TrimSpace(rem.Config["api_base_url"]),
		OAuthBaseURL:       strings.TrimSpace(rem.Config["oauth_base_url"]),
	}
	if s.aliyundriveVerifyOptionsHook != nil {
		s.aliyundriveVerifyOptionsHook(&opts)
	}
	client, err := aliyundrive.NewClient(opts)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	res, err := client.Verify(ctx)
	if err != nil {
		return nil, err
	}
	if len(res.Credentials) > 0 && updateCredentials != nil {
		_ = updateCredentials(res.Credentials)
	}
	return map[string]any{
		"user_id":           res.UserID,
		"nickname":          firstNonEmptyTrimmed(res.NickName, res.UserName),
		"drive_type":        res.DriveType,
		"drive_id":          res.DriveID,
		"resource_drive_id": res.ResourceDriveID,
		"backup_drive_id":   res.BackupDriveID,
	}, nil
}

func (s *Server) testBaiduPanRemote(
	ctx context.Context,
	rem store.Remote,
	proxyURL string,
	updateCredentials func(map[string]string) error,
) (map[string]any, error) {
	insecure := parseAPIBool(rem.Config["insecure_skip_verify"])
	httpClient, err := provider.NewHTTPClient(proxyURL, insecure, 25*time.Second)
	if err != nil {
		return nil, err
	}
	defer httpClient.CloseIdleConnections()

	var session *provider.BaiduPanSession
	if updateCredentials != nil && s.factory != nil && s.factory.HasCredentialPersistence() {
		session = s.factory.BaiduPanSessionFor(provider.RemoteSpec{
			ID:       rem.ID,
			Revision: rem.Revision,
			Driver:   provider.DriverBaiduPan,
			Config:   rem.Config,
		})
	}

	var onTokenUpdate func(string, string, time.Time)
	if updateCredentials != nil && session == nil {
		onTokenUpdate = func(accessTok, refreshTok string, exp time.Time) {
			changes := map[string]string{"token_expires_at": ""}
			if accessTok != "" {
				changes["access_token"] = accessTok
			}
			if refreshTok != "" {
				changes["refresh_token"] = refreshTok
			}
			if !exp.IsZero() {
				changes["token_expires_at"] = exp.UTC().Format(time.RFC3339)
			}
			if len(changes) > 0 {
				_ = updateCredentials(changes)
			}
		}
	}
	oauthURL := firstNonEmptyTrimmed(rem.Config["oauth_token_url"], rem.Config["api_url_address"])
	opts := provider.BaiduPanOptions{
		ClientID:            strings.TrimSpace(rem.Config["client_id"]),
		ClientSecret:        strings.TrimSpace(rem.Config["client_secret"]),
		RefreshToken:        strings.TrimSpace(rem.Config["refresh_token"]),
		AccessToken:         strings.TrimSpace(rem.Config["access_token"]),
		TokenExpiresAt:      parseAPIRFC3339(rem.Config["token_expires_at"]),
		OAuthTokenURL:       oauthURL,
		RootPath:            strings.TrimSpace(rem.Config["root_path"]),
		DownloadAPI:         strings.TrimSpace(rem.Config["download_api"]),
		CustomCrackUA:       strings.TrimSpace(rem.Config["custom_crack_ua"]),
		UploadAPI:           strings.TrimSpace(rem.Config["upload_api"]),
		UseDynamicUploadAPI: rem.Config["use_dynamic_upload_api"] == "" || parseAPIBool(rem.Config["use_dynamic_upload_api"]),
		UploadConcurrency:   parseAPIPosInt(rem.Config["upload_concurrency"]),
		UserAgent:           strings.TrimSpace(rem.Config["user_agent"]),
		HTTPClient:          httpClient,
		ProxyURL:            proxyURL,
		InsecureSkipVerify:  insecure,
		RateLimitQPS:        rem.RateLimitQPS,
		Pacer:               s.baidupanPacer(rem),
		OnTokenUpdate:       onTokenUpdate,
		Session:             session,
		SkipRefresh:         updateCredentials == nil,
		APIBaseURL:          strings.TrimSpace(rem.Config["api_base_url"]),
		OAuthBaseURL:        strings.TrimSpace(rem.Config["oauth_base_url"]),
		UploadBaseURL:       strings.TrimSpace(rem.Config["upload_base_url"]),
	}
	if s.baidupanVerifyOptionsHook != nil {
		s.baidupanVerifyOptionsHook(&opts)
	}
	client, err := baidupan.NewClient(opts)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	res, err := client.Verify(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"uk":         res.UK,
		"nickname":   firstNonEmptyTrimmed(res.NetdiskName, res.BaiduName),
		"baidu_name": res.BaiduName,
		"vip_type":   res.VIPType,
		"root_path":  res.RootPath,
	}, nil
}

func (s *Server) baidupanPacer(rem store.Remote) *provider.AdaptivePacer {
	if s.factory != nil {
		return s.factory.PacerForRemote(provider.RemoteSpec{
			ID:           rem.ID,
			Revision:     rem.Revision,
			Driver:       provider.DriverBaiduPan,
			Config:       rem.Config,
			RateLimitQPS: rem.RateLimitQPS,
		})
	}
	qps := rem.RateLimitQPS
	if qps <= 0 {
		qps = provider.DefaultCapabilities(provider.DriverBaiduPan).DefaultQPS
	}
	return provider.NewAdaptivePacer(qps, 0)
}

func (s *Server) handleCloud189Verify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username      string `json:"username"`
		Password      string `json:"password"`
		ValidateCode  string `json:"validate_code"`
		SmsCode       string `json:"sms_code"`
		AccessToken   string `json:"access_token"`
		RefreshToken  string `json:"refresh_token"`
		SessionKey    string `json:"session_key"`
		SessionSecret string `json:"session_secret"`
		DeviceID      string `json:"device_id"`
		ClientSn      string `json:"client_sn"`
		UserFinger    string `json:"user_finger"`
		Type          string `json:"type"`
		FamilyID      string `json:"family_id"`
		RootFolderID  string `json:"root_folder_id"`
		ProxyURL      string `json:"proxy_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	hasCreds := strings.TrimSpace(req.AccessToken) != "" ||
		strings.TrimSpace(req.RefreshToken) != "" ||
		(strings.TrimSpace(req.SessionKey) != "" && strings.TrimSpace(req.SessionSecret) != "") ||
		(strings.TrimSpace(req.Username) != "" && req.Password != "")
	if !hasCreds {
		writeError(w, http.StatusBadRequest, "MISSING_CREDENTIALS", "请填写天翼云盘账号与密码，或填写 Access Token / Refresh Token")
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 25*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	opts := provider.Cloud189Options{
		Username:      strings.TrimSpace(req.Username),
		Password:      req.Password,
		ValidateCode:  strings.TrimSpace(req.ValidateCode),
		SmsCode:       strings.TrimSpace(req.SmsCode),
		AccessToken:   strings.TrimSpace(req.AccessToken),
		RefreshToken:  strings.TrimSpace(req.RefreshToken),
		SessionKey:    strings.TrimSpace(req.SessionKey),
		SessionSecret: strings.TrimSpace(req.SessionSecret),
		DeviceID:      strings.TrimSpace(req.DeviceID),
		ClientSn:      strings.TrimSpace(req.ClientSn),
		UserFinger:    strings.TrimSpace(req.UserFinger),
		Type:          strings.TrimSpace(req.Type),
		FamilyID:      strings.TrimSpace(req.FamilyID),
		RootFolderID:  strings.TrimSpace(req.RootFolderID),
		HTTPClient:    httpClient,
		ProxyURL:      proxyURL,
	}
	if s.cloud189VerifyOptionsHook != nil {
		s.cloud189VerifyOptionsHook(&opts)
	}
	client, err := cloud189.NewClient(opts)
	if err != nil {
		writeError(w, http.StatusBadRequest, "CLOUD189_INIT_FAILED", err.Error())
		return
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	res, err := client.Verify(ctx)
	if err != nil {
		status := http.StatusBadGateway
		code := "CLOUD189_VERIFY_FAILED"
		if errors.Is(err, provider.ErrAuthExpired) {
			status = http.StatusUnauthorized
			code = "CLOUD189_AUTH_FAILED"
		}
		writeError(w, status, code, err.Error())
		return
	}

	writeData(w, http.StatusOK, map[string]any{
		"valid":          true,
		"account":        res.Account,
		"login_name":     res.LoginName,
		"type":           res.Type,
		"family_id":      res.FamilyID,
		"root_folder_id": res.RootFolderID,
		"total_space":    res.TotalSpace,
		"used_space":     res.UsedSpace,
		"free_space":     res.FreeSpace,
		"credentials":    res.Credentials,
	})
}

// keepPan115Credentials removes credentials for the inactive mode after validation.
func keepPan115Credentials(cfg map[string]string) {
	if strings.EqualFold(strings.TrimSpace(cfg["login_mode"]), provider.Pan115LoginCookie) {
		cfg["login_mode"] = provider.Pan115LoginCookie
		for _, key := range []string{"client_id", "client_secret", "access_token", "refresh_token", "token_expires_at"} {
			delete(cfg, key)
		}
		return
	}
	// A missing mode is the original Open configuration.
	delete(cfg, "login_mode")
	delete(cfg, "cookie")
}

func (s *Server) handlePan115Verify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LoginMode      string `json:"login_mode"`
		Cookie         string `json:"cookie"`
		ClientID       string `json:"client_id"`
		ClientSecret   string `json:"client_secret"`
		AccessToken    string `json:"access_token"`
		RefreshToken   string `json:"refresh_token"`
		TokenExpiresAt string `json:"token_expires_at"`
		RootFolderID   string `json:"root_folder_id"`
		ProxyURL       string `json:"proxy_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.LoginMode))
	if (mode == "" || mode == "open") && strings.TrimSpace(req.AccessToken) == "" && strings.TrimSpace(req.RefreshToken) == "" {
		writeError(w, http.StatusBadRequest, "MISSING_CREDENTIALS", "请先扫码授权或填写 115 开放平台 Access Token / Refresh Token")
		return
	}
	if err := pan115.ValidateConfig(map[string]string{
		"login_mode":       mode,
		"cookie":           req.Cookie,
		"access_token":     strings.TrimSpace(req.AccessToken),
		"refresh_token":    strings.TrimSpace(req.RefreshToken),
		"token_expires_at": strings.TrimSpace(req.TokenExpiresAt),
		"root_folder_id":   strings.TrimSpace(req.RootFolderID),
	}); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PAN115_CONFIG", err.Error())
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 25*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	opts := provider.Pan115Options{
		LoginMode:      mode,
		Cookie:         req.Cookie,
		ClientID:       strings.TrimSpace(req.ClientID),
		ClientSecret:   strings.TrimSpace(req.ClientSecret),
		AccessToken:    strings.TrimSpace(req.AccessToken),
		RefreshToken:   strings.TrimSpace(req.RefreshToken),
		TokenExpiresAt: parseAPIRFC3339(req.TokenExpiresAt),
		RootFolderID:   strings.TrimSpace(req.RootFolderID),
		HTTPClient:     httpClient,
		ProxyURL:       proxyURL,
	}
	if s.pan115VerifyOptionsHook != nil {
		s.pan115VerifyOptionsHook(&opts)
	}
	client, err := pan115.NewClient(opts)
	if err != nil {
		writeError(w, http.StatusBadRequest, "PAN115_INIT_FAILED", err.Error())
		return
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	res, err := client.Verify(ctx)
	if err != nil {
		status := http.StatusBadGateway
		code := "PAN115_VERIFY_FAILED"
		if errors.Is(err, provider.ErrAuthExpired) {
			status = http.StatusUnauthorized
			code = "PAN115_AUTH_FAILED"
		}
		writeError(w, status, code, err.Error())
		return
	}

	resp := map[string]any{
		"valid":        true,
		"user_id":      res.UserID,
		"user_name":    res.UserName,
		"vip_level":    res.VIPLevel,
		"total_space":  res.TotalSpace,
		"used_space":   res.UsedSpace,
		"remain_space": res.RemainSpace,
	}
	if mode != provider.Pan115LoginCookie {
		resp["access_token"] = res.AccessToken
		resp["refresh_token"] = res.RefreshToken
		resp["token_expires_at"] = ""
		if !res.TokenExpiresAt.IsZero() {
			resp["token_expires_at"] = res.TokenExpiresAt.UTC().Format(time.RFC3339)
		}
	}
	writeData(w, http.StatusOK, resp)
}

func (s *Server) handlePan115QRStart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID string `json:"client_id"`
		ProxyURL string `json:"proxy_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	clientID := strings.TrimSpace(req.ClientID)
	if clientID == "" {
		writeError(w, http.StatusBadRequest, "MISSING_CLIENT_ID", "请填写 115 开放平台 AppID (client_id)")
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}

	passportBase := s.pan115PassportBaseURL
	sess, err := pan115.StartDeviceAuth(r.Context(), clientID, httpClient, passportBase)
	if err != nil {
		httpClient.CloseIdleConnections()
		writeError(w, http.StatusBadGateway, "PAN115_QR_START_FAILED", err.Error())
		return
	}

	qrImage, err := quark.EncodeQRCodeSVGDataURL(sess.QRCode)
	if err != nil {
		httpClient.CloseIdleConnections()
		writeError(w, http.StatusInternalServerError, "PAN115_QR_RENDER_FAILED", err.Error())
		return
	}

	sid := ulid.Make().String()
	s.oauthSessions.putPan115QR(sid, pan115QRSessionEntry{
		mu:              &sync.Mutex{},
		Session:         sess,
		HTTPClient:      httpClient,
		PassportBaseURL: passportBase,
		ExpiresAt:       time.Now().Add(pan115QRSessionTTL),
	})

	writeData(w, http.StatusOK, map[string]any{
		"session_id":    sid,
		"qr_code_url":   sess.QRCode,
		"qr_code_image": qrImage,
		"expires_in":    int(pan115QRSessionTTL / time.Second),
	})
}

func (s *Server) handlePan115QRPoll(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.PathValue("sid"))
	s.oauthSessions.mu.Lock()
	entry, ok := s.oauthSessions.pan115QR[sid]
	expired := !ok || time.Now().After(entry.ExpiresAt)
	if ok && expired {
		delete(s.oauthSessions.pan115QR, sid)
	}
	s.oauthSessions.mu.Unlock()

	if expired {
		if ok {
			closePan115QRSession(entry)
		}
		writeData(w, http.StatusOK, map[string]any{
			"status":  "expired",
			"message": "二维码会话已过期，请刷新二维码重新扫码",
		})
		return
	}

	entry.mu.Lock()
	res, err := pan115.PollDeviceAuth(r.Context(), entry.Session, entry.HTTPClient, entry.PassportBaseURL)
	entry.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusBadGateway, "PAN115_QR_POLL_FAILED", err.Error())
		return
	}

	switch res.Status {
	case pan115.DeviceAuthStatusPending:
		writeData(w, http.StatusOK, map[string]any{
			"status":  "waiting",
			"message": "请使用 115 App 扫描二维码",
		})
	case pan115.DeviceAuthStatusScanned:
		writeData(w, http.StatusOK, map[string]any{
			"status":  "scanned",
			"message": "已扫码，请在 115 App 上确认授权",
		})
	case pan115.DeviceAuthStatusExpired, pan115.DeviceAuthStatusCanceled:
		s.oauthSessions.deletePan115QR(sid)
		writeData(w, http.StatusOK, map[string]any{
			"status":  "expired",
			"message": "二维码已过期或已取消，请刷新二维码重新扫码",
		})
	case pan115.DeviceAuthStatusAuthorized:
		s.oauthSessions.deletePan115QR(sid)
		resp := map[string]any{
			"status":        "confirmed",
			"access_token":  res.AccessToken,
			"refresh_token": res.RefreshToken,
			"expires_in":    res.ExpiresIn,
			"message":       "115 开放平台扫码授权成功",
		}
		if !res.ExpiresAt.IsZero() {
			resp["token_expires_at"] = res.ExpiresAt.UTC().Format(time.RFC3339)
		}
		writeData(w, http.StatusOK, resp)
	default:
		writeError(w, http.StatusBadGateway, "PAN115_QR_POLL_FAILED", res.Message)
	}
}

func (s *Server) handlePan115QRCancel(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.PathValue("sid"))
	s.oauthSessions.deletePan115QR(sid)
	writeData(w, http.StatusOK, map[string]any{"cancelled": sid})
}

func (s *Server) handleAliyunDriveVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DriveType     string `json:"drive_type"`
		DriveID       string `json:"drive_id"`
		ClientID      string `json:"client_id"`
		ClientSecret  string `json:"client_secret"`
		RefreshToken  string `json:"refresh_token"`
		AccessToken   string `json:"access_token"`
		APIURLAddress string `json:"api_url_address"`
		OAuthTokenURL string `json:"oauth_token_url"`
		RootFolderID  string `json:"root_folder_id"`
		RemoveWay     string `json:"remove_way"`
		ProxyURL      string `json:"proxy_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if strings.TrimSpace(req.RefreshToken) == "" && strings.TrimSpace(req.AccessToken) == "" {
		writeError(w, http.StatusBadRequest, "MISSING_CREDENTIALS", "请填写阿里云盘 OpenAPI 的 Refresh Token 或 Access Token")
		return
	}
	config := map[string]string{
		"drive_type":      strings.TrimSpace(req.DriveType),
		"client_id":       strings.TrimSpace(req.ClientID),
		"client_secret":   strings.TrimSpace(req.ClientSecret),
		"refresh_token":   strings.TrimSpace(req.RefreshToken),
		"access_token":    strings.TrimSpace(req.AccessToken),
		"oauth_token_url": aliyundrive.ResolveOAuthTokenURL(req.OAuthTokenURL, req.APIURLAddress),
		"root_folder_id":  strings.TrimSpace(req.RootFolderID),
		"remove_way":      strings.TrimSpace(req.RemoveWay),
	}
	if err := aliyundrive.ValidateConfig(config); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ALIYUNDRIVE_CONFIG", err.Error())
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 25*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	opts := provider.AliyunDriveOptions{
		DriveType:     strings.TrimSpace(req.DriveType),
		DriveID:       strings.TrimSpace(req.DriveID),
		ClientID:      strings.TrimSpace(req.ClientID),
		ClientSecret:  strings.TrimSpace(req.ClientSecret),
		RefreshToken:  strings.TrimSpace(req.RefreshToken),
		AccessToken:   strings.TrimSpace(req.AccessToken),
		OAuthTokenURL: aliyundrive.ResolveOAuthTokenURL(req.OAuthTokenURL, req.APIURLAddress),
		RootFolderID:  strings.TrimSpace(req.RootFolderID),
		RemoveWay:     strings.TrimSpace(req.RemoveWay),
		HTTPClient:    httpClient,
		ProxyURL:      proxyURL,
	}
	if s.aliyundriveVerifyOptionsHook != nil {
		s.aliyundriveVerifyOptionsHook(&opts)
	}
	client, err := aliyundrive.NewClient(opts)
	if err != nil {
		writeError(w, http.StatusBadRequest, "ALIYUNDRIVE_INIT_FAILED", err.Error())
		return
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	res, err := client.Verify(ctx)
	if err != nil {
		status := http.StatusBadGateway
		code := "ALIYUNDRIVE_VERIFY_FAILED"
		if errors.Is(err, provider.ErrAuthExpired) {
			status = http.StatusUnauthorized
			code = "ALIYUNDRIVE_AUTH_FAILED"
		}
		writeError(w, status, code, err.Error())
		return
	}

	writeData(w, http.StatusOK, map[string]any{
		"valid":             true,
		"user_id":           res.UserID,
		"user_name":         res.UserName,
		"nick_name":         res.NickName,
		"drive_type":        res.DriveType,
		"drive_id":          res.DriveID,
		"default_drive_id":  res.DefaultDriveID,
		"resource_drive_id": res.ResourceDriveID,
		"backup_drive_id":   res.BackupDriveID,
		"credentials":       res.Credentials,
	})
}

func (s *Server) handleBaiduPanVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID      string  `json:"client_id"`
		ClientSecret  string  `json:"client_secret"`
		RefreshToken  string  `json:"refresh_token"`
		AccessToken   string  `json:"access_token"`
		APIURLAddress string  `json:"api_url_address"`
		OAuthTokenURL string  `json:"oauth_token_url"`
		RateLimitQPS  float64 `json:"rate_limit_qps"`
		RootPath      string  `json:"root_path"`
		DownloadAPI   string  `json:"download_api"`
		ProxyURL      string  `json:"proxy_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if strings.TrimSpace(req.RefreshToken) == "" && strings.TrimSpace(req.AccessToken) == "" {
		writeError(w, http.StatusBadRequest, "MISSING_CREDENTIALS", "请填写百度网盘开放平台的 Refresh Token 或 Access Token")
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 25*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	opts := provider.BaiduPanOptions{
		ClientID:      strings.TrimSpace(req.ClientID),
		ClientSecret:  strings.TrimSpace(req.ClientSecret),
		RefreshToken:  strings.TrimSpace(req.RefreshToken),
		AccessToken:   strings.TrimSpace(req.AccessToken),
		OAuthTokenURL: firstNonEmptyTrimmed(req.OAuthTokenURL, req.APIURLAddress),
		RootPath:      strings.TrimSpace(req.RootPath),
		DownloadAPI:   strings.TrimSpace(req.DownloadAPI),
		HTTPClient:    httpClient,
		ProxyURL:      proxyURL,
		RateLimitQPS:  req.RateLimitQPS,
	}
	if opts.RateLimitQPS <= 0 {
		opts.RateLimitQPS = provider.DefaultCapabilities(provider.DriverBaiduPan).DefaultQPS
	}
	opts.Pacer = provider.NewAdaptivePacer(opts.RateLimitQPS, 0)
	if s.baidupanVerifyOptionsHook != nil {
		s.baidupanVerifyOptionsHook(&opts)
	}
	client, err := baidupan.NewClient(opts)
	if err != nil {
		writeError(w, http.StatusBadRequest, "BAIDUPAN_INIT_FAILED", err.Error())
		return
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	res, err := client.Verify(ctx)
	if err != nil {
		status := http.StatusBadGateway
		code := "BAIDUPAN_VERIFY_FAILED"
		if errors.Is(err, provider.ErrAuthExpired) {
			status = http.StatusUnauthorized
			code = "BAIDUPAN_AUTH_FAILED"
		}
		writeError(w, status, code, err.Error())
		return
	}

	resp := map[string]any{
		"valid":         true,
		"uk":            res.UK,
		"baidu_name":    res.BaiduName,
		"netdisk_name":  res.NetdiskName,
		"vip_type":      res.VIPType,
		"root_path":     res.RootPath,
		"access_token":  res.AccessToken,
		"refresh_token": res.RefreshToken,
	}
	if !res.ExpiresAt.IsZero() {
		resp["token_expires_at"] = res.ExpiresAt.UTC().Format(time.RFC3339)
	}
	writeData(w, http.StatusOK, resp)
}

func (s *Server) testCloud139Remote(
	ctx context.Context,
	rem store.Remote,
	proxyURL string,
	updateCredentials func(map[string]string) error,
) (map[string]any, error) {
	insecure := parseAPIBool(rem.Config["insecure_skip_verify"])
	httpClient, err := provider.NewHTTPClient(proxyURL, insecure, 25*time.Second)
	if err != nil {
		return nil, err
	}
	defer httpClient.CloseIdleConnections()

	var onAuthUpdate func(string, time.Time)
	var onAuthUpdateErr func(string, time.Time) error
	if updateCredentials != nil {
		onAuthUpdate = func(newAuth string, exp time.Time) {
			changes := map[string]string{}
			if newAuth != "" {
				changes["authorization"] = newAuth
			}
			if !exp.IsZero() {
				changes["token_expires_at"] = exp.UTC().Format(time.RFC3339)
			} else {
				changes["token_expires_at"] = ""
			}
			if len(changes) > 0 {
				_ = updateCredentials(changes)
			}
		}
		onAuthUpdateErr = func(newAuth string, exp time.Time) error {
			changes := map[string]string{}
			if newAuth != "" {
				changes["authorization"] = newAuth
			}
			if !exp.IsZero() {
				changes["token_expires_at"] = exp.UTC().Format(time.RFC3339)
			} else {
				changes["token_expires_at"] = ""
			}
			if len(changes) == 0 {
				return nil
			}
			return updateCredentials(changes)
		}
	}

	auth := firstNonEmptyTrimmed(rem.Config["authorization"], rem.Config["access_token"])
	opts := provider.Cloud139Options{
		Authorization:              auth,
		TokenExpiresAt:             parseAPIRFC3339(rem.Config["token_expires_at"]),
		RootFolderID:               strings.TrimSpace(rem.Config["root_folder_id"]),
		ClientType:                 strings.TrimSpace(rem.Config["client_type"]),
		RemoveWay:                  strings.TrimSpace(rem.Config["remove_way"]),
		UploadConcurrency:          parseAPIPosInt(rem.Config["upload_concurrency"]),
		UserAgent:                  strings.TrimSpace(rem.Config["user_agent"]),
		HTTPClient:                 httpClient,
		ProxyURL:                   proxyURL,
		InsecureSkipVerify:         insecure,
		RateLimitQPS:               rem.RateLimitQPS,
		Pacer:                      s.savedRemotePacer(rem),
		OnAuthorizationUpdate:      onAuthUpdate,
		OnAuthorizationUpdateError: onAuthUpdateErr,
		RouteBaseURL:               strings.TrimSpace(rem.Config["route_base_url"]),
		PersonalBaseURL:            strings.TrimSpace(rem.Config["personal_base_url"]),
		RefreshURL:                 strings.TrimSpace(rem.Config["refresh_url"]),
		WebOrigin:                  strings.TrimSpace(rem.Config["web_origin"]),
	}
	if s.cloud139VerifyOptionsHook != nil {
		s.cloud139VerifyOptionsHook(&opts)
	}
	client, err := cloud139.NewClient(opts)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	res, err := client.Verify(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"account":        res.Account,
		"nickname":       res.Account,
		"root_folder_id": res.RootFolderID,
		"used_bytes":     res.UsedSpace,
		"total_bytes":    res.TotalSpace,
	}
	if !res.ExpiresAt.IsZero() {
		out["token_expires_at"] = res.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return out, nil
}

func (s *Server) handleCloud139Verify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Authorization string `json:"authorization"`
		RootFolderID  string `json:"root_folder_id"`
		ClientType    string `json:"client_type"`
		RemoveWay     string `json:"remove_way"`
		ProxyURL      string `json:"proxy_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if strings.TrimSpace(req.Authorization) == "" {
		writeError(w, http.StatusBadRequest, "MISSING_CREDENTIALS", "请先扫码登录或填写移动云盘 Authorization 令牌")
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 25*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	opts := provider.Cloud139Options{
		Authorization: strings.TrimSpace(req.Authorization),
		RootFolderID:  strings.TrimSpace(req.RootFolderID),
		ClientType:    strings.TrimSpace(req.ClientType),
		RemoveWay:     strings.TrimSpace(req.RemoveWay),
		HTTPClient:    httpClient,
		ProxyURL:      proxyURL,
	}
	if s.cloud139VerifyOptionsHook != nil {
		s.cloud139VerifyOptionsHook(&opts)
	}
	client, err := cloud139.NewClient(opts)
	if err != nil {
		writeError(w, http.StatusBadRequest, "CLOUD139_INIT_FAILED", err.Error())
		return
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	res, err := client.Verify(ctx)
	if err != nil {
		status := http.StatusBadGateway
		code := "CLOUD139_VERIFY_FAILED"
		if errors.Is(err, provider.ErrAuthExpired) {
			status = http.StatusUnauthorized
			code = "CLOUD139_AUTH_FAILED"
		}
		writeError(w, status, code, err.Error())
		return
	}

	resp := map[string]any{
		"valid":          true,
		"account":        res.Account,
		"personal_host":  res.PersonalHost,
		"root_folder_id": res.RootFolderID,
		"total_space":    res.TotalSpace,
		"used_space":     res.UsedSpace,
		"free_space":     res.FreeSpace,
		"authorization":  res.Authorization,
	}
	if !res.ExpiresAt.IsZero() {
		resp["token_expires_at"] = res.ExpiresAt.UTC().Format(time.RFC3339)
	}
	writeData(w, http.StatusOK, resp)
}

func (s *Server) handleCloud139QRStart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProxyURL string `json:"proxy_url"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}

	qrOpts := cloud139.QROptions{}
	if s.cloud139QROptionsHook != nil {
		s.cloud139QROptionsHook(&qrOpts)
	}

	sess, err := cloud139.StartQRLogin(r.Context(), httpClient, qrOpts)
	if err != nil {
		httpClient.CloseIdleConnections()
		writeError(w, http.StatusBadGateway, "CLOUD139_QR_START_FAILED", err.Error())
		return
	}

	qrImage, err := quark.EncodeQRCodeSVGDataURL(sess.QRCodeURL)
	if err != nil {
		httpClient.CloseIdleConnections()
		writeError(w, http.StatusInternalServerError, "CLOUD139_QR_RENDER_FAILED", err.Error())
		return
	}

	sid := ulid.Make().String()
	s.oauthSessions.putCloud139QR(sid, cloud139QRSessionEntry{
		mu:         &sync.Mutex{},
		Session:    sess,
		HTTPClient: httpClient,
		Options:    qrOpts,
		ExpiresAt:  time.Now().Add(cloud139QRSessionTTL),
	})

	writeData(w, http.StatusOK, map[string]any{
		"session_id":    sid,
		"qr_code_url":   sess.QRCodeURL,
		"qr_code_image": qrImage,
		"expires_in":    int(cloud139QRSessionTTL / time.Second),
	})
}

func (s *Server) handleCloud139QRPoll(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.PathValue("sid"))
	s.oauthSessions.mu.Lock()
	entry, ok := s.oauthSessions.cloud139QR[sid]
	expired := !ok || time.Now().After(entry.ExpiresAt)
	if ok && expired {
		delete(s.oauthSessions.cloud139QR, sid)
	}
	s.oauthSessions.mu.Unlock()

	if expired {
		if ok {
			closeCloud139QRSession(entry)
		}
		writeData(w, http.StatusOK, map[string]any{
			"status":  "expired",
			"message": "二维码会话已过期，请刷新二维码重新扫码",
		})
		return
	}

	entry.mu.Lock()
	res, err := cloud139.PollQRLogin(r.Context(), entry.Session, entry.HTTPClient, entry.Options)
	entry.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusBadGateway, "CLOUD139_QR_POLL_FAILED", err.Error())
		return
	}

	switch res.Status {
	case cloud139.QRStatusWaiting:
		writeData(w, http.StatusOK, map[string]any{
			"status":  "waiting",
			"message": res.Message,
		})
	case cloud139.QRStatusScanned:
		writeData(w, http.StatusOK, map[string]any{
			"status":  "scanned",
			"message": res.Message,
		})
	case cloud139.QRStatusExpired, cloud139.QRStatusCanceled:
		s.oauthSessions.deleteCloud139QR(sid)
		writeData(w, http.StatusOK, map[string]any{
			"status":  "expired",
			"message": res.Message,
		})
	case cloud139.QRStatusConfirmed:
		s.oauthSessions.deleteCloud139QR(sid)
		resp := map[string]any{
			"status":        "confirmed",
			"account":       res.Account,
			"authorization": res.Authorization,
			"message":       "中国移动云盘扫码登录成功",
		}
		if !res.ExpiresAt.IsZero() {
			resp["token_expires_at"] = res.ExpiresAt.UTC().Format(time.RFC3339)
		}
		writeData(w, http.StatusOK, resp)
	default:
		s.oauthSessions.deleteCloud139QR(sid)
		writeData(w, http.StatusOK, map[string]any{
			"status":  "error",
			"message": res.Message,
		})
	}
}

func (s *Server) handleCloud139QRCancel(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.PathValue("sid"))
	s.oauthSessions.deleteCloud139QR(sid)
	writeData(w, http.StatusOK, map[string]any{"cancelled": sid})
}

func (s *Server) handleWPSVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Cookie    string `json:"cookie"`
		Mode      string `json:"mode"`
		UserAgent string `json:"user_agent"`
		ProxyURL  string `json:"proxy_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	cookie := provider.NormalizeWPSCookie(req.Cookie)
	if cookie == "" {
		writeError(w, http.StatusBadRequest, "MISSING_CREDENTIALS", "请先粘贴 WPS 浏览器 Cookie（至少包含 wps_sid）")
		return
	}
	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 25*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	opts := provider.WPSOptions{
		Cookie:       cookie,
		Mode:         strings.TrimSpace(req.Mode),
		UserAgent:    req.UserAgent,
		HTTPClient:   httpClient,
		ProxyURL:     proxyURL,
		RateLimitQPS: provider.DefaultCapabilities(provider.DriverWPS).DefaultQPS,
	}
	if s.wpsVerifyOptionsHook != nil {
		s.wpsVerifyOptionsHook(&opts)
	}
	client, err := wps.NewClient(opts)
	if err != nil {
		status := http.StatusBadRequest
		code := "WPS_INIT_FAILED"
		if errors.Is(err, provider.ErrAuthExpired) {
			status = http.StatusUnauthorized
			code = "WPS_AUTH_FAILED"
		}
		writeError(w, status, code, err.Error())
		return
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	res, err := client.Verify(ctx)
	if err != nil {
		status := http.StatusBadGateway
		code := "WPS_VERIFY_FAILED"
		if errors.Is(err, provider.ErrAuthExpired) {
			status = http.StatusUnauthorized
			code = "WPS_AUTH_FAILED"
		}
		writeError(w, status, code, err.Error())
		return
	}
	groups := make([]map[string]any, 0, len(res.Groups))
	for _, group := range res.Groups {
		groups = append(groups, map[string]any{
			"id":   strconv.FormatInt(group.ID, 10),
			"name": group.Name,
		})
	}
	writeData(w, http.StatusOK, map[string]any{
		"valid":              true,
		"mode":               res.Mode,
		"personal":           res.Personal,
		"company_id":         res.CompanyID,
		"user_id":            res.UserID,
		"is_company_account": res.IsCompanyAccount,
		"is_plus":            res.IsPlus,
		"groups":             groups,
	})
}
