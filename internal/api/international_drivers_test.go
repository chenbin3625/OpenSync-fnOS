package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestInternationalRcloneRemoteCreateValidationAndMasking(t *testing.T) {
	_, _, _, handler := newDriversTestServer(t)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}

	for _, body := range []string{
		`{"driver":"dropbox","name":"Dropbox","config":{}}`,
		`{"driver":"mega","name":"MEGA","config":{"user":"user@example.com"}}`,
		`{"driver":"pcloud","name":"pCloud","config":{"hostname":"api.pcloud.com"}}`,
		`{"driver":"iclouddrive","name":"iCloud","config":{"apple_id":"user@example.com","password":"pass"}}`,
		`{"driver":"pcloud","name":"pCloud","config":{"token":"{\"access_token\":\"a\"}","hostname":"invalid.example.com"}}`,
		`{"driver":"iclouddrive","name":"iCloud","config":{"apple_id":"user@example.com","password":"pass","trust_token":"trust","service":"photos"}}`,
	} {
		if rec := request(http.MethodPost, "/api/v1/remotes", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected invalid config to be rejected: %d %s", rec.Code, rec.Body.String())
		}
	}

	token := `{\"access_token\":\"access-secret\",\"refresh_token\":\"refresh-secret\"}`
	cases := []struct {
		name       string
		body       string
		driver     string
		maskedKeys []string
	}{
		{
			name:       "dropbox",
			body:       `{"driver":"dropbox","name":"Dropbox","config":{"token":"` + token + `","client_secret":"dropbox-secret"}}`,
			driver:     "dropbox",
			maskedKeys: []string{"token", "client_secret"},
		},
		{
			name:       "mega",
			body:       `{"driver":"mega","name":"MEGA","config":{"user":"user@example.com","pass":"mega-secret","2fa":"123456"}}`,
			driver:     "mega",
			maskedKeys: []string{"pass", "2fa"},
		},
		{
			name:       "pcloud",
			body:       `{"driver":"pcloud","name":"pCloud","config":{"token":"` + token + `","hostname":"eapi.pcloud.com","root_folder_id":"42","username":"pcloud-user","password":"pcloud-secret"}}`,
			driver:     "pcloud",
			maskedKeys: []string{"token", "password"},
		},
		{
			name:       "pcloud_password_login",
			body:       `{"driver":"pcloud","name":"pCloud Login","config":{"hostname":"api.pcloud.com","username":"pcloud-user","password":"pcloud-secret"}}`,
			driver:     "pcloud",
			maskedKeys: []string{"password"},
		},
		{
			name:       "iclouddrive",
			body:       `{"driver":"iclouddrive","name":"iCloud","config":{"apple_id":"user@example.com","password":"apple-secret","trust_token":"trust-secret","cookies":"cookie-secret","region":"global"}}`,
			driver:     "iclouddrive",
			maskedKeys: []string{"password", "trust_token", "cookies"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := request(http.MethodPost, "/api/v1/remotes", tc.body)
			if rec.Code != http.StatusCreated {
				t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
			}
			var response struct {
				Data store.Remote `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if response.Data.Driver != tc.driver || response.Data.RateLimitQPS != 0 {
				t.Fatalf("unexpected remote defaults: %+v", response.Data)
			}
			for _, key := range tc.maskedKeys {
				if response.Data.Config[key] != "********" {
					t.Fatalf("expected %s to be masked, got %q", key, response.Data.Config[key])
				}
			}
			if strings.Contains(rec.Body.String(), "access-secret") ||
				strings.Contains(rec.Body.String(), "refresh-secret") {
				t.Fatalf("OAuth token leaked in response: %s", rec.Body.String())
			}
		})
	}
}

func TestPCloudAuthModeUpdateClearsStaleCredentials(t *testing.T) {
	_, _, _, handler := newDriversTestServer(t)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
	token := `{\"access_token\":\"access-secret\"}`
	rec := request(http.MethodPost, "/api/v1/remotes",
		`{"driver":"pcloud","name":"pCloud","config":{"auth_mode":"token","token":"`+token+`","hostname":"api.pcloud.com"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}

	update := func(body string) store.Remote {
		rec := request(http.MethodPut, "/api/v1/remotes/"+created.Data.ID, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
		}
		var response struct {
			Data store.Remote `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode update: %v", err)
		}
		return response.Data
	}

	// Toggling to password mode must drop the old token so OpenSync performs a fresh login.
	updated := update(`{"name":"pCloud","config":{"auth_mode":"password","username":"user@example.com","password":"pcloud-secret"}}`)
	if updated.Config["token"] != "" {
		t.Fatalf("expected token to be cleared in password mode, got %+v", updated.Config)
	}
	if updated.Config["password"] != "********" {
		t.Fatalf("expected password to be stored and masked, got %+v", updated.Config)
	}

	// Toggling back to token mode must keep the newly supplied token and drop cleanup credentials.
	updated = update(`{"name":"pCloud","config":{"auth_mode":"token","token":"` + token + `"}}`)
	if updated.Config["username"] != "" || updated.Config["password"] != "" {
		t.Fatalf("expected cleanup credentials to be cleared in token mode, got %+v", updated.Config)
	}
	if updated.Config["token"] != "********" {
		t.Fatalf("expected supplied token to be stored and masked, got %+v", updated.Config)
	}

	// Changing regions invalidates region-bound credentials.
	euToken := `{\"access_token\":\"eu-secret\"}`
	updated = update(`{"name":"pCloud","config":{"auth_mode":"token","token":"` + euToken + `","hostname":"eapi.pcloud.com"}}`)
	if updated.Config["token"] != "********" || updated.Config["password"] != "" {
		t.Fatalf("expected new region token to be kept and stale password cleared, got %+v", updated.Config)
	}
}
