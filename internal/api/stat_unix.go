//go:build unix

package api

import (
	"os"
	"path/filepath"
	"syscall"
)

func fileVersionDevIno(fi os.FileInfo) (uint64, uint64) {
	if fi == nil {
		return 0, 0
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0
	}
	return uint64(st.Dev), uint64(st.Ino)
}

func inheritVersionParentOwner(root *os.Root, relPath string) {
	if root == nil || os.Geteuid() != 0 {
		return
	}
	clean := filepath.Clean(relPath)
	parent := filepath.Dir(clean)
	if parent == "" {
		parent = "."
	}
	info, err := root.Stat(parent)
	if err != nil {
		return
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil || (st.Uid == 0 && st.Gid == 0) {
		return
	}
	_ = root.Lchown(clean, int(st.Uid), int(st.Gid))
}
