//go:build linux || darwin

package main

import (
	"sync"
	"syscall"
)

var socketUmaskMu sync.Mutex

func withSocketUmask(fn func() error) error {
	socketUmaskMu.Lock()
	defer socketUmaskMu.Unlock()
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	return fn()
}
