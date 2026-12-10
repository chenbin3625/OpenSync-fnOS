package provider

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// XunleiOptions carries the settings required to construct the Xunlei Pan client.
type XunleiOptions struct {
	AccessToken           string
	RefreshToken          string
	TokenExpiresAt        time.Time
	ClientID              string
	ClientSecret          string
	ClientVersion         string
	PackageName           string
	DeviceID              string
	UserID                string
	UserAgent             string
	DownloadUserAgent     string
	APIBaseURL            string
	AuthBaseURL           string
	RootFolderID          string
	Space                 string
	CaptchaToken          string
	CaptchaAlgorithms     []string
	CaptchaSign           string
	CaptchaTimestamp      string
	HTTPClient            *http.Client
	ProxyURL              string
	InsecureSkipVerify    bool
	RateLimitQPS          float64
	Pacer                 *AdaptivePacer
	UploadConcurrency     int
	UploadChunkSize       int64
	OnCredentialUpdate    func(map[string]string) error
	SkipCredentialRefresh bool
}

// XunleiOpener constructs a Xunlei Pan Backend from XunleiOptions.
// Registered via RegisterXunleiOpener to keep internal/provider decoupled from
// internal/provider/xunlei without circular imports.
type XunleiOpener func(ctx context.Context, opts XunleiOptions) (Backend, error)

var (
	xunleiOpenerMu sync.RWMutex
	xunleiOpenerFn XunleiOpener
)

// RegisterXunleiOpener registers the global Xunlei Pan backend constructor used by Factory.Open.
func RegisterXunleiOpener(opener XunleiOpener) {
	xunleiOpenerMu.Lock()
	xunleiOpenerFn = opener
	xunleiOpenerMu.Unlock()
}

// GetXunleiOpener returns the currently registered global XunleiOpener, or nil if unset.
func GetXunleiOpener() XunleiOpener {
	xunleiOpenerMu.RLock()
	fn := xunleiOpenerFn
	xunleiOpenerMu.RUnlock()
	return fn
}
