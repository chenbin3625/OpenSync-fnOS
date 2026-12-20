package engine

import (
	"context"
	"errors"
	"hash"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// BandwidthLimiter implements a thread-safe, context-aware token bucket rate limiter
// in bytes/sec that can be shared across concurrent transfers and dynamically reconfigured.
type BandwidthLimiter struct {
	rateBPSAtomic  atomic.Int64
	maxChunkAtomic atomic.Int64

	mu      sync.Mutex
	rateBPS float64
	rateGen uint64
	burst   float64
	tokens  float64
	last    time.Time
	changed chan struct{}
}

// NewBandwidthLimiter creates a limiter capped at kbps KiB/s (<= 0 means unlimited).
func NewBandwidthLimiter(kbps int) *BandwidthLimiter {
	l := &BandwidthLimiter{last: time.Now(), changed: make(chan struct{})}
	l.SetLimitKBps(kbps)
	return l
}

func (e *Executor) refreshBandwidth(ctx context.Context) {
	if e.store == nil || ctx.Err() != nil {
		return
	}
	up, down := e.store.GlobalBandwidthLimits(ctx)
	if ctx.Err() == nil {
		e.globalUpLimiter.SetLimitKBps(up)
		e.globalDownLimiter.SetLimitKBps(down)
	}
}

func (e *Executor) hasActiveTransfers() bool {
	if e.activeRuns.Load() > 0 {
		return true
	}
	return e.progress != nil && e.progress.HasActive()
}

func (e *Executor) followBandwidth(ctx context.Context) {
	e.refreshBandwidth(ctx)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if e.hasActiveTransfers() {
				e.refreshBandwidth(ctx)
			}
		}
	}
}

// SetLimitKBps dynamically updates the bandwidth cap in KiB/s (<= 0 disables throttling).
func (l *BandwidthLimiter) SetLimitKBps(kbps int) {
	if l == nil {
		return
	}
	rateInt := int64(max(0, kbps)) * 1024
	if l.rateBPSAtomic.Load() == rateInt {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rate := float64(rateInt)
	if l.rateBPS == rate {
		return
	}
	if l.changed != nil {
		close(l.changed)
	}
	l.changed = make(chan struct{})
	l.rateGen++
	if rate == 0 {
		l.rateBPS = 0
		l.burst = 0
		l.tokens = 0
		l.rateBPSAtomic.Store(0)
		l.maxChunkAtomic.Store(0)
		return
	}
	burst := rate / 2.0
	if burst < 4096 {
		burst = 4096
	}
	maxBurst := max(256.0*1024.0, rate/10.0)
	if maxBurst > 4*1024*1024 {
		maxBurst = 4 * 1024 * 1024
	}
	if burst > maxBurst {
		burst = maxBurst
	}
	chunk := int64(burst / 2)
	if chunk < 1024 {
		chunk = 1024
	}
	if chunk > 256*1024 {
		chunk = 256 * 1024
	}
	now := time.Now()
	if l.rateBPS == 0 {
		l.tokens = burst
	} else {
		// Clamp negative debt from superseded reservations whose waiters will exit on <-changed.
		l.tokens = max(0, min(burst, l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rateBPS))
	}
	l.rateBPS = rate
	l.burst = burst
	l.last = now
	l.rateBPSAtomic.Store(rateInt)
	l.maxChunkAtomic.Store(chunk)
}

func (l *BandwidthLimiter) maxChunk() int {
	if l == nil {
		return 0
	}
	return int(l.maxChunkAtomic.Load())
}

// WaitN blocks until n bytes of bandwidth quota are available or ctx is cancelled.
func (l *BandwidthLimiter) WaitN(ctx context.Context, n int) error {
	if l == nil || n <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.rateBPSAtomic.Load() <= 0 {
		return nil
	}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for n > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if l.rateBPSAtomic.Load() <= 0 {
			return nil
		}
		l.mu.Lock()
		if l.rateBPS <= 0 {
			l.mu.Unlock()
			return nil
		}
		now := time.Now()
		l.tokens = min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rateBPS)
		l.last = now
		chunk := min(n, int(l.burst))
		// Reserve deficit upfront so concurrent waiters stagger instead of stampeding.
		l.tokens -= float64(chunk)
		if l.tokens >= 0 {
			n -= chunk
			l.mu.Unlock()
			continue
		}
		wait := time.Duration((-l.tokens) / l.rateBPS * float64(time.Second))
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		changed := l.changed
		gen := l.rateGen
		l.mu.Unlock()

		if timer == nil {
			timer = time.NewTimer(wait)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(wait)
		}
		select {
		case <-ctx.Done():
			l.mu.Lock()
			if l.rateGen == gen {
				l.tokens = min(l.burst, l.tokens+float64(chunk))
			}
			l.mu.Unlock()
			return ctx.Err()
		case <-timer.C:
			n -= chunk
		case <-changed:
			l.mu.Lock()
			if l.rateGen == gen {
				l.tokens = min(l.burst, l.tokens+float64(chunk))
			}
			l.mu.Unlock()
		}
	}
	return nil
}

