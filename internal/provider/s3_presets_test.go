package provider

import (
	"errors"
	"strings"
	"testing"
)

func TestS3PresetDefaults(t *testing.T) {
	cases := []struct {
		key              string
		region           string
		endpointRequired bool
		forcePathStyle   bool
		listVersion      string
		disableHTTP2     bool
		etagMD5          string
	}{
		{key: "AWS", region: "us-east-1", forcePathStyle: false, listVersion: "2", etagMD5: "auto"},
		{key: "Cloudflare", region: "auto", endpointRequired: true, forcePathStyle: true, listVersion: "2", etagMD5: "auto"},
		{key: "Minio", region: "us-east-1", endpointRequired: true, forcePathStyle: true, listVersion: "2", etagMD5: "auto"},
		{key: "Alibaba", region: "oss-cn-hangzhou", endpointRequired: true, forcePathStyle: false, listVersion: "2", etagMD5: "auto"},
		{key: "TencentCOS", region: "ap-guangzhou", endpointRequired: true, forcePathStyle: false, listVersion: "1", etagMD5: "auto"},
		{key: "Backblaze", region: "us-west-004", endpointRequired: true, forcePathStyle: false, listVersion: "2", etagMD5: "auto"},
		{key: "Ceph", region: "us-east-1", endpointRequired: true, forcePathStyle: true, listVersion: "1", etagMD5: "auto"},
		{key: "SeaweedFS", region: "us-east-1", endpointRequired: true, forcePathStyle: true, listVersion: "1", etagMD5: "auto"},
		{key: "Garage", region: "garage", endpointRequired: true, forcePathStyle: true, listVersion: "2", etagMD5: "auto"},
		{key: "RustFS", region: "us-east-1", endpointRequired: true, forcePathStyle: true, listVersion: "2", etagMD5: "auto"},
		{key: "HuaweiOBS", region: "cn-north-4", endpointRequired: true, forcePathStyle: false, listVersion: "1", etagMD5: "auto"},
		{key: "VolcengineTOS", region: "cn-beijing", endpointRequired: true, forcePathStyle: false, listVersion: "2", disableHTTP2: true, etagMD5: "auto"},
		{key: "Other", region: "us-east-1", endpointRequired: true, forcePathStyle: true, listVersion: "auto", etagMD5: "auto"},
	}

	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			preset, ok := S3PresetFor(tc.key)
			if !ok {
				t.Fatalf("S3PresetFor(%q) not found", tc.key)
			}
			if preset.Key != tc.key || preset.Label != tc.key {
				t.Fatalf("preset identity = %q/%q, want %q", preset.Key, preset.Label, tc.key)
			}
			if preset.RegionDefault != tc.region {
				t.Fatalf("region = %q, want %q", preset.RegionDefault, tc.region)
			}
			if preset.EndpointRequired != tc.endpointRequired {
				t.Fatalf("endpoint required = %v, want %v", preset.EndpointRequired, tc.endpointRequired)
			}
			if preset.ForcePathStyle == nil || *preset.ForcePathStyle != tc.forcePathStyle {
				t.Fatalf("force path style = %v, want %v", preset.ForcePathStyle, tc.forcePathStyle)
			}
			if preset.ListVersion != tc.listVersion {
				t.Fatalf("list version = %q, want %q", preset.ListVersion, tc.listVersion)
			}
			if preset.DisableHTTP2 != tc.disableHTTP2 {
				t.Fatalf("disable http2 = %v, want %v", preset.DisableHTTP2, tc.disableHTTP2)
			}
			if preset.ETagMD5 != tc.etagMD5 {
				t.Fatalf("etag md5 = %q, want %q", preset.ETagMD5, tc.etagMD5)
			}
		})
	}
}

func TestS3PresetsRegistryAndAliases(t *testing.T) {
	presets := S3Presets()
	if len(presets) != 13 {
		t.Fatalf("S3Presets() returned %d presets, want 13", len(presets))
	}
	if presets[0].Key != "AWS" || presets[len(presets)-1].Key != "Other" {
		t.Fatalf("unexpected preset order: first=%q last=%q", presets[0].Key, presets[len(presets)-1].Key)
	}
	presets[0].Key = "mutated"
	*presets[0].ForcePathStyle = true
	fresh := S3Presets()[0]
	if fresh.Key != "AWS" || fresh.ForcePathStyle == nil || *fresh.ForcePathStyle {
		t.Fatal("S3Presets() must return a deep copy")
	}

	aliases := map[string]string{
		"aws":                 "AWS",
		"Amazon S3":           "AWS",
		"r2":                  "Cloudflare",
		"cloudflare-r2":       "Cloudflare",
		"minio":               "Minio",
		"aliyun":              "Alibaba",
		"oss":                 "Alibaba",
		"tencent-cos":         "TencentCOS",
		"b2":                  "Backblaze",
		"radosgw":             "Ceph",
		"seaweed":             "SeaweedFS",
		"garage":              "Garage",
		"rustfs":              "RustFS",
		"obs":                 "HuaweiOBS",
		"volcengine-tos":      "VolcengineTOS",
		"s3-compatible":       "Other",
		"  MINIO  ":           "Minio",
		"":                    "",
		"MyPrivateS3Endpoint": "MyPrivateS3Endpoint",
	}
	for raw, want := range aliases {
		if got := NormalizeS3Provider(raw); got != want {
			t.Fatalf("NormalizeS3Provider(%q) = %q, want %q", raw, got, want)
		}
	}

	unknown, ok := S3PresetFor("MyPrivateS3Endpoint")
	if ok || unknown.Key != "Other" {
		t.Fatalf("unknown provider preset = %+v ok=%v, want Other/false", unknown, ok)
	}
}

