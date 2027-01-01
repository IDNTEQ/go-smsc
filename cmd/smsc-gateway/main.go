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
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		s := <-signals
		logger.Info("stopping", zap.Stringer("signal", s))
		cancel()
		s = <-signals
		logger.Warn("second signal: exiting at once", zap.Stringer("signal", s))
		close(secondSignal)
	}()

	cfg, err := gateway.LoadConfig()
	if err != nil {
		logger.Fatal("invalid configuration", zap.Error(err))
	}
	if err := run(ctx, cfg, logger); err != nil {
		logger.Fatal("smsc-gateway failed", zap.Error(err))
	}
}

// secondSignal is closed when another signal comes while the gateway stops.
var secondSignal = make(chan struct{})

// closingTime is the most that closing everything may take after the drain.
const closingTime = 10 * time.Second

// run starts the gateway and blocks until stop is done; then it lets the
// messages that are with a pool finish (GW_DRAIN_TIMEOUT_SEC) and closes
// everything.
//
// Order matters: a southbound pool hands receipts and MO to the router as
// soon as it is bound (an SMSC flushes what it queued right after the bind),
// and the router passes them to the northbound server. So the server, the
// client accounts and the MO routes are wired before the first pool connects.
// The listeners open last, once everything a submit needs is in place.
func run(stop context.Context, cfg gateway.Config, logger *zap.Logger) error {
	closed := make(chan struct{})
	defer close(closed) // after everything else

	// A stop ends the start, e.g. a pool that is connecting; once the gateway
	// runs, what works in the background goes on during the drain.
	ctx, cancel := context.WithCancel(context.WithoutCancel(stop))
	defer cancel()
	started := context.AfterFunc(stop, cancel)

	// 1. Metrics
	metrics := gateway.NewMetrics(cfg.InstanceName())

	// 2. Message store in PostgreSQL
	store, err := gateway.NewMessageStore(ctx, cfg.DatabaseURL, cfg.InstanceName(), logger.Named("store"))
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

	// 4. Route config store (persists routes and pool configs; pool passwords
	// sealed with the secret key)
	secretBox, err := cfg.SecretBox()
	if err != nil {
		return err
	}
	if secretBox == nil {
		logger.Warn("GW_SECRET_KEY_FILE is not set: a next-hop pool with a password cannot be stored")
	}
	if err := secretBox.Check(store); err != nil {
		return err
	}
	routeConfig := gateway.NewRouteConfigStore(store, secretBox)
	router.SetRouteConfig(routeConfig)

	// 5. Pool Manager (manages multiple named southbound pools)
	poolManager := gateway.NewPoolManager(router.HandleDeliver, logger.Named("pool-mgr"))
	router.SetPoolManager(poolManager)
	router.RegisterMetrics(prometheus.DefaultRegisterer)

	// 6. Northbound server, wired to the router (not listening yet).
	connConfigStore := gateway.NewConnectionConfigStore(store)
	server := gateway.NewServer(cfg, connConfigStore, metrics, logger.Named("server"))
	server.SetRouter(router)
	router.SetServer(server)

	// Client accounts must exist before the listener accepts binds.
	if created, err := gateway.BootstrapClients(connConfigStore, cfg.BootstrapClients); err != nil {
		return err
	} else if len(created) > 0 {
		logger.Info("bootstrap: created northbound client accounts", zap.Strings("system_ids", created))
	}

	// MO routes decide where an MO goes, so they are loaded before the pools.
	moRoutes, err := routeConfig.LoadAllMORoutes()
	if err != nil {
		return fmt.Errorf("stored MO routes: %w", err)
	}
	router.SetMORoutes(moRoutes)

	// Load persisted pool configs and connect each; one that does
	// not connect now is tried again in the background.
	poolConfigs, err := routeConfig.LoadAllPoolConfigs()
	if err != nil {
		logger.Error("stored pools left out", zap.Error(err))
	}
	for _, pc := range poolConfigs {
		if _, err := poolManager.AddRetrying(ctx, pc, nil); err != nil {
			logger.Error("stored pool left out", zap.String("pool", pc.Name), zap.Error(err))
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
		router.SetDevices(deviceGW)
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

	// The bootstrap file adds pools that are not stored yet, routes and devices.
	if cfg.BootstrapFile != "" {
		res, err := gateway.ApplyBootstrapFile(ctx, cfg.BootstrapFile, poolManager, routeConfig, deviceStore)
		if err != nil {
			return fmt.Errorf("bootstrap file: %w", err)
		}
		logger.Info("bootstrap file applied", zap.String("file", cfg.BootstrapFile),
			zap.Strings("pools_created", res.PoolsCreated), zap.Strings("mt_routes", res.MTRoutes),
			zap.Strings("devices", res.Devices))
	}
	defer router.StopDeliveries()                  // after the pools are closed, before the store is
	closePools := sync.OnceFunc(poolManager.Close) // a second call waits for the first
	defer closePools()

	// MT routes only steer submits, which arrive once the listener is open.
	// They are loaded after the bootstrap, which can add some.
	mtRoutes, err := routeConfig.LoadAllMTRoutes()
	if err != nil {
		return fmt.Errorf("stored MT routes: %w", err)
	}
	router.SetMTRoutes(mtRoutes)
	if missing := router.MissingSetup(); len(missing) > 0 {
		logger.Warn("the gateway cannot send messages on yet: it needs a next-hop pool that is connected and an MT route. Add them in the admin UI (Next-hop pools, Routes), with the admin API or with GW_BOOTSTRAP_FILE",
			zap.Strings("missing", missing))
	}

	// Before any new message can arrive.
	if err := router.RecoverDeliveries(); err != nil {
		logger.Error("cannot recover the deliveries that were in progress", zap.Error(err))
	}

	// The HTTP and metrics listeners: an address that is taken or a bad
	// certificate stops the start. They serve once everything is in place.
	httpTLS, err := gateway.LoadTLSConfig(cfg.HTTPTLSCertFile, cfg.HTTPTLSKeyFile)
	if err != nil {
		return fmt.Errorf("GW_HTTP_TLS_CERT, GW_HTTP_TLS_KEY: %w", err)
	}
	httpListener, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("GW_HTTP_ADDR: %w", err)
	}
	defer func() { _ = httpListener.Close() }()
	metricsListener, err := net.Listen("tcp", cfg.MetricsAddr)
	if err != nil {
		return fmt.Errorf("GW_METRICS_ADDR: %w", err)
	}
	defer func() { _ = metricsListener.Close() }()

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

	// Start HTTP server
	httpServer := &http.Server{
		Handler:      httpMux,
		TLSConfig:    httpTLS,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
	}
	go func() {
		serve := func() error { return httpServer.Serve(httpListener) }
		if httpTLS != nil {
			serve = func() error { return httpServer.ServeTLS(httpListener, "", "") }
		}
		if err := serve(); err != nil && ctx.Err() == nil {
			logger.Error("HTTP server error", zap.Error(err))
		}
	}()
	// Requests end before the store closes; the live event streams are cut.
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(sctx); err != nil {
			_ = httpServer.Close()
		}
	}()

	// 12. Prometheus metrics endpoint
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.Handler())
	metricsServer := &http.Server{
		Handler:      metricsMux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
	}
	go func() {
		if err := metricsServer.Serve(metricsListener); err != nil && ctx.Err() == nil {
			logger.Error("metrics server error", zap.Error(err))
		}
	}()

	logger.Info("SMSC Gateway running",
		zap.String("northbound", cfg.ListenAddr),
		zap.String("http", httpListener.Addr().String()),
		zap.Bool("http_tls", httpTLS != nil),
		zap.String("metrics", metricsListener.Addr().String()),
		zap.Strings("pools", poolManager.Names()),
		zap.Int("mt_routes", len(mtRoutes)),
		zap.Int("forward_workers", cfg.ForwardWorkers),
	)

	// 13. Wait for shutdown
	started() // from here on a stop drains first
	select {
	case <-stop.Done():
	case <-store.Lost():
		// Another gateway sends these messages now. Nothing here may go on, not
		// even to close: that would answer clients for messages of the other.
		logger.Error("exiting at once", zap.Error(gateway.ErrClaimLost))
		_ = logger.Sync()
		os.Exit(1)
	}
	server.StopAccepting()
	router.Drain(time.Duration(cfg.DrainTimeoutSec)*time.Second, secondSignal)
	cancel()

	exit := func() {
		synced := make(chan error, 1)
		go func() { synced <- store.Sync() }()
		select {
		case err := <-synced:
			if err != nil {
				logger.Error("cannot sync the store", zap.Error(err))
			}
		case <-time.After(time.Second): // that must not hold up the exit
			logger.Error("the store does not sync: exiting without it")
		}
		_ = logger.Sync()
		os.Exit(0)
	}
	// settle closes the pools while the clients are still bound: what was sent
	// without an answer gets its UNKNOWN receipt now, and a message that never
	// left goes back to the store.
	settle := func() {
		done := make(chan struct{})
		go func() {
			closePools()
			router.StopDeliveries()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond): // devices and the 5G core end theirs below
		}
	}
	settle()
	select {
	case <-secondSignal:
		exit()
	default:
	}
	// The deferred calls close the rest, the store last. If that does not end,
	// or a second signal comes, the process ends without them: everything is
	// in the store, and RecoverDeliveries takes it up at the next start.
	go func() {
		select {
		case <-closed:
		case <-secondSignal:
			exit()
		case <-time.After(closingTime):
			logger.Error("closing takes too long: exiting without it", zap.Duration("after", closingTime))
			exit()
		}
	}()
	return nil
}
