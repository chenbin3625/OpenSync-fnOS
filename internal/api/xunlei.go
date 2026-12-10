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
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	var expiresAt time.Time
	if raw := strings.TrimSpace(req.TokenExpiresAt); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			parsed, err = time.Parse(time.RFC3339Nano, raw)
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "XUNLEI_CONFIG_INVALID", "token_expires_at 必须为 RFC3339 时间")
			return
		}
		expiresAt = parsed.UTC()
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
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "XUNLEI_CONFIG_INVALID", err.Error())
		return
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := client.TestConnection(ctx); err != nil {
		switch {
		case errors.Is(err, provider.ErrAuthExpired):
			writeError(w, http.StatusUnauthorized, "XUNLEI_AUTH_EXPIRED", err.Error())
		case errors.Is(err, provider.ErrRateLimited):
			writeError(w, http.StatusTooManyRequests, "XUNLEI_RATE_LIMITED", err.Error())
		case errors.Is(err, provider.ErrRecoveryRequired):
			writeError(w, http.StatusConflict, "XUNLEI_RECOVERY_REQUIRED", err.Error())
		default:
			writeError(w, http.StatusBadGateway, "XUNLEI_VERIFY_FAILED", err.Error())
		}
		return
	}
	writeData(w, http.StatusOK, map[string]any{"valid": true})
}
