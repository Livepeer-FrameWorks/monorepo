package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"frameworks/api_balancing/internal/abuse"
	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/balancer"
	foghornconfig "frameworks/api_balancing/internal/config"
	"frameworks/api_balancing/internal/configseedackoutbox"
	"frameworks/api_balancing/internal/control"
	foghornmigrations "frameworks/api_balancing/internal/datamigrations"
	"frameworks/api_balancing/internal/domainevents"
	"frameworks/api_balancing/internal/federation"
	foghorngrpc "frameworks/api_balancing/internal/grpc"
	"frameworks/api_balancing/internal/handlers"
	"frameworks/api_balancing/internal/identity"
	"frameworks/api_balancing/internal/jobs"
	"frameworks/api_balancing/internal/managedplacementoutbox"
	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"frameworks/api_balancing/internal/orchestrator"
	"frameworks/api_balancing/internal/pushstatusoutbox"
	"frameworks/api_balancing/internal/signingkeyuseoutbox"
	"frameworks/api_balancing/internal/state"
	"frameworks/api_balancing/internal/storage"
	"frameworks/api_balancing/internal/tenanterasure"
	"frameworks/api_balancing/internal/triggers"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklistcache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	erasureclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/erasure"
	foghornpool "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	navclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/navigator"
	purserclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/config"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/electedjob"
	eventsoutbox "github.com/Livepeer-FrameWorks/monorepo/pkg/events/outbox"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mediakeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/monitoring"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/qmbootstrap"
	pkgredis "github.com/Livepeer-FrameWorks/monorepo/pkg/redis"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/sessionrevocations"
	revocationkafka "github.com/Livepeer-FrameWorks/monorepo/pkg/sessionrevocations/kafkasource"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/version"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type clientState struct {
	mu               sync.RWMutex
	quartermasterOK  bool
	quartermasterErr error
	commodoreOK      bool
	commodoreErr     error
}

type cacheMetricVectors struct {
	hits   *prometheus.CounterVec
	misses *prometheus.CounterVec
	stale  *prometheus.CounterVec
	stores *prometheus.CounterVec
	errors *prometheus.CounterVec
}

// federationFoghornPoolConfig dials peer cells with this Foghorn's own
// internal leaf as its client certificate, which is how a peer authenticates
// the cluster id this cell's PeerChannel claims.
func federationFoghornPoolConfig(serviceToken string, logger logging.Logger, allowInsecure bool, caCertFile, serverName, certFile, keyFile string) foghornpool.PoolConfig {
	return foghornpool.PoolConfig{
		ServiceToken:   serviceToken,
		Timeout:        federation.BulkListTimeout,
		Logger:         logger,
		AllowInsecure:  allowInsecure,
		CACertFile:     caCertFile,
		ServerName:     serverName,
		ClientCertFile: certFile,
		ClientKeyFile:  keyFile,
	}
}