// RateLimitedReader wraps an io.Reader with dual (task + global) token-bucket
// bandwidth caps, context cancellation, optional io.Seeker delegation, and live
// byte progress callbacks.
type RateLimitedReader struct {
	ctx           context.Context
	r             io.Reader
	taskLimiter   *BandwidthLimiter
	globalLimiter *BandwidthLimiter
	onProgress    func(delta int64)

	pos          int64
	highWater    int64
	recordedAlgo provider.HashAlgo
	recordedHex  string
}

var (
	_ io.ReadSeeker                = (*RateLimitedReader)(nil)
	_ provider.UploadSource        = (*RateLimitedReader)(nil)
	_ provider.ContentHashRecorder = (*RateLimitedReader)(nil)
)

// RecordContentHash captures a local content hash computed by a backend that
// bypassed streaming Read via UploadSource.UnthrottledReaderAt.
func (r *RateLimitedReader) RecordContentHash(algo provider.HashAlgo, sum string) {
	if r == nil {
		return
	}
	trimmed := strings.ToLower(strings.TrimSpace(sum))
	if trimmed == "" || algo == "" || algo == provider.HashNone {
		return
	}
	r.recordedAlgo = algo
	r.recordedHex = trimmed
}

func (r *RateLimitedReader) recordedSum(algo provider.HashAlgo) string {
	if r == nil || r.recordedHex == "" || !strings.EqualFold(string(r.recordedAlgo), string(algo)) {
		return ""
	}
	return r.recordedHex
}

// UnthrottledReaderAt returns the underlying io.ReaderAt (e.g. *os.File) when
// available so providers can pre-hash files at full disk speed without consuming
// network bandwidth tokens or skewing transfer progress.
func (r *RateLimitedReader) UnthrottledReaderAt() io.ReaderAt {
	if r == nil {
		return nil
	}
	if ra, ok := r.r.(io.ReaderAt); ok {
		return ra
	}
	return nil
}

// ThrottleBytes consumes n bytes from both task and global bandwidth limiters.
func (r *RateLimitedReader) ThrottleBytes(ctx context.Context, n int) error {
	if r == nil || n <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = r.ctx
	}
	if r.taskLimiter != nil {
		if err := r.taskLimiter.WaitN(ctx, n); err != nil {
			return err
		}
	}
	if r.globalLimiter != nil {
		if err := r.globalLimiter.WaitN(ctx, n); err != nil {
			return err
		}
	}
	return nil
}

// ReportProgress reports delta bytes of actual network transfer progress.
func (r *RateLimitedReader) ReportProgress(delta int64) {
	if r == nil || delta <= 0 || r.onProgress == nil {
		return
	}
	r.onProgress(delta)
}

// NewRateLimitedReader constructs a RateLimitedReader. Any nil limiter is skipped.
func NewRateLimitedReader(
	ctx context.Context,
	r io.Reader,
	taskLimiter *BandwidthLimiter,
	globalLimiter *BandwidthLimiter,
	onProgress func(delta int64),
) *RateLimitedReader {
	return &RateLimitedReader{
		ctx:           ctx,
		r:             r,
		taskLimiter:   taskLimiter,
		globalLimiter: globalLimiter,
		onProgress:    onProgress,
	}
}

