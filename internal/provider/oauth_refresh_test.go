package provider_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
	"github.com/fn-cloudsync/fn-cloudsync/internal/provider/quark"
)

func TestFactoryOneDriveConcurrentAutoRefreshAndDelta(t *testing.T) {
	ctx := context.Background()

	var refreshCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse refresh form: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Form.Get("grant_type") != "refresh_token" ||
			r.Form.Get("client_id") != "od-client-123" ||
			r.Form.Get("client_secret") != "od-secret-456" ||
			r.Form.Get("refresh_token") != "od-refresh-initial" ||
			r.Form.Get("scope") != provider.OneDriveDefaultScope {
			t.Errorf("unexpected onedrive refresh form: %v", r.Form)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Hold briefly so all 5 concurrent callers contend on the per-section mutex.
		time.Sleep(30 * time.Millisecond)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "od-fresh-access-token",
			"refresh_token": "od-refresh-rotated",
			"token_type":    "Bearer",
			"scope":         provider.OneDriveDefaultScope,
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()
	defer provider.SetOAuthTokenEndpointOverrides(tokenSrv.URL, "")()

	var deltaCalls atomic.Int32
	var graphSrv *httptest.Server
	graphSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer od-fresh-access-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken","message":"token expired"}}`))
			return
		}
		deltaCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"value": []map[string]any{
				{
					"id":                   "item-1",
					"name":                 "synced.txt",
					"size":                 42,
					"lastModifiedDateTime": "2026-06-01T10:00:00Z",
					"file":                 map[string]any{"mimeType": "text/plain"},
					"parentReference":      map[string]any{"id": "root-id", "path": "/drive/root:"},
				},
			},
			"@odata.deltaLink": graphSrv.URL + "/v1.0/drives/drv-123/root/delta?token=cursor-v1",
		})
	}))
	defer graphSrv.Close()

	var (
		persistMu       sync.Mutex
		persistedRemote []string
		persistedTokens []provider.OAuthToken
	)
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, func(remoteID string, _ int64, _, updated map[string]string) error {
		var tok provider.OAuthToken
		if err := json.Unmarshal([]byte(updated["token"]), &tok); err != nil {
			t.Errorf("unmarshal persisted token: %v", err)
			return err
		}
		persistMu.Lock()
		persistedRemote = append(persistedRemote, remoteID)
		persistedTokens = append(persistedTokens, tok)
		persistMu.Unlock()
		return nil
	})

	expiredTok, _ := json.Marshal(provider.OAuthToken{
		AccessToken:  "od-expired-access-token",
		RefreshToken: "od-refresh-initial",
		TokenType:    "Bearer",
		Expiry:       time.Now().UTC().Add(-10 * time.Minute),
	})

	be, err := factory.Open(ctx, provider.RemoteSpec{
		ID:       "od-concurrent-1",
		Driver:   provider.DriverOneDrive,
		ProxyURL: "direct",
		Config: map[string]string{
			"region":         provider.OneDriveRegionGlobal,
			"tenant_id":      "consumers",
			"client_id":      "od-client-123",
			"client_secret":  "od-secret-456",
			"drive_id":       "drv-123",
			"drive_type":     "personal",
			"root_folder_id": "root-id",
			"graph_base_url": graphSrv.URL + "/v1.0",
			"token":          string(expiredTok),
		},
	})
	if err != nil {
		t.Fatalf("Factory.Open OneDrive failed: %v", err)
	}
	defer be.Close()

	// Fire 5 concurrent DeltaList calls against the expired token; double-checked locking must refresh exactly ONCE.
	const workers = 5
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			changes, nextCursor, resetRequired, callErr := be.DeltaList(ctx, "")
			if callErr != nil {
				errCh <- fmt.Errorf("DeltaList failed: %w", callErr)
				return
			}
			if resetRequired || len(changes) != 1 || changes[0].RelPath != "synced.txt" || !strings.Contains(nextCursor, "cursor-v1") {
				errCh <- fmt.Errorf("unexpected DeltaList result: changes=%+v cursor=%q reset=%v", changes, nextCursor, resetRequired)
				return
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)

	for callErr := range errCh {
		t.Fatal(callErr)
	}

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 OAuth refresh under %d concurrent goroutines, got %d", workers, got)
	}
	if got := deltaCalls.Load(); got != workers {
		t.Fatalf("expected %d Graph Delta requests to succeed, got %d", workers, got)
	}

	persistMu.Lock()
	defer persistMu.Unlock()
	if len(persistedRemote) != 1 || persistedRemote[0] != "od-concurrent-1" {
		t.Fatalf("expected 1 onPersist callback for od-concurrent-1, got %v", persistedRemote)
	}
	if len(persistedTokens) != 1 ||
		persistedTokens[0].AccessToken != "od-fresh-access-token" ||
		persistedTokens[0].RefreshToken != "od-refresh-rotated" ||
		persistedTokens[0].Expiry.IsZero() ||
		time.Until(persistedTokens[0].Expiry) < 50*time.Minute {
		t.Fatalf("unexpected persisted OneDrive token: %+v", persistedTokens)
	}

	// Follow-up DeltaList takes the fast path without triggering another refresh.
	if _, _, _, err := be.DeltaList(ctx, ""); err != nil {
		t.Fatalf("follow-up DeltaList failed: %v", err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected fast path without extra refresh, got %d refreshes", got)
	}
}

