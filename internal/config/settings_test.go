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
