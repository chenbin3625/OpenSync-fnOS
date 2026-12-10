package provider_test

import (
	"context"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/quark"
)

func TestAdaptivePacerAIMDAndGlobalCooldown(t *testing.T) {
	p := provider.NewAdaptivePacer(4.0, 2)
	if got := p.CurrentQPS(); got != 4.0 {
		t.Fatalf("initial CurrentQPS = %v, want 4.0", got)
	}

	// Simulate 429 with explicit short Retry-After.
	applied := p.OnRateLimit(40 * time.Millisecond)
	if applied < 2*time.Second {
		// Default base cooldown is 2s; verify AIMD cut QPS in half and reduced concurrency.
		t.Fatalf("expected cooldown >= 2s, got %v", applied)
	}
	if got := p.CurrentQPS(); got != 2.0 {
		t.Fatalf("after 1st 429 CurrentQPS = %v, want 2.0", got)
	}
	if eff := p.EffectiveConcurrency(4); eff != 1 {
		t.Fatalf("EffectiveConcurrency during 429 = %d, want 1", eff)
	}
	if rem := p.CooldownRemaining(); rem <= 0 {
		t.Fatalf("expected positive CooldownRemaining, got %v", rem)
	}

	// Waiting with a shorter context deadline must respect global cooldown and cancel.
	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := p.Wait(shortCtx); err == nil {
		t.Fatalf("expected Wait to block on global cooldown until context deadline")
	}

	// Simulate consecutive successes -> AIMD gentle recovery toward 4.0.
	for i := 0; i < 10; i++ {
		p.OnSuccess()
	}
	if got := p.CurrentQPS(); got <= 2.0 {
		t.Fatalf("expected CurrentQPS to recover above 2.0 after 10 successes, got %v", got)
	}
	if got := p.ConsecutiveRateLimits(); got != 0 {
		t.Fatalf("ConsecutiveRateLimits = %d, want 0 after successes", got)
	}

	// Verify account-level transfer slot cap.
	if err := p.AcquireTransferSlot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := p.AcquireTransferSlot(context.Background()); err != nil {
		t.Fatal(err)
	}
	slotCtx, slotCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer slotCancel()
	if err := p.AcquireTransferSlot(slotCtx); err == nil {
		t.Fatalf("expected 3rd transfer slot acquire to block when cap=2")
	}
	p.ReleaseTransferSlot()
	if err := p.AcquireTransferSlot(context.Background()); err != nil {
		t.Fatalf("expected slot acquire to succeed after release: %v", err)
	}
	p.ReleaseTransferSlot()
	p.ReleaseTransferSlot()
}

func TestFactorySharesPacerAcrossTasksForSameRemote(t *testing.T) {
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, nil)
	factory.SetQuarkOpener(func(_ context.Context, opts provider.QuarkOptions) (provider.Backend, error) {
		return quark.NewClient(quark.Config{
			Provider:     opts.Provider,
			Cookie:       opts.Cookie,
			RateLimitQPS: opts.RateLimitQPS,
			Pacer:        opts.Pacer,
		})
	})

	b1, err := factory.Open(context.Background(), provider.RemoteSpec{
		ID:           "remote-shared-1",
		Driver:       provider.DriverQuark,
		Config:       map[string]string{"cookie": "test=1"},
		RateLimitQPS: 2.0,
		RemoteRoot:   "/Photos",
	})
	if err != nil {
		t.Fatalf("Open b1: %v", err)
	}
	defer b1.Close()

	b2, err := factory.Open(context.Background(), provider.RemoteSpec{
		ID:           "remote-shared-1",
		Driver:       provider.DriverQuark,
		Config:       map[string]string{"cookie": "test=1"},
		RateLimitQPS: 2.0,
		RemoteRoot:   "/Documents",
	})
	if err != nil {
		t.Fatalf("Open b2: %v", err)
	}
	defer b2.Close()

	p1 := b1.(provider.PacerProvider).Pacer()
	p2 := b2.(provider.PacerProvider).Pacer()
	if p1 == nil || p2 == nil || p1 != p2 {
		t.Fatalf("expected same shared AdaptivePacer for same remote_id, got p1=%p p2=%p", p1, p2)
	}
	if factory.PacerFor("remote-shared-1") != p1 {
		t.Fatalf("Factory.PacerFor returned different pacer")
	}
}

func TestS3SharedPacerAcrossDirectAndCrypt(t *testing.T) {
	previous := provider.GetS3Opener()
	defer provider.RegisterS3Opener(previous)
	provider.RegisterS3Opener(newS3Opener())

	mock := newMockRcloneS3Server("test-bucket", "AKIA-TEST")
	defer mock.Close()

	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	directConfig := map[string]string{
		"provider":          "Minio",
		"endpoint":          mock.URL(),
		"region":            "us-east-1",
		"bucket":            "test-bucket",
		"access_key_id":     "AKIA-TEST",
		"secret_access_key": "SECRET-TEST",
		"force_path_style":  "true",
	}

	direct, err := factory.Open(context.Background(), provider.RemoteSpec{
		ID:           "s3-shared-pacer",
		Driver:       provider.DriverS3,
		RemoteRoot:   "/Plain",
		RateLimitQPS: 50,
		Config:       directConfig,
		ProxyURL:     "direct",
	})
	if err != nil {
		t.Fatalf("open direct S3: %v", err)
	}
	defer direct.Close()

	crypt, err := factory.Open(context.Background(), provider.RemoteSpec{
		ID:           "s3-shared-pacer",
		Driver:       provider.DriverS3,
		CryptEnabled: true,
		RemoteRoot:   "/Vault",
		RateLimitQPS: 50,
		Config:       directConfig,
		CryptConfig: map[string]string{
			"password":  "s3-shared-pacer-pass",
			"password2": "s3-shared-pacer-salt",
		},
		ProxyURL: "direct",
	})
	if err != nil {
		t.Fatalf("open crypt S3: %v", err)
	}
	defer crypt.Close()

	directPacer, ok := direct.(provider.PacerProvider)
	if !ok || directPacer.Pacer() == nil {
		t.Fatal("direct S3 backend does not expose the shared pacer")
	}
	cryptPacer, ok := crypt.(provider.PacerProvider)
	if !ok || cryptPacer.Pacer() == nil {
		t.Fatal("crypt S3 backend does not expose the shared pacer")
	}
	if directPacer.Pacer() != cryptPacer.Pacer() {
		t.Fatalf("direct and crypt S3 use different pacers: %p vs %p", directPacer.Pacer(), cryptPacer.Pacer())
	}
	if factory.PacerFor("s3-shared-pacer") != directPacer.Pacer() {
		t.Fatal("Factory.PacerFor returned a different S3 pacer")
	}
}