func TestFactoryGDriveAutoRefreshAndDeltaNameParentID(t *testing.T) {
	ctx := context.Background()

	var refreshCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse gdrive refresh form: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Form.Get("grant_type") != "refresh_token" ||
			r.Form.Get("client_id") != "gd-client-id" ||
			r.Form.Get("client_secret") != "gd-client-secret" ||
			r.Form.Get("refresh_token") != "1//gd-refresh-preserved" {
			t.Errorf("unexpected gdrive refresh form: %v", r.Form)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Google normally omits refresh_token on refresh responses; caller must preserve original.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "ya29.gd-fresh-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer tokenSrv.Close()
	defer provider.SetOAuthTokenEndpointOverrides("", tokenSrv.URL)()

	driveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ya29.gd-fresh-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Invalid Credentials"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/drive/v3/changes/startPageToken":
			_ = json.NewEncoder(w).Encode(map[string]string{"startPageToken": "500"})
		case "/drive/v3/changes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"newStartPageToken": "501",
				"changes": []map[string]any{
					{
						"fileId":  "gd-file-99",
						"removed": false,
						"file": map[string]any{
							"id":           "gd-file-99",
							"name":         "  budget-2026.xlsx  ",
							"mimeType":     "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
							"parents":      []string{"gd-parent-finance"},
							"md5Checksum":  "0123456789ABCDEF0123456789ABCDEF",
							"size":         "8192",
							"modifiedTime": "2026-06-02T12:00:00Z",
							"trashed":      false,
						},
					},
					{
						"fileId":  "gd-dir-sub",
						"removed": false,
						"file": map[string]any{
							"id":           "gd-dir-sub",
							"name":         "Q4",
							"mimeType":     "application/vnd.google-apps.folder",
							"parents":      []string{"gd-parent-finance"},
							"modifiedTime": "2026-06-02T11:30:00Z",
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer driveSrv.Close()

	var (
		persistMu    sync.Mutex
		persistedTok *provider.OAuthToken
		persistedID  string
	)
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, func(remoteID string, _ int64, _, updated map[string]string) error {
		var tok provider.OAuthToken
		if err := json.Unmarshal([]byte(updated["token"]), &tok); err != nil {
			return err
		}
		persistMu.Lock()
		persistedID = remoteID
		persistedTok = &tok
		persistMu.Unlock()
		return nil
	})

	// Seed a token expiring within the 2-minute proactive refresh leeway.
	nearExpiryTok, _ := json.Marshal(provider.OAuthToken{
		AccessToken:  "ya29.gd-expiring-soon",
		RefreshToken: "1//gd-refresh-preserved",
		TokenType:    "Bearer",
		Expiry:       time.Now().UTC().Add(30 * time.Second),
	})

	be, err := factory.Open(ctx, provider.RemoteSpec{
		ID:       "gd-auto-1",
		Driver:   provider.DriverGDrive,
		ProxyURL: "direct",
		Config: map[string]string{
			"client_id":      "gd-client-id",
			"client_secret":  "gd-client-secret",
			"root_folder_id": "root",
			"api_base_url":   driveSrv.URL + "/drive/v3",
			"token":          string(nearExpiryTok),
		},
	})
	if err != nil {
		t.Fatalf("Factory.Open GDrive failed: %v", err)
	}
	defer be.Close()

	_, startCursor, resetRequired, err := be.DeltaList(ctx, "")
	if err != nil || resetRequired || startCursor != "500" {
		t.Fatalf("GDrive startPageToken failed: cursor=%q reset=%v err=%v", startCursor, resetRequired, err)
	}

	changes, nextCursor, resetRequired, err := be.DeltaList(ctx, startCursor)
	if err != nil || resetRequired || nextCursor != "501" {
		t.Fatalf("GDrive DeltaList failed: cursor=%q reset=%v err=%v", nextCursor, resetRequired, err)
	}
	if len(changes) != 2 {
		t.Fatalf("expected 2 changes, got %d: %+v", len(changes), changes)
	}

	// Verify DeltaChange.Name (exact Drive filename preserved) + DeltaChange.ParentID + RemoteID are populated!
	if changes[0].RemoteID != "gd-file-99" ||
		changes[0].ParentID != "gd-parent-finance" ||
		changes[0].Name != "  budget-2026.xlsx  " ||
		changes[0].Size != 8192 ||
		changes[0].HashAlgo != provider.HashMD5 ||
		changes[0].Hash != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("unexpected file DeltaChange: %+v", changes[0])
	}
	if changes[1].RemoteID != "gd-dir-sub" ||
		changes[1].ParentID != "gd-parent-finance" ||
		changes[1].Name != "Q4" ||
		changes[1].EntryType != "dir" {
		t.Fatalf("unexpected dir DeltaChange: %+v", changes[1])
	}

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GDrive refresh across bootstrap + changes calls, got %d", got)
	}

	persistMu.Lock()
	defer persistMu.Unlock()
	if persistedID != "gd-auto-1" || persistedTok == nil {
		t.Fatalf("expected persisted GDrive token for gd-auto-1, got id=%q tok=%+v", persistedID, persistedTok)
	}
	if persistedTok.AccessToken != "ya29.gd-fresh-token" ||
		persistedTok.RefreshToken != "1//gd-refresh-preserved" ||
		persistedTok.Expiry.IsZero() {
		t.Fatalf("unexpected persisted GDrive token (must preserve refresh_token): %+v", persistedTok)
	}
}

func TestOAuthRefreshErrorsAndInvalidGrant(t *testing.T) {
	ctx := context.Background()

	t.Run("OneDriveInvalidGrantAndInteractionRequired", func(t *testing.T) {
		var mode atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch mode.Load() {
			case 0:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":             "invalid_grant",
					"error_description": "AADSTS70000: The refresh token has expired due to inactivity.",
				})
			case 1:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":             "interaction_required",
					"error_description": "AADSTS50076: MFA required.",
				})
			case 2:
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":             "invalid_client",
					"error_description": "Invalid client secret.",
				})
			case 3:
				// Preserve original refresh_token when Microsoft omits it.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "od-access-no-rotate",
					"expires_in":   1800,
				})
			}
		}))
		defer srv.Close()
		defer provider.SetOAuthTokenEndpointOverrides(srv.URL, "")()

		mode.Store(0)
		if _, err := provider.RefreshOneDriveToken(ctx, srv.Client(), provider.OneDriveRegionGlobal, "", "cid", "", "bad-rt"); !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired on invalid_grant, got %v", err)
		}

		mode.Store(1)
		if _, err := provider.RefreshOneDriveToken(ctx, srv.Client(), provider.OneDriveRegionGlobal, "organizations", "cid", "", "mfa-rt"); !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired on interaction_required, got %v", err)
		}

		mode.Store(2)
		if _, err := provider.RefreshOneDriveToken(ctx, srv.Client(), provider.OneDriveRegionCN, "common", "cid", "bad-sec", "rt"); !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired on HTTP 401, got %v", err)
		}

		mode.Store(3)
		tok, err := provider.RefreshOneDriveToken(ctx, srv.Client(), provider.OneDriveRegionGlobal, "", "cid", "", "keep-this-rt")
		if err != nil {
			t.Fatalf("expected success when refresh_token omitted by server, got %v", err)
		}
		if tok.AccessToken != "od-access-no-rotate" || tok.RefreshToken != "keep-this-rt" || tok.Expiry.IsZero() {
			t.Fatalf("expected preserved refresh_token and computed Expiry, got %+v", tok)
		}
	})

	t.Run("GDriveInvalidGrantAndFactoryPropagation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":             "invalid_grant",
				"error_description": "Token has been expired or revoked.",
			})
		}))
		defer srv.Close()
		defer provider.SetOAuthTokenEndpointOverrides("", srv.URL)()

		if _, err := provider.RefreshGDriveToken(ctx, srv.Client(), "cid", "csec", "revoked-rt"); !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired on GDrive invalid_grant, got %v", err)
		}

		// Verify Factory DeltaList propagates ErrAuthExpired on invalid_grant.
		storage := provider.NewSQLiteConfigStorage()
		factory := provider.NewFactory(storage, nil, nil)
		expiredTok, _ := json.Marshal(provider.OAuthToken{
			AccessToken:  "ya29.dead",
			RefreshToken: "1//revoked-rt",
			Expiry:       time.Now().UTC().Add(-time.Hour),
		})
		be, err := factory.Open(ctx, provider.RemoteSpec{
			ID:       "gd-revoked",
			Driver:   provider.DriverGDrive,
			ProxyURL: "direct",
			Config: map[string]string{
				"client_id":      "cid",
				"client_secret":  "csec",
				"root_folder_id": "root",
				"api_base_url":   "http://127.0.0.1:1/drive/v3",
				"token":          string(expiredTok),
			},
		})
		if err != nil {
			t.Fatalf("Factory.Open failed: %v", err)
		}
		defer be.Close()

		if _, _, _, err := be.DeltaList(ctx, ""); !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("expected Factory DeltaList to return ErrAuthExpired on invalid_grant, got %v", err)
		}

		// Verify expired token with NO refresh_token returns ErrAuthExpired immediately.
		noRefreshTok, _ := json.Marshal(provider.OAuthToken{
			AccessToken: "ya29.dead-no-refresh",
			Expiry:      time.Now().UTC().Add(-time.Minute),
		})
		beNoRT, err := factory.Open(ctx, provider.RemoteSpec{
			ID:       "gd-no-rt",
			Driver:   provider.DriverGDrive,
			ProxyURL: "direct",
			Config: map[string]string{
				"client_id":      "cid",
				"client_secret":  "csec",
				"root_folder_id": "root",
				"api_base_url":   "http://127.0.0.1:1/drive/v3",
				"token":          string(noRefreshTok),
			},
		})
		if err != nil {
			t.Fatalf("Factory.Open no-refresh failed: %v", err)
		}
		defer beNoRT.Close()

		if _, _, _, err := beNoRT.DeltaList(ctx, ""); !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("expected ErrAuthExpired when expired with no refresh_token, got %v", err)
		}
	})
}

