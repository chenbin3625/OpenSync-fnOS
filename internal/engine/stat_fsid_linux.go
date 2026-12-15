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
