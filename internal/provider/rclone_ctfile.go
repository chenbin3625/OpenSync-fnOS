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
	HTTPClient   *http.Client
	Pacer        *AdaptivePacer
}

var ctFileRegistration struct {
	sync.RWMutex
	open func(context.Context, CtFileOptions) (Backend, error)
}

func RegisterCtFileOpener(open func(context.Context, CtFileOptions) (Backend, error)) {
	ctFileRegistration.Lock()
	defer ctFileRegistration.Unlock()
	ctFileRegistration.open = open
}

func openCtFile(ctx context.Context, config map[string]string, proxy string, insecure bool, pacer *AdaptivePacer) (Backend, error) {
	ctFileRegistration.RLock()
	open := ctFileRegistration.open
	ctFileRegistration.RUnlock()
	if open == nil {
		return nil, errors.New("ctfile backend opener is not registered")
	}
	httpClient, err := NewHTTPClient(proxy, insecure, 0)
	if err != nil {
		return nil, err
	}
	backend, err := open(ctx, CtFileOptions{
		Session:      config["session"],
		CloudType:    config["cloud_type"],
		RootFolderID: config["root_folder_id"],
		APIBaseURL:   config["base_url"],
		HTTPClient:   httpClient,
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
			pacer := globalStorageRouter.openersFor(name).pacer
			if pacer == nil {
				pacer = NewAdaptivePacer(baseQPS, 6)
			}
			backend, err := openCtFile(ctx, values, proxy, parseBoolFlag(insecure), pacer)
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
