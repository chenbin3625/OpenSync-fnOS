//go:build e2e_bench && linux

package perfbench

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

type procSample struct {
	cpuSeconds float64
	rssBytes   uint64
}

// readProcSample reads process-wide CPU time and resident memory.
func readProcSample() procSample {
	var ru syscall.Rusage
	cpu := 0.0
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil {
		cpu = float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6 +
			float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
	}
	return procSample{cpuSeconds: cpu, rssBytes: readRSSBytes()}
}

func readRSSBytes() uint64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return pages * uint64(os.Getpagesize())
}
