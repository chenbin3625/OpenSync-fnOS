package provider

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config/obscure"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type rewriteHostTransport struct {
	target    *url.URL
	inner     http.RoundTripper
	lastHost  string
	lastPath  string
	lastQuery string
}

func (t *rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.lastHost = req.URL.Host
	t.lastPath = req.URL.Path
	t.lastQuery = req.URL.RawQuery

	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = t.target.Scheme
	cloned.URL.Host = t.target.Host
	cloned.Host = t.target.Host
	return t.inner.RoundTrip(cloned)
}

func newMockHostClient(t *testing.T, srv *httptest.Server) (*http.Client, *rewriteHostTransport) {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse httptest url: %v", err)
	}
	rt := &rewriteHostTransport{
		target: u,
		inner:  srv.Client().Transport,
	}
	return &http.Client{Transport: rt, Timeout: 5 * time.Second}, rt
}

func TestDefaultCapabilities(t *testing.T) {
	wd := DefaultCapabilities(DriverWebDAV)
	if wd.HasFileID || wd.SupportsDelta || wd.SupportsSetModTime || wd.PreferredHash != HashNone {
		t.Fatalf("unexpected webdav capabilities: %+v", wd)
	}

	od := DefaultCapabilities(DriverOneDrive)
	if !od.HasFileID || !od.SupportsDelta || !od.CaseInsensitive || od.PreferredHash != HashQuickXor {
		t.Fatalf("unexpected onedrive capabilities: %+v", od)
	}

	gd := DefaultCapabilities(DriverGDrive)
	if !gd.HasFileID || !gd.SupportsDelta || !gd.AllowsDuplicateName || gd.PreferredHash != HashMD5 {
		t.Fatalf("unexpected gdrive capabilities: %+v", gd)
	}

	qk := DefaultCapabilities(DriverQuark)
	if !qk.HasFileID || qk.SupportsDelta || qk.PreferredHash != HashMD5 || qk.DefaultQPS != 2.0 || qk.DefaultConcurrency != 2 {
		t.Fatalf("unexpected quark capabilities: %+v", qk)
	}

	uc := DefaultCapabilities(DriverUC)
	if !uc.HasFileID || uc.SupportsDelta || uc.PreferredHash != HashMD5 || uc.DefaultQPS != 2.0 || uc.DefaultConcurrency != 2 {
		t.Fatalf("unexpected uc capabilities: %+v", uc)
	}

	p123 := DefaultCapabilities(DriverPan123)
	if !p123.HasFileID || p123.SupportsDelta || !p123.SupportsServerMove || p123.PreferredHash != HashMD5 || p123.DefaultQPS != 3.0 || p123.DefaultConcurrency != 3 {
		t.Fatalf("unexpected pan123 capabilities: %+v", p123)
	}

	c189 := DefaultCapabilities(DriverCloud189)
	if !c189.HasFileID || c189.SupportsDelta || !c189.SupportsServerMove || c189.PreferredHash != HashMD5 || c189.DefaultQPS != 3.0 || c189.DefaultConcurrency != 3 {
		t.Fatalf("unexpected cloud189 capabilities: %+v", c189)
	}

	c139 := DefaultCapabilities(DriverCloud139)
	if !c139.HasFileID || c139.SupportsDelta || !c139.SupportsServerMove || c139.PreferredHash != HashSHA256 || c139.DefaultQPS != 3.0 || c139.DefaultConcurrency != 3 {
		t.Fatalf("unexpected cloud139 capabilities: %+v", c139)
	}

	p115 := DefaultCapabilities(DriverPan115)
	if !p115.HasFileID || p115.SupportsDelta || !p115.SupportsServerMove || p115.PreferredHash != HashSHA1 || p115.DefaultQPS != 1.5 || p115.DefaultConcurrency != 2 {
		t.Fatalf("unexpected pan115 capabilities: %+v", p115)
	}

	ali := DefaultCapabilities(DriverAliyunDrive)
	if !ali.HasFileID || ali.SupportsDelta || !ali.SupportsServerMove || ali.PreferredHash != HashSHA1 || ali.DefaultQPS != 3.0 || ali.DefaultConcurrency != 2 {
		t.Fatalf("unexpected aliyundrive capabilities: %+v", ali)
	}

	baidu := DefaultCapabilities(DriverBaiduPan)
	if !baidu.HasFileID || baidu.SupportsDelta || !baidu.SupportsServerMove || baidu.PreferredHash != HashMD5 || baidu.DefaultQPS != 3.0 || baidu.DefaultConcurrency != 3 || !baidu.RemoteHashUnreliable {
		t.Fatalf("unexpected baidupan capabilities: %+v", baidu)
	}
	for _, d := range []DriverType{DriverGDrive, DriverOneDrive, DriverPan123, DriverQuark, DriverS3, DriverAliyunDrive, DriverCloud139} {
		if DefaultCapabilities(d).RemoteHashUnreliable {
			t.Fatalf("expected %s RemoteHashUnreliable=false", d)
		}
	}

	xunlei := DefaultCapabilities(DriverXunlei)
	if !xunlei.HasFileID || !xunlei.SupportsServerMove || xunlei.SupportsDelta || xunlei.SupportsSetModTime ||
		xunlei.PreferredHash != HashNone || xunlei.DefaultQPS != 3.0 || xunlei.DefaultConcurrency != 3 {
		t.Fatalf("unexpected xunlei capabilities: %+v", xunlei)
	}

	sftpCaps := DefaultCapabilities(DriverSFTP)
	if sftpCaps.HasFileID || !sftpCaps.SupportsServerMove || sftpCaps.SupportsDelta || !sftpCaps.SupportsSetModTime || sftpCaps.PreferredHash != HashNone || sftpCaps.CaseInsensitive || sftpCaps.DefaultConcurrency != 3 {
		t.Fatalf("unexpected sftp capabilities: %+v", sftpCaps)
	}

	smbCaps := DefaultCapabilities(DriverSMB)
	if smbCaps.HasFileID || !smbCaps.SupportsServerMove || smbCaps.SupportsDelta || !smbCaps.SupportsSetModTime || smbCaps.PreferredHash != HashNone || !smbCaps.CaseInsensitive || smbCaps.DefaultConcurrency != 3 {
		t.Fatalf("unexpected smb capabilities: %+v", smbCaps)
	}

	s3Caps := DefaultCapabilities(DriverS3)
	if s3Caps.HasFileID || !s3Caps.SupportsServerMove || s3Caps.SupportsDelta || s3Caps.SupportsSetModTime || s3Caps.PreferredHash != HashMD5 || s3Caps.CaseInsensitive || s3Caps.DefaultConcurrency != 3 {
		t.Fatalf("unexpected s3 capabilities: %+v", s3Caps)
	}

	boxCaps := DefaultCapabilities(DriverBox)
	if !boxCaps.HasFileID || !boxCaps.SupportsServerMove || boxCaps.SupportsDelta || !boxCaps.SupportsSetModTime ||
		boxCaps.PreferredHash != HashSHA1 || !boxCaps.CaseInsensitive || boxCaps.DefaultConcurrency != 3 ||
		!boxCaps.SupportsMultipartUpload || boxCaps.SupportsUploadResume {
		t.Fatalf("unexpected box capabilities: %+v", boxCaps)
	}

	azureCaps := DefaultCapabilities(DriverAzureBlob)
	if azureCaps.HasFileID || !azureCaps.SupportsServerMove || azureCaps.SupportsDelta || !azureCaps.SupportsSetModTime ||
		azureCaps.PreferredHash != HashMD5 || azureCaps.CaseInsensitive || azureCaps.DefaultConcurrency != 3 ||
		!azureCaps.SupportsMultipartUpload || azureCaps.SupportsUploadResume {
		t.Fatalf("unexpected azureblob capabilities: %+v", azureCaps)
	}

	seafileCaps := DefaultCapabilities(DriverSeafile)
	if seafileCaps.HasFileID || !seafileCaps.SupportsServerMove || seafileCaps.SupportsDelta || seafileCaps.SupportsSetModTime ||
		seafileCaps.PreferredHash != HashNone || seafileCaps.CaseInsensitive || seafileCaps.DefaultConcurrency != 3 ||
		seafileCaps.SupportsMultipartUpload || seafileCaps.SupportsUploadResume {
		t.Fatalf("unexpected seafile capabilities: %+v", seafileCaps)
	}
}

