package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	defaultGitHubAPIBaseURL  = "https://api.github.com"
	updateCheckCacheTTL      = 15 * time.Minute
	updateCheckErrorCacheTTL = 5 * time.Minute
	updateCheckInitialDelay  = 15 * time.Second
	updateCheckLoopInterval  = updateCheckCacheTTL
	maxGitHubReleaseBodySize = 2 * 1024 * 1024 // 2 MiB
)

// ReleaseAsset describes a downloadable file attached to a GitHub release.
type ReleaseAsset struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	DownloadURL string `json:"download_url"`
	ContentType string `json:"content_type,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

// UpdateCheckResult is returned by GET /api/v1/system/update.
type UpdateCheckResult struct {
	CurrentVersion   string         `json:"current_version"`
	LatestVersion    string         `json:"latest_version,omitempty"`
	TagName          string         `json:"tag_name,omitempty"`
	ReleaseName      string         `json:"release_name,omitempty"`
	ReleaseNotes     string         `json:"release_notes,omitempty"`
	ReleaseURL       string         `json:"release_url,omitempty"`
	PublishedAt      string         `json:"published_at,omitempty"`
	HasUpdate        bool           `json:"has_update"`
	CheckedAt        int64          `json:"checked_at,omitempty"`
	OS               string         `json:"os"`
	Arch             string         `json:"arch"`
	Repo             string         `json:"repo"`
	RecommendedAsset *ReleaseAsset  `json:"recommended_asset,omitempty"`
	Assets           []ReleaseAsset `json:"assets,omitempty"`
	Error            string         `json:"error,omitempty"`
}

type githubReleaseResponse struct {
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	Body        string `json:"body"`
	HTMLURL     string `json:"html_url"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
	PublishedAt string `json:"published_at"`
	Assets      []struct {
		Name               string `json:"name"`
		Size               int64  `json:"size"`
		BrowserDownloadURL string `json:"browser_download_url"`
		ContentType        string `json:"content_type"`
	} `json:"assets"`
}

// UpdateChecker caches and deduplicates GitHub Release update checks.
type UpdateChecker struct {
	mu           sync.Mutex
	cached       *UpdateCheckResult
	cachedETag   string
	cachedURL    string
	cachedAt     time.Time
	cachedHasErr bool
	inFlight     chan struct{}
}

func newUpdateChecker() *UpdateChecker {
	return &UpdateChecker{}
}

type parsedVersion struct {
	major      int
	minor      int
	patch      int
	revision   int
	prerelease string
	valid      bool
}

func parseVersion(raw string) parsedVersion {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	if s == "" {
		return parsedVersion{}
	}
	// Strip build metadata (+...) if present.
	if plusIdx := strings.IndexByte(s, '+'); plusIdx >= 0 {
		s = s[:plusIdx]
	}

	core := s
	suffix := ""
	if dashIdx := strings.IndexByte(s, '-'); dashIdx >= 0 {
		core = s[:dashIdx]
		suffix = strings.TrimSpace(s[dashIdx+1:])
	}

	parts := strings.Split(core, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return parsedVersion{}
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil || major < 0 {
		return parsedVersion{}
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil || minor < 0 {
		return parsedVersion{}
	}
	patch := 0
	if len(parts) == 3 {
		patch, err = strconv.Atoi(parts[2])
		if err != nil || patch < 0 {
			return parsedVersion{}
		}
	}

	pv := parsedVersion{
		major: major,
		minor: minor,
		patch: patch,
		valid: true,
	}
	if suffix != "" {
		if rev, err := strconv.Atoi(suffix); err == nil && rev >= 0 {
			// fnOS revision tag such as v0.8.2-1
			pv.revision = rev
		} else {
			pv.prerelease = strings.ToLower(suffix)
		}
	}
	return pv
}

// CompareVersions compares two version strings.
// It returns -1 if current < latest, 0 if equal (or invalid), and 1 if current > latest.
func CompareVersions(current, latest string) int {
	a := parseVersion(current)
	b := parseVersion(latest)
	if !a.valid || !b.valid {
		return 0
	}
	if a.major != b.major {
		if a.major < b.major {
			return -1
		}
		return 1
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1
		}
		return 1
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1
		}
		return 1
	}

	// Pre-release (e.g. 0.8.2-dev) is older than stable release (0.8.2).
	if a.prerelease != "" && b.prerelease == "" {
		return -1
	}
	if a.prerelease == "" && b.prerelease != "" {
		return 1
	}
	if a.prerelease != "" && b.prerelease != "" {
		return strings.Compare(a.prerelease, b.prerelease)
	}

	// Both are stable releases; compare fnOS numeric revision (0.8.2 < 0.8.2-1 < 0.8.2-2).
	if a.revision != b.revision {
		if a.revision < b.revision {
			return -1
		}
		return 1
	}
	return 0
}

