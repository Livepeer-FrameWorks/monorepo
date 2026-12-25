package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"frameworks/api_gateway/graph"
	"frameworks/api_gateway/graph/generated"
	"frameworks/api_gateway/internal/appconfig"
	"frameworks/api_gateway/internal/clients"
	gatewayerrors "frameworks/api_gateway/internal/errors"
	"frameworks/api_gateway/internal/handlers"
	"frameworks/api_gateway/internal/livepeernetwork"
	mcpserver "frameworks/api_gateway/internal/mcp"
	"frameworks/api_gateway/internal/mcp/mcperrors"
	"frameworks/api_gateway/internal/middleware"
	"frameworks/api_gateway/internal/publicnetwork"
	"frameworks/api_gateway/internal/resolvers"
	"frameworks/api_gateway/internal/webhooks"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/networkobserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/config"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/monitoring"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/qmbootstrap"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenants"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/version"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/99designs/gqlgen/graphql/playground"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/vektah/gqlparser/v2/ast"
)

func main() {
	if version.HandleCLI() {
		return
	}

	// Setup logger
	logger := logging.NewLoggerWithService("bridge")

	// Load environment variables
	config.LoadEnv(logger)

	logger.Info("Starting Bridge GraphQL Gateway")

	configOptions := config.Options{Service: "bridge", Logger: logger}
	cfg, err := config.Load[appconfig.Bridge](configOptions)
	if err != nil {
		logger.WithError(err).Fatal("Invalid configuration")
	}
	cfg.ApplyLogLevel(logger)
	liveConfig := config.NewLive(cfg, configOptions)
	refusal.Use(func() refusal.Settings {
		current := liveConfig.Get()
		return current.RefusalSettings(current.SupportEmail)
	})
	mcperrors.UseGatewayURL(func() string { return liveConfig.Get().GatewayPublicURL })
	serviceToken := cfg.ServiceToken
	serviceTokens := auth.ServiceTokens{Current: serviceToken, Accepted: cfg.ServiceTokenAccepted}
	jwtSecret := cfg.JWTSecret

	skills := loadSkillFiles(logger, cfg.SkillFilesDir, cfg.X402GasWalletAddress, discoveryAddresses{
		Gateway:    cfg.GatewayPublicURL,
		Docs:       cfg.DocsPublicURL,
		Marketing:  cfg.MarketingPublicURL,
		AbuseEmail: cfg.AbuseEmail,
	})

	// Initialize service clients (all gRPC-based)
	serviceClients, err := clients.NewServiceClients(serviceClientsConfig(cfg, logger))
	if err != nil {
		logger.WithError(err).Fatal("Failed to initialize service clients")
	}

	sessionGeoIP, geoIPErr := geoip.Open(cfg.MMDBPath)
	if geoIPErr != nil {
		logger.WithError(geoIPErr).Warn("Session GeoIP unavailable")
	}
	if sessionGeoIP != nil {
		defer func() {
			if closeErr := sessionGeoIP.Close(); closeErr != nil {
				logger.WithError(closeErr).Warn("Session GeoIP close failed")
			}
		}()
	}

	// Initialize rate limiter with tenant cache (fetches limits from Quartermaster)
	rateLimiter := middleware.NewRateLimiter(middleware.RateLimitConfig{
		Logger: logger,
		Settings: func() middleware.AccessSettings {
			current := liveConfig.Get()
			return middleware.AccessSettings{
				PublicLimitPerMinute: current.PublicRateLimitPerMinute,
				PublicBurst:          current.PublicRateLimitBurst,
				DocsPublicURL:        current.DocsPublicURL,
			}
		},
	})
	defer rateLimiter.Stop()

	// Initialize auth handlers (gRPC-based)
	authHandlers := handlers.NewAuthHandlers(serviceClients.Commodore, logger, handlers.AuthConfig{
		CookieDomain:  cfg.CookieDomain,
		SessionGeoIP:  sessionGeoIP,
		LoginThrottle: middleware.NewLoginThrottle(rateLimiter),
		Runtime: func() handlers.AuthRuntime {
			current := liveConfig.Get()
			return handlers.AuthRuntime{
				SecureCookies:   !current.IsDevelopment(),
				JWTSecret:       []byte(current.JWTSecret),
				WebappPublicURL: current.WebappPublicURL,
			}
		},
	})

	tenantCache := middleware.NewTenantCache(serviceClients.Quartermaster, logger)

	usageHashSecret := cfg.UsageHashSecret
	middleware.InitHasher(usageHashSecret)
	if usageHashSecret == "" {
		logger.Warn("USAGE_HASH_SECRET not set; using ephemeral random secret (hashes will not survive restarts)")
	}

	// Initialize usage tracker for API request analytics
	usageTracker := middleware.NewUsageTracker(middleware.UsageTrackerConfig{
		Decklog:      serviceClients.Decklog,
		Logger:       logger,
		SourceNode:   cfg.SourceNode,
		DenialRefKey: []byte(jwtSecret),
		TargetOwners: &middleware.DenialTargetOwners{Clients: serviceClients},
	})
	defer usageTracker.Stop()

	// Read through the live config so a SIGHUP env-file reload takes effect, and
	// so Bridge and Foghorn cannot drift apart on who a caller is after a change.
	trustedProxies := middleware.TrustedProxiesFromEnv(
		"TRUSTED_PROXY_CIDRS",
		func(string) string { return liveConfig.Get().TrustedProxyCIDRs },
		func(invalid []string) {
			logger.WithField("invalid_entries", strings.Join(invalid, ", ")).
				Warn("Ignoring invalid trusted proxy entries")
		},
	)

	sessionOrigins := cfg.SessionOrigins()
	originMatcher := middleware.NewOriginMatcher(sessionOrigins, !cfg.Release())
	originAllowed := originMatcher.Allowed

	// Setup monitoring
	healthChecker := monitoring.NewHealthChecker("bridge", version.Version)
	metricsCollector := monitoring.NewMetricsCollector("bridge", version.Version, version.GitCommit)

	// Bridge owns no datastore and reaches every service lazily over gRPC, so
	// readiness reports serving until shutdown starts.
	readiness := monitoring.NewReadinessChecker("bridge", version.Version)

	// Create custom GraphQL metrics. signalman_streams_active tracks upstream
	// bridge→Signalman subscription streams per tenant (not browser WS);
	// subscription_active_count tracks served GraphQL subscriptions per
	// operation.
	graphqlMetrics := &resolvers.GraphQLMetrics{
		Operations:          metricsCollector.NewCounter("graphql_operations_total", "Total GraphQL operations", []string{"operation", "status"}),
		Duration:            metricsCollector.NewHistogram("graphql_operation_duration_seconds", "GraphQL operation duration", []string{"operation"}, nil),
		SignalmanStreams:    metricsCollector.NewGauge("signalman_streams_active", "Active bridge→Signalman upstream subscription streams", []string{"tenant_id"}),
		WebSocketMessages:   metricsCollector.NewCounter("websocket_messages_total", "WebSocket messages", []string{"direction", "type"}),
		SubscriptionsActive: metricsCollector.NewGauge("subscription_active_count", "Active GraphQL subscriptions", []string{"operation"}),
		CacheLoadsActive:    metricsCollector.NewGauge("cache_loads_active", "Active shared authority cache loads", []string{"service", "operation"}),
		CacheLoadTimeouts:   metricsCollector.NewCounter("cache_load_timeouts_total", "Shared authority cache loads terminated by their operation deadline", []string{"service", "operation"}),
	}

	// Initialize GraphQL resolver and server
	var observerClient *networkobserver.Client
	if cfg.NetworkObserverURL != "" {
		observerClient, err = networkobserver.NewWithTLS(cfg.NetworkObserverURL, cfg.NetworkObserverSecret, !cfg.Release(), networkobserver.TLS{CAFile: cfg.GRPCTLSCAPath})
		if err != nil {
			logger.WithError(err).Fatal("Invalid network observer client configuration")
		}
	}

	resolverCfg := resolverConfig(liveConfig)
	resolverCfg.SessionGeoIP = sessionGeoIP
	resolverCfg.LivepeerOrchestrators = publicnetwork.ObserverOrchestrators(observerClient, cfg.NetworkID, cfg.NetworkEnvironment)
	resolver := graph.NewResolver(serviceClients, logger, graphqlMetrics, resolverCfg)
	websocketSessions := middleware.NewWebsocketSessions(resolver.SubManager.WatchAPITokenRevocations)
	resolver.SubManager.SetCredentialSockets(websocketSessions)
	resolver.WebsocketSessions = websocketSessions
	// Every session token check refuses signed-out sessions this replica
	// learned of: every tenant's user.sessions_revoked arrives on one
	// platform-wide stream, and each (re)subscription reads the revocations
	// it may have missed from Commodore. The watch ends with the
	// subscription manager.
	middleware.EnforceSessionRevocations(websocketSessions.SessionRevocations())
	if serviceClients.Commodore != nil {
		sessionFeed := websocketSessions.StartSessionRevocations(context.Background(), serviceClients.Commodore.ListRecentSessionRevocations, logger)
		defer sessionFeed.Close()
		sessionFeed.Observe(metricsCollector)
		go resolver.SubManager.WatchSessionRevocations(context.Background(), sessionFeed.Resume)
	}

	// Setup complexity functions for pagination-aware query cost calculation
	var complexity generated.ComplexityRoot
	graph.SetupComplexity(&complexity)

	// Create GraphQL server with WebSocket support for subscriptions
	gqlHandler := handler.New(generated.NewExecutableSchema(generated.Config{
		Resolvers:  resolver,
		Complexity: complexity,
	}))
	gqlHandler.SetErrorPresenter(gatewayerrors.ErrorPresenter(logger))
	gqlHandler.SetRecoverFunc(func(ctx context.Context, err any) error {
		logger.WithFields(logging.Fields{
			"panic":      err,
			"stacktrace": string(debug.Stack()),
			"request_id": ctxkeys.GetRequestID(ctx),
		}).Error("Panic recovered in GraphQL resolver")
		return errors.New("internal error")
	})

	gqlHandler.AroundOperations(func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		return next(resolvers.WithNodeHealthCache(ctx))
	})
	gqlHandler.AroundOperations(func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		return next(resolvers.WithStoragePricingCache(ctx))
	})

	installQueryLimits(gqlHandler, cfg.GraphQLComplexityLimit, cfg.GraphQLMaxDepth, logger)

	// WebSocket upgrades pass the HTTP auth and rate-limit layers because their
	// connectionParams are processed later. Enforce the same public-operation
	// boundary after InitFunc has resolved identity, then charge the operation.
	gqlHandler.AroundOperations(middleware.GraphQLOperationAuth())
	gqlHandler.AroundOperations(middleware.GraphQLOperationAccess(tenantCache))
	gqlHandler.AroundOperations(middleware.GraphQLOperationRateLimit(rateLimiter, tenantCache.GetLimitsFunc()))
	gqlHandler.AroundOperations(middleware.GraphQLRefusalScope())
	gqlHandler.AroundFields(middleware.GraphQLFieldRefusals(rateLimiter))

	gqlHandler.AroundFields(middleware.AuthorizationDenialFields(usageTracker))

	gqlHandler.AroundResponses(observeGraphQLResponse(usageTracker))

	gqlHandler.AroundOperations(func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		if !graphql.HasOperationContext(ctx) {
			return next(ctx)
		}
		opCtx := graphql.GetOperationContext(ctx)
		if opCtx.Operation != nil && opCtx.Operation.Operation == ast.Subscription {
			start := time.Now()
			tenantID, authType, userID, tokenHash := extractUsageContext(ctx)
			opName := opCtx.Operation.Name
			opType := string(opCtx.Operation.Operation)
			rootFields := middleware.GraphQLRootFields(ctx)
			complexity := uint32(0)
			if stats := extension.GetComplexityStats(ctx); stats != nil {
				complexity = uint32(stats.Complexity)
			}
			go func(subCtx context.Context) {
				<-subCtx.Done()
				durationMs := time.Since(start).Milliseconds()
				usageTracker.Record(start, tenantID, authType, opType, opName, rootFields, userID, tokenHash, uint64(durationMs), complexity, false, 0, middleware.APIErrorClasses{})
			}(ctx)
		}
		return next(ctx)
	})

	gqlHandler.AroundOperations(func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		return recoverOperation(ctx, next, logger)
	})

	// Add transport options
	gqlHandler.AddTransport(transport.POST{})
	gqlHandler.AddTransport(transport.GET{})
	// The keepalive interval stays well under the shortest idle timeout in
	// front of Bridge: Cloudflare proxies the bridge record and closes idle
	// WebSockets after 100 s, and the control-plane nginx after 300 s.
	gqlHandler.AddTransport(middleware.GraphQLWebsocketTransport(serviceClients, []byte(jwtSecret), logger, websocket.Upgrader{
		CheckOrigin: originMatcher.CheckWebsocketOrigin,
	}, 10*time.Second, websocketSessions, middleware.DefaultWebsocketRevalidateInterval))

	// Setup router with unified monitoring
	routerRuntime := cfg.HTTPRuntime
	routerRuntime.AllowedOrigins = sessionOrigins
	app := server.NewServiceRouter(server.RouterSpec{
		Service:            "bridge",
		Logger:             logger,
		Health:             healthChecker,
		Ready:              readiness,
		Metrics:            metricsCollector,
		Runtime:            routerRuntime,
		DebugToken:         serviceToken,
		DebugTokenAccepted: cfg.ServiceTokenAccepted,
		DebugConfig:        func() any { return liveConfig.Get() },
		DebugConfigOptions: configOptions,
	})
	app.Use(middleware.ReferenceServerErrors())
	app.Use(middleware.CaptureAuthClientMetadata(trustedProxies))

	// Public API routes (no auth required)
	{
		server.HandleOptionalTrailingSlash(app, http.MethodGet, "/status", func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{
				"service": "bridge",
				"status":  "ready",
				"message": "GraphQL Gateway - Ready",
			})
		})

		server.HandleOptionalTrailingSlash(app, http.MethodGet, "/SKILL.md", func(c *gin.Context) {
			if skills.skillMD == nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "SKILL.md not available"})
				return
			}
			c.Header("Access-Control-Allow-Origin", "*")
			c.Data(http.StatusOK, "text/markdown; charset=utf-8", skills.skillMD)
		})

		server.HandleOptionalTrailingSlash(app, http.MethodGet, "/heartbeat.md", func(c *gin.Context) {
			if skills.heartbeatMD == nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "heartbeat.md not available"})
				return
			}
			c.Header("Access-Control-Allow-Origin", "*")
			c.Data(http.StatusOK, "text/markdown; charset=utf-8", skills.heartbeatMD)
		})

		server.HandleOptionalTrailingSlash(app, http.MethodGet, "/skill.json", func(c *gin.Context) {
			if skills.skillJSON == nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "skill.json not available"})
				return
			}
			c.Header("Access-Control-Allow-Origin", "*")
			c.Data(http.StatusOK, "application/json; charset=utf-8", skills.skillJSON)
		})

		server.HandleOptionalTrailingSlash(app, http.MethodGet, "/llms.txt", func(c *gin.Context) {
			if skills.llmsTxt == nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "llms.txt not available"})
				return
			}
			c.Header("Access-Control-Allow-Origin", "*")
			c.Data(http.StatusOK, "text/plain; charset=utf-8", skills.llmsTxt)
		})

		server.HandleOptionalTrailingSlash(app, http.MethodGet, "/robots.txt", func(c *gin.Context) {
			if skills.robotsTxt == nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "robots.txt not available"})
				return
			}
			c.Data(http.StatusOK, "text/plain; charset=utf-8", skills.robotsTxt)
		})

		server.HandleOptionalTrailingSlash(app, http.MethodGet, "/.well-known/mcp.json", func(c *gin.Context) {
			if skills.mcpJSON == nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "mcp.json not available"})
				return
			}
			c.Header("Access-Control-Allow-Origin", "*")
			c.Data(http.StatusOK, "application/json; charset=utf-8", skills.mcpJSON)
		})

		server.HandleOptionalTrailingSlash(app, http.MethodGet, "/.well-known/security.txt", func(c *gin.Context) {
			if skills.securityTxt == nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "security.txt not available"})
				return
			}
			c.Data(http.StatusOK, "text/plain; charset=utf-8", skills.securityTxt)
		})

		server.HandleOptionalTrailingSlash(app, http.MethodGet, "/.well-known/oauth-protected-resource", func(c *gin.Context) {
			if skills.oauthPRM == nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "oauth-protected-resource not available"})
				return
			}
			c.Header("Access-Control-Allow-Origin", "*")
			c.Data(http.StatusOK, "application/json; charset=utf-8", skills.oauthPRM)
		})

		server.HandleOptionalTrailingSlash(app, http.MethodGet, "/.well-known/did.json", func(c *gin.Context) {
			if skills.didJSON == nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "did.json not available"})
				return
			}
			c.Header("Access-Control-Allow-Origin", "*")
			c.Data(http.StatusOK, "application/json; charset=utf-8", skills.didJSON)
		})
	}

	// Auth endpoints (gRPC to Commodore)
	crossOriginWrites := sharedmw.NewCrossOriginWrites(sessionOrigins, !cfg.Release())
	for _, origin := range cfg.AllowedOrigins {
		if cfg.Release() && strings.HasPrefix(strings.TrimSpace(origin), "*") {
			logger.WithField("origin", origin).Warn("Wildcard ALLOWED_ORIGINS entries do not allow sign-in or other cookie writes; list each web application origin")
		}
	}
	// Every /auth route and the GraphQL endpoint check a credential, so a
	// client network that keeps presenting wrong ones is refused before the
	// check runs, and each rejection is recorded for the operator.
	authFailureGuard := middleware.AuthFailureGuard(rateLimiter, trustedProxies, usageTracker)
	// A refused page must not use up its visitor's allowance in the failure guard.
	authRoutes := app.Group("/auth", crossOriginWrites.Reject(), authFailureGuard)
	{
		mountPublicAuthRoutes(authRoutes, authHandlers, rateLimiter, trustedProxies)
		server.HandleOptionalTrailingSlash(authRoutes, http.MethodGet, "/webapp-url", authHandlers.WebappURL())
		server.HandleOptionalTrailingSlash(authRoutes, http.MethodGet, "/token/validate", middleware.PublicOrJWTAuth([]byte(jwtSecret), serviceClients), func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{
				"valid":     true,
				"auth_type": ctxkeys.GetAuthType(c.Request.Context()),
				"user_id":   ctxkeys.GetUserID(c.Request.Context()),
				"tenant_id": ctxkeys.GetTenantID(c.Request.Context()),
			})
		})

		// Native-client browser-handoff (RFC 8252 + RFC 7636 PKCE) and
		// device-code grant (RFC 8628). Public endpoints called by the tray
		// loopback receiver and the CLI; the matching webapp consent
		// endpoints are protected and live in the authProtected group below.
		server.HandleOptionalTrailingSlash(authRoutes, http.MethodPost, "/oauth/token",
			middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "oauthToken", 60, 30),
			authHandlers.OAuthToken())
		server.HandleOptionalTrailingSlash(authRoutes, http.MethodPost, "/authorize/start",
			middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "authorizeStart", 10, 10),
			authHandlers.AuthorizeStart())
		server.HandleOptionalTrailingSlash(authRoutes, http.MethodPost, "/device/start",
			middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "deviceStart", 10, 10),
			authHandlers.DeviceStart())
		// RFC 8628 clients poll every five seconds by default.
		server.HandleOptionalTrailingSlash(authRoutes, http.MethodPost, "/device/poll",
			middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "devicePoll", 60, 30),
			authHandlers.DevicePoll())

		// Protected auth endpoints (require JWT from cookie or header)
		authProtected := authRoutes.Group("", middleware.RequireJWTAuth([]byte(jwtSecret)))
		server.HandleOptionalTrailingSlash(authProtected, http.MethodPost, "/logout", authHandlers.Logout())
		server.HandleOptionalTrailingSlash(authProtected, http.MethodGet, "/me/wallets", authHandlers.SecurityWallets())
		server.HandleOptionalTrailingSlash(authProtected, http.MethodPost, "/authorize/lookup", authHandlers.AuthorizeLookup())
		server.HandleOptionalTrailingSlash(authProtected, http.MethodPost, "/authorize/complete", authHandlers.AuthorizeComplete())
		server.HandleOptionalTrailingSlash(authProtected, http.MethodPost, "/device/lookup", authHandlers.DeviceLookup())
		server.HandleOptionalTrailingSlash(authProtected, http.MethodPost, "/device/approve", authHandlers.DeviceApprove())
		server.HandleOptionalTrailingSlash(authProtected, http.MethodGet, "/me", authHandlers.GetMe())
		server.HandleOptionalTrailingSlash(authProtected, http.MethodPatch, "/me", authHandlers.UpdateMe())
		server.HandleOptionalTrailingSlash(authProtected, http.MethodGet, "/me/newsletter", authHandlers.GetNewsletterStatus())
		server.HandleOptionalTrailingSlash(authProtected, http.MethodPost, "/me/newsletter", authHandlers.UpdateNewsletter())
	}

	networkReader, networkReaderOK := serviceClients.Periscope.(livepeernetwork.Reader)
	if observerClient != nil && !networkReaderOK {
		logger.Fatal("Network observations require a compatible analytics client")
	}
	if observerClient != nil {
		resolver.LivepeerNetwork = livepeernetwork.New(livepeernetwork.Config{Observer: observerClient, Analytics: networkReader, TenantIDs: cfg.NetworkPublicTenantIDs,
			Token: serviceToken, Network: cfg.NetworkID, Environment: cfg.NetworkEnvironment, Logger: logger})
	}
	networkHandlers := &handlers.NetworkHandlers{Observer: observerClient,
		ClientIP: func(r *http.Request) string { return middleware.ClientIPFromRequestWithTrust(r, trustedProxies) }}
	platformIssues := handlers.PlatformIssueHandlers{Lookout: serviceClients.PlatformIssues}
	app.GET("/v1/status/incidents", middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "statusIncidents", 60, 30), platformIssues.PublicFeed)
	issueAdmin := app.Group("/v1/admin/platform-issues", crossOriginWrites.RejectWithCookies(), middleware.RequireJWTAuth([]byte(jwtSecret)), middleware.DemoModePostAuth(logger))
	issueAdmin.GET("", platformIssues.List)
	issueAdmin.POST("", platformIssues.Save)
	issueAdmin.POST("/actions", platformIssues.Act)
	// The operator read token is accepted here and nowhere else, for reads only.
	readTokens, tokensOK := serviceClients.Commodore.(handlers.OperatorReadTokenValidator)
	activityReader, readerOK := serviceClients.Periscope.(handlers.AccountActivityReader)
	if !tokensOK || !readerOK {
		logger.Error("Account activity is unavailable to operator read tokens: a service client lacks the call")
	}
	operatorActivity := handlers.OperatorActivityHandlers{Tokens: readTokens, Activity: activityReader}
	app.GET("/v1/admin/activity", authFailureGuard, middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "operatorActivity", 60, 30), operatorActivity.List)
	// External probers set NETWORK_OBSERVER_URL to <public API>/network-observer
	// and append the observer's own /v1 paths. A prober polls work every five
	// seconds and posts one batch per check, so each route has its own bucket.
	app.GET("/network-observer/v1/work", middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "networkObserverWork", 60, 30), networkHandlers.ProberRelay("/v1/work"))
	app.POST("/network-observer/v1/work", middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "networkObserverWork", 60, 30), networkHandlers.ProberRelay("/v1/work"))
	app.POST("/network-observer/v1/observations", middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "networkObserverObservations", 1200, 600), networkHandlers.ProberRelay("/v1/observations"))
	app.POST("/network-observer/v1/observation-batches", middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "networkObserverBatches", 1200, 600), networkHandlers.ProberRelay("/v1/observation-batches"))

	// Public infrastructure-node enrollment endpoint. Takes a bootstrap token
	// (validated server-side by Quartermaster) and a locally-generated
	// WireGuard public key; returns the assigned mesh identity and seed peer
	// set. Keeping this on Bridge means Quartermaster's gRPC listener stays
	// mesh-only — freshly-enrolled nodes reach the control plane through the
	// one externally-reachable Bridge surface.
	{
		infraBootstrap := handlers.NewInfrastructureBootstrapHandler(serviceClients.Quartermaster, logger)
		mountInfrastructureBootstrap(app, infraBootstrap, rateLimiter, trustedProxies, authFailureGuard)
	}

	// Authenticated immutable billing-document downloads. This route is outside
	// rated GraphQL admission so a zero-balance prepaid customer can always
	// retrieve invoices, receipts, and credit notes.
	{
		billingDocuments := handlers.NewBillingDocumentHandlers(serviceClients.Purser)
		billingDocumentRoutes := app.Group("/v1/billing/documents", middleware.RequireJWTAuth([]byte(jwtSecret)))
		server.HandleOptionalTrailingSlash(billingDocumentRoutes, http.MethodGet, "", billingDocuments.List())
		server.HandleOptionalTrailingSlash(billingDocumentRoutes, http.MethodGet, "/:kind/:id", billingDocuments.Download())
	}

	// Public player telemetry beacons. Unauthenticated and outside the GraphQL
	// tenant rate-limiter: the browser sends only content_id + ephemeral
	// trace/session ids, and a shared BeaconIntake derives trusted attribution
	// from Commodore, mints the canonical event_id, rate-limits per IP, and
	// verifies the telemetry token. Boot (one-shot startup) and session
	// (viewer-experienced QoE deltas) beacons share one intake/cache.
	{
		telemetrySecret := []byte(cfg.TelemetryTokenSecret)
		if len(telemetrySecret) == 0 {
			logger.Warn("TELEMETRY_TOKEN_SECRET not set; player telemetry will not include serving-cluster attribution")
		}
		telemetryConfigured := metricsCollector.NewGauge("player_telemetry_token_configured", "Whether the shared player telemetry attribution key is configured", nil)
		if len(telemetrySecret) > 0 {
			telemetryConfigured.WithLabelValues().Set(1)
		} else {
			telemetryConfigured.WithLabelValues().Set(0)
		}
		beaconIntake := handlers.NewBeaconIntake(serviceClients.Commodore, rateLimiter, telemetrySecret, logger)
		beaconIntake.SetMetrics(&handlers.BeaconMetrics{
			Events: metricsCollector.NewCounter(
				"player_telemetry_events_total",
				"Player telemetry intake outcomes",
				[]string{"type", "outcome"},
			),
			CacheLoadsActive: metricsCollector.NewGauge("player_telemetry_attribution_loads_active", "Active shared player-attribution authority loads", nil).WithLabelValues(),
			CacheTimeouts:    metricsCollector.NewCounter("player_telemetry_attribution_load_timeouts_total", "Player-attribution authority loads terminated by their operation deadline", nil).WithLabelValues(),
		})

		bootTelemetry := handlers.NewPlaybackTelemetryHandler(beaconIntake, serviceClients.Decklog)
		server.HandleOptionalTrailingSlash(app, http.MethodPost, "/playback/telemetry/boot", bootTelemetry.Handle)
		server.HandleOptionalTrailingSlash(app, http.MethodOptions, "/playback/telemetry/boot", bootTelemetry.HandleOptions)

		sessionTelemetry := handlers.NewPlaybackSessionHandler(beaconIntake, serviceClients.Decklog)
		server.HandleOptionalTrailingSlash(app, http.MethodPost, "/playback/telemetry/session", sessionTelemetry.Handle)
		server.HandleOptionalTrailingSlash(app, http.MethodOptions, "/playback/telemetry/session", sessionTelemetry.HandleOptions)
	}

	// Webhook routing - external payment provider webhooks forwarded to internal services via gRPC.
	// No auth middleware - signature verification happens in the target service.
	// Route pattern: /webhooks/{service}/{provider}
	webhookRouter := webhooks.NewRouter(logger, cfg.WebhookRateLimitPerMin)
	webhookRouter.RegisterService("billing", serviceClients.Purser) // Stripe, Mollie webhooks
	{
		server.HandleOptionalTrailingSlash(app, http.MethodPost, "/webhooks/:service/:provider", webhookRouter.Handle)
		server.HandleOptionalTrailingSlash(app, http.MethodGet, "/webhooks/health", webhookRouter.HandleHealth)
		logger.Info("Webhook router enabled at /webhooks/:service/:provider")
	}

	// GraphQL endpoint (single route group)
	graphqlGroup := app.Group("/graphql")
	graphqlGroup.Use(crossOriginWrites.RejectWithCookies())
	graphqlGroup.Use(authFailureGuard)
	graphqlGroup.Use(middleware.PublicOrJWTAuth([]byte(jwtSecret), serviceClients)) // Allowlist public queries or require auth
	graphqlGroup.Use(middleware.DemoModePostAuth(logger))                           // Demo mode detection (after auth)

	// IMPORTANT: WebSocket upgrades may authenticate in the GraphQL WS InitFunc (connectionParams),
	// so rate limiting must not run before that auth has a chance to set tenant context.
	graphqlHTTPMiddleware := []gin.HandlerFunc{
		middleware.RateLimitMiddlewareWithX402(rateLimiter, tenantCache.GetLimitsFunc(), tenantCache, serviceClients.Purser, serviceClients.Purser, serviceClients.Commodore, trustedProxies),
		middleware.ViewerX402Middleware(serviceClients, logger), // Resolve and settle viewer x402 only after abuse throttling.
		middleware.GraphQLContextMiddleware(serviceTokens),
		middleware.GraphQLAttachLoaders(serviceClients),
		middleware.UsageTrackerMiddleware(usageTracker),
	}
	{
		graphqlHandlers := append([]gin.HandlerFunc{}, graphqlHTTPMiddleware...)
		graphqlHandlers = append(graphqlHandlers, gin.WrapH(gqlHandler))
		server.HandleOptionalTrailingSlash(graphqlGroup, http.MethodPost, "", graphqlHandlers...)
		server.HandleOptionalTrailingSlash(graphqlGroup, http.MethodOptions, "", func(c *gin.Context) {})
		server.HandleOptionalTrailingSlash(graphqlGroup, http.MethodGet, "/ws", func(c *gin.Context) {
			ctx := c.Request.Context()
			if cookieToken := auth.ReadSessionCookies(c.Request).Access; cookieToken != "" {
				ctx = context.WithValue(ctx, ctxkeys.KeyWSCookieToken, cookieToken)
			}
			ctx = context.WithValue(ctx, ctxkeys.KeyHTTPRequest, c.Request)
			// Resolve the caller once here, the same way the HTTP middleware
			// does: WS never passes through it, so without this the throttle
			// below and any resolver reading the client IP would fall back to
			// forgeable forwarding headers.
			if clientIP := middleware.TrustedClientIP(c, trustedProxies); clientIP != "" {
				ctx = context.WithValue(ctx, ctxkeys.KeyClientIP, clientIP)
			}
			c.Request = c.Request.WithContext(ctx)
			gqlHandler.ServeHTTP(c.Writer, c.Request)
		})
		// Enable playground based on explicit config or GIN_MODE (default: enabled in non-release mode)
		playgroundEnabled := cfg.PlaygroundEnabled()
		if playgroundEnabled {
			server.HandleOptionalTrailingSlash(app, http.MethodGet, "/graphql/playground", gin.WrapH(playground.Handler("GraphQL Playground", "/graphql/")))
			logger.Info("GraphQL Playground enabled at /graphql/playground")
		}
	}

	// No separate public route; PublicOrJWTAuth handles allowlisted unauthenticated queries

	// Lazy-connect to Skipper spoke MCP for proxying ask_consultant.
	// The actual connection is deferred until the first tool call so bridge can
	// start before skipper without losing tool registrations.
	skipperSpokeURL := cfg.SkipperSpokeURL
	skipperClient := mcpserver.NewLazySkipperClient(mcpserver.SkipperClientConfig{
		SpokeURL:     skipperSpokeURL,
		ServiceToken: serviceToken,
		Logger:       logger,
	}, logger)
	defer func() { _ = skipperClient.Close() }()

	// MCP (Model Context Protocol) endpoint for AI agent access
	// Auth is handled inside the MCP server via request headers
	mcpServer, err := mcpserver.NewServer(mcpserver.Config{
		ServiceClients:    serviceClients,
		Resolver:          resolver.Resolver,
		Logger:            logger,
		JWTSecret:         []byte(jwtSecret),
		RateLimiter:       rateLimiter,
		TenantCache:       tenantCache,
		UsageTracker:      usageTracker,
		TrustedProxies:    trustedProxies,
		SkipperClient:     skipperClient,
		OriginAllowed:     originAllowed,
		GatewayGraphQLURL: cfg.GatewayGraphQLURL(),
		DocsURL:           func() string { return liveConfig.Get().DocsPublicURL },
		RootDomain:        func() string { return liveConfig.Get().PlatformRootDomain },
	})
	if err != nil {
		logger.WithError(err).Fatal("Failed to initialize MCP server")
	}
	app.Any("/mcp", authFailureGuard, gin.WrapH(mcpServer.HTTPHandler()))
	app.Any("/mcp/*path", authFailureGuard, gin.WrapH(mcpServer.HTTPHandler()))
	logger.Info("MCP endpoint enabled at /mcp")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Best-effort service registration in Quartermaster (gRPC)
	go func() {
		req, reqErr := qmbootstrap.NewServiceRequest(qmbootstrap.ServiceRegistration{
			ServiceType:   "bridge",
			Port:          cfg.Port,
			AdvertiseHost: cfg.AdvertiseHost,
			ClusterID:     cfg.ClusterID,
			NodeID:        cfg.NodeID,
		})
		if reqErr != nil {
			logger.WithError(reqErr).Warn("Quartermaster bootstrap skipped")
			return
		}
		resp, bootstrapErr := qmbootstrap.BootstrapServiceWithRetry(ctx, serviceClients.Quartermaster, req, logger, qmbootstrap.DefaultRetryConfig("bridge"))
		if bootstrapErr != nil {
			logger.WithError(bootstrapErr).Warn("Quartermaster bootstrap (bridge) failed")
		} else {
			if resp != nil && resp.GetOwnerTenantId() != "" {
				usageTracker.SetServiceTenantID(resp.GetOwnerTenantId())
				logger.WithField("tenant_id", resp.GetOwnerTenantId()).Info("Usage tracker tenant owner set")
			}
			logger.Info("Quartermaster bootstrap (gateway) ok")
		}
	}()

	server.RegisterEnvFileReload("bridge", logger)
	if runErr := server.Run(ctx, server.RunSpec{
		Service:   "bridge",
		Logger:    logger,
		Ready:     readiness,
		HTTP:      []server.HTTPListener{{Name: "http", Port: cfg.Port, Handler: app}},
		BindAddrs: cfg.BindAddrs,
		OnReload:  []server.ReloadCallback{liveConfig.Reload},
		OnShutdown: []func(context.Context){func(context.Context) {
			// Shutdown the resolver to clean up WebSocket connections
			if shutdownErr := resolver.Shutdown(); shutdownErr != nil {
				logger.WithError(shutdownErr).Error("Error shutting down resolver")
			}
		}},
	}); runErr != nil {
		logger.WithError(runErr).Fatal("Server exited with error")
	}
}