func (r *RateLimitedReader) Read(p []byte) (int, error) {
	if r.ctx != nil && r.ctx.Err() != nil {
		return 0, r.ctx.Err()
	}

	buf := p
	if chunk := r.effectiveMaxChunk(); chunk > 0 && len(buf) > chunk {
		buf = buf[:chunk]
	}

	n, err := r.r.Read(buf)
	if n > 0 {
		if r.taskLimiter != nil {
			if werr := r.taskLimiter.WaitN(r.ctx, n); werr != nil {
				return n, werr
			}
		}
		if r.globalLimiter != nil {
			if werr := r.globalLimiter.WaitN(r.ctx, n); werr != nil {
				return n, werr
			}
		}
		r.pos += int64(n)
		if r.pos > r.highWater {
			delta := r.pos - r.highWater
			if delta > int64(n) {
				delta = int64(n)
			}
			r.highWater = r.pos
			if r.onProgress != nil && delta > 0 {
				r.onProgress(delta)
			}
		}
	}
	return n, err
}

// Seek delegates to the underlying io.Seeker when supported, tracking stream
// position so rewinds (e.g. pre-upload hashing before upload) do not double-count
// or distort progress callbacks.
func (r *RateLimitedReader) Seek(offset int64, whence int) (int64, error) {
	seeker, ok := r.r.(io.Seeker)
	if !ok {
		return 0, errors.New("rate limited reader: underlying reader does not implement io.Seeker")
	}
	newPos, err := seeker.Seek(offset, whence)
	if err != nil {
		return newPos, err
	}
	r.pos = newPos
	return newPos, nil
}

// teeReadSeeker wraps an io.ReadSeeker and tees read bytes into a hash.Hash while
// preserving io.ReadSeeker so providers (such as Quark) can pre-hash and rewind
// without spooling to disk.
type teeReadSeeker struct {
	rs           io.ReadSeeker
	h            hash.Hash
	pos          int64
	bytesHashed  int64
	invalidated  bool
	lastSum      []byte
	lastHashed   int64
	recordedAlgo provider.HashAlgo
	recordedHex  string
}

var (
	_ io.ReadSeeker                = (*teeReadSeeker)(nil)
	_ provider.UploadSource        = (*teeReadSeeker)(nil)
	_ provider.ContentHashRecorder = (*teeReadSeeker)(nil)
)

// RecordContentHash captures a local content hash computed by a backend that
// bypassed streaming Read via UploadSource.UnthrottledReaderAt.
func (t *teeReadSeeker) RecordContentHash(algo provider.HashAlgo, sum string) {
	if t == nil {
		return
	}
	trimmed := strings.ToLower(strings.TrimSpace(sum))
	if trimmed == "" || algo == "" || algo == provider.HashNone {
		return
	}
	t.recordedAlgo = algo
	t.recordedHex = trimmed
}

func (t *teeReadSeeker) recordedSum(algo provider.HashAlgo) string {
	if t == nil || t.recordedHex == "" || !strings.EqualFold(string(t.recordedAlgo), string(algo)) {
		return ""
	}
	return t.recordedHex
}

func (t *teeReadSeeker) UnthrottledReaderAt() io.ReaderAt {
	if t == nil {
		return nil
	}
	if src, ok := t.rs.(provider.UploadSource); ok {
		return src.UnthrottledReaderAt()
	}
	if ra, ok := t.rs.(io.ReaderAt); ok {
		return ra
	}
	return nil
}

func (t *teeReadSeeker) ThrottleBytes(ctx context.Context, n int) error {
	if t == nil {
		return nil
	}
	if src, ok := t.rs.(provider.UploadSource); ok {
		return src.ThrottleBytes(ctx, n)
	}
	return nil
}

func (t *teeReadSeeker) ReportProgress(delta int64) {
	if t == nil || delta <= 0 {
		return
	}
	if src, ok := t.rs.(provider.UploadSource); ok {
		src.ReportProgress(delta)
	}
}

