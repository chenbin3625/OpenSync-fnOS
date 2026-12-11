//go:build e2e_bench

package perfbench

import (
	"math"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"time"
)

// sampler tracks wall time, process CPU time, and peak resident memory for a
// single scenario. Resident memory is sampled because /proc RSS has no peak
// counter that can be reset per scenario.
type sampler struct {
	start     procSample
	startedAt time.Time
	peakRSS   atomic.Uint64
	stopCh    chan struct{}
	doneCh    chan struct{}
}

func startSampler() *sampler {
	// Release retained heap from the previous scenario so peak RSS reflects
	// this scenario rather than the high-water mark of the whole process.
	runtime.GC()
	debug.FreeOSMemory()

	s := &sampler{
		start:     readProcSample(),
		startedAt: time.Now(),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	s.peakRSS.Store(s.start.rssBytes)

	go func() {
		defer close(s.doneCh)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopCh:
				return
			case <-ticker.C:
				if rss := readProcSample().rssBytes; rss > s.peakRSS.Load() {
					s.peakRSS.Store(rss)
				}
			}
		}
	}()
	return s
}

func (s *sampler) stop() Metrics {
	close(s.stopCh)
	<-s.doneCh

	end := readProcSample()
	if end.rssBytes > s.peakRSS.Load() {
		s.peakRSS.Store(end.rssBytes)
	}
	cpu := end.cpuSeconds - s.start.cpuSeconds
	if cpu < 0 {
		cpu = 0
	}
	return Metrics{
		DurationMs: float64(time.Since(s.startedAt).Microseconds()) / 1000,
		CPUSeconds: cpu,
		PeakRSSMB:  math.Round(float64(s.peakRSS.Load())/float64(mib)*10) / 10,
	}
}
