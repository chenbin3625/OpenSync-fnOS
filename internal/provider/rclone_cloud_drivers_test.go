package provider_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// memCloudBackend is a minimal in-memory provider.Backend used to verify Factory.Open
// and rclone/backend/crypt wrapping for Cloud189, Pan115, AliyunDrive, and BaiduPan.
type memCloudBackend struct {
	mu     sync.Mutex
	driver provider.DriverType
	dirs   map[string]time.Time
	files  map[string]memCloudFile
}

func TestXunleiFactoryCryptWrapping(t *testing.T) {
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, nil)
	backend := newMemCloudBackend(provider.DriverXunlei)
	factory.SetXunleiOpener(func(context.Context, provider.XunleiOptions) (provider.Backend, error) {
		return backend, nil
	})

	spec := provider.RemoteSpec{
		ID:           "xunlei-crypt",
		Driver:       provider.DriverXunlei,
		CryptEnabled: true,
		ProxyURL:     "direct",
		Config:       map[string]string{"refresh_token": "test-refresh-token"},
		CryptConfig:  map[string]string{"password": "xunlei crypt test password"},
	}
	crypt, err := factory.Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("open encrypted Xunlei backend: %v", err)
	}
	t.Cleanup(func() { _ = crypt.Close() })
	if caps := crypt.Capabilities(); caps.SupportsDelta || caps.PreferredHash != provider.HashNone {
		t.Fatalf("unexpected encrypted Xunlei capabilities: %+v", caps)
	}
	if _, err := crypt.Put(context.Background(), "private.txt", strings.NewReader("private"), 7, time.Now()); err != nil {
		t.Fatalf("encrypted Xunlei upload: %v", err)
	}
	if _, err := crypt.Stat(context.Background(), "private.txt"); err != nil {
		t.Fatalf("encrypted Xunlei stat: %v", err)
	}
	if _, err := backend.Stat(context.Background(), "private.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("plaintext filename should not be visible in Xunlei backend: %v", err)
	}
}

type memCloudFile struct {
	id      string
	data    []byte
	modTime time.Time
}

func newMemCloudBackend(driver provider.DriverType) *memCloudBackend {
	return &memCloudBackend{
		driver: driver,
		dirs:   map[string]time.Time{"": time.Now()},
		files:  make(map[string]memCloudFile),
	}
}

func (m *memCloudBackend) Capabilities() provider.Capabilities {
	return provider.DefaultCapabilities(m.driver)
}

func cleanMemPath(p string) string {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p == "." {
		return ""
	}
	return p
}

func (m *memCloudBackend) entryFor(p string, f memCloudFile) provider.RemoteEntry {
	caps := m.Capabilities()
	var hashVal string
	switch caps.PreferredHash {
	case provider.HashSHA1:
		sum := sha1.Sum(f.data)
		hashVal = hex.EncodeToString(sum[:])
	case provider.HashSHA256:
		sum := sha256.Sum256(f.data)
		hashVal = hex.EncodeToString(sum[:])
	case provider.HashMD5:
		sum := md5.Sum(f.data)
		hashVal = hex.EncodeToString(sum[:])
	}
	return provider.RemoteEntry{
		RemoteID: f.id,
		Name:     path.Base(p),
		RelPath:  p,
		IsDir:    false,
		Size:     int64(len(f.data)),
		ModTime:  f.modTime,
		HashAlgo: caps.PreferredHash,
		Hash:     hashVal,
	}
}