func archAliases(goarch string) []string {
	switch strings.ToLower(strings.TrimSpace(goarch)) {
	case "amd64", "x86_64", "x86":
		return []string{"x86", "amd64"}
	case "arm64", "aarch64", "arm":
		return []string{"arm", "arm64"}
	default:
		return []string{strings.ToLower(strings.TrimSpace(goarch))}
	}
}

func matchesArch(name string, aliases []string) bool {
	lower := strings.ToLower(name)
	for _, a := range aliases {
		if a == "" {
			continue
		}
		if strings.Contains(lower, "-"+a+".") ||
			strings.Contains(lower, "_"+a+".") ||
			strings.HasSuffix(lower, "-"+a) ||
			strings.HasSuffix(lower, "_"+a) ||
			strings.Contains(lower, "-"+a+"-") ||
			strings.Contains(lower, "fpk-"+a) {
			return true
		}
	}
	return false
}

func selectRecommendedAsset(assets []ReleaseAsset, goarch string) *ReleaseAsset {
	if len(assets) == 0 {
		return nil
	}
	aliases := archAliases(goarch)

	// Priority 1: .fpk package matching current architecture
	for i := range assets {
		lower := strings.ToLower(assets[i].Name)
		if strings.HasSuffix(lower, ".fpk") && matchesArch(lower, aliases) {
			assets[i].Recommended = true
			cp := assets[i]
			return &cp
		}
	}
	// Priority 2: staged fpk tarball matching current architecture
	for i := range assets {
		lower := strings.ToLower(assets[i].Name)
		if strings.HasSuffix(lower, ".tar.gz") && strings.Contains(lower, "fpk") && matchesArch(lower, aliases) {
			assets[i].Recommended = true
			cp := assets[i]
			return &cp
		}
	}
	// Priority 3: static linux binary matching current architecture
	for i := range assets {
		lower := strings.ToLower(assets[i].Name)
		if strings.Contains(lower, "linux") && matchesArch(lower, aliases) {
			assets[i].Recommended = true
			cp := assets[i]
			return &cp
		}
	}
	return nil
}

func isAllowedGitHubDownloadURL(rawURL string, allowLocalHTTP bool) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if allowLocalHTTP && (u.Scheme == "http" || u.Scheme == "https") && (host == "127.0.0.1" || host == "localhost") {
		return true
	}
	if u.Scheme != "https" {
		return false
	}
	if host == "github.com" || strings.HasSuffix(host, ".github.com") {
		return true
	}
	if host == "githubusercontent.com" || strings.HasSuffix(host, ".githubusercontent.com") {
		return true
	}
	return false
}

func (s *Server) updateGitHubAPIBaseURL() string {
	if strings.TrimSpace(s.updateAPIBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(s.updateAPIBaseURL), "/")
	}
	return defaultGitHubAPIBaseURL
}

func (s *Server) updateCurrentVersion() string {
	if strings.TrimSpace(s.updateVersionOverride) != "" {
		return strings.TrimSpace(s.updateVersionOverride)
	}
	return config.Version
}

func (s *Server) updateTargetArch() string {
	if strings.TrimSpace(s.updateArchOverride) != "" {
		return strings.TrimSpace(s.updateArchOverride)
	}
	return runtime.GOARCH
}

