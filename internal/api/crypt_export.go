package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// handleExportRemoteCrypt returns the rclone crypt configuration of an
// encrypted connection after the fnOS administrator re-enters their password.
func (s *Server) handleExportRemoteCrypt(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		AdminPassword string `json:"admin_password"`
		Mode          string `json:"mode"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	switch req.Mode {
	case "", provider.CryptExportModeRemote, provider.CryptExportModeLocal:
	default:
		writeError(w, http.StatusBadRequest, "INVALID_MODE", "导出模式只能是 remote 或 local")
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
	if !rem.CryptEnabled || rem.CryptConfig["password"] == "" {
		writeError(w, http.StatusBadRequest, "CRYPT_NOT_ENABLED", "该连接未启用数据加密")
		return
	}
	driver, err := provider.ParseDriverType(rem.Driver)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_DRIVER", err.Error())
		return
	}
	if !s.confirmAdminPassword(w, r, req.AdminPassword) {
		slog.Warn("crypt config export rejected", "remote_id", rem.ID, "username", s.requestUsername(r))
		return
	}

	tasks, err := s.store.ListTasks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASK_READ_FAILED", err.Error())
		return
	}
	var exportTasks []provider.CryptExportTask
	for _, t := range tasks {
		if t.RemoteID != rem.ID {
			continue
		}
		exportTasks = append(exportTasks, provider.CryptExportTask{
			LocalPath:          t.LocalPath,
			RemotePath:         t.RemotePath,
			CompressionEnabled: t.CompressionEnabled,
			CompressionMode:    t.CompressionMode,
			CompressionLevel:   t.CompressionLevel,
		})
	}
	export, err := provider.BuildCryptExport(provider.CryptExportRequest{
		RemoteID:    rem.ID,
		RemoteName:  rem.Name,
		Driver:      driver,
		Config:      rem.Config,
		CryptConfig: rem.CryptConfig,
		Tasks:       exportTasks,
		Mode:        req.Mode,
		GeneratedAt: time.Now(),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "CRYPT_EXPORT_FAILED", err.Error())
		return
	}
	slog.Info("crypt config exported", "remote_id", rem.ID, "mode", export.Mode, "username", s.requestUsername(r))
	w.Header().Set("Cache-Control", "no-store")
	writeData(w, http.StatusOK, export)
}
