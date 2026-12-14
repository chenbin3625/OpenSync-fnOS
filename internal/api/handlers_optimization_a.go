package api

import (
	"encoding/json"
	"net/http"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/filecategory"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type taskFilterOptions struct {
	IgnoreRules        []string `json:"ignore_rules"`
	ExcludedCategories []string `json:"excluded_categories"`
	MinFileSizeBytes   int64    `json:"min_file_size_bytes"`
	MaxFileSizeBytes   int64    `json:"max_file_size_bytes"`
	NormalizeNFC       bool     `json:"normalize_nfc"`
}

func (s *Server) resolveTaskFilter(w http.ResponseWriter, r *http.Request, options taskFilterOptions) (engine.FileSizeFilter, []string, bool) {
	sizes := engine.FileSizeFilter{MinBytes: max(0, options.MinFileSizeBytes), MaxBytes: max(0, options.MaxFileSizeBytes)}
	if sizes.MaxBytes > 0 {
		sizes.MinBytes = min(sizes.MinBytes, sizes.MaxBytes)
	}
	categories, err := filecategory.NormalizeCategories(options.ExcludedCategories)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_EXCLUDED_CATEGORIES", err.Error())
		return sizes, nil, false
	}
	if len(categories) == 0 {
		return sizes, nil, true
	}
	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "SETTINGS_READ_FAILED", err.Error())
		return sizes, nil, false
	}
	return sizes, filecategory.IgnoreRules(categories, settings.CategoryExtensions), true
}

func (s *Server) handleTaskFilterPreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		taskFilterOptions
		Path string           `json:"path"`
		Type engine.EntryType `json:"type"`
		Size int64            `json:"size"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if !provider.ValidRelativePath(req.Path) || (req.Type != engine.EntryFile && req.Type != engine.EntryDir) || req.Size < 0 {
		writeError(w, http.StatusBadRequest, "INVALID_FILTER_SAMPLE", "请输入有效的相对路径、类型和非负字节数")
		return
	}
	sizes, categories, ok := s.resolveTaskFilter(w, r, req.taskFilterOptions)
	if !ok {
		return
	}
	writeData(w, http.StatusOK, engine.PreviewTaskFilter(req.Path, req.Type == engine.EntryDir, req.Size, sizes, req.NormalizeNFC, categories, req.IgnoreRules))
}
