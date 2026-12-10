package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/hash"
)

type stubRcloneFs struct {
	hashes   hash.Set
	features *fs.Features
}

func newStubRcloneFs(hashes hash.Set) *stubRcloneFs {
	s := &stubRcloneFs{hashes: hashes}
	s.features = (&fs.Features{}).Fill(context.Background(), s)
	return s
}

func (s *stubRcloneFs) Name() string                        { return "stub" }
func (s *stubRcloneFs) Root() string                        { return "" }
func (s *stubRcloneFs) String() string                      { return "stub:" }
func (s *stubRcloneFs) Precision() time.Duration            { return time.Second }
func (s *stubRcloneFs) Hashes() hash.Set                    { return s.hashes }
func (s *stubRcloneFs) Features() *fs.Features              { return s.features }
func (s *stubRcloneFs) Mkdir(context.Context, string) error { return nil }
func (s *stubRcloneFs) Rmdir(context.Context, string) error { return nil }
func (s *stubRcloneFs) List(context.Context, string) (fs.DirEntries, error) {
	return nil, nil
}
func (s *stubRcloneFs) NewObject(context.Context, string) (fs.Object, error) {
	return nil, fs.ErrorObjectNotFound
}
func (s *stubRcloneFs) Put(context.Context, io.Reader, fs.ObjectInfo, ...fs.OpenOption) (fs.Object, error) {
	return nil, errors.New("not implemented")
}

func TestInternationalDriverCapabilitiesAndValidation(t *testing.T) {
	dropbox := DefaultCapabilities(DriverDropbox)
	if !dropbox.HasFileID || !dropbox.SupportsServerMove || dropbox.SupportsDelta ||
		!dropbox.SupportsSetModTime || dropbox.PreferredHash != HashDropbox || !dropbox.CaseInsensitive ||
		dropbox.AllowsDuplicateName || dropbox.DefaultConcurrency != 3 || dropbox.DefaultQPS != 0 {
		t.Fatalf("unexpected dropbox capabilities: %+v", dropbox)
	}

	mega := DefaultCapabilities(DriverMega)
	if !mega.HasFileID || !mega.SupportsServerMove || mega.SupportsDelta ||
		mega.SupportsSetModTime || mega.PreferredHash != HashNone || mega.CaseInsensitive ||
		!mega.AllowsDuplicateName || mega.DefaultConcurrency != 2 || mega.DefaultQPS != 0 {
		t.Fatalf("unexpected mega capabilities: %+v", mega)
	}

	pcloud := DefaultCapabilities(DriverPCloud)
	if !pcloud.HasFileID || !pcloud.SupportsServerMove || pcloud.SupportsDelta ||
		!pcloud.SupportsSetModTime || pcloud.PreferredHash != HashMD5 || pcloud.CaseInsensitive ||
		pcloud.AllowsDuplicateName || pcloud.DefaultConcurrency != 3 || pcloud.DefaultQPS != 0 {
		t.Fatalf("unexpected pcloud capabilities: %+v", pcloud)
	}

	icloud := DefaultCapabilities(DriverICloudDrive)
	if !icloud.HasFileID || !icloud.SupportsServerMove || icloud.SupportsDelta ||
		!icloud.SupportsSetModTime || icloud.PreferredHash != HashNone || !icloud.CaseInsensitive ||
		icloud.AllowsDuplicateName || icloud.DefaultConcurrency != 3 || icloud.DefaultQPS != 0 {
		t.Fatalf("unexpected iclouddrive capabilities: %+v", icloud)
	}

	for _, driver := range []DriverType{DriverDropbox, DriverMega, DriverPCloud, DriverICloudDrive} {
		if !driver.Valid() {
			t.Fatalf("expected %q to be valid", driver)
		}
	}
}