// mountInfrastructureBootstrap registers the public enrollment endpoint with
// its own per-IP bucket on top of the failure guard, which charges rejected
// bootstrap tokens to the same budget as failed sign-ins.
func mountInfrastructureBootstrap(app gin.IRoutes, bootstrap *handlers.InfrastructureBootstrapHandler, rateLimiter *middleware.RateLimiter, trustedProxies *middleware.TrustedProxies, authFailureGuard gin.HandlerFunc) {
	server.HandleOptionalTrailingSlash(app, http.MethodPost, "/v1/bootstrap/infrastructure-node", authFailureGuard,
		middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "infrastructureBootstrap", 60, 30),
		bootstrap.Handle)
}

// mountPublicAuthRoutes registers the unauthenticated credential, account
// creation and recovery endpoints with their per-IP rate limits.
func mountPublicAuthRoutes(auth *gin.RouterGroup, authHandlers *handlers.AuthHandlers, rateLimiter *middleware.RateLimiter, trustedProxies *middleware.TrustedProxies) {
	// Each public auth route has its own per-IP bucket on top of the failure
	// guard, which charges only rejections.
	server.HandleOptionalTrailingSlash(auth, http.MethodPost, "/login",
		middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "login", 20, 10),
		authHandlers.Login())
	server.HandleOptionalTrailingSlash(auth, http.MethodPost, "/wallet-challenge",
		middleware.PublicOperationRateLimitMiddleware(rateLimiter, trustedProxies, "walletChallenge"),
		authHandlers.WalletChallenge())
	server.HandleOptionalTrailingSlash(auth, http.MethodPost, "/wallet-login",
		middleware.PublicOperationRateLimitMiddleware(rateLimiter, trustedProxies, "walletLogin"),
		authHandlers.WalletLogin())
	// Registration creates a tenant before the email is verified. A person
	// retrying a form needs a handful of attempts; sustained account creation
	// from one address gets one per minute.
	server.HandleOptionalTrailingSlash(auth, http.MethodPost, "/register",
		middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "register", 1, 4),
		authHandlers.Register())
	server.HandleOptionalTrailingSlash(auth, http.MethodPost, "/verify",
		middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "verifyEmail", 10, 5),
		authHandlers.VerifyEmail())
	server.HandleOptionalTrailingSlash(auth, http.MethodPost, "/resend-verification",
		middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "resendVerification", 5, 5),
		authHandlers.ResendVerification())
	server.HandleOptionalTrailingSlash(auth, http.MethodPost, "/refresh",
		middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "refresh", 60, 30),
		authHandlers.RefreshToken())
	server.HandleOptionalTrailingSlash(auth, http.MethodPost, "/forgot-password",
		middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "forgotPassword", 5, 5),
		authHandlers.ForgotPassword())
	server.HandleOptionalTrailingSlash(auth, http.MethodPost, "/reset-password",
		middleware.PublicOperationRateLimitMiddlewareWithLimits(rateLimiter, trustedProxies, "resetPassword", 10, 5),
		authHandlers.ResetPassword())
}

