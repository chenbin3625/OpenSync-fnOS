package provider

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	rcloneProxy "github.com/rclone/rclone/lib/proxy"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const sftpHostKeyDialTimeout = 8 * time.Second

// SFTPHostKeyResult holds a captured SSH server host key for TOFU verification.
type SFTPHostKeyResult struct {
	Host              string `json:"host"`
	Port              string `json:"port"`
	Addr              string `json:"addr"`
	KnownHostLine     string `json:"known_host_line"`
	HostKey           string `json:"host_key"`
	KeyType           string `json:"key_type"`
	FingerprintSHA256 string `json:"fingerprint_sha256"`
}

// FetchSFTPHostKey connects to host:port and captures the remote SSH server's public host key
// during the initial key exchange before any credentials are sent.
func FetchSFTPHostKey(ctx context.Context, host, port string) (SFTPHostKeyResult, error) {
	return FetchSFTPHostKeyWithProxy(ctx, host, port, "")
}

// FetchSFTPHostKeyWithProxy is FetchSFTPHostKey with an optional connection
// proxy. It uses the same proxy semantics as the SFTP runtime path so the
// TOFU fingerprint can be captured for hosts that are only reachable through
// an HTTP CONNECT or SOCKS5 proxy.
func FetchSFTPHostKeyWithProxy(ctx context.Context, host, port, proxyURL string) (SFTPHostKeyResult, error) {
	cleanHost, cleanPort, err := normalizeSFTPHostPort(host, port)
	if err != nil {
		return SFTPHostKeyResult{}, err
	}
	addr := net.JoinHostPort(cleanHost, cleanPort)

	if ctx == nil {
		ctx = context.Background()
	}
	dialCtx, cancel := context.WithTimeout(ctx, sftpHostKeyDialTimeout)
	defer cancel()

	dialer := &net.Dialer{Timeout: sftpHostKeyDialTimeout}
	proxySetting, err := parseProxySetting(proxyURL)
	if err != nil {
		return SFTPHostKeyResult{}, err
	}
	var conn net.Conn
	if proxySetting == nil {
		conn, err = dialer.DialContext(dialCtx, "tcp", addr)
	} else {
		conn, err = dialSFTPThroughProxy(dialer, proxySetting, addr)
	}
	if err != nil {
		return SFTPHostKeyResult{}, fmt.Errorf("dial SFTP host %s: %w", addr, err)
	}
	defer conn.Close()
	if dl, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(dialCtx, func() { _ = conn.Close() })
	defer stop()

	var capturedKey ssh.PublicKey
	errHostKeyCaptured := errors.New("host key captured")
	clientConn, _, _, sshErr := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User:    "opensync",
		Timeout: sftpHostKeyDialTimeout,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			capturedKey = key
			return errHostKeyCaptured
		},
	})
	if clientConn != nil {
		_ = clientConn.Close()
	}
	if capturedKey == nil {
		if sshErr != nil {
			return SFTPHostKeyResult{}, fmt.Errorf("capture SFTP host key from %s: %w", addr, sshErr)
		}
		return SFTPHostKeyResult{}, fmt.Errorf("no SFTP host key presented by %s", addr)
	}

	keyType := capturedKey.Type()
	hostKey := keyType + " " + base64.StdEncoding.EncodeToString(capturedKey.Marshal())
	return SFTPHostKeyResult{
		Host:              cleanHost,
		Port:              cleanPort,
		Addr:              addr,
		KnownHostLine:     knownhosts.Line([]string{addr}, capturedKey),
		HostKey:           hostKey,
		KeyType:           keyType,
		FingerprintSHA256: ssh.FingerprintSHA256(capturedKey),
	}, nil
}

func dialSFTPThroughProxy(dialer *net.Dialer, proxyURL *url.URL, addr string) (net.Conn, error) {
	switch strings.ToLower(proxyURL.Scheme) {
	case "http", "https":
		return rcloneProxy.HTTPConnectDial("tcp", addr, proxyURL, dialer)
	case "socks5", "socks5h":
		socksProxy := proxyURL.Host
		if proxyURL.User != nil {
			credentials := proxyURL.User.Username()
			if password, ok := proxyURL.User.Password(); ok {
				credentials += ":" + password
			}
			socksProxy = credentials + "@" + socksProxy
		}
		return rcloneProxy.SOCKS5Dial("tcp", addr, socksProxy, dialer)
	default:
		return nil, fmt.Errorf("unsupported SFTP proxy scheme %q", proxyURL.Scheme)
	}
}