func (m *memCloudBackend) List(_ context.Context, remotePath string) ([]provider.RemoteEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	dir := cleanMemPath(remotePath)
	if _, ok := m.dirs[dir]; !ok {
		return nil, provider.ErrNotFound
	}
	var out []provider.RemoteEntry
	for d, mt := range m.dirs {
		if d == "" {
			continue
		}
		parent := path.Dir(d)
		if parent == "." {
			parent = ""
		}
		if parent == dir {
			out = append(out, provider.RemoteEntry{
				RemoteID: "dir:" + d,
				Name:     path.Base(d),
				RelPath:  d,
				IsDir:    true,
				ModTime:  mt,
			})
		}
	}
	for fp, f := range m.files {
		parent := path.Dir(fp)
		if parent == "." {
			parent = ""
		}
		if parent == dir {
			out = append(out, m.entryFor(fp, f))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *memCloudBackend) Stat(_ context.Context, remotePath string) (provider.RemoteEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := cleanMemPath(remotePath)
	if mt, ok := m.dirs[p]; ok {
		name := path.Base(p)
		if p == "" {
			name = ""
		}
		return provider.RemoteEntry{RemoteID: "dir:" + p, Name: name, RelPath: p, IsDir: true, ModTime: mt}, nil
	}
	if f, ok := m.files[p]; ok {
		return m.entryFor(p, f), nil
	}
	return provider.RemoteEntry{}, provider.ErrNotFound
}

func (m *memCloudBackend) Put(_ context.Context, remotePath string, r io.Reader, _ int64, modTime time.Time) (provider.RemoteEntry, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p := cleanMemPath(remotePath)
	if modTime.IsZero() {
		modTime = time.Now()
	}
	for parent := path.Dir(p); parent != "." && parent != ""; parent = path.Dir(parent) {
		if _, ok := m.dirs[parent]; !ok {
			m.dirs[parent] = modTime
		}
	}
	f := memCloudFile{id: "file:" + p, data: data, modTime: modTime}
	m.files[p] = f
	return m.entryFor(p, f), nil
}

func (m *memCloudBackend) Open(_ context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := cleanMemPath(remotePath)
	f, ok := m.files[p]
	if !ok {
		return nil, provider.ErrNotFound
	}
	if offset < 0 {
		offset = 0
	}
	if offset > int64(len(f.data)) {
		offset = int64(len(f.data))
	}
	return io.NopCloser(bytes.NewReader(f.data[offset:])), nil
}

func (m *memCloudBackend) Mkdir(_ context.Context, remotePath string) (provider.RemoteEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := cleanMemPath(remotePath)
	now := time.Now()
	if p != "" {
		parts := strings.Split(p, "/")
		cur := ""
		for _, part := range parts {
			if cur == "" {
				cur = part
			} else {
				cur += "/" + part
			}
			if _, ok := m.dirs[cur]; !ok {
				m.dirs[cur] = now
			}
		}
	}
	return provider.RemoteEntry{RemoteID: "dir:" + p, Name: path.Base(p), RelPath: p, IsDir: true, ModTime: now}, nil
}

func (m *memCloudBackend) Delete(_ context.Context, remotePath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := cleanMemPath(remotePath)
	if _, ok := m.files[p]; ok {
		delete(m.files, p)
		return nil
	}
	if _, ok := m.dirs[p]; ok {
		delete(m.dirs, p)
		prefix := p + "/"
		for fp := range m.files {
			if strings.HasPrefix(fp, prefix) {
				delete(m.files, fp)
			}
		}
		for dp := range m.dirs {
			if strings.HasPrefix(dp, prefix) {
				delete(m.dirs, dp)
			}
		}
		return nil
	}
	return provider.ErrNotFound
}

func (m *memCloudBackend) Move(_ context.Context, srcPath, dstPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	src := cleanMemPath(srcPath)
	dst := cleanMemPath(dstPath)
	if f, ok := m.files[src]; ok {
		delete(m.files, src)
		f.id = "file:" + dst
		m.files[dst] = f
		return nil
	}
	if mt, ok := m.dirs[src]; ok {
		delete(m.dirs, src)
		m.dirs[dst] = mt
		return nil
	}
	return provider.ErrNotFound
}

func (m *memCloudBackend) DeltaList(context.Context, string) ([]provider.DeltaChange, string, bool, error) {
	return nil, "", false, provider.ErrUnsupported
}

func (m *memCloudBackend) TestConnection(context.Context) error { return nil }
func (m *memCloudBackend) Close() error                         { return nil }

func TestNewCloudDriversDirectAndCryptRoundTrip(t *testing.T) {
	ctx := context.Background()
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, nil)

	mem189 := newMemCloudBackend(provider.DriverCloud189)
	mem139 := newMemCloudBackend(provider.DriverCloud139)
	mem115 := newMemCloudBackend(provider.DriverPan115)
	memAli := newMemCloudBackend(provider.DriverAliyunDrive)
	memBaidu := newMemCloudBackend(provider.DriverBaiduPan)
	const pan115Cookie = "UID=42; CID=cid; SEID=seid"

	factory.SetCloud189Opener(func(context.Context, provider.Cloud189Options) (provider.Backend, error) { return mem189, nil })
	factory.SetCloud139Opener(func(context.Context, provider.Cloud139Options) (provider.Backend, error) { return mem139, nil })
	factory.SetPan115Opener(func(_ context.Context, opts provider.Pan115Options) (provider.Backend, error) {
		if opts.LoginMode != provider.Pan115LoginCookie || opts.Cookie != pan115Cookie {
			return nil, errors.New("115 factory did not pass Cookie options")
		}
		return mem115, nil
	})
	factory.SetAliyunDriveOpener(func(context.Context, provider.AliyunDriveOptions) (provider.Backend, error) { return memAli, nil })
	factory.SetBaiduPanOpener(func(context.Context, provider.BaiduPanOptions) (provider.Backend, error) { return memBaidu, nil })

	drivers := []provider.DriverType{
		provider.DriverCloud189,
		provider.DriverCloud139,
		provider.DriverPan115,
		provider.DriverAliyunDrive,
		provider.DriverBaiduPan,
	}

	for _, drv := range drivers {
		config := map[string]string{}
		if drv == provider.DriverPan115 {
			config["login_mode"] = provider.Pan115LoginCookie
			config["cookie"] = pan115Cookie
		}
		t.Run(string(drv)+"_direct", func(t *testing.T) {
			b, err := factory.Open(ctx, provider.RemoteSpec{
				ID:         "rem-" + string(drv) + "-direct",
				Driver:     drv,
				Config:     config,
				RemoteRoot: "/sync-root",
			})
			if err != nil {
				t.Fatalf("Factory.Open direct %s: %v", drv, err)
			}
			defer b.Close()

			if _, err := b.Mkdir(ctx, ""); err != nil {
				t.Fatalf("Mkdir root %s: %v", drv, err)
			}
			payload := []byte("hello opensync " + string(drv))
			if _, err := b.Put(ctx, "docs/note.txt", bytes.NewReader(payload), int64(len(payload)), time.Now()); err != nil {
				t.Fatalf("Put %s: %v", drv, err)
			}
			rc, err := b.Open(ctx, "docs/note.txt", 6)
			if err != nil {
				t.Fatalf("Open %s: %v", drv, err)
			}
			got, _ := io.ReadAll(rc)
			_ = rc.Close()
			if string(got) != string(payload[6:]) {
				t.Fatalf("Open offset mismatch for %s: got %q, want %q", drv, string(got), string(payload[6:]))
			}
		})

		t.Run(string(drv)+"_crypt", func(t *testing.T) {
			b, err := factory.Open(ctx, provider.RemoteSpec{
				ID:           "rem-" + string(drv) + "-crypt",
				Driver:       drv,
				Config:       config,
				CryptEnabled: true,
				CryptConfig: map[string]string{
					"password":            "super-secret-pass",
					"password2":           "super-secret-salt",
					"filename_encryption": "standard",
				},
				RemoteRoot: "/encrypted",
			})
			if err != nil {
				t.Fatalf("Factory.Open crypt %s: %v", drv, err)
			}
			defer b.Close()

			if _, err := b.Mkdir(ctx, ""); err != nil {
				t.Fatalf("crypt Mkdir root %s: %v", drv, err)
			}
			plaintext := []byte("encrypted payload for " + string(drv) + " with range seek test 0123456789")
			if _, err := b.Put(ctx, "secret.bin", bytes.NewReader(plaintext), int64(len(plaintext)), time.Now()); err != nil {
				t.Fatalf("crypt Put %s: %v", drv, err)
			}
			rc, err := b.Open(ctx, "secret.bin", 0)
			if err != nil {
				t.Fatalf("crypt Open(0) %s: %v", drv, err)
			}
			gotFull, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil || !bytes.Equal(gotFull, plaintext) {
				t.Fatalf("crypt decrypt mismatch for %s: err=%v got=%q", drv, err, string(gotFull))
			}

			rc2, err := b.Open(ctx, "secret.bin", 10)
			if err != nil {
				t.Fatalf("crypt Open(10) %s: %v", drv, err)
			}
			gotTail, err := io.ReadAll(rc2)
			_ = rc2.Close()
			if err != nil || !bytes.Equal(gotTail, plaintext[10:]) {
				t.Fatalf("crypt seek decrypt mismatch for %s: err=%v got=%q", drv, err, string(gotTail))
			}

			if err := b.Move(ctx, "secret.bin", "moved.bin"); err != nil {
				t.Fatalf("crypt Move %s: %v", drv, err)
			}
			if _, err := b.Stat(ctx, "moved.bin"); err != nil {
				t.Fatalf("crypt Stat after move %s: %v", drv, err)
			}
			if err := b.Delete(ctx, "moved.bin"); err != nil {
				t.Fatalf("crypt Delete %s: %v", drv, err)
			}
		})
	}
}

func TestCloud139CryptInjectsSharedPacerAndTokenExpiry(t *testing.T) {
	ctx := context.Background()
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, nil)

	var (
		mu       sync.Mutex
		captured provider.Cloud139Options
		calls    int
	)
	factory.SetCloud139Opener(func(_ context.Context, opts provider.Cloud139Options) (provider.Backend, error) {
		mu.Lock()
		captured = opts
		calls++
		mu.Unlock()
		return newMemCloudBackend(provider.DriverCloud139), nil
	})

	expiresAt := time.Now().Add(10 * 24 * time.Hour).UTC().Truncate(time.Second)
	backend, err := factory.Open(ctx, provider.RemoteSpec{
		ID:     "cloud139-crypt-pacer",
		Driver: provider.DriverCloud139,
		Config: map[string]string{
			"authorization":    "cGM6YWNjb3VudDp0b2tlbg==",
			"token_expires_at": expiresAt.Format(time.RFC3339),
		},
		CryptEnabled: true,
		CryptConfig:  map[string]string{"password": "test-only-password"},
	})
	if err != nil {
		t.Fatalf("Factory.Open crypt cloud139: %v", err)
	}
	defer backend.Close()

	mu.Lock()
	got := captured
	gotCalls := calls
	mu.Unlock()
	if gotCalls == 0 {
		t.Fatal("cloud139 opener was not called")
	}
	shared := factory.PacerFor("cloud139-crypt-pacer")
	if shared == nil || got.Pacer != shared {
		t.Fatalf("crypt inner client did not receive the shared pacer: got=%p want=%p", got.Pacer, shared)
	}
	if !got.TokenExpiresAt.Equal(expiresAt) {
		t.Fatalf("token expiry not passed to crypt inner client: got=%v want=%v", got.TokenExpiresAt, expiresAt)
	}
	if pacerProvider, ok := backend.(provider.PacerProvider); !ok || pacerProvider.Pacer() != shared {
		t.Fatalf("crypt backend does not expose the shared pacer")
	}
}

