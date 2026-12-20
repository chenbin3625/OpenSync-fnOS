//go:build e2e_bench

// Command perfbench runs the opt-in end-to-end performance benchmark. It is
// excluded from normal builds by the e2e_bench build tag:
//
//	go run -tags e2e_bench ./cmd/perfbench --scale=ci --runs=3 --out=perf-report.json
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/perfbench"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		scale         = flag.String("scale", perfbench.ScaleFull, "规模预设：full（5 GiB / 100 MiB / 10000×1 MiB）、ci、smoke")
		largeSize     = flag.String("large-size", "", "覆盖大文件大小，例如 5GiB；留空使用预设")
		mediumSize    = flag.String("medium-size", "", "覆盖中文件大小，例如 100MiB；留空使用预设")
		smallCount    = flag.Int("small-count", -1, "覆盖小文件数量；负数使用预设")
		smallSize     = flag.String("small-size", "", "覆盖单个小文件大小，例如 1MiB；留空使用预设")
		runs          = flag.Int("runs", 1, "每个场景连续运行次数；验收波动性请使用 3")
		scenarios     = flag.String("scenarios", "", "逗号分隔的场景名；留空运行全部")
		label         = flag.String("label", "dev", "报告标签，例如版本号 v0.21.0")
		out           = flag.String("out", "perf-report.json", "JSON 报告输出路径")
		baseline      = flag.String("baseline", "", "上一版本报告路径；提供后输出回归对比")
		compareOut    = flag.String("compare-out", "", "回归对比 JSON 输出路径；留空则只在控制台展示")
		threshold     = flag.Float64("threshold", perfbench.DefaultRegressionThresholdPct, "回归阈值（百分比），超过时标红")
		maxSpread     = flag.Float64("max-spread", perfbench.DefaultMaxDurationSpreadPct, "连续运行耗时波动上限（百分比）")
		timeout       = flag.Duration("timeout", 0, "单次同步超时；0 表示按规模自动选择")
		noColor       = flag.Bool("no-color", false, "禁用 ANSI 红色标记")
		keepTemp      = flag.Bool("keep-temp", false, "保留临时数据目录（调试用）")
		allowUnstable = flag.Bool("allow-unstable", false, "耗时波动超限时仍以 0 退出")
		list          = flag.Bool("list-scenarios", false, "列出所有场景后退出")
	)
	flag.Parse()

	if *list {
		fmt.Println("可用场景：")
		for _, name := range perfbench.ScenarioNames() {
			fmt.Printf("  %s\n", name)
		}
		return nil
	}

	ds, err := perfbench.DatasetForScale(*scale)
	if err != nil {
		return err
	}
	if *largeSize != "" {
		if ds.LargeBytes, err = perfbench.ParseByteSize(*largeSize); err != nil {
			return fmt.Errorf("解析 --large-size: %w", err)
		}
	}
	if *mediumSize != "" {
		if ds.MediumBytes, err = perfbench.ParseByteSize(*mediumSize); err != nil {
			return fmt.Errorf("解析 --medium-size: %w", err)
		}
	}
	if *smallCount >= 0 {
		ds.SmallCount = *smallCount
	}
	if *smallSize != "" {
		if ds.SmallBytes, err = perfbench.ParseByteSize(*smallSize); err != nil {
			return fmt.Errorf("解析 --small-size: %w", err)
		}
	}
	if err := ds.Validate(); err != nil {
		return err
	}

	runTimeout := *timeout
	if runTimeout <= 0 {
		runTimeout = defaultRunTimeout(*scale, ds)
	}

	// Load and validate the baseline before the long benchmark run so a typo
	// does not waste minutes of measurement.
	var base *perfbench.Report
	if *baseline != "" {
		var err error
		base, err = perfbench.ReadReport(*baseline)
		if err != nil {
			return err
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), notifySignals()...)
	defer stop()

	report, err := perfbench.Run(ctx, perfbench.Options{
		Scale:                *scale,
		Dataset:              ds,
		Runs:                 *runs,
		Scenarios:            splitList(*scenarios),
		Label:                *label,
		RunTimeout:           runTimeout,
		MaxDurationSpreadPct: *maxSpread,
		KeepTemp:             *keepTemp,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, format+"\n", args...)
		},
	})
	if err != nil {
		return err
	}

	if err := perfbench.WriteReport(*out, report); err != nil {
		return err
	}

	var comparisons []perfbench.ScenarioComparison
	if base != nil {
		if base.Dataset != report.Dataset || base.Scale != report.Scale {
			fmt.Fprintf(os.Stderr, "警告：基线与本次的规模不同（基线 %s，本次 %s），对比结果仅供参考\n",
				base.Scale, report.Scale)
		}
		if base.Runs != report.Runs {
			fmt.Fprintf(os.Stderr, "警告：基线与本次每场景运行次数不同（基线 %d，本次 %d）\n", base.Runs, report.Runs)
		}
		comparisons = perfbench.Compare(base, report, *threshold)
		if *compareOut != "" {
			if err := perfbench.WriteComparisonReport(*compareOut, &perfbench.ComparisonReport{
				FormatVersion: perfbench.ReportFormatVersion,
				GeneratedAt:   time.Now(),
				BaselineLabel: base.Label,
				CurrentLabel:  report.Label,
				ThresholdPct:  *threshold,
				Scenarios:     comparisons,
			}); err != nil {
				return err
			}
			fmt.Printf("回归对比 JSON 已写入 %s\n", *compareOut)
		}
	}

	opts := perfbench.TextOptions{
		Color:                  !*noColor && stdoutIsTerminal(),
		RegressionThresholdPct: *threshold,
		MaxSpreadPct:           *maxSpread,
	}
	if err := perfbench.RenderText(os.Stdout, report, comparisons, opts); err != nil {
		return err
	}
	fmt.Printf("\nJSON 报告已写入 %s\n", *out)

	regressions := 0
	for _, cmp := range comparisons {
		if cmp.HasRegression() {
			regressions++
		}
	}
	if regressions > 0 {
		fmt.Printf("发现 %d 个场景存在超过 %.1f%% 的指标回归（已在报告中标红）\n", regressions, *threshold)
	}

	if !*allowUnstable {
		unstable := make([]string, 0)
		for _, sc := range report.Scenarios {
			if !sc.Stable {
				unstable = append(unstable, fmt.Sprintf("%s(%.1f%%)", sc.Title, sc.DurationSpreadPct))
			}
		}
		if len(unstable) > 0 {
			return fmt.Errorf("耗时波动超过 %.1f%%：%s（可用 --allow-unstable 忽略）",
				*maxSpread, strings.Join(unstable, "、"))
		}
	}
	return nil
}

func splitList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// defaultRunTimeout keeps the 5 GiB scenario usable on slow disks while still
// giving CI-sized runs a short failure window.
func defaultRunTimeout(scale string, ds perfbench.Dataset) time.Duration {
	if scale == perfbench.ScaleFull || ds.LargeBytes >= 1<<30 {
		return 90 * time.Minute
	}
	return 15 * time.Minute
}

func stdoutIsTerminal() bool {
	info, err := os.Stdout.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
