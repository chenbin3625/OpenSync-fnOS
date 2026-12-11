//go:build linux

package engine

import (
	"os"
	"syscall"
)

func localChangeTimeNs(info os.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ctim.Nano()
	}
	return 0
}