func TestPan115FactorySharesPacerForDirectAndCrypt(t *testing.T) {
	ctx := context.Background()
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, nil)

	var (
		mu   sync.Mutex
		seen []*provider.AdaptivePacer
	)
	factory.SetPan115Opener(func(_ context.Context, opts provider.Pan115Options) (provider.Backend, error) {
		mu.Lock()
		seen = append(seen, opts.Pacer)
		mu.Unlock()
		return newMemCloudBackend(provider.DriverPan115), nil
	})

	spec := provider.RemoteSpec{
		ID:           "pan115-shared-pacer",
		Driver:       provider.DriverPan115,
		ProxyURL:     "direct",
		RateLimitQPS: 2,
		Config:       map[string]string{"access_token": "tok"},
	}
	direct, err := factory.Open(ctx, spec)
	if err != nil {
		t.Fatalf("open direct pan115: %v", err)
	}
	defer direct.Close()

	shared := factory.PacerFor(spec.ID)
	if shared == nil {
		t.Fatal("expected factory pacer")
	}

	cryptSpec := spec
	cryptSpec.CryptEnabled = true
	cryptSpec.CryptConfig = map[string]string{"password": "pan115 pacer test password"}
	crypt, err := factory.Open(ctx, cryptSpec)
	if err != nil {
		t.Fatalf("open crypt pan115: %v", err)
	}
	defer crypt.Close()

	mu.Lock()
	got := append([]*provider.AdaptivePacer(nil), seen...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("pan115 opener called %d times, want 2 (direct + crypt)", len(got))
	}
	for i, pacer := range got {
		if pacer == nil || pacer != shared {
			t.Fatalf("opener call %d got pacer %p, want shared %p", i, pacer, shared)
		}
	}
}

