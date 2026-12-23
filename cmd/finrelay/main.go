package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pradumnk-mahanta/finrelay/internal/config"
	"github.com/pradumnk-mahanta/finrelay/internal/crypto"
	"github.com/pradumnk-mahanta/finrelay/internal/server"
	"github.com/pradumnk-mahanta/finrelay/internal/store"
)

// version can be overridden at build time via -ldflags "-X main.version=...".
var version = "0.1.0-dev"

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

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))
	slog.SetDefault(logger)

	logger.Info("starting finrelay", "version", version, "config", cfg)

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

	if err := bootstrapAdmin(ctx, cfg, st, logger); err != nil {
		return fmt.Errorf("bootstrap admin account: %w", err)
	}

	deliverySrv := server.NewDeliveryServer(cfg, st, logger, version)
	adminSrv, err := server.NewAdminServer(cfg, st, logger, version)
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

	if err := deliverySrv.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown delivery server", "error", err)
		if runErr == nil {
			runErr = err
		}
	}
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
	acc, err := st.CreateAdminAccount(ctx, cfg.AdminUser, hash)
	if err != nil {
		return err
	}
	logger.Info("bootstrapped admin account", "username", acc.Username)
	return nil
}
