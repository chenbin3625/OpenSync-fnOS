package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		current string
		latest  string
		want    int
	}{
		{"0.8.2", "0.9.0", -1},
		{"v0.8.2", "v0.9.0", -1},
		{"0.8.2", "0.8.2", 0},
		{"v0.8.2", "0.8.2", 0},
		{"0.8.2-dev", "0.8.2", -1},
		{"0.8.2", "0.8.2-dev", 1},
		{"0.8.2", "0.8.2-1", -1},
		{"0.8.2-1", "0.8.2-2", -1},
		{"0.8.2-2", "0.8.2-1", 1},
		{"0.8.2-1", "0.8.3", -1},
		{"0.10.0", "0.9.9", 1},
		{"1.0.0", "0.99.99", 1},
		{"invalid", "0.9.0", 0},
		{"0.8.2", "not-a-ver", 0},
	}

	for _, tc := range cases {
		if got := CompareVersions(tc.current, tc.latest); got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.current, tc.latest, got, tc.want)
		}
	}
}

func TestSelectRecommendedAsset(t *testing.T) {
	assets := []ReleaseAsset{
		{Name: "SHA256SUMS", Size: 512, DownloadURL: "https://github.com/a/b/releases/download/v0.9.0/SHA256SUMS"},
		{Name: "opensync-0.9.0-linux-amd64", Size: 1000, DownloadURL: "https://github.com/a/b/releases/download/v0.9.0/opensync-0.9.0-linux-amd64"},
		{Name: "opensync-0.9.0-fpk-x86.tar.gz", Size: 2000, DownloadURL: "https://github.com/a/b/releases/download/v0.9.0/opensync-0.9.0-fpk-x86.tar.gz"},
		{Name: "opensync-0.9.0-x86.fpk", Size: 3000, DownloadURL: "https://github.com/a/b/releases/download/v0.9.0/opensync-0.9.0-x86.fpk"},
		{Name: "opensync-0.9.0-arm.fpk", Size: 3100, DownloadURL: "https://github.com/a/b/releases/download/v0.9.0/opensync-0.9.0-arm.fpk"},
	}

	// amd64 should pick x86.fpk
	amdAssets := append([]ReleaseAsset(nil), assets...)
	recAMD := selectRecommendedAsset(amdAssets, "amd64")
	if recAMD == nil || recAMD.Name != "opensync-0.9.0-x86.fpk" {
		t.Fatalf("amd64 recommended = %+v, want x86.fpk", recAMD)
	}

	// arm64 should pick arm.fpk
	armAssets := append([]ReleaseAsset(nil), assets...)
	recARM := selectRecommendedAsset(armAssets, "arm64")
	if recARM == nil || recARM.Name != "opensync-0.9.0-arm.fpk" {
		t.Fatalf("arm64 recommended = %+v, want arm.fpk", recARM)
	}

	// Fallback to fpk tarball when .fpk is absent
	tarOnly := []ReleaseAsset{
		{Name: "opensync-0.9.0-linux-amd64", Size: 1000, DownloadURL: "https://github.com/a/b/releases/download/v0.9.0/opensync-0.9.0-linux-amd64"},
		{Name: "opensync-0.9.0-fpk-x86.tar.gz", Size: 2000, DownloadURL: "https://github.com/a/b/releases/download/v0.9.0/opensync-0.9.0-fpk-x86.tar.gz"},
	}
	recTar := selectRecommendedAsset(tarOnly, "amd64")
	if recTar == nil || recTar.Name != "opensync-0.9.0-fpk-x86.tar.gz" {
		t.Fatalf("fallback tarball recommended = %+v, want fpk-x86.tar.gz", recTar)
	}
}

