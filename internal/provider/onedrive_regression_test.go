package provider_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/rclone/rclone/backend/onedrive"
)

func TestOneDriveRcloneTokenRefreshesThroughDiscoveryAndDelta(t *testing.T) {
	for _, driveType := range []string{"", "documentLibrary"} {
		name := "delta refresh"
		if driveType == "" {
			name = "discovery refresh"
		}
		t.Run(name, func(t *testing.T) {
			const drivePath = "/v1.0/drives/library"
			var refreshCalls, discoveryCalls, deltaCalls atomic.Int32
			clientID, clientSecret := onedrive.DefaultOAuthCredentials()
			graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/oauth-token" {
					refreshCalls.Add(1)
					if err := r.ParseForm(); err != nil || r.Form.Get("client_id") != clientID || r.Form.Get("client_secret") != clientSecret ||
						r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "previous" || r.Form.Has("scope") {
						t.Error("refresh must use rclone's app and retain the original consent scopes")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					_, _ = io.WriteString(w, `{"access_token":"fresh","refresh_token":"rotated","expires_in":3600}`)
					return
				}
				if r.Header.Get("Authorization") != "Bearer fresh" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch r.URL.Path {
				case drivePath:
					discoveryCalls.Add(1)
					_, _ = io.WriteString(w, `{"id":"library","driveType":"documentLibrary"}`)
				case drivePath + "/root/delta":
					deltaCalls.Add(1)
					_, _ = io.WriteString(w, `{"value":[],"@odata.deltaLink":"next"}`)
				case drivePath + "/items/root/children":
					_, _ = io.WriteString(w, `{"value":[]}`)
				default:
					t.Errorf("unexpected Graph request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer graph.Close()
			defer provider.SetOAuthTokenEndpointOverrides(graph.URL+"/oauth-token", "")()

			var savedToken provider.OAuthToken
			var savedDriveType string
			factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, func(_ string, _ int64, _, changes map[string]string) error {
				if value, ok := changes["drive_type"]; ok {
					savedDriveType = value
				}
				return json.Unmarshal([]byte(changes["token"]), &savedToken)
			})
			initialExpiry := time.Now().Add(time.Minute)
			if driveType == "" {
				initialExpiry = time.Now().Add(-time.Minute)
			}
			be, err := factory.Open(t.Context(), provider.RemoteSpec{
				ID: "imported-rclone", Driver: provider.DriverOneDrive, ProxyURL: "direct",
				Config: map[string]string{
					"auth_flow": "rclone_token", "client_secret": "previous-app-secret",
					"drive_id": "library", "drive_type": driveType, "root_folder_id": "root",
					"graph_base_url": graph.URL + "/v1.0", "tenant_url": graph.URL, "tenant_api_version": "v1.0",
					"token_url": graph.URL + "/oauth-token",
					"token": fmt.Sprintf(`{"access_token":"old","refresh_token":"previous","expiry":%q}`,
						initialExpiry.Format(time.RFC3339)),
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer be.Close()
			if driveType == "" {
				if err := be.TestConnection(t.Context()); err != nil {
					t.Fatalf("discovered library could not be listed: %v", err)
				}
				if discoveryCalls.Load() != 1 || savedDriveType != "documentLibrary" {
					t.Fatalf("discovered drive type = %q, requests = %d", savedDriveType, discoveryCalls.Load())
				}
			} else if refreshCalls.Load() != 0 || discoveryCalls.Load() != 0 {
				t.Fatal("opening with known metadata refreshed the token before the first delta")
			}
			if _, next, reset, err := be.DeltaList(t.Context(), "previous-cursor"); err != nil || reset || next != "next" {
				t.Fatalf("delta with imported token = %q, reset=%v, err=%v", next, reset, err)
			}
			if refreshCalls.Load() != 1 || deltaCalls.Load() != 1 || savedToken.AccessToken != "fresh" || savedToken.RefreshToken != "rotated" {
				t.Fatalf("refreshed token was not persisted once, refresh=%d delta=%d", refreshCalls.Load(), deltaCalls.Load())
			}
		})
	}
}

func TestOneDriveDeltaResetsOnIDOnlyTaskRootDeletion(t *testing.T) {
	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"value":[{"id":"task-root","deleted":{"state":"deleted"}}],"@odata.deltaLink":"must-not-advance"}`)
	}))
	defer graph.Close()
	client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
		BaseURL: graph.URL, DriveID: "library", RemoteRoot: "/Team", AccessToken: "fixture",
	})
	changes, next, reset, err := client.DeltaList(t.Context(), "previous")
	if err != nil || !reset || next != "" || len(changes) != 0 {
		t.Fatalf("ID-only root deletion = %+v, %q, reset=%v, err=%v", changes, next, reset, err)
	}
}

func TestOneDriveRcloneAndDeltaShareRequestPacing(t *testing.T) {
	const drivePath = "/v1.0/drives/library"
	var mu sync.Mutex
	var requests []time.Time
	var reject atomic.Bool
	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, time.Now())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if reject.Load() {
			w.Header().Set("Retry-After", "12")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"activityLimitReached"}}`)
			return
		}
		switch r.URL.Path {
		case drivePath + "/items/root/children", drivePath + "/root/delta":
			if r.URL.Query().Has("second") {
				_, _ = io.WriteString(w, `{"value":[],"@odata.deltaLink":"next"}`)
			} else {
				_, _ = fmt.Fprintf(w, `{"value":[{"id":"fixture","name":"fixture.txt","file":{},"parentReference":{"id":"root","path":"/drive/root:"}}],"@odata.nextLink":%q}`, "http://"+r.Host+r.URL.Path+"?second=1")
			}
		default:
			t.Errorf("unexpected Graph request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer graph.Close()
	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	cfg := map[string]string{
		"drive_id": "library", "drive_type": "documentLibrary", "root_folder_id": "root", "token": `{"access_token":"fixture"}`,
		"graph_base_url": graph.URL + "/v1.0", "tenant_url": graph.URL, "tenant_api_version": "v1.0",
	}
	be, err := factory.Open(t.Context(), provider.RemoteSpec{
		ID: "request-pacing", Driver: provider.DriverOneDrive, RateLimitQPS: 1, ProxyURL: "direct", Config: cfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	if err := be.TestConnection(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, cursor, reset, err := be.DeltaList(t.Context(), "previous"); err != nil || reset || cursor != "next" {
		t.Fatalf("paginated delta = %q, reset=%v, err=%v", cursor, reset, err)
	}
	mu.Lock()
	stamps := append([]time.Time(nil), requests...)
	mu.Unlock()
	if len(stamps) != 4 {
		t.Fatalf("expected two rclone pages and two Graph delta pages, got %d requests", len(stamps))
	}
	for i := 1; i < len(stamps); i++ {
		if interval := stamps[i].Sub(stamps[i-1]); interval < 850*time.Millisecond {
			t.Fatalf("wire requests %d and %d only %v apart with 1 QPS", i, i+1, interval)
		}
	}

	reject.Store(true)
	for _, first := range []string{"delta", "rclone"} {
		t.Run(first+" 429", func(t *testing.T) {
			be, err := factory.Open(t.Context(), provider.RemoteSpec{
				ID: "429-" + first, Driver: provider.DriverOneDrive, RateLimitQPS: 4, ProxyURL: "direct", Config: cfg,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer be.Close()
			mu.Lock()
			before := len(requests)
			mu.Unlock()
			if first == "delta" {
				var cursor string
				_, cursor, err = engine.ScanRemote(t.Context(), be, nil, nil, "previous", false)
				if cursor != "previous" {
					t.Fatalf("429 advanced the cursor to %q", cursor)
				}
			} else {
				err = be.TestConnection(t.Context())
			}
			if !errors.Is(err, provider.ErrRateLimited) || provider.RateLimitRetryAfter(err) != 12*time.Second {
				t.Fatalf("expected 429 with 12s Retry-After, got %v", err)
			}
			if first == "delta" {
				err = be.TestConnection(t.Context())
			} else {
				_, _, _, err = be.DeltaList(t.Context(), "previous")
			}
			if !errors.Is(err, provider.ErrRateLimited) {
				t.Fatalf("other client did not share the cooldown: %v", err)
			}
			pacer := factory.PacerFor("429-" + first)
			mu.Lock()
			count := len(requests) - before
			mu.Unlock()
			if count != 1 || pacer.ConsecutiveRateLimits() != 1 || pacer.CurrentQPS() != 2 {
				t.Fatalf("429 feedback: requests=%d strikes=%d QPS=%g", count, pacer.ConsecutiveRateLimits(), pacer.CurrentQPS())
			}
		})
	}
}

func TestOneDriveNativeAndCryptMultipartRoundTrip(t *testing.T) {
	for _, crypt := range []bool{false, true} {
		name := "plain"
		if crypt {
			name = "crypt"
		}
		t.Run(name, func(t *testing.T) {
			const drivePath = "/v1.0/drives/library"
			const filename = "fixture.txt"
			var mu sync.Mutex
			var stored []byte
			var storedName string
			var fragments int
			var sawRawDelta bool
			graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				metadata := func() map[string]any {
					return map[string]any{
						"id": "file", "name": storedName, "size": len(stored), "file": map[string]any{},
						"parentReference": map[string]string{"driveId": "library", "id": "root"},
					}
				}
				w.Header().Set("Content-Type", "application/json")
				requestPath := r.URL.Path
				switch {
				case requestPath == drivePath+"/root":
					_, _ = io.WriteString(w, `{"id":"root","name":"root","folder":{}}`)
				case requestPath == drivePath+"/items/root/children":
					items := []map[string]any{}
					if fragments > 0 {
						items = append(items, metadata())
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"value": items})
				case requestPath == drivePath+"/root/delta":
					sawRawDelta = true
					_, _ = io.WriteString(w, `{"value":[],"@odata.deltaLink":"next"}`)
				case r.Method == http.MethodPost && strings.HasSuffix(requestPath, ":/createUploadSession"):
					storedName = path.Base(strings.TrimSuffix(requestPath, ":/createUploadSession"))
					_, _ = fmt.Fprintf(w, `{"uploadUrl":%q}`, "http://"+r.Host+"/upload")
				case r.Method == http.MethodPut && requestPath == "/upload":
					var start, end, total int
					part, err := io.ReadAll(r.Body)
					if _, scanErr := fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total); err != nil || scanErr != nil || start != len(stored) || end-start+1 != len(part) {
						t.Errorf("invalid upload fragment %q (size %d)", r.Header.Get("Content-Range"), len(part))
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					fragments++
					stored = append(stored, part...)
					if len(stored) < total {
						w.WriteHeader(http.StatusAccepted)
						_, _ = fmt.Fprintf(w, `{"nextExpectedRanges":["%d-"]}`, len(stored))
					} else {
						w.WriteHeader(http.StatusCreated)
						_ = json.NewEncoder(w).Encode(metadata())
					}
				case r.Method == http.MethodGet && strings.Contains(requestPath, ":/") && path.Base(requestPath) == storedName && fragments > 0:
					_ = json.NewEncoder(w).Encode(metadata())
				case r.Method == http.MethodGet && requestPath == drivePath+"/items/file/content":
					http.Redirect(w, r, "/download", http.StatusFound)
				case requestPath == "/download":
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Content-Length", fmt.Sprint(len(stored)))
					_, _ = w.Write(stored)
				case r.Method == http.MethodGet && strings.Contains(requestPath, ":/"):
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"error":{"code":"itemNotFound","message":"fixture missing"}}`)
				default:
					t.Errorf("unexpected native OneDrive request %s %s", r.Method, requestPath)
					http.NotFound(w, r)
				}
			}))
			defer graph.Close()
			factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
			be, err := factory.Open(t.Context(), provider.RemoteSpec{
				ID: "onedrive-" + name, Driver: provider.DriverOneDrive, ProxyURL: "direct",
				CryptEnabled: crypt, CryptConfig: map[string]string{"password": "local-test-passphrase"},
				Config: map[string]string{
					"drive_id": "library", "drive_type": "documentLibrary", "token": `{"access_token":"fixture"}`,
					"graph_base_url": graph.URL + "/v1.0", "tenant_url": graph.URL, "tenant_api_version": "v1.0",
					"chunk_size": "320Ki", "upload_cutoff": "64Ki",
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer be.Close()
			if err := be.TestConnection(t.Context()); err != nil {
				t.Fatal(err)
			}
			payload := bytes.Repeat([]byte("opensync fixture\n"), 50_000)
			if _, err := be.Put(t.Context(), filename, bytes.NewReader(payload), int64(len(payload)), time.Now()); err != nil {
				t.Fatalf("multipart upload: %v", err)
			}
			entries, err := be.List(t.Context(), "")
			if err != nil || len(entries) != 1 || entries[0].Name != filename {
				t.Fatalf("listing after upload = %+v, %v", entries, err)
			}
			body, err := be.Open(t.Context(), filename, 0)
			if err != nil {
				t.Fatalf("opening uploaded file: %v", err)
			}
			read, err := io.ReadAll(body)
			_ = body.Close()
			if err != nil || !bytes.Equal(read, payload) {
				t.Fatalf("round trip returned %d bytes, err=%v", len(read), err)
			}
			_, _, _, err = be.DeltaList(t.Context(), "previous")
			if crypt {
				if be.Capabilities().SupportsDelta || !errors.Is(err, provider.ErrUnsupported) {
					t.Fatalf("crypt exposes raw Graph delta: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if fragments != 3 || sawRawDelta == crypt || (storedName != filename) != crypt || bytes.Equal(stored, payload) == crypt {
				t.Fatalf("unexpected wire payload: fragments=%d rawDelta=%v name=%q equal=%v", fragments, sawRawDelta, storedName, bytes.Equal(stored, payload))
			}
		})
	}
}

func TestOneDriveDeltaScopedEndpointsAndSpecialChars(t *testing.T) {
	const remoteRoot = "/备份 资料/C# 100%?a+b'c&d"
	const wantEncoded = "/v1.0/drives/drv-1/root:/%E5%A4%87%E4%BB%BD%20%E8%B5%84%E6%96%99/C%23%20100%25%3Fa%2Bb%27c%26d:/delta"
	const wantMeEncoded = "/v1.0/me/drive/root:/%E5%A4%87%E4%BB%BD%20%E8%B5%84%E6%96%99/C%23%20100%25%3Fa%2Bb%27c%26d:/delta"

	for _, tc := range []struct {
		name     string
		driveID  string
		wantPath string
	}{
		{name: "with drive id", driveID: "drv-1", wantPath: wantEncoded},
		{name: "me drive", driveID: "", wantPath: wantMeEncoded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotURI string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotURI = r.URL.RequestURI()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"value":[
					{"id":"child-1","name":"note.txt","size":7,"file":{},"parentReference":{"driveId":"drv-1","id":"root-dir","path":"/drive/root:/备份 资料/c# 100%?a+b'c&d/sub"}}
				],"@odata.deltaLink":"http://`+r.Host+tc.wantPath+`?token=scoped-1"}`)
			}))
			defer srv.Close()

			client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
				BaseURL:     srv.URL + "/v1.0",
				DriveID:     tc.driveID,
				RemoteRoot:  remoteRoot,
				HTTPClient:  srv.Client(),
				AccessToken: "tok",
			})
			changes, next, reset, err := client.DeltaList(t.Context(), "")
			if err != nil || reset || !strings.HasSuffix(next, "token=scoped-1") {
				t.Fatalf("scoped delta = %q, reset=%v, err=%v", next, reset, err)
			}
			if gotURI != tc.wantPath {
				t.Fatalf("wire URI = %q, want %q", gotURI, tc.wantPath)
			}
			if len(changes) != 1 || changes[0].RelPath != "sub/note.txt" {
				t.Fatalf("unexpected scoped changes: %+v", changes)
			}
		})
	}
}

func TestOneDriveDeltaFallbackChainsAndErrors(t *testing.T) {
	t.Run("scoped 400 falls back to items id delta", func(t *testing.T) {
		var requests []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r.URL.RequestURI())
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(r.URL.Path, "/root:/Team:/delta"):
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":"notSupported","message":"path delta unsupported"}}`)
			case r.URL.Path == "/v1.0/drives/drv/root:/Team" && r.URL.Query().Get("$select") == "id,folder":
				_, _ = io.WriteString(w, `{"id":"folder-team","name":"Team","folder":{}}`)
			case r.URL.Path == "/v1.0/drives/drv/items/folder-team/delta" && r.URL.Query().Get("token") == "latest":
				_, _ = io.WriteString(w, `{"value":[],"@odata.deltaLink":"http://`+r.Host+`/v1.0/drives/drv/items/folder-team/delta?token=item-v1"}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
			BaseURL:     srv.URL + "/v1.0",
			DriveID:     "drv",
			RemoteRoot:  "/Team",
			HTTPClient:  srv.Client(),
			AccessToken: "tok",
		})
		cursor, err := client.InitDeltaCursor(t.Context())
		if err != nil || !strings.HasSuffix(cursor, "items/folder-team/delta?token=item-v1") {
			t.Fatalf("InitDeltaCursor = %q, err=%v (requests=%v)", cursor, err, requests)
		}
		if len(requests) != 3 {
			t.Fatalf("expected 3 requests (root:/delta -> resolve -> items/id/delta), got %v", requests)
		}
	})

	t.Run("21vianet CN resolve uses vnet OData fallback", func(t *testing.T) {
		var requests []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r.URL.RequestURI())
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(r.URL.Path, "/root:/Team:/delta"):
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":"invalidRequest","message":"unsupported"}}`)
			case r.URL.Path == "/v1.0/drives/drv/root:/Team":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":"invalidRequest","message":"use children"}}`)
			case strings.Contains(r.URL.Path, "/root/children('@a1')"):
				_, _ = io.WriteString(w, `{"id":"cn-folder","name":"Team","folder":{}}`)
			case r.URL.Path == "/v1.0/drives/drv/items/cn-folder/delta":
				_, _ = io.WriteString(w, `{"value":[],"@odata.deltaLink":"http://`+r.Host+`/v1.0/drives/drv/items/cn-folder/delta?token=cn-v1"}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
			BaseURL:     srv.URL + "/v1.0",
			Region:      provider.OneDriveRegionCN,
			DriveID:     "drv",
			RemoteRoot:  "/Team",
			HTTPClient:  srv.Client(),
			AccessToken: "tok",
		})
		cursor, err := client.InitDeltaCursor(t.Context())
		if err != nil || !strings.HasSuffix(cursor, "token=cn-v1") {
			t.Fatalf("CN InitDeltaCursor = %q, err=%v (requests=%v)", cursor, err, requests)
		}
	})

	t.Run("501 on all folder-scoped variants falls back to marked root cursor without reset loop", func(t *testing.T) {
		var rootCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(r.URL.Path, "/root:/Legacy:/delta"):
				w.WriteHeader(http.StatusNotImplemented)
				_, _ = io.WriteString(w, `{"error":{"code":"notSupported","message":"root only"}}`)
			case r.URL.Path == "/v1.0/drives/drv/root:/Legacy":
				_, _ = io.WriteString(w, `{"id":"legacy-id","name":"Legacy","folder":{}}`)
			case r.URL.Path == "/v1.0/drives/drv/items/legacy-id/delta":
				w.WriteHeader(http.StatusNotImplemented)
				_, _ = io.WriteString(w, `{"error":{"code":"notSupported","message":"root only"}}`)
			case r.URL.Path == "/v1.0/drives/drv/root/delta":
				n := rootCalls.Add(1)
				if n == 1 {
					if r.URL.Query().Get("token") != "latest" {
						t.Errorf("expected token=latest on fallback init, got %s", r.URL.RawQuery)
					}
					_, _ = io.WriteString(w, `{"value":[],"@odata.deltaLink":"http://`+r.Host+`/v1.0/drives/drv/root/delta?token=fb-v1"}`)
				} else {
					if r.URL.Query().Get("token") != "fb-v1" {
						t.Errorf("expected fb-v1 on incremental fallback, got %s", r.URL.RawQuery)
					}
					_, _ = io.WriteString(w, `{"value":[{"id":"f1","name":"a.txt","file":{},"parentReference":{"driveId":"drv","id":"legacy-id","path":"/drive/root:/Legacy"}}],"@odata.deltaLink":"http://`+r.Host+`/v1.0/drives/drv/root/delta?token=fb-v2"}`)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
			BaseURL:     srv.URL + "/v1.0",
			DriveID:     "drv",
			RemoteRoot:  "/Legacy",
			HTTPClient:  srv.Client(),
			AccessToken: "tok",
		})
		cursor, err := client.InitDeltaCursor(t.Context())
		if err != nil || !strings.HasPrefix(cursor, "root-fallback:") {
			t.Fatalf("fallback cursor = %q, err=%v", cursor, err)
		}
		changes, next, reset, err := client.DeltaList(t.Context(), cursor)
		if err != nil || reset || !strings.HasPrefix(next, "root-fallback:") || !strings.HasSuffix(next, "token=fb-v2") {
			t.Fatalf("incremental fallback = %q, reset=%v, err=%v", next, reset, err)
		}
		if len(changes) != 1 || changes[0].RelPath != "a.txt" {
			t.Fatalf("unexpected fallback changes: %+v", changes)
		}
		// Empty root-fallback marker resets safely without hitting the network.
		if _, emptyNext, emptyReset, emptyErr := client.DeltaList(t.Context(), "root-fallback:   "); emptyErr != nil || !emptyReset || emptyNext != "" {
			t.Fatalf("empty root-fallback cursor = next=%q reset=%v err=%v", emptyNext, emptyReset, emptyErr)
		}
	})

	t.Run("missing folder 404 on init never falls back to root", func(t *testing.T) {
		var rootHit atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/root/delta") {
				rootHit.Store(true)
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"itemNotFound","message":"missing"}}`)
		}))
		defer srv.Close()

		client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
			BaseURL:     srv.URL + "/v1.0",
			DriveID:     "drv",
			RemoteRoot:  "/Missing",
			HTTPClient:  srv.Client(),
			AccessToken: "tok",
		})
		if _, err := client.InitDeltaCursor(t.Context()); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("InitDeltaCursor missing = %v, want ErrNotFound", err)
		}
		if _, _, _, err := client.DeltaList(t.Context(), ""); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("DeltaList('') missing = %v, want ErrNotFound", err)
		}
		if rootHit.Load() {
			t.Fatal("404 on missing folder must not fall back to /root/delta")
		}
	})

	t.Run("401 403 429 500 503 on scoped delta never fall back to root", func(t *testing.T) {
		for _, tc := range []struct {
			status  int
			body    string
			wantErr error
		}{
			{status: http.StatusUnauthorized, body: `{"error":{"code":"InvalidAuthenticationToken","message":"expired"}}`, wantErr: provider.ErrAuthExpired},
			{status: http.StatusForbidden, body: `{"error":{"code":"accessDenied","message":"forbidden"}}`},
			{status: http.StatusTooManyRequests, body: `{"error":{"code":"activityLimitReached","message":"throttled"}}`, wantErr: provider.ErrRateLimited},
			{status: http.StatusInternalServerError, body: `{"error":{"code":"generalException","message":"boom"}}`},
			{status: http.StatusServiceUnavailable, body: `{"error":{"code":"serviceNotAvailable","message":"down"}}`},
		} {
			t.Run(fmt.Sprintf("HTTP_%d", tc.status), func(t *testing.T) {
				var rootHit atomic.Bool
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.URL.Path, "/root/delta") {
						rootHit.Store(true)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				defer srv.Close()

				client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
					BaseURL:     srv.URL + "/v1.0",
					DriveID:     "drv",
					RemoteRoot:  "/Sync",
					HTTPClient:  srv.Client(),
					AccessToken: "tok",
				})
				_, initErr := client.InitDeltaCursor(t.Context())
				_, _, _, listErr := client.DeltaList(t.Context(), "")
				if initErr == nil || listErr == nil {
					t.Fatalf("HTTP %d expected errors, got initErr=%v listErr=%v", tc.status, initErr, listErr)
				}
				if tc.wantErr != nil && (!errors.Is(initErr, tc.wantErr) || !errors.Is(listErr, tc.wantErr)) {
					t.Fatalf("HTTP %d expected %v, got initErr=%v listErr=%v", tc.status, tc.wantErr, initErr, listErr)
				}
				if rootHit.Load() {
					t.Fatalf("HTTP %d on scoped delta must not fall back to /root/delta", tc.status)
				}
			})
		}
	})

	t.Run("404 on incremental scoped delta triggers resetRequired", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"itemNotFound","message":"folder deleted"}}`)
		}))
		defer srv.Close()

		client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
			BaseURL:     srv.URL + "/v1.0",
			DriveID:     "drv",
			RemoteRoot:  "/Deleted",
			HTTPClient:  srv.Client(),
			AccessToken: "tok",
		})
		_, next, reset, err := client.DeltaList(t.Context(), srv.URL+"/v1.0/drives/drv/root:/Deleted:/delta?token=old")
		if err != nil || !reset || next != "" {
			t.Fatalf("incremental 404 = next=%q reset=%v err=%v", next, reset, err)
		}
	})

	t.Run("init token=latest falls back gracefully when server rejects latest with 400", func(t *testing.T) {
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1.0/drives/drv/root:/Sync" {
				_, _ = io.WriteString(w, `{"id":"sync-id","name":"Sync","folder":{}}`)
				return
			}
			if r.URL.Query().Get("token") == "latest" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":"invalidRequest","message":"latest unsupported"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"value":[{"id":"x","name":"x.txt","file":{}}],"@odata.deltaLink":"http://`+r.Host+`/v1.0/drives/drv/root:/Sync:/delta?token=full-v1"}`)
		}))
		defer srv.Close()

		client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
			BaseURL:     srv.URL + "/v1.0",
			DriveID:     "drv",
			RemoteRoot:  "/Sync",
			HTTPClient:  srv.Client(),
			AccessToken: "tok",
		})
		cursor, err := client.InitDeltaCursor(t.Context())
		if err != nil || !strings.HasSuffix(cursor, "token=full-v1") || calls != 4 {
			t.Fatalf("InitDeltaCursor fallback = %q, err=%v, calls=%d", cursor, err, calls)
		}
	})
}

