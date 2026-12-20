package provider

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
)

const (
	DefaultPikPakAPIBaseURL  = "https://api-drive.mypikpak.com"
	DefaultPikPakAuthBaseURL = "https://user.mypikpak.com"
)

// PikPakOptions carries the credentials and transport settings for a PikPak backend.
type PikPakOptions struct {
	Username       string
	Password       string
	AccessToken    string
	RefreshToken   string
	TokenExpiresAt time.Time
	DeviceID       string
	CaptchaToken   string
	Platform       string
	RootFolderID   string
	UserAgent      string

	HTTPClient            *http.Client
	ProxyURL              string
	InsecureSkipVerify    bool
	RateLimitQPS          float64
	Pacer                 *AdaptivePacer
	Session               *PikPakSession
	SkipCredentialRefresh bool

	// Optional overrides and tuning knobs, primarily for protocol tests.
	APIBaseURL        string
	AuthBaseURL       string
	UploadConcurrency int
	PartSize          int64
	SinglePutCutoff   int64
}

// PikPakToken is a rotated PikPak OAuth token plus the account identifier needed
// for captcha signing.
type PikPakToken struct {
	OAuthToken
	UserID string
}

// PikPakOpener constructs a PikPak Backend from PikPakOptions.
// Registered via RegisterPikPakOpener to keep internal/provider decoupled from
// internal/provider/pikpak without circular imports.
type PikPakOpener func(ctx context.Context, opts PikPakOptions) (Backend, error)

var (
	pikPakOpenerMu sync.RWMutex
	pikPakOpenerFn PikPakOpener
)

// RegisterPikPakOpener registers the global PikPak backend constructor used by
// Factory.Open and the registered rclone "pikpak" fs.Fs backend.
func RegisterPikPakOpener(opener PikPakOpener) {
	pikPakOpenerMu.Lock()
	pikPakOpenerFn = opener
	pikPakOpenerMu.Unlock()
}

// GetPikPakOpener returns the registered PikPak opener, or nil when unset.
func GetPikPakOpener() PikPakOpener {
	pikPakOpenerMu.RLock()
	fn := pikPakOpenerFn
	pikPakOpenerMu.RUnlock()
	return fn
}

func resolvePikPakOpener(opener PikPakOpener) (PikPakOpener, error) {
	if opener == nil {
		opener = GetPikPakOpener()
	}
	if opener == nil {
		return nil, errors.New("pikpak backend opener is not registered: call provider.RegisterPikPakOpener first")
	}
	return opener, nil
}