func TestBuildRcloneSectionValuesInternational(t *testing.T) {
	token := `{"access_token":"access-secret","refresh_token":"refresh-secret","token_type":"bearer"}`

	t.Run("dropbox", func(t *testing.T) {
		values, err := buildRcloneSectionValues(RemoteSpec{
			Driver: DriverDropbox,
			Config: map[string]string{
				"token":                token,
				"client_id":            "client-id",
				"client_secret":        "plain-oauth-secret",
				"chunk_size":           "",
				"shared_files":         "false",
				"shared_folders":       "false",
				"insecure_skip_verify": "true",
			},
		}, "", true)
		if err != nil {
			t.Fatal(err)
		}
		if values["type"] != "dropbox" || values["token"] != token ||
			values["client_secret"] != "plain-oauth-secret" || values["chunk_size"] != "48Mi" {
			t.Fatalf("unexpected dropbox values: %+v", values)
		}
		if _, ok := values["insecure_skip_verify"]; ok {
			t.Fatalf("insecure_skip_verify should not leak into rclone section: %+v", values)
		}
	})

	t.Run("mega", func(t *testing.T) {
		masterKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
		values, err := buildRcloneSectionValues(RemoteSpec{
			Driver: DriverMega,
			Config: map[string]string{
				"user":        "user@example.com",
				"pass":        "mega-password",
				"2fa":         "123456",
				"session_id":  "  session-id  ",
				"master_key":  "  " + masterKey + "  ",
				"hard_delete": "true",
				"use_https":   "true",
			},
		}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		if values["type"] != "mega" || values["user"] != "user@example.com" ||
			values["2fa"] != "123456" || values["session_id"] != "session-id" ||
			values["master_key"] != masterKey || values["hard_delete"] != "true" || values["use_https"] != "true" {
			t.Fatalf("unexpected mega values: %+v", values)
		}
		revealed, err := obscure.Reveal(values["pass"])
		if err != nil || revealed != "mega-password" {
			t.Fatalf("mega password was not obscured correctly: %q %v", revealed, err)
		}
	})

	t.Run("pcloud_eu", func(t *testing.T) {
		values, err := buildRcloneSectionValues(RemoteSpec{
			Driver: DriverPCloud,
			Config: map[string]string{
				"token":          token,
				"hostname":       "EU",
				"root_folder_id": "42",
				"username":       "pcloud-user",
				"password":       "pcloud-password",
				"client_secret":  "plain-client-secret",
			},
		}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		if values["type"] != "pcloud" || values["hostname"] != "eapi.pcloud.com" ||
			values["root_folder_id"] != "d42" || values["token"] != token ||
			values["client_secret"] != "plain-client-secret" {
			t.Fatalf("unexpected pcloud values: %+v", values)
		}
		revealed, err := obscure.Reveal(values["password"])
		if err != nil || revealed != "pcloud-password" {
			t.Fatalf("pcloud password was not obscured correctly: %q %v", revealed, err)
		}
	})

	t.Run("pcloud_defaults", func(t *testing.T) {
		values, err := buildRcloneSectionValues(RemoteSpec{
			Driver: DriverPCloud,
			Config: map[string]string{"token": token},
		}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		if values["hostname"] != "api.pcloud.com" || values["root_folder_id"] != "d0" {
			t.Fatalf("unexpected pcloud defaults: %+v", values)
		}
	})

	t.Run("iclouddrive", func(t *testing.T) {
		values, err := buildRcloneSectionValues(RemoteSpec{
			Driver: DriverICloudDrive,
			Config: map[string]string{
				"apple_id":    "user@example.com",
				"password":    "apple-password",
				"trust_token": "trust-secret",
				"cookies":     "cookie-secret",
				"client_id":   "icloud-client",
				"region":      "china",
				"service":     "photos",
			},
		}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		if values["type"] != "iclouddrive" || values["service"] != "drive" ||
			values["trust_token"] != "trust-secret" || values["cookies"] != "cookie-secret" ||
			values["region"] != "china" {
			t.Fatalf("unexpected icloud values: %+v", values)
		}
		revealed, err := obscure.Reveal(values["password"])
		if err != nil || revealed != "apple-password" {
			t.Fatalf("icloud password was not obscured correctly: %q %v", revealed, err)
		}
	})
}

func TestValidateInternationalRcloneConfig(t *testing.T) {
	token := `{"access_token":"token"}`
	masterKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	valid := []struct {
		driver DriverType
		cfg    map[string]string
	}{
		{DriverDropbox, map[string]string{"token": token}},
		{DriverMega, map[string]string{"user": "user@example.com", "pass": "pass"}},
		{DriverMega, map[string]string{"user": "user@example.com", "session_id": "sid", "master_key": masterKey}},
		{DriverPCloud, map[string]string{"token": token, "hostname": "eu"}},
		{DriverPCloud, map[string]string{"username": "user@example.com", "password": "pass", "hostname": "us"}},
		{DriverPCloud, map[string]string{"token": token, "auth_mode": "token", "hostname": "us"}},
		{DriverPCloud, map[string]string{
			"token": token, "auth_mode": "token", "username": "user@example.com", "password": "pass",
		}},
		{DriverPCloud, map[string]string{"username": "user@example.com", "password": "pass", "auth_mode": "password"}},
		{DriverICloudDrive, map[string]string{
			"apple_id": "user@example.com", "password": "pass", "trust_token": "trust", "service": "drive",
		}},
	}
	for _, tc := range valid {
		if err := ValidateInternationalRcloneConfig(tc.driver, tc.cfg); err != nil {
			t.Fatalf("valid %s config rejected: %v", tc.driver, err)
		}
	}

	invalid := []struct {
		driver DriverType
		cfg    map[string]string
	}{
		{DriverDropbox, map[string]string{}},
		{DriverDropbox, map[string]string{"token": `{"refresh_token":""}`}},
		{DriverMega, map[string]string{"user": "user@example.com"}},
		{DriverMega, map[string]string{"user": "user@example.com", "pass": "pass", "session_id": "sid"}},
		{DriverMega, map[string]string{"user": "user@example.com", "pass": "pass", "master_key": masterKey}},
		{DriverMega, map[string]string{"user": "user@example.com", "pass": "pass", "session_id": "sid", "master_key": "not-base64!"}},
		{DriverMega, map[string]string{"user": "user@example.com", "pass": "pass", "session_id": "sid", "master_key": base64.StdEncoding.EncodeToString(nil)}},
		{DriverPCloud, map[string]string{"token": token, "hostname": "invalid.example.com"}},
		{DriverPCloud, map[string]string{"token": token, "username": "cleanup-only"}},
		{DriverPCloud, map[string]string{"auth_mode": "token"}},
		{DriverPCloud, map[string]string{"auth_mode": "password", "username": "user@example.com"}},
		{DriverPCloud, map[string]string{"token": token, "auth_mode": "unknown"}},
		{DriverICloudDrive, map[string]string{"apple_id": "user@example.com", "password": "pass"}},
		{DriverICloudDrive, map[string]string{
			"apple_id": "user@example.com", "password": "pass", "trust_token": "trust", "service": "photos",
		}},
	}
	for _, tc := range invalid {
		if err := ValidateInternationalRcloneConfig(tc.driver, tc.cfg); err == nil {
			t.Fatalf("invalid %s config accepted: %+v", tc.driver, tc.cfg)
		}
	}
}

func TestFactoryOpensInternationalRcloneBackends(t *testing.T) {
	token := `{"access_token":"access-secret","refresh_token":"refresh-secret"}`
	cases := []struct {
		driver DriverType
		config map[string]string
		hashes hash.Set
		hash   HashAlgo
	}{
		{DriverDropbox, map[string]string{"token": token}, hash.NewHashSet(), HashDropbox},
		{DriverMega, map[string]string{"user": "user@example.com", "pass": "pass"}, hash.NewHashSet(), HashNone},
		{DriverPCloud, map[string]string{"token": token}, hash.NewHashSet(hash.MD5, hash.SHA1), HashMD5},
		{DriverPCloud, map[string]string{"token": token, "hostname": "eapi.pcloud.com"}, hash.NewHashSet(hash.SHA1, hash.SHA256), HashSHA1},
		{DriverICloudDrive, map[string]string{
			"apple_id": "user@example.com", "password": "pass", "trust_token": "trust",
		}, hash.NewHashSet(), HashNone},
	}
	for _, tc := range cases {
		name := string(tc.driver)
		if tc.driver == DriverPCloud {
			name += "_" + tc.config["hostname"]
		}
		t.Run(name, func(t *testing.T) {
			storage := NewSQLiteConfigStorage()
			factory := NewFactory(storage, nil, nil)
			factory.rcloneOpen = func(context.Context, string) (fs.Fs, error) {
				return newStubRcloneFs(tc.hashes), nil
			}
			backend, err := factory.Open(context.Background(), RemoteSpec{
				ID:     "remote-" + name,
				Driver: tc.driver,
				Config: tc.config,
			})
			if err != nil {
				t.Fatalf("factory open: %v", err)
			}
			rb, ok := backend.(*RcloneBackend)
			if !ok {
				t.Fatalf("expected *RcloneBackend, got %T", backend)
			}
			if rb.driver != tc.driver || rb.Capabilities().PreferredHash != tc.hash {
				t.Fatalf("unexpected backend: driver=%s caps=%+v", rb.driver, rb.Capabilities())
			}
			if err := backend.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
		})
	}
}

func TestFactoryPCloudPasswordLogin(t *testing.T) {
	storage := NewSQLiteConfigStorage()
	factory := NewFactory(storage, nil, nil)
	factory.rcloneOpen = func(context.Context, string) (fs.Fs, error) {
		return newStubRcloneFs(hash.NewHashSet(hash.MD5)), nil
	}
	called := false
	factory.pcloudTokenFetcher = func(
		_ context.Context,
		hostname, username, password, proxyURL string,
		insecure bool,
	) (string, error) {
		called = true
		if hostname != "eapi.pcloud.com" || username != "user@example.com" ||
			password != "pass" || proxyURL != "" || insecure {
			t.Fatalf("unexpected pcloud login arguments: %q %q %q %q %v", hostname, username, password, proxyURL, insecure)
		}
		return `{"access_token":"auth-token","token_type":"bearer"}`, nil
	}
	backend, err := factory.Open(context.Background(), RemoteSpec{
		ID:     "pcloud-password-login",
		Driver: DriverPCloud,
		Config: map[string]string{
			"username": "user@example.com",
			"password": "pass",
			"hostname": "eapi.pcloud.com",
		},
	})
	if err != nil {
		t.Fatalf("factory open: %v", err)
	}
	defer backend.Close()
	if !called {
		t.Fatal("expected password login to be attempted")
	}
	foundToken := false
	for _, section := range storage.GetSectionList() {
		values, ok := storage.GetSection(section)
		if ok && values["type"] == "pcloud" && values["token"] == `{"access_token":"auth-token","token_type":"bearer"}` {
			foundToken = true
		}
	}
	if !foundToken {
		t.Fatal("pcloud login token was not applied to the rclone section")
	}
}

func TestFetchPCloudAuthTokenAt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		if r.Method != http.MethodPost ||
			r.URL.Path != "/userinfo" ||
			r.Form.Get("getauth") != "1" ||
			r.Form.Get("logout") != "1" ||
			r.Form.Get("username") != "user@example.com" ||
			r.Form.Get("password") != "pass" {
			t.Fatalf("unexpected pcloud login request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": 0, "auth": "auth-token"})
	}))
	defer server.Close()

	token, err := fetchPCloudAuthTokenAt(
		context.Background(),
		server.URL,
		"user@example.com",
		"pass",
		"",
		false,
	)
	if err != nil {
		t.Fatalf("fetch token: %v", err)
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(token), &parsed); err != nil {
		t.Fatalf("parse token JSON: %v", err)
	}
	if parsed["access_token"] != "auth-token" || parsed["token_type"] != "bearer" {
		t.Fatalf("unexpected pcloud token: %+v", parsed)
	}
	redacted := redactPCloudLoginError("failed for user@example.com with pass", "user@example.com", "pass")
	if containsAny(redacted, "user@example.com", "pass") {
		t.Fatalf("pcloud credentials were not redacted: %q", redacted)
	}
}

func TestFetchPCloudAuthTokenAtRateLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{"result": 4000, "error": "Too many login attempts"})
	}))
	defer server.Close()

	_, err := fetchPCloudAuthTokenAt(context.Background(), server.URL, "user@example.com", "pass", "", false)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected rate limit error, got %v", err)
	}
	var rateLimit *RateLimitError
	if !errors.As(err, &rateLimit) || rateLimit.RetryAfter != 7*time.Second {
		t.Fatalf("expected Retry-After=7s, got %+v", rateLimit)
	}
}

func containsAny(value string, needles ...string) bool {
	for _, needle := range needles {
		if needle != "" && strings.Contains(value, needle) {
			return true
		}
	}
	return false
}

func TestClassifyICloudTrustTokenExpiry(t *testing.T) {
	err := ClassifyError(errors.New("missing icloud trust token: try refreshing it with rclone config reconnect"))
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", err)
	}
}