func TestNormalizeS3ConfigDefaults(t *testing.T) {
	base := map[string]string{
		"bucket":            "my-bucket",
		"access_key_id":     "AK",
		"secret_access_key": "SK",
	}

	t.Run("AWSWhenProviderAndEndpointBlank", func(t *testing.T) {
		cfg, err := NormalizeS3Config(cloneTestMap(base))
		if err != nil {
			t.Fatalf("NormalizeS3Config: %v", err)
		}
		if cfg["provider"] != "AWS" || cfg["region"] != "us-east-1" ||
			cfg["force_path_style"] != "false" || cfg["list_version"] != "2" ||
			cfg["disable_http2"] != "false" || cfg["etag_md5"] != "auto" {
			t.Fatalf("unexpected AWS defaults: %+v", cfg)
		}
	})

	t.Run("OtherWhenOnlyEndpointProvided", func(t *testing.T) {
		raw := cloneTestMap(base)
		raw["endpoint"] = "https://s3.example.com"
		cfg, err := NormalizeS3Config(raw)
		if err != nil {
			t.Fatalf("NormalizeS3Config: %v", err)
		}
		if cfg["provider"] != "Other" || cfg["force_path_style"] != "true" ||
			cfg["region"] != "us-east-1" || cfg["list_version"] != "" {
			t.Fatalf("unexpected Other defaults: %+v", cfg)
		}
	})

	t.Run("PresetDefaults", func(t *testing.T) {
		raw := cloneTestMap(base)
		raw["provider"] = "tencent-cos"
		raw["endpoint"] = "https://cos.ap-guangzhou.myqcloud.com"
		cfg, err := NormalizeS3Config(raw)
		if err != nil {
			t.Fatalf("NormalizeS3Config: %v", err)
		}
		if cfg["provider"] != "TencentCOS" || cfg["region"] != "ap-guangzhou" ||
			cfg["force_path_style"] != "false" || cfg["list_version"] != "1" {
			t.Fatalf("unexpected TencentCOS defaults: %+v", cfg)
		}
	})

	t.Run("EndpointWithoutSchemeDefaultsToHTTPS", func(t *testing.T) {
		raw := cloneTestMap(base)
		raw["provider"] = "Minio"
		raw["endpoint"] = "minio.internal:9000"
		cfg, err := NormalizeS3Config(raw)
		if err != nil {
			t.Fatalf("NormalizeS3Config: %v", err)
		}
		if cfg["endpoint"] != "https://minio.internal:9000" {
			t.Fatalf("endpoint = %q, want https scheme", cfg["endpoint"])
		}
	})

	t.Run("ExplicitAutoForcePathStyleIsPreserved", func(t *testing.T) {
		for _, rawValue := range []string{"", "auto"} {
			raw := cloneTestMap(base)
			raw["provider"] = "Minio"
			raw["endpoint"] = "http://127.0.0.1:9000"
			raw["force_path_style"] = rawValue
			cfg, err := NormalizeS3Config(raw)
			if err != nil {
				t.Fatalf("NormalizeS3Config(%q): %v", rawValue, err)
			}
			if cfg["force_path_style"] != "" {
				t.Fatalf("force_path_style = %q, want auto/empty", cfg["force_path_style"])
			}
		}
	})

	t.Run("ExplicitValuesPreserved", func(t *testing.T) {
		raw := cloneTestMap(base)
		raw["provider"] = "Minio"
		raw["endpoint"] = "http://127.0.0.1:9000"
		raw["region"] = "eu-central-1"
		raw["force_path_style"] = "0"
		raw["list_version"] = "1"
		raw["disable_http2"] = "yes"
		raw["etag_md5"] = "off"
		raw["chunk_size"] = "16MiB"
		raw["upload_concurrency"] = "5"
		raw["directory_markers"] = "on"
		cfg, err := NormalizeS3Config(raw)
		if err != nil {
			t.Fatalf("NormalizeS3Config: %v", err)
		}
		want := map[string]string{
			"region": "eu-central-1", "force_path_style": "false", "list_version": "1",
			"disable_http2": "true", "etag_md5": "never", "chunk_size": "16MiB",
			"upload_concurrency": "5", "directory_markers": "true",
		}
		for key, value := range want {
			if cfg[key] != value {
				t.Fatalf("cfg[%q] = %q, want %q", key, cfg[key], value)
			}
		}
		if raw["force_path_style"] != "0" {
			t.Fatal("NormalizeS3Config must not mutate the input map")
		}
	})

	t.Run("UnknownProviderKeepsName", func(t *testing.T) {
		raw := cloneTestMap(base)
		raw["provider"] = "MyStore"
		raw["endpoint"] = "https://store.example.com"
		cfg, err := NormalizeS3Config(raw)
		if err != nil {
			t.Fatalf("NormalizeS3Config: %v", err)
		}
		if cfg["provider"] != "MyStore" || cfg["force_path_style"] != "true" {
			t.Fatalf("unexpected unknown provider config: %+v", cfg)
		}
	})
}

