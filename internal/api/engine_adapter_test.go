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
