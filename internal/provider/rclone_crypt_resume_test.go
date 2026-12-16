package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/crypt"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/hash"
)

// fakeResumeRawFS is a minimal fs.Fs that simulates a native multipart uploader
// with cross-restart resume: it honours UploadResumePathFromContext and only
// reads bytes after the committed offset.
type fakeResumeRawFS struct {
	fs.Fs

	mu        sync.Mutex
	objects   map[string][]byte
	committed map[string]int64
	failAfter int64 // when > 0, fail once after committing this many bytes
	failed    bool
	reads     []int64
}

func newFakeResumeRawFS(failAfter int64) *fakeResumeRawFS {
	return &fakeResumeRawFS{
		objects:   make(map[string][]byte),
		committed: make(map[string]int64),
		failAfter: failAfter,
	}
}

func (f *fakeResumeRawFS) Name() string             { return "fake-resume" }
func (f *fakeResumeRawFS) Root() string             { return "" }
func (f *fakeResumeRawFS) Hashes() hash.Set         { return hash.Set(hash.None) }
func (f *fakeResumeRawFS) Precision() time.Duration { return time.Nanosecond }

func (f *fakeResumeRawFS) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, _ ...fs.OpenOption) (fs.Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	remote := src.Remote()
	start := f.committed[remote]
	if statePath := UploadResumePathFromContext(ctx); statePath != "" {
		// Like the native drivers, resume only from persisted state; without
		// it the upload starts over.
		start = 0
		if data, err := os.ReadFile(statePath); err == nil {
			var state struct {
				Committed int64 `json:"committed"`
			}
			if json.Unmarshal(data, &state) == nil {
				start = state.Committed
			}
		}
	}
	seeker, ok := in.(io.Seeker)
	if !ok {
		return nil, errors.New("fake uploader requires a seekable reader")
	}
	if _, err := seeker.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}

	buf := f.objects[remote]
	if int64(len(buf)) < start {
		return nil, errors.New("fake uploader has less committed data than the resume offset")
	}
	buf = buf[:start]
	limit := src.Size() - start
	shouldFail := f.failAfter > 0 && !f.failed && f.failAfter > start
	if shouldFail && f.failAfter-start < limit {
		limit = f.failAfter - start
	}

	chunk := make([]byte, 64*1024)
	var nread int64
	for nread < limit {
		n := int64(len(chunk))
		if limit-nread < n {
			n = limit - nread
		}
		m, err := in.Read(chunk[:n])
		if m > 0 {
			buf = append(buf, chunk[:m]...)
			nread += int64(m)
		}
		if err != nil {
			f.objects[remote] = buf
			f.committed[remote] = start + nread
			f.reads = append(f.reads, nread)
			return nil, err
		}
	}
	f.objects[remote] = buf
	f.committed[remote] = start + nread
	f.reads = append(f.reads, nread)
	if statePath := UploadResumePathFromContext(ctx); statePath != "" {
		data, _ := json.Marshal(map[string]int64{"committed": start + nread})
		_ = os.WriteFile(statePath, data, 0o600)
	}
	if shouldFail {
		f.failed = true
		return nil, errors.New("simulated connection loss")
	}
	return nil, nil
}

func newTestCryptCipher(t *testing.T) *crypt.Cipher {
	t.Helper()
	password, err := obscure.Obscure("opensync-crypt-resume-test-password")
	if err != nil {
		t.Fatalf("obscure password: %v", err)
	}
	cipher, err := crypt.NewCipher(configmap.Simple{
		"password":                  password,
		"filename_encryption":       "standard",
		"directory_name_encryption": "true",
		"filename_encoding":         "base32",
		"suffix":                    ".bin",
	})
	if err != nil {
		t.Fatalf("crypt.NewCipher: %v", err)
	}
	return cipher
}

