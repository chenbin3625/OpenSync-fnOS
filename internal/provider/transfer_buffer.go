package provider

import (
	"context"

	"github.com/chenbin3625/OpenSync-fnOS/internal/membudget"
)

// AcquireTransferBuffer allocates n bytes charged against the process-wide
// transfer memory budget, waiting while the budget is exhausted. This is the
// allocation path for part-sized buffers in native uploaders; rclone's pools
// are routed through the same budget at startup.
//
// The returned release function must be called once the buffer is no longer
// used. Callers should keep buffers for one part at a time so concurrency
// naturally backs off when memory is tight instead of failing.
func AcquireTransferBuffer(ctx context.Context, n int) ([]byte, func(), error) {
	if n <= 0 {
		return nil, func() {}, nil
	}
	buf, err := membudget.Global().GetBuffer(ctx, n)
	if err != nil {
		return nil, nil, err
	}
	return buf.B, buf.Release, nil
}
