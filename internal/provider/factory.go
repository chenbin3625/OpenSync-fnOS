package provider

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/rclone/rclone/backend/crypt"
	"github.com/rclone/rclone/backend/drive"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"

	"github.com/chenbin3625/OpenSync-fnOS/internal/compression"
)

// RemoteSpec describes everything needed to open a configured cloud storage Backend,
// optionally scoped to RemoteRoot and/or wrapped with rclone client-side crypt encryption.
type RemoteSpec struct {
	ID           string
	Revision     int64
	Driver       DriverType
	Config       map[string]string
	ProxyURL     string
	CryptEnabled bool
	CryptConfig  map[string]string
	// CompressionEnabled wraps the remote with rclone's compress backend after
	// any crypt wrapper so plaintext is compressed before it is encrypted.
	CompressionEnabled bool
	CompressionMode    string
	CompressionLevel   int
	RateLimitQPS       float64
	RemoteRoot         string // task-specific remote path prefix, e.g. "/Photos"
	// ResolvedProxyURL fixes the effective proxy for this operation, including an empty value.
	ResolvedProxyURL *string
	// SkipCredentialRefresh lets a read-only connectivity probe use the current Huawei token.
	SkipCredentialRefresh bool
}

// CredentialPersistFunc updates selected credentials against the version and values that produced them.
type CredentialPersistFunc func(id string, revision int64, expected, changes map[string]string) error

// Factory constructs provider.Backend instances backed by SQLiteConfigStorage,
// per-remote proxy resolution, rclone crypt wrapping, and Delta API clients.
type Factory struct {
	storage            *SQLiteConfigStorage
	globalProxyFunc    func(context.Context) string
	onConfigPersist    CredentialPersistFunc
	quarkOpener        QuarkOpener
	pan123Opener       Pan123Opener
	cloud189Opener     Cloud189Opener
	cloud139Opener     Cloud139Opener
	wopanOpener        WopanOpener
	pan115Opener       Pan115Opener
	aliyundriveOpener  AliyunDriveOpener
	baidupanOpener     BaiduPanOpener
	wpsOpener          WPSOpener
	xunleiOpener       XunleiOpener
	guangyapanOpener   GuangYaPanOpener
	pikpakOpener       PikPakOpener
	s3Opener           S3Opener
	huaweiEndpoints    huaweiDriveEndpoints
	huaweiMu           sync.Mutex
	huaweiCredentials  map[string]*huaweiDriveCredentials
	rcloneOpen         func(context.Context, string) (fs.Fs, error)
	pcloudTokenFetcher func(context.Context, string, string, string, string, bool) (string, error)
	boxJWTTokenFunc    func(context.Context, string, map[string]string) (string, error)
	boxJWTMu           sync.Mutex
	boxJWTTokens       map[string]boxJWTCacheEntry

	pacerMu        sync.Mutex
	pacers         map[string]remotePacer
	nutstorePacers map[nutstoreAccount]*nutstoreAccountPacer

	wopanMu       sync.Mutex
	wopanSessions map[string]wopanRemoteSession

	baidupanMu       sync.Mutex
	baidupanSessions map[string]baidupanRemoteSession

	wpsMu       sync.Mutex
	wpsSessions map[string]wpsRemoteSession

	pikpakMu       sync.Mutex
	pikpakSessions map[string]pikpakRemoteSession
}

type remotePacer struct {
	pacer    *AdaptivePacer
	nutstore bool
}

type boxJWTCacheEntry struct {
	token     string
	expiresAt time.Time
}

// NewFactory creates a Backend Factory sharing storage (defaults to GlobalConfigStorage when nil),
// optional global proxy resolver, and credential persistence callback.
func NewFactory(
	storage *SQLiteConfigStorage,
	globalProxyFunc func(context.Context) string,
	onConfigPersist CredentialPersistFunc,
) *Factory {
	if storage == nil {
		storage = GlobalConfigStorage()
	} else {
		storage.Install()
	}
	return &Factory{
		storage:            storage,
		globalProxyFunc:    globalProxyFunc,
		onConfigPersist:    onConfigPersist,
		pacers:             make(map[string]remotePacer),
		rcloneOpen:         fs.NewFs,
		pcloudTokenFetcher: fetchPCloudAuthToken,
		boxJWTTokens:       make(map[string]boxJWTCacheEntry),
	}
}

// PacerFor returns the shared account-level AdaptivePacer for remoteID, or nil if none exists yet.
func (f *Factory) PacerFor(remoteID string) *AdaptivePacer {
	if f == nil {
		return nil
	}
	f.pacerMu.Lock()
	defer f.pacerMu.Unlock()
	return f.pacers[strings.TrimSpace(remoteID)].pacer
}

// EffectiveQPS applies the connection override, legacy config, and driver default in order.
func EffectiveQPS(spec RemoteSpec) float64 {
	qps := spec.RateLimitQPS
	if qps <= 0 || math.IsNaN(qps) || math.IsInf(qps, 0) {
		qps = 0
		if raw := strings.TrimSpace(spec.Config["rate_limit_qps"]); raw != "" {
			if parsed, err := strconv.ParseFloat(raw, 64); err == nil && parsed > 0 && !math.IsInf(parsed, 0) {
				qps = parsed
			}
		}
	}
	if IsNutstoreWebDAV(spec.Driver, spec.Config["vendor"]) && qps <= 0 {
		return nutstoreDefaultQPS
	}
	if qps <= 0 {
		qps = DefaultCapabilities(spec.Driver).DefaultQPS
	}
	return qps
}

// PacerForRemote returns the shared account-level pacer for spec, creating it
// when a connection probe runs before the first backend open.
func (f *Factory) PacerForRemote(spec RemoteSpec) *AdaptivePacer {
	if f == nil {
		return nil
	}
	return f.getOrCreatePacer(spec)
}

// ValidateConfiguredQPS checks user input. Zero selects the driver default.
func ValidateConfiguredQPS(qps float64) error {
	if qps < 0 || qps > 100 || math.IsNaN(qps) {
		return errors.New("请求频率必须在 0 到 100 之间")
	}
	return nil
}

// DefaultRemoteConcurrency is the task default for the configured driver or preset.
func DefaultRemoteConcurrency(driver DriverType, cfg map[string]string) int {
	if IsNutstoreWebDAV(driver, cfg["vendor"]) {
		return NutstoreDefaultConcurrency
	}
	return DefaultCapabilities(driver).DefaultConcurrency
}

// PacerForSpec shares the running connection's budget with its saved-connection tests.
func (f *Factory) PacerForSpec(spec RemoteSpec) *AdaptivePacer {
	if f == nil {
		return NewAdaptivePacer(EffectiveQPS(spec), 0)
	}
	return f.getOrCreatePacer(spec)
}

func (f *Factory) getOrCreatePacer(spec RemoteSpec) *AdaptivePacer {
	qps := EffectiveQPS(spec)
	caps := DefaultCapabilities(spec.Driver)
	maxSlots := max(caps.DefaultConcurrency*2, 4)

	rid := strings.TrimSpace(spec.ID)
	f.pacerMu.Lock()
	defer f.pacerMu.Unlock()
	if f.pacers == nil {
		f.pacers = make(map[string]remotePacer)
	}
	if entry := f.pacers[rid]; entry.pacer != nil && !entry.nutstore {
		entry.pacer.UpdateBaseQPS(qps)
		return entry.pacer
	}
	p := NewAdaptivePacer(qps, maxSlots)
	if rid != "" {
		f.pacers[rid] = remotePacer{pacer: p}
	}
	return p
}

// ResetPacer drops a remote's cached pacer so a protocol or endpoint switch
// does not inherit an unrelated cooldown.
func (f *Factory) ResetPacer(id string) {
	if f == nil {
		return
	}
	rid := strings.TrimSpace(id)
	if rid == "" {
		return
	}
	f.pacerMu.Lock()
	delete(f.pacers, rid)
	f.pacerMu.Unlock()
}

// EvictRemote purges all cached pacers and credential sessions for remote id.
func (f *Factory) EvictRemote(id string) {
	if f == nil {
		return
	}
	rid := strings.TrimSpace(id)
	if rid == "" {
		return
	}
	f.pacerMu.Lock()
	delete(f.pacers, rid)
	f.pacerMu.Unlock()

	f.huaweiMu.Lock()
	delete(f.huaweiCredentials, rid)
	f.huaweiMu.Unlock()

	f.wopanMu.Lock()
	delete(f.wopanSessions, rid)
	f.wopanMu.Unlock()

	f.baidupanMu.Lock()
	delete(f.baidupanSessions, rid)
	f.baidupanMu.Unlock()

	f.wpsMu.Lock()
	delete(f.wpsSessions, rid)
	f.wpsMu.Unlock()

	f.pikpakMu.Lock()
	delete(f.pikpakSessions, rid)
	f.pikpakMu.Unlock()
}

