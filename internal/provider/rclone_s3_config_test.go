package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs/config/configmap"
)

func TestParseConfiguredS3ChunkSize(t *testing.T) {
	cases := []struct {
		raw     string
		want    int64
		wantErr string
	}{
		{raw: "5MiB", want: 5 << 20},
		{raw: "8192KiB", want: 8 << 20},
		{raw: "512MiB", want: 512 << 20},
		{raw: "5GiB", want: 5 << 30},
		{raw: "5368709120", want: 5 << 30},
		{raw: "5g", want: 5 << 30},
		{raw: "4MiB", wantErr: "between"},
		{raw: "6GiB", wantErr: "between"},
		{raw: "0", wantErr: "between"},
		{raw: "not-a-size", wantErr: "invalid S3 chunk_size"},
		{raw: "9223372036854775807GiB", wantErr: "overflow"},
	}

	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := parseConfiguredS3ChunkSize(tc.raw)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseConfiguredS3ChunkSize(%q) error = %v, want containing %q", tc.raw, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseConfiguredS3ChunkSize(%q): %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("parseConfiguredS3ChunkSize(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestFactoryOpenRejectsInvalidS3ChunkSize(t *testing.T) {
	factory := NewFactory(NewSQLiteConfigStorage(), nil, nil)
	openerCalled := false
	factory.SetS3Opener(func(context.Context, S3Options) (Backend, error) {
		openerCalled = true
		return nil, errors.New("unexpected S3 opener call")
	})

	for _, raw := range []string{"4MiB", "6GiB", "not-a-size"} {
		t.Run(raw, func(t *testing.T) {
			_, err := factory.Open(context.Background(), RemoteSpec{
				ID:       "s3-invalid-chunk",
				Driver:   DriverS3,
				ProxyURL: "direct",
				Config: map[string]string{
					"endpoint":          "http://127.0.0.1:9000",
					"bucket":            "bucket",
					"access_key_id":     "access",
					"secret_access_key": "secret",
					"chunk_size":        raw,
				},
			})
			if err == nil || !strings.Contains(err.Error(), "chunk_size") {
				t.Fatalf("Factory.Open chunk_size=%q error = %v, want chunk_size validation", raw, err)
			}
		})
	}
	if openerCalled {
		t.Fatal("invalid chunk_size must be rejected before opening the S3 backend")
	}
}

func TestNewS3FsUsesSharedPacer(t *testing.T) {
	previous := GetS3Opener()
	defer RegisterS3Opener(previous)

	var captured *AdaptivePacer
	RegisterS3Opener(func(_ context.Context, opts S3Options) (Backend, error) {
		captured = opts.Pacer
		return nil, errors.New("stop after options capture")
	})

	const section = "s3-shared-pacer-test"
	storage := NewSQLiteConfigStorage()
	pacer := NewAdaptivePacer(3, 2)
	if err := storage.setSection(section, map[string]string{"type": "s3"}, nil, rcloneOpeners{
		s3:    GetS3Opener(),
		pacer: pacer,
	}); err != nil {
		t.Fatalf("register S3 section: %v", err)
	}
	defer globalStorageRouter.DeleteSection(section)

	_, err := newS3Fs(context.Background(), section, "", configmap.Simple{
		"endpoint":          "http://127.0.0.1:9000",
		"bucket":            "bucket",
		"access_key_id":     "access",
		"secret_access_key": "secret",
		"chunk_size":        "5MiB",
	})
	if err == nil || !strings.Contains(err.Error(), "stop after options capture") {
		t.Fatalf("newS3Fs error = %v, want captured opener error", err)
	}
	if captured != pacer {
		t.Fatalf("newS3Fs passed pacer %p, want shared pacer %p", captured, pacer)
	}
}

func TestNewS3FsPassesExtendedOptions(t *testing.T) {
	previous := GetS3Opener()
	defer RegisterS3Opener(previous)

	var captured S3Options
	RegisterS3Opener(func(_ context.Context, opts S3Options) (Backend, error) {
		captured = opts
		return nil, errors.New("stop after options capture")
	})

	_, err := newS3Fs(context.Background(), "s3-extended", "", configmap.Simple{
		"provider":          "Minio",
		"endpoint":          "http://127.0.0.1:9000",
		"bucket":            "bucket",
		"access_key_id":     "access",
		"secret_access_key": "secret",
		"disable_http2":     "true",
		"list_version":      "1",
		"etag_md5":          "never",
	})
	if err == nil || !strings.Contains(err.Error(), "stop after options capture") {
		t.Fatalf("newS3Fs error = %v, want captured opener error", err)
	}
	if !captured.DisableHTTP2 || captured.ListVersion != "1" || captured.ETagMD5Mode != "never" {
		t.Fatalf("extended options = %+v", captured)
	}
	transport, ok := captured.HTTPClient.Transport.(*http.Transport)
	if !ok || transport.ForceAttemptHTTP2 {
		t.Fatalf("disable_http2 must disable HTTP/2 negotiation: %#v", captured.HTTPClient.Transport)
	}
}

func TestFactoryOpenPassesExtendedS3Options(t *testing.T) {
	factory := NewFactory(NewSQLiteConfigStorage(), nil, nil)
	var captured S3Options
	factory.SetS3Opener(func(_ context.Context, opts S3Options) (Backend, error) {
		captured = opts
		return nil, errors.New("stop after options capture")
	})

	_, err := factory.Open(context.Background(), RemoteSpec{
		ID:       "s3-extended",
		Driver:   DriverS3,
		ProxyURL: "direct",
		Config: map[string]string{
			"provider":          "Minio",
			"endpoint":          "http://127.0.0.1:9000",
			"bucket":            "bucket",
			"access_key_id":     "access",
			"secret_access_key": "secret",
			"disable_http2":     "true",
			"list_version":      "1",
			"etag_md5":          "never",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "stop after options capture") {
		t.Fatalf("Factory.Open error = %v, want captured opener error", err)
	}
	if !captured.DisableHTTP2 || captured.ListVersion != "1" || captured.ETagMD5Mode != "never" {
		t.Fatalf("extended options = %+v", captured)
	}
	transport, ok := captured.HTTPClient.Transport.(*http.Transport)
	if !ok || transport.ForceAttemptHTTP2 {
		t.Fatalf("disable_http2 must disable HTTP/2 negotiation: %#v", captured.HTTPClient.Transport)
	}
}

func TestBuildRcloneSectionValuesS3ExtendedOptions(t *testing.T) {
	values, err := buildRcloneSectionValues(RemoteSpec{
		ID:     "s3-extended",
		Driver: DriverS3,
		Config: map[string]string{
			"provider":          "Minio",
			"endpoint":          "http://127.0.0.1:9000",
			"bucket":            "bucket",
			"access_key_id":     "access",
			"secret_access_key": "secret",
			"disable_http2":     "true",
			"list_version":      "1",
			"etag_md5":          "never",
		},
	}, "", false)
	if err != nil {
		t.Fatalf("buildRcloneSectionValues: %v", err)
	}
	for key, want := range map[string]string{
		"disable_http2": "true",
		"list_version":  "1",
		"etag_md5":      "never",
	} {
		if values[key] != want {
			t.Fatalf("S3 field %q = %q, want %q", key, values[key], want)
		}
	}
}

func TestS3ETagMD5ModeCompatibility(t *testing.T) {
	previous := GetS3Opener()
	defer RegisterS3Opener(previous)

	cases := map[string]string{
		"on": "always", "true": "always", "always": "always",
		"off": "never", "false": "never", "never": "never",
		"auto": "auto", "": "auto",
	}
	for raw, want := range cases {
		t.Run("newS3Fs/"+raw, func(t *testing.T) {
			var captured S3Options
			RegisterS3Opener(func(_ context.Context, opts S3Options) (Backend, error) {
				captured = opts
				return nil, errors.New("stop after options capture")
			})
			_, err := newS3Fs(context.Background(), "s3-etag", "", configmap.Simple{
				"provider":          "Minio",
				"endpoint":          "http://127.0.0.1:9000",
				"bucket":            "bucket",
				"access_key_id":     "access",
				"secret_access_key": "secret",
				"etag_md5":          raw,
			})
			if err == nil || !strings.Contains(err.Error(), "stop after options capture") {
				t.Fatalf("newS3Fs error = %v", err)
			}
			if captured.ETagMD5Mode != want {
				t.Fatalf("newS3Fs etag mode = %q, want %q", captured.ETagMD5Mode, want)
			}
		})
	}

	factory := NewFactory(NewSQLiteConfigStorage(), nil, nil)
	for raw, want := range cases {
		t.Run("FactoryOpen/"+raw, func(t *testing.T) {
			var captured S3Options
			factory.SetS3Opener(func(_ context.Context, opts S3Options) (Backend, error) {
				captured = opts
				return nil, errors.New("stop after options capture")
			})
			_, err := factory.Open(context.Background(), RemoteSpec{
				ID:       "s3-etag",
				Driver:   DriverS3,
				ProxyURL: "direct",
				Config: map[string]string{
					"provider":          "Minio",
					"endpoint":          "http://127.0.0.1:9000",
					"bucket":            "bucket",
					"access_key_id":     "access",
					"secret_access_key": "secret",
					"etag_md5":          raw,
				},
			})
			if err == nil || !strings.Contains(err.Error(), "stop after options capture") {
				t.Fatalf("Factory.Open error = %v", err)
			}
			if captured.ETagMD5Mode != want {
				t.Fatalf("Factory.Open etag mode = %q, want %q", captured.ETagMD5Mode, want)
			}
		})
	}
}

func TestCryptExportS3ProviderMappingAndOptions(t *testing.T) {
	cases := []struct {
		provider string
		want     string
	}{
		{provider: "Garage", want: "Other"},
		{provider: "RustFS", want: "Other"},
		{provider: "VolcengineTOS", want: "Other"},
		{provider: "Ceph", want: "Ceph"},
		{provider: "SeaweedFS", want: "SeaweedFS"},
		{provider: "HuaweiOBS", want: "HuaweiOBS"},
		{provider: "TencentCOS", want: "TencentCOS"},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			export, err := BuildCryptExport(CryptExportRequest{
				RemoteID:   "s3-export",
				RemoteName: "S3 Export",
				Driver:     DriverS3,
				Config: map[string]string{
					"provider":          tc.provider,
					"endpoint":          "https://s3.example.com",
					"region":            "us-east-1",
					"bucket":            "bucket",
					"access_key_id":     "access",
					"secret_access_key": "secret",
					"list_version":      "1",
					"disable_http2":     "true",
					"etag_md5":          "never",
				},
				CryptConfig: map[string]string{"password": "crypt-password"},
			})
			if err != nil {
				t.Fatalf("BuildCryptExport: %v", err)
			}
			if !strings.Contains(export.Config, "provider = "+tc.want+"\n") {
				t.Fatalf("provider mapping missing %q:\n%s", tc.want, export.Config)
			}
			if !strings.Contains(export.Config, "list_version = 1\n") ||
				!strings.Contains(export.Config, "disable_http2 = true\n") {
				t.Fatalf("extended S3 options missing:\n%s", export.Config)
			}
			if strings.Contains(export.Config, "etag_md5") {
				t.Fatalf("etag_md5 must not be exported to official rclone config:\n%s", export.Config)
			}
		})
	}
}
