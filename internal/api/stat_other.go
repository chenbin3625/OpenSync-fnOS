//go:build !unix

package api

import "os"

func fileVersionDevIno(_ os.FileInfo) (uint64, uint64) {
	return 0, 0
}

func inheritVersionParentOwner(_ *os.Root, _ string) {}
