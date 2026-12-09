package provider_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestRcloneNativeHTTPProxyModes(t *testing.T) {
	if endpoint := os.Getenv("OPENSYNC_RCLONE_TEST_ORIGIN"); endpoint != "" {
		explicitProxy := os.Getenv("OPENSYNC_RCLONE_TEST_EXPLICIT_PROXY")
		bypassEnvironment := os.Getenv("NO_PROXY") != ""
		t.Run("WebDAV", func(t *testing.T) {
			testRcloneBackendProxyModes(t, provider.DriverWebDAV, map[string]string{
				"url": endpoint + "/dav", "insecure_skip_verify": "true",
			}, explicitProxy, bypassEnvironment)
		})
		t.Run("OneDrive", func(t *testing.T) {
			testRcloneBackendProxyModes(t, provider.DriverOneDrive, map[string]string{
				"tenant_url": endpoint + "/sharepoint", "tenant_api_version": "v2.0",
				"drive_id": "fixture-drive", "drive_type": "business", "root_folder_id": "fixture-root",
				"token": fmt.Sprintf(`{"access_token":"fixture","token_type":"Bearer","expiry":%q}`,
					time.Now().Add(time.Hour).UTC().Format(time.RFC3339)),
				"insecure_skip_verify": "true",
			}, explicitProxy, bypassEnvironment)
		})
		t.Run("Drive ADC", func(t *testing.T) {
			testDriveADCProxyModes(t, endpoint+"/adc-token", explicitProxy, bypassEnvironment)
		})
		return
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var listener net.Listener
	for _, addr := range addrs {
		ip, _, err := net.ParseCIDR(addr.String())
		if err != nil || !ip.IsGlobalUnicast() {
			continue
		}
		listener, err = net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
		if err == nil {
			break
		}
	}
	if listener == nil {
		t.Skip("an interface other than loopback is needed because Go always bypasses the environment proxy for loopback")
	}
	fixture := &memWebDAVServer{nodes: map[string]*memWebDAVNode{
		"": {isDir: true, modTime: time.Now()},
	}}
	origin := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/sharepoint/v2.0/drives/fixture-drive/") {
			if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/children") {
				http.NotFound(w, r)
				return
			}
			if r.Header.Get("Authorization") != "Bearer fixture" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"value":[]}`)
			return
		}
		if r.URL.Path == "/adc-token" && r.Method == http.MethodPost {
			// Returning an OAuth error proves which route was used without contacting Drive.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_grant","error_description":"local ADC token endpoint"}`)
			return
		}
		fixture.serveHTTP(w, r)
	})}}
	origin.StartTLS()
	defer origin.Close()
	environmentProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	defer environmentProxy.Close()
	explicitProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnavailableForLegalReasons)
	}))
	defer explicitProxy.Close()
	originHost, _, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, noProxy string }{
		{name: "environment proxy"},
		{name: "NO_PROXY excludes origin", noProxy: originHost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// net/http caches environment proxy selection on its first use.
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRcloneNativeHTTPProxyModes$")
			cmd.Env = append(os.Environ(),
				"OPENSYNC_RCLONE_TEST_ORIGIN="+origin.URL,
				"OPENSYNC_RCLONE_TEST_EXPLICIT_PROXY="+explicitProxy.URL,
				"HTTP_PROXY="+environmentProxy.URL, "http_proxy=",
				"HTTPS_PROXY="+environmentProxy.URL, "https_proxy=",
				"NO_PROXY="+tc.noProxy, "no_proxy=", "REQUEST_METHOD=")
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("proxy test process: %v\n%s", err, output)
			}
		})
	}
}

func testDriveADCProxyModes(t *testing.T, tokenEndpoint, explicitProxy string, bypassEnvironment bool) {
	credentials := fmt.Sprintf(`{"type":"authorized_user","client_id":"test","client_secret":"test","refresh_token":"test","token_uri":%q}`, tokenEndpoint)
	credentialsPath := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(credentialsPath, []byte(credentials), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credentialsPath)
	const localEndpoint = "local ADC token endpoint"
	inheritError := http.StatusText(http.StatusTeapot)
	if bypassEnvironment {
		inheritError = localEndpoint
	}
	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	for _, tc := range []struct{ name, proxy, wantError string }{
		{name: "direct", proxy: "direct", wantError: localEndpoint},
		{name: "inherited", wantError: inheritError},
		{name: "explicit", proxy: explicitProxy, wantError: http.StatusText(http.StatusUnavailableForLegalReasons)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			backend, err := factory.Open(ctx, provider.RemoteSpec{
				ID: tc.name, Driver: provider.DriverGDrive, ProxyURL: tc.proxy,
				Config: map[string]string{"env_auth": "true", "root_folder_id": "test-root", "insecure_skip_verify": "true"},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			if err := backend.TestConnection(ctx); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected %q from the selected route, got %v", tc.wantError, err)
			}
		})
	}
}

func testRcloneBackendProxyModes(t *testing.T, driver provider.DriverType, config map[string]string, explicitProxy string, bypassEnvironment bool) {
	t.Helper()
	inheritStatus := http.StatusTeapot
	if bypassEnvironment {
		inheritStatus = 0
	}
	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	for _, tc := range []struct {
		name, proxy string
		crypt       bool
		status      int
	}{
		{name: "direct", proxy: "DiReCt"},
		{name: "inherited", status: inheritStatus},
		{name: "explicit", proxy: explicitProxy, status: http.StatusUnavailableForLegalReasons},
		{name: "crypt direct", proxy: "direct", crypt: true},
		{name: "crypt inherited", crypt: true, status: inheritStatus},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			backend, err := factory.Open(ctx, provider.RemoteSpec{
				ID: tc.name, Driver: driver, ProxyURL: tc.proxy,
				Config:       config,
				CryptEnabled: tc.crypt,
				CryptConfig:  map[string]string{"password": "test-only-password"},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			err = backend.TestConnection(ctx)
			if tc.status == 0 && err != nil {
				t.Fatalf("connection to origin failed: %v", err)
			}
			if tc.status != 0 && (err == nil || !strings.Contains(err.Error(), http.StatusText(tc.status))) {
				t.Fatalf("expected the selected proxy's %d response, got %v", tc.status, err)
			}
		})
	}
}