// CheckForUpdate checks GitHub Releases for a newer version, using an in-memory cache
// unless force is true.
func (s *Server) CheckForUpdate(ctx context.Context, force bool) UpdateCheckResult {
	uc := s.updateChecker
	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", s.updateGitHubAPIBaseURL(), strings.TrimSpace(config.GitHubRepo))

	for {
		uc.mu.Lock()
		if !force && uc.cached != nil {
			ttl := updateCheckCacheTTL
			if uc.cachedHasErr {
				ttl = updateCheckErrorCacheTTL
			}
			if uc.cachedURL == endpoint && time.Since(uc.cachedAt) < ttl {
				res := cloneUpdateResult(*uc.cached)
				uc.mu.Unlock()
				return res
			}
		}
		if uc.inFlight != nil {
			waitCh := uc.inFlight
			uc.mu.Unlock()
			select {
			case <-waitCh:
				// Another goroutine finished; return cached value if present.
				uc.mu.Lock()
				if uc.cached != nil {
					res := cloneUpdateResult(*uc.cached)
					uc.mu.Unlock()
					return res
				}
				uc.mu.Unlock()
				continue
			case <-ctx.Done():
				return UpdateCheckResult{
					CurrentVersion: s.updateCurrentVersion(),
					OS:             runtime.GOOS,
					Arch:           s.updateTargetArch(),
					Repo:           config.GitHubRepo,
					Error:          "检查更新已取消",
				}
			}
		}
		doneCh := make(chan struct{})
		uc.inFlight = doneCh
		var prevCached *UpdateCheckResult
		var prevETag string
		if uc.cachedURL == endpoint {
			prevCached = uc.cached
			prevETag = uc.cachedETag
		}
		uc.mu.Unlock()

		res, etag, hasErr := s.fetchLatestRelease(ctx, endpoint, prevCached, prevETag)

		uc.mu.Lock()
		uc.cached = &res
		uc.cachedETag = etag
		uc.cachedURL = endpoint
		uc.cachedAt = time.Now()
		uc.cachedHasErr = hasErr
		uc.inFlight = nil
		close(doneCh)
		out := cloneUpdateResult(res)
		uc.mu.Unlock()
		return out
	}
}

func cloneUpdateResult(r UpdateCheckResult) UpdateCheckResult {
	out := r
	if len(r.Assets) > 0 {
		out.Assets = make([]ReleaseAsset, len(r.Assets))
		copy(out.Assets, r.Assets)
	}
	if r.RecommendedAsset != nil {
		cp := *r.RecommendedAsset
		out.RecommendedAsset = &cp
	}
	return out
}

