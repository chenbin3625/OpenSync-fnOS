package provider_test

import (
	"context"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestFactorySharesBaiduPanSession(t *testing.T) {
	factory := provider.NewFactory(nil, nil, func(string, int64, map[string]string, map[string]string) error {
		return nil
	})
	var sessions []*provider.BaiduPanSession
	factory.SetBaiduPanOpener(func(_ context.Context, opts provider.BaiduPanOptions) (provider.Backend, error) {
		sessions = append(sessions, opts.Session)
		return newMemCloudBackend(provider.DriverBaiduPan), nil
	})

	spec := provider.RemoteSpec{
		ID:       "baidu-session-test",
		Revision: 7,
		Driver:   provider.DriverBaiduPan,
		Config: map[string]string{
			"access_token":  "access-old",
			"refresh_token": "refresh-old",
		},
	}
	for i := 0; i < 2; i++ {
		backend, err := factory.Open(context.Background(), spec)
		if err != nil {
			t.Fatalf("Open #%d: %v", i, err)
		}
		_ = backend.Close()
	}
	if len(sessions) != 2 || sessions[0] == nil || sessions[0] != sessions[1] {
		t.Fatalf("expected the same non-nil session across opens, got %#v", sessions)
	}
}

func TestNewCredentialUpdaterClearsBaiduPanExpiry(t *testing.T) {
	spec := provider.RemoteSpec{
		ID:       "baidu-expiry-test",
		Revision: 3,
		Driver:   provider.DriverBaiduPan,
		Config: map[string]string{
			"access_token":     "access-old",
			"refresh_token":    "refresh-old",
			"token_expires_at": "2026-01-01T00:00:00Z",
		},
	}
	var saved map[string]string
	update := provider.NewCredentialUpdater(spec, func(_ string, _ int64, _, changes map[string]string) error {
		saved = changes
		return nil
	})
	if err := update(map[string]string{
		"access_token":     "access-new",
		"refresh_token":    "refresh-new",
		"token_expires_at": "",
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if saved["access_token"] != "access-new" || saved["refresh_token"] != "refresh-new" {
		t.Fatalf("unexpected token update: %+v", saved)
	}
	expiry, ok := saved["token_expires_at"]
	if !ok || expiry != "" {
		t.Fatalf("expected token_expires_at to be cleared, got %q (present=%v)", expiry, ok)
	}
}
