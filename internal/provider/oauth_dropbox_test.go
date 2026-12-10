package provider_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestBuildDropboxAuthURL(t *testing.T) {
	pkce := provider.PKCEPair{
		Verifier:  "verifier-123",
		Challenge: "challenge-456",
		Method:    "S256",
	}
	raw, err := provider.BuildDropboxAuthURL(
		"app-key",
		"state-789",
		pkce,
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
	if got := q.Get("client_id"); got != "app-key" {
		t.Fatalf("client_id = %q", got)
	}
	if got := q.Get("response_type"); got != "code" {
		t.Fatalf("response_type = %q", got)
	}
	if got := q.Get("redirect_uri"); got != "http://127.0.0.1:53682/" {
		t.Fatalf("redirect_uri = %q", got)
	}
	if got := q.Get("token_access_type"); got != "offline" {
		t.Fatalf("token_access_type = %q", got)
	}
	if got := q.Get("code_challenge"); got != "challenge-456" {
		t.Fatalf("code_challenge = %q", got)
	}
	if got := q.Get("code_challenge_method"); got != "S256" {
		t.Fatalf("code_challenge_method = %q", got)
	}
	if got := q.Get("state"); got != "state-789" {
		t.Fatalf("state = %q", got)
	}
	if got := q.Get("scope"); !strings.Contains(got, "files.content.read") {
		t.Fatalf("scope = %q", got)
	}
}

func TestExchangeDropboxAuthCode(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.Form.Get("grant_type"); got != "authorization_code" {
			t.Errorf("grant_type = %q", got)
		}
		if got := r.Form.Get("code"); got != "code-1" {
			t.Errorf("code = %q", got)
		}
		if got := r.Form.Get("client_id"); got != "app-key" {
			t.Errorf("client_id = %q", got)
		}
		if got := r.Form.Get("client_secret"); got != "app-secret" {
			t.Errorf("client_secret = %q", got)
		}
		if got := r.Form.Get("code_verifier"); got != "verifier-1" {
			t.Errorf("code_verifier = %q", got)
		}
		if got := r.Form.Get("redirect_uri"); got != "http://127.0.0.1:53682/" {
			t.Errorf("redirect_uri = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "dropbox-access",
			"refresh_token": "dropbox-refresh",
			"token_type":    "bearer",
			"expires_in":    3600,
			"scope":         provider.DropboxDefaultScope,
		})
	}))
	defer tokenSrv.Close()
	defer provider.SetAdditionalOAuthTokenEndpointOverrides(tokenSrv.URL, "")()

	tok, err := provider.ExchangeDropboxAuthCode(
		context.Background(),
		tokenSrv.Client(),
		"app-key",
		"app-secret",
		"code-1",
		"verifier-1",
		"http://127.0.0.1:53682/",
	)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "dropbox-access" || tok.RefreshToken != "dropbox-refresh" {
		t.Fatalf("unexpected token: %+v", tok)
	}
	if tok.TokenType != "bearer" || tok.Expiry.IsZero() {
		t.Fatalf("token type/expiry not normalized: %+v", tok)
	}
}

func TestExchangeDropboxAuthCodeInvalidGrant(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"code expired"}`))
	}))
	defer tokenSrv.Close()
	defer provider.SetAdditionalOAuthTokenEndpointOverrides(tokenSrv.URL, "")()

	_, err := provider.ExchangeDropboxAuthCode(
		context.Background(),
		tokenSrv.Client(),
		"app-key",
		"",
		"code-2",
		"verifier-2",
		"http://127.0.0.1:53682/",
	)
	if !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", err)
	}
}
