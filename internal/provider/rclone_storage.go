package provider

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/obscure"
)

// ConfigPersistFunc is invoked whenever rclone updates a key in a remote section
// (for example, OAuth token refresh or Quark __puus cookie rotation), receiving
// the section/remote identifier and a snapshot of the full updated key-value map.
// Calls for the same section are serialized. A callback must not modify its section.
type ConfigPersistFunc func(remoteID string, updated map[string]string) error

// SQLiteConfigStorage implements rclone's config.Storage entirely in memory with
// per-section persistence callbacks so zero rclone.conf files are ever touched on disk.
type SQLiteConfigStorage struct {
	mu             sync.RWMutex
	sections       map[string]*rcloneConfigSection
	defaultPersist ConfigPersistFunc
}

type rcloneConfigSection struct {
	storage *SQLiteConfigStorage
	writeMu sync.Mutex
	values  map[string]string
	persist ConfigPersistFunc
	openers rcloneOpeners
}

type rcloneOpeners struct {
	pacer           *AdaptivePacer
	persist         func(map[string]string) error
	nutstore        *nutstoreBackend
	quark           QuarkOpener
	pan123          Pan123Opener
	cloud189        Cloud189Opener
	cloud139        Cloud139Opener
	wopan           WopanOpener
	wopanSession    *WopanSession
	pan115          Pan115Opener
	aliyundrive     AliyunDriveOpener
	baidupan        BaiduPanOpener
	baidupanSession *BaiduPanSession
	huaweidrive     func() (Backend, error)
	wps             WPSOpener
	xunlei          XunleiOpener
	guangyapan      GuangYaPanOpener
	s3              S3Opener
	pikpak          PikPakOpener
	pikpakSession   *PikPakSession
}

// Compile-time check that *SQLiteConfigStorage satisfies rclone's config.Storage.
var _ config.Storage = (*SQLiteConfigStorage)(nil)

// storageRouter is installed once globally via config.SetData. Live section
// names identify the storage that owns each rclone backend's configuration.
type storageRouter struct {
	mu       sync.RWMutex
	sections map[string]*rcloneConfigSection
}

var _ config.Storage = (*storageRouter)(nil)

var (
	globalStorageOnce    sync.Once
	defaultConfigStorage = NewSQLiteConfigStorage()
	globalStorageRouter  = &storageRouter{sections: make(map[string]*rcloneConfigSection)}
)

func (r *storageRouter) section(name string) *rcloneConfigSection {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sections[name]
}

func (r *storageRouter) openersFor(name string) rcloneOpeners {
	// rclone appends a {hash} suffix to backend names when options are overridden.
	name, _, _ = strings.Cut(name, "{")
	if section := r.section(name); section != nil {
		return section.openers
	}
	return rcloneOpeners{}
}

func (r *storageRouter) GetSectionList() []string {
	r.mu.RLock()
	names := make([]string, 0, len(r.sections))
	for name := range r.sections {
		names = append(names, name)
	}
	r.mu.RUnlock()
	sort.Strings(names)
	return names
}

func (r *storageRouter) HasSection(name string) bool { return r.section(name) != nil }

func (r *storageRouter) DeleteSection(name string) {
	if sec := r.section(name); sec != nil {
		sec.storage.deleteSection(name, sec)
	}
}

func (r *storageRouter) GetKeyList(name string) []string {
	if sec := r.section(name); sec != nil {
		return sec.storage.GetKeyList(name)
	}
	return nil
}

func (r *storageRouter) GetValue(name, key string) (string, bool) {
	if sec := r.section(name); sec != nil {
		return sec.storage.GetValue(name, key)
	}
	return "", false
}

func (r *storageRouter) SetValue(name, key, val string) {
	if sec := r.section(name); sec != nil {
		sec.storage.updateValue(name, sec, key, val, false)
	}
}

func (r *storageRouter) DeleteKey(name, key string) bool {
	if sec := r.section(name); sec != nil {
		return sec.storage.updateValue(name, sec, key, "", true)
	}
	return false
}

func (r *storageRouter) Load() error { return nil }
func (r *storageRouter) Save() error { return nil }

func (r *storageRouter) Serialize() (string, error) {
	return serializeConfigSections(r.GetSectionList(), func(name string) (map[string]string, bool) {
		if sec := r.section(name); sec != nil {
			return sec.storage.GetSection(name)
		}
		return nil, false
	}), nil
}