// NewPikPakDeviceID returns a stable md5(seed) device ID, or a random 32-byte
// hex ID when no seed is available.
func NewPikPakDeviceID(seed string) string {
	if seed = strings.TrimSpace(seed); seed != "" {
		sum := md5.Sum([]byte(seed))
		return hex.EncodeToString(sum[:])
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	sum := md5.Sum([]byte(time.Now().UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(sum[:])
}

// PikPakSession coordinates rotating credentials and captcha tokens across all
// backend instances opened for the same saved connection revision.
type PikPakSession struct {
	mu             sync.Mutex
	persistMu      sync.Mutex
	token          PikPakToken
	deviceID       string
	captchaToken   string
	captchaExpiry  time.Time
	persist        func(map[string]string) error
	pendingPersist map[string]string
	refreshing     bool
	refreshDone    chan struct{}
	lastRefreshErr error
	refreshSeq     uint64
}

// NewPikPakSession constructs a shared PikPak credential session.
func NewPikPakSession(token PikPakToken, deviceID string, persist func(map[string]string) error) *PikPakSession {
	token.AccessToken = strings.TrimSpace(token.AccessToken)
	token.RefreshToken = strings.TrimSpace(token.RefreshToken)
	token.UserID = strings.TrimSpace(token.UserID)
	return &PikPakSession{
		token:    token,
		deviceID: strings.TrimSpace(deviceID),
		persist:  persist,
	}
}

// DeviceID returns the stable device ID used by this session.
func (s *PikPakSession) DeviceID() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deviceID
}

// SetDeviceID initialises a generated device ID so it is persisted with the
// next credential rotation.
func (s *PikPakSession) SetDeviceID(deviceID string) {
	if s == nil {
		return
	}
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return
	}
	s.mu.Lock()
	s.deviceID = deviceID
	s.mu.Unlock()
}

// Snapshot returns the current credentials for diagnostics and verification.
func (s *PikPakSession) Snapshot() PikPakToken {
	if s == nil {
		return PikPakToken{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

// Captcha returns the cached captcha token and its expiry, if known.
func (s *PikPakSession) Captcha() (string, time.Time) {
	if s == nil {
		return "", time.Time{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.captchaToken, s.captchaExpiry
}

// SetCaptcha stores and persists a refreshed captcha token.
func (s *PikPakSession) SetCaptcha(token string, expiry time.Time) error {
	if s == nil {
		return nil
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.captchaToken = token
	s.captchaExpiry = expiry
	if s.persist != nil {
		changes := map[string]string{"captcha_token": token}
		if s.deviceID != "" {
			changes["device_id"] = s.deviceID
		}
		if err := s.persist(changes); err != nil {
			return fmt.Errorf("保存 PikPak 验证码令牌: %w", err)
		}
	}
	return nil
}

// InvalidateCaptcha forces the next request to obtain a fresh captcha token.
func (s *PikPakSession) InvalidateCaptcha() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.captchaToken = ""
	s.captchaExpiry = time.Time{}
	s.mu.Unlock()
}

func (s *PikPakSession) retryPendingPersist() error {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	s.mu.Lock()
	if len(s.pendingPersist) == 0 || s.persist == nil {
		s.mu.Unlock()
		return nil
	}
	snapshot := cloneStringMap(s.pendingPersist)
	persist := s.persist
	s.mu.Unlock()
	if err := persist(snapshot); err != nil {
		return fmt.Errorf("保存 PikPak 续期凭据: %w", err)
	}
	s.mu.Lock()
	if mapsEqual(s.pendingPersist, snapshot) {
		s.pendingPersist = nil
	}
	s.mu.Unlock()
	return nil
}

// AccessToken renews expired or rejected credentials. Concurrent callers wait
// for a single rotation and reuse its result across tasks.
func (s *PikPakSession) AccessToken(
	ctx context.Context,
	rejected string,
	skipRefresh bool,
	refresh func(context.Context, string) (PikPakToken, error),
) (string, error) {
	if s == nil {
		return "", fmt.Errorf("%w: PikPak 凭据会话未初始化", ErrAuthExpired)
	}
	waited := false
	waitedSeq := uint64(0)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		s.mu.Lock()
		now := time.Now()
		valid := s.token.AccessToken != "" && s.token.AccessToken != strings.TrimSpace(rejected) &&
			(s.token.Expiry.IsZero() || now.Add(30*time.Second).Before(s.token.Expiry))
		if skipRefresh {
			token := s.token.AccessToken
			s.mu.Unlock()
			if valid {
				return token, nil
			}
			return "", fmt.Errorf("%w: PikPak 需要先刷新凭据后重新测试代理", ErrAuthExpired)
		}
		hasPending := len(s.pendingPersist) > 0 && s.persist != nil
		if valid {
			token := s.token.AccessToken
			s.mu.Unlock()
			if hasPending {
				if err := s.retryPendingPersist(); err != nil {
					return "", err
				}
			}
			return token, nil
		}
		if s.refreshing {
			done := s.refreshDone
			seq := s.refreshSeq
			s.mu.Unlock()
			select {
			case <-done:
				waited = true
				waitedSeq = seq
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		if waited && waitedSeq == s.refreshSeq && s.lastRefreshErr != nil {
			err := s.lastRefreshErr
			s.mu.Unlock()
			return "", err
		}
		refreshToken := s.token.RefreshToken
		s.refreshing = true
		s.refreshSeq++
		s.lastRefreshErr = nil
		done := make(chan struct{})
		s.refreshDone = done
		s.mu.Unlock()

		if hasPending {
			if err := s.retryPendingPersist(); err != nil {
				s.mu.Lock()
				s.lastRefreshErr = err
				s.refreshing = false
				close(done)
				s.mu.Unlock()
				return "", err
			}
		}

		var (
			token      PikPakToken
			refreshErr error
			panicked   = true
		)
		func() {
			defer func() {
				if panicked {
					s.mu.Lock()
					s.lastRefreshErr = nil
					s.refreshing = false
					close(done)
					s.mu.Unlock()
				}
			}()
			token, refreshErr = refresh(ctx, refreshToken)
			panicked = false
		}()

		var persistErr error
		var accessToken string
		if refreshErr == nil {
			token.AccessToken = strings.TrimSpace(token.AccessToken)
			token.RefreshToken = strings.TrimSpace(token.RefreshToken)
			token.UserID = strings.TrimSpace(token.UserID)
			if token.AccessToken == "" {
				refreshErr = fmt.Errorf("%w: PikPak 返回了空的 Access Token", ErrAuthExpired)
			} else {
				s.mu.Lock()
				if token.RefreshToken == "" {
					token.RefreshToken = s.token.RefreshToken
				}
				if token.UserID == "" {
					token.UserID = s.token.UserID
				}
				s.token = token
				accessToken = token.AccessToken
				hasPersist := s.persist != nil
				if hasPersist {
					changes := map[string]string{
						"access_token":     token.AccessToken,
						"refresh_token":    token.RefreshToken,
						"token_expires_at": "",
					}
					if !token.Expiry.IsZero() {
						changes["token_expires_at"] = token.Expiry.UTC().Format(time.RFC3339)
					}
					if token.UserID != "" {
						changes["user_id"] = token.UserID
					}
					if s.deviceID != "" {
						changes["device_id"] = s.deviceID
					}
					s.pendingPersist = changes
				}
				s.mu.Unlock()
				if hasPersist {
					persistErr = s.retryPendingPersist()
				}
			}
		}

		s.mu.Lock()
		switch {
		case refreshErr != nil && (errors.Is(refreshErr, context.Canceled) || errors.Is(refreshErr, context.DeadlineExceeded)):
			s.lastRefreshErr = nil
		case refreshErr != nil:
			s.lastRefreshErr = refreshErr
		default:
			s.lastRefreshErr = persistErr
		}
		s.refreshing = false
		close(done)
		s.mu.Unlock()
		if refreshErr != nil {
			return "", refreshErr
		}
		if persistErr != nil {
			return "", persistErr
		}
		return accessToken, nil
	}
}

func pikPakOptionsFromConfig(get func(string) string) PikPakOptions {
	platform := strings.TrimSpace(get("platform"))
	if platform == "" {
		platform = "web"
	}
	return PikPakOptions{
		Username:              firstNonEmptyPikPak(get("username"), get("user")),
		Password:              firstNonEmptyPikPakRaw(get("password"), get("pass")),
		AccessToken:           strings.TrimSpace(get("access_token")),
		RefreshToken:          strings.TrimSpace(get("refresh_token")),
		TokenExpiresAt:        parseRFC3339Loose(get("token_expires_at")),
		DeviceID:              strings.TrimSpace(get("device_id")),
		CaptchaToken:          strings.TrimSpace(get("captcha_token")),
		Platform:              platform,
		RootFolderID:          strings.TrimSpace(get("root_folder_id")),
		UserAgent:             strings.TrimSpace(get("user_agent")),
		APIBaseURL:            strings.TrimSpace(get("api_base_url")),
		AuthBaseURL:           strings.TrimSpace(get("auth_base_url")),
		RateLimitQPS:          parsePositiveFloat(get("rate_limit_qps")),
		ProxyURL:              strings.TrimSpace(get("proxy_url")),
		InsecureSkipVerify:    parseBoolFlag(get("insecure_skip_verify")),
		UploadConcurrency:     parsePositiveInt(get("upload_concurrency")),
		PartSize:              parsePositiveInt64(get("part_size")),
		SinglePutCutoff:       parsePositiveInt64(get("single_put_cutoff")),
		SkipCredentialRefresh: parseBoolFlag(get("skip_credential_refresh")),
	}
}

func firstNonEmptyPikPak(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func firstNonEmptyPikPakRaw(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func parseRFC3339Loose(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed.UTC()
	}
	if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
		return parsed.UTC()
	}
	return time.Time{}
}

// ValidatePikPakConfig validates the credentials and metadata needed to open PikPak.
func ValidatePikPakConfig(config map[string]string) error {
	get := func(key string) string { return strings.TrimSpace(config[key]) }
	username := firstNonEmptyPikPak(get("username"), get("user"))
	password := firstNonEmptyPikPakRaw(config["password"], config["pass"])
	refreshToken := get("refresh_token")
	accessToken := get("access_token")
	switch {
	case refreshToken != "" || accessToken != "":
	case username != "" && password != "":
	case username != "" || password != "":
		return errors.New("PikPak 用户名和密码必须同时填写")
	default:
		return errors.New("请填写 PikPak Refresh Token、Access Token，或用户名和密码")
	}
	platform := strings.ToLower(get("platform"))
	if platform == "" {
		platform = "web"
	}
	switch platform {
	case "web", "android", "pc":
	default:
		return fmt.Errorf("不支持的 PikPak platform %q（可选 web、android、pc）", platform)
	}
	if deviceID := get("device_id"); deviceID != "" && len(deviceID) != 32 {
		return errors.New("PikPak device_id 必须是 32 个字符")
	}
	if err := ValidatePikPakRootFolderID(get("root_folder_id")); err != nil {
		return err
	}
	return nil
}

// ValidatePikPakRootFolderID validates the single folder ID used as a PikPak
// connection root. PikPak IDs are opaque values and cannot contain path
// separators or the special path segments rejected by ValidRelativePath.
func ValidatePikPakRootFolderID(raw string) error {
	root := strings.TrimSpace(raw)
	if root == "" {
		return nil
	}
	if !ValidRelativePath(root) || strings.Contains(root, "/") {
		return errors.New("PikPak root_folder_id 包含无效字符")
	}
	return nil
}

type pikpakRemoteSession struct {
	revision int64
	session  *PikPakSession
}

func (f *Factory) pikpakSession(spec RemoteSpec) *PikPakSession {
	rid := strings.TrimSpace(spec.ID)
	opts := pikPakOptionsFromConfig(func(key string) string { return spec.Config[key] })
	deviceID := opts.DeviceID
	if deviceID == "" {
		deviceID = NewPikPakDeviceID(opts.Username)
	}
	if spec.SkipCredentialRefresh || rid == "" {
		return NewPikPakSession(PikPakToken{
			OAuthToken: OAuthToken{
				AccessToken:  opts.AccessToken,
				RefreshToken: opts.RefreshToken,
				Expiry:       opts.TokenExpiresAt,
			},
			UserID: strings.TrimSpace(spec.Config["user_id"]),
		}, deviceID, nil)
	}
	f.pikpakMu.Lock()
	defer f.pikpakMu.Unlock()
	saved := f.pikpakSessions[rid]
	if saved.session != nil && saved.revision == spec.Revision {
		return saved.session
	}
	var persist func(map[string]string) error
	if f.onConfigPersist != nil {
		persist = NewCredentialUpdater(spec, f.onConfigPersist)
	}
	session := NewPikPakSession(PikPakToken{
		OAuthToken: OAuthToken{
			AccessToken:  opts.AccessToken,
			RefreshToken: opts.RefreshToken,
			Expiry:       opts.TokenExpiresAt,
		},
		UserID: strings.TrimSpace(spec.Config["user_id"]),
	}, deviceID, persist)
	if saved.session == nil || saved.revision < spec.Revision {
		if f.pikpakSessions == nil {
			f.pikpakSessions = make(map[string]pikpakRemoteSession)
		}
		f.pikpakSessions[rid] = pikpakRemoteSession{revision: spec.Revision, session: session}
	}
	return session
}

func (f *Factory) openDirectPikPak(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
) (Backend, error) {
	opener, err := resolvePikPakOpener(f.pikpakOpener)
	if err != nil {
		return nil, err
	}
	opts := pikPakOptionsFromConfig(func(key string) string { return spec.Config[key] })
	opts.ProxyURL = effectiveProxy
	opts.InsecureSkipVerify = insecureSkipVerify
	opts.RateLimitQPS = EffectiveQPS(spec)
	opts.Pacer = pacer
	opts.Session = f.pikpakSession(spec)
	opts.SkipCredentialRefresh = spec.SkipCredentialRefresh
	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func newPikPakFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	openers := globalStorageRouter.openersFor(name)
	opener, err := resolvePikPakOpener(openers.pikpak)
	if err != nil {
		return nil, err
	}
	get := func(key string) string {
		value, _ := m.Get(key)
		return value
	}
	opts := pikPakOptionsFromConfig(get)
	opts.Pacer = openers.pacer
	if ci := fs.GetConfig(ctx); ci != nil {
		if opts.ProxyURL == "" {
			opts.ProxyURL = ci.HTTPProxy
		}
		opts.InsecureSkipVerify = opts.InsecureSkipVerify || ci.InsecureSkipVerify
	}
	opts.Session = openers.pikpakSession
	if opts.Session == nil {
		deviceID := opts.DeviceID
		if deviceID == "" {
			deviceID = NewPikPakDeviceID(opts.Username)
		}
		var persist func(map[string]string) error
		if !opts.SkipCredentialRefresh {
			persist = openers.persist
			if persist == nil {
				persist = func(changes map[string]string) error {
					for key, value := range changes {
						m.Set(key, value)
					}
					return nil
				}
			}
		}
		opts.Session = NewPikPakSession(PikPakToken{
			OAuthToken: OAuthToken{
				AccessToken:  opts.AccessToken,
				RefreshToken: opts.RefreshToken,
				Expiry:       opts.TokenExpiresAt,
			},
			UserID: strings.TrimSpace(get("user_id")),
		}, deviceID, persist)
	}
	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, err
	}
	return wrapBackendAsFs(ctx, DriverPikPak, name, root, backend, hash.Set(hash.MD5))
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:        string(DriverPikPak),
		Description: "PikPak (opensync native backend)",
		NewFs:       newPikPakFs,
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{Name: "username", Help: "PikPak username (phone or email)."},
			{Name: "password", Help: "PikPak password.", IsPassword: true},
			{Name: "refresh_token", Help: "PikPak OAuth refresh token (recommended).", Sensitive: true},
			{Name: "access_token", Help: "PikPak OAuth access token.", Sensitive: true},
			{Name: "token_expires_at", Help: "RFC3339 access token expiry.", Advanced: true},
			{Name: "user_id", Help: "PikPak account user ID.", Advanced: true},
			{Name: "device_id", Help: "32-character PikPak device ID.", Advanced: true, Sensitive: true},
			{Name: "captcha_token", Help: "PikPak captcha token.", Advanced: true, Sensitive: true},
			{Name: "platform", Help: "PikPak client profile: web, android, or pc.", Advanced: true},
			{Name: "root_folder_id", Help: "PikPak root folder ID. Leave empty for the drive root.", Advanced: true},
			{Name: "user_agent", Help: "Override the PikPak HTTP User-Agent.", Advanced: true},
			{Name: "rate_limit_qps", Help: "PikPak API requests per second.", Advanced: true},
			{Name: "upload_concurrency", Help: "PikPak OSS multipart upload concurrency.", Advanced: true},
			{Name: "part_size", Help: "PikPak OSS multipart part size in bytes.", Advanced: true},
			{Name: "single_put_cutoff", Help: "PikPak single PUT cutoff in bytes.", Advanced: true},
			{Name: "skip_credential_refresh", Help: "Do not refresh an expired access token.", Advanced: true},
			{Name: "proxy_url", Help: "Per-remote proxy URL or direct.", Advanced: true},
			{Name: "insecure_skip_verify", Help: "Skip TLS certificate verification.", Advanced: true},
			{Name: "api_base_url", Help: "Override the PikPak Drive API base URL (testing).", Advanced: true},
			{Name: "auth_base_url", Help: "Override the PikPak auth API base URL (testing).", Advanced: true},
		},
	})
}
