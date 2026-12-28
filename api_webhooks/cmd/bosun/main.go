package main

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"frameworks/api_webhooks/internal/appconfig"
	"frameworks/api_webhooks/internal/consumer"
	"frameworks/api_webhooks/internal/delivery"
	"frameworks/api_webhooks/internal/grpcserver"
	"frameworks/api_webhooks/internal/ledger"
	"frameworks/api_webhooks/internal/maintenance"
	"frameworks/api_webhooks/internal/metrics"
	"frameworks/api_webhooks/internal/notify"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklistcache"
	commodoreclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	decklogclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	erasureclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/config"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	eventoutbox "github.com/Livepeer-FrameWorks/monorepo/pkg/events/outbox"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/monitoring"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"
	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/qmbootstrap"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/sessionrevocations"
	revocationkafka "github.com/Livepeer-FrameWorks/monorepo/pkg/sessionrevocations/kafkasource"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/version"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
)

// notificationOutboxConfig paces the endpoint-disabled emails. The store
// renews the leases of a batch while its Purser lookups and SMTP sends run, so
// the lease only bounds how long a replica that vanished keeps its unsent rows.
var notificationOutboxConfig = outbox.Config{
	BaseBackoff:        30 * time.Second,
	MaxBackoff:         time.Hour,
	BatchSize:          10,
	PollPeriod:         15 * time.Second,
	Lease:              time.Minute,
	SettleTimeout:      30 * time.Second,
	AlertAfterAttempts: 12,
}

