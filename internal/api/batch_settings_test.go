package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRemoteBatchSizeSettingsAPI(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)

	// Defaults to the documented batch size.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/settings", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET settings: %d %s", rec.Code, rec.Body.String())
	}
	var first struct {
		Data struct {
			RemoteBatchSize int `json:"remote_batch_size"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	if first.Data.RemoteBatchSize != 100 {
		t.Fatalf("default remote_batch_size = %d, want 100", first.Data.RemoteBatchSize)
	}

	// A valid value persists and reaches the engine adapter.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(`{"remote_batch_size":250}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT 250: %d %s", rec.Code, rec.Body.String())
	}
	if got := adapter.RemoteBatchSize(context.Background()); got != 250 {
		t.Fatalf("adapter.RemoteBatchSize = %d, want 250", got)
	}

	// 1 disables batching without being rewritten to the default.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(`{"remote_batch_size":1}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT 1: %d %s", rec.Code, rec.Body.String())
	}
	if got := adapter.RemoteBatchSize(context.Background()); got != 1 {
		t.Fatalf("adapter.RemoteBatchSize = %d, want 1", got)
	}

	for _, body := range []string{`{"remote_batch_size":0}`, `{"remote_batch_size":1001}`, `{"remote_batch_size":-3}`} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("PUT %s: status = %d, want 400: %s", body, rec.Code, rec.Body.String())
		}
	}
}
