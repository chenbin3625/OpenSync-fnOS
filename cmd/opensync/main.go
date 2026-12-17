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
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)
	if os.Geteuid() == 0 {
		slog.Error("OpenSync must run as an unprivileged user")
		os.Exit(1)
	}
	if !devMode && strings.TrimSpace(socketPath) == "" {
		slog.Error("production mode requires the fnOS gateway Unix socket")
		os.Exit(1)
	}
	uid, uidErr := strconv.ParseUint(gatewayUID, 10, 32)
	gid, gidErr := strconv.ParseInt(gatewayGID, 10, 32)
	if !devMode && (uidErr != nil || gidErr != nil || gid < -1 || (uid != 0 && uid != uint64(os.Geteuid()) && gid < 0)) {
		slog.Error("invalid gateway socket identities; a separate non-root gateway UID needs a shared GID")
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	stateLock, err := lockStateDirectory(dataDir)
	if err != nil {
		slog.Error("failed to lock data directory", "err", err)
		os.Exit(1)
	}
	if stateLock != nil {
		defer stateLock.Close()
	}

	cipher, err := config.LoadOrCreateCipher(filepath.Join(etcDir, "master.key"))
	if err != nil {
		slog.Error("failed to initialize master key", "err", err)
		os.Exit(1)
	}

	st, err := store.Open(ctx, filepath.Join(dataDir, "state.db"))
	if err != nil {
		slog.Error("failed to open sqlite store", "err", err)
		os.Exit(1)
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
			slog.Error("failed to recover interrupted runs", "err", err)
			os.Exit(1)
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
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return st.UpdateRemoteConfig(ctx, cipher, remoteID, revision, expected, changes)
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

	if err := scheduler.Start(ctx); err != nil {
		slog.Error("failed to start sync scheduler", "err", err)
		os.Exit(1)
	}
	defer scheduler.Stop()

	apiServer.StartMaintenanceLoop(ctx)
	apiServer.StartAutomaticBackupLoop(ctx)
	apiServer.StartNotificationLoop(ctx)
	apiServer.StartUpdateCheckLoop(ctx)

	httpServer := &http.Server{
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	var ln net.Listener
	if !devMode {
		ln, err = listenGateway(socketPath, uint32(uid), int(gid))
		if err != nil {
			slog.Error("failed to listen unix socket", "path", socketPath, "err", err)
			os.Exit(1)
		}
		slog.Info("opensync listening on unix socket", "socket", socketPath, "gateway_uid", uid, "version", config.Version)
	} else {
		ln, err = net.Listen("tcp", listenAddr)
		if err != nil {
			slog.Error("failed to listen tcp", "addr", listenAddr, "err", err)
			os.Exit(1)
		}
		slog.Info("opensync listening on tcp", "addr", listenAddr, "dev", devMode, "version", config.Version)
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		slog.Info("shutting down gracefully...")
	case err := <-errCh:
		if err != nil {
			slog.Error("http server terminated unexpectedly", "err", err)
			os.Exit(1)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	scheduler.Stop()
	apiServer.Close()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		slog.Error("graceful shutdown error", "err", err)
	}
	slog.Info("opensync stopped")
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