func TestParseDriverType(t *testing.T) {
	cases := []struct {
		in   string
		want DriverType
	}{
		{"webdav", DriverWebDAV},
		{"  QUARK ", DriverQuark},
		{"  UC ", DriverUC},
		{" PAN123 ", DriverPan123},
		{" cloud189 ", DriverCloud189},
		{" WOPAN ", DriverWopan},
		{" PAN115 ", DriverPan115},
		{" AliyunDrive ", DriverAliyunDrive},
		{" BaiduPan ", DriverBaiduPan},
		{" XUNLEI ", DriverXunlei},
		{"OneDrive", DriverOneDrive},
		{"gdrive", DriverGDrive},
		{"  SFTP ", DriverSFTP},
		{"  smb ", DriverSMB},
		{" S3 ", DriverS3},
		{" BOX ", DriverBox},
		{" AzureBlob ", DriverAzureBlob},
		{" SEAFILE ", DriverSeafile},
	}
	for _, tc := range cases {
		got, err := ParseDriverType(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("ParseDriverType(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
		if !got.Valid() {
			t.Fatalf("expected %q to be valid", got)
		}
	}
	for _, bad := range []string{"", "   ", "unknown", "ftp"} {
		if _, err := ParseDriverType(bad); err == nil {
			t.Fatalf("expected error for unknown driver %q", bad)
		}
	}
}

func TestBuildRcloneSectionValuesSFTPSMBAndS3(t *testing.T) {
	_, priv1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key 1: %v", err)
	}
	pub1, err := ssh.NewPublicKey(priv1.Public())
	if err != nil {
		t.Fatalf("ssh.NewPublicKey 1: %v", err)
	}
	_, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key 2: %v", err)
	}
	pub2, err := ssh.NewPublicKey(priv2.Public())
	if err != nil {
		t.Fatalf("ssh.NewPublicKey 2: %v", err)
	}

	bare1 := pub1.Type() + " " + base64.StdEncoding.EncodeToString(pub1.Marshal())
	bare2 := pub2.Type() + " " + base64.StdEncoding.EncodeToString(pub2.Marshal())
	knownLine2 := knownhosts.Line([]string{"nas.local:2222"}, pub2)

	t.Run("SFTPPinnedAndNormalized", func(t *testing.T) {
		rawPEM := "-----BEGIN OPENSSH PRIVATE KEY-----\r\nLINE1\nLINE2\r\n-----END OPENSSH PRIVATE KEY-----\n"
		vals, err := buildRcloneSectionValues(RemoteSpec{
			ID:     "sftp-1",
			Driver: DriverSFTP,
			Config: map[string]string{
				"host":              "  nas.local ",
				"user":              " backup ",
				"pass":              "sftp-clear-pass",
				"key_pem":           rawPEM,
				"key_file_pass":     "key-passphrase",
				"host_keys":         bare1,
				"known_hosts":       knownLine2,
				"shell_type":        "unix",
				"disable_hashcheck": "true",
				"set_modtime":       "false",
				"idle_timeout":      "2m",
				"concurrency":       "16",
				"chunk_size":        "128k",
			},
		}, "direct", false)
		if err != nil {
			t.Fatalf("buildRcloneSectionValues SFTP failed: %v", err)
		}
		if vals["type"] != "sftp" || vals["host"] != "nas.local" || vals["user"] != "backup" || vals["port"] != "22" {
			t.Fatalf("unexpected SFTP base fields: %+v", vals)
		}
		if vals["pass"] == "sftp-clear-pass" {
			t.Fatalf("expected SFTP pass to be obscured")
		}
		if got, err := obscure.Reveal(vals["pass"]); err != nil || got != "sftp-clear-pass" {
			t.Fatalf("obscure.Reveal(pass) = %q, %v", got, err)
		}
		if vals["key_file_pass"] == "key-passphrase" {
			t.Fatalf("expected SFTP key_file_pass to be obscured")
		}
		if got, err := obscure.Reveal(vals["key_file_pass"]); err != nil || got != "key-passphrase" {
			t.Fatalf("obscure.Reveal(key_file_pass) = %q, %v", got, err)
		}
		if strings.ContainsAny(vals["key_pem"], "\r\n") {
			t.Fatalf("key_pem must not contain raw newlines: %q", vals["key_pem"])
		}
		unquotedPEM, err := strconv.Unquote(`"` + vals["key_pem"] + `"`)
		if err != nil {
			t.Fatalf("rclone Unquote(key_pem) failed: %v", err)
		}
		wantPEM := "-----BEGIN OPENSSH PRIVATE KEY-----\nLINE1\nLINE2\n-----END OPENSSH PRIVATE KEY-----"
		if unquotedPEM != wantPEM {
			t.Fatalf("unquoted key_pem mismatch:\n got: %q\nwant: %q", unquotedPEM, wantPEM)
		}
		if vals["host_keys"] != bare1+","+bare2 {
			t.Fatalf("unexpected normalized host_keys: got %q want %q", vals["host_keys"], bare1+","+bare2)
		}
		if _, exists := vals["known_hosts"]; exists {
			t.Fatalf("expected known_hosts alias removed from rclone section")
		}
		if _, exists := vals["known_hosts_file"]; exists {
			t.Fatalf("expected known_hosts_file omitted when host_keys are pinned, got %q", vals["known_hosts_file"])
		}
		for k, want := range map[string]string{
			"shell_type":        "unix",
			"disable_hashcheck": "true",
			"set_modtime":       "false",
			"idle_timeout":      "2m",
			"concurrency":       "16",
			"chunk_size":        "128k",
		} {
			if vals[k] != want {
				t.Fatalf("SFTP optional field %q = %q, want %q", k, vals[k], want)
			}
		}

		// EnsureObscured no longer guesses whether an input is already obscured;
		// secrets passed to buildRcloneSectionValues are always obscured as plaintext.
		vals2, err := buildRcloneSectionValues(RemoteSpec{
			ID:     "sftp-1b",
			Driver: DriverSFTP,
			Config: map[string]string{
				"host":          "nas.local",
				"user":          "backup",
				"pass":          vals["pass"],
				"key_file_pass": vals["key_file_pass"],
			},
		}, "direct", false)
		if err != nil {
			t.Fatalf("buildRcloneSectionValues failed: %v", err)
		}
		if vals2["pass"] == vals["pass"] || vals2["key_file_pass"] == vals["key_file_pass"] {
			t.Fatalf("expected SFTP secrets to be obscured unconditionally")
		}
		if revealed, err := obscure.Reveal(vals2["pass"]); err != nil || revealed != vals["pass"] {
			t.Fatalf("revealed SFTP pass = (%q, %v), want %q", revealed, err, vals["pass"])
		}
		if revealed, err := obscure.Reveal(vals2["key_file_pass"]); err != nil || revealed != vals["key_file_pass"] {
			t.Fatalf("revealed SFTP key_file_pass = (%q, %v), want %q", revealed, err, vals["key_file_pass"])
		}
		if vals2["known_hosts_file"] != "none" {
			t.Fatalf("expected unpinned SFTP known_hosts_file=none, got %q", vals2["known_hosts_file"])
		}

		for _, tc := range []struct {
			proxy     string
			wantKey   string
			wantValue string
		}{
			{proxy: "http://alice:secret@127.0.0.1:8080", wantKey: "http_proxy", wantValue: "http://alice:secret@127.0.0.1:8080"},
			{proxy: "https://proxy.example.com:8443", wantKey: "http_proxy", wantValue: "https://proxy.example.com:8443"},
			{proxy: "socks5://alice:secret@127.0.0.1:1080", wantKey: "socks_proxy", wantValue: "alice:secret@127.0.0.1:1080"},
			{proxy: "socks5h://127.0.0.1:1080", wantKey: "socks_proxy", wantValue: "127.0.0.1:1080"},
			{proxy: "direct"},
		} {
			proxied, err := buildRcloneSectionValues(RemoteSpec{
				ID:     "sftp-proxy",
				Driver: DriverSFTP,
				Config: map[string]string{
					"host": "nas.local",
					"user": "backup",
				},
			}, tc.proxy, false)
			if err != nil {
				t.Fatalf("buildRcloneSectionValues proxy %q failed: %v", tc.proxy, err)
			}
			if tc.wantKey == "" {
				for _, key := range []string{"http_proxy", "socks_proxy", "proxy_url"} {
					if _, ok := proxied[key]; ok {
						t.Fatalf("direct proxy unexpectedly set %s=%q", key, proxied[key])
					}
				}
				continue
			}
			if proxied[tc.wantKey] != tc.wantValue {
				t.Fatalf("proxy %q: %s = %q, want %q", tc.proxy, tc.wantKey, proxied[tc.wantKey], tc.wantValue)
			}
			other := "socks_proxy"
			if tc.wantKey == "socks_proxy" {
				other = "http_proxy"
			}
			if _, ok := proxied[other]; ok {
				t.Fatalf("proxy %q unexpectedly also set %s", tc.proxy, other)
			}
		}
	})

	t.Run("SMBDefaultsAndObscure", func(t *testing.T) {
		vals, err := buildRcloneSectionValues(RemoteSpec{
			ID:     "smb-1",
			Driver: DriverSMB,
			Config: map[string]string{
				"host":               " 192.168.1.50 ",
				"user":               " nasuser ",
				"pass":               "smb-secret-123",
				"spn":                "cifs/nas.local",
				"hide_special_share": "true",
				"case_insensitive":   "true",
				"idle_timeout":       "90s",
			},
		}, "direct", false)
		if err != nil {
			t.Fatalf("buildRcloneSectionValues SMB failed: %v", err)
		}
		if vals["type"] != "smb" || vals["host"] != "192.168.1.50" || vals["port"] != "445" || vals["domain"] != "WORKGROUP" || vals["user"] != "nasuser" {
			t.Fatalf("unexpected SMB fields: %+v", vals)
		}
		if vals["pass"] == "smb-secret-123" {
			t.Fatalf("expected SMB pass to be obscured")
		}
		if got, err := obscure.Reveal(vals["pass"]); err != nil || got != "smb-secret-123" {
			t.Fatalf("obscure.Reveal(smb pass) = %q, %v", got, err)
		}
		if vals["spn"] != "cifs/nas.local" || vals["hide_special_share"] != "true" || vals["case_insensitive"] != "true" || vals["idle_timeout"] != "90s" {
			t.Fatalf("unexpected SMB optional fields: %+v", vals)
		}
	})

	t.Run("S3SectionForwarding", func(t *testing.T) {
		vals, err := buildRcloneSectionValues(RemoteSpec{
			ID:           "s3-1",
			Driver:       DriverS3,
			RateLimitQPS: 12.5,
			Config: map[string]string{
				"provider":               "Minio",
				"endpoint":               "http://127.0.0.1:9000",
				"region":                 "us-east-1",
				"bucket":                 "my-bucket",
				"access_key_id":          "AK1",
				"secret_access_key":      "SK1",
				"session_token":          "ST1",
				"force_path_style":       "true",
				"acl":                    "private",
				"storage_class":          "STANDARD",
				"server_side_encryption": "AES256",
				"chunk_size":             "8MiB",
				"upload_concurrency":     "4",
				"directory_markers":      "true",
			},
		}, "http://127.0.0.1:7890", true)
		if err != nil {
			t.Fatalf("buildRcloneSectionValues S3 failed: %v", err)
		}
		for k, want := range map[string]string{
			"type":                   "s3",
			"provider":               "Minio",
			"endpoint":               "http://127.0.0.1:9000",
			"region":                 "us-east-1",
			"bucket":                 "my-bucket",
			"access_key_id":          "AK1",
			"secret_access_key":      "SK1",
			"session_token":          "ST1",
			"force_path_style":       "true",
			"acl":                    "private",
			"storage_class":          "STANDARD",
			"server_side_encryption": "AES256",
			"chunk_size":             "8MiB",
			"upload_concurrency":     "4",
			"directory_markers":      "true",
			"proxy_url":              "http://127.0.0.1:7890",
			"insecure_skip_verify":   "true",
			"rate_limit_qps":         "12.5",
		} {
			if vals[k] != want {
				t.Fatalf("S3 field %q = %q, want %q", k, vals[k], want)
			}
		}
	})
}

