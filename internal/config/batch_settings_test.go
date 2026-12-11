package config

import "testing"

func TestEffectiveRemoteBatchSize(t *testing.T) {
	cases := []struct {
		name string
		in   int
		want int
	}{
		{name: "unset defaults", in: 0, want: DefaultRemoteBatchSize},
		{name: "negative defaults", in: -5, want: DefaultRemoteBatchSize},
		{name: "one disables batching", in: 1, want: 1},
		{name: "explicit value", in: 250, want: 250},
		{name: "clamped to maximum", in: MaxRemoteBatchSize + 1, want: MaxRemoteBatchSize},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := AppSettings{RemoteBatchSize: tc.in}
			if got := settings.EffectiveRemoteBatchSize(); got != tc.want {
				t.Fatalf("EffectiveRemoteBatchSize(%d) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestDefaultAppSettingsRemoteBatchSize(t *testing.T) {
	if got := DefaultAppSettings().RemoteBatchSize; got != DefaultRemoteBatchSize {
		t.Fatalf("default RemoteBatchSize = %d, want %d", got, DefaultRemoteBatchSize)
	}
}