// NewCredentialUpdater keeps refresh writes ordered and advances the expected config only after saving it.
func NewCredentialUpdater(spec RemoteSpec, persist CredentialPersistFunc) func(map[string]string) error {
	var keys []string
	switch spec.Driver {
	case DriverQuark, DriverUC:
		keys = []string{"cookie"}
	case DriverPan123:
		keys = []string{"access_token", "token_expires_at"}
	case DriverCloud189:
		keys = []string{"access_token", "refresh_token", "device_id", "user_finger", "session_key", "session_secret"}
	case DriverCloud139:
		keys = []string{"authorization", "token_expires_at"}
	case DriverPan115, DriverWopan:
		keys = []string{"access_token", "refresh_token", "token_expires_at"}
	case DriverAliyunDrive:
		keys = []string{"access_token", "refresh_token", "token_expires_at", "drive_id"}
	case DriverBaiduPan:
		keys = []string{"access_token", "refresh_token", "token_expires_at"}
	case DriverWPS:
		keys = []string{"cookie"}
	case DriverXunlei:
		keys = []string{"access_token", "refresh_token", "token_expires_at", "device_id", "captcha_token", "captcha_token_expires_at", "user_id"}
	case DriverGuangYaPan:
		keys = []string{"access_token", "refresh_token", "token_expires_at", "device_id", "device_sign", "sub"}
	case DriverPikPak:
		keys = []string{"access_token", "refresh_token", "token_expires_at", "captcha_token", "device_id", "user_id"}
	case DriverOneDrive:
		keys = []string{"token", "drive_id", "drive_type"}
	case DriverGDrive, DriverHuaweiDrive:
		keys = []string{"token"}
	case DriverDropbox, DriverPCloud:
		keys = []string{"token"}
	case DriverBox:
		if BoxAuthModeForConfig(spec.Config) == BoxAuthModeToken {
			keys = []string{"token"}
		}
	case DriverMega:
		keys = []string{"session_id", "master_key"}
	case DriverICloudDrive:
		keys = []string{"trust_token", "cookies", "region"}
	}
	expected := cloneStringMap(spec.Config)
	var mu sync.Mutex
	return func(updated map[string]string) error {
		if persist == nil {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		changes := make(map[string]string, len(keys))
		for _, key := range keys {
			if (key == "drive_id" || key == "drive_type") && expected[key] != "" {
				continue
			}
			value, ok := updated[key]
			if !ok {
				continue
			}
			if key == "token_expires_at" {
				if expected[key] != value {
					changes[key] = value
				}
				continue
			}
			if value != "" && expected[key] != value {
				changes[key] = value
			}
		}
		if len(changes) == 0 {
			return nil
		}
		if err := persist(spec.ID, spec.Revision, expected, changes); err != nil {
			return err
		}
		maps.Copy(expected, changes)
		return nil
	}
}

// SetQuarkOpener overrides the Quark/UC backend opener for this Factory instance.
// When unset, Factory falls back to the globally registered RegisterQuarkOpener.
func (f *Factory) SetQuarkOpener(opener QuarkOpener) {
	f.quarkOpener = opener
}

// SetPan123Opener overrides the 123Pan backend opener for this Factory instance.
// When unset, Factory falls back to the globally registered RegisterPan123Opener.
func (f *Factory) SetPan123Opener(opener Pan123Opener) {
	f.pan123Opener = opener
}

// SetCloud189Opener overrides the Tianyi Cloud (189PC) backend opener for this Factory instance.
func (f *Factory) SetCloud189Opener(opener Cloud189Opener) {
	f.cloud189Opener = opener
}

// SetCloud139Opener overrides the China Mobile Cloud Drive (139) backend opener for this Factory instance.
func (f *Factory) SetCloud139Opener(opener Cloud139Opener) {
	f.cloud139Opener = opener
}

func (f *Factory) SetWopanOpener(opener WopanOpener) {
	f.wopanOpener = opener
}

// SetPan115Opener overrides the 115 backend opener for this Factory instance.
func (f *Factory) SetPan115Opener(opener Pan115Opener) {
	f.pan115Opener = opener
}

// SetAliyunDriveOpener overrides the AliyunDrive Open backend opener for this Factory instance.
func (f *Factory) SetAliyunDriveOpener(opener AliyunDriveOpener) {
	f.aliyundriveOpener = opener
}

// SetBaiduPanOpener overrides the Baidu Netdisk backend opener for this Factory instance.
func (f *Factory) SetBaiduPanOpener(opener BaiduPanOpener) {
	f.baidupanOpener = opener
}

// SetXunleiOpener overrides the Xunlei Pan backend opener for this Factory instance.
// When unset, Factory falls back to the globally registered RegisterXunleiOpener.
func (f *Factory) SetXunleiOpener(opener XunleiOpener) {
	f.xunleiOpener = opener
}

// SetGuangYaPanOpener overrides the GuangYaPan backend opener for this Factory instance.
// When unset, Factory falls back to the globally registered RegisterGuangYaPanOpener.
func (f *Factory) SetGuangYaPanOpener(opener GuangYaPanOpener) {
	f.guangyapanOpener = opener
}

// SetS3Opener overrides the pure-Go S3 backend opener for this Factory instance.
// When unset, Factory falls back to the globally registered RegisterS3Opener.
func (f *Factory) SetS3Opener(opener S3Opener) {
	f.s3Opener = opener
}

// SetWPSOpener overrides the WPS cloud drive backend opener for this Factory.
// When unset, Factory falls back to the globally registered RegisterWPSOpener.
func (f *Factory) SetWPSOpener(opener WPSOpener) {
	f.wpsOpener = opener
}

// Open instantiates a ready-to-use Backend for spec.
func (f *Factory) Open(ctx context.Context, spec RemoteSpec) (Backend, error) {
	if !spec.Driver.Valid() {
		return nil, fmt.Errorf("unsupported storage driver: %q", spec.Driver)
	}
	if strings.TrimSpace(spec.ID) == "" {
		return nil, errors.New("remote spec ID must not be empty")
	}
	if spec.Driver == DriverWebDAV {
		if err := ValidateWebDAVConfig(spec.Config); err != nil {
			return nil, err
		}
	}
	compressionMode, compressionLevel, err := compression.Normalize(spec.CompressionEnabled, spec.CompressionMode, spec.CompressionLevel)
	if err != nil {
		return nil, err
	}
	spec.CompressionMode, spec.CompressionLevel = compressionMode, compressionLevel
	compressionEnabled := spec.CompressionEnabled
	if compressionEnabled && !CompressionSupported(spec.Driver) {
		return nil, fmt.Errorf("%w: client-side compression is not available for driver %q", ErrUnsupported, spec.Driver)
	}

	var effectiveProxy string
	if spec.ResolvedProxyURL != nil {
		effectiveProxy = strings.TrimSpace(*spec.ResolvedProxyURL)
	} else {
		effectiveProxy = f.resolveProxy(ctx, spec.ProxyURL)
	}
	if err := ValidateProxySetting(effectiveProxy); err != nil {
		return nil, err
	}
	if spec.Driver == DriverSFTP {
		if err := ValidateSFTPConfig(spec.Config); err != nil {
			return nil, err
		}
	}
	insecureSkipVerify := parseBoolFlag(spec.Config["insecure_skip_verify"])
	if !ValidTaskRoot(spec.RemoteRoot) {
		return nil, fmt.Errorf("invalid remote root %q", spec.RemoteRoot)
	}
	if spec.Driver == DriverSMB {
		if err := ValidateSMBConfig(spec.Config); err != nil {
			return nil, err
		}
	}
	if spec.Driver == DriverBox {
		normalized, err := NormalizeBoxConfig(spec.Config)
		if err != nil {
			return nil, err
		}
		spec.Config = normalized
	}
	if spec.Driver == DriverAzureBlob {
		normalized, err := NormalizeAzureBlobConfig(spec.Config)
		if err != nil {
			return nil, err
		}
		spec.Config = normalized
	}
	if spec.Driver == DriverSeafile {
		normalized, err := NormalizeSeafileConfig(spec.Config)
		if err != nil {
			return nil, err
		}
		spec.Config = normalized
	}
	remoteRoot := normalizeRemotePath(spec.RemoteRoot)
	if spec.Driver == DriverAzureBlob {
		remoteRoot = normalizeRemotePath(AzureBlobRoot(spec.Config["container"], remoteRoot))
	}

	var persistFn ConfigPersistFunc
	var persistUpdate func(map[string]string) error
	if f.onConfigPersist != nil && !spec.SkipCredentialRefresh {
		persistUpdate = NewCredentialUpdater(spec, f.onConfigPersist)
		persistFn = func(_ string, updated map[string]string) error {
			return persistUpdate(updated)
		}
	}

	var pacer *AdaptivePacer
	var nutstore *nutstoreBackend
	if IsNutstoreWebDAV(spec.Driver, spec.Config["vendor"]) {
		nutstore, err = f.openNutstore(ctx, spec, effectiveProxy, insecureSkipVerify)
		if err != nil {
			return nil, err
		}
		pacer = nutstore.Pacer()
		if !spec.CryptEnabled && !compressionEnabled {
			if remoteRoot != "" {
				return &rootScopedBackend{inner: nutstore, root: remoteRoot}, nil
			}
			return nutstore, nil
		}
	} else {
		pacer = f.getOrCreatePacer(spec)
	}
	if spec.Driver == DriverHuaweiDrive && !spec.CryptEnabled && !compressionEnabled {
		return f.openHuaweiDrive(spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer, persistUpdate)
	}

	// Direct Quark/UC Pan (no crypt): use the clean-room Quark/UC client directly without rclone overhead.
	if (spec.Driver == DriverQuark || spec.Driver == DriverUC) && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectQuark(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer, persistUpdate)
	}

	// Direct 123Pan (no crypt): use the dual-protocol 123Pan client directly without rclone overhead.
	if spec.Driver == DriverPan123 && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectPan123(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer, persistUpdate)
	}

	// Direct Tianyi Cloud 189PC (no crypt).
	if spec.Driver == DriverCloud189 && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectCloud189(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer, persistUpdate)
	}

	// Direct China Mobile Cloud Drive 139 (no crypt).
	if spec.Driver == DriverCloud139 && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectCloud139(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer, persistUpdate)
	}
	if spec.Driver == DriverWopan && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectWopan(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer)
	}

	// Direct 115 (no crypt).
	if spec.Driver == DriverPan115 && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectPan115(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer, persistUpdate)
	}

	// Direct AliyunDrive Open (no crypt).
	if spec.Driver == DriverAliyunDrive && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectAliyunDrive(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer, persistUpdate)
	}

	// Direct Baidu Netdisk (no crypt).
	if spec.Driver == DriverBaiduPan && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectBaiduPan(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer)
	}
	// Direct WPS cloud drive (no crypt).
	if spec.Driver == DriverWPS && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectWPS(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer)
	}
	if spec.Driver == DriverXunlei && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectXunlei(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer, persistUpdate)
	}
	if spec.Driver == DriverGuangYaPan && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectGuangYaPan(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer, persistUpdate)
	}
	if spec.Driver == DriverCtFile && !spec.CryptEnabled && !compressionEnabled {
		backend, err := openCtFile(ctx, spec.Config, effectiveProxy, insecureSkipVerify, pacer)
		if err != nil || remoteRoot == "" {
			return backend, err
		}
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}

	// Direct S3 (no crypt): use the pure-Go S3 client directly without rclone overhead.
	if spec.Driver == DriverS3 && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectS3(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer)
	}

	// Direct PikPak (no crypt): use the native REST + OSS multipart client.
	if spec.Driver == DriverPikPak && !spec.CryptEnabled && !compressionEnabled {
		return f.openDirectPikPak(ctx, spec, effectiveProxy, insecureSkipVerify, remoteRoot, pacer)
	}

	// Auto-discover OneDrive drive_id / drive_type when absent so rclone/backend/onedrive
	// can open immediately without requiring manual `rclone config`.
	if spec.Driver == DriverOneDrive {
		if err := f.ensureOneDriveDriveMeta(ctx, &spec, effectiveProxy, insecureSkipVerify, pacer, persistUpdate); err != nil {
			return nil, err
		}
	}
	if spec.Driver == DriverPCloud && strings.TrimSpace(spec.Config["token"]) == "" {
		fetchToken := f.pcloudTokenFetcher
		if fetchToken == nil {
			fetchToken = fetchPCloudAuthToken
		}
		token, err := fetchToken(
			ctx,
			NormalizePCloudHostname(spec.Config["hostname"]),
			strings.TrimSpace(spec.Config["username"]),
			spec.Config["password"],
			effectiveProxy,
			insecureSkipVerify,
		)
		if err != nil {
			return nil, ClassifyError(err)
		}
		cfg := cloneStringMap(spec.Config)
		cfg["token"] = token
		spec.Config = cfg
		if persistUpdate != nil {
			if err := persistUpdate(map[string]string{"token": token}); err != nil {
				return nil, fmt.Errorf("save pcloud token: %w", err)
			}
		}
	}

	instanceID := ulid.Make().String()
	baseSection := sanitizeSectionName(fmt.Sprintf("%s_%s_%s", spec.Driver, spec.ID, instanceID))
	var baseValues map[string]string
	if nutstore != nil {
		baseValues = map[string]string{"type": nutstoreRcloneName}
	} else {
		baseValues, err = buildRcloneSectionValuesValidated(spec, effectiveProxy, insecureSkipVerify, true)
		if err != nil {
			return nil, err
		}
		if spec.SkipCredentialRefresh {
			baseValues["skip_credential_refresh"] = "true"
			if spec.Driver == DriverOneDrive || spec.Driver == DriverGDrive ||
				spec.Driver == DriverDropbox || spec.Driver == DriverBox {
				var token OAuthToken
				if json.Unmarshal([]byte(baseValues["token"]), &token) == nil {
					token.RefreshToken = ""
					raw, _ := json.Marshal(token)
					baseValues["token"] = string(raw)
				}
			}
		}
	}
	if spec.Driver == DriverBox && BoxAuthModeForConfig(spec.Config) == BoxAuthModeJWT {
		// rclone's Box NewFs expects a token in the section even for JWT auth;
		// the backend's config callback is what signs the assertion and obtains
		// the first access token. Reuse that callback so JWT semantics stay
		// identical to the official rclone client.
		cacheKey := fmt.Sprintf("%x", sha256.Sum256([]byte(
			baseValues["config_credentials"]+"|"+baseValues["box_sub_type"]+"|"+baseValues["impersonate"],
		)))
		f.boxJWTMu.Lock()
		cached := f.boxJWTTokens[cacheKey]
		f.boxJWTMu.Unlock()
		token := ""
		if cached.token != "" && time.Now().Before(cached.expiresAt) {
			token = cached.token
		} else {
			if f.boxJWTTokenFunc != nil {
				token, err = f.boxJWTTokenFunc(ctx, baseSection, baseValues)
			} else {
				reg, findErr := fs.Find("box")
				if findErr != nil || reg == nil || reg.Config == nil {
					return nil, fmt.Errorf("box backend is not registered")
				}
				mapper := configmap.Simple(cloneStringMap(baseValues))
				boxCtx := buildRcloneContext(ctx, effectiveProxy, insecureSkipVerify)
				out, configErr := reg.Config(boxCtx, baseSection, mapper, fs.ConfigIn{})
				if configErr != nil {
					return nil, ClassifyError(fmt.Errorf("box JWT authentication: %w", configErr))
				}
				if out != nil {
					return nil, fmt.Errorf("box JWT authentication unexpectedly requested interactive configuration")
				}
				token, _ = mapper.Get("token")
			}
			if strings.TrimSpace(token) != "" {
				expiresAt := time.Now().Add(5 * time.Minute)
				var oauthToken OAuthToken
				if json.Unmarshal([]byte(token), &oauthToken) == nil && !oauthToken.Expiry.IsZero() {
					expiresAt = oauthToken.Expiry
				}
				if refreshAt := expiresAt.Add(-time.Minute); refreshAt.After(time.Now()) {
					expiresAt = refreshAt
				} else {
					expiresAt = time.Now().Add(30 * time.Second)
				}
				f.boxJWTMu.Lock()
				if f.boxJWTTokens == nil {
					f.boxJWTTokens = make(map[string]boxJWTCacheEntry)
				}
				f.boxJWTTokens[cacheKey] = boxJWTCacheEntry{token: token, expiresAt: expiresAt}
				f.boxJWTMu.Unlock()
			}
		}
		if strings.TrimSpace(token) == "" {
			return nil, fmt.Errorf("%w: Box JWT authentication did not return a token", ErrAuthExpired)
		}
		baseValues["token"] = token
	}
	openers := rcloneOpeners{pacer: pacer, persist: persistUpdate, nutstore: nutstore}
	switch spec.Driver {
	case DriverQuark, DriverUC:
		openers.quark = f.quarkOpener
	case DriverPan123:
		openers.pan123 = f.pan123Opener
	case DriverCloud189:
		openers.cloud189 = f.cloud189Opener
	case DriverCloud139:
		openers.cloud139 = f.cloud139Opener
	case DriverWopan:
		openers.wopan = f.wopanOpener
		openers.wopanSession = f.wopanSession(spec)
	case DriverPan115:
		openers.pan115 = f.pan115Opener
	case DriverAliyunDrive:
		openers.aliyundrive = f.aliyundriveOpener
	case DriverBaiduPan:
		openers.baidupan = f.baidupanOpener
		openers.baidupanSession = f.baidupanSession(spec)
	case DriverWPS:
		opener := f.wpsOpener
		if opener == nil {
			opener = GetWPSOpener()
		}
		if opener != nil {
			session := f.wpsSession(spec)
			openers.wps = func(ctx context.Context, opts WPSOptions) (Backend, error) {
				opts.Session = session
				opts.OnCookieUpdate = nil
				opts.ProxyURL = effectiveProxy
				opts.InsecureSkipVerify = insecureSkipVerify
				return opener(ctx, opts)
			}
		}
	case DriverXunlei:
		if apiBaseURL := spec.Config["api_base_url"]; apiBaseURL != "" {
			baseValues["api_base_url"] = apiBaseURL
		}
		opener := f.xunleiOpener
		if opener == nil {
			opener = GetXunleiOpener()
		}
		if opener != nil {
			openers.xunlei = func(ctx context.Context, opts XunleiOptions) (Backend, error) {
				opts.ProxyURL = effectiveProxy
				opts.InsecureSkipVerify = insecureSkipVerify
				opts.RateLimitQPS = pacer.BaseQPS()
				opts.SkipCredentialRefresh = opts.SkipCredentialRefresh || spec.SkipCredentialRefresh
				opts.OnCredentialUpdate = persistUpdate
				return opener(ctx, opts)
			}
		}
	case DriverGuangYaPan:
		openers.guangyapan = f.guangyapanOpener
		if openers.guangyapan == nil {
			openers.guangyapan = GetGuangYaPanOpener()
		}
	case DriverHuaweiDrive:
		openers.huaweidrive = func() (Backend, error) {
			return f.openHuaweiDrive(spec, effectiveProxy, insecureSkipVerify, "", pacer, persistUpdate)
		}
	case DriverS3:
		openers.s3 = f.s3Opener
	case DriverPikPak:
		openers.pikpak = f.pikpakOpener
		openers.pikpakSession = f.pikpakSession(spec)
	}
	if spec.Driver == DriverCloud139 {
		opener := openers.cloud139
		if opener == nil {
			opener = GetCloud139Opener()
		}
		if opener != nil {
			baseOpener := opener
			openers.cloud139 = func(openCtx context.Context, opts Cloud139Options) (Backend, error) {
				opts.Pacer = pacer
				if opts.RateLimitQPS <= 0 {
					opts.RateLimitQPS = EffectiveQPS(spec)
				}
				if persistUpdate != nil {
					opts.OnAuthorizationUpdate = nil
					opts.OnAuthorizationUpdateError = func(newAuth string, exp time.Time) error {
						values := map[string]string{}
						if newAuth != "" {
							values["authorization"] = newAuth
						}
						if !exp.IsZero() {
							values["token_expires_at"] = exp.UTC().Format(time.RFC3339)
						} else {
							values["token_expires_at"] = ""
						}
						return persistUpdate(values)
					}
				}
				return baseOpener(openCtx, opts)
			}
		}
	}
	if err := f.storage.setSection(baseSection, baseValues, persistFn, openers); err != nil {
		if nutstore != nil {
			_ = nutstore.Close()
		}
		return nil, fmt.Errorf("configure rclone for remote %q: %w", spec.ID, err)
	}
	cryptSection := ""
	compressSection := ""
	cleanup := func() error {
		if compressSection != "" {
			f.storage.DeleteSection(compressSection)
		}
		if cryptSection != "" {
			f.storage.DeleteSection(cryptSection)
		}
		f.storage.DeleteSection(baseSection)
		if nutstore != nil {
			return nutstore.Close()
		}
		return nil
	}
	opened := false
	defer func() {
		if !opened {
			_ = cleanup()
		}
	}()

	baseRemoteRoot := remoteRoot
	cryptRemoteRoot := ""
	if spec.Driver == DriverSMB && spec.CryptEnabled {
		baseRemoteRoot, cryptRemoteRoot = splitSMBRemoteRoot(remoteRoot)
	}
	fsSpec := formatRemoteSpec(baseSection, baseRemoteRoot)
	if spec.CryptEnabled {
		name := "crypt_" + instanceID
		if err := f.storage.RegisterCryptSection(name, fsSpec, spec.CryptConfig); err != nil {
			return nil, fmt.Errorf("configure crypt for remote %q: %w", spec.ID, err)
		}
		cryptSection = name
		fsSpec = formatRemoteSpec(cryptSection, cryptRemoteRoot)
	}
	if compressionEnabled {
		name := "compress_" + instanceID
		if err := f.storage.SetSection(name, CompressSectionValues(fsSpec, spec.CompressionMode, spec.CompressionLevel), nil); err != nil {
			return nil, fmt.Errorf("configure compression for remote %q: %w", spec.ID, err)
		}
		compressSection = name
		fsSpec = compressSection + ":"
	}

	effectiveQPS := EffectiveQPS(spec)
	rcloneCtx := buildRcloneContext(ctx, effectiveProxy, insecureSkipVerify)
	if nutstore == nil && usesRcloneHTTP(spec.Driver) {
		rcloneCtx = withRcloneHTTPPacer(rcloneCtx, spec.Driver, pacer)
	} else if spec.Driver == DriverSFTP || spec.Driver == DriverSMB {
		if err := pacer.Wait(ctx); err != nil {
			return nil, err
		}
	}
	var rfs fs.Fs
	open := func() error {
		var openErr error
		openRclone := f.rcloneOpen
		if openRclone == nil {
			openRclone = fs.NewFs
		}
		rfs, openErr = openRclone(rcloneCtx, fsSpec)
		return openErr
	}
	if nutstore != nil {
		err = open()
	} else {
		err = retryTransientWebDAVAuth(ctx, spec.Driver, open)
	}
	if err != nil {
		return nil, ClassifyError(fmt.Errorf("open rclone fs %q: %w", fsSpec, err))
	}

	deltaClient, err := f.buildDeltaClient(spec, baseSection, effectiveProxy, insecureSkipVerify, remoteRoot, pacer, rfs)
	if err != nil {
		return nil, err
	}

	opened = true
	backendQPS := spec.RateLimitQPS
	if spec.Driver == DriverPan123 {
		backendQPS = effectiveQPS
	}
	rb := newRcloneBackendWithPacer(
		spec.Driver,
		rfs,
		spec.CryptEnabled,
		compressionEnabled,
		effectiveProxy,
		insecureSkipVerify,
		backendQPS,
		pacer,
		deltaClient,
		cleanup,
	)
	rb.httpPaced = spec.Driver != DriverSFTP && spec.Driver != DriverSMB
	if spec.Driver == DriverDropbox {
		rb.caps = applyDropboxSharedModeCapabilities(rb.caps, spec.Config, remoteRoot)
	}
	if nutstore != nil {
		rb.nutstore = true
		rb.caps = nutstore.Capabilities()
		rb.caps.CompressionEnabled = compressionEnabled
		if spec.CryptEnabled {
			rb.caps.PreferredHash = HashNone
		}
	}
	if pacer != nil {
		rb.caps.DefaultQPS = pacer.BaseQPS()
	}
	rb.rebuildTransportWrapper()

	// Crypt-only remotes can persist a local ciphertext spool and let the
	// underlying native backend resume multipart uploads across restarts. The
	// compression wrapper is deliberately excluded: its stream format has no
	// seekable representation that could be resumed safely.
	if spec.CryptEnabled && !compressionEnabled && cryptSection != "" {
		if section, ok := f.storage.GetSection(cryptSection); ok {
			if cipher, cipherErr := crypt.NewCipher(configmap.Simple(section)); cipherErr == nil {
				if unwrapper, ok := rfs.(interface{ UnWrap() fs.Fs }); ok {
					if rawFS := unwrapper.UnWrap(); rawFS != nil {
						rb.EnableCryptSpoolUpload(cipher, rawFS)
					}
				}
			}
		}
	}
	if spec.Driver == DriverHuaweiDrive {
		// The native Drive client paces each HTTP call, including OAuth refreshes.
		rb.httpPaced = true
		return &huaweiDriveRcloneBackend{rb}, nil
	}
	return rb, nil
}

