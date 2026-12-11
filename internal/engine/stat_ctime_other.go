//go:build !linux

package engine

import "os"

func localChangeTimeNs(os.FileInfo) int64 { return 0 }