// federationIdentityMaterialError reports what a federating Foghorn lacks.
// Peers admit a PeerChannel only from a caller whose internal-CA leaf names a
// node serving the claimed cluster, so this Foghorn needs that leaf to dial
// them and the CA to verify theirs, whatever GRPC_ALLOW_INSECURE says.
func federationIdentityMaterialError(caPath, certPath, keyPath string) error {
	var missing []string
	for _, setting := range []struct{ name, value string }{
		{"GRPC_TLS_CA_PATH", caPath},
		{"GRPC_TLS_CERT_PATH", certPath},
		{"GRPC_TLS_KEY_PATH", keyPath},
	} {
		if strings.TrimSpace(setting.value) == "" {
			missing = append(missing, setting.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	return nil
}

// newServiceCache binds cache activity to a fixed namespace. Cache hooks
// receive the full lookup key, which can be a publishing credential or client
// address and must never become a Prometheus label.
func newServiceCache(namespace string, ttl, swr, negTTL time.Duration, maxEntries int, metrics cacheMetricVectors) *cache.Cache {
	return cache.New(cache.Options{
		TTL:                  ttl,
		StaleWhileRevalidate: swr,
		NegativeTTL:          negTTL,
		MaxEntries:           maxEntries,
	}, cache.MetricsHooks{
		OnHit:   func(map[string]string) { metrics.hits.WithLabelValues(namespace).Inc() },
		OnMiss:  func(map[string]string) { metrics.misses.WithLabelValues(namespace).Inc() },
		OnStale: func(map[string]string) { metrics.stale.WithLabelValues(namespace).Inc() },
		OnStore: func(labels map[string]string) { metrics.stores.WithLabelValues(namespace, labels["ok"]).Inc() },
		OnError: func(map[string]string) { metrics.errors.WithLabelValues(namespace).Inc() },
	})
}

var releaseReconcilerOnce sync.Once
var releaseReconcilerClient atomic.Pointer[qmclient.GRPCClient]

func (cs *clientState) setQuartermaster(ok bool, err error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.quartermasterOK = ok
	cs.quartermasterErr = err
}

func (cs *clientState) setCommodore(ok bool, err error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.commodoreOK = ok
	cs.commodoreErr = err
}

func (cs *clientState) quartermasterStatus() (bool, error) {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.quartermasterOK, cs.quartermasterErr
}

func (cs *clientState) commodoreStatus() (bool, error) {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.commodoreOK, cs.commodoreErr
}

// localBackendFingerprint returns the fingerprint of this cell's currently-configured local S3 store, so the cleaner
// can fail closed when a recorded backend_id no longer matches (a repoint). Empty when no local S3 is wired or its
// concrete type exposes no descriptor. An empty fingerprint does NOT disable the guard: cleanup treats a recorded
// non-empty backend_id with an empty local fingerprint as an unproven match and fails closed (only a NULL/empty
// recorded id routes to the current store).
func localBackendFingerprint(s3 artifacts.S3Client) string {
	bd, ok := s3.(interface {
		BackendDescriptor() (bucket, endpoint, region, prefix string)
	})
	if !ok {
		return ""
	}
	bucket, endpoint, region, prefix := bd.BackendDescriptor()
	return control.BackendFingerprint("s3", bucket, endpoint, region, prefix)
}

// buildFirstBootBackendAuthority assembles the first-boot authority from Quartermaster, which owns the full
// immutable descriptor tuple (bucket/endpoint/region/prefix). It is only consequential on a first boot of an
// established cluster; EstablishOrEnforceLocalBackend ignores it once an identity exists. Quartermaster is the sole source
// of the authority — no serving component is consulted — so establishment never depends on another service being ready and
// has no boot-ordering coupling. QM unreachable / no client → Established+!Complete (first boot fails closed). QM
// descriptor empty → Established+!Complete as well: Foghorn does not establish an identity from its own env, so an
// S3-enabled cell with no QM descriptor FAILS CLOSED until desired-state bootstrap establishes the descriptor in QM.
// QM descriptor set → established + complete.
// liveAbuseStreams lists the live streams the abuse evaluator reads, with
// viewers summed across every node serving each stream.
func liveAbuseStreams() []abuse.LiveStream {
	var out []abuse.LiveStream
	for _, s := range state.DefaultManager().GetAllStreamStates() {
		if s == nil || s.Status != "live" {
			continue
		}
		out = append(out, abuse.LiveStream{
			TenantID: s.TenantID, StreamID: s.StreamID, PlaybackID: s.PlaybackID, StreamName: s.StreamName, Viewers: s.Viewers,
		})
	}
	return out
}

func buildFirstBootBackendAuthority(qmClient *qmclient.GRPCClient, clusterID string, logger logging.Logger) control.LocalBackendAuthority {
	if qmClient == nil {
		logger.Warn("No Quartermaster client wired; a first boot cannot prove the existing backend and will fail closed")
		return control.LocalBackendAuthority{Established: true}
	}
	qmCtx, qmCancel := context.WithTimeout(context.Background(), 5*time.Second)
	cr, qErr := qmClient.GetCluster(qmCtx, clusterID)
	qmCancel()
	if qErr != nil {
		logger.WithError(qErr).Warn("Quartermaster unreachable for first-boot backend establishment; a first boot will fail closed until it is reachable")
		return control.LocalBackendAuthority{Established: true}
	}
	cl := cr.GetCluster()
	if cl == nil || strings.TrimSpace(cl.GetS3Bucket()) == "" {
		// Quartermaster has NO descriptor for this cell. Because this Foghorn reached here it HAS S3 configured (the
		// caller only builds the authority when S3 is enabled), and Quartermaster is the sole authority — Foghorn does
		// not establish an identity from its own env. Return Established (so the incomplete-descriptor guard fails the
		// boot closed) rather than committing from env: desired-state bootstrap must establish the descriptor in
		// Quartermaster first.
		logger.WithField("cluster_id", clusterID).Warn("Quartermaster has no S3 descriptor for this S3-enabled cell; first boot fails closed until desired-state bootstrap establishes it")
		return control.LocalBackendAuthority{Established: true}
	}
	if !cl.GetS3PrefixPresent() {
		// The descriptor has a bucket but its s3_prefix is NULL (unset). The tuple is INCOMPLETE: a COALESCE'd empty
		// prefix is not proof the real prefix is empty. Established-but-incomplete → first boot FAILS CLOSED until the
		// prefix is set by desired-state bootstrap, so Foghorn never commits an identity from an unset prefix.
		logger.WithField("cluster_id", clusterID).Warn("Quartermaster descriptor has a bucket but s3_prefix is unset (NULL); first boot fails closed until desired-state bootstrap establishes the complete descriptor")
		return control.LocalBackendAuthority{Established: true}
	}
	return control.LocalBackendAuthority{
		Established: true,
		Complete:    true,
		Bucket:      cl.GetS3Bucket(),
		Endpoint:    cl.GetS3Endpoint(),
		Region:      cl.GetS3Region(),
		Prefix:      cl.GetS3Prefix(),
	}
}

// sentinelRetry bounds the readiness-sentinel writes.
type sentinelRetry struct {
	refusals       int // refused writes after which the start fails
	attemptTimeout time.Duration
	backoff        time.Duration // wait before the second attempt; doubles up to backoffMax
	backoffMax     time.Duration
}

var defaultSentinelRetry = sentinelRetry{refusals: 5, attemptTimeout: 5 * time.Second, backoff: 2 * time.Second, backoffMax: time.Minute}

// sentinelWriter is the write subset used to establish the readiness sentinel (satisfied by *storage.S3Client).
type sentinelWriter interface {
	PutObject(ctx context.Context, key string, body []byte, contentType string) error
}

// establishReadinessSentinel writes mediakeys.ReadinessSentinelKey, the object Chandler reads to prove it can serve
// from the store. A store that refuses the write (credentials or bucket of this instance) fails the start after
// retry.refusals attempts. A store that is slow or unreachable does not: routing viewers and admitting
// publishers need no object store, so the start goes on and the write is retried until it succeeds or ctx ends.
// The write is idempotent, and PutObject prepends the cell prefix, matching Chandler's read path.
func establishReadinessSentinel(ctx context.Context, w sentinelWriter, retry sentinelRetry, logger logging.Logger) error {
	for attempt := 1; ; attempt++ {
		err := writeReadinessSentinel(ctx, w, retry.attemptTimeout)
		if err == nil {
			return nil
		}
		if !mediakeys.StoreRefused(err) {
			logger.WithError(err).Warn("Object store does not answer the Chandler readiness sentinel write; starting and retrying in the background")
			go retryReadinessSentinel(ctx, w, retry, logger)
			return nil
		}
		if attempt >= retry.refusals {
			return fmt.Errorf("object store refused the readiness sentinel %d times: %w", attempt, err)
		}
		logger.WithError(err).WithField("attempt", attempt).Warn("Object store refused the Chandler readiness sentinel write; retrying")
		if !retry.wait(ctx) {
			return ctx.Err()
		}
	}
}

func retryReadinessSentinel(ctx context.Context, w sentinelWriter, retry sentinelRetry, logger logging.Logger) {
	started := time.Now()
	for retry.wait(ctx) {
		err := writeReadinessSentinel(ctx, w, retry.attemptTimeout)
		if err == nil {
			logger.WithField("after", time.Since(started).Round(time.Second).String()).Info("Chandler readiness sentinel written")
			return
		}
		if ctx.Err() != nil {
			return
		}
		logger.WithError(err).WithField("refused", mediakeys.StoreRefused(err)).Warn("Chandler readiness sentinel still not written; retrying")
	}
}

func writeReadinessSentinel(ctx context.Context, w sentinelWriter, timeout time.Duration) error {
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return w.PutObject(attemptCtx, mediakeys.ReadinessSentinelKey, []byte("ready\n"), "text/plain")
}

// wait waits the current backoff, doubles it up to backoffMax, and reports false once ctx ended.
func (r *sentinelRetry) wait(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(r.backoff):
	}
	r.backoff = min(r.backoff*2, r.backoffMax)
	return true
}

// clusterPeerBacking is the subset of a Quartermaster cluster-peer descriptor needed to derive an S3 backing.
// *cluster_peer.TenantClusterPeer satisfies it; the interface keeps backingFromPeer unit-testable without a full proto.
type clusterPeerBacking interface {
	GetS3Bucket() string
	GetS3Endpoint() string
	GetS3Region() string
	GetS3Prefix() string
	GetS3PrefixPresent() bool
}

// backingFromPeer derives a federation S3 backing from a cluster-peer descriptor, FAILING CLOSED on an incomplete
// one. A peer with no bucket, or a bucket but an incomplete (NULL) prefix, has no usable identity: its collapsed empty
// prefix could false-match a local empty prefix and mint to the wrong keyspace, so it reports (zero, false) and the
// resolver never local-mints against it. Only a fully-adopted descriptor (bucket + present prefix) yields a backing.
func backingFromPeer(peer clusterPeerBacking) (federation.S3Backing, bool) {
	bucket := peer.GetS3Bucket()
	if bucket == "" {
		return federation.S3Backing{}, false
	}
	if !peer.GetS3PrefixPresent() {
		return federation.S3Backing{}, false
	}
	return federation.S3Backing{
		Bucket:   bucket,
		Endpoint: peer.GetS3Endpoint(),
		Region:   peer.GetS3Region(),
		Prefix:   peer.GetS3Prefix(),
	}, true
}

func main() {
	if version.HandleCLI() {
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "data-migrations" {
		logger := logging.NewLoggerWithService("foghorn")
		config.LoadEnv(logger)
		migrationsCfg, cfgErr := config.Load[appconfig.FoghornDataMigrations](config.Options{Service: "foghorn", Logger: logger})
		if cfgErr != nil {
			logger.WithError(cfgErr).Fatal("Invalid configuration")
		}
		foghornmigrations.Register()
		dbConfig := database.DefaultConfig()
		dbConfig.ServiceName = "foghorn"
		dbConfig.URL = migrationsCfg.DatabaseURL
		err := datamigrate.HandleArgv(context.Background(), func() (*sql.DB, error) {
			return database.Connect(dbConfig, logger)
		}, os.Stdout, os.Args[1:])
		if err != nil && !errors.Is(err, datamigrate.ErrNotDataMigrationsCommand) {
			logger.WithError(err).Fatal("Data migration command failed")
		}
		return
	}

	// Initialize logger
	logger := logging.NewLoggerWithService("foghorn")
	state.SetLogger(logger)

	// Load environment variables
	config.LoadEnv(logger)
	configOptions := config.Options{Service: "foghorn", Logger: logger}
	cfg, err := config.Load[appconfig.Foghorn](configOptions)
	if err != nil {
		logger.WithError(err).Fatal("Invalid configuration")
	}
	cfg.ApplyLogLevel(logger)
	metadataPolicy, err := middleware.ParseMetadataPolicy(cfg.MetadataPolicy)
	if err != nil {
		logger.WithError(err).Fatal("Invalid configuration")
	}
	liveConfig := config.NewLive(cfg, configOptions)
	refusal.Use(func() refusal.Settings {
		current := liveConfig.Get()
		return current.RefusalSettings(current.SupportEmail)
	})
	// Internal packages read use-time settings through appconfig.Current, so
	// they follow the SIGHUP reload that server.Run applies to liveConfig.
	appconfig.Install(liveConfig.Get)
	state.SetRestartReconnectWindowSeconds(cfg.RestartReconnectWindowSeconds)
	if encryptionErr := control.ConfigureAdmissionEffectEncryption(cfg.StateEncryptionKey); encryptionErr != nil {
		logger.WithError(encryptionErr).Fatal("Foghorn durable state encryption is unavailable")
	}
	foghornCfg := foghornconfig.New(cfg)
	control.SetLocalClusterID(foghornCfg.ClusterID)
	controlCellID := cfg.ControlCellID()
	control.SetLocalControlCellID(controlCellID)

	// Explicit platform-shared edge clusters: only on these may a tenantless node serve arbitrary tenants'
	// durable bytes (control.nodeMayServeTenant). Comma-separated cluster IDs. This is the operator-declared
	// source; the canonical Quartermaster is_platform_official set is loaded separately below. Unset here ⇒
	// only Quartermaster-official clusters qualify; if both are empty, tenantless nodes serve nothing.
	for _, c := range cfg.PlatformSharedClusters {
		control.AddPlatformSharedCluster(c)
	}

	// Storage base path for local-path reconstruction (DVR dispatch) when node
	// has no StorageLocal. Must match Helmsman's HELMSMAN_STORAGE_LOCAL_PATH;
	// appconfig.Foghorn.Validate rejects a relative path.
	if storageBase := cfg.DefaultStorageBase; storageBase != "" {
		control.SetDefaultStorageBase(storageBase)
		logger.WithField("storage_base", storageBase).Info("Using custom default storage base")
	}

	logger.WithField("service", "foghorn").Info("Starting Foghorn Load Balancer")

	// Service token for service-to-service authentication
	serviceToken := cfg.ServiceToken

	// Connect to database. db serves request paths (publisher admission,
	// playback routing, node control, federation); bgDB serves periodic jobs,
	// outbox drains, and recovery loops; liveDB serves the thumbnails of live
	// streams; inventoryDB serves node inventory persistence. Work that holds every connection of one pool cannot make
	// another pool's callers wait.
	dbConfig, bgDBConfig, inventoryDBConfig := database.BulkheadConfigs()
	liveDBConfig := database.LivePoolConfig()
	for _, poolCfg := range []*database.Config{&dbConfig, &bgDBConfig, &liveDBConfig, &inventoryDBConfig} {
		poolCfg.ServiceName = "foghorn"
		poolCfg.URL = cfg.DatabaseURL
	}
	db := database.MustConnect(dbConfig, logger)
	defer db.Close()
	bgDB := database.MustConnect(bgDBConfig, logger)
	defer bgDB.Close()
	liveDB := database.MustConnect(liveDBConfig, logger)
	defer liveDB.Close()
	inventoryDB := database.MustConnect(inventoryDBConfig, logger)
	defer inventoryDB.Close()
	migrationCtx, stopMigrations := context.WithCancel(context.Background())
	defer stopMigrations()
	go foghornmigrations.RunBackground(migrationCtx, bgDB, logger)
	control.SetDB(db)
	defer control.SetDB(nil)
	control.SetBackgroundDB(bgDB)
	defer control.SetBackgroundDB(nil)
	control.SetLiveDB(liveDB)
	defer control.SetLiveDB(nil)
	control.SetInventoryDB(inventoryDB)
	defer control.SetInventoryDB(nil)

	// Create load balancer instance
	lb := balancer.NewLoadBalancer(logger)
	lb.SetClusterAccessAuthorizer(control.ClusterAccessibleForTenant)
	lb.SetClusterServeAuthorizer(control.ClusterServeAccessibleForScope)
	relayReady := false
	// A Sentinel topology is the HA deployment shape; a replica configured
	// with it must run the shared-state relay rather than degrade silently.
	haRequired := foghornCfg.Redis.Mode == pkgredis.ModeSentinel

	instanceID := cfg.InstanceID
	if instanceID == "" {
		instanceID = fmt.Sprintf("foghorn-%d", time.Now().UnixNano())
		if foghornCfg.Redis.Mode != "" || foghornCfg.RedisURL != "" {
			logger.Warn("FOGHORN_INSTANCE_ID not set but Redis is configured — ephemeral ID will not persist across restarts, breaking HA state sync and leader election")
		}
	}

	redisClient, redisErr := connectConfiguredRedis(context.Background(), foghornCfg.Redis, foghornCfg.RedisURL, pkgredis.NewUniversalClient, pkgredis.NewClientFromURL, redisConnectAttempts, redisConnectMaxBackoff, logger)
	if redisErr != nil {
		logger.WithError(redisErr).Fatal("Configured Redis is unreachable")
	}
	var redisStore *state.RedisStateStore
	if redisClient != nil {
		redisStore = state.NewRedisStateStore(redisClient, foghornCfg.ClusterID)
		if err := state.DefaultManager().EnableRedisSync(context.Background(), redisStore, instanceID, logger); err != nil {
			logger.WithError(err).Warn("Failed to enable redis state synchronization")
		}
		// Viewer-capacity leases are shared through Redis so USER_NEW and
		// USER_END may land on different replicas. Publisher capacity is
		// authoritative in PostgreSQL ingest sessions, not this cache.
		state.DefaultTenantCapacity().EnableRedisSync(redisClient, foghornCfg.ClusterID)
	}

	// Balancer weights apply only when every weight is positive.
	if cfg.CPUWeight > 0 && cfg.RAMWeight > 0 && cfg.BandwidthWeight > 0 && cfg.GeoWeight > 0 && cfg.StreamBonus > 0 {
		lb.SetWeights(uint64(cfg.CPUWeight), uint64(cfg.RAMWeight), uint64(cfg.BandwidthWeight), uint64(cfg.GeoWeight), uint64(cfg.StreamBonus))
	}

	// Setup monitoring
	healthChecker := monitoring.NewHealthChecker("foghorn", version.Version)
	metricsCollector := monitoring.NewMetricsCollector("foghorn", version.Version, version.GitCommit)
	if redisClient != nil {
		redisConnected := metricsCollector.NewGauge("redis_connected", "Whether this Foghorn can reach its cell's Redis (1) or not (0)", nil).WithLabelValues()
		go runRedisConnectivityGauge(context.Background(), redisClient, redisConnected)
	}
	clients := &clientState{}
	clientStatusGauge := metricsCollector.NewGauge(
		"control_plane_client_status",
		"Control plane client availability (1=ok, 0=unavailable)",
		[]string{"client"},
	)
	clientReconnects := metricsCollector.NewCounter(
		"control_plane_client_reconnect_total",
		"Control plane client reconnect attempts",
		[]string{"client", "status"},
	)

	// Add health checks
	healthChecker.AddCheck("database", monitoring.DatabaseHealthCheck(db))
	healthChecker.AddCheck("database_background", monitoring.DatabaseHealthCheck(bgDB))
	healthChecker.AddCheck("database_live", monitoring.DatabaseHealthCheck(liveDB))
	healthChecker.AddCheck("database_inventory", monitoring.DatabaseHealthCheck(inventoryDB))
	if redisClient != nil {
		healthChecker.AddCheck("redis", redisHealthCheck(redisClient))
	}
	healthChecker.AddCheck("config", monitoring.ConfigurationHealthCheck(map[string]string{
		"DATABASE_URL": cfg.DatabaseURL,
	}))
	healthChecker.AddCheck("state_rehydrate", func() monitoring.CheckResult {
		at, errMsg := state.DefaultManager().RehydrateStatus()
		if errMsg != "" {
			return monitoring.CheckResult{
				Status:  "unhealthy",
				Message: fmt.Sprintf("last rehydrate error: %s", errMsg),
				Latency: time.Since(at).String(),
			}
		}
		if at.IsZero() {
			return monitoring.CheckResult{
				Status:  "healthy",
				Message: "rehydrate not yet run",
			}
		}
		return monitoring.CheckResult{
			Status:  "healthy",
			Message: "rehydrate ok",
			Latency: time.Since(at).String(),
		}
	})
	healthChecker.AddCheck("ha_relay", func() monitoring.CheckResult {
		return relayHealthResult(relayReady, haRequired)
	})
	healthChecker.AddCheck("quartermaster", func() monitoring.CheckResult {
		ok, err := clients.quartermasterStatus()
		if !ok {
			msg := "Quartermaster unavailable"
			if err != nil {
				msg = fmt.Sprintf("Quartermaster unavailable: %v", err)
			}
			return monitoring.CheckResult{
				Status:  monitoring.StatusDegraded,
				Message: msg,
			}
		}
		return monitoring.CheckResult{Status: monitoring.StatusHealthy}
	})
	healthChecker.AddCheck("commodore", func() monitoring.CheckResult {
		ok, err := clients.commodoreStatus()
		if !ok {
			msg := "Commodore unavailable"
			if err != nil {
				msg = fmt.Sprintf("Commodore unavailable: %v", err)
			}
			return monitoring.CheckResult{
				Status:  monitoring.StatusDegraded,
				Message: msg,
			}
		}
		return monitoring.CheckResult{Status: monitoring.StatusHealthy}
	})

	// Create custom load balancing metrics
	rollingUpgradeFallbacks := metricsCollector.NewCounter(
		"rolling_upgrade_fallbacks_total",
		"Compatibility fallbacks used for absent optional fields during a rolling control-plane upgrade",
		[]string{"contract"},
	)
	metrics := &handlers.FoghornMetrics{
		// Distribution across nodes is derived from
		// rate(foghorn_routing_decisions_total{selected_node=...}[5m]) at query
		// time; a per-routing-decision gauge would go stale on nodes that stop
		// being selected.
		RoutingDecisions:      metricsCollector.NewCounter("routing_decisions_total", "Routing decisions made", []string{"algorithm", "selected_node"}),
		NodeSelectionDuration: metricsCollector.NewHistogram("node_selection_duration_seconds", "Node selection latency", []string{}, nil),
		SourceAuthorizationRejected: metricsCollector.NewCounter(
			"source_authorization_rejected_total",
			"Public node-bound source lookups rejected before origin disclosure, by reason",
			[]string{"reason"},
		),
		RollingUpgradeFallbacks: rollingUpgradeFallbacks,
		LivepeerAuthRejected: metricsCollector.NewCounter(
			"livepeer_auth_rejected_total",
			"Livepeer gateway auth-webhook rejections by reason",
			[]string{"reason"},
		),
		LivepeerAuthProfileNormalized: metricsCollector.NewCounter(
			"livepeer_auth_profile_normalized_total",
			"Accepted Livepeer auth requests whose observed profiles were normalized to canonical policy",
			nil,
		),
		StorageMint: metricsCollector.NewCounter(
			"storage_mint_total",
			"MintStorageURLs federation-handler outcomes by result",
			[]string{"result"},
		),
		RoutingEventsShed: metricsCollector.NewCounter(
			"routing_events_shed_total",
			"Routing telemetry never delivered to Decklog, by reason",
			[]string{"reason"},
		),
	}

	// Control-plane (HelmsmanControl) and data-plane (Decklog fan-out) observability
	admissionPayloadCrypto := metricsCollector.NewCounter(
		"admission_payload_crypto_total",
		"Durable admission push-target payload opens and legacy-to-v2 migrations",
		[]string{"format", "result"},
	)
	for _, format := range []string{"plaintext", "v1", "v2"} {
		for _, result := range []string{"opened", "migrated", "error"} {
			admissionPayloadCrypto.WithLabelValues(format, result).Add(0)
		}
	}
	artifactDeletionOutcomes := metricsCollector.NewCounter(
		"artifact_deletion_outcomes_total",
		"Node-copy point deletion database decisions",
		[]string{"outcome"},
	)
	for _, outcome := range []string{"applied", "fenced", "absent", "parent_missing", "error"} {
		artifactDeletionOutcomes.WithLabelValues(outcome).Add(0)
	}
	chaptersFailed := metricsCollector.NewCounter(
		"dvr_chapters_failed_total",
		"DVR chapters driven to a terminal failed state",
		[]string{"state"},
	)
	for _, state := range []string{control.ChapterStateFailedSourceMissing, control.ChapterStateFailedPermanent} {
		chaptersFailed.WithLabelValues(state).Add(0)
	}
	mediaIndexVerifications := metricsCollector.NewCounter(
		"media_index_verifications_total",
		"Stored media indexes read by the verifier, by whether they describe their media",
		[]string{"result"},
	)
	for _, result := range []string{"ok", control.StoredIndexUnreadable, control.StoredIndexDuration, control.StoredIndexIdentity} {
		mediaIndexVerifications.WithLabelValues(result).Add(0)
	}
	mediaIndexRepairs := metricsCollector.NewCounter(
		"media_index_repairs_total",
		"Bad stored media indexes the verifier retired and queued a rebuild for, failed to queue, or left after the attempt limit",
		[]string{"outcome"},
	)
	for _, outcome := range []string{"queued", "queue_failed", "exhausted"} {
		mediaIndexRepairs.WithLabelValues(outcome).Add(0)
	}
	control.SetMetrics(&control.ControlMetrics{
		MediaIndexVerifications:        mediaIndexVerifications,
		MediaIndexRepairs:              mediaIndexRepairs,
		MediaIndexProblems:             metricsCollector.NewGauge("media_index_problems", "Stored media indexes found not to describe their media, by whether a rebuild is still allowed", []string{"state"}),
		ChaptersFailed:                 chaptersFailed,
		ProcessingWaitingJobs:          metricsCollector.NewGauge("processing_waiting_jobs", "Processing jobs queued by capacity wait reason", []string{"reason"}),
		PublisherAdmissionDuration:     metricsCollector.NewHistogram("publisher_admission_duration_seconds", "Publisher admission phase duration including pool and lock waits", []string{"phase", "outcome"}, []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 3, 4, 8}),
		PublisherRecoveryOldestPending: metricsCollector.NewGauge("publisher_admission_recovery_oldest_pending_seconds", "Age of the oldest pending publisher recovery item, or zero when empty", []string{"queue"}),
		MistTriggers: metricsCollector.NewCounter(
			"control_mist_triggers_total",
			"MistTrigger messages received/processed over the HelmsmanControl stream",
			[]string{"trigger_type", "blocking", "status"},
		),
		PlaybackUnavailable: metricsCollector.NewCounter(
			"playback_unavailable_total",
			"Viewer triggers answered as unavailable, by the stage that failed",
			[]string{"trigger_type", "reason"},
		),
		ArtifactSyncOutcomes: metricsCollector.NewCounter(
			"artifact_sync_outcomes_total",
			"Artifact SyncComplete outcomes from Helmsman (success/failed/lost_local/dtsh_failed/artifact_deleted)",
			[]string{"outcome"},
		),
		ArtifactDeletionOutcomes: artifactDeletionOutcomes,
		MediaRequestCentralRPCs: metricsCollector.NewCounter(
			"media_request_central_rpcs_total",
			"Logical control-plane client invocations made beneath media request paths; internal retries are excluded",
			[]string{"path", "service", "method"},
		),
		NodeAdmissionEvents: metricsCollector.NewCounter(
			"node_admission_events_total",
			"Durable media-cell node admission operations by outcome",
			[]string{"operation", "result"},
		),
		AdmissionPayloadCrypto: admissionPayloadCrypto,
		RestreamReconcile: metricsCollector.NewCounter(
			"restream_reconcile_total",
			"Restream desired-state command delivery and correlated acknowledgement outcomes",
			[]string{"operation", "outcome"},
		),
		PullAdmissionMisses: metricsCollector.NewCounter("pull_admission_misses_total", "Playable direct pull buffers healed without a pending admission", nil),
		OfflineEffectDeadLetters: metricsCollector.NewCounter(
			"offline_effect_dead_letters_total",
			"Durable ingest-offline obligations retained after exhaustion or revived by a late acknowledgement",
			[]string{"outcome"},
		),
		StreamTranscodeDegraded: metricsCollector.NewCounter(
			"stream_transcode_degraded_total",
			"Transcode processes Mist replaced after a hard failure, by failed process type and stream kind",
			[]string{"failed_process_type", "stream_kind", "replaced"},
		),
		ProcessingResultsIgnored: metricsCollector.NewCounter(
			"processing_results_ignored_total",
			"Helmsman processing results Foghorn refused to apply, by reported status and reason",
			[]string{"status", "reason"},
		),
		LiveViewerNoPublisher: metricsCollector.NewCounter(
			"live_viewer_no_publisher_total",
			"Live viewer resolves refused because the stream has no present publisher, by path, source state and whether the refusal was logged",
			[]string{"path", "state", "logged"},
		),
	})
	go control.RunAdmissionEffectEncryptionMigration(context.Background(), logger)

	// Wire state metrics hooks
	stateWrites := metricsCollector.NewCounter("state_writes_total", "State write-through operations", []string{"entity", "op"})
	rehydrateDur := metricsCollector.NewHistogram("state_rehydrate_seconds", "State rehydrate duration", []string{"entity"}, nil)
	state.SetMetricsHooks(
		func(labels map[string]string) { stateWrites.WithLabelValues(labels["entity"], labels["op"]).Inc() },
		func(seconds float64, labels map[string]string) {
			rehydrateDur.WithLabelValues(labels["entity"]).Observe(seconds)
		},
	)
	inventorySnapshots := metricsCollector.NewCounter("node_inventory_snapshots_total", "Accepted node inventory snapshots by outcome", []string{"outcome"})
	inventoryWrites := metricsCollector.NewCounter("node_inventory_writes_total", "Durable node inventory writes by kind and result", []string{"kind", "result"})
	inventoryWriteDur := metricsCollector.NewHistogram("node_inventory_write_duration_seconds", "Durable node inventory write duration", []string{"kind"},
		[]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 45})
	inventoryPending := metricsCollector.NewGauge("node_inventory_pending_nodes", "Nodes with an inventory snapshot waiting for a durable write", nil)
	inventoryPresenceAge := metricsCollector.NewGauge("node_inventory_presence_age_seconds", "Age of the oldest presence refresh among still-reporting nodes", nil)
	for _, outcome := range []string{state.InventorySnapshotUnchanged, state.InventorySnapshotQueued, state.InventorySnapshotCoalesced} {
		inventorySnapshots.WithLabelValues(outcome).Add(0)
	}
	for _, kind := range []string{state.InventoryWriteFull, state.InventoryWriteDiff, state.InventoryWriteRefresh} {
		for _, result := range []string{state.InventoryResultOK, state.InventoryResultStale, state.InventoryResultFailed} {
			inventoryWrites.WithLabelValues(kind, result).Add(0)
		}
	}
	inventoryWrites.WithLabelValues(state.InventoryWriteRefresh, state.InventoryResultMismatch).Add(0)
	inventoryWrites.WithLabelValues(state.InventoryWriteWarm, state.InventoryResultOK).Add(0)
	inventoryWrites.WithLabelValues(state.InventoryWriteWarm, state.InventoryResultFailed).Add(0)
	state.SetInventoryWriterMetrics(state.InventoryWriterMetrics{
		Snapshot: func(outcome string) { inventorySnapshots.WithLabelValues(outcome).Inc() },
		Write: func(kind, result string, seconds float64) {
			inventoryWrites.WithLabelValues(kind, result).Inc()
			inventoryWriteDur.WithLabelValues(kind).Observe(seconds)
		},
		Pending:        func(nodes int) { inventoryPending.WithLabelValues().Set(float64(nodes)) },
		OldestPresence: func(seconds float64) { inventoryPresenceAge.WithLabelValues().Set(seconds) },
	})

	// Cache metrics and factory
	cacheHits := metricsCollector.NewCounter("cache_hits_total", "Cache hits", []string{"cache"})
	cacheMiss := metricsCollector.NewCounter("cache_misses_total", "Cache misses", []string{"cache"})
	cacheStale := metricsCollector.NewCounter("cache_stale_total", "Cache stale served", []string{"cache"})
	cacheStore := metricsCollector.NewCounter("cache_store_total", "Cache stores", []string{"cache", "ok"})
	cacheError := metricsCollector.NewCounter("cache_errors_total", "Cache load errors", []string{"cache"})

	cacheMetrics := cacheMetricVectors{
		hits: cacheHits, misses: cacheMiss, stale: cacheStale,
		stores: cacheStore, errors: cacheError,
	}

	// Register DB connection-pool stats (open/in-use/idle gauges +
	// wait_count/wait_duration counters) sourced from db.Stats() at
	// scrape time.
	metricsCollector.RegisterDBStats(
		monitoring.DBPool{Name: monitoring.DBPoolForeground, DB: db},
		monitoring.DBPool{Name: monitoring.DBPoolBackground, DB: bgDB},
		monitoring.DBPool{Name: monitoring.DBPoolLive, DB: liveDB},
		monitoring.DBPool{Name: monitoring.DBPoolInventory, DB: inventoryDB},
	)

	// --- Initialize Clients (Lifted from Handlers) ---

	decklogConfig := decklog.BatchedClientConfig{
		Target:        cfg.DecklogGRPCAddr,
		AllowInsecure: cfg.AllowInsecure,
		CACertFile:    cfg.CAPath,
		ServerName:    cfg.DecklogGRPCTLSServerName,
		Timeout:       10 * time.Second,
		Source:        "foghorn",
		ServiceToken:  serviceToken,
		ClusterID:     cfg.ClusterID,
		SourceRegion:  cfg.Region,
	}
	decklogClient, err := decklog.NewBatchedClient(decklogConfig, logger)
	if err != nil {
		logger.WithError(err).Error("Failed to initialize Decklog gRPC client")
	}

	// Artifact-lifecycle + federation events enqueue into
	// foghorn.artifact_event_outbox; the drain worker dispatches to
	// Decklog with exponential backoff.
	artifactoutbox.Init(bgDB, logger, decklogClient)
	go artifactoutbox.RunWorker(context.Background())

	// Domain events commit into foghorn.domain_event_outbox with the state changes they
	// describe; this relay publishes them to Decklog and stops after every listener. Rows
	// written while no Decklog client exists wait in the outbox.
	domainEventCtx, cancelDomainEvents := context.WithCancel(context.Background())
	var domainEventWG sync.WaitGroup
	if decklogClient != nil {
		domainEventRelay, relayErr := eventsoutbox.NewRelay(bgDB, domainevents.Schema, decklogClient, logger)
		if relayErr != nil {
			logger.WithError(relayErr).Fatal("Failed to create the domain event relay")
		}
		domainEventWG.Add(1)
		go func() {
			defer domainEventWG.Done()
			domainEventRelay.Run(domainEventCtx)
		}()
	} else {
		logger.Warn("Domain event relay not started: no Decklog client")
	}
	stopDomainEvents := func() {
		cancelDomainEvents()
		domainEventWG.Wait()
	}

	// Quartermaster (gRPC)
	quartermasterGRPCURL := cfg.QuartermasterGRPCAddr
	qmClient, err := qmclient.NewGRPCClient(qmclient.GRPCConfig{
		GRPCAddr:      quartermasterGRPCURL,
		Timeout:       30 * time.Second,
		Logger:        logger,
		ServiceToken:  serviceToken,
		AllowInsecure: cfg.AllowInsecure,
		CACertFile:    cfg.CAPath,
		ServerName:    cfg.QuartermasterGRPCTLSServerName,
	})
	if err != nil {
		logger.WithError(err).Error("Failed to create Quartermaster gRPC client - starting in degraded mode")
		clients.setQuartermaster(false, err)
		clientStatusGauge.WithLabelValues("quartermaster").Set(0)
		qmClient = nil
	} else {
		clients.setQuartermaster(true, nil)
		clientStatusGauge.WithLabelValues("quartermaster").Set(1)
	}
	if qmClient != nil {
		defer func() { _ = qmClient.Close() }()
	}
	control.SetQuartermasterClient(qmClient)
	startReleaseReconciler(qmClient, logger)

	// Commodore (gRPC)
	commodoreGRPCURL := cfg.CommodoreGRPCAddr

	// Commodore Cache
	maxEntries := cfg.CommodoreCacheMaxEntries
	if maxEntries <= 0 {
		maxEntries = 10000
	}
	commodoreCache := newServiceCache("commodore", cfg.CommodoreCacheTTL, cfg.CommodoreCacheSWR, cfg.CommodoreCacheNegativeTTL, maxEntries, cacheMetrics)

	commodoreClient, err := commodore.NewGRPCClient(commodore.GRPCConfig{
		GRPCAddr:      commodoreGRPCURL,
		Timeout:       30 * time.Second,
		Logger:        logger,
		Cache:         commodoreCache,
		ServiceToken:  serviceToken,
		AllowInsecure: cfg.AllowInsecure,
		CACertFile:    cfg.CAPath,
		ServerName:    cfg.CommodoreGRPCTLSServerName,
	})
	if err != nil {
		logger.WithError(err).Error("Failed to create Commodore gRPC client - starting in degraded mode")
		clients.setCommodore(false, err)
		clientStatusGauge.WithLabelValues("commodore").Set(0)
		commodoreClient = nil
	} else {
		clients.setCommodore(true, nil)
		clientStatusGauge.WithLabelValues("commodore").Set(1)
	}
	if commodoreClient != nil {
		defer func() { _ = commodoreClient.Close() }()
	}

	abuseMetrics := &abuse.Metrics{
		StreamViewers: metricsCollector.NewGauge("abuse_stream_viewers",
			"Viewers of a live stream that matched abuse rules that alert; only flagged streams have a series",
			[]string{"tenant_id", "stream_id", "playback_id", "rules", "severity", "evidence"}),
		EvaluationErrors: metricsCollector.NewCounter("abuse_evaluation_errors_total",
			"Abuse evaluator dependency reads that failed", []string{"source"}),
		PublishRefusals: metricsCollector.NewCounter("abuse_publish_refusals_total",
			"Refused publishes from suspended accounts and blocklisted publishers or targets", []string{"tenant_id", "reason"}),
	}
	abuse.SetRefusalMetrics(abuseMetrics)
	var placementCommodore atomic.Pointer[commodore.GRPCClient]
	platformBlocklist := blocklistcache.New(func() blocklistcache.Source {
		if current := placementCommodore.Load(); current != nil {
			return current
		}
		return nil
	}, logger, blocklist.PublisherCIDR, blocklist.TargetHost, blocklist.ReferrerHost)
	triggers.SetPlaybackWebhookBlockedHost(platformBlocklist.RefusedHost)
	control.SetImportHostBlocklist(platformBlocklist.BlockedTargetHost)
	handlers.SetPullSourceBlocklist(platformBlocklist.BlockedTargetAddress)
	// The trigger processor, which holds each tenant's trust level, is built
	// after the evaluator starts; it is bound once it exists.
	abuseVerification := &abuse.DeferredVerification{}
	abuseEvaluator := &abuse.Evaluator{
		Streams:      liveAbuseStreams,
		Verification: abuseVerification,
		Blocked:      platformBlocklist.BlockedHost,
		Metrics:      abuseMetrics,
		Logger:       logger,
	}
	if qmClient != nil {
		abuseEvaluator.Tenants = abuse.QuartermasterTenants{Client: qmClient}
	}
	if commodoreClient != nil {
		abuseEvaluator.Contexts = commodoreClient
	}
	abuseCtx, cancelAbuse := context.WithCancel(context.Background())
	defer cancelAbuse()
	go abuseEvaluator.Run(abuseCtx)

	var revocationAuthority atomic.Pointer[commodore.GRPCClient]
	revocationAuthority.Store(commodoreClient)
	sessionFeed, closeSessionFeed, err := revocationkafka.Connect(context.Background(), sessionrevocations.Config{
		Secret: []byte(cfg.JWTSecret), Logger: logger,
		List: func(ctx context.Context, since time.Time) (*commodorepb.ListRecentSessionRevocationsResponse, error) {
			return revocationAuthority.Load().ListRecentSessionRevocations(ctx, since)
		},
	}, revocationkafka.Transport{
		Brokers:              cfg.RevocationKafkaBrokers,
		MirrorRegionPrefixes: cfg.RevocationMirrorRegionPrefixes,
		ClientID:             "foghorn-auth",
		Auth:                 kafka.Auth{Username: cfg.KafkaSASLUsername, Password: cfg.KafkaSASLPassword},
	})
	if err != nil {
		logger.WithError(err).Fatal("Invalid session revocation feed configuration")
	}
	defer closeSessionFeed()
	sessionFeed.Observe(metricsCollector)
	handlers.SetSessionRevocations(sessionFeed.Cache())

	configSeedApplyAckMetrics := &configseedackoutbox.Metrics{
		Pending: metricsCollector.NewGauge(
			"config_seed_apply_ack_outbox_pending",
			"ConfigSeed apply ACK outbox rows awaiting Navigator delivery",
			[]string{},
		),
		OldestPendingSeconds: metricsCollector.NewGauge(
			"config_seed_apply_ack_outbox_oldest_pending_seconds",
			"Age in seconds of the oldest ConfigSeed apply ACK awaiting Navigator delivery",
			[]string{},
		),
		Quarantined: metricsCollector.NewGauge(
			"config_seed_apply_ack_outbox_quarantined",
			"ConfigSeed apply ACK outbox rows quarantined for invalid durable payloads",
			[]string{},
		),
		Outcomes: metricsCollector.NewCounter(
			"config_seed_apply_ack_outbox_outcomes_total",
			"ConfigSeed apply ACK durable outbox operations by bounded outcome",
			[]string{"outcome"},
		),
	}
	for _, outcome := range []string{"enqueued", "deduplicated", "stale", "enqueue_error", "delivered", "retry", "retry_error", "settle_error", "superseded", "quarantined", "quarantine_error", "scan_error"} {
		configSeedApplyAckMetrics.Outcomes.WithLabelValues(outcome).Add(0)
	}
	configSeedApplyAckWriter := configseedackoutbox.NewWriter(db, configSeedApplyAckMetrics)
	control.SetConfigSeedApplyAckWriter(configSeedApplyAckWriter)
	configSeedAckOutboxCtx, cancelConfigSeedAckOutbox := context.WithCancel(context.Background())
	var configSeedAckOutboxWG sync.WaitGroup
	startConfigSeedAckOutboxLoop := func(run func(context.Context)) {
		configSeedAckOutboxWG.Add(1)
		go func() {
			defer configSeedAckOutboxWG.Done()
			run(configSeedAckOutboxCtx)
		}()
	}
	var stopConfigSeedAckOutboxOnce sync.Once
	stopConfigSeedAckOutbox := func() {
		stopConfigSeedAckOutboxOnce.Do(func() {
			cancelConfigSeedAckOutbox()
			configSeedAckOutboxWG.Wait()
		})
	}
	startConfigSeedAckOutboxLoop(func(ctx context.Context) {
		configseedackoutbox.RunMetrics(ctx, bgDB, configSeedApplyAckMetrics, logger)
	})

	// Navigator is optional; dev compose does not run it, and the client
	// connects lazily, so an unset address is the only reliable off switch.
	navigatorAddr := cfg.NavigatorGRPCAddr
	if navigatorAddr == "" {
		logger.Info("Navigator gRPC address not configured; TLS bundles will not be seeded")
	} else {
		navigatorClient, navErr := navclient.NewClient(navclient.Config{
			Addr:          navigatorAddr,
			Timeout:       10 * time.Second,
			Logger:        logger,
			ServiceToken:  serviceToken,
			AllowInsecure: cfg.AllowInsecure,
			CACertFile:    cfg.CAPath,
			ServerName:    cfg.NavigatorGRPCTLSServerName,
		})
		if navErr != nil {
			logger.WithError(navErr).Warn("Failed to create Navigator gRPC client - TLS bundles will not be seeded")
			navigatorClient = nil
		} else {
			defer navigatorClient.Close()
			control.SetNavigatorClient(navigatorClient)
			configSeedAckWorker := configseedackoutbox.NewWorker(bgDB, navigatorClient, logger, configSeedApplyAckMetrics)
			startConfigSeedAckOutboxLoop(configSeedAckWorker.Run)
		}
	}
	// Register after the Navigator client's Close defer so LIFO shutdown cancels
	// and joins every worker before closing the RPC transport it may still use.
	defer stopConfigSeedAckOutbox()
	// Purser (gRPC) - x402 settlement + billing checks
	purserClient, err := purserclient.NewGRPCClient(purserclient.GRPCConfig{
		GRPCAddr: cfg.PurserGRPCAddr,
		// Settlement may legitimately consume the facilitator's full 30-second
		// budget; leave headroom for Purser's surrounding persistence work.
		Timeout:       45 * time.Second,
		Logger:        logger,
		ServiceToken:  serviceToken,
		AllowInsecure: cfg.AllowInsecure,
		CACertFile:    cfg.CAPath,
		ServerName:    cfg.PurserGRPCTLSServerName,
	})
	if err != nil {
		logger.WithError(err).Warn("Failed to create Purser gRPC client - x402 payments will be unavailable")
		purserClient = nil
	} else {
		defer purserClient.Close()
	}

	// GeoIP
	var geoipCache *cache.Cache
	geoipReader, err := geoip.Open(cfg.MMDBPath)
	if err != nil {
		logger.WithError(err).Warn("GeoIP unavailable; continuing without geolocation")
	}
	if geoipReader != nil {
		gmax := cfg.GeoIPCacheMaxEntries
		if gmax <= 0 {
			gmax = 50000
		}
		geoipCache = newServiceCache("geoip", cfg.GeoIPCacheTTL, cfg.GeoIPCacheSWR, cfg.GeoIPCacheNegativeTTL, gmax, cacheMetrics)
		logger.Info("GeoIP reader initialized successfully with cache")
	} else {
		logger.Info("GeoIP disabled (no readable database)")
	}

	// S3 Cold Storage Client (optional - only if STORAGE_S3_BUCKET is configured)
	// Credentials stay in Foghorn; edge nodes receive presigned URLs only
	//
	// IMPORTANT: We use interface types to avoid Go's typed nil pointer issue.
	// A typed nil (*storage.S3Client)(nil) passed as an interface is NOT nil,
	// but calling methods on it panics. Using interface type ensures true nil.
	// We need separate interface variables because different consumers expect
	// different interface types (foghorngrpc.S3ClientInterface vs jobs.S3Client).
	var s3ForGRPC foghorngrpc.S3ClientInterface
	var s3ForReconciler jobs.ReconcilerS3Client
	var s3ForFederation *storage.S3Client
	// localS3Backing captures the bucket/endpoint/region tuple this Foghorn
	// pool is configured against. Used by federation ownership checks
	// (PrepareArtifact redirect emit, MintStorageURLs callee validation)
	// and by the storage resolver factory to decide local vs federated mint.
	var localS3Backing storage.S3Backing
	if s3Bucket := cfg.S3Bucket; s3Bucket != "" {
		s3Config := storage.S3Config{
			Bucket:    s3Bucket,
			Prefix:    cfg.S3Prefix,
			Region:    cfg.S3Region,
			Endpoint:  cfg.S3Endpoint,
			AccessKey: cfg.S3AccessKey,
			SecretKey: cfg.S3SecretKey,
		}
		localS3Backing = storage.S3Backing{
			Bucket:   s3Config.Bucket,
			Endpoint: s3Config.Endpoint,
			Region:   s3Config.Region,
			Prefix:   s3Config.Prefix,
		}
		client, s3Err := storage.NewS3Client(s3Config, logger)
		if s3Err != nil {
			// STORAGE_S3_BUCKET is configured, so durable storage is REQUIRED. Starting with S3 disabled would let a
			// cell run without its committed backend (and bypass the immutability guard). Fail closed.
			logger.WithError(s3Err).Fatal("STORAGE_S3_BUCKET is configured but the S3 client failed to initialize; refusing to start without durable storage")
		} else {
			// Only assign to interfaces if successfully created (avoids typed nil issue)
			s3ForGRPC = client
			s3ForReconciler = client
			s3ForFederation = client
			control.SetS3Client(client)
			// Enforce the immutable-backend invariant. On steady-state boots the committed cell_storage_identity governs
			// (exact descriptor match), so no Quartermaster lookup belongs on the restart path. On a FIRST boot
			// (freshly-created identity table) of an ESTABLISHED cluster
			// (existing data — the Quartermaster row carries a descriptor), Foghorn must PROVE the existing backend
			// before recording an identity: Quartermaster is the SOLE authority and supplies the FULL tuple
			// (bucket/endpoint/region/prefix), and the env must match all four. No serving component is consulted, so
			// establishment has no dependency on another service being ready. If the authority cannot be positively read (Quartermaster
			// unreachable or its descriptor incomplete), the first boot FAILS CLOSED — no identity is recorded — so a
			// repointed/unproven descriptor can never strand historical bytes. An S3-enabled cell whose Quartermaster
			// descriptor is EMPTY also fails closed (buildFirstBootBackendAuthority returns established-but-incomplete):
			// Quartermaster is the sole authority, so desired-state bootstrap must establish the descriptor there first.
			// Foghorn does not establish an identity from its own env.
			committed, committedErr := control.LocalBackendCommitted(context.Background(), db)
			if committedErr != nil {
				logger.WithError(committedErr).Fatal("Refusing to start: could not read this cell's immutable S3 backend identity")
			}
			auth := control.LocalBackendAuthority{}
			if !committed {
				auth = buildFirstBootBackendAuthority(qmClient, foghornCfg.ClusterID, logger)
			}
			if bErr := control.EstablishOrEnforceLocalBackend(context.Background(), db, auth); bErr != nil {
				logger.WithError(bErr).Fatal("Refusing to start: could not prove or match this cell's immutable S3 backend (backend repointing is not supported)")
			}
			logger.WithFields(logging.Fields{
				"bucket": s3Bucket,
				"prefix": s3Config.Prefix,
			}).Info("S3 cold storage enabled")
			// Write the readiness sentinel Chandler reads to prove GetObject on the served namespace. The planner
			// deploys Chandler after Foghorn, so on a fresh cell the object is there or on its way when Chandler probes.
			sentinelCtx, stopSentinel := context.WithCancel(context.Background())
			defer stopSentinel()
			if sErr := establishReadinessSentinel(sentinelCtx, client, defaultSentinelRetry, logger); sErr != nil {
				logger.WithError(sErr).Fatal("Refusing to start: the object store refuses this instance's writes; check the storage credentials and bucket")
			}
		}
	} else {
		// No STORAGE_S3_BUCKET. If this cell ALREADY committed an immutable backend identity, starting S3-disabled
		// would strand every artifact recorded against that backend — refuse. A genuinely storage-less cell (that
		// never committed one) may start.
		if committed, cErr := control.LocalBackendCommitted(context.Background(), db); cErr != nil {
			logger.WithError(cErr).Fatal("Could not check committed storage identity; refusing to start")
		} else if committed {
			logger.Fatal("This cell committed an immutable S3 backend on a prior boot, but STORAGE_S3_BUCKET is now unset; refusing to start S3-disabled (restore the original descriptor — credentials may rotate)")
		}
		// On a clean redeploy cell_storage_identity is empty, so the committed check above cannot catch a MISCONFIGURED
		// storage-less start. A storage-less start requires POSITIVE PROOF — a missing/unreachable authority is NOT
		// proof, and silently disabling durable storage would strand every durable write after a config omission. Valid
		// only when: STORAGE_MODE=none is explicitly set, OR a REACHABLE Quartermaster declares NO S3 backend for this
		// cluster. Otherwise (unreachable QM, no QM client, or QM declares a bucket) fail closed.
		if strings.EqualFold(cfg.StorageMode, "none") {
			logger.Info("S3 cold storage disabled (STORAGE_MODE=none)")
		} else if qmClient == nil {
			logger.Fatal("No STORAGE_S3_BUCKET and no Quartermaster client to confirm this cell is storage-less; refusing to start S3-disabled (set STORAGE_MODE=none for a genuinely storage-less cell, or set STORAGE_S3_*)")
		} else {
			qmCtx, qmCancel := context.WithTimeout(context.Background(), 5*time.Second)
			cr, qErr := qmClient.GetCluster(qmCtx, foghornCfg.ClusterID)
			qmCancel()
			switch {
			case qErr != nil:
				logger.WithError(qErr).Fatal("No STORAGE_S3_BUCKET and Quartermaster is unreachable to confirm this cell is storage-less; refusing to start S3-disabled (durable writes would silently fail). Restore connectivity, set STORAGE_S3_*, or set STORAGE_MODE=none for a genuinely storage-less cell")
			case cr.GetCluster() != nil && strings.TrimSpace(cr.GetCluster().GetS3Bucket()) != "":
				logger.WithField("cluster_id", foghornCfg.ClusterID).Fatal("Quartermaster declares an S3 backend for this cluster but STORAGE_S3_BUCKET is unset; refusing to start S3-disabled (durable writes would silently fail). Set STORAGE_S3_* to the cluster descriptor, or clear the cluster descriptor for a storage-less cell")
			default:
				logger.Info("S3 cold storage disabled (Quartermaster confirms no S3 backend for this cluster)")
			}
		}
	}

	// Initialize handlers with injected clients before bootstrap metadata is applied.
	handlers.Init(db, logger, lb, metrics, decklogClient, commodoreClient, purserClient, qmClient, geoipReader, geoipCache)

	internalGRPCBindAddr := cfg.InternalGRPCBindAddr
	externalGRPCBindAddr := cfg.ExternalGRPCBindAddr

	// Register at QM before federation starts so leadership events have stable
	// cluster ownership metadata. QM resolves the address as wireguard_ip >
	// internal_ip > external_ip. The registration advertises the internal
	// control gRPC listener and carries no health endpoint.
	advertiseAddr := ""
	if qmClient != nil {
		grpcPort := cfg.InternalGRPCPort
		if grpcPort <= 0 {
			grpcPort = appconfig.PortOfBindAddr(internalGRPCBindAddr, servicedefs.FoghornInternalGRPCPort)
		}
		bsReq, bsReqErr := qmbootstrap.NewServiceRequest(qmbootstrap.ServiceRegistration{
			ServiceType:        "foghorn",
			Protocol:           "grpc",
			Port:               strconv.Itoa(grpcPort),
			AdvertiseHost:      cfg.AdvertiseHost,
			ClusterID:          foghornCfg.ClusterID,
			NodeID:             cfg.NodeID,
			OmitHealthEndpoint: true,
		})
		if bsReqErr != nil {
			logger.WithError(bsReqErr).Fatal("Invalid Foghorn service registration")
		}
		bsReq.Metadata = controlListenerMetadata(cfg, instanceID)

		// Service discovery is a central-plane projection, not a prerequisite
		// for serving from durable local authority. Give a healthy Quartermaster
		// one short startup opportunity, then reconcile registration in the
		// background while Foghorn opens its local listeners.
		retryCfg := qmbootstrap.DefaultRetryConfig("foghorn")
		retryCfg.AttemptTimeout = 2 * time.Second
		retryCfg.MaxAttempts = 1
		bootstrapCtx, bootstrapCancel := context.WithTimeout(context.Background(), 2*time.Second)
		bsResp, bsErr := qmbootstrap.BootstrapServiceWithRetry(bootstrapCtx, qmClient, bsReq, logger, retryCfg)
		bootstrapCancel()
		if bsErr != nil {
			logger.WithError(bsErr).Warn("BootstrapService unavailable at startup; local media is starting and service registration will reconcile in the background")
			go func() {
				backgroundCfg := qmbootstrap.DefaultRetryConfig("foghorn")
				if _, reconcileErr := qmbootstrap.BootstrapServiceWithRetry(context.Background(), qmClient, bsReq, logger, backgroundCfg); reconcileErr != nil {
					logger.WithError(reconcileErr).Warn("Background Foghorn service registration stopped")
					return
				}
				logger.Info("Foghorn service registration reconciled after Quartermaster recovery")
			}()
		}
		if bsResp != nil {
			advertiseAddr = bsResp.GetAdvertiseAddr()
			handlers.ApplyBootstrapMetadata(bsResp)
		}
	}
	_, bootstrapOwnerTenantID := handlers.GetClusterInfo()

	// --- Federation (cross-cluster stream routing) ---
	federationEnabled := cfg.Federation()
	if federationEnabled {
		if qmClient == nil {
			logger.Fatal("FEDERATION_ENABLED requires Quartermaster authority")
		}
		federationCtx, federationCancel := context.WithTimeout(context.Background(), 2*time.Second)
		clusterResp, clusterErr := qmClient.GetCluster(federationCtx, foghornCfg.ClusterID)
		federationCancel()
		if clusterErr != nil || clusterResp.GetCluster() == nil {
			logger.WithError(clusterErr).Fatal("FEDERATION_ENABLED requires a current Quartermaster cluster descriptor")
		}
		cluster := clusterResp.GetCluster()
		if !cluster.GetIsActive() || !cluster.GetIsPlatformOfficial() {
			logger.WithFields(logging.Fields{
				"cluster_id":           foghornCfg.ClusterID,
				"is_active":            cluster.GetIsActive(),
				"is_platform_official": cluster.GetIsPlatformOfficial(),
			}).Fatal("FEDERATION_ENABLED is restricted to active platform-operated Foghorn clusters")
		}
		if err := federationIdentityMaterialError(cfg.CAPath, cfg.CertPath, cfg.KeyPath); err != nil {
			logger.WithError(err).Fatal("FEDERATION_ENABLED requires this node's internal-CA identity")
		}
	}
	var federationServer *federation.FederationServer
	placementDestination := &federation.PlacementDestination{}
	var peerManager *federation.PeerManager
	var remoteEdgeCache *federation.RemoteEdgeCache
	var fedClient *federation.FederationClient
	var relayServer *foghorngrpc.RelayServer

	// clusterBacking answers each storage cluster's S3 backing for the
	// federation server's ownership checks and the storage resolver factories
	// that decide local-mint vs federated-mint.
	placementMembership := startPlacementMembership(db, controlCellID, metricsCollector, logger)
	var backingRouting clusterRoutingReader
	if qmClient != nil {
		backingRouting = qmClient
	}
	clusterBacking := newClusterBackingResolver(placementMembership, backingRouting)

	// Unified stream registry: identity (push, pull, mist-native, federated
	// peers) + artifact bookkeeping + replication state, with a periodic
	// sweeper that ages stale Locations out. control.StreamRegistryInstance is
	// an unsynchronized global, so it is installed here, before the peer manager
	// and every other goroutine that reads it starts.
	streamRegistry := control.NewStreamRegistry(commodoreClient, foghornCfg.ClusterID, 30*time.Second)
	streamRegistry.SetLivePresence(control.NewLivePresence(state.DefaultManager()))
	streamRegistry.SetMissLogger(func(_ context.Context, refKind, key string) {
		logger.WithFields(logging.Fields{
			"ref_kind": refKind,
			"key":      key,
		}).Debug("stream_registry.miss")
	})
	if redisClient != nil {
		registryRedis := control.NewRedisRegistryStore(redisClient, foghornCfg.ClusterID)
		if sources, artifacts, syncErr := streamRegistry.EnableRedisSync(context.Background(), registryRedis, instanceID, logger); syncErr != nil {
			logger.WithError(syncErr).Warn("Failed to enable stream-registry Redis sync")
		} else {
			logger.WithFields(logging.Fields{
				"sources":   sources,
				"artifacts": artifacts,
			}).Info("Stream-registry rehydrated from Redis")
		}
	}
	control.SetStreamRegistry(streamRegistry)

	// The inbound federation server is built from these peers once the gRPC
	// server it delegates clip, DVR and artifact commands to exists.
	var fedPeers *federationPeers
	if federationEnabled && redisClient != nil && qmClient != nil && bootstrapOwnerTenantID != "" {
		fedPeers = newFederationPeers(federationPeersConfig{
			ClusterID:     foghornCfg.ClusterID,
			ControlCellID: controlCellID,
			InstanceID:    instanceID,
			OwnerTenantID: bootstrapOwnerTenantID,
			Redis:         redisClient,
			Discovery:     qmClient,
			Pool: federationFoghornPoolConfig(
				serviceToken,
				logger,
				cfg.AllowInsecure,
				cfg.CAPath,
				cfg.FoghornGRPCTLSServerName,
				cfg.CertPath,
				cfg.KeyPath,
			),
			Decklog:             decklogClient,
			Logger:              logger,
			SelfGeo:             handlers.GetSelfGeo,
			CanPurgeMemberships: control.PurgeableAdmissionEffectFences,
			// Late-bound through the identity facade (wired further down)
			// so ad attribution shares the same front door and metrics as
			// every other consumer.
			ArtifactTenantResolver: func(ctx context.Context, hashes []string) (map[string]string, error) {
				if r := identity.Default(); r != nil {
					return r.ResolveArtifactTenants(ctx, hashes)
				}
				return nil, nil
			},
		})
		defer fedPeers.Close()
		// Every replica of the cell exports the PeerManager lease holder and
		// its last advertisement round from the cell's Redis, so the cell's
		// federation leader stays observable when it cannot be scraped.
		peerManagerJob := electedjob.NewExporter(federation.NewPeerManagerElectedJobs(fedPeers.cache), instanceID, map[string]time.Duration{
			federation.PeerManagerElectedJob(foghornCfg.ClusterID): federation.PeerManagerProgressDeadline,
		}, logger)
		for name, collector := range peerManagerJob.Collectors() {
			metricsCollector.RegisterCustomMetric(name, collector)
		}
		peerManagerJobCtx, stopPeerManagerJob := context.WithCancel(context.Background())
		defer stopPeerManagerJob()
		go peerManagerJob.Run(peerManagerJobCtx)
		remoteEdgeCache = fedPeers.cache
		peerManager = fedPeers.peerManager
		fedClient = fedPeers.client

		logger.WithField("cluster_id", foghornCfg.ClusterID).Info("Federation enabled")
	} else if federationEnabled {
		logger.WithField("has_owner_tenant", bootstrapOwnerTenantID != "").Warn("Federation enabled but missing prerequisites (redis, quartermaster, and/or bootstrap owner tenant)")
	}

	// Initialize trigger processor (Lifted from Handlers)
	// Shared across the trigger processor (livepeer-gateway resolution) and
	// the per-request storage cluster resolvers below — same metric name,
	// label values distinguish service ("livepeer-gateway", "storage", ...).
	serviceResolutionRejected := metricsCollector.NewCounter(
		"service_resolution_rejected_total",
		"Service-discovery resolutions that ended without a usable target",
		[]string{"reason", "service"},
	)
	triggerProcessor := triggers.NewProcessor(logger, commodoreClient, decklogClient, lb, geoipReader)
	triggers.SetOperatorViewerGrantSecret([]byte(cfg.JWTSecret))
	abuseVerification.Bind(triggerProcessor)
	triggerProcessor.SetPublisherAdmissionRepository(control.NewPublisherAdmissionRepository(db))
	triggerProcessor.SetTenantTrustMemory(triggers.DBTenantTrustMemory{DB: db})
	control.SetTerminalPushTargetActivationHandler(triggerProcessor.HandleTerminalPushTargetActivation)
	control.SetPushTargetActivationResultHandler(triggerProcessor.HandlePushTargetActivationResult)
	control.SetPushTargetDeactivationHandler(triggerProcessor.HandlePushTargetDeactivation)
	restreamRenewalCtx, cancelRestreamRenewal := context.WithCancel(context.Background())
	defer cancelRestreamRenewal()
	go triggerProcessor.RunRestreamCapacityRenewal(restreamRenewalCtx)
	control.SetManagedStreamPlacementWriter(managedplacementoutbox.NewWriter(db))
	signingKeyUseWriter := signingkeyuseoutbox.NewWriter(bgDB)
	signingKeyUseRecorder := signingkeyuseoutbox.NewAsyncRecorder(signingKeyUseWriter, logger)
	go signingKeyUseRecorder.Run(context.Background())
	triggerProcessor.SetSigningKeyUseRecorder(signingKeyUseRecorder)
	triggers.SetPlaybackWebhookAllowPrivateDestinations(cfg.PlaybackWebhookAllowPrivateDestinations)
	if cfg.PlaybackWebhookAllowPrivateDestinations {
		logger.Warn("PLAYBACK_WEBHOOK_ALLOW_PRIVATE_DESTINATIONS is set: playback-auth webhooks may connect to private addresses")
	}
	mediaAuthorityLocalReads := metricsCollector.NewCounter(
		"media_authority_local_reads_total",
		"Durable signed media-authority lookup outcomes",
		[]string{"index", "outcome"},
	)
	for _, index := range []string{"playback_id", "internal_name", "tenant", "publishing_credential", "tenant_ingest"} {
		for _, outcome := range []string{"absent", "unready", "valid", "soft_expired", "hard_expired", "denied", "error"} {
			mediaAuthorityLocalReads.WithLabelValues(index, outcome).Add(0)
		}
	}
	mediaAuthorityManagedSets := metricsCollector.NewCounter(
		"media_authority_managed_stream_sets_total",
		"Outcomes of cell-local managed-stream desired-set reads",
		[]string{"outcome"},
	)
	for _, outcome := range localauthority.ManagedStreamSetOutcomes {
		mediaAuthorityManagedSets.WithLabelValues(outcome).Add(0)
	}
	mediaAuthorityFetches := metricsCollector.NewCounter(
		"media_authority_fetches_total",
		"Outcomes of asking the control plane for an authority a decision needed and the cell did not hold as valid",
		[]string{"outcome", "lookup"},
	)
	for _, outcome := range localauthority.FetchOutcomes {
		for _, lookup := range localauthority.FetchLookups {
			mediaAuthorityFetches.WithLabelValues(outcome, lookup).Add(0)
		}
	}
	mediaAuthorityShadow := metricsCollector.NewCounter(
		"media_authority_shadow_total",
		"Connected-to-local authority comparison outcomes",
		[]string{"outcome"},
	)
	for _, outcome := range []string{
		"object_mismatch", "policy_not_comparable", "policy_mismatch", "tenant_unavailable", "object_promoted", "pair_promoted",
		"ingest_object_mismatch", "ingest_output_unavailable", "ingest_output_mismatch", "ingest_tenant_mismatch", "ingest_pair_promoted",
		"pull_source_mismatch", "pull_source_pair_promoted", "artifact_source_mismatch", "artifact_source_pair_promoted",
		"tenant_mismatch_lifecycle", "tenant_mismatch_billing_decision", "tenant_mismatch_billing_model",
		"tenant_mismatch_official_cluster", "tenant_mismatch_cluster_grants", "tenant_mismatch_resource_limits", "tenant_mismatch_allowances",
	} {
		mediaAuthorityShadow.WithLabelValues(outcome).Add(0)
	}
	triggerProcessor.SetMetrics(&triggers.ProcessorMetrics{
		AbsentResourceReports: metricsCollector.NewCounter("absent_resource_reports_total", "Terminal reports discarded for authoritatively absent resources", nil).WithLabelValues(),
		DoubtedViewerReports: metricsCollector.NewCounter("doubted_viewer_reports_total",
			"Accepted final viewer reports whose duration or bytes contradict what this replica observed", []string{"reason"}),
		BillingCacheEvents: metricsCollector.NewCounter(
			"billing_cache_events_total",
			"Tenant billing authority cache outcomes",
			[]string{"outcome"},
		),
		DecklogTriggerSends: metricsCollector.NewCounter(
			"decklog_trigger_sends_total",
			"Attempts and results when forwarding MistTriggers to Decklog",
			[]string{"trigger_type", "status"},
		),
		ServiceResolutionRejected: serviceResolutionRejected,
		PlaybackDenyTotal: metricsCollector.NewCounter(
			"playback_deny_total",
			"USER_NEW denies bucketed by structured reason",
			[]string{"reason"},
		),
		PlaybackWebhookErrors: metricsCollector.NewCounter(
			"playback_webhook_errors_total",
			"Customer-webhook failures during playback policy enforcement",
			[]string{"class"},
		),
		ClientLifecycleBatchDrops: metricsCollector.NewCounter(
			"client_lifecycle_batch_drops_total",
			"CLIENT_LIFECYCLE batcher outcomes (send_failed/retry_succeeded)",
			[]string{"reason"},
		),
		DrainDispatch: metricsCollector.NewCounter(
			"drain_dispatch_total",
			"Drain dispatches to the prior owner node when the DB-ordered source projection moves to a new node (ok/failed)",
			[]string{"result"},
		),
		MediaAuthorityLocalReads: mediaAuthorityLocalReads,
		MediaAuthorityShadow:     mediaAuthorityShadow,
		RollingUpgradeFallbacks:  rollingUpgradeFallbacks,
		RestreamFinalFences: metricsCollector.NewCounter(
			"restream_final_fence_total",
			"Restream final-fact decisions at the durable Mist push identity fence",
			[]string{"outcome"},
		),
		ReportAttribution: metricsCollector.NewCounter(
			"node_report_attribution_total",
			"Node reports about a tenant's media attributed by an admitted session, deferred for unverifiable entitlement, or refused",
			[]string{"trigger_type", "outcome"},
		),
	})
	if geoipReader != nil && geoipCache != nil {
		triggerProcessor.SetGeoIPCache(geoipCache)
	}
	triggerProcessor.SetQuartermasterClient(qmClient)
	if peerManager != nil {
		triggerProcessor.SetPeerNotifier(peerManager)
	}
	// Drain dispatcher: wire the projection-change (old-owner) drain path to the
	// long-lived Helmsman control stream. Uses the HA-aware SendDrainStream
	// so a replacement admitted on one Foghorn instance can still drain an
	// old owner connected to a peer instance.
	triggerProcessor.SetDrainStreamDispatcher(func(ctx context.Context, nodeID, runtimeName, reason, sourceGeneration, priorOwnerSourceGeneration, tenantID string) error {
		return control.SendDrainStream(ctx, nodeID, &ipcpb.DrainStreamRequest{
			RuntimeName:                runtimeName,
			Reason:                     reason,
			SourceGeneration:           sourceGeneration,
			PriorOwnerSourceGeneration: priorOwnerSourceGeneration,
			TenantId:                   tenantID,
		})
	})
	logger.Info("Initialized trigger processor with Commodore, Decklog and Quartermaster clients")
	handlers.SetTriggerProcessor(triggerProcessor)

	if qmClient == nil {
		go reconnectQuartermaster(quartermasterGRPCURL, serviceToken, logger, clients, clientStatusGauge, clientReconnects, triggerProcessor)
	}
	commodoreReconnectNeeded := commodoreClient == nil

	// Start Helmsman control gRPC server with injected dependencies
	control.Init(logger, commodoreClient, triggerProcessor)
	control.SetGeoIPReader(geoipReader)
	control.SetGeoIPCache(geoipCache)

	// Runs with the registry already installed; see its construction above.
	streamRegistry.StartSweeper(context.Background(), 30*time.Second, 5*time.Minute)
	if peerManager != nil {
		// Peers can place viewers on a pushed stream only once they hold the
		// origin's publisher generation; send it as soon as the origin is
		// present rather than on the next periodic advertisement.
		stopPresenceAds := peerManager.WatchStreamPresence(state.DefaultManager(), streamRegistry)
		defer stopPresenceAds()
	}

	// Stale-on-transient-error window: expired registry entries may serve as
	// fallback while Commodore/SQL re-hydration fails transiently (never on
	// authoritative not-found). 0 disables stale serving.
	if staleMaxRaw := cfg.RegistryStaleMax; staleMaxRaw != "" {
		if staleMax, parseErr := time.ParseDuration(staleMaxRaw); parseErr == nil && staleMax >= 0 {
			streamRegistry.SetStaleMax(staleMax)
		} else {
			logger.WithField("value", staleMaxRaw).Warn("Invalid FOGHORN_REGISTRY_STALE_MAX; keeping 5m default")
		}
	}
	registryResolutions := metricsCollector.NewCounter(
		"stream_registry_resolutions_total",
		"Stream registry resolve outcomes by entity and outcome",
		[]string{"entity", "outcome"},
	)
	for _, entity := range []string{"source", "artifact"} {
		for _, outcome := range []string{"cache_hit", "hydrated", "stale_served", "miss", "unavailable", "error"} {
			registryResolutions.WithLabelValues(entity, outcome).Add(0)
		}
	}
	var staleServeLogMu sync.Mutex
	var staleServeLogLast time.Time
	streamRegistry.SetResolveObserver(func(entity, outcome, key string) {
		registryResolutions.WithLabelValues(entity, outcome).Inc()
		if outcome != "stale_served" {
			return
		}
		// Rate-limited: during an outage every expired-entry lookup serves
		// stale; one warning per interval is signal, per lookup is noise.
		staleServeLogMu.Lock()
		shouldLog := time.Since(staleServeLogLast) > 30*time.Second
		if shouldLog {
			staleServeLogLast = time.Now()
		}
		staleServeLogMu.Unlock()
		if shouldLog {
			logger.WithFields(logging.Fields{
				"entity": entity,
				"key":    key,
			}).Warn("stream_registry serving stale entry; upstream resolver failing transiently")
		}
	})

	// Identity resolver facade: the single front door for stream/artifact
	// → tenant/cluster attribution, layered state → registry → Commodore.
	// All trigger handlers, gRPC surfaces, and federation paths resolve
	// through this instead of hand-rolling lookup chains.
	identityResolutions := metricsCollector.NewCounter(
		"identity_resolutions_total",
		"Identity resolver layer consults by kind, layer and outcome",
		[]string{"kind", "layer", "outcome"},
	)
	identityCfg := identity.Config{
		StreamState: func(internalName string) (identity.StreamStateView, bool) {
			ss := state.DefaultManager().GetStreamState(internalName)
			if ss == nil {
				return identity.StreamStateView{}, false
			}
			return identity.StreamStateView{
				StreamID:   ss.StreamID,
				PlaybackID: ss.PlaybackID,
				TenantID:   ss.TenantID,
				NodeID:     ss.NodeID,
			}, true
		},
		NodeCluster: func(nodeID string) string {
			if ns := state.DefaultManager().GetNodeState(nodeID); ns != nil {
				return ns.ClusterID
			}
			return ""
		},
		RegistrySource: func(ctx context.Context, internalName string) (identity.StreamIdentity, error) {
			entry, resolveErr := streamRegistry.ResolveSourceByInternalName(ctx, internalName)
			if resolveErr != nil {
				// The registry's sentinel is the authoritative "does not
				// exist" answer; everything else (Commodore RPC failure,
				// SQL outage) is transient and must not be negative-cached.
				if errors.Is(resolveErr, control.ErrUnknownStream) {
					return identity.StreamIdentity{}, identity.ErrNotFound
				}
				return identity.StreamIdentity{}, resolveErr
			}
			return identity.StreamIdentity{
				InternalName:    entry.InternalName,
				StreamID:        entry.StreamID,
				PlaybackID:      entry.PlaybackID,
				TenantID:        entry.TenantID,
				OriginClusterID: entry.OriginClusterID,
			}, nil
		},
		RegistryArtifact: streamRegistry.ArtifactIdentityLayer(db),
		ArtifactTenants:  federation.NewDBArtifactTenantResolver(db),
		Observe: func(kind, layer, outcome string) {
			identityResolutions.WithLabelValues(kind, layer, outcome).Inc()
		},
	}
	if commodoreClient != nil {
		identityCfg.CommodoreArtifact = func(ctx context.Context, kind, artifactHash string) (identity.ArtifactIdentity, error) {
			switch kind {
			case "clip":
				resp, resolveErr := commodoreClient.ResolveClipHash(ctx, artifactHash)
				if resolveErr != nil || resp == nil || !resp.GetFound() {
					return identity.ArtifactIdentity{}, resolveErr
				}
				return identity.ArtifactIdentity{
					ArtifactHash:       artifactHash,
					Kind:               kind,
					InternalName:       resp.GetInternalName(),
					StreamInternalName: resp.GetStreamInternalName(),
					StreamID:           resp.GetStreamId(),
					TenantID:           resp.GetTenantId(),
					OriginClusterID:    resp.GetOriginClusterId(),
				}, nil
			case "vod", "chapter":
				resp, resolveErr := commodoreClient.ResolveVodHash(ctx, artifactHash)
				if resolveErr != nil || resp == nil || !resp.GetFound() {
					if resolveErr != nil {
						return identity.ArtifactIdentity{}, resolveErr
					}
					return identity.ArtifactIdentity{}, identity.ErrNotFound
				}
				resolvedKind := strings.TrimSpace(resp.GetContentType())
				if resolvedKind == "" {
					resolvedKind = "vod"
				}
				if kind == "chapter" && resolvedKind != "chapter" {
					return identity.ArtifactIdentity{}, identity.ErrNotFound
				}
				// VOD uploads have no parent stream; existing consumers
				// (freeze, mint) use the asset's own internal_name when no
				// parent exists. Chapters carry their live-stream parent.
				streamInternalName := strings.TrimSpace(resp.GetParentStreamInternalName())
				if streamInternalName == "" {
					streamInternalName = resp.GetInternalName()
				}
				return identity.ArtifactIdentity{
					ArtifactHash:       artifactHash,
					Kind:               resolvedKind,
					InternalName:       resp.GetInternalName(),
					StreamInternalName: streamInternalName,
					TenantID:           resp.GetTenantId(),
					OriginClusterID:    resp.GetOriginClusterId(),
				}, nil
			case "dvr":
				resp, resolveErr := commodoreClient.ResolveDVRHash(ctx, artifactHash)
				if resolveErr != nil || resp == nil || !resp.GetFound() {
					return identity.ArtifactIdentity{}, resolveErr
				}
				return identity.ArtifactIdentity{
					ArtifactHash:       artifactHash,
					Kind:               kind,
					InternalName:       resp.GetInternalName(),
					StreamInternalName: resp.GetStreamInternalName(),
					StreamID:           resp.GetStreamId(),
					TenantID:           resp.GetTenantId(),
					OriginClusterID:    resp.GetOriginClusterId(),
				}, nil
			default:
				return identity.ArtifactIdentity{}, identity.ErrNotFound
			}
		}
	}
	identity.SetDefault(identity.NewResolver(identityCfg))

	// Peer-relay capability grants: Redis-backed when available (any HA
	// instance can authorize a grant another minted), in-memory otherwise.
	// Without Redis a grant minted on one instance is invisible to peers, so a
	// serving edge whose AuthorizeRelayPull lands on a different instance gets a
	// false deny (401→502). A Sentinel deployment cannot reach this point
	// without Redis, so only single-instance deployments run without it.
	if redisClient == nil {
		logger.Warn("Redis not configured — peer-relay capability grants are in-memory only; cross-instance AuthorizeRelayPull will deny. Safe for single-instance Foghorn, broken under HA.")
	}
	control.SetRelayGrantRedis(redisClient)
	control.StartRelayGrantSweeper(context.Background())

	// Configure unified state policies and rehydrate from DB (nodes, DVR, clips, artifacts)
	state.DefaultManager().ConfigurePolicies(state.PoliciesConfig{
		WritePolicies: map[state.EntityType]state.WritePolicy{
			state.EntityClip: {Enabled: true, Mode: state.WriteThrough},
			state.EntityDVR:  {Enabled: true, Mode: state.WriteThrough},
		},
		SyncPolicies: map[state.EntityType]state.SyncPolicy{
			state.EntityClip: {BootRehydrate: true, ReconcileInterval: 180 * time.Second},
			state.EntityDVR:  {BootRehydrate: true, ReconcileInterval: 180 * time.Second},
		},
		ClipRepo:     control.NewClipRepository(),
		DVRRepo:      control.NewDVRRepository(),
		NodeRepo:     control.NewNodeRepository(),
		ArtifactRepo: control.NewArtifactRepository(),
	})

	// Set artifact repository for control server handlers (dual-storage sync)
	control.SetArtifactRepository(control.NewArtifactRepository())
	state.DefaultManager().SetSupersededCopyReconciler(control.ReconcileSupersededChapterCopies)

	// Create Foghorn control plane gRPC server (for Commodore: clips, DVR, viewer resolution, VOD uploads)
	foghornServer := foghorngrpc.NewFoghornGRPCServer(db, logger, lb, geoipReader, geoipCache, decklogClient, s3ForGRPC, purserClient)
	foghornServer.SetSigningKeyUseRecorder(signingKeyUseRecorder)
	foghornServer.SetClusterID(foghornCfg.ClusterID)
	placementPreviewInventory := &balancer.PlacementCapacityObserver{
		CellID: controlCellID, Owner: control.PlacementCapacityOwner, Membership: placementMembership,
		Snapshot: func() *state.BalancerSnapshot {
			return state.DefaultManager().GetBalancerSnapshotAtomicWithOptions(true)
		},
	}
	foghornServer.SetPlacementCapacityObserver(placementPreviewInventory)
	foghornServer.SetPlacementPushSourceObserver(&federation.PlacementPushSourceObserver{Inventory: placementPreviewInventory, Registry: streamRegistry, RegistryCellID: foghornCfg.ClusterID})
	foghornServer.SetLocalIngestResolver(triggerProcessor)
	foghornServer.SetCommodoreOutageBackoff(triggerProcessor.CommodoreOutageBackoff())
	foghornServer.SetLocalPlaybackPolicyEvaluator(triggerProcessor)
	if qmClient != nil {
		foghornServer.SetStorageKeyspaceClusters(func(ctx context.Context, after string) ([]*quartermasterpb.InfrastructureCluster, string, error) {
			page := &commonpb.CursorPaginationRequest{First: 200}
			if after != "" {
				page.After = &after
			}
			resp, err := qmClient.ListClusters(ctx, page)
			if err != nil {
				return nil, "", err
			}
			if !resp.GetPagination().GetHasNextPage() {
				return resp.GetClusters(), "", nil
			}
			return resp.GetClusters(), resp.GetPagination().GetEndCursor(), nil
		}, controlCellID)
	}
	var authorityStore *localauthority.Store
	mediaAuthorityCellID := cfg.MediaAuthorityCellID
	// appconfig.Foghorn.Validate guarantees a cell ID and a complete seal key
	// pair whenever a trust set is configured.
	if encodedTrust := cfg.MediaAuthorityTrustSet; encodedTrust != "" {
		trust, trustErr := sharedauthority.ParseTrustSet(encodedTrust)
		if trustErr != nil {
			logger.WithError(trustErr).Fatal("Invalid MEDIA_AUTHORITY_TRUST_SET")
		}
		control.SetOwnerPreviewTrust(trust)
		var storeErr error
		authorityStore, storeErr = localauthority.NewStore(db, mediaAuthorityCellID, trust)
		if storeErr != nil {
			logger.WithError(storeErr).Fatal("Failed to initialize media authority store")
		}
		if peerManager != nil {
			authorityStore.SetRuntimePeerResolver(peerManager)
		}
		authorityStore.SetServedClusterResolver(control.IsServedCluster)
		mediaAuthorityApplyOutcomes := metricsCollector.NewCounter(
			"media_authority_apply_total",
			"Signed media-authority apply outcomes",
			[]string{"authority_kind", "outcome"},
		)
		for _, kind := range []string{"tenant", "media_object", "unknown"} {
			for _, outcome := range []string{"applied", "duplicate", "verification_rejected", "stale_version_rejected", "rollback_rejected", "conflict_rejected", "terminal_lifecycle_rejected", "persist_error"} {
				mediaAuthorityApplyOutcomes.WithLabelValues(kind, outcome).Add(0)
			}
		}
		authorityStore.SetApplyOutcomeMetric(mediaAuthorityApplyOutcomes)
		placementPairReads := metricsCollector.NewCounter(
			"placement_pair_reads_total",
			"Placement authority pair reads: hit (kept pair or shared in-flight read), miss (database read, kept), bypass (database read, not kept)",
			[]string{"result"},
		)
		for _, result := range localauthority.PlacementPairReadResults {
			placementPairReads.WithLabelValues(result).Add(0)
		}
		authorityStore.SetPlacementPairReadMetric(placementPairReads)
		authorityStore.SetFetchOutcomeMetric(mediaAuthorityFetches)
		authorityStore.SetManagedStreamSetMetric(mediaAuthorityManagedSets)
		authorityStore.SetBackgroundDB(bgDB)
		authorityStore.SetLogger(logger)
		// Read the local restore marker before serving. Ordinary restart is
		// independent of core availability; restored state requires confirmation.
		fenceCtx, stopFence := context.WithTimeout(context.Background(), 10*time.Second)
		if fenceErr := authorityStore.RaiseStartupFence(fenceCtx); fenceErr != nil {
			logger.WithError(fenceErr).Warn("Could not read the media authority restore fence; withholding local authority until the local marker can be read")
		}
		stopFence()
		sealKeyID := cfg.MediaAuthoritySealKeyID
		sealPrivateEncoded := cfg.MediaAuthoritySealPrivateKeyPEMB64
		if sealKeyID != "" {
			sealPrivateKey, sealErr := sharedauthority.ParseSealPrivateKey(sealPrivateEncoded)
			if sealErr != nil {
				logger.WithError(sealErr).Fatal("Invalid media authority seal private key")
			}
			if sealErr := authorityStore.SetSealPrivateKey(sealKeyID, sealPrivateKey); sealErr != nil {
				logger.WithError(sealErr).Fatal("Failed to configure media authority sealed-secret reader")
			}
		}
		foghornServer.SetMediaAuthorityStore(authorityStore)
		triggerProcessor.SetMediaAuthorityStore(authorityStore)
		authorityStore.SetApplyObserver(triggerProcessor.HandleMediaAuthorityApply)
		control.SetLocalMediaAuthorityStore(authorityStore)
		control.SetPlaybackGrantBuilder(triggerProcessor.PlaybackGrantForStream)
		// A peer replica's apply drops this replica's kept placement pairs before
		// its edges are pushed new grants. The pair cache's one-second lifetime,
		// not this announcement, bounds how long a lost announcement can delay a
		// revocation here.
		state.DefaultManager().SetPlaybackAuthorityChangeHandler(func(change state.PlaybackAuthorityChange) {
			authorityStore.ForgetPlacementPairs(change.Kind, change.TenantID, change.InternalName)
			triggerProcessor.HandlePeerPlaybackAuthorityChange(change)
		})
		go authorityStore.RunAuditRetention(context.Background(), logger)
		go authorityStore.RunCollection(context.Background(), logger)
		logger.WithFields(logging.Fields{"trusted_signers": len(trust), "control_cell_id": mediaAuthorityCellID}).Info("Signed media authority apply enabled")
	} else {
		logger.Warn("MEDIA_AUTHORITY_TRUST_SET is not configured; signed media authority apply is disabled")
	}
	if authorityStore != nil {
		placementSnapshot := placementPreviewInventory.Snapshot
		var peerLive func(context.Context, string, string) (string, bool)
		if peerManager != nil {
			peerLive = func(ctx context.Context, tenantID, internalName string) (string, bool) {
				return peerManager.IsStreamLiveOnPeer(ctx, internalName, tenantID)
			}
		}
		// One reader per signed media kind: an encoder's push session, a
		// configured pull/Mist-native input, and stored artifacts. Serving any
		// kind requires its own reader, so a kind this cell cannot resolve is
		// refused rather than served outside the policy.
		placementDestination.Discovery = &federation.PlacementDiscovery{
			CellID: controlCellID, Authority: authorityStore, Membership: placementMembership, Inventory: livePlacementInventory{outage: triggerProcessor.QuartermasterOutageBackoff()},
			Snapshot: placementSnapshot, Logger: logger,
			Paths: &federation.MediaPlacementPaths{
				Push: &federation.LivePushPlacementPaths{
					CellID: controlCellID, RegistryCellID: foghornCfg.ClusterID,
					Registry: streamRegistry, Snapshot: placementSnapshot, PeerLive: peerLive,
				},
				Configured: &federation.ConfiguredSourcePlacementPaths{
					CellID: controlCellID, RegistryCellID: foghornCfg.ClusterID,
					Authority: authorityStore, Secrets: authorityStore, Registry: streamRegistry, Snapshot: placementSnapshot,
				},
				Artifact: &federation.ArtifactPlacementPaths{
					CellID: controlCellID, Authority: authorityStore, Secrets: authorityStore,
					WarmNodes: func(artifactHash string) []state.ArtifactNodeInfo {
						manager := state.DefaultManager()
						if manager == nil {
							return nil
						}
						return manager.FindNodesByArtifactHash(artifactHash)
					},
					Snapshot: placementSnapshot,
				},
			},
		}
	}
	pushStatusMetrics := &pushstatusoutbox.Metrics{Outcomes: metricsCollector.NewCounter(
		"push_target_status_outbox_outcomes_total",
		"Durable push-target status delivery outcomes",
		[]string{"outcome"},
	)}
	for _, outcome := range []string{"claim_error", "delivered", "retry", "retry_error", "settle_error", "superseded", "terminal_not_found"} {
		pushStatusMetrics.Outcomes.WithLabelValues(outcome).Add(0)
	}
	var commodoreDependentWorkers sync.Once
	triggerProcessor.SetBlocklist(platformBlocklist)
	blocklistCtx, cancelBlocklist := context.WithCancel(context.Background())
	defer cancelBlocklist()
	go platformBlocklist.Run(blocklistCtx)
	go platformBlocklist.RunHitReports(blocklistCtx)
	// The cell's placement capability goes to Commodore after each replica
	// heartbeat that changes it, and when Commodore (re)connects, so readiness
	// does not wait for Commodore's probe or the next acknowledgement.
	capabilityReporter := localauthority.NewCellCapabilityReporter(func(ctx context.Context, _ localauthority.CellPlacementCapability) error {
		current := placementCommodore.Load()
		if current == nil {
			return errors.New("commodore is not connected")
		}
		return current.ReportMediaCellPlacementCapability(ctx, mediaAuthorityCellID)
	}, logger)
	onCommodoreConnected := func(client *commodore.GRPCClient) {
		if client == nil {
			return
		}
		placementCommodore.Store(client)
		revocationAuthority.Store(client)
		sessionFeed.Resume()
		capabilityReporter.Nudge()
		if authorityStore != nil {
			authorityStore.SetRefreshRequester(func(ctx context.Context) error {
				refreshErr := authorityStore.Reconcile(ctx, client.RequestMediaAuthorityReplayIfDrifted)
				if refreshErr != nil {
					logger.WithError(refreshErr).Warn("Soft-expired local media authority refresh request failed; valid authority remains active")
				}
				return refreshErr
			})
			// A cell holds only the authorities in use. One it does not hold, or
			// holds past its validity, is asked for when a decision needs it.
			authorityStore.SetAuthorityFetcher(func(ctx context.Context, lookup localauthority.AuthorityLookup) ([][]byte, error) {
				request := &commodorepb.FetchMediaAuthorityRequest{ControlCellId: mediaAuthorityCellID}
				switch {
				case lookup.AuthorityID != "":
					request.Lookup = &commodorepb.FetchMediaAuthorityRequest_AuthorityId{AuthorityId: lookup.AuthorityID}
				case lookup.PlaybackID != "":
					request.Lookup = &commodorepb.FetchMediaAuthorityRequest_PlaybackId{PlaybackId: lookup.PlaybackID}
				case lookup.InternalName != "":
					request.Lookup = &commodorepb.FetchMediaAuthorityRequest_InternalName{InternalName: lookup.InternalName}
				default:
					request.Lookup = &commodorepb.FetchMediaAuthorityRequest_TenantId{TenantId: lookup.TenantID}
				}
				response, fetchErr := client.FetchMediaAuthority(ctx, request)
				if fetchErr != nil {
					return nil, fetchErr
				}
				return response.GetSignedAuthorities(), nil
			})
		}
		commodoreDependentWorkers.Do(func() {
			if authorityStore != nil {
				go authorityStore.RunUseReporter(context.Background(), func(ctx context.Context, uses []localauthority.AuthorityUse) error {
					current := placementCommodore.Load()
					if current == nil {
						return errors.New("commodore is not connected")
					}
					reported := make([]*commodorepb.MediaAuthorityUse, 0, len(uses))
					for _, use := range uses {
						reported = append(reported, &commodorepb.MediaAuthorityUse{AuthorityKind: use.Kind, AuthorityId: use.ID, TenantId: use.TenantID})
					}
					return current.ReportMediaAuthorityUse(ctx, mediaAuthorityCellID, reported)
				}, logger)
			}
			go pushstatusoutbox.NewWorker(bgDB, client, logger, pushStatusMetrics).Run(context.Background())
			go managedplacementoutbox.NewWorker(bgDB, client, logger).Run(context.Background())
			go signingkeyuseoutbox.NewWorker(bgDB, client, logger).Run(context.Background())
		})
	}
	onCommodoreConnected(commodoreClient)
	if authorityStore != nil {
		go runMediaAuthorityRestoreFence(authorityStore, placementCommodore.Load, mediaAuthorityCellID, logger)
	}

	// Storage resolver factory: builds a per-request storage.ClusterResolver
	// using the local Foghorn S3 backing tuple and the tenant's advertised
	// cluster_peers backings. Used by CreateVodUpload, freeze, and thumbnail
	// upload paths to pick local-mint vs federated-mint.
	foghornServer.SetStorageResolverFactory(func(ctx context.Context, tenantID string) *storage.ClusterResolver {
		return &storage.ClusterResolver{
			LocalClusterID:       foghornCfg.ClusterID,
			LocalClusterServed:   control.IsServedCluster,
			LocalS3Backing:       localS3Backing,
			LocalS3ClientPresent: s3ForGRPC != nil,
			AdvertisedBacking:    clusterBacking.StorageBacking(ctx, tenantID),
			Logger:               logger,
			Metrics:              serviceResolutionRejected,
		}
	})
	foghornServer.SetRedisStateStore(redisStore)
	foghornServer.SetInventoryDiagnostics(instanceID, control.DatabasePoolStats)
	metricsCollector.RegisterCustomMetric("operations", foghornServer.NewOperationsMetricsCollector())
	if redisStore != nil {
		// Each replica publishes its inventory report so whichever replica answers DiagnoseInventory reports all,
		// and its relay address so whichever replica answers DiagnosePlayback reads all.
		go state.RunInventoryDiagnosticsPublisher(context.Background(), redisStore, instanceID, control.GetAdvertiseAddr, control.DatabasePoolStats, logger)
	}

	// Wire DVR service to trigger processor for auto-start recordings on stream start
	triggerProcessor.SetDVRService(foghornServer)

	// Wire the trigger processor's cache + DVR machinery to the managed-stream
	// reconciler so mist_native Apply events populate the same caches and
	// start the same DVR side-effects PUSH_REWRITE drives for push streams.
	// Without this, STREAM_PROCESS would miss the per-stream process policy
	// for mist_native streams (which never fire PUSH_REWRITE).
	control.SetManagedStreamMaterializer(triggerProcessor.ManagedStreamMaterializer())

	// Wire cache invalidator for instant tenant reactivation (Purser → Commodore → Foghorn)
	foghornServer.SetCacheInvalidator(triggerProcessor)

	// Wire federation remote edge cache for cross-cluster viewer routing
	if remoteEdgeCache != nil {
		foghornServer.SetRemoteEdgeCache(remoteEdgeCache, foghornCfg.ClusterID, instanceID)
		handlers.SetRemoteEdgeCache(remoteEdgeCache)
		handlers.SetOriginPullInstanceID(instanceID)
	}
	if fedClient != nil {
		handlers.SetFederationClient(fedClient)
		foghornServer.SetFederationClient(fedClient)
	}
	if peerManager != nil {
		handlers.SetPeerManager(peerManager)
		foghornServer.SetPeerManager(peerManager)
	}
	control.SetReplacedVersionPeerNotifier(foghornServer.TellPeersOfReplacedVersion, foghornServer.RetellReplacedVersionPeers)

	if fedPeers != nil {
		var fedErr error
		federationServer, fedErr = newFederationServer(federation.FederationServerConfig{
			Logger:          logger,
			LB:              lb,
			ClusterID:       foghornCfg.ClusterID,
			ControlCellID:   controlCellID,
			DB:              db,
			Placement:       placementDestination,
			ClipCreator:     foghornServer,
			ArtifactHandler: foghornServer,
			LocalS3Backing: federation.S3Backing{
				Bucket:   localS3Backing.Bucket,
				Endpoint: localS3Backing.Endpoint,
				Region:   localS3Backing.Region,
				Prefix:   localS3Backing.Prefix,
			},
			AdvertisedBacking:  clusterBacking.Backing,
			IsServedCluster:    control.IsServedCluster,
			StorageMintCounter: metrics.StorageMint,
			PeerIdentity: federation.PeerIdentityConfig{
				CAFile: cfg.CAPath,
				Nodes:  federation.NewQuartermasterPeerNodes(qmClient),
			},
		}, fedPeers, s3ForFederation)
		if fedErr != nil {
			logger.WithError(fedErr).Fatal("Invalid federation server configuration")
		}
	}

	// Same-cell pulls share coordination without enabling inbound federation
	// or making an RPC back into this process.
	if redisClient != nil {
		originPullCache := remoteEdgeCache
		if originPullCache == nil {
			originPullCache = federation.NewRemoteEdgeCache(redisClient, foghornCfg.ClusterID, logger)
		}
		localSource := federationServer
		if localSource == nil {
			localSource = federation.NewFederationServer(federation.FederationServerConfig{
				Logger: logger, LB: lb, ClusterID: foghornCfg.ClusterID, ControlCellID: controlCellID,
				Cache: originPullCache, DB: db, IsServedCluster: control.IsServedCluster,
			})
		}
		arrangeDeps := &federation.ArrangeOriginPullDeps{
			Cache: originPullCache, Registry: streamRegistry, LocalSource: localSource, InstanceID: instanceID, Logger: logger,
		}
		if peerManager != nil {
			arrangeDeps.PeerResolver = peerManager
			arrangeDeps.CellAddresses = peerManager.GetControlCellAddrs
		}
		if fedClient != nil {
			arrangeDeps.FedClient = fedClient
		}
		federation.SetDefaultArrangeDeps(arrangeDeps)
		if placementDestination.Discovery != nil {
			deps := federation.LivePlacementDependencies{Redis: redisClient, Registry: streamRegistry, Arrange: arrangeDeps, Client: fedClient, Logger: logger,
				IngestFence: &federation.ConnectedPlacementIngestFence{Backoff: triggerProcessor.CommodoreOutageBackoff(), ClientSnapshot: func() federation.PlacementStreamContextClient {
					if client := placementCommodore.Load(); client != nil {
						return client
					}
					return nil
				}},
			}
			if peerManager != nil {
				deps.CellAddresses = peerManager.GetControlCellAddrs
			}
			if placementErr := federation.ConfigureLivePlacementDestination(placementDestination, deps); placementErr != nil {
				logger.WithError(placementErr).Fatal("Invalid live placement destination configuration")
			}
			placementReadyCtx, cancelPlacementReady := context.WithTimeout(context.Background(), 10*time.Second)
			placementReadyErr := placementDestination.Receipts.AwaitReady(placementReadyCtx)
			cancelPlacementReady()
			if placementReadyErr != nil {
				logger.WithError(placementReadyErr).Fatal("Placement receipt coordination is not ready")
			}
			if placementErr := triggerProcessor.ConfigureLivePreparedSourceAdmission(placementDestination); placementErr != nil {
				logger.WithError(placementErr).Fatal("Invalid prepared source admission configuration")
			}
			// Public routing and final viewer admission install unconditionally:
			// the whole placement contract ships together, and Commodore only
			// issues policy-bearing authority to a cell whose replicas attest
			// enforcement through the heartbeat ledger started below.
			publicPlacement, publicErr := federation.ConfigureLivePublicPlacement(placementDestination)
			if publicErr != nil {
				logger.WithError(publicErr).Fatal("Invalid public placement routing configuration")
			}
			foghornServer.SetIngestPlacementPreparer(publicPlacement.Ingest)
			handlers.SetIngestPlacementPreparer(publicPlacement.Ingest)
			foghornServer.SetViewerPlacementPreparer(publicPlacement.Viewer)
			handlers.SetViewerPlacementPreparer(publicPlacement.Viewer)
			// Stored media keeps storage affinity and takes the same policy
			// answer, so an artifact is never offered from a destination the
			// tenant's serving policy refuses.
			foghornServer.SetStoredMediaPlacementPermitter(publicPlacement.Viewer)
			handlers.SetStoredMediaPlacementPermitter(publicPlacement.Viewer)
			if admissionErr := triggerProcessor.ConfigureLiveViewerPlacementAdmission(publicPlacement, geoipReader, geoipCache); admissionErr != nil {
				logger.WithError(admissionErr).Fatal("Invalid viewer placement admission configuration")
			}
			if admissionErr := triggerProcessor.ConfigureLiveIngestPlacementAdmission(publicPlacement, geoipReader, geoipCache); admissionErr != nil {
				logger.WithError(admissionErr).Fatal("Invalid ingest placement admission configuration")
			}
			localauthority.SetPlacementEnforced(true)
			logger.Info("Signed-policy placement enforcement installed: public ingest/viewer routing, final viewer admission and prepared-source admission are active")
		}
	}
	if authorityStore != nil {
		// The heartbeat records this replica's enforcement state as it stands now;
		// a replica without the placement destination reports itself as not
		// enforcing and thereby withholds the cell's attestation.
		go authorityStore.RunReplicaHeartbeat(context.Background(), instanceID, version.Version, capabilityReporter, logger)
	}

	// Wire the cross-cluster artifact resolver so RelayResolve can
	// federate vod+/processing+ reads to the origin cluster when the
	// artifact isn't local — served from peer S3 (synced) or a peer-relay
	// grant (hot-but-unsynced). Without these deps RelayResolve silently
	// 404s on non-local artifacts (today's behavior).
	if peerManager != nil && fedClient != nil {
		control.SetCrossClusterArtifactDeps(&control.CrossClusterArtifactDeps{
			FedClient:      fedClient,
			PeerResolver:   peerManager,
			LocalClusterID: foghornCfg.ClusterID,
		})
	}

	// Wire the storage resolver factory + federated mint delegate into the
	// control package so processFreezePermissionRequest and
	// processThumbnailUploadRequest pick local-mint vs federated-mint per
	// artifact, using the same rule the federation server uses for
	// PrepareArtifact redirect emission.
	control.SetStorageResolverFactory(func(ctx context.Context, tenantID string) *storage.ClusterResolver {
		return &storage.ClusterResolver{
			LocalClusterID:       foghornCfg.ClusterID,
			LocalClusterServed:   control.IsServedCluster,
			LocalS3Backing:       localS3Backing,
			LocalS3ClientPresent: s3ForGRPC != nil,
			AdvertisedBacking:    clusterBacking.StorageBacking(ctx, tenantID),
			Logger:               logger,
			Metrics:              serviceResolutionRejected,
		}
	})
	if fedClient != nil && peerManager != nil {
		control.SetStorageDeleteDelegate(func(ctx context.Context, targetClusterID string, req *foghornfederationpb.DeleteStorageObjectsRequest) (*foghornfederationpb.DeleteStorageObjectsResponse, error) {
			addr := peerManager.GetPeerAddr(targetClusterID)
			if addr == "" {
				return &foghornfederationpb.DeleteStorageObjectsResponse{Accepted: false, Reason: "peer_unreachable"}, nil
			}
			return fedClient.DeleteStorageObjects(ctx, targetClusterID, addr, req)
		})
	}

	// Wire the shared artifact cleaner used by gRPC delete handlers and
	// the purge job. Uses the federation delete delegate when an
	// artifact's storage_cluster_id points to a peer cluster, the local
	// S3 client otherwise. Wired even when local S3 is absent
	// (storage-via-federation deployments) so remote rows still get
	// cleaned via the delegate.
	var deleteDelegate artifacts.DeleteDelegate
	if d := control.GetStorageDeleteDelegate(); d != nil {
		deleteDelegate = func(ctx context.Context, targetClusterID string, req *foghornfederationpb.DeleteStorageObjectsRequest) (*foghornfederationpb.DeleteStorageObjectsResponse, error) {
			return d(ctx, targetClusterID, req)
		}
	}
	// One fully-populated cleaner, shared by the gRPC delete handlers, the purge job, and stream cleanup so every
	// path agrees on backend identity. LocalBackendID (this cell's immutable store fingerprint) is what cleanup and the
	// multipart-ownership fence compare an object's recorded backend_id against (backend_id itself is written at upload
	// creation, and adopted at boot for pre-cut in-flight rows) to fail closed on a foreign or unattributed row.
	var artifactCleaner *artifacts.Cleaner
	if s3ForFederation != nil || deleteDelegate != nil {
		var localS3 artifacts.S3Client
		if s3ForFederation != nil {
			localS3 = s3ForFederation
		}
		artifactCleaner = &artifacts.Cleaner{
			LocalCluster:   foghornCfg.ClusterID,
			S3:             localS3,
			Delegate:       deleteDelegate,
			LocalBackendID: localBackendFingerprint(localS3),
		}
		foghornServer.SetArtifactCleaner(artifactCleaner)
	}
	erasureAuthority, err := erasureclient.NewAuthority(erasureclient.GRPCConfig{
		GRPCAddr: cfg.CommodoreGRPCAddr, ServerName: cfg.CommodoreGRPCTLSServerName, Logger: logger,
		ServiceToken: serviceToken, AllowInsecure: cfg.AllowInsecure, CACertFile: cfg.CAPath,
	})
	if err != nil {
		logger.WithError(err).Fatal("Failed to create the client that confirms account erasures")
	}
	defer func() { _ = erasureAuthority.Close() }()
	tenantEraser := &tenanterasure.Eraser{
		DB:       db,
		Logger:   logger,
		Confirm:  erasureAuthority.Confirm,
		Cleaner:  artifactCleaner,
		Cells:    slices.Compact([]string{controlCellID, foghornCfg.ClusterID}),
		Nodes:    func() (map[string]string, error) { return erasureNodes(placementMembership) },
		Terminal: control.TerminalNodes,
		MayHold: func(ctx context.Context, clusterID, tenantID string) (bool, error) {
			return control.NewTenantMediaHolders().ClusterMayHold(ctx, clusterID, tenantID)
		},
		Send: control.SendArtifactDelete,
	}
	if s3ForFederation != nil {
		tenantEraser.Objects = s3ForFederation
	}
	if redisStore != nil {
		tenantEraser.Keys = redisStore
	}
	foghornServer.SetTenantEraser(tenantEraser)
	relayAdvertiseAddr := foghornRelayAdvertiseAddr(cfg, advertiseAddr)
	if redisStore != nil && relayAdvertiseAddr != "" {
		relayPool := foghornpool.NewPool(foghornpool.PoolConfig{
			ServiceToken:  serviceToken,
			Timeout:       10 * time.Second,
			Logger:        logger,
			AllowInsecure: cfg.AllowInsecure,
			CACertFile:    cfg.CAPath,
			ServerName:    cfg.FoghornGRPCTLSServerName,
		})
		defer relayPool.Close()

		control.InitRelay(redisStore, instanceID, relayAdvertiseAddr, &relayPoolAdapter{pool: relayPool}, logger)
		relayServer = foghorngrpc.NewRelayServer(logger)

		logger.WithFields(logging.Fields{
			"external_advertise_addr": advertiseAddr,
			"instance_id":             instanceID,
			"relay_advertise_addr":    relayAdvertiseAddr,
		}).Info("HA command relay enabled")
		relayReady = true
	} else if haRequired {
		logger.WithFields(logging.Fields{
			"redis_configured": redisStore != nil,
			"advertise_addr":   relayAdvertiseAddr,
		}).Fatal("Redis Sentinel is configured but the HA command relay could not be enabled")
	}

	// Load the initial central projections before the external TLS listener
	// snapshots the served set. Both calls are independently bounded and
	// preserve the local/last-good snapshot on failure, so a control-plane
	// outage cannot prevent local media startup while a healthy multi-cluster
	// assignment is available to SNI immediately rather than an hour later.
	var initialClusterLoad sync.WaitGroup
	initialClusterLoad.Add(2)
	go func() {
		defer initialClusterLoad.Done()
		control.LoadServedClusters()
	}()
	go func() {
		defer initialClusterLoad.Done()
		control.LoadPlatformSharedClusters()
	}()
	initialClusterLoad.Wait()

	internalRegistrars := []control.ServiceRegistrar{foghornServer.RegisterServices}
	if federationServer != nil {
		internalRegistrars = append(internalRegistrars, federationServer.RegisterServices)
	}
	if relayServer != nil {
		internalRegistrars = append(internalRegistrars, relayServer.RegisterServices)
	}
	// server.Run binds both control gRPC ports and builds the servers in the
	// background, so waiting for TLS files or Navigator bundles never delays
	// the HTTP listeners.
	grpcServerConfig := control.GRPCServerConfig{
		InternalBindAddr:     internalGRPCBindAddr,
		ExternalBindAddr:     externalGRPCBindAddr,
		Logger:               logger,
		ServiceToken:         serviceToken,
		ServiceTokenAccepted: cfg.ServiceTokenAccepted,
		JWTSecret:            cfg.JWTSecret,
		ValidateSession:      sessionFeed.CheckSession,
		MetadataPolicy:       metadataPolicy,
		InternalRegistrars:   internalRegistrars,
	}
	controlDrain := newControlGRPCDrain(10*time.Second, func(ctx context.Context) {
		control.CleanupLocalConnOwners(ctx)
		if shutdownErr := triggerProcessor.Shutdown(ctx); shutdownErr != nil {
			logger.WithError(shutdownErr).Warn("Trigger processor shutdown did not finish cleanly; some client lifecycle batches may have been lost")
		}
		if reportErr := platformBlocklist.ReportHits(ctx); reportErr != nil {
			logger.WithError(reportErr).Warn("Blocklist hit counts of the last minute were not reported")
		}
		if waitErr := control.WaitDVRUploadFollowups(ctx); waitErr != nil {
			logger.WithError(waitErr).Warn("DVR repairs or chapter requeues started by stored segments were still running when the shutdown budget ran out")
		}
	})
	controlDrain.begin = func(ctx context.Context, closeListeners func()) {
		control.BeginShutdown(ctx, closeListeners, logger)
	}
	if commodoreClient != nil && authorityStore != nil {
		// Local persisted authority is immediately usable; replay only repairs
		// distribution drift and must not hold HTTP startup behind Commodore.
		go requestMediaAuthorityReplay(commodoreClient, mediaAuthorityCellID, logger)
	} else if commodoreReconnectNeeded {
		go reconnectCommodore(commodoreGRPCURL, serviceToken, mediaAuthorityCellID, logger, commodoreCache, clients, clientStatusGauge, clientReconnects, triggerProcessor, onCommodoreConnected)
	}

	// Start cert refresh loop (re-pushes ConfigSeed when Navigator renews wildcard certs)
	certRefreshCtx, certRefreshCancel := context.WithCancel(context.Background())
	defer certRefreshCancel()
	go control.StartCertRefreshLoop(certRefreshCtx, 1*time.Hour, logger)
	go control.StartCapacitySyncLoop(certRefreshCtx, time.Minute, logger)
	go control.StartConnAuthorityLoop(certRefreshCtx, control.ConnAuthorityCheckInterval)
	go control.StartBlockedAddressLoop(certRefreshCtx, blocklistcache.RefreshInterval, platformBlocklist.BlockedTargetAddresses, logger)
	go control.StartTerminalNodeLoop(certRefreshCtx, control.TerminalNodeCheckInterval, logger)
	control.StartReplacedCopyDropRetells(certRefreshCtx)
	go reportNodeAddressClaims(certRefreshCtx, metricsCollector.NewGauge(
		"node_address_claims",
		"Nodes whose base URL is an IP literal, by how it relates to their control connection's address on this replica",
		[]string{"claim"},
	), logger)
	go control.StartEdgeTelemetryRefreshLoop(certRefreshCtx, control.EdgeTelemetryRefreshInterval, logger)
	go control.StartTenantSuspensionLoop(certRefreshCtx, control.TenantSuspensionCheckInterval, logger)

	// Refresh served cluster assignments from Quartermaster every 5 minutes.
	clusterRefreshCtx, clusterRefreshCancel := context.WithCancel(context.Background())
	defer clusterRefreshCancel()
	go control.StartServedClustersRefresh(clusterRefreshCtx, 5*time.Minute, logger)

	// Reconcile managed (mist_native) streams onto connected Helmsmen every
	// 30 seconds. Each tick lists Commodore's desired state for every served
	// cluster, runs deterministic placement, and emits Apply / Retract
	// deltas against last_sent[node]. Reconnect handling: ForgetManagedStreamLastSent
	// is called from the connection cleanup so the next tick re-emits Apply
	// for whatever should be on the reconnected node.
	managedStreamCtx, managedStreamCancel := context.WithCancel(context.Background())
	defer managedStreamCancel()
	go control.StartManagedStreamReconciler(managedStreamCtx, 30*time.Second, logger)

	// Relay edge state to Quartermaster. Two paths:
	//   - delta coalescer: drains DNS-relevant deltas (health/caps/cluster/IP)
	//     within ~1s of the lifecycle event or stream disconnect.
	//   - 60s repair sync: re-publishes the full alive set so transient losses
	//     converge without an event.
	if qmClient != nil {
		startEdgeQuartermasterPublisher(qmClient, redisStore, instanceID, cfg.ClusterID, logger)
	}

	// Start the storage snapshot scheduler (once shortly after startup, then hourly)
	go startStorageSnapshotScheduler(triggerProcessor, logger)

	// Start retention job (marks expired assets as deleted)
	// A nil client must stay a nil interface: without Commodore nothing expires.
	var retentionChoices jobs.RetentionChoices
	if commodoreClient != nil {
		retentionChoices = commodoreClient
	}
	retentionJob := jobs.NewRetentionJob(jobs.RetentionConfig{
		Choices:        retentionChoices,
		RecoveryClient: purserClient,
		DB:             bgDB,
		Logger:         logger,
		Interval:       1 * time.Hour,
		RetentionDays:  30, // Failed-artifact cleanup horizon
		DecklogClient:  decklogClient,
	})
	retentionJob.Start()
	defer retentionJob.Stop()

	// DVR chapter sweeper. Rotates chapter boundaries on every recording
	// DVR: closes the current chapter when its end_ms has passed (the
	// closed row enters the finalization queue) and opens the next.
	chapterSweeper := jobs.NewChapterSweeper(jobs.ChapterSweeperConfig{
		DB:       bgDB,
		Logger:   logger,
		Interval: 1 * time.Minute,
	})
	chapterSweeper.Start()
	defer chapterSweeper.Stop()

	// Settles recordings whose media reached storage without the upload
	// report that repairs them: a recording failed with no playable segments
	// that now holds a stored segment completes, and its chapters return to
	// the finalization queue.
	settledDVRRepairer := jobs.NewSettledDVRRepairer(logger, 5*time.Minute)
	settledDVRRepairer.Start()
	defer settledDVRRepairer.Stop()

	// Dispatches the chapter finalization processing job to the recording
	// origin Helmsman once a chapter row reaches state='closed'. The
	// triggerProcessor doubles as the GatewayResolver and the
	// ProcessConfigCacher (same plumbing the normal VOD processing
	// dispatcher uses below) so chapter jobs carry a substituted
	// processes_json and the STREAM_PROCESS trigger that fires when
	// Mist boots processing+<hash> finds the cached config.
	chapterFinalizer := jobs.NewChapterFinalizationQueue(jobs.ChapterFinalizationQueueConfig{
		DB:              bgDB,
		Logger:          logger,
		GatewayResolver: triggerProcessor,
		ConfigCacher:    triggerProcessor,
	})
	control.SetChapterClosedNotifier(jobs.NotifyChapterFinalizationQueued)
	chapterFinalizer.Start()
	defer chapterFinalizer.Stop()

	// Reclaims source DVR segments after their covering chapters are
	// frozen on S3. Deletes local TS files via Helmsman + the recovery
	// bridge S3 objects directly.
	if s3ForFederation != nil {
		chapterReclaimCfg := jobs.ChapterReclaimSweepConfig{
			DB:       bgDB,
			Logger:   logger,
			S3Delete: s3ForFederation,
			S3Exists: s3ForFederation,
		}
		if peerManager != nil {
			chapterReclaimCfg.IsLeader = peerManager.IsLeader
		}
		chapterReclaimer := jobs.NewChapterReclaimSweep(chapterReclaimCfg)
		chapterReclaimer.Start()
		defer chapterReclaimer.Stop()
	}

	// Start stale freeze cleanup job (resets stuck freezing artifacts). It durably ENQUEUES each abandoned
	// attempt's staging object into foghorn.staging_cleanup_queue (transactionally with the reset); the
	// StagingCleanupJob below is what deletes them from S3 with retries.
	unsavedArtifactAge := metricsCollector.NewGauge("unsaved_artifact_oldest_age_seconds", "Age of the oldest ready clip or VOD without a saved copy in object storage", nil)
	staleFreezeJob := jobs.NewStaleFreezeCleanupJob(jobs.StaleFreezeCleanupConfig{
		DB:            bgDB,
		Logger:        logger,
		Interval:      1 * time.Minute,
		StaleAfter:    30 * time.Minute,
		OldestUnsaved: func(seconds float64) { unsavedArtifactAge.WithLabelValues().Set(seconds) },
	})
	staleFreezeJob.Start()
	defer staleFreezeJob.Stop()

	// Crash-recovery reconciler for the thumbnail publication state machine: re-drives attempts whose completion or
	// projection was lost, fails attempts abandoned past their lease and deletes displaced and failed ones (their
	// staging/version objects go to the staging-cleanup queue below).
	thumbnailRecoveryJob := jobs.NewThumbnailRecoveryJob(jobs.ThumbnailRecoveryConfig{
		DB:       bgDB,
		Logger:   logger,
		Interval: 1 * time.Minute,
		// Re-drive completions whose ThumbnailUploaded confirmation was lost (verify -> promote -> publish
		// against the staged objects), so a one-shot VOD thumbnail isn't orphaned when a send/crash loses it.
		Complete: func(ctx context.Context, attemptID string) (bool, error) {
			return control.CompleteThumbnailAttemptForRecovery(ctx, attemptID, logger)
		},
		// Re-drive published-but-unprojected attempts (a crash between the publish CAS and the deterministic
		// copy): re-project the winning version objects to the served key and, on success, expose has_thumbnails.
		Reproject: func(ctx context.Context, attemptID string) (bool, error) {
			return control.ReprojectPublishedThumbnailAttempt(ctx, attemptID)
		},
		// Bounded eventual convergence: past the max-copy window, re-copy the current winner to the deterministic
		// key once to correct any straggler overwrite from an earlier loser, then clear the reassert clock.
		Reassert: func(ctx context.Context, attemptID string) (bool, error) {
			return control.ReassertThumbnailProjection(ctx, attemptID)
		},
	})
	thumbnailRecoveryJob.Start()
	defer thumbnailRecoveryJob.Stop()

	// Start the staging cleanup worker: drains foghorn.staging_cleanup_queue (superseded/abandoned freeze
	// staging objects, enqueued transactionally at completion/recovery), deleting them from S3 in multi-object
	// requests with a capped backoff and removing the rows on success. This is the ONLY collector for freeze
	// staging objects; without S3 it does not run.
	if s3ForFederation != nil {
		stagingCleanupJob := jobs.NewStagingCleanupJob(jobs.StagingCleanupConfig{
			DB:             bgDB,
			S3:             s3ForFederation,
			Logger:         logger,
			LocalBackendID: localBackendFingerprint(s3ForFederation),
		})
		stagingCleanupJob.Start()
		defer stagingCleanupJob.Stop()
	}

	// Start creation-command expiry job (terminalizes artifact-creation ledger rows
	// stranded 'accepted' after a handler crashed between the accept and its terminal
	// write — see GetArtifactCreationStatus). CAS-rejects only rows past the hard
	// deadline with no artifact, so a still-running or committed create is never
	// touched. This is the sole writer that terminalizes strands; the status read path
	// only reads.
	creationCommandExpiryJob := jobs.NewCreationCommandExpiryJob(jobs.CreationCommandExpiryConfig{
		DB:       bgDB,
		Logger:   logger,
		Interval: 1 * time.Minute,
		Deadline: 15 * time.Minute,
	})
	creationCommandExpiryJob.Start()
	defer creationCommandExpiryJob.Stop()

	historyRetentionJob := jobs.NewHistoryRetentionJob(bgDB, logger)
	historyRetentionJob.Start()
	defer historyRetentionJob.Stop()

	thumbnailBackfillJob := jobs.NewThumbnailBackfillJob(bgDB, logger)
	thumbnailBackfillJob.Start()
	defer thumbnailBackfillJob.Stop()

	mediaIndexRebuildJob := jobs.NewMediaIndexRebuildJob(bgDB, logger)
	mediaIndexRebuildJob.Start()
	defer mediaIndexRebuildJob.Stop()

	// Start completing-VOD recovery job (converges uploads stranded in 'completing' after an ambiguous
	// S3 completion error — see CompleteVodUpload). Needs S3 to probe object existence; skipped when
	// no S3 is configured. Uses s3ForFederation (a *storage.S3Client with Exists + BuildS3URL).
	if s3ForFederation != nil {
		completingVodRecoveryJob := jobs.NewCompletingVodRecoveryJob(jobs.CompletingVodRecoveryConfig{
			DB:             bgDB,
			S3:             s3ForFederation,
			Logger:         logger,
			Interval:       2 * time.Minute,
			StaleAfter:     5 * time.Minute,
			FailAfter:      1 * time.Hour,
			LocalBackendID: localBackendFingerprint(s3ForFederation),
		})
		completingVodRecoveryJob.Start()
		defer completingVodRecoveryJob.Stop()

		// Start aborting-VOD recovery job (converges aborts stranded in 'aborting' after an interrupted
		// AbortVodUpload — see AbortVodUpload). Needs S3 to re-run the multipart abort idempotently;
		// skipped when no S3 is configured. Uses the same s3ForFederation *storage.S3Client.
		abortingVodRecoveryJob := jobs.NewAbortingVodRecoveryJob(jobs.AbortingVodRecoveryConfig{
			DB:             bgDB,
			S3:             s3ForFederation,
			Logger:         logger,
			Interval:       2 * time.Minute,
			StaleAfter:     5 * time.Minute,
			LocalBackendID: localBackendFingerprint(s3ForFederation),
		})
		abortingVodRecoveryJob.Start()
		defer abortingVodRecoveryJob.Stop()
	}

	// Fail clips and VODs waiting on a processing job that no longer exists.
	orphanedProcessingJob := jobs.NewOrphanedProcessingArtifactJob(jobs.OrphanedProcessingArtifactConfig{DB: bgDB, Logger: logger})
	orphanedProcessingJob.Start()
	defer orphanedProcessingJob.Stop()

	// Start DVR starting-recovery job (converges recordings stranded in 'starting' after a lost node
	// ack — see StartDVR). Reads the persisted dvr_start_dispatch descriptor to idempotently re-dispatch
	// the start (or drain a compensating stop / finalize failed) with no external routing dependency.
	dvrStartingRecoveryJob := jobs.NewDVRStartingRecoveryJob(jobs.DVRStartingRecoveryConfig{
		DB:         bgDB,
		StopDB:     db,
		Logger:     logger,
		Interval:   1 * time.Minute,
		StaleAfter: 2 * time.Minute,
		FailAfter:  15 * time.Minute,
	})
	dvrStartingRecoveryJob.Start()
	defer dvrStartingRecoveryJob.Stop()

	// Replay the durable DVR start intent for record:true sessions whose async StartDVR was
	// lost to a crash (the intent is persisted on the ingest_sessions row before the push
	// is approved; this job creates the recording if no artifact exists yet).
	dvrIntentRecoveryJob := jobs.NewDVRIntentRecoveryJob(jobs.DVRIntentRecoveryConfig{
		Logger:  logger,
		Starter: foghornServer,
	})
	dvrIntentRecoveryJob.Start()
	defer dvrIntentRecoveryJob.Stop()
	control.SetUnrecordedSessionHandler(dvrIntentRecoveryJob.RecordSessionNow)

	// Retire ingest sessions whose admission never confirmed its source projection, purge expired
	// close-before-insert tombstones, and (on the lost-node lease holder) end the sessions of a node
	// that stays without a control connection and without evidence of life past the lost-node window.
	// Shorter control loss ends no session: a publisher on another node takes the stream over, and a
	// returning node's registration reconciles its own.
	ingestSessionReaperJob := jobs.NewIngestSessionReaperJob(jobs.IngestSessionReaperConfig{
		Logger: logger,
	})
	var publisherRecoveryLeader func() bool
	if peerManager != nil {
		publisherRecoveryLeader = peerManager.IsLeader
	}
	publisherAdmissionRecovery := jobs.NewPublisherAdmissionRecoveryJob(commodoreClient, logger, publisherRecoveryLeader)
	publisherAdmissionRecovery.Start()
	defer publisherAdmissionRecovery.Stop()
	ingestSessionReaperJob.Start()
	defer ingestSessionReaperJob.Stop()

	// Apply durable source-offline transitions. The worker holds the stream advisory lock across the
	// authority recheck and idempotent effects, so reconnect admission cannot interleave with teardown.
	ingestOfflineEffectsJob := jobs.NewIngestOfflineEffectsJob(jobs.IngestOfflineEffectsConfig{
		Logger:         logger,
		Apply:          triggerProcessor.ApplyOfflineEffect,
		LeaderInstance: triggerProcessor.FederationLeaderInstance,
	})
	ingestOfflineEffectsJob.Start()
	defer ingestOfflineEffectsJob.Stop()

	// Apply durable admission effects (push-target activation, prior-owner drain, federation live
	// broadcast) — the once-only obligations persisted with each projection confirmation. Unlike
	// the offline worker, this worker splits lock-only DB phases around an unlocked I/O phase;
	// acknowledgements can land during dispatch. A crash on any replica is replayed by its siblings.
	ingestAdmissionEffectsJob := jobs.NewIngestAdmissionEffectsJob(jobs.IngestAdmissionEffectsConfig{
		Logger: logger,
		Apply:  triggerProcessor.ApplyAdmissionEffect,
	})
	ingestAdmissionEffectsJob.Start()
	defer ingestAdmissionEffectsJob.Stop()

	// Keep Commodore's record of where each stream is being published current
	// for push and direct pull ingest. Admission claims that placement once, under
	// a short lease; without this the claim lapses under a still-connected
	// publisher and endpoint resolution stops routing their reconnects here.
	// The cadence is derived from that lease inside the job, so it is not
	// restated (and cannot drift) here.
	placementCfg := jobs.ActiveIngestPlacementConfig{
		Logger: logger,
		Sources: func(ctx context.Context) ([]jobs.LiveIngest, error) {
			live, err := control.LocallyPublishedStreams(ctx)
			if err != nil {
				return nil, err
			}
			out := make([]jobs.LiveIngest, 0, len(live))
			for _, s := range live {
				out = append(out, jobs.LiveIngest{
					TenantID:            s.TenantID,
					InternalName:        s.InternalName,
					ClusterID:           s.ClusterID,
					ClaimToken:          s.ClaimToken,
					StrictLeaseOwner:    s.StrictLeaseOwner,
					PublisherLeaseEpoch: s.PublisherLeaseEpoch,
					NodeID:              s.OwnerNodeID, ControlCellID: controlCellID,
				})
			}
			return out, nil
		},
		ClaimLost: func(ctx context.Context, refused *commodorepb.ActiveIngestStream) error {
			_, _, err := control.RetireIngestSessionByClaim(ctx, refused.GetTenantId(), refused.GetInternalName(), refused.GetClaimToken(), logger)
			return err
		},
	}
	// Assigned only when present: a nil *GRPCClient in the interface field
	// would read as non-nil and the job would start and then dereference it.
	if commodoreClient != nil {
		placementCfg.Syncer = commodoreClient
	}
	activeIngestPlacementJob := jobs.NewActiveIngestPlacementJob(placementCfg)
	activeIngestPlacementJob.Start()
	defer activeIngestPlacementJob.Stop()

	// Start orphan reconciliation job (retries failed deletions)
	orphanCleanupJob := jobs.NewOrphanCleanupJob(jobs.OrphanCleanupConfig{
		DB:       bgDB,
		Logger:   logger,
		Interval: 5 * time.Minute,
		MaxAge:   30 * time.Minute,
	})
	orphanCleanupJob.Start()
	defer orphanCleanupJob.Stop()

	// Start purge job (hard-deletes old soft-deleted records, frees S3
	// bytes via the shared cleaner so cross-cluster deletes route
	// through the federation delegate). Reuses the SAME fully-populated
	// cleaner wired into the gRPC delete handlers above, so both paths
	// resolve the recorded backend identically (nil when no S3/delegate).
	purgeCleaner := artifactCleaner
	purgeDeletedJob := jobs.NewPurgeDeletedJob(jobs.PurgeDeletedConfig{
		DB:                      bgDB,
		Logger:                  logger,
		Interval:                24 * time.Hour,
		RetentionAge:            artifacts.DeletedArtifactRetention,
		Cleaner:                 purgeCleaner,
		AllowCrossClusterDelete: federationServer != nil,
		Choices:                 retentionChoices,
	})
	purgeDeletedJob.Start()
	defer purgeDeletedJob.Stop()

	// Drains foghorn.stream_cleanup_obligation: sweeps a deleted LIVE stream's thumbnail bytes (no artifact row, so
	// purge/GC never reach it) and drops the control rows, retried from the durable tombstone until confirmed gone.
	// Reuses the purge cleaner so cross-cluster bytes route through the same federation delegate.
	streamCleanupJob := jobs.NewStreamCleanupJob(jobs.StreamCleanupConfig{
		DB:       bgDB,
		Cleaner:  purgeCleaner,
		Logger:   logger,
		Interval: 1 * time.Minute,
	})
	streamCleanupJob.Start()
	defer streamCleanupJob.Stop()

	// Start artifact reconciler (retries failed syncs, advances pending, onboards orphaned)
	artifactReconciler := jobs.NewArtifactReconciler(jobs.ArtifactReconcilerConfig{
		DB:              bgDB,
		S3Client:        s3ForReconciler,
		CommodoreClient: commodoreClient,
		SendFreeze:      control.SendFreezeRequest,
		Logger:          logger,
		Interval:        5 * time.Minute,
		ClusterID:       foghornCfg.ClusterID,
		OnNodeIndexed: func(ctx context.Context, artifactHash, nodeID string) {
			if err := control.RefreshNodeCopy(ctx, artifactHash, nodeID); err != nil {
				logger.WithError(err).WithField("artifact_hash", artifactHash).Warn("Failed to emit node-copy GAINED after reconciler index")
			}
		},
		ServedClusterIDs: control.ServedClustersSnapshot,
	})
	artifactReconciler.Start()
	defer artifactReconciler.Stop()
	control.SetOnArtifactMapUpdated(func(nodeID string) {
		logger.WithField("node_id", nodeID).Debug("Triggering immediate artifact reconciliation after artifact map update")
		artifactReconciler.Trigger()
	})
	control.SetOnCatalogDirty(func() {
		logger.Debug("Triggering immediate catalog projection after committed lifecycle mutation")
		artifactReconciler.Trigger()
	})

	// Node-copy telemetry reconciliation: emit GAINED for present copies that have never been
	// emitted (last_emitted_version=0). This is emission CORRECTNESS — rows on a fresh projection and
	// rows created by non-emitting writers (DVR-start / reconciler / segment inserts) — NOT loss
	// recovery: the durable, authoritative record of node copies is foghorn.artifact_nodes
	// itself (self-healing from ~10s node reports), and the ClickHouse projection is analytics-
	// only. Each row is emitted once (its last_emitted_version then becomes >0) under FOR UPDATE,
	// so this is idempotent, mints no fake history for stable rows, can't resurrect an evicted
	// copy, and is safe on every replica. Runs immediately on boot, then on a slow timer.
	go func() {
		ticker := jobs.NewJobTicker("node-copy-reconcile", 5*time.Minute, 0)
		defer ticker.Stop()
		for {
			if n, err := control.ReconcileNodeCopies(context.Background()); err != nil {
				logger.WithError(err).Warn("Node-copy reconciliation pass failed")
			} else if n > 0 {
				logger.WithField("emitted", n).Debug("Node-copy reconciliation seeded copies")
			}
			<-ticker.C
		}
	}()

	// Start processing job dispatcher (routes VOD processing jobs to edge nodes)
	processingDispatcher := jobs.NewProcessingDispatcher(jobs.ProcessingDispatcherConfig{
		DB:             bgDB,
		Logger:         logger,
		OnCatalogDirty: control.NotifyCatalogDirty,
	})
	processingDispatcher.SetProcessConfigCacher(triggerProcessor)
	processingDispatcher.SetGatewayResolver(triggerProcessor)
	processingDispatcher.SetImportAdmission(triggerProcessor)

	// Initialize VOD processing pipeline. Completed/failed results are handled atomically in
	// control.processProcessingJobResult — there is no duplicate result callback.
	// CompleteVodUpload starts the pipeline on a user request, so it runs on the request pool.
	foghorngrpc.InitVodPipeline(db, logger, decklogClient)
	control.SetProcessConfigCacheUpdater(triggerProcessor.CacheProcessConfig)
	// Exhaustion (max retries) marks the artifact failed + emits lifecycle directly in the
	// dispatcher's recoverStale (failVODArtifact / failClipArtifact) — no separate callback that
	// would double-write.
	processingDispatcher.Start()
	defer processingDispatcher.Stop()

	// /ready carries no control-plane dependency checks: this instance keeps
	// serving media from local authority while Commodore, Quartermaster,
	// Decklog, or Navigator are down. It reports only its own control gRPC
	// listeners, which server.Run marks unready until they are built, and the
	// drain window. Database, HA relay, and control-plane client state stay on
	// /health.
	readiness := monitoring.NewReadinessChecker("foghorn", version.Version)
	publicRouter, internalRouter := configureFoghornHTTPRouters(
		server.RouterSpec{
			Service: "foghorn",
			Logger:  logger,
			Health:  healthChecker,
			Ready:   readiness,
			Metrics: metricsCollector,
			Runtime: cfg.HTTPRuntime,
		},
		server.RouterSpec{
			Service:            "foghorn",
			Logger:             logger,
			Health:             healthChecker,
			Ready:              readiness,
			Metrics:            metricsCollector,
			Runtime:            cfg.HTTPRuntime,
			DebugToken:         cfg.ServiceToken,
			DebugTokenAccepted: cfg.ServiceTokenAccepted,
			DebugConfig:        func() any { return liveConfig.Get() },
			DebugConfigOptions: configOptions,
		},
	)

	refreshDone := make(chan struct{})
	defer close(refreshDone)
	go func() {
		ticker := time.NewTicker(control.BalancerCapabilityRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if refreshed := control.RefreshLocalBalancerCapabilities(); refreshed > 0 {
					logger.WithField("nodes", refreshed).Debug("Refreshed Mist balancer capabilities")
				}
			case <-refreshDone:
				return
			}
		}
	}()

	internalGRPCHost, internalGRPCPort, splitErr := net.SplitHostPort(internalGRPCBindAddr)
	if splitErr != nil {
		logger.WithError(splitErr).Fatal("Invalid FOGHORN_INTERNAL_GRPC_BIND_ADDR")
	}
	externalGRPCHost, externalGRPCPort, splitErr := net.SplitHostPort(externalGRPCBindAddr)
	if splitErr != nil {
		logger.WithError(splitErr).Fatal("Invalid FOGHORN_EXTERNAL_GRPC_BIND_ADDR")
	}
	server.RegisterEnvFileReload("foghorn", logger)
	runErr := server.Run(context.Background(), server.RunSpec{
		Service:   "foghorn",
		Logger:    logger,
		Ready:     readiness,
		BindAddrs: cfg.BindAddrs,
		HTTP: []server.HTTPListener{
			{Name: "public", BindAddr: cfg.PublicHTTPBindAddr, Port: cfg.Port, Handler: publicRouter},
			{Name: "internal", BindAddr: cfg.InternalHTTPBindAddr, Port: cfg.InternalHTTPPort, Handler: internalRouter},
		},
		GRPC: []server.GRPCListener{
			{Name: "internal", BindAddr: internalGRPCHost, Port: internalGRPCPort, Build: controlDrain.internalBuild(func(ctx context.Context) (*grpc.Server, error) {
				return control.BuildInternalGRPCServer(ctx, grpcServerConfig)
			})},
			// Edge Helmsman control streams and PreRegisterEdge dial this
			// listener from outside the mesh.
			{Name: "external", BindAddr: externalGRPCHost, Port: externalGRPCPort, AllInterfaces: true, Build: controlDrain.externalBuild(func(ctx context.Context) (*grpc.Server, error) {
				return control.BuildExternalGRPCServer(ctx, grpcServerConfig)
			})},
		},
		OnReload: []server.ReloadCallback{liveConfig.Reload},
		// Conn-owner cleanup, the trigger flush, and the control gRPC stop run
		// before any listener stops, while HelmsmanControl streams are still
		// registered.
		OnDrain: []func(context.Context){controlDrain.onDrain},
		// The ConfigSeed acknowledgement workers and the domain event relay stop
		// after every listener, so events committed by in-flight requests stay queued.
		OnShutdown: []func(context.Context){func(context.Context) {
			stopConfigSeedAckOutbox()
			stopDomainEvents()
		}},
	})
	if runErr != nil {
		logger.WithError(runErr).Fatal("Foghorn server exited with error")
	}
}

