//go:build e2e_bench && !linux

package perfbench

import "runtime/metrics"

type procSample struct {
	cpuSeconds float64
	rssBytes   uint64
}

// readProcSample is a portable fallback: CPU time is unavailable and resident
// memory is approximated by the Go heap via runtime/metrics to avoid STW pauses.
func readProcSample() procSample {
	return procSample{cpuSeconds: 0, rssBytes: readRSSBytes()}
}

func readRSSBytes() uint64 {
	var samples [1]metrics.Sample
	samples[0].Name = "/memory/classes/heap/objects:bytes"
	metrics.Read(samples[:])
	if samples[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return samples[0].Value.Uint64()
}