func TestNewHTTPClient(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://env-proxy.local:8888")

	// Empty proxy inherits environment proxy.
	cEmpty, err := NewHTTPClient("", false, 15*time.Second)
	if err != nil {
		t.Fatalf("empty proxy failed: %v", err)
	}
	if cEmpty.Timeout != 15*time.Second {
		t.Fatalf("unexpected timeout: %v", cEmpty.Timeout)
	}
	trEmpty := cEmpty.Transport.(*http.Transport)
	req, _ := http.NewRequest(http.MethodGet, "http://example.com/", nil)
	gotProxy, err := trEmpty.Proxy(req)
	if err != nil || gotProxy == nil || gotProxy.Host != "env-proxy.local:8888" {
		t.Fatalf("expected env proxy for empty proxyURL, got %v (err=%v)", gotProxy, err)
	}

	// "direct" forces nil proxy even when HTTP_PROXY is set.
	cDirect, err := NewHTTPClient("direct", true, 5*time.Second)
	if err != nil {
		t.Fatalf("direct proxy failed: %v", err)
	}
	trDirect := cDirect.Transport.(*http.Transport)
	if trDirect.Proxy != nil {
		t.Fatalf("expected nil Proxy for direct mode")
	}
	if trDirect.TLSClientConfig == nil || !trDirect.TLSClientConfig.InsecureSkipVerify {
		t.Fatalf("expected InsecureSkipVerify=true")
	}

	// Explicit HTTP & HTTPS proxies.
	for _, raw := range []string{"http://127.0.0.1:7890", "https://proxy.example.com:8443"} {
		c, err := NewHTTPClient(raw, false, 10*time.Second)
		if err != nil {
			t.Fatalf("proxy %q failed: %v", raw, err)
		}
		tr := c.Transport.(*http.Transport)
		p, err := tr.Proxy(req)
		if err != nil || p == nil || p.String() != raw {
			t.Fatalf("expected proxy %q, got %v (err=%v)", raw, p, err)
		}
	}

	// Invalid proxies rejected.
	for _, bad := range []string{"ftp://127.0.0.1:21", "http://", "://broken"} {
		if _, err := NewHTTPClient(bad, false, time.Second); err == nil {
			t.Fatalf("expected error for invalid proxy %q", bad)
		}
	}
}

