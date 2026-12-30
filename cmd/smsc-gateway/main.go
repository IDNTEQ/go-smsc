// Package main provides the standalone SMSC Gateway binary.
// It speaks SMPP on both sides: northbound (accepts connections from SMPP
// clients) and southbound (connects to real or mock SMSC). It provides
// MSISDN-based sticky routing so DLR and MO messages are always routed back
// to the client that last submitted for a given MSISDN.
package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/gateway"
)

func main() {
	logger, _ := zap.NewProduction()
	if os.Getenv("LOG_LEVEL") == "debug" {
		logger, _ = zap.NewDevelopment()
	}
	logger.Info("SMSC Gateway starting", zap.String("version", gateway.Version))

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	cfg := gateway.LoadConfig()
	if err := cfg.Validate(); err != nil {
		logger.Fatal("invalid configuration", zap.Error(err))
	}
	if err := run(ctx, cfg, logger); err != nil {
		logger.Fatal("smsc-gateway failed", zap.Error(err))
	}
}

// run starts the gateway and blocks until ctx is done.
//
// Order matters: a southbound pool hands receipts and MO to the router as
// soon as it is bound (an SMSC flushes what it queued right after the bind),
// and the router passes them to the northbound server. So the server, the
// client accounts and the MO routes are wired before the first pool connects.
// The listeners open last, once everything a submit needs is in place.
func run(ctx context.Context, cfg gateway.Config, logger *zap.Logger) error {
	// 1. Metrics
	metrics := gateway.NewMetrics(cfg.InstanceName())

	// 2. Pebble message store
	store, err := gateway.NewMessageStore(cfg.DataDir, logger.Named("store"))
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	// 3. Router (server and pool set after creation), with the filters every
	// submit passes and the settings (CDRs)
	router := gateway.NewRouter(store, metrics, cfg, logger.Named("router"))
	filters, err := gateway.NewFilters(store)
	if err != nil {
		return fmt.Errorf("filters: %w", err)
	}
	router.SetFilters(filters)
	settings, err := gateway.NewSettingsStore(store)
	if err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	router.SetSettings(settings)

	// 4. Route config store (persists routes and pool configs in Pebble; pool
	// passwords sealed with the secret key)
	secretKey, err := cfg.SecretKey()
	if err != nil {
		return err
	}
	if cfg.SecretKeyFile == "" {
		logger.Warn("GW_SECRET_KEY_FILE is not set: pool passwords are sealed with a key in the data directory; keep the data directory private or set GW_SECRET_KEY_FILE",
			zap.String("key_file", cfg.SecretKeyPath()))
	}
	secretBox, err := gateway.NewSecretBox(secretKey)
	if err != nil {
		return err
	}
	routeConfig := gateway.NewRouteConfigStore(store, secretBox)
	router.SetRouteConfig(routeConfig)

	// 5. Pool Manager (manages multiple named southbound pools)
	poolManager := gateway.NewPoolManager(router.HandleDeliver, logger.Named("pool-mgr"))
	router.SetPoolManager(poolManager)

	// 6. Northbound server, wired to the router (not listening yet).
	server := gateway.NewServer(cfg, metrics, logger.Named("server"))
	server.SetRouter(router)
	router.SetServer(server)

	// Client accounts must exist before the listener accepts binds.
	connConfigStore := gateway.NewConnectionConfigStore(store)
	server.SetConnConfigStore(connConfigStore)
	if created, err := gateway.BootstrapClients(connConfigStore, cfg.BootstrapClients); err != nil {
		return err
	} else if len(created) > 0 {
		logger.Info("bootstrap: created northbound client accounts", zap.Strings("system_ids", created))
	}

	// MO routes decide where an MO goes, so they are loaded before the pools.
	moRoutes, _ := routeConfig.LoadAllMORoutes()
	router.SetMORoutes(moRoutes)

	// Load persisted pool configs from Pebble and connect each.
	poolConfigs, err := routeConfig.LoadAllPoolConfigs()
	if err != nil {
		logger.Error("stored pools left out", zap.Error(err))
	}
	for _, pc := range poolConfigs {
		if err := poolManager.Add(ctx, pc); err != nil {
			logger.Warn("failed to load pool from config",
				zap.String("pool", pc.Name),
				zap.Error(err),
			)
		}
	}

	// Device tokens, and the device gateway as the reserved "device" pool
	// when GW_DEVICE_ADDR is set.
	deviceStore, err := gateway.NewDeviceStore(store)
	if err != nil {
		return fmt.Errorf("device store: %w", err)
	}
	var deviceGW *gateway.DeviceGateway
	if len(cfg.Device.Addrs) > 0 {
		deviceGW, err = gateway.NewDeviceGateway(cfg.Device, deviceStore, router.HandleDeliver, metrics, logger.Named("device"))
		if err != nil {
			return err
		}
		if err := poolManager.AddSubmitter(gateway.DevicePoolName, deviceGW.Submitter()); err != nil {
			return err
		}
	}

	// The 5G module as the reserved "5g" pool when GW_5G_SBI_ADDR is set. It
	// is stopped after the deliveries in progress ended, before the store
	// closes.
	var fiveG *gateway.FiveG
	if cfg.FiveG.Enabled() {
		fiveG, err = gateway.NewFiveG(cfg.FiveG, store, router.HandleDeliver, router.RouteMO, prometheus.DefaultRegisterer, logger.Named("5g"))
		if err != nil {
			return err
		}
		fiveG.SetAlertHandler(router.HandleAlert)
		if err := poolManager.AddPolicySubmitter(gateway.FiveGPoolName, fiveG.Submitter(), fiveG.Policy(), fiveG.Slots()); err != nil {
			return err
		}
		defer fiveG.Stop()
	}

	// Bootstrap convenience: if no pools persisted in Pebble and GW_SMSC_HOST
	// is configured, create a "default" pool via PoolManager so it gets
	// persisted and can be managed via the admin UI afterwards.
	if cfg.BootstrapFile != "" {
		res, err := gateway.ApplyBootstrapFile(ctx, cfg.BootstrapFile, poolManager, routeConfig, deviceStore)
		if err != nil {
			return fmt.Errorf("bootstrap file: %w", err)
		}
		logger.Info("bootstrap file applied", zap.String("file", cfg.BootstrapFile),
			zap.Strings("pools_created", res.PoolsCreated), zap.Strings("mt_routes", res.MTRoutes),
			zap.Strings("devices", res.Devices))
	} else if len(poolConfigs) == 0 && cfg.SMSCHost != "" {
		sourceTON, err := gateway.ParseAddrByte("GW_SMSC_SOURCE_ADDR_TON", cfg.SMSCSourceAddrTON)
		if err != nil {
			return err
		}
		sourceNPI, err := gateway.ParseAddrByte("GW_SMSC_SOURCE_ADDR_NPI", cfg.SMSCSourceAddrNPI)
		if err != nil {
			return err
		}
		defaultPoolCfg := &gateway.SouthboundPoolConfig{
			Name:             "default",
			Host:             cfg.SMSCHost,
			Port:             cfg.SMSCPort,
			SystemID:         cfg.SMSCSystemID,
			Password:         cfg.SMSCPassword,
			SourceAddr:       cfg.SMSCSourceAddr,
			SourceAddrTON:    sourceTON,
			SourceAddrNPI:    sourceNPI,
			Connections:      cfg.PoolConnections,
			WindowSize:       cfg.PoolWindowSize,
			BindMode:         cfg.BindMode,
			InterfaceVersion: cfg.SMPPVersion,
		}
		if err := poolManager.Add(ctx, defaultPoolCfg); err != nil {
			logger.Warn("bootstrap default pool failed (create pools via admin UI)",
				zap.Error(err),
			)
		} else {
			// Persist so subsequent startups load from Pebble.
			if err := routeConfig.SavePoolConfig(defaultPoolCfg); err != nil {
				logger.Warn("failed to persist bootstrap default pool config", zap.Error(err))
			}
			// Without a route the pool is never used: with a pool manager the
			// router only submits through MT routes. Add a catch-all route to
			// the bootstrap pool unless routes were configured already.
			if existing, _ := routeConfig.LoadAllMTRoutes(); len(existing) == 0 {
				defaultRoute := &gateway.MTRoute{
					Prefix:   "*",
					Strategy: "failover",
					Pools:    []gateway.RoutePool{{Name: defaultPoolCfg.Name}},
				}
				if err := routeConfig.SaveMTRoute(defaultRoute); err != nil {
					logger.Warn("failed to persist bootstrap default MT route", zap.Error(err))
				} else {
					logger.Info("bootstrap: created catch-all MT route to the default pool")
				}
			}
			logger.Info("bootstrap: created default pool from env vars",
				zap.String("host", cfg.SMSCHost),
				zap.Int("port", cfg.SMSCPort),
			)
		}
	} else if len(poolConfigs) == 0 {
		logger.Info("No southbound pools configured — create pools via admin UI")
	}
	defer router.StopDeliveries() // after the pools are closed, before the store is
	defer poolManager.Close()

	// MT routes only steer submits, which arrive once the listener is open.
	// They are loaded after the bootstrap, which can add some.
	mtRoutes, _ := routeConfig.LoadAllMTRoutes()
	router.SetMTRoutes(mtRoutes)

	// Before any new message can arrive.
	if err := router.RecoverDeliveries(); err != nil {
		logger.Error("cannot recover the deliveries that were in progress", zap.Error(err))
	}

	// 7. Start northbound listener
	if err := server.Start(); err != nil {
		return err
	}
	defer server.Stop()

	// Device gateway listeners (receipts and MO go through the router).
	if deviceGW != nil {
		if err := deviceGW.Start(); err != nil {
			return err
		}
		defer deviceGW.Stop()
	}

	// 5G SBI server and NRF registration (MO goes through the router).
	if fiveG != nil {
		if err := fiveG.Start(); err != nil {
			return err
		}
	}

	// 8. Forward worker pool (bounded goroutines for southbound submits)
	router.StartForwardWorkers(cfg.ForwardWorkers)

	// 9. Background workers
	go store.RunCleanup(ctx, cfg.CleanupInterval, cfg.MessageTTL, logger.Named("cleanup"))
	go router.RunRetryLoop(ctx, cfg.RetryInterval, cfg.MaxRetryAge)
	go router.RunMetricsUpdater(ctx)
	go router.CleanupCorrelations(ctx, 5*time.Minute)
	go router.RunSubmitRetryLoop(ctx, time.Second)
	go server.RunEnquireLink(ctx)
	go server.RunStaleChecker(ctx)

	// 10. Auth stores
	keyStore := gateway.NewAPIKeyStore(store)
	jwtSecret := []byte(cfg.JWTSecret)
	if len(jwtSecret) == 0 {
		// never sign with an empty key: a random one, so sessions end at a restart
		jwtSecret = make([]byte, 32)
		if _, err := rand.Read(jwtSecret); err != nil {
			return err
		}
		logger.Warn("GW_JWT_SECRET is not set: admin sessions use a random key and end at a restart")
	}
	userStore := gateway.NewAdminUserStore(store, jwtSecret)
	if err := userStore.Bootstrap(); err != nil {
		logger.Warn("admin bootstrap error", zap.Error(err))
	}

	identitySecret, err := cfg.IdentitySecret()
	if err != nil {
		return err
	}

	// 11. HTTP server: REST API + Admin API + Admin UI
	httpMux := http.NewServeMux()

	// REST API endpoints (/api/v1/*)
	router.RegisterRESTRoutes(httpMux, keyStore)

	// Admin API endpoints (/admin/api/*)
	adminAPI := gateway.NewAdminAPI(router, poolManager, routeConfig, keyStore, userStore, connConfigStore, metrics, server, logger.Named("admin"))
	adminAPI.SetDevices(deviceStore, deviceGW)
	adminAPI.SetFiveG(fiveG)
	adminAPI.SetIdentity(cfg.InstanceName(), identitySecret)
	adminAPI.SetMode(cfg.Mode)
	adminAPI.RegisterRoutes(httpMux)
	adminAPI.Start(ctx, time.Duration(cfg.AuditRetentionDays)*24*time.Hour)

	// Admin pages, the UI files and widgets, and the manifest for the IDNTEQ console.
	gateway.RegisterUIRoutes(httpMux, gateway.Manifest(cfg.InstanceName(), identitySecret != nil, fiveG != nil))

	// Callback retry loop
	go router.RunCallbackRetryLoop(ctx, 10*time.Second)

	// Start HTTP server
	go func() {
		httpAddr := cfg.HTTPAddr
		srv := &http.Server{
			Addr:         httpAddr,
			Handler:      httpMux,
			ReadTimeout:  30 * time.Second,
			WriteTimeout: 30 * time.Second,
		}

		// Use HTTP TLS if configured, fall back to SMPP TLS cert
		certFile := cfg.HTTPTLSCertFile
		keyFile := cfg.HTTPTLSKeyFile
		if certFile == "" {
			certFile = cfg.TLSCertFile
		}
		if keyFile == "" {
			keyFile = cfg.TLSKeyFile
		}

		if certFile != "" && keyFile != "" {
			logger.Info("HTTP server starting with TLS",
				zap.String("addr", httpAddr),
			)
			if err := srv.ListenAndServeTLS(certFile, keyFile); err != nil && err != http.ErrServerClosed {
				logger.Error("HTTP server error", zap.Error(err))
			}
		} else {
			logger.Info("HTTP server starting",
				zap.String("addr", httpAddr),
			)
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Error("HTTP server error", zap.Error(err))
			}
		}
	}()

	// 12. Prometheus metrics endpoint
	go func() {
		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.Handler())
		srv := &http.Server{
			Addr:         cfg.MetricsAddr,
			Handler:      mux,
			ReadTimeout:  5 * time.Second,
			WriteTimeout: 10 * time.Second,
		}
		logger.Info("metrics server starting", zap.String("addr", cfg.MetricsAddr))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("metrics server error", zap.Error(err))
		}
	}()

	logger.Info("SMSC Gateway running",
		zap.String("northbound", cfg.ListenAddr),
		zap.String("southbound", cfg.SMSCHost),
		zap.String("http", cfg.HTTPAddr),
		zap.Int("pool_connections", cfg.PoolConnections),
		zap.Int("forward_workers", cfg.ForwardWorkers),
	)

	// 13. Wait for shutdown
	<-ctx.Done()
	logger.Info("SMSC Gateway shutdown complete")
	return nil
}