func foghornRelayAdvertiseAddr(cfg *appconfig.Foghorn, fallbackAddr string) string {
	if cfg.RelayAdvertiseAddr != "" {
		return cfg.RelayAdvertiseAddr
	}
	relayHost := cfg.RelayAdvertiseHost
	if relayHost == "" {
		relayHost = cfg.AdvertiseHost
	}
	if relayHost == "" {
		host, _, err := net.SplitHostPort(strings.TrimSpace(fallbackAddr))
		if err == nil {
			relayHost = host
		}
	}
	if relayHost == "" {
		if cfg.IsProduction() {
			return ""
		}
		relayHost = "127.0.0.1"
	}
	relayPort := appconfig.PortOfBindAddr(cfg.InternalGRPCBindAddr, servicedefs.FoghornInternalGRPCPort)
	return net.JoinHostPort(relayHost, strconv.Itoa(relayPort))
}

// controlListenerMetadata marks this instance's Quartermaster registration as
// its internal control listener, which Quartermaster routes mesh clients to by
// this marker, and carries the external listener's port that Quartermaster
// hands enrolling edges.
func controlListenerMetadata(cfg *appconfig.Foghorn, instanceID string) map[string]string {
	return map[string]string{
		"foghorn_listener":   "internal_control",
		"instance_id":        instanceID,
		"external_grpc_port": strconv.Itoa(cfg.ExternalGRPCPort()),
	}
}

