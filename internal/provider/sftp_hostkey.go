package provider

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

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
	rawHost := strings.TrimSpace(host)
	if rawHost == "" || strings.ContainsAny(rawHost, "/\\ \t\r\n") {
		return SFTPHostKeyResult{}, errors.New("invalid SFTP host")
	}
	if strings.HasPrefix(rawHost, "[") != strings.HasSuffix(rawHost, "]") {
		return SFTPHostKeyResult{}, errors.New("invalid SFTP host brackets")
	}
	cleanHost := strings.TrimSpace(strings.Trim(rawHost, "[]"))
	if cleanHost == "" || strings.ContainsAny(cleanHost, "/\\ \t\r\n[]") {
		return SFTPHostKeyResult{}, errors.New("invalid SFTP host")
	}

	rawPort := strings.TrimSpace(port)
	if rawPort == "" {
		rawPort = "22"
	}
	portNum, err := strconv.ParseUint(rawPort, 10, 16)
	if err != nil || portNum == 0 {
		return SFTPHostKeyResult{}, fmt.Errorf("invalid SFTP port %q: must be 1..65535", port)
	}
	cleanPort := strconv.FormatUint(portNum, 10)
	addr := net.JoinHostPort(cleanHost, cleanPort)

	if ctx == nil {
		ctx = context.Background()
	}
	dialCtx, cancel := context.WithTimeout(ctx, sftpHostKeyDialTimeout)
	defer cancel()

	conn, err := (&net.Dialer{Timeout: sftpHostKeyDialTimeout}).DialContext(dialCtx, "tcp", addr)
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
		User:    "fn-cloudsync",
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
