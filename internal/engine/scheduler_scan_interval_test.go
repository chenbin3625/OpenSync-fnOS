package engine

import (
	"testing"
	"time"
)

func TestTaskFullScanIntervalOverride(t *testing.T) {
	const global = 72 * time.Hour

	inherit := &taskRuntime{spec: TaskSpec{}}
	if got := inherit.effectiveFullScanInterval(global); got != global {
		t.Fatalf("inherited full scan interval = %v, want %v", got, global)
	}
	inheritZero := &taskRuntime{spec: TaskSpec{}}
	if want := 30 * 24 * time.Hour; defaultFullRescanInterval != want {
		t.Fatalf("defaultFullRescanInterval = %v, want 30-day default %v", defaultFullRescanInterval, want)
	}
	if got := inheritZero.effectiveFullScanInterval(0); got != 30*24*time.Hour {
		t.Fatalf("default full scan interval = %v, want 30 days", got)
	}

	override := &taskRuntime{spec: TaskSpec{FullScanIntervalSec: 3600}}
	if got := override.effectiveFullScanInterval(global); got != time.Hour {
		t.Fatalf("task full scan interval = %v, want 1h", got)
	}
}

func TestTaskFullScanIntervalDrivesDueCheck(t *testing.T) {
	now := time.Now()
	global := 72 * time.Hour
	tr := &taskRuntime{
		spec:       TaskSpec{FullScanIntervalSec: 3600},
		lastFullAt: now.Add(-2 * time.Hour),
	}
	interval := tr.effectiveFullScanInterval(global)
	if interval != time.Hour {
		t.Fatalf("interval = %v, want 1h", interval)
	}
	if !tr.fullScanDue(now, interval) {
		t.Fatalf("full scan should be due after 2h with a 1h task override")
	}
	// The same task would not be due under the global 72h cadence.
	if tr.fullScanDue(now, global) {
		t.Fatalf("full scan must not be due under the global 72h cadence")
	}

	tr.lastFullAt = now.Add(-30 * time.Minute)
	if tr.fullScanDue(now, interval) {
		t.Fatalf("full scan must not be due within the task override interval")
	}
}
