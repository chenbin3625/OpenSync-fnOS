package provider

import (
	"strings"
	"testing"
)

func TestValidateSMBConfig(t *testing.T) {
	cases := []struct {
		name    string
		cfg     map[string]string
		wantErr string
	}{
		{name: "default port", cfg: map[string]string{"host": "192.168.1.10"}},
		{name: "custom port", cfg: map[string]string{"host": "nas.local", "port": "1445"}},
		{name: "ipv6 host", cfg: map[string]string{"host": "fe80::1"}},
		{name: "missing host", cfg: map[string]string{}, wantErr: "不能为空"},
		{name: "host with share", cfg: map[string]string{"host": "nas.local/Public"}, wantErr: "格式不正确"},
		{name: "host with scheme", cfg: map[string]string{"host": "smb://nas.local"}, wantErr: "格式不正确"},
		{name: "non numeric port", cfg: map[string]string{"host": "nas.local", "port": "smb"}, wantErr: "1~65535"},
		{name: "port too low", cfg: map[string]string{"host": "nas.local", "port": "0"}, wantErr: "1~65535"},
		{name: "port too high", cfg: map[string]string{"host": "nas.local", "port": "65536"}, wantErr: "1~65535"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSMBConfig(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateSMBConfig() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateSMBConfig() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidSMBTaskRoot(t *testing.T) {
	for _, root := range []string{"Share", "/Share", "/Share/Backup/", "  /Share/Backup  "} {
		if !ValidSMBTaskRoot(root) {
			t.Fatalf("ValidSMBTaskRoot(%q) = false, want true", root)
		}
	}
	for _, root := range []string{"", "/", "  ", "\\Share", "/Share\\Backup", "/.."} {
		if ValidSMBTaskRoot(root) {
			t.Fatalf("ValidSMBTaskRoot(%q) = true, want false", root)
		}
	}
}

func TestSplitSMBRemoteRoot(t *testing.T) {
	cases := []struct {
		root      string
		wantShare string
		wantCrypt string
	}{
		{root: "", wantShare: "", wantCrypt: ""},
		{root: "/", wantShare: "", wantCrypt: ""},
		{root: "Share", wantShare: "Share", wantCrypt: ""},
		{root: "/Share", wantShare: "Share", wantCrypt: ""},
		{root: "Share/Backup", wantShare: "Share", wantCrypt: "Backup"},
		{root: "/Share/Backup/2026", wantShare: "Share", wantCrypt: "Backup/2026"},
	}
	for _, tc := range cases {
		gotShare, gotCrypt := splitSMBRemoteRoot(tc.root)
		if gotShare != tc.wantShare || gotCrypt != tc.wantCrypt {
			t.Fatalf("splitSMBRemoteRoot(%q) = (%q, %q), want (%q, %q)", tc.root, gotShare, gotCrypt, tc.wantShare, tc.wantCrypt)
		}
	}
}
