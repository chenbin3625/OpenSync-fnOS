package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/hash"
)

func testBoxJWTCredentials(t *testing.T) string {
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

func TestNormalizeBoxConfig(t *testing.T) {
	t.Run("jwt", func(t *testing.T) {
		cfg, err := NormalizeBoxConfig(map[string]string{
			"config_credentials": testBoxJWTCredentials(t),
			"box_sub_type":       "enterprise",
			"root_folder_id":     "",
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg["auth_mode"] != BoxAuthModeJWT || cfg["root_folder_id"] != "0" || cfg["box_sub_type"] != "enterprise" {
			t.Fatalf("unexpected box jwt config: %+v", cfg)
		}
		if _, ok := cfg["token"]; ok {
			t.Fatalf("jwt config must not retain a token: %+v", cfg)
		}
	})

	t.Run("token", func(t *testing.T) {
		cfg, err := NormalizeBoxConfig(map[string]string{
			"auth_mode":      "token",
			"token":          `{"access_token":"a","refresh_token":"r"}`,
			"root_folder_id": "42",
			"client_id":      "client",
			"client_secret":  "secret",
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg["auth_mode"] != BoxAuthModeToken || cfg["root_folder_id"] != "42" {
			t.Fatalf("unexpected box token config: %+v", cfg)
		}
		if _, ok := cfg["config_credentials"]; ok {
			t.Fatalf("token config must not retain jwt credentials: %+v", cfg)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		for _, cfg := range []map[string]string{
			{},
			{"token": `{"access_token":""}`},
			{"root_folder_id": "abc", "token": `{"access_token":"a"}`},
			{"box_sub_type": "team", "token": `{"access_token":"a"}`},
			{"config_credentials": `{"boxAppSettings":{}}`},
			{"token": `{"access_token":"a"}`, "client_id": "only-id"},
		} {
			if _, err := NormalizeBoxConfig(cfg); err == nil {
				t.Fatalf("expected invalid box config: %+v", cfg)
			}
		}
	})
}

func TestNormalizeAzureBlobConfig(t *testing.T) {
	t.Run("key", func(t *testing.T) {
		cfg, err := NormalizeAzureBlobConfig(map[string]string{
			"auth_mode": "key",
			"account":   "acct",
			"key":       "secret-key",
			"container": "photos-01",
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg["container"] != "photos-01" || cfg["directory_markers"] != "true" ||
			cfg["chunk_size"] != "4Mi" || cfg["upload_concurrency"] != "16" {
			t.Fatalf("unexpected azure defaults: %+v", cfg)
		}
	})

	t.Run("sas", func(t *testing.T) {
		cfg, err := NormalizeAzureBlobConfig(map[string]string{
			"auth_mode": "sas",
			"sas_url":   "https://acct.blob.core.windows.net/photos-01?sv=2024&sig=x",
			"container": "photos-01",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := cfg["account"]; ok {
			t.Fatalf("sas config should clear account: %+v", cfg)
		}
	})

	t.Run("sas container mismatch", func(t *testing.T) {
		if _, err := NormalizeAzureBlobConfig(map[string]string{
			"auth_mode": "sas",
			"sas_url":   "https://acct.blob.core.windows.net/other?sv=2024&sig=x",
			"container": "photos-01",
		}); err == nil {
			t.Fatal("expected container mismatch")
		}
	})

	t.Run("entra and msi", func(t *testing.T) {
		if _, err := NormalizeAzureBlobConfig(map[string]string{
			"auth_mode": "entra", "account": "acct", "tenant": "tenant",
			"client_id": "client", "client_secret": "secret", "container": "photos-01",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := NormalizeAzureBlobConfig(map[string]string{
			"auth_mode": "msi", "account": "acct", "container": "photos-01",
			"msi_client_id": "client", "msi_mi_res_id": "resource",
		}); err == nil {
			t.Fatal("expected MSI identity conflict")
		}
	})

	t.Run("invalid container", func(t *testing.T) {
		for _, container := range []string{"ab", "UPPER", "-bad", "bad-", "a--b"} {
			if _, err := NormalizeAzureBlobConfig(map[string]string{
				"auth_mode": "key", "account": "acct", "key": "secret", "container": container,
			}); err == nil {
				t.Fatalf("expected invalid container %q", container)
			}
		}
	})
}

func TestNormalizeSeafileConfigAndExchange(t *testing.T) {
	t.Run("config", func(t *testing.T) {
		cfg, err := NormalizeSeafileConfig(map[string]string{
			"url":         "https://seafile.example.com",
			"user":        "user@example.com",
			"auth_token":  "token",
			"library":     "My Library",
			"library_key": "library-secret",
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg["url"] != "https://seafile.example.com/" || cfg["create_library"] != "false" {
			t.Fatalf("unexpected seafile config: %+v", cfg)
		}
		if _, ok := cfg["pass"]; ok {
			t.Fatalf("seafile config must not retain a password: %+v", cfg)
		}
	})

	t.Run("exchange", func(t *testing.T) {
		var gotOTP string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api2/auth-token/" || r.Method != http.MethodPost {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			gotOTP = r.Header.Get("X-SEAFILE-OTP")
			var body struct {
				Username string `json:"username"`
				Password string `json:"password"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Username != "user" || body.Password != "pass" {
				_, _ = w.Write([]byte(`{"non_field_errors":["invalid credentials"]}`))
				return
			}
			if gotOTP != "" && gotOTP != "123456" {
				_, _ = w.Write([]byte(`{"non_field_errors":["two factor authentication failed"]}`))
				return
			}
			_, _ = w.Write([]byte(`{"token":"seafile-token"}`))
		}))
		defer srv.Close()

		token, err := ExchangeSeafileAuthToken(context.Background(), srv.Client(), srv.URL, "user", "pass", "")
		if err != nil || token != "seafile-token" {
			t.Fatalf("exchange token = %q, err = %v", token, err)
		}
		token, err = ExchangeSeafileAuthToken(context.Background(), srv.Client(), srv.URL, "user", "pass", "123456")
		if err != nil || token != "seafile-token" || gotOTP != "123456" {
			t.Fatalf("otp exchange token = %q, otp = %q, err = %v", token, gotOTP, err)
		}
		_, err = ExchangeSeafileAuthToken(context.Background(), srv.Client(), srv.URL, "user", "wrong", "")
		var authErr *SeafileAuthError
		if !errors.As(err, &authErr) || authErr.Requires2FA {
			t.Fatalf("wrong password err = %v", err)
		}
	})

	t.Run("2fa required", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"non_field_errors":["Two factor authentication is required"]}`))
		}))
		defer srv.Close()
		_, err := ExchangeSeafileAuthToken(context.Background(), srv.Client(), srv.URL, "user", "pass", "")
		if !SeafileRequires2FA(err) {
			t.Fatalf("expected 2FA required, got %v", err)
		}
	})

	t.Run("2fa required header on 400", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Seafile-OTP", "required")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"non_field_errors":["Two factor authentication is required"]}`))
		}))
		defer srv.Close()
		_, err := ExchangeSeafileAuthToken(context.Background(), srv.Client(), srv.URL, "user", "pass", "")
		if !SeafileRequires2FA(err) {
			t.Fatalf("expected 2FA required from HTTP 400 header, got %v", err)
		}
	})

	t.Run("rejects cross-host redirect", func(t *testing.T) {
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"token":"should-not-be-used"}`))
		}))
		defer target.Close()
		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/api2/auth-token/", http.StatusTemporaryRedirect)
		}))
		defer redirector.Close()
		_, err := ExchangeSeafileAuthToken(context.Background(), redirector.Client(), redirector.URL, "user", "pass", "")
		if err == nil || !strings.Contains(err.Error(), "different host") {
			t.Fatalf("cross-host redirect err = %v", err)
		}
	})
}

func TestBuildRcloneSectionValuesBoxAzureSeafile(t *testing.T) {
	t.Run("box", func(t *testing.T) {
		values, err := buildRcloneSectionValues(RemoteSpec{
			Driver: DriverBox,
			Config: map[string]string{
				"config_credentials": testBoxJWTCredentials(t),
				"box_sub_type":       "user",
				"root_folder_id":     "0",
			},
		}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		if values["type"] != "box" || values["box_sub_type"] != "user" || values["root_folder_id"] != "0" {
			t.Fatalf("unexpected box values: %+v", values)
		}
		if _, ok := values["auth_mode"]; ok {
			t.Fatalf("auth_mode should not leak into rclone section: %+v", values)
		}
	})

	t.Run("azure", func(t *testing.T) {
		values, err := buildRcloneSectionValues(RemoteSpec{
			Driver: DriverAzureBlob,
			Config: map[string]string{
				"auth_mode": "key", "account": "acct", "key": "secret",
				"container": "photos-01", "directory_markers": "true",
			},
		}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		if values["type"] != "azureblob" || values["account"] != "acct" ||
			values["key"] != "secret" || values["directory_markers"] != "true" {
			t.Fatalf("unexpected azure values: %+v", values)
		}
		if _, ok := values["container"]; ok {
			t.Fatalf("container must be applied to the remote root: %+v", values)
		}
	})

	t.Run("seafile", func(t *testing.T) {
		values, err := buildRcloneSectionValues(RemoteSpec{
			Driver: DriverSeafile,
			Config: map[string]string{
				"url":         "https://seafile.example.com/",
				"user":        "user@example.com",
				"auth_token":  "token",
				"library":     "My Library",
				"library_key": "library-secret",
			},
		}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		if values["type"] != "seafile" || values["url"] != "https://seafile.example.com/" ||
			values["auth_token"] != "token" || values["library"] != "My Library" {
			t.Fatalf("unexpected seafile values: %+v", values)
		}
		revealed, err := obscure.Reveal(values["library_key"])
		if err != nil || revealed != "library-secret" {
			t.Fatalf("library_key not obscured: %q, %v", values["library_key"], err)
		}
	})
}

func TestClassifyAzureResponseErrors(t *testing.T) {
	cases := []struct {
		status int
		target error
	}{
		{http.StatusUnauthorized, ErrAuthExpired},
		{http.StatusForbidden, ErrPermissionDenied},
		{http.StatusNotFound, ErrNotFound},
		{http.StatusTooManyRequests, ErrRateLimited},
		{http.StatusInsufficientStorage, ErrQuotaExceeded},
	}
	for _, tc := range cases {
		err := ClassifyError(&azcore.ResponseError{
			StatusCode:  tc.status,
			RawResponse: &http.Response{Header: http.Header{}},
		})
		if !errors.Is(err, tc.target) {
			t.Fatalf("status %d err = %v, want %v", tc.status, err, tc.target)
		}
	}
}

func TestNormalizeAzureAuthModesKeepRequiredIdentity(t *testing.T) {
	entra, err := NormalizeAzureBlobConfig(map[string]string{
		"auth_mode":     "entra",
		"container":     "photos",
		"account":       "acct",
		"tenant":        "tenant",
		"client_id":     "client",
		"client_secret": "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if entra["tenant"] != "tenant" || entra["client_id"] != "client" || entra["client_secret"] != "secret" {
		t.Fatalf("entra identity fields were dropped: %+v", entra)
	}

	env, err := NormalizeAzureBlobConfig(map[string]string{
		"auth_mode":     "env",
		"container":     "photos",
		"account":       "acct",
		"tenant":        "tenant",
		"client_id":     "client",
		"client_secret": "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"tenant", "client_id", "client_secret"} {
		if env[key] != "" {
			t.Fatalf("env mode retained %s: %+v", key, env)
		}
	}
}

func TestAzureBlobRoot(t *testing.T) {
	for _, tc := range []struct {
		container, root, want string
	}{
		{"photos-01", "", "photos-01"},
		{"photos-01", "/albums/2026", "photos-01/albums/2026"},
		{"", "albums", "albums"},
	} {
		if got := AzureBlobRoot(tc.container, tc.root); got != tc.want {
			t.Fatalf("AzureBlobRoot(%q, %q) = %q, want %q", tc.container, tc.root, got, tc.want)
		}
	}
}

func TestSeafileAuthTokenRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`rate limited`))
	}))
	defer srv.Close()
	_, err := ExchangeSeafileAuthToken(context.Background(), srv.Client(), srv.URL, "user", "pass", "")
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected rate limit, got %v", err)
	}
	if !strings.Contains(err.Error(), "retry after") {
		t.Fatalf("expected retry hint, got %v", err)
	}
}

func TestFactoryOpenRcloneStorageRoots(t *testing.T) {
	cases := []struct {
		name       string
		driver     DriverType
		config     map[string]string
		remoteRoot string
		wantSpec   string
		hashes     hash.Set
	}{
		{
			name:   "box",
			driver: DriverBox,
			config: map[string]string{
				"auth_mode":          BoxAuthModeJWT,
				"config_credentials": testBoxJWTCredentials(t),
				"box_sub_type":       "user",
				"root_folder_id":     "0",
			},
			remoteRoot: "/photos",
			wantSpec:   ":photos",
			hashes:     hash.Set(hash.SHA1),
		},
		{
			name:   "azureblob",
			driver: DriverAzureBlob,
			config: map[string]string{
				"auth_mode": "key",
				"account":   "acct",
				"key":       "secret",
				"container": "photos-01",
			},
			remoteRoot: "/albums",
			wantSpec:   ":photos-01/albums",
			hashes:     hash.Set(hash.MD5),
		},
		{
			name:   "seafile",
			driver: DriverSeafile,
			config: map[string]string{
				"url":        "https://seafile.example.com/",
				"user":       "user@example.com",
				"auth_token": "token",
				"library":    "My Library",
			},
			remoteRoot: "/photos",
			wantSpec:   ":photos",
			hashes:     hash.Set(hash.None),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			factory := NewFactory(NewSQLiteConfigStorage(), nil, nil)
			factory.boxJWTTokenFunc = func(context.Context, string, map[string]string) (string, error) {
				return `{"access_token":"box-access","token_type":"bearer"}`, nil
			}
			var openedSpec string
			factory.rcloneOpen = func(_ context.Context, spec string) (fs.Fs, error) {
				openedSpec = spec
				return newStubRcloneFs(tc.hashes), nil
			}
			backend, err := factory.Open(context.Background(), RemoteSpec{
				ID:         "storage-" + tc.name,
				Driver:     tc.driver,
				Config:     tc.config,
				RemoteRoot: tc.remoteRoot,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			if !strings.Contains(openedSpec, tc.wantSpec) {
				t.Fatalf("opened spec %q does not contain %q", openedSpec, tc.wantSpec)
			}
			if _, ok := backend.(*RcloneBackend); !ok {
				t.Fatalf("backend type = %T, want *RcloneBackend", backend)
			}
			section, _, _ := strings.Cut(openedSpec, ":")
			values, ok := factory.storage.GetSection(section)
			if !ok {
				t.Fatalf("section %q was not registered", section)
			}
			switch tc.driver {
			case DriverBox:
				if values["token"] == "" {
					t.Fatalf("box JWT token was not injected into section: %+v", values)
				}
			case DriverAzureBlob:
				if _, ok := values["container"]; ok {
					t.Fatalf("azure container should not be a section option: %+v", values)
				}
			case DriverSeafile:
				if values["library"] != "My Library" || values["auth_token"] != "token" {
					t.Fatalf("unexpected seafile section: %+v", values)
				}
			}
		})
	}
}

func TestBoxJWTTokenCache(t *testing.T) {
	factory := NewFactory(NewSQLiteConfigStorage(), nil, nil)
	calls := 0
	factory.boxJWTTokenFunc = func(context.Context, string, map[string]string) (string, error) {
		calls++
		return fmt.Sprintf(`{"access_token":"box-access-%d","token_type":"bearer","expiry":%q}`,
			calls, time.Now().Add(time.Hour).UTC().Format(time.RFC3339)), nil
	}
	factory.rcloneOpen = func(context.Context, string) (fs.Fs, error) {
		return newStubRcloneFs(hash.Set(hash.SHA1)), nil
	}
	cfg := map[string]string{
		"auth_mode":          BoxAuthModeJWT,
		"config_credentials": testBoxJWTCredentials(t),
		"box_sub_type":       "user",
		"root_folder_id":     "0",
	}
	for i := 0; i < 2; i++ {
		backend, err := factory.Open(context.Background(), RemoteSpec{
			ID: "box-cache", Driver: DriverBox, Config: cfg,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = backend.Close()
	}
	if calls != 1 {
		t.Fatalf("box JWT token endpoint called %d times, want 1", calls)
	}
}
