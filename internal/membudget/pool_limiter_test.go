//go:build !race

package membudget

import (
	"io"
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/lib/pool"
)

// processRSSBytes reads the resident set size from /proc/self/statm.
func processRSSBytes() (int64, bool) {
	raw, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || pages <= 0 {
		return 0, false
	}
	return pages * int64(os.Getpagesize()), true
}

type zeroSource struct{}

func (zeroSource) Read(p []byte) (int, error) {
	clear(p) // touch every page so RSS reflects the reservation
	return len(p), nil
}

// TestPoolLimiterRSSUnderThreeTasksEightWorkers is the acceptance scenario:
// a 256 MiB budget with 3 tasks x 8 concurrent 64 MiB part buffers must keep
// the process RSS peak within budget + 150 MiB, and every part must complete
// without an error (waiting instead of failing).
func TestPoolLimiterRSSUnderThreeTasksEightWorkers(t *testing.T) {
	baseline, ok := processRSSBytes()
	if !ok {
		t.Skip("RSS is not available on this platform")
	}

	const (
		tasks    = 3
		workers  = 8
		budget   = int64(256) << 20
		chunk    = int64(64) << 20
		headroom = int64(150) << 20
	)

	b := Global()
	previousLimit := b.Limit()
	Configure(256)
	t.Cleanup(func() {
		b.SetLimit(previousLimit)
		debug.SetMemoryLimit(math.MaxInt64)
		InstallRclonePoolLimiter(nil)
	})
	InstallRclonePoolLimiter(b)

	// 1 MiB pages, cache up to 64 pages, matching rclone's global pool shape.
	p := pool.New(time.Minute, 1<<20, 64, false)
	t.Cleanup(p.Flush)

	var peak atomic.Int64
	peak.Store(baseline)
	stop := make(chan struct{})
	var sampler sync.WaitGroup
	sampler.Add(1)
	go func() {
		defer sampler.Done()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if rss, ok := processRSSBytes(); ok {
					for {
						old := peak.Load()
						if rss <= old || peak.CompareAndSwap(old, rss) {
							break
						}
					}
				}
			case <-stop:
				return
			}
		}
	}()

	var (
		wg   sync.WaitGroup
		errs = make(chan error, tasks*workers)
	)
	for task := 0; task < tasks; task++ {
		for worker := 0; worker < workers; worker++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rw := pool.NewRW(p).Reserve(chunk)
				// Fill the part exactly like rclone's multipart uploader does.
				if _, err := io.CopyN(rw, zeroSource{}, chunk); err != nil {
					errs <- err
					_ = rw.Close()
					return
				}
				// Hold the part while the "network send" would run.
				time.Sleep(2 * time.Millisecond)
				if err := rw.Close(); err != nil {
					errs <- err
				}
			}()
		}
	}
	wg.Wait()
	close(stop)
	sampler.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("part upload failed: %v", err)
	}

	stats := b.Stats()
	if stats.TotalWaits == 0 {
		t.Fatal("expected concurrent parts to wait for the budget")
	}
	// Get() charges single pages without waiting (to avoid hold-and-wait
	// deadlocks), so allow a bounded overshoot on top of the hard budget.
	if stats.PeakBytes > budget+(int64(tasks*workers)<<20) {
		t.Fatalf("accounted peak %d exceeds budget plus overshoot", stats.PeakBytes)
	}
	rssPeak := peak.Load()
	// Absolute acceptance bound: the whole process may use budget + 150 MiB.
	limit := budget + headroom
	if rssPeak > limit {
		t.Fatalf("RSS peak %d exceeds budget %d + headroom %d (limit %d)",
			rssPeak, budget, headroom, limit)
	}
	t.Logf("RSS baseline=%d peak=%d limit=%d; budget peak=%d waits=%d",
		baseline, rssPeak, limit, stats.PeakBytes, stats.TotalWaits)
}