func main() {
	if version.HandleCLI() {
		return
	}
	logger := logging.NewLoggerWithService("bosun")
	config.LoadEnv(logger)
	logger.Info("Starting Bosun (webhooks)")

	configOptions := config.Options{Service: "bosun", Logger: logger}
	cfg, err := config.Load[appconfig.Bosun](configOptions)
	if err != nil {
		logger.WithError(err).Fatal("Invalid configuration")
	}
	cfg.ApplyLogLevel(logger)
	commodoreClient, err := commodoreclient.NewGRPCClient(commodoreclient.GRPCConfig{
		GRPCAddr: cfg.CommodoreGRPCAddr, Timeout: 5 * time.Second, Logger: logger,
		ServiceToken: cfg.ServiceToken, AllowInsecure: cfg.AllowInsecure,
		CACertFile: cfg.CAPath, ServerName: cfg.CommodoreGRPCTLSServerName,
	})
	if err != nil {
		logger.WithError(err).Fatal("Failed to create Commodore session-validation client")
	}
	defer func() { _ = commodoreClient.Close() }()
	erasureAuthority, err := erasureclient.NewAuthority(erasureclient.GRPCConfig{
		GRPCAddr: cfg.CommodoreGRPCAddr, ServerName: cfg.CommodoreGRPCTLSServerName, Logger: logger,
		ServiceToken: cfg.ServiceToken, AllowInsecure: cfg.AllowInsecure, CACertFile: cfg.CAPath,
	})
	if err != nil {
		logger.WithError(err).Fatal("Failed to create the client that confirms account erasures")
	}
	defer func() { _ = erasureAuthority.Close() }()
	sessionFeed, closeSessionFeed, err := revocationkafka.Connect(context.Background(), sessionrevocations.Config{
		Secret: []byte(cfg.JWTSecret), List: commodoreClient.ListRecentSessionRevocations, Logger: logger,
	}, revocationkafka.Transport{
		Brokers:              cfg.RevocationKafkaBrokers,
		MirrorRegionPrefixes: cfg.RevocationMirrorRegionPrefixes,
		ClientID:             "bosun-auth",
		Auth:                 kafka.Auth{Username: cfg.KafkaSASLUsername, Password: cfg.KafkaSASLPassword},
	})
	if err != nil {
		logger.WithError(err).Fatal("Invalid session revocation feed configuration")
	}
	defer closeSessionFeed()

	keyring, err := cfg.FieldKeyring()
	if err != nil {
		logger.WithError(err).Fatal("Invalid BOSUN_FIELD_ENCRYPTION_KEY settings")
	}

	// db serves requests; bgDB serves the consumer, the deliveries and the other
	// workers, so work that holds every one of its connections cannot make a
	// request wait.
	dbConfig, bgDBConfig := database.TwoPoolConfigs()
	dbConfig.ServiceName, bgDBConfig.ServiceName = "bosun", "bosun"
	dbConfig.URL, bgDBConfig.URL = cfg.DatabaseURL, cfg.DatabaseURL
	db := database.MustConnect(dbConfig, logger)
	defer func() { _ = db.Close() }()
	bgDB := database.MustConnect(bgDBConfig, logger)
	defer func() { _ = bgDB.Close() }()

	healthChecker := monitoring.NewHealthChecker("bosun", version.Version)
	metricsCollector := metrics.NewCollector(version.Version, version.GitCommit)
	metricsCollector.RegisterDBStats(
		monitoring.DBPool{Name: monitoring.DBPoolForeground, DB: db},
		monitoring.DBPool{Name: monitoring.DBPoolBackground, DB: bgDB},
	)
	sessionFeed.Observe(metricsCollector)
	domainMetrics := metrics.New(metricsCollector)
	healthChecker.AddCheck("database", monitoring.DatabaseHealthCheck(db))

	// Endpoints, the ledger, and every worker live in Postgres, so readiness
	// tracks the database.
	readiness := monitoring.NewReadinessChecker("bosun", version.Version)
	readiness.AddCheck("database", monitoring.DatabaseHealthCheck(db))

	store := &ledger.Store{DB: db, Cipher: keyring}
	workerStore := &ledger.Store{DB: bgDB, Cipher: keyring}

	qmClient, err := quartermaster.NewGRPCClient(quartermaster.GRPCConfig{
		GRPCAddr:      cfg.QuartermasterGRPCAddr,
		Timeout:       10 * time.Second,
		Logger:        logger,
		ServiceToken:  cfg.ServiceToken,
		AllowInsecure: cfg.AllowInsecure,
		CACertFile:    cfg.CAPath,
		ServerName:    cfg.QuartermasterGRPCTLSServerName,
	})
	if err != nil {
		logger.WithError(err).Fatal("Failed to create Quartermaster gRPC client")
	}
	defer func() { _ = qmClient.Close() }()

	purserClient, err := purser.NewGRPCClient(purser.GRPCConfig{
		GRPCAddr:           cfg.PurserGRPCAddr,
		Timeout:            10 * time.Second,
		Logger:             logger,
		ServiceToken:       cfg.ServiceToken,
		PreferServiceToken: true,
		AllowInsecure:      cfg.AllowInsecure,
		CACertFile:         cfg.CAPath,
		ServerName:         cfg.PurserGRPCTLSServerName,
	})
	if err != nil {
		logger.WithError(err).Fatal("Failed to create Purser gRPC client")
	}
	defer func() { _ = purserClient.Close() }()

	// Decklog receives the audit events Bosun commits to its domain event
	// outbox.
	decklogClient, err := decklogclient.NewBatchedClient(decklogclient.BatchedClientConfig{
		Target:        cfg.DecklogGRPCAddr,
		AllowInsecure: cfg.AllowInsecure,
		CACertFile:    cfg.CAPath,
		ServerName:    cfg.DecklogGRPCTLSServerName,
		Timeout:       5 * time.Second,
		Source:        "bosun",
		ServiceToken:  cfg.ServiceToken,
		ClusterID:     cfg.ClusterID,
		SourceRegion:  cfg.Region,
	}, logger)
	if err != nil {
		logger.WithError(err).Fatal("Failed to create Decklog client")
	}
	defer func() { _ = decklogClient.Close() }()
	relay, err := eventoutbox.NewRelay(bgDB, ledger.DomainEventSchema, decklogClient, logger)
	if err != nil {
		logger.WithError(err).Fatal("Failed to create the domain event relay")
	}

	dlqProducer, err := kafka.NewKafkaProducer(cfg.KafkaBrokers, cfg.DLQTopic, cfg.KafkaClusterID, logger, kafka.WithProducerAuth(kafka.Auth{Username: cfg.KafkaSASLUsername, Password: cfg.KafkaSASLPassword}))
	if err != nil {
		logger.WithError(err).Fatal("Failed to create the dead-letter Kafka producer")
	}
	defer func() { _ = dlqProducer.Close() }()

	fence := erasureclient.NewFence(erasureAuthority, logger)
	fenceCtx, stopFence := context.WithCancel(context.Background())
	defer stopFence()
	go fence.Run(fenceCtx)
	eventConsumer, err := kafka.NewConsumer(cfg.KafkaBrokers, consumer.GroupID, cfg.KafkaClusterID, "bosun", logger,
		kafka.WithAuth(kafka.Auth{Username: cfg.KafkaSASLUsername, Password: cfg.KafkaSASLPassword}),
		kafka.WithLagTracker(kafka.LagTrackerConfig{
			Gauge: domainMetrics.KafkaLag,
		}),
		kafka.WithoutErasedTenants(fence.Erased),
	)
	if err != nil {
		logger.WithError(err).Fatal("Failed to create Kafka consumer")
	}
	defer func() { _ = eventConsumer.Close() }()
	eventHandler := &consumer.Handler{Recorder: workerStore, Metrics: domainMetrics, Logger: logger}
	topics := consumer.Register(eventConsumer, cfg.MirrorRegionPrefixes, eventHandler.Handle, consumer.DeadLetter(dlqProducer, cfg.DLQTopic, logger))
	logger.WithField("topics", topics).Info("Consuming public domain events")
	healthChecker.AddCheck("kafka", monitoring.KafkaConsumerHealthCheck(eventConsumer))

	// Webhook destinations get the shared destination policy: the URL, its DNS
	// answer at validation, and the address of every connection must be public,
	// unless the operator lets an isolated cluster deliver to private addresses.
	// Hosts on the platform blocklist are refused when an endpoint is saved and
	// before every connection.
	platformBlocklist := blocklistcache.New(func() blocklistcache.Source { return commodoreClient }, logger, blocklist.TargetHost)
	destinationPolicy := webhookDestinationPolicy(cfg.AllowPrivateDestinations, platformBlocklist)
	if destinationPolicy.AllowPrivate {
		logger.Warn("BOSUN_ALLOW_PRIVATE_DESTINATIONS is set: webhook endpoints may target private addresses and plain http")
	}
	httpClient := delivery.NewHTTPClient(delivery.ClientOptions{Policy: destinationPolicy})
	tenants := tenantstate.New(qmClient)
	worker := &delivery.Worker{
		Store:   workerStore,
		Tenants: tenants,
		Sender:  &delivery.Sender{HTTP: httpClient},
		Metrics: domainMetrics,
		Logger:  logger,
	}

	// A tenant waits for the result of a test delivery, so it uses the request pool.
	tester := &delivery.Worker{Store: store, Tenants: tenants, Sender: worker.Sender, Metrics: domainMetrics, Logger: logger}

	var mailer notify.Mailer
	if cfg.SMTPHost != "" {
		mailer = email.NewSender(email.Config{
			Host:          cfg.SMTPHost,
			Port:          cfg.SMTPPort,
			User:          cfg.SMTPUser,
			Password:      cfg.SMTPPassword,
			From:          cfg.FromEmail,
			FromName:      cfg.FromName,
			AllowInsecure: cfg.SMTPAllowInsecure,
		})
	}
	notificationWorker := &outbox.Worker[ledger.Notification]{
		Config: notificationOutboxConfig,
		Store:  &ledger.NotificationStore{Store: workerStore},
		Dispatcher: &notify.Dispatcher{
			Contacts: purserClient,
			Mailer:   mailer,
			Branding: cfg.EmailBranding,
			Logger:   logger,
		},
		Logger:     logger,
		AlertLabel: "bosun endpoint notification outbox",
	}

	// Background work stops when shutdown starts draining: the consumer stops
	// polling, the worker finishes the sends in flight, and the relay stops
	// last so audit events committed during shutdown stay in the outbox.
	workCtx, stopWork := context.WithCancel(context.Background())
	defer stopWork()
	var background sync.WaitGroup
	background.Go(func() {
		// Start returns when group membership is lost; restarting the process
		// rejoins the group from committed offsets.
		if startErr := eventConsumer.Start(workCtx); startErr != nil && workCtx.Err() == nil {
			logger.WithError(startErr).Fatal("Domain event consumer exited")
		}
	})
	background.Go(func() { platformBlocklist.Run(workCtx) })
	background.Go(func() { platformBlocklist.RunHitReports(workCtx) })
	background.Go(func() { worker.Run(workCtx) })
	background.Go(func() { notificationWorker.Run(workCtx) })
	background.Go(func() { (&maintenance.Runner{Store: workerStore, Metrics: domainMetrics, Logger: logger}).Run(workCtx) })
	relayCtx, stopRelay := context.WithCancel(context.Background())
	defer stopRelay()
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		relay.Run(relayCtx)
	}()

	go registerWithQuartermaster(cfg, qmClient, logger)

	app := server.NewServiceRouter(server.RouterSpec{
		Service:            "bosun",
		Logger:             logger,
		Health:             healthChecker,
		Ready:              readiness,
		Metrics:            metricsCollector,
		Runtime:            cfg.HTTPRuntime,
		DebugToken:         cfg.ServiceToken,
		DebugTokenAccepted: cfg.ServiceTokenAccepted,
		DebugConfig:        func() any { return cfg },
		DebugConfigOptions: configOptions,
	})

	api := &grpcserver.Server{
		Store:   store,
		Tester:  tester,
		Tenants: tenants,
		Policy:  destinationPolicy,
		Metrics: domainMetrics,
		Logger:  logger,
	}
	server.RegisterEnvFileReload("bosun", logger)
	if runErr := server.Run(context.Background(), server.RunSpec{
		Service:   "bosun",
		Logger:    logger,
		Ready:     readiness,
		BindAddrs: cfg.BindAddrs,
		HTTP:      []server.HTTPListener{{Name: "http", Port: cfg.HTTPListenPort(), Handler: app}},
		// The gRPC server is built after the port is bound, so HTTP health
		// serves while the TLS files are still being synced.
		GRPC: []server.GRPCListener{{Name: "grpc", Port: cfg.GRPCPort, Build: func(buildCtx context.Context) (*grpc.Server, error) {
			return newGRPCServer(buildCtx, cfg, logger, db, api, domainMetrics.GRPCRequests, domainMetrics.GRPCDuration, sessionFeed.CheckSession, erasureAuthority.Confirm)
		}}},
		OnDrain: []func(context.Context){func(ctx context.Context) {
			stopWork()
			done := make(chan struct{})
			go func() { background.Wait(); close(done) }()
			select {
			case <-done:
			case <-ctx.Done():
				logger.Warn("Background webhook work did not stop within the shutdown timeout")
			}
		}},
		OnShutdown: []func(context.Context){func(ctx context.Context) {
			stopRelay()
			select {
			case <-relayDone:
			case <-ctx.Done():
			}
		}},
	}); runErr != nil {
		logger.WithError(runErr).Fatal("Server exited with error")
	}
}

