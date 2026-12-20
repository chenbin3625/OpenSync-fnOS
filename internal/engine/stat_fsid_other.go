//go:build !linux

package engine

import "os"

func localRootFsid(_ *os.Root) uint64 {
	return 0
}

func isRemoteFilesystem(_ string) bool {
	return false
}
