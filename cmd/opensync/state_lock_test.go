//go:build linux || darwin

package main

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func TestStateDirectoryLockIsExclusive(t *testing.T) {
	dir := t.TempDir()
	lock, err := lockStateDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if second, err := lockStateDirectory(dir); !errors.Is(err, unix.EWOULDBLOCK) {
		if second != nil {
			_ = second.Close()
		}
		t.Fatalf("second lock: %v, want EWOULDBLOCK", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := lockStateDirectory(dir)
	if err != nil {
		t.Fatalf("lock after closing owner: %v", err)
	}
	_ = next.Close()
}