func TestValidateOneDriveFilename(t *testing.T) {
	valid := []string{
		"report.pdf",
		"家庭照片 2026.jpg",
		"archive.tar.gz",
		".gitignore",
		"console.log",
		"COM10.txt",
		"my_file-1 (copy).docx",
	}
	for _, name := range valid {
		if err := ValidateOneDriveFilename(name); err != nil {
			t.Errorf("expected %q to be valid, got error: %v", name, err)
		}
	}

	invalid := []string{
		"",
		".",
		"..",
		" leading.txt",
		"trailing.txt ",
		"trailingdot.",
		`bad"quote.txt`,
		"bad*star.txt",
		"bad:colon.txt",
		"bad<lt.txt",
		"bad>gt.txt",
		"bad?q.txt",
		"bad/slash.txt",
		`bad\backslash.txt`,
		"bad|pipe.txt",
		"ctrl\x00char.txt",
		"CON",
		"con.txt",
		"PRN",
		"AUX.log",
		"nul",
		"COM1",
		"com9.bin",
		"LPT1",
		"lpt0.doc",
	}
	for _, name := range invalid {
		if err := ValidateOneDriveFilename(name); err == nil {
			t.Errorf("expected %q to be rejected", name)
		}
	}
}

func TestIsGoogleVirtualDoc(t *testing.T) {
	tests := []struct {
		mime string
		want bool
	}{
		{"application/vnd.google-apps.document", true},
		{"application/vnd.google-apps.spreadsheet", true},
		{"application/vnd.google-apps.presentation", true},
		{"application/vnd.google-apps.form", true},
		{" APPLICATION/VND.GOOGLE-APPS.DRAWING ", true},
		{"application/vnd.google-apps.folder", false},
		{"application/vnd.google-apps.shortcut", false},
		{"application/pdf", false},
		{"image/png", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := IsGoogleVirtualDoc(tc.mime); got != tc.want {
			t.Errorf("IsGoogleVirtualDoc(%q) = %v, want %v", tc.mime, got, tc.want)
		}
	}
}

func TestDeduplicateGDriveEntries(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC)

	entries := []RemoteEntry{
		{RemoteID: "id-old", ParentID: "p1", Name: "notes.txt", ModTime: t1},
		{RemoteID: "id-newest", ParentID: "p1", Name: "notes.txt", ModTime: t3},
		{RemoteID: "id-mid", ParentID: "p1", Name: "notes.txt", ModTime: t2},
		{RemoteID: "id-other-parent", ParentID: "p2", Name: "notes.txt", ModTime: t1},
		{RemoteID: "id-unique", ParentID: "p1", Name: "photo.jpg", ModTime: t1},
	}

	kept, skipped := DeduplicateGDriveEntries(entries)
	if len(kept) != 3 {
		t.Fatalf("expected 3 kept entries, got %d: %+v", len(kept), kept)
	}
	if len(skipped) != 2 {
		t.Fatalf("expected 2 skipped entries, got %d: %+v", len(skipped), skipped)
	}

	if kept[0].RemoteID != "id-newest" || kept[1].RemoteID != "id-other-parent" || kept[2].RemoteID != "id-unique" {
		t.Fatalf("unexpected kept entries: %+v", kept)
	}
	if skipped[0].RemoteID != "id-old" || skipped[1].RemoteID != "id-mid" {
		t.Fatalf("unexpected skipped entries: %+v", skipped)
	}
}