// webhookDestinationPolicy is the policy that endpoint validation and the
// delivery client share.
func webhookDestinationPolicy(allowPrivate bool, blocked *blocklistcache.Cache) restream.DestinationPolicy {
	policy := restream.WebhookDestinationPolicy(allowPrivate)
	policy.BlockedHost = blocked.RefusedHost
	return policy
}

// newGRPCServer builds the Bosun gRPC server. It waits up to two minutes for
// the TLS files, and stops waiting when ctx ends.
func newGRPCServer(ctx context.Context, cfg *appconfig.Bosun, logger logging.Logger, db *sql.DB, srv bosunpb.BosunServiceServer, requests *prometheus.CounterVec, duration *prometheus.HistogramVec, validateSession func(context.Context, string) error, confirmErasure erasureserver.Confirm) (*grpc.Server, error) {
	metadataPolicy, policyErr := middleware.ParseMetadataPolicy(cfg.MetadataPolicy)
	if policyErr != nil {
		return nil, policyErr
	}
	authInterceptor := middleware.GRPCAuthInterceptor(middleware.GRPCAuthConfig{
		ServiceToken:             cfg.ServiceToken,
		ServiceTokenAccepted:     cfg.ServiceTokenAccepted,
		JWTSecret:                []byte(cfg.JWTSecret),
		ValidateSession:          validateSession,
		RequireSessionValidation: true,
		MetadataPolicy:           metadataPolicy,
		Logger:                   logger,
		SkipMethods: []string{
			"/grpc.health.v1.Health/Check",
			"/grpc.health.v1.Health/Watch",
		},
	})
	tlsCfg := grpcutil.ServerTLSConfig{
		CertFile:      cfg.CertPath,
		KeyFile:       cfg.KeyPath,
		AllowInsecure: cfg.AllowInsecure,
	}
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := grpcutil.WaitForServerTLSFiles(waitCtx, tlsCfg, logger); err != nil {
		return nil, fmt.Errorf("wait for Bosun gRPC TLS files: %w", err)
	}
	tlsOpt, err := grpcutil.ServerTLS(tlsCfg, logger)
	if err != nil {
		return nil, fmt.Errorf("configure Bosun gRPC TLS: %w", err)
	}
	serverOpts := []grpc.ServerOption{
		// The metrics interceptor sits outermost so authentication rejections
		// are counted in bosun_grpc_requests_total.
		grpc.ChainUnaryInterceptor(
			middleware.GRPCMetricsInterceptor(requests, duration),
			grpcutil.SanitizeLoggedUnaryServerInterceptor(logger),
			authInterceptor,
		),
	}
	if tlsOpt != nil {
		serverOpts = append(serverOpts, tlsOpt)
	}
	grpcServer := grpcutil.NewServer(serverOpts...)
	bosunpb.RegisterBosunServiceServer(grpcServer, srv)
	erasurepb.RegisterTenantErasureServiceServer(grpcServer, &erasureserver.Server{Stores: []erasureserver.Store{{Database: "bosun", Conn: db}}, Confirm: confirmErasure})
	hs := health.NewServer()
	hs.SetServingStatus("", grpc_health_v1.HealthCheckResponse_SERVING)
	hs.SetServingStatus(bosunpb.BosunService_ServiceDesc.ServiceName, grpc_health_v1.HealthCheckResponse_SERVING)
	server.RegisterHealthServer(grpcServer, hs)
	reflection.Register(grpcServer)
	return grpcServer, nil
}

// registerWithQuartermaster registers the gRPC port without a health
// endpoint.
func registerWithQuartermaster(cfg *appconfig.Bosun, qmClient qmbootstrap.BootstrapClient, logger logging.Logger) {
	req, err := qmbootstrap.NewServiceRequest(qmbootstrap.ServiceRegistration{
		ServiceType:        "bosun",
		Protocol:           "grpc",
		Port:               cfg.GRPCPort,
		AdvertiseHost:      cfg.AdvertiseHost,
		ClusterID:          cfg.ClusterID,
		NodeID:             cfg.NodeID,
		OmitHealthEndpoint: true,
	})
	if err != nil {
		logger.WithError(err).Warn("Quartermaster bootstrap skipped")
		return
	}
	if _, err := qmbootstrap.BootstrapServiceWithRetry(context.Background(), qmClient, req, logger, qmbootstrap.DefaultRetryConfig("bosun")); err != nil {
		logger.WithError(err).Warn("Quartermaster bootstrap (bosun) failed")
		return
	}
	logger.Info("Quartermaster bootstrap (bosun) ok")
}
