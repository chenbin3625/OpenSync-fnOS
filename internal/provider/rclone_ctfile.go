package provider

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
)

type CtFileOptions struct {
	Session      string
	CloudType    string
	RootFolderID string
	APIBaseURL   string
	RateLimitQPS float64
	HTTPClient   *http.Client
	Pacer        *AdaptivePacer
}

type CtFileOpener func(context.Context, CtFileOptions) (Backend, error)

var ctFileRegistration struct {
	sync.RWMutex
	open CtFileOpener
}

func RegisterCtFileOpener(open CtFileOpener) {
	ctFileRegistration.Lock()
	defer ctFileRegistration.Unlock()
	ctFileRegistration.open = open
}

func getCtFileOpener() CtFileOpener {
	ctFileRegistration.RLock()
	defer ctFileRegistration.RUnlock()
	return ctFileRegistration.open
}

func openCtFile(ctx context.Context, config map[string]string, proxy string, insecure bool, pacer *AdaptivePacer) (Backend, error) {
	open := getCtFileOpener()
	if open == nil {
		return nil, errors.New("ctfile backend opener is not registered")
	}
	return openCtFileWithOpener(ctx, config, proxy, insecure, pacer, open)
}

func openCtFileWithOpener(ctx context.Context, config map[string]string, proxy string, insecure bool, pacer *AdaptivePacer, open CtFileOpener) (Backend, error) {
	if open == nil {
		return nil, errors.New("ctfile backend opener is not registered")
	}
	httpClient, err := NewHTTPClient(proxy, insecure, 0)
	if err != nil {
		return nil, err
	}
	qps := 0.0
	if pacer != nil {
		qps = pacer.BaseQPS()
	}
	backend, err := open(ctx, CtFileOptions{
		Session:      config["session"],
		CloudType:    config["cloud_type"],
		RootFolderID: config["root_folder_id"],
		APIBaseURL:   config["base_url"],
		HTTPClient:   httpClient,
		RateLimitQPS: qps,
		Pacer:        pacer,
	})
	if err != nil {
		httpClient.CloseIdleConnections()
	}
	return backend, err
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:        string(DriverCtFile),
		Description: "CtFile OpenAPI (OpenSync)",
		Overview:    &overview.BackendConfig{},
		Options: []fs.Option{
			{Name: "session", Help: "CtFile OpenAPI session.", Sensitive: true},
			{Name: "cloud_type", Help: "Space type: public (default) or private."},
			{Name: "root_folder_id", Help: "Root folder ID (defaults to d0)."},
			{Name: "rate_limit_qps", Help: "API rate limit QPS.", Advanced: true},
			{Name: "proxy_url", Help: "Per-remote proxy URL.", Advanced: true},
			{Name: "insecure_skip_verify", Help: "Skip TLS verification.", Advanced: true},
			{Name: "base_url", Help: "Override the API URL for testing.", Advanced: true},
		},
		NewFs: func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
			values := make(map[string]string)
			for _, key := range []string{"session", "cloud_type", "root_folder_id", "base_url"} {
				values[key], _ = m.Get(key)
			}
			proxy, _ := m.Get("proxy_url")
			insecure, _ := m.Get("insecure_skip_verify")
			qps, _ := m.Get("rate_limit_qps")
			baseQPS := parsePositiveFloat(qps)
			if baseQPS <= 0 {
				baseQPS = DefaultCapabilities(DriverCtFile).DefaultQPS
			}
			open := globalStorageRouter.openersFor(name).ctfile
			if open == nil {
				open = getCtFileOpener()
			}
			backend, err := openCtFileWithOpener(ctx, values, proxy, parseBoolFlag(insecure), NewAdaptivePacer(baseQPS, 6), open)
			if err != nil {
				return nil, err
			}
			return wrapBackendAsFs(ctx, DriverCtFile, name, root, backend, hash.NewHashSet(hash.MD5))
		},
	})
}

type rootScopedCtFileBackend struct {
	*rootScopedBackend
}

func (b *rootScopedCtFileBackend) Copy(ctx context.Context, srcPath, dstDir string) error {
	copier, ok := b.inner.(DirectoryCopier)
	if !ok {
		return ErrUnsupported
	}
	return copier.Copy(ctx, b.prefix(srcPath), b.prefix(dstDir))
}
