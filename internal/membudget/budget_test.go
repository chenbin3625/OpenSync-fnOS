package membudget

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestAcquireReleaseAndStats(t *testing.T) {
	b := New(10)
	ctx := t.Context()

	if err := b.AcquireBytes(ctx, 6); err != nil {
		t.Fatalf("AcquireBytes(6): %v", err)
	}
	if stats := b.Stats(); stats.UsedBytes != 6 || stats.LimitBytes != 10 {
		t.Fatalf("stats after acquire = %+v", stats)
	}
	b.ReleaseBytes(6)
	if stats := b.Stats(); stats.UsedBytes != 0 {
		t.Fatalf("UsedBytes after release = %d, want 0", stats.UsedBytes)
	}
}

func TestAcquireWaitsUntilReleased(t *testing.T) {
	b := New(10)
	ctx := t.Context()
	if err := b.AcquireBytes(ctx, 8); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- b.AcquireBytes(ctx, 4) }()

	select {
	case err := <-done:
		t.Fatalf("second acquire returned before release: %v", err)
	case <-time.After(40 * time.Millisecond):
	}
	if stats := b.Stats(); stats.WaitingRequests != 1 || stats.TotalWaits != 1 {
		t.Fatalf("waiting stats = %+v", stats)
	}

	b.ReleaseBytes(8)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waiter failed: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not resume after release")
	}
	if stats := b.Stats(); stats.UsedBytes != 4 || stats.WaitingRequests != 0 {
		t.Fatalf("stats after wake = %+v", stats)
	}
}

func TestOversizedRequestAdmittedWhenIdle(t *testing.T) {
	b := New(10)
	ctx := t.Context()

	// A single request larger than the whole budget must not deadlock.
	if err := b.AcquireBytes(ctx, 25); err != nil {
		t.Fatalf("oversized acquire: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- b.AcquireBytes(ctx, 1) }()
	select {
	case err := <-done:
		t.Fatalf("request should wait while oversized hold is active: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	b.ReleaseBytes(25)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waiter after oversized release: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not resume after oversized release")
	}
}

func TestAcquireHonorsContextCancellation(t *testing.T) {
	b := New(10)
	if err := b.AcquireBytes(t.Context(), 10); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.AcquireBytes(ctx, 1) }()
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("AcquireBytes error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled acquire did not return")
	}
	if stats := b.Stats(); stats.WaitingRequests != 0 || stats.UsedBytes != 10 {
		t.Fatalf("stats after cancel = %+v", stats)
	}
}

func TestChargeMayExceedLimit(t *testing.T) {
	b := New(10)
	b.ChargeBytes(15)
	if stats := b.Stats(); stats.UsedBytes != 15 {
		t.Fatalf("UsedBytes = %d, want 15", stats.UsedBytes)
	}
	b.ReleaseBytes(15)
	if stats := b.Stats(); stats.UsedBytes != 0 {
		t.Fatalf("UsedBytes after release = %d, want 0", stats.UsedBytes)
	}
}

