package config

import (
	"testing"
	"time"
)

func TestEffectiveHashlessAudit(t *testing.T) {
	settings := DefaultAppSettings()
	if interval, percent := settings.EffectiveHashlessAudit(); interval != 0 || percent != DefaultHashlessAuditSamplePercent {
		t.Fatalf("defaults = %v/%d, want 0/%d", interval, percent, DefaultHashlessAuditSamplePercent)
	}

	settings.HashlessAuditIntervalDays = 7
	settings.HashlessAuditSamplePercent = 40
	if interval, percent := settings.EffectiveHashlessAudit(); interval != 7*24*time.Hour || percent != 40 {
		t.Fatalf("configured = %v/%d, want %v/40", interval, percent, 7*24*time.Hour)
	}

	settings.HashlessAuditIntervalDays = 999
	settings.HashlessAuditSamplePercent = 0
	if interval, percent := settings.EffectiveHashlessAudit(); interval != 365*24*time.Hour || percent != DefaultHashlessAuditSamplePercent {
		t.Fatalf("clamped = %v/%d, want %v/%d", interval, percent, 365*24*time.Hour, DefaultHashlessAuditSamplePercent)
	}
}

func TestNormalizeHashlessAuditSamplePercent(t *testing.T) {
	cases := []struct {
		in, want int
	}{
		{-5, DefaultHashlessAuditSamplePercent},
		{0, DefaultHashlessAuditSamplePercent},
		{1, 1},
		{55, 55},
		{100, 100},
		{140, 100},
	}
	for _, tc := range cases {
		if got := NormalizeHashlessAuditSamplePercent(tc.in); got != tc.want {
			t.Fatalf("NormalizeHashlessAuditSamplePercent(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestEffectiveFullRescanInterval(t *testing.T) {
	if got := DefaultAppSettings().EffectiveFullRescanInterval(); got != 30*24*time.Hour {
		t.Fatalf("default full rescan interval = %v, want 30 days", got)
	}
	for _, tc := range []struct {
		days int
		want time.Duration
	}{
		{0, 30 * 24 * time.Hour},
		{7, 7 * 24 * time.Hour},
		{999, 365 * 24 * time.Hour},
	} {
		got := AppSettings{FullRescanIntervalDays: tc.days}.EffectiveFullRescanInterval()
		if got != tc.want {
			t.Fatalf("EffectiveFullRescanInterval(%d days) = %v, want %v", tc.days, got, tc.want)
		}
	}
}

func TestAppSettingsNormalize(t *testing.T) {
	s := AppSettings{
		FullRescanIntervalDays:     999,
		LogRetentionDays:           0,
		LogRetentionMaxEntries:     2,
		TrashRetentionDays:         -1,
		SyncFoldersPerRemote:       99,
		RemoteBatchSize:            0,
		AuditIntervalDays:          999,
		HashlessAuditIntervalDays:  -5,
		HashlessAuditSamplePercent: 150,
		WatchDirtyPathLimit:        1,
		WatchDirtyDirLimit:         999999,
		WatchQuotaPercent:          200,
		EnableBetaBidiSync:         false,
	}
	s.Normalize()
	if s.FullRescanIntervalDays != MaxFullRescanIntervalDays ||
		s.LogRetentionDays != DefaultLogRetentionDays ||
		s.LogRetentionMaxEntries != DefaultLogRetentionMaxEntries ||
		s.TrashRetentionDays != DefaultTrashRetentionDays ||
		s.SyncFoldersPerRemote != MaxSyncFoldersPerRemote ||
		s.RemoteBatchSize != DefaultRemoteBatchSize ||
		s.AuditIntervalDays != MaxAuditIntervalDays ||
		s.HashlessAuditIntervalDays != MinHashlessAuditIntervalDays ||
		s.HashlessAuditSamplePercent != MaxHashlessAuditSamplePercent ||
		s.WatchDirtyPathLimit != MinWatchDirtyPathLimit ||
		s.WatchDirtyDirLimit != MaxWatchDirtyDirLimit ||
		s.WatchQuotaPercent != MaxWatchQuotaPercent ||
		!s.EnableBetaBidiSync {
		t.Fatalf("unexpected normalized settings: %+v", s)
	}
}

func TestEffectiveBandwidthLimitsCachesLocation(t *testing.T) {
	s := AppSettings{
		BandwidthUpKBps:   100,
		BandwidthDownKBps: 200,
		BandwidthSchedule: &BandwidthSchedule{
			Enabled:   true,
			StartHour: 9,
			EndHour:   10,
			UpKBps:    10,
			DownKBps:  20,
			TimeZone:  "Asia/Shanghai",
		},
	}
	// 01:30 UTC is 09:30 Asia/Shanghai.
	now := time.Date(2026, 1, 1, 1, 30, 0, 0, time.UTC)
	up, down := s.EffectiveBandwidthLimits(now)
	if up != 10 || down != 20 {
		t.Fatalf("EffectiveBandwidthLimits = %d/%d, want 10/20", up, down)
	}
	if _, ok := locationCache.Load("Asia/Shanghai"); !ok {
		t.Fatal("expected Asia/Shanghai to be cached in locationCache")
	}
}
