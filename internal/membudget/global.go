package membudget

import (
	"bufio"
	"os"
	stdpath "path"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
)

const (
	mib = int64(1) << 20

	// MinLimitMB and MaxLimitMB bound a user-configured budget.
	MinLimitMB = 64
	MaxLimitMB = 65536

	// autoFraction is the share of device memory used when no budget is set.
	autoFraction = 8
	autoMinBytes = 128 * mib
	autoMaxBytes = 1024 * mib
	// fallbackBytes is used when device memory cannot be read.
	fallbackBytes = 256 * mib

	// runtimeHeadroomBytes is how much memory the rest of the process may use
	// on top of the transfer budget before Go's soft memory limit makes the GC
	// work harder. Without it an allocation burst lets the heap goal reach
	// roughly twice the live buffer set before the first collection.
	runtimeHeadroomBytes = 96 * mib
	// minRuntimeMemoryLimit keeps very small transfer budgets from forcing the
	// runtime into constant GC cycles; the app still needs room to run.
	minRuntimeMemoryLimit = 256 * mib
)

var (
	globalOnce sync.Once
	global     *Budget
)

// Global returns the process-wide transfer budget. Until Configure is called
// it uses the automatic default for this device.
func Global() *Budget {
	globalOnce.Do(func() {
		global = New(AutoLimitBytes(SystemMemoryBytes()))
	})
	return global
}

// Configure applies a configured budget in MiB to the global budget. Zero or
// a negative value selects the automatic default. It returns the effective
// limit in bytes.
//
// It also installs a Go soft memory limit of budget + headroom so the runtime
// keeps the whole-process heap close to the transfer budget instead of letting
// GC overshoot to roughly twice the live buffer size.
func Configure(limitMB int) int64 {
	limit := EffectiveLimitBytes(limitMB)
	Global().SetLimit(limit)
	runtimeLimit := limit + runtimeHeadroomBytes
	if runtimeLimit < minRuntimeMemoryLimit {
		runtimeLimit = minRuntimeMemoryLimit
	}
	debug.SetMemoryLimit(runtimeLimit)
	return limit
}

// EffectiveLimitBytes resolves a configured MiB value to bytes, applying the
// automatic default for values <= 0 and clamping to [MinLimitMB, MaxLimitMB].
func EffectiveLimitBytes(limitMB int) int64 {
	if limitMB <= 0 {
		return AutoLimitBytes(SystemMemoryBytes())
	}
	limitMB = min(max(limitMB, MinLimitMB), MaxLimitMB)
	return int64(limitMB) * mib
}

// AutoLimitBytes returns the default budget for a device with total bytes of
// memory: one eighth, clamped to [128 MiB, 1 GiB].
func AutoLimitBytes(total int64) int64 {
	if total <= 0 {
		return fallbackBytes
	}
	limit := total / autoFraction
	limit = min(max(limit, autoMinBytes), autoMaxBytes)
	return limit / mib * mib
}

// SystemMemoryBytes returns the memory available to this process: the
// cgroup limit when one is set, otherwise MemTotal. It returns 0 if neither
// can be read.
func SystemMemoryBytes() int64 {
	total := readMemTotal("/proc/meminfo")
	if limit := readCgroupLimit(); limit > 0 && (total <= 0 || limit < total) {
		return limit
	}
	return total
}

func readMemTotal(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return 0
			}
			return kb * 1024
		}
	}
	return 0
}

func readCgroupLimit() int64 {
	return readCgroupLimitFrom("/sys/fs/cgroup", "/proc/self/cgroup")
}

func readCgroupLimitFrom(cgroupRoot, procCgroupPath string) int64 {
	root := filepath.Clean(cgroupRoot)
	var best int64
	consider := func(p string) {
		if n := readMemoryLimitFile(p); n > 0 && (best <= 0 || n < best) {
			best = n
		}
	}

	if rel := readCgroupV2Path(procCgroupPath); rel != "" {
		cur := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
		for {
			r, err := filepath.Rel(root, cur)
			if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
				break
			}
			consider(filepath.Join(cur, "memory.max"))
			if cur == root {
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	consider(filepath.Join(root, "memory.max"))
	if best == 0 {
		consider(filepath.Join(root, "memory", "memory.limit_in_bytes"))
	}
	return best
}

func readCgroupV2Path(procCgroupPath string) string {
	f, err := os.Open(procCgroupPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "0::") {
			continue
		}
		p := strings.TrimSpace(strings.TrimPrefix(line, "0::"))
		if !strings.HasPrefix(p, "/") {
			return ""
		}
		return stdpath.Clean(p)
	}
	return ""
}

func readMemoryLimitFile(path string) int64 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	value := strings.TrimSpace(string(raw))
	if value == "" || value == "max" {
		return 0
	}
	n, err := strconv.ParseInt(value, 10, 64)
	// cgroup v1 reports a huge number when unlimited.
	if err != nil || n <= 0 || n >= 1<<60 {
		return 0
	}
	return n
}
