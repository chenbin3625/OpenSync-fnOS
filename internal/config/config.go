package config

import (
	"sync"
	"time"
)

// Build metadata injected via -ldflags.
var (
	Version    = "0.1.0-dev"
	Commit     = "local"
	BuildTime  = "unknown"
	GitHubRepo = "chenbin3625/OpenSync-fnOS"
)

var locationCache sync.Map

func loadLocationCached(name string) (*time.Location, bool) {
	if v, ok := locationCache.Load(name); ok {
		loc, ok := v.(*time.Location)
		return loc, ok
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, false
	}
	locationCache.Store(name, loc)
	return loc, true
}

// BandwidthSchedule defines an optional time-of-day bandwidth override window.
type BandwidthSchedule struct {
	Enabled   bool     `json:"enabled"`
	StartHour int      `json:"start_hour"` // legacy daily window, inclusive
	EndHour   int      `json:"end_hour"`   // legacy daily window, exclusive
	UpKBps    int      `json:"up_kbps"`
	DownKBps  int      `json:"down_kbps"`
	TimeZone  string   `json:"time_zone,omitempty"`
	Grid      [][]bool `json:"grid,omitempty"` // Monday first, 24 local hours per day
}

const DefaultAuditReadBudgetMiB = 1024
const MaxTransferSpaceMiB = 1 << 30

// Retention defaults and bounds for logs and trash.
const (
	DefaultLogRetentionDays       = 30
	MinLogRetentionDays           = 1
	DefaultLogRetentionMaxEntries = 100000
	MinLogRetentionMaxEntries     = 5
	MaxLogRetentionMaxEntries     = 100000
	DefaultTrashRetentionDays     = 14
	MinTrashRetentionDays         = 1
)

// DefaultFullRescanIntervalDays is the default number of days between periodic
// full local+remote directory tree reconciliation rescans (30 days).
const (
	DefaultFullRescanIntervalDays = 30
	MinFullRescanIntervalDays     = 1
	MaxFullRescanIntervalDays     = 365
)

const (
	DefaultSyncFoldersPerRemote = 2
	MinSyncFoldersPerRemote     = 1
	MaxSyncFoldersPerRemote     = 3

	MinAuditIntervalDays         = 0
	MaxAuditIntervalDays         = 365
	MinHashlessAuditIntervalDays = 0
	MaxHashlessAuditIntervalDays = 365

	// DefaultPollingIntervalSec is the default connection-level polling cadence
	// for remotes without a delta change-feed API (24 hours; local changes are
	// still picked up immediately via inotify watch).
	DefaultPollingIntervalSec = 86400
	// DefaultDeltaPollingIntervalSec is the default connection-level polling
	// cadence for delta-capable remotes such as Google Drive and OneDrive (30 min).
	DefaultDeltaPollingIntervalSec = 1800

	// DefaultHashlessAuditSamplePercent is the share of unchanged baseline
	// files compared byte-for-byte when a hashless sampling audit runs and no
	// explicit percentage has been configured.
	DefaultHashlessAuditSamplePercent = 20
	MinHashlessAuditSamplePercent     = 1
	MaxHashlessAuditSamplePercent     = 100
)

// Bounds for the local watch thresholds; 0 means "automatic".
const (
	MinWatchDirtyPathLimit = 16
	MaxWatchDirtyPathLimit = 100000
	MinWatchDirtyDirLimit  = 1
	MaxWatchDirtyDirLimit  = 10000
	MinWatchQuotaPercent   = 10
	MaxWatchQuotaPercent   = 100
)

// ClampWatchThreshold keeps 0 (automatic) and clamps other values into [lo, hi].
func ClampWatchThreshold(v, lo, hi int) int {
	if v <= 0 {
		return 0
	}
	return min(max(v, lo), hi)
}

// NormalizeWatchThresholds clamps the watch threshold fields in place.
func (s *AppSettings) NormalizeWatchThresholds() {
	s.WatchDirtyPathLimit = ClampWatchThreshold(s.WatchDirtyPathLimit, MinWatchDirtyPathLimit, MaxWatchDirtyPathLimit)
	s.WatchDirtyDirLimit = ClampWatchThreshold(s.WatchDirtyDirLimit, MinWatchDirtyDirLimit, MaxWatchDirtyDirLimit)
	s.WatchQuotaPercent = ClampWatchThreshold(s.WatchQuotaPercent, MinWatchQuotaPercent, MaxWatchQuotaPercent)
}

// Remote batch submission bounds for deletions and moves on backends with a
// server-side batch API. A size of 1 submits every action on its own.
const (
	DefaultRemoteBatchSize = 30
	MaxRemoteBatchSize     = 1000
)