func newTeeReadSeeker(rs io.ReadSeeker, h hash.Hash) *teeReadSeeker {
	return &teeReadSeeker{
		rs: rs,
		h:  h,
	}
}

func (t *teeReadSeeker) Read(p []byte) (int, error) {
	n, err := t.rs.Read(p)
	if n > 0 {
		t.pos += int64(n)
		if t.h != nil && !t.invalidated {
			if _, werr := t.h.Write(p[:n]); werr != nil {
				return n, werr
			}
			t.bytesHashed += int64(n)
		}
	}
	return n, err
}

func (t *teeReadSeeker) Seek(offset int64, whence int) (int64, error) {
	prevPos := t.pos
	newPos, err := t.rs.Seek(offset, whence)
	if err != nil {
		return newPos, err
	}
	t.pos = newPos
	if newPos == 0 && t.h != nil {
		if !t.invalidated && t.bytesHashed > 0 {
			t.lastSum = t.h.Sum(nil)
			t.lastHashed = t.bytesHashed
		}
		t.h.Reset()
		t.bytesHashed = 0
		t.invalidated = false
	} else if newPos != prevPos {
		t.invalidated = true
	}
	return newPos, nil
}

// sumBytes returns the raw digest of a complete sequential pass over expectedSize
// bytes, or nil when no such pass happened.
func (t *teeReadSeeker) sumBytes(expectedSize int64) []byte {
	if t == nil || t.h == nil {
		return nil
	}
	if !t.invalidated && t.bytesHashed == expectedSize {
		return t.h.Sum(nil)
	}
	if len(t.lastSum) > 0 && t.lastHashed == expectedSize {
		return t.lastSum
	}
	return nil
}

func (r *RateLimitedReader) effectiveMaxChunk() int {
	tc := r.taskLimiter.maxChunk()
	gc := r.globalLimiter.maxChunk()
	switch {
	case tc > 0 && gc > 0:
		if tc < gc {
			return tc
		}
		return gc
	case tc > 0:
		return tc
	default:
		return gc
	}
}

type progressSample struct {
	at    time.Time
	bytes int64
}

const progressRingSize = 64

type activeTransferState struct {
	taskID     string
	relPath    string
	direction  string
	bytesDone  atomic.Int64
	bytesTotal int64
	startedAt  time.Time

	sampleMu    sync.Mutex
	samples     [progressRingSize]progressSample
	sampleHead  int
	sampleCount int
}

func (st *activeTransferState) pushSample(at time.Time, bytes int64) {
	st.sampleMu.Lock()
	defer st.sampleMu.Unlock()
	if st.sampleCount > 0 {
		lastIdx := (st.sampleHead + st.sampleCount - 1) % progressRingSize
		if at.Sub(st.samples[lastIdx].at) < 50*time.Millisecond {
			st.samples[lastIdx] = progressSample{at: at, bytes: bytes}
			return
		}
	}
	if st.sampleCount < progressRingSize {
		idx := (st.sampleHead + st.sampleCount) % progressRingSize
		st.samples[idx] = progressSample{at: at, bytes: bytes}
		st.sampleCount++
	} else {
		st.samples[st.sampleHead] = progressSample{at: at, bytes: bytes}
		st.sampleHead = (st.sampleHead + 1) % progressRingSize
	}
	cutoff := at.Add(-speedRollingWindow)
	for st.sampleCount > 1 {
		nextIdx := (st.sampleHead + 1) % progressRingSize
		if !st.samples[nextIdx].at.Before(cutoff) {
			break
		}
		st.sampleHead = nextIdx
		st.sampleCount--
	}
}

type taskTransferKey struct {
	taskID    string
	direction string
}

type taskTransferState struct {
	filesDone  int
	filesTotal int
	bytesDone  int64
	bytesTotal int64
}

// TaskTransferBatchItem describes the planned volume of one task/direction batch.
type TaskTransferBatchItem struct {
	Direction string
	Files     int
	Bytes     int64
}

const (
	defaultProgressBroadcastInterval = 500 * time.Millisecond
	speedRollingWindow               = 3 * time.Second
)