func TestUpdateCheckAndDownloadAPI(t *testing.T) {
	var apiHits atomic.Int32
	var mockServer *httptest.Server
	mockServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + config.GitHubRepo + "/releases/latest":
			apiHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":     "v0.32.1",
				"name":         "opensync v0.32.1",
				"body":         "## Highlights\n- Auto update checker",
				"html_url":     "https://github.com/" + config.GitHubRepo + "/releases/tag/v0.32.1",
				"published_at": "2026-12-08T08:00:00Z",
				"assets": []map[string]any{
					{
						"name":                 "opensync-0.32.1-x86.fpk",
						"size":                 11,
						"browser_download_url": mockServer.URL + "/download/opensync-0.32.1-x86.fpk",
						"content_type":         "application/octet-stream",
					},
					{
						"name":                 "opensync-0.32.1-arm.fpk",
						"size":                 11,
						"browser_download_url": mockServer.URL + "/download/opensync-0.32.1-arm.fpk",
						"content_type":         "application/octet-stream",
					},
				},
			})
		case "/download/opensync-0.32.1-x86.fpk":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("fake-fpk-ok"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockServer.Close)

	srv, _ := setupTestServer(t, true)
	srv.updateAPIBaseURL = mockServer.URL
	srv.updateVersionOverride = "0.0.57"
	srv.updateArchOverride = "amd64"
	// Ensure direct HTTP to local mock server even if host has HTTP_PROXY set.
	settings := config.DefaultAppSettings()
	settings.ProxyURL = "direct"
	if err := srv.store.SaveSettings(context.Background(), settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	handler := srv.Handler()

	// 1. First check hits mock GitHub API and detects update.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/update", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/system/update status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var env struct {
		Data UpdateCheckResult `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !env.Data.HasUpdate || env.Data.LatestVersion != "0.32.1" || env.Data.TagName != "v0.32.1" {
		t.Fatalf("unexpected update result: %+v", env.Data)
	}
	if env.Data.RecommendedAsset == nil || env.Data.RecommendedAsset.Name != "opensync-0.32.1-x86.fpk" {
		t.Fatalf("unexpected recommended asset: %+v", env.Data.RecommendedAsset)
	}
	if apiHits.Load() != 1 {
		t.Fatalf("expected 1 upstream API hit, got %d", apiHits.Load())
	}

	// 2. Every WebUI check bypasses the in-memory result cache.
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/v1/system/update", nil))
	if rec2.Code != http.StatusOK || apiHits.Load() != 2 {
		t.Fatalf("expected a fresh upstream check (hits=%d, code=%d)", apiHits.Load(), rec2.Code)
	}
	if cacheControl := rec2.Header().Get("Cache-Control"); cacheControl != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cacheControl)
	}

	// 3. Forced check refreshes from upstream.
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/api/v1/system/update?force=true", nil))
	if rec3.Code != http.StatusOK || apiHits.Load() != 3 {
		t.Fatalf("expected forced refresh (hits=%d, code=%d)", apiHits.Load(), rec3.Code)
	}

	// 4. Download known asset succeeds and streams content.
	dlRec := httptest.NewRecorder()
	handler.ServeHTTP(dlRec, httptest.NewRequest(http.MethodGet, "/api/v1/system/update/download?asset=opensync-0.32.1-x86.fpk", nil))
	if dlRec.Code != http.StatusOK {
		t.Fatalf("download status = %d, body = %s", dlRec.Code, dlRec.Body.String())
	}
	if dlRec.Body.String() != "fake-fpk-ok" {
		t.Fatalf("download body = %q, want %q", dlRec.Body.String(), "fake-fpk-ok")
	}
	if cd := dlRec.Header().Get("Content-Disposition"); !strings.Contains(cd, "opensync-0.32.1-x86.fpk") {
		t.Fatalf("unexpected Content-Disposition: %q", cd)
	}

	// 5. Reject path traversal or unknown asset names.
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, httptest.NewRequest(http.MethodGet, "/api/v1/system/update/download?asset=../etc/passwd", nil))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid asset name, got %d", badRec.Code)
	}

	missingRec := httptest.NewRecorder()
	handler.ServeHTTP(missingRec, httptest.NewRequest(http.MethodGet, "/api/v1/system/update/download?asset=nonexistent.fpk", nil))
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown asset, got %d", missingRec.Code)
	}
}

func TestStoreReviewVersionBlocksRootRelease(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v0.32.0","assets":[{"name":"opensync-0.32.0-x86.fpk","browser_download_url":"https://github.com/chenbin3625/OpenSync-fnOS/releases/download/v0.32.0/opensync-0.32.0-x86.fpk"}]}`))
	}))
	t.Cleanup(upstream.Close)
	srv, _ := setupTestServer(t, true)
	srv.updateAPIBaseURL = upstream.URL
	srv.updateVersionOverride = "0.0.57"

	res := srv.CheckForUpdate(t.Context(), true)
	if res.HasUpdate || len(res.Assets) != 0 || res.RecommendedAsset != nil || res.Error == "" {
		t.Fatalf("updater exposed a release that runs as root: %+v", res)
	}
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/system/update/download?asset=opensync-0.32.0-x86.fpk", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("blocked download returned %d: %s", response.Code, response.Body.String())
	}
}

