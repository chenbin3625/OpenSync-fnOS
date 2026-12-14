package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestCryptResumeSpoolChecksCapacityOnlyWhenWriting(t *testing.T) {
	cipher := newTestCryptCipher(t)
	plain := bytes.Repeat([]byte("x"), int(cryptUploadSpoolMinSize)+1)
	size := int64(len(plain))
	dir := t.TempDir()
	spoolPath, statePath := filepath.Join(dir, "spool"), filepath.Join(dir, "resume")
	modTime := time.Unix(1730000000, 0)
	fake := newFakeResumeRawFS(cipher.EncryptedSize(size) / 2)
	backend := &RcloneBackend{driver: DriverS3, cryptEnabled: true, cryptCipher: cipher, rawFS: fake}
	disallow := WithCryptSpoolWriter(context.Background(), func(gotDir string, _ io.Writer, bytes int64) (io.Writer, func(), error) {
		if gotDir != dir || bytes != cipher.EncryptedSize(size) {
			t.Fatalf("spool capacity requested on %q, bytes %d", gotDir, bytes)
		}
		return nil, nil, syscall.ENOSPC
	})
	_, err := backend.PutCryptResumable(disallow, "album", bytes.NewReader(plain), size, modTime, spoolPath, statePath)
	if !errors.Is(err, syscall.ENOSPC) || len(fake.reads) != 0 {
		t.Fatalf("low capacity reached cloud upload: %v, %v", err, fake.reads)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed spool left a partial: %v, %v", entries, err)
	}
	_, err = backend.PutCryptResumable(context.Background(), "album", bytes.NewReader(plain), size, modTime, spoolPath, statePath)
	if err == nil {
		t.Fatal("expected fake upload interruption to leave the spool")
	}
	if _, err := backend.PutCryptResumable(disallow, "album", bytes.NewReader(plain), size, modTime, spoolPath, statePath); err != nil {
		t.Fatalf("existing spool should not reserve bytes again: %v", err)
	}
}
