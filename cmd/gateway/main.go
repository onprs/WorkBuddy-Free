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

	"github.com/onprs/workbuddy-free/internal/adminauth"
	"github.com/onprs/workbuddy-free/internal/api"
	"github.com/onprs/workbuddy-free/internal/config"
	"github.com/onprs/workbuddy-free/internal/gate"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/stats"
	"github.com/onprs/workbuddy-free/internal/store"
	"github.com/onprs/workbuddy-free/internal/transport"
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
	upstream.IntlDeviceToken = cfg.IntlDeviceToken
	upstream.IntlDeviceTokenFile = cfg.IntlDeviceTokenFile
	upstream.ResolveHTTP = newProxyResolver(database, cfg.UpstreamTimeout)
	gateway := gate.New(database, upstream, logger)
	if err := gateway.LoadConfiguration(context.Background()); err != nil {
		return fmt.Errorf("load gateway configuration: %w", err)
	}
	admin := adminauth.NewWithConfig(database, adminauth.Options{
		Bootstrap:       cfg.AdminKey,
		SecureCookie:    cfg.AdminSecureCookie,
		AuthRequired:    cfg.AdminAuthEnabled,
		TrustedProxies:  cfg.TrustedProxies,
		PersistSessions: cfg.AdminPersistSessions,
	})
	recorder := stats.New(database, logger, func() int { return gateway.Settings().LogRetentionDays })
	gateway.Record = recorder.Record
	defer recorder.Close()
	service := &api.Server{Store: database, Gateway: gateway, Provider: upstream, Auth: admin, APIKey: cfg.APIKey, Version: version, LogDropped: recorder.Dropped}
	management := &http.Server{Addr: cfg.AdminAddr, Handler: service.ManagementHandler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}
	modelAPI := &http.Server{Addr: cfg.APIAddr, Handler: service.APIHandler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}
	managementListener, err := net.Listen("tcp", cfg.AdminAddr)
	if err != nil {
		return fmt.Errorf("listen on management address: %w", err)
	}
	apiListener, err := net.Listen("tcp", cfg.APIAddr)
	if err != nil {
		_ = managementListener.Close()
		return fmt.Errorf("listen on model API address: %w", err)
	}
	accountCount, err := database.AccountCount(context.Background())
	if err != nil {
		_ = managementListener.Close()
		_ = apiListener.Close()
		return fmt.Errorf("read account count: %w", err)
	}
	bootstrap := "disabled"
	if cfg.AdminAuthEnabled {
		bootstrap = "环境变量 WG_ADMIN_KEY"
		if cfg.AdminKeyFile != "" {
			bootstrap = cfg.AdminKeyFile
		}
	}
	logger.Info("gateway_started", "version", version, "management_api", "http://"+cfg.AdminAddr, "api_base_url", "http://"+cfg.APIAddr+"/v1", "data_dir", cfg.DataDir, "admin_auth_required", cfg.AdminAuthEnabled, "admin_initialization", bootstrap, "account_count", accountCount)
	maintenanceCtx, cancelMaintenance := context.WithCancel(context.Background())
	maintenanceDone := make(chan struct{})
	go func() {
		defer close(maintenanceDone)
		gateway.RunMaintenance(maintenanceCtx)
	}()
	errorsChannel := make(chan error, 2)
	go func() { errorsChannel <- management.Serve(managementListener) }()
	go func() { errorsChannel <- modelAPI.Serve(apiListener) }()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)
	select {
	case <-stop:
	case serveErr := <-errorsChannel:
		if !errors.Is(serveErr, http.ErrServerClosed) {
			cancelMaintenance()
			_ = managementListener.Close()
			_ = apiListener.Close()
			waitCtx, waitCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
			defer waitCancel()
			select {
			case <-maintenanceDone:
			case <-waitCtx.Done():
			}
			return serveErr
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	cancelMaintenance()
	managementErr := management.Shutdown(ctx)
	apiErr := modelAPI.Shutdown(ctx)
	select {
	case <-maintenanceDone:
	case <-ctx.Done():
	}
	if managementErr != nil {
		return managementErr
	}
	return apiErr
}

// newProxyResolver 将网关与账号配置的出站代理 ID 解析为对应的 HTTP 客户端。
func newProxyResolver(database *store.Store, timeout time.Duration) func(context.Context, string) (*http.Client, error) {
	pool := transport.NewPool()
	return func(ctx context.Context, proxyID string) (*http.Client, error) {
		if proxyID == "" || proxyID == "direct" {
			return pool.Client(proxyID, timeout)
		}
		proxy, err := database.GetProxy(ctx, proxyID)
		if err != nil {
			return nil, fmt.Errorf("resolve outbound proxy %q: %w", proxyID, err)
		}
		return pool.Client(proxy.URL, timeout)
	}
}
