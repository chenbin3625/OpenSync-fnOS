package provider

import (
	"strings"
	"testing"
)

func TestNamingRulesForEveryDriver(t *testing.T) {
	drivers := []DriverType{
		DriverWebDAV, DriverQuark, DriverUC, DriverPan123, DriverCloud189,
		DriverCloud139, DriverWopan, DriverPan115, DriverAliyunDrive,
		DriverBaiduPan, DriverCtFile, DriverHuaweiDrive, DriverWPS,
		DriverXunlei, DriverGuangYaPan, DriverPikPak, DriverOneDrive,
		DriverGDrive, DriverDropbox, DriverMega, DriverPCloud,
		DriverICloudDrive, DriverSFTP, DriverSMB, DriverS3,
		DriverBox, DriverAzureBlob, DriverSeafile,
	}
	for _, driver := range drivers {
		t.Run(string(driver), func(t *testing.T) {
			rules := NamingRulesFor(driver)
			if rules.Driver != driver {
				t.Fatalf("Driver = %q, want %q", rules.Driver, driver)
			}
			if rules.Source == "" {
				t.Fatal("rules must cite a source")
			}
			if v := rules.ValidateComponent("normal-file_01.txt"); v != nil {
				t.Fatalf("normal name rejected: %+v", v)
			}
		})
	}
}

func TestNamingRulesPerDriver(t *testing.T) {
	tests := []struct {
		name    string
		driver  DriverType
		path    string
		wantBad bool
	}{
		// OneDrive: " * : < > ? / \ | are invalid, trailing space/period and
		// Windows reserved device names are rejected.
		{"onedrive colon", DriverOneDrive, "bad:name.txt", true},
		{"onedrive question", DriverOneDrive, "bad?.txt", true},
		{"onedrive reserved", DriverOneDrive, "CON.txt", true},
		{"onedrive trailing period", DriverOneDrive, "trailing.", true},
		{"onedrive leading space", DriverOneDrive, " lead.txt", true},
		{"onedrive trailing space", DriverOneDrive, "trail .txt", false},
		{"onedrive valid", DriverOneDrive, "normal-file_01.txt", false},

		// Google Drive: only '/' is a forbidden name character.
		{"gdrive colon allowed", DriverGDrive, "a:b?.txt", false},
		{"gdrive question allowed", DriverGDrive, "a?.txt", false},
		{"gdrive greater allowed", DriverGDrive, "a>b.txt", false},
		{"gdrive valid", DriverGDrive, "normal.txt", false},

		// WebDAV: conservative Windows-backed server profile.
		{"webdav colon", DriverWebDAV, "bad:name.txt", true},
		{"webdav reserved", DriverWebDAV, "lpt1", true},
		{"webdav trailing dot", DriverWebDAV, "trailing.", true},
		{"webdav valid", DriverWebDAV, "normal.txt", false},

		// S3: any UTF-8 character, but 1024-byte key limit and no period-only
		// path segments.
		{"s3 windows chars allowed", DriverS3, `a:b?*"<>|.txt`, false},
		{"s3 period segment", DriverS3, "folder/../escape.txt", true},
		{"s3 valid", DriverS3, "normal.txt", false},

		// Box: case-insensitive, '/' and '\\' are invalid, trailing space is
		// encoded by rclone but rejected for conservative interoperability.
		{"box backslash", DriverBox, `bad\name.txt`, true},
		{"box trailing space", DriverBox, "trail.txt ", true},
		{"box valid", DriverBox, "normal.txt", false},

		// Azure Blob: arbitrary UTF-8, 1024-character path limit, no period-only
		// path segments.
		{"azureblob period segment", DriverAzureBlob, "folder/../escape.txt", true},
		{"azureblob valid", DriverAzureBlob, "normal.txt", false},

		// Seafile: POSIX-style names.
		{"seafile slash", DriverSeafile, "folder/file.txt", false},
		{"seafile control", DriverSeafile, "bad\x01name.txt", true},
		{"seafile valid", DriverSeafile, "normal.txt", false},

		// 123云盘: name <256 chars, no " \ / : * ? | > <, not all spaces.
		{"pan123 colon", DriverPan123, "bad:name.txt", true},
		{"pan123 less-than", DriverPan123, "bad<name.txt", true},
		{"pan123 all spaces", DriverPan123, "   ", true},
		{"pan123 valid", DriverPan123, "normal.txt", false},

		// Quark/UC: provider only allows /\\-free names; conservative special
		// character set is rejected before upload.
		{"quark question", DriverQuark, "bad?.txt", true},
		{"quark backslash", DriverQuark, `bad\name.txt`, true},
		{"quark valid", DriverQuark, "normal.txt", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rules := NamingRulesFor(tc.driver)
			violations := rules.ValidatePath("/", tc.path)
			if gotBad := len(violations) > 0; gotBad != tc.wantBad {
				t.Fatalf("ValidatePath(%q) violations = %+v, wantBad=%v", tc.path, violations, tc.wantBad)
			}
		})
	}
}

func TestNamingRulesLengthLimits(t *testing.T) {
	oneDrive := NamingRulesFor(DriverOneDrive)
	if v := oneDrive.ValidateComponent(strings.Repeat("a", 255)); v != nil {
		t.Fatalf("255-char OneDrive name rejected: %+v", v)
	}
	if v := oneDrive.ValidateComponent(strings.Repeat("a", 256)); v == nil || v.Kind != "name_too_long" {
		t.Fatalf("256-char OneDrive name violation = %+v, want name_too_long", v)
	}
	// Full OneDrive path limit is 400 characters; both components are valid.
	oneDriveLongPath := strings.Repeat("a", 200) + "/" + strings.Repeat("b", 200)
	violations := oneDrive.ValidatePath("/", oneDriveLongPath)
	foundPathTooLong := false
	for _, v := range violations {
		if v.Kind == "path_too_long" {
			foundPathTooLong = true
		}
	}
	if !foundPathTooLong {
		t.Fatalf("401-char OneDrive path violations = %+v, want path_too_long", violations)
	}

	pan123 := NamingRulesFor(DriverPan123)
	if v := pan123.ValidateComponent(strings.Repeat("a", 255)); v != nil {
		t.Fatalf("255-char 123 name rejected: %+v", v)
	}
	if v := pan123.ValidateComponent(strings.Repeat("a", 256)); v == nil || v.Kind != "name_too_long" {
		t.Fatalf("256-char 123 name violation = %+v, want name_too_long", v)
	}

	s3 := NamingRulesFor(DriverS3)
	if v := s3.ValidatePath("/", strings.Repeat("a", 1024)); len(v) != 0 {
		t.Fatalf("1024-byte S3 key rejected: %+v", v)
	}
	if v := s3.ValidatePath("/", strings.Repeat("a", 1025)); len(v) == 0 {
		t.Fatal("1025-byte S3 key should be rejected")
	}
}

func TestNamingRulesCaseSensitivityFlags(t *testing.T) {
	cases := map[DriverType]bool{
		DriverOneDrive:  true,
		DriverGDrive:    false,
		DriverWebDAV:    false,
		DriverS3:        false,
		DriverPan123:    false,
		DriverQuark:     false,
		DriverSMB:       true,
		DriverBox:       true,
		DriverAzureBlob: false,
		DriverSeafile:   false,
	}
	for driver, want := range cases {
		if got := NamingRulesFor(driver).CaseInsensitive; got != want {
			t.Errorf("%s CaseInsensitive = %v, want %v", driver, got, want)
		}
	}
}
