package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const CapacityErrorCode = "SPACE_INSUFFICIENT"

var ErrInsufficientSpace = errors.New(CapacityErrorCode)

func IsInsufficientSpace(err error) bool {
	return errors.Is(err, ErrInsufficientSpace) || errors.Is(err, syscall.ENOSPC) ||
		errors.Is(err, syscall.EDQUOT) || errors.Is(err, provider.ErrQuotaExceeded)
}

type TransferSpaceStore interface {
	GlobalTransferSpace(context.Context) (localReserve, cloudReserve int64)
}

type CapacityReading struct {
	AvailableBytes *int64 `json:"available_bytes"`
	ReservedBytes  int64  `json:"reserved_bytes"`
	Reason         string `json:"reason,omitempty"`
}

type TransferCapacity struct {
	Download CapacityReading `json:"download"`
	Spool    CapacityReading `json:"spool"`
	Cloud    CapacityReading `json:"cloud"`
}

const (
	localReserveChunkBytes int64 = 4 << 20 // 4 MiB coarse growth chunk
	localConsumeFlushBytes int64 = 2 << 20 // 2 MiB consume flush batch
	localSampleCacheTTL          = 200 * time.Millisecond
)

type cachedLocalSample struct {
	dev  uint64
	free int64
	at   time.Time
}

type transferCapacityGuard struct {
	mu          sync.Mutex
	sample      func(*os.File) (dev uint64, free int64, err error)
	pending     map[uint64]int64
	sampleCache map[uint64]cachedLocalSample
	cloud       sync.Map // connection ID -> *cloudCapacity
}

func filesystemCapacity(dir *os.File) (uint64, int64, error) {
	var file unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &file); err != nil {
		return 0, 0, err
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &fs); err != nil {
		return 0, 0, err
	}
	blockSize := uint64(fs.Bsize)
	if blockSize == 0 || fs.Bavail > math.MaxInt64/blockSize {
		return 0, 0, errors.New("invalid filesystem capacity")
	}
	volumeID := uint64(uint32(fs.Fsid.Val[0]))<<32 | uint64(uint32(fs.Fsid.Val[1]))
	if volumeID == 0 {
		volumeID = uint64(file.Dev)
	}
	return volumeID, int64(fs.Bavail * blockSize), nil
}

func newTransferCapacityGuard() *transferCapacityGuard {
	return &transferCapacityGuard{
		sample:      filesystemCapacity,
		pending:     make(map[uint64]int64),
		sampleCache: make(map[uint64]cachedLocalSample),
	}
}

func (e *Executor) spaceReserves(ctx context.Context) (int64, int64) {
	if settings, ok := e.store.(TransferSpaceStore); ok {
		return settings.GlobalTransferSpace(ctx)
	}
	return 0, 0
}

func insufficientSpace(scope string, required, available int64) error {
	return fmt.Errorf("%w: %s空间不足，需要 %d 字节，扣除预留及并发写入后可用 %d 字节", ErrInsufficientSpace, scope, required, available)
}

// reserveLocal counts only bytes still to be written. Physical usage already
// includes existing partial files, completed writes, and trash on this volume.
func (g *transferCapacityGuard) reserveLocal(dir *os.File, scope string, reserve, size int64) (*spaceReservation, error) {
	r := &spaceReservation{guard: g, dir: dir, scope: scope, reserve: reserve}
	return r, r.grow(size)
}

type spaceReservation struct {
	guard     *transferCapacityGuard
	dir       *os.File
	scope     string
	reserve   int64
	dev       uint64
	remaining int64
}

func (r *spaceReservation) remainingBytes() int64 {
	if r == nil {
		return 0
	}
	r.guard.mu.Lock()
	defer r.guard.mu.Unlock()
	return r.remaining
}