func TestOneDriveDeltaLegacyCursorMigration(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	scoped := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
		BaseURL:     srv.URL + "/v1.0",
		DriveID:     "drv",
		RemoteRoot:  "/Sync",
		HTTPClient:  srv.Client(),
		AccessToken: "tok",
	})
	legacyCursors := []string{
		srv.URL + "/v1.0/drives/drv/root/delta?token=abc",
		srv.URL + "/v1.0/me/drive/root/delta?token=abc",
		srv.URL + "/v1.0/drives('drv')/root/microsoft.graph.delta(token='abc')",
		srv.URL + "/v1.0/drives/drv/items/root/delta?token=abc",
		srv.URL + "/v1.0/drives/drv/root:/Other:/delta?token=abc",
	}
	for _, cursor := range legacyCursors {
		changes, next, reset, err := scoped.DeltaList(t.Context(), cursor)
		if err != nil || !reset || next != "" || len(changes) != 0 {
			t.Fatalf("scoped migration for %q = changes=%v next=%q reset=%v err=%v", cursor, changes, next, reset, err)
		}
	}

	rootClient := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
		BaseURL:     srv.URL + "/v1.0",
		DriveID:     "drv",
		RemoteRoot:  "",
		HTTPClient:  srv.Client(),
		AccessToken: "tok",
	})
	for _, cursor := range []string{
		srv.URL + "/v1.0/drives/drv/root:/Sync:/delta?token=abc",
		srv.URL + "/v1.0/drives/drv/items/folder-123/delta?token=abc",
	} {
		changes, next, reset, err := rootClient.DeltaList(t.Context(), cursor)
		if err != nil || !reset || next != "" || len(changes) != 0 {
			t.Fatalf("root migration for %q = changes=%v next=%q reset=%v err=%v", cursor, changes, next, reset, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests during cursor migration, got %d", hits.Load())
	}
}

func TestOneDriveDeltaScopedMapItemEdgeCases(t *testing.T) {
	t.Run("skips scoped root without parentRef and resolves direct child by parent id", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":[
				{"id":"folder-123","name":"Sync","folder":{}},
				{"id":"parent-anc","name":"Parent","folder":{},"parentReference":{"id":"root","path":"/drive/root:"}},
				{"id":"child-direct","name":"direct.txt","size":5,"file":{},"parentReference":{"id":"folder-123"}},
				{"id":"child-moved","name":"moved.txt","file":{},"parentReference":{"id":"other","path":"/drive/root:/Other"}}
			],"@odata.deltaLink":"http://`+r.Host+`/v1.0/drives/drv/items/folder-123/delta?token=v2"}`)
		}))
		defer srv.Close()

		client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
			BaseURL:     srv.URL + "/v1.0",
			DriveID:     "drv",
			RemoteRoot:  "/Parent/Sync",
			HTTPClient:  srv.Client(),
			AccessToken: "tok",
		})
		changes, next, reset, err := client.DeltaList(t.Context(), srv.URL+"/v1.0/drives/drv/items/folder-123/delta?token=v1")
		if err != nil || reset || !strings.HasSuffix(next, "token=v2") {
			t.Fatalf("delta = next=%q reset=%v err=%v", next, reset, err)
		}
		if len(changes) != 2 {
			t.Fatalf("expected 2 changes (direct child + moved out), got %+v", changes)
		}
		if changes[0].RelPath != "direct.txt" || changes[0].Deleted {
			t.Fatalf("unexpected direct child: %+v", changes[0])
		}
		if changes[1].RemoteID != "drv#child-moved" || !changes[1].Deleted {
			t.Fatalf("unexpected moved-out change: %+v", changes[1])
		}
	})

	for _, tc := range []struct {
		name string
		item string
	}{
		{name: "scoped root deleted", item: `{"id":"folder-123","deleted":{"state":"deleted"}}`},
		{name: "scoped root moved out", item: `{"id":"folder-123","name":"Renamed","folder":{},"parentReference":{"id":"other","path":"/drive/root:/Other"}}`},
		{name: "ancestor deleted", item: `{"id":"parent-anc","name":"Parent","deleted":{"state":"deleted"},"parentReference":{"id":"root","path":"/drive/root:"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"value":[`+tc.item+`],"@odata.deltaLink":"http://`+r.Host+`/v1.0/drives/drv/items/folder-123/delta?token=v2"}`)
			}))
			defer srv.Close()

			client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
				BaseURL:     srv.URL + "/v1.0",
				DriveID:     "drv",
				RemoteRoot:  "/Parent/Sync",
				HTTPClient:  srv.Client(),
				AccessToken: "tok",
			})
			_, next, reset, err := client.DeltaList(t.Context(), srv.URL+"/v1.0/drives/drv/items/folder-123/delta?token=v1")
			if err != nil || !reset || next != "" {
				t.Fatalf("%s = next=%q reset=%v err=%v, want reset=true", tc.name, next, reset, err)
			}
		})
	}
}

func TestOneDriveDeltaPerPageRefresh401RetryAndProgress(t *testing.T) {
	t.Run("proactive refresh between pages", func(t *testing.T) {
		var tokCalls atomic.Int32
		var authHeaders []string
		var mu sync.Mutex
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			authHeaders = append(authHeaders, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("page") == "2" {
				if r.Header.Get("Authorization") != "Bearer tok-2" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = io.WriteString(w, `{"value":[{"id":"i2","name":"b.txt","file":{},"parentReference":{"id":"root","path":"/drive/root:/Sync"}}],"@odata.deltaLink":"`+srv.URL+`/v1.0/drives/drv/root:/Sync:/delta?token=done"}`)
				return
			}
			_, _ = io.WriteString(w, `{"value":[{"id":"i1","name":"a.txt","file":{},"parentReference":{"id":"root","path":"/drive/root:/Sync"}}],"@odata.nextLink":"`+srv.URL+`/v1.0/drives/drv/root:/Sync:/delta?page=2"}`)
		}))
		defer srv.Close()

		var progressEvents []provider.ScanProgress
		ctx := provider.WithScanProgress(t.Context(), func(p provider.ScanProgress) {
			progressEvents = append(progressEvents, p)
		})
		client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
			BaseURL:    srv.URL + "/v1.0",
			DriveID:    "drv",
			RemoteRoot: "/Sync",
			HTTPClient: srv.Client(),
			TokenFunc: func(context.Context) (string, error) {
				n := tokCalls.Add(1)
				return fmt.Sprintf("tok-%d", n), nil
			},
		})
		changes, next, reset, err := client.DeltaList(ctx, "")
		if err != nil || reset || !strings.HasSuffix(next, "token=done") || len(changes) != 2 {
			t.Fatalf("delta = %d changes, next=%q, reset=%v, err=%v", len(changes), next, reset, err)
		}
		if tokCalls.Load() != 2 || len(authHeaders) != 2 || authHeaders[0] != "Bearer tok-1" || authHeaders[1] != "Bearer tok-2" {
			t.Fatalf("expected per-page token refresh, calls=%d headers=%v", tokCalls.Load(), authHeaders)
		}
		if len(progressEvents) < 3 || progressEvents[len(progressEvents)-1].Pages != 2 || progressEvents[len(progressEvents)-1].Items != 2 {
			t.Fatalf("unexpected progress events: %+v", progressEvents)
		}
	})

	t.Run("factory force-refreshes token on mid-pagination 401 and persists rotation", func(t *testing.T) {
		var refreshCalls atomic.Int32
		var page2Attempts atomic.Int32
		var graphSrv *httptest.Server
		graphSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/oauth-token" {
				refreshCalls.Add(1)
				_, _ = io.WriteString(w, `{"access_token":"fresh-access","refresh_token":"rotated-rt","expires_in":3600}`)
				return
			}
			if !strings.HasSuffix(r.URL.Path, ":/delta") {
				_, _ = io.WriteString(w, `{"id":"sync-id","name":"Sync","folder":{}}`)
				return
			}
			switch r.URL.Query().Get("page") {
			case "":
				_, _ = io.WriteString(w, `{"value":[{"id":"i1","name":"p1.txt","file":{},"parentReference":{"id":"r","path":"/drive/root:/Sync"}}],"@odata.nextLink":"`+graphSrv.URL+`/v1.0/drives/drv/root:/Sync:/delta?page=2"}`)
			case "2":
				attempt := page2Attempts.Add(1)
				if attempt == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, `{"error":{"code":"InvalidAuthenticationToken","message":"token revoked mid-page"}}`)
					return
				}
				if r.Header.Get("Authorization") != "Bearer fresh-access" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = io.WriteString(w, `{"value":[{"id":"i2","name":"p2.txt","file":{},"parentReference":{"id":"r","path":"/drive/root:/Sync"}}],"@odata.nextLink":"`+graphSrv.URL+`/v1.0/drives/drv/root:/Sync:/delta?page=3"}`)
			case "3":
				if r.Header.Get("Authorization") != "Bearer fresh-access" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = io.WriteString(w, `{"value":[{"id":"i3","name":"p3.txt","file":{},"parentReference":{"id":"r","path":"/drive/root:/Sync"}}],"@odata.deltaLink":"`+graphSrv.URL+`/v1.0/drives/drv/root:/Sync:/delta?token=final"}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer graphSrv.Close()
		defer provider.SetOAuthTokenEndpointOverrides(graphSrv.URL+"/oauth-token", "")()

		var saved provider.OAuthToken
		factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, func(_ string, _ int64, _, changes map[string]string) error {
			return json.Unmarshal([]byte(changes["token"]), &saved)
		})
		initialTok, _ := json.Marshal(provider.OAuthToken{
			AccessToken:  "cached-but-revoked",
			RefreshToken: "old-rt",
			TokenType:    "Bearer",
			Expiry:       time.Now().UTC().Add(30 * time.Minute),
		})
		be, err := factory.Open(t.Context(), provider.RemoteSpec{
			ID: "od-401-retry", Driver: provider.DriverOneDrive, ProxyURL: "direct", RemoteRoot: "/Sync",
			Config: map[string]string{
				"drive_id": "drv", "drive_type": "personal", "root_folder_id": "root",
				"client_id": "cid", "graph_base_url": graphSrv.URL + "/v1.0",
				"tenant_url": graphSrv.URL, "tenant_api_version": "v1.0",
				"token_url": graphSrv.URL + "/oauth-token", "token": string(initialTok),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer be.Close()

		changes, next, reset, err := be.DeltaList(t.Context(), "")
		if err != nil || reset || !strings.HasSuffix(next, "token=final") || len(changes) != 3 {
			t.Fatalf("401 retry delta = %d changes, next=%q, reset=%v, err=%v", len(changes), next, reset, err)
		}
		if refreshCalls.Load() != 1 || page2Attempts.Load() != 2 || saved.AccessToken != "fresh-access" || saved.RefreshToken != "rotated-rt" {
			t.Fatalf("refresh=%d page2Attempts=%d saved=%+v", refreshCalls.Load(), page2Attempts.Load(), saved)
		}
	})

	t.Run("concurrent 401 compare-and-refresh performs only one OAuth refresh", func(t *testing.T) {
		var refreshCalls atomic.Int32
		var graphSrv *httptest.Server
		graphSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/oauth-token" {
				refreshCalls.Add(1)
				time.Sleep(30 * time.Millisecond)
				_, _ = io.WriteString(w, `{"access_token":"fresh-shared","refresh_token":"rotated-shared","expires_in":3600}`)
				return
			}
			if !strings.HasSuffix(r.URL.Path, ":/delta") {
				_, _ = io.WriteString(w, `{"id":"sync-id","name":"Sync","folder":{}}`)
				return
			}
			if r.Header.Get("Authorization") != "Bearer fresh-shared" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"code":"InvalidAuthenticationToken","message":"revoked"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"value":[],"@odata.deltaLink":"`+graphSrv.URL+`/v1.0/drives/drv/root:/Sync:/delta?token=v2"}`)
		}))
		defer graphSrv.Close()
		defer provider.SetOAuthTokenEndpointOverrides(graphSrv.URL+"/oauth-token", "")()

		factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
		initialTok, _ := json.Marshal(provider.OAuthToken{
			AccessToken:  "revoked-shared",
			RefreshToken: "old-shared-rt",
			TokenType:    "Bearer",
			Expiry:       time.Now().UTC().Add(30 * time.Minute),
		})
		be, err := factory.Open(t.Context(), provider.RemoteSpec{
			ID: "od-401-concurrent", Driver: provider.DriverOneDrive, ProxyURL: "direct", RemoteRoot: "/Sync",
			Config: map[string]string{
				"drive_id": "drv", "drive_type": "personal", "root_folder_id": "root",
				"client_id": "cid", "graph_base_url": graphSrv.URL + "/v1.0",
				"tenant_url": graphSrv.URL, "tenant_api_version": "v1.0",
				"token_url": graphSrv.URL + "/oauth-token", "token": string(initialTok),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer be.Close()

		const workers = 5
		start := make(chan struct{})
		errCh := make(chan error, workers)
		var wg sync.WaitGroup
		cursor := graphSrv.URL + "/v1.0/drives/drv/root:/Sync:/delta?token=v1"
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, next, reset, callErr := be.DeltaList(t.Context(), cursor)
				if callErr != nil || reset || !strings.HasSuffix(next, "token=v2") {
					errCh <- fmt.Errorf("next=%q reset=%v err=%v", next, reset, callErr)
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		if got := refreshCalls.Load(); got != 1 {
			t.Fatalf("expected exactly 1 compare-and-refresh OAuth call, got %d", got)
		}
	})

	t.Run("persistent 401 and refresh 429 surface exact errors without loop", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":"InvalidAuthenticationToken","message":"still bad"}}`)
		}))
		defer srv.Close()

		client := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
			BaseURL:    srv.URL + "/v1.0",
			DriveID:    "drv",
			HTTPClient: srv.Client(),
			TokenFunc:  func(context.Context) (string, error) { return "old", nil },
			ForceRefreshTokenFunc: func(context.Context, string) (string, error) {
				return "new", nil
			},
		})
		if _, _, _, err := client.DeltaList(t.Context(), ""); !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("persistent 401 = %v, want ErrAuthExpired", err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("expected exactly 2 attempts, got %d", attempts.Load())
		}

		rateLimited := provider.NewOneDriveDeltaClient(provider.OneDriveDeltaConfig{
			BaseURL:    srv.URL + "/v1.0",
			DriveID:    "drv",
			HTTPClient: srv.Client(),
			TokenFunc:  func(context.Context) (string, error) { return "old", nil },
			ForceRefreshTokenFunc: func(context.Context, string) (string, error) {
				return "", &provider.RateLimitError{RetryAfter: 5 * time.Second, Message: "oauth 429"}
			},
		})
		if _, _, _, err := rateLimited.DeltaList(t.Context(), ""); !errors.Is(err, provider.ErrRateLimited) {
			t.Fatalf("refresh 429 = %v, want ErrRateLimited", err)
		}
	})
}
