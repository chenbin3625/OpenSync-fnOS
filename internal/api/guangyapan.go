package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/guangyapan"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/quark"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const (
	guangYaPanQRSessionTTL  = 5 * time.Minute
	maxGuangYaPanQRSessions = 16
)

type guangYaPanQRSessionEntry struct {
	mu         *sync.Mutex
	Session    *guangyapan.DeviceAuthSession
	HTTPClient *http.Client
	ExpiresAt  time.Time
}

func closeGuangYaPanQRSession(entry guangYaPanQRSessionEntry) {
	if entry.Session != nil {
		if entry.mu != nil {
			entry.mu.Lock()
			_ = entry.Session.Close()
			entry.mu.Unlock()
		} else {
			_ = entry.Session.Close()
		}
	}
	if entry.HTTPClient != nil {
		entry.HTTPClient.CloseIdleConnections()
	}
}

func (o *oauthSessionStore) putGuangYaPanQR(sid string, entry guangYaPanQRSessionEntry) {
	now := time.Now()
	o.mu.Lock()
	defer o.mu.Unlock()
	o.pruneLocked(now)
	for len(o.guangyapan) >= maxGuangYaPanQRSessions {
		var oldestKey string
		var oldestExp time.Time
		for key, candidate := range o.guangyapan {
			if oldestKey == "" || candidate.ExpiresAt.Before(oldestExp) {
				oldestKey = key
				oldestExp = candidate.ExpiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		closeGuangYaPanQRSession(o.guangyapan[oldestKey])
		delete(o.guangyapan, oldestKey)
	}
	if previous, ok := o.guangyapan[sid]; ok {
		closeGuangYaPanQRSession(previous)
	}
	o.guangyapan[sid] = entry
}

func (o *oauthSessionStore) deleteGuangYaPanQR(sid string) {
	o.mu.Lock()
	entry, ok := o.guangyapan[sid]
	if ok {
		delete(o.guangyapan, sid)
	}
	o.mu.Unlock()
	if ok {
		closeGuangYaPanQRSession(entry)
	}
}

// NewGuangYaPanOpener returns a provider.GuangYaPanOpener backed by the clean-room GuangYaPan client.
func NewGuangYaPanOpener() provider.GuangYaPanOpener {
	return func(_ context.Context, opts provider.GuangYaPanOptions) (provider.Backend, error) {
		return guangyapan.NewClient(guangyapan.Options{
			AccessToken:           opts.AccessToken,
			RefreshToken:          opts.RefreshToken,
			TokenExpiresAt:        opts.TokenExpiresAt,
			ClientID:              opts.ClientID,
			ClientSecret:          opts.ClientSecret,
			DeviceID:              opts.DeviceID,
			DeviceSign:            opts.DeviceSign,
			RootFolderID:          opts.RootFolderID,
			RootPath:              opts.RootPath,
			APIBaseURL:            opts.APIBaseURL,
			AccountBaseURL:        opts.AccountBaseURL,
			UserAgent:             opts.UserAgent,
			HTTPClient:            opts.HTTPClient,
			ProxyURL:              opts.ProxyURL,
			InsecureSkipVerify:    opts.InsecureSkipVerify,
			RateLimitQPS:          opts.RateLimitQPS,
			Pacer:                 opts.Pacer,
			UploadConcurrency:     opts.UploadConcurrency,
			OnCredentialUpdate:    opts.OnCredentialUpdate,
			SkipCredentialRefresh: opts.SkipCredentialRefresh,
		})
	}
}

func guangYaPanAccountResponse(info guangyapan.AccountInfo, used, total int64, refreshed map[string]string) map[string]any {
	if used == 0 && total == 0 {
		used, total = info.UsedBytes, info.TotalBytes
	}
	account := firstNonEmptyTrimmed(info.Name, info.Nickname, info.Sub)
	resp := map[string]any{
		"valid":       true,
		"account":     account,
		"name":        info.Name,
		"nickname":    info.Nickname,
		"sub":         info.Sub,
		"used_bytes":  used,
		"total_bytes": total,
	}
	for _, key := range []string{"access_token", "refresh_token", "token_expires_at"} {
		if value := strings.TrimSpace(refreshed[key]); value != "" {
			resp[key] = value
		}
	}
	return resp
}

func (s *Server) handleGuangYaPanVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccessToken        string `json:"access_token"`
		RefreshToken       string `json:"refresh_token"`
		TokenExpiresAt     string `json:"token_expires_at"`
		ClientID           string `json:"client_id"`
		ClientSecret       string `json:"client_secret"`
		DeviceID           string `json:"device_id"`
		DeviceSign         string `json:"device_sign"`
		RootFolderID       string `json:"root_folder_id"`
		RootPath           string `json:"root_path"`
		APIBaseURL         string `json:"api_base_url"`
		AccountBaseURL     string `json:"account_base_url"`
		UserAgent          string `json:"user_agent"`
		ProxyURL           string `json:"proxy_url"`
		InsecureSkipVerify bool   `json:"insecure_skip_verify"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	var expiresAt time.Time
	if raw := strings.TrimSpace(req.TokenExpiresAt); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			parsed, err = time.Parse(time.RFC3339, raw)
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "GUANGYAPAN_CONFIG_INVALID", "token_expires_at 必须为 RFC3339 时间")
			return
		}
		expiresAt = parsed.UTC()
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, req.InsecureSkipVerify, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "GUANGYAPAN_CONFIG_INVALID", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	var (
		refreshedMu sync.Mutex
		refreshed   = map[string]string{}
	)
	opts := guangyapan.Options{
		AccessToken:        strings.TrimSpace(req.AccessToken),
		RefreshToken:       strings.TrimSpace(req.RefreshToken),
		TokenExpiresAt:     expiresAt,
		ClientID:           strings.TrimSpace(req.ClientID),
		ClientSecret:       req.ClientSecret,
		DeviceID:           strings.TrimSpace(req.DeviceID),
		DeviceSign:         strings.TrimSpace(req.DeviceSign),
		RootFolderID:       strings.TrimSpace(req.RootFolderID),
		RootPath:           strings.TrimSpace(req.RootPath),
		APIBaseURL:         strings.TrimSpace(req.APIBaseURL),
		AccountBaseURL:     strings.TrimSpace(req.AccountBaseURL),
		UserAgent:          strings.TrimSpace(req.UserAgent),
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: req.InsecureSkipVerify,
		RateLimitQPS:       2,
		OnCredentialUpdate: func(changes map[string]string) error {
			refreshedMu.Lock()
			for key, value := range changes {
				refreshed[key] = value
			}
			refreshedMu.Unlock()
			return nil
		},
	}
	if s.guangyapanVerifyOptionsHook != nil {
		s.guangyapanVerifyOptionsHook(&opts)
	}

	client, err := guangyapan.NewClient(opts)
	if err != nil {
		writeError(w, http.StatusBadRequest, "GUANGYAPAN_CONFIG_INVALID", err.Error())
		return
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	info, err := client.AccountInfo(ctx)
	if err != nil {
		switch {
		case errors.Is(err, provider.ErrAuthExpired):
			writeError(w, http.StatusUnauthorized, "GUANGYAPAN_AUTH_EXPIRED", err.Error())
		case errors.Is(err, provider.ErrRateLimited):
			writeError(w, http.StatusTooManyRequests, "GUANGYAPAN_RATE_LIMITED", err.Error())
		default:
			writeError(w, http.StatusBadGateway, "GUANGYAPAN_VERIFY_FAILED", err.Error())
		}
		return
	}
	if err := client.CheckRoot(ctx); err != nil {
		switch {
		case errors.Is(err, provider.ErrAuthExpired):
			writeError(w, http.StatusUnauthorized, "GUANGYAPAN_AUTH_EXPIRED", err.Error())
		case errors.Is(err, provider.ErrNotFound):
			writeError(w, http.StatusBadRequest, "GUANGYAPAN_ROOT_NOT_FOUND", err.Error())
		default:
			writeError(w, http.StatusBadGateway, "GUANGYAPAN_VERIFY_FAILED", err.Error())
		}
		return
	}
	refreshedMu.Lock()
	updated := make(map[string]string, len(refreshed))
	for key, value := range refreshed {
		updated[key] = value
	}
	refreshedMu.Unlock()
	writeData(w, http.StatusOK, guangYaPanAccountResponse(info, 0, 0, updated))
}

func (s *Server) handleGuangYaPanQRStart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientID           string `json:"client_id"`
		ProxyURL           string `json:"proxy_url"`
		InsecureSkipVerify bool   `json:"insecure_skip_verify"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
			return
		}
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, req.InsecureSkipVerify, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}

	cfg := guangyapan.DeviceAuthConfig{
		ClientID:   strings.TrimSpace(req.ClientID),
		HTTPClient: httpClient,
	}
	if s.guangyapanDeviceAuthConfigHook != nil {
		s.guangyapanDeviceAuthConfigHook(&cfg)
	}
	sess, err := guangyapan.StartDeviceAuth(r.Context(), cfg)
	if err != nil {
		httpClient.CloseIdleConnections()
		writeError(w, http.StatusBadGateway, "GUANGYAPAN_QR_START_FAILED", err.Error())
		return
	}

	qrImage, err := quark.EncodeQRCodeSVGDataURL(sess.QRCodeURL())
	if err != nil {
		_ = sess.Close()
		httpClient.CloseIdleConnections()
		writeError(w, http.StatusInternalServerError, "GUANGYAPAN_QR_RENDER_FAILED", err.Error())
		return
	}

	sid := ulid.Make().String()
	s.oauthSessions.putGuangYaPanQR(sid, guangYaPanQRSessionEntry{
		mu:         &sync.Mutex{},
		Session:    sess,
		HTTPClient: httpClient,
		ExpiresAt:  time.Now().Add(guangYaPanQRSessionTTL),
	})

	expiresIn := sess.ExpiresIn()
	if expiresIn <= 0 {
		expiresIn = int(guangYaPanQRSessionTTL / time.Second)
	}
	writeData(w, http.StatusOK, map[string]any{
		"session_id":    sid,
		"qr_code_url":   sess.QRCodeURL(),
		"qr_code_image": qrImage,
		"expires_in":    expiresIn,
	})
}

