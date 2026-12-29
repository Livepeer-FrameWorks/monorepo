package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"frameworks/api_sidecar/internal/appconfig"
	sidecarconfig "frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/control"
	"frameworks/api_sidecar/internal/edgeseed"
	"frameworks/api_sidecar/internal/handlers"
	"frameworks/api_sidecar/internal/leases"
	"frameworks/api_sidecar/internal/localauth"
	"frameworks/api_sidecar/internal/relay"
	"frameworks/api_sidecar/internal/updater"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/config"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/monitoring"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/version"
	"github.com/gin-gonic/gin"
)

// shutdownDrainTimeout bounds how long in-flight requests may finish after
// SIGINT or SIGTERM once the restart is announced. Foghorn holds the health
// of an announced restart for 5 to 30 seconds (20 by default), and that window
// has to cover the announcement, the exit, and the supervisor restart.
const shutdownDrainTimeout = 3 * time.Second

// selfUpdateDrainTimeout bounds how long in-flight requests may finish before a
// self-update replaces the program. New connections wait meanwhile, and
// MistServer waits 5 seconds for an answer, so this stays well below that. It
// repeats a blocking trigger whose connection closes unanswered.
const selfUpdateDrainTimeout = time.Second

// selfUpdateAnswerTimeout is the longer bound for MistServer's triggers, for an
// edge whose processor or disk stalls: MistServer sends an asynchronous trigger
// only once. With the start of the new program it stays below those 5 seconds.
const selfUpdateAnswerTimeout = 3 * time.Second