func TestOneDriveDeviceCodeFlowMock(t *testing.T) {
	pollStep := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/common/oauth2/v2.0/devicecode":
			if got := r.Form.Get("client_id"); got != "my-azure-app" {
				t.Errorf("unexpected client_id: %q", got)
			}
			if got := r.Form.Get("scope"); got != OneDriveDefaultScope {
				t.Errorf("unexpected scope: %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-code-123",
				"user_code":        "ABCD-1234",
				"verification_uri": "https://microsoft.com/devicelogin",
				"expires_in":       900,
				"interval":         5,
				"message":          "Visit link and enter code",
			})
		case "/common/oauth2/v2.0/token":
			if got := r.Form.Get("grant_type"); got != "urn:ietf:params:oauth:grant-type:device_code" {
				t.Errorf("unexpected grant_type: %q", got)
			}
			if got := r.Form.Get("device_code"); got != "dev-code-123" {
				t.Errorf("unexpected device_code: %q", got)
			}
			pollStep++
			switch pollStep {
			case 1:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":             "authorization_pending",
					"error_description": "waiting for user",
				})
			case 2:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":             "slow_down",
					"error_description": "poll slower",
				})
			case 3:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":             "expired_token",
					"error_description": "device code expired",
				})
			case 4:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "od-access-xyz",
					"refresh_token": "od-refresh-abc",
					"token_type":    "Bearer",
					"scope":         OneDriveDefaultScope,
					"expires_in":    3600,
				})
			default:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":             "authorization_declined",
					"error_description": "user declined",
				})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, rt := newMockHostClient(t, srv)
	ctx := context.Background()

	// Test Global endpoint host
	dc, err := StartDeviceCode(ctx, client, OneDriveRegionGlobal, "my-azure-app")
	if err != nil {
		t.Fatalf("StartDeviceCode global failed: %v", err)
	}
	if rt.lastHost != "login.microsoftonline.com" {
		t.Fatalf("expected global host login.microsoftonline.com, got %q", rt.lastHost)
	}
	if dc.UserCode != "ABCD-1234" || dc.DeviceCode != "dev-code-123" || dc.Interval != 5 {
		t.Fatalf("unexpected device code response: %+v", dc)
	}

	// Test CN (21Vianet) endpoint host
	if _, err := StartDeviceCode(ctx, client, OneDriveRegionCN, "my-azure-app"); err != nil {
		t.Fatalf("StartDeviceCode cn failed: %v", err)
	}
	if rt.lastHost != "login.chinacloudapi.cn" {
		t.Fatalf("expected cn host login.chinacloudapi.cn, got %q", rt.lastHost)
	}

	// Step 1: pending
	res, err := PollDeviceToken(ctx, client, OneDriveRegionGlobal, "my-azure-app", dc.DeviceCode)
	if err != nil || res.Status != DevicePollPending {
		t.Fatalf("expected pending, got status=%q err=%v", res.Status, err)
	}
	// Step 2: slow_down
	res, err = PollDeviceToken(ctx, client, OneDriveRegionGlobal, "my-azure-app", dc.DeviceCode)
	if err != nil || res.Status != DevicePollSlowDown {
		t.Fatalf("expected slow_down, got status=%q err=%v", res.Status, err)
	}
	// Step 3: expired
	res, err = PollDeviceToken(ctx, client, OneDriveRegionGlobal, "my-azure-app", dc.DeviceCode)
	if err != nil || res.Status != DevicePollExpired {
		t.Fatalf("expected expired, got status=%q err=%v", res.Status, err)
	}
	// Step 4: authorized
	res, err = PollDeviceToken(ctx, client, OneDriveRegionGlobal, "my-azure-app", dc.DeviceCode)
	if err != nil || res.Status != DevicePollAuthorized || res.Token == nil {
		t.Fatalf("expected authorized token, got res=%+v err=%v", res, err)
	}
	if res.Token.AccessToken != "od-access-xyz" || res.Token.RefreshToken != "od-refresh-abc" || res.Token.Expiry.IsZero() {
		t.Fatalf("unexpected token: %+v", res.Token)
	}
	// Step 5: declined terminates the device session.
	res, err = PollDeviceToken(ctx, client, OneDriveRegionGlobal, "my-azure-app", dc.DeviceCode)
	if err != nil || res.Status != DevicePollDenied {
		t.Fatalf("expected denied, got res=%+v err=%v", res, err)
	}
}

