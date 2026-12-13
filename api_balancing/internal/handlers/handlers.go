package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/federation"
	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"frameworks/api_balancing/internal/state"
	"frameworks/api_balancing/internal/triggers"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	purserclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pullsource"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/x402"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var (
	db                  *sql.DB
	logger              logging.Logger
	lb                  *balancer.LoadBalancer
	decklogClient       *decklog.BatchedClient
	commodoreClient     *commodore.GRPCClient
	purserClient        *purserclient.GRPCClient
	quartermasterClient *qmclient.GRPCClient
	metrics             *FoghornMetrics
	geoipReader         *geoip.Reader
	geoipCache          *cache.Cache
	// Dual-tenant attribution (RFC: routing-events-dual-tenant-attribution)
	// clusterID = emitting cluster identifier
	// ownerTenantID = cluster operator tenant (infra owner) for event storage
	clusterID     string
	controlCellID string
	ownerTenantID string
	// Self-geo: cached from infrastructure_nodes.external_ip via GeoIP on bootstrap
	selfLat      float64
	selfLon      float64
	selfLocation string
)

// routingEventsDisabled short-circuits the fire-and-forget postBalancingEvent
// telemetry. It is only ever set true by the test binary (set once, never
// restored, so the async readers never race a writer); production leaves it
// false. The routing decision itself is unaffected — only the Decklog emit is.
var routingEventsDisabled bool

func SetSelfGeo(lat, lon float64, location string) {
	selfLat = lat
	selfLon = lon
	selfLocation = location
}

func GetSelfGeo() (float64, float64, string) {
	return selfLat, selfLon, selfLocation
}

// GetClusterInfo returns cached cluster attribution info for dual-tenant routing events
// Returns (clusterID, ownerTenantID) - used by gRPC server for event emission
func GetClusterInfo() (string, string) {
	return clusterID, ownerTenantID
}

// ApplyBootstrapMetadata extracts cluster attribution and self-geo from a
// bootstrap response. Called once from main.go after the single gRPC bootstrap.
func ApplyBootstrapMetadata(resp *quartermasterpb.BootstrapServiceResponse) {
	if resp == nil {
		return
	}

	if resp.OwnerTenantId != nil && *resp.OwnerTenantId != "" {
		ownerTenantID = *resp.OwnerTenantId
		if logger != nil {
			logger.WithFields(logging.Fields{
				"cluster_id":      resp.ClusterId,
				"owner_tenant_id": ownerTenantID,
			}).Info("Cached cluster owner tenant for dual-tenant attribution")
		}
		if triggerProcessor != nil {
			triggerProcessor.SetOwnerTenantID(ownerTenantID)
		}
	}
	if clusterID == "" && resp.ClusterId != "" {
		clusterID = resp.ClusterId
		if triggerProcessor != nil {
			triggerProcessor.SetClusterID(clusterID)
		}
	}

	if node := resp.GetNode(); node != nil && node.ExternalIp != nil && geoipReader != nil {
		if result := geoipReader.Lookup(*node.ExternalIp); result != nil {
			loc := result.City
			if result.CountryName != "" {
				if loc != "" {
					loc += ", "
				}
				loc += result.CountryName
			}
			SetSelfGeo(result.Latitude, result.Longitude, loc)
			if logger != nil {
				logger.WithFields(logging.Fields{
					"lat":      result.Latitude,
					"lon":      result.Longitude,
					"location": loc,
				}).Info("Foghorn self-geo resolved from infrastructure node")
			}
		}
	}
}

// FoghornMetrics holds all Prometheus metrics for Foghorn.
// DB connection-pool stats are registered separately via
// monitoring.MetricsCollector.RegisterDBStats and read from db.Stats()
// at scrape time, so they do not appear on this struct.
type FoghornMetrics struct {
	RoutingDecisions      *prometheus.CounterVec
	NodeSelectionDuration *prometheus.HistogramVec
	// SourceAuthorizationRejected counts public node-bound source lookups
	// rejected before origin disclosure or federation. The reason label is a
	// bounded policy outcome and never contains tenant, stream, node, or cluster
	// identifiers.
	SourceAuthorizationRejected *prometheus.CounterVec
	// RollingUpgradeFallbacks counts optional-field compatibility branches.
	// Labels are bounded contract names; absence should fall to zero after the
	// control-plane rollout completes.
	RollingUpgradeFallbacks *prometheus.CounterVec

	// LivepeerAuthRejected counts Livepeer gateway auth-webhook rejections by reason.
	// Reasons: stream_not_found, stream_not_live, peer_context_missing,
	// peer_unreachable, commodore_unreachable, invalid_request.
	LivepeerAuthRejected *prometheus.CounterVec
	// LivepeerAuthProfileNormalized counts accepted client profile payloads
	// whose harmless representation drift was replaced with canonical policy.
	LivepeerAuthProfileNormalized *prometheus.CounterVec

	// StorageMint counts MintStorageURLs federation-handler outcomes.
	// Labels: result. Values: accepted, tenant_mismatch,
	// storage_not_owned_here, unsupported_artifact_type,
	// unsupported_operation, s3_error.
	StorageMint *prometheus.CounterVec

	// RoutingEventsShed counts routing telemetry never delivered to Decklog.
	// Labels: reason. Values: queue_full, send_failed. Sustained non-zero
	// values mean routing_decisions is undercounting, not that routing broke.
	RoutingEventsShed *prometheus.CounterVec
}

