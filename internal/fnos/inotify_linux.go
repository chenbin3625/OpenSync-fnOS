//go:build linux

package fnos

import (
	"os"
	"strconv"
	"strings"
)

// InotifyInfo holds Linux kernel inotify limits.
type InotifyInfo struct {
	Supported        bool `json:"supported"`
	MaxUserWatches   int  `json:"max_user_watches"`
	MaxUserInstances int  `json:"max_user_instances"`
}

// ReadInotifyInfo reads /proc/sys/fs/inotify limits on Linux hosts.
func ReadInotifyInfo() InotifyInfo {
	info := InotifyInfo{Supported: true}
	if b, err := os.ReadFile("/proc/sys/fs/inotify/max_user_watches"); err == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			info.MaxUserWatches = v
		}
	}
	if b, err := os.ReadFile("/proc/sys/fs/inotify/max_user_instances"); err == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			info.MaxUserInstances = v
		}
	}
	return info
}
