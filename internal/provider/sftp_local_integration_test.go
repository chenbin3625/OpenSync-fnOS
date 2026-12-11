package provider_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type localSFTPTestServer struct {
	rootDir string
	host    string
	port    string
	hostKey ssh.PublicKey
}

func startLocalSFTPTestServer(t *testing.T, wantUser, wantPass string, clientPub ssh.PublicKey) *localSFTPTestServer {
	t.Helper()
	rootDir := t.TempDir()

	_, serverPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}
	serverSigner, err := ssh.NewSignerFromKey(serverPriv)
	if err != nil {
		t.Fatalf("server signer: %v", err)
	}
	sshConfig := &ssh.ServerConfig{
		PasswordCallback: func(meta ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			if meta.User() == wantUser && string(password) == wantPass {
				return nil, nil
			}
			return nil, fmt.Errorf("bad password")
		},
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == wantUser && clientPub != nil && bytes.Equal(key.Marshal(), clientPub.Marshal()) {
				return nil, nil
			}
			return nil, fmt.Errorf("bad public key")
		},
	}
	sshConfig.AddHostKey(serverSigner)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveLocalSFTPConn(conn, sshConfig, rootDir)
		}
	}()

	host, port, _ := net.SplitHostPort(listener.Addr().String())
	return &localSFTPTestServer{
		rootDir: rootDir,
		host:    host,
		port:    port,
		hostKey: serverSigner.PublicKey(),
	}
}

func serveLocalSFTPConn(conn net.Conn, sshConfig *ssh.ServerConfig, rootDir string) {
	defer conn.Close()
	serverConn, channels, requests, err := ssh.NewServerConn(conn, sshConfig)
	if err != nil {
		return
	}
	defer serverConn.Close()
	go ssh.DiscardRequests(requests)

	for newChannel := range channels {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "unknown channel type")
			continue
		}
		channel, channelRequests, err := newChannel.Accept()
		if err != nil {
			continue
		}
		go func() {
			for req := range channelRequests {
				if req.Type != "subsystem" || len(req.Payload) < 4 || string(req.Payload[4:]) != "sftp" {
					_ = req.Reply(false, nil)
					continue
				}
				_ = req.Reply(true, nil)
				server, err := sftp.NewServer(channel, sftp.WithServerWorkingDirectory(rootDir))
				if err == nil {
					_ = server.Serve()
					_ = server.Close()
				}
				return
			}
		}()
	}
}

type localConnectProxy struct {
	url  string
	hits atomic.Int32
}

func startLocalConnectProxy(t *testing.T) *localConnectProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	proxy := &localConnectProxy{url: "http://" + listener.Addr().String()}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go proxy.serve(conn)
		}
	}()
	return proxy
}

func (p *localConnectProxy) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	if req.Method != http.MethodConnect {
		_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
		return
	}
	target := req.Host
	if !strings.Contains(target, ":") {
		target += ":443"
	}
	upstream, err := net.DialTimeout("tcp", target, 3*time.Second)
	if err != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer upstream.Close()
	p.hits.Add(1)
	_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	go func() {
		_, _ = io.Copy(upstream, reader)
		_ = upstream.(*net.TCPConn).CloseWrite()
	}()
	_, _ = io.Copy(conn, upstream)
}

