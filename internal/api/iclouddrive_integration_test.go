package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
	rcloneconfig "github.com/rclone/rclone/fs/config"
)

func TestICloudDriveAuthorizationAndRcloneViaProxy(t *testing.T) {
	srv, st, cipher, handler := newDriversTestServer(t)
	ctx := context.Background()
	oldCache := rcloneconfig.GetCacheDir()
	cacheDir := t.TempDir()
	if err := rcloneconfig.SetCacheDir(cacheDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rcloneconfig.SetCacheDir(oldCache) })

	var checkCode, validates, listings, downloads, authStarts atomic.Int32
	var limitDownloadURL, expireTrust atomic.Bool
	const file = "hello"
	cloud := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		china := strings.HasSuffix(r.Host, ".cn")
		origin := "https://www.icloud.com"
		if china {
			origin += ".cn"
		}
		if !strings.HasPrefix(r.URL.Path, "/appleauth/auth") && r.Header.Get("Origin") != origin {
			t.Errorf("%s origin = %q, want %s", r.URL.Path, r.Header.Get("Origin"), origin)
		}
		account := `{"webservices":{"drivews":{"url":"https://drive.icloud.com.cn"},"docws":{"url":"https://docs.icloud.com.cn"}}}`
		switch r.URL.Path {
		case "/appleauth/auth/authorize/signin":
			authStarts.Add(1)
			clientID := "test-client"
			if expireTrust.Load() {
				clientID = "d39ba9916b7251055b22c7f910e2ea796ee65e98b2ddecea8f5dde8d9d1a815d"
			}
			if r.URL.Query().Get("client_id") != clientID || r.URL.Query().Get("redirect_uri") != origin {
				t.Errorf("incorrect Apple authorize query for %s", r.Host)
			}
			w.Header().Set("scnt", "fixture-context")
		case "/appleauth/auth/federate":
		case "/appleauth/auth/signin/init":
			_, _ = io.WriteString(w, `{"iteration":1,"salt":"c2FsdA==","protocol":"s2k","b":"AQ==","c":"fixture-challenge"}`)
		case "/appleauth/auth/signin/complete":
			w.Header().Set("X-Apple-Session-Token", "fixture-session")
			if !china || expireTrust.Load() {
				w.WriteHeader(http.StatusConflict)
			}
		case "/appleauth/auth":
			_, _ = io.WriteString(w, `{}`)
		case "/appleauth/auth/verify/trusteddevice/securitycode":
			if r.Header.Get("scnt") != "fixture-context" || r.Header.Get("Origin") != "https://idmsa.apple.com" {
				t.Errorf("2FA lost its original Apple session or origin")
			}
			if r.Method == http.MethodPost && checkCode.Add(1) == 1 {
				w.Header().Set("Retry-After", "17")
				w.WriteHeader(http.StatusTooManyRequests)
			}
		case "/appleauth/auth/2sv/trust":
			w.Header().Set("X-Apple-TwoSV-Trust-Token", "fixture-global-trust")
		case "/setup/ws/1/accountLogin":
			if !china {
				w.Header().Set("Location", "https://www.icloud.com.cn/unexpected-redirect")
				w.WriteHeader(http.StatusFound)
				_, _ = io.WriteString(w, `{"domainToUse":"iCloud.com.cn"}`)
				return
			}
			w.Header().Set("X-Apple-TwoSV-Trust-Token", "fixture-cn-trust")
			http.SetCookie(w, &http.Cookie{Name: "fixture", Value: "authorized"})
			_, _ = io.WriteString(w, account)
		case "/setup/ws/1/validate":
			validates.Add(1)
			if expireTrust.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("X-Apple-TwoSV-Trust-Token", "fixture-rotated-trust")
			http.SetCookie(w, &http.Cookie{Name: "fixture", Value: "rotated"})
			_, _ = io.WriteString(w, account)
		case "/retrieveItemDetailsInFolders":
			listings.Add(1)
			if r.Header.Get("Cookie") != "fixture=rotated" {
				t.Errorf("Drive listing did not use the rotated cookie")
			}
			_, _ = io.WriteString(w, `[{"items":[{"name":"fixture.txt","type":"FILE","size":5,"drivewsid":"FILE::com.apple.CloudDocs::test"}]}]`)
		case "/ws/com.apple.CloudDocs/download/by_id":
			if limitDownloadURL.Load() {
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = io.WriteString(w, `{"data_token":{"url":"https://download.icloud.com.cn/data"}}`)
		case "/data":
			downloads.Add(1)
			if r.Header.Get("Range") != "bytes=2-4" {
				t.Errorf("download range = %q", r.Header.Get("Range"))
			}
			w.Header().Set("Content-Range", "bytes 2-4/5")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, file[2:])
		default:
			t.Errorf("unexpected iCloud request %s %s%s", r.Method, r.Host, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(cloud.Close)
	proxy := newICloudTestTunnel(t, cloud.Listener.Addr().String())
	var decoyCalls atomic.Int32
	decoy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		decoyCalls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(decoy.Close)
	settings, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	settings.ProxyURL = proxy.URL
	if err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}

	request := func(method, path string, payload any, want int, data any) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
		if rec.Code != want {
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
		}
		if data != nil {
			response := struct{ Data any }{Data: data}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
		}
		return rec
	}

	var started struct {
		SessionID string                       `json:"session_id"`
		Step      provider.ICloudDriveAuthStep `json:"step"`
	}
	const authPath = "/api/v1/remotes/oauth/iclouddrive/"
	request(http.MethodPost, authPath+"start", provider.ICloudDriveAuthOptions{
		AppleID: "example@test.invalid", Password: "fixture-password", ClientID: "test-client", InsecureSkipVerify: true,
	}, http.StatusOK, &started)
	if started.SessionID == "" || started.Step.State != "2fa_do" {
		t.Fatalf("unexpected start result: %+v", started)
	}
	settings.ProxyURL = decoy.URL
	if err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	stepPayload := map[string]string{"session_id": started.SessionID, "result": "123456"}
	rec := request(http.MethodPost, authPath+"step", stepPayload, http.StatusTooManyRequests, nil)
	if got := rec.Header().Get("Retry-After"); got != "17" {
		t.Fatalf("authorization Retry-After = %q, want 17", got)
	}
	var finished struct{ Step provider.ICloudDriveAuthStep }
	request(http.MethodPost, authPath+"step", stepPayload, http.StatusOK, &finished)
	if step := finished.Step; !step.Done || step.Region != "china" || step.TrustToken != "fixture-cn-trust" || step.Cookies != "fixture=authorized" {
		t.Fatalf("authorization did not complete on GCBD: %+v", step)
	}

	var remote store.Remote
	request(http.MethodPost, "/api/v1/remotes", map[string]any{
		"driver": "iclouddrive", "name": "iCloud fixture", "proxy_url": proxy.URL,
		"config": map[string]string{
			"apple_id": finished.Step.AppleID, "password": "fixture-password", "client_id": finished.Step.ClientID,
			"trust_token": finished.Step.TrustToken, "cookies": finished.Step.Cookies, "region": finished.Step.Region,
			"insecure_skip_verify": "true",
		},
	}, http.StatusCreated, &remote)
	if remote.RateLimitQPS != 0 || remote.Config["client_id"] != "test-client" || remote.Config["trust_token"] != "********" {
		t.Fatalf("unexpected iCloud defaults or masked config: %+v", remote)
	}
	remotePath := "/api/v1/remotes/" + remote.ID
	var tested struct{ OK bool }
	request(http.MethodPost, remotePath+"/test", nil, http.StatusOK, &tested)
	if !tested.OK {
		t.Fatal("the saved connection did not reach the Drive API")
	}
	remote, err = st.GetRemote(ctx, cipher, remote.ID)
	if err != nil {
		t.Fatal(err)
	}
	if remote.Config["trust_token"] != "fixture-rotated-trust" || remote.Config["cookies"] != "fixture=rotated" {
		t.Fatal("rotated credentials were not saved to SQLite")
	}

	backend, err := srv.openRemoteBackend(ctx, remote, "", false, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	stream, err := backend.Open(ctx, "fixture.txt", 2)
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(stream)
	_ = stream.Close()
	if err != nil || string(content) != file[2:] {
		t.Fatalf("range download got %q, error %v", content, err)
	}
	limitDownloadURL.Store(true)
	_, err = backend.Open(ctx, "fixture.txt", 2)
	pacer := srv.factory.PacerFor(remote.ID)
	if !errors.Is(err, provider.ErrRateLimited) || provider.RateLimitRetryAfter(err) != 30*time.Second || pacer.ConsecutiveRateLimits() != 1 {
		t.Fatalf("expected one 429 and a 30s Retry-After, got %v, feedback=%d", err, pacer.ConsecutiveRateLimits())
	}
	if downloads.Load() != 1 || validates.Load() != 2 || decoyCalls.Load() != 0 {
		t.Fatalf("routes: downloads=%d validates=%d wrong proxy=%d", downloads.Load(), validates.Load(), decoyCalls.Load())
	}

	// Opening crypt at 1 QPS consumes the first token on /validate. The
	// subsequent listing must wait even though it goes through a wrapper.
	cryptSpec := provider.RemoteSpec{
		ID: "icloud-pacing-fixture", Driver: provider.DriverICloudDrive, Config: remote.Config, ProxyURL: proxy.URL,
		RateLimitQPS: 1, CryptEnabled: true, CryptConfig: map[string]string{"password": "fixture-crypt-password"},
		SkipCredentialRefresh: true,
	}
	cryptBackend, err := srv.factory.Open(ctx, cryptSpec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cryptBackend.Close() })
	before := listings.Load()
	shortCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := cryptBackend.TestConnection(shortCtx); !errors.Is(err, context.DeadlineExceeded) || listings.Load() != before {
		t.Fatalf("crypt listing escaped HTTP pacing: error=%v, wire requests=%d", err, listings.Load()-before)
	}
	if err := cryptBackend.TestConnection(ctx); err != nil || listings.Load() != before+1 {
		t.Fatalf("crypt listing did not reach the wire after the wait: error=%v", err)
	}

	request(http.MethodPut, remotePath, map[string]any{"config": map[string]string{"client_id": "", "password": "********"}}, http.StatusOK, &remote)
	if remote.Config["client_id"] != "" || remote.Config["password"] != "********" {
		t.Fatalf("clearing client_id did not preserve the password: %+v", remote.Config)
	}

	// A separately opened instance can reauth independently and sees an expired
	// trust token when the account requires another interactive challenge.
	expireTrust.Store(true)
	expiredSpec := cryptSpec
	expiredSpec.ID = "icloud-expired-fixture"
	expiredSpec.RateLimitQPS = 0
	expiredSpec.CryptEnabled = false
	_, err = srv.factory.Open(ctx, expiredSpec)
	if !errors.Is(err, provider.ErrAuthExpired) || authStarts.Load() != 3 {
		t.Fatalf("expired token did not require reauthorization: %v, SRP starts=%d", err, authStarts.Load())
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary iCloud instances wrote disk caches: %v, %v", entries, err)
	}
}

func newICloudTestTunnel(t *testing.T, upstream string) *httptest.Server {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		cloud, err := net.DialTimeout("tcp", upstream, time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer cloud.Close()
		client, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("CONNECT hijack: %v", err)
			return
		}
		defer client.Close()
		_, _ = fmt.Fprint(buffered, "HTTP/1.1 200 Connection Established\r\n\r\n")
		if err := buffered.Flush(); err != nil {
			return
		}
		go func() {
			_, _ = io.Copy(cloud, buffered)
			_ = cloud.Close()
		}()
		_, _ = io.Copy(client, cloud)
	}))
	t.Cleanup(proxy.Close)
	return proxy
}
