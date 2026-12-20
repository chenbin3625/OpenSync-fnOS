package perfbench

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func metrics(durationMs float64) Metrics {
	return Metrics{
		DurationMs:    durationMs,
		CPUSeconds:    1.5,
		PeakRSSMB:     64,
		APIRequests:   100,
		BytesUp:       1024,
		BytesDown:     512,
		DBGrowthBytes: 4096,
	}
}

func testReport(name string, m Metrics) *Report {
	return &Report{
		FormatVersion: ReportFormatVersion,
		GeneratedAt:   time.Now(),
		Scale:         ScaleSmoke,
		Dataset:       Dataset{LargeBytes: mib, MediumBytes: kib, SmallCount: 1, SmallBytes: kib},
		Runs:          1,
		Environment:   Environment{GOOS: "linux", GOARCH: "amd64", GoVersion: "go1.26.0", NumCPU: 4},
		Scenarios: []ScenarioResult{
			NewScenarioResult(name, "首次同步", []Metrics{m}, DefaultMaxDurationSpreadPct),
		},
	}
}

func TestDatasetPresetsMatchAcceptance(t *testing.T) {
	full, err := DatasetForScale(ScaleFull)
	if err != nil {
		t.Fatalf("DatasetForScale(full): %v", err)
	}
	if full.LargeBytes != 5*gib || full.MediumBytes != 100*mib || full.SmallCount != 10000 || full.SmallBytes != mib {
		t.Fatalf("full preset = %+v, want 5GiB / 100MiB / 10000 x 1MiB", full)
	}
	if full.TotalBytes() != 5*gib+100*mib+10000*mib {
		t.Fatalf("full total = %d", full.TotalBytes())
	}
	for _, scale := range []string{ScaleCI, ScaleSmoke} {
		ds, err := DatasetForScale(scale)
		if err != nil {
			t.Fatalf("DatasetForScale(%s): %v", scale, err)
		}
		if err := ds.Validate(); err != nil {
			t.Fatalf("%s preset invalid: %v", scale, err)
		}
		if ds.TotalBytes() >= full.TotalBytes() {
			t.Fatalf("%s preset should be smaller than full", scale)
		}
	}
	if _, err := DatasetForScale("huge"); err == nil {
		t.Fatal("expected unknown scale error")
	}
}

func TestParseByteSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"1024", 1024},
		{"1KiB", kib},
		{"1.5 MiB", mib + mib/2},
		{"5GiB", 5 * gib},
		{"100MB", 100 * mib},
		{" 2 g ", 2 * gib},
	}
	for _, c := range cases {
		got, err := ParseByteSize(c.in)
		if err != nil {
			t.Fatalf("ParseByteSize(%q): %v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("ParseByteSize(%q) = %d, want %d", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"", "abc", "-1", "1XiB", "NaN", "Inf", "+Inf", "9223372036854775808", "9999999999GiB"} {
		if _, err := ParseByteSize(bad); err == nil {
			t.Fatalf("ParseByteSize(%q) should fail", bad)
		}
	}
}

func TestScenarioSpreadAndStability(t *testing.T) {
	stable := NewScenarioResult("s", "场景", []Metrics{metrics(100), metrics(110), metrics(100)}, 10)
	if !stable.Stable {
		t.Fatalf("10%% spread should be stable: %+v", stable)
	}
	if diff := stable.DurationSpreadPct - 10; diff > 0.001 || diff < -0.001 {
		t.Fatalf("spread = %.3f, want 10", stable.DurationSpreadPct)
	}
	if stable.Median.DurationMs != 100 {
		t.Fatalf("median duration = %.1f, want 100", stable.Median.DurationMs)
	}

	unstable := NewScenarioResult("s", "场景", []Metrics{metrics(100), metrics(111), metrics(100)}, 10)
	if unstable.Stable {
		t.Fatalf("11%% spread should be unstable: %+v", unstable)
	}

	single := NewScenarioResult("s", "场景", []Metrics{metrics(100)}, 10)
	if !single.Stable || single.DurationSpreadPct != 0 {
		t.Fatalf("single sample should be trivially stable: %+v", single)
	}
}

func TestCompareFlagsOnlyOverThreshold(t *testing.T) {
	base := testReport("first_sync", metrics(100))
	cur := testReport("first_sync", metrics(121))
	base.Scenarios[0].Median = metrics(100)
	cur.Scenarios[0].Median = metrics(121)

	cmps := Compare(base, cur, DefaultRegressionThresholdPct)
	if len(cmps) != 1 {
		t.Fatalf("got %d comparisons", len(cmps))
	}
	duration := findDelta(t, cmps[0], "duration_ms")
	if !duration.Regression || duration.DeltaPct <= 20 {
		t.Fatalf("21%% increase must regress: %+v", duration)
	}
	if strings.Join(cmps[0].Regressions, ",") != "耗时" {
		t.Fatalf("regressions = %v", cmps[0].Regressions)
	}

	cur.Scenarios[0].Median = metrics(119)
	cmps = Compare(base, cur, DefaultRegressionThresholdPct)
	if findDelta(t, cmps[0], "duration_ms").Regression {
		t.Fatal("19% increase must not regress")
	}

	cur.Scenarios[0].Median = metrics(80)
	cmps = Compare(base, cur, DefaultRegressionThresholdPct)
	if findDelta(t, cmps[0], "duration_ms").Regression {
		t.Fatal("faster run must not regress")
	}
}

func TestCompareHandlesZeroAndMissing(t *testing.T) {
	base := testReport("first_sync", metrics(100))
	base.Scenarios[0].Median.DBGrowthBytes = 0
	base.Scenarios[0].Median.BytesDown = 0
	cur := testReport("first_sync", metrics(100))
	cur.Scenarios[0].Median.DBGrowthBytes = 10
	cur.Scenarios[0].Median.BytesDown = 5

	cmps := Compare(base, cur, DefaultRegressionThresholdPct)
	db := findDelta(t, cmps[0], "db_growth_bytes")
	if db.Comparable || db.Regression {
		t.Fatalf("zero baseline must be non-comparable: %+v", db)
	}

	cur.Scenarios = append(cur.Scenarios, NewScenarioResult("restart_recovery", "进程重启恢复", []Metrics{metrics(50)}, 10))
	cmps = Compare(base, cur, DefaultRegressionThresholdPct)
	if !cmps[1].BaselineMissing {
		t.Fatalf("new scenario should be marked baseline-missing: %+v", cmps[1])
	}
}

func findDelta(t *testing.T, cmp ScenarioComparison, key string) MetricDelta {
	t.Helper()
	for _, d := range cmp.Deltas {
		if d.Key == key {
			return d
		}
	}
	t.Fatalf("metric %q not found in %+v", key, cmp)
	return MetricDelta{}
}

func TestRenderTextColorsRegressions(t *testing.T) {
	base := testReport("first_sync", metrics(100))
	base.Scenarios[0].Median = metrics(100)
	cur := testReport("first_sync", metrics(130))
	cur.Scenarios[0].Median = metrics(130)
	cmps := Compare(base, cur, DefaultRegressionThresholdPct)

	var buf bytes.Buffer
	if err := RenderText(&buf, cur, cmps, TextOptions{Color: true, RegressionThresholdPct: 20, MaxSpreadPct: 10}); err != nil {
		t.Fatalf("RenderText: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "\x1b[31m") || !strings.Contains(out, "回归") {
		t.Fatalf("expected red regression marker, got:\n%s", out)
	}
	if !strings.Contains(out, "首次同步") || !strings.Contains(out, "耗时") {
		t.Fatalf("report missing expected labels:\n%s", out)
	}

	buf.Reset()
	if err := RenderText(&buf, cur, cmps, TextOptions{Color: false, RegressionThresholdPct: 20, MaxSpreadPct: 10}); err != nil {
		t.Fatalf("RenderText(no color): %v", err)
	}
	if strings.Contains(buf.String(), "\x1b[") {
		t.Fatalf("no-color render must not contain ANSI escapes")
	}
}

func TestRenderTextFlagsUnstableScenario(t *testing.T) {
	report := testReport("first_sync", metrics(100))
	report.Scenarios[0] = NewScenarioResult("first_sync", "首次同步",
		[]Metrics{metrics(100), metrics(140), metrics(100)}, 10)
	var buf bytes.Buffer
	if err := RenderText(&buf, report, nil, TextOptions{Color: true, MaxSpreadPct: 10}); err != nil {
		t.Fatalf("RenderText: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "波动超过") {
		t.Fatalf("expected instability warning:\n%s", out)
	}
	if !strings.Contains(out, "\x1b[31m   40.0%\x1b[0m") {
		t.Fatalf("expected spread padded before ANSI wrapping:\n%q", out)
	}
}

func TestWriteReadReportRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "report.json")
	report := testReport("first_sync", metrics(123.4))
	if err := WriteReport(path, report); err != nil {
		t.Fatalf("WriteReport: %v", err)
	}
	got, err := ReadReport(path)
	if err != nil {
		t.Fatalf("ReadReport: %v", err)
	}
	if got.FormatVersion != ReportFormatVersion || len(got.Scenarios) != 1 ||
		got.Scenarios[0].Median.DurationMs != 123.4 {
		t.Fatalf("round trip mismatch: %+v", got)
	}

	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{"format_version":999,"scenarios":[{"name":"x"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadReport(bad); err == nil {
		t.Fatal("expected format version error")
	}
}

func TestWriteComparisonReport(t *testing.T) {
	base := testReport("first_sync", metrics(100))
	base.Scenarios[0].Median = metrics(100)
	cur := testReport("first_sync", metrics(150))
	cur.Scenarios[0].Median = metrics(150)
	comparisons := Compare(base, cur, DefaultRegressionThresholdPct)

	path := filepath.Join(t.TempDir(), "comparison.json")
	if err := WriteComparisonReport(path, &ComparisonReport{
		FormatVersion: ReportFormatVersion,
		GeneratedAt:   time.Now(),
		BaselineLabel: "old",
		CurrentLabel:  "new",
		ThresholdPct:  DefaultRegressionThresholdPct,
		Scenarios:     comparisons,
	}); err != nil {
		t.Fatalf("WriteComparisonReport: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ComparisonReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode comparison: %v", err)
	}
	if len(decoded.Scenarios) != 1 || len(decoded.Scenarios[0].Deltas) == 0 {
		t.Fatalf("comparison report missing deltas: %+v", decoded)
	}
	duration := findDelta(t, decoded.Scenarios[0], "duration_ms")
	if !duration.Regression {
		t.Fatalf("50%% increase should be serialized as a regression: %+v", duration)
	}
}

func TestFormatBytes(t *testing.T) {
	cases := map[int64]string{
		512:           "512 B",
		2048:          "2.0 KiB",
		3 * mib:       "3.00 MiB",
		2 * gib:       "2.00 GiB",
		0:             "0 B",
		-1 * mib:      "-1.00 MiB",
		1536:          "1.5 KiB",
		math.MinInt64: "-8589934592.00 GiB",
	}
	for in, want := range cases {
		if got := FormatBytes(in); got != want {
			t.Fatalf("FormatBytes(%d) = %q, want %q", in, got, want)
		}
	}
}