func reconnectQuartermaster(
	grpcAddr string,
	serviceToken string,
	logger logging.Logger,
	clients *clientState,
	statusGauge *prometheus.GaugeVec,
	reconnects *prometheus.CounterVec,
	triggerProcessor *triggers.Processor,
) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		settings := appconfig.Current()
		client, err := qmclient.NewGRPCClient(qmclient.GRPCConfig{
			GRPCAddr:      grpcAddr,
			Timeout:       30 * time.Second,
			Logger:        logger,
			ServiceToken:  serviceToken,
			AllowInsecure: settings.AllowInsecure,
			CACertFile:    settings.CAPath,
			ServerName:    settings.QuartermasterGRPCTLSServerName,
		})
		if err != nil {
			clients.setQuartermaster(false, err)
			statusGauge.WithLabelValues("quartermaster").Set(0)
			reconnects.WithLabelValues("quartermaster", "failure").Inc()
			logger.WithError(err).Warn("Quartermaster reconnect failed")
			continue
		}
		clients.setQuartermaster(true, nil)
		statusGauge.WithLabelValues("quartermaster").Set(1)
		reconnects.WithLabelValues("quartermaster", "success").Inc()
		control.SetQuartermasterClient(client)
		handlers.SetQuartermasterClient(client)
		startReleaseReconciler(client, logger)
		if triggerProcessor != nil {
			triggerProcessor.SetQuartermasterClient(client)
		}
		logger.Info("Quartermaster reconnected")
		return
	}
}

