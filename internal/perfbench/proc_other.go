//go:build e2e_bench && !linux

package perfbench

import (
	"runtime"
)

type procSample struct {
	cpuSeconds float64
	rssBytes   uint64
}

// readProcSample is a portable fallback: CPU time is unavailable and resident
// memory is approximated by the Go heap. Linux is the primary benchmark host.
func readProcSample() procSample {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return procSample{cpuSeconds: 0, rssBytes: ms.HeapAlloc}
}
