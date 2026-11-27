//go:build !linux

package fnos

// InotifyInfo holds kernel inotify limits (Linux only).
type InotifyInfo struct {
	Supported        bool `json:"supported"`
	MaxUserWatches   int  `json:"max_user_watches"`
	MaxUserInstances int  `json:"max_user_instances"`
}

// ReadInotifyInfo reports unsupported on non-Linux dev hosts (e.g. macOS).
func ReadInotifyInfo() InotifyInfo {
	return InotifyInfo{Supported: false}
}
