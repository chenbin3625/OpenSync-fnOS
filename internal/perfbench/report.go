package perfbench

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// ReportFormatVersion identifies the JSON report schema. Readers reject
// reports whose version they do not understand so comparisons never silently
// mix incompatible shapes.
const ReportFormatVersion = 1

// Comparison defaults: a metric is flagged as a regression when it grows by
// more than DefaultRegressionThresholdPct, and a scenario is unstable when the
// spread of its measured durations exceeds DefaultMaxDurationSpreadPct.
const (
	DefaultRegressionThresholdPct = 20.0
	DefaultMaxDurationSpreadPct   = 10.0
)

// Metrics is one measured sample of a single benchmark scenario.
type Metrics struct {
	DurationMs    float64 `json:"duration_ms"`
	CPUSeconds    float64 `json:"cpu_seconds"`
	PeakRSSMB     float64 `json:"peak_rss_mb"`
	APIRequests   int64   `json:"api_requests"`
	BytesUp       int64   `json:"bytes_up"`
	BytesDown     int64   `json:"bytes_down"`
	DBGrowthBytes int64   `json:"db_growth_bytes"`
}

// ScenarioResult aggregates all samples of one scenario.
type ScenarioResult struct {
	Name              string    `json:"name"`
	Title             string    `json:"title"`
	Samples           []Metrics `json:"samples"`
	Median            Metrics   `json:"median"`
	DurationSpreadPct float64   `json:"duration_spread_pct"`
	Stable            bool      `json:"stable"`
}

// Environment records the machine and toolchain that produced a report so a
// comparison across versions can be sanity-checked.
type Environment struct {
	GOOS      string `json:"goos"`
	GOARCH    string `json:"goarch"`
	GoVersion string `json:"go_version"`
	NumCPU    int    `json:"num_cpu"`
	Hostname  string `json:"hostname,omitempty"`
}

// Report is the full result of one benchmark invocation.
type Report struct {
	FormatVersion int              `json:"format_version"`
	Label         string           `json:"label,omitempty"`
	GeneratedAt   time.Time        `json:"generated_at"`
	Scale         string           `json:"scale"`
	Dataset       Dataset          `json:"dataset"`
	Runs          int              `json:"runs_per_scenario"`
	Environment   Environment      `json:"environment"`
	Scenarios     []ScenarioResult `json:"scenarios"`
}

// NewScenarioResult computes the per-metric median, duration spread, and
// stability flag for one scenario.
func NewScenarioResult(name, title string, samples []Metrics, maxSpreadPct float64) ScenarioResult {
	cp := make([]Metrics, len(samples))
	copy(cp, samples)
	spread := durationSpreadPct(cp)
	return ScenarioResult{
		Name:              name,
		Title:             title,
		Samples:           cp,
		Median:            medianMetrics(cp),
		DurationSpreadPct: spread,
		Stable:            spread <= maxSpreadPct || len(cp) < 2,
	}
}

func medianMetrics(samples []Metrics) Metrics {
	if len(samples) == 0 {
		return Metrics{}
	}
	durations := make([]float64, len(samples))
	cpu := make([]float64, len(samples))
	rss := make([]float64, len(samples))
	api := make([]float64, len(samples))
	up := make([]float64, len(samples))
	down := make([]float64, len(samples))
	db := make([]float64, len(samples))
	for i, s := range samples {
		durations[i] = s.DurationMs
		cpu[i] = s.CPUSeconds
		rss[i] = s.PeakRSSMB
		api[i] = float64(s.APIRequests)
		up[i] = float64(s.BytesUp)
		down[i] = float64(s.BytesDown)
		db[i] = float64(s.DBGrowthBytes)
	}
	return Metrics{
		DurationMs:    medianFloat(durations),
		CPUSeconds:    medianFloat(cpu),
		PeakRSSMB:     medianFloat(rss),
		APIRequests:   int64(math.Round(medianFloat(api))),
		BytesUp:       int64(math.Round(medianFloat(up))),
		BytesDown:     int64(math.Round(medianFloat(down))),
		DBGrowthBytes: int64(math.Round(medianFloat(db))),
	}
}

func medianFloat(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	cp := make([]float64, len(values))
	copy(cp, values)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 0 {
		return (cp[mid-1] + cp[mid]) / 2
	}
	return cp[mid]
}

// durationSpreadPct returns (max-min)/median*100. Fewer than two samples or a
// zero median yields 0 because stability cannot be assessed.
func durationSpreadPct(samples []Metrics) float64 {
	if len(samples) < 2 {
		return 0
	}
	minV, maxV := samples[0].DurationMs, samples[0].DurationMs
	for _, s := range samples[1:] {
		if s.DurationMs < minV {
			minV = s.DurationMs
		}
		if s.DurationMs > maxV {
			maxV = s.DurationMs
		}
	}
	median := medianFloat(durationValues(samples))
	if median <= 0 {
		return 0
	}
	return (maxV - minV) / median * 100
}

func durationValues(samples []Metrics) []float64 {
	out := make([]float64, len(samples))
	for i, s := range samples {
		out[i] = s.DurationMs
	}
	return out
}