func TestAliyunDriveCryptSharesFactoryPacer(t *testing.T) {
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, nil)
	memAli := newMemCloudBackend(provider.DriverAliyunDrive)
	var openerPacer *provider.AdaptivePacer
	factory.SetAliyunDriveOpener(func(_ context.Context, opts provider.AliyunDriveOptions) (provider.Backend, error) {
		openerPacer = opts.Pacer
		return memAli, nil
	})

	backend, err := factory.Open(context.Background(), provider.RemoteSpec{
		ID:           "aliyundrive-crypt-pacer",
		Driver:       provider.DriverAliyunDrive,
		CryptEnabled: true,
		ProxyURL:     "direct",
		RateLimitQPS: 2.5,
		Config:       map[string]string{"access_token": "test-token", "drive_id": "test-drive"},
		CryptConfig:  map[string]string{"password": "aliyundrive crypt pacing test"},
	})
	if err != nil {
		t.Fatalf("open crypt AliyunDrive backend: %v", err)
	}
	defer backend.Close()

	shared := factory.PacerFor("aliyundrive-crypt-pacer")
	if openerPacer == nil || openerPacer != shared {
		t.Fatalf("crypt AliyunDrive opener pacer = %p, want shared factory pacer %p", openerPacer, shared)
	}
	pacerProvider, ok := backend.(provider.PacerProvider)
	if !ok || pacerProvider.Pacer() != shared {
		t.Fatalf("crypt AliyunDrive backend does not expose the shared factory pacer")
	}
}
func TestCloud189DirectAndCryptShareConnectionPacer(t *testing.T) {
	ctx := context.Background()
	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	var (
		mu   sync.Mutex
		seen []*provider.AdaptivePacer
	)
	factory.SetCloud189Opener(func(_ context.Context, opts provider.Cloud189Options) (provider.Backend, error) {
		mu.Lock()
		seen = append(seen, opts.Pacer)
		mu.Unlock()
		return newMemCloudBackend(provider.DriverCloud189), nil
	})

	spec := provider.RemoteSpec{
		ID:     "rem-cloud189-pacer",
		Driver: provider.DriverCloud189,
		Config: map[string]string{},
	}
	direct, err := factory.Open(ctx, spec)
	if err != nil {
		t.Fatalf("open direct: %v", err)
	}
	_ = direct.Close()

	cryptSpec := spec
	cryptSpec.CryptEnabled = true
	cryptSpec.CryptConfig = map[string]string{
		"password":            "pacer-secret",
		"password2":           "pacer-salt",
		"filename_encryption": "standard",
	}
	crypt, err := factory.Open(ctx, cryptSpec)
	if err != nil {
		t.Fatalf("open crypt: %v", err)
	}
	_ = crypt.Close()

	shared := factory.PacerFor(spec.ID)
	if shared == nil {
		t.Fatal("factory did not keep a pacer for the connection")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 2 {
		t.Fatalf("opener saw %d clients, want direct and crypt", len(seen))
	}
	for i, pacer := range seen {
		if pacer != shared {
			t.Fatalf("client %d got pacer %p, want shared %p", i, pacer, shared)
		}
	}
}
