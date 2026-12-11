// Package membudget implements a process-wide byte budget for transfer buffers.
//
// Upload part buffers from every driver draw from one Budget so many tasks,
// high concurrency and large parts cannot add up past the configured limit.
// When the budget is exhausted callers wait (FIFO) instead of failing.
//
// Deadlock rules:
//   - A single request larger than the limit is admitted once nothing else is
//     held, so oversized parts slow down but never hang.
//   - A context marked with WithHeld already owns budget; further requests on
//     it are charged without waiting so hold-and-wait cycles cannot form.
package membudget

import (
	"container/list"
	"context"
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

// Budget is a resizable byte semaphore with a reuse cache for large buffers.
// The zero value is not usable; call New.
type Budget struct {
	mu         sync.Mutex
	limit      int64 // <= 0 means unlimited
	used       int64
	peak       int64
	cached     int64
	free       [][]byte // reusable buffers, oldest first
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
	w := &waiter{n: n, ready: make(chan struct{})}
	elem := b.waiters.PushBack(w)
	b.waitBytes += n
	b.totalWaits++
	b.mu.Unlock()

	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		b.mu.Lock()
		select {
		case <-w.ready:
			// Granted while we were cancelled: give it back.
			b.used -= n
			b.notifyLocked()
		default:
			isFront := b.waiters.Front() == elem
			b.waiters.Remove(elem)
			b.waitBytes -= n
			if isFront {
				b.notifyLocked()
			}
		}
		b.mu.Unlock()
		return ctx.Err()
	}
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

type heldKey struct{}

// WithHeld marks ctx as already holding budget. Requests made with the
// returned context are charged without waiting.
func WithHeld(ctx context.Context) context.Context {
	return context.WithValue(ctx, heldKey{}, true)
}

func isHeld(ctx context.Context) bool {
	held, _ := ctx.Value(heldKey{}).(bool)
	return held
}

func (b *Budget) charge(ctx context.Context, n int64) error {
	if isHeld(ctx) {
		b.ChargeBytes(n)
		return nil
	}
	return b.AcquireBytes(ctx, n)
}

// Lease is a byte reservation without a buffer. Release is idempotent.
type Lease struct {
	b    *Budget
	n    int64
	once sync.Once
}

// Reserve charges n bytes and returns a Lease that must be released.
func (b *Budget) Reserve(ctx context.Context, n int64) (*Lease, error) {
	if err := b.charge(ctx, n); err != nil {
		return nil, err
	}
	return &Lease{b: b, n: n}, nil
}

// Release returns the reserved bytes.
func (l *Lease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() { l.b.ReleaseBytes(l.n) })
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
	if err := b.charge(ctx, int64(size)); err != nil {
		return nil, err
	}
	buf := b.takeCached(size)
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
		b.mu.Lock()
		b.used -= buf.charge
		if b.used < 0 {
			b.used = 0
		}
		if len(buf.buf) >= cacheMinBytes && (b.limit <= 0 || b.used+b.cached+int64(len(buf.buf)) <= b.limit) {
			b.free = append(b.free, buf.buf)
			b.cached += int64(len(buf.buf))
			b.scheduleFlushLocked()
		}
		b.notifyLocked()
		b.mu.Unlock()
		buf.B, buf.buf = nil, nil
	})
}

// takeCached returns the smallest cached buffer that holds size bytes and is
// at most twice as large, or nil. Reusing buffers keeps the Go heap from
// filling with garbage part buffers between GC cycles. A reused buffer that
// is larger than size is charged in full; that memory already exists in the
// cache, so the extra charge does not wait. When a fresh allocation is
// needed, cached buffers are dropped so used+cached stays within the limit.
// The caller has already been charged size bytes.
func (b *Budget) takeCached(size int) []byte {
	if size < cacheMinBytes {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	best := -1
	for i, buf := range b.free {
		if len(buf) >= size && len(buf) <= 2*size && (best < 0 || len(buf) < len(b.free[best])) {
			best = i
		}
	}
	if best >= 0 {
		buf := b.free[best]
		b.free = append(b.free[:best], b.free[best+1:]...)
		b.cached -= int64(len(buf))
		b.grantLocked(int64(len(buf) - size))
		return buf
	}
	b.trimCacheLocked()
	return nil
}

// trimCacheLocked drops the oldest cached buffers until used+cached fits the limit.
func (b *Budget) trimCacheLocked() {
	if b.limit <= 0 {
		return
	}
	for len(b.free) > 0 && b.used+b.cached > b.limit {
		b.cached -= int64(len(b.free[0]))
		b.free[0] = nil
		b.free = b.free[1:]
	}
}

func (b *Budget) scheduleFlushLocked() {
	if b.flushTimer == nil {
		b.flushTimer = time.AfterFunc(cacheIdleFlush, b.FlushCache)
		return
	}
	b.flushTimer.Reset(cacheIdleFlush)
}

// FlushCache drops all cached buffers.
func (b *Budget) FlushCache() {
	b.mu.Lock()
	clear(b.free)
	b.free = nil
	b.cached = 0
	b.mu.Unlock()
}
