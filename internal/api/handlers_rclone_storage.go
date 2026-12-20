package api

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type rcloneStorageVerifyRequest struct {
	Config   map[string]string `json:"config"`
	ProxyURL string            `json:"proxy_url"`
}

// openTransientRcloneBackend validates an unsaved configuration without
// writing a remote section into the application database.
func (s *Server) openTransientRcloneBackend(
	ctx context.Context,
	driver provider.DriverType,
	config map[string]string,
	proxyOverride string,
) (provider.Backend, map[string]string, error) {
	resolvedProxy := s.resolveProxy(ctx, proxyOverride)
	captured := map[string]string{}
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, func(_ string, _ int64, _, changes map[string]string) error {
		maps.Copy(captured, changes)
		return nil
	})
	backend, err := factory.Open(ctx, provider.RemoteSpec{
		ID:               "verify-" + ulid.Make().String(),
		Driver:           driver,
		Config:           config,
		ProxyURL:         proxyOverride,
		ResolvedProxyURL: &resolvedProxy,
		RemoteRoot:       "",
	})
	if err != nil {
		return nil, captured, err
	}
	return backend, captured, nil
}

func writeRcloneStorageVerifyError(w http.ResponseWriter, driver provider.DriverType, err error) {
	prefix := strings.ToUpper(string(driver))
	switch {
	case errors.Is(err, provider.ErrAuthExpired):
		writeError(w, http.StatusUnauthorized, prefix+"_AUTH_EXPIRED", err.Error())
	case errors.Is(err, provider.ErrPermissionDenied):
		writeError(w, http.StatusForbidden, prefix+"_PERMISSION_DENIED", err.Error())
	case errors.Is(err, provider.ErrQuotaExceeded):
		writeError(w, http.StatusInsufficientStorage, prefix+"_QUOTA_EXCEEDED", err.Error())
	case errors.Is(err, provider.ErrNotFound):
		writeError(w, http.StatusNotFound, prefix+"_NOT_FOUND", err.Error())
	case errors.Is(err, provider.ErrRateLimited):
		writeError(w, http.StatusTooManyRequests, prefix+"_RATE_LIMITED", err.Error())
	case errors.Is(err, provider.ErrInvalidBoxConfig),
		errors.Is(err, provider.ErrInvalidAzureBlobConfig),
		errors.Is(err, provider.ErrInvalidSeafileConfig):
		writeError(w, http.StatusBadRequest, "INVALID_"+prefix+"_CONFIG", err.Error())
	default:
		writeError(w, http.StatusBadGateway, prefix+"_VERIFY_FAILED", err.Error())
	}
}

func writeNoStoreData(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Cache-Control", "no-store")
	writeData(w, status, data)
}

