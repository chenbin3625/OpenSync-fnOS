// Package membudget implements a process-wide byte budget for transfer buffers.
//
// Upload part buffers from every driver draw from one Budget so many tasks,
// high concurrency and large parts cannot add up past the configured limit.
// When the budget is exhausted callers wait (FIFO) instead of failing.
//
// Deadlock rules:
//   - A single request larger than the limit is admitted once nothing else is
//     held, so oversized parts slow down but never hang.
//   - ChargeBytes charges without waiting for hold-and-wait paths where
//     waiting could deadlock.
package membudget

import (
	"container/list"
	"context"
	"slices"
	"sync"
	"time"
)

const (
	// cacheMinBytes is the smallest buffer kept for reuse. Smaller buffers are
	// cheap to allocate and would only fragment the cache.
	cacheMinBytes = 1 << 20
	// cacheIdleFlush drops cached buffers after this long without activity so
	// memory goes back to the Go runtime once transfers stop.
	cacheIdleFlush = 30 * time.Second
)

type cachedBuf struct {
	buf      []byte
	storedAt time.Time
}

// Budget is a resizable byte semaphore with a reuse cache for large buffers.
// The zero value is not usable; call New.
type Budget struct {
	mu         sync.Mutex
	limit      int64 // <= 0 means unlimited
	used       int64
	peak       int64
	cached     int64
	free       []cachedBuf // reusable buffers, oldest first
	waiters    list.List
	waitBytes  int64
	totalWaits int64
	flushTimer *time.Timer
}

type waiter struct {
	n     int64
	ready chan struct{}
}

// Stats is a point-in-time view of a Budget.
type Stats struct {
	LimitBytes      int64 `json:"limit_bytes"`
	UsedBytes       int64 `json:"used_bytes"`
	PeakBytes       int64 `json:"peak_bytes"`
	CachedBytes     int64 `json:"cached_bytes"`
	WaitingRequests int   `json:"waiting_requests"`
	WaitingBytes    int64 `json:"waiting_bytes"`
	TotalWaits      int64 `json:"total_waits"`
}

// New returns a Budget with the given byte limit (<= 0 means unlimited).
func New(limit int64) *Budget {
	return &Budget{limit: limit}
}

// SetLimit changes the limit at runtime and admits waiters that now fit.
func (b *Budget) SetLimit(limit int64) {
	b.mu.Lock()
	b.limit = limit
	b.trimCacheLocked()
	b.notifyLocked()
	b.mu.Unlock()
}

// Limit returns the current byte limit.
func (b *Budget) Limit() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limit
}

// Stats returns current usage counters.
func (b *Budget) Stats() Stats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return Stats{
		LimitBytes:      b.limit,
		UsedBytes:       b.used,
		PeakBytes:       b.peak,
		CachedBytes:     b.cached,
		WaitingRequests: b.waiters.Len(),
		WaitingBytes:    b.waitBytes,
		TotalWaits:      b.totalWaits,
	}
}

// fits reports whether n more bytes may be granted now. A request is always
// admitted when nothing is held, so a request larger than the limit cannot
// deadlock.
func (b *Budget) fitsLocked(n int64) bool {
	return b.limit <= 0 || b.used == 0 || b.used+n <= b.limit
}

func (b *Budget) grantLocked(n int64) {
	b.used += n
	if b.used > b.peak {
		b.peak = b.used
	}
	b.trimCacheLocked()
}

func (b *Budget) notifyLocked() {
	for {
		front := b.waiters.Front()
		if front == nil {
			return
		}
		w := front.Value.(*waiter)
		if !b.fitsLocked(w.n) {
			// FIFO: a large request at the head is not starved by smaller ones.
			return
		}
		b.grantLocked(w.n)
		b.waitBytes -= w.n
		b.waiters.Remove(front)
		close(w.ready)
	}
}

func (b *Budget) enqueueWaiterLocked(n int64) (*waiter, *list.Element) {
	w := &waiter{n: n, ready: make(chan struct{})}
	elem := b.waiters.PushBack(w)
	b.waitBytes += n
	b.totalWaits++
	return w, elem
}

