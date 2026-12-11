package membudget

import (
	"context"

	"github.com/rclone/rclone/lib/pool"
)

// InstallRclonePoolLimiter routes rclone's global buffer pools through b, so
// multipart part buffers, chunked readers and async read-ahead all share the
// same process-wide budget as native provider buffers.
//
// Call it once at startup, before transfers begin. InstallRclonePoolLimiter(nil)
// restores rclone's default behaviour (tests use this to isolate themselves).
func InstallRclonePoolLimiter(b *Budget) {
	if b == nil {
		pool.SetMemoryLimiter(nil)
		return
	}
	pool.SetMemoryLimiter(&pool.MemoryLimiter{
		// The pool API carries no context, so a waiting transfer cannot be
		// cancelled here. Parts release their pages promptly, so waits stay
		// bounded in practice.
		Acquire: func(n int64) error { return b.AcquireBytes(context.Background(), n) },
		Charge:  b.ChargeBytes,
		Release: b.ReleaseBytes,
	})
}
