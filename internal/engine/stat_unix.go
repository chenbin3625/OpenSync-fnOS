//go:build unix

package engine

import (
	"os"
	"syscall"
)

func extractDevIno(fi os.FileInfo) (dev uint64, ino uint64) {
	if fi == nil {
		return 0, 0
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0
	}
	return uint64(st.Dev), uint64(st.Ino)
}
