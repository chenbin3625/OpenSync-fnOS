package perfbench

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Scale presets. "full" matches the documented acceptance scale (a 5 GiB
// large file, a 100 MiB medium file, and 10,000 x 1 MiB small files); "ci"
// and "smoke" shrink every dimension so the benchmark can run on CI.
const (
	ScaleFull  = "full"
	ScaleCI    = "ci"
	ScaleSmoke = "smoke"
)

const (
	gib = int64(1) << 30
	mib = int64(1) << 20
	kib = int64(1) << 10
)

// Dataset describes the synthetic file corpus generated for a benchmark.
type Dataset struct {
	LargeBytes  int64 `json:"large_bytes"`
	MediumBytes int64 `json:"medium_bytes"`
	SmallCount  int   `json:"small_count"`
	SmallBytes  int64 `json:"small_bytes"`
}

// DatasetForScale returns the preset corpus for a scale name.
func DatasetForScale(scale string) (Dataset, error) {
	switch strings.ToLower(strings.TrimSpace(scale)) {
	case ScaleFull, "":
		return Dataset{LargeBytes: 5 * gib, MediumBytes: 100 * mib, SmallCount: 10000, SmallBytes: 1 * mib}, nil
	case ScaleCI:
		return Dataset{LargeBytes: 128 * mib, MediumBytes: 8 * mib, SmallCount: 400, SmallBytes: 64 * kib}, nil
	case ScaleSmoke:
		return Dataset{LargeBytes: 8 * mib, MediumBytes: 1 * mib, SmallCount: 40, SmallBytes: 16 * kib}, nil
	default:
		return Dataset{}, fmt.Errorf("unknown scale %q (want full, ci, or smoke)", scale)
	}
}

// Validate rejects negative or inconsistent dimensions.
func (d Dataset) Validate() error {
	switch {
	case d.LargeBytes < 0:
		return fmt.Errorf("large file size must be >= 0, got %d", d.LargeBytes)
	case d.MediumBytes < 0:
		return fmt.Errorf("medium file size must be >= 0, got %d", d.MediumBytes)
	case d.SmallCount < 0:
		return fmt.Errorf("small file count must be >= 0, got %d", d.SmallCount)
	case d.SmallBytes < 0:
		return fmt.Errorf("small file size must be >= 0, got %d", d.SmallBytes)
	}
	return nil
}

// TotalBytes is the nominal payload size of the corpus.
func (d Dataset) TotalBytes() int64 {
	return d.LargeBytes + d.MediumBytes + int64(d.SmallCount)*d.SmallBytes
}

// Describe renders the corpus dimensions for logs and reports.
func (d Dataset) Describe() string {
	parts := make([]string, 0, 3)
	if d.LargeBytes > 0 {
		parts = append(parts, "大文件 "+FormatBytes(d.LargeBytes))
	}
	if d.MediumBytes > 0 {
		parts = append(parts, "中文件 "+FormatBytes(d.MediumBytes))
	}
	if d.SmallCount > 0 {
		parts = append(parts, fmt.Sprintf("小文件 %d × %s", d.SmallCount, FormatBytes(d.SmallBytes)))
	}
	if len(parts) == 0 {
		return "空数据集"
	}
	return strings.Join(parts, "，")
}

// ParseByteSize parses sizes such as "5GiB", "100MiB", "1.5 GB", or a plain
// byte count. Both KB/MB/GB and KiB/MiB/GiB use 1024-based multipliers.
func ParseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	upper := strings.ToUpper(s)
	multiplier := int64(1)
	units := []struct {
		suffix string
		value  int64
	}{
		{"GIB", gib}, {"GB", gib}, {"G", gib},
		{"MIB", mib}, {"MB", mib}, {"M", mib},
		{"KIB", kib}, {"KB", kib}, {"K", kib},
		{"B", 1},
	}
	for _, u := range units {
		if strings.HasSuffix(upper, u.suffix) {
			multiplier = u.value
			s = strings.TrimSpace(s[:len(s)-len(u.suffix)])
			break
		}
	}
	if s == "" {
		return 0, fmt.Errorf("size %q is missing a number", raw)
	}
	value, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("parse size %q: %w", raw, err)
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, fmt.Errorf("size %q is out of range", raw)
	}
	scaled := math.Round(value * float64(multiplier))
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) || scaled >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("size %q is out of range", raw)
	}
	return int64(scaled), nil
}

// FormatBytes renders a byte count with binary units.
func FormatBytes(n int64) string {
	sign := ""
	var mag uint64
	if n < 0 {
		sign = "-"
		mag = uint64(-(n + 1)) + 1
	} else {
		mag = uint64(n)
	}
	switch {
	case mag >= uint64(gib):
		return fmt.Sprintf("%s%.2f GiB", sign, float64(mag)/float64(gib))
	case mag >= uint64(mib):
		return fmt.Sprintf("%s%.2f MiB", sign, float64(mag)/float64(mib))
	case mag >= uint64(kib):
		return fmt.Sprintf("%s%.1f KiB", sign, float64(mag)/float64(kib))
	default:
		return fmt.Sprintf("%s%d B", sign, mag)
	}
}

func formatDurationMs(ms float64) string {
	switch {
	case ms >= 60000:
		return fmt.Sprintf("%.1f min", ms/60000)
	case ms >= 1000:
		return fmt.Sprintf("%.2f s", ms/1000)
	default:
		return fmt.Sprintf("%.1f ms", ms)
	}
}