func main() {
	if len(os.Args) > 1 && os.Args[1] == "seed-edge" {
		if err := edgeseed.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "seed-edge:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "scrub-edge-credentials" {
		if err := scrubEdgeCredentials(); err != nil {
			fmt.Fprintln(os.Stderr, "scrub-edge-credentials:", err)
			os.Exit(1)
		}
		return
	}
	if version.HandleCLI() {
		return
	}

	// Setup structured logger
	logger := logging.NewLoggerWithService("helmsman")
	if err := hideProcessFromAccount(); err != nil {
		logger.WithError(err).Warn("Could not make the process undumpable; processes of the same account can read its memory and environment")
	}

	handoff := takeInheritedListeners(logger)

	// Load environment variables
	config.LoadEnv(logger)

	configOptions := config.Options{Service: appconfig.ServiceID, Logger: logger}
	appCfg, err := config.Load[appconfig.Helmsman](configOptions)
	if err != nil {
		logger.WithError(err).Fatal("Invalid configuration")
	}
	appCfg.ApplyLogLevel(logger)
	liveConfig := config.NewLive(appCfg, configOptions)
	appconfig.Install(liveConfig)
	cfg := sidecarconfig.NewHelmsmanConfig(appCfg)

	go control.ObserveCredentialCleanup(context.Background(), cfg.StateDir, cfg.EnrollmentTokenFile, cfg.RuntimeEnvFile)
	if _, err := restream.DestinationPolicyFromValues(appCfg.RestreamAllowPrivateDestinations, appCfg.RestreamAllowedPrivateCIDRs, appCfg.RestreamDeniedCIDRs); err != nil {
		logger.WithError(err).Fatal("invalid restream destination policy")
	}

	logger.Info("Starting FrameWorks Helmsman (Edge Sidecar)")

	// Setup monitoring
	healthChecker := monitoring.NewHealthChecker("helmsman", version.Version)
	metricsCollector := monitoring.NewMetricsCollector("helmsman", version.Version, version.GitCommit)

	// Health and readiness run the same node-local checks: Helmsman only
	// needs the local MistServer to serve, and a Foghorn outage must not take
	// the node out of rotation. Readiness additionally reports draining once
	// shutdown starts.
	mistServerCheck := monitoring.HTTPServiceHealthCheck("MistServer", cfg.MistServerURL+"/api")
	configCheck := monitoring.ConfigurationHealthCheck(map[string]string{
		"NODE_ID": cfg.NodeID,
	})
	healthChecker.AddCheck("mistserver", mistServerCheck)
	healthChecker.AddCheck("config", configCheck)
	readiness := monitoring.NewReadinessChecker("helmsman", version.Version)
	readiness.AddCheck("mistserver", mistServerCheck)
	readiness.AddCheck("config", configCheck)

	// Create infrastructure sidecar metrics using handlers.HandlerMetrics directly
	handlerMetrics := &handlers.HandlerMetrics{
		NodeOperations:             metricsCollector.NewCounter("node_operations_total", "Node management operations", []string{"operation", "status"}),
		InfrastructureEvents:       metricsCollector.NewCounter("infrastructure_events_total", "Infrastructure events", []string{"event_type"}),
		NodeHealthChecks:           metricsCollector.NewCounter("node_health_checks_total", "Node health check results", []string{"status"}),
		ResourceAllocationDuration: metricsCollector.NewHistogram("resource_allocation_duration_seconds", "Resource allocation timing", []string{"operation"}, nil),
		MistWebhookRequests:        metricsCollector.NewCounter("mist_webhook_requests_total", "MistServer webhook requests received/processed", []string{"trigger_type", "status"}),
	}
	localAuth, localAuthErr := localauth.Load(cfg.StateDir, logger)
	if localAuth == nil {
		logger.WithError(localAuthErr).Fatal("Could not create the local secret")
	}
	if localAuthErr != nil {
		logger.WithError(localAuthErr).Error("The local secret is not stored; the CLI cannot change this node until the state directory is repaired and Helmsman restarted")
	}
	sidecarconfig.SetLocalAuth(localAuth)
	handlers.Init(logger, handlerMetrics, cfg.NodeID)

	// Initialize storage management
	if cfg.StorageLocalPath != "" {
		// Initialize cleanup monitor for storage management
		handlers.InitCleanupMonitor(logger, cfg.StorageLocalPath)

		// Initialize dual-storage manager (presigned URL mode - S3 creds held by Foghorn)
		thresholds := handlers.StorageThresholds{
			FreezeThreshold: cfg.FreezeThreshold,
			TargetThreshold: cfg.TargetAfterFreeze,
			CapacityBytes:   cfg.StorageCapacityBytes,
		}
		if err := handlers.InitStorageManager(logger, cfg.StorageLocalPath, cfg.NodeID, thresholds); err != nil {
			logger.WithError(err).Error("Failed to initialize storage manager")
		}

		// Initialize Mist-session disk leases. Must run AFTER InitStorageManager
		// so the storage path is known; spawns goroutines for chapter registry
		// rehydration and deferred-delete drain. Boot pause keeps destructive
		// cleanup disabled until rehydration + first successful Mist
		// reconciliation completes.
		handlers.InitLeases(logger, cfg.StorageLocalPath)

		// Rebuild the local DVR job map from local disk + local Mist without
		// waiting for Foghorn. Ledger reconciliation remains connection-bound
		// below, but media-process recovery is a cell-local startup invariant.
		go func() {
			for {
				if err := control.RecoverActiveDVRJobsFromMist(cfg.StorageLocalPath, logger); err == nil {
					return
				} else {
					logger.WithError(err).Warn("Active DVR recovery from local Mist failed; retrying")
				}
				time.Sleep(5 * time.Second)
			}
		}()
	}

	// Bring the segment ledger and on-disk inventory into agreement on every
	// connect and periodically while connected: detect missing-pre-upload files
	// (-> lost_local), heal reappeared lost_local segments with their ledger
	// timing, rebuild ledger rows for files-on-disk-no-row, and tombstone
	// manifest-known-but-missing segments. Disk-driven; never fabricates timing.
	if cfg.StorageLocalPath != "" {
		control.SetOnControlConnected(func() {
			control.ReconcileLocalStorage(cfg.StorageLocalPath, logger)
		})
		go control.RunLocalStorageReconcileLoop(cfg.StorageLocalPath, logger, control.IsConnected, nil)
	}

	// Start control client to Foghorn
	control.Start(logger, cfg)

	// Add the local MistServer node to monitoring (use configured node ID)
	// MistServerURL is internal (for API calls), EdgePublicURL is client-facing (for Foghorn BaseUrl)
	handlers.AddPrometheusNodeDirect(cfg.NodeID, cfg.MistServerURL, cfg.EdgePublicURL)

	logger.WithFields(logging.Fields{
		"mistserver_url":  cfg.MistServerURL,
		"edge_public_url": cfg.EdgePublicURL,
	}).Info("Added MistServer node for monitoring")

	// Helmsman has no service token, so neither router serves the /debug
	// surface.
	r := server.NewServiceRouter(server.RouterSpec{
		Service: "helmsman",
		Logger:  logger,
		Health:  healthChecker,
		Ready:   readiness,
		Metrics: metricsCollector,
		Runtime: appCfg.RouterRuntime(),
	})
	managementRouter := server.NewServiceRouter(server.RouterSpec{
		Service: "helmsman-management",
		Logger:  logger,
		Health:  healthChecker,
		Ready:   readiness,
		Metrics: metricsCollector,
		Runtime: appCfg.RouterRuntime(),
	})

	// Operator and diagnostic routes stay on the loopback-only management
	// listener. The public/Mist listener contains only data-plane callbacks and
	// authenticated edge reads.
	handlers.RegisterManagementRoutes(managementRouter, localAuth)

	// Edge API — read-only endpoints for tray app / CLI, authenticated via Foghorn
	edge := r.Group("/api/edge", handlers.EdgeAPIAuthMiddleware())
	{
		edge.GET("/status", handlers.HandleEdgeStatus)
		edge.GET("/health", handlers.HandleEdgeHealth)
		edge.GET("/streams", handlers.HandleEdgeStreams)
		edge.GET("/streams/:stream_name", handlers.HandleEdgeStreamDetail)
		edge.GET("/clients", handlers.HandleEdgeClients)
		edge.GET("/metrics", handlers.HandleEdgeMetrics)
	}

	registerMistAdminRoutes(r, cfg.MistServerURL, logger)

	// Read-through artifact relay: Mist sees stable seekable HTTP sources
	// for vod/clip/dvr-chapter playback and safe-wrapper processing input.
	// Behind these URLs the relay materializes bytes from local disk
	// (warm), from S3 into disk (cold + healthy), or from S3 straight to
	// socket (cold + pressured). Peers need a grant from Foghorn. Mist's own
	// requests carry no local token: a relay URL is a stream source, which
	// Foghorn stores and Mist passes on the command lines of its inputs.
	var relayServer *relay.Server
	if sm := handlers.GetStorageManager(); sm != nil {
		relayServer = relay.New(relay.Options{
			BasePath:         cfg.StorageLocalPath,
			Admitter:         sm,
			Resolver:         relay.NewControlResolver(),
			Freeze:           handlers.NewRelayFreezeHandoff(),
			Heat:             leases.GlobalHeat(),
			Logger:           logger,
			NodeID:           cfg.NodeID,
			RelayTrustedCIDR: cfg.RelayTrustedCIDR,
		})
		relayServer.MountRoutes(r)
		handlers.SetRelayResolutionForgetter(relayServer.ForgetResolutions)
		handlers.SetRelayVersions(handlers.RelayVersions{Produced: relayServer.NoteProducedVersion, Current: relayServer.NoteCurrentVersion})
		relayServer.SetStaleCopyHandler(handlers.DropStaleCopy)
	} else {
		logger.Warn("Storage manager not initialized; relay /internal/artifact/* routes skipped")
	}

	handlers.RegisterMistTriggerRoutes(r, localAuth)

	// server.Run calls this only when SIGINT or SIGTERM stopped it, so the
	// announcement covers every planned exit and never a listener failure.
	signaled := false
	signalStopHook := func(_ context.Context, sig os.Signal) {
		signaled = true
		logger.WithField("signal", sig.String()).Info("Shutdown signal received")

		// Announce the planned exit before the listeners drain, so Foghorn
		// holds DNS health for a bounded reconnect window (the supervisor
		// restarts us in seconds; the data plane keeps serving meanwhile). A
		// crash skips this, so unannounced disconnects still go unhealthy
		// immediately.
		if err := control.AnnounceRestart(logging.NewLoggerWithService("helmsman-shutdown")); err != nil {
			logger.WithError(err).Error("Failed to announce restart to Foghorn")
		} else {
			logger.Info("Announced restart to Foghorn")
		}

		// Brief pause to allow final messages to be sent
		time.Sleep(500 * time.Millisecond)
	}
	shutdownHook := func(context.Context) {
		// Relay has no background fills to stop — cold fetches live
		// inside HTTP request handlers and cancel through the request
		// context when the HTTP server stops accepting.
		handlers.StopStorageManager()
		handlers.StopCleanupMonitor()
	}

	publicListener, listenErr := handoff.listen("helmsman", listenHost(appCfg.PublicBindAddr), appCfg.Port)
	if listenErr != nil {
		logger.WithError(listenErr).Fatal("Server exited with error")
	}
	managementListener, listenErr := handoff.listen("helmsman-management", listenHost(appCfg.ManagementBindAddr), appCfg.ManagementPort)
	if listenErr != nil {
		logger.WithError(listenErr).Fatal("Server exited with error")
	}

	stopSignals := make(chan os.Signal, 1)
	signal.Notify(stopSignals, syscall.SIGINT, syscall.SIGTERM)
	runCtx, stopRun := context.WithCancel(context.Background())
	defer stopRun()
	go func() {
		<-control.SelfRestartRequested()
		if holdErr := handoff.hold(); holdErr != nil {
			logger.WithError(holdErr).Warn("Could not keep the listening sockets open for the updated Helmsman")
		}
		stopRun()
	}()

	server.RegisterEnvFileReload("helmsman", logger)
	runErr := server.Run(runCtx, server.RunSpec{
		Service: "helmsman",
		Logger:  logger,
		Ready:   readiness,
		HTTP: []server.HTTPListener{
			{Name: "helmsman", Listener: publicListener, Handler: r, MustAnswer: func(req *http.Request) bool {
				return strings.HasPrefix(req.URL.Path, handlers.MistTriggerPath)
			}},
			{Name: "helmsman-management", Listener: managementListener, Handler: managementRouter},
		},
		OnReload:        []server.ReloadCallback{liveConfig.Reload, sidecarconfig.RepairMistConfigAfterReload},
		OnSignalStop:    []func(context.Context, os.Signal){signalStopHook},
		OnShutdown:      []func(context.Context){shutdownHook},
		ShutdownTimeout: shutdownDrainTimeout,
		CancelTimeout:   selfUpdateDrainTimeout,
		AnswerTimeout:   selfUpdateAnswerTimeout,
	})
	selfUpdate := runCtx.Err() != nil && !signaled
	if runErr != nil {
		if !signaled && !selfUpdate {
			logger.WithError(runErr).Fatal("Server exited with error")
		}
		logger.WithError(runErr).Warn("Listeners did not drain before shutdown")
	}

	if selfUpdate {
		logger.Info("Starting the updated Helmsman in this process")
		path, pathErr := updater.HelmsmanExecutable()
		if pathErr == nil {
			pathErr = handoff.replaceProcess(path, stopSignals)
		}
		logger.WithError(pathErr).Warn("Exiting, so that the supervisor starts the updated Helmsman")
		return
	}

	logger.WithFields(logging.Fields{
		"reason":    "graceful_shutdown",
		"service":   "helmsman",
		"timestamp": time.Now().Format(time.RFC3339),
	}).Info("Helmsman stopped")
}

