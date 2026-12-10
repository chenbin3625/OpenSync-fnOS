package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestPikPakRemoteCreateValidationAndSystemInfo(t *testing.T) {
	_, _, _, handler := newDriversTestServer(t)

	infoRec := httptest.NewRecorder()
	handler.ServeHTTP(infoRec, httptest.NewRequest(http.MethodGet, "/api/v1/system/info", nil))
	if infoRec.Code != http.StatusOK {
		t.Fatalf("system info status = %d body=%s", infoRec.Code, infoRec.Body.String())
	}
	var info struct {
		Data struct {
			SupportedDrivers []string `json:"supported_drivers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(infoRec.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, driver := range info.Data.SupportedDrivers {
		if driver == "pikpak" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pikpak missing from supported_drivers: %v", info.Data.SupportedDrivers)
	}

	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", bytes.NewReader([]byte(`{
		"name":"PikPak invalid","driver":"pikpak","config":{"username":"only"}
	}`))))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid create status = %d body=%s", badRec.Code, badRec.Body.String())
	}

	createRec := httptest.NewRecorder()
	handler.ServeHTTP(createRec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", bytes.NewReader([]byte(`{
		"name":"PikPak main","driver":"pikpak","config":{
			"refresh_token":"refresh-secret","platform":"web","root_folder_id":"root-folder",
			"device_id":"0123456789abcdef0123456789abcdef"
		}
	}`))))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Data struct {
			Driver       string  `json:"driver"`
			RateLimitQPS float64 `json:"rate_limit_qps"`
			ConfigMasked struct {
				RefreshToken string `json:"refresh_token"`
			} `json:"config"`
		} `json:"data"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Data.Driver != "pikpak" || created.Data.RateLimitQPS !=
		provider.DefaultCapabilities(provider.DriverPikPak).DefaultQPS {
		t.Fatalf("created remote = %+v", created.Data)
	}
	if created.Data.ConfigMasked.RefreshToken != "********" {
		t.Fatalf("refresh token not masked: %+v", created.Data.ConfigMasked)
	}
}

func TestPikPakVerifyEndpoint(t *testing.T) {
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/shield/captcha/init":
			_ = json.NewEncoder(w).Encode(map[string]any{"captcha_token": "captcha-remote", "expires_in": 300})
		case "/drive/v1/about":
			if r.Header.Get("Authorization") != "Bearer access-token" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"error_code":16,"error":"unauthenticated"}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"quota":{"limit":"1","usage":"0"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloud.Close()

	srv, _, _, handler := newDriversTestServer(t)
	srv.pikpakVerifyOptionsHook = func(opts *provider.PikPakOptions) {
		opts.APIBaseURL = cloud.URL
		opts.AuthBaseURL = cloud.URL
		opts.Pacer = provider.NewAdaptivePacer(1000, 4)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/pikpak/verify", bytes.NewReader([]byte(`{
		"access_token":"access-token","platform":"web","device_id":"0123456789abcdef0123456789abcdef"
	}`))))
	if rec.Code != http.StatusOK {
		t.Fatalf("verify status = %d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		Data struct {
			Valid       bool   `json:"valid"`
			AccessToken string `json:"access_token"`
			DeviceID    string `json:"device_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.Data.Valid || response.Data.AccessToken != "access-token" ||
		response.Data.DeviceID != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("unexpected verify response: %+v", response.Data)
	}
}

func TestPikPakVerifyPasswordReturnsRotatedTokenAndExpiry(t *testing.T) {
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/shield/captcha/init":
			_ = json.NewEncoder(w).Encode(map[string]any{"captcha_token": "captcha-login", "expires_in": 300})
		case "/v1/auth/signin":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-login",
				"refresh_token": "refresh-login",
				"expires_in":    3600,
				"sub":           "user-login",
			})
		case "/drive/v1/about":
			if r.Header.Get("Authorization") != "Bearer access-login" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"error_code":16,"error":"unauthenticated"}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"quota":{"limit":"1","usage":"0"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloud.Close()

	srv, _, _, handler := newDriversTestServer(t)
	srv.pikpakVerifyOptionsHook = func(opts *provider.PikPakOptions) {
		opts.APIBaseURL = cloud.URL
		opts.AuthBaseURL = cloud.URL
		opts.Pacer = provider.NewAdaptivePacer(1000, 4)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/pikpak/verify", bytes.NewReader([]byte(`{
		"username":"user@example.com","password":"secret-pass",
		"platform":"web","device_id":"0123456789abcdef0123456789abcdef"
	}`))))
	if rec.Code != http.StatusOK {
		t.Fatalf("verify status = %d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		Data struct {
			Valid          bool   `json:"valid"`
			AccessToken    string `json:"access_token"`
			RefreshToken   string `json:"refresh_token"`
			TokenExpiresAt string `json:"token_expires_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.Data.Valid || response.Data.AccessToken != "access-login" ||
		response.Data.RefreshToken != "refresh-login" {
		t.Fatalf("unexpected verify response: %+v", response.Data)
	}
	if _, err := time.Parse(time.RFC3339, response.Data.TokenExpiresAt); err != nil {
		t.Fatalf("token expiry = %q: %v", response.Data.TokenExpiresAt, err)
	}
}

func TestPikPakVerifyRejectsUnknownRootFolder(t *testing.T) {
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/shield/captcha/init":
			_ = json.NewEncoder(w).Encode(map[string]any{"captcha_token": "captcha-1", "expires_in": 300})
		case "/drive/v1/about":
			_, _ = fmt.Fprint(w, `{"quota":{"limit":"1","usage":"0"}}`)
		case "/drive/v1/files/missing-folder":
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"error_code":404,"error":"file_not_found"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloud.Close()

	srv, _, _, handler := newDriversTestServer(t)
	srv.pikpakVerifyOptionsHook = func(opts *provider.PikPakOptions) {
		opts.APIBaseURL = cloud.URL
		opts.AuthBaseURL = cloud.URL
		opts.Pacer = provider.NewAdaptivePacer(1000, 4)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes/pikpak/verify", bytes.NewReader([]byte(`{
		"access_token":"access-token","platform":"web",
		"device_id":"0123456789abcdef0123456789abcdef","root_folder_id":"missing-folder"
	}`))))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("verify status = %d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Error.Code != "PIKPAK_ROOT_NOT_FOUND" {
		t.Fatalf("unexpected error code: %s", rec.Body.String())
	}
}