// StreamIDRegex matches public playback IDs and internal names (live+/vod+).
// Accepts alnum, underscore, hyphen, plus; blocks slashes and empty values.
var StreamIDRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_+\-]{3,127}$`)

// NodeHostRegex matches the first part of hostname before first dot
var NodeHostRegex = regexp.MustCompile(`^.+?\.`)

// Init initializes the handlers with dependencies
func Init(
	database *sql.DB,
	log logging.Logger,
	loadBalancer *balancer.LoadBalancer,
	foghornMetrics *FoghornMetrics,
	dClient *decklog.BatchedClient,
	cClient *commodore.GRPCClient,
	pClient *purserclient.GRPCClient,
	qClient *qmclient.GRPCClient,
	geo *geoip.Reader,
	geoCache *cache.Cache,
) {
	db = database
	logger = log
	lb = loadBalancer
	metrics = foghornMetrics
	decklogClient = dClient
	commodoreClient = cClient
	purserClient = pClient
	quartermasterClient = qClient
	geoipReader = geo
	geoipCache = geoCache
	// Initialize cluster ID for dual-tenant attribution
	settings := appconfig.Current()
	clusterID = settings.ClusterID
	controlCellID = settings.MediaAuthorityCellID
	if controlCellID == "" {
		controlCellID = clusterID
	}

	startIngestRateLimiterJanitor()
	StartRoutingEventQueue()

	// Share database connection with control package for clip operations
	control.SetDB(database)

	// Share Commodore client with control package for unified resolution logic
	control.CommodoreClient = cClient

	// Share Quartermaster client with control package
	control.SetQuartermasterClient(qClient)

	// Cluster metadata (owner_tenant_id, self-geo) is now extracted from
	// the single gRPC bootstrap in main.go via ApplyBootstrapMetadata.

	// Set dtsh sync handler for incremental .dtsh uploads
	// Called when periodic artifact scan detects .dtsh exists locally but wasn't synced
	state.SetDtshSyncHandler(control.TriggerDtshSync)

	// Set clip hash resolver - uses Commodore for tenant context
	control.SetClipHashResolver(func(clipHash string) (string, string, error) {
		if commodoreClient == nil {
			return "", "", nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		// Try clip first
		if resp, err := commodoreClient.ResolveClipHash(ctx, clipHash); err == nil && resp.Found {
			return resp.TenantId, resp.StreamInternalName, nil
		}

		// Fallback to DVR
		if resp, err := commodoreClient.ResolveDVRHash(ctx, clipHash); err == nil && resp.Found {
			return resp.TenantId, resp.StreamInternalName, nil
		}

		return "", "", nil
	})

}

// MistSourceHandler serves node-bound source lookup and internal diagnostics.
func MistSourceHandler(c *gin.Context) {
	// Handle HTTP/2 protocol initialization
	if c.Request.Method == "PRI" && c.Request.RequestURI == "*" {
		c.String(http.StatusOK, "")
		return
	}

	// Set CORS headers
	c.Header("Access-Control-Allow-Origin", "*")
	c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
	c.Header("Access-Control-Allow-Headers", "*")

	path := c.Request.URL.Path
	query := c.Request.URL.Query()

	// Handle favicon
	if path == "/favicon.ico" {
		c.String(http.StatusNotFound, "No favicon")
		return
	}

	// Handle root path with query parameters (admin functions)
	if path == "/" {
		handleRootQueries(c, query)
		return
	}

	if strings.HasPrefix(path, sourceByNodePathPrefix) {
		if source := query.Get("source"); source != "" {
			handleGetSource(c, source, query)
			return
		}
		c.String(http.StatusBadRequest, "Missing source")
		return
	}

	// No hostname-only viewer route exists: any other path is unknown here, and
	// the status is committed rather than deferred so the refusal stands even
	// when nothing writes a body afterwards.
	c.AbortWithStatus(http.StatusNotFound)
}

// AuthorizedMistSourceHandler is the public Mist compatibility
// surface. It accepts only node-bound source/balancing capabilities and never
// exposes the legacy weights mutation, even to a valid edge capability.
func AuthorizedMistSourceHandler(c *gin.Context) {
	if c.Query("weights") != "" {
		c.String(http.StatusForbidden, "weights mutation is internal")
		return
	}
	nodeID, authenticatedClusterID, compatibilityPath, ok := control.VerifyBalancerCapabilityPath(c.Request.URL.EscapedPath(), time.Now())
	if !ok {
		c.String(http.StatusUnauthorized, "invalid or expired balancer capability")
		return
	}
	// The capability authenticates the node/cluster, while this public route
	// grants exactly one operation: source lookup for that same node. Root
	// diagnostics and arbitrary stream balancing stay on the internal listener.
	if !strings.HasPrefix(compatibilityPath, sourceByNodePathPrefix) {
		c.String(http.StatusForbidden, "balancer capability permits source lookup only")
		return
	}
	// Mist's URL serialization may add one final slash. It does not grant a
	// second path operation or alter the node authenticated by the capability.
	rest := strings.TrimSuffix(strings.TrimPrefix(compatibilityPath, sourceByNodePathPrefix), "/")
	if strings.Contains(rest, "/") {
		c.String(http.StatusForbidden, "balancer capability permits source lookup only")
		return
	}
	pathNodeID, err := url.PathUnescape(rest)
	if err != nil || strings.TrimSpace(pathNodeID) != nodeID {
		c.String(http.StatusUnauthorized, "balancer capability node mismatch")
		return
	}
	decodedPath, err := url.PathUnescape(compatibilityPath)
	if err != nil {
		c.String(http.StatusUnauthorized, "invalid balancer capability path")
		return
	}
	c.Request.URL.Path = decodedPath
	c.Request.URL.RawPath = compatibilityPath
	c.Set("foghorn_authenticated_node_id", nodeID)
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkeys.KeyAuthenticatedNodeCluster, authenticatedClusterID))
	MistSourceHandler(c)
}

// HandleNodesOverview receives a request for an overview of all nodes with capabilities, limits, and artifacts.
// When ?full=true is passed, includes full Foghorn state: DB artifacts, processing jobs, and stream instances.
func HandleNodesOverview(c *gin.Context) {
	capFilter := c.Query("cap")
	offsetStr := c.Query("offset")
	limitStr := c.Query("limit")
	fullState := c.Query("full") == "true"
	includeStale := c.Query("include_stale") == "true"
	var offset, limit int
	if v, err := strconv.Atoi(offsetStr); err == nil {
		offset = v
	}
	if v, err := strconv.Atoi(limitStr); err == nil && v > 0 {
		limit = v
	}

	snapshot := state.DefaultManager().GetBalancerSnapshotAtomicWithOptions(includeStale)
	var out []map[string]interface{}
	if snapshot != nil {
		for _, n := range snapshot.Nodes {
			if capFilter != "" {
				reqs := strings.Split(capFilter, ",")
				roleSet := map[string]bool{}
				for _, r := range n.Roles {
					roleSet[r] = true
				}
				ok := true
				for _, r := range reqs {
					r = strings.TrimSpace(r)
					switch r {
					case "ingest":
						ok = ok && (n.CapIngest || roleSet["ingest"])
					case "edge":
						ok = ok && (n.CapEdge || roleSet["edge"])
					case "storage":
						ok = ok && (n.CapStorage || roleSet["storage"])
					case "processing":
						ok = ok && (n.CapProcessing || roleSet["processing"])
					default:
						ok = ok && roleSet[r]
					}
				}
				if !ok {
					continue
				}
			}

			// Streams detail list
			streams := make([]map[string]interface{}, 0, len(n.Streams))
			for name, s := range n.Streams {
				streams = append(streams, map[string]interface{}{
					"name":       name,
					"viewers":    s.Viewers,
					"total":      s.Total,
					"inputs":     s.Inputs,
					"bandwidth":  s.Bandwidth,
					"bytes_up":   s.BytesUp,
					"bytes_down": s.BytesDown,
					"replicated": s.Replicated,
				})
			}

			entry := map[string]interface{}{
				"node_id":          n.NodeID,
				"host":             n.Host,
				"roles":            n.Roles,
				"operational_mode": n.OperationalMode,
				// capabilities
				"cap_ingest":     n.CapIngest,
				"cap_edge":       n.CapEdge,
				"cap_storage":    n.CapStorage,
				"cap_processing": n.CapProcessing,
				// hardware summary
				"gpu_vendor": n.GPUVendor,
				"gpu_count":  n.GPUCount,
				"gpu_mem_mb": n.GPUMemMB,
				"gpu_cc":     n.GPUCC,
				// geo/location
				"geo_latitude":  n.GeoLatitude,
				"geo_longitude": n.GeoLongitude,
				"location_name": n.LocationName,
				// status and timing
				"is_active": n.IsActive,
				"is_stale": func() bool {
					if ns := state.DefaultManager().GetNodeState(n.NodeID); ns != nil {
						return ns.IsStale
					}
					return false
				}(),
				"last_update": n.LastUpdate,
				// resource metrics
				"cpu_tenths":  uint64(n.CPU * 10),
				"cpu_percent": uint64(n.CPU),
				"ram_max":     n.RAMMax,
				"ram_current": n.RAMCurrent,
				"ram_percent": func() uint64 {
					if n.RAMMax > 0 {
						return uint64((n.RAMCurrent * 100) / n.RAMMax)
					}
					return 0
				}(),
				"up_speed":                  n.UpSpeed,
				"down_speed":                n.DownSpeed,
				"bw_limit":                  n.BWLimit,
				"capacity":                  n.Capacity,
				"capacity_revision_applied": n.CapacityRevisionApplied,
				"observed_source":           n.ObservedSource.String(),
				"avail_bandwidth":           n.AvailBandwidth,
				"add_bandwidth":             n.AddBandwidth,
				"tags":                      n.Tags,
				// networking
				"port":           n.Port,
				"dtsc_port":      n.DTSCPort,
				"config_streams": n.ConfigStreams,
				// storage
				"storage_local":    n.StorageLocal,
				"storage_bucket":   n.StorageBucket,
				"storage_prefix":   n.StoragePrefix,
				"disk_total_bytes": n.DiskTotalBytes,
				"disk_used_bytes":  n.DiskUsedBytes,
				// limits and artifacts
				"processing_classes":     n.ProcessingClasses,
				"storage_capacity_bytes": n.StorageCapacityBytes,
				"storage_used_bytes":     n.StorageUsedBytes,
				"artifacts":              n.Artifacts,
				// streams
				"streams": streams,
			}

			out = append(out, entry)
		}
	}
	if limit > 0 {
		start := offset
		if start < 0 {
			start = 0
		}
		if start > len(out) {
			start = len(out)
		}
		end := start + limit
		if end > len(out) {
			end = len(out)
		}
		out = out[start:end]
	}

	// Full state is opt-in; the compact response is the public default.
	if !fullState {
		c.JSON(http.StatusOK, out)
		return
	}

	// Full state mode: include DB artifacts, processing jobs, and stream instances
	response := map[string]interface{}{
		"nodes":      out,
		"node_count": len(out),
	}

	// Query DB artifacts with vod_metadata
	if db != nil {
		queries := foghorndb.New(db)
		artifactRows, err := queries.ListAdminArtifacts(c.Request.Context(), 500)
		if err == nil {
			artifacts := []map[string]interface{}{}
			for _, row := range artifactRows {
				hash := row.ArtifactHash
				art := map[string]interface{}{
					"artifact_hash":    hash,
					"artifact_type":    row.ArtifactType,
					"status":           row.Status.String,
					"storage_location": row.StorageLocation.String,
					"sync_status":      row.SyncStatus.String,
					"dtsh_synced":      row.DtshSynced.Bool,
					"created_at":       row.CreatedAt.Time.Format(time.RFC3339),
					"updated_at":       row.UpdatedAt.Time.Format(time.RFC3339),
				}
				if row.InternalName.Valid {
					art["internal_name"] = row.InternalName.String
				}
				if row.TenantID != "" {
					art["tenant_id"] = row.TenantID
				}
				if row.S3Url.Valid {
					art["s3_url"] = row.S3Url.String
				}
				if row.Format.Valid {
					art["format"] = row.Format.String
				}
				if row.SizeBytes.Valid {
					art["size_bytes"] = row.SizeBytes.Int64
				}
				if row.ManifestPath.Valid {
					art["manifest_path"] = row.ManifestPath.String
				}
				if row.DurationSeconds.Valid {
					art["duration_seconds"] = row.DurationSeconds.Int32
				}
				if row.RetentionUntil != "" {
					art["retention_until"] = row.RetentionUntil
				}
				// VOD metadata
				if row.VideoCodec.Valid {
					art["video_codec"] = row.VideoCodec.String
				}
				if row.AudioCodec.Valid {
					art["audio_codec"] = row.AudioCodec.String
				}
				if row.Resolution.Valid {
					art["resolution"] = row.Resolution.String
				}
				if row.DurationMs.Valid {
					art["duration_ms"] = row.DurationMs.Int32
				}
				if row.BitrateKbps.Valid {
					art["bitrate_kbps"] = row.BitrateKbps.Int32
				}
				if row.Filename.Valid {
					art["filename"] = row.Filename.String
				}
				if row.Title.Valid {
					art["title"] = row.Title.String
				}

				// Query nodes hosting this artifact
				nodes, nodeErr := queries.ListActiveArtifactNodes(context.Background(), hash)
				if nodeErr == nil {
					art["nodes"] = nodes
				} else {
					art["nodes_error"] = nodeErr.Error()
				}

				artifacts = append(artifacts, art)
			}
			response["artifacts"] = artifacts
			response["artifact_count"] = len(artifacts)
		} else {
			response["artifacts_error"] = err.Error()
		}

		// Query processing jobs
		jobRows, err := queries.ListRecentProcessingJobs(c.Request.Context(), 100)
		if err == nil {
			jobs := []map[string]interface{}{}
			for _, row := range jobRows {
				job := map[string]interface{}{
					"job_id":      row.JobID,
					"tenant_id":   row.TenantID,
					"job_type":    row.JobType,
					"status":      row.Status.String,
					"progress":    int(row.Progress.Int32),
					"use_gateway": row.UseGateway.Bool,
					"retry_count": int(row.RetryCount.Int32),
					"created_at":  row.CreatedAt.Time.Format(time.RFC3339),
				}
				if row.ArtifactHash.Valid {
					job["artifact_hash"] = row.ArtifactHash.String
				}
				if row.ProcessingNodeID.Valid {
					job["processing_node"] = row.ProcessingNodeID.String
				}
				if row.RoutingReason.Valid {
					job["routing_reason"] = row.RoutingReason.String
				}
				if row.ErrorMessage.Valid {
					job["error_message"] = row.ErrorMessage.String
				}
				if row.StartedAt.Valid {
					job["started_at"] = row.StartedAt.Time.Format(time.RFC3339)
				}
				if row.CompletedAt.Valid {
					job["completed_at"] = row.CompletedAt.Time.Format(time.RFC3339)
				}

				jobs = append(jobs, job)
			}
			response["processing_jobs"] = jobs
			response["processing_job_count"] = len(jobs)
		} else {
			response["processing_jobs_error"] = err.Error()
		}
	}

	// Get in-memory stream state with instances
	sm := state.DefaultManager()
	if sm != nil {
		allStreams := sm.GetAllStreamStates()
		streamInfos := []map[string]interface{}{}
		for _, s := range allStreams {
			info := map[string]interface{}{
				"internal_name": s.InternalName,
				"status":        s.Status,
				"viewers":       s.Viewers,
				"tenant_id":     s.TenantID,
				"buffer_state":  s.BufferState,
				"playable":      s.Playable,
				"inputs":        s.Inputs,
				"bytes_up":      s.BytesUp,
				"bytes_down":    s.BytesDown,
			}
			// Get per-node instances
			instances := sm.GetStreamInstances(s.InternalName)
			if len(instances) > 0 {
				instMap := make(map[string]interface{})
				for nodeID, inst := range instances {
					instMap[nodeID] = map[string]interface{}{
						"viewers":      inst.Viewers,
						"buffer_state": inst.BufferState,
						"playable":     inst.Playable,
						"bytes_up":     inst.BytesUp,
						"bytes_down":   inst.BytesDown,
						"inputs":       inst.Inputs,
						"last_update":  inst.LastUpdate,
					}
				}
				info["instances"] = instMap
			}
			streamInfos = append(streamInfos, info)
		}
		response["streams"] = streamInfos
		response["stream_count"] = len(streamInfos)
	}

	c.JSON(http.StatusOK, response)
}

type nodeOperationalModeRequest struct {
	Mode string `json:"mode"`
}

// StateToProtoMode converts internal state mode to protobuf enum
func StateToProtoMode(mode state.NodeOperationalMode) ipcpb.NodeOperationalMode {
	switch mode {
	case state.NodeModeDraining:
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING
	case state.NodeModeMaintenance:
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_MAINTENANCE
	default:
		return ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL
	}
}

func HandleSetNodeMaintenanceMode(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}

	var req nodeOperationalModeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}

	mode := state.NodeOperationalMode(strings.ToLower(strings.TrimSpace(req.Mode)))
	setBy := strings.TrimSpace(ctxkeys.GetUserID(c.Request.Context()))
	if setBy == "" {
		setBy = "platform_operator"
	}
	if err := state.DefaultManager().SetNodeOperationalMode(c.Request.Context(), nodeID, mode, setBy); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Push mode to connected Helmsman via ConfigSeed
	protoMode := StateToProtoMode(mode)
	if err := control.PushOperationalMode(nodeID, protoMode); err != nil {
		// Log but don't fail - node might not be connected, will get mode on next connect
		logger.WithFields(logging.Fields{
			"node_id": nodeID,
			"mode":    mode,
			"error":   err,
		}).Warn("Failed to push operational mode to node (may not be connected)")
	}

	c.JSON(http.StatusOK, gin.H{
		"node_id":          nodeID,
		"operational_mode": state.DefaultManager().GetNodeOperationalMode(nodeID),
		"active_viewers":   state.DefaultManager().GetNodeActiveViewers(nodeID),
	})
}

func HandleGetNodeDrainStatus(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	if nodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node_id is required"})
		return
	}

	if state.DefaultManager().GetNodeState(nodeID) == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"node_id":          nodeID,
		"operational_mode": state.DefaultManager().GetNodeOperationalMode(nodeID),
		"active_viewers":   state.DefaultManager().GetNodeActiveViewers(nodeID),
	})
}

// handleRootQueries handles the admin API endpoints (EXACT C++ implementation)
func handleRootQueries(c *gin.Context, query url.Values) {
	c.Header("Content-Type", "text/plain")

	// Get/set weights: /?weights=<json> (EXACT C++ implementation)
	if weights := query.Get("weights"); weights != "" {
		handleWeights(c, weights)
		return
	}

	// List servers: /?lstserver=1 (EXACT C++ implementation)
	if query.Get("lstserver") != "" {
		handleListServers(c)
		return
	}

	if query.Has("source") || query.Has("ingest") {
		c.Status(http.StatusNotFound)
		return
	}

	// Stream stats: /?streamstats=<stream> (EXACT C++ implementation)
	if streamStats := query.Get("streamstats"); streamStats != "" {
		handleStreamStats(c, streamStats)
		return
	}

	// Viewer count: /?viewers=<stream> (EXACT C++ implementation)
	if viewers := query.Get("viewers"); viewers != "" {
		handleViewerCount(c, viewers)
		return
	}

	// Host status: /?host=<hostname> or no params for all hosts (EXACT C++ implementation)
	handleHostStatus(c, query.Get("host"))
}

// handleWeights implements /?weights=<json> (EXACT C++ implementation)
func handleWeights(c *gin.Context, weightsJSON string) {
	if weightsJSON != "" {
		// Set new weights
		var newWeights map[string]interface{}
		if err := json.Unmarshal([]byte(weightsJSON), &newWeights); err == nil {
			weights := lb.GetWeights()

			if cpu, ok := newWeights["cpu"].(float64); ok {
				weights["cpu"] = uint64(cpu)
			}
			if ram, ok := newWeights["ram"].(float64); ok {
				weights["ram"] = uint64(ram)
			}
			if bw, ok := newWeights["bw"].(float64); ok {
				weights["bw"] = uint64(bw)
			}
			if geo, ok := newWeights["geo"].(float64); ok {
				weights["geo"] = uint64(geo)
			}
			if bonus, ok := newWeights["bonus"].(float64); ok {
				weights["bonus"] = uint64(bonus)
			}

			lb.SetWeights(weights["cpu"], weights["ram"], weights["bw"], weights["geo"], weights["bonus"])
		}
	}

	// Return current weights (like C++)
	weights := lb.GetWeights()
	result := map[string]uint64{
		"cpu":   weights["cpu"],
		"ram":   weights["ram"],
		"bw":    weights["bw"],
		"geo":   weights["geo"],
		"bonus": weights["bonus"],
	}

	jsonBytes, _ := json.Marshal(result)
	c.String(http.StatusOK, string(jsonBytes))
}

// handleListServers implements /?lstserver=1 (EXACT C++ implementation)
func handleListServers(c *gin.Context) {
	nodes := lb.GetAllNodes()
	result := make(map[string]string)

	for _, node := range nodes {
		if node.IsActive {
			result[node.Host] = "Monitored (online)"
		} else {
			result[node.Host] = "Offline"
		}
	}

	jsonBytes, _ := json.MarshalIndent(result, "", "  ")
	c.String(http.StatusOK, string(jsonBytes))
}

// arrangeRemoteOriginPullFromSource is the /source HTTP entry's
// cross-cluster path. The caller IS the puller — a Mist edge that fired
// STREAM_SOURCE on cold load — rather than a destination the balancer picks. The
// caller node ID comes from the Foghorn-issued balancer path where
// available, with client IP matching only when the path identity is
// absent. Fails closed (returns "") when the caller can't be identified
// or the arrangement fails so the puller and registry never diverge.
//
// permitOrigin, when set, vets the remote origin node against the signed ingest
// policy of a configured source; nil leaves candidate selection unchanged.
func arrangeRemoteOriginPullFromSource(ctx context.Context, streamName string, lat, lon float64, callerNodeID, clientIP string, permitOrigin func(clusterID, nodeID string) bool) (dtscURL, remoteCluster string) {
	if callerNodeID == "" {
		logger.WithFields(logging.Fields{
			"stream":    streamName,
			"client_ip": clientIP,
		}).Warn("/source cross-cluster: caller IP did not match a known node; refusing to arrange untracked pull")
		return "", ""
	}
	callerClusterID := sourceCallerClusterID(ctx, callerNodeID)
	if callerClusterID == "" {
		logger.WithFields(logging.Fields{
			"stream":      streamName,
			"caller_node": callerNodeID,
		}).Warn("/source cross-cluster: caller media cluster is unavailable; refusing to arrange pull")
		return "", ""
	}
	candidate, cluster, tenantID := resolveRemoteSourceCandidate(ctx, streamName, lat, lon, callerClusterID, permitOrigin)
	if candidate == nil {
		return "", ""
	}
	internalName := mist.ExtractInternalName(streamName)
	if internalName == "" {
		internalName = streamName
	}

	deps := &federation.ArrangeOriginPullDeps{
		Cache:        remoteEdgeCache,
		PeerResolver: peerManager,
		FedClient:    federationClient,
		InstanceID:   originPullInstanceID,
		Logger:       logger,
		EventEmitter: emitFederationEvent,
	}
	result, err := deps.ArrangeOriginPull(ctx, federation.ArrangeOriginPullRequest{
		InternalName:    internalName,
		Remote:          candidate,
		RemoteCluster:   cluster,
		TenantID:        tenantID,
		DestClusterID:   callerClusterID,
		DestNodeID:      callerNodeID,
		DestNodeBaseURL: "", // unknown from clientIP alone; MarkReplicating accepts empty
		Lat:             lat,
		Lon:             lon,
	})
	if err != nil || result == nil {
		logger.WithError(err).WithFields(logging.Fields{
			"stream":         streamName,
			"remote_cluster": cluster,
			"caller_node":    callerNodeID,
		}).Warn("/source cross-cluster: ArrangeOriginPull failed; refusing untracked pull")
		return "", ""
	}
	sourceURL, err := control.InboundPullSourceURL(ctx, streamName, callerNodeID, result.InboundPull(tenantID, callerClusterID))
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{
			"stream":         streamName,
			"remote_cluster": cluster,
			"caller_node":    callerNodeID,
		}).Warn("/source cross-cluster: source address not usable")
		return "", ""
	}
	return sourceURL, cluster
}

// resolveRemoteSource attempts cross-cluster source lookup when no
// local node has the stream. Returns the DTSC URL from the origin
// cluster and the cluster ID, or empty strings when unavailable. Thin
// wrapper around resolveRemoteSourceCandidate for callers that only
// need the URL.
func resolveRemoteSource(ctx context.Context, streamName string, lat, lon float64) (dtscURL, remoteCluster string) {
	candidate, cluster, _ := resolveRemoteSourceCandidate(ctx, streamName, lat, lon, clusterID, nil)
	if candidate == nil {
		return "", ""
	}
	return candidate.DtscUrl, cluster
}

// resolveRemoteSourceCandidate is the full version that returns the
// chosen EdgeCandidate. Needed by callers that want to arrange a
// tracked origin-pull (NotifyOriginPull needs candidate.NodeId).
// tenantID returned so the arrangement carries it through.
func resolveRemoteSourceCandidate(ctx context.Context, streamName string, lat, lon float64, requestingClusterID string, permitOrigin func(clusterID, nodeID string) bool) (*foghornfederationpb.EdgeCandidate, string, string) {
	if federationClient == nil || peerManager == nil {
		return nil, "", ""
	}

	internalName := mist.ExtractInternalName(streamName)
	if internalName == "" {
		internalName = streamName
	}

	// Try cached stream context first (populated from PUSH_REWRITE validation)
	var tenantID, originClusterID string
	allowPlatformShared := true
	var clusterPeers []*clusterpeerpb.TenantClusterPeer
	if triggerProcessor != nil {
		tenantID, originClusterID = triggerProcessor.GetStreamOrigin(internalName)
		if local, handled, localErr := triggerProcessor.ResolveLocalContent(ctx, internalName); handled {
			switch {
			case localErr == nil && local != nil:
				tenantID = local.TenantId
				originClusterID = local.ActiveIngestClusterID
				clusterPeers = local.ClusterPeers
				allowPlatformShared = local.AllowPlatformSharedPlayback
				billing := triggerProcessor.GetBillingStatus(ctx, internalName, tenantID)
				if billing == nil || billing.State == triggers.BillingStatusUnavailable || billing.DeniedReason != "" || billing.State == triggers.BillingStatusDenied {
					logger.WithFields(logging.Fields{
						"stream":    streamName,
						"tenant_id": tenantID,
					}).Warn("Refusing cross-cluster source pull without valid local tenant authority")
					return nil, "", ""
				}
			case triggers.IsLocalAuthorityDenied(localErr), triggers.IsLocalAuthorityExpired(localErr):
				return nil, "", ""
			default:
				logger.WithError(localErr).WithField("stream", streamName).Warn("Local source authority unavailable; using connected resolver")
			}
		}
	}

	// Fallback: ask Commodore for the stream's origin cluster (and the fresh
	// cluster-peer envelope used to authorize the federation below).
	if originClusterID == "" && commodoreClient != nil {
		if resp, err := commodoreClient.ResolveInternalName(ctx, internalName); err == nil {
			tenantID = resp.TenantId
			originClusterID = resp.OriginClusterId
			clusterPeers = resp.GetClusterPeers()
		}
	}

	if originClusterID == "" || originClusterID == requestingClusterID {
		return nil, "", ""
	}

	// Front-door reauthorization: a cross-cluster source must be in the
	// tenant's current cluster_peers before we federate (mirrors the dvr+
	// arrange gate and /play). The cached fast path carries origin but no
	// peers, so resolve them fresh; fail closed so a revoked peer can't keep
	// being federated off stale cached origin state.
	if clusterPeers == nil && commodoreClient != nil {
		if resp, err := commodoreClient.ResolveInternalName(ctx, internalName); err == nil {
			clusterPeers = resp.GetClusterPeers()
		}
	}
	if !control.AuthoritativeClusterServableWithPolicy(originClusterID, tenantID, clusterPeers, allowPlatformShared) {
		logger.WithFields(logging.Fields{
			"stream":         streamName,
			"origin_cluster": originClusterID,
		}).Warn("/source cross-cluster: origin cluster not in tenant peer envelope; refusing to federate")
		return nil, "", ""
	}

	addr := peerManager.GetPeerAddr(originClusterID)
	if addr == "" {
		return nil, "", ""
	}

	resp, err := federationClient.QueryStream(ctx, originClusterID, addr, &foghornfederationpb.QueryStreamRequest{
		StreamName:        streamName,
		ViewerLat:         lat,
		ViewerLon:         lon,
		RequestingCluster: requestingClusterID,
		TenantId:          tenantID,
		IsSourceSelection: true,
	})
	if err != nil || resp == nil || len(resp.Candidates) == 0 {
		return nil, "", ""
	}

	best := selectRemoteSourceCandidate(resp.Candidates, originClusterID, permitOrigin)
	if best == nil {
		logger.WithFields(logging.Fields{
			"stream":         streamName,
			"origin_cluster": originClusterID,
		}).Warn("/source cross-cluster: every advertised origin is refused by ingest placement policy")
		return nil, "", ""
	}
	return best, originClusterID, tenantID
}

// selectRemoteSourceCandidate prefers an origin (active input) over the best
// scored relay. permitOrigin vets origin nodes: a node the ingest policy forbids
// from dialing the source is never chosen, and when every advertised origin is
// refused its relays are refused with it rather than served from that input.
func selectRemoteSourceCandidate(candidates []*foghornfederationpb.EdgeCandidate, originClusterID string, permitOrigin func(clusterID, nodeID string) bool) *foghornfederationpb.EdgeCandidate {
	refusedOrigin := false
	for _, candidate := range candidates {
		if candidate == nil || !candidate.GetIsOrigin() {
			continue
		}
		cluster := candidate.GetClusterId()
		if cluster == "" {
			cluster = originClusterID
		}
		if permitOrigin != nil && !permitOrigin(cluster, candidate.GetNodeId()) {
			refusedOrigin = true
			continue
		}
		return candidate
	}
	if refusedOrigin || len(candidates) == 0 {
		return nil
	}
	return candidates[0]
}

type pullSourceLookup struct {
	limitsKnown bool
	maxStreams  int32
	response    *commodorepb.ResolvePullSourceByInternalNameResponse
	snapshot    localauthority.SourceSnapshot
	usedLocal   bool
	offline     string
	// peers are the tenant's cluster grants from the connected stream context;
	// a signed local lookup reads them from its snapshot instead.
	peers []*clusterpeerpb.TenantClusterPeer
}

// allowsPrivateSources reports whether the stream's tenant may use private
// sources on the caller's cluster.
func (l pullSourceLookup) allowsPrivateSources(clusterID string) bool {
	if l.usedLocal {
		return control.LocalTenantAllowsSourceCluster(l.snapshot.Tenant.Authority, clusterID, true)
	}
	return control.ClusterAllowsPrivatePulls(l.peers, l.response.GetTenantId(), clusterID)
}

// resolvePullSourceForSource uses a marked signed local projection as the
// authority. Unmarked projections remain in shadow mode and are promoted only
// after their decoded source descriptor exactly matches Commodore.
func resolvePullSourceForSource(ctx context.Context, streamName string) pullSourceLookup {
	internalName := strings.TrimPrefix(streamName, "pull+")
	if internalName == "" {
		return pullSourceLookup{offline: control.OfflineInvalidToken}
	}
	store := control.LocalMediaAuthorityStore()
	local, localErr := control.ResolveLocalPullSource(ctx, store, internalName)
	if store != nil && ((!local.Found && localErr == nil) || local.Snapshot.Object.Freshness == localauthority.FreshnessHardExpired || local.Snapshot.Tenant.Freshness == localauthority.FreshnessHardExpired) {
		applied, fetchErr := store.Fetch(ctx, localauthority.AuthorityLookup{InternalName: internalName})
		if applied {
			local, localErr = control.ResolveLocalPullSource(ctx, store, internalName)
		}
		if fetchErr != nil && localauthority.PlacementEnforced() {
			return pullSourceLookup{offline: control.OfflineUnavailable}
		}
	}
	if local.Marked {
		if localErr != nil || local.Response == nil {
			return pullSourceLookup{snapshot: local.Snapshot, usedLocal: true, offline: control.OfflineUnavailable}
		}
		if !local.Response.GetEnabled() {
			return pullSourceLookup{response: local.Response, snapshot: local.Snapshot, usedLocal: true, offline: control.OfflineDisabled}
		}
		return pullSourceLookup{response: local.Response, snapshot: local.Snapshot, usedLocal: true}
	}
	if localauthority.PlacementEnforced() {
		return pullSourceLookup{snapshot: local.Snapshot, offline: control.OfflineUnavailable}
	}
	if control.CommodoreClient == nil {
		return pullSourceLookup{snapshot: local.Snapshot, offline: control.OfflineUnavailable}
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := control.CommodoreClient.ResolvePullSourceByInternalName(lookupCtx, internalName)
	if err != nil || resp == nil {
		return pullSourceLookup{snapshot: local.Snapshot, offline: control.OfflineUnavailable}
	}
	if !resp.GetFound() {
		return pullSourceLookup{response: resp, snapshot: local.Snapshot, offline: control.OfflineNotConfigured}
	}
	if !resp.GetEnabled() {
		return pullSourceLookup{response: resp, snapshot: local.Snapshot, offline: control.OfflineDisabled}
	}
	streamCtx, contextErr := control.CommodoreClient.ResolveStreamContext(ctx, resp.GetStreamId(), "", "", "")
	limitsKnown := contextErr == nil && streamCtx != nil && streamCtx.GetAdmitted()
	if promotion, promoteErr := control.PromoteLocalPullSourceIfMatching(ctx, control.LocalMediaAuthorityStore(), resp, streamCtx, local.Snapshot); promoteErr != nil {
		logger.WithError(promoteErr).WithField("stream", streamName).Warn("Source lookup: failed to promote matching local source authority")
	} else if promotion == control.PullSourcePromotionMismatch {
		logger.WithField("stream", streamName).Warn("Source lookup: signed source shadow mismatched connected authority")
	}
	return pullSourceLookup{response: resp, snapshot: local.Snapshot, maxStreams: streamCtx.GetTenantResourceLimits().GetMaxStreams(), limitsKnown: limitsKnown, peers: streamCtx.GetAuthorityClusterPeers()}
}

// summarizePullPlacementRejects flattens FilterPlacementClusters rejections
// into a single log line, using the same wording as the trigger-side summary so
// an operator reads one vocabulary across /source and STREAM_SOURCE.
func summarizePullPlacementRejects(rejects []pullsource.PlacementReject) string {
	parts := make([]string, 0, len(rejects))
	for _, r := range rejects {
		switch r.Reason {
		case pullsource.PlacementRejectEmptyForPrivate:
			parts = append(parts, "private/multicast source has no allowed_cluster_ids configured")
		case pullsource.PlacementRejectUnknownCluster:
			parts = append(parts, fmt.Sprintf("cluster %q is not in allowed_cluster_ids", r.ClusterID))
		case pullsource.PlacementRejectMissingPrivateCapability:
			parts = append(parts, fmt.Sprintf("cluster %q does not allow private pull sources", r.ClusterID))
		default:
			parts = append(parts, fmt.Sprintf("cluster %q rejected: %s", r.ClusterID, r.Reason))
		}
	}
	return strings.Join(parts, "; ")
}

func pullUpstreamScore(upstream string) uint64 {
	if !pullsource.IsValid(upstream) {
		return 0
	}
	return 1
}

func handleGetPullSource(c *gin.Context, streamName string, lat, lon float64, tagAdjust map[string]int, callerNodeID, clientIP string, ctx context.Context, start time.Time) {
	servePullSourceLookup(c, streamName, resolvePullSourceForSource(ctx, streamName), lat, lon, tagAdjust, callerNodeID, clientIP, ctx, start)
}

func servePullSourceLookup(c *gin.Context, streamName string, lookup pullSourceLookup, lat, lon float64, tagAdjust map[string]int, callerNodeID, clientIP string, ctx context.Context, start time.Time) {
	src := lookup.response
	if lookup.offline != "" {
		logger.WithField("stream", streamName).Warn("Source lookup: pull stream upstream URI unavailable")
		c.String(http.StatusOK, lookup.offline)
		return
	}
	upstream := src.GetSourceUri()
	class, classErr := pullsource.Classify(upstream)
	if class == pullsource.ClassBlocked {
		logger.WithError(classErr).WithField("stream", streamName).Warn("Source lookup: pull stream upstream URI is in the always-blocked set")
		c.String(http.StatusOK, control.OfflineBlockedURI)
		return
	}
	// /source is node-bound, while one Foghorn can serve several virtual media
	// clusters. Re-run the same placement filter we apply at viewer routing
	// + STREAM_SOURCE so a stale route handed to this endpoint cannot leak
	// the upstream onto a cluster the pull source isn't pinned to.
	localClusterID := sourceCallerClusterID(ctx, callerNodeID)
	// Decided for every class: a public-class hostname needs it for the
	// PrivateSourceNamesHeader approval below.
	localCapability := lookup.allowsPrivateSources(localClusterID)
	if lookup.usedLocal && !control.LocalTenantAllowsSourceCluster(lookup.snapshot.Tenant.Authority, localClusterID, false) {
		logger.WithFields(logging.Fields{"stream": streamName, "cluster_id": localClusterID}).Warn("Source lookup: signed local tenant authority does not grant this cluster")
		c.String(http.StatusOK, control.OfflineNotPlaced)
		return
	}
	localCandidates := []pullsource.ClusterCapability{}
	if localClusterID != "" {
		localCandidates = append(localCandidates, pullsource.ClusterCapability{
			ID:                      localClusterID,
			AllowPrivatePullSources: localCapability,
		})
	}
	eligible, rejects := pullsource.FilterPlacementClusters(class, src.GetAllowedClusterIds(), localCandidates)
	dialPlacement := control.SourceDialPermitted
	var permitOrigin func(clusterID, nodeID string) bool
	if lookup.usedLocal {
		pair := control.SourcePlacementPair(lookup.snapshot)
		dialPlacement = control.SourceDialNodePlacement(pair, localClusterID, callerNodeID, time.Now())
		permitOrigin = func(clusterID, nodeID string) bool {
			return control.SourceDialNodePlacement(pair, clusterID, nodeID, time.Now()) == control.SourceDialPermitted
		}
	}
	if dialPlacement == control.SourceDialUnavailable {
		logger.WithFields(logging.Fields{"stream": streamName, "cluster_id": localClusterID, "caller_node": callerNodeID}).Warn("Source lookup: signed ingest placement for the caller node is unavailable")
		c.String(http.StatusOK, control.OfflineUnavailable)
		return
	}
	if len(eligible) == 0 || dialPlacement == control.SourceDialDenied {
		// This node can't dial upstream itself (allowed_cluster_ids
		// excludes its cluster, or the ingest policy excludes the node).
		// Fall through to cross-cluster federation: query the origin
		// cluster (which IS allowed and presumably pulling) for its edge
		// DTSC URL so this cluster serves viewers via DTSC rather than
		// 404. Arrange the pull so it's tracked end-to-end.
		remoteDTSC, remoteCluster := arrangeRemoteOriginPullFromSource(ctx, streamName, lat, lon, callerNodeID, clientIP, permitOrigin)
		if remoteDTSC != "" {
			durationMs := float32(time.Since(start).Milliseconds())
			if metrics != nil {
				metrics.RoutingDecisions.WithLabelValues("source", "pull_federated").Inc()
				metrics.NodeSelectionDuration.WithLabelValues().Observe(time.Since(start).Seconds())
			}
			logger.WithFields(logging.Fields{
				"stream":         streamName,
				"cluster_id":     localClusterID,
				"remote_cluster": remoteCluster,
				"dtsc_url":       control.SourcePullBaseURL(remoteDTSC),
			}).Info("Source lookup: pull source federated from allowed cluster")
			postBalancingEventEx(c, streamName, "remote", 0, lat, lon, "pull_federated", control.SourcePullBaseURL(remoteDTSC), 0, 0, "", durationMs, remoteCluster)
			c.String(http.StatusOK, remoteDTSC)
			return
		}
		logger.WithFields(logging.Fields{
			"stream":     streamName,
			"cluster_id": localClusterID,
			"rejects":    summarizePullPlacementRejects(rejects),
		}).Warn("Source lookup: pull source not placeable on this cluster and no federated peer pulling")
		c.String(http.StatusOK, control.OfflineNotPlaced)
		return
	}

	upstreamScore := pullUpstreamScore(upstream)
	if upstreamScore == 0 {
		logger.WithField("stream", streamName).Warn("Source lookup: pull stream upstream URI failed validation")
		c.String(http.StatusOK, control.OfflineInvalidUpstream)
		return
	}

	if !lookup.usedLocal && !lookup.limitsKnown {
		c.String(http.StatusOK, control.OfflineUnavailable)
		return
	}
	if callerNodeID == "" || localClusterID == "" {
		c.String(http.StatusOK, control.OfflineUnavailable)
		return
	}
	maxStreams := lookup.maxStreams
	if lookup.usedLocal {
		maxStreams = sharedauthority.EffectiveResourceLimits(lookup.snapshot.Tenant.Authority, localClusterID).GetMaxStreams()
	}
	// Each lookup owns its reservation; a denied tenant admission must not
	// remove a concurrent successful lookup's ingress accounting.
	bandwidthID := "upstream:" + strings.TrimPrefix(streamName, "pull+") + ":" + uuid.NewString()
	keepBandwidth := false
	defer func() {
		if !keepBandwidth {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := state.DefaultManager().ReleaseNodeBandwidth(cleanupCtx, bandwidthID, callerNodeID); err != nil {
				logger.WithError(err).Warn("Could not release refused pull bandwidth")
			}
		}
	}()
	allowed, bandwidthErr := state.DefaultManager().HoldNodeBandwidth(ctx, bandwidthID, callerNodeID, strings.TrimPrefix(streamName, "pull+"), state.BandwidthIngress, capacity.DefaultIngestEstimate)
	if bandwidthErr != nil || !allowed {
		recordPullLookupEvent(src, streamName, "bandwidth_capacity", localClusterID)
		c.String(http.StatusOK, control.OfflineBandwidthCapacity)
		return
	}
	admitted, admissionErr := admitPullUpstreamFn(ctx, src.GetTenantId(), src.GetStreamId(), strings.TrimPrefix(streamName, "pull+"), callerNodeID, localClusterID, maxStreams)
	if admissionErr != nil {
		logger.WithError(admissionErr).WithField("stream", streamName).Warn("Pull stream admission unavailable")
		c.String(http.StatusOK, control.OfflineUnavailable)
		return
	}
	if !admitted {
		recordPullLookupEvent(src, streamName, "stream_cap", localClusterID)
		c.String(http.StatusOK, control.OfflineStreamCap)
		return
	}

	keepBandwidth = true

	// Handing this node the raw upstream URI makes it the stream's source
	// owner — the OG pull, the exact counterpart of ProjectSource's
	// owner stamp for push ingest. First dialer wins; a relay or double-dial
	// asking later cannot flip ownership. The federated branch above never
	// stamps: returning a peer's DTSC means this cluster is a carrier.

	// callerNodeID == "" (IP-mapping miss) stays unstamped by design —
	// unknown provenance rides the ingest backstop, not the fast path.
	if callerNodeID != "" && control.StreamRegistryInstance != nil {
		// Seed full identity before stamping: on a cold cache the stamp
		// would otherwise create an identity-empty entry, and fresh cache
		// hits short-circuit hydration — identity lookups would see a
		// "known" stream with no tenant/stream IDs and negative-cache it.
		// The Commodore resolve above carries everything needed.
		internalName := strings.TrimPrefix(streamName, "pull+")
		control.StreamRegistryInstance.UpsertLocalSource(control.StreamEntry{
			InternalName: internalName,
			TenantID:     src.GetTenantId(),
			StreamID:     src.GetStreamId(),
			IngestMode:   control.IngestPull,
		})
		if owner, stamped := control.StreamRegistryInstance.MarkSourceOwnerIfUnset(internalName, callerNodeID); stamped {
			logger.WithFields(logging.Fields{
				"stream":  streamName,
				"node_id": callerNodeID,
			}).Info("Source lookup: stamped pull-source owner")
		} else if owner != "" && owner != callerNodeID {
			logger.WithFields(logging.Fields{
				"stream":   streamName,
				"node_id":  callerNodeID,
				"owner_id": owner,
			}).Info("Source lookup: upstream handed to non-owner; ownership retained")
		}
	}

	durationMs := float32(time.Since(start).Milliseconds())
	if metrics != nil {
		metrics.RoutingDecisions.WithLabelValues("source", "pull_upstream").Inc()
		metrics.NodeSelectionDuration.WithLabelValues().Observe(time.Since(start).Seconds())
	}
	logger.WithFields(logging.Fields{
		"stream":         streamName,
		"upstream_score": upstreamScore,
	}).Info("Source lookup: pull stream returning upstream origin")
	postBalancingEventWithIdentity(c, streamName, "", 0, lat, lon, "pull_upstream", pullsource.Redact(upstream), 0, 0, "", durationMs, &routingEventIdentity{
		TenantID: src.GetTenantId(), StreamID: src.GetStreamId(), InternalName: strings.TrimPrefix(streamName, "pull+"),
	})
	recordPullLookupEvent(src, streamName, "resolved", localClusterID)
	// Only a reply with the customer's own URI may approve private names; a
	// relay, offline or error reply never does.
	if localCapability {
		c.Header(pullsource.PrivateSourceNamesHeader, pullsource.PrivateSourceNamesApproved)
	}
	c.String(http.StatusOK, upstream)
}

func recordPullLookupEvent(source *commodorepb.ResolvePullSourceByInternalNameResponse, runtime, kind, detail string) {
	client := control.CommodoreClient
	if client == nil {
		return
	}
	request := &commodorepb.RecordPullSourceEventRequest{TenantId: source.GetTenantId(), StreamId: source.GetStreamId(), InternalName: strings.TrimPrefix(runtime, "pull+"), EventKind: kind, Detail: detail}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := client.RecordPullSourceEvent(ctx, request); err != nil {
			logger.WithError(err).WithField("event_kind", kind).Debug("Failed to record pull-source admission event")
		}
	}()
}

const sourceByNodePathPrefix = "/source/by-node/"

func sourceCallerNodeID(c *gin.Context, query url.Values, clientIP string) string {
	if value, ok := c.Get("foghorn_authenticated_node_id"); ok {
		if nodeID, ok := value.(string); ok && strings.TrimSpace(nodeID) != "" {
			return strings.TrimSpace(nodeID)
		}
	}
	path := strings.TrimSpace(c.Request.URL.Path)
	if strings.HasPrefix(path, sourceByNodePathPrefix) {
		rest := strings.TrimPrefix(path, sourceByNodePathPrefix)
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			rest = rest[:idx]
		}
		if nodeID, err := url.PathUnescape(rest); err == nil && strings.TrimSpace(nodeID) != "" {
			return strings.TrimSpace(nodeID)
		}
	}
	return state.DefaultManager().NodeIDByClientIP(clientIP)
}

func sourceCallerClusterID(ctx context.Context, nodeID string) string {
	if ctx != nil {
		if signedClusterID, ok := ctx.Value(ctxkeys.KeyAuthenticatedNodeCluster).(string); ok && strings.TrimSpace(signedClusterID) != "" {
			return strings.TrimSpace(signedClusterID)
		}
	}
	if node := state.DefaultManager().GetNodeState(strings.TrimSpace(nodeID)); node != nil {
		return strings.TrimSpace(node.ClusterID)
	}
	return ""
}

const sourceAuthorityLookupBudget = 500 * time.Millisecond

var (
	admitPullUpstreamFn             = control.AdmitPullUpstream
	resolveSourceAuthorityFn        = resolveSourceAuthority
	sourceClusterAccessibleForScope = control.ClusterServeAccessibleForScope
	resolveLocalSourceContent       = func(ctx context.Context, internalName string) (*control.ContentResolution, bool, error) {
		if triggerProcessor == nil {
			return nil, false, nil
		}
		return triggerProcessor.ResolveLocalContent(ctx, internalName)
	}
)

// resolveSourceAuthority prefers the signed, cell-local tenant projection. A
// promoted projection remains usable through a control-plane outage until its
// signed hard-validity bound; only a cold/unpromoted cell consults Commodore.
// This keeps /source authorization on the same serve policy as viewer routing
// without turning every Mist source lookup into a Quartermaster dependency.
func resolveSourceAuthority(ctx context.Context, streamName string) (ctxkeys.ClusterServeScope, bool) {
	internalName := strings.TrimSpace(mist.ExtractInternalName(streamName))
	if internalName == "" {
		return ctxkeys.ClusterServeScope{}, false
	}

	resolution, handled, err := resolveLocalSourceContent(ctx, internalName)
	if handled && err == nil {
		if resolution == nil || strings.TrimSpace(resolution.TenantId) == "" {
			return ctxkeys.ClusterServeScope{}, false
		}
		peers := resolution.AuthorityClusterPeers
		if peers == nil {
			peers = resolution.ClusterPeers
		}
		return control.NewClusterServeScope(
			resolution.TenantId,
			resolution.OfficialClusterID,
			peers,
			resolution.AllowPlatformSharedPlayback,
		), true
	}

	tenantID := strings.TrimSpace(getStreamTenantID(streamName))
	if tenantID != "" {
		if store := control.LocalMediaAuthorityStore(); store != nil {
			snapshot, snapshotErr := store.TenantSource(ctx, tenantID)
			// A tenant authority held past its validity is asked for once and read
			// again. When that cannot be done it stays expired and is refused below.
			if snapshotErr == nil && snapshot.SourceReady && snapshot.Freshness == localauthority.FreshnessHardExpired {
				if applied, _ := store.Fetch(ctx, localauthority.AuthorityLookup{TenantID: tenantID}); applied { //nolint:errcheck // a fetch that cannot be made leaves the read as it was
					snapshot, snapshotErr = store.TenantSource(ctx, tenantID)
				}
			}
			if snapshotErr == nil && snapshot.SourceReady {
				tenant := snapshot.Authority
				if snapshot.Freshness == localauthority.FreshnessHardExpired || tenant == nil ||
					tenant.GetLifecycle() != mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE ||
					tenant.GetBillingDecision() != mediaauthoritypb.TenantBillingDecision_TENANT_BILLING_DECISION_ALLOW {
					return ctxkeys.ClusterServeScope{}, false
				}
				return control.NewClusterServeScope(
					tenantID,
					tenant.GetOfficialClusterId(),
					localauthority.TenantClusterPeers(tenant),
					tenant.GetAllowPlatformSharedPlayback(),
				), true
			}
		}
	}

	if commodoreClient == nil {
		return ctxkeys.ClusterServeScope{}, false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, sourceAuthorityLookupBudget)
	defer cancel()
	resp, err := commodoreClient.ResolveInternalName(lookupCtx, internalName)
	if err != nil || resp == nil {
		return ctxkeys.ClusterServeScope{}, false
	}
	tenantID = strings.TrimSpace(resp.GetTenantId())
	if tenantID == "" {
		return ctxkeys.ClusterServeScope{}, false
	}
	if resp.ServePolicyResolved == nil {
		if metrics != nil && metrics.RollingUpgradeFallbacks != nil {
			metrics.RollingUpgradeFallbacks.WithLabelValues("serve_policy_absent").Inc()
		}
		// Rolling-upgrade compatibility for an older Commodore. Its response
		// predates the signed serve-policy fields but its origin + peer envelope
		// is still the authoritative legacy policy. Once field 11 is present,
		// explicit false must fail closed and must never enter this branch.
		return control.NewClusterServeScope(
			tenantID,
			resp.GetOriginClusterId(),
			resp.GetClusterPeers(),
		), true
	}
	if !resp.GetServePolicyResolved() {
		return ctxkeys.ClusterServeScope{}, false
	}
	return control.NewClusterServeScope(
		tenantID,
		resp.GetOfficialClusterId(),
		resp.GetClusterPeers(),
		resp.GetAllowPlatformSharedPlayback(),
	), true
}

// authorizeSourceCaller applies only to the public capability surface. The
// signed capability establishes the requesting cluster, but the stream query
// is intentionally not signed because Mist replaces its query parameters.
// Every query must therefore resolve the stream tenant and independently prove
// that the requesting cluster belongs to that tenant before any source branch
// runs.
func authorizeSourceCaller(ctx context.Context, streamName string) (ctxkeys.ClusterServeScope, string) {
	callerClusterID, signed := ctx.Value(ctxkeys.KeyAuthenticatedNodeCluster).(string)
	callerClusterID = strings.TrimSpace(callerClusterID)
	if !signed || callerClusterID == "" {
		return ctxkeys.ClusterServeScope{}, ""
	}
	scope, ok := resolveSourceAuthorityFn(ctx, streamName)
	if !ok || strings.TrimSpace(scope.TenantID) == "" {
		return ctxkeys.ClusterServeScope{}, "authority_unavailable"
	}
	if !sourceClusterAccessibleForScope(callerClusterID, scope) {
		return scope, "cluster_not_authorized"
	}
	return scope, ""
}

func rejectSourceAuthorization(c *gin.Context, streamName, reason string) {
	if metrics != nil && metrics.SourceAuthorizationRejected != nil {
		metrics.SourceAuthorizationRejected.WithLabelValues(reason).Inc()
	}
	logger.WithFields(logging.Fields{
		"stream": streamName,
		"reason": reason,
	}).Warn("Source lookup: requesting cluster is not authorized for stream tenant")
	// A live publisher must receive the same terminal answer whether authority
	// is unavailable or the signed edge is outside the tenant's serve policy.
	// Returning a distinct denial here would disclose that the queried live
	// stream resolved to another tenant before any origin was selected.
	if strings.HasPrefix(streamName, "live+") {
		c.String(http.StatusOK, "push://")
		return
	}
	c.String(http.StatusOK, control.OfflineNotAuthorized)
}

// handleGetSource implements /?source=<stream> (EXACT C++ implementation)
func handleGetSource(c *gin.Context, streamName string, query url.Values) {
	start := time.Now()
	lat := getLatLon(c, query, "lat", "X-Latitude")
	lon := getLatLon(c, query, "lon", "X-Longitude")
	tagAdjust := getTagAdjustments(c, query)

	// Get client IP for same-host detection (like C++)
	clientIP := trustedClientIP(c)
	callerNodeID := sourceCallerNodeID(c, query, clientIP)

	// Optional capability filter
	requireCap := query.Get("cap") // ingest|edge|storage|processing or comma-separated

	var bestNode string
	var score uint64
	var nodeLat, nodeLon float64
	var nodeName string
	ctx := control.MediaRequestContext(c.Request.Context(), "source")
	if requireCap != "" {
		ctx = context.WithValue(ctx, ctxkeys.KeyCapability, requireCap)
	}
	streamTenantID := getStreamTenantID(streamName)
	if authorizedScope, reason := authorizeSourceCaller(ctx, streamName); reason != "" {
		rejectSourceAuthorization(c, streamName, reason)
		return
	} else if authorizedScope.TenantID != "" {
		streamTenantID = authorizedScope.TenantID
		ctx = context.WithValue(ctx, ctxkeys.KeyClusterServeScope, authorizedScope)
	}
	if streamTenantID != "" {
		ctx = context.WithValue(ctx, ctxkeys.KeyClusterScope, streamTenantID)
	}
	// Active origin-pull check first — this covers every runtime name
	// that can be federated (live+, pull+, dvr+, bare mist-native).
	// When an origin-pull is arranged, the peer DTSC URL is the right
	// answer regardless of any prefix-specific resolver below.
	if remoteDTSC, handled := activeReplicationSource(ctx, streamName, callerNodeID); handled {
		if remoteDTSC == "" {
			// Replication exists but pinned to another local edge.
			// Refuse so this caller doesn't start a duplicate pull.
			if metrics != nil {
				metrics.RoutingDecisions.WithLabelValues("source", "replication_pinned_elsewhere").Inc()
			}
			logger.WithFields(logging.Fields{
				"stream":      streamName,
				"caller_node": callerNodeID,
				"client_ip":   clientIP,
			}).Info("Source lookup: replication pinned to a different local edge; refusing")
			c.String(http.StatusOK, "offline:replication-pinned-elsewhere")
			return
		}
		durationMs := float32(time.Since(start).Milliseconds())
		if metrics != nil {
			metrics.RoutingDecisions.WithLabelValues("source", "active_replication").Inc()
			metrics.NodeSelectionDuration.WithLabelValues().Observe(time.Since(start).Seconds())
		}
		logger.WithFields(logging.Fields{
			"stream":   streamName,
			"dtsc_url": control.SourcePullBaseURL(remoteDTSC),
		}).Info("Source lookup: using active origin-pull source")
		postBalancingEvent(c, streamName, "", 0, lat, lon, "active_replication", control.SourcePullBaseURL(remoteDTSC), 0, 0, "", durationMs)
		c.String(http.StatusOK, remoteDTSC)
		return
	}
	if strings.HasPrefix(streamName, "pull+") {
		handleGetPullSource(c, streamName, lat, lon, tagAdjust, callerNodeID, clientIP, ctx, start)
		return
	}
	// Source selection (Mist pull) -> isSourceSelection=true (exclude replicated)
	var best balancer.NodeWithScore
	nodes, err := lb.GetTopNodesWithScores(ctx, streamName, lat, lon, tagAdjust, clientIP, 1, true)
	if err == nil && len(nodes) == 0 {
		err = errors.New("no suitable nodes found")
	}
	if err == nil {
		best = nodes[0]
		bestNode, score, nodeLat, nodeLon, nodeName = best.Host, best.Score, best.GeoLatitude, best.GeoLongitude, best.LocationName
	}
	if err != nil {
		// Cross-cluster source lookup: arrange a tracked origin-pull
		// when the stream lives on a peer cluster. Caller (Mist edge
		// firing /source) IS the puller, so identify it from clientIP
		// and pass to ArrangeOriginPull as DestNodeID. Fails closed
		// when the caller can't be identified or the arrangement fails.
		remoteDTSC, remoteCluster := arrangeRemoteOriginPullFromSource(ctx, streamName, lat, lon, callerNodeID, clientIP, nil)
		if remoteDTSC != "" {
			durationMs := float32(time.Since(start).Milliseconds())
			if metrics != nil {
				metrics.RoutingDecisions.WithLabelValues("source", "remote").Inc()
				metrics.NodeSelectionDuration.WithLabelValues().Observe(time.Since(start).Seconds())
			}
			logger.WithFields(logging.Fields{
				"stream":   streamName,
				"dtsc_url": control.SourcePullBaseURL(remoteDTSC),
			}).Info("Source lookup: resolved via cross-cluster federation")
			postBalancingEventEx(c, streamName, "remote", 0, lat, lon, "remote_source", control.SourcePullBaseURL(remoteDTSC), 0, 0, "", durationMs, remoteCluster)
			c.String(http.StatusOK, remoteDTSC)
			return
		}

		durationMs := float32(time.Since(start).Milliseconds())
		if metrics != nil {
			metrics.RoutingDecisions.WithLabelValues("source", "failed").Inc()
		}
		postBalancingEvent(c, streamName, "", 0, lat, lon, "failed", err.Error(), 0, 0, "", durationMs)

		// Per-stream-type terminal answer when no node has the input.
		// live+: return push:// unconditionally — publishers boot the
		// ingest buffer via input_buffer; viewers fail the balancer's
		// non-provider pre-check and get a clean STRMSTAT_OFFLINE
		// disconnect. Live streams never explicitly return offline:
		// because a publisher may arrive any moment.
		// Other prefixes (bare/native fallback): empty body. The
		// balancer's `if (!source.size())` branch writes
		// STRMSTAT_OFFLINE and exits cleanly. Same effective behavior
		// as an explicit "offline:" body.
		var fallback string
		if strings.HasPrefix(streamName, "live+") {
			fallback = "push://"
		} else {
			fallback = query.Get("fallback")
		}
		logger.WithFields(logging.Fields{
			"stream":   streamName,
			"fallback": fallback,
		}).Info("Source lookup: no node has active input for stream; returning terminal answer")
		c.String(http.StatusOK, fallback)
		return
	}

	// Extract hostname from URL for DTSC (C++ returns "dtsc://" + host)
	hostname := bestNode
	if u, err := url.Parse(bestNode); err == nil && u.Hostname() != "" {
		hostname = u.Hostname()
	}
	decision := control.DecideRelay(ctx, streamTenantID, control.RelaySource{ClusterID: best.ClusterID}, callerNodeID)
	sourceURL := "dtsc://" + net.JoinHostPort(hostname, "4200")
	// A node that authenticated its lookup gets the source credential of its
	// pull, so the source node admits the pull as that pull and not as a
	// viewer. The URL then names the stream, which MistServer pulls by default.
	if _, authenticated := c.Get("foghorn_authenticated_node_id"); authenticated {
		if credentialed, ok := control.LocalSourcePullURL(ctx, streamTenantID, streamName, best.NodeID, callerNodeID, sourceURL+"/"+streamName); ok {
			sourceURL = credentialed
		}
	}
	dtscURL, err := control.RelaySourceURL(ctx, sourceURL, decision, control.RelayNeedsLiteral(streamName))
	if err != nil {
		if metrics != nil {
			metrics.RoutingDecisions.WithLabelValues("source", "failed").Inc()
		}
		logger.WithError(err).WithFields(logging.Fields{"stream": streamName, "source_node": best.NodeID, "caller_node": callerNodeID}).
			Warn("Source lookup: source node address not usable")
		c.String(http.StatusOK, control.OfflineUnavailable)
		return
	}

	// Check if this is a redirect or direct response
	durationMs := float32(time.Since(start).Milliseconds())
	if query.Get("redirect") == "1" {
		if metrics != nil {
			metrics.RoutingDecisions.WithLabelValues("source", bestNode).Inc()
			metrics.NodeSelectionDuration.WithLabelValues().Observe(time.Since(start).Seconds())
		}
		// Post redirect event
		postBalancingEvent(c, streamName, bestNode, score, lat, lon, "redirect", control.SourcePullBaseURL(dtscURL), nodeLat, nodeLon, nodeName, durationMs)
		c.Redirect(http.StatusFound, dtscURL)
	} else {
		if metrics != nil {
			metrics.RoutingDecisions.WithLabelValues("source", bestNode).Inc()
			metrics.NodeSelectionDuration.WithLabelValues().Observe(time.Since(start).Seconds())
		}
		// Post success event
		postBalancingEvent(c, streamName, bestNode, score, lat, lon, "success", "", nodeLat, nodeLon, nodeName, durationMs)
		c.String(http.StatusOK, dtscURL)
	}
}

// handleStreamStats implements /?streamstats=<stream> (EXACT C++ implementation)
func handleStreamStats(c *gin.Context, streamName string) {
	nodes := lb.GetAllNodes()
	result := make(map[string][]interface{})

	for _, node := range nodes {
		if !node.IsActive {
			continue
		}
		if stream, exists := node.Streams[streamName]; exists {
			result[streamName] = []interface{}{
				stream.Viewers,   // event-confirmed playback viewers
				stream.Bandwidth, // bandwidth
				stream.BytesUp,   // bytes up
				stream.BytesDown, // bytes down
			}
			break
		}
	}

	jsonBytes, _ := json.MarshalIndent(result, "", "  ")
	c.String(http.StatusOK, string(jsonBytes))
}

// handleViewerCount implements /?viewers=<stream> (EXACT C++ implementation)
func handleViewerCount(c *gin.Context, streamName string) {
	nodes := lb.GetAllNodes()
	totalViewers := uint64(0)

	for _, node := range nodes {
		if !node.IsActive {
			continue
		}
		if stream, exists := node.Streams[streamName]; exists {
			totalViewers += stream.Viewers
		}
	}

	c.String(http.StatusOK, strconv.FormatUint(totalViewers, 10))
}

// handleHostStatus implements /?host=<hostname> or no params (EXACT C++ implementation)
func handleHostStatus(c *gin.Context, hostname string) {
	nodes := lb.GetAllNodes()
	result := make(map[string]interface{})

	for _, node := range nodes {
		if hostname == "" || node.Host == hostname {
			status := map[string]interface{}{
				"cpu":     node.CPU,
				"ram":     (node.RAMCurrent * 100) / node.RAMMax, // Percentage like C++
				"up":      node.UpSpeed,
				"up_add":  node.AddBandwidth,
				"down":    node.DownSpeed,
				"streams": len(node.Streams),
				"viewers": getTotalViewers(node),
				"bwlimit": node.BWLimit,
			}

			if node.GeoLatitude != 0 || node.GeoLongitude != 0 {
				status["geo"] = map[string]float64{
					"lat": node.GeoLatitude,
					"lon": node.GeoLongitude,
				}
			}

			if len(node.Tags) > 0 {
				status["tags"] = node.Tags
			}

			// Add scoring info like C++
			if node.RAMMax > 0 && node.BWLimit > 0 {
				weights := lb.GetWeights()
				status["score"] = map[string]uint64{
					"cpu": weights["cpu"] - (uint64(node.CPU*10)*weights["cpu"])/1000,
					"ram": weights["ram"] - ((uint64(node.RAMCurrent) * weights["ram"]) / uint64(node.RAMMax)),
					"bw":  uint64(float64(weights["bw"]) * (1 - math.Min(1, node.EgressLink().LoadFraction()))),
				}
			}

			result[node.Host] = status
		}
	}

	jsonBytes, _ := json.MarshalIndent(result, "", "  ")
	c.String(http.StatusOK, string(jsonBytes))
}

// emitFederationEvent sends a federation lifecycle event to Decklog.
// Automatically enriches with local/remote geo from cached self-geo and peer geo.
func emitFederationEvent(data *ipcpb.FederationEventData) {
	if decklogClient == nil {
		return
	}
	if data.TenantId == nil {
		tenantID := ownerTenantID
		if tenantID != "" {
			data.TenantId = &tenantID
		}
	}
	if data.GetTenantId() == "" {
		logger.WithFields(logging.Fields{
			"event_type":    data.GetEventType().String(),
			"local_cluster": data.GetLocalCluster(),
		}).Warn("Skipping federation event without tenant_id")
		return
	}
	if data.LocalCluster == "" {
		data.LocalCluster = clusterID
	}
	if data.ControlCellId == nil && controlCellID != "" {
		data.ControlCellId = &controlCellID
	}
	if data.LocalLat == nil && (selfLat != 0 || selfLon != 0) {
		data.LocalLat = &selfLat
		data.LocalLon = &selfLon
	}
	// Remote geo is left unset: peers no longer exchange their coordinates, and
	// there is no sentinel that reads as unknown once written to the column.
	go func() {
		if err := artifactoutbox.EnqueueFederationEvent(data); err != nil {
			logger.WithError(err).Debug("Failed to emit federation event")
		}
	}()
}

type routingEventIdentity struct {
	TenantID        string
	StreamID        string
	ArtifactHash    string
	InternalName    string
	OriginClusterID string
}

// postBalancingEvent snapshots request-scoped values before the handler
// returns. Identity enrichment then runs asynchronously from immutable values;
// a gin.Context must never escape into a goroutine because Gin reuses it and
// net/http cancels its request context at handler completion.
func postBalancingEvent(c *gin.Context, streamName, selectedNode string, score uint64, lat, lon float64, status, details string, nodeLat, nodeLon float64, nodeName string, durationMs float32) {
	postBalancingEventExWithIdentity(c, streamName, selectedNode, score, lat, lon, status, details, nodeLat, nodeLon, nodeName, durationMs, "", nil)
}

func postBalancingEventWithIdentity(c *gin.Context, streamName, selectedNode string, score uint64, lat, lon float64, status, details string, nodeLat, nodeLon float64, nodeName string, durationMs float32, identity *routingEventIdentity) {
	postBalancingEventExWithIdentity(c, streamName, selectedNode, score, lat, lon, status, details, nodeLat, nodeLon, nodeName, durationMs, "", identity)
}

// postBalancingEventEx is postBalancingEvent with an explicit remoteClusterID
// for cross-cluster routing decisions.
func postBalancingEventEx(c *gin.Context, streamName, selectedNode string, score uint64, lat, lon float64, status, details string, nodeLat, nodeLon float64, nodeName string, durationMs float32, remoteClusterID string) {
	postBalancingEventExWithIdentity(c, streamName, selectedNode, score, lat, lon, status, details, nodeLat, nodeLon, nodeName, durationMs, remoteClusterID, nil)
}

func postBalancingEventExWithIdentity(c *gin.Context, streamName, selectedNode string, score uint64, lat, lon float64, status, details string, nodeLat, nodeLon float64, nodeName string, durationMs float32, remoteClusterID string, identity *routingEventIdentity) {
	if routingEventsDisabled {
		return
	}
	clientIP := trustedClientIP(c)
	// Resolve node ID from load balancer
	selectedNodeID := ""
	if lb != nil {
		if id := lb.GetNodeIDByHost(selectedNode); id != "" {
			selectedNodeID = id
		}
	}

	event := &RoutingEvent{
		Status:          status,
		Details:         details,
		Score:           score,
		StreamName:      streamName,
		ClientIP:        clientIP,
		ClientLat:       lat,
		ClientLon:       lon,
		SelectedNode:    selectedNode,
		SelectedNodeID:  selectedNodeID,
		NodeLat:         nodeLat,
		NodeLon:         nodeLon,
		NodeName:        nodeName,
		LatencyMs:       durationMs,
		RemoteClusterID: remoteClusterID,
	}
	if identity != nil {
		event.StreamTenantID = identity.TenantID
		event.StreamID = identity.StreamID
		event.ArtifactHash = identity.ArtifactHash
		event.InternalName = identity.InternalName
		event.OriginClusterID = identity.OriginClusterID
	}
	go func(event *RoutingEvent, unresolvedName string, needsIdentityResolution bool) {
		if event.ClientCountry == "" && geoipReader != nil && event.ClientIP != "" {
			if geoData := geoip.LookupCached(context.Background(), geoipReader, geoipCache, event.ClientIP); geoData != nil {
				event.ClientCountry = geoData.CountryCode
				if !geoip.IsValidLatLon(event.ClientLat, event.ClientLon) && geoip.IsValidLatLon(geoData.Latitude, geoData.Longitude) {
					event.ClientLat = geoData.Latitude
					event.ClientLon = geoData.Longitude
				}
				logger.WithFields(logging.Fields{
					"client_ip": event.ClientIP, "country_code": geoData.CountryCode, "city": geoData.City,
					"latitude": geoData.Latitude, "longitude": geoData.Longitude,
				}).Debug("GeoIP fallback for routing event")
			}
		}
		if needsIdentityResolution && unresolvedName != "" {
			mergeRoutingEventIdentity(event, resolveRoutingEventIdentity(unresolvedName))
		}
		enqueueRoutingEvent(nil, event)
	}(event, streamName, identity == nil)
}

func mergeRoutingEventIdentity(event *RoutingEvent, resolved routingEventIdentity) {
	if event.StreamTenantID == "" {
		event.StreamTenantID = resolved.TenantID
	}
	if event.StreamID == "" {
		event.StreamID = resolved.StreamID
	}
	if event.ArtifactHash == "" {
		event.ArtifactHash = resolved.ArtifactHash
	}
	if event.InternalName == "" {
		event.InternalName = resolved.InternalName
	}
	if event.OriginClusterID == "" {
		event.OriginClusterID = resolved.OriginClusterID
	}
}

func resolveRoutingEventIdentity(streamName string) routingEventIdentity {
	if triggerProcessor != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		identity, handled, err := triggerProcessor.ResolveLocalContent(ctx, streamName)
		cancel()
		if handled && err == nil && identity != nil {
			return routingEventIdentity{TenantID: identity.TenantId, StreamID: identity.StreamId, ArtifactHash: identity.ArtifactHash, InternalName: identity.InternalName, OriginClusterID: identity.OriginClusterID}
		}
	}
	if control.StreamRegistryInstance == nil {
		return routingEventIdentity{}
	}
	needle := mist.ExtractInternalName(streamName)
	if needle == "" {
		needle = streamName
	}
	for _, entry := range control.StreamRegistryInstance.Snapshot() {
		if entry.InternalName == needle || entry.InternalName == streamName || entry.PlaybackID == streamName || entry.StreamID == streamName {
			return routingEventIdentity{TenantID: entry.TenantID, StreamID: entry.StreamID, InternalName: entry.InternalName, OriginClusterID: entry.OriginClusterID}
		}
	}
	return routingEventIdentity{}
}

// emitViewerRoutingEvent submits a viewer decision to the shared bounded queue.
func emitViewerRoutingEvent(req *sharedpb.ViewerEndpointRequest, primary *sharedpb.ViewerEndpoint, viewerLat, viewerLon, nodeLat, nodeLon float64, internalName, streamTenantID, streamID, artifactHash, originClusterID string, durationMs float32, candidatesCount int32, eventType, source string) {
	if decklogClient == nil || primary == nil {
		return
	}

	selectedNode := primary.BaseUrl
	if selectedNode == "" {
		selectedNode = primary.Url
	}

	enqueueRoutingEvent(nil, &RoutingEvent{
		Status:            "success",
		Details:           "play_rewrite",
		Score:             uint64(primary.LoadScore),
		StreamName:        req.GetContentId(),
		InternalName:      internalName,
		StreamID:          streamID,
		ArtifactHash:      artifactHash,
		StreamTenantID:    streamTenantID,
		OriginClusterID:   originClusterID,
		ClientLat:         viewerLat,
		ClientLon:         viewerLon,
		SelectedNode:      selectedNode,
		SelectedNodeID:    primary.NodeId,
		SelectedClusterID: primary.ClusterId,
		NodeLat:           nodeLat,
		NodeLon:           nodeLon,
		NodeName:          primary.NodeId,
		LatencyMs:         durationMs,
		CandidatesCount:   candidatesCount,
		EventType:         eventType,
		Source:            source,
	})
}

// Helper functions

func getStreamTenantID(streamName string) string {
	if triggerProcessor == nil {
		return ""
	}
	tenantID, _ := triggerProcessor.GetStreamOrigin(mist.ExtractInternalName(streamName))
	return tenantID
}

func viewerPlaybackTokenFromHTTPRequest(req *http.Request) string {
	if req == nil {
		return ""
	}
	if token := strings.TrimSpace(req.URL.Query().Get("jwt")); token != "" {
		return token
	}
	if token := strings.TrimSpace(req.Header.Get("X-Frameworks-Playback-JWT")); token != "" {
		return token
	}
	if token := strings.TrimSpace(req.Header.Get("X-Playback-JWT")); token != "" {
		return token
	}
	authz := strings.TrimSpace(req.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(authz), "bearer ") {
		return strings.TrimSpace(authz[len("Bearer "):])
	}
	if cookie, err := req.Cookie("jwt"); err == nil {
		return strings.TrimSpace(cookie.Value)
	}
	return ""
}

// refuseBlockedHTTPResolveReferrer reports whether the request's Origin or
// Referer host is a blocklisted referrer host, refusing it the way USER_NEW
// would.
func refuseBlockedHTTPResolveReferrer(c *gin.Context, contentID, internalName, tenantID string) bool {
	if triggerProcessor == nil {
		return false
	}
	viewer := &ipcpb.ViewerConnectTrigger{
		StreamName: internalName, SessionId: "resolve:" + contentID, Host: trustedClientIP(c),
		RequestUrl: "viewer://" + contentID, Connector: triggers.ResolveHTTPConnector,
	}
	viewer.Origin, viewer.Referer = triggers.ResolveViewerHeaders(c.GetHeader("Origin"), c.GetHeader("Referer"))
	return triggerProcessor.RefuseBlockedReferrer(c.Request.Context(), internalName, tenantID, viewer)
}

func enforceHTTPResolvePlaybackPolicy(ctx context.Context, req *sharedpb.ViewerEndpointRequest, internalName string) bool {
	viewer := &ipcpb.ViewerConnectTrigger{
		StreamName: internalName, SessionId: "resolve:" + req.GetContentId(), Host: req.GetViewerIp(),
		RequestUrl: "viewer://" + req.GetContentId(), ViewerToken: req.GetViewerToken(), Connector: triggers.ResolveHTTPConnector,
	}
	viewer.Origin, viewer.Referer = triggers.ResolveViewerHeaders(req.GetViewerOrigin(), req.GetViewerReferer())
	if triggerProcessor != nil {
		if decision, handled := triggerProcessor.EvaluateLocalPlaybackPolicy(ctx, req.GetContentId(), internalName, viewer); handled {
			return decision == "true"
		}
	}
	if commodoreClient == nil {
		logger.WithFields(logging.Fields{
			"content_id": req.GetContentId(),
			"reason":     "policy-client-unavailable",
		}).Warn("Rejecting protected HTTP resolve request")
		return false
	}
	target := control.ResolvePlaybackPolicyTarget(ctx, req.GetContentId(), internalName)
	policy, err := commodoreClient.ResolvePlaybackPolicyForEnforcement(ctx, target.ContentID)
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{
			"content_id": req.GetContentId(),
			"reason":     "policy-fetch-failed",
		}).Warn("Rejecting protected HTTP resolve request")
		return false
	}
	policyInternalName := mist.ExtractInternalName(target.InternalName)
	if policyInternalName == "" {
		policyInternalName = internalName
	}
	viewer.StreamName = policyInternalName
	policyCtx := triggers.WithPlaybackPolicySource(ctx, triggers.PlaybackPolicySourceCommodore, 0)
	decision := triggers.EvaluatePlaybackPolicyWithRecorder(policyCtx, logger, policyInternalName, viewer, policy, commodoreClient)
	return decision == "true"
}

func getLatLon(c *gin.Context, query url.Values, queryKey, headerKey string) float64 {
	if c == nil || c.Request == nil || (queryKey != "lat" && queryKey != "lon") {
		return math.NaN()
	}
	// Public callers cannot assert a geographic hole. Explicit coordinates are reserved
	// for authenticated node-to-node source routing; viewers use the trusted client IP.
	callerClusterID, signed := c.Request.Context().Value(ctxkeys.KeyAuthenticatedNodeCluster).(string)
	if !signed || strings.TrimSpace(callerClusterID) == "" {
		clientIP := trustedClientIP(c)
		if geoipReader != nil && clientIP != "" {
			if data := geoip.LookupCached(c.Request.Context(), geoipReader, geoipCache, clientIP); data != nil {
				if queryKey == "lat" {
					return validCoordinate(data.Latitude, queryKey)
				}
				return validCoordinate(data.Longitude, queryKey)
			}
		}
		return math.NaN()
	}
	if queryKey == "lat" {
		if val := c.GetHeader("CF-IPLatitude"); val != "" {
			if f, err := strconv.ParseFloat(val, 64); err == nil {
				return validCoordinate(f, queryKey)
			}
		}
	}
	if queryKey == "lon" {
		if val := c.GetHeader("CF-IPLongitude"); val != "" {
			if f, err := strconv.ParseFloat(val, 64); err == nil {
				return validCoordinate(f, queryKey)
			}
		}
	}

	// Then check standard headers (nginx with GeoIP, etc.)
	if val := c.GetHeader(headerKey); val != "" {
		if f, err := strconv.ParseFloat(val, 64); err == nil {
			return validCoordinate(f, queryKey)
		}
	}

	// Finally check query parameter
	if val := query.Get(queryKey); val != "" {
		if f, err := strconv.ParseFloat(val, 64); err == nil {
			return validCoordinate(f, queryKey)
		}
	}
	return math.NaN()
}

func validCoordinate(value float64, key string) float64 {
	limit := 90.0
	if key == "lon" {
		limit = 180
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || math.Abs(value) > limit {
		return math.NaN()
	}
	return value
}

func getTagAdjustments(c *gin.Context, query url.Values) map[string]int {
	// Check header first (like C++)
	if tagAdjust := c.GetHeader("X-Tag-Adjust"); tagAdjust != "" {
		var adjustments map[string]int
		if err := json.Unmarshal([]byte(tagAdjust), &adjustments); err == nil {
			return adjustments
		}
	}

	// Check query parameter
	if tagAdjust := query.Get("tag_adjust"); tagAdjust != "" {
		var adjustments map[string]int
		if err := json.Unmarshal([]byte(tagAdjust), &adjustments); err == nil {
			return adjustments
		}
	}

	return make(map[string]int)
}

func getTotalViewers(node state.EnhancedBalancerNodeSnapshot) uint64 {
	total := uint64(0)
	for _, stream := range node.Streams {
		total += stream.Viewers
	}
	return total
}

// resolveLiveViewerEndpoint uses load balancer to find optimal edge nodes with fallbacks
func resolveLiveViewerEndpoint(ctx context.Context, req *sharedpb.ViewerEndpointRequest, lat, lon float64, internalName, streamTenantID, streamID, originClusterID string, clusterPeers []*clusterpeerpb.TenantClusterPeer, activeIngestClusterID, officialClusterID string, allowPlatformShared bool) (*sharedpb.ViewerEndpointResponse, error) {
	start := time.Now()
	response, prepareErr := control.ResolvePreparedLiveViewerEndpoint(ctx, viewerPlacementPreparer, control.ViewerPlacementRequest{
		TenantID: streamTenantID, StreamID: streamID, InternalName: internalName, PlaybackID: req.ContentId,
		Protocol: req.GetProtocol(), Location: control.ViewerPlacementLocation(lat, lon),
	}, activeIngestClusterID)
	if prepareErr != nil {
		return nil, prepareErr
	}
	emitViewerRoutingEvent(req, response.Primary, lat, lon, 0, 0, internalName, streamTenantID, streamID, "", originClusterID, float32(time.Since(start).Milliseconds()), 1, "play_rewrite", "http")
	return response, nil
}

// resolveArtifactViewerEndpoint queries database for VOD/Clip/DVR storage nodes via a single resolver.
// It derives type from the public ID and does not depend on any caller-provided content type.
// resolveDVRViewerEndpoint dispatches a DVR viewer request the same way
// the gRPC server does: active recording → live-style edge selection
// (so any healthy edge can serve via DTSC pull from the recording
// origin), finalized → artifact warm-cache routing.
//
// resolution.InternalName is "dvr+<dvr_internal_name>" out of
// ResolveContent. Fail-closed for active-DVR ambiguity — never silently
// reroute live viewers through the archive lane.
func resolveDVRViewerEndpoint(ctx context.Context, req *sharedpb.ViewerEndpointRequest, lat, lon float64, resolution *control.ContentResolution) (*sharedpb.ViewerEndpointResponse, error) {
	dvrInternalName := mist.ExtractInternalName(resolution.InternalName)
	dispatch, derr := control.ResolveDVRViewerDispatch(ctx, resolution, federationClient, peerManager)
	if errors.Is(derr, control.ErrPlaybackContentNotFound) {
		return nil, fmt.Errorf("dvr: %w", derr)
	}
	if derr != nil {
		logger.WithError(derr).WithFields(logging.Fields{
			"content_id":    req.GetContentId(),
			"internal_name": dvrInternalName,
		}).Warn("DVR dispatch lookup failed")
		return nil, fmt.Errorf("DVR routing unavailable")
	}
	if dispatch != nil && dispatch.Status != "" && control.IsActiveDVRStatus(dispatch.Status) {
		if dispatch.RecordingNode == "" {
			logger.WithFields(logging.Fields{
				"content_id":    req.GetContentId(),
				"internal_name": dvrInternalName,
				"status":        dispatch.Status,
			}).Warn("Active DVR has no resolvable recording origin; refusing to fall back to archive routing")
			return nil, fmt.Errorf("active DVR recording origin not yet registered; retry")
		}
		resp, err := control.ResolvePreparedDVRViewerEndpoint(ctx, viewerPlacementPreparer, resolution, req.GetProtocol(), control.ViewerPlacementLocation(lat, lon))
		if err != nil {
			return nil, err
		}
		// Rewrite live-shaped metadata to DVR identity.
		if resp != nil && resp.Metadata != nil {
			resp.Metadata.ContentType = "dvr"
			resp.Metadata.Status = "recording"
			resp.Metadata.DvrStatus = "recording"
		}
		return resp, nil
	}
	// Stopped DVR: the rolling surface is gone and the parent row has no
	// playable artifact. Like the gRPC path, the recording's playbackId
	// plays its most recent finalized chapter; before any chapter has
	// finalized the caller gets errDVRChaptersPending.
	if dispatch == nil || dispatch.DVRHash == "" || db == nil {
		return nil, errDVRChaptersPending
	}
	if dispatch.Status == "deleted" {
		return nil, fmt.Errorf("dvr: %w", control.ErrPlaybackContentNotFound)
	}
	// A DVR owned by another cell has its chapters in that cell's catalog;
	// the owner reported the latest playable one with the dispatch.
	pid := sql.NullString{String: dispatch.RemoteLatestChapterID, Valid: dispatch.RemoteLatestChapterID != ""}
	if !pid.Valid {
		var err error
		pid, err = foghorndb.New(db).LatestPlayableDVRChapterID(ctx, dispatch.DVRHash)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !pid.Valid) {
			return nil, errDVRChaptersPending
		}
		if err != nil {
			return nil, fmt.Errorf("stopped DVR chapter lookup: %w", err)
		}
	}
	chapterResolution, err := control.ResolveContent(ctx, pid.String)
	if err != nil || chapterResolution == nil {
		return nil, fmt.Errorf("resolve latest DVR chapter %s: %w", pid.String, err)
	}
	chapterReq := proto.CloneOf(req)
	chapterReq.ContentId = pid.String
	return resolveArtifactViewerEndpoint(chapterReq, lat, lon, chapterResolution)
}

// errDVRChaptersPending reports a stopped recording with no finalized chapter
// yet: nothing is playable until chapter finalization completes, or ever when
// the recording kept live rewind only.
var errDVRChaptersPending = errors.New("recording has ended and has no playable chapter yet; query dvrChapters for its chapters")

func resolveArtifactViewerEndpoint(req *sharedpb.ViewerEndpointRequest, lat, lon float64, resolution *control.ContentResolution) (*sharedpb.ViewerEndpointResponse, error) {
	start := time.Now()
	deps := &control.PlaybackDependencies{
		DB:             db,
		LB:             lb,
		GeoLat:         lat,
		GeoLon:         lon,
		FedClient:      federationClient,
		PeerResolver:   peerManager,
		LocalClusterID: clusterID,
		RemoteArtifacts: func() control.RemoteArtifactLookup {
			if remoteEdgeCache == nil {
				return nil
			}
			return &httpRemoteArtifactAdapter{cache: remoteEdgeCache}
		}(),
		OfficialClusterID:            resolution.OfficialClusterID,
		AllowPlatformSharedPlayback:  resolution.AllowPlatformSharedPlayback,
		StoredMediaPlacement:         storedMediaPlacementPermitter,
		StoredMediaPreparer:          viewerPlacementPreparer,
		Protocol:                     req.GetProtocol(),
		StoredMediaPlacementRequired: storedMediaPlacementRequired,
	}

	ctx := context.Background()
	var response *sharedpb.ViewerEndpointResponse
	var err error
	if resolution != nil && resolution.LocalAuthority {
		response, err = control.ResolveArtifactPlaybackWithIdentity(ctx, deps, req.ContentId, resolution.ArtifactPlaybackIdentity())
	} else {
		response, err = control.ResolveArtifactPlayback(ctx, deps, req.ContentId)
	}
	if err != nil {
		return nil, err
	}
	// Emit routing event for analytics
	if response.Primary != nil && response.Metadata != nil {
		durationMs := float32(time.Since(start).Milliseconds())
		candidatesCount := int32(0)
		if response.Primary != nil {
			candidatesCount = int32(1 + len(response.Fallbacks))
		}
		internalName := ""
		originClusterID := ""
		artifactHash := ""
		if resolution != nil {
			internalName = resolution.InternalName
			originClusterID = resolution.OriginClusterID
			artifactHash = resolution.ArtifactHash
		}
		emitViewerRoutingEvent(req, response.Primary, 0, 0, 0, 0, internalName, response.Metadata.GetTenantId(), response.Metadata.GetStreamId(), artifactHash, originClusterID, durationMs, candidatesCount, "play_rewrite", "http")
	}

	return response, nil
}

// respondViewerResolveFailure answers a viewer resolution that failed in
// placement or in an unclassified step.
func respondViewerResolveFailure(c *gin.Context, fields logging.Fields, contentType string, err error) {
	placementClass := control.ClassifyViewerPlacementError(err)
	entry := logger.WithError(err).WithFields(fields)
	// A destination that is not ready answers a retryable refusal; under a
	// viewer herd that is one line per viewer, which is not an error.
	if placementClass == control.ViewerPlacementNotReady {
		entry.Warn("Failed to resolve viewer endpoint")
	} else {
		entry.Error("Failed to resolve viewer endpoint")
	}
	// A policy refusal is not a resolution failure: every content type
	// reports it with the same placement code, so a client distinguishes
	// "not permitted here" from "this content is broken". Authority that has
	// not arrived or an unavailable dependency is retried after a short wait.
	switch placementClass {
	case control.ViewerPlacementDenied:
		respondPlaybackError(c, http.StatusForbidden, "PLAYBACK_PLACEMENT_DENIED", "Playback of this content is not permitted from any available destination", nil)
		return
	case control.ViewerPlacementNotReady:
		c.Header("Retry-After", strconv.Itoa(control.ViewerPlacementRetryAfterSeconds))
		respondPlaybackError(c, http.StatusServiceUnavailable, "PLAYBACK_PLACEMENT_UNAVAILABLE", "No permitted playback destination is available; retry safely", nil)
		return
	}
	if contentType == "live" || errors.Is(err, control.ErrStoredMediaPlacementUnavailable) || errors.Is(err, balancer.ErrPlacementUnavailable) {
		c.Header("Retry-After", "1")
		respondPlaybackError(c, http.StatusServiceUnavailable, "PLAYBACK_PLACEMENT_UNAVAILABLE", "No permitted playback destination is available; retry safely", nil)
		return
	}
	respondPlaybackError(c, http.StatusInternalServerError, "PLAYBACK_RESOLUTION_FAILED", "Failed to resolve playback endpoint", nil)
}

func respondPlaybackError(c *gin.Context, status int, code, message string, extra gin.H) {
	payload := gin.H{
		"error":   strings.ToLower(code),
		"message": message,
		"code":    code,
	}
	for key, value := range extra {
		payload[key] = value
	}
	c.JSON(status, payload)
}

func respondX402Decision(c *gin.Context, decision *x402Decision) {
	// x402 decision body already has {error, message, code} + extras
	c.JSON(decision.Status, decision.Body)
}

func respondX402Billing(c *gin.Context, ctx context.Context, tenantID, resourcePath, message string) {
	resp := buildInsufficientBalanceResponse(ctx, tenantID, resourcePath, message)
	c.JSON(http.StatusPaymentRequired, resp)
}

// HandleGenericViewerPlayback handles /play/* and /resolve/* endpoints for generic players
// Supports patterns:
//   - /play/:viewkey or /resolve/:viewkey -> Returns full JSON with all protocols
//   - /play/:viewkey/:protocol or /play/:viewkey.:protocol -> 307 redirect to edge node
//   - Auto-detects protocol from extension (.m3u8 -> HLS, .webrtc -> WebRTC, etc.)
//   - Supports view keys (live), clip hashes, and DVR hashes via unified resolution
func HandleGenericViewerPlayback(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Request = c.Request.WithContext(control.MediaRequestContext(c.Request.Context(), "viewer_http"))
	// Extract the full path after /play or /resolve
	fullPath := c.Param("path")
	if fullPath == "" {
		respondPlaybackError(c, http.StatusBadRequest, "MISSING_VIEW_KEY", "Missing view key in path", nil)
		return
	}

	viewKey, protocol, manifestPath := parsePlaybackPath(fullPath)
	requestedProtocol := protocol

	// Validate view key format (should be non-empty)
	if viewKey == "" {
		respondPlaybackError(c, http.StatusBadRequest, "INVALID_VIEW_KEY", "Invalid view key", nil)
		return
	}
	viewerParams, badParam := viewerForwardedParams(c.Request.URL.Query())
	if badParam != "" {
		respondPlaybackError(c, http.StatusBadRequest, "INVALID_PLAYBACK_PARAMETER", fmt.Sprintf("Query parameter '%s' is repeated or malformed", badParam), gin.H{"parameter": badParam})
		return
	}

	// UNIFIED RESOLUTION: derive the content type from the public ID.
	// Never trust or require a caller-provided content type.
	ctx := c.Request.Context()
	var resolution *control.ContentResolution
	var err error
	if triggerProcessor != nil {
		var handled bool
		resolution, handled, err = triggerProcessor.ResolveLocalContent(ctx, viewKey)
		if handled && err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				respondPlaybackError(c, http.StatusNotFound, "VIEW_KEY_NOT_FOUND", "Invalid or expired view key", nil)
				return
			}
			if triggers.IsLocalAuthorityDenied(err) {
				respondPlaybackError(c, http.StatusForbidden, "TENANT_INACTIVE", "Content owner is not active", nil)
				return
			}
			if triggers.IsLocalAuthorityExpired(err) {
				respondPlaybackError(c, http.StatusServiceUnavailable, "MEDIA_AUTHORITY_EXPIRED", "Local media authority expired", nil)
				return
			}
			logger.WithError(err).WithField("view_key", viewKey).Warn("Local media authority unavailable")
			resolution = nil
			err = nil
		}
	}
	if resolution == nil {
		resolution, err = control.ResolveContent(ctx, viewKey)
	}
	if err != nil || resolution == nil {
		logger.WithError(err).WithField("view_key", viewKey).Warn("Failed to resolve content")
		respondPlaybackError(c, http.StatusNotFound, "VIEW_KEY_NOT_FOUND", "Invalid or expired view key", nil)
		return
	}

	contentType := resolution.ContentType
	contentID := resolution.ContentId
	if contentID == "" {
		contentID = viewKey // Fallback to original input
	}
	internalName := mist.ExtractInternalName(resolution.InternalName)

	logger.WithFields(logging.Fields{
		"view_key":     viewKey,
		"content_type": contentType,
		"content_id":   contentID,
		"fixed_node":   resolution.FixedNode,
	}).Info("Resolved content via unified resolution")

	// The platform referrer blocklist covers public content too, so it runs
	// before billing, playback policy and endpoint selection.
	if refuseBlockedHTTPResolveReferrer(c, contentID, internalName, resolution.TenantId) {
		respondPlaybackError(c, http.StatusForbidden, "PLAYBACK_ACCESS_DENIED", "Playback access denied", nil)
		return
	}

	// Prepaid billing check (402)
	var resolvedBilling *triggers.BillingStatus
	if resolution.TenantId != "" {
		billingTarget := control.PlaybackPolicyTarget{ContentID: contentID, InternalName: resolution.InternalName}
		if !resolution.LocalAuthority {
			billingTarget = control.ResolvePlaybackPolicyTarget(c.Request.Context(), contentID, resolution.InternalName)
		}
		billingInternalName := mist.ExtractInternalName(billingTarget.InternalName)
		if billingInternalName == "" {
			billingInternalName = internalName
		}
		billing := getBillingStatus(c.Request.Context(), billingInternalName, resolution.TenantId)
		resolvedBilling = billing
		if billing == nil || billing.State == triggers.BillingStatusUnavailable {
			respondPlaybackError(c, http.StatusServiceUnavailable, "BILLING_AUTHORITY_UNAVAILABLE", "Billing authority unavailable; retry safely", nil)
			return
		}
		if billing.DeniedReason != "" {
			respondPlaybackError(c, http.StatusForbidden, "TENANT_INACTIVE", "Content owner is not active", nil)
			return
		}
		if billing.BillingModel == "prepaid" && (billing.IsSuspended || billing.IsBalanceNegative) {
			paymentHeader := x402.GetPaymentHeaderFromRequest(c.Request)
			resourcePath := c.Request.URL.Path
			paid, decision := settleX402PaymentForPlayback(c.Request.Context(), resolution.TenantId, resourcePath, paymentHeader, trustedClientIP(c), logger)
			if decision != nil {
				respondX402Decision(c, decision)
				return
			}
			if !paid {
				message := "payment required - stream owner needs to top up balance"
				if billing.IsSuspended {
					message = "payment required - owner account suspended"
				}
				respondX402Billing(c, c.Request.Context(), resolution.TenantId, resourcePath, message)
				return
			}
			billing = refreshBillingStatusAfterPayment(c.Request.Context(), billingInternalName, resolution.TenantId)
			if billing == nil || billing.State == triggers.BillingStatusUnavailable {
				respondPlaybackError(c, http.StatusServiceUnavailable, "PAYMENT_STATUS_PENDING", "Payment processed but updated billing status is unavailable; retry safely", nil)
				return
			}
			if billing.DeniedReason != "" {
				respondPlaybackError(c, http.StatusForbidden, "TENANT_INACTIVE", "Content owner is not active", nil)
				return
			}
			if billing.IsSuspended || (billing.BillingModel == "prepaid" && billing.IsBalanceNegative) {
				respondPlaybackError(c, http.StatusServiceUnavailable, "PAYMENT_STATUS_PENDING", "Payment processed but updated billing status is still pending; retry safely", nil)
				return
			}
		}
		if billing.State == triggers.BillingStatusDenied {
			respondPlaybackError(c, http.StatusForbidden, "TENANT_INACTIVE", "Content owner is not active", nil)
			return
		}
	}
	if triggerProcessor != nil && resolvedBilling != nil && !resolution.LocalAuthority {
		triggerProcessor.ObserveConnectedPlayback(c.Request.Context(), viewKey, resolution, resolvedBilling)
	}
	// An unverified account's content plays only for its owner's preview,
	// whose token then rides on every resolved URL to the media node.
	if resolvedBilling != nil && resolvedBilling.AccountUnverified {
		preview := strings.TrimSpace(c.Query(mist.OwnerPreviewParam))
		if control.UnverifiedPlaybackRefusal(true, resolution.TenantId, preview) != nil {
			respondPlaybackError(c, http.StatusForbidden, grpcutil.StreamNotPublicReason, grpcutil.StreamNotPublicMessage,
				gin.H{"reason": grpcutil.TenantUnverifiedPlaybackReason})
			return
		}
		viewerParams.Set(mist.OwnerPreviewParam, preview)
	}

	// Normalize protocol
	protocol = normalizeProtocol(protocol)

	// Build viewer endpoint request (content type is derived, not supplied)
	viewerIP := trustedClientIP(c)
	req := &sharedpb.ViewerEndpointRequest{
		ContentId: contentID,
		ViewerIp:  proto.String(viewerIP),
	}
	if contentType == "live" || contentType == "dvr" {
		req.Protocol, err = requestedViewerManifestProtocol(requestedProtocol, manifestPath)
		if err != nil {
			respondPlaybackError(c, http.StatusBadRequest, "INVALID_PLAYBACK_PROTOCOL", "Unsupported playback protocol", nil)
			return
		}
		if req.Protocol != "" {
			protocol = req.Protocol
		}
	}
	if token := viewerPlaybackTokenFromHTTPRequest(c.Request); token != "" {
		req.ViewerToken = proto.String(token)
	}
	req.ViewerOrigin = proto.String(c.GetHeader("Origin"))
	req.ViewerReferer = proto.String(c.GetHeader("Referer"))
	if resolution.RequiresAuth {
		if !enforceHTTPResolvePlaybackPolicy(c.Request.Context(), req, internalName) {
			respondPlaybackError(c, http.StatusForbidden, "PLAYBACK_ACCESS_DENIED", "Playback access denied", nil)
			return
		}
	}

	// Get geo location for viewer
	lat, lon := math.NaN(), math.NaN()
	if geoipReader != nil {
		if geoData := geoip.LookupCached(c.Request.Context(), geoipReader, geoipCache, viewerIP); geoData != nil {
			lat = geoData.Latitude
			lon = geoData.Longitude
		}
	}

	// Resolve endpoint. Active DVR (recording in progress) takes the
	// live-style lane so any healthy edge can serve via DTSC pull from
	// the recording origin; finalized DVRs and clip/VOD ride the
	// artifact warm-cache lane. The gRPC server has the same dispatch
	// in resolveDVRViewerEndpoint — keep them in lockstep.
	var response *sharedpb.ViewerEndpointResponse
	switch contentType {
	case "live":
		response, err = resolveLiveViewerEndpoint(c.Request.Context(), req, lat, lon, resolution.RoutingInternalName(), resolution.TenantId, resolution.StreamId, resolution.OriginClusterID, resolution.ClusterPeers, resolution.ActiveIngestClusterID, resolution.OfficialClusterID, resolution.AllowPlatformSharedPlayback || !resolution.LocalAuthority)
	case "dvr":
		response, err = resolveDVRViewerEndpoint(c.Request.Context(), req, lat, lon, resolution)
	default:
		response, err = resolveArtifactViewerEndpoint(req, lat, lon, resolution)
	}

	if err != nil {
		if errors.Is(err, errDVRChaptersPending) {
			respondPlaybackError(c, http.StatusConflict, "DVR_CHAPTERS_PENDING", "Recording has ended and has no playable chapter yet; query dvrChapters for its chapters", gin.H{
				"contentType": contentType,
				"contentId":   contentID,
			})
			return
		}
		if errors.Is(err, control.ErrPlaybackContentNotFound) {
			logger.WithError(err).WithFields(logging.Fields{
				"view_key": viewKey, "internal_name": contentID, "content_type": contentType,
			}).Info("Resolved content has no playable artifact in this cell")
			respondPlaybackError(c, http.StatusNotFound, "VIEW_KEY_NOT_FOUND", "Invalid or expired view key", nil)
			return
		}
		if errors.Is(err, control.ErrPlaybackContentFailed) {
			logger.WithError(err).WithFields(logging.Fields{
				"view_key": viewKey, "internal_name": contentID, "content_type": contentType,
			}).Debug("Playback refused: content failed")
			respondPlaybackError(c, http.StatusConflict, "CONTENT_FAILED", "This content failed to upload or process and cannot be played", gin.H{
				"contentType": contentType,
				"contentId":   contentID,
			})
			return
		}
		if errors.Is(err, control.ErrPlaybackContentNotReady) {
			logger.WithError(err).WithFields(logging.Fields{
				"view_key": viewKey, "internal_name": contentID, "content_type": contentType,
			}).Debug("Playback deferred: content is still being produced")
			c.Header("Retry-After", strconv.Itoa(int(control.PlaybackContentNotReadyRetryAfter/time.Second)))
			respondPlaybackError(c, http.StatusServiceUnavailable, "CONTENT_NOT_READY", "This content is still being processed; retry after the advised delay", gin.H{
				"contentType": contentType,
				"contentId":   contentID,
			})
			return
		}
		if errors.Is(err, control.ErrCrossClusterArtifactUnavailable) {
			// Fail-fast — peer origin hasn't pushed the artifact to S3
			// yet. Surface as 503 (Service Unavailable) so callers retry
			// at the app layer instead of us hiding a long polling loop
			// behind a 202. The wrapped cause can be a database or peer-dial
			// error and this responder answers unauthenticated viewers, so the
			// cause is logged rather than returned.
			logger.WithError(err).WithFields(logging.Fields{
				"view_key": viewKey, "internal_name": contentID, "content_type": contentType,
			}).Warn("Cross-cluster artifact is not yet retrievable")
			respondPlaybackError(c, http.StatusServiceUnavailable, "REMOTE_ARTIFACT_UNAVAILABLE", "Remote artifact is not yet available; retry", gin.H{
				"contentType": contentType,
				"contentId":   contentID,
			})
			return
		}

		if errors.Is(err, control.ErrOriginClusterUnreachable) {
			logger.WithError(err).WithFields(logging.Fields{
				"view_key": viewKey, "internal_name": contentID, "content_type": contentType, "origin_cluster_id": resolution.OriginClusterID,
			}).Warn("Cross-cell origin is not reachable from this cell")
			c.Header("Retry-After", "2")
			respondPlaybackError(c, http.StatusServiceUnavailable, "ORIGIN_CLUSTER_UNREACHABLE", "The cluster that stores this content is not reachable right now; retry", gin.H{
				"contentType": contentType,
				"contentId":   contentID,
			})
			return
		}

		if errors.Is(err, control.ErrLiveSourceStarting) || errors.Is(err, control.ErrLiveSourceOffline) {
			control.LogLiveViewerNoPublisher(logger, "http", resolution.TenantId, contentID, logging.Fields{
				"view_key": viewKey, "internal_name": contentID, "content_type": contentType,
			}, err)
		}
		if errors.Is(err, control.ErrLiveSourceStarting) {
			c.Header("Retry-After", strconv.Itoa(int(control.LiveSourceStartingRetryAfter/time.Second)))
			respondPlaybackError(c, http.StatusServiceUnavailable, "STREAM_STARTING", "The stream is starting; retry after the advised delay", nil)
			return
		}
		// Offline is a state to wait on. Players and CDNs poll it, often once
		// per segment request; a short cache lifetime and an advised retry
		// (RFC 9110 section 10.2.3) bound how often each asks again.
		if errors.Is(err, control.ErrLiveSourceOffline) {
			seconds := strconv.Itoa(int(control.LiveSourceOfflineRetryAfter / time.Second))
			c.Header("Cache-Control", "max-age="+seconds)
			c.Header("Retry-After", seconds)
			respondPlaybackError(c, http.StatusNotFound, "STREAM_OFFLINE", "The stream is offline", nil)
			return
		}
		respondViewerResolveFailure(c, logging.Fields{
			"view_key":      viewKey,
			"internal_name": contentID,
			"content_type":  contentType,
		}, contentType, err)
		return
	}

	// Query credentials are explicitly URL-carried. Header/cookie credentials must
	// remain out of URLs; clients using them attach credentials to the selected edge.
	// The JWT travels as fwjwt: Mist would read a `jwt` parameter as the session token.
	if token := strings.TrimSpace(c.Request.URL.Query().Get("jwt")); token != "" {
		viewerParams.Set(mist.ViewerJWTParam, token)
	}
	if response, err = control.WithViewerSession(response); err != nil {
		respondPlaybackError(c, http.StatusInternalServerError, "PLAYBACK_RESOLUTION_FAILED", "Failed to resolve playback endpoint", nil)
		return
	}
	response, err = withViewerQueryParams(response, viewerParams)
	if err != nil {
		respondPlaybackError(c, http.StatusServiceUnavailable, "INVALID_PLAYBACK_DESTINATION", "Playback destination is unavailable", nil)
		return
	}

	// Every URL carries the playback session; a prepared destination reserved the viewer's
	// bandwidth under it.

	// If no protocol or "any", return full JSON response
	if protocol == "" || protocol == "any" {
		// Record metrics
		if metrics != nil {
			metrics.RoutingDecisions.WithLabelValues("generic_viewer_"+contentType, response.Primary.NodeId).Inc()
		}

		logger.WithFields(logging.Fields{
			"view_key":      viewKey,
			"internal_name": contentID,
			"content_type":  contentType,
			"node_id":       response.Primary.NodeId,
		}).Info("Resolved generic viewer endpoint (JSON)")

		// Use protojson for proper JSON serialization of proto message
		jsonBytes, err := protojson.Marshal(response)
		if err != nil {
			respondPlaybackError(c, http.StatusInternalServerError, "SERIALIZATION_FAILED", "Failed to serialize response", nil)
			return
		}
		c.Data(http.StatusOK, "application/json", jsonBytes)
		return
	}

	// Protocol specified - redirect to specific edge node
	// Find the URL for the requested protocol from the outputs
	redirectURL := resolvedViewerProtocolURL(response.Primary, protocol)

	if redirectURL == "" {
		respondPlaybackError(c, http.StatusNotFound, "PROTOCOL_NOT_AVAILABLE", fmt.Sprintf("Protocol '%s' not available for this stream", protocol), nil)
		return
	}

	// Append manifest path if specified
	redirectURL = appendManifestPath(redirectURL, manifestPath)

	// Record metrics
	if metrics != nil {
		metrics.RoutingDecisions.WithLabelValues("generic_viewer_redirect_"+protocol, response.Primary.NodeId).Inc()
	}

	logger.WithFields(logging.Fields{
		"view_key":      viewKey,
		"internal_name": contentID,
		"protocol":      protocol,
		"node_id":       response.Primary.NodeId,
	}).Info("Redirecting generic viewer to edge node")

	// Return 307 Temporary Redirect
	c.Redirect(http.StatusTemporaryRedirect, redirectURL)
}

// appendManifestPath joins a requested manifest path (e.g. "index.m3u8") onto a
// resolved edge output URL, but only when that URL is a container base rather than
// an already-complete manifest URL. MistServer reports some outputs as a bare
// directory (CMAF: ".../cmaf/<stream>/") and others as a full manifest URL
// (HLS: ".../hls/<stream>/index.m3u8"); appending unconditionally would yield
// ".../index.m3u8/index.m3u8". Any query string on the resolved URL is preserved
// (the manifest segment lands on the path, never after the query).
func appendManifestPath(redirectURL, manifestPath string) string {
	if manifestPath == "" {
		return redirectURL
	}
	parsed, err := url.Parse(redirectURL)
	if err != nil {
		return redirectURL
	}
	if isManifestPath(parsed.Path) {
		return redirectURL
	}
	parsed.Path = strings.TrimSuffix(parsed.Path, "/") + "/" + strings.TrimPrefix(manifestPath, "/")
	parsed.RawPath = ""
	return parsed.String()
}

// isManifestPath reports whether a URL path already ends in a streaming manifest
// file, in which case it is a complete playback URL needing no manifest suffix.
func isManifestPath(p string) bool {
	last := p
	if i := strings.LastIndex(p, "/"); i >= 0 {
		last = p[i+1:]
	}
	if last == "" {
		return false
	}
	return strings.HasSuffix(last, ".m3u8") ||
		strings.HasSuffix(last, ".mpd") ||
		strings.HasSuffix(last, ".f4m") ||
		last == "Manifest"
}

// parsePlaybackPath splits a /play/ path tail into view key, protocol, and
// manifest path. It accepts both "<viewkey>.<proto>" (e.g. vk.mp4, vk.html) and
// "<viewkey>/<proto>/<manifest>" (e.g. vk/cmaf/index.mpd) forms. An empty view
// key signals an invalid path.
func parsePlaybackPath(fullPath string) (viewKey, protocol, manifestPath string) {
	fullPath = strings.TrimPrefix(fullPath, "/")
	parts := strings.Split(fullPath, "/")

	// First segment may be "viewkey.protocol" (e.g. viewkey.hls / viewkey.m3u8).
	dotParts := strings.Split(parts[0], ".")
	viewKey = dotParts[0]
	if len(dotParts) > 1 {
		protocol = dotParts[1]
	}

	// Or protocol as the second path segment (e.g. viewkey/hls/index.m3u8).
	if len(parts) > 1 && protocol == "" {
		protocol = parts[1]
		if len(parts) > 2 {
			manifestPath = strings.Join(parts[2:], "/")
		}
	}
	return viewKey, protocol, manifestPath
}

// normalizeProtocol converts protocol hints to standard names
func normalizeProtocol(proto string) string {
	proto = strings.ToLower(proto)
	switch proto {
	// Adaptive streaming
	case "m3u8", "hls":
		return "hls"
	case "mpd", "dash":
		return "dash"
	case "cmaf", "llhls", "ll-hls":
		return "cmaf"
	// Low latency
	case "webrtc", "whep":
		return "webrtc"
	case "srt":
		return "srt"
	// Legacy streaming
	case "rtmp":
		return "rtmp"
	case "rtsp":
		return "rtsp"
	// Container formats
	case "mp4", "progressive":
		return "mp4"
	case "webm":
		return "webm"
	case "mkv", "matroska":
		return "mkv"
	case "ts", "mpegts", "mpeg-ts":
		return "ts"
	case "flv", "flash":
		return "flv"
	case "aac", "audio":
		return "aac"
	// Microsoft/Adobe
	case "smooth", "smoothstreaming", "hss":
		return "smoothstreaming"
	case "hds", "f4m", "dynamic":
		// MistServer uses /dynamic/ path for HDS
		return "hds"
	// Other
	case "sdp":
		return "sdp"
	case "h264", "rawh264", "raw":
		return "h264"
	case "dtsc", "mist":
		return "dtsc"
	case "wsmp4":
		return "wsmp4"
	case "wswebrtc":
		return "wswebrtc"
	// Wildcards
	case "any", "all", "":
		return "any"
	default:
		return proto
	}
}

// findProtocolURL searches for a URL matching the requested protocol in outputs
func findProtocolURL(outputs map[string]*sharedpb.OutputEndpoint, protocol string) string {
	// Normalize protocol for comparison
	protocol = strings.ToLower(protocol)

	// Try direct match first
	for outputName, output := range outputs {
		outputLower := strings.ToLower(outputName)
		if outputLower == protocol {
			return output.Url
		}
	}

	// Try fuzzy matching for protocols that MistServer may report with different names
	switch protocol {
	case "hls":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "hls") {
				return output.Url
			}
		}
	case "hlscmaf", "cmaf":
		// CMAF output serves LL-HLS, DASH, and Smooth Streaming based on manifest path
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "cmaf") || strings.Contains(outputLower, "ll-hls") || strings.Contains(outputLower, "llhls") || strings.Contains(outputLower, "low latency") {
				return output.Url
			}
		}
	case "dash":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "dash") {
				return output.Url
			}
		}
		// MistServer has no separate DASH output by default; the DASH manifest is
		// served from the CMAF container (.../cmaf/<stream>/index.mpd). Fall back
		// to a CMAF output so /play/<id>/dash/index.mpd still resolves.
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "cmaf") || strings.Contains(outputLower, "ll-hls") || strings.Contains(outputLower, "llhls") || strings.Contains(outputLower, "low latency") {
				return output.Url
			}
		}
	// WHEP and Mist's WebSocket-signalled WebRTC use different signalling. Each
	// request prefers its own output and falls back to the other only when its own
	// is absent, so map iteration order never decides between two present outputs.
	case "whep", "webrtc":
		isWHEP := func(name string) bool { return strings.Contains(strings.ToLower(name), "whep") }
		isMistWebRTC := func(name string) bool {
			lower := strings.ToLower(name)
			return strings.Contains(lower, "webrtc") && !isWHEP(name)
		}
		preferred, fallback := isWHEP, isMistWebRTC
		if protocol == "webrtc" {
			preferred, fallback = isMistWebRTC, isWHEP
		}
		for _, match := range []func(string) bool{preferred, fallback} {
			for outputName, output := range outputs {
				if match(outputName) {
					return output.Url
				}
			}
		}
	case "html", "embed":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "html") || strings.Contains(outputLower, "embed") {
				return output.Url
			}
		}
	case "ts", "mpegts", "mpeg-ts":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "ts") || strings.Contains(outputLower, "mpeg") {
				return output.Url
			}
		}
	case "mp4":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "mp4") || strings.Contains(outputLower, "progressive") {
				return output.Url
			}
		}
	case "webm":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "webm") {
				return output.Url
			}
		}
	case "mkv", "matroska":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "mkv") || strings.Contains(outputLower, "matroska") {
				return output.Url
			}
		}
	case "flv", "flash":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "flv") || strings.Contains(outputLower, "flash") {
				return output.Url
			}
		}
	case "aac":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "aac") {
				return output.Url
			}
		}
	case "rtsp":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "rtsp") {
				return output.Url
			}
		}
	case "rtmp":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "rtmp") {
				return output.Url
			}
		}
	case "srt":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "srt") {
				return output.Url
			}
		}
	case "smoothstreaming", "smooth", "hss":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "smooth") || strings.Contains(outputLower, "hss") {
				return output.Url
			}
		}
	case "hds":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "hds") || strings.Contains(outputLower, "adobe") {
				return output.Url
			}
		}
	case "sdp":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "sdp") {
				return output.Url
			}
		}
	case "h264", "raw", "rawh264":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "h264") || strings.Contains(outputLower, "raw") {
				return output.Url
			}
		}
	case "dtsc":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if strings.Contains(outputLower, "dtsc") || strings.Contains(outputLower, "mist") {
				return output.Url
			}
		}
	case "wsmp4":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if (strings.Contains(outputLower, "ws") || strings.Contains(outputLower, "websocket")) && strings.Contains(outputLower, "mp4") {
				return output.Url
			}
		}
	case "wswebrtc":
		for outputName, output := range outputs {
			outputLower := strings.ToLower(outputName)
			if (strings.Contains(outputLower, "ws") || strings.Contains(outputLower, "websocket")) && strings.Contains(outputLower, "webrtc") {
				return output.Url
			}
		}
	}

	return ""
}

// SetQuartermasterClient injects a Quartermaster client after initialization.
func SetQuartermasterClient(client *qmclient.GRPCClient) {
	quartermasterClient = client
	control.SetQuartermasterClient(client)
}

// SetCommodoreClient injects a Commodore client after initialization.
func SetCommodoreClient(client *commodore.GRPCClient) {
	commodoreClient = client
	control.SetCommodoreClient(client)
}
