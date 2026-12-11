package api

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/membudget"
)

func restoreTransferBudget(t *testing.T, previous int64) {
	t.Helper()
	t.Cleanup(func() {
		membudget.Global().SetLimit(previous)
		debug.SetMemoryLimit(math.MaxInt64)
	})
}

func TestTransferMemoryBudgetSettingRoundTrip(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	restoreTransferBudget(t, membudget.Global().Limit())

	put := httptest.NewRecorder()
	handler.ServeHTTP(put, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings",
		strings.NewReader(`{"transfer_memory_mb":256}`)))
	if put.Code != http.StatusOK {
		t.Fatalf("PUT settings = %d: %s", put.Code, put.Body.String())
	}
	var putResp struct {
		Data config.AppSettings `json:"data"`
	}
	if err := json.Unmarshal(put.Body.Bytes(), &putResp); err != nil {
		t.Fatal(err)
	}
	if putResp.Data.TransferMemoryMB != 256 {
		t.Fatalf("PUT response transfer_memory_mb = %d, want 256", putResp.Data.TransferMemoryMB)
	}
	if got := membudget.Global().Limit(); got != 256<<20 {
		t.Fatalf("runtime budget = %d, want 256 MiB", got)
	}

	get := httptest.NewRecorder()
	handler.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/api/v1/system/settings", nil))
	if get.Code != http.StatusOK {
		t.Fatalf("GET settings = %d: %s", get.Code, get.Body.String())
	}
	var getResp struct {
		Data config.AppSettings `json:"data"`
	}
	if err := json.Unmarshal(get.Body.Bytes(), &getResp); err != nil {
		t.Fatal(err)
	}
	if getResp.Data.TransferMemoryMB != 256 {
		t.Fatalf("GET settings transfer_memory_mb = %d, want 256", getResp.Data.TransferMemoryMB)
	}
}

func TestTransferMemoryBudgetSettingValidation(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	for _, tc := range []struct {
		name  string
		value int
		want  int
	}{
		{name: "negative", value: -1, want: http.StatusBadRequest},
		{name: "below minimum", value: membudget.MinLimitMB - 1, want: http.StatusBadRequest},
		{name: "above maximum", value: membudget.MaxLimitMB + 1, want: http.StatusBadRequest},
		{name: "automatic", value: 0, want: http.StatusOK},
		{name: "minimum", value: membudget.MinLimitMB, want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restoreTransferBudget(t, membudget.Global().Limit())

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/system/settings",
				strings.NewReader(fmt.Sprintf(`{"transfer_memory_mb":%d}`, tc.value))))
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
			saved, err := srv.store.GetSettings(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == http.StatusOK && saved.TransferMemoryMB != tc.value {
				t.Fatalf("saved transfer_memory_mb = %d, want %d", saved.TransferMemoryMB, tc.value)
			}
		})
	}
}

func TestSystemStatsReportsMemoryBudget(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	lease, err := membudget.Global().Reserve(t.Context(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET stats = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			MemoryBudget membudget.Stats `json:"memory_budget"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	budget := resp.Data.MemoryBudget
	if budget.LimitBytes != membudget.Global().Limit() {
		t.Fatalf("stats limit = %d, want %d", budget.LimitBytes, membudget.Global().Limit())
	}
	if budget.UsedBytes < 1<<20 {
		t.Fatalf("stats used = %d, want at least 1 MiB", budget.UsedBytes)
	}
}
