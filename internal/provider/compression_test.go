package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

func TestFactoryCompressionSectionChain(t *testing.T) {
	for _, crypt := range []bool{false, true} {
		name := "plain"
		if crypt {
			name = "crypt"
		}
		t.Run(name, func(t *testing.T) {
			storage := NewSQLiteConfigStorage()
			factory := NewFactory(storage, nil, nil)
			var openedSpec string
			factory.rcloneOpen = func(_ context.Context, spec string) (fs.Fs, error) {
				openedSpec = spec
				return newStubRcloneFs(hash.NewHashSet(hash.MD5)), nil
			}
			spec := RemoteSpec{
				ID:                 "compress-" + name,
				Driver:             DriverWebDAV,
				Config:             map[string]string{"url": "https://dav.example.com"},
				CompressionEnabled: true,
				CompressionMode:    "zstd",
				CompressionLevel:   3,
			}
			if crypt {
				spec.CryptEnabled = true
				spec.CryptConfig = map[string]string{"password": "secret"}
			}
			backend, err := factory.Open(context.Background(), spec)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer backend.Close()

			if !strings.HasPrefix(openedSpec, "compress_") || !strings.HasSuffix(openedSpec, ":") {
				t.Fatalf("opened spec = %q, want outermost compress section", openedSpec)
			}
			section := strings.TrimSuffix(openedSpec, ":")
			values, ok := storage.GetSection(section)
			if !ok || values["type"] != "compress" || values["mode"] != "zstd" || values["level"] != "3" {
				t.Fatalf("compress section = %+v, ok=%v", values, ok)
			}
			if crypt {
				if !strings.HasPrefix(values["remote"], "crypt_") {
					t.Fatalf("compress remote = %q, want crypt inner section", values["remote"])
				}
			} else {
				if strings.HasPrefix(values["remote"], "crypt_") {
					t.Fatalf("plain compress remote unexpectedly crypt: %q", values["remote"])
				}
			}
			caps := backend.Capabilities()
			if !caps.CompressionEnabled || caps.SupportsDelta {
				t.Fatalf("compression capabilities = %+v", caps)
			}
		})
	}
}

func TestCompressionSupportedMapsGoogleDriveName(t *testing.T) {
	if !CompressionSupported(DriverGDrive) {
		t.Fatal("gdrive compression should be supported through rclone drive backend")
	}
}
