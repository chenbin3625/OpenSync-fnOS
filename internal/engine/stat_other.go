//go:build !unix

package engine

import "os"

func extractDevIno(_ os.FileInfo) (dev uint64, ino uint64) {
	return 0, 0
}