// ProgressTracker tracks all active uploads and downloads across tasks, computes
// rolling SpeedBPS and ETASec, and emits throttled transfer.snapshot events.
type ProgressTracker struct {
	events   EventSink
	interval time.Duration

	mu                sync.RWMutex
	active            map[string]*activeTransferState
	batches           map[taskTransferKey]*taskTransferState
	scans             map[string]*TaskScanProgress
	lastScanBroadcast map[string]time.Time
	running           bool
	closed            bool
	stopCh            chan struct{}
	wg                sync.WaitGroup
}

// NewProgressTracker creates a ProgressTracker. Broadcast interval defaults to 500ms.
func NewProgressTracker(events EventSink, interval ...time.Duration) *ProgressTracker {
	iv := defaultProgressBroadcastInterval
	if len(interval) > 0 && interval[0] > 0 {
		iv = interval[0]
	}
	return &ProgressTracker{
		events:            events,
		interval:          iv,
		active:            make(map[string]*activeTransferState),
		batches:           make(map[taskTransferKey]*taskTransferState),
		scans:             make(map[string]*TaskScanProgress),
		lastScanBroadcast: make(map[string]time.Time),
	}
}

// HasActive reports whether at least one transfer is currently in flight.
func (p *ProgressTracker) HasActive() bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	has := len(p.active) > 0
	p.mu.RUnlock()
	return has
}

// Close stops any running broadcast ticker and waits for clean shutdown.
func (p *ProgressTracker) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	if p.running && p.stopCh != nil {
		close(p.stopCh)
		p.running = false
	}
	p.mu.Unlock()
	p.wg.Wait()
}

// StartTransfer registers a new active transfer and returns its tracking ID.
func (p *ProgressTracker) StartTransfer(taskID, relPath, direction string, totalBytes int64) string {
	if p == nil {
		return ""
	}
	id := ulid.Make().String()
	now := time.Now()
	st := &activeTransferState{
		taskID:      taskID,
		relPath:     relPath,
		direction:   direction,
		bytesTotal:  totalBytes,
		startedAt:   now,
		sampleCount: 1,
	}
	st.samples[0] = progressSample{at: now, bytes: 0}

	p.mu.Lock()
	p.active[id] = st
	if !p.running && !p.closed && p.events != nil {
		p.running = true
		p.stopCh = make(chan struct{})
		stopCh := p.stopCh
		p.wg.Add(1)
		go p.broadcastLoop(stopCh)
	}
	p.mu.Unlock()
	return id
}

