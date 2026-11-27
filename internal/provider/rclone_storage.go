package provider

import (
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/obscure"
)

// ConfigPersistFunc is invoked whenever rclone updates a key in a remote section
// (for example, OAuth token refresh or Quark __puus cookie rotation), receiving
// the section/remote identifier and a snapshot of the full updated key-value map.
type ConfigPersistFunc func(remoteID string, updated map[string]string) error

// SQLiteConfigStorage implements rclone's config.Storage entirely in memory with
// per-section persistence callbacks so zero rclone.conf files are ever touched on disk.
type SQLiteConfigStorage struct {
	mu             sync.RWMutex
	sections       map[string]map[string]string
	callbacks      map[string]ConfigPersistFunc
	defaultPersist ConfigPersistFunc
}

// Compile-time check that *SQLiteConfigStorage satisfies rclone's config.Storage.
var _ config.Storage = (*SQLiteConfigStorage)(nil)

// storageRouter is installed once globally via config.SetData (using sync.Once)
// and forwards all config.Storage operations to the currently active *SQLiteConfigStorage
// without racing on rclone's unsynchronized package-level config variables.
type storageRouter struct {
	mu     sync.RWMutex
	active *SQLiteConfigStorage
}

var _ config.Storage = (*storageRouter)(nil)

var (
	globalStorageOnce    sync.Once
	defaultConfigStorage = NewSQLiteConfigStorage()
	globalStorageRouter  = &storageRouter{active: defaultConfigStorage}
)

func (r *storageRouter) get() *SQLiteConfigStorage {
	r.mu.RLock()
	s := r.active
	r.mu.RUnlock()
	return s
}

func (r *storageRouter) set(s *SQLiteConfigStorage) {
	if s == nil {
		return
	}
	r.mu.Lock()
	r.active = s
	r.mu.Unlock()
}

func (r *storageRouter) GetSectionList() []string              { return r.get().GetSectionList() }
func (r *storageRouter) HasSection(section string) bool        { return r.get().HasSection(section) }
func (r *storageRouter) DeleteSection(section string)          { r.get().DeleteSection(section) }
func (r *storageRouter) GetKeyList(section string) []string    { return r.get().GetKeyList(section) }
func (r *storageRouter) GetValue(sec, key string) (string, bool) { return r.get().GetValue(sec, key) }
func (r *storageRouter) SetValue(sec, key, val string)         { r.get().SetValue(sec, key, val) }
func (r *storageRouter) DeleteKey(sec, key string) bool        { return r.get().DeleteKey(sec, key) }
func (r *storageRouter) Load() error                           { return r.get().Load() }
func (r *storageRouter) Save() error                           { return r.get().Save() }
func (r *storageRouter) Serialize() (string, error)            { return r.get().Serialize() }

// NewSQLiteConfigStorage constructs a new in-memory, mutex-protected SQLiteConfigStorage.
func NewSQLiteConfigStorage() *SQLiteConfigStorage {
	return &SQLiteConfigStorage{
		sections:  make(map[string]map[string]string),
		callbacks: make(map[string]ConfigPersistFunc),
	}
}

// GlobalConfigStorage returns the process-wide singleton SQLiteConfigStorage and
// ensures it is installed into rclone via config.SetData exactly once.
func GlobalConfigStorage() *SQLiteConfigStorage {
	defaultConfigStorage.Install()
	return defaultConfigStorage
}

// Install registers the global in-memory storage router with rclone once via sync.Once
// and routes rclone config lookups/updates to s.
func (s *SQLiteConfigStorage) Install() {
	if s == nil {
		return
	}
	globalStorageRouter.set(s)
	globalStorageOnce.Do(func() {
		// rclone's config.SetData returns early if configPath is empty (e.g. RCLONE_CONFIG=/dev/null).
		// Set a non-empty synthetic path so SetData takes effect; our Load/Save never touch disk.
		if config.GetConfigPath() == "" {
			_ = config.SetConfigPath("/fn-cloudsync-memory-config")
		}
		config.SetData(globalStorageRouter)
		// Prime dataLoaded = true synchronously inside sync.Once to prevent races on rclone globals.
		_ = config.LoadedData()
		// Prime rclone's obscure.cryptBlock synchronously before concurrent goroutines call Obscure/Reveal.
		_, _ = obscure.Obscure("fn-cloudsync-init")
	})
}