func TestOneDriveAuthCodeWithClientSecretTenantAndDriveDiscovery(t *testing.T) {
	pkce, err := GeneratePKCE()
	if err != nil {
		t.Fatalf("GeneratePKCE failed: %v", err)
	}

	authURL, err := BuildOneDriveAuthURL(OneDriveRegionGlobal, "tenant-corp-1", "od-cid-1", "st-123", pkce, "")
	if err != nil {
		t.Fatalf("BuildOneDriveAuthURL failed: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	if parsed.Host != "login.microsoftonline.com" || parsed.Path != "/tenant-corp-1/oauth2/v2.0/authorize" {
		t.Fatalf("unexpected auth endpoint: %s%s", parsed.Host, parsed.Path)
	}
	q := parsed.Query()
	if q.Get("client_id") != "od-cid-1" ||
		q.Get("redirect_uri") != OneDriveLoopbackRedirectURI ||
		q.Get("code_challenge") != pkce.Challenge ||
		q.Get("code_challenge_method") != "S256" ||
		q.Get("state") != "st-123" ||
		q.Get("scope") != OneDriveDefaultScope {
		t.Fatalf("unexpected authorize query params: %v", q)
	}

	cnURL, err := BuildOneDriveAuthURL(OneDriveRegionCN, "", "od-cid-cn", "st-cn", pkce, "https://nas.example.com/callback")
	if err != nil {
		t.Fatalf("BuildOneDriveAuthURL cn failed: %v", err)
	}
	if !strings.HasPrefix(cnURL, "https://login.chinacloudapi.cn/common/oauth2/v2.0/authorize?") {
		t.Fatalf("unexpected cn authURL: %s", cnURL)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tenant-corp-1/oauth2/v2.0/token":
			if err := r.ParseForm(); err != nil {
				t.Fatalf("parse form: %v", err)
			}
			if r.Form.Get("client_secret") == "secret-id-mistake" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":             "invalid_client",
					"error_description": "AADSTS7000215: Invalid client secret provided. Ensure the secret being sent is the client secret value, not the client secret ID.",
				})
				return
			}
			if r.Form.Get("grant_type") != "authorization_code" ||
				r.Form.Get("client_id") != "od-cid-1" ||
				r.Form.Get("client_secret") != "real-secret-value" ||
				r.Form.Get("code") != "ms-auth-code" ||
				r.Form.Get("code_verifier") != pkce.Verifier ||
				r.Form.Get("redirect_uri") != OneDriveLoopbackRedirectURI {
				t.Errorf("unexpected token exchange form: %v", r.Form)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "od-code-access",
				"refresh_token": "od-code-refresh",
				"token_type":    "Bearer",
				"scope":         OneDriveDefaultScope,
				"expires_in":    3600,
			})
		case "/tenant-corp-1/oauth2/v2.0/devicecode":
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":             "invalid_client",
				"error_description": "AADSTS70002: The provided client is not supported for this feature. The client application must be marked as 'mobile.'",
			})
		case "/v1.0/me/drive":
			if r.Header.Get("Authorization") != "Bearer od-code-access" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":        "drv-personal-999",
				"driveType": "personal",
				"name":      "OneDrive",
				"webUrl":    "https://onedrive.live.com/",
				"owner": map[string]any{
					"user": map[string]any{"displayName": "Test User"},
				},
				"quota": map[string]any{
					"used":  1024,
					"total": 1073741824,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, rt := newMockHostClient(t, srv)
	ctx := context.Background()

	// 1. Exchange authorization code with client_secret + PKCE verifier
	tok, err := ExchangeOneDriveAuthCode(
		ctx, client, OneDriveRegionGlobal, "tenant-corp-1",
		"od-cid-1", "real-secret-value", "ms-auth-code", pkce.Verifier, "",
	)
	if err != nil {
		t.Fatalf("ExchangeOneDriveAuthCode failed: %v", err)
	}
	if rt.lastHost != "login.microsoftonline.com" || rt.lastPath != "/tenant-corp-1/oauth2/v2.0/token" {
		t.Fatalf("unexpected token endpoint: %s%s", rt.lastHost, rt.lastPath)
	}
	if tok.AccessToken != "od-code-access" || tok.RefreshToken != "od-code-refresh" || tok.Expiry.IsZero() {
		t.Fatalf("unexpected token: %+v", tok)
	}

	// 2. Wrong client_secret (AADSTS7000215) surfaces actionable Value vs Secret ID guidance
	_, err = ExchangeOneDriveAuthCode(
		ctx, client, OneDriveRegionGlobal, "tenant-corp-1",
		"od-cid-1", "secret-id-mistake", "ms-auth-code", pkce.Verifier, "",
	)
	if !errors.Is(err, ErrAuthExpired) || !strings.Contains(err.Error(), "值 / Value") {
		t.Fatalf("expected ErrAuthExpired with Value hint for AADSTS7000215, got: %v", err)
	}

	// 3. Device code against confidential app (AADSTS70002 mobile) surfaces actionable guidance
	_, err = StartDeviceCodeWithTenant(ctx, client, OneDriveRegionGlobal, "tenant-corp-1", "od-cid-1")
	if err == nil || !strings.Contains(err.Error(), "允许公共客户端流") || !strings.Contains(err.Error(), "OAuth 授权码") {
		t.Fatalf("expected actionable AADSTS70002 hint, got: %v", err)
	}

	// 4. Discover /me/drive metadata
	info, err := DiscoverOneDriveDrive(ctx, client, OneDriveRegionGlobal, "", tok.AccessToken)
	if err != nil {
		t.Fatalf("DiscoverOneDriveDrive failed: %v", err)
	}
	if rt.lastHost != "graph.microsoft.com" || info.DriveID != "drv-personal-999" || info.DriveType != "personal" || info.OwnerName != "Test User" || info.TotalBytes != 1073741824 {
		t.Fatalf("unexpected drive info: %+v (host=%q)", info, rt.lastHost)
	}

	// 5. Unauthorized /me/drive maps to ErrAuthExpired
	if _, err := DiscoverOneDriveDrive(ctx, client, OneDriveRegionGlobal, "", "expired-token"); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired for 401 /me/drive, got: %v", err)
	}
}

