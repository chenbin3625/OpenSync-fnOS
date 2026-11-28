package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const masterKeySize = 32

// Cipher wraps AES-256-GCM authenticated encryption backed by a local master key file.
type Cipher struct {
	aead cipher.AEAD
}

// LoadOrCreateCipher loads a 32-byte key from keyPath or creates one with 0600 permissions.
func LoadOrCreateCipher(keyPath string) (*Cipher, error) {
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return nil, fmt.Errorf("create etc dir: %w", err)
	}

	key, err := os.ReadFile(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, masterKeySize)
		if _, rerr := io.ReadFull(rand.Reader, key); rerr != nil {
			return nil, fmt.Errorf("generate master key: %w", rerr)
		}
		f, werr := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(werr, os.ErrExist) {
			for attempt := 0; attempt < 20; attempt++ {
				key, err = os.ReadFile(keyPath)
				if err == nil && len(key) == masterKeySize {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if err != nil {
				return nil, fmt.Errorf("read concurrently created master key: %w", err)
			}
		} else if werr != nil {
			return nil, fmt.Errorf("persist master key: %w", werr)
		} else {
			if _, werr = f.Write(key); werr != nil {
				_ = f.Close()
				_ = os.Remove(keyPath)
				return nil, fmt.Errorf("write master key: %w", werr)
			}
			if werr = f.Sync(); werr != nil {
				_ = f.Close()
				_ = os.Remove(keyPath)
				return nil, fmt.Errorf("sync master key: %w", werr)
			}
			if werr = f.Close(); werr != nil {
				_ = os.Remove(keyPath)
				return nil, fmt.Errorf("close master key: %w", werr)
			}
		}
	} else if err != nil {
		return nil, fmt.Errorf("read master key: %w", err)
	}

	info, statErr := os.Lstat(keyPath)
	if statErr != nil {
		return nil, fmt.Errorf("stat master key: %w", statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("master key must be a regular file")
	}
	if info.Mode().Perm() != 0o600 {
		if chmodErr := os.Chmod(keyPath, 0o600); chmodErr != nil {
			return nil, fmt.Errorf("restrict master key permissions: %w", chmodErr)
		}
	}

	if len(key) != masterKeySize {
		return nil, fmt.Errorf("invalid master key length: got %d, want %d", len(key), masterKeySize)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("init aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init gcm: %w", err)
	}
	return &Cipher{aead: aead}, nil
}

// Encrypt encrypts plaintext and prepends a random nonce.
func (c *Cipher) Encrypt(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	return c.aead.Seal(nonce, nonce, plaintext, nil), nil
}

// Decrypt validates and decrypts ciphertext produced by Encrypt.
func (c *Cipher) Decrypt(ciphertext []byte) ([]byte, error) {
	ns := c.aead.NonceSize()
	if len(ciphertext) < ns {
		return nil, errors.New("ciphertext too short")
	}
	nonce, body := ciphertext[:ns], ciphertext[ns:]
	plain, err := c.aead.Open(nil, nonce, body, nil)
	if err != nil {
		return nil, fmt.Errorf("decrypt failed: %w", err)
	}
	return plain, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".master.key.tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