func seconds(n int) time.Duration {
	return time.Duration(n) * time.Second
}

// serviceClientsConfig builds the downstream gRPC client configuration. The
// clients are dialed once at startup.
func serviceClientsConfig(cfg *appconfig.Bridge, logger logging.Logger) clients.Config {
	return clients.Config{
		ServiceToken:  cfg.ServiceToken,
		JWTSecret:     []byte(cfg.JWTSecret),
		Logger:        logger,
		AllowInsecure: cfg.GRPCAllowInsecure,
		CACertFile:    cfg.GRPCTLSCAPath,
		Commodore:     clients.Endpoint{Addr: cfg.CommodoreGRPCAddr, TLSServerName: cfg.CommodoreGRPCTLSServerName},
		Periscope:     clients.Endpoint{Addr: cfg.PeriscopeGRPCAddr, TLSServerName: cfg.PeriscopeGRPCTLSServerName},
		Purser:        clients.Endpoint{Addr: cfg.PurserGRPCAddr, TLSServerName: cfg.PurserGRPCTLSServerName},
		Quartermaster: clients.Endpoint{Addr: cfg.QuartermasterGRPCAddr, TLSServerName: cfg.QuartermasterGRPCTLSServerName},
		Signalman:     clients.Endpoint{Addr: cfg.SignalmanGRPCAddr, TLSServerName: cfg.SignalmanGRPCTLSServerName},
		Decklog:       clients.Endpoint{Addr: cfg.DecklogGRPCAddr, TLSServerName: cfg.DecklogGRPCTLSServerName},
		Navigator:     clients.Endpoint{Addr: cfg.NavigatorGRPCAddr, TLSServerName: cfg.NavigatorGRPCTLSServerName},
		Deckhand:      clients.Endpoint{Addr: cfg.DeckhandGRPCAddr, TLSServerName: cfg.DeckhandGRPCTLSServerName},
		Skipper:       clients.Endpoint{Addr: cfg.SkipperGRPCAddr, TLSServerName: cfg.SkipperGRPCTLSServerName},
		Lookout:       clients.Endpoint{Addr: cfg.LookoutGRPCAddr, TLSServerName: cfg.LookoutGRPCTLSServerName},
		Bosun:         clients.Endpoint{Addr: cfg.BosunGRPCAddr, TLSServerName: cfg.BosunGRPCTLSServerName},
		QuartermasterCache: cache.Options{
			TTL:                  seconds(cfg.QuartermasterCacheTTLSeconds),
			StaleWhileRevalidate: seconds(cfg.QuartermasterCacheSWRSeconds),
			NegativeTTL:          seconds(cfg.QuartermasterCacheNegTTLSeconds),
			MaxEntries:           cfg.QuartermasterCacheMax,
		},
		ClusterID: cfg.ClusterID,
		Region:    cfg.Region,
	}
}

