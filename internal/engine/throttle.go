package engine

import (
	"context"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"sort"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// BandwidthLimiter implements a thread-safe, context-aware token bucket rate limiter
// in bytes/sec that can be shared across concurrent transfers and dynamically reconfigured.
type BandwidthLimiter struct {
	mu      sync.Mutex
	rateBPS float64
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

func (e *Executor) followBandwidth(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		e.refreshBandwidth(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// SetLimitKBps dynamically updates the bandwidth cap in KiB/s (<= 0 disables throttling).
func (l *BandwidthLimiter) SetLimitKBps(kbps int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rate := float64(max(0, kbps)) * 1024
	if l.rateBPS == rate {
		return
	}
	if l.changed != nil {
		close(l.changed)
	}
	l.changed = make(chan struct{})
	if rate == 0 {
		l.rateBPS = 0
		l.burst = 0
		l.tokens = 0
		return
	}
	burst := rate / 2.0
	if burst < 4096 {
		burst = 4096
	}
	if burst > 256*1024 {
		burst = 256 * 1024
	}
	now := time.Now()
	if l.rateBPS == 0 {
		l.tokens = burst
	} else {
		l.tokens = min(burst, l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rateBPS)
	}
	l.rateBPS = rate
	l.burst = burst
	l.last = now
}

// LimitBPS returns the current limit in bytes/sec (0 if unlimited).
func (l *BandwidthLimiter) LimitBPS() int64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return int64(l.rateBPS)
}

func (l *BandwidthLimiter) maxChunk() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rateBPS <= 0 {
		return 0
	}
	chunk := int(l.burst / 2)
	if chunk < 1024 {
		chunk = 1024
	}
	if chunk > 32*1024 {
		chunk = 32 * 1024
	}
	return chunk
}

// WaitN blocks until n bytes of bandwidth quota are available or ctx is cancelled.
func (l *BandwidthLimiter) WaitN(ctx context.Context, n int) error {
	if l == nil || n <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for n > 0 {
		if err := ctx.Err(); err != nil {
			return err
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
		if l.tokens >= float64(chunk) {
			l.tokens -= float64(chunk)
			n -= chunk
			l.mu.Unlock()
			continue
		}
		wait := time.Duration((float64(chunk) - l.tokens) / l.rateBPS * float64(time.Second))
		changed := l.changed
		l.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-changed:
		}
		timer.Stop()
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

	pos       int64
	highWater int64
}

var (
	_ io.ReadSeeker         = (*RateLimitedReader)(nil)
	_ provider.UploadSource = (*RateLimitedReader)(nil)
)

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
	rs          io.ReadSeeker
	h           hash.Hash
	pos         int64
	bytesHashed int64
	invalidated bool
	lastSum     []byte
	lastHashed  int64
}

var (
	_ io.ReadSeeker         = (*teeReadSeeker)(nil)
	_ provider.UploadSource = (*teeReadSeeker)(nil)
)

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

// SumHex returns the hex-encoded digest for a complete read of expectedSize bytes,
// preserving the digest captured before a Seek(0, io.SeekStart) rewind if the
// provider short-circuited (e.g. rapid upload) without re-reading the stream.
func (t *teeReadSeeker) SumHex(expectedSize int64) string {
	if sum := t.sumBytes(expectedSize); sum != nil {
		return hex.EncodeToString(sum)
	}
	return ""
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

type activeTransferState struct {
	taskID     string
	relPath    string
	direction  string
	bytesDone  int64
	bytesTotal int64
	startedAt  time.Time
	samples    []progressSample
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

	mu      sync.Mutex
	active  map[string]*activeTransferState
	batches map[taskTransferKey]*taskTransferState
	running bool
	closed  bool
	stopCh  chan struct{}
	wg      sync.WaitGroup
}

// NewProgressTracker creates a ProgressTracker. Broadcast interval defaults to 500ms.
func NewProgressTracker(events EventSink, interval ...time.Duration) *ProgressTracker {
	iv := defaultProgressBroadcastInterval
	if len(interval) > 0 && interval[0] > 0 {
		iv = interval[0]
	}
	return &ProgressTracker{
		events:   events,
		interval: iv,
		active:   make(map[string]*activeTransferState),
		batches:  make(map[taskTransferKey]*taskTransferState),
	}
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

	p.mu.Lock()
	p.active[id] = &activeTransferState{
		taskID:     taskID,
		relPath:    relPath,
		direction:  direction,
		bytesTotal: totalBytes,
		startedAt:  now,
		samples:    []progressSample{{at: now, bytes: 0}},
	}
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

// AddBytes records delta bytes transferred for transferID.
func (p *ProgressTracker) AddBytes(transferID string, delta int64) {
	if p == nil || transferID == "" || delta <= 0 {
		return
	}
	now := time.Now()

	p.mu.Lock()
	st, ok := p.active[transferID]
	if ok {
		st.bytesDone += delta
		// Record rolling sample (coalesce sub-50ms bursts to keep slice compact).
		if n := len(st.samples); n > 0 && now.Sub(st.samples[n-1].at) < 50*time.Millisecond {
			st.samples[n-1] = progressSample{at: now, bytes: st.bytesDone}
		} else {
			st.samples = append(st.samples, progressSample{at: now, bytes: st.bytesDone})
		}
		// Prune samples older than rolling window while retaining at least one anchor.
		cutoff := now.Add(-speedRollingWindow)
		trim := 0
		for trim+1 < len(st.samples) && st.samples[trim+1].at.Before(cutoff) {
			trim++
		}
		if trim > 0 {
			st.samples = st.samples[trim:]
		}
	}
	p.mu.Unlock()
}

// FinishTransfer removes transferID from active transfers. When the last active
// transfer finishes, a final zero TransferSnapshot is emitted immediately.
func (p *ProgressTracker) FinishTransfer(transferID string) {
	if p == nil || transferID == "" {
		return
	}

	var emitIdle bool
	p.mu.Lock()
	delete(p.active, transferID)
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

// Snapshot returns an immutable point-in-time TransferSnapshot with rolling SpeedBPS and ETASec.
func (p *ProgressTracker) Snapshot() TransferSnapshot {
	if p == nil {
		return TransferSnapshot{Transfers: []ActiveTransfer{}, TaskProgress: []TaskTransferProgress{}}
	}
	now := time.Now()

	p.mu.Lock()
	defer p.mu.Unlock()

	transfers := make([]ActiveTransfer, 0, len(p.active))
	var uploadBPS, downloadBPS int64
	activeBatchBytes := make(map[taskTransferKey]int64)

	for _, st := range p.active {
		speed := computeRollingSpeed(st, now)
		var eta int64
		if speed > 0 && st.bytesTotal > st.bytesDone {
			eta = (st.bytesTotal - st.bytesDone) / speed
			if eta == 0 && st.bytesTotal > st.bytesDone {
				eta = 1
			}
		}

		transfers = append(transfers, ActiveTransfer{
			TaskID:     st.taskID,
			RelPath:    st.relPath,
			Direction:  st.direction,
			BytesDone:  st.bytesDone,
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
		activeBatchBytes[taskTransferKey{taskID: st.taskID, direction: st.direction}] += st.bytesDone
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

	return TransferSnapshot{
		UploadBPS:    uploadBPS,
		DownloadBPS:  downloadBPS,
		Transfers:    transfers,
		TaskProgress: taskProgress,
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

func computeRollingSpeed(st *activeTransferState, now time.Time) int64 {
	if st.bytesDone <= 0 {
		return 0
	}
	if len(st.samples) >= 2 {
		first := st.samples[0]
		last := st.samples[len(st.samples)-1]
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
	return int64(float64(st.bytesDone) / elapsed)
}