func TestQuarkZeroSpillSeekableUpload5MiB(t *testing.T) {
	ctx := context.Background()

	// Isolate os.TempDir() so we can prove ZERO temp files are ever written during or after upload.
	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)
	if gotTmp := os.TempDir(); gotTmp != isolatedTmp {
		t.Fatalf("expected os.TempDir()=%q, got %q", isolatedTmp, gotTmp)
	}

	const payloadSize = 5 * 1024 * 1024 // 5 MiB (> 4 MiB maxMemorySpoolBytes)
	const partSize = 2 * 1024 * 1024    // 2 MiB -> 3 multipart chunks (2 + 2 + 1 MiB)
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte((i*31 + 17) & 0xff)
	}
	wantMD5, wantSHA1, wantSize, err := quark.ComputeMD5AndSHA1(bytes.NewReader(payload))
	if err != nil || wantSize != payloadSize {
		t.Fatalf("ComputeMD5AndSHA1 failed: size=%d err=%v", wantSize, err)
	}

	var (
		mu              sync.Mutex
		uploadedParts   = make(map[int][]byte)
		finishParts     []quark.UploadedPart
		commitCalled    atomic.Bool
		ossPutCalls     atomic.Int32
		tempFilesSeen   atomic.Int32
		hashChecked     atomic.Bool
	)
	checkZeroTempFiles := func() {
		entries, readErr := os.ReadDir(isolatedTmp)
		if readErr == nil && len(entries) > 0 {
			tempFilesSeen.Add(int32(len(entries)))
		}
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkZeroTempFiles()
		switch r.URL.Path {
		case "/1/clouddrive/file/sort":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":   200,
				"code":     0,
				"metadata": map[string]any{"_total": 0, "_count": 0},
				"data":     map[string]any{"list": []any{}},
			})

		case "/1/clouddrive/file/upload/pre":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":   200,
				"code":     0,
				"metadata": map[string]any{"part_size": partSize},
				"data": map[string]any{
					"task_id":     "task-5mib",
					"finish":      false,
					"fid":         "pre-fid-5mib",
					"upload_id":   "oss-up-5mib",
					"obj_key":     "obj/large-5mib.bin",
					"upload_url":  srv.URL + "/oss",
					"bucket":      "quark-bucket",
					"auth_info":   "auth-info-5mib",
					"format_type": "application/octet-stream",
				},
			})

		case "/1/clouddrive/file/update/hash":
			var req struct {
				MD5  string `json:"md5"`
				SHA1 string `json:"sha1"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.MD5 != wantMD5 || req.SHA1 != wantSHA1 {
				t.Errorf("hash mismatch: got md5=%q sha1=%q, want md5=%q sha1=%q", req.MD5, req.SHA1, wantMD5, wantSHA1)
			}
			hashChecked.Store(true)
			// Rapid-upload miss -> forces multipart OSS upload path.
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"code":   0,
				"data":   map[string]any{"finish": false},
			})

		case "/1/clouddrive/file/upload/auth":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"code":   0,
				"data":   map[string]any{"auth_key": "OSS signed-5mib"},
			})

		case "/1/clouddrive/file/upload/finish":
			var req struct {
				ObjKey string `json:"obj_key"`
				TaskID string `json:"task_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.ObjKey != "obj/large-5mib.bin" || req.TaskID != "task-5mib" {
				t.Errorf("unexpected upload/finish body: %+v", req)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"code":   0,
				"data":   map[string]any{"fid": "fid-5mib-zerospill"},
			})

		default:
			if strings.HasPrefix(r.URL.Path, "/oss/") && r.Method == http.MethodPut {
				ossPutCalls.Add(1)
				partNum, _ := strconv.Atoi(r.URL.Query().Get("partNumber"))
				chunk, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				mu.Lock()
				uploadedParts[partNum] = chunk
				mu.Unlock()
				w.Header().Set("ETag", fmt.Sprintf(`"etag-5mib-%d"`, partNum))
				w.WriteHeader(http.StatusOK)
				return
			}
			if strings.HasPrefix(r.URL.Path, "/oss/") && r.Method == http.MethodPost && r.URL.Query().Get("uploadId") != "" {
				if r.Header.Get("Content-MD5") == "" {
					t.Errorf("expected Content-MD5 header on OSS CompleteMultipartUpload")
				}
				rawXML, _ := io.ReadAll(r.Body)
				var doc struct {
					Parts []struct {
						PartNumber int    `xml:"PartNumber"`
						ETag       string `xml:"ETag"`
					} `xml:"Part"`
				}
				if err := xml.Unmarshal(rawXML, &doc); err != nil {
					t.Errorf("unmarshal CompleteMultipartUpload XML: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				finishParts = make([]quark.UploadedPart, 0, len(doc.Parts))
				for _, p := range doc.Parts {
					finishParts = append(finishParts, quark.UploadedPart{PartNumber: p.PartNumber, ETag: p.ETag})
				}
				mu.Unlock()
				commitCalled.Store(true)
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `<CompleteMultipartUploadResult></CompleteMultipartUploadResult>`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := quark.NewClient(quark.Config{
		BaseURL:        srv.URL,
		Cookie:         "__pus=zero; __puus=spill",
		RateLimitQPS:   1000,
		RateLimitBurst: 100,
	})
	if err != nil {
		t.Fatalf("quark.NewClient failed: %v", err)
	}
	defer client.Close()

	// Upload 5 MiB bytes.Reader (io.ReadSeeker) directly into root -> zero temp files written!
	modTime := time.Date(2026, 6, 3, 10, 0, 0, 0, time.UTC)
	entry, err := client.Put(ctx, "large-5mib.bin", bytes.NewReader(payload), payloadSize, modTime)
	if err != nil {
		t.Fatalf("quark Put 5 MiB failed: %v", err)
	}
	checkZeroTempFiles()

	if !hashChecked.Load() {
		t.Fatalf("expected file/update/hash rapid-upload probe to be called")
	}
	if !commitCalled.Load() {
		t.Fatalf("expected OSS CompleteMultipartUpload commit to be called")
	}
	if entry.RemoteID != "fid-5mib-zerospill" || entry.Size != payloadSize ||
		entry.HashAlgo != provider.HashMD5 || entry.Hash != wantMD5 {
		t.Fatalf("unexpected Put RemoteEntry: %+v", entry)
	}
	if got := ossPutCalls.Load(); got != 3 {
		t.Fatalf("expected 3 multipart OSS PUT calls for 5 MiB payload with 2 MiB parts, got %d", got)
	}
	if seen := tempFilesSeen.Load(); seen != 0 {
		t.Fatalf("expected ZERO temp files created in os.TempDir() during 5 MiB seekable upload, saw %d", seen)
	}
	entriesAfter, err := os.ReadDir(isolatedTmp)
	if err != nil || len(entriesAfter) != 0 {
		t.Fatalf("expected empty isolated temp dir after upload, got %d entries (err=%v)", len(entriesAfter), err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(finishParts) != 3 {
		t.Fatalf("expected 3 finalized parts, got %+v", finishParts)
	}
	partNums := make([]int, 0, len(uploadedParts))
	for pn := range uploadedParts {
		partNums = append(partNums, pn)
	}
	sort.Ints(partNums)
	var reassembled bytes.Buffer
	for _, pn := range partNums {
		reassembled.Write(uploadedParts[pn])
	}
	if !bytes.Equal(reassembled.Bytes(), payload) {
		t.Fatalf("reassembled 5 MiB OSS payload mismatch: got %d bytes, want %d bytes", reassembled.Len(), len(payload))
	}
}

func TestFactoryOneDriveAutoDiscoversDriveMetadataAndMapsTenant(t *testing.T) {
	ctx := context.Background()

	var driveCalls atomic.Int32
	graphSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/me/drive" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer od-valid-access" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		driveCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":        "auto-discovered-drive-id",
			"driveType": "personal",
			"name":      "OneDrive",
		})
	}))
	defer graphSrv.Close()

	var (
		persistMu    sync.Mutex
		persistedCfg map[string]string
	)
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, func(_ string, _ int64, _, updated map[string]string) error {
		persistMu.Lock()
		if persistedCfg == nil {
			persistedCfg = make(map[string]string)
		}
		for k, v := range updated {
			persistedCfg[k] = v
		}
		persistMu.Unlock()
		return nil
	})

	tokJSON, _ := json.Marshal(provider.OAuthToken{
		AccessToken:  "od-valid-access",
		RefreshToken: "od-refresh-1",
		TokenType:    "Bearer",
		Expiry:       time.Now().UTC().Add(30 * time.Minute),
	})

	// Deliberately omit drive_id and drive_type; Factory.Open must auto-discover them via /me/drive
	// so rclone/backend/onedrive.NewFs succeeds cleanly.
	be, err := factory.Open(ctx, provider.RemoteSpec{
		ID:       "od-autodiscover-1",
		Driver:   provider.DriverOneDrive,
		ProxyURL: "direct",
		Config: map[string]string{
			"region":         provider.OneDriveRegionGlobal,
			"tenant_id":      "tenant-org-77",
			"client_id":      "od-cid-77",
			"client_secret":  "od-csec-77",
			"root_folder_id": "root-id-77",
			"graph_base_url": graphSrv.URL + "/v1.0",
			"token":          string(tokJSON),
		},
	})
	if err != nil {
		t.Fatalf("Factory.Open OneDrive auto-discover failed: %v", err)
	}
	defer be.Close()

	if got := driveCalls.Load(); got != 1 {
		t.Fatalf("expected 1 /me/drive discovery call, got %d", got)
	}

	persistMu.Lock()
	gotDriveID := persistedCfg["drive_id"]
	gotDriveType := persistedCfg["drive_type"]
	gotSecret := persistedCfg["client_secret"]
	persistMu.Unlock()
	if gotDriveID != "auto-discovered-drive-id" || gotDriveType != "personal" || gotSecret != "" {
		t.Fatalf("unexpected persistence fields for discovered drive: drive_id=%q drive_type=%q", gotDriveID, gotDriveType)
	}

	sec, ok := storage.GetSection(be.(*provider.RcloneBackend).FS().Name())
	if !ok {
		t.Fatal("expected a configuration section for the open backend")
	}
	if sec["tenant"] != "tenant-org-77" || sec["client_secret"] != "od-csec-77" || sec["drive_id"] != "auto-discovered-drive-id" || sec["drive_type"] != "personal" {
		t.Fatalf("unexpected rclone section values: %+v", sec)
	}
}