// ValidateSFTPConfig validates the fields shared by the create, update, test,
// and runtime paths. Empty host_keys is valid and keeps the caller's explicit
// unpinned or pin_host_key mode intact.
func ValidateSFTPConfig(config map[string]string) error {
	if config == nil {
		return errors.New("SFTP configuration is missing")
	}
	if _, _, err := normalizeSFTPHostPort(config["host"], config["port"]); err != nil {
		return err
	}
	if strings.TrimSpace(config["user"]) == "" {
		return errors.New("SFTP user is required")
	}

	combinedHostKeys := strings.TrimSpace(strings.Join([]string{
		config["host_keys"],
		config["known_hosts"],
	}, "\n"))
	if combinedHostKeys != "" {
		if _, err := NormalizeSFTPHostKeysStrict(combinedHostKeys); err != nil {
			return err
		}
	}
	return validateSFTPAuth(config)
}

// NormalizeSFTPAuthMode canonicalizes the SFTP authentication mode.
func NormalizeSFTPAuthMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case "password":
		return "password", nil
	case "key":
		return "key", nil
	case "both":
		return "both", nil
	default:
		return "", fmt.Errorf("invalid SFTP auth_mode %q: must be password, key, or both", raw)
	}
}

func validateSFTPAuth(config map[string]string) error {
	mode, err := NormalizeSFTPAuthMode(config["auth_mode"])
	if err != nil {
		return err
	}
	hasPassword := strings.TrimSpace(config["pass"]) != ""
	hasKey := strings.TrimSpace(config["key_pem"]) != "" || strings.TrimSpace(config["key_file"]) != ""
	switch mode {
	case "":
		return nil
	case "password":
		if !hasPassword {
			return errors.New("SFTP auth_mode=password requires a password")
		}
	case "key":
		if !hasKey {
			return errors.New("SFTP auth_mode=key requires key_pem or key_file")
		}
	case "both":
		if !hasPassword || !hasKey {
			return errors.New("SFTP auth_mode=both requires both a password and a key")
		}
	}
	return nil
}

// NormalizeSFTPConfig applies the canonical values used by the API storage
// representation after validating the shared SFTP fields.
func NormalizeSFTPConfig(config map[string]string) error {
	if err := ValidateSFTPConfig(config); err != nil {
		return err
	}
	host, port, _ := normalizeSFTPHostPort(config["host"], config["port"])
	config["host"] = host
	config["port"] = port
	config["user"] = strings.TrimSpace(config["user"])
	if mode, ok := config["auth_mode"]; ok {
		normalized, err := NormalizeSFTPAuthMode(mode)
		if err != nil {
			return err
		}
		if normalized == "" {
			delete(config, "auth_mode")
		} else {
			config["auth_mode"] = normalized
			switch normalized {
			case "password":
				delete(config, "key_pem")
				delete(config, "key_file")
				delete(config, "key_file_pass")
				delete(config, "pubkey")
				delete(config, "pubkey_file")
			case "key":
				delete(config, "pass")
			}
		}
	}
	return nil
}

func normalizeSFTPHostPort(host, port string) (string, string, error) {
	rawHost := strings.TrimSpace(host)
	if rawHost == "" || strings.ContainsAny(rawHost, "/\\ \t\r\n") {
		return "", "", errors.New("invalid SFTP host")
	}
	if strings.HasPrefix(rawHost, "[") != strings.HasSuffix(rawHost, "]") {
		return "", "", errors.New("invalid SFTP host brackets")
	}
	cleanHost := strings.TrimSpace(strings.Trim(rawHost, "[]"))
	if cleanHost == "" || strings.ContainsAny(cleanHost, "/\\ \t\r\n[]") {
		return "", "", errors.New("invalid SFTP host")
	}

	rawPort := strings.TrimSpace(port)
	if rawPort == "" {
		rawPort = "22"
	}
	portNum, err := strconv.ParseUint(rawPort, 10, 16)
	if err != nil || portNum == 0 {
		return "", "", fmt.Errorf("invalid SFTP port %q: must be 1..65535", port)
	}
	return cleanHost, strconv.FormatUint(portNum, 10), nil
}

// NormalizeSFTPHostPort validates and canonicalizes the host and port shared by
// the SFTP create, update, host-key fetch, test, and runtime paths.
func NormalizeSFTPHostPort(host, port string) (string, string, error) {
	return normalizeSFTPHostPort(host, port)
}

// NormalizeSFTPHostKeys parses newline- or comma-separated SSH host keys, accepting both
// full OpenSSH known_hosts lines ("host algo base64 [comment]") and bare "algo base64"
// entries. Blank lines and "#" comments are skipped, entries are deduplicated, and the
// result is formatted as a comma-separated "algo base64" string compatible with rclone's
// sftp host_keys option.
func NormalizeSFTPHostKeys(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	seen := make(map[string]struct{})
	out := make([]string, 0)

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "@revoked ") || strings.HasPrefix(lower, "@revoked\t") ||
			strings.HasPrefix(lower, "@cert-authority ") || strings.HasPrefix(lower, "@cert-authority\t") {
			continue
		}

		for _, part := range strings.Split(line, ",") {
			normalized, ok := extractSFTPHostKeyEntry(part)
			if !ok {
				continue
			}
			if _, dup := seen[normalized]; dup {
				continue
			}
			seen[normalized] = struct{}{}
			out = append(out, normalized)
		}
	}

	return strings.Join(out, ",")
}