// AppSettings represents persisted global settings in SQLite app_settings.
type AppSettings struct {
	ProxyURL               string             `json:"proxy_url"`
	BandwidthUpKBps        int                `json:"bandwidth_up_kbps"`
	BandwidthDownKBps      int                `json:"bandwidth_down_kbps"`
	BandwidthSchedule      *BandwidthSchedule `json:"bandwidth_schedule,omitempty"`
	LocalSpaceReserveMiB   int                `json:"local_space_reserve_mib"`
	CloudSpaceReserveMiB   int                `json:"cloud_space_reserve_mib"`
	AuditReadBudgetMiB     int                `json:"audit_read_budget_mib"`
	LogRetentionDays       int                `json:"log_retention_days"`
	LogRetentionMaxEntries int                `json:"log_retention_max_entries"`
	TrashRetentionDays     int                `json:"trash_retention_days"`
	FullRescanIntervalDays int                `json:"full_rescan_interval_days"`
	SyncFoldersPerRemote   int                `json:"sync_folders_per_remote"`
	TransferMemoryMB       int                `json:"transfer_memory_mb"`
	AuditIntervalDays      int                `json:"audit_interval_days"`
	StrictHashVerification bool               `json:"strict_hash_verification"`
	// HashlessAuditIntervalDays schedules content-sampling audits for tasks whose
	// remote exposes no usable content hash. Zero disables them.
	HashlessAuditIntervalDays int `json:"hashless_audit_interval_days"`
	// HashlessAuditSamplePercent is the share (1-100) of unchanged baseline
	// files whose local and remote bytes are compared in each sampling audit.
	HashlessAuditSamplePercent int `json:"hashless_audit_sample_percent"`
	// Deprecated: Bidirectional sync is always enabled; retained for API
	// compatibility and always normalized to true.
	EnableBetaBidiSync bool `json:"enable_beta_bidi_sync"`
	AutoCheckUpdates   bool `json:"auto_check_updates"`
	// Local watch thresholds; 0 selects the automatic default.
	WatchDirtyPathLimit int `json:"watch_dirty_path_limit"`
	WatchDirtyDirLimit  int `json:"watch_dirty_dir_limit"`
	WatchQuotaPercent   int `json:"watch_quota_percent"`
	RemoteBatchSize     int `json:"remote_batch_size"`
	// CategoryExtensions adds extensions to built-in file categories, keyed by
	// category ID ("video" -> ["ts"]). Values are lowercase without the dot.
	CategoryExtensions map[string][]string `json:"category_extensions"`
}

// Normalize clamps persisted settings into their supported bounds and fills
// defaults for unset fields. Deprecated EnableBetaBidiSync is forced to true.
func (s *AppSettings) Normalize() {
	if s == nil {
		return
	}
	if s.FullRescanIntervalDays < MinFullRescanIntervalDays {
		s.FullRescanIntervalDays = DefaultFullRescanIntervalDays
	} else if s.FullRescanIntervalDays > MaxFullRescanIntervalDays {
		s.FullRescanIntervalDays = MaxFullRescanIntervalDays
	}
	if s.LogRetentionDays < MinLogRetentionDays {
		s.LogRetentionDays = DefaultLogRetentionDays
	}
	if s.LogRetentionMaxEntries < MinLogRetentionMaxEntries || s.LogRetentionMaxEntries > MaxLogRetentionMaxEntries {
		s.LogRetentionMaxEntries = DefaultLogRetentionMaxEntries
	}
	if s.TrashRetentionDays < MinTrashRetentionDays {
		s.TrashRetentionDays = DefaultTrashRetentionDays
	}
	s.SyncFoldersPerRemote = min(max(MinSyncFoldersPerRemote, s.SyncFoldersPerRemote), MaxSyncFoldersPerRemote)
	s.RemoteBatchSize = s.EffectiveRemoteBatchSize()
	s.AuditIntervalDays = min(max(MinAuditIntervalDays, s.AuditIntervalDays), MaxAuditIntervalDays)
	s.HashlessAuditIntervalDays = min(max(MinHashlessAuditIntervalDays, s.HashlessAuditIntervalDays), MaxHashlessAuditIntervalDays)
	s.HashlessAuditSamplePercent = NormalizeHashlessAuditSamplePercent(s.HashlessAuditSamplePercent)
	s.NormalizeWatchThresholds()
	s.EnableBetaBidiSync = true
}