// CompressSectionValues builds the rclone compress section OpenSync layers on
// top of remote (the crypt section when encryption is enabled).
func CompressSectionValues(remote, mode string, level int) map[string]string {
	return map[string]string{
		"type":   "compress",
		"remote": remote,
		"mode":   mode,
		"level":  strconv.Itoa(compression.EffectiveLevel(mode, level)),
	}
}

// CompressionSupported reports whether driver has an rclone backend available
// for the compress wrapper. Unknown or unregistered drivers must fail closed
// instead of silently falling back to an uncompressed namespace.
func CompressionSupported(driver DriverType) bool {
	if !driver.Valid() {
		return false
	}
	name := string(driver)
	if driver == DriverGDrive {
		name = "drive"
	}
	_, err := fs.Find(name)
	return err == nil
}

func (f *Factory) openDirectQuark(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
	persistUpdate func(map[string]string) error,
) (Backend, error) {
	opener := f.quarkOpener
	if opener == nil {
		opener = GetQuarkOpener()
	}
	if opener == nil {
		return nil, errors.New("quark backend opener is not registered: call provider.RegisterQuarkOpener first")
	}

	httpClient, err := NewHTTPClient(effectiveProxy, insecureSkipVerify, 0)
	if err != nil {
		return nil, fmt.Errorf("configure quark http client: %w", err)
	}

	qps := spec.RateLimitQPS
	if qps <= 0 {
		qps = parsePositiveFloat(spec.Config["rate_limit_qps"])
	}

	var onCookieUpdate func(string)
	if persistUpdate != nil {
		onCookieUpdate = func(newCookie string) {
			_ = persistUpdate(map[string]string{"cookie": newCookie})
		}
	}

	providerName := strings.TrimSpace(spec.Config["provider"])
	if providerName == "" || spec.Driver == DriverUC {
		providerName = string(spec.Driver)
	}

	backend, err := opener(ctx, QuarkOptions{
		Provider:           providerName,
		BaseURL:            strings.TrimSpace(spec.Config["base_url"]),
		RootFolderID:       strings.TrimSpace(spec.Config["root_folder_id"]),
		Cookie:             spec.Config["cookie"],
		UserAgent:          strings.TrimSpace(spec.Config["user_agent"]),
		HTTPClient:         httpClient,
		ProxyURL:           effectiveProxy,
		InsecureSkipVerify: insecureSkipVerify,
		RateLimitQPS:       qps,
		Pacer:              pacer,
		OnCookieUpdate:     onCookieUpdate,
	})
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func (f *Factory) openDirectPan123(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
	persistUpdate func(map[string]string) error,
) (Backend, error) {
	opener := f.pan123Opener
	if opener == nil {
		opener = GetPan123Opener()
	}
	if opener == nil {
		return nil, errors.New("pan123 backend opener is not registered: call provider.RegisterPan123Opener first")
	}

	httpClient, err := NewHTTPClient(effectiveProxy, insecureSkipVerify, 60*time.Second)
	if err != nil {
		return nil, fmt.Errorf("configure pan123 http client: %w", err)
	}

	var tokenExpiresAt time.Time
	if rawExp := strings.TrimSpace(spec.Config["token_expires_at"]); rawExp != "" {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, rawExp); parseErr == nil {
			tokenExpiresAt = parsed.UTC()
		} else if parsed, parseErr := time.Parse(time.RFC3339, rawExp); parseErr == nil {
			tokenExpiresAt = parsed.UTC()
		}
	}

	var directLinkTTL int
	if rawTTL := strings.TrimSpace(spec.Config["direct_link_ttl"]); rawTTL != "" {
		if parsed, parseErr := strconv.Atoi(rawTTL); parseErr == nil && parsed > 0 {
			directLinkTTL = parsed
		}
	}

	var uploadConc int
	if rawConc := strings.TrimSpace(spec.Config["upload_concurrency"]); rawConc != "" {
		if parsed, parseErr := strconv.Atoi(rawConc); parseErr == nil && parsed > 0 {
			uploadConc = parsed
		}
	}

	username := strings.TrimSpace(spec.Config["web_user"])
	if username == "" {
		username = strings.TrimSpace(spec.Config["web_username"])
	}
	if username == "" {
		username = strings.TrimSpace(spec.Config["username"])
	}
	password := spec.Config["web_password"]
	if password == "" {
		password = spec.Config["password"]
	}

	var onTokenUpdate func(string, time.Time)
	if persistUpdate != nil {
		onTokenUpdate = func(accessToken string, expiresAt time.Time) {
			values := map[string]string{"access_token": accessToken, "token_expires_at": ""}
			if !expiresAt.IsZero() {
				values["token_expires_at"] = expiresAt.UTC().Format(time.RFC3339)
			}
			_ = persistUpdate(values)
		}
	}

	backend, err := opener(ctx, Pan123Options{
		Protocol:           strings.TrimSpace(spec.Config["protocol"]),
		ClientID:           strings.TrimSpace(spec.Config["client_id"]),
		ClientSecret:       strings.TrimSpace(spec.Config["client_secret"]),
		AccessToken:        strings.TrimSpace(spec.Config["access_token"]),
		TokenExpiresAt:     tokenExpiresAt,
		UseDirectLink:      parseBoolFlag(spec.Config["use_direct_link"]),
		DirectLinkKey:      strings.TrimSpace(spec.Config["direct_link_key"]),
		DirectLinkTTL:      directLinkTTL,
		Username:           username,
		Password:           password,
		Platform:           strings.TrimSpace(spec.Config["platform"]),
		RootFolderID:       strings.TrimSpace(spec.Config["root_folder_id"]),
		UserAgent:          strings.TrimSpace(spec.Config["user_agent"]),
		HTTPClient:         httpClient,
		ProxyURL:           effectiveProxy,
		InsecureSkipVerify: insecureSkipVerify,
		RateLimitQPS:       EffectiveQPS(spec),
		Pacer:              pacer,
		UploadConcurrency:  uploadConc,
		OnTokenUpdate:      onTokenUpdate,
		OpenAPIBaseURL:     strings.TrimSpace(spec.Config["open_api_base_url"]),
		WebLoginURL:        strings.TrimSpace(spec.Config["web_login_url"]),
		WebAPIURL:          strings.TrimSpace(spec.Config["web_api_url"]),
		WebOrigin:          strings.TrimSpace(spec.Config["web_origin"]),
	})
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func (f *Factory) openDirectCloud189(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
	persistUpdate func(map[string]string) error,
) (Backend, error) {
	opener := f.cloud189Opener
	if opener == nil {
		opener = GetCloud189Opener()
	}
	if opener == nil {
		return nil, errors.New("cloud189 backend opener is not registered: call provider.RegisterCloud189Opener first")
	}
	httpClient, err := NewHTTPClient(effectiveProxy, insecureSkipVerify, 0)
	if err != nil {
		return nil, fmt.Errorf("configure cloud189 http client: %w", err)
	}
	qps := spec.RateLimitQPS
	if qps <= 0 {
		qps = parsePositiveFloat(spec.Config["rate_limit_qps"])
	}
	onCredUpdate := persistUpdate
	backend, err := opener(ctx, Cloud189Options{
		LoginType:          strings.TrimSpace(spec.Config["login_type"]),
		Username:           strings.TrimSpace(spec.Config["username"]),
		Password:           spec.Config["password"],
		ValidateCode:       strings.TrimSpace(spec.Config["validate_code"]),
		SmsCode:            strings.TrimSpace(spec.Config["sms_code"]),
		AccessToken:        strings.TrimSpace(spec.Config["access_token"]),
		RefreshToken:       strings.TrimSpace(spec.Config["refresh_token"]),
		SessionKey:         strings.TrimSpace(spec.Config["session_key"]),
		SessionSecret:      strings.TrimSpace(spec.Config["session_secret"]),
		DeviceID:           strings.TrimSpace(spec.Config["device_id"]),
		ClientSn:           strings.TrimSpace(spec.Config["client_sn"]),
		JgOpenId:           strings.TrimSpace(spec.Config["jg_open_id"]),
		UserFinger:         strings.TrimSpace(spec.Config["user_finger"]),
		Type:               strings.TrimSpace(spec.Config["type"]),
		FamilyID:           strings.TrimSpace(spec.Config["family_id"]),
		RootFolderID:       strings.TrimSpace(spec.Config["root_folder_id"]),
		RapidUpload:        parseBoolDefault(spec.Config["rapid_upload"], true),
		FamilyTransfer:     parseBoolFlag(spec.Config["family_transfer"]),
		UploadConcurrency:  parsePositiveInt(spec.Config["upload_concurrency"]),
		UserAgent:          strings.TrimSpace(spec.Config["user_agent"]),
		HTTPClient:         httpClient,
		ProxyURL:           effectiveProxy,
		InsecureSkipVerify: insecureSkipVerify,
		RateLimitQPS:       qps,
		Pacer:              pacer,
		OnCredentialUpdate: onCredUpdate,
		APIBaseURL:         strings.TrimSpace(spec.Config["api_base_url"]),
		AuthBaseURL:        strings.TrimSpace(spec.Config["auth_base_url"]),
		UploadBaseURL:      strings.TrimSpace(spec.Config["upload_base_url"]),
	})
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func (f *Factory) openDirectCloud139(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
	persistUpdate func(map[string]string) error,
) (Backend, error) {
	opener := f.cloud139Opener
	if opener == nil {
		opener = GetCloud139Opener()
	}
	if opener == nil {
		return nil, errors.New("cloud139 backend opener is not registered: call provider.RegisterCloud139Opener first")
	}
	httpClient, err := NewHTTPClient(effectiveProxy, insecureSkipVerify, 0)
	if err != nil {
		return nil, fmt.Errorf("configure cloud139 http client: %w", err)
	}
	qps := spec.RateLimitQPS
	if qps <= 0 {
		qps = parsePositiveFloat(spec.Config["rate_limit_qps"])
	}
	var onAuthUpdate func(string, time.Time)
	var onAuthUpdateErr func(string, time.Time) error
	if persistUpdate != nil {
		onAuthUpdateErr = func(newAuth string, exp time.Time) error {
			values := map[string]string{}
			if newAuth != "" {
				values["authorization"] = newAuth
			}
			if !exp.IsZero() {
				values["token_expires_at"] = exp.UTC().Format(time.RFC3339)
			} else {
				values["token_expires_at"] = ""
			}
			return persistUpdate(values)
		}
		onAuthUpdate = func(newAuth string, exp time.Time) {
			_ = onAuthUpdateErr(newAuth, exp)
		}
	}
	auth := strings.TrimSpace(spec.Config["authorization"])
	if auth == "" {
		auth = strings.TrimSpace(spec.Config["access_token"])
	}
	backend, err := opener(ctx, Cloud139Options{
		Authorization:              auth,
		TokenExpiresAt:             parseRFC3339Time(spec.Config["token_expires_at"]),
		RootFolderID:               strings.TrimSpace(spec.Config["root_folder_id"]),
		ClientType:                 strings.TrimSpace(spec.Config["client_type"]),
		RemoveWay:                  strings.TrimSpace(spec.Config["remove_way"]),
		CustomUploadPartSize:       parsePositiveInt64(spec.Config["custom_upload_part_size"]),
		UploadConcurrency:          parsePositiveInt(spec.Config["upload_concurrency"]),
		UserAgent:                  strings.TrimSpace(spec.Config["user_agent"]),
		HTTPClient:                 httpClient,
		ProxyURL:                   effectiveProxy,
		InsecureSkipVerify:         insecureSkipVerify,
		RateLimitQPS:               qps,
		Pacer:                      pacer,
		OnAuthorizationUpdate:      onAuthUpdate,
		OnAuthorizationUpdateError: onAuthUpdateErr,
		RouteBaseURL:               strings.TrimSpace(spec.Config["route_base_url"]),
		PersonalBaseURL:            strings.TrimSpace(spec.Config["personal_base_url"]),
		RefreshURL:                 strings.TrimSpace(spec.Config["refresh_url"]),
		WebOrigin:                  strings.TrimSpace(spec.Config["web_origin"]),
	})
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func (f *Factory) openDirectPan115(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
	persistUpdate func(map[string]string) error,
) (Backend, error) {
	opener := f.pan115Opener
	if opener == nil {
		opener = GetPan115Opener()
	}
	if opener == nil {
		return nil, errors.New("pan115 backend opener is not registered: call provider.RegisterPan115Opener first")
	}
	httpClient, err := NewHTTPClient(effectiveProxy, insecureSkipVerify, 0)
	if err != nil {
		return nil, fmt.Errorf("configure pan115 http client: %w", err)
	}
	qps := spec.RateLimitQPS
	if qps <= 0 {
		qps = parsePositiveFloat(spec.Config["rate_limit_qps"])
	}
	var onTokenUpdate func(string, string, time.Time)
	if persistUpdate != nil {
		onTokenUpdate = func(accessTok, refreshTok string, exp time.Time) {
			values := map[string]string{}
			if accessTok != "" {
				values["access_token"] = accessTok
			}
			if refreshTok != "" {
				values["refresh_token"] = refreshTok
			}
			if !exp.IsZero() {
				values["token_expires_at"] = exp.UTC().Format(time.RFC3339)
			} else {
				values["token_expires_at"] = ""
			}
			_ = persistUpdate(values)
		}
	}
	backend, err := opener(ctx, Pan115Options{
		LoginMode:          spec.Config["login_mode"],
		Cookie:             spec.Config["cookie"],
		ClientID:           strings.TrimSpace(spec.Config["client_id"]),
		ClientSecret:       strings.TrimSpace(spec.Config["client_secret"]),
		AccessToken:        strings.TrimSpace(spec.Config["access_token"]),
		RefreshToken:       strings.TrimSpace(spec.Config["refresh_token"]),
		TokenExpiresAt:     parseRFC3339Time(spec.Config["token_expires_at"]),
		RootFolderID:       strings.TrimSpace(spec.Config["root_folder_id"]),
		PageSize:           parsePositiveInt(spec.Config["page_size"]),
		UploadConcurrency:  parsePositiveInt(spec.Config["upload_concurrency"]),
		UserAgent:          strings.TrimSpace(spec.Config["user_agent"]),
		HTTPClient:         httpClient,
		ProxyURL:           effectiveProxy,
		InsecureSkipVerify: insecureSkipVerify,
		RateLimitQPS:       qps,
		Pacer:              pacer,
		OnTokenUpdate:      onTokenUpdate,
		APIBaseURL:         strings.TrimSpace(spec.Config["api_base_url"]),
		PassportBaseURL:    strings.TrimSpace(spec.Config["passport_base_url"]),
		UploadBaseURL:      strings.TrimSpace(spec.Config["upload_base_url"]),
	})
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func (f *Factory) openDirectAliyunDrive(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
	persistUpdate func(map[string]string) error,
) (Backend, error) {
	opener := f.aliyundriveOpener
	if opener == nil {
		opener = GetAliyunDriveOpener()
	}
	if opener == nil {
		return nil, errors.New("aliyundrive backend opener is not registered: call provider.RegisterAliyunDriveOpener first")
	}
	httpClient, err := NewHTTPClient(effectiveProxy, insecureSkipVerify, 0)
	if err != nil {
		return nil, fmt.Errorf("configure aliyundrive http client: %w", err)
	}
	qps := spec.RateLimitQPS
	if qps <= 0 {
		qps = parsePositiveFloat(spec.Config["rate_limit_qps"])
	}
	var onCredUpdate func(map[string]string)
	if persistUpdate != nil {
		onCredUpdate = func(changes map[string]string) {
			_ = persistUpdate(changes)
		}
	}
	oauthURL := strings.TrimSpace(spec.Config["oauth_token_url"])
	if oauthURL == "" {
		oauthURL = strings.TrimSpace(spec.Config["api_url_address"])
	}
	backend, err := opener(ctx, AliyunDriveOptions{
		DriveType:          strings.TrimSpace(spec.Config["drive_type"]),
		DriveID:            strings.TrimSpace(spec.Config["drive_id"]),
		ClientID:           strings.TrimSpace(spec.Config["client_id"]),
		ClientSecret:       strings.TrimSpace(spec.Config["client_secret"]),
		RefreshToken:       strings.TrimSpace(spec.Config["refresh_token"]),
		AccessToken:        strings.TrimSpace(spec.Config["access_token"]),
		TokenExpiresAt:     parseRFC3339Time(spec.Config["token_expires_at"]),
		OAuthTokenURL:      oauthURL,
		RootFolderID:       strings.TrimSpace(spec.Config["root_folder_id"]),
		RemoveWay:          strings.TrimSpace(spec.Config["remove_way"]),
		RapidUpload:        parseBoolDefault(spec.Config["rapid_upload"], true),
		InternalUpload:     parseBoolFlag(spec.Config["internal_upload"]),
		UploadConcurrency:  parsePositiveInt(spec.Config["upload_concurrency"]),
		UserAgent:          strings.TrimSpace(spec.Config["user_agent"]),
		HTTPClient:         httpClient,
		ProxyURL:           effectiveProxy,
		InsecureSkipVerify: insecureSkipVerify,
		RateLimitQPS:       qps,
		Pacer:              pacer,
		OnCredentialUpdate: onCredUpdate,
		APIBaseURL:         strings.TrimSpace(spec.Config["api_base_url"]),
		OAuthBaseURL:       strings.TrimSpace(spec.Config["oauth_base_url"]),
	})
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func (f *Factory) openDirectBaiduPan(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
) (Backend, error) {
	opener := f.baidupanOpener
	if opener == nil {
		opener = GetBaiduPanOpener()
	}
	if opener == nil {
		return nil, errors.New("baidupan backend opener is not registered: call provider.RegisterBaiduPanOpener first")
	}
	httpClient, err := NewHTTPClient(effectiveProxy, insecureSkipVerify, 0)
	if err != nil {
		return nil, fmt.Errorf("configure baidupan http client: %w", err)
	}
	qps := spec.RateLimitQPS
	if qps <= 0 {
		qps = parsePositiveFloat(spec.Config["rate_limit_qps"])
	}
	oauthURL := strings.TrimSpace(spec.Config["oauth_token_url"])
	if oauthURL == "" {
		oauthURL = strings.TrimSpace(spec.Config["api_url_address"])
	}
	backend, err := opener(ctx, BaiduPanOptions{
		ClientID:             strings.TrimSpace(spec.Config["client_id"]),
		ClientSecret:         strings.TrimSpace(spec.Config["client_secret"]),
		RefreshToken:         strings.TrimSpace(spec.Config["refresh_token"]),
		AccessToken:          strings.TrimSpace(spec.Config["access_token"]),
		TokenExpiresAt:       parseRFC3339Time(spec.Config["token_expires_at"]),
		OAuthTokenURL:        oauthURL,
		RootPath:             strings.TrimSpace(spec.Config["root_path"]),
		DownloadAPI:          strings.TrimSpace(spec.Config["download_api"]),
		CustomCrackUA:        strings.TrimSpace(spec.Config["custom_crack_ua"]),
		UploadAPI:            strings.TrimSpace(spec.Config["upload_api"]),
		UseDynamicUploadAPI:  parseBoolDefault(spec.Config["use_dynamic_upload_api"], true),
		CustomUploadPartSize: parsePositiveInt64(spec.Config["custom_upload_part_size"]),
		UploadConcurrency:    parsePositiveInt(spec.Config["upload_concurrency"]),
		UserAgent:            strings.TrimSpace(spec.Config["user_agent"]),
		HTTPClient:           httpClient,
		ProxyURL:             effectiveProxy,
		InsecureSkipVerify:   insecureSkipVerify,
		RateLimitQPS:         qps,
		Pacer:                pacer,
		Session:              f.baidupanSession(spec),
		SkipRefresh:          spec.SkipCredentialRefresh,
		APIBaseURL:           strings.TrimSpace(spec.Config["api_base_url"]),
		OAuthBaseURL:         strings.TrimSpace(spec.Config["oauth_base_url"]),
		UploadBaseURL:        strings.TrimSpace(spec.Config["upload_base_url"]),
	})
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func (f *Factory) openDirectWPS(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
) (Backend, error) {
	opener := f.wpsOpener
	if opener == nil {
		opener = GetWPSOpener()
	}
	if opener == nil {
		return nil, errors.New("wps backend opener is not registered: call provider.RegisterWPSOpener first")
	}
	backend, err := opener(ctx, WPSOptions{
		Cookie:             spec.Config["cookie"],
		Mode:               strings.TrimSpace(spec.Config["mode"]),
		UserAgent:          strings.TrimSpace(spec.Config["user_agent"]),
		ProxyURL:           effectiveProxy,
		InsecureSkipVerify: insecureSkipVerify,
		RateLimitQPS:       pacer.BaseQPS(),
		Pacer:              pacer,
		LoginBaseURL:       strings.TrimSpace(spec.Config["login_base_url"]),
		PersonalBaseURL:    strings.TrimSpace(spec.Config["personal_base_url"]),
		BusinessBaseURL:    strings.TrimSpace(spec.Config["business_base_url"]),
		Session:            f.wpsSession(spec),
	})
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func (f *Factory) openDirectS3(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
) (Backend, error) {
	opener := f.s3Opener
	if opener == nil {
		opener = GetS3Opener()
	}
	if opener == nil {
		return nil, errors.New("s3 backend opener is not registered: call provider.RegisterS3Opener first")
	}

	proxyURL := effectiveProxy
	if proxyURL == "" {
		if cfgProxy := strings.TrimSpace(spec.Config["proxy_url"]); cfgProxy != "" {
			if err := ValidateProxySetting(cfgProxy); err != nil {
				return nil, err
			}
			proxyURL = cfgProxy
		}
	}

	disableHTTP2 := parseBoolFlag(spec.Config["disable_http2"])
	httpClient, err := NewHTTPClientWithOptions(HTTPClientOptions{
		ProxyURL:           proxyURL,
		InsecureSkipVerify: insecureSkipVerify,
		DisableHTTP2:       disableHTTP2,
	})
	if err != nil {
		return nil, fmt.Errorf("configure s3 http client: %w", err)
	}

	var forcePathStyle *bool
	if rawFPS := strings.TrimSpace(spec.Config["force_path_style"]); rawFPS != "" {
		v := parseBoolFlag(rawFPS)
		forcePathStyle = &v
	}

	var chunkSize int64
	if rawChunk := strings.TrimSpace(spec.Config["chunk_size"]); rawChunk != "" {
		parsed, parseErr := parseConfiguredS3ChunkSize(rawChunk)
		if parseErr != nil {
			return nil, parseErr
		}
		chunkSize = parsed
	}

	var uploadConc int
	if rawConc := strings.TrimSpace(spec.Config["upload_concurrency"]); rawConc != "" {
		if parsed, parseErr := strconv.Atoi(rawConc); parseErr == nil && parsed > 0 {
			uploadConc = parsed
		}
	}

	qps := spec.RateLimitQPS
	if qps <= 0 {
		if raw := strings.TrimSpace(spec.Config["rate_limit_qps"]); raw != "" {
			if parsed, parseErr := strconv.ParseFloat(raw, 64); parseErr == nil && parsed > 0 {
				qps = parsed
			}
		}
	}

	backend, err := opener(ctx, S3Options{
		Provider:             strings.TrimSpace(spec.Config["provider"]),
		Endpoint:             strings.TrimSpace(spec.Config["endpoint"]),
		Region:               strings.TrimSpace(spec.Config["region"]),
		Bucket:               strings.TrimSpace(spec.Config["bucket"]),
		AccessKeyID:          strings.TrimSpace(spec.Config["access_key_id"]),
		SecretAccessKey:      spec.Config["secret_access_key"],
		SessionToken:         strings.TrimSpace(spec.Config["session_token"]),
		UserAgentSuffix:      spec.Config["user_agent_suffix"],
		ForcePathStyle:       forcePathStyle,
		ACL:                  strings.TrimSpace(spec.Config["acl"]),
		StorageClass:         strings.TrimSpace(spec.Config["storage_class"]),
		ServerSideEncryption: strings.TrimSpace(spec.Config["server_side_encryption"]),
		ChunkSize:            chunkSize,
		UploadConcurrency:    uploadConc,
		DirectoryMarkers:     parseBoolFlag(spec.Config["directory_markers"]),
		HTTPClient:           httpClient,
		ProxyURL:             proxyURL,
		InsecureSkipVerify:   insecureSkipVerify,
		DisableHTTP2:         disableHTTP2,
		ListVersion:          strings.TrimSpace(spec.Config["list_version"]),
		ETagMD5Mode:          canonicalS3ETagMD5Mode(spec.Config["etag_md5"]),
		RateLimitQPS:         qps,
		Pacer:                pacer,
	})
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func (f *Factory) openDirectXunlei(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
	persistUpdate func(map[string]string) error,
) (Backend, error) {
	opener := f.xunleiOpener
	if opener == nil {
		opener = GetXunleiOpener()
	}
	if opener == nil {
		return nil, errors.New("xunlei backend opener is not registered: call provider.RegisterXunleiOpener first")
	}

	opts, err := xunleiOptions(func(key string) string { return spec.Config[key] })
	if err != nil {
		return nil, err
	}
	opts.HTTPClient, err = NewHTTPClient(effectiveProxy, insecureSkipVerify, 0)
	if err != nil {
		return nil, fmt.Errorf("configure xunlei http client: %w", err)
	}
	opts.ProxyURL = effectiveProxy
	opts.InsecureSkipVerify = insecureSkipVerify
	opts.RateLimitQPS = pacer.BaseQPS()
	opts.Pacer = pacer
	opts.SkipCredentialRefresh = opts.SkipCredentialRefresh || spec.SkipCredentialRefresh
	opts.OnCredentialUpdate = persistUpdate

	backend, err := opener(ctx, opts)
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func (f *Factory) openDirectGuangYaPan(
	ctx context.Context,
	spec RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
	persistUpdate func(map[string]string) error,
) (Backend, error) {
	opener := f.guangyapanOpener
	if opener == nil {
		opener = GetGuangYaPanOpener()
	}
	if opener == nil {
		return nil, errors.New("guangyapan backend opener is not registered: call provider.RegisterGuangYaPanOpener first")
	}

	httpClient, err := NewHTTPClient(effectiveProxy, insecureSkipVerify, 0)
	if err != nil {
		return nil, fmt.Errorf("configure guangyapan http client: %w", err)
	}

	onCredentialUpdate := persistUpdate

	backend, err := opener(ctx, GuangYaPanOptions{
		AccessToken:           strings.TrimSpace(spec.Config["access_token"]),
		RefreshToken:          strings.TrimSpace(spec.Config["refresh_token"]),
		TokenExpiresAt:        parseRFC3339Time(spec.Config["token_expires_at"]),
		ClientID:              strings.TrimSpace(spec.Config["client_id"]),
		ClientSecret:          spec.Config["client_secret"],
		DeviceID:              strings.TrimSpace(spec.Config["device_id"]),
		DeviceSign:            strings.TrimSpace(spec.Config["device_sign"]),
		RootFolderID:          strings.TrimSpace(spec.Config["root_folder_id"]),
		RootPath:              strings.TrimSpace(spec.Config["root_path"]),
		APIBaseURL:            strings.TrimSpace(spec.Config["api_base_url"]),
		AccountBaseURL:        strings.TrimSpace(spec.Config["account_base_url"]),
		UserAgent:             strings.TrimSpace(spec.Config["user_agent"]),
		HTTPClient:            httpClient,
		ProxyURL:              effectiveProxy,
		InsecureSkipVerify:    insecureSkipVerify,
		RateLimitQPS:          EffectiveQPS(spec),
		Pacer:                 pacer,
		UploadConcurrency:     parsePositiveInt(spec.Config["upload_concurrency"]),
		OnCredentialUpdate:    onCredentialUpdate,
		SkipCredentialRefresh: spec.SkipCredentialRefresh,
	})
	if err != nil {
		return nil, err
	}
	if remoteRoot != "" {
		return &rootScopedBackend{inner: backend, root: remoteRoot, pacer: pacer}, nil
	}
	return backend, nil
}

func (f *Factory) resolveProxy(ctx context.Context, specProxy string) string {
	if p := strings.TrimSpace(specProxy); p != "" {
		return p
	}
	if f.globalProxyFunc != nil {
		return strings.TrimSpace(f.globalProxyFunc(ctx))
	}
	return ""
}

func (f *Factory) buildDeltaClient(
	spec RemoteSpec,
	baseSection string,
	effectiveProxy string,
	insecureSkipVerify bool,
	remoteRoot string,
	pacer *AdaptivePacer,
	rfs fs.Fs,
) (DeltaProvider, error) {
	if spec.CryptEnabled || spec.CompressionEnabled {
		return nil, nil
	}
	switch spec.Driver {
	case DriverOneDrive:
		httpClient, err := NewHTTPClient(effectiveProxy, insecureSkipVerify, 60*time.Second)
		if err != nil {
			return nil, fmt.Errorf("configure onedrive delta http client: %w", err)
		}
		httpClient.Transport = pacedRcloneTransport{base: httpClient.Transport, driver: DriverOneDrive, pacer: pacer}
		getToken, forceRefresh := f.oauthTokenFuncs(spec, baseSection, httpClient)
		return NewOneDriveDeltaClient(OneDriveDeltaConfig{
			BaseURL:               strings.TrimSpace(spec.Config["graph_base_url"]),
			Region:                strings.TrimSpace(spec.Config["region"]),
			DriveID:               strings.TrimSpace(spec.Config["drive_id"]),
			RemoteRoot:            remoteRoot,
			HTTPClient:            httpClient,
			TokenFunc:             getToken,
			ForceRefreshTokenFunc: forceRefresh,
		}), nil

	case DriverGDrive:
		httpClient, err := NewHTTPClient(effectiveProxy, insecureSkipVerify, 60*time.Second)
		if err != nil {
			return nil, fmt.Errorf("configure gdrive delta http client: %w", err)
		}
		client := NewGDriveDeltaClient(GDriveDeltaConfig{
			BaseURL:     strings.TrimSpace(spec.Config["api_base_url"]),
			TeamDriveID: strings.TrimSpace(spec.Config["team_drive"]),
			HTTPClient:  httpClient,
			Pacer:       pacer,
		})
		getToken, _ := f.oauthTokenFuncs(spec, baseSection, client.httpClient)
		client.tokenFunc = getToken
		client.rootFS, _ = rfs.(*drive.Fs)
		return client, nil

	default:
		return nil, nil
	}
}

const oauthRefreshLeeway = 2 * time.Minute

func (f *Factory) oauthTokenFuncs(spec RemoteSpec, section string, httpClient *http.Client) (func(context.Context) (string, error), func(context.Context, string) (string, error)) {
	var refreshMu sync.Mutex
	driver := spec.Driver
	region := strings.TrimSpace(spec.Config["region"])
	tenant := strings.TrimSpace(spec.Config["tenant_id"])
	if tenant == "" {
		tenant = strings.TrimSpace(spec.Config["tenant"])
	}
	clientID := strings.TrimSpace(spec.Config["client_id"])
	clientSecret := strings.TrimSpace(spec.Config["client_secret"])
	var gdriveTokenURL string
	if driver == DriverGDrive {
		values, _ := f.storage.GetSection(section)
		clientID, clientSecret, gdriveTokenURL = drive.OAuthClientCredentials(configmap.Simple(values))
	}
	if driver == DriverOneDrive {
		clientSecret = oneDriveClientSecret(spec.Config)
	}

	readToken := func() (*OAuthToken, error) {
		raw, ok := f.storage.GetValue(section, "token")
		if !ok || strings.TrimSpace(raw) == "" {
			return nil, fmt.Errorf("%w: empty oauth token in section %q", ErrAuthExpired, section)
		}
		var tok OAuthToken
		if err := json.Unmarshal([]byte(raw), &tok); err != nil {
			return nil, fmt.Errorf("parse oauth token in section %q: %w", section, err)
		}
		return &tok, nil
	}

	refreshLocked := func(ctx context.Context, tok *OAuthToken, refresh string) (string, error) {
		var (
			refreshed *OAuthToken
			err       error
		)
		switch driver {
		case DriverOneDrive:
			refreshed, err = RefreshOneDriveToken(ctx, httpClient, region, tenant, clientID, clientSecret, refresh)
		case DriverGDrive:
			refreshed, err = refreshGDriveToken(ctx, httpClient, gdriveTokenURL, clientID, clientSecret, refresh)
		default:
			return "", fmt.Errorf("%w: unsupported oauth refresh driver %q in section %q", ErrAuthExpired, driver, section)
		}
		if err != nil {
			return "", err
		}

		if strings.TrimSpace(refreshed.TokenType) == "" && strings.TrimSpace(tok.TokenType) != "" {
			refreshed.TokenType = tok.TokenType
		}
		if strings.TrimSpace(refreshed.Scope) == "" && strings.TrimSpace(tok.Scope) != "" {
			refreshed.Scope = tok.Scope
		}

		raw, err := json.Marshal(refreshed)
		if err != nil {
			return "", fmt.Errorf("marshal refreshed oauth token in section %q: %w", section, err)
		}
		f.storage.SetValue(section, "token", string(raw))
		return strings.TrimSpace(refreshed.AccessToken), nil
	}

	getToken := func(ctx context.Context) (string, error) {
		tok, err := readToken()
		if err != nil {
			return "", err
		}
		access := strings.TrimSpace(tok.AccessToken)
		refresh := strings.TrimSpace(tok.RefreshToken)

		// Fast path: non-empty access token with >2m remaining before expiry.
		if !tok.Expiry.IsZero() && time.Until(tok.Expiry) > oauthRefreshLeeway && access != "" {
			return access, nil
		}
		// Static token with no expiry and no refresh_token.
		if tok.Expiry.IsZero() && access != "" && refresh == "" {
			return access, nil
		}
		// Expired (or missing access_token) with no refresh_token available.
		if refresh == "" {
			if !tok.Expiry.IsZero() && time.Until(tok.Expiry) > 0 && access != "" {
				return access, nil
			}
			return "", fmt.Errorf("%w: oauth token expired and missing refresh_token in section %q", ErrAuthExpired, section)
		}

		// Double-checked per-section locking ensures concurrent Delta calls for the
		// same remote perform only a single token refresh.
		refreshMu.Lock()
		defer refreshMu.Unlock()

		tok, err = readToken()
		if err != nil {
			return "", err
		}
		access = strings.TrimSpace(tok.AccessToken)
		refresh = strings.TrimSpace(tok.RefreshToken)

		if !tok.Expiry.IsZero() && time.Until(tok.Expiry) > oauthRefreshLeeway && access != "" {
			return access, nil
		}
		if refresh == "" {
			if (tok.Expiry.IsZero() || time.Until(tok.Expiry) > 0) && access != "" {
				return access, nil
			}
			return "", fmt.Errorf("%w: oauth token expired and missing refresh_token in section %q", ErrAuthExpired, section)
		}

		return refreshLocked(ctx, tok, refresh)
	}

	forceRefresh := func(ctx context.Context, failedToken string) (string, error) {
		failedToken = strings.TrimSpace(failedToken)
		if spec.SkipCredentialRefresh {
			return "", fmt.Errorf("%w: oauth credential refresh disabled in section %q", ErrAuthExpired, section)
		}

		refreshMu.Lock()
		defer refreshMu.Unlock()

		tok, err := readToken()
		if err != nil {
			return "", err
		}
		access := strings.TrimSpace(tok.AccessToken)
		refresh := strings.TrimSpace(tok.RefreshToken)

		// Compare-and-refresh: if another goroutine (or rclone) already rotated
		// the token away from failedToken, reuse the newer valid token.
		if failedToken != "" && access != "" && access != failedToken && (tok.Expiry.IsZero() || time.Until(tok.Expiry) > oauthRefreshLeeway) {
			return access, nil
		}
		if refresh == "" {
			return "", fmt.Errorf("%w: oauth token expired and missing refresh_token in section %q", ErrAuthExpired, section)
		}

		return refreshLocked(ctx, tok, refresh)
	}

	return getToken, forceRefresh
}

func (f *Factory) ensureOneDriveDriveMeta(
	ctx context.Context,
	spec *RemoteSpec,
	effectiveProxy string,
	insecureSkipVerify bool,
	pacer *AdaptivePacer,
	persistUpdate func(map[string]string) error,
) error {
	if spec == nil {
		return nil
	}
	if strings.TrimSpace(spec.Config["drive_id"]) != "" && strings.TrimSpace(spec.Config["drive_type"]) != "" {
		return nil
	}
	rawTok := strings.TrimSpace(spec.Config["token"])
	if rawTok == "" {
		return nil
	}

	var tok OAuthToken
	if err := json.Unmarshal([]byte(rawTok), &tok); err != nil {
		return fmt.Errorf("parse onedrive token for drive discovery: %w", err)
	}

	httpClient, err := NewHTTPClient(effectiveProxy, insecureSkipVerify, 20*time.Second)
	if err != nil {
		return fmt.Errorf("configure onedrive drive discovery http client: %w", err)
	}
	defer httpClient.CloseIdleConnections()
	httpClient.Transport = pacedRcloneTransport{base: httpClient.Transport, driver: DriverOneDrive, pacer: pacer}

	cfg := cloneStringMap(spec.Config)
	region := strings.TrimSpace(cfg["region"])
	tenant := strings.TrimSpace(cfg["tenant_id"])
	if tenant == "" {
		tenant = strings.TrimSpace(cfg["tenant"])
	}
	clientID := strings.TrimSpace(cfg["client_id"])
	clientSecret := oneDriveClientSecret(cfg)
	graphBase := strings.TrimSpace(cfg["graph_base_url"])
	driveID := strings.TrimSpace(cfg["drive_id"])

	refreshIfPossible := func() (string, error) {
		refreshed, rerr := RefreshOneDriveToken(ctx, httpClient, region, tenant, clientID, clientSecret, tok.RefreshToken)
		if rerr != nil {
			return "", rerr
		}
		if strings.TrimSpace(refreshed.TokenType) == "" && strings.TrimSpace(tok.TokenType) != "" {
			refreshed.TokenType = tok.TokenType
		}
		if strings.TrimSpace(refreshed.Scope) == "" && strings.TrimSpace(tok.Scope) != "" {
			refreshed.Scope = tok.Scope
		}
		raw, merr := json.Marshal(refreshed)
		if merr != nil {
			return "", fmt.Errorf("marshal refreshed onedrive token: %w", merr)
		}
		tok = *refreshed
		cfg["token"] = string(raw)
		return strings.TrimSpace(refreshed.AccessToken), nil
	}

	accessToken := strings.TrimSpace(tok.AccessToken)
	canRefresh := !spec.SkipCredentialRefresh && strings.TrimSpace(tok.RefreshToken) != ""
	refreshedOnce := false
	if canRefresh && (accessToken == "" || (!tok.Expiry.IsZero() && time.Until(tok.Expiry) <= 30*time.Second)) {
		nextToken, rerr := refreshIfPossible()
		if rerr != nil {
			return rerr
		}
		accessToken = nextToken
		refreshedOnce = true
	}

	info, err := DiscoverOneDriveDriveByID(ctx, httpClient, region, graphBase, driveID, accessToken)
	if errors.Is(err, ErrAuthExpired) && canRefresh && !refreshedOnce {
		nextToken, rerr := refreshIfPossible()
		if rerr != nil {
			return rerr
		}
		info, err = DiscoverOneDriveDriveByID(ctx, httpClient, region, graphBase, driveID, nextToken)
	}
	if err != nil {
		return ClassifyError(fmt.Errorf("discover onedrive drive metadata: %w", err))
	}

	if strings.TrimSpace(cfg["drive_id"]) == "" {
		cfg["drive_id"] = info.DriveID
	}
	if strings.TrimSpace(cfg["drive_type"]) == "" {
		cfg["drive_type"] = info.DriveType
	}
	spec.Config = cfg

	if persistUpdate != nil {
		if err := persistUpdate(cfg); err != nil {
			return fmt.Errorf("save discovered onedrive configuration: %w", err)
		}
	}
	return nil
}

func buildRcloneSectionValues(spec RemoteSpec, effectiveProxy string, insecureSkipVerify bool) (map[string]string, error) {
	return buildRcloneSectionValuesValidated(spec, effectiveProxy, insecureSkipVerify, false)
}

func buildRcloneSectionValuesValidated(spec RemoteSpec, effectiveProxy string, insecureSkipVerify, alreadyValidated bool) (map[string]string, error) {
	vals := make(map[string]string, len(spec.Config)+4)
	for k, v := range spec.Config {
		if k == "insecure_skip_verify" || k == "graph_base_url" ||
			(k == "api_base_url" && spec.Driver != DriverWopan && spec.Driver != DriverGuangYaPan && spec.Driver != DriverPikPak) {
			continue
		}
		vals[k] = v
	}

	switch spec.Driver {
	case DriverWebDAV:
		vals["type"] = "webdav"
		vals["vendor"] = normalizeWebDAVVendor(spec.Config["vendor"])
		if rawPass := spec.Config["pass"]; rawPass != "" {
			obscured, err := EnsureObscured(rawPass)
			if err != nil {
				return nil, fmt.Errorf("obscure webdav password: %w", err)
			}
			vals["pass"] = obscured
		}

	case DriverOneDrive:
		vals["type"] = "onedrive"
		if normRegion, err := NormalizeOneDriveRegion(vals["region"]); err == nil {
			vals["region"] = normRegion
		}
		if secret := oneDriveClientSecret(spec.Config); secret != "" {
			vals["client_secret"] = secret
		} else {
			delete(vals, "client_secret")
		}
		// Map opensync's tenant_id field to rclone's native `tenant` option when set to a non-default tenant.
		if strings.TrimSpace(vals["tenant"]) == "" {
			if tid := strings.TrimSpace(vals["tenant_id"]); tid != "" && !strings.EqualFold(tid, "common") {
				vals["tenant"] = tid
			}
		}

	case DriverGDrive:
		vals["type"] = "drive"
		for _, key := range []string{"client_id", "client_secret", "team_drive", "root_folder_id", "token_url"} {
			vals[key] = strings.TrimSpace(vals[key])
		}
		if vals["token_url"] == "" {
			if endpoint := resolveGDriveTokenEndpoint(); endpoint != GDriveTokenEndpoint {
				vals["token_url"] = endpoint
			}
		}
		if strings.TrimSpace(vals["skip_gdocs"]) == "" {
			vals["skip_gdocs"] = "true"
		}

	case DriverDropbox:
		if err := validateDropboxChunkSize(spec.Config["chunk_size"]); err != nil {
			return nil, err
		}
		vals["type"] = "dropbox"
		vals["token"] = strings.TrimSpace(spec.Config["token"])
		for _, key := range []string{"client_id", "client_secret", "chunk_size"} {
			if value := strings.TrimSpace(spec.Config[key]); value != "" {
				vals[key] = value
			} else {
				delete(vals, key)
			}
		}
		if strings.TrimSpace(vals["chunk_size"]) == "" {
			vals["chunk_size"] = fs.SizeSuffix(dropboxDefaultChunkSize).String()
		}
		for _, key := range []string{"shared_files", "shared_folders", "skip_shared_folders", "skip_unowned_folders"} {
			if value := strings.TrimSpace(spec.Config[key]); value != "" {
				vals[key] = value
			} else {
				delete(vals, key)
			}
		}

	case DriverMega:
		vals["type"] = "mega"
		vals["user"] = strings.TrimSpace(spec.Config["user"])
		vals["2fa"] = strings.TrimSpace(spec.Config["2fa"])
		for _, key := range []string{"session_id", "master_key"} {
			if value := strings.TrimSpace(spec.Config[key]); value != "" {
				vals[key] = value
			} else {
				delete(vals, key)
			}
		}
		if rawPass := spec.Config["pass"]; rawPass != "" {
			obscured, err := EnsureObscured(rawPass)
			if err != nil {
				return nil, fmt.Errorf("obscure mega password: %w", err)
			}
			vals["pass"] = obscured
		} else {
			delete(vals, "pass")
		}
		for _, key := range []string{"hard_delete", "use_https"} {
			if value := strings.TrimSpace(spec.Config[key]); value != "" {
				vals[key] = value
			} else {
				vals[key] = "false"
			}
		}

	case DriverPCloud:
		vals["type"] = "pcloud"
		vals["token"] = strings.TrimSpace(spec.Config["token"])
		if vals["token"] == "" {
			return nil, errors.New("pcloud token is missing")
		}
		vals["hostname"] = NormalizePCloudHostname(spec.Config["hostname"])
		vals["root_folder_id"] = normalizePCloudRootFolderID(spec.Config["root_folder_id"])
		vals["username"] = strings.TrimSpace(spec.Config["username"])
		if vals["username"] == "" {
			delete(vals, "username")
		}
		for _, key := range []string{"client_id", "client_secret"} {
			if value := strings.TrimSpace(spec.Config[key]); value != "" {
				vals[key] = value
			} else {
				delete(vals, key)
			}
		}
		if rawPass := spec.Config["password"]; rawPass != "" {
			obscured, err := EnsureObscured(rawPass)
			if err != nil {
				return nil, fmt.Errorf("obscure pcloud password: %w", err)
			}
			vals["password"] = obscured
		} else {
			delete(vals, "password")
		}

	case DriverICloudDrive:
		vals["type"] = "iclouddrive"
		vals["service"] = "drive"
		vals["disable_webservices_cache"] = "true"
		vals["apple_id"] = strings.TrimSpace(spec.Config["apple_id"])
		if rawPass := spec.Config["password"]; rawPass != "" {
			obscured, err := EnsureObscured(rawPass)
			if err != nil {
				return nil, fmt.Errorf("obscure icloud password: %w", err)
			}
			vals["password"] = obscured
		} else {
			delete(vals, "password")
		}
		for _, key := range []string{"trust_token", "cookies", "client_id"} {
			if value := strings.TrimSpace(spec.Config[key]); value != "" {
				vals[key] = value
			} else {
				delete(vals, key)
			}
		}
		region, err := NormalizeICloudRegion(spec.Config["region"])
		if err != nil {
			return nil, err
		}
		vals["region"] = region

	case DriverQuark, DriverUC:
		vals["type"] = string(spec.Driver)
		vals["provider"] = string(spec.Driver)
		if spec.RateLimitQPS > 0 {
			vals["rate_limit_qps"] = strconv.FormatFloat(spec.RateLimitQPS, 'f', -1, 64)
		}
		if effectiveProxy != "" {
			vals["proxy_url"] = effectiveProxy
		}
		if insecureSkipVerify {
			vals["insecure_skip_verify"] = "true"
		}

	case DriverPan123, DriverCloud189, DriverCloud139, DriverWopan, DriverPan115, DriverAliyunDrive, DriverBaiduPan, DriverCtFile, DriverHuaweiDrive, DriverWPS, DriverXunlei, DriverGuangYaPan, DriverPikPak:
		vals["type"] = string(spec.Driver)
		if spec.RateLimitQPS > 0 {
			vals["rate_limit_qps"] = strconv.FormatFloat(spec.RateLimitQPS, 'f', -1, 64)
		}
		if effectiveProxy != "" {
			vals["proxy_url"] = effectiveProxy
		}
		if insecureSkipVerify {
			vals["insecure_skip_verify"] = "true"
		}
		if spec.Driver == DriverGuangYaPan {
			if spec.SkipCredentialRefresh {
				vals["skip_credential_refresh"] = "true"
			} else {
				delete(vals, "skip_credential_refresh")
			}
		}
		if spec.Driver == DriverPikPak && spec.SkipCredentialRefresh {
			vals["skip_credential_refresh"] = "true"
		}

	case DriverSFTP:
		if !alreadyValidated {
			if err := ValidateSFTPConfig(spec.Config); err != nil {
				return nil, err
			}
		}
		vals["type"] = "sftp"
		delete(vals, "auth_mode")
		if host := strings.TrimSpace(spec.Config["host"]); host != "" {
			vals["host"] = host
		} else {
			delete(vals, "host")
		}
		if user := strings.TrimSpace(spec.Config["user"]); user != "" {
			vals["user"] = user
		} else {
			delete(vals, "user")
		}
		port := strings.TrimSpace(spec.Config["port"])
		if port == "" {
			port = "22"
		}
		vals["port"] = port

		if rawPass := spec.Config["pass"]; rawPass != "" {
			obscured, err := EnsureObscured(rawPass)
			if err != nil {
				return nil, fmt.Errorf("obscure sftp password: %w", err)
			}
			vals["pass"] = obscured
		} else {
			delete(vals, "pass")
		}
		if rawKeyPass := spec.Config["key_file_pass"]; rawKeyPass != "" {
			obscured, err := EnsureObscured(rawKeyPass)
			if err != nil {
				return nil, fmt.Errorf("obscure sftp key_file_pass: %w", err)
			}
			vals["key_file_pass"] = obscured
		} else {
			delete(vals, "key_file_pass")
		}
		if rawPEM := strings.TrimSpace(spec.Config["key_pem"]); rawPEM != "" {
			normPEM := strings.ReplaceAll(rawPEM, "\r\n", "\n")
			normPEM = strings.ReplaceAll(normPEM, "\r", "\n")
			normPEM = strings.ReplaceAll(normPEM, "\n", `\n`)
			vals["key_pem"] = normPEM
		} else {
			delete(vals, "key_pem")
		}

		delete(vals, "known_hosts")
		if khf := strings.TrimSpace(vals["known_hosts_file"]); khf != "" {
			vals["known_hosts_file"] = khf
		} else {
			delete(vals, "known_hosts_file")
		}
		combinedHostKeys := strings.TrimSpace(strings.Join([]string{
			spec.Config["host_keys"],
			spec.Config["known_hosts"],
		}, "\n"))
		normalized, err := NormalizeSFTPHostKeysStrict(combinedHostKeys)
		if err != nil {
			return nil, err
		}
		if normalized != "" {
			vals["host_keys"] = normalized
			if strings.EqualFold(vals["known_hosts_file"], "none") {
				delete(vals, "known_hosts_file")
			}
		} else {
			delete(vals, "host_keys")
			if vals["known_hosts_file"] == "" && !parseBoolFlag(vals["pin_host_key"]) {
				vals["known_hosts_file"] = "none"
			}
		}

		for _, k := range []string{
			"shell_type", "disable_hashcheck", "set_modtime",
			"idle_timeout", "concurrency", "chunk_size",
			"key_file", "pubkey", "pubkey_file",
		} {
			if v := strings.TrimSpace(spec.Config[k]); v != "" {
				vals[k] = v
			} else {
				delete(vals, k)
			}
		}

		delete(vals, "proxy_url")
		delete(vals, "http_proxy")
		delete(vals, "socks_proxy")
		sftpProxy := strings.TrimSpace(effectiveProxy)
		if sftpProxy == "" {
			sftpProxy = strings.TrimSpace(spec.Config["proxy_url"])
		}
		if sftpProxy != "" && !strings.EqualFold(sftpProxy, "direct") {
			proxyURL, err := parseProxySetting(sftpProxy)
			if err != nil {
				return nil, err
			}
			switch strings.ToLower(proxyURL.Scheme) {
			case "http", "https":
				vals["http_proxy"] = sftpProxy
			case "socks5", "socks5h":
				socksProxy := proxyURL.Host
				if proxyURL.User != nil {
					credentials := proxyURL.User.Username()
					if password, ok := proxyURL.User.Password(); ok {
						credentials += ":" + password
					}
					socksProxy = credentials + "@" + socksProxy
				}
				vals["socks_proxy"] = socksProxy
			}
		}

	case DriverSMB:
		vals["type"] = "smb"
		if host := strings.TrimSpace(spec.Config["host"]); host != "" {
			vals["host"] = host
		} else {
			delete(vals, "host")
		}
		port := strings.TrimSpace(spec.Config["port"])
		if port == "" {
			port = "445"
		}
		vals["port"] = port
		if user := strings.TrimSpace(spec.Config["user"]); user != "" {
			vals["user"] = user
		} else {
			delete(vals, "user")
		}
		if rawPass := spec.Config["pass"]; rawPass != "" {
			obscured, err := EnsureObscured(rawPass)
			if err != nil {
				return nil, fmt.Errorf("obscure smb password: %w", err)
			}
			vals["pass"] = obscured
		} else {
			delete(vals, "pass")
		}
		domain := strings.TrimSpace(spec.Config["domain"])
		if domain == "" {
			domain = "WORKGROUP"
		}
		vals["domain"] = domain

		for _, k := range []string{
			"spn", "hide_special_share", "case_insensitive", "idle_timeout",
		} {
			if v := strings.TrimSpace(spec.Config[k]); v != "" {
				vals[k] = v
			} else {
				delete(vals, k)
			}
		}

	case DriverS3:
		vals["type"] = "s3"
		for _, k := range []string{
			"provider", "endpoint", "region", "bucket", "access_key_id",
			"session_token", "force_path_style", "acl", "storage_class",
			"server_side_encryption", "chunk_size", "upload_concurrency",
			"directory_markers", "proxy_url", "rate_limit_qps",
			"disable_http2", "list_version", "etag_md5", "user_agent_suffix",
		} {
			if v := strings.TrimSpace(spec.Config[k]); v != "" {
				vals[k] = v
			} else {
				delete(vals, k)
			}
		}
		if spec.Config["secret_access_key"] != "" {
			vals["secret_access_key"] = spec.Config["secret_access_key"]
		} else {
			delete(vals, "secret_access_key")
		}
		if raw := strings.TrimSpace(spec.Config["etag_md5"]); raw != "" {
			vals["etag_md5"] = canonicalS3ETagMD5Mode(raw)
		}
		if spec.RateLimitQPS > 0 {
			vals["rate_limit_qps"] = strconv.FormatFloat(spec.RateLimitQPS, 'f', -1, 64)
		}
		if effectiveProxy != "" {
			vals["proxy_url"] = effectiveProxy
		}
		if insecureSkipVerify {
			vals["insecure_skip_verify"] = "true"
		}

	case DriverBox:
		srcCfg := spec.Config
		if !alreadyValidated {
			normalized, err := NormalizeBoxConfig(spec.Config)
			if err != nil {
				return nil, err
			}
			srcCfg = normalized
		}
		vals = cloneStringMap(srcCfg)
		vals["type"] = "box"
		delete(vals, "auth_mode")
		delete(vals, "box_config_file")
		delete(vals, "insecure_skip_verify")
		if spec.RateLimitQPS > 0 {
			vals["rate_limit_qps"] = strconv.FormatFloat(spec.RateLimitQPS, 'f', -1, 64)
		}
		if effectiveProxy != "" {
			vals["proxy_url"] = effectiveProxy
		}
		if insecureSkipVerify {
			vals["insecure_skip_verify"] = "true"
		}

	case DriverAzureBlob:
		srcCfg := spec.Config
		if !alreadyValidated {
			normalized, err := NormalizeAzureBlobConfig(spec.Config)
			if err != nil {
				return nil, err
			}
			srcCfg = normalized
		}
		vals = cloneStringMap(srcCfg)
		vals["type"] = "azureblob"
		delete(vals, "auth_mode")
		delete(vals, "container")
		delete(vals, "insecure_skip_verify")
		if spec.RateLimitQPS > 0 {
			vals["rate_limit_qps"] = strconv.FormatFloat(spec.RateLimitQPS, 'f', -1, 64)
		}
		if effectiveProxy != "" {
			vals["proxy_url"] = effectiveProxy
		}
		if insecureSkipVerify {
			vals["insecure_skip_verify"] = "true"
		}

	case DriverSeafile:
		srcCfg := spec.Config
		if !alreadyValidated {
			normalized, err := NormalizeSeafileConfig(spec.Config)
			if err != nil {
				return nil, err
			}
			srcCfg = normalized
		}
		vals = cloneStringMap(srcCfg)
		vals["type"] = "seafile"
		delete(vals, "insecure_skip_verify")
		if rawKey := spec.Config["library_key"]; rawKey != "" {
			obscured, err := EnsureObscured(rawKey)
			if err != nil {
				return nil, fmt.Errorf("obscure seafile library key: %w", err)
			}
			vals["library_key"] = obscured
		}
		if spec.RateLimitQPS > 0 {
			vals["rate_limit_qps"] = strconv.FormatFloat(spec.RateLimitQPS, 'f', -1, 64)
		}
		if effectiveProxy != "" {
			vals["proxy_url"] = effectiveProxy
		}
		if insecureSkipVerify {
			vals["insecure_skip_verify"] = "true"
		}

	default:
		return nil, fmt.Errorf("unsupported storage driver: %q", spec.Driver)
	}

	return vals, nil
}

func normalizeWebDAVVendor(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "standard", "openlist", "alist", "other":
		return "other"
	case "nextcloud":
		return "nextcloud"
	case "owncloud":
		return "owncloud"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func sanitizeSectionName(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "remote"
	}
	return out
}

func formatRemoteSpec(section, remoteRoot string) string {
	if remoteRoot == "" {
		return section + ":"
	}
	return section + ":" + remoteRoot
}

// ValidateSMBConfig checks the host and port shared by SMB create, update,
// connection tests, and task opening.
func ValidateSMBConfig(cfg map[string]string) error {
	host := strings.TrimSpace(cfg["host"])
	if host == "" {
		return errors.New("SMB 主机地址不能为空")
	}
	if strings.ContainsAny(host, "/\\") || strings.ContainsAny(host, " \t\r\n") {
		return errors.New("SMB 主机地址格式不正确，请填写服务器 IP 或主机名，不要包含协议、端口或共享路径")
	}
	port := strings.TrimSpace(cfg["port"])
	if port == "" {
		return nil
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("SMB 端口必须为 1~65535 之间的整数")
	}
	return nil
}

// splitSMBRemoteRoot keeps the share name outside the crypt namespace. SMB
// exposes shares at the root, so encrypting the first segment would turn a
// real share name into an unusable share lookup.
func splitSMBRemoteRoot(remoteRoot string) (shareRoot, cryptRoot string) {
	clean := strings.Trim(strings.TrimSpace(remoteRoot), "/")
	if clean == "" {
		return "", ""
	}
	shareRoot, cryptRoot, _ = strings.Cut(clean, "/")
	return shareRoot, strings.Trim(cryptRoot, "/")
}

// rootScopedBackend prefixes all paths with root for direct (non-rclone) backends like Quark Pan.
type rootScopedBackend struct {
	inner Backend
	root  string
	pacer *AdaptivePacer
}

var (
	_ Backend       = (*rootScopedBackend)(nil)
	_ PacerProvider = (*rootScopedBackend)(nil)
	_ BatchDeleter  = (*rootScopedBackend)(nil)
	_ BatchMover    = (*rootScopedBackend)(nil)
)

func (b *rootScopedBackend) Pacer() *AdaptivePacer {
	if b.pacer != nil {
		return b.pacer
	}
	if pp, ok := b.inner.(PacerProvider); ok {
		return pp.Pacer()
	}
	return nil
}

func (b *rootScopedBackend) prefix(p string) string {
	norm := normalizeRemotePath(p)
	if norm == "" {
		return b.root
	}
	return b.root + "/" + norm
}

func (b *rootScopedBackend) strip(rel string) string {
	norm := normalizeRemotePath(rel)
	if norm == b.root {
		return ""
	}
	return strings.TrimPrefix(norm, b.root+"/")
}

func (b *rootScopedBackend) Capabilities() Capabilities { return b.inner.Capabilities() }

func (b *rootScopedBackend) List(ctx context.Context, remotePath string) ([]RemoteEntry, error) {
	entries, err := b.inner.List(ctx, b.prefix(remotePath))
	if err != nil {
		return nil, err
	}
	for i := range entries {
		entry := &entries[i]
		if !ValidRelativePath(entry.RelPath) || !strings.HasPrefix(entry.RelPath, b.root+"/") {
			return nil, fmt.Errorf("invalid path %q in remote root %q", entry.RelPath, b.root)
		}
		entry.RelPath = strings.TrimPrefix(entry.RelPath, b.root+"/")
	}
	return entries, nil
}

func (b *rootScopedBackend) Stat(ctx context.Context, remotePath string) (RemoteEntry, error) {
	entry, err := b.inner.Stat(ctx, b.prefix(remotePath))
	if err != nil {
		return RemoteEntry{}, err
	}
	entry.RelPath = b.strip(entry.RelPath)
	return entry, nil
}

func (b *rootScopedBackend) Put(ctx context.Context, remotePath string, r io.Reader, size int64, modTime time.Time) (RemoteEntry, error) {
	entry, err := b.inner.Put(ctx, b.prefix(remotePath), r, size, modTime)
	if err != nil {
		return RemoteEntry{}, err
	}
	entry.RelPath = b.strip(entry.RelPath)
	return entry, nil
}

func (b *rootScopedBackend) Open(ctx context.Context, remotePath string, offset int64) (io.ReadCloser, error) {
	return b.inner.Open(ctx, b.prefix(remotePath), offset)
}

func (b *rootScopedBackend) Mkdir(ctx context.Context, remotePath string) (RemoteEntry, error) {
	entry, err := b.inner.Mkdir(ctx, b.prefix(remotePath))
	if err != nil {
		return RemoteEntry{}, err
	}
	entry.RelPath = b.strip(entry.RelPath)
	return entry, nil
}

func (b *rootScopedBackend) Delete(ctx context.Context, remotePath string) error {
	return b.inner.Delete(ctx, b.prefix(remotePath))
}

func (b *rootScopedBackend) DeleteIfUnchanged(ctx context.Context, remotePath string, expected RemoteEntry) error {
	return DeleteIfUnchanged(ctx, b.inner, b.prefix(remotePath), expected)
}

func (b *rootScopedBackend) Move(ctx context.Context, srcPath, dstPath string) error {
	return b.inner.Move(ctx, b.prefix(srcPath), b.prefix(dstPath))
}

func (b *rootScopedBackend) MoveIfUnchanged(ctx context.Context, srcPath, dstPath string, expected RemoteEntry) error {
	return MoveIfUnchanged(ctx, b.inner, b.prefix(srcPath), b.prefix(dstPath), expected)
}

func (b *rootScopedBackend) BatchDeleteLimit() int { return BatchDeleteLimit(b.inner) }

func (b *rootScopedBackend) BatchDeleteIfUnchanged(ctx context.Context, reqs []BatchDeleteRequest) []error {
	inner, ok := b.inner.(BatchDeleter)
	if !ok {
		errs := make([]error, len(reqs))
		for i := range errs {
			errs[i] = ErrUnsupported
		}
		return errs
	}
	scoped := make([]BatchDeleteRequest, len(reqs))
	for i, r := range reqs {
		scoped[i] = BatchDeleteRequest{Path: b.prefix(r.Path), Expected: r.Expected}
	}
	return inner.BatchDeleteIfUnchanged(ctx, scoped)
}

func (b *rootScopedBackend) BatchMoveLimit() int { return BatchMoveLimit(b.inner) }

func (b *rootScopedBackend) BatchMoveIfUnchanged(ctx context.Context, reqs []BatchMoveRequest) []BatchMoveResult {
	inner, ok := b.inner.(BatchMover)
	if !ok {
		out := make([]BatchMoveResult, len(reqs))
		for i := range out {
			out[i].Err = ErrUnsupported
		}
		return out
	}
	scoped := make([]BatchMoveRequest, len(reqs))
	for i, r := range reqs {
		scoped[i] = BatchMoveRequest{Src: b.prefix(r.Src), Dst: b.prefix(r.Dst), Expected: r.Expected}
	}
	out := inner.BatchMoveIfUnchanged(ctx, scoped)
	for i := range out {
		if out[i].Err == nil {
			out[i].Entry.RelPath = b.strip(out[i].Entry.RelPath)
		}
	}
	return out
}

func (b *rootScopedBackend) Copy(ctx context.Context, srcPath, dstDir string) error {
	copier, ok := b.inner.(DirectoryCopier)
	if !ok {
		return ErrUnsupported
	}
	return copier.Copy(ctx, b.prefix(srcPath), b.prefix(dstDir))
}

func (b *rootScopedBackend) DeltaList(ctx context.Context, cursor string) ([]DeltaChange, string, bool, error) {
	return b.inner.DeltaList(ctx, cursor)
}

func (b *rootScopedBackend) InitDeltaCursor(ctx context.Context) (string, error) {
	if initer, ok := b.inner.(DeltaCursorInitializer); ok {
		return initer.InitDeltaCursor(ctx)
	}
	_, cursor, reset, err := b.inner.DeltaList(ctx, "")
	if err != nil {
		return "", err
	}
	if reset {
		return "", nil
	}
	return cursor, nil
}

func (b *rootScopedBackend) TestConnection(ctx context.Context) error {
	return b.inner.TestConnection(ctx)
}

func (b *rootScopedBackend) Close() error {
	return b.inner.Close()
}
