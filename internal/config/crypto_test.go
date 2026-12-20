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

func TestLoadOrCreateCipherRejectsSymlinkAndTightensPermissions(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.key")
	if err := os.WriteFile(target, bytes.Repeat([]byte{0x42}, masterKeySize), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.key")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateCipher(link); err == nil {
		t.Fatal("expected symlink master key to be rejected")
	}
	if _, err := LoadOrCreateCipher(target); err != nil {
		t.Fatalf("expected regular master key load to succeed: %v", err)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected permissions tightened to 0600, got %o", fi.Mode().Perm())
	}
	badLen := filepath.Join(dir, "oversized.key")
	if err := os.WriteFile(badLen, bytes.Repeat([]byte{0x11}, masterKeySize+8), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateCipher(badLen); err == nil {
		t.Fatal("expected oversized master key to be rejected")
	}
}