// resolverConfig builds the GraphQL resolver configuration. streamingConfig
// values are read from the live snapshot at use time; everything else,
// including the pooled Signalman dialer settings, is fixed at startup.
func resolverConfig(live *config.Live[appconfig.Bridge]) resolvers.ResolverConfig {
	cfg := live.Get()
	return resolvers.ResolverConfig{
		ServiceToken:              cfg.ServiceToken,
		SignalmanAddr:             cfg.SignalmanGRPCAddr,
		SignalmanAddrs:            cfg.SignalmanGRPCAddrs,
		MaxSubscriptionsPerTenant: cfg.WSMaxSubscriptionsPerTenant,
		SignalmanDial: resolvers.SignalmanDialSettings{
			OpenTimeout:   seconds(cfg.SignalmanConnectTimeoutSecs),
			AllowInsecure: cfg.GRPCAllowInsecure,
			CACertFile:    cfg.GRPCTLSCAPath,
			TLSServerName: cfg.SignalmanGRPCTLSServerName,
		},
		PeriscopeCache: cache.Options{
			TTL:                  seconds(cfg.PeriscopeCacheTTLSeconds),
			StaleWhileRevalidate: seconds(cfg.PeriscopeCacheSWRSeconds),
			NegativeTTL:          seconds(cfg.PeriscopeCacheNegTTLSeconds),
			MaxEntries:           cfg.PeriscopeCacheMax,
		},
		PeriscopeLoadTimeout:   seconds(cfg.PeriscopeCacheLoadTimeoutSeconds),
		TelemetrySecret:        []byte(cfg.TelemetryTokenSecret),
		LocalClusterID:         cfg.ClusterID,
		NetworkPublicTenantIDs: cfg.NetworkPublicTenantIDs,
		Streaming: func() resolvers.StreamingSettings {
			current := live.Get()
			return resolvers.StreamingSettings{
				SRTPort:    current.StreamingSRTPort,
				RTMPPort:   current.StreamingRTMPPort,
				RootDomain: current.PlatformRootDomain,
			}
		},
	}
}