func TestGDrivePKCEAndAuthURLAndCodeParsing(t *testing.T) {
	pkce, err := GeneratePKCE()
	if err != nil {
		t.Fatalf("GeneratePKCE failed: %v", err)
	}
	if len(pkce.Verifier) < 43 || pkce.Method != "S256" {
		t.Fatalf("unexpected PKCE pair: %+v", pkce)
	}
	expectedSum := sha256.Sum256([]byte(pkce.Verifier))
	if want := base64.RawURLEncoding.EncodeToString(expectedSum[:]); pkce.Challenge != want {
		t.Fatalf("PKCE challenge mismatch: got %q want %q", pkce.Challenge, want)
	}

	authURL, err := BuildAuthURL("12345.apps.googleusercontent.com", "state-xyz", pkce, "")
	if err != nil {
		t.Fatalf("BuildAuthURL failed: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	q := parsed.Query()
	if q.Get("redirect_uri") != GDriveLoopbackRedirectURI {
		t.Fatalf("unexpected redirect_uri: %q", q.Get("redirect_uri"))
	}
	if q.Get("code_challenge") != pkce.Challenge || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("missing PKCE query params in %s", authURL)
	}
	if q.Get("access_type") != "offline" || q.Get("prompt") != "consent" || q.Get("state") != "state-xyz" {
		t.Fatalf("missing offline/consent/state params in %s", authURL)
	}

	// Parse full redirected URL with state validation.
	fullRedirect := "http://127.0.0.1:53682/?state=state-xyz&code=4%2F0AfJohX_testcode&scope=https://www.googleapis.com/auth/drive"
	code, state, err := ParseCodeFromInput(fullRedirect, "state-xyz")
	if err != nil || code != "4/0AfJohX_testcode" || state != "state-xyz" {
		t.Fatalf("ParseCodeFromInput full URL failed: code=%q state=%q err=%v", code, state, err)
	}

	// Reject state mismatch on redirected URL.
	if _, _, err := ParseCodeFromInput(fullRedirect, "wrong-state"); err == nil {
		t.Fatalf("expected state mismatch error")
	}

	// Reject OAuth error redirect.
	if _, _, err := ParseCodeFromInput("http://127.0.0.1:53682/?error=access_denied", ""); err == nil {
		t.Fatalf("expected error for access_denied redirect")
	}

	// Parse raw authorization code directly.
	rawCode, rawState, err := ParseCodeFromInput("  4/0AfRawCodeOnly  ", "state-xyz")
	if err != nil || rawCode != "4/0AfRawCodeOnly" || rawState != "" {
		t.Fatalf("ParseCodeFromInput raw code failed: code=%q state=%q err=%v", rawCode, rawState, err)
	}
}

func TestGDriveExchangeAuthCodeAndRcloneImport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("code") == "bad-code" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":             "invalid_grant",
				"error_description": "Malformed auth code",
			})
			return
		}
		if r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "csec" ||
			r.Form.Get("code_verifier") != "verifier-1" || r.Form.Get("redirect_uri") != GDriveLoopbackRedirectURI {
			t.Errorf("unexpected token exchange form: %v", r.Form)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.access",
			"refresh_token": "1//0refresh",
			"token_type":    "Bearer",
			"expires_in":    3599,
			"scope":         GDriveDefaultScope,
		})
	}))
	defer srv.Close()

	client, rt := newMockHostClient(t, srv)
	tok, err := ExchangeAuthCode(context.Background(), client, "cid", "csec", "good-code", "verifier-1", "")
	if err != nil {
		t.Fatalf("ExchangeAuthCode failed: %v", err)
	}
	if rt.lastHost != "oauth2.googleapis.com" || rt.lastPath != "/token" {
		t.Fatalf("unexpected google token endpoint: %s%s", rt.lastHost, rt.lastPath)
	}
	if tok.AccessToken != "ya29.access" || tok.RefreshToken != "1//0refresh" || tok.Expiry.IsZero() {
		t.Fatalf("unexpected exchanged token: %+v", tok)
	}

	if _, err := ExchangeAuthCode(context.Background(), client, "cid", "csec", "bad-code", "verifier-1", ""); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired for invalid_grant, got %v", err)
	}

	// Import rclone authorize "drive" wrapped terminal output.
	rcloneSnippet := `
Paste the following into your remote machine --->
{"access_token":"ya29.rclone","token_type":"Bearer","refresh_token":"1//0rclone","expiry":"2026-12-01T00:00:00.123456Z"}
<---End paste
`
	imported, err := ParseRcloneTokenJSON(rcloneSnippet)
	if err != nil {
		t.Fatalf("ParseRcloneTokenJSON failed: %v", err)
	}
	if imported.AccessToken != "ya29.rclone" || imported.RefreshToken != "1//0rclone" || imported.Expiry.Year() != 2026 {
		t.Fatalf("unexpected imported rclone token: %+v", imported)
	}

	if _, err := ParseRcloneTokenJSON(`{"token_type":"Bearer"}`); err == nil {
		t.Fatalf("expected error when both access_token and refresh_token are empty")
	}
	if _, err := ParseRcloneTokenJSON("not json"); err == nil {
		t.Fatalf("expected error for non-JSON input")
	}
	if !strings.Contains(imported.TokenType, "Bearer") {
		t.Fatalf("unexpected token type: %q", imported.TokenType)
	}
}
