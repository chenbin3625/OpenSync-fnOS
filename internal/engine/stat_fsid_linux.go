//go:build linux

package engine

import (
	"os"

	"golang.org/x/sys/unix"
)

// localRootFsid returns the statfs filesystem id of root, or 0 when unknown.
func localRootFsid(root *os.Root) uint64 {
	f, err := root.Open(".")
	if err != nil {
		return 0
	}
	defer f.Close()
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &st); err != nil {
		return 0
	}
	return uint64(uint32(st.Fsid.Val[0]))<<32 | uint64(uint32(st.Fsid.Val[1]))
}

const (
	fsMagicNFS  uint64 = 0x6969
	fsMagicSMB  uint64 = 0x517B
	fsMagicCIFS uint64 = 0xFF534D42
	fsMagicSMB2 uint64 = 0xFE534D42
)

// isRemoteFilesystem reports whether dir resides on an NFS/SMB/CIFS mount
// where inotify cannot observe remote server mutations.
func isRemoteFilesystem(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &st); err != nil {
		return false
	}
	switch uint64(st.Type) {
	case fsMagicNFS, fsMagicSMB, fsMagicCIFS, fsMagicSMB2:
		return true
	default:
		return false
	}
}
