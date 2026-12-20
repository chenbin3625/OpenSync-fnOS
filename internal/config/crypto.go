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
	dir := filepath.Dir(keyPath)
	base := filepath.Base(keyPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create etc dir: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open etc dir: %w", err)
	}
	defer root.Close()

	var key []byte
	defer func() { clear(key) }()

	key, err = readMasterKey(root, base)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, masterKeySize)
		if _, rerr := io.ReadFull(rand.Reader, key); rerr != nil {
			return nil, fmt.Errorf("generate master key: %w", rerr)
		}
		f, werr := root.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(werr, os.ErrExist) {
			clear(key)
			key = nil
			for attempt := 0; attempt < 20; attempt++ {
				key, err = readMasterKey(root, base)
				if err == nil && len(key) == masterKeySize {
					break
				}
				clear(key)
				key = nil
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, err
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
				_ = root.Remove(base)
				return nil, fmt.Errorf("write master key: %w", werr)
			}
			if werr = f.Sync(); werr != nil {
				_ = f.Close()
				_ = root.Remove(base)
				return nil, fmt.Errorf("sync master key: %w", werr)
			}
			if werr = f.Close(); werr != nil {
				_ = root.Remove(base)
				return nil, fmt.Errorf("close master key: %w", werr)
			}
		}
	} else if err != nil {
		return nil, err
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

func readMasterKey(root *os.Root, name string) ([]byte, error) {
	linfo, err := root.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("stat master key: %w", err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil, errors.New("master key must be a regular file")
	}
	f, err := root.Open(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("open master key: %w", err)
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat opened master key: %w", err)
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return nil, errors.New("master key must be a regular file")
	}
	if finfo.Mode().Perm() != 0o600 {
		if chmodErr := f.Chmod(0o600); chmodErr != nil {
			return nil, fmt.Errorf("restrict master key permissions: %w", chmodErr)
		}
	}
	key, err := io.ReadAll(io.LimitReader(f, masterKeySize+1))
	if err != nil {
		clear(key)
		return nil, fmt.Errorf("read master key: %w", err)
	}
	return key, nil
}

// Encrypt encrypts plaintext and prepends a random nonce.
func (c *Cipher) Encrypt(plaintext []byte) ([]byte, error) {
	ns := c.aead.NonceSize()
	out := make([]byte, ns, ns+len(plaintext)+c.aead.Overhead())
	nonce := out[:ns]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	return c.aead.Seal(out, nonce, plaintext, nil), nil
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
