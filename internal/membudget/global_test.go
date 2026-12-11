package membudget

import (
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"runtime/metrics"
	"testing"
)

func currentRuntimeMemoryLimit() int64 {
	samples := []metrics.Sample{{Name: "/gc/gomemlimit:bytes"}}
	metrics.Read(samples)
	return int64(samples[0].Value.Uint64())
}

func debugSetMemoryLimitMax() {
	debug.SetMemoryLimit(math.MaxInt64)
}

func TestReadMemTotal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meminfo")
	content := "MemFree:  2048 kB\nMemTotal:       1048576 kB\nBuffers:  0 kB\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := readMemTotal(path), int64(1)<<30; got != want {
		t.Fatalf("readMemTotal = %d, want %d", got, want)
	}
	if got := readMemTotal(filepath.Join(t.TempDir(), "missing")); got != 0 {
		t.Fatalf("readMemTotal(missing) = %d, want 0", got)
	}
}

func TestRuntimeMemoryLimitConfigured(t *testing.T) {
	previousLimit := Global().Limit()
	t.Cleanup(func() {
		Global().SetLimit(previousLimit)
		debugSetMemoryLimitMax()
	})

	Configure(256)
	if got, want := currentRuntimeMemoryLimit(), int64(256)<<20+runtimeHeadroomBytes; got != want {
		t.Fatalf("runtime memory limit = %d, want %d", got, want)
	}
	Configure(MinLimitMB)
	if got, want := currentRuntimeMemoryLimit(), minRuntimeMemoryLimit; got != want {
		t.Fatalf("small budget runtime memory limit = %d, want floor %d", got, want)
	}
}