func (b *Budget) awaitWaiter(ctx context.Context, w *waiter, elem *list.Element) error {
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		b.mu.Lock()
		select {
		case <-w.ready:
			// Granted while we were cancelled: give it back.
			b.used -= w.n
			if b.used < 0 {
				b.used = 0
			}
			b.notifyLocked()
		default:
			isFront := b.waiters.Front() == elem
			b.waiters.Remove(elem)
			b.waitBytes -= w.n
			if isFront {
				b.notifyLocked()
			}
		}
		b.mu.Unlock()
		return ctx.Err()
	}
}

// AcquireBytes charges n bytes, waiting while the budget is exhausted.
// It returns ctx.Err() if ctx ends first; nothing is charged in that case.
func (b *Budget) AcquireBytes(ctx context.Context, n int64) error {
	if n <= 0 {
		return nil
	}
	b.mu.Lock()
	if b.waiters.Len() == 0 && b.fitsLocked(n) {
		b.grantLocked(n)
		b.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		b.mu.Unlock()
		return err
	}
	w, elem := b.enqueueWaiterLocked(n)
	b.mu.Unlock()
	return b.awaitWaiter(ctx, w, elem)
}

// ChargeBytes charges n bytes without waiting. Usage may exceed the limit;
// use it only where waiting could deadlock.
func (b *Budget) ChargeBytes(n int64) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	b.grantLocked(n)
	b.mu.Unlock()
}

// ReleaseBytes returns n bytes charged by AcquireBytes or ChargeBytes.
func (b *Budget) ReleaseBytes(n int64) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	b.used -= n
	if b.used < 0 {
		b.used = 0
	}
	b.notifyLocked()
	b.mu.Unlock()
}

// Buffer is a budgeted byte slice. B has the requested length. Callers must
// not use B after Release. Release is idempotent.
type Buffer struct {
	B      []byte
	b      *Budget
	buf    []byte // full allocation, len == charged size
	charge int64
	once   sync.Once
}

// roundSize returns the charged and allocated size for a request of n bytes.
// Large buffers are rounded up to 1 MiB so parts of one file share a class.
func roundSize(n int) int {
	if n < cacheMinBytes {
		return n
	}
	return (n + cacheMinBytes - 1) / cacheMinBytes * cacheMinBytes
}

// GetBuffer waits for budget and returns a buffer of length n.
func (b *Budget) GetBuffer(ctx context.Context, n int) (*Buffer, error) {
	if n <= 0 {
		return &Buffer{B: []byte{}}, nil
	}
	size := roundSize(n)
	var buf []byte
	b.mu.Lock()
	if b.waiters.Len() == 0 && b.fitsLocked(int64(size)) {
		b.used += int64(size)
		if b.used > b.peak {
			b.peak = b.used
		}
		buf = b.takeCachedLocked(size)
		if buf == nil {
			b.trimCacheLocked()
		}
		b.mu.Unlock()
	} else {
		if err := ctx.Err(); err != nil {
			b.mu.Unlock()
			return nil, err
		}
		w, elem := b.enqueueWaiterLocked(int64(size))
		b.mu.Unlock()
		if err := b.awaitWaiter(ctx, w, elem); err != nil {
			return nil, err
		}
		b.mu.Lock()
		buf = b.takeCachedLocked(size)
		b.mu.Unlock()
	}
	if buf == nil {
		buf = make([]byte, size)
	}
	return &Buffer{B: buf[:n], b: b, buf: buf, charge: int64(len(buf))}, nil
}

// Release returns the buffer to the budget and, when there is room, keeps it
// for reuse.
func (buf *Buffer) Release() {
	if buf == nil || buf.b == nil {
		return
	}
	buf.once.Do(func() {
		b := buf.b
		now := time.Now()
		b.mu.Lock()
		b.used -= buf.charge
		if b.used < 0 {
			b.used = 0
		}
		b.evictExpiredLocked(now)
		if b.limit > 0 && len(buf.buf) >= cacheMinBytes && b.used+b.cached+int64(len(buf.buf)) <= b.limit {
			b.free = append(b.free, cachedBuf{buf: buf.buf, storedAt: now})
			b.cached += int64(len(buf.buf))
			b.scheduleFlushLocked(now)
		}
		b.notifyLocked()
		b.mu.Unlock()
		buf.B, buf.buf = nil, nil
	})
}

