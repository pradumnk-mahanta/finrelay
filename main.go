package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/config"
	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/nuvio"
	"github.com/pradumnk-mahanta/finrelay/src/playback"
	"github.com/pradumnk-mahanta/finrelay/src/proxy"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/seerr"
	"github.com/pradumnk-mahanta/finrelay/src/server"
	"github.com/pradumnk-mahanta/finrelay/src/store"
	"github.com/pradumnk-mahanta/finrelay/src/syncer"
)

//go:embed VERSION
var embeddedVersion string

// version can be overridden at build time via -ldflags "-X main.version=...".
var version string

func resolvedVersion() string {
	if v := strings.TrimSpace(version); v != "" {
		return v
	}
	if v := strings.TrimSpace(embeddedVersion); v != "" {
		return v
	}
	return "0.1.0-dev"
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "finrelay: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	var logLevel slog.LevelVar
	logLevel.Set(cfg.LogLevel)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: &logLevel,
	}))
	slog.SetDefault(logger)

	appVersion := resolvedVersion()
	logger.Info("starting finrelay", "version", appVersion, "config", cfg)

	cipher, err := crypto.LoadOrCreateMasterKey(cfg.SecretKey, cfg.MasterKeyPath())
	if err != nil {
		return fmt.Errorf("initialize master key: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, cfg.DBPath(), cipher)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			logger.Error("close store", "error", cerr)
		}
	}()

	if settings, err := st.GetAppSettings(ctx); err == nil && settings.LogLevel != "" {
		applyLogLevel(&logLevel, settings.LogLevel)
	}

	if err := bootstrapAdmin(ctx, cfg, st, logger); err != nil {
		return fmt.Errorf("bootstrap admin account: %w", err)
	}

	jfClient := jellyfin.NewClient(appVersion, nil)
	idResolver := resolver.New(jfClient, resolver.DefaultCacheTTL)
	deliveryCache := server.NewDeliveryCache(server.DefaultDeliveryCacheTTL, logger)
	onUnauthorized := func(uctx context.Context, userID string) {
		deliveryCache.InvalidateUser(userID)
		idResolver.InvalidateUser(userID)
		if err := st.SetUserAuthStatus(uctx, userID, store.AuthStatusExpired); err != nil {
			logger.Warn("mark user auth status expired", "user_id", userID, "error", err)
			return
		}
		logger.Warn("jellyfin rejected user token; marked expired", "user_id", userID)
	}

	tracker := playback.NewTracker(jfClient, playback.Options{
		Heartbeat: func() time.Duration {
			if s, err := st.GetAppSettings(context.Background()); err == nil && s.PlaybackHeartbeatSecond > 0 {
				return time.Duration(s.PlaybackHeartbeatSecond) * time.Second
			}
			return playback.DefaultHeartbeat
		},
		StopGrace: func() time.Duration {
			if s, err := st.GetAppSettings(context.Background()); err == nil && s.PlaybackStopGraceSecond >= 0 {
				return time.Duration(s.PlaybackStopGraceSecond) * time.Second
			}
			return playback.DefaultStopGrace
		},
		OnUnauthorized: onUnauthorized,
		Logger:         logger,
	})
	proxySvc := proxy.NewService(appVersion, nil, tracker, onUnauthorized, logger)
	nuvioClient := nuvio.NewClient(nil)
	syncEngine := syncer.NewEngine(st, jfClient, nuvioClient, syncer.Options{
		ActivePlayback:         tracker,
		OnJellyfinUnauthorized: onUnauthorized,
		Logger:                 logger,
	})
	syncEngine.Start()

	seerrClient := seerr.NewClient(nil)
	tmdbResolver := seerr.NewTMDBResolver(seerrClient, nil, "", "")
	seerrSvc := seerr.NewService(st, seerrClient, tmdbResolver, logger)

	deliverySrv := server.NewDeliveryServerWithDeps(server.DeliveryDeps{
		Config:         cfg,
		Store:          st,
		Jellyfin:       jfClient,
		Resolver:       idResolver,
		Tracker:        tracker,
		Proxy:          proxySvc,
		Seerr:          seerrSvc,
		Cache:          deliveryCache,
		IsTrustedProxy: cfg.IsTrustedProxy,
		Logger:         logger,
		Version:        appVersion,
	})
	adminSrv, err := server.NewAdminServer(server.AdminDeps{
		Config:        cfg,
		Store:         st,
		Jellyfin:      jfClient,
		Resolver:      idResolver,
		Tracker:       tracker,
		DeliveryCache: deliveryCache,
		Nuvio:         nuvioClient,
		Syncer:        syncEngine,
		SeerrClient:   seerrClient,
		SeerrService:  seerrSvc,
		LogLevel:      &logLevel,
		Logger:        logger,
		Version:       appVersion,
	})
	if err != nil {
		return fmt.Errorf("build admin server: %w", err)
	}

	errCh := make(chan error, 2)
	go func() {
		logger.Info("delivery server listening", "addr", deliverySrv.Addr)
		if err := deliverySrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("delivery server: %w", err)
		}
	}()
	go func() {
		logger.Info("admin server listening", "addr", adminSrv.Addr)
		if err := adminSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("admin server: %w", err)
		}
	}()

	var runErr error
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		runErr = err
		logger.Error("server exited unexpectedly", "error", err)
		stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Drain delivery first so no new streams open while flushing active playback Stopped reports.
	if err := deliverySrv.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown delivery server", "error", err)
		if runErr == nil {
			runErr = err
		}
	}
	tracker.Shutdown(shutdownCtx)
	syncEngine.Stop()
	deliveryCache.Wait()
	if err := adminSrv.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown admin server", "error", err)
		if runErr == nil {
			runErr = err
		}
	}

	logger.Info("finrelay stopped cleanly")
	return runErr
}

func bootstrapAdmin(ctx context.Context, cfg *config.Config, st *store.Store, logger *slog.Logger) error {
	if !cfg.HasAdminBootstrap() {
		return nil
	}
	count, err := st.CountAdminAccounts(ctx)
	if err != nil {
		return err
	}
	if count > 0 {
		logger.Debug("admin account already exists; skipping env bootstrap")
		return nil
	}
	hash, err := crypto.HashPassword(cfg.AdminPassword)
	if err != nil {
		return err
	}
	acc, err := st.CreateFirstAdminAccount(ctx, cfg.AdminUser, hash)
	if errors.Is(err, store.ErrConflict) {
		logger.Debug("admin account already exists; skipping env bootstrap")
		return nil
	}
	if err != nil {
		return err
	}
	logger.Info("bootstrapped admin account", "username", acc.Username)
	return nil
}

func applyLogLevel(lv *slog.LevelVar, level string) {
	switch level {
	case "debug":
		lv.Set(slog.LevelDebug)
	case "info":
		lv.Set(slog.LevelInfo)
	case "warn", "warning":
		lv.Set(slog.LevelWarn)
	case "error":
		lv.Set(slog.LevelError)
	}
}