// scrubEdgeCredentials runs the scrub-edge-credentials subcommand.
func scrubEdgeCredentials() error {
	scrub, err := config.Load[appconfig.HelmsmanScrubEdgeCredentials](config.Options{Service: appconfig.ServiceID})
	if err != nil {
		return err
	}
	// The worker is a supervised long-running service: a disabled worker idles
	// until the supervisor stops it, so the context must end on its signal.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return control.RunCredentialCleanupWorker(ctx, scrub.StateDir, scrub.NodeID, scrub.EnrollmentTokenFile, scrub.RuntimeEnvFile)
}

// listenHost strips IPv6 brackets from a configured bind address, because
// server.Run joins the host and port itself.
func listenHost(bindAddr string) string {
	return strings.Trim(strings.TrimSpace(bindAddr), "[]")
}

func registerMistAdminRoutes(r *gin.Engine, mistServerURL string, logger logging.Logger) {
	mistAdminProxy := handlers.MistAdminProxy(mistServerURL, appconfig.MistClient, logger)
	requireMistAdmin := handlers.RequireMistAdmin(logger)
	mistAdminSession := handlers.MistAdminSessionHandler(logger)

	r.POST("/_mist-session", mistAdminSession)
	requireMistAdminOrigin := handlers.RequireMistAdminOrigin()
	r.Any("/_mist", requireMistAdmin, requireMistAdminOrigin, mistAdminProxy)
	r.Any("/_mist/*proxy", requireMistAdmin, requireMistAdminOrigin, mistAdminProxy)
}
