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

type transferCapacityGuard struct {
	mu      sync.Mutex
	sample  func(*os.File) (dev uint64, free int64, err error)
	pending map[uint64]int64
	cloud   sync.Map // connection ID -> *cloudCapacity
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
	return &transferCapacityGuard{sample: filesystemCapacity, pending: make(map[uint64]int64)}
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

func (r *spaceReservation) grow(size int64) error {
	r.guard.mu.Lock()
	defer r.guard.mu.Unlock()
	dev, free, err := r.guard.sample(r.dir)
	if err != nil {
		return nil // the actual write still reports ENOSPC/EDQUOT
	}
	available := max(0, free-r.reserve-r.guard.pending[dev])
	if size > available || free < r.reserve {
		return insufficientSpace(r.scope, size, available)
	}
	r.dev = dev
	r.remaining += size
	r.guard.pending[dev] += size
	return nil
}

func (r *spaceReservation) consume(n int64) {
	r.guard.mu.Lock()
	defer r.guard.mu.Unlock()
	n = min(n, r.remaining)
	r.remaining -= n
	r.guard.pending[r.dev] -= n
	if r.guard.pending[r.dev] == 0 {
		delete(r.guard.pending, r.dev)
	}
}

type spaceCheckedWriter struct {
	reservation *spaceReservation
	w           io.Writer
}

func (w spaceCheckedWriter) Write(p []byte) (int, error) {
	if short := int64(len(p)) - w.reservation.remaining; short > 0 {
		if err := w.reservation.grow(short); err != nil {
			return 0, err
		}
	}
	n, err := w.w.Write(p)
	w.reservation.consume(int64(n))
	return n, err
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
	mu      sync.Mutex
	checked time.Time
	free    int64
	pending int64
	reason  string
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
	defer c.mu.Unlock()
	if op == reserveReplacement || time.Since(c.checked) >= 15*time.Second {
		c.reason = "存储驱动未提供可用配额"
		if quota, ok := backend.(provider.FreeSpaceProvider); ok {
			queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			free, err := quota.FreeSpace(queryCtx)
			cancel()
			if err == nil && free >= 0 {
				c.free = free
				c.reason = ""
			} else if err != nil && !errors.Is(err, provider.ErrUnsupported) {
				c.reason = "暂时无法查询云端配额"
			}
		}
		if ctx.Err() == nil {
			c.checked = time.Now()
		}
	}
	reading := CapacityReading{ReservedBytes: reserve, Reason: c.reason}
	if err := ctx.Err(); err != nil {
		return reading, nil, err
	}
	if c.reason != "" {
		if op == reserveReplacement {
			return reading, nil, fmt.Errorf("%s，已停止镜像替换并保留原目标，请稍后重试或先备份并移开同名目标", c.reason)
		}
		return reading, func(int64) {}, nil
	}
	free := max(0, c.free-c.pending)
	reading.AvailableBytes = &free
	if op == readQuota {
		return reading, nil, nil
	}
	available := max(0, free-reserve)
	if size > available || free < reserve {
		c.checked = time.Time{}
		return reading, nil, insufficientSpace("云端配额", size, available)
	}
	c.pending += size
	return reading, func(written int64) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.pending -= size
		c.free = max(0, c.free-written)
		if written == 0 {
			c.checked = time.Time{} // retries can observe newly freed space
		}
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
	g.mu.Lock()
	defer g.mu.Unlock()
	dev, free, err := g.sample(dir)
	if err != nil {
		return CapacityReading{ReservedBytes: reserve, Reason: "无法查询此卷的可用空间"}
	}
	free = max(0, free-g.pending[dev])
	return CapacityReading{AvailableBytes: &free, ReservedBytes: reserve}
}
