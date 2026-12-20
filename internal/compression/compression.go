// Package compression defines task-level client-side compression settings that
// map directly onto rclone's compress remote options.
package compression

import (
	"fmt"
	"strings"
)

const (
	ModeGzip = "gzip"
	ModeZstd = "zstd"

	levelAuto = 0
)

// Normalize validates the user-supplied mode/level pair and returns the values
// persisted on the task. A level of 0 means "use the backend default" and is
// resolved by EffectiveLevel when the rclone compress section is built.
func Normalize(enabled bool, mode string, level int) (string, int, error) {
	if !enabled {
		return "", 0, nil
	}
	normalized := strings.ToLower(strings.TrimSpace(mode))
	if normalized == "" {
		normalized = ModeGzip
	}
	switch normalized {
	case ModeGzip:
		if level == levelAuto || level == -2 || level == -1 || (level >= 1 && level <= 9) {
			return normalized, level, nil
		}
		return "", 0, fmt.Errorf("gzip compression level must be 0 (auto), -2, -1, or 1-9, got %d", level)
	case ModeZstd:
		if level >= levelAuto && level <= 4 {
			return normalized, level, nil
		}
		return "", 0, fmt.Errorf("zstd compression level must be 0 (auto) or 1-4, got %d", level)
	default:
		return "", 0, fmt.Errorf("unsupported compression mode %q: supported modes are gzip and zstd", mode)
	}
}

// EffectiveLevel returns the concrete rclone level for a normalized mode.
// rclone's own defaults are gzip -1 and zstd 2.
func EffectiveLevel(mode string, level int) int {
	if level != levelAuto {
		return level
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case ModeZstd:
		return 2
	default:
		return -1
	}
}

// DisplayName returns a short human-readable description for task details.
func DisplayName(mode string, level int) string {
	normalized := strings.ToLower(strings.TrimSpace(mode))
	if normalized == "" {
		return ""
	}
	return fmt.Sprintf("%s (level %d)", normalized, EffectiveLevel(normalized, level))
}