func TestCryptSpoolUploadResumesAndDecrypts(t *testing.T) {
	oldMin := cryptUploadSpoolMinSize
	cryptUploadSpoolMinSize = 0
	t.Cleanup(func() { cryptUploadSpoolMinSize = oldMin })

	cipher := newTestCryptCipher(t)
	plain := make([]byte, 1024*1024+12345)
	for i := range plain {
		plain[i] = byte(i*31 + 7)
	}
	wantHash := sha256.Sum256(plain)
	cipherSize := cipher.EncryptedSize(int64(len(plain)))

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "source.bin")
	if err := os.WriteFile(srcPath, plain, 0o600); err != nil {
		t.Fatalf("write source: %v", err)
	}
	// Fail after ~85% so the resumed transfer is well under 20% of the file.
	fake := newFakeResumeRawFS(cipherSize * 85 / 100)
	backend := &RcloneBackend{
		driver:       DriverS3,
		cryptEnabled: true,
		cryptCipher:  cipher,
		rawFS:        fake,
	}

	spoolPath := filepath.Join(dir, "upload_resume", "task_abcd.cipher")
	statePath := filepath.Join(dir, "upload_resume", "task_abcd.json")
	modTime := time.Unix(1730000000, 0).UTC()

	openSource := func() *os.File {
		t.Helper()
		f, err := os.Open(srcPath)
		if err != nil {
			t.Fatalf("open source: %v", err)
		}
		return f
	}

	src := openSource()
	_, err := backend.PutCryptResumable(context.Background(), "vault/secret.bin", src, int64(len(plain)), modTime, spoolPath, statePath)
	_ = src.Close()
	if err == nil {
		t.Fatalf("expected simulated interruption on first attempt")
	}
	if _, statErr := os.Stat(spoolPath); statErr != nil {
		t.Fatalf("ciphertext spool missing after interruption: %v", statErr)
	}
	firstSpool, err := os.ReadFile(spoolPath)
	if err != nil {
		t.Fatalf("read spool after interruption: %v", err)
	}

	src = openSource()
	entry, err := backend.PutCryptResumable(context.Background(), "vault/secret.bin", src, int64(len(plain)), modTime, spoolPath, statePath)
	_ = src.Close()
	if err != nil {
		t.Fatalf("resumed crypt upload failed: %v", err)
	}

	if len(fake.reads) != 2 {
		t.Fatalf("upload attempts = %d, want 2", len(fake.reads))
	}
	resumedBytes := fake.reads[1]
	if maxResume := int64(len(plain)) / 5; resumedBytes >= maxResume {
		t.Fatalf("resumed upload read %d bytes, want < %d (20%% of %d)", resumedBytes, maxResume, len(plain))
	}

	secondSpool, err := os.ReadFile(spoolPath)
	if err != nil {
		t.Fatalf("read spool after resume: %v", err)
	}
	if !bytes.Equal(firstSpool, secondSpool) {
		t.Fatalf("resume regenerated the ciphertext spool instead of reusing its nonce/header")
	}

	encPath := normalizeRemotePath("vault/secret.bin")
	encPath = cipher.EncryptFileName(encPath)
	stored := fake.objects[encPath]
	if int64(len(stored)) != cipherSize {
		t.Fatalf("stored ciphertext size = %d, want %d", len(stored), cipherSize)
	}
	if entry.RelPath != "vault/secret.bin" || entry.Size != cipherSize {
		t.Fatalf("entry = %+v, want plaintext rel path and ciphertext size %d", entry, cipherSize)
	}

	decrypted, err := cipher.DecryptData(io.NopCloser(bytes.NewReader(stored)))
	if err != nil {
		t.Fatalf("decrypt resumed ciphertext: %v", err)
	}
	gotPlain, err := io.ReadAll(decrypted)
	if err != nil {
		t.Fatalf("read decrypted payload: %v", err)
	}
	gotHash := sha256.Sum256(gotPlain)
	if hex.EncodeToString(gotHash[:]) != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("decrypted hash = %x, want %x", gotHash, wantHash)
	}

	RemoveCryptSpool(spoolPath)
	if _, err := os.Stat(spoolPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("spool still exists after RemoveCryptSpool: %v", err)
	}
}

func TestLogicalInfoCryptDerivesPlaintextSizeWithoutRemoteCall(t *testing.T) {
	cipher := newTestCryptCipher(t)
	backend := &RcloneBackend{driver: DriverS3, cryptEnabled: true, cryptCipher: cipher}
	plainSize := int64(200000)
	info, err := backend.LogicalInfo(context.Background(), "secret.bin", cipher.EncryptedSize(plainSize))
	if err != nil {
		t.Fatalf("LogicalInfo: %v", err)
	}
	if info.Size != plainSize {
		t.Fatalf("logical size = %d, want %d", info.Size, plainSize)
	}
	if info.Hash != "" {
		t.Fatalf("crypt LogicalInfo unexpectedly exposed a hash: %+v", info)
	}
}

