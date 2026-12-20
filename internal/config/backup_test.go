package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
)

func TestBackupSealOpenRoundTrip(t *testing.T) {
	secret := []byte(`{"token":"refresh-token-PLAINTEXT-MARKER","password":"hunter2-MARKER"}`)
	sealed, err := SealBackup("correct horse battery", secret)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("PLAINTEXT-MARKER")) || bytes.Contains(sealed, []byte("hunter2")) {
		t.Fatalf("sealed backup leaks plaintext: %s", sealed)
	}
	var env BackupEnvelope
	if err := json.Unmarshal(sealed, &env); err != nil {
		t.Fatal(err)
	}
	if env.Format != BackupFormat || env.KDF.Name != "argon2id" || env.Cipher != "aes-256-gcm" {
		t.Fatalf("unexpected envelope header: %+v", env)
	}
	plain, err := OpenBackup("correct horse battery", sealed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plain, secret) {
		t.Fatalf("round trip mismatch: %s", plain)
	}

	again, err := SealBackup("correct horse battery", secret)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(again, sealed) {
		t.Fatal("two exports must use fresh salt and nonce")
	}
}

func TestBackupWrongPassphraseAndTampering(t *testing.T) {
	sealed, err := SealBackup("correct horse battery", []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenBackup("wrong passphrase", sealed); !errors.Is(err, ErrBackupPassphrase) {
		t.Fatalf("wrong passphrase: got %v, want ErrBackupPassphrase", err)
	}

	var env BackupEnvelope
	if err := json.Unmarshal(sealed, &env); err != nil {
		t.Fatal(err)
	}
	// Lowering KDF cost in the header must fail authentication, not silently decrypt.
	env.KDF.Time = 1
	tampered, _ := json.Marshal(env)
	if _, err := OpenBackup("correct horse battery", tampered); !errors.Is(err, ErrBackupPassphrase) {
		t.Fatalf("tampered header: got %v, want ErrBackupPassphrase", err)
	}

	env.KDF.Time = 3
	env.KDF.MemoryKiB = 4 << 20
	huge, _ := json.Marshal(env)
	if _, err := OpenBackup("correct horse battery", huge); !errors.Is(err, ErrBackupFormat) {
		t.Fatalf("oversized KDF memory: got %v, want ErrBackupFormat", err)
	}

	for _, bad := range [][]byte{[]byte("not json"), []byte(`{"format":"other"}`), []byte(`{}`)} {
		if _, err := OpenBackup("correct horse battery", bad); !errors.Is(err, ErrBackupFormat) {
			t.Fatalf("OpenBackup(%q) = %v, want ErrBackupFormat", bad, err)
		}
	}
}

func TestBackupRejectsShortPassphrase(t *testing.T) {
	if _, err := SealBackup("short", []byte("x")); !errors.Is(err, ErrBackupPassphraseTooShort) {
		t.Fatalf("got %v, want ErrBackupPassphraseTooShort", err)
	}
}

func TestBackupRejectsMalformedLengthsBeforeKDF(t *testing.T) {
	validSalt := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, backupSaltSize))
	validNonce := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, backupNonceSize))
	validSealed := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, backupTagSize))

	cases := []struct {
		name   string
		salt   string
		nonce  string
		sealed string
	}{
		{"oversized salt", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, backupMaxSaltSize+1)), validNonce, validSealed},
		{"short nonce", validSalt, base64.StdEncoding.EncodeToString([]byte{1, 2, 3}), validSealed},
		{"truncated ciphertext", validSalt, validNonce, base64.StdEncoding.EncodeToString([]byte{1, 2, 3})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(BackupEnvelope{
				Format:  BackupFormat,
				Version: BackupEnvelopeVersion,
				KDF: BackupKDFParams{
					Name:      backupKDFName,
					Time:      backupMaxTime,
					MemoryKiB: backupMaxMemory,
					Threads:   backupMaxThreads,
					Salt:      tc.salt,
				},
				Cipher:     backupCipherName,
				Nonce:      tc.nonce,
				Ciphertext: tc.sealed,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := OpenBackup("correct horse battery", raw); !errors.Is(err, ErrBackupFormat) {
				t.Fatalf("got %v, want ErrBackupFormat", err)
			}
		})
	}
}