func TestSFTPLocalHostKeyProxyAndExplicitPinModes(t *testing.T) {
	server := startLocalSFTPTestServer(t, "alice", "secret-pw", nil)
	proxy := startLocalConnectProxy(t)
	ctx := context.Background()

	directResult, err := provider.FetchSFTPHostKey(ctx, server.host, server.port)
	if err != nil {
		t.Fatalf("fetch direct host key: %v", err)
	}
	if directResult.FingerprintSHA256 != ssh.FingerprintSHA256(server.hostKey) {
		t.Fatalf("unexpected host key fingerprint: %s", directResult.FingerprintSHA256)
	}

	beforeProxyHits := proxy.hits.Load()
	proxyResult, err := provider.FetchSFTPHostKeyWithProxy(ctx, server.host, server.port, proxy.url)
	if err != nil {
		t.Fatalf("fetch host key through proxy: %v", err)
	}
	if proxy.hits.Load() <= beforeProxyHits {
		t.Fatalf("host key fetch did not use the configured proxy")
	}
	if proxyResult.HostKey != directResult.HostKey || proxyResult.FingerprintSHA256 != directResult.FingerprintSHA256 {
		t.Fatalf("proxied host key differs: direct=%+v proxy=%+v", directResult, proxyResult)
	}

	knownHostLine := knownhosts.Line([]string{net.JoinHostPort(server.host, server.port)}, server.hostKey)
	for _, dir := range []string{"no_pin_root", "proxy_root"} {
		if err := os.MkdirAll(filepath.Join(server.rootDir, dir), 0o755); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}
	baseConfig := map[string]string{
		"host":      server.host,
		"port":      server.port,
		"user":      "alice",
		"pass":      "secret-pw",
		"auth_mode": "password",
	}

	t.Run("invalid fingerprint is rejected", func(t *testing.T) {
		storage := provider.NewSQLiteConfigStorage()
		factory := provider.NewFactory(storage, nil, nil)
		config := cloneStringMap(baseConfig)
		config["host_keys"] = "SHA256:not-a-public-key"
		_, err := factory.Open(ctx, provider.RemoteSpec{
			ID:       "sftp-invalid-pin",
			Driver:   provider.DriverSFTP,
			ProxyURL: "direct",
			Config:   config,
		})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "host_keys") {
			t.Fatalf("expected invalid host_keys rejection, got %v", err)
		}
	})

	t.Run("explicit no pin is preserved", func(t *testing.T) {
		storage := provider.NewSQLiteConfigStorage()
		factory := provider.NewFactory(storage, nil, nil)
		backend, err := factory.Open(ctx, provider.RemoteSpec{
			ID:         "sftp-no-pin",
			Driver:     provider.DriverSFTP,
			ProxyURL:   "direct",
			RemoteRoot: "no_pin_root",
			Config:     cloneStringMap(baseConfig),
		})
		if err != nil {
			t.Fatalf("open explicit no-pin SFTP: %v", err)
		}
		defer backend.Close()
		if _, err := backend.List(ctx, ""); err != nil {
			t.Fatalf("list explicit no-pin SFTP: %v", err)
		}
		if got := findSFTPStorageSection(storage, server.host); got["known_hosts_file"] != "none" {
			t.Fatalf("expected explicit known_hosts_file=none, got %+v", got)
		}
	})

	t.Run("proxied runtime uses proxy", func(t *testing.T) {
		storage := provider.NewSQLiteConfigStorage()
		factory := provider.NewFactory(storage, nil, nil)
		config := cloneStringMap(baseConfig)
		config["host_keys"] = knownHostLine
		before := proxy.hits.Load()
		backend, err := factory.Open(ctx, provider.RemoteSpec{
			ID:         "sftp-proxied",
			Driver:     provider.DriverSFTP,
			ProxyURL:   proxy.url,
			RemoteRoot: "proxy_root",
			Config:     config,
		})
		if err != nil {
			t.Fatalf("open proxied SFTP: %v", err)
		}
		defer backend.Close()
		if _, err := backend.List(ctx, ""); err != nil {
			t.Fatalf("list proxied SFTP: %v", err)
		}
		if proxy.hits.Load() <= before {
			t.Fatalf("runtime SFTP traffic did not use the configured proxy")
		}
	})
}