// A resumed upload must not reuse a spool built from content that has since
// been replaced by a file of the same size and mtime.
func TestCryptSpoolResumeRebuildsWhenContentChangesWithSameSizeAndModTime(t *testing.T) {
	cipher := newTestCryptCipher(t)
	size := int64(9 << 20)
	fake := newFakeResumeRawFS(cipher.EncryptedSize(size) * 85 / 100)
	backend := &RcloneBackend{driver: DriverS3, cryptEnabled: true, cryptCipher: cipher, rawFS: fake}
	dir := t.TempDir()
	spoolPath := filepath.Join(dir, "task.cipher")
	statePath := filepath.Join(dir, "task.json")
	modTime := time.Unix(1700000000, 0)
	upload := func(fill byte) error {
		src := bytes.NewReader(bytes.Repeat([]byte{fill}, int(size)))
		_, err := backend.PutCryptResumable(context.Background(), "file.bin", src, size, modTime, spoolPath, statePath)
		return err
	}

	if err := upload('A'); err == nil {
		t.Fatal("expected simulated interruption on first attempt")
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("resume state missing after interruption: %v", err)
	}
	if err := upload('B'); err != nil {
		t.Fatalf("upload after content change: %v", err)
	}
	if len(fake.reads) != 2 || fake.reads[1] != cipher.EncryptedSize(size) {
		t.Fatalf("reads = %v, want a full re-upload of %d bytes", fake.reads, cipher.EncryptedSize(size))
	}

	stored := fake.objects[cipher.EncryptFileName("file.bin")]
	decrypted, err := cipher.DecryptData(io.NopCloser(bytes.NewReader(stored)))
	if err != nil {
		t.Fatalf("decrypt uploaded object: %v", err)
	}
	got, err := io.ReadAll(decrypted)
	if err != nil {
		t.Fatalf("read decrypted object: %v", err)
	}
	if !bytes.Equal(got, bytes.Repeat([]byte{'B'}, int(size))) {
		t.Fatalf("uploaded %d stale A bytes and %d new B bytes", bytes.Count(got, []byte{'A'}), bytes.Count(got, []byte{'B'}))
	}
}

// A spool written under another data key must be rebuilt even when the name
// probe cannot tell the keys apart (filename_encryption=off).
func TestCryptSpoolResumeRebuildsWhenDataKeyChanges(t *testing.T) {
	newCipher := func(password string) *crypt.Cipher {
		obscured, err := obscure.Obscure(password)
		if err != nil {
			t.Fatal(err)
		}
		c, err := crypt.NewCipher(configmap.Simple{
			"password":            obscured,
			"filename_encryption": "off",
			"filename_encoding":   "base32",
			"suffix":              ".bin",
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	oldCipher, newCipherValue := newCipher("old-password"), newCipher("new-password")
	if oldCipher.EncryptFileName(cryptSpoolProbeName) != newCipherValue.EncryptFileName(cryptSpoolProbeName) {
		t.Fatal("test precondition: probe should not distinguish data keys")
	}
	size := int64(9 << 20)
	plain := bytes.Repeat([]byte{'x'}, int(size))
	fake := newFakeResumeRawFS(oldCipher.EncryptedSize(size) * 85 / 100)
	dir := t.TempDir()
	spoolPath := filepath.Join(dir, "task.cipher")
	statePath := filepath.Join(dir, "task.json")
	modTime := time.Unix(1700000000, 0)
	upload := func(c *crypt.Cipher) error {
		backend := &RcloneBackend{driver: DriverS3, cryptEnabled: true, cryptCipher: c, rawFS: fake}
		_, err := backend.PutCryptResumable(context.Background(), "file", bytes.NewReader(plain), size, modTime, spoolPath, statePath)
		return err
	}
	if err := upload(oldCipher); err == nil {
		t.Fatal("expected simulated interruption on first attempt")
	}
	if err := upload(newCipherValue); err != nil {
		t.Fatalf("upload with new key: %v", err)
	}
	stored := fake.objects[newCipherValue.EncryptFileName("file")]
	decrypted, err := newCipherValue.DecryptData(io.NopCloser(bytes.NewReader(stored)))
	if err != nil {
		t.Fatalf("decrypt with new key: %v", err)
	}
	got, err := io.ReadAll(decrypted)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("new key cannot read uploaded object: %d bytes, err %v", len(got), err)
	}
}

func TestCryptSpoolProgressDoesNotOverflowForLargeFiles(t *testing.T) {
	cipher := newTestCryptCipher(t)
	for _, size := range []int64{4 << 30, 1 << 40, 1<<40 + 12345} {
		cipherSize := cipher.EncryptedSize(size)
		r := cryptSpoolReader{plainSize: size, cipherSize: cipherSize}
		var prev int64
		for _, pos := range []int64{0, 1, cipherSize / 4, cipherSize / 2, cipherSize - 1, cipherSize, cipherSize + 1} {
			got := r.progressAt(pos)
			if got < prev || got < 0 || got > size {
				t.Fatalf("size %d: progressAt(%d) = %d after %d", size, pos, got, prev)
			}
			prev = got
		}
		if got := r.progressAt(cipherSize / 2); got < size/2-1<<20 || got > size/2 {
			t.Fatalf("size %d: half progress = %d", size, got)
		}
		if got := r.progressAt(cipherSize); got != size {
			t.Fatalf("size %d: end progress = %d, want %d", size, got, size)
		}
	}
}