// takeCachedLocked returns the smallest unexpired cached buffer that holds size
// bytes and is at most twice as large, or nil. The caller must hold b.mu and
// must already have charged size bytes.
func (b *Budget) takeCachedLocked(size int) []byte {
	if size < cacheMinBytes || len(b.free) == 0 {
		return nil
	}
	b.evictExpiredLocked(time.Now())
	best := -1
	for i, entry := range b.free {
		if len(entry.buf) >= size && len(entry.buf) <= 2*size && (best < 0 || len(entry.buf) < len(b.free[best].buf)) {
			best = i
		}
	}
	if best >= 0 {
		buf := b.free[best].buf
		b.free = slices.Delete(b.free, best, best+1)
		if len(b.free) == 0 {
			b.free = nil
			if b.flushTimer != nil {
				b.flushTimer.Stop()
			}
		}
		b.cached -= int64(len(buf))
		if extra := int64(len(buf) - size); extra > 0 {
			b.grantLocked(extra)
		}
		return buf
	}
	b.trimCacheLocked()
	return nil
}

// evictExpiredLocked drops cached buffers that have been idle for at least cacheIdleFlush.
func (b *Budget) evictExpiredLocked(now time.Time) {
	drop := 0
	for drop < len(b.free) && now.Sub(b.free[drop].storedAt) >= cacheIdleFlush {
		b.cached -= int64(len(b.free[drop].buf))
		drop++
	}
	if drop > 0 {
		b.free = slices.Delete(b.free, 0, drop)
		if len(b.free) == 0 {
			b.free = nil
			if b.flushTimer != nil {
				b.flushTimer.Stop()
			}
		}
	}
}

// trimCacheLocked drops the oldest cached buffers until used+cached fits the limit,
// or drops all cached buffers when the budget is unlimited.
func (b *Budget) trimCacheLocked() {
	if len(b.free) == 0 {
		return
	}
	if b.limit <= 0 {
		clear(b.free)
		b.free = nil
		b.cached = 0
		if b.flushTimer != nil {
			b.flushTimer.Stop()
		}
		return
	}
	drop := 0
	for drop < len(b.free) && b.used+b.cached > b.limit {
		b.cached -= int64(len(b.free[drop].buf))
		drop++
	}
	if drop > 0 {
		b.free = slices.Delete(b.free, 0, drop)
		if len(b.free) == 0 {
			b.free = nil
			if b.flushTimer != nil {
				b.flushTimer.Stop()
			}
		}
	}
}

func (b *Budget) scheduleFlushLocked(now time.Time) {
	if len(b.free) == 0 {
		return
	}
	wait := cacheIdleFlush - now.Sub(b.free[0].storedAt)
	if wait < 0 {
		wait = 0
	}
	if b.flushTimer == nil {
		b.flushTimer = time.AfterFunc(wait, b.flushExpired)
		return
	}
	b.flushTimer.Reset(wait)
}

func (b *Budget) flushExpired() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.free) == 0 {
		return
	}
	now := time.Now()
	b.evictExpiredLocked(now)
	if len(b.free) > 0 && b.flushTimer != nil {
		wait := cacheIdleFlush - now.Sub(b.free[0].storedAt)
		if wait <= 0 {
			wait = time.Millisecond
		}
		b.flushTimer.Reset(wait)
	}
}

// FlushCache drops all cached buffers.
func (b *Budget) FlushCache() {
	b.mu.Lock()
	clear(b.free)
	b.free = nil
	b.cached = 0
	if b.flushTimer != nil {
		b.flushTimer.Stop()
	}
	b.mu.Unlock()
}
