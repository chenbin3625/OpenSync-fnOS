package main

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const gatewayRejectLogInterval = 10 * time.Second

type gatewayListener struct {
	*net.UnixListener
	uid uint32

	logMu             sync.Mutex
	lastRejectLog     time.Time
	suppressedRejects uint64
}

func listenGateway(path string, uid uint32, gid int64) (net.Listener, error) {
	if gid < -1 || gid > math.MaxUint32 || gid > int64(math.MaxInt) {
		return nil, fmt.Errorf("invalid gateway socket gid: %d", gid)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("gateway path %q is not a socket", path)
		}
		conn, dialErr := net.DialTimeout("unix", path, time.Second)
		if dialErr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("gateway socket %q is already listening", path)
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("check existing gateway socket: %w", dialErr)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var listener *net.UnixListener
	if err := withSocketUmask(func() error {
		var listenErr error
		listener, listenErr = net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		return listenErr
	}); err != nil {
		return nil, err
	}
	mode := os.FileMode(0o600)
	if gid >= 0 {
		if err := os.Chown(path, -1, int(gid)); err != nil {
			_ = listener.Close()
			return nil, fmt.Errorf("set gateway socket group: %w", err)
		}
		mode = 0o660
	}
	if err := os.Chmod(path, mode); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("set gateway socket permissions: %w", err)
	}
	return &gatewayListener{UnixListener: listener, uid: uid}, nil
}

func (l *gatewayListener) logRejectedPeer(uid uint32, err error) {
	now := time.Now()
	l.logMu.Lock()
	if !l.lastRejectLog.IsZero() && now.Sub(l.lastRejectLog) < gatewayRejectLogInterval {
		l.suppressedRejects++
		l.logMu.Unlock()
		return
	}
	suppressed := l.suppressedRejects
	l.suppressedRejects = 0
	l.lastRejectLog = now
	l.logMu.Unlock()

	if err != nil {
		slog.Warn("rejected gateway unix peer without readable credentials",
			"expected_uid", l.uid,
			"err", err,
			"suppressed", suppressed,
		)
		return
	}
	slog.Warn("rejected gateway unix peer with unexpected uid",
		"peer_uid", uid,
		"expected_uid", l.uid,
		"suppressed", suppressed,
	)
}

func (l *gatewayListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		uid, err := gatewayPeerUID(conn)
		if err == nil && uid == l.uid {
			return conn, nil
		}
		l.logRejectedPeer(uid, err)
		_ = conn.Close()
	}
}