// MetricDef describes one comparable scalar metric.
type MetricDef struct {
	Key   string
	Label string
	Value func(Metrics) float64
	// Format renders the raw value for the text report.
	Format func(float64) string
}

// MetricDefs is the ordered set of metrics compared between reports.
var MetricDefs = []MetricDef{
	{Key: "duration_ms", Label: "耗时", Value: func(m Metrics) float64 { return m.DurationMs }, Format: func(v float64) string { return formatDurationMs(v) }},
	{Key: "cpu_seconds", Label: "CPU 秒", Value: func(m Metrics) float64 { return m.CPUSeconds }, Format: func(v float64) string { return fmt.Sprintf("%.2fs", v) }},
	{Key: "peak_rss_mb", Label: "内存峰值", Value: func(m Metrics) float64 { return m.PeakRSSMB }, Format: func(v float64) string { return fmt.Sprintf("%.1f MB", v) }},
	{Key: "api_requests", Label: "API 请求", Value: func(m Metrics) float64 { return float64(m.APIRequests) }, Format: func(v float64) string { return fmt.Sprintf("%.0f", v) }},
	{Key: "bytes_up", Label: "上传字节", Value: func(m Metrics) float64 { return float64(m.BytesUp) }, Format: func(v float64) string { return FormatBytes(int64(v)) }},
	{Key: "bytes_down", Label: "下载字节", Value: func(m Metrics) float64 { return float64(m.BytesDown) }, Format: func(v float64) string { return FormatBytes(int64(v)) }},
	{Key: "db_growth_bytes", Label: "数据库增长", Value: func(m Metrics) float64 { return float64(m.DBGrowthBytes) }, Format: func(v float64) string { return FormatBytes(int64(v)) }},
}

// MetricDelta is one metric's movement relative to the baseline.
type MetricDelta struct {
	Key        string  `json:"key"`
	Label      string  `json:"label"`
	Baseline   float64 `json:"baseline"`
	Current    float64 `json:"current"`
	DeltaPct   float64 `json:"delta_pct"`
	Comparable bool    `json:"comparable"`
	Regression bool    `json:"regression"`
}

// ScenarioComparison groups deltas for one scenario.
type ScenarioComparison struct {
	Scenario        string        `json:"scenario"`
	Title           string        `json:"title"`
	BaselineMissing bool          `json:"baseline_missing,omitempty"`
	Deltas          []MetricDelta `json:"deltas,omitempty"`
	Regressions     []string      `json:"regressions,omitempty"`
}

// HasRegression reports whether any metric regressed beyond the threshold.
func (c ScenarioComparison) HasRegression() bool {
	for _, d := range c.Deltas {
		if d.Regression {
			return true
		}
	}
	return false
}

// Compare returns metric deltas of current against baseline, matched by
// scenario name. A metric regresses when it grows by more than thresholdPct.
func Compare(baseline, current *Report, thresholdPct float64) []ScenarioComparison {
	if thresholdPct <= 0 {
		thresholdPct = DefaultRegressionThresholdPct
	}
	baseByName := make(map[string]ScenarioResult, len(baseline.Scenarios))
	for _, sc := range baseline.Scenarios {
		baseByName[sc.Name] = sc
	}
	out := make([]ScenarioComparison, 0, len(current.Scenarios))
	for _, cur := range current.Scenarios {
		cmp := ScenarioComparison{Scenario: cur.Name, Title: cur.Title}
		base, ok := baseByName[cur.Name]
		if !ok {
			cmp.BaselineMissing = true
			out = append(out, cmp)
			continue
		}
		for _, def := range MetricDefs {
			baseVal := def.Value(base.Median)
			curVal := def.Value(cur.Median)
			delta := MetricDelta{
				Key:        def.Key,
				Label:      def.Label,
				Baseline:   baseVal,
				Current:    curVal,
				Comparable: baseVal > 0,
			}
			if baseVal > 0 {
				delta.DeltaPct = (curVal - baseVal) / baseVal * 100
				delta.Regression = delta.DeltaPct > thresholdPct
			}
			if delta.Regression {
				cmp.Regressions = append(cmp.Regressions, def.Label)
			}
			cmp.Deltas = append(cmp.Deltas, delta)
		}
		out = append(out, cmp)
	}
	return out
}

// TextOptions controls RenderText.
type TextOptions struct {
	Color                  bool
	RegressionThresholdPct float64
	MaxSpreadPct           float64
}

