package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestTaskPrecheckEndpointReportsIncompatiblePaths(t *testing.T) {
	srv, allowed := setupTestServer(t, true)
	ctx := context.Background()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "remote-precheck", Name: "OneDrive", Driver: "onedrive",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(allowed, "good.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(allowed, "bad:name?.txt"), []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]any{
		"remote_id":   "remote-precheck",
		"local_path":  allowed,
		"remote_path": "/photos",
		"mode":        "upload_only",
	})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/precheck", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("precheck status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data engine.PathPrecheckReport `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode precheck response: %v", err)
	}
	report := resp.Data
	if !report.Applicable {
		t.Fatal("Applicable = false, want true")
	}
	if report.Driver != "onedrive" || report.DriverName != "OneDrive" {
		t.Fatalf("driver metadata = %+v", report)
	}
	if report.RulesSource == "" {
		t.Fatal("RulesSource must be populated")
	}
	if report.IncompatibleCount != 1 {
		t.Fatalf("IncompatibleCount = %d, want 1: %+v", report.IncompatibleCount, report.Items)
	}
	if report.Items[0].RelPath != "bad:name?.txt" || report.Items[0].Reason == "" {
		t.Fatalf("issue = %+v", report.Items[0])
	}
}

func TestTaskPrecheckEndpointDownloadOnlyIsNotApplicable(t *testing.T) {
	srv, allowed := setupTestServer(t, true)
	ctx := context.Background()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "remote-dl", Name: "WebDAV", Driver: "webdav",
	}); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"remote_id":   "remote-dl",
		"local_path":  allowed,
		"remote_path": "/",
		"mode":        "download_only",
	})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/precheck", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("precheck status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data engine.PathPrecheckReport `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode precheck response: %v", err)
	}
	if resp.Data.Applicable {
		t.Fatal("download_only precheck should not be applicable")
	}
	if resp.Data.IncompatibleCount != 0 || len(resp.Data.Items) != 0 {
		t.Fatalf("download_only report = %+v", resp.Data)
	}
	if resp.Data.Driver != "webdav" || resp.Data.DriverName != "WebDAV" {
		t.Fatalf("driver metadata = %+v", resp.Data)
	}
}