func (r *spaceReservation) release() {
	if r == nil {
		return
	}
	r.guard.mu.Lock()
	defer r.guard.mu.Unlock()
	if r.remaining <= 0 {
		return
	}
	r.guard.pending[r.dev] -= r.remaining
	if r.guard.pending[r.dev] <= 0 {
		delete(r.guard.pending, r.dev)
	}
	r.remaining = 0
}

func (r *spaceReservation) growTo(target int64) error {
	if r == nil || target <= 0 {
		return nil
	}
	r.guard.mu.Lock()
	short := target - r.remaining
	r.guard.mu.Unlock()
	if short <= 0 {
		return nil
	}
	return r.grow(short)
}

func (r *spaceReservation) grow(size int64) error {
	return r.growWithMin(size, size)
}

func (r *spaceReservation) growChunk(short int64) error {
	if r == nil || short <= 0 {
		return nil
	}
	return r.growWithMin(short, max(short, localReserveChunkBytes))
}

func (r *spaceReservation) sampleForReservation(forceFresh bool) (dev uint64, free int64, fromCache bool, err error) {
	g := r.guard
	now := time.Now()
	if !forceFresh {
		g.mu.Lock()
		cachedDev := r.dev
		if cachedDev != 0 {
			if entry, ok := g.sampleCache[cachedDev]; ok && now.Sub(entry.at) < localSampleCacheTTL {
				g.mu.Unlock()
				return entry.dev, entry.free, true, nil
			}
		}
		g.mu.Unlock()
	}
	dev, free, err = g.sample(r.dir)
	if err != nil {
		return 0, 0, false, err
	}
	g.mu.Lock()
	if g.sampleCache == nil {
		g.sampleCache = make(map[uint64]cachedLocalSample)
	}
	g.sampleCache[dev] = cachedLocalSample{dev: dev, free: free, at: time.Now()}
	g.mu.Unlock()
	return dev, free, false, nil
}

func (r *spaceReservation) growWithMin(minNeed, want int64) error {
	if r == nil {
		return nil
	}
	dev, free, fromCache, err := r.sampleForReservation(false)
	if err != nil {
		return nil // the actual write still reports ENOSPC/EDQUOT
	}
	r.guard.mu.Lock()
	available := max(0, free-r.reserve-r.guard.pending[dev])
	if (minNeed > available || free < r.reserve) && fromCache {
		r.guard.mu.Unlock()
		dev, free, _, err = r.sampleForReservation(true)
		if err != nil {
			return nil
		}
		r.guard.mu.Lock()
		available = max(0, free-r.reserve-r.guard.pending[dev])
	}
	if minNeed > available || free < r.reserve {
		r.guard.mu.Unlock()
		return insufficientSpace(r.scope, minNeed, available)
	}
	grant := int64(0)
	if want > 0 {
		grant = min(want, available)
	}
	if r.dev != 0 && r.dev != dev && r.remaining > 0 {
		r.guard.pending[r.dev] -= r.remaining
		if r.guard.pending[r.dev] <= 0 {
			delete(r.guard.pending, r.dev)
		}
		r.guard.pending[dev] += r.remaining
	}
	r.dev = dev
	r.remaining += grant
	r.guard.pending[dev] += grant
	r.guard.mu.Unlock()
	return nil
}

func (r *spaceReservation) consume(n int64) {
	if r == nil || n <= 0 {
		return
	}
	r.guard.mu.Lock()
	defer r.guard.mu.Unlock()
	n = min(n, r.remaining)
	r.remaining -= n
	r.guard.pending[r.dev] -= n
	if r.guard.pending[r.dev] <= 0 {
		delete(r.guard.pending, r.dev)
	}
	if entry, ok := r.guard.sampleCache[r.dev]; ok {
		entry.free = max(0, entry.free-n)
		r.guard.sampleCache[r.dev] = entry
	}
}

type spaceCheckedWriter struct {
	mu             sync.Mutex
	reservation    *spaceReservation
	w              io.Writer
	pendingConsume int64
}