// RenderText writes a human-readable report to w. Regressions beyond the
// threshold are rendered red (ANSI) when Color is enabled.
func RenderText(w io.Writer, report *Report, comparisons []ScenarioComparison, opts TextOptions) error {
	red := func(s string) string {
		if opts.Color {
			return "\x1b[31m" + s + "\x1b[0m"
		}
		return s
	}

	var werr error
	p := func(format string, args ...any) {
		if werr != nil {
			return
		}
		_, werr = fmt.Fprintf(w, format, args...)
	}

	p("OpenSync 端到端性能基准报告\n")
	if report.Label != "" {
		p("版本/标签: %s\n", report.Label)
	}
	p("生成时间: %s\n", report.GeneratedAt.Local().Format("2006-01-02 15:04:05"))
	p("规模: %s（%s）\n", report.Scale, report.Dataset.Describe())
	p("环境: %s/%s, %d CPU, %s\n", report.Environment.GOOS, report.Environment.GOARCH, report.Environment.NumCPU, report.Environment.GoVersion)
	if report.Environment.Hostname != "" {
		p("主机: %s\n", report.Environment.Hostname)
	}
	p("每个场景运行 %d 次\n\n", report.Runs)

	p("%-22s %4s %12s %8s %10s %12s %10s %12s %12s %12s\n",
		"场景", "样本", "耗时(中位)", "波动", "CPU(秒)", "内存峰值(MB)", "API请求", "上传字节", "下载字节", "数据库增长")

	unstable := make([]string, 0)
	for _, sc := range report.Scenarios {
		spread := fmt.Sprintf("%.1f%%", sc.DurationSpreadPct)
		if !sc.Stable {
			spread = red(spread)
			unstable = append(unstable, sc.Title)
		}
		p("%-22s %4d %12s %8s %10.2f %12.1f %10d %12s %12s %12s\n",
			sc.Title,
			len(sc.Samples),
			formatDurationMs(sc.Median.DurationMs),
			spread,
			sc.Median.CPUSeconds,
			sc.Median.PeakRSSMB,
			sc.Median.APIRequests,
			FormatBytes(sc.Median.BytesUp),
			FormatBytes(sc.Median.BytesDown),
			FormatBytes(sc.Median.DBGrowthBytes),
		)
	}
	if len(unstable) > 0 {
		p("\n%s\n", red(fmt.Sprintf("警告：以下场景连续运行耗时波动超过 %.1f%%：%s",
			opts.MaxSpreadPct, joinTitles(unstable))))
	}

	if len(comparisons) > 0 {
		p("\n与基线对比（回归阈值 %.1f%%，正值为变慢/变多）:\n", opts.RegressionThresholdPct)
		for _, cmp := range comparisons {
			if cmp.BaselineMissing {
				p("\n场景: %s（基线缺少该场景，无法对比）\n", cmp.Title)
				continue
			}
			p("\n场景: %s\n", cmp.Title)
			p("  %-12s %14s %14s %12s\n", "指标", "基线", "本次", "变化")
			for _, d := range cmp.Deltas {
				def := metricDefByKey(d.Key)
				line := fmt.Sprintf("  %-12s %14s %14s %12s",
					d.Label,
					formatMetricValue(def, d.Baseline),
					formatMetricValue(def, d.Current),
					formatDeltaPct(d),
				)
				if d.Regression {
					line = red(line + "  ← 回归")
				} else if !d.Comparable {
					line += "  (基线为 0)"
				}
				p("%s\n", line)
			}
		}
	}
	return werr
}

func metricDefByKey(key string) *MetricDef {
	for i := range MetricDefs {
		if MetricDefs[i].Key == key {
			return &MetricDefs[i]
		}
	}
	return nil
}

func formatMetricValue(def *MetricDef, v float64) string {
	if def == nil || def.Format == nil {
		return fmt.Sprintf("%.2f", v)
	}
	return def.Format(v)
}

func formatDeltaPct(d MetricDelta) string {
	if !d.Comparable {
		if d.Current == 0 {
			return "0.0%"
		}
		return "新增"
	}
	return fmt.Sprintf("%+.1f%%", d.DeltaPct)
}

func joinTitles(titles []string) string {
	out := ""
	for i, t := range titles {
		if i > 0 {
			out += "、"
		}
		out += t
	}
	return out
}

// ComparisonReport is the machine-readable result of comparing two reports.
type ComparisonReport struct {
	FormatVersion int                  `json:"format_version"`
	GeneratedAt   time.Time            `json:"generated_at"`
	BaselineLabel string               `json:"baseline_label,omitempty"`
	CurrentLabel  string               `json:"current_label,omitempty"`
	ThresholdPct  float64              `json:"threshold_pct"`
	Scenarios     []ScenarioComparison `json:"scenarios"`
}

// WriteComparisonReport writes the comparison as indented JSON.
func WriteComparisonReport(path string, r *ComparisonReport) error {
	return writeJSONFile(path, r)
}

func writeJSONFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}
	data = append(data, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create report dir: %w", err)
		}
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write report %s: %w", path, err)
	}
	return nil
}

// WriteReport writes an indented JSON report, creating parent directories as
// needed.
func WriteReport(path string, r *Report) error {
	return writeJSONFile(path, r)
}

// ReadReport loads and validates a JSON report.
func ReadReport(path string) (*Report, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read report %s: %w", path, err)
	}
	var r Report
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("decode report %s: %w", path, err)
	}
	if r.FormatVersion != ReportFormatVersion {
		return nil, fmt.Errorf("report %s has format version %d, want %d",
			path, r.FormatVersion, ReportFormatVersion)
	}
	if len(r.Scenarios) == 0 {
		return nil, fmt.Errorf("report %s contains no scenarios", path)
	}
	return &r, nil
}
