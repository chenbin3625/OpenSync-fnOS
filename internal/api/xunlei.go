package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/xunlei"
)

// NewXunleiOpener returns a provider.XunleiOpener backed by the clean-room Xunlei Pan client.
func NewXunleiOpener() provider.XunleiOpener {
	return func(ctx context.Context, opts provider.XunleiOptions) (provider.Backend, error) {
		return xunlei.NewClient(xunlei.Options{
			AccessToken:           opts.AccessToken,
			RefreshToken:          opts.RefreshToken,
			TokenExpiresAt:        opts.TokenExpiresAt,
			ClientID:              opts.ClientID,
			ClientSecret:          opts.ClientSecret,
			ClientVersion:         opts.ClientVersion,
			PackageName:           opts.PackageName,
			DeviceID:              opts.DeviceID,
			UserID:                opts.UserID,
			UserAgent:             opts.UserAgent,
			DownloadUserAgent:     opts.DownloadUserAgent,
			APIBaseURL:            opts.APIBaseURL,
			AuthBaseURL:           opts.AuthBaseURL,
			RootFolderID:          opts.RootFolderID,
			Space:                 opts.Space,
			CaptchaToken:          opts.CaptchaToken,
			CaptchaAlgorithms:     opts.CaptchaAlgorithms,
			CaptchaSign:           opts.CaptchaSign,
			CaptchaTimestamp:      opts.CaptchaTimestamp,
			HTTPClient:            opts.HTTPClient,
			ProxyURL:              opts.ProxyURL,
			InsecureSkipVerify:    opts.InsecureSkipVerify,
			RateLimitQPS:          opts.RateLimitQPS,
			Pacer:                 opts.Pacer,
			UploadConcurrency:     opts.UploadConcurrency,
			UploadChunkSize:       opts.UploadChunkSize,
			UploadMinPartSize:     opts.UploadMinPartSize,
			OnCredentialUpdate:    opts.OnCredentialUpdate,
			SkipCredentialRefresh: opts.SkipCredentialRefresh,
		})
	}
}

func (s *Server) handleXunleiVerify(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req struct {
		AccessToken        string `json:"access_token"`
		RefreshToken       string `json:"refresh_token"`
		TokenExpiresAt     string `json:"token_expires_at"`
		ClientID           string `json:"client_id"`
		ClientSecret       string `json:"client_secret"`
		ClientVersion      string `json:"client_version"`
		PackageName        string `json:"package_name"`
		DeviceID           string `json:"device_id"`
		UserID             string `json:"user_id"`
		UserAgent          string `json:"user_agent"`
		DownloadUserAgent  string `json:"download_user_agent"`
		APIBaseURL         string `json:"api_base_url"`
		AuthBaseURL        string `json:"auth_base_url"`
		RootFolderID       string `json:"root_folder_id"`
		Space              string `json:"space"`
		CaptchaToken       string `json:"captcha_token"`
		CaptchaAlgorithms  string `json:"captcha_algorithms"`
		CaptchaSign        string `json:"captcha_sign"`
		CaptchaTimestamp   string `json:"captcha_timestamp"`
		ProxyURL           string `json:"proxy_url"`
		InsecureSkipVerify bool   `json:"insecure_skip_verify"`
	}
	if err := decodeJSON(w, r, 64<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	expiresAt, err := provider.ParseXunleiTokenExpiry(req.TokenExpiresAt)
	if err != nil {
		writeError(w, http.StatusBadRequest, "XUNLEI_CONFIG_INVALID", err.Error())
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, req.InsecureSkipVerify, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "XUNLEI_CONFIG_INVALID", err.Error())
		return
	}
	var algorithms []string
	for _, item := range strings.Split(req.CaptchaAlgorithms, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			algorithms = append(algorithms, trimmed)
		}
	}
	result := map[string]any{"valid": false}
	client, err := xunlei.NewClient(xunlei.Options{
		AccessToken:        strings.TrimSpace(req.AccessToken),
		RefreshToken:       strings.TrimSpace(req.RefreshToken),
		TokenExpiresAt:     expiresAt,
		ClientID:           strings.TrimSpace(req.ClientID),
		ClientSecret:       req.ClientSecret,
		ClientVersion:      strings.TrimSpace(req.ClientVersion),
		PackageName:        strings.TrimSpace(req.PackageName),
		DeviceID:           strings.TrimSpace(req.DeviceID),
		UserID:             strings.TrimSpace(req.UserID),
		UserAgent:          strings.TrimSpace(req.UserAgent),
		DownloadUserAgent:  strings.TrimSpace(req.DownloadUserAgent),
		APIBaseURL:         strings.TrimSpace(req.APIBaseURL),
		AuthBaseURL:        strings.TrimSpace(req.AuthBaseURL),
		RootFolderID:       strings.TrimSpace(req.RootFolderID),
		Space:              strings.TrimSpace(req.Space),
		CaptchaToken:       strings.TrimSpace(req.CaptchaToken),
		CaptchaAlgorithms:  algorithms,
		CaptchaSign:        strings.TrimSpace(req.CaptchaSign),
		CaptchaTimestamp:   strings.TrimSpace(req.CaptchaTimestamp),
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: req.InsecureSkipVerify,
		OnCredentialUpdate: func(changes map[string]string) error {
			for key, value := range changes {
				result[key] = value
			}
			return nil
		},
	})
	if err != nil {
		httpClient.CloseIdleConnections()
		writeError(w, http.StatusBadRequest, "XUNLEI_CONFIG_INVALID", err.Error())
		return
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := client.TestConnection(ctx); err != nil {
		status, code := http.StatusBadGateway, "XUNLEI_VERIFY_FAILED"
		switch {
		case errors.Is(err, provider.ErrAuthExpired):
			status, code = http.StatusUnauthorized, "XUNLEI_AUTH_EXPIRED"
		case errors.Is(err, provider.ErrRateLimited):
			status, code = http.StatusTooManyRequests, "XUNLEI_RATE_LIMITED"
		case errors.Is(err, xunlei.ErrRootNotFound):
			status, code = http.StatusBadRequest, "XUNLEI_ROOT_NOT_FOUND"
		case errors.Is(err, provider.ErrRecoveryRequired):
			status, code = http.StatusConflict, "XUNLEI_RECOVERY_REQUIRED"
		}
		if result["access_token"] == nil && result["captcha_token"] == nil {
			writeError(w, status, code, err.Error())
			return
		}
		// A later probe can fail after the provider has already rotated the refresh token.
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":  result,
			"error": map[string]string{"code": code, "message": err.Error()},
		})
		return
	}
	result["valid"] = true
	writeNoStoreData(w, http.StatusOK, result)
}
