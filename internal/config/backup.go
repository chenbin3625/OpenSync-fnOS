package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// BackupFormat identifies an OpenSync encrypted configuration backup envelope.
const BackupFormat = "opensync-config-backup"

// BackupEnvelopeVersion is the current envelope layout version.
const BackupEnvelopeVersion = 1

// BackupMinPassphraseLen is the minimum passphrase length in characters.
const BackupMinPassphraseLen = 8

const (
	backupKDFName     = "argon2id"
	backupCipherName  = "aes-256-gcm"
	backupSaltSize    = 16
	backupMaxSaltSize = 64
	backupKeySize     = 32
	backupNonceSize   = 12
	backupTagSize     = 16

	// RFC 9106 second recommended option: t=3, m=64 MiB, p=4.
	backupDefaultTime    = 3
	backupDefaultMemory  = 64 * 1024
	backupDefaultThreads = 4

	// Upper bounds accepted on import so a crafted file cannot exhaust NAS memory or CPU.
	backupMaxTime    = 10
	backupMinMemory  = 8 * 1024
	backupMaxMemory  = 256 * 1024
	backupMaxThreads = 16
)

var (
	// ErrBackupPassphrase means authenticated decryption failed: wrong passphrase or modified file.
	ErrBackupPassphrase = errors.New("backup passphrase is incorrect or the file was modified")
	// ErrBackupFormat means the file is not a supported OpenSync backup envelope.
	ErrBackupFormat = errors.New("unsupported or malformed backup file")
	// ErrBackupPassphraseTooShort rejects weak export passphrases.
	ErrBackupPassphraseTooShort = fmt.Errorf("backup passphrase must be at least %d characters", BackupMinPassphraseLen)
)

// BackupKDFParams records the argon2id parameters used to derive the backup key.
type BackupKDFParams struct {
	Name      string `json:"name"`
	Time      uint32 `json:"time"`
	MemoryKiB uint32 `json:"memory_kib"`
	Threads   uint8  `json:"threads"`
	Salt      string `json:"salt"`
}

// BackupEnvelope is the on-disk JSON layout. Only Ciphertext carries configuration data.
type BackupEnvelope struct {
	Format     string          `json:"format"`
	Version    int             `json:"version"`
	KDF        BackupKDFParams `json:"kdf"`
	Cipher     string          `json:"cipher"`
	Nonce      string          `json:"nonce"`
	Ciphertext string          `json:"ciphertext"`
}

// SealBackup encrypts plaintext with a key derived from passphrase and returns the JSON envelope.
func SealBackup(passphrase string, plaintext []byte) ([]byte, error) {
	if utf8.RuneCountInString(passphrase) < BackupMinPassphraseLen {
		return nil, ErrBackupPassphraseTooShort
	}
	salt := make([]byte, backupSaltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("generate backup salt: %w", err)
	}
	env := BackupEnvelope{
		Format:  BackupFormat,
		Version: BackupEnvelopeVersion,
		KDF: BackupKDFParams{
			Name:      backupKDFName,
			Time:      backupDefaultTime,
			MemoryKiB: backupDefaultMemory,
			Threads:   backupDefaultThreads,
			Salt:      base64.StdEncoding.EncodeToString(salt),
		},
		Cipher: backupCipherName,
	}
	aead, err := backupAEAD(passphrase, env.KDF, salt)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate backup nonce: %w", err)
	}
	env.Nonce = base64.StdEncoding.EncodeToString(nonce)
	sealed := aead.Seal(nil, nonce, plaintext, backupAAD(env))
	env.Ciphertext = base64.StdEncoding.EncodeToString(sealed)
	return json.MarshalIndent(env, "", "  ")
}

// OpenBackup validates the envelope and decrypts it with passphrase.
func OpenBackup(passphrase string, data []byte) ([]byte, error) {
	var env BackupEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBackupFormat, err)
	}
	if env.Format != BackupFormat || env.Version != BackupEnvelopeVersion ||
		env.KDF.Name != backupKDFName || env.Cipher != backupCipherName {
		return nil, ErrBackupFormat
	}
	k := env.KDF
	if k.Time < 1 || k.Time > backupMaxTime || k.MemoryKiB < backupMinMemory || k.MemoryKiB > backupMaxMemory ||
		k.Threads < 1 || k.Threads > backupMaxThreads {
		return nil, fmt.Errorf("%w: key derivation parameters out of range", ErrBackupFormat)
	}
	salt, err := base64.StdEncoding.DecodeString(k.Salt)
	if err != nil || len(salt) < backupSaltSize || len(salt) > backupMaxSaltSize {
		return nil, fmt.Errorf("%w: invalid salt", ErrBackupFormat)
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid nonce", ErrBackupFormat)
	}
	sealed, err := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid ciphertext", ErrBackupFormat)
	}
	if len(nonce) != backupNonceSize || len(sealed) < backupTagSize {
		return nil, fmt.Errorf("%w: truncated ciphertext", ErrBackupFormat)
	}
	aead, err := backupAEAD(passphrase, k, salt)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, nonce, sealed, backupAAD(env))
	if err != nil {
		return nil, ErrBackupPassphrase
	}
	return plain, nil
}

func backupAEAD(passphrase string, k BackupKDFParams, salt []byte) (cipher.AEAD, error) {
	key := argon2.IDKey([]byte(passphrase), salt, k.Time, k.MemoryKiB, k.Threads, backupKeySize)
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("init backup cipher: %w", err)
	}
	return cipher.NewGCM(block)
}

// backupAAD binds every header field to the ciphertext so parameter tampering fails authentication.
func backupAAD(env BackupEnvelope) []byte {
	return fmt.Appendf(nil, "%s|v%d|%s|t=%d|m=%d|p=%d|salt=%s|%s",
		env.Format, env.Version, env.KDF.Name, env.KDF.Time, env.KDF.MemoryKiB, env.KDF.Threads, env.KDF.Salt, env.Cipher)
}