func TestSFTPLocalPasswordKeyCryptQPSAndRangeRead(t *testing.T) {
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	clientPub, err := ssh.NewPublicKey(clientPriv.Public())
	if err != nil {
		t.Fatalf("client public key: %v", err)
	}
	pemBlock, err := ssh.MarshalPrivateKeyWithPassphrase(clientPriv, "", []byte("key-pass-1"))
	if err != nil {
		t.Fatalf("marshal encrypted client key: %v", err)
	}
	clientPEM := string(pem.EncodeToMemory(pemBlock))

	server := startLocalSFTPTestServer(t, "alice", "secret-pw", clientPub)
	knownHostLine := knownhosts.Line([]string{net.JoinHostPort(server.host, server.port)}, server.hostKey)
	if err := os.MkdirAll(filepath.Join(server.rootDir, "key_root"), 0o755); err != nil {
		t.Fatalf("create key_root: %v", err)
	}
	ctx := context.Background()
	modTime := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	baseConfig := map[string]string{
		"host":      server.host,
		"port":      server.port,
		"user":      "alice",
		"host_keys": knownHostLine,
	}

	t.Run("password auth normal read write and range read", func(t *testing.T) {
		storage := provider.NewSQLiteConfigStorage()
		factory := provider.NewFactory(storage, nil, nil)
		config := cloneStringMap(baseConfig)
		config["pass"] = "secret-pw"
		config["auth_mode"] = "password"
		backend, err := factory.Open(ctx, provider.RemoteSpec{
			ID:           "sftp-password",
			Driver:       provider.DriverSFTP,
			ProxyURL:     "direct",
			RemoteRoot:   "sync_root",
			RateLimitQPS: 4,
			Config:       config,
		})
		if err != nil {
			t.Fatalf("open password SFTP: %v", err)
		}
		defer backend.Close()
		if pacer := factory.PacerFor("sftp-password"); pacer == nil || pacer.BaseQPS() != 4 {
			t.Fatalf("expected operation-level pacer base QPS=4, got %v", pacer)
		}

		if _, err := backend.Mkdir(ctx, "sub"); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if _, err := backend.Put(ctx, "sub/a.txt", strings.NewReader("0123456789abcdef"), 16, modTime); err != nil {
			t.Fatalf("put: %v", err)
		}
		diskBytes, err := os.ReadFile(filepath.Join(server.rootDir, "sync_root", "sub", "a.txt"))
		if err != nil || string(diskBytes) != "0123456789abcdef" {
			t.Fatalf("disk content mismatch: %q err=%v", diskBytes, err)
		}
		entry, err := backend.Stat(ctx, "sub/a.txt")
		if err != nil || entry.Size != 16 || entry.IsDir {
			t.Fatalf("stat mismatch: %+v err=%v", entry, err)
		}
		reader, err := backend.Open(ctx, "sub/a.txt", 6)
		if err != nil {
			t.Fatalf("range open: %v", err)
		}
		rangeBytes, _ := io.ReadAll(reader)
		_ = reader.Close()
		if string(rangeBytes) != "6789abcdef" {
			t.Fatalf("range read mismatch: %q", rangeBytes)
		}
		entries, err := backend.List(ctx, "sub")
		if err != nil || len(entries) != 1 || entries[0].Name != "a.txt" {
			t.Fatalf("list mismatch: %+v err=%v", entries, err)
		}
		if err := backend.Move(ctx, "sub/a.txt", "sub/b.txt"); err != nil {
			t.Fatalf("move: %v", err)
		}
		if err := backend.Delete(ctx, "sub/b.txt"); err != nil {
			t.Fatalf("delete file: %v", err)
		}
		if err := backend.Delete(ctx, "sub"); err != nil {
			t.Fatalf("delete dir: %v", err)
		}
	})

	t.Run("encrypted key auth and crypt read write scope", func(t *testing.T) {
		storage := provider.NewSQLiteConfigStorage()
		factory := provider.NewFactory(storage, nil, nil)
		keyConfig := cloneStringMap(baseConfig)
		keyConfig["key_pem"] = clientPEM
		keyConfig["key_file_pass"] = "key-pass-1"
		keyConfig["auth_mode"] = "key"
		keyBackend, err := factory.Open(ctx, provider.RemoteSpec{
			ID:         "sftp-key",
			Driver:     provider.DriverSFTP,
			ProxyURL:   "direct",
			RemoteRoot: "key_root",
			Config:     keyConfig,
		})
		if err != nil {
			t.Fatalf("open key SFTP: %v", err)
		}
		if err := keyBackend.TestConnection(ctx); err != nil {
			_ = keyBackend.Close()
			t.Fatalf("test key SFTP: %v", err)
		}
		_ = keyBackend.Close()

		cryptConfig := cloneStringMap(baseConfig)
		cryptConfig["pass"] = "secret-pw"
		cryptConfig["auth_mode"] = "password"
		cryptBackend, err := factory.Open(ctx, provider.RemoteSpec{
			ID:           "sftp-crypt",
			Driver:       provider.DriverSFTP,
			ProxyURL:     "direct",
			RemoteRoot:   "crypt_root",
			CryptEnabled: true,
			CryptConfig: map[string]string{
				"filename_encryption":       "standard",
				"directory_name_encryption": "true",
				"password":                  "super-secret-crypt-pass",
			},
			Config: cryptConfig,
		})
		if err != nil {
			t.Fatalf("open crypt SFTP: %v", err)
		}
		defer cryptBackend.Close()
		if caps := cryptBackend.Capabilities(); caps.PreferredHash != provider.HashNone || caps.SupportsDelta {
			t.Fatalf("unexpected crypt capabilities: %+v", caps)
		}
		if _, err := cryptBackend.Mkdir(ctx, "encdir"); err != nil {
			t.Fatalf("crypt mkdir: %v", err)
		}
		if _, err := cryptBackend.Put(ctx, "encdir/secret.txt", strings.NewReader("plaintext-payload"), 17, modTime); err != nil {
			t.Fatalf("crypt put: %v", err)
		}
		if _, err := os.Stat(filepath.Join(server.rootDir, "crypt_root", "encdir", "secret.txt")); !os.IsNotExist(err) {
			t.Fatalf("expected encrypted filename on disk, err=%v", err)
		}
		assertNoPlaintextOnDisk(t, filepath.Join(server.rootDir, "crypt_root"), "plaintext-payload")

		reader, err := cryptBackend.Open(ctx, "encdir/secret.txt", 5)
		if err != nil {
			t.Fatalf("crypt range open: %v", err)
		}
		rangeBytes, _ := io.ReadAll(reader)
		_ = reader.Close()
		if string(rangeBytes) != "text-payload" {
			t.Fatalf("crypt range read mismatch: %q", rangeBytes)
		}
		if err := cryptBackend.Delete(ctx, "encdir/secret.txt"); err != nil {
			t.Fatalf("crypt delete file: %v", err)
		}
		if err := cryptBackend.Delete(ctx, "encdir"); err != nil {
			t.Fatalf("crypt delete dir: %v", err)
		}
	})
}

func cloneStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func findSFTPStorageSection(storage *provider.SQLiteConfigStorage, host string) map[string]string {
	for _, name := range storage.GetSectionList() {
		section, ok := storage.GetSection(name)
		if ok && section["type"] == "sftp" && strings.TrimSpace(section["host"]) == host {
			return section
		}
	}
	return nil
}

func assertNoPlaintextOnDisk(t *testing.T, root, plaintext string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr == nil && bytes.Contains(raw, []byte(plaintext)) {
			t.Fatalf("plaintext found in encrypted file %s", path)
		}
		return nil
	})
}