func TestNormalizeS3ConfigValidation(t *testing.T) {
	base := map[string]string{
		"provider":          "Minio",
		"endpoint":          "http://127.0.0.1:9000",
		"bucket":            "my-bucket",
		"access_key_id":     "AK",
		"secret_access_key": "SK",
	}
	cases := []struct {
		name   string
		mutate func(map[string]string)
		want   string
	}{
		{name: "missing bucket", mutate: func(c map[string]string) { delete(c, "bucket") }, want: "bucket"},
		{name: "missing access key", mutate: func(c map[string]string) { delete(c, "access_key_id") }, want: "access_key_id"},
		{name: "missing secret", mutate: func(c map[string]string) { delete(c, "secret_access_key") }, want: "secret_access_key"},
		{name: "missing endpoint", mutate: func(c map[string]string) { delete(c, "endpoint") }, want: "endpoint"},
		{name: "bad scheme", mutate: func(c map[string]string) { c["endpoint"] = "ftp://host" }, want: "scheme"},
		{name: "missing host", mutate: func(c map[string]string) { c["endpoint"] = "http:///path" }, want: "host"},
		{name: "bad force path style", mutate: func(c map[string]string) { c["force_path_style"] = "maybe" }, want: "force_path_style"},
		{name: "bad disable http2", mutate: func(c map[string]string) { c["disable_http2"] = "maybe" }, want: "disable_http2"},
		{name: "bad list version", mutate: func(c map[string]string) { c["list_version"] = "3" }, want: "list_version"},
		{name: "bad etag md5", mutate: func(c map[string]string) { c["etag_md5"] = "maybe" }, want: "etag_md5"},
		{name: "bad chunk size", mutate: func(c map[string]string) { c["chunk_size"] = "4MiB" }, want: "chunk_size"},
		{name: "bad concurrency", mutate: func(c map[string]string) { c["upload_concurrency"] = "0" }, want: "upload_concurrency"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cloneTestMap(base)
			tc.mutate(cfg)
			_, err := NormalizeS3Config(cfg)
			if err == nil {
				t.Fatal("NormalizeS3Config succeeded, want error")
			}
			if !errors.Is(err, ErrInvalidS3Config) {
				t.Fatalf("error = %v, want ErrInvalidS3Config", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
			if verr := ValidateS3Config(cfg); !errors.Is(verr, ErrInvalidS3Config) {
				t.Fatalf("ValidateS3Config error = %v, want ErrInvalidS3Config", verr)
			}
		})
	}

	aws := map[string]string{
		"bucket":            "my-bucket",
		"access_key_id":     "AK",
		"secret_access_key": "SK",
	}
	if err := ValidateS3Config(aws); err != nil {
		t.Fatalf("AWS config without endpoint must be valid: %v", err)
	}
}

func TestNormalizeS3ConfigETagMD5Modes(t *testing.T) {
	base := map[string]string{
		"provider":          "Minio",
		"endpoint":          "http://127.0.0.1:9000",
		"bucket":            "my-bucket",
		"access_key_id":     "AK",
		"secret_access_key": "SK",
	}
	for raw, want := range map[string]string{
		"": "auto", "auto": "auto",
		"on": "always", "true": "always", "always": "always",
		"off": "never", "false": "never", "never": "never",
	} {
		cfg := cloneTestMap(base)
		cfg["etag_md5"] = raw
		normalized, err := NormalizeS3Config(cfg)
		if err != nil {
			t.Fatalf("NormalizeS3Config(etag_md5=%q): %v", raw, err)
		}
		if normalized["etag_md5"] != want {
			t.Fatalf("etag_md5 %q normalized to %q, want %q", raw, normalized["etag_md5"], want)
		}
	}

	cfg := cloneTestMap(base)
	cfg["etag_md5"] = "bogus"
	if _, err := NormalizeS3Config(cfg); !errors.Is(err, ErrInvalidS3Config) {
		t.Fatalf("invalid etag_md5 error = %v, want ErrInvalidS3Config", err)
	}
}

func cloneTestMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}
