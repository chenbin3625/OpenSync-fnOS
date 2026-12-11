package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func boxJWTConfigForTest(t *testing.T) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"boxAppSettings": map[string]any{
			"clientID":     "box-client",
			"clientSecret": "box-secret",
			"appAuth": map[string]any{
				"publicKeyID": "key-id",
				"privateKey":  "-----BEGIN PRIVATE KEY-----\nAAA\n-----END PRIVATE KEY-----",
				"passphrase":  "pass",
			},
		},
		"enterpriseID": "12345",
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRcloneStorageRemoteCRUDValidationAndMasking(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
	create := func(name, driver string, cfg map[string]string) map[string]any {
		payload, err := json.Marshal(map[string]any{"name": name, "driver": driver, "config": cfg})
		if err != nil {
			t.Fatal(err)
		}
		rec := request(http.MethodPost, "/api/v1/remotes", string(payload))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", driver, rec.Code, rec.Body.String())
		}
		var out struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Data
	}

	box := create("Box", "box", map[string]string{
		"auth_mode":          "jwt",
		"config_credentials": boxJWTConfigForTest(t),
		"box_sub_type":       "user",
		"root_folder_id":     "0",
	})
	boxConfig := box["config"].(map[string]any)
	if boxConfig["config_credentials"] != "********" || boxConfig["root_folder_id"] != "0" {
		t.Fatalf("unexpected box response config: %+v", boxConfig)
	}

	azure := create("Azure", "azureblob", map[string]string{
		"auth_mode": "key",
		"account":   "acct",
		"key":       "azure-secret",
		"container": "photos-01",
	})
	azureConfig := azure["config"].(map[string]any)
	if azureConfig["key"] != "********" || azureConfig["container"] != "photos-01" ||
		azureConfig["directory_markers"] != "true" {
		t.Fatalf("unexpected azure response config: %+v", azureConfig)
	}

	seafile := create("Seafile", "seafile", map[string]string{
		"url":        "https://seafile.example.com",
		"user":       "user@example.com",
		"auth_token": "seafile-token",
		"library":    "My Library",
	})
	seafileConfig := seafile["config"].(map[string]any)
	if seafileConfig["auth_token"] != "********" || seafileConfig["url"] != "https://seafile.example.com/" {
		t.Fatalf("unexpected seafile response config: %+v", seafileConfig)
	}

	// Masked credentials on edit must preserve the stored values.
	boxID := box["id"].(string)
	rec := request(http.MethodPut, "/api/v1/remotes/"+boxID, `{"config":{"config_credentials":"********","root_folder_id":"42"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update box: %d %s", rec.Code, rec.Body.String())
	}
	savedBox, err := st.GetRemote(t.Context(), cipher, boxID)
	if err != nil {
		t.Fatal(err)
	}
	if savedBox.Config["config_credentials"] == "********" || savedBox.Config["root_folder_id"] != "42" {
		t.Fatalf("box masked update damaged config: %+v", savedBox.Config)
	}

	azureID := azure["id"].(string)
	rec = request(http.MethodPut, "/api/v1/remotes/"+azureID, `{"config":{"key":"********","container":"photos-02"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update azure: %d %s", rec.Code, rec.Body.String())
	}
	savedAzure, err := st.GetRemote(t.Context(), cipher, azureID)
	if err != nil {
		t.Fatal(err)
	}
	if savedAzure.Config["key"] != "azure-secret" || savedAzure.Config["container"] != "photos-02" {
		t.Fatalf("azure masked update damaged config: %+v", savedAzure.Config)
	}

	seafileID := seafile["id"].(string)
	rec = request(http.MethodPut, "/api/v1/remotes/"+seafileID, `{"config":{"auth_token":"********","library":"Renamed Library"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update seafile: %d %s", rec.Code, rec.Body.String())
	}
	savedSeafile, err := st.GetRemote(t.Context(), cipher, seafileID)
	if err != nil {
		t.Fatal(err)
	}
	if savedSeafile.Config["auth_token"] != "seafile-token" || savedSeafile.Config["library"] != "Renamed Library" {
		t.Fatalf("seafile masked update damaged config: %+v", savedSeafile.Config)
	}

	// Changing the Seafile account URL invalidates the old token.
	rec = request(http.MethodPut, "/api/v1/remotes/"+seafileID, `{"config":{"url":"https://other.example.com"}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_SEAFILE_CONFIG") {
		t.Fatalf("seafile URL change should require a new token: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRcloneStorageCreateValidation(t *testing.T) {
	_, _, _, handler := newDriversTestServer(t)
	request := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(body)))
		return rec
	}
	cases := []struct {
		name string
		body string
		code string
	}{
		{"box missing auth", `{"name":"box","driver":"box","config":{}}`, "INVALID_BOX_CONFIG"},
		{"azure bad container", `{"name":"az","driver":"azureblob","config":{"auth_mode":"key","account":"acct","key":"k","container":"BAD"}}`, "INVALID_AZUREBLOB_CONFIG"},
		{"seafile missing token", `{"name":"sf","driver":"seafile","config":{"url":"https://sf.example.com/","user":"u"}}`, "INVALID_SEAFILE_CONFIG"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := request(tc.body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.code) {
				t.Fatalf("got %d %s, want 400 %s", rec.Code, rec.Body.String(), tc.code)
			}
		})
	}
}

func TestSeafileAuthTokenEndpoint(t *testing.T) {
	_, _, _, handler := newDriversTestServer(t)
	seafile := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api2/auth-token/" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Username == "2fa" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"non_field_errors":["Two factor authentication is required"]}`))
			return
		}
		if req.Username == "2fa400" {
			w.Header().Set("X-Seafile-OTP", "required")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"non_field_errors":["Two factor authentication is required"]}`))
			return
		}
		if req.Password != "pass" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"non_field_errors":["invalid credentials"]}`))
			return
		}
		_, _ = w.Write([]byte(`{"token":"seafile-auth-token"}`))
	}))
	defer seafile.Close()

	request := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/seafile/auth-token", strings.NewReader(body)))
		return rec
	}
	payload := fmt.Sprintf(`{"url":%q,"user":"user","pass":"pass"}`, seafile.URL)
	rec := request(payload)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "seafile-auth-token") {
		t.Fatalf("auth token endpoint: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("auth token Cache-Control = %q, want no-store", got)
	}

	payload = fmt.Sprintf(`{"url":%q,"user":"2fa","pass":"pass"}`, seafile.URL)
	rec = request(payload)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"requires_2fa":true`) {
		t.Fatalf("2FA response: %d %s", rec.Code, rec.Body.String())
	}

	payload = fmt.Sprintf(`{"url":%q,"user":"2fa400","pass":"pass"}`, seafile.URL)
	rec = request(payload)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"requires_2fa":true`) {
		t.Fatalf("2FA 400 response: %d %s", rec.Code, rec.Body.String())
	}
}