func TestUpdateCheckRefreshesCachedVersionAfter15Minutes(t *testing.T) {
	var apiHits atomic.Int32
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := "v0.9.0"
		if apiHits.Add(1) > 1 {
			tag = "v0.10.0"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": tag})
	}))
	t.Cleanup(mockServer.Close)

	srv, _ := setupTestServer(t, true)
	srv.updateAPIBaseURL = mockServer.URL
	srv.updateVersionOverride = "0.9.0"
	settings := config.DefaultAppSettings()
	settings.ProxyURL = "direct"
	ctx := context.Background()
	if err := srv.store.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	if res := srv.CheckForUpdate(ctx, false); res.Error != "" || res.HasUpdate || res.LatestVersion != "0.9.0" {
		t.Fatalf("expected initially up to date, got %+v", res)
	}
	if res := srv.CheckForUpdate(ctx, false); res.HasUpdate || apiHits.Load() != 1 {
		t.Fatalf("expected fresh cache to be reused, got %+v with %d requests", res, apiHits.Load())
	}

	srv.updateChecker.mu.Lock()
	srv.updateChecker.cachedAt = time.Now().Add(-15 * time.Minute)
	srv.updateChecker.mu.Unlock()
	if res := srv.CheckForUpdate(ctx, false); !res.HasUpdate || res.LatestVersion != "0.10.0" {
		t.Fatalf("expected the new release after cache expiry, got %+v", res)
	}
}

func TestSystemInfoReportsInstalledVersionAndGitHubRepository(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/info", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var resp struct {
		Data struct {
			Version    string `json:"version"`
			GitHubRepo string `json:"github_repo"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode system info: %v", err)
	}
	if resp.Data.Version != config.Version || resp.Data.GitHubRepo != config.GitHubRepo {
		t.Fatalf("expected installed version and configured GitHub repository, got %+v", resp.Data)
	}
}

func TestUpdateCheckDisabledRespectsAutoSetting(t *testing.T) {
	var apiHits atomic.Int32
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v0.9.0",
			"name":     "v0.9.0",
		})
	}))
	t.Cleanup(mockServer.Close)

	srv, _ := setupTestServer(t, true)
	srv.updateAPIBaseURL = mockServer.URL
	srv.updateVersionOverride = "0.8.2"

	settings := config.DefaultAppSettings()
	settings.ProxyURL = "direct"
	settings.AutoCheckUpdates = false
	if err := srv.store.SaveSettings(context.Background(), settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	handler := srv.Handler()

	// Non-forced check should not hit GitHub when auto_check_updates is false.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/update", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if apiHits.Load() != 0 {
		t.Fatalf("expected 0 hits when auto_check_updates is disabled, got %d", apiHits.Load())
	}

	// Explicit manual check (?force=true) should still work.
	recForce := httptest.NewRecorder()
	handler.ServeHTTP(recForce, httptest.NewRequest(http.MethodGet, "/api/v1/system/update?force=true", nil))
	if recForce.Code != http.StatusOK || apiHits.Load() != 1 {
		t.Fatalf("expected forced check to succeed (code=%d, hits=%d)", recForce.Code, apiHits.Load())
	}
}

func TestUpdateCheckRateLimitError(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(mockServer.Close)

	srv, _ := setupTestServer(t, true)
	srv.updateAPIBaseURL = mockServer.URL
	srv.updateVersionOverride = "0.8.2"
	settings := config.DefaultAppSettings()
	settings.ProxyURL = "direct"
	if err := srv.store.SaveSettings(context.Background(), settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/update?force=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected graceful 200 with error field, got %d", rec.Code)
	}
	var env struct {
		Data UpdateCheckResult `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Data.Error == "" || !strings.Contains(env.Data.Error, "频率受限") {
		t.Fatalf("expected rate limit error message, got %q", env.Data.Error)
	}
}
