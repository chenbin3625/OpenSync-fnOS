package provider_test

import (
	"context"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestGuangYaPanFactoryDirectAndCryptOptions(t *testing.T) {
	const qps = 6.5
	openWithCapture := func(t *testing.T, spec provider.RemoteSpec) provider.GuangYaPanOptions {
		t.Helper()
		factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
		var captured provider.GuangYaPanOptions
		factory.SetGuangYaPanOpener(func(_ context.Context, opts provider.GuangYaPanOptions) (provider.Backend, error) {
			captured = opts
			return newMemCloudBackend(provider.DriverGuangYaPan), nil
		})
		backend, err := factory.Open(context.Background(), spec)
		if err != nil {
			t.Fatalf("Factory.Open: %v", err)
		}
		t.Cleanup(func() { _ = backend.Close() })
		return captured
	}

	baseSpec := provider.RemoteSpec{
		ID:                    "guangyapan-options",
		Driver:                provider.DriverGuangYaPan,
		ProxyURL:              "direct",
		RateLimitQPS:          qps,
		SkipCredentialRefresh: true,
		Config:                map[string]string{"access_token": "test-access"},
	}

	t.Run("direct", func(t *testing.T) {
		opts := openWithCapture(t, baseSpec)
		if !opts.SkipCredentialRefresh || opts.RateLimitQPS != qps {
			t.Fatalf("direct options skip=%t qps=%v, want true/%v", opts.SkipCredentialRefresh, opts.RateLimitQPS, qps)
		}
		if opts.Pacer == nil || opts.Pacer.BaseQPS() != qps {
			t.Fatalf("direct pacer = %+v, want shared pacer with qps %v", opts.Pacer, qps)
		}
	})

	t.Run("crypt", func(t *testing.T) {
		spec := baseSpec
		spec.ID = "guangyapan-options-crypt"
		spec.CryptEnabled = true
		spec.CryptConfig = map[string]string{"password": "test-only-crypt-password"}
		opts := openWithCapture(t, spec)
		if !opts.SkipCredentialRefresh || opts.RateLimitQPS != qps {
			t.Fatalf("crypt options skip=%t qps=%v, want true/%v", opts.SkipCredentialRefresh, opts.RateLimitQPS, qps)
		}
		if opts.Pacer == nil || opts.Pacer.BaseQPS() != qps {
			t.Fatalf("crypt pacer = %+v, want shared pacer with qps %v", opts.Pacer, qps)
		}
		if opts.OnCredentialUpdate == nil {
			t.Fatal("crypt options should persist refreshed credentials through the rclone mapper")
		}
	})
}