// observeGraphQLResponse hands an HTTP operation's outcome to the usage
// middleware through the gin context. A query or mutation sent over a
// WebSocket has no gin context, so it is recorded here; subscriptions are
// recorded when they end.
func observeGraphQLResponse(tracker *middleware.UsageTracker) graphql.ResponseMiddleware {
	return func(ctx context.Context, next graphql.ResponseHandler) *graphql.Response {
		start := time.Now()
		resp := next(ctx)
		if resp != nil {
			if ginCtx, ok := ctx.Value(ctxkeys.KeyGinContext).(*gin.Context); ok && ginCtx != nil {
				ginCtx.Set(string(ctxkeys.KeyGraphQLErrorCount), len(resp.Errors))
				ginCtx.Set(string(ctxkeys.KeyGraphQLErrorClasses), gatewayerrors.ErrorClasses(resp.Errors))
				if graphql.HasOperationContext(ctx) {
					if opCtx := graphql.GetOperationContext(ctx); opCtx.Operation != nil {
						ginCtx.Set(string(ctxkeys.KeyGraphQLOperationType), string(opCtx.Operation.Operation))
						ginCtx.Set(string(ctxkeys.KeyGraphQLOperationName), opCtx.Operation.Name)
						ginCtx.Set(string(ctxkeys.KeyGraphQLRootFields), middleware.GraphQLRootFields(ctx))
					}
				}
				if stats := extension.GetComplexityStats(ctx); stats != nil {
					ginCtx.Set(string(ctxkeys.KeyGraphQLComplexity), stats.Complexity)
				}
			} else {
				recordWebsocketOperation(ctx, tracker, start, resp)
			}
		}
		return resp
	}
}