// SetDefaultPersist configures an optional fallback persistence callback invoked when a
// section does not have its own section-specific callback registered.
func (s *SQLiteConfigStorage) SetDefaultPersist(fn ConfigPersistFunc) {
	s.mu.Lock()
	s.defaultPersist = fn
	s.mu.Unlock()
}

// SetSection registers or replaces a full remote configuration section in memory without
// firing onPersist. Subsequent rclone mutations via SetValue/DeleteKey will invoke onPersist.
func (s *SQLiteConfigStorage) SetSection(section string, values map[string]string, onPersist ConfigPersistFunc) {
	if section == "" {
		return
	}
	copied := make(map[string]string, len(values))
	for k, v := range values {
		copied[k] = v
	}

	s.mu.Lock()
	s.sections[section] = copied
	if onPersist != nil {
		s.callbacks[section] = onPersist
	} else {
		delete(s.callbacks, section)
	}
	s.mu.Unlock()

	// Evict any cached rclone fs.Fs instances bound to the previous config for this section.
	cache.ClearConfig(section)
}

// GetSection returns a defensive copy of all key-value pairs stored under section.
func (s *SQLiteConfigStorage) GetSection(section string) (map[string]string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sec, ok := s.sections[section]
	if !ok {
		return nil, false
	}
	return cloneStringMap(sec), true
}

// RegisterCryptSection configures a virtual rclone crypt section wrapping targetRemoteSpec
// (e.g. "webdav_1:Photos"). Plaintext password and password2 values are automatically
// obscured with rclone's obscure.Obscure if not already obscured, ensuring 100%
// interoperability with the official rclone CLI.
func (s *SQLiteConfigStorage) RegisterCryptSection(cryptSection, targetRemoteSpec string, cryptCfg map[string]string) error {
	cryptSection = strings.TrimSpace(cryptSection)
	if cryptSection == "" {
		return errors.New("crypt section name must not be empty")
	}
	if targetRemoteSpec == "" {
		return errors.New("crypt target remote spec must not be empty")
	}

	rawPass := cryptCfg["password"]
	if rawPass == "" {
		return errors.New("crypt config requires non-empty password")
	}

	alreadyObscured := strings.EqualFold(strings.TrimSpace(cryptCfg["password_obscured"]), "true")
	var obscuredPass string
	var err error
	if alreadyObscured {
		obscuredPass = rawPass
	} else {
		obscuredPass, err = EnsureObscured(rawPass)
		if err != nil {
			return fmt.Errorf("obscure crypt password: %w", err)
		}
	}

	vals := map[string]string{
		"type":                      "crypt",
		"remote":                    targetRemoteSpec,
		"password":                  obscuredPass,
		"filename_encryption":       "standard",
		"directory_name_encryption": "true",
	}

	if rawPass2 := cryptCfg["password2"]; rawPass2 != "" {
		if alreadyObscured {
			vals["password2"] = rawPass2
		} else {
			obscuredPass2, err := EnsureObscured(rawPass2)
			if err != nil {
				return fmt.Errorf("obscure crypt password2: %w", err)
			}
			vals["password2"] = obscuredPass2
		}
	}

	for k, v := range cryptCfg {
		switch k {
		case "type", "remote", "password", "password2", "password_obscured":
			continue
		default:
			if v != "" {
				vals[k] = v
			}
		}
	}

	s.SetSection(cryptSection, vals, nil)
	return nil
}

