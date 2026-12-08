package config

import "time"

// Build metadata injected via -ldflags.
var (
	Version    = "0.1.0-dev"
	Commit     = "local"
	BuildTime  = "unknown"
	GitHubRepo = "chenbin3625/OpenSync-fnOS"
)

// Options holds runtime server configuration.
type Options struct {
	SocketPath string
	SocketMode uint32
	ListenAddr string
	DevMode    bool
	DataDir    string
	EtcDir     string
	DevFolders []string
}

// BandwidthSchedule defines an optional time-of-day bandwidth override window.
type BandwidthSchedule struct {
	Enabled   bool `json:"enabled"`
	StartHour int  `json:"start_hour"` // 0-23 inclusive
	EndHour   int  `json:"end_hour"`   // 0-23 exclusive (supports cross-midnight, e.g. 22 -> 8)
	UpKBps    int  `json:"up_kbps"`
	DownKBps  int  `json:"down_kbps"`
}

// AppSettings represents persisted global settings in SQLite app_settings.
type AppSettings struct {
	ProxyURL           string             `json:"proxy_url"`
	BandwidthUpKBps    int                `json:"bandwidth_up_kbps"`
	BandwidthDownKBps  int                `json:"bandwidth_down_kbps"`
	BandwidthSchedule  *BandwidthSchedule `json:"bandwidth_schedule,omitempty"`
	LogRetentionDays   int                `json:"log_retention_days"`
	TrashRetentionDays int                `json:"trash_retention_days"`
	EnableBetaBidiSync bool               `json:"enable_beta_bidi_sync"`
	AutoCheckUpdates   bool               `json:"auto_check_updates"`
}

// EffectiveBandwidthLimits returns the active upload/download KB/s caps at now.
// When BandwidthSchedule is enabled and now.Hour() falls within [StartHour, EndHour)
// (including cross-midnight windows such as 22 -> 8 and StartHour == EndHour meaning all day),
// scheduled limits override the base global limits.
func (s AppSettings) EffectiveBandwidthLimits(now time.Time) (upKBps int, downKBps int) {
	if s.BandwidthSchedule != nil && s.BandwidthSchedule.Enabled {
		sched := s.BandwidthSchedule
		if sched.StartHour >= 0 && sched.StartHour <= 23 && sched.EndHour >= 0 && sched.EndHour <= 23 {
			if now.IsZero() {
				now = time.Now()
			}
			hour := now.Hour()
			inWindow := false
			switch {
			case sched.StartHour == sched.EndHour:
				inWindow = true
			case sched.StartHour < sched.EndHour:
				inWindow = hour >= sched.StartHour && hour < sched.EndHour
			default: // cross-midnight window, e.g. 22 -> 8
				inWindow = hour >= sched.StartHour || hour < sched.EndHour
			}
			if inWindow {
				return sched.UpKBps, sched.DownKBps
			}
		}
	}
	return s.BandwidthUpKBps, s.BandwidthDownKBps
}

// DefaultAppSettings returns sensible defaults for NAS deployments.
func DefaultAppSettings() AppSettings {
	return AppSettings{
		ProxyURL:           "",
		BandwidthUpKBps:    0,
		BandwidthDownKBps:  0,
		LogRetentionDays:   30,
		TrashRetentionDays: 14,
		EnableBetaBidiSync: true,
		AutoCheckUpdates:   true,
	}
}