func TestGetBufferCachesAndReuses(t *testing.T) {
	const mib = int64(1) << 20
	b := New(8 * mib)
	ctx := t.Context()

	first, err := b.GetBuffer(ctx, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	second, err := b.GetBuffer(ctx, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.B) != 4<<20 || len(second.B) != 4<<20 {
		t.Fatalf("buffer lengths = %d, %d", len(first.B), len(second.B))
	}
	first.Release()
	second.Release()

	stats := b.Stats()
	if stats.UsedBytes != 0 || stats.CachedBytes != 8*mib {
		t.Fatalf("stats after release = %+v", stats)
	}

	third, err := b.GetBuffer(ctx, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	if stats := b.Stats(); stats.CachedBytes != 4*mib || stats.UsedBytes != 4*mib {
		t.Fatalf("reuse stats = %+v", stats)
	}
	third.Release()
	b.FlushCache()
	if stats := b.Stats(); stats.CachedBytes != 0 {
		t.Fatalf("cached bytes after flush = %d", stats.CachedBytes)
	}
}

func TestAutoLimitBytes(t *testing.T) {
	const mib = int64(1) << 20
	cases := []struct {
		total int64
		want  int64
	}{
		{total: 0, want: 256 * mib},         // unreadable device memory falls back
		{total: 512 * mib, want: 128 * mib}, // 1/8 is below the 128 MiB floor
		{total: 2 << 30, want: 256 * mib},   // 2 GiB / 8
		{total: 16 << 30, want: 1024 * mib}, // 2 GiB capped to 1 GiB
		{total: 64 << 30, want: 1024 * mib}, // capped
	}
	for _, tc := range cases {
		if got := AutoLimitBytes(tc.total); got != tc.want {
			t.Fatalf("AutoLimitBytes(%d) = %d, want %d", tc.total, got, tc.want)
		}
		if got := AutoLimitBytes(tc.total); got%mib != 0 {
			t.Fatalf("AutoLimitBytes(%d) not MiB aligned: %d", tc.total, got)
		}
	}
}

func TestEffectiveLimitBytes(t *testing.T) {
	const mib = int64(1) << 20
	if got := EffectiveLimitBytes(1); got != MinLimitMB*mib {
		t.Fatalf("EffectiveLimitBytes(1) = %d, want %d", got, MinLimitMB*mib)
	}
	if got := EffectiveLimitBytes(256); got != 256*mib {
		t.Fatalf("EffectiveLimitBytes(256) = %d", got)
	}
	if got := EffectiveLimitBytes(MaxLimitMB + 1000); got != MaxLimitMB*mib {
		t.Fatalf("EffectiveLimitBytes(over max) = %d, want %d", got, MaxLimitMB*mib)
	}
	auto := EffectiveLimitBytes(0)
	if auto < autoMinBytes || auto > autoMaxBytes {
		t.Fatalf("automatic limit %d outside [%d, %d]", auto, autoMinBytes, autoMaxBytes)
	}
}

func TestConfigureGlobal(t *testing.T) {
	base := Global().Limit()
	t.Cleanup(func() {
		Global().SetLimit(base)
		debugSetMemoryLimitMax()
	})

	if got := Configure(256); got != 256<<20 {
		t.Fatalf("Configure(256) = %d", got)
	}
	if got := Global().Limit(); got != 256<<20 {
		t.Fatalf("Global limit = %d, want 256 MiB", got)
	}
	if stats := Global().Stats(); stats.LimitBytes != 256<<20 {
		t.Fatalf("Global stats limit = %d", stats.LimitBytes)
	}
}

// TestBackpressureUnderLoad covers the "budget exhausted means slower, not
// failing" acceptance criterion: every worker eventually gets its buffer, no
// call errors, the peak never exceeds the limit and at least one request waited.
func TestBackpressureUnderLoad(t *testing.T) {
	const (
		mib     = int64(1) << 20
		limit   = 8 * mib
		perBuf  = 2 << 20
		workers = 12
	)
	b := New(limit)
	ctx := t.Context()

	var (
		wg   sync.WaitGroup
		errs = make(chan error, workers)
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf, err := b.GetBuffer(ctx, perBuf)
			if err != nil {
				errs <- err
				return
			}
			time.Sleep(5 * time.Millisecond)
			buf.Release()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("worker error: %v", err)
	}

	stats := b.Stats()
	if stats.PeakBytes > limit {
		t.Fatalf("peak %d exceeded limit %d", stats.PeakBytes, limit)
	}
	if stats.TotalWaits == 0 {
		t.Fatal("expected at least one request to wait for budget")
	}
}

func TestGrantTrimsCacheAndUnlimitedSkipsCache(t *testing.T) {
	const mib = int64(1) << 20
	b := New(8 * mib)
	ctx := t.Context()

	b1, err := b.GetBuffer(ctx, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := b.GetBuffer(ctx, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	b1.Release()
	b2.Release()

	if stats := b.Stats(); stats.CachedBytes != 8*mib {
		t.Fatalf("cached = %d, want %d", stats.CachedBytes, 8*mib)
	}

	if err := b.AcquireBytes(ctx, 3*mib); err != nil {
		t.Fatal(err)
	}
	if stats := b.Stats(); stats.UsedBytes+stats.CachedBytes > 8*mib {
		t.Fatalf("used+cached = %d exceeded limit %d after AcquireBytes", stats.UsedBytes+stats.CachedBytes, 8*mib)
	}

	b.ChargeBytes(2 * mib)
	if stats := b.Stats(); stats.UsedBytes+stats.CachedBytes > 8*mib {
		t.Fatalf("used+cached = %d exceeded limit %d after ChargeBytes", stats.UsedBytes+stats.CachedBytes, 8*mib)
	}
	b.ReleaseBytes(5 * mib)

	b.mu.Lock()
	b.free = nil
	b.cached = 0
	b.mu.Unlock()

	unlimited := New(0)
	u, err := unlimited.GetBuffer(ctx, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	u.Release()
	if stats := unlimited.Stats(); stats.CachedBytes != 0 {
		t.Fatalf("unlimited budget cached %d bytes, want 0", stats.CachedBytes)
	}
}

func TestCacheEvictsStaleEntryOnlyAndClearsSlice(t *testing.T) {
	const mib = int64(1) << 20
	b := New(8 * mib)
	ctx := t.Context()

	oldBuf, err := b.GetBuffer(ctx, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	newBuf, err := b.GetBuffer(ctx, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	oldBuf.Release()
	newBuf.Release()

	b.mu.Lock()
	b.free[0].storedAt = time.Now().Add(-cacheIdleFlush - time.Second)
	b.evictExpiredLocked(time.Now())
	remaining := len(b.free)
	b.mu.Unlock()

	if remaining != 1 {
		t.Fatalf("remaining cached entries = %d, want 1", remaining)
	}
	if stats := b.Stats(); stats.CachedBytes != 2*mib {
		t.Fatalf("cached = %d, want %d", stats.CachedBytes, 2*mib)
	}

	reused, err := b.GetBuffer(ctx, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	freeNil := b.free == nil
	b.mu.Unlock()
	if !freeNil {
		t.Fatal("expected b.free to be nil when empty")
	}
	reused.Release()
	b.FlushCache()
}
