package api

import (
	"encoding/json"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestRemoteHashAvailableByDriver(t *testing.T) {
	cases := []struct {
		driver string
		want   bool
	}{
		{"webdav", false},
		{"sftp", false},
		{"smb", false},
		{"wps", false},
		{"xunlei", false},
		{"onedrive", true},
		{"gdrive", true},
		{"huaweidrive", true},
		{"s3", true},
		{"box", true},
		{"azureblob", true},
		{"seafile", false},
		{"not-a-driver", false},
	}
	for _, tc := range cases {
		got := remoteHashAvailable(store.Remote{Driver: tc.driver})
		if got != tc.want {
			t.Fatalf("remoteHashAvailable(%q) = %v, want %v", tc.driver, got, tc.want)
		}
	}
}

func TestRemoteResponseExposesHashAvailability(t *testing.T) {
	view := newRemoteResponse(store.Remote{ID: "r1", Name: "NAS", Driver: "webdav"})
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal remote response: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal remote response: %v", err)
	}
	if got, ok := decoded["hash_available"]; !ok || got != false {
		t.Fatalf("hash_available = %v (present=%v), want false", got, ok)
	}
	if decoded["id"] != "r1" {
		t.Fatalf("embedded remote fields missing: %s", string(raw))
	}
}
