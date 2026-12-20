//go:build e2e_bench

package perfbench

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"
)

// Options configures one benchmark invocation.
type Options struct {
	Scale                string
	Dataset              Dataset
	Runs                 int
	Scenarios            []string
	Label                string
	RunTimeout           time.Duration
	MaxDurationSpreadPct float64
	KeepTemp             bool
	Logf                 func(format string, args ...any)
}

// Run executes every selected scenario, repeated Runs times, and returns a
// report. Each sample gets a fresh data directory, SQLite store, and WebDAV
// server so state never leaks between measurements.
func Run(ctx context.Context, opts Options) (*Report, error) {
	if opts.Runs <= 0 {
		opts.Runs = 1
	}
	if opts.RunTimeout <= 0 {
		opts.RunTimeout = 30 * time.Minute
	}
	if opts.MaxDurationSpreadPct <= 0 {
		opts.MaxDurationSpreadPct = DefaultMaxDurationSpreadPct
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if err := opts.Dataset.Validate(); err != nil {
		return nil, fmt.Errorf("invalid dataset: %w", err)
	}
	defs, err := selectScenarios(opts.Scenarios)
	if err != nil {
		return nil, err
	}

	report := &Report{
		FormatVersion: ReportFormatVersion,
		Label:         opts.Label,
		GeneratedAt:   time.Now(),
		Scale:         opts.Scale,
		Dataset:       opts.Dataset,
		Runs:          opts.Runs,
		Environment:   currentEnvironment(),
	}

	for si, def := range defs {
		ds := opts.Dataset
		if def.Dataset != nil {
			ds = def.Dataset(opts.Dataset)
		}
		if err := ds.Validate(); err != nil {
			return nil, fmt.Errorf("场景 %s 数据集无效: %w", def.Title, err)
		}
		samples := make([]Metrics, 0, opts.Runs)
		for ri := 0; ri < opts.Runs; ri++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			opts.Logf("运行场景 %s（%d/%d，第 %d/%d 次）…", def.Title, si+1, len(defs), ri+1, opts.Runs)
			sample, err := runOne(ctx, def, ds, opts)
			if err != nil {
				return nil, fmt.Errorf("场景 %s 第 %d 次运行失败: %w", def.Title, ri+1, err)
			}
			opts.Logf("  完成：耗时 %s，动态 API 请求 %d，上传 %s，下载 %s，CPU %.2fs，内存峰值 %.1f MB，数据库增长 %s",
				formatDurationMs(sample.DurationMs), sample.APIRequests,
				FormatBytes(sample.BytesUp), FormatBytes(sample.BytesDown),
				sample.CPUSeconds, sample.PeakRSSMB, FormatBytes(sample.DBGrowthBytes))
			samples = append(samples, sample)
		}
		report.Scenarios = append(report.Scenarios,
			NewScenarioResult(def.Name, def.Title, samples, opts.MaxDurationSpreadPct))
	}
	return report, nil
}

func runOne(ctx context.Context, def scenarioDef, ds Dataset, opts Options) (Metrics, error) {
	root, err := os.MkdirTemp("", "opensync-perfbench-*")
	if err != nil {
		return Metrics{}, fmt.Errorf("create temp dir: %w", err)
	}
	if opts.KeepTemp {
		opts.Logf("  临时目录保留在 %s", root)
	} else {
		defer os.RemoveAll(root)
	}

	env, err := newBenchEnv(ctx, root, opts.RunTimeout)
	if err != nil {
		return Metrics{}, err
	}
	defer env.close()

	if def.Prepare != nil {
		if err := def.Prepare(ctx, env, ds); err != nil {
			return Metrics{}, fmt.Errorf("准备阶段: %w", err)
		}
	}

	dbStart := env.dbBytes()
	counterStart := env.dav.counters()
	samp := startSampler()
	measureErr := def.Measure(ctx, env, ds)
	sample := samp.stop()

	counters := env.dav.counters()
	sample.APIRequests = counters.Requests - counterStart.Requests
	sample.BytesUp = counters.BytesUp - counterStart.BytesUp
	sample.BytesDown = counters.BytesDown - counterStart.BytesDown
	sample.DBGrowthBytes = env.dbBytes() - dbStart

	if measureErr != nil {
		return Metrics{}, measureErr
	}
	return sample, nil
}

func selectScenarios(names []string) ([]scenarioDef, error) {
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		wanted[name] = true
	}
	if len(wanted) == 0 {
		out := make([]scenarioDef, len(scenarioDefs))
		copy(out, scenarioDefs)
		return out, nil
	}
	known := make(map[string]bool, len(scenarioDefs))
	for _, def := range scenarioDefs {
		known[def.Name] = true
	}
	for name := range wanted {
		if !known[name] {
			return nil, fmt.Errorf("未知场景 %q，可选: %s", name, strings.Join(ScenarioNames(), ", "))
		}
	}
	out := make([]scenarioDef, 0, len(wanted))
	for _, def := range scenarioDefs {
		if wanted[def.Name] {
			out = append(out, def)
		}
	}
	return out, nil
}

func currentEnvironment() Environment {
	host, _ := os.Hostname()
	return Environment{
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
		GoVersion: runtime.Version(),
		NumCPU:    runtime.NumCPU(),
		Hostname:  host,
	}
}