func (w *spaceCheckedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pendingConsume >= localConsumeFlushBytes {
		w.reservation.consume(w.pendingConsume)
		w.pendingConsume = 0
	}
	if short := int64(len(p)) - (w.reservation.remainingBytes() - w.pendingConsume); short > 0 {
		if w.pendingConsume > 0 {
			w.reservation.consume(w.pendingConsume)
			w.pendingConsume = 0
		}
		if err := w.reservation.growChunk(short); err != nil {
			return 0, err
		}
	}
	n, err := w.w.Write(p)
	if n > 0 {
		w.pendingConsume += int64(n)
		if w.pendingConsume >= localConsumeFlushBytes {
			w.reservation.consume(w.pendingConsume)
			w.pendingConsume = 0
		}
	}
	return n, err
}

func (w *spaceCheckedWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pendingConsume > 0 {
		w.reservation.consume(w.pendingConsume)
		w.pendingConsume = 0
	}
}

// Reserve the entire batch before removing any type-conflicting target.
// Do not rely on the old files becoming immediately reclaimable.
func (s *execState) reserveMirrorUploads(actions []queuedAction) (func(int64), error) {
	var total int64
	sizing, _ := s.backend.(interface{ UploadStoredSize(int64) int64 })
	for _, qa := range actions {
		size := qa.action.Size
		if sizing != nil {
			size = sizing.UploadStoredSize(size)
		} else if s.task.CryptEnabled || s.task.CompressionEnabled {
			size = -1
		}
		if size < 0 || size > math.MaxInt64-total {
			return nil, fmt.Errorf("无法确定 %q 上传后的大小，已停止镜像替换并保留原目标，请先备份并移开同名目标", qa.action.RelPath)
		}
		total += size
	}
	_, reserve := s.exec.spaceReserves(s.execCtx)
	_, release, err := s.exec.capacity.cloudReading(s.execCtx, s.task.RemoteID, s.backend, reserve, total, reserveReplacement)
	return release, err
}

type cloudCapacity struct {
	mu       sync.Mutex
	checked  time.Time
	gen      uint64
	free     int64
	pending  int64
	reason   string
	querying bool
	waitCh   chan struct{}
}

type quotaOperation int

const (
	readQuota quotaOperation = iota
	reserveUpload
	reserveReplacement
)

