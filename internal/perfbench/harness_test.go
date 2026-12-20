//go:build e2e_bench

package perfbench

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestEndToEndBenchmarkSmokeAllScenarios is the opt-in integration smoke test:
//
//	go test -tags e2e_bench ./internal/perfbench -run TestEndToEndBenchmarkSmokeAllScenarios -v
//
// It exercises the same code path as `go run -tags e2e_bench ./cmd/perfbench`
// at the smallest scale so every scenario is proven to run end to end.
func TestEndToEndBenchmarkSmokeAllScenarios(t *testing.T) {
	ds, err := DatasetForScale(ScaleSmoke)
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	report, err := Run(context.Background(), Options{
		Scale:                ScaleSmoke,
		Dataset:              ds,
		Runs:                 1,
		RunTimeout:           5 * time.Minute,
		MaxDurationSpreadPct: DefaultMaxDurationSpreadPct,
		Logf: func(format string, args ...any) {
			logs = append(logs, format)
		},
	})
	if err != nil {
		t.Fatalf("Run (logged %d progress lines): %v", len(logs), err)
	}
	if len(report.Scenarios) != len(ScenarioNames()) {
		t.Fatalf("got %d scenarios, want %d", len(report.Scenarios), len(ScenarioNames()))
	}
	for i, sc := range report.Scenarios {
		if sc.Name != ScenarioNames()[i] {
			t.Fatalf("scenario %d = %s, want %s", i, sc.Name, ScenarioNames()[i])
		}
		if len(sc.Samples) != 1 {
			t.Fatalf("%s samples = %d", sc.Name, len(sc.Samples))
		}
		sample := sc.Samples[0]
		if sample.DurationMs <= 0 {
			t.Fatalf("%s duration = %f", sc.Name, sample.DurationMs)
		}
		if sample.APIRequests <= 0 {
			t.Fatalf("%s made no API requests", sc.Name)
		}
	}

	byName := make(map[string]ScenarioResult, len(report.Scenarios))
	for _, sc := range report.Scenarios {
		byName[sc.Name] = sc
	}
	if got, want := byName["first_sync"].Samples[0].BytesUp, ds.TotalBytes(); got != want {
		t.Fatalf("first_sync uploaded %d bytes, want %d", got, want)
	}
	if byName["conflict_both"].Samples[0].BytesDown <= 0 {
		t.Fatal("conflict_both should download remote conflict winners")
	}
	if byName["dir_rename"].Samples[0].BytesUp != 0 {
		t.Fatalf("dir_rename should use server-side moves, uploaded %d", byName["dir_rename"].Samples[0].BytesUp)
	}
	if byName["restart_recovery"].Samples[0].BytesUp <= 0 {
		t.Fatal("restart_recovery should sync the post-restart local edit")
	}

	path := filepath.Join(t.TempDir(), "report.json")
	if err := WriteReport(path, report); err != nil {
		t.Fatalf("WriteReport: %v", err)
	}
	loaded, err := ReadReport(path)
	if err != nil {
		t.Fatalf("ReadReport: %v", err)
	}
	if len(loaded.Scenarios) != len(report.Scenarios) {
		t.Fatalf("round trip lost scenarios")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

// TestRunRepeatsSamples verifies the --runs plumbing produces independent
// samples for one scenario.
func TestRunRepeatsSamples(t *testing.T) {
	ds, err := DatasetForScale(ScaleSmoke)
	if err != nil {
		t.Fatal(err)
	}
	report, err := Run(context.Background(), Options{
		Scale:      ScaleSmoke,
		Dataset:    ds,
		Runs:       2,
		Scenarios:  []string{"batch_delete"},
		RunTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(report.Scenarios) != 1 || len(report.Scenarios[0].Samples) != 2 {
		t.Fatalf("expected 1 scenario with 2 samples, got %+v", report.Scenarios)
	}
}

func TestSelectScenariosRejectsUnknown(t *testing.T) {
	if _, err := selectScenarios([]string{"nope"}); err == nil {
		t.Fatal("expected unknown scenario error")
	}
	defs, err := selectScenarios([]string{"batch_add", "first_sync"})
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 2 || defs[0].Name != "first_sync" || defs[1].Name != "batch_add" {
		t.Fatalf("unexpected selection order: %+v", defs)
	}
	all, err := selectScenarios([]string{"", "   "})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != len(scenarioDefs) {
		t.Fatalf("whitespace-only filter returned %d scenarios, want %d", len(all), len(scenarioDefs))
	}
}
