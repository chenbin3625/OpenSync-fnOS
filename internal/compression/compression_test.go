package compression

import "testing"

func TestNormalizeAndEffectiveLevel(t *testing.T) {
	for _, tc := range []struct {
		enabled bool
		mode    string
		level   int
		want    string
		out     int
		wantErr bool
	}{
		{false, "zstd", 3, "", 0, false},
		{true, "", 0, ModeGzip, 0, false},
		{true, "gzip", -1, ModeGzip, -1, false},
		{true, "zstd", 4, ModeZstd, 4, false},
		{true, "zstd", -1, "", 0, true},
		{true, "gzip", 11, "", 0, true},
		{true, "lz4", 1, "", 0, true},
	} {
		mode, level, err := Normalize(tc.enabled, tc.mode, tc.level)
		if (err != nil) != tc.wantErr {
			t.Fatalf("Normalize(%v,%q,%d) err=%v wantErr=%v", tc.enabled, tc.mode, tc.level, err, tc.wantErr)
		}
		if err == nil && (mode != tc.want || level != tc.out) {
			t.Fatalf("Normalize(%v,%q,%d) = %q,%d; want %q,%d", tc.enabled, tc.mode, tc.level, mode, level, tc.want, tc.out)
		}
	}
	if EffectiveLevel(ModeGzip, 0) != -1 || EffectiveLevel(ModeZstd, 0) != 2 {
		t.Fatalf("unexpected defaults: gzip=%d zstd=%d", EffectiveLevel(ModeGzip, 0), EffectiveLevel(ModeZstd, 0))
	}
}

func TestDisplayName(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		level int
		want  string
	}{
		{"", 0, ""},
		{"   ", 3, ""},
		{" GZIP ", 0, "gzip (level -1)"},
		{"Zstd", 0, "zstd (level 2)"},
		{" zstd ", 4, "zstd (level 4)"},
	} {
		if got := DisplayName(tc.mode, tc.level); got != tc.want {
			t.Fatalf("DisplayName(%q, %d) = %q, want %q", tc.mode, tc.level, got, tc.want)
		}
	}
}