// BeginTaskBatch registers planned file/byte totals for a task/direction. It is
// replaced on the next run and removed by FinishTaskBatch.
func (p *ProgressTracker) BeginTaskBatch(taskID string, items []TaskTransferBatchItem) {
	if p == nil || taskID == "" || len(items) == 0 {
		return
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	for _, item := range items {
		if item.Direction == "" || (item.Files <= 0 && item.Bytes <= 0) {
			continue
		}
		key := taskTransferKey{taskID: taskID, direction: item.Direction}
		p.batches[key] = &taskTransferState{
			filesTotal: item.Files,
			bytesTotal: item.Bytes,
		}
	}
	events := p.events
	p.mu.Unlock()

	if events != nil {
		events.Broadcast("transfer.snapshot", p.Snapshot())
	}
}

// FinishTaskBatch removes all batch totals for taskID and broadcasts a final
// snapshot so the UI clears completed task progress immediately.
func (p *ProgressTracker) FinishTaskBatch(taskID string) {
	if p == nil || taskID == "" {
		return
	}

	p.mu.Lock()
	for key := range p.batches {
		if key.taskID == taskID {
			delete(p.batches, key)
		}
	}
	events := p.events
	closed := p.closed
	p.mu.Unlock()

	if events != nil && !closed {
		events.Broadcast("transfer.snapshot", p.Snapshot())
	}
}

// CompleteTaskBatch records one successfully completed file for a task batch.
func (p *ProgressTracker) CompleteTaskBatch(taskID, direction string, bytes int64) {
	if p == nil || taskID == "" || direction == "" {
		return
	}

	p.mu.Lock()
	if batch := p.batches[taskTransferKey{taskID: taskID, direction: direction}]; batch != nil {
		batch.filesDone++
		batch.bytesDone += max(0, bytes)
	}
	events := p.events
	emit := len(p.active) == 0 && !p.closed
	p.mu.Unlock()

	if emit && events != nil {
		events.Broadcast("transfer.snapshot", p.Snapshot())
	}
}

// CompleteTransfer atomically removes transferID from active transfers and
// credits its completed bytes to the task batch so snapshots never jump backwards.
func (p *ProgressTracker) CompleteTransfer(transferID, taskID, direction string, bytes int64) {
	if p == nil {
		return
	}
	var emitIdle bool
	p.mu.Lock()
	if transferID != "" {
		delete(p.active, transferID)
	}
	if taskID != "" && direction != "" {
		if batch := p.batches[taskTransferKey{taskID: taskID, direction: direction}]; batch != nil {
			batch.filesDone++
			batch.bytesDone += max(0, bytes)
		}
	}
	if len(p.active) == 0 {
		emitIdle = true
		if p.running && p.stopCh != nil {
			close(p.stopCh)
			p.running = false
		}
	}
	events := p.events
	closed := p.closed
	p.mu.Unlock()

	if emitIdle && events != nil && !closed {
		events.Broadcast("transfer.snapshot", p.Snapshot())
	}
}

// AddBytes records delta bytes transferred for transferID without taking the
// global tracker write lock.
func (p *ProgressTracker) AddBytes(transferID string, delta int64) {
	if p == nil || transferID == "" || delta <= 0 {
		return
	}
	p.mu.RLock()
	st, ok := p.active[transferID]
	p.mu.RUnlock()
	if !ok {
		return
	}
	done := st.bytesDone.Add(delta)
	st.pushSample(time.Now(), done)
}

// FinishTransfer removes transferID from active transfers. When the last active
// transfer finishes, a final zero TransferSnapshot is emitted immediately.
func (p *ProgressTracker) FinishTransfer(transferID string) {
	if p == nil || transferID == "" {
		return
	}
	p.CompleteTransfer(transferID, "", "", 0)
}

// SetScanProgress records live scan/diff progress for a task and emits a
// throttled transfer.snapshot event (immediately on phase transitions).
func (p *ProgressTracker) SetScanProgress(progress TaskScanProgress) {
	if p == nil || progress.TaskID == "" {
		return
	}
	now := time.Now()
	if progress.UpdatedAt == 0 {
		progress.UpdatedAt = now.UnixMilli()
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	prev := p.scans[progress.TaskID]
	emit := prev == nil || prev.Phase != progress.Phase || now.Sub(p.lastScanBroadcast[progress.TaskID]) >= p.interval
	cp := progress
	p.scans[progress.TaskID] = &cp
	if emit {
		p.lastScanBroadcast[progress.TaskID] = now
	}
	events := p.events
	p.mu.Unlock()

	if emit && events != nil {
		events.Broadcast("transfer.snapshot", p.Snapshot())
	}
}

// ClearScanProgress removes scan/diff progress for taskID and broadcasts a
// snapshot immediately when an entry was cleared.
func (p *ProgressTracker) ClearScanProgress(taskID string) {
	if p == nil || taskID == "" {
		return
	}
	p.mu.Lock()
	_, existed := p.scans[taskID]
	delete(p.scans, taskID)
	delete(p.lastScanBroadcast, taskID)
	events := p.events
	closed := p.closed
	p.mu.Unlock()

	if existed && events != nil && !closed {
		events.Broadcast("transfer.snapshot", p.Snapshot())
	}
}

// Snapshot returns an immutable point-in-time TransferSnapshot with rolling SpeedBPS and ETASec.
func (p *ProgressTracker) Snapshot() TransferSnapshot {
	if p == nil {
		return TransferSnapshot{
			Transfers:    []ActiveTransfer{},
			TaskProgress: []TaskTransferProgress{},
			ScanProgress: []TaskScanProgress{},
		}
	}
	now := time.Now()

	p.mu.RLock()
	defer p.mu.RUnlock()

	transfers := make([]ActiveTransfer, 0, len(p.active))
	var uploadBPS, downloadBPS int64
	activeBatchBytes := make(map[taskTransferKey]int64)

	for _, st := range p.active {
		done := st.bytesDone.Load()
		speed := computeRollingSpeed(st, done, now)
		var eta int64
		if speed > 0 && st.bytesTotal > done {
			eta = (st.bytesTotal - done) / speed
			if eta == 0 && st.bytesTotal > done {
				eta = 1
			}
		}

		transfers = append(transfers, ActiveTransfer{
			TaskID:     st.taskID,
			RelPath:    st.relPath,
			Direction:  st.direction,
			BytesDone:  done,
			BytesTotal: st.bytesTotal,
			SpeedBPS:   speed,
			ETASec:     eta,
		})

		switch st.direction {
		case "upload":
			uploadBPS += speed
		case "download":
			downloadBPS += speed
		}
		activeBatchBytes[taskTransferKey{taskID: st.taskID, direction: st.direction}] += done
	}

	sort.Slice(transfers, func(i, j int) bool {
		if transfers[i].TaskID != transfers[j].TaskID {
			return transfers[i].TaskID < transfers[j].TaskID
		}
		if transfers[i].RelPath != transfers[j].RelPath {
			return transfers[i].RelPath < transfers[j].RelPath
		}
		return transfers[i].Direction < transfers[j].Direction
	})

	taskProgress := make([]TaskTransferProgress, 0, len(p.batches))
	for key, batch := range p.batches {
		taskProgress = append(taskProgress, TaskTransferProgress{
			TaskID:     key.taskID,
			Direction:  key.direction,
			FilesDone:  batch.filesDone,
			FilesTotal: batch.filesTotal,
			BytesDone:  batch.bytesDone + activeBatchBytes[key],
			BytesTotal: batch.bytesTotal,
		})
	}
	sort.Slice(taskProgress, func(i, j int) bool {
		if taskProgress[i].TaskID != taskProgress[j].TaskID {
			return taskProgress[i].TaskID < taskProgress[j].TaskID
		}
		return taskProgress[i].Direction < taskProgress[j].Direction
	})

	scanProgress := make([]TaskScanProgress, 0, len(p.scans))
	for _, sc := range p.scans {
		scanProgress = append(scanProgress, *sc)
	}
	sort.Slice(scanProgress, func(i, j int) bool {
		return scanProgress[i].TaskID < scanProgress[j].TaskID
	})

	return TransferSnapshot{
		UploadBPS:    uploadBPS,
		DownloadBPS:  downloadBPS,
		Transfers:    transfers,
		TaskProgress: taskProgress,
		ScanProgress: scanProgress,
	}
}

func (p *ProgressTracker) broadcastLoop(stopCh chan struct{}) {
	defer p.wg.Done()
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			snap := p.Snapshot()
			if len(snap.Transfers) == 0 {
				return
			}
			if p.events != nil {
				p.events.Broadcast("transfer.snapshot", snap)
			}
		}
	}
}

func computeRollingSpeed(st *activeTransferState, bytesDone int64, now time.Time) int64 {
	if bytesDone <= 0 {
		return 0
	}
	st.sampleMu.Lock()
	count := st.sampleCount
	var first, last progressSample
	if count >= 2 {
		first = st.samples[st.sampleHead]
		last = st.samples[(st.sampleHead+count-1)%progressRingSize]
	}
	st.sampleMu.Unlock()
	if count >= 2 {
		// If transfer stalled past window, measure against now so speed decays smoothly.
		endTime := now
		if last.at.After(endTime) {
			endTime = last.at
		}
		if dt := endTime.Sub(first.at).Seconds(); dt >= 0.05 {
			delta := last.bytes - first.bytes
			if delta < 0 {
				delta = 0
			}
			return int64(float64(delta) / dt)
		}
	}
	elapsed := now.Sub(st.startedAt).Seconds()
	if elapsed < 0.05 {
		elapsed = 0.05
	}
	return int64(float64(bytesDone) / elapsed)
}
