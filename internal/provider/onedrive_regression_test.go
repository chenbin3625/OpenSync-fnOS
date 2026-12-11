package provider_test

import (
	"bytes"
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
