package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/pikpak"
)

// NewPikPakOpener returns a provider.PikPakOpener backed by the pure-Go PikPak client.
func NewPikPakOpener() provider.PikPakOpener {
	return func(_ context.Context, opts provider.PikPakOptions) (provider.Backend, error) {
		if opts.HTTPClient == nil {
			httpClient, err := provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
			if err != nil {
				return nil, err
			}
			opts.HTTPClient = httpClient
		}
		return pikpak.NewClient(opts)
	}
}

func (s *Server) handlePikPakVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username           string `json:"username"`
		Password           string `json:"password"`
		RefreshToken       string `json:"refresh_token"`
		AccessToken        string `json:"access_token"`
		TokenExpiresAt     string `json:"token_expires_at"`
		DeviceID           string `json:"device_id"`
		CaptchaToken       string `json:"captcha_token"`
		Platform           string `json:"platform"`
		RootFolderID       string `json:"root_folder_id"`
		ProxyURL           string `json:"proxy_url"`
		InsecureSkipVerify bool   `json:"insecure_skip_verify"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	config := map[string]string{
		"username":             strings.TrimSpace(req.Username),
		"password":             req.Password,
		"refresh_token":        strings.TrimSpace(req.RefreshToken),
		"access_token":         strings.TrimSpace(req.AccessToken),
		"token_expires_at":     strings.TrimSpace(req.TokenExpiresAt),
		"device_id":            strings.TrimSpace(req.DeviceID),
		"captcha_token":        strings.TrimSpace(req.CaptchaToken),
		"platform":             strings.TrimSpace(req.Platform),
		"root_folder_id":       strings.TrimSpace(req.RootFolderID),
		"insecure_skip_verify": boolString(req.InsecureSkipVerify),
	}
	if err := provider.ValidatePikPakConfig(config); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PIKPAK_CONFIG", err.Error())
		return
	}

	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, req.InsecureSkipVerify, 25*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer httpClient.CloseIdleConnections()

	opts := provider.PikPakOptions{
		Username:           config["username"],
		Password:           config["password"],
		AccessToken:        config["access_token"],
		RefreshToken:       config["refresh_token"],
		TokenExpiresAt:     parseAPIRFC3339(config["token_expires_at"]),
		DeviceID:           config["device_id"],
		CaptchaToken:       config["captcha_token"],
		Platform:           config["platform"],
		RootFolderID:       config["root_folder_id"],
		HTTPClient:         httpClient,
		ProxyURL:           proxyURL,
		InsecureSkipVerify: req.InsecureSkipVerify,
	}
	if s.pikpakVerifyOptionsHook != nil {
		s.pikpakVerifyOptionsHook(&opts)
	}
	client, err := pikpak.NewClient(opts)
	if err != nil {
		writeError(w, http.StatusBadRequest, "PIKPAK_INIT_FAILED", err.Error())
		return
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	if err := client.TestConnection(ctx); err != nil {
		status := http.StatusBadGateway
		code := "PIKPAK_VERIFY_FAILED"
		switch {
		case errors.Is(err, provider.ErrAuthExpired):
			status, code = http.StatusUnauthorized, "PIKPAK_AUTH_FAILED"
		case errors.Is(err, provider.ErrRateLimited):
			status, code = http.StatusTooManyRequests, "PIKPAK_RATE_LIMITED"
		case errors.Is(err, provider.ErrNotFound):
			status, code = http.StatusNotFound, "PIKPAK_ROOT_NOT_FOUND"
		}
		writeError(w, status, code, err.Error())
		return
	}
	credentials := client.Credentials()
	resp := map[string]any{
		"valid":          true,
		"user_id":        credentials.UserID,
		"access_token":   credentials.AccessToken,
		"refresh_token":  credentials.RefreshToken,
		"device_id":      client.DeviceID(),
		"root_folder_id": config["root_folder_id"],
		"platform":       firstNonEmptyTrimmed(strings.ToLower(config["platform"]), "web"),
	}
	if !credentials.Expiry.IsZero() {
		resp["token_expires_at"] = credentials.Expiry.UTC().Format(time.RFC3339)
	}
	writeData(w, http.StatusOK, resp)
}

func boolString(value bool) string {
	if value {
		return "true"
	}
	return ""
}