func (s *Server) fetchLatestRelease(ctx context.Context, endpoint string, prev *UpdateCheckResult, prevETag string) (UpdateCheckResult, string, bool) {
	currentVer := s.updateCurrentVersion()
	arch := s.updateTargetArch()
	repo := strings.TrimSpace(config.GitHubRepo)
	now := time.Now().Unix()

	baseRes := UpdateCheckResult{
		CurrentVersion: currentVer,
		CheckedAt:      now,
		OS:             runtime.GOOS,
		Arch:           arch,
		Repo:           repo,
	}
	// Preserve previously fetched release metadata if the refresh fails.
	mergePrevOnErr := func(errMsg string) (UpdateCheckResult, string, bool) {
		if prev != nil && prev.LatestVersion != "" {
			merged := cloneUpdateResult(*prev)
			merged.CurrentVersion = currentVer
			merged.CheckedAt = now
			merged.Error = errMsg
			return merged, prevETag, true
		}
		baseRes.Error = errMsg
		return baseRes, prevETag, true
	}

	if repo == "" || !strings.Contains(repo, "/") {
		return mergePrevOnErr("未配置有效的 GitHub 仓库地址")
	}

	// 更新检测固定走 DoH 直连，不继承全局/环境代理，避免共享代理出口耗尽 GitHub API 配额。
	httpClient := s.updateHTTP
	if httpClient == nil {
		httpClient = newUpdateCheckHTTPClient(15 * time.Second)
		defer httpClient.CloseIdleConnections()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return mergePrevOnErr(fmt.Sprintf("构造更新请求失败：%v", err))
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", fmt.Sprintf("opensync/%s", currentVer))
	if prev != nil && prevETag != "" {
		req.Header.Set("If-None-Match", prevETag)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return mergePrevOnErr(fmt.Sprintf("无法直连 GitHub（更新检测使用 DoH 直连，不经过全局代理）：%v", err))
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusNotModified && prev != nil {
		merged := cloneUpdateResult(*prev)
		merged.CurrentVersion = currentVer
		merged.CheckedAt = now
		merged.Error = ""
		if merged.LatestVersion != "" {
			merged.HasUpdate = CompareVersions(currentVer, merged.LatestVersion) < 0
		}
		etag := strings.TrimSpace(resp.Header.Get("ETag"))
		if etag == "" {
			etag = prevETag
		}
		return merged, etag, false
	}
	if resp.StatusCode == http.StatusNotFound {
		// Repository has no published releases yet.
		return baseRes, "", false
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.StatusCode == http.StatusTooManyRequests {
			return mergePrevOnErr("GitHub API 请求频率受限，请稍后再试")
		}
		return mergePrevOnErr(fmt.Sprintf("GitHub API 拒绝访问（HTTP %d）", resp.StatusCode))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return mergePrevOnErr(fmt.Sprintf("GitHub API 返回异常状态（HTTP %d）", resp.StatusCode))
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubReleaseBodySize))
	if err != nil {
		return mergePrevOnErr(fmt.Sprintf("读取更新信息失败：%v", err))
	}

	var gh githubReleaseResponse
	if err := json.Unmarshal(bodyBytes, &gh); err != nil {
		return mergePrevOnErr(fmt.Sprintf("解析 GitHub Release 数据失败：%v", err))
	}

	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	if gh.Draft || gh.Prerelease || strings.TrimSpace(gh.TagName) == "" {
		return baseRes, etag, false
	}

	latestVer := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(gh.TagName), "v"), "V")
	allowLocalHTTP := strings.TrimSpace(s.updateAPIBaseURL) != ""
	assets := make([]ReleaseAsset, 0, len(gh.Assets))
	for _, a := range gh.Assets {
		name := strings.TrimSpace(a.Name)
		dlURL := strings.TrimSpace(a.BrowserDownloadURL)
		if name == "" || !isAllowedGitHubDownloadURL(dlURL, allowLocalHTTP) {
			continue
		}
		assets = append(assets, ReleaseAsset{
			Name:        name,
			Size:        a.Size,
			DownloadURL: dlURL,
			ContentType: a.ContentType,
		})
	}
	recommended := selectRecommendedAsset(assets, arch)

	res := UpdateCheckResult{
		CurrentVersion:   currentVer,
		LatestVersion:    latestVer,
		TagName:          strings.TrimSpace(gh.TagName),
		ReleaseName:      strings.TrimSpace(gh.Name),
		ReleaseNotes:     strings.TrimSpace(gh.Body),
		ReleaseURL:       strings.TrimSpace(gh.HTMLURL),
		PublishedAt:      strings.TrimSpace(gh.PublishedAt),
		HasUpdate:        CompareVersions(currentVer, latestVer) < 0,
		CheckedAt:        now,
		OS:               runtime.GOOS,
		Arch:             arch,
		Repo:             repo,
		RecommendedAsset: recommended,
		Assets:           assets,
	}
	return res, etag, false
}

// StartUpdateCheckLoop runs a background goroutine that periodically checks GitHub Releases
// when auto_check_updates is enabled in global settings.
func (s *Server) StartUpdateCheckLoop(ctx context.Context) {
	loopCtx, cancel := s.loopContext(ctx)
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		defer cancel()
		// Short startup delay so network/gateway is ready and startup stays fast.
		initialTimer := time.NewTimer(updateCheckInitialDelay)
		defer initialTimer.Stop()
		select {
		case <-loopCtx.Done():
			return
		case <-initialTimer.C:
			s.runScheduledUpdateCheck(loopCtx)
		}

		ticker := time.NewTicker(updateCheckLoopInterval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				s.runScheduledUpdateCheck(loopCtx)
			}
		}
	}()
}