// NewSQLiteConfigStorage constructs a new in-memory, mutex-protected SQLiteConfigStorage.
func NewSQLiteConfigStorage() *SQLiteConfigStorage {
	return &SQLiteConfigStorage{
		sections: make(map[string]*rcloneConfigSection),
	}
}

// GlobalConfigStorage returns the process-wide singleton SQLiteConfigStorage and
// ensures it is installed into rclone via config.SetData exactly once.
func GlobalConfigStorage() *SQLiteConfigStorage {
	defaultConfigStorage.Install()
	return defaultConfigStorage
}

// Install registers the in-memory storage router with rclone once per process.
func (s *SQLiteConfigStorage) Install() {
	if s == nil {
		return
	}
	globalStorageOnce.Do(func() {
		// rclone's config.SetData returns early if configPath is empty (e.g. RCLONE_CONFIG=/dev/null).
		// Set a non-empty synthetic path so SetData takes effect; our Load/Save never touch disk.
		if config.GetConfigPath() == "" {
			_ = config.SetConfigPath("/opensync-memory-config")
		}
		config.SetData(globalStorageRouter)
		// Prime dataLoaded = true synchronously inside sync.Once to prevent races on rclone globals.
		_ = config.LoadedData()
		// Prime rclone's obscure.cryptBlock synchronously before concurrent goroutines call Obscure/Reveal.
		obscureInitOnce.Do(func() {
			_, _ = obscure.Obscure("opensync-init")
		})
	})
}

// SetDefaultPersist configures an optional fallback persistence callback invoked when a
// section does not have its own section-specific callback registered.
func (s *SQLiteConfigStorage) SetDefaultPersist(fn ConfigPersistFunc) {
	s.mu.Lock()
	s.defaultPersist = fn
	s.mu.Unlock()
}

// SetSection registers a full remote configuration section in memory. A section
// name may belong to only one storage. Subsequent writes invoke onPersist.
func (s *SQLiteConfigStorage) SetSection(section string, values map[string]string, onPersist ConfigPersistFunc) error {
	return s.setSection(section, values, onPersist, rcloneOpeners{})
}

func (s *SQLiteConfigStorage) setSection(section string, values map[string]string, onPersist ConfigPersistFunc, openers rcloneOpeners) error {
	if section == "" {
		return errors.New("rclone section name must not be empty")
	}
	entry := &rcloneConfigSection{storage: s, values: cloneStringMap(values), persist: onPersist, openers: openers}
	for {
		previous := s.section(section)
		if previous != nil {
			previous.writeMu.Lock()
		}
		s.mu.Lock()
		globalStorageRouter.mu.Lock()
		current := globalStorageRouter.sections[section]
		registered := current == previous
		if registered {
			s.sections[section] = entry
			globalStorageRouter.sections[section] = entry
		}
		globalStorageRouter.mu.Unlock()
		s.mu.Unlock()
		if previous != nil {
			previous.writeMu.Unlock()
		}
		if registered {
			// Eviction can call the backend's Shutdown, so no section lock is held here.
			cache.ClearConfig(section)
			return nil
		}
		if current != nil && current.storage != s {
			return fmt.Errorf("rclone section %q belongs to another storage", section)
		}
	}
}

// GetSection returns a defensive copy of all key-value pairs stored under section.
func (s *SQLiteConfigStorage) GetSection(section string) (map[string]string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sec, ok := s.sections[section]
	if !ok {
		return nil, false
	}
	return cloneStringMap(sec.values), true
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
	vals, err := CryptSectionValues(targetRemoteSpec, cryptCfg)
	if err != nil {
		return err
	}
	return s.SetSection(cryptSection, vals, nil)
}

