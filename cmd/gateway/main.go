package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/onprs/workbuddy-free/internal/api"
	"github.com/onprs/workbuddy-free/internal/config"
	"github.com/onprs/workbuddy-free/internal/gate"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

var version = "dev"

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(logger); err != nil {
		logger.Error("gateway_stopped", "error", err.Error())
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	database, err := store.Open(filepath.Join(cfg.DataDir, "gateway.db"), cfg.MasterKey)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer database.Close()

	upstream := provider.New(cfg.UpstreamTimeout)
	gateway := gate.New(database, upstream, logger)
	service := &api.Server{Store: database, Gateway: gateway, Provider: upstream, AdminKey: cfg.AdminKey, APIKey: cfg.APIKey, Version: version}
	management := &http.Server{
		Addr: cfg.AdminAddr, Handler: service.ManagementHandler(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20,
	}
	modelAPI := &http.Server{
		Addr: cfg.APIAddr, Handler: service.APIHandler(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20,
	}
	managementListener, err := net.Listen("tcp", cfg.AdminAddr)
	if err != nil {
		return fmt.Errorf("listen on management address: %w", err)
	}
	apiListener, err := net.Listen("tcp", cfg.APIAddr)
	if err != nil {
		_ = managementListener.Close()
		return fmt.Errorf("listen on model API address: %w", err)
	}
	accounts, err := database.ListAccounts()
	if err != nil {
		_ = managementListener.Close()
		_ = apiListener.Close()
		return fmt.Errorf("read account count: %w", err)
	}
	adminKeyFile := cfg.AdminKeyFile
	if adminKeyFile == "" {
		adminKeyFile = "environment variable WG_ADMIN_KEY"
	}
	logger.Info("gateway_started", "version", version, "management_api", "http://"+cfg.AdminAddr,
		"api_base_url", "http://"+cfg.APIAddr+"/v1", "data_dir", cfg.DataDir,
		"admin_initialization", adminKeyFile, "account_count", len(accounts))

	errorsChannel := make(chan error, 2)
	go func() { errorsChannel <- management.Serve(managementListener) }()
	go func() { errorsChannel <- modelAPI.Serve(apiListener) }()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)
	select {
	case <-stop:
	case err := <-errorsChannel:
		if !errors.Is(err, http.ErrServerClosed) {
			_ = managementListener.Close()
			_ = apiListener.Close()
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	managementErr := management.Shutdown(ctx)
	apiErr := modelAPI.Shutdown(ctx)
	if managementErr != nil {
		return managementErr
	}
	return apiErr
}