func (g *transferCapacityGuard) cloudReading(ctx context.Context, remoteID string, backend provider.Backend, reserve, size int64, op quotaOperation) (CapacityReading, func(int64), error) {
	value, _ := g.cloud.LoadOrStore(remoteID, &cloudCapacity{})
	c := value.(*cloudCapacity)
	c.mu.Lock()
	startGen := c.gen
	for {
		needRefresh := op == reserveReplacement && (c.gen == startGen || c.checked.IsZero()) ||
			(op != reserveReplacement && time.Since(c.checked) >= 15*time.Second)
		if !needRefresh {
			break
		}
		if err := ctx.Err(); err != nil {
			reading := CapacityReading{ReservedBytes: reserve, Reason: c.reason}
			c.mu.Unlock()
			return reading, nil, err
		}
		if c.querying {
			wait := c.waitCh
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				c.mu.Lock()
				reading := CapacityReading{ReservedBytes: reserve, Reason: c.reason}
				c.mu.Unlock()
				return reading, nil, ctx.Err()
			case <-wait:
			}
			c.mu.Lock()
			continue
		}
		c.querying = true
		ch := make(chan struct{})
		c.waitCh = ch
		c.mu.Unlock()

		var (
			nextFree   int64
			nextReason string
		)
		nextReason = "存储驱动未提供可用配额"
		if quota, ok := backend.(provider.FreeSpaceProvider); ok {
			queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			free, err := quota.FreeSpace(queryCtx)
			cancel()
			if err == nil && free >= 0 {
				nextFree = free
				nextReason = ""
			} else if err != nil && !errors.Is(err, provider.ErrUnsupported) {
				nextReason = "暂时无法查询云端配额"
			}
		}

		c.mu.Lock()
		c.querying = false
		c.waitCh = nil
		close(ch)
		if ctx.Err() == nil {
			c.reason = nextReason
			if nextReason == "" {
				c.free = nextFree
			}
			c.checked = time.Now()
			c.gen++
		}
		if op == reserveReplacement {
			break
		}
	}
	reading := CapacityReading{ReservedBytes: reserve, Reason: c.reason}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return reading, nil, err
	}
	if c.reason != "" {
		c.mu.Unlock()
		if op == reserveReplacement {
			return reading, nil, fmt.Errorf("%s，已停止镜像替换并保留原目标，请稍后重试或先备份并移开同名目标", reading.Reason)
		}
		return reading, func(int64) {}, nil
	}
	free := max(0, c.free-c.pending)
	reading.AvailableBytes = &free
	if op == readQuota {
		c.mu.Unlock()
		return reading, nil, nil
	}
	available := max(0, free-reserve)
	if size > available || free < reserve {
		c.checked = time.Time{}
		c.mu.Unlock()
		return reading, nil, insufficientSpace("云端配额", size, available)
	}
	gen := c.gen
	c.pending += size
	c.mu.Unlock()

	var once sync.Once
	return reading, func(written int64) {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.pending -= size
			if c.pending < 0 {
				c.pending = 0
			}
			if written == 0 {
				c.checked = time.Time{} // retries can observe newly freed space
			} else if c.gen == gen {
				c.free = max(0, c.free-written)
			} else {
				// A newer FreeSpace query ran while this upload was in flight;
				// invalidate so the next caller refreshes instead of double-subtracting.
				c.checked = time.Time{}
			}
		})
	}, nil
}

func (s *Scheduler) TaskTransferCapacity(ctx context.Context, taskID string, localDir *os.File) TransferCapacity {
	s.mu.Lock()
	e := s.executor
	s.mu.Unlock()
	localReserve, cloudReserve := e.spaceReserves(ctx)
	result := TransferCapacity{
		Download: e.capacity.localReading(localDir, localReserve),
		Spool:    CapacityReading{ReservedBytes: localReserve, Reason: "未配置密文暂存目录"},
		Cloud:    CapacityReading{ReservedBytes: cloudReserve, Reason: "无法打开云端连接"},
	}
	if e.uploadResumeDir != "" {
		result.Spool.Reason = "无法查询应用数据卷"
		dir, err := os.Open(e.uploadResumeDir)
		if errors.Is(err, os.ErrNotExist) {
			dir, err = os.Open(filepath.Dir(e.uploadResumeDir))
		}
		if err == nil {
			result.Spool = e.capacity.localReading(dir, localReserve)
			_ = dir.Close()
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	spec, err := s.store.GetTaskSpec(ctx, taskID)
	if err != nil {
		return result
	}
	backend, _, err := s.opener.OpenBackend(ctx, spec.RemoteID, spec.RemotePath)
	if err == nil {
		defer backend.Close()
		result.Cloud, _, _ = e.capacity.cloudReading(ctx, spec.RemoteID, backend, cloudReserve, 0, readQuota)
	}
	return result
}

func (g *transferCapacityGuard) localReading(dir *os.File, reserve int64) CapacityReading {
	dev, free, err := g.sample(dir)
	if err != nil {
		return CapacityReading{ReservedBytes: reserve, Reason: "无法查询此卷的可用空间"}
	}
	g.mu.Lock()
	if g.sampleCache == nil {
		g.sampleCache = make(map[uint64]cachedLocalSample)
	}
	g.sampleCache[dev] = cachedLocalSample{dev: dev, free: free, at: time.Now()}
	free = max(0, free-g.pending[dev])
	g.mu.Unlock()
	return CapacityReading{AvailableBytes: &free, ReservedBytes: reserve}
}
