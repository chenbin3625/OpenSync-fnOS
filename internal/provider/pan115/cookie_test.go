package pan115

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SheltonZhu/115driver/pkg/crypto/ec115"
	"github.com/SheltonZhu/115driver/pkg/crypto/m115"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const testCookie = "UID=12_A1_1; CID=cid-value; SEID=seid-value; KID=kid-value"

func newCookieTestClient(t *testing.T, endpoint string) *Client {
	t.Helper()
	client, err := NewClient(provider.Pan115Options{
		LoginMode: provider.Pan115LoginCookie, Cookie: testCookie, CookieBaseURL: endpoint,
		AccessToken: "unused-open-access-token", RefreshToken: "unused-open-refresh-token",
		RootFolderID: "100", RateLimitQPS: 1000, PageSize: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestPan115CookieVerifyAndFiles(t *testing.T) {
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != testCookie || r.Header.Get("Authorization") != "" {
			t.Error("expected only 115 Cookie authentication")
		}
		switch r.URL.Path {
		case "/":
			if r.URL.Query().Get("ac") != "nav" {
				t.Errorf("unexpected 115 account query %v", r.URL.Query())
			}
			fmt.Fprint(w, `{"state":true,"data":{"user_id":"12","user_name":"个人账号"}}`)
		case "/files/index_info":
			fmt.Fprint(w, `{"state":true,"data":{"space_info":{"all_total":{"size":"4000"},"all_use":{"size":1200},"all_remain":{"size":"2800"}}}}`)
		case "/natsort/files.php":
			if r.URL.Query().Get("cid") != "100" || r.URL.Query().Get("limit") != "1" {
				t.Errorf("unexpected file list query %v", r.URL.Query())
			}
			switch r.URL.Query().Get("offset") {
			case "0":
				fmt.Fprint(w, `{"state":true,"cid":"100","count":2,"data":[{"cid":200,"pid":"100","n":"备份","t":"1735723800"}]}`)
			case "1":
				fmt.Fprint(w, `{"state":true,"cid":100,"count":"2","data":[{"fid":"300","cid":"100","n":"file.txt","s":"7","t":"2025-01-01 17:30","pc":"file-pick-code","sha":"8C7DD922AD47494FC02C388E12C00EAC23C10D5E"}]}`)
			default:
				t.Errorf("unexpected offset %s", r.URL.Query().Get("offset"))
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(cloud.Close)
	client := newCookieTestClient(t, cloud.URL)
	result, err := client.Verify(t.Context())
	if err != nil || result.UserID != 12 || result.UserName != "个人账号" || result.TotalSpace != 4000 || result.UsedSpace != 1200 || result.RemainSpace != 2800 || result.AccessToken != "" || result.RefreshToken != "" {
		t.Fatalf("verify response = %+v, err = %v", result, err)
	}
	entries, err := client.List(t.Context(), "")
	if err != nil || len(entries) != 2 || !entries[0].IsDir || entries[0].RemoteID != "200" {
		t.Fatalf("list response = %+v, err = %v", entries, err)
	}
	file, err := client.Stat(t.Context(), "file.txt")
	if err != nil || file.IsDir || file.RemoteID != "300" || file.ParentID != "100" || file.Size != 7 || file.HashAlgo != provider.HashSHA1 || file.ModTime.Format(time.RFC3339) != "2025-01-01T09:30:00Z" {
		t.Fatalf("file = %+v, err = %v", file, err)
	}
}

func TestPan115CookieMutationAndUploadRequests(t *testing.T) {
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != testCookie || r.Header.Get("Authorization") != "" {
			t.Error("expected only 115 Cookie authentication")
		}
		if r.URL.Path == "/4.0/initupload.php" {
			body, err := io.ReadAll(r.Body)
			if err != nil || len(body) == 0 || strings.Contains(string(body), "filename") || r.URL.Query().Get("k_ec") == "" {
				t.Error("expected an encrypted upload request with k_ec")
			}
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		switch r.URL.Path {
		case "/files/add":
			if r.Method != http.MethodPost || r.Form.Get("pid") != "100" || r.Form.Get("cname") != "备份" {
				t.Errorf("unexpected mkdir request %v", r.Form)
			}
			fmt.Fprint(w, `{"state":true,"cid":"200"}`)
		case "/files/batch_rename":
			if r.Method != http.MethodPost || r.Form.Get("fid") != "300" || r.Form.Get("files_new_name[300]") != "new.txt" {
				t.Errorf("unexpected rename request %v", r.Form)
			}
			fmt.Fprint(w, `{"state":true}`)
		case "/files/move":
			if r.Method != http.MethodPost || r.Form.Get("pid") != "200" || r.Form.Get("fid[0]") != "300" || r.Form.Get("fid[1]") != "301" {
				t.Errorf("unexpected move request %v", r.Form)
			}
			fmt.Fprint(w, `{"state":true}`)
		case "/rb/delete":
			if r.Method != http.MethodPost || r.Form.Get("fid[0]") != "300" || r.Form.Get("fid[1]") != "301" {
				t.Errorf("unexpected delete request %v", r.Form)
			}
			fmt.Fprint(w, `{"state":true}`)
		case "/app/uploadinfo":
			if r.Method != http.MethodPost {
				t.Errorf("unexpected upload info method %s", r.Method)
			}
			fmt.Fprint(w, `{"state":true,"user_id":12,"userkey":"user-key","size_limit":1000,"upload_allowed":true}`)
		case "/3.0/gettoken.php":
			fmt.Fprint(w, `{"StatusCode":"200","AccessKeyId":"oss-id","AccessKeySecret":"oss-secret","SecurityToken":"oss-token"}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(cloud.Close)
	client := newCookieTestClient(t, cloud.URL)
	if id, err := client.apiMkdir(t.Context(), "100", "备份"); err != nil || id != "200" {
		t.Fatalf("mkdir: ID %s, %v", id, err)
	}
	if err := client.apiUpdateFile(t.Context(), "300", "new.txt"); err != nil {
		t.Fatal(err)
	}
	if err := client.apiMoveFiles(t.Context(), "300,301", "200"); err != nil {
		t.Fatal(err)
	}
	if err := client.apiDeleteFiles(t.Context(), "300,301", "200"); err != nil {
		t.Fatal(err)
	}
	account, err := client.cookieUploadInfo(t.Context(), 7)
	if err != nil || account.UserID != 12 {
		t.Fatalf("upload info: %v", err)
	}
	if _, err := client.cookieUploadInfo(t.Context(), 1001); err == nil {
		t.Fatal("accepted an upload over the account size limit")
	}
	creds, err := client.fetchOSSCredentials(t.Context())
	if err != nil || creds.Endpoint != "cn-shenzhen.oss.aliyuncs.com" || creds.SecurityToken != "oss-token" {
		t.Fatalf("fetch OSS credentials: %v", err)
	}
	_, err = client.apiUploadInit(t.Context(), account, "200", "new.txt", 7, strings.Repeat("A", 40), "", "", "")
	var rateLimit *provider.RateLimitError
	if !errors.As(err, &rateLimit) || rateLimit.RetryAfter != 2*time.Second {
		t.Fatalf("expected Retry-After on upload init, got %v", err)
	}
}

func TestPan115CookieUploadInitResponse(t *testing.T) {
	client := newCookieTestClient(t, "")
	plain := []byte(`{"status":1,"statuscode":701,"bucket":"bucket","object":"object","callback":{"callback":"callback-body","callback_var":"callback-var"}}`)
	// Use an LZ4 block with literals only, matching the API's two-byte length prefix.
	literalBlock := append([]byte{0xf0, byte(len(plain) - 15)}, plain...)
	compressed := binary.LittleEndian.AppendUint16(nil, uint16(len(literalBlock)))
	compressed = append(compressed, literalBlock...)
	cipher, err := ec115.NewEcdhCipher()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := cipher.Encrypt(compressed)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.decodeCookieUploadInit(encoded, nil, cipher)
	if err != nil || result.Status != 1 || result.Bucket != "bucket" || result.Object != "object" || result.Callback.Value == nil || result.Callback.Value.Callback != "callback-body" {
		t.Fatalf("upload init response = %+v, err = %v", result, err)
	}
}

func TestPan115CookieUploadInitRejectsNonECDHResponses(t *testing.T) {
	client := newCookieTestClient(t, "")
	cipher, err := ec115.NewEcdhCipher()
	if err != nil {
		t.Fatal(err)
	}
	gateway144 := []byte(`{"state":false,"error":"` + strings.Repeat("x", 118) + `"}`)
	if len(gateway144) != 144 {
		t.Fatalf("gateway response length = %d, want 144", len(gateway144))
	}
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"empty", nil},
		{"short_json", []byte(`{"state":false}`)},
		{"short_json_block", []byte(`{"state":false,"error":"bad"}`)},
		{"gateway_144", gateway144},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := cipher.Decrypt(tc.raw); err == nil {
				t.Fatalf("expected ec115 decrypt error for %s", tc.name)
			} else if strings.Contains(err.Error(), "slice bounds out of range") || strings.Contains(err.Error(), "runtime error") {
				t.Fatalf("ec115 decrypt hit recovered panic for %s: %v", tc.name, err)
			}
			if _, err := client.decodeCookieUploadInit(tc.raw, nil, cipher); err == nil {
				t.Fatalf("expected upload init decode error for %s", tc.name)
			}
		})
	}
}

func TestPan115CookieRejectsRedirectAndRedactsUpstreamErrors(t *testing.T) {
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `{"state":false,"error":"请先登录,后操作! UID=12_A1_1; CID=cid-value"}`)
		case "/files/index_info":
			http.Redirect(w, r, "/redirect-target", http.StatusTemporaryRedirect)
		default:
			t.Errorf("followed 115 API redirect to %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(cloud.Close)
	client := newCookieTestClient(t, cloud.URL)
	if _, err := client.Verify(t.Context()); !errors.Is(err, provider.ErrAuthExpired) || strings.Contains(err.Error(), "cid-value") {
		t.Fatalf("unexpected auth error %v", err)
	}
	if _, err := client.cookieJSON(t.Context(), http.MethodGet, cookieWebAPI+"/files/index_info", nil, nil, true, nil); err == nil {
		t.Fatal("redirected Cookie API request succeeded")
	}
}

func TestPan115CookieDownloadCredentialScope(t *testing.T) {
	client := newCookieTestClient(t, "")
	headers := http.Header{"Set-Cookie": {"download_grant=grant; Path=/; Secure", "SEID=ignored"}}
	for _, tc := range []struct{ link, cookie string }{
		{"https://cdnfile.115.com/file", testCookie + "; download_grant=grant"},
		{"https://cdnfile.115cdn.com/file", "download_grant=grant"},
		{"https://115.com.example.test/file", ""},
		{"http://cdnfile.115.com/file", ""},
	} {
		req, err := client.newCookieDownloadRequest(t.Context(), tc.link, headers)
		if err != nil || req.Header.Get("Cookie") != tc.cookie {
			t.Fatalf("unexpected Cookie header or error for %s: %v", tc.link, err)
		}
	}
	first, _ := client.newCookieDownloadRequest(t.Context(), "https://cdnfile.115.com/file", headers)
	redirected, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://another.115.com/file", nil)
	redirected.Header = first.Header.Clone()
	if err := client.streamClient.CheckRedirect(redirected, []*http.Request{first}); err != nil || redirected.Header.Get("Cookie") != "" {
		t.Fatalf("cross-origin download redirect kept Cookie: %v", err)
	}
	if _, err := decodeCookieDownload("AAAA", m115.Key{}); err == nil {
		t.Fatal("invalid encrypted download data was accepted")
	}
}