// GetSectionList implements config.Storage.
func (s *SQLiteConfigStorage) GetSectionList() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.sections))
	for name := range s.sections {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// HasSection implements config.Storage.
func (s *SQLiteConfigStorage) HasSection(section string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.sections[section]
	return ok
}

// DeleteSection implements config.Storage.
func (s *SQLiteConfigStorage) DeleteSection(section string) {
	s.mu.Lock()
	delete(s.sections, section)
	delete(s.callbacks, section)
	s.mu.Unlock()
	cache.ClearConfig(section)
}

// GetKeyList implements config.Storage.
func (s *SQLiteConfigStorage) GetKeyList(section string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sec, ok := s.sections[section]
	if !ok {
		return nil
	}
	keys := make([]string, 0, len(sec))
	for k := range sec {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// GetValue implements config.Storage.
func (s *SQLiteConfigStorage) GetValue(section string, key string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sec, ok := s.sections[section]
	if !ok {
		return "", false
	}
	val, found := sec[key]
	return val, found
}

// SetValue implements config.Storage. Whenever rclone modifies a key (e.g. token refresh or
// rotated cookie), the registered persistence callback is invoked with a copy of the full section.
func (s *SQLiteConfigStorage) SetValue(section string, key string, value string) {
	if section == "" || key == "" {
		return
	}
	s.mu.Lock()
	sec, ok := s.sections[section]
	if !ok {
		sec = make(map[string]string)
		s.sections[section] = sec
	}
	sec[key] = value
	snapshot := cloneStringMap(sec)
	cb := s.callbacks[section]
	if cb == nil {
		cb = s.defaultPersist
	}
	s.mu.Unlock()

	if cb != nil {
		_ = cb(section, snapshot)
	}
}

// DeleteKey implements config.Storage.
func (s *SQLiteConfigStorage) DeleteKey(section string, key string) bool {
	s.mu.Lock()
	sec, ok := s.sections[section]
	if !ok {
		s.mu.Unlock()
		return false
	}
	if _, exists := sec[key]; !exists {
		s.mu.Unlock()
		return false
	}
	delete(sec, key)
	snapshot := cloneStringMap(sec)
	cb := s.callbacks[section]
	if cb == nil {
		cb = s.defaultPersist
	}
	s.mu.Unlock()

	if cb != nil {
		_ = cb(section, snapshot)
	}
	return true
}

// Load implements config.Storage as an in-memory no-op (never reads disk).
func (s *SQLiteConfigStorage) Load() error {
	return nil
}

// Save implements config.Storage as an in-memory no-op (persistence is driven by SetValue callbacks).
func (s *SQLiteConfigStorage) Save() error {
	return nil
}

// Serialize implements config.Storage by rendering sections in deterministic INI format.
func (s *SQLiteConfigStorage) Serialize() (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	sections := make([]string, 0, len(s.sections))
	for sec := range s.sections {
		sections = append(sections, sec)
	}
	sort.Strings(sections)

	var b strings.Builder
	for i, secName := range sections {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteByte('[')
		b.WriteString(secName)
		b.WriteString("]\n")

		sec := s.sections[secName]
		keys := make([]string, 0, len(sec))
		for k := range sec {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString(k)
			b.WriteString(" = ")
			b.WriteString(sec[k])
			b.WriteByte('\n')
		}
	}
	return b.String(), nil
}

var obscureInitOnce sync.Once

// EnsureObscured obscures val using rclone's obscure.Obscure unless val is already
// a valid rclone-obscured string. Empty strings are returned unchanged.
func EnsureObscured(val string) (string, error) {
	if val == "" {
		return "", nil
	}
	obscureInitOnce.Do(func() {
		_, _ = obscure.Obscure("fn-cloudsync-init")
	})
	if isLikelyObscured(val) {
		return val, nil
	}
	return obscure.Obscure(val)
}

func isLikelyObscured(val string) bool {
	// rclone obscure outputs base64.RawURLEncoding(16-byte IV || AES-CTR(plaintext)).
	// Minimum non-empty payload is 17 bytes => 23 base64url characters.
	if len(val) < 23 {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(val)
	if err != nil || len(decoded) <= 16 {
		return false
	}
	// Require canonical raw-URL base64 representation.
	if base64.RawURLEncoding.EncodeToString(decoded) != val {
		return false
	}
	revealed, err := obscure.Reveal(val)
	if err != nil || revealed == "" || !utf8.ValidString(revealed) {
		return false
	}
	for _, r := range revealed {
		if r == utf8.RuneError || (!unicode.IsPrint(r) && r != '\t') {
			return false
		}
	}
	return true
}

func cloneStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