// EffectiveRemoteBatchSize returns the configured remote delete/move batch
// size, defaulting to DefaultRemoteBatchSize when unset.
func (s AppSettings) EffectiveRemoteBatchSize() int {
	if s.RemoteBatchSize < 1 {
		return DefaultRemoteBatchSize
	}
	return min(s.RemoteBatchSize, MaxRemoteBatchSize)
}

// EffectiveFullRescanInterval returns the configured full-rescan reconciliation
// interval, defaulting to DefaultFullRescanIntervalDays (30 days) when unset.
func (s AppSettings) EffectiveFullRescanInterval() time.Duration {
	days := s.FullRescanIntervalDays
	if days < MinFullRescanIntervalDays {
		days = DefaultFullRescanIntervalDays
	} else if days > MaxFullRescanIntervalDays {
		days = MaxFullRescanIntervalDays
	}
	return time.Duration(days) * 24 * time.Hour
}

// EffectiveAuditInterval returns the scheduled full content-hash audit cadence.
// Zero disables scheduled audits.
func (s AppSettings) EffectiveAuditInterval() time.Duration {
	days := s.AuditIntervalDays
	if days <= MinAuditIntervalDays {
		return 0
	}
	if days > MaxAuditIntervalDays {
		days = MaxAuditIntervalDays
	}
	return time.Duration(days) * 24 * time.Hour
}

// EffectiveHashlessAudit returns the content-sampling audit cadence and sample
// percent for hashless remotes. A zero interval disables scheduled sampling.
func (s AppSettings) EffectiveHashlessAudit() (time.Duration, int) {
	percent := NormalizeHashlessAuditSamplePercent(s.HashlessAuditSamplePercent)
	days := s.HashlessAuditIntervalDays
	if days <= MinHashlessAuditIntervalDays {
		return 0, percent
	}
	if days > MaxHashlessAuditIntervalDays {
		days = MaxHashlessAuditIntervalDays
	}
	return time.Duration(days) * 24 * time.Hour, percent
}

// NormalizeHashlessAuditSamplePercent clamps a sample percent into 1-100,
// mapping unset values to DefaultHashlessAuditSamplePercent.
func NormalizeHashlessAuditSamplePercent(percent int) int {
	if percent < MinHashlessAuditSamplePercent {
		return DefaultHashlessAuditSamplePercent
	}
	return min(percent, MaxHashlessAuditSamplePercent)
}

// EffectiveBandwidthLimits returns the active upload/download KB/s caps at now.
// When BandwidthSchedule is enabled and now.Hour() falls within [StartHour, EndHour)
// (including cross-midnight windows such as 22 -> 8 and StartHour == EndHour meaning all day),
// scheduled limits override the base global limits.
func (s AppSettings) EffectiveBandwidthLimits(now time.Time) (upKBps int, downKBps int) {
	if s.BandwidthSchedule != nil && s.BandwidthSchedule.Enabled {
		sched := s.BandwidthSchedule
		if now.IsZero() {
			now = time.Now()
		}
		if sched.TimeZone != "" {
			if zone, ok := loadLocationCached(sched.TimeZone); ok {
				now = now.In(zone)
			}
		}
		if len(sched.Grid) == 7 {
			day := sched.Grid[(int(now.Weekday())+6)%7]
			if len(day) == 24 && day[now.Hour()] {
				return sched.UpKBps, sched.DownKBps
			}
			return s.BandwidthUpKBps, s.BandwidthDownKBps
		}
		if sched.StartHour >= 0 && sched.StartHour <= 23 && sched.EndHour >= 0 && sched.EndHour <= 23 {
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
		ProxyURL:                   "",
		BandwidthUpKBps:            0,
		BandwidthDownKBps:          0,
		AuditReadBudgetMiB:         DefaultAuditReadBudgetMiB,
		LogRetentionDays:           DefaultLogRetentionDays,
		LogRetentionMaxEntries:     DefaultLogRetentionMaxEntries,
		TrashRetentionDays:         DefaultTrashRetentionDays,
		FullRescanIntervalDays:     DefaultFullRescanIntervalDays,
		SyncFoldersPerRemote:       DefaultSyncFoldersPerRemote,
		AuditIntervalDays:          0,
		StrictHashVerification:     false,
		HashlessAuditIntervalDays:  0,
		HashlessAuditSamplePercent: DefaultHashlessAuditSamplePercent,
		TransferMemoryMB:           0,
		EnableBetaBidiSync:         true,
		AutoCheckUpdates:           true,
		RemoteBatchSize:            DefaultRemoteBatchSize,
		CategoryExtensions:         map[string][]string{},
	}
}
