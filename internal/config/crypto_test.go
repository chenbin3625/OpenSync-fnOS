package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestCipherRoundTripAndPersistence(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "etc", "master.key")

	c1, err := LoadOrCreateCipher(keyPath)
	if err != nil {
		t.Fatalf("LoadOrCreateCipher create: %v", err)
	}

	fi, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat master.key: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 key permissions, got %o", fi.Mode().Perm())
	}

	secret := []byte(`{"cookie":"__puus=abc123;__pus=xyz"}`)
	enc, err := c1.Encrypt(secret)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if bytes.Contains(enc, secret) {
		t.Fatalf("ciphertext must not contain plaintext")
	}

	// Reload from disk and verify decryption succeeds.
	c2, err := LoadOrCreateCipher(keyPath)
	if err != nil {
		t.Fatalf("LoadOrCreateCipher reload: %v", err)
	}
	plain, err := c2.Decrypt(enc)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if !bytes.Equal(plain, secret) {
		t.Fatalf("decrypted mismatch: got %q, want %q", plain, secret)
	}

	// Tampered ciphertext must fail authentication.
	enc[len(enc)-1] ^= 0xFF
	if _, err := c2.Decrypt(enc); err == nil {
		t.Fatalf("expected error on tampered ciphertext")
	}
}
