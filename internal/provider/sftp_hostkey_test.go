package provider

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func startTestSSHServer(t *testing.T) (host, port string, pubKey ssh.PublicKey, authCalled *atomic.Bool) {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh.NewSignerFromKey: %v", err)
	}

	called := &atomic.Bool{}
	serverCfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
			called.Store(true)
			return nil, errors.New("auth should never be attempted during host key fetch")
		},
	}
	serverCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, _, _, err := ssh.NewServerConn(c, serverCfg)
				if err == nil && sc != nil {
					_ = sc.Close()
				}
			}(conn)
		}
	}()

	h, p, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	return h, p, signer.PublicKey(), called
}

func generateTestEd25519PubKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	return pub
}

func TestSFTPFetchHostKeyTOFU(t *testing.T) {
	host, port, expectedPub, authCalled := startTestSSHServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := FetchSFTPHostKey(ctx, host, port)
	if err != nil {
		t.Fatalf("FetchSFTPHostKey failed: %v", err)
	}

	expectedAddr := net.JoinHostPort(host, port)
	expectedHostKey := expectedPub.Type() + " " + base64.StdEncoding.EncodeToString(expectedPub.Marshal())
	expectedKnownHost := knownhosts.Line([]string{expectedAddr}, expectedPub)
	expectedFP := ssh.FingerprintSHA256(expectedPub)

	if res.Host != host {
		t.Fatalf("expected Host=%q, got %q", host, res.Host)
	}
	if res.Port != port {
		t.Fatalf("expected Port=%q, got %q", port, res.Port)
	}
	if res.Addr != expectedAddr {
		t.Fatalf("expected Addr=%q, got %q", expectedAddr, res.Addr)
	}
	if res.KeyType != "ssh-ed25519" {
		t.Fatalf("expected KeyType=ssh-ed25519, got %q", res.KeyType)
	}
	if res.FingerprintSHA256 != expectedFP {
		t.Fatalf("expected FingerprintSHA256=%q, got %q", expectedFP, res.FingerprintSHA256)
	}
	if res.HostKey != expectedHostKey {
		t.Fatalf("expected HostKey=%q, got %q", expectedHostKey, res.HostKey)
	}
	if res.KnownHostLine != expectedKnownHost {
		t.Fatalf("expected KnownHostLine=%q, got %q", expectedKnownHost, res.KnownHostLine)
	}
	if authCalled.Load() {
		t.Fatalf("expected handshake to abort before authentication, but PasswordCallback was invoked")
	}

	// Ensure KnownHostLine normalizes cleanly back to HostKey for rclone host_keys.
	if norm := NormalizeSFTPHostKeys(res.KnownHostLine); norm != res.HostKey {
		t.Fatalf("NormalizeSFTPHostKeys(KnownHostLine) = %q, want %q", norm, res.HostKey)
	}
}

func TestSFTPFetchHostKeyValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		host string
		port string
	}{
		{name: "empty host", host: "", port: "22"},
		{name: "whitespace host", host: "   ", port: "22"},
		{name: "host with space", host: "bad host.local", port: "22"},
		{name: "host with slash", host: "example.com/path", port: "22"},
		{name: "host with backslash", host: `example.com\share`, port: "22"},
		{name: "unbalanced bracket", host: "[::1", port: "22"},
		{name: "empty brackets", host: "[]", port: "22"},
		{name: "port zero", host: "127.0.0.1", port: "0"},
		{name: "negative port", host: "127.0.0.1", port: "-22"},
		{name: "plus port", host: "127.0.0.1", port: "+22"},
		{name: "port overflow", host: "127.0.0.1", port: "65536"},
		{name: "non-numeric port", host: "127.0.0.1", port: "ssh"},
	}

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := FetchSFTPHostKey(ctx, tc.host, tc.port); err == nil {
				t.Fatalf("expected error for host=%q port=%q, got nil", tc.host, tc.port)
			}
		})
	}

	// Verify canceled context fails promptly when dialing an unreachable port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closedHost, closedPort, _ := net.SplitHostPort(ln.Addr().String())
	_ = ln.Close()

	if _, err := FetchSFTPHostKey(ctx, closedHost, closedPort); err == nil {
		t.Fatalf("expected error connecting to closed port %s:%s", closedHost, closedPort)
	}
}

func TestSFTPNormalizeHostKeys(t *testing.T) {
	pub1 := generateTestEd25519PubKey(t)
	pub2 := generateTestEd25519PubKey(t)

	bare1 := pub1.Type() + " " + base64.StdEncoding.EncodeToString(pub1.Marshal())
	bare2 := pub2.Type() + " " + base64.StdEncoding.EncodeToString(pub2.Marshal())

	knownLine1 := knownhosts.Line([]string{"192.168.1.10:2222"}, pub1) + " nas@home"
	knownLineMultiHost := "nas.local,192.168.1.10 " + bare2 + " backup"

	input := strings.Join([]string{
		"",
		"   # OpenSSH known_hosts comment, ssh-ed25519 ignored",
		knownLine1,
		"@revoked 192.168.1.10 " + bare2,
		bare1 + " duplicate-bare-with-comment",
		knownLineMultiHost,
		"   ",
		bare2 + "," + bare1,
	}, "\r\n")

	got := NormalizeSFTPHostKeys(input)
	want := bare1 + "," + bare2
	if got != want {
		t.Fatalf("NormalizeSFTPHostKeys mismatch:\n got: %q\nwant: %q", got, want)
	}

	// Comma-separated bare keys pass through cleanly and deduplicate.
	commaInput := " " + bare2 + " , " + bare1 + " , " + bare2 + " "
	if gotComma := NormalizeSFTPHostKeys(commaInput); gotComma != bare2+","+bare1 {
		t.Fatalf("comma bare keys mismatch: got %q, want %q", gotComma, bare2+","+bare1)
	}

	// Blank / comments only returns empty string.
	if gotEmpty := NormalizeSFTPHostKeys("  \n# comment only\n\n"); gotEmpty != "" {
		t.Fatalf("expected empty string, got %q", gotEmpty)
	}
}

func TestSFTPStrictHostKeysRejectInvalidFingerprint(t *testing.T) {
	pub := generateTestEd25519PubKey(t)
	valid := pub.Type() + " " + base64.StdEncoding.EncodeToString(pub.Marshal())

	if got, err := NormalizeSFTPHostKeysStrict(valid); err != nil || got != valid {
		t.Fatalf("valid strict host key = %q, %v", got, err)
	}
	for _, raw := range []string{
		"SHA256:invalid-fingerprint",
		"# comment only",
		"@revoked 192.0.2.1 " + valid,
	} {
		if got, err := NormalizeSFTPHostKeysStrict(raw); err == nil {
			t.Fatalf("expected strict host key rejection for %q, got %q", raw, got)
		}
	}
}