func startReleaseReconciler(qmClient *qmclient.GRPCClient, logger logging.Logger) {
	if qmClient == nil {
		return
	}
	releaseReconcilerClient.Store(qmClient)
	releaseReconcilerOnce.Do(func() {
		interval := time.Duration(appconfig.Current().EdgeReleaseReconcileIntervalSeconds) * time.Second
		orchestrator.StartReleaseReconciler(context.Background(), releaseReconcilerClient.Load, interval, logger)
	})
}

func reconnectCommodore(
	grpcAddr string,
	serviceToken string,
	controlCellID string,
	logger logging.Logger,
	commodoreCache *cache.Cache,
	clients *clientState,
	statusGauge *prometheus.GaugeVec,
	reconnects *prometheus.CounterVec,
	triggerProcessor *triggers.Processor,
	onConnected func(*commodore.GRPCClient),
) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		settings := appconfig.Current()
		client, err := commodore.NewGRPCClient(commodore.GRPCConfig{
			GRPCAddr:      grpcAddr,
			Timeout:       30 * time.Second,
			Logger:        logger,
			Cache:         commodoreCache,
			ServiceToken:  serviceToken,
			AllowInsecure: settings.AllowInsecure,
			CACertFile:    settings.CAPath,
			ServerName:    settings.CommodoreGRPCTLSServerName,
		})
		if err != nil {
			clients.setCommodore(false, err)
			statusGauge.WithLabelValues("commodore").Set(0)
			reconnects.WithLabelValues("commodore", "failure").Inc()
			logger.WithError(err).Warn("Commodore reconnect failed")
			continue
		}
		clients.setCommodore(true, nil)
		statusGauge.WithLabelValues("commodore").Set(1)
		reconnects.WithLabelValues("commodore", "success").Inc()
		handlers.SetCommodoreClient(client)
		control.SetCommodoreClient(client)
		if triggerProcessor != nil {
			triggerProcessor.SetCommodoreClient(client)
		}
		if control.StreamRegistryInstance != nil {
			control.StreamRegistryInstance.SetCommodoreClient(client)
		}
		if onConnected != nil {
			onConnected(client)
		}
		requestMediaAuthorityReplay(client, controlCellID, logger)
		logger.Info("Commodore reconnected")
		return
	}
}

