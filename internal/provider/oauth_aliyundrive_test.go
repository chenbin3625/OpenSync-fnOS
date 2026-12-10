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

func TestBuildAliyunDriveAuthURL(t *testing.T) {
	raw, err := provider.BuildAliyunDriveAuthURL(
		"aliyun-client",
		"state-aliyun",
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
	if got := q.Get("client_id"); got != "aliyun-client" {
		t.Fatalf("client_id = %q", got)
	}
	if got := q.Get("response_type"); got != "code" {
		t.Fatalf("response_type = %q", got)
	}
	if got := q.Get("redirect_uri"); got != provider.AliyunDriveOOBRedirectURI {
		t.Fatalf("redirect_uri = %q", got)
	}
	if got := q.Get("scope"); got != provider.AliyunDriveDefaultScope {
		t.Fatalf("scope = %q", got)
	}
	if got := q.Get("state"); got != "state-aliyun" {
		t.Fatalf("state = %q", got)
	}
}

func TestExchangeAliyunDriveAuthCode(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request: method=%s content-type=%s", r.Method, r.Header.Get("Content-Type"))
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if payload["client_id"] != "aliyun-client" ||
			payload["client_secret"] != "aliyun-secret" ||
			payload["grant_type"] != "authorization_code" ||
			payload["code"] != "aliyun-code" ||
			payload["redirect_uri"] != "oob" {
			t.Errorf("unexpected request payload: %+v", payload)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token_type":    "Bearer",
			"access_token":  "aliyun-access",
			"refresh_token": "aliyun-refresh",
			"expires_in":    7200,
		})
	}))
	defer tokenSrv.Close()
	defer provider.SetCloudOAuthTokenEndpointOverrides(tokenSrv.URL, "")()

	tok, err := provider.ExchangeAliyunDriveAuthCode(
		context.Background(),
		tokenSrv.Client(),
		"aliyun-client",
		"aliyun-secret",
		"aliyun-code",
		"",
		"oob",
	)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "aliyun-access" || tok.RefreshToken != "aliyun-refresh" {
		t.Fatalf("unexpected token: %+v", tok)
	}
	if tok.Expiry.IsZero() || !strings.EqualFold(tok.TokenType, "Bearer") {
		t.Fatalf("token type/expiry not normalized: %+v", tok)
	}
}