// NormalizeSFTPHostKeysStrict normalizes host keys and rejects every non-empty
// entry that cannot be parsed as a real SSH public key. This prevents a bad
// fingerprint or malformed known_hosts value from silently selecting the
// unpinned path.
func NormalizeSFTPHostKeysStrict(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}

	seen := make(map[string]struct{})
	out := make([]string, 0)
	for lineNo, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "@revoked ") || strings.HasPrefix(lower, "@revoked\t") ||
			strings.HasPrefix(lower, "@cert-authority ") || strings.HasPrefix(lower, "@cert-authority\t") {
			return "", fmt.Errorf("invalid SFTP host_keys entry on line %d: marker entries are not supported", lineNo+1)
		}

		entries := make([]string, 0, 1)
		fields := strings.Fields(line)
		if len(fields) >= 2 && isSSHKeyAlgorithm(fields[0]) {
			// Bare "algo base64" entry. rclone's host_keys option uses commas
			// between entries, so split here while leaving known_hosts lines
			// alone because their host field may also contain commas.
			for _, part := range strings.Split(line, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					return "", fmt.Errorf("invalid SFTP host_keys entry on line %d: empty comma-separated entry", lineNo+1)
				}
				normalized, ok := extractStrictSFTPHostKeyEntry(part)
				if !ok {
					return "", fmt.Errorf("invalid SFTP host_keys entry on line %d: %q", lineNo+1, part)
				}
				entries = append(entries, normalized)
			}
		} else if normalized, ok := extractStrictSFTPHostKeyEntry(line); ok {
			entries = append(entries, normalized)
		} else {
			return "", fmt.Errorf("invalid SFTP host_keys entry on line %d: %q", lineNo+1, line)
		}

		for _, normalized := range entries {
			if _, dup := seen[normalized]; dup {
				continue
			}
			seen[normalized] = struct{}{}
			out = append(out, normalized)
		}
	}

	if len(out) == 0 {
		return "", errors.New("invalid SFTP host_keys: no usable SSH public key entries")
	}
	return strings.Join(out, ","), nil
}

func extractStrictSFTPHostKeyEntry(raw string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) < 2 {
		return "", false
	}
	if normalized, ok := parseSSHPublicKeyPair(fields[0], fields[1]); ok {
		return normalized, true
	}
	if len(fields) >= 3 {
		if normalized, ok := parseSSHPublicKeyPair(fields[1], fields[2]); ok {
			return normalized, true
		}
	}
	return "", false
}

func extractSFTPHostKeyEntry(raw string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) < 2 {
		return "", false
	}

	// Prefer cryptographic public-key verification to distinguish
	// bare "algo base64 [comment]" from "host algo base64 [comment]".
	if normalized, ok := parseSSHPublicKeyPair(fields[0], fields[1]); ok {
		return normalized, true
	}
	if len(fields) >= 3 {
		if normalized, ok := parseSSHPublicKeyPair(fields[1], fields[2]); ok {
			return normalized, true
		}
	}

	// Fallback for syntactically valid algorithm + base64 entries.
	if isSSHKeyAlgorithm(fields[0]) && isValidBase64Blob(fields[1]) {
		return fields[0] + " " + fields[1], true
	}
	if len(fields) >= 3 && isSSHKeyAlgorithm(fields[1]) && isValidBase64Blob(fields[2]) {
		return fields[1] + " " + fields[2], true
	}

	return "", false
}

func parseSSHPublicKeyPair(algo, b64 string) (string, bool) {
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(decoded) == 0 {
		return "", false
	}
	pk, err := ssh.ParsePublicKey(decoded)
	if err != nil {
		return "", false
	}
	if _, isCert := pk.(*ssh.Certificate); isCert {
		return "", false
	}
	if pk.Type() != algo {
		return "", false
	}
	return pk.Type() + " " + base64.StdEncoding.EncodeToString(pk.Marshal()), true
}

func isSSHKeyAlgorithm(algo string) bool {
	switch algo {
	case ssh.KeyAlgoED25519,
		ssh.KeyAlgoRSA,
		ssh.KeyAlgoDSA,
		ssh.KeyAlgoECDSA256,
		ssh.KeyAlgoECDSA384,
		ssh.KeyAlgoECDSA521,
		ssh.KeyAlgoSKED25519,
		ssh.KeyAlgoSKECDSA256:
		return true
	default:
		return strings.HasPrefix(algo, "ssh-") ||
			strings.HasPrefix(algo, "ecdsa-sha2-") ||
			strings.HasPrefix(algo, "sk-ssh-") ||
			strings.HasPrefix(algo, "sk-ecdsa-")
	}
}

func isValidBase64Blob(b64 string) bool {
	if len(b64) < 8 {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(b64)
	return err == nil && len(decoded) > 0
}