func recordWebsocketOperation(ctx context.Context, tracker *middleware.UsageTracker, start time.Time, resp *graphql.Response) {
	if tracker == nil || middleware.IsDemoMode(ctx) {
		return
	}
	opType, opName := "unknown", ""
	if graphql.HasOperationContext(ctx) {
		if opCtx := graphql.GetOperationContext(ctx); opCtx.Operation != nil {
			if opCtx.Operation.Operation == ast.Subscription {
				return
			}
			opType, opName = string(opCtx.Operation.Operation), opCtx.Operation.Name
		}
	}
	var complexity uint32
	if stats := extension.GetComplexityStats(ctx); stats != nil {
		complexity = uint32(stats.Complexity)
	}
	tenantID, authType, userID, tokenHash := extractUsageContext(ctx)
	tracker.Record(start, tenantID, authType, opType, opName, middleware.GraphQLRootFields(ctx), userID, tokenHash,
		uint64(time.Since(start).Milliseconds()), complexity, false, uint32(len(resp.Errors)), gatewayerrors.ErrorClasses(resp.Errors))
}

func extractUsageContext(ctx context.Context) (tenantID, authType, userID string, tokenHash uint64) {
	tenantID = ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		tenantID = tenants.AnonymousTenantID.String()
	}
	authType = ctxkeys.GetAuthType(ctx)
	if authType == "" {
		authType = "anonymous"
	}
	userID = ctxkeys.GetUserID(ctx)
	if v := ctx.Value(ctxkeys.KeyAPITokenHash); v != nil {
		switch t := v.(type) {
		case uint64:
			tokenHash = t
		case uint32:
			tokenHash = uint64(t)
		case int64:
			if t > 0 {
				tokenHash = uint64(t)
			}
		case int:
			if t > 0 {
				tokenHash = uint64(t)
			}
		}
	}
	return tenantID, authType, userID, tokenHash
}

