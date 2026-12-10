package api

import (
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestRemoteDeltaCapability(t *testing.T) {
	cases := []struct {
		name string
		rem  store.Remote
		want bool
	}{
		{name: "gdrive", rem: store.Remote{Driver: "gdrive"}, want: true},
		{name: "onedrive", rem: store.Remote{Driver: "onedrive"}, want: true},
		{name: "gdrive_crypt", rem: store.Remote{Driver: "gdrive", CryptEnabled: true}, want: false},
		{name: "quark", rem: store.Remote{Driver: "quark"}, want: false},
		{name: "webdav", rem: store.Remote{Driver: "webdav"}, want: false},
		{name: "invalid", rem: store.Remote{Driver: "unknown"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := remoteDeltaCapability(tc.rem); got != tc.want {
				t.Fatalf("remoteDeltaCapability(%q, crypt=%t) = %t, want %t", tc.rem.Driver, tc.rem.CryptEnabled, got, tc.want)
			}
		})
	}
}

func TestEffectiveTaskIntervalsInheritConnectionPeriod(t *testing.T) {
	cases := []struct {
		name      string
		scan      int
		delta     int
		polling   int
		wantScan  int
		wantDelta int
	}{
		{name: "zero task values inherit connection", scan: 0, delta: 0, polling: 180, wantScan: 180, wantDelta: 180},
		{name: "task overrides win", scan: 900, delta: 60, polling: 180, wantScan: 900, wantDelta: 60},
		{name: "missing connection falls back to 30 minutes", scan: 0, delta: 0, polling: 0, wantScan: 1800, wantDelta: 1800},
		{name: "only unset task value inherits", scan: 1800, delta: 0, polling: 120, wantScan: 1800, wantDelta: 120},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotScan, gotDelta := effectiveTaskIntervals(tc.scan, tc.delta, tc.polling)
			if gotScan != tc.wantScan || gotDelta != tc.wantDelta {
				t.Fatalf("effectiveTaskIntervals(%d, %d, %d) = (%d, %d), want (%d, %d)",
					tc.scan, tc.delta, tc.polling, gotScan, gotDelta, tc.wantScan, tc.wantDelta)
			}
		})
	}
}
