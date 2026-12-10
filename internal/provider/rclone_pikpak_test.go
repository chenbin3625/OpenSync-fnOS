package provider

import (
	"strings"
	"testing"
)

func TestBuildRcloneSectionValuesPikPakKeepsOverrides(t *testing.T) {
	values, err := buildRcloneSectionValues(RemoteSpec{
		Driver:                DriverPikPak,
		RateLimitQPS:          2.5,
		SkipCredentialRefresh: true,
		Config: map[string]string{
			"access_token":       "access-secret",
			"refresh_token":      "refresh-secret",
			"platform":           "web",
			"device_id":          "0123456789abcdef0123456789abcdef",
			"root_folder_id":     "folder-1",
			"api_base_url":       "https://api.example.test",
			"auth_base_url":      "https://auth.example.test",
			"rate_limit_qps":     "9.5",
			"upload_concurrency": "6",
		},
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if values["type"] != string(DriverPikPak) ||
		values["rate_limit_qps"] != "2.5" ||
		values["api_base_url"] != "https://api.example.test" ||
		values["auth_base_url"] != "https://auth.example.test" ||
		values["upload_concurrency"] != "6" ||
		values["skip_credential_refresh"] != "true" {
		t.Fatalf("unexpected pikpak section values: %+v", values)
	}
	if values["access_token"] != "access-secret" || values["refresh_token"] != "refresh-secret" {
		t.Fatalf("credentials missing from pikpak section: %+v", values)
	}
}

func TestPikPakOptionsFromConfigKeepsTuningAndEndpoints(t *testing.T) {
	config := map[string]string{
		"access_token":            "access-secret",
		"refresh_token":           "refresh-secret",
		"platform":                "android",
		"root_folder_id":          "folder-1",
		"api_base_url":            "https://api.example.test",
		"auth_base_url":           "https://auth.example.test",
		"rate_limit_qps":          "1.5",
		"upload_concurrency":      "6",
		"part_size":               "4194304",
		"single_put_cutoff":       "1048576",
		"skip_credential_refresh": "true",
	}
	opts := pikPakOptionsFromConfig(func(key string) string { return config[key] })
	if opts.Platform != "android" || opts.RootFolderID != "folder-1" ||
		opts.APIBaseURL != "https://api.example.test" ||
		opts.AuthBaseURL != "https://auth.example.test" ||
		opts.RateLimitQPS != 1.5 || opts.UploadConcurrency != 6 ||
		opts.PartSize != 4<<20 || opts.SinglePutCutoff != 1<<20 ||
		!opts.SkipCredentialRefresh {
		t.Fatalf("unexpected pikpak options: %+v", opts)
	}
}

func TestValidatePikPakRootFolderID(t *testing.T) {
	for _, valid := range []string{"", "root", "folder-1", "abcdef0123456789"} {
		if err := ValidatePikPakRootFolderID(valid); err != nil {
			t.Fatalf("valid root %q rejected: %v", valid, err)
		}
	}
	for _, invalid := range []string{"/", "..", "a/b", "a\\b"} {
		if err := ValidatePikPakRootFolderID(invalid); err == nil || !strings.Contains(err.Error(), "root_folder_id") {
			t.Fatalf("invalid root %q accepted: %v", invalid, err)
		}
	}
}