func (s *Server) handleGuangYaPanQRPoll(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.PathValue("sid"))
	s.oauthSessions.mu.Lock()
	entry, ok := s.oauthSessions.guangyapan[sid]
	expired := !ok || time.Now().After(entry.ExpiresAt)
	if ok && expired {
		delete(s.oauthSessions.guangyapan, sid)
	}
	s.oauthSessions.mu.Unlock()

	if expired {
		if ok {
			closeGuangYaPanQRSession(entry)
		}
		writeData(w, http.StatusOK, map[string]any{
			"status":  string(guangyapan.DeviceAuthExpired),
			"message": "二维码会话已过期，请刷新二维码重新扫码",
		})
		return
	}

	entry.mu.Lock()
	res, err := entry.Session.Poll(r.Context())
	entry.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusBadGateway, "GUANGYAPAN_QR_POLL_FAILED", err.Error())
		return
	}

	switch res.State {
	case guangyapan.DeviceAuthWaiting, guangyapan.DeviceAuthSlowDown:
		message := strings.TrimSpace(res.Message)
		if message == "" {
			message = "请使用光鸭云盘 App 扫描二维码并在手机上确认"
		}
		writeData(w, http.StatusOK, map[string]any{
			"status":  string(guangyapan.DeviceAuthWaiting),
			"message": message,
		})
	case guangyapan.DeviceAuthConfirmed:
		s.oauthSessions.deleteGuangYaPanQR(sid)
		resp := map[string]any{
			"status":        string(guangyapan.DeviceAuthConfirmed),
			"access_token":  res.AccessToken,
			"refresh_token": res.RefreshToken,
			"sub":           res.Sub,
			"message":       "扫码登录成功",
		}
		if res.ExpiresIn > 0 {
			resp["token_expires_at"] = time.Now().Add(time.Duration(res.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
		}
		writeData(w, http.StatusOK, resp)
	case guangyapan.DeviceAuthExpired:
		s.oauthSessions.deleteGuangYaPanQR(sid)
		writeData(w, http.StatusOK, map[string]any{
			"status":  string(guangyapan.DeviceAuthExpired),
			"message": "登录二维码已过期，请刷新二维码重新扫码",
		})
	case guangyapan.DeviceAuthDenied:
		s.oauthSessions.deleteGuangYaPanQR(sid)
		message := strings.TrimSpace(res.Message)
		if message == "" {
			message = "用户已取消或拒绝授权"
		}
		writeData(w, http.StatusOK, map[string]any{
			"status":  string(guangyapan.DeviceAuthDenied),
			"message": message,
		})
	default:
		s.oauthSessions.deleteGuangYaPanQR(sid)
		writeError(w, http.StatusBadGateway, "GUANGYAPAN_QR_POLL_FAILED", fmt.Sprintf("未知扫码状态: %s", res.State))
	}
}

func (s *Server) handleGuangYaPanQRCancel(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.PathValue("sid"))
	s.oauthSessions.deleteGuangYaPanQR(sid)
	writeData(w, http.StatusOK, map[string]string{
		"cancelled": sid,
	})
}