// CryptSectionValues builds the exact rclone crypt section OpenSync uses for
// targetRemoteSpec. Plaintext password/password2 values are obscured, so the
// result can be written verbatim into an official rclone.conf.
func CryptSectionValues(targetRemoteSpec string, cryptCfg map[string]string) (map[string]string, error) {
	if targetRemoteSpec == "" {
		return nil, errors.New("crypt target remote spec must not be empty")
	}

	rawPass := cryptCfg["password"]
	if rawPass == "" {
		return nil, errors.New("crypt config requires non-empty password")
	}

	alreadyObscured := strings.EqualFold(strings.TrimSpace(cryptCfg["password_obscured"]), "true")
	var obscuredPass string
	var err error
	if alreadyObscured {
		obscuredPass = rawPass
	} else {
		obscuredPass, err = EnsureObscured(rawPass)
		if err != nil {
			return nil, fmt.Errorf("obscure crypt password: %w", err)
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
				return nil, fmt.Errorf("obscure crypt password2: %w", err)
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
	return vals, nil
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
	s.deleteSection(section, s.section(section))
}

func (s *SQLiteConfigStorage) deleteSection(section string, entry *rcloneConfigSection) {
	if entry == nil {
		return
	}
	entry.writeMu.Lock()
	s.mu.Lock()
	if s.sections[section] != entry {
		s.mu.Unlock()
		entry.writeMu.Unlock()
		return
	}
	globalStorageRouter.mu.Lock()
	delete(s.sections, section)
	delete(globalStorageRouter.sections, section)
	globalStorageRouter.mu.Unlock()
	s.mu.Unlock()
	entry.writeMu.Unlock()
	cache.ClearConfig(section)
}

func (s *SQLiteConfigStorage) section(name string) *rcloneConfigSection {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sections[name]
}

// GetKeyList implements config.Storage.
func (s *SQLiteConfigStorage) GetKeyList(section string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sec, ok := s.sections[section]
	if !ok {
		return nil
	}
	keys := make([]string, 0, len(sec.values))
	for k := range sec.values {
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
	val, found := sec.values[key]
	return val, found
}

// SetValue updates a registered section. Unknown names are ignored so late
// credential refreshes cannot recreate a closed backend's configuration.
func (s *SQLiteConfigStorage) SetValue(section string, key string, value string) {
	s.updateValue(section, s.section(section), key, value, false)
}

// SetValues atomically updates multiple keys in a registered section and
// invokes the persistence callback once, propagating any error it returns.
func (s *SQLiteConfigStorage) SetValues(section string, changes map[string]string) error {
	if len(changes) == 0 {
		return nil
	}
	entry := s.section(section)
	if entry == nil {
		return nil
	}
	entry.writeMu.Lock()
	defer entry.writeMu.Unlock()
	s.mu.Lock()
	if s.sections[section] != entry {
		s.mu.Unlock()
		return nil
	}
	changed := false
	for k, v := range changes {
		if k == "" {
			continue
		}
		entry.values[k] = v
		changed = true
	}
	if !changed {
		s.mu.Unlock()
		return nil
	}
	cb := entry.persist
	if cb == nil {
		cb = s.defaultPersist
	}
	var snapshot map[string]string
	if cb != nil {
		snapshot = cloneStringMap(entry.values)
	}
	s.mu.Unlock()

	if cb != nil {
		return cb(section, snapshot)
	}
	return nil
}

// DeleteKey implements config.Storage.
func (s *SQLiteConfigStorage) DeleteKey(section string, key string) bool {
	return s.updateValue(section, s.section(section), key, "", true)
}

func (s *SQLiteConfigStorage) updateValue(section string, entry *rcloneConfigSection, key, value string, remove bool) bool {
	if entry == nil || key == "" {
		return false
	}
	// Keep updates and their persistence in order without blocking other sections.
	entry.writeMu.Lock()
	defer entry.writeMu.Unlock()
	s.mu.Lock()
	if s.sections[section] != entry {
		s.mu.Unlock()
		return false
	}
	if remove {
		if _, exists := entry.values[key]; !exists {
			s.mu.Unlock()
			return false
		}
		delete(entry.values, key)
	} else {
		entry.values[key] = value
	}
	cb := entry.persist
	if cb == nil {
		cb = s.defaultPersist
	}
	var snapshot map[string]string
	if cb != nil {
		snapshot = cloneStringMap(entry.values)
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
	return serializeConfigSections(s.GetSectionList(), s.GetSection), nil
}

func serializeConfigSections(sections []string, getSection func(string) (map[string]string, bool)) string {
	var b strings.Builder
	for _, secName := range sections {
		sec, ok := getSection(secName)
		if !ok {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteByte('[')
		b.WriteString(secName)
		b.WriteString("]\n")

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
	return b.String()
}

var obscureInitOnce sync.Once

// EnsureObscured obscures plaintext val using rclone's obscure.Obscure.
// Empty strings are returned unchanged. Callers that already hold an obscured
// value (for example CryptConfig with password_obscured == "true") must skip
// calling EnsureObscured.
func EnsureObscured(val string) (string, error) {
	if val == "" {
		return "", nil
	}
	obscureInitOnce.Do(func() {
		_, _ = obscure.Obscure("opensync-init")
	})
	return obscure.Obscure(val)
}

func cloneStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
