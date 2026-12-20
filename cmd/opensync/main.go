package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/api"
	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/membudget"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/ctfile"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)
	if err := run(); err != nil {
		slog.Error("opensync failed", "err", err)
		os.Exit(1)
	}
}

func parseGatewayIDs(uidRaw, gidRaw string) (uint32, int64, error) {
	uidStr := strings.TrimSpace(uidRaw)
	gidStr := strings.TrimSpace(gidRaw)
	uid, uidErr := strconv.ParseUint(uidStr, 10, 32)
	if uidErr != nil {
		return 0, -1, fmt.Errorf("parse gateway UID %q: %w", uidRaw, uidErr)
	}
	var gid int64
	if gidStr == "-1" {
		gid = -1
	} else {
		parsedGID, gidErr := strconv.ParseUint(gidStr, 10, 32)
		if gidErr != nil {
			return 0, -1, fmt.Errorf("parse gateway GID %q: %w", gidRaw, gidErr)
		}
		gid = int64(parsedGID)
	}
	return uint32(uid), gid, nil
}

func run() (err error) {
	var (
		socketPath    string
		gatewayUID    string
		gatewayGID    string
		listenAddr    string
		gatewayPrefix string
		dataDir       string
		etcDir        string
		devFoldersRaw string
		devMode       bool
		showVersion   bool
	)

	defaultVar := envOr("TRIM_PKGVAR", "./.dev-data/var")
	defaultEtc := envOr("TRIM_PKGETC", "./.dev-data/etc")
	defaultSock := ""
	if dest := os.Getenv("TRIM_APPDEST"); dest != "" {
		defaultSock = filepath.Join(dest, "app.sock")
	}

	flag.StringVar(&socketPath, "socket", defaultSock, "Unix domain socket path (production fnOS gateway)")
	flag.StringVar(&gatewayUID, "gateway-uid", envOr("OPENSYNC_GATEWAY_UID", "0"), "trusted fnOS gateway Unix peer UID")
	flag.StringVar(&gatewayGID, "gateway-gid", envOr("OPENSYNC_GATEWAY_GID", "-1"), "optional group allowed to connect to the gateway socket")
	flag.StringVar(&listenAddr, "listen", "127.0.0.1:8080", "TCP listen address (used in --dev mode)")
	flag.StringVar(&gatewayPrefix, "gateway-prefix", "/app/opensync", "fnOS unified gateway path prefix")
	flag.StringVar(&dataDir, "data-dir", defaultVar, "Persistent data directory (SQLite WAL state.db)")
	flag.StringVar(&etcDir, "etc-dir", defaultEtc, "Config directory (master.key)")
	flag.StringVar(&devFoldersRaw, "dev-folders", "", "Comma-separated local folders allowed in --dev mode")
	flag.BoolVar(&devMode, "dev", false, "Local development mode (bypasses X-Trim-Isadmin check)")
	flag.BoolVar(&showVersion, "version", false, "Print version information and exit")
	flag.Parse()

	if showVersion {
		fmt.Printf("opensync %s (commit=%s built=%s)\n", config.Version, config.Commit, config.BuildTime)
		return nil
	}

	var uid uint32
	var gid int64 = -1
	if !devMode {
		if strings.TrimSpace(socketPath) == "" {
			return errors.New("production mode requires the fnOS gateway Unix socket")
		}
		var parseErr error
		uid, gid, parseErr = parseGatewayIDs(gatewayUID, gatewayGID)
		if parseErr != nil {
			slog.Error("invalid gateway socket identities", "gateway_uid", gatewayUID, "gateway_gid", gatewayGID, "err", parseErr)
			return fmt.Errorf("invalid gateway socket identities: %w", parseErr)
		}
		if uid != 0 && uid != uint32(os.Geteuid()) && gid < 0 {
			return errors.New("invalid gateway socket identities; a separate non-root gateway UID needs a shared GID")
		}
	}

	started := false
	defer func() {
		if err == nil && started {
			slog.Info("opensync stopped")
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// LIFO defer order guarantees shutdown sequence:
	// 1. httpServer.Shutdown (with timeout + forced Close)
	// 2. cancel schedCtx + wait for scheduler.Start goroutine
	// 3. scheduler.Stop()
	// 4. apiServer.Close()
	// 5. st.Close()
	// 6. stateLock.Close()
	stateLock, err := lockStateDirectory(dataDir)
	if err != nil {
		return fmt.Errorf("lock data directory: %w", err)
	}
	if stateLock != nil {
		defer func() {
			if cerr := stateLock.Close(); cerr != nil {
				slog.Error("failed to close state lock", "err", cerr)
			}
		}()
	}

	cipher, err := config.LoadOrCreateCipher(filepath.Join(etcDir, "master.key"))
	if err != nil {
		return fmt.Errorf("initialize master key: %w", err)
	}

	st, err := store.Open(ctx, filepath.Join(dataDir, "state.db"))
	if err != nil {
		return fmt.Errorf("open sqlite store: %w", err)
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			slog.Error("failed to close sqlite store", "err", cerr)
		}
	}()
	// Retry legacy archive cleanup on startup if a previous attempt was incomplete.
	if err := os.RemoveAll(filepath.Join(st.DataDir(), "versions")); err != nil {
		slog.Warn("failed to remove legacy file version archives", "err", err)
	}
	if stateLock != nil {
		recovered, err := st.RecoverInterruptedRuns(ctx)
		if err != nil {
			return fmt.Errorf("recover interrupted runs: %w", err)
		}
		if recovered != 0 {
			slog.Info("recovered interrupted sync runs", "count", recovered)
		}
	}

	// Install the process-wide transfer memory budget before any buffer pool is
	// used, then apply the persisted setting (0 = automatic for this device).
	membudget.InstallRclonePoolLimiter(membudget.Global())
	if settings, serr := st.GetSettings(ctx); serr != nil {
		slog.Warn("failed to load settings for transfer memory budget; using automatic default", "err", serr)
		limit := membudget.Configure(0)
		slog.Info("transfer memory budget configured", "limit_bytes", limit, "configured_mb", 0)
	} else {
		limit := membudget.Configure(settings.TransferMemoryMB)
		slog.Info("transfer memory budget configured", "limit_bytes", limit, "configured_mb", settings.TransferMemoryMB)
	}

	// Register pure-Go cloud drive openers for direct & rclone-crypt usage.
	provider.RegisterQuarkOpener(api.NewQuarkOpener())
	provider.RegisterPan123Opener(api.NewPan123Opener())
	provider.RegisterCloud189Opener(api.NewCloud189Opener())
	provider.RegisterCloud139Opener(api.NewCloud139Opener())
	provider.RegisterWopanOpener(api.NewWopanOpener())
	provider.RegisterPan115Opener(api.NewPan115Opener())
	provider.RegisterAliyunDriveOpener(api.NewAliyunDriveOpener())
	provider.RegisterBaiduPanOpener(api.NewBaiduPanOpener())
	provider.RegisterWPSOpener(api.NewWPSOpener())
	provider.RegisterXunleiOpener(api.NewXunleiOpener())
	provider.RegisterGuangYaPanOpener(api.NewGuangYaPanOpener())
	provider.RegisterPikPakOpener(api.NewPikPakOpener())
	provider.RegisterCtFileOpener(ctfile.Open)
	provider.RegisterS3Opener(api.NewS3Opener())

	// Initialize selective rclone + Quark provider factory backed by SQLite storage.
	factory := provider.NewFactory(
		provider.GlobalConfigStorage(),
		func(gctx context.Context) string {
			settings, serr := st.GetSettings(gctx)
			if serr != nil {
				return ""
			}
			return settings.ProxyURL
		},
		func(remoteID string, revision int64, expected, changes map[string]string) error {
			uctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return st.UpdateRemoteConfig(uctx, cipher, remoteID, revision, expected, changes)
		},
	)

	var devFolders []string
	if strings.TrimSpace(devFoldersRaw) != "" {
		devFolders = strings.Split(devFoldersRaw, ",")
	}
	fnosMgr := fnos.NewManager(devMode, devFolders)
	apiServer := api.NewServer(devMode, gatewayPrefix, st, cipher, fnosMgr)
	defer apiServer.Close()

	adapter := api.NewStoreEngineAdapter(st, cipher, factory)
	scheduler := engine.NewScheduler(
		adapter,
		adapter,
		apiServer,
		engine.WithLocalPathValidator(fnosMgr.ValidatePath),
		engine.WithUploadResumeDir(filepath.Join(dataDir, "upload_resume")),
	)
	apiServer.SetRuntime(factory, scheduler)
	defer scheduler.Stop()

	httpServer := &http.Server{
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	var ln net.Listener
	if !devMode {
		ln, err = listenGateway(socketPath, uid, gid)
		if err != nil {
			return fmt.Errorf("listen unix socket %q: %w", socketPath, err)
		}
		slog.Info("opensync listening on unix socket", "socket", socketPath, "gateway_uid", uid, "gateway_gid", gid, "version", config.Version)
	} else {
		ln, err = net.Listen("tcp", listenAddr)
		if err != nil {
			return fmt.Errorf("listen tcp %q: %w", listenAddr, err)
		}
		slog.Info("opensync listening on tcp", "addr", listenAddr, "dev", devMode, "version", config.Version)
	}

	started = true
	return runLifecycle(ctx, lifecycleHooks{
		serve:          func() error { return httpServer.Serve(ln) },
		shutdownHTTP: func(shutdownCtx context.Context) error {
			apiServer.CloseWS()
			return httpServer.Shutdown(shutdownCtx)
		},
		forceCloseHTTP: httpServer.Close,
		startScheduler: scheduler.Start,
		startLoops: func(loopCtx context.Context) {
			apiServer.StartMaintenanceLoop(loopCtx)
			apiServer.StartAutomaticBackupLoop(loopCtx)
			apiServer.StartNotificationLoop(loopCtx)
			apiServer.StartUpdateCheckLoop(loopCtx)
		},
	})
}

type lifecycleHooks struct {
	serve          func() error
	shutdownHTTP   func(context.Context) error
	forceCloseHTTP func() error
	startScheduler func(context.Context) error
	startLoops     func(context.Context)
	stopScheduler  func()
	closeAPI       func()
	closeStore     func() error
	closeLock      func() error
}

func runLifecycle(ctx context.Context, hooks lifecycleHooks) error {
	// LIFO defer order guarantees:
	// 1. shutdownHTTP (with timeout + forceCloseHTTP)
	// 2. cancel schedCtx + wait for startScheduler goroutine
	// 3. stopScheduler
	// 4. closeAPI
	// 5. closeStore
	// 6. closeLock
	if hooks.closeLock != nil {
		defer func() {
			if cerr := hooks.closeLock(); cerr != nil {
				slog.Error("failed to close state lock", "err", cerr)
			}
		}()
	}
	if hooks.closeStore != nil {
		defer func() {
			if cerr := hooks.closeStore(); cerr != nil {
				slog.Error("failed to close sqlite store", "err", cerr)
			}
		}()
	}
	if hooks.closeAPI != nil {
		defer hooks.closeAPI()
	}
	if hooks.stopScheduler != nil {
		defer hooks.stopScheduler()
	}

	errCh := make(chan error, 1)
	go func() {
		defer close(errCh)
		if serveErr := hooks.serve(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
	}()

	schedCtx, cancelSched := context.WithCancel(context.WithoutCancel(ctx))
	schedDone := make(chan error, 1)
	schedWaited := false
	defer func() {
		cancelSched()
		if !schedWaited {
			<-schedDone
		}
	}()
	defer func() {
		httpShutdownCtx, httpCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer httpCancel()
		if serr := hooks.shutdownHTTP(httpShutdownCtx); serr != nil {
			slog.Error("graceful http shutdown error; forcing close", "err", serr)
			if hooks.forceCloseHTTP != nil {
				_ = hooks.forceCloseHTTP()
			}
		}
		<-errCh
	}()

	// Start the scheduler after binding and serving the socket so /healthz and
	// app.sock readiness are never blocked by startup filesystem sweeps.
	go func() {
		schedDone <- hooks.startScheduler(schedCtx)
	}()

	var activeSchedDone <-chan error = schedDone
	for {
		select {
		case <-ctx.Done():
			slog.Info("shutting down gracefully...")
			return nil
		case serveErr := <-errCh:
			if serveErr != nil {
				return fmt.Errorf("http server terminated unexpectedly: %w", serveErr)
			}
			return nil
		case startErr := <-activeSchedDone:
			schedWaited = true
			activeSchedDone = nil
			if startErr != nil {
				return fmt.Errorf("start sync scheduler: %w", startErr)
			}
			if ctx.Err() == nil && hooks.startLoops != nil {
				hooks.startLoops(schedCtx)
			}
		}
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