func requestMediaAuthorityReplay(client *commodore.GRPCClient, controlCellID string, logger logging.Logger) bool {
	if client == nil || strings.TrimSpace(controlCellID) == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	store := control.LocalMediaAuthorityStore()
	if store == nil {
		return false
	}
	if err := store.Reconcile(ctx, client.RequestMediaAuthorityReplayIfDrifted); err != nil {
		logger.WithError(err).WithField("control_cell_id", controlCellID).Warn("Failed to request media authority replay")
		return false
	}
	logger.WithField("control_cell_id", controlCellID).Info("Checked media authority recovery")
	return store.RecoveryInProgress()
}

// runMediaAuthorityRestoreFence ends the startup fence when there is no control
// plane to answer (an unreachable control plane does not stop the cell), and
// keeps summarising what the cell holds while one is owed (Store.SummaryOwed).
// It also follows the fence as other replicas of the cell raise or lower it.
func runMediaAuthorityRestoreFence(store *localauthority.Store, client func() *commodore.GRPCClient, controlCellID string, logger logging.Logger) {
	if client() == nil {
		settleCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := store.SettleFence(settleCtx, localauthority.FenceCheck{}); err != nil {
			logger.WithError(err).Warn("Could not settle the media authority restore fence")
		}
		cancel()
	}
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for range timer.C {
		delay := 30 * time.Second
		reloadCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := store.ReloadFence(reloadCtx); err != nil {
			logger.WithError(err).Warn("Could not reload the media authority restore fence")
		}
		cancel()
		// Summarise again while a durable fence waits for a match, and until the
		// control plane has answered once: a first summary lost to an outage is
		// retried on the same connection once the control plane is back.
		if current := client(); current != nil && store.SummaryOwed() {
			if requestMediaAuthorityReplay(current, controlCellID, logger) {
				delay = time.Second
			}
		}
		timer.Reset(delay)
	}
}

