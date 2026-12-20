//go:build e2e_bench && linux

package perfbench

import (
	"io"
	"os"
	"syscall"
)

var osPageSize = uint64(os.Getpagesize())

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
	f, err := os.Open("/proc/self/statm")
	if err != nil {
		return 0
	}
	var buf [128]byte
	n, err := f.Read(buf[:])
	_ = f.Close()
	if n <= 0 || (err != nil && err != io.EOF) {
		return 0
	}
	pages, ok := parseSecondUint(buf[:n])
	if !ok {
		return 0
	}
	return pages * osPageSize
}

func parseSecondUint(data []byte) (uint64, bool) {
	isSpace := func(b byte) bool {
		return b == ' ' || b == '\t' || b == '\n' || b == '\r'
	}
	i := 0
	for i < len(data) && isSpace(data[i]) {
		i++
	}
	for i < len(data) && !isSpace(data[i]) {
		i++
	}
	for i < len(data) && isSpace(data[i]) {
		i++
	}
	var val uint64
	digits := 0
	for i < len(data) && data[i] >= '0' && data[i] <= '9' {
		val = val*10 + uint64(data[i]-'0')
		i++
		digits++
	}
	return val, digits > 0
}