func (s *Server) runScheduledUpdateCheck(ctx context.Context) {
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return
	}
	if !settings.AutoCheckUpdates {
		return
	}
	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// Bypass cache TTL on scheduled ticks to avoid drifting to 30m when a tick fires
	// just before the 15m TTL elapses; ETag revalidation still saves quota.
	res := s.CheckForUpdate(checkCtx, true)
	if res.Error != "" {
		slog.Debug("background github release check failed", "err", res.Error)
		return
	}
	if res.HasUpdate {
		slog.Info("new github release available", "current", res.CurrentVersion, "latest", res.LatestVersion, "tag", res.TagName)
	}
}

func (s *Server) handleCheckUpdate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	forceParam := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("force")))
	force := forceParam == "1" || forceParam == "true" || forceParam == "yes"

	if !force {
		settings, err := s.store.GetSettings(r.Context())
		if err == nil && !settings.AutoCheckUpdates {
			// Auto-check disabled: return cached result if available, otherwise return current metadata without hitting GitHub.
			if s.updateChecker != nil {
				s.updateChecker.mu.Lock()
				cached := s.updateChecker.cached
				s.updateChecker.mu.Unlock()
				if cached != nil {
					writeData(w, http.StatusOK, cloneUpdateResult(*cached))
					return
				}
			}
			writeData(w, http.StatusOK, UpdateCheckResult{
				CurrentVersion: s.updateCurrentVersion(),
				OS:             runtime.GOOS,
				Arch:           s.updateTargetArch(),
				Repo:           config.GitHubRepo,
			})
			return
		}
	}

	res := s.CheckForUpdate(r.Context(), force)
	writeData(w, http.StatusOK, res)
}

func (s *Server) handleDownloadUpdateAsset(w http.ResponseWriter, r *http.Request) {
	assetName := strings.TrimSpace(r.URL.Query().Get("asset"))
	if assetName == "" || strings.ContainsAny(assetName, "/\\") || filepath.Base(assetName) != assetName {
		writeError(w, http.StatusBadRequest, "INVALID_ASSET", "无效的更新包文件名")
		return
	}

	// Ensure we have cached release metadata so we only ever download from verified release assets.
	res := s.CheckForUpdate(r.Context(), false)
	var target *ReleaseAsset
	for i := range res.Assets {
		if res.Assets[i].Name == assetName {
			cp := res.Assets[i]
			target = &cp
			break
		}
	}
	if target == nil {
		writeError(w, http.StatusNotFound, "ASSET_NOT_FOUND", "未在最新版本中找到该安装包文件，请先重新检查更新")
		return
	}

	allowLocalHTTP := strings.TrimSpace(s.updateAPIBaseURL) != ""
	if !isAllowedGitHubDownloadURL(target.DownloadURL, allowLocalHTTP) {
		writeError(w, http.StatusForbidden, "UNSAFE_DOWNLOAD_URL", "下载地址不受信任")
		return
	}

	proxyURL := s.resolveProxy(r.Context(), "")
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PROXY_URL", fmt.Sprintf("代理配置无效：%v", err))
		return
	}
	if tr, ok := httpClient.Transport.(*http.Transport); ok && tr.ResponseHeaderTimeout == 0 {
		tr.ResponseHeaderTimeout = 30 * time.Second
	}
	defer httpClient.CloseIdleConnections()
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if !isAllowedGitHubDownloadURL(req.URL.String(), allowLocalHTTP) {
			return errors.New("redirect to untrusted host blocked")
		}
		return nil
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target.DownloadURL, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "DOWNLOAD_REQUEST_FAILED", err.Error())
		return
	}
	req.Header.Set("User-Agent", fmt.Sprintf("opensync/%s", s.updateCurrentVersion()))

	resp, err := httpClient.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "DOWNLOAD_FAILED", fmt.Sprintf("下载更新包失败：%v", err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		writeError(w, http.StatusBadGateway, "DOWNLOAD_FAILED", fmt.Sprintf("GitHub 下载返回 HTTP %d", resp.StatusCode))
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, sanitizeHeaderFilename(target.Name)))
	w.Header().Set("Cache-Control", "no-store")
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	} else if target.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(target.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, resp.Body)
}

func sanitizeHeaderFilename(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "release-asset"
	}
	return b.String()
}