const (
	edgeQMPublisherLeaseRole = "quartermaster_reporter"
	edgeQMPublisherLeaseTTL  = 15 * time.Second
)

// edgeReporterCellID is this Foghorn's CLUSTER_ID. Node liveness carries it so
// Quartermaster knows which cell controls each edge.
var edgeReporterCellID string

func startEdgeQuartermasterPublisher(qm *qmclient.GRPCClient, store *state.RedisStateStore, instanceID, cellID string, log logging.Logger) {
	edgeReporterCellID = cellID
	if store == nil {
		go startEdgeDNSDeltaCoalescer(qm, log)
		go startEdgeHealthSync(qm, log)
		return
	}
	go runEdgeQuartermasterPublisher(qm, store, instanceID, log)
}

func runEdgeQuartermasterPublisher(qm *qmclient.GRPCClient, store *state.RedisStateStore, instanceID string, log logging.Logger) {
	deltaTicker := time.NewTicker(1 * time.Second)
	defer deltaTicker.Stop()
	healthTicker := time.NewTicker(60 * time.Second)
	defer healthTicker.Stop()

	leaseHeld := false
	var lastLeaseErrLog time.Time
	ensureLease := func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		ok, err := store.TryAcquireLease(ctx, edgeQMPublisherLeaseRole, instanceID, edgeQMPublisherLeaseTTL)
		cancel()
		if err != nil {
			now := time.Now()
			if lastLeaseErrLog.IsZero() || now.Sub(lastLeaseErrLog) >= 30*time.Second {
				log.WithError(err).Warn("edge Quartermaster publisher lease check failed")
				lastLeaseErrLog = now
			}
			return false
		}
		if ok && !leaseHeld {
			log.WithField("instance_id", instanceID).Info("Acquired edge Quartermaster publisher lease")
		}
		if !ok && leaseHeld {
			log.WithField("instance_id", instanceID).Warn("Lost edge Quartermaster publisher lease")
		}
		leaseHeld = ok
		return ok
	}

	for {
		select {
		case <-deltaTicker.C:
			if ensureLease() {
				publishEdgeDNSDeltas(qm, log)
			}
		case <-healthTicker.C:
			if ensureLease() {
				publishEdgeHealthSnapshot(qm, log)
			}
		}
	}
}