type skillFiles struct {
	skillMD     []byte
	skillJSON   []byte
	heartbeatMD []byte
	mcpJSON     []byte
	securityTxt []byte
	llmsTxt     []byte
	robotsTxt   []byte
	didJSON     []byte
	oauthPRM    []byte
}

// loadSkillFiles finds the agent discovery files. configuredDir (SKILL_FILES_DIR)
// is checked before the built-in candidates; gasWalletAddress is substituted
// into did.json. A file that names an address the deployment did not configure
// is left out, so its route answers 404.
func loadSkillFiles(logger logging.Logger, configuredDir, gasWalletAddress string, addresses discoveryAddresses) skillFiles {
	candidates := []string{}
	if explicitDir := strings.TrimSpace(configuredDir); explicitDir != "" {
		candidates = append(candidates, explicitDir)
	}
	candidates = append(candidates, ".", "/app", "docs/skills", "../docs/skills")

	var dir string
	for _, candidate := range candidates {
		if _, err := os.Stat(filepath.Join(candidate, "SKILL.md")); err == nil {
			if _, err := os.Stat(filepath.Join(candidate, "skill.json")); err == nil {
				dir = candidate
				break
			}
		}
	}

	if dir == "" {
		logger.WithField("candidates", strings.Join(candidates, ", ")).Warn("skill files not found in any candidate directory")
		return skillFiles{}
	}

	readFile := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			logger.WithError(err).WithField("path", filepath.Join(dir, name)).Warn(name + " not found")
			return nil
		}
		localized, err := addresses.localize(string(data))
		if err != nil {
			logger.WithError(err).WithField("path", filepath.Join(dir, name)).Warn(name + " not served: it needs a public address of this deployment")
			return nil
		}
		return []byte(localized)
	}

	sf := skillFiles{
		skillMD:     readFile("SKILL.md"),
		skillJSON:   readFile("skill.json"),
		heartbeatMD: readFile("heartbeat.md"),
		mcpJSON:     readFile("mcp.json"),
		securityTxt: readFile("security.txt"),
		llmsTxt:     readFile("llms.txt"),
		robotsTxt:   readFile("robots.txt"),
		didJSON:     readFile("did.json"),
		oauthPRM:    readFile("oauth-protected-resource.json"),
	}

	if sf.didJSON != nil {
		if addr := strings.TrimSpace(gasWalletAddress); addr != "" {
			sf.didJSON = bytes.ReplaceAll(sf.didJSON, []byte("{{X402_GAS_WALLET_ADDRESS}}"), []byte(addr))
		} else {
			var doc map[string]interface{}
			if err := json.Unmarshal(sf.didJSON, &doc); err == nil {
				delete(doc, "verificationMethod")
				if stripped, err := json.MarshalIndent(doc, "", "  "); err == nil {
					sf.didJSON = stripped
				}
			}
		}
	}

	return sf
}

