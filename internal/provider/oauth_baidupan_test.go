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

func TestBuildBaiduPanAuthURL(t *testing.T) {
	raw, err := provider.BuildBaiduPanAuthURL(
		"baidu-client",
		"state-baidu",
		provider.PKCEPair{},
		"",
	)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if got := q.Get("client_id"); got != "baidu-client" {
		t.Fatalf("client_id = %q", got)
	}
	if got := q.Get("response_type"); got != "code" {
		t.Fatalf("response_type = %q", got)
	}
	if got := q.Get("redirect_uri"); got != provider.BaiduPanOOBRedirectURI {
		t.Fatalf("redirect_uri = %q", got)
	}
	if got := q.Get("scope"); got != provider.BaiduPanDefaultScope {
		t.Fatalf("scope = %q", got)
	}
	if got := q.Get("state"); got != "state-baidu" {
		t.Fatalf("state = %q", got)
	}
}

func TestExchangeBaiduPanAuthCode(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s", r.Method)
		}
		q := r.URL.Query()
		if q.Get("grant_type") != "authorization_code" ||
			q.Get("code") != "baidu-code" ||
			q.Get("client_id") != "baidu-client" ||
			q.Get("client_secret") != "baidu-secret" ||
			q.Get("redirect_uri") != "oob" {
			t.Errorf("unexpected query: %v", q)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "baidu-access",
			"refresh_token": "baidu-refresh",
			"expires_in":    2592000,
			"scope":         "basic netdisk",
		})
	}))
	defer tokenSrv.Close()
	defer provider.SetCloudOAuthTokenEndpointOverrides("", tokenSrv.URL)()

	tok, err := provider.ExchangeBaiduPanAuthCode(
		context.Background(),
		tokenSrv.Client(),
		"baidu-client",
		"baidu-secret",
		"baidu-code",
		"",
		"oob",
	)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "baidu-access" || tok.RefreshToken != "baidu-refresh" {
		t.Fatalf("unexpected token: %+v", tok)
	}
	if tok.Expiry.IsZero() || !strings.EqualFold(tok.TokenType, "Bearer") {
		t.Fatalf("token type/expiry not normalized: %+v", tok)
	}
}