func (s *Server) handleBoxVerify(w http.ResponseWriter, r *http.Request) {
	var req rcloneStorageVerifyRequest
	if err := decodeJSON(w, r, maxDefaultJSONBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	normalized, err := provider.NormalizeBoxConfig(req.Config)
	if err != nil {
		writeRcloneStorageVerifyError(w, provider.DriverBox, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	backend, captured, err := s.openTransientRcloneBackend(ctx, provider.DriverBox, normalized, req.ProxyURL)
	if err != nil {
		writeRcloneStorageVerifyError(w, provider.DriverBox, err)
		return
	}
	defer backend.Close()
	if err := backend.TestConnection(ctx); err != nil {
		writeRcloneStorageVerifyError(w, provider.DriverBox, err)
		return
	}
	data := map[string]any{
		"valid":          true,
		"auth_mode":      provider.BoxAuthModeForConfig(normalized),
		"root_folder_id": normalized["root_folder_id"],
	}
	if token := strings.TrimSpace(captured["token"]); token != "" {
		data["token"] = token
	}
	writeNoStoreData(w, http.StatusOK, data)
}

func (s *Server) handleAzureBlobVerify(w http.ResponseWriter, r *http.Request) {
	var req rcloneStorageVerifyRequest
	if err := decodeJSON(w, r, maxDefaultJSONBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	normalized, err := provider.NormalizeAzureBlobConfig(req.Config)
	if err != nil {
		writeRcloneStorageVerifyError(w, provider.DriverAzureBlob, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	backend, _, err := s.openTransientRcloneBackend(ctx, provider.DriverAzureBlob, normalized, req.ProxyURL)
	if err != nil {
		writeRcloneStorageVerifyError(w, provider.DriverAzureBlob, err)
		return
	}
	defer backend.Close()
	if err := backend.TestConnection(ctx); err != nil {
		writeRcloneStorageVerifyError(w, provider.DriverAzureBlob, err)
		return
	}
	writeNoStoreData(w, http.StatusOK, map[string]any{
		"valid":     true,
		"container": normalized["container"],
		"endpoint":  normalized["endpoint"],
	})
}

func (s *Server) handleSeafileVerify(w http.ResponseWriter, r *http.Request) {
	var req rcloneStorageVerifyRequest
	if err := decodeJSON(w, r, maxDefaultJSONBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	normalized, err := provider.NormalizeSeafileConfig(req.Config)
	if err != nil {
		writeRcloneStorageVerifyError(w, provider.DriverSeafile, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	backend, _, err := s.openTransientRcloneBackend(ctx, provider.DriverSeafile, normalized, req.ProxyURL)
	if err != nil {
		writeRcloneStorageVerifyError(w, provider.DriverSeafile, err)
		return
	}
	defer backend.Close()
	if err := backend.TestConnection(ctx); err != nil {
		writeRcloneStorageVerifyError(w, provider.DriverSeafile, err)
		return
	}
	writeNoStoreData(w, http.StatusOK, map[string]any{
		"valid":   true,
		"url":     normalized["url"],
		"library": normalized["library"],
	})
}

func (s *Server) handleSeafileAuthToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL                string `json:"url"`
		User               string `json:"user"`
		Pass               string `json:"pass"`
		OTP                string `json:"otp"`
		ProxyURL           string `json:"proxy_url"`
		InsecureSkipVerify bool   `json:"insecure_skip_verify"`
	}
	if err := decodeJSON(w, r, maxDefaultJSONBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	url, err := provider.NormalizeSeafileURL(req.URL)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_SEAFILE_CONFIG", err.Error())
		return
	}
	if strings.TrimSpace(req.User) == "" || req.Pass == "" {
		writeError(w, http.StatusBadRequest, "INVALID_SEAFILE_CONFIG", "请填写 Seafile 用户名和密码")
		return
	}
	proxyURL := s.resolveProxy(r.Context(), req.ProxyURL)
	client, err := provider.NewHTTPClient(proxyURL, req.InsecureSkipVerify, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", err.Error())
		return
	}
	defer client.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	token, err := provider.ExchangeSeafileAuthToken(ctx, client, url, req.User, req.Pass, req.OTP)
	if err != nil {
		if provider.SeafileRequires2FA(err) {
			writeNoStoreData(w, http.StatusOK, map[string]any{
				"valid":        false,
				"requires_2fa": true,
				"message":      err.Error(),
			})
			return
		}
		switch {
		case errors.Is(err, provider.ErrInvalidSeafileConfig):
			writeError(w, http.StatusBadRequest, "INVALID_SEAFILE_CONFIG", err.Error())
		case errors.Is(err, provider.ErrRateLimited):
			writeError(w, http.StatusTooManyRequests, "SEAFILE_RATE_LIMITED", err.Error())
		case errors.Is(err, provider.ErrAuthExpired):
			writeError(w, http.StatusUnauthorized, "SEAFILE_AUTH_FAILED", err.Error())
		default:
			var authErr *provider.SeafileAuthError
			if errors.As(err, &authErr) {
				writeError(w, http.StatusUnauthorized, "SEAFILE_AUTH_FAILED", authErr.Error())
				return
			}
			writeError(w, http.StatusBadGateway, "SEAFILE_AUTH_FAILED", err.Error())
		}
		return
	}
	writeNoStoreData(w, http.StatusOK, map[string]any{
		"valid":        true,
		"requires_2fa": false,
		"auth_token":   token,
		"url":          url,
	})
}