func isIntrospectionOperation(op *ast.OperationDefinition) bool {
	if op == nil || len(op.SelectionSet) == 0 {
		return false
	}
	for _, sel := range op.SelectionSet {
		field, ok := sel.(*ast.Field)
		if !ok || !strings.HasPrefix(field.Name, "__") {
			return false
		}
	}
	return true
}

// installQueryLimits bounds what one GraphQL operation may cost before any
// resolver runs: the document's token count, its selections with fragments
// expanded, the scalar-free complexity limit, and the selection depth limit.
// Zero disables the complexity or depth limit; the other two always apply.
// Introspection is exempt from the complexity and depth limits; gqlparser's
// MaxIntrospectionDepth validation rule bounds how often it may re-enter a
// type's fields.
func installQueryLimits(gqlHandler *handler.Server, complexityLimit, maxDepth int, logger logging.Logger) {
	// The parser stops at the token limit, so neither parsing nor validation
	// (whose overlapping-fields rule is quadratic in repeated fields) ever
	// sees a larger document.
	gqlHandler.SetParserTokenLimit(middleware.MaxGraphQLQueryTokens)

	// Validation and complexity walk every fragment spread, so the expanded
	// size is bounded before either runs.
	gqlHandler.Use(middleware.GraphQLSelectionLimit{})

	// Enable introspection for developer API explorer
	gqlHandler.Use(extension.Introspection{})

	// Add query complexity limit to prevent expensive queries. Cost is computed with
	// scalar/enum leaves valued at zero, so it reflects object structure and per-row
	// fetch work rather than how many cheap scalars a row projects (see graph package).
	if complexityLimit > 0 {
		gqlHandler.Use(&graph.ScalarFreeComplexityLimit{
			Func: func(_ context.Context, opCtx *graphql.OperationContext) int {
				if isIntrospectionOperation(opCtx.Operation) {
					return math.MaxInt
				}
				return complexityLimit
			},
		})
		logger.WithField("limit", complexityLimit).Info("GraphQL complexity limit enabled")
	}

	// Add query depth limit to prevent deeply nested queries
	if maxDepth > 0 {
		gqlHandler.AroundOperations(queryDepthLimit(maxDepth))
		logger.WithField("max_depth", maxDepth).Info("GraphQL depth limit enabled")
	}
}

func queryDepthLimit(maxDepth int) graphql.OperationMiddleware {
	return func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		if maxDepth <= 0 || !graphql.HasOperationContext(ctx) {
			return next(ctx)
		}
		opCtx := graphql.GetOperationContext(ctx)
		if opCtx.Doc == nil || isIntrospectionOperation(opCtx.Operation) {
			return next(ctx)
		}
		depth := calculateQueryDepth(opCtx.Doc.Operations, opCtx.Doc.Fragments)
		if depth > maxDepth {
			return middleware.TerminalGraphQLError(ctx, fmt.Sprintf("query exceeds maximum depth of %d (got %d)", maxDepth, depth), "")
		}
		return next(ctx)
	}
}

func recoverOperation(ctx context.Context, next graphql.OperationHandler, logger logging.Logger) (handler graphql.ResponseHandler) {
	defer func() {
		if r := recover(); r != nil {
			logger.WithFields(logging.Fields{
				"panic":      r,
				"stacktrace": string(debug.Stack()),
			}).Error("Panic recovered in GraphQL operation")
			handler = middleware.TerminalGraphQLError(ctx, "internal error", "")
		}
	}()
	return next(ctx)
}

// calculateQueryDepth walks the GraphQL AST and returns the maximum selection depth.
// Depth is counted from field selections (not from operation root).
func calculateQueryDepth(operations ast.OperationList, fragments ast.FragmentDefinitionList) int {
	maxDepth := 0
	fragmentIndex := map[string]*ast.FragmentDefinition{}
	for _, fragment := range fragments {
		fragmentIndex[fragment.Name] = fragment
	}
	for _, op := range operations {
		if d := selectionSetDepth(op.SelectionSet, fragmentIndex, map[string]bool{}); d > maxDepth {
			maxDepth = d
		}
	}
	return maxDepth
}

func selectionSetDepth(set ast.SelectionSet, fragments map[string]*ast.FragmentDefinition, visited map[string]bool) int {
	maxDepth := 0
	for _, sel := range set {
		var childDepth int
		switch s := sel.(type) {
		case *ast.Field:
			if s.SelectionSet != nil {
				childDepth = 1 + selectionSetDepth(s.SelectionSet, fragments, visited)
			} else {
				childDepth = 1
			}
		case *ast.InlineFragment:
			childDepth = selectionSetDepth(s.SelectionSet, fragments, visited)
		case *ast.FragmentSpread:
			if visited[s.Name] {
				childDepth = 0
				break
			}
			fragment, ok := fragments[s.Name]
			if !ok {
				childDepth = 0
				break
			}
			visited[s.Name] = true
			childDepth = selectionSetDepth(fragment.SelectionSet, fragments, visited)
			delete(visited, s.Name)
		}
		if childDepth > maxDepth {
			maxDepth = childDepth
		}
	}
	return maxDepth
}
