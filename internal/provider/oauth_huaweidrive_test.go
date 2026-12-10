package provider_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestBuildHuaweiDriveAuthURL(t *testing.T) {
	raw, err := provider.BuildHuaweiDriveAuthURL(
		"huawei-client",
		"state-huawei",
		provider.PKCEPair{},
		"http://127.0.0.1:53682/",
	)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if got := q.Get("client_id"); got != "huawei-client" {
		t.Fatalf("client_id = %q", got)
	}
	if got := q.Get("scope"); got != provider.HuaweiDriveScope {
		t.Fatalf("scope = %q", got)
	}
	if got := q.Get("access_type"); got != "offline" {
		t.Fatalf("access_type = %q", got)
	}
	if got := q.Get("code_challenge"); got != "" {
		t.Fatalf("unexpected code_challenge = %q", got)
	}
	if got := q.Get("state"); got != "state-huawei" {
		t.Fatalf("state = %q", got)
	}
}

func TestExchangeHuaweiDriveAuthCode(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.Form.Get("grant_type"); got != "authorization_code" {
			t.Errorf("grant_type = %q", got)
		}
		if got := r.Form.Get("code"); got != "huawei-code" {
			t.Errorf("code = %q", got)
		}
		if got := r.Form.Get("client_id"); got != "huawei-client" {
			t.Errorf("client_id = %q", got)
		}
		if got := r.Form.Get("client_secret"); got != "huawei-secret" {
			t.Errorf("client_secret = %q", got)
		}
		if got := r.Form.Get("code_verifier"); got != "" {
			t.Errorf("code_verifier = %q", got)
		}
		if got := r.Form.Get("redirect_uri"); got != "http://127.0.0.1:53682/" {
			t.Errorf("redirect_uri = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "huawei-access",
			"refresh_token": "huawei-refresh",
			"token_type":    "Bearer",
			"expires_in":    3600,
			"scope":         provider.HuaweiDriveScope,
		})
	}))
	defer tokenSrv.Close()
	defer provider.SetAdditionalOAuthTokenEndpointOverrides("", tokenSrv.URL)()

	tok, err := provider.ExchangeHuaweiDriveAuthCode(
		context.Background(),
		tokenSrv.Client(),
		"huawei-client",
		"huawei-secret",
		"huawei-code",
		"",
		"http://127.0.0.1:53682/",
	)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "huawei-access" || tok.RefreshToken != "huawei-refresh" {
		t.Fatalf("unexpected token: %+v", tok)
	}
	if tok.Expiry.IsZero() || !strings.EqualFold(tok.TokenType, "Bearer") {
		t.Fatalf("token type/expiry not normalized: %+v", tok)
	}
}

func TestExchangeHuaweiDriveAuthCodeRequiresRefreshToken(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "huawei-access-only",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer tokenSrv.Close()
	defer provider.SetAdditionalOAuthTokenEndpointOverrides("", tokenSrv.URL)()

	_, err := provider.ExchangeHuaweiDriveAuthCode(
		context.Background(),
		tokenSrv.Client(),
		"huawei-client",
		"huawei-secret",
		"huawei-code",
		"",
		"http://127.0.0.1:53682/",
	)
	if err == nil || !strings.Contains(err.Error(), "refresh_token") {
		t.Fatalf("expected missing refresh_token error, got %v", err)
	}
}