func (s *Server) testGuangYaPanRemote(ctx context.Context, rem store.Remote, proxyURL string, updateCredentials func(map[string]string) error) (map[string]any, error) {
	insecure := parseAPIBool(rem.Config["insecure_skip_verify"])
	httpClient, err := provider.NewHTTPClient(proxyURL, insecure, 20*time.Second)
	if err != nil {
		return nil, err
	}
	defer httpClient.CloseIdleConnections()

	qps := rem.RateLimitQPS
	if qps <= 0 {
		if parsed, parseErr := strconv.ParseFloat(strings.TrimSpace(rem.Config["rate_limit_qps"]), 64); parseErr == nil && parsed > 0 {
			qps = parsed
		}
	}
	if qps <= 0 {
		qps = provider.DefaultCapabilities(provider.DriverGuangYaPan).DefaultQPS
	}

	client, err := guangyapan.NewClient(guangyapan.Options{
		AccessToken:           strings.TrimSpace(rem.Config["access_token"]),
		RefreshToken:          strings.TrimSpace(rem.Config["refresh_token"]),
		TokenExpiresAt:        parseAPIRFC3339(rem.Config["token_expires_at"]),
		ClientID:              strings.TrimSpace(rem.Config["client_id"]),
		ClientSecret:          rem.Config["client_secret"],
		DeviceID:              strings.TrimSpace(rem.Config["device_id"]),
		DeviceSign:            strings.TrimSpace(rem.Config["device_sign"]),
		RootFolderID:          strings.TrimSpace(rem.Config["root_folder_id"]),
		RootPath:              strings.TrimSpace(rem.Config["root_path"]),
		APIBaseURL:            strings.TrimSpace(rem.Config["api_base_url"]),
		AccountBaseURL:        strings.TrimSpace(rem.Config["account_base_url"]),
		UserAgent:             strings.TrimSpace(rem.Config["user_agent"]),
		HTTPClient:            httpClient,
		ProxyURL:              proxyURL,
		InsecureSkipVerify:    insecure,
		RateLimitQPS:          qps,
		Pacer:                 s.savedRemotePacer(rem),
		UploadConcurrency:     parseAPIPosInt(rem.Config["upload_concurrency"]),
		OnCredentialUpdate:    updateCredentials,
		SkipCredentialRefresh: updateCredentials == nil,
	})
	if err != nil {
		return nil, err
	}
	defer client.Close()

	info, err := client.AccountInfo(ctx)
	if err != nil {
		return nil, err
	}
	if err := client.CheckRoot(ctx); err != nil {
		return nil, err
	}
	return guangYaPanAccountResponse(info, 0, 0, nil), nil
}