// startEdgeHealthSync re-publishes every known node — healthy AND unhealthy —
// to Quartermaster every 60s as a repair signal. The delta coalescer carries
// the fast path; this loop catches anything the coalescer missed (lost gRPC
// call, restart) including unhealthy tombstones that AliveNodeIDs would
// filter out.
func startEdgeHealthSync(qm *qmclient.GRPCClient, log logging.Logger) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		publishEdgeHealthSnapshot(qm, log)
	}
}

// reportNodeAddressClaims counts how each node's self-reported IP relates to
// the address it connects from, and logs a public address that is not its own.
// It changes no routing or DNS.
func reportNodeAddressClaims(ctx context.Context, gauge *prometheus.GaugeVec, log logging.Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	logged := map[string]state.AddressClaim{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		claims := state.DefaultManager().NodeAddressClaims()
		counts := map[state.AddressClaim]int{}
		for nodeID, claim := range claims {
			counts[claim]++
			if claim == state.AddressClaimOther && logged[nodeID] != claim {
				log.WithField("node_id", nodeID).Warn("Node reports a public address other than the one it connects from")
			}
		}
		logged = claims
		for _, claim := range state.AddressClaims {
			gauge.WithLabelValues(string(claim)).Set(float64(counts[claim]))
		}
	}
}

func publishEdgeHealthSnapshot(qm edgeReporter, log logging.Logger) {
	snaps := state.DefaultManager().AllReportedNodes(15 * time.Minute)
	if err := reportEdges(qm, snaps, 10*time.Second); err != nil {
		log.WithError(err).WithField("count", len(snaps)).Warn("edge health sync failed; retrying")
	}
}

// startEdgeDNSDeltaCoalescer drains DNS-relevant deltas on a ~1s window and
// pushes them to Quartermaster. Coalescing protects against flap (caps
// flickering, stream rapid-reconnect) without sacrificing latency.
func startEdgeDNSDeltaCoalescer(qm *qmclient.GRPCClient, log logging.Logger) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		publishEdgeDNSDeltas(qm, log)
	}
}

func publishEdgeDNSDeltas(qm edgeReporter, log logging.Logger) {
	if !edgeReportRetry.due(time.Now()) {
		return
	}
	deltas := state.DefaultManager().ConsumeDNSRelevantDeltas()
	if err := reportEdges(qm, deltas, 5*time.Second); err != nil {
		log.WithError(err).WithField("count", len(deltas)).Warn("edge DNS delta push failed; retrying")
	}
}

func snapshotToProto(s state.NodeDNSSnapshot) *quartermasterpb.NodeAliveness {
	node := nodeAlivenessFromSnapshot(s)
	if !s.ObservedAt.IsZero() {
		node.ObservedAt = timestamppb.New(s.ObservedAt)
	}
	return node
}

func nodeAlivenessFromSnapshot(s state.NodeDNSSnapshot) *quartermasterpb.NodeAliveness {
	return &quartermasterpb.NodeAliveness{
		NodeId:    s.NodeID,
		IsHealthy: s.IsHealthy,
		ClusterId: s.ClusterID,
		// ExternalIp is sent only when Foghorn could parse an IP literal out
		// of base_url; QM rejects malformed values rather than coerce.
		ExternalIp: s.ExternalIP,
		Capabilities: &quartermasterpb.EdgeCapabilities{
			Ingest:     s.CapIngest,
			Egress:     s.CapEdge,
			Storage:    s.CapStorage,
			Processing: s.CapProcessing,
		},
	}
}

func relayHealthResult(relayReady, haRequired bool) monitoring.CheckResult {
	if relayReady {
		return monitoring.CheckResult{Status: monitoring.StatusHealthy}
	}
	if haRequired {
		return monitoring.CheckResult{
			Status:  monitoring.StatusUnhealthy,
			Message: "HA relay required but not ready",
		}
	}
	return monitoring.CheckResult{
		Status:  monitoring.StatusDegraded,
		Message: "HA relay not ready",
	}
}

// The first storage snapshot runs shortly after startup instead of an hour
// later, so storage usage has a fresh sample after every restart. The delay
// gives connected nodes time to report their artifact inventories.
const (
	storageSnapshotInitialDelay = 2 * time.Minute
	storageSnapshotInterval     = time.Hour
)

func startStorageSnapshotScheduler(p *triggers.Processor, logger logging.Logger) {
	runStorageSnapshotSchedule(context.Background(), storageSnapshotInitialDelay, storageSnapshotInterval, p.GenerateAndSendStorageSnapshots, logger)
}

func runStorageSnapshotSchedule(ctx context.Context, initialDelay, interval time.Duration, generate func() error, logger logging.Logger) {
	run := func() {
		if err := generate(); err != nil {
			logger.WithError(err).Error("Failed to generate and enqueue storage snapshots")
		}
	}

	initial := time.NewTimer(initialDelay)
	defer initial.Stop()
	select {
	case <-ctx.Done():
		return
	case <-initial.C:
		run()
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// configureFoghornHTTPRouters builds the public and internal routers. Only the
// internal spec should carry a DebugToken, so pprof and /debug/config are
// never served on the public listener.
func configureFoghornHTTPRouters(publicSpec, internalSpec server.RouterSpec) (*gin.Engine, *gin.Engine) {
	publicRouter := server.NewServiceRouter(publicSpec)
	internalRouter := server.NewServiceRouter(internalSpec)

	internalRead := internalRouter.Group("", handlers.RequireInternalRead())
	internalRead.GET("/nodes/overview", handlers.HandleNodesOverview)
	internalRead.GET("/nodes/:node_id/drain-status", handlers.HandleGetNodeDrainStatus)
	internalRead.GET("/dashboard", handlers.HandleRootPage)
	internalRead.GET("/debug/cache/stream-context", handlers.HandleStreamContextCache)
	internalRead.GET("/debug/stream-registry", handlers.HandleStreamRegistry)
	internalRead.GET("/debug/served-clusters", handlers.HandleServedClusters)
	internalRouter.PUT("/nodes/:node_id/mode", handlers.RequireInternalMutation(), handlers.HandleSetNodeMaintenanceMode)

	publicRouter.GET("/play/*path", handlers.HandleGenericViewerPlayback)
	publicRouter.GET("/resolve/*path", handlers.HandleGenericViewerPlayback)
	publicRouter.GET("/ingest/:streamKey", handlers.HandleIngestFrontDoor)
	publicRouter.POST("/ingest/:streamKey", handlers.HandleIngestFrontDoor)
	publicRouter.GET("/ingest/", handlers.HandleIngestFrontDoor)
	publicRouter.POST("/ingest/", handlers.HandleIngestFrontDoor)
	publicRouter.POST("/webhooks/livepeer/auth", handlers.HandleLivepeerAuth)

	publicRouter.NoRoute(handlers.AuthorizedMistSourceHandler)
	internalRouter.NoRoute(handlers.RequireInternalSourceAccess(), handlers.MistSourceHandler)
	return publicRouter, internalRouter
}

// relayPoolAdapter wraps FoghornPool to satisfy control.CommandRelayPool.
type relayPoolAdapter struct {
	pool *foghornpool.FoghornPool
}

func (a *relayPoolAdapter) GetOrCreate(key, addr string) (control.CommandRelayClient, error) {
	client, err := a.pool.GetOrCreate(key, addr)
	if err != nil {
		return nil, err
	}
	return client, nil
}
